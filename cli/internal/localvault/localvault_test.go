package localvault

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newKey(t *testing.T) []byte {
	t.Helper()
	k, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestRoundtripAndFileModes(t *testing.T) {
	dir := t.TempDir()
	sp, kp := Paths(dir)
	key := newKey(t)
	if err := WriteKey(kp, key); err != nil {
		t.Fatal(err)
	}
	s, err := Open(sp, key)
	if err != nil {
		t.Fatal(err)
	}
	s.Set("/shared", "BORDO_INTERNAL_TOKEN", "tok-secret-value")
	s.Set("/agent", "ANTHROPIC_API_KEY", "sk-ant-xyz")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(sp)
	if bytes.Contains(raw, []byte("tok-secret-value")) || bytes.Contains(raw, []byte("BORDO_INTERNAL_TOKEN")) {
		t.Fatal("the store file holds plaintext")
	}
	for p, want := range map[string]os.FileMode{sp: 0o600, kp: 0o400, filepath.Dir(sp): 0o700} {
		st, err := os.Stat(p)
		if err != nil || st.Mode().Perm() != want {
			t.Errorf("%s: mode %v err %v, want %v", p, st.Mode().Perm(), err, want)
		}
	}
	rk, err := ReadKey(kp)
	if err != nil || !bytes.Equal(rk, key) {
		t.Fatalf("key roundtrip: %v", err)
	}
	again, err := Open(sp, rk)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := again.Get("/shared", "BORDO_INTERNAL_TOKEN"); !ok || v != "tok-secret-value" {
		t.Fatalf("got %q %v", v, ok)
	}
	if got := again.Names("/agent"); len(got) != 1 || got[0] != "ANTHROPIC_API_KEY" {
		t.Fatalf("names: %v", got)
	}
	if _, ok := again.Get("/agent", "NOPE"); ok {
		t.Fatal("found a secret that was never stored")
	}
}

func TestOpenMissingFileIsEmpty(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "none"), newKey(t))
	if err != nil || len(s.Names("/shared")) != 0 {
		t.Fatalf("%v", err)
	}
}

func saved(t *testing.T) (path string, key []byte) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "secrets", StoreFile)
	key = newKey(t)
	s, _ := Open(path, key)
	s.Set("/shared", "A", "value-a")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	return path, key
}

func TestTamperIsDetected(t *testing.T) {
	path, key := saved(t)
	raw, _ := os.ReadFile(path)
	for _, i := range []int{0, len(magic) + 1, len(raw) / 2, len(raw) - 1} {
		bad := append([]byte(nil), raw...)
		bad[i] ^= 0x01
		if err := os.WriteFile(path, bad, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(path, key); !errors.Is(err, ErrUnreadable) {
			t.Errorf("flip at %d: %v", i, err)
		}
	}
	if err := os.WriteFile(path, raw[:len(raw)-5], 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, key); !errors.Is(err, ErrUnreadable) {
		t.Errorf("truncated: %v", err)
	}
}

func TestWrongKeyFails(t *testing.T) {
	path, _ := saved(t)
	if _, err := Open(path, newKey(t)); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("%v", err)
	}
	if _, err := Open(path, []byte("short")); err == nil {
		t.Fatal("a short key was accepted")
	}
}

func TestSaveReplacesAtomicallyAndLeavesNoTemp(t *testing.T) {
	path, key := saved(t)
	before, _ := os.ReadFile(path)
	s, _ := Open(path, key)
	s.Set("/shared", "B", "value-b")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(path)
	if bytes.Equal(before, after) {
		t.Fatal("the file did not change")
	}
	ents, _ := os.ReadDir(filepath.Dir(path))
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}
	// Same plaintext, fresh nonce: two saves never produce the same ciphertext.
	s2, _ := Open(path, key)
	_ = s2.Save()
	third, _ := os.ReadFile(path)
	if bytes.Equal(after, third) {
		t.Fatal("nonce reused")
	}
}

func TestWriteKeyReplacesReadOnlyKeyAndRejectsBadInput(t *testing.T) {
	kp := filepath.Join(t.TempDir(), "secrets", KeyFile)
	if err := WriteKey(kp, newKey(t)); err != nil {
		t.Fatal(err)
	}
	if err := WriteKey(kp, newKey(t)); err != nil {
		t.Fatalf("a 0400 key could not be replaced: %v", err)
	}
	if err := WriteKey(kp, []byte("x")); err == nil {
		t.Fatal("short key accepted")
	}
	if err := os.Chmod(kp, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kp, []byte("zz"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadKey(kp); err == nil {
		t.Fatal("garbage key accepted")
	}
}
