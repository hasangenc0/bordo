// Package vault keeps credentials for integrations (MCP header tokens, OAuth client secrets, access
// and refresh tokens) in one encrypted file.
//
// The file is AES-256-GCM encrypted with a key derived (HKDF-SHA256) from BORDO_TOKEN, the agent's
// service token. That token is delivered from the secret store at start and is not on disk, so the
// file alone is useless to someone who copies the data volume. The price: rotating BORDO_TOKEN makes
// the stored credentials unreadable (ErrUnreadable), and each integration must be signed in again.
package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	hkdfSalt = "bordo-vault-v1"
	hkdfInfo = "mcp-credentials"
	// magic prefixes the file and is bound into the ciphertext as additional data, so a file of
	// another format (or an older one) is rejected rather than misread.
	magic = "BVLT1"
)

var (
	// ErrNoKey means no secret was available to derive the key from, so nothing can be stored.
	ErrNoKey = errors.New("vault: no BORDO_TOKEN available to derive the encryption key")
	// ErrNotFound means there is no entry under that name.
	ErrNotFound = errors.New("vault: no such entry")
	// ErrUnreadable means the file exists but cannot be decrypted: the key changed, the file was
	// altered or it is truncated. Callers treat the credentials as missing and ask for sign-in again.
	ErrUnreadable = errors.New("vault: stored credentials cannot be read (the key changed or the file is damaged)")
)

// OAuthCreds is what an OAuth sign-in leaves behind for one MCP server.
type OAuthCreds struct {
	ClientID      string    `json:"client_id,omitempty"`
	ClientSecret  string    `json:"client_secret,omitempty"`
	AccessToken   string    `json:"access_token,omitempty"`
	RefreshToken  string    `json:"refresh_token,omitempty"`
	ExpiresAt     time.Time `json:"expires_at,omitempty"`
	TokenEndpoint string    `json:"token_endpoint,omitempty"`
	// TokenAuthMethod is how the client authenticates at the token endpoint: none, post or basic.
	TokenAuthMethod string   `json:"token_auth_method,omitempty"`
	Resource        string   `json:"resource,omitempty"`
	Scopes          []string `json:"scopes,omitempty"`
}

// Credential is everything stored for one integration.
type Credential struct {
	Headers map[string]string `json:"headers,omitempty"`
	OAuth   *OAuthCreds       `json:"oauth,omitempty"`
}

// Vault is the encrypted store. It is safe for concurrent use.
type Vault struct {
	path string
	aead cipher.AEAD
	mu   sync.Mutex
}

// Open prepares a vault at path, deriving its key from secret. The file is created on first write.
func Open(path, secret string) (*Vault, error) {
	if secret == "" {
		return nil, ErrNoKey
	}
	key, err := hkdf.Key(sha256.New, []byte(secret), []byte(hkdfSalt), hkdfInfo, 32)
	if err != nil {
		return nil, fmt.Errorf("vault: deriving key: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Vault{path: path, aead: aead}, nil
}

// Get returns a copy of the credential stored under name.
func (v *Vault) Get(name string) (*Credential, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	all, err := v.load()
	if err != nil {
		return nil, err
	}
	c, ok := all[name]
	if !ok {
		return nil, ErrNotFound
	}
	return clone(c), nil
}

// Put stores cred under name. If the existing file cannot be read (a rotated key), it is replaced:
// what it held is lost either way.
func (v *Vault) Put(name string, cred *Credential) error {
	if cred == nil {
		return errors.New("vault: nil credential")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	all, err := v.load()
	if err != nil && !errors.Is(err, ErrUnreadable) {
		return err
	}
	if all == nil {
		all = map[string]*Credential{}
	}
	all[name] = clone(cred)
	return v.save(all)
}

// Delete removes the entry; a missing entry is not an error.
func (v *Vault) Delete(name string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	all, err := v.load()
	if errors.Is(err, ErrUnreadable) {
		return nil // nothing of it is readable anyway
	}
	if err != nil {
		return err
	}
	if _, ok := all[name]; !ok {
		return nil
	}
	delete(all, name)
	return v.save(all)
}

// load decrypts the file. A missing file is an empty vault.
func (v *Vault) load() (map[string]*Credential, error) {
	raw, err := os.ReadFile(v.path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]*Credential{}, nil
	}
	if err != nil {
		return nil, err
	}
	ns := v.aead.NonceSize()
	if len(raw) < len(magic)+ns+v.aead.Overhead() || string(raw[:len(magic)]) != magic {
		return nil, ErrUnreadable
	}
	nonce := raw[len(magic) : len(magic)+ns]
	plain, err := v.aead.Open(nil, nonce, raw[len(magic)+ns:], []byte(magic))
	if err != nil {
		return nil, ErrUnreadable
	}
	var all map[string]*Credential
	if err := json.Unmarshal(plain, &all); err != nil {
		return nil, ErrUnreadable
	}
	if all == nil {
		all = map[string]*Credential{}
	}
	return all, nil
}

// save encrypts under a fresh random nonce and replaces the file atomically with mode 0600.
func (v *Vault) save(all map[string]*Credential) error {
	plain, err := json.Marshal(all)
	if err != nil {
		return err
	}
	nonce := make([]byte, v.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	out := append([]byte(magic), nonce...)
	out = v.aead.Seal(out, nonce, plain, []byte(magic))

	dir := filepath.Dir(v.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".vault-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	cleanup := func() { _ = os.Remove(name) }
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if _, err := tmp.Write(out); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(name, v.path); err != nil {
		cleanup()
		return err
	}
	return nil
}

func clone(c *Credential) *Credential {
	out := &Credential{}
	if c.Headers != nil {
		out.Headers = make(map[string]string, len(c.Headers))
		for k, v := range c.Headers {
			out.Headers[k] = v
		}
	}
	if c.OAuth != nil {
		o := *c.OAuth
		o.Scopes = append([]string(nil), c.OAuth.Scopes...)
		out.OAuth = &o
	}
	return out
}
