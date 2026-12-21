// Package pairing lets a phone become a trusted client of the agent without anyone typing the
// long-lived BORDO_AGENT_TOKEN into it. The owner asks for a short-lived, single-use pairing
// code; the phone trades it for a token of its own. Each phone has its own token, so one lost
// phone is revoked without rotating the secret every other client uses.
//
// Only SHA-256 hashes of tokens are stored, and a code is only ever held as a hash too: a leaked
// devices file or a memory dump yields nothing a client can present.
package pairing

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	// CodeTTL is how long a code from Start stays valid.
	CodeTTL = 10 * time.Minute
	// codeLen characters from codeAlphabet is 40 bits: out of reach for a guesser held to the
	// limits below, and short enough to read off a screen.
	codeLen = 8
	// seededCodeLen is the length of a code a provisioning tool (the phone app) generated itself: 16
	// characters is 80 bits. Only the hash of such a code is ever on the server, readable from boot
	// data for up to 24 hours, so it has to resist offline guessing, which 40 bits does not.
	seededCodeLen = 16
	// No 0/O/1/I/L: the code is read aloud and retyped.
	codeAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"

	TokenPrefix = "bdv_"

	maxDevices     = 20
	maxPending     = 5
	maxNameLen     = 64
	lastSeenEvery  = time.Minute // LastSeen is persisted at most this often per device
	globalPerMin   = 30          // attempts per minute across all callers
	ipFreeFailures = 3           // failures from one address before it starts waiting
	ipMaxBackoff   = 15 * time.Minute
	ipForget       = time.Hour
	// strikeLimit failed guesses within strikeWindow, from anyone, burn every outstanding code:
	// the code is the whole secret, so a sustained guessing run must not get a long attempt budget.
	strikeLimit  = 10
	strikeWindow = 10 * time.Minute
)

var (
	ErrRateLimited = errors.New("too many attempts, try again later")
	ErrInvalidCode = errors.New("invalid or expired pairing code")
	ErrTooMany     = errors.New("too many paired devices, revoke one first")
	ErrNotFound    = errors.New("device not found")
)

// Device is a paired phone. The token is deliberately absent: it exists only in the response to
// Complete.
type Device struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Created  time.Time `json:"created"`
	LastSeen time.Time `json:"last_seen,omitempty"`
}

type record struct {
	Device
	TokenHash string `json:"token_hash"` // hex SHA-256 of the token
}

type pending struct {
	hash    [32]byte
	expires time.Time
	seeded  bool // came from SeedHash: may be seededCodeLen long as well as codeLen
}

type ipState struct {
	failures     int
	blockedUntil time.Time
	lastFail     time.Time
}

// Manager holds pending codes (memory only: a restart voids them) and paired devices (on disk).
type Manager struct {
	path string
	now  func() time.Time

	mu      sync.Mutex
	devices map[string]*record // by token hash
	codes   []pending
	ips     map[string]*ipState
	window  []time.Time // recent attempts, for the global limit
	strikes []time.Time // recent failed guesses, for the burn-all rule
}

// New loads the device list from path (missing is fine).
func New(path string) (*Manager, error) {
	m := &Manager{path: path, now: time.Now, devices: map[string]*record{}, ips: map[string]*ipState{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	var recs []*record
	if err := json.Unmarshal(b, &recs); err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	for _, r := range recs {
		m.devices[r.TokenHash] = r
	}
	return m, nil
}

// Start issues a pairing code valid for ttl (CodeTTL when zero). It is shown once; only its hash
// is kept.
func (m *Manager) Start(ttl time.Duration) (code string, expires time.Time, err error) {
	if ttl <= 0 || ttl > CodeTTL {
		ttl = CodeTTL
	}
	code, err = randomCode()
	if err != nil {
		return "", time.Time{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.pruneCodes(now)
	expires = now.Add(ttl)
	m.codes = append(m.codes, pending{hash: sha256.Sum256([]byte(code)), expires: expires})
	if len(m.codes) > maxPending { // keep the newest: an owner who asked twice wants the second
		m.codes = m.codes[len(m.codes)-maxPending:]
	}
	return code, expires, nil
}

// SeedHash registers an already-hashed code (hex SHA-256) valid for ttl. It is how a server that
// was provisioned remotely gets its first pairing: the provisioning tool keeps the code and hands
// the server only the hash, so reading the server's boot configuration does not reveal it. Same
// single use, same rate limits as any code.
func (m *Manager) SeedHash(hexHash string, ttl time.Duration) error {
	raw, err := hex.DecodeString(strings.TrimSpace(hexHash))
	if err != nil || len(raw) != sha256.Size {
		return errors.New("pairing seed must be a hex SHA-256")
	}
	var h [32]byte
	copy(h[:], raw)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.codes = append(m.codes, pending{hash: h, expires: m.now().Add(ttl), seeded: true})
	return nil
}

// HashCode is the form SeedHash expects.
func HashCode(code string) string {
	h := sha256.Sum256([]byte(normalize(code)))
	return hex.EncodeToString(h[:])
}

// Complete trades a code for a device token. ip identifies the caller for rate limiting. The token
// is returned once and never stored.
func (m *Manager) Complete(ip, code, deviceName string) (Device, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()

	if m.limited(ip, now) {
		return Device{}, "", ErrRateLimited
	}

	code = normalize(code)
	h := sha256.Sum256([]byte(code))
	idx := -1
	m.pruneCodes(now)
	for i, c := range m.codes {
		// Compare every entry so timing does not reveal which slot matched.
		if subtle.ConstantTimeCompare(c.hash[:], h[:]) == 1 {
			idx = i
		}
	}
	if idx < 0 || !lengthOK(len(code), m.codes[idx].seeded) {
		m.fail(ip, now)
		return Device{}, "", ErrInvalidCode
	}
	if len(m.devices) >= maxDevices {
		return Device{}, "", ErrTooMany // the code stays usable: nothing was guessed wrong
	}
	m.codes = append(m.codes[:idx], m.codes[idx+1:]...) // single use

	token, err := randomToken()
	if err != nil {
		return Device{}, "", err
	}
	id, err := randomID()
	if err != nil {
		return Device{}, "", err
	}
	th := tokenHash(token)
	rec := &record{Device: Device{ID: id, Name: cleanName(deviceName), Created: now.UTC()}, TokenHash: th}
	m.devices[th] = rec
	if err := m.saveLocked(); err != nil {
		delete(m.devices, th)
		return Device{}, "", err
	}
	delete(m.ips, ip)
	m.strikes = nil
	return rec.Device, token, nil
}

// Verify reports whether token belongs to a paired device and records that it was seen.
func (m *Manager) Verify(token string) (Device, bool) {
	if !strings.HasPrefix(token, TokenPrefix) {
		return Device{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// The map is keyed by the hash, so what is compared is a SHA-256 of the presented token:
	// timing reveals nothing about the token itself.
	rec, ok := m.devices[tokenHash(token)]
	if !ok {
		return Device{}, false
	}
	now := m.now()
	if now.Sub(rec.LastSeen) >= lastSeenEvery {
		rec.LastSeen = now.UTC()
		_ = m.saveLocked() // a failed bookkeeping write must not lock the owner out
	}
	return rec.Device, true
}

// List returns the paired devices, oldest first. It never includes tokens or their hashes.
func (m *Manager) List() []Device {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Device, 0, len(m.devices))
	for _, r := range m.devices {
		out = append(out, r.Device)
	}
	sortDevices(out)
	return out
}

// Revoke removes a device; its token stops working immediately.
func (m *Manager) Revoke(id string) (Device, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for h, r := range m.devices {
		if r.ID == id {
			delete(m.devices, h)
			if err := m.saveLocked(); err != nil {
				m.devices[h] = r
				return Device{}, err
			}
			return r.Device, nil
		}
	}
	return Device{}, ErrNotFound
}

// limited applies the global and per-address limits. A call that is refused here is not counted as
// a code guess.
func (m *Manager) limited(ip string, now time.Time) bool {
	cut := now.Add(-time.Minute)
	kept := m.window[:0]
	for _, t := range m.window {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	m.window = kept
	if len(m.window) >= globalPerMin {
		return true
	}
	m.window = append(m.window, now)

	if st, ok := m.ips[ip]; ok {
		if now.Before(st.blockedUntil) {
			return true
		}
		if now.Sub(st.lastFail) > ipForget {
			delete(m.ips, ip)
		}
	}
	return false
}

// fail records a wrong guess: it backs the address off exponentially and, past strikeLimit wrong
// guesses from anyone, burns every outstanding code.
func (m *Manager) fail(ip string, now time.Time) {
	st := m.ips[ip]
	if st == nil {
		if len(m.ips) > 10000 { // an attacker rotating addresses must not grow this without bound
			m.ips = map[string]*ipState{}
		}
		st = &ipState{}
		m.ips[ip] = st
	}
	st.failures++
	st.lastFail = now
	if st.failures >= ipFreeFailures {
		d := 30 * time.Second << uint(min(st.failures-ipFreeFailures, 10))
		if d > ipMaxBackoff {
			d = ipMaxBackoff
		}
		st.blockedUntil = now.Add(d)
	}

	cut := now.Add(-strikeWindow)
	kept := m.strikes[:0]
	for _, t := range m.strikes {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	m.strikes = append(kept, now)
	if len(m.strikes) >= strikeLimit {
		m.codes = nil
		m.strikes = nil
	}
}

// Pending is the number of unexpired codes outstanding.
func (m *Manager) Pending() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneCodes(m.now())
	return len(m.codes)
}

func (m *Manager) pruneCodes(now time.Time) {
	kept := m.codes[:0]
	for _, c := range m.codes {
		if now.Before(c.expires) {
			kept = append(kept, c)
		}
	}
	m.codes = kept
}

func (m *Manager) saveLocked() error {
	recs := make([]*record, 0, len(m.devices))
	for _, r := range m.devices {
		recs = append(recs, r)
	}
	b, err := json.MarshalIndent(recs, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.path), 0o700); err != nil {
		return err
	}
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.path)
}

func tokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// lengthOK reports whether a code of n characters may match: codeLen always, seededCodeLen too for
// a code that was seeded by hash.
func lengthOK(n int, seeded bool) bool {
	return n == codeLen || (seeded && n == seededCodeLen)
}

func normalize(code string) string {
	return strings.ToUpper(strings.NewReplacer(" ", "", "-", "").Replace(strings.TrimSpace(code)))
}

func cleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > maxNameLen {
		s = string(r[:maxNameLen])
	}
	if s == "" {
		s = "Phone"
	}
	return s
}

func randomCode() (string, error) {
	b := make([]byte, codeLen)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	out := make([]byte, codeLen)
	for i, v := range b {
		// 256 is not a multiple of 31: reject the top bytes so no character is likelier than another.
		for v >= 248 {
			var x [1]byte
			if _, err := rand.Read(x[:]); err != nil {
				return "", err
			}
			v = x[0]
		}
		out[i] = codeAlphabet[int(v)%len(codeAlphabet)]
	}
	return string(out), nil
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return TokenPrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

func randomID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func sortDevices(d []Device) {
	for i := 1; i < len(d); i++ {
		for j := i; j > 0 && d[j].Created.Before(d[j-1].Created); j-- {
			d[j], d[j-1] = d[j-1], d[j]
		}
	}
}
