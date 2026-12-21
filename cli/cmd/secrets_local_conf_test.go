package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// bordo.conf may hold only non-secret settings, and mergeConf refuses any name that looks like one.
// The local backend's settings (which backend, where Compose finds the vault files) must get through.
func TestLocalBackendConfIsAcceptedInBordoConf(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bordo.conf")
	if err := mergeConf(path, localBackendConf()); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	for _, want := range []string{"SECRETS_BACKEND=local", "BORDO_VAULT_FILE=./secrets/vault.enc", "BORDO_VAULT_KEY_FILE=./secrets/vault.key", "BORDO_INFISICAL_CREDENTIAL_FILE=/dev/null"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("bordo.conf is missing %q:\n%s", want, data)
		}
	}
}

// Compose fails if a secret's file is missing, so the vault files default to /dev/null and an install
// that uses Infisical (including every install made before this backend existed) needs no new files.
func TestComposeSecretFilesDefaultToSomethingThatExists(t *testing.T) {
	for _, want := range []string{
		"file: ${BORDO_INFISICAL_CREDENTIAL_FILE:-./secrets/infisical_client_secret}",
		"file: ${BORDO_VAULT_FILE:-/dev/null}",
		"file: ${BORDO_VAULT_KEY_FILE:-/dev/null}",
	} {
		if !strings.Contains(string(composeYAML), want) {
			t.Errorf("compose is missing %q", want)
		}
	}
	if strings.Contains(string(composeYAML), "INFISICAL_PROJECT_ID:?") || strings.Contains(string(composeYAML), "INFISICAL_CLIENT_ID:?") {
		t.Error("Infisical settings must be optional: a local install has none")
	}
}
