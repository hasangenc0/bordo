package vault

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func open(t *testing.T, secret string) (*Vault, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "vault.enc")
	v, err := Open(p, secret)
	if err != nil {
		t.Fatal(err)
	}
	return v, p
}

func sample() *Credential {
	return &Credential{
		Headers: map[string]string{"Authorization": "Bearer HEADER-SECRET-123"},
		OAuth: &OAuthCreds{
			ClientID: "client-abc", ClientSecret: "CLIENT-SECRET-456", AccessToken: "ACCESS-TOKEN-789",
			RefreshToken: "REFRESH-TOKEN-012", ExpiresAt: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC),
			TokenEndpoint: "https://as.example/token", Resource: "https://mcp.example/mcp", Scopes: []string{"a", "b"},
		},
	}
}

func TestRoundTripAndNothingInPlaintext(t *testing.T) {
	v, p := open(t, "service-token-value-0123456789abcdef")
	if err := v.Put("gh", sample()); err != nil {
		t.Fatal(err)
	}
	got, err := v.Get("gh")
	if err != nil {
		t.Fatal(err)
	}
	if got.Headers["Authorization"] != "Bearer HEADER-SECRET-123" || got.OAuth.RefreshToken != "REFRESH-TOKEN-012" ||
		!got.OAuth.ExpiresAt.Equal(sample().OAuth.ExpiresAt) || len(got.OAuth.Scopes) != 2 {
		t.Fatalf("round trip lost data: %+v", got)
	}
	raw, _ := os.ReadFile(p)
	for _, s := range []string{"HEADER-SECRET-123", "CLIENT-SECRET-456", "ACCESS-TOKEN-789", "REFRESH-TOKEN-012", "client-abc", "as.example"} {
		if bytes.Contains(raw, []byte(s)) {
			t.Fatalf("%q is in the file in plaintext", s)
		}
	}
	st, _ := os.Stat(p)
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}
}

func TestGetReturnsACopy(t *testing.T) {
	v, _ := open(t, "k")
	_ = v.Put("a", sample())
	c, _ := v.Get("a")
	c.Headers["Authorization"] = "changed"
	c.OAuth.Scopes[0] = "changed"
	again, _ := v.Get("a")
	if again.Headers["Authorization"] == "changed" || again.OAuth.Scopes[0] == "changed" {
		t.Fatal("Get must not hand out the stored value")
	}
}

func TestNotFoundAndDelete(t *testing.T) {
	v, _ := open(t, "k")
	if _, err := v.Get("x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("%v", err)
	}
	_ = v.Put("x", sample())
	_ = v.Put("y", sample())
	if err := v.Delete("x"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Get("x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("x survived: %v", err)
	}
	if _, err := v.Get("y"); err != nil {
		t.Fatalf("y lost: %v", err)
	}
	if err := v.Delete("never"); err != nil {
		t.Fatalf("deleting a missing entry: %v", err)
	}
}

func TestWrongKeyIsUnreadableNotACrash(t *testing.T) {
	v, p := open(t, "old-token")
	_ = v.Put("a", sample())
	rotated, _ := Open(p, "new-token")
	if _, err := rotated.Get("a"); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("want ErrUnreadable, got %v", err)
	}
	// Writing after a rotation starts a fresh file instead of failing for good.
	if err := rotated.Put("b", sample()); err != nil {
		t.Fatalf("put after rotation: %v", err)
	}
	if _, err := rotated.Get("b"); err != nil {
		t.Fatal(err)
	}
	if _, err := rotated.Get("a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old entry should be gone: %v", err)
	}
}

func TestTamperTruncateAndForeignFilesAreUnreadable(t *testing.T) {
	v, p := open(t, "k")
	_ = v.Put("a", sample())
	orig, _ := os.ReadFile(p)

	for name, mutate := range map[string]func([]byte) []byte{
		"flip ciphertext": func(b []byte) []byte { c := append([]byte(nil), b...); c[len(c)-3] ^= 0xff; return c },
		"flip nonce":      func(b []byte) []byte { c := append([]byte(nil), b...); c[len(magic)+1] ^= 0x01; return c },
		"truncate":        func(b []byte) []byte { return b[:len(b)/2] },
		"empty":           func([]byte) []byte { return nil },
		"wrong magic":     func(b []byte) []byte { c := append([]byte(nil), b...); c[0] = 'X'; return c },
		"plain json":      func([]byte) []byte { return []byte(`{"a":{"headers":{"x":"y"}}}`) },
	} {
		if err := os.WriteFile(p, mutate(orig), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := v.Get("a"); !errors.Is(err, ErrUnreadable) {
			t.Errorf("%s: want ErrUnreadable, got %v", name, err)
		}
	}
}

func TestNoKeyRefuses(t *testing.T) {
	if _, err := Open(filepath.Join(t.TempDir(), "v"), ""); !errors.Is(err, ErrNoKey) {
		t.Fatalf("%v", err)
	}
}

func TestEveryWriteUsesAFreshNonce(t *testing.T) {
	v, p := open(t, "k")
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		_ = v.Put("a", &Credential{Headers: map[string]string{"n": fmt.Sprint(i)}})
		raw, _ := os.ReadFile(p)
		n := string(raw[len(magic) : len(magic)+v.aead.NonceSize()])
		if seen[n] {
			t.Fatal("a nonce was reused")
		}
		seen[n] = true
	}
}

func TestConcurrentWritersKeepEveryEntry(t *testing.T) {
	v, _ := open(t, "k")
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := v.Put(fmt.Sprintf("s%d", i), sample()); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	for i := 0; i < 20; i++ {
		if _, err := v.Get(fmt.Sprintf("s%d", i)); err != nil {
			t.Fatalf("s%d: %v", i, err)
		}
	}
}

func TestKeyDependsOnSecret(t *testing.T) {
	a, _ := Open(filepath.Join(t.TempDir(), "a"), "same")
	b, _ := Open(filepath.Join(t.TempDir(), "b"), "same")
	n := make([]byte, a.aead.NonceSize())
	if !bytes.Equal(a.aead.Seal(nil, n, []byte("x"), nil), b.aead.Seal(nil, n, []byte("x"), nil)) {
		t.Fatal("same secret must derive the same key")
	}
	c, _ := Open(filepath.Join(t.TempDir(), "c"), "other")
	if bytes.Equal(a.aead.Seal(nil, n, []byte("x"), nil), c.aead.Seal(nil, n, []byte("x"), nil)) {
		t.Fatal("different secrets must derive different keys")
	}
}
