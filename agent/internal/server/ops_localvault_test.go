package server

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeLocalVault writes a store in the format cli/internal/localvault produces.
func writeLocalVault(t *testing.T, secrets map[string]map[string]string) (store, key string) {
	t.Helper()
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	plain, _ := json.Marshal(map[string]any{"secrets": secrets})
	block, _ := aes.NewCipher(k)
	gcm, _ := cipher.NewGCM(block)
	nonce := make([]byte, gcm.NonceSize())
	_, _ = rand.Read(nonce)
	blob := gcm.Seal(append([]byte(opsLocalMagic), nonce...), nonce, plain, []byte(opsLocalMagic))
	dir := t.TempDir()
	store, key = filepath.Join(dir, "vault"), filepath.Join(dir, "key")
	if err := os.WriteFile(store, blob, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, []byte(hex.EncodeToString(k)), 0o400); err != nil {
		t.Fatal(err)
	}
	return store, key
}

func useLocalVault(t *testing.T, store, key string) {
	t.Setenv("BORDO_LOCAL_VAULT_STORE", store)
	t.Setenv("BORDO_LOCAL_VAULT_KEY", key)
	t.Setenv("SECRETS_BACKEND", "")
	t.Setenv("INFISICAL_PROJECT_ID", "")
	t.Setenv("INFISICAL_CLIENT_ID", "")
}

func TestSecretsReportsTheLocalStoreByNameOnly(t *testing.T) {
	store, key := writeLocalVault(t, map[string]map[string]string{
		"/shared":  {"BORDO_INTERNAL_TOKEN": opsLeakedValue, "BORDO_AGENT_TOKEN": opsLeakedValue},
		"/console": {"BORDO_CONSOLE_PASSWORD": opsLeakedValue},
		"/agent":   {"DEEPSEEK_API_KEY": opsLeakedValue},
	})
	useLocalVault(t, store, key)
	code, out, body := opsDo(t, "GET", "/ops/secrets", nil)
	if code != 200 || out["backend"] != "local" || out["configured"] != true || out["checked"] != true || out["error"] != nil {
		t.Fatalf("%d %v", code, out)
	}
	req, opt := presentMap(out["required"].([]any)), presentMap(out["optional"].([]any))
	if !req["BORDO_INTERNAL_TOKEN"] || !req["BORDO_AGENT_TOKEN"] || !req["BORDO_CONSOLE_PASSWORD"] {
		t.Errorf("required: %v", req)
	}
	if !opt["DEEPSEEK_API_KEY"] || opt["ANTHROPIC_API_KEY"] {
		t.Errorf("optional: %v", opt)
	}
	if strings.Contains(body, opsLeakedValue) {
		t.Fatalf("the response leaks a secret value: %s", body)
	}
}

func TestSecretsSaysWhenTheLocalStoreIsUnreadable(t *testing.T) {
	store, _ := writeLocalVault(t, map[string]map[string]string{"/shared": {"BORDO_AGENT_TOKEN": "x"}})
	_, wrongKey := writeLocalVault(t, nil)
	useLocalVault(t, store, wrongKey)
	_, out, _ := opsDo(t, "GET", "/ops/secrets", nil)
	if out["backend"] != "local" || out["configured"] != true || out["error"] == nil || out["checked"] == true {
		t.Fatalf("%v", out)
	}
}

func TestSecretsIgnoresAnEmptyLocalMount(t *testing.T) {
	// Compose mounts /dev/null when the local backend is not in use.
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	useLocalVault(t, empty, empty)
	_, out, _ := opsDo(t, "GET", "/ops/secrets", nil)
	if out["backend"] != "infisical" || out["configured"] != false {
		t.Fatalf("%v", out)
	}
}
