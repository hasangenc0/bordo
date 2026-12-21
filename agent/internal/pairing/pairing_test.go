package pairing

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newMgr(t *testing.T) (*Manager, *clock, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "devices.json")
	m, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{t: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
	m.now = c.now
	return m, c, path
}

func TestCodeShape(t *testing.T) {
	m, _, _ := newMgr(t)
	code, _, err := m.Start(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(code) != 8 {
		t.Fatalf("code %q is not 8 chars", code)
	}
	for _, r := range code {
		if !strings.ContainsRune(codeAlphabet, r) {
			t.Fatalf("code %q has %q outside the alphabet", code, r)
		}
	}
}

func TestCodeSingleUse(t *testing.T) {
	m, _, _ := newMgr(t)
	code, _, _ := m.Start(0)
	dev, tok, err := m.Complete("1.1.1.1", code, "Hasan's iPhone")
	if err != nil {
		t.Fatal(err)
	}
	if dev.Name != "Hasan's iPhone" || !strings.HasPrefix(tok, TokenPrefix) {
		t.Fatalf("unexpected result %+v %q", dev, tok)
	}
	if _, _, err := m.Complete("1.1.1.1", code, "again"); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("second use: want ErrInvalidCode, got %v", err)
	}
}

func TestCodeIsCaseAndSeparatorTolerant(t *testing.T) {
	m, _, _ := newMgr(t)
	code, _, _ := m.Start(0)
	typed := strings.ToLower(code[:4]) + "-" + code[4:]
	if _, _, err := m.Complete("1.1.1.1", typed, "x"); err != nil {
		t.Fatalf("typed code rejected: %v", err)
	}
}

func TestCodeExpiry(t *testing.T) {
	m, c, _ := newMgr(t)
	code, _, _ := m.Start(0)
	c.t = c.t.Add(CodeTTL + time.Second)
	if _, _, err := m.Complete("1.1.1.1", code, "x"); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("expired code: got %v", err)
	}
}

func TestTTLCannotExceedDefault(t *testing.T) {
	m, c, _ := newMgr(t)
	_, exp, _ := m.Start(24 * time.Hour)
	if exp.Sub(c.t) != CodeTTL {
		t.Fatalf("ttl %v", exp.Sub(c.t))
	}
}

func TestPerIPBackoff(t *testing.T) {
	m, c, _ := newMgr(t)
	code, _, _ := m.Start(0)
	for i := 0; i < ipFreeFailures; i++ {
		if _, _, err := m.Complete("9.9.9.9", "WRONGWRG", "x"); !errors.Is(err, ErrInvalidCode) {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	// Blocked now: even the right code is refused from that address,
	if _, _, err := m.Complete("9.9.9.9", code, "x"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("want rate limited, got %v", err)
	}
	// another address is unaffected,
	if _, _, err := m.Complete("2.2.2.2", code, "x"); err != nil {
		t.Fatalf("other address: %v", err)
	}
	// and the blocked one is free again after the backoff.
	c.t = c.t.Add(31 * time.Second)
	if _, _, err := m.Complete("9.9.9.9", "WRONGWRG", "x"); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("after backoff: %v", err)
	}
}

func TestBackoffGrows(t *testing.T) {
	m, c, _ := newMgr(t)
	for i := 0; i < ipFreeFailures; i++ {
		m.Complete("9.9.9.9", "WRONGWRG", "x")
	}
	c.t = c.t.Add(31 * time.Second)
	m.Complete("9.9.9.9", "WRONGWRG", "x") // 4th failure: 60s wait
	c.t = c.t.Add(31 * time.Second)
	if _, _, err := m.Complete("9.9.9.9", "WRONGWRG", "x"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("second backoff should still hold at 31s: %v", err)
	}
}

func TestGlobalLimit(t *testing.T) {
	m, c, _ := newMgr(t)
	var limited bool
	for i := 0; i < globalPerMin+5; i++ {
		// Distinct addresses, so only the global limit can stop them.
		if _, _, err := m.Complete(fmt.Sprintf("10.0.0.%d", i), "WRONGWRG", "x"); errors.Is(err, ErrRateLimited) {
			limited = true
		}
	}
	if !limited {
		t.Fatal("global limit never engaged")
	}
	c.t = c.t.Add(61 * time.Second)
	if _, _, err := m.Complete("fresh", "WRONGWRG", "x"); errors.Is(err, ErrRateLimited) {
		t.Fatal("global window should have rolled over")
	}
}

func TestSustainedGuessingBurnsCodes(t *testing.T) {
	m, c, _ := newMgr(t)
	code, _, _ := m.Start(0)
	for i := 0; i < strikeLimit; i++ {
		c.t = c.t.Add(10 * time.Second) // spread out so only the strike rule can act
		m.Complete(fmt.Sprintf("ip-%d", i), "WRONGWRG", "x")
	}
	if m.Pending() != 0 {
		t.Fatal("codes survived a guessing run")
	}
	if _, _, err := m.Complete("clean", code, "x"); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("burned code accepted: %v", err)
	}
}

func TestTokenHashedAtRest(t *testing.T) {
	m, _, path := newMgr(t)
	code, _, _ := m.Start(0)
	_, tok, err := m.Complete("1.1.1.1", code, "p")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if strings.Contains(string(b), tok) || strings.Contains(string(b), strings.TrimPrefix(tok, TokenPrefix)) {
		t.Fatal("device token is stored in clear")
	}
	if !strings.Contains(string(b), tokenHash(tok)) {
		t.Fatal("token hash not stored")
	}
	if strings.Contains(string(b), code) {
		t.Fatal("pairing code written to disk")
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("devices file mode %v", fi.Mode().Perm())
	}
	m2, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := m2.Verify(tok); !ok {
		t.Fatal("token not recognised after reload")
	}
}

func TestVerifyAndRevoke(t *testing.T) {
	m, c, _ := newMgr(t)
	code, _, _ := m.Start(0)
	dev, tok, _ := m.Complete("1.1.1.1", code, "p")
	if _, ok := m.Verify(tok); !ok {
		t.Fatal("valid token rejected")
	}
	if _, ok := m.Verify(tok + "x"); ok {
		t.Fatal("altered token accepted")
	}
	if _, ok := m.Verify("not-a-device-token"); ok {
		t.Fatal("garbage accepted")
	}
	c.t = c.t.Add(2 * time.Minute)
	m.Verify(tok)
	if l := m.List(); l[0].LastSeen.IsZero() {
		t.Fatal("last seen not recorded")
	}
	if _, err := m.Revoke(dev.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.Verify(tok); ok {
		t.Fatal("revoked token still works")
	}
	if _, err := m.Revoke(dev.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second revoke: %v", err)
	}
}

func TestListNeverLeaksTokens(t *testing.T) {
	m, _, _ := newMgr(t)
	code, _, _ := m.Start(0)
	_, tok, _ := m.Complete("1.1.1.1", code, "p")
	for _, d := range m.List() {
		s := fmt.Sprintf("%+v", d)
		if strings.Contains(s, tok) || strings.Contains(s, tokenHash(tok)) {
			t.Fatal("list leaks token material")
		}
	}
}

func TestSeedHash(t *testing.T) {
	m, _, _ := newMgr(t)
	if err := m.SeedHash("zz", time.Hour); err == nil {
		t.Fatal("bad hash accepted")
	}
	if err := m.SeedHash(HashCode("ABCD2345"), 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.Complete("1.1.1.1", "abcd-2345", "p"); err != nil {
		t.Fatalf("seeded code: %v", err)
	}
	if _, _, err := m.Complete("1.1.1.1", "ABCD2345", "p"); !errors.Is(err, ErrInvalidCode) {
		t.Fatal("seeded code reusable")
	}
}

func TestDeviceCapKeepsCode(t *testing.T) {
	m, _, _ := newMgr(t)
	for i := 0; i < maxDevices; i++ {
		code, _, _ := m.Start(0)
		if _, _, err := m.Complete(fmt.Sprintf("ip%d", i), code, "p"); err != nil {
			t.Fatal(err)
		}
	}
	code, _, _ := m.Start(0)
	if _, _, err := m.Complete("x", code, "p"); !errors.Is(err, ErrTooMany) {
		t.Fatalf("want ErrTooMany, got %v", err)
	}
}

func TestNameCleaned(t *testing.T) {
	if got := cleanName("  a\nb\x00 "); got != "ab" {
		t.Fatalf("got %q", got)
	}
	if got := cleanName(""); got != "Phone" {
		t.Fatalf("got %q", got)
	}
	if got := cleanName(strings.Repeat("x", 200)); len(got) != maxNameLen {
		t.Fatalf("len %d", len(got))
	}
}

func TestSeededSixteenCharCode(t *testing.T) {
	const code = "ABCDEFGHJKMNPQRS" // 16 characters of the code alphabet
	m, _, _ := newMgr(t)
	if err := m.SeedHash(HashCode(code), 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	// A wrong guess of the right shape fails and does not burn the seeded code.
	if _, _, err := m.Complete("1.1.1.1", "ABCDEFGHJKMNPQRT", "p"); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("wrong code: %v", err)
	}
	// Dashes and case are ignored, as for any code.
	if _, tok, err := m.Complete("1.1.1.1", "abcd-efgh-jkmn-pqrs", "phone"); err != nil || tok == "" {
		t.Fatalf("seeded 16-char code: %v", err)
	}
	// Single use: burned after the successful pairing.
	if _, _, err := m.Complete("1.1.1.1", code, "p"); !errors.Is(err, ErrInvalidCode) {
		t.Fatal("seeded code reusable after pairing")
	}
}

func TestSixteenCharCodeNeedsSeed(t *testing.T) {
	// A code from Start is codeLen long, and a 16-character string never matches it, even if its
	// hash were somehow registered unseeded.
	m, _, _ := newMgr(t)
	const long = "ABCDEFGHJKMNPQRS"
	m.mu.Lock()
	m.codes = append(m.codes, pending{hash: sha256.Sum256([]byte(long)), expires: m.now().Add(time.Hour)})
	m.mu.Unlock()
	if _, _, err := m.Complete("1.1.1.1", long, "p"); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("unseeded long code accepted: %v", err)
	}
}
