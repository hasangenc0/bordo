package server

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
)

// The local secret store (see cli/internal/localvault, which owns the format) is one AES-256-GCM
// file plus a hex key file, both mounted read-only into this container as Compose secrets. The
// agent only needs to know which secret names exist, never the values, so this reader returns names
// alone. The format is "BVLT2" | 12-byte nonce | AES-GCM(JSON), with the magic bound in as AAD.

const (
	opsLocalMagic     = "BVLT2"
	opsLocalStoreFile = "/run/secrets/bordo_vault"
	opsLocalKeyFile   = "/run/secrets/bordo_vault_key"
)

var errOpsLocalUnreadable = errors.New("the local secret store cannot be read")

// opsLocalNames returns folder -> set of secret names. present is false when no store is mounted
// (Compose mounts /dev/null, an empty file, when the local backend is not in use).
func opsLocalNames(storePath, keyPath string) (names map[string]map[string]bool, present bool, err error) {
	raw, rerr := os.ReadFile(storePath)
	if rerr != nil || len(raw) == 0 {
		return nil, false, nil
	}
	keyHex, kerr := os.ReadFile(keyPath)
	if kerr != nil {
		return nil, true, errOpsLocalUnreadable
	}
	key, derr := hex.DecodeString(strings.TrimSpace(string(keyHex)))
	if derr != nil || len(key) != 32 {
		return nil, true, errOpsLocalUnreadable
	}
	block, berr := aes.NewCipher(key)
	if berr != nil {
		return nil, true, errOpsLocalUnreadable
	}
	gcm, gerr := cipher.NewGCM(block)
	if gerr != nil {
		return nil, true, errOpsLocalUnreadable
	}
	head := len(opsLocalMagic) + gcm.NonceSize()
	if len(raw) < head+gcm.Overhead() || !bytes.HasPrefix(raw, []byte(opsLocalMagic)) {
		return nil, true, errOpsLocalUnreadable
	}
	plain, oerr := gcm.Open(nil, raw[len(opsLocalMagic):head], raw[head:], []byte(opsLocalMagic))
	if oerr != nil {
		return nil, true, errOpsLocalUnreadable
	}
	var p struct {
		Secrets map[string]map[string]string `json:"secrets"`
	}
	if json.Unmarshal(plain, &p) != nil {
		return nil, true, errOpsLocalUnreadable
	}
	out := map[string]map[string]bool{}
	for folder, m := range p.Secrets {
		out[folder] = map[string]bool{}
		for n := range m {
			out[folder][n] = true
		}
	}
	return out, true, nil
}
