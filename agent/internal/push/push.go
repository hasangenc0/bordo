// Package push sends a notification to the owner's phone through Apple's push service (APNs), so a
// long run that finishes while the app is closed does not go unnoticed. It uses token-based
// authentication: a .p8 key from the Apple Developer account, signed into a short-lived JWT.
package push

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"
)

const (
	prodHost    = "https://api.push.apple.com"
	sandboxHost = "https://api.sandbox.push.apple.com"
	// Apple wants a token refreshed at most every 20 minutes and at least hourly.
	tokenTTL   = 40 * time.Minute
	maxDevices = 10
)

var tokenRE = regexp.MustCompile(`^[0-9a-fA-F]{32,200}$`)

// Config is the APNs account. All four values are needed; Key is the PEM text of the .p8 file.
type Config struct {
	Key    string
	KeyID  string
	TeamID string
	Topic  string // the app's bundle id
}

// Device is one registered phone.
type Device struct {
	Token   string    `json:"token"`
	Sandbox bool      `json:"sandbox"` // a development build: its tokens only work on Apple's sandbox host
	Added   time.Time `json:"added"`
	// Mute lists notification kinds this phone does not want: "finished", "approval", "failed".
	Mute []string `json:"mute,omitempty"`
}

// Notification kinds.
const (
	KindFinished = "finished"
	KindApproval = "approval"
	KindFailed   = "failed"
	KindTest     = "test" // never muted: it exists to check that notifications work
)

func (d Device) wants(kind string) bool {
	for _, m := range d.Mute {
		if m == kind {
			return false
		}
	}
	return true
}

// Notifier stores devices and sends notifications. The zero value is unusable; use New.
type Notifier struct {
	cfg  Config
	key  *ecdsa.PrivateKey
	path string
	http *http.Client
	// hosts are overridable for tests.
	prod, sandbox string

	mu      sync.Mutex
	devices []Device
	jwt     string
	jwtAt   time.Time
}

// New loads the device list from path and parses the key. With an incomplete Config it still
// stores devices but Enabled reports false and Send does nothing.
func New(cfg Config, path string) (*Notifier, error) {
	n := &Notifier{cfg: cfg, path: path, prod: prodHost, sandbox: sandboxHost, http: &http.Client{Timeout: 15 * time.Second}}
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &n.devices)
	}
	if cfg.Key != "" {
		k, err := parseKey(cfg.Key)
		if err != nil {
			return n, fmt.Errorf("APNs key: %w", err)
		}
		n.key = k
	}
	return n, nil
}

// Enabled reports whether notifications can be sent.
func (n *Notifier) Enabled() bool {
	return n != nil && n.key != nil && n.cfg.KeyID != "" && n.cfg.TeamID != "" && n.cfg.Topic != ""
}

func parseKey(s string) (*ecdsa.PrivateKey, error) {
	blk, _ := pem.Decode([]byte(s))
	if blk == nil {
		return nil, errors.New("not PEM")
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, err
	}
	ec, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("not an EC key")
	}
	return ec, nil
}

// Register remembers a device token. The newest maxDevices are kept.
func (n *Notifier) Register(token string, sandbox bool, mute []string) error {
	if !tokenRE.MatchString(token) {
		return errors.New("invalid device token")
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	kept := n.devices[:0:0]
	for _, d := range n.devices {
		if d.Token != token {
			kept = append(kept, d)
		}
	}
	kept = append(kept, Device{Token: token, Sandbox: sandbox, Added: time.Now().UTC(), Mute: cleanKinds(mute)})
	if len(kept) > maxDevices {
		kept = kept[len(kept)-maxDevices:]
	}
	n.devices = kept
	return n.saveLocked()
}

// Unregister forgets a device token.
func (n *Notifier) Unregister(token string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	kept := n.devices[:0:0]
	for _, d := range n.devices {
		if d.Token != token {
			kept = append(kept, d)
		}
	}
	n.devices = kept
	return n.saveLocked()
}

// Count is the number of registered devices.
func (n *Notifier) Count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.devices)
}

func (n *Notifier) saveLocked() error {
	if n.path == "" {
		return nil
	}
	b, _ := json.Marshal(n.devices)
	if err := os.MkdirAll(filepath.Dir(n.path), 0o700); err != nil {
		return err
	}
	tmp := n.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, n.path)
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// bearer returns a signed JWT, reusing it while it is fresh.
func (n *Notifier) bearer() (string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.jwt != "" && time.Since(n.jwtAt) < tokenTTL {
		return n.jwt, nil
	}
	hdr, _ := json.Marshal(map[string]string{"alg": "ES256", "kid": n.cfg.KeyID})
	claims, _ := json.Marshal(map[string]any{"iss": n.cfg.TeamID, "iat": time.Now().Unix()})
	signing := b64(hdr) + "." + b64(claims)
	h := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, n.key, h[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64) // JWS wants r||s, 32 bytes each
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	n.jwt, n.jwtAt = signing+"."+b64(sig), time.Now()
	return n.jwt, nil
}

// Send notifies every registered device. Devices Apple says are gone are forgotten. It returns the
// number delivered and the first error, if any.
func (n *Notifier) Send(ctx context.Context, kind, title, body, threadID string) (int, error) {
	if !n.Enabled() {
		return 0, nil
	}
	n.mu.Lock()
	var devs []Device
	for _, d := range n.devices {
		if d.wants(kind) {
			devs = append(devs, d)
		}
	}
	n.mu.Unlock()
	if len(devs) == 0 {
		return 0, nil
	}
	tok, err := n.bearer()
	if err != nil {
		return 0, err
	}
	payload, _ := json.Marshal(map[string]any{"aps": map[string]any{
		"alert":     map[string]string{"title": title, "body": body},
		"sound":     "default",
		"thread-id": threadID,
	}})
	sent := 0
	var first error
	for _, d := range devs {
		host := n.prod
		if d.Sandbox {
			host = n.sandbox
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, host+"/3/device/"+d.Token, bytes.NewReader(payload))
		req.Header.Set("authorization", "bearer "+tok)
		req.Header.Set("apns-topic", n.cfg.Topic)
		req.Header.Set("apns-push-type", "alert")
		resp, err := n.http.Do(req)
		if err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		resp.Body.Close()
		switch {
		case resp.StatusCode == 200:
			sent++
		case resp.StatusCode == 410 || (resp.StatusCode == 400 && bytes.Contains(b, []byte("BadDeviceToken"))):
			_ = n.Unregister(d.Token)
		default:
			if first == nil {
				first = fmt.Errorf("apns %d: %s", resp.StatusCode, bytes.TrimSpace(b))
			}
		}
	}
	return sent, first
}

func cleanKinds(in []string) []string {
	var out []string
	for _, k := range in {
		if k == KindFinished || k == KindApproval || k == KindFailed {
			out = append(out, k)
		}
	}
	return out
}
