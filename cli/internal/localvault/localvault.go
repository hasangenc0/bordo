// Package localvault is Bordo's zero-account secrets store: one AES-256-GCM encrypted file on the
// host, opened with a random master key kept in a separate root-only file next to it.
//
// It exists so a fresh install needs no external account (Infisical stays an optional backend for
// teams). The honest limit is the same as the Infisical bootstrap secret: whoever is root on the
// host can read the key file and so the store. What it buys is secrets that are never plaintext in
// backups of the store file, in the Compose file, in 'docker inspect' or in shell history.
//
// File format: "BVLT2" | 12-byte nonce | AES-GCM(JSON). The magic is bound in as additional data, so
// a file of another format or version is rejected instead of misread, and any change to the bytes
// (or the wrong key) fails authentication.
package localvault

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	magic = "BVLT2"
	// KeyBytes is the master key size (AES-256).
	KeyBytes = 32

	// StoreFile and KeyFile are the names inside <deploy dir>/secrets.
	StoreFile = "vault.enc"
	KeyFile   = "vault.key"
)

var (
	// ErrUnreadable means the store exists but cannot be opened: wrong key, altered or truncated.
	ErrUnreadable = errors.New("the secrets store cannot be read (wrong key, or the file was changed or damaged)")
	// ErrNoKey means the store exists but its key file does not. A new key must never be generated
	// then: it would silently orphan every secret already stored.
	ErrNoKey = errors.New("the secrets store exists but its key file is missing")
)

// Paths returns the store and key file locations for a deploy directory.
func Paths(dir string) (store, key string) {
	return filepath.Join(dir, "secrets", StoreFile), filepath.Join(dir, "secrets", KeyFile)
}

// GenerateKey returns a fresh random master key.
func GenerateKey() ([]byte, error) {
	k := make([]byte, KeyBytes)
	if _, err := rand.Read(k); err != nil {
		return nil, fmt.Errorf("generating the master key: %w", err)
	}
	return k, nil
}

// WriteKey stores a master key as hex in a 0400 file inside a 0700 directory, atomically.
func WriteKey(path string, key []byte) error {
	if len(key) != KeyBytes {
		return fmt.Errorf("the master key must be %d bytes", KeyBytes)
	}
	if err := ensureDir(filepath.Dir(path)); err != nil {
		return err
	}
	return writeAtomic(path, []byte(hex.EncodeToString(key)), 0o400)
}

// ReadKey loads a master key written by WriteKey.
func ReadKey(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(data)))
	if err != nil || len(key) != KeyBytes {
		return nil, fmt.Errorf("%s is not a valid master key", path)
	}
	return key, nil
}

// Store is the decrypted content of the file. Secrets are grouped by folder ("/shared") with the
// same names and paths as the Infisical backend, so the two are interchangeable.
type Store struct {
	path string
	key  []byte
	data map[string]map[string]string
}

type payload struct {
	Secrets map[string]map[string]string `json:"secrets"`
}

// Open loads the store, or returns an empty one when the file does not exist yet.
func Open(path string, key []byte) (*Store, error) {
	if len(key) != KeyBytes {
		return nil, fmt.Errorf("the master key must be %d bytes", KeyBytes)
	}
	s := &Store{path: path, key: key, data: map[string]map[string]string{}}
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	plain, err := decrypt(key, raw)
	if err != nil {
		return nil, err
	}
	var p payload
	if err := json.Unmarshal(plain, &p); err != nil {
		return nil, ErrUnreadable
	}
	if p.Secrets != nil {
		s.data = p.Secrets
	}
	return s, nil
}

// Get returns one secret.
func (s *Store) Get(folder, name string) (string, bool) {
	v, ok := s.data[folder][name]
	return v, ok
}

// Set stores or replaces a secret in memory; call Save to persist it.
func (s *Store) Set(folder, name, value string) {
	if s.data[folder] == nil {
		s.data[folder] = map[string]string{}
	}
	s.data[folder][name] = value
}

// Names lists the secret names in a folder, sorted. Never values.
func (s *Store) Names(folder string) []string {
	out := make([]string, 0, len(s.data[folder]))
	for n := range s.data[folder] {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Save encrypts the store under a fresh nonce and replaces the file atomically with mode 0600.
func (s *Store) Save() error {
	plain, err := json.Marshal(payload{Secrets: s.data})
	if err != nil {
		return err
	}
	blob, err := encrypt(s.key, plain)
	if err != nil {
		return err
	}
	if err := ensureDir(filepath.Dir(s.path)); err != nil {
		return err
	}
	return writeAtomic(s.path, blob, 0o600)
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func encrypt(key, plain []byte) ([]byte, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := append([]byte(magic), nonce...)
	return gcm.Seal(out, nonce, plain, []byte(magic)), nil
}

func decrypt(key, blob []byte) ([]byte, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	head := len(magic) + gcm.NonceSize()
	if len(blob) < head+gcm.Overhead() || !bytes.HasPrefix(blob, []byte(magic)) {
		return nil, ErrUnreadable
	}
	nonce := blob[len(magic):head]
	plain, err := gcm.Open(nil, nonce, blob[head:], []byte(magic))
	if err != nil {
		return nil, ErrUnreadable
	}
	return plain, nil
}

func ensureDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}

// writeAtomic writes to a temp file in the same directory, syncs it, sets the mode and renames it
// over path: a reader never sees a partial file, and a 0400 target can still be replaced.
func writeAtomic(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-"+filepath.Base(path)+"-")
	if err != nil {
		return err
	}
	name := tmp.Name()
	fail := func(err error) error {
		tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Chmod(name, mode); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}
