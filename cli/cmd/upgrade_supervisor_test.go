package cmd

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func bootServerDir(t *testing.T, conf string) string {
	t.Helper()
	dir := t.TempDir()
	if err := mergeConf(confPath(dir), map[string]string{"SECRETS_BACKEND": "local"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(confPath(dir), []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	s, _, err := openLocal(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	s.Set("/shared", "BORDO_AGENT_TOKEN", "agent-secret")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestUpgradeEnablesSupervisorOnBootServers(t *testing.T) {
	dir := bootServerDir(t, "# keep me\nSECRETS_BACKEND=local\nBORDO_PAIR_BOOTSTRAP_HASH=abc\nCOMPOSE_PROFILES=cloudflare\nAGENT_PORT=7402\n")
	var out bytes.Buffer
	if err := enableSupervisorForBootServer(dir, &out); err != nil {
		t.Fatal(err)
	}
	c, _ := readConf(confPath(dir))
	if c["COMPOSE_PROFILES"] != "cloudflare,supervisor" || c["AGENT_PORT"] != "7402" {
		t.Fatalf("conf: %v", c)
	}
	raw, _ := os.ReadFile(confPath(dir))
	if !strings.Contains(string(raw), "# keep me") {
		t.Errorf("comment lost:\n%s", raw)
	}
	if strings.Count(out.String(), "\n") != 1 || !strings.Contains(out.String(), "update helper") {
		t.Errorf("output: %q", out.String())
	}
	s, _, err := openLocal(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	tok, ok := s.Get("/shared", supervisorToken)
	if !ok || tok == "" {
		t.Fatal("supervisor token not created")
	}
	if v, _ := s.Get("/shared", "BORDO_AGENT_TOKEN"); v != "agent-secret" {
		t.Errorf("other secrets changed: %q", v)
	}

	// Idempotent: nothing printed, profile not duplicated, token kept.
	out.Reset()
	if err := enableSupervisorForBootServer(dir, &out); err != nil {
		t.Fatal(err)
	}
	c, _ = readConf(confPath(dir))
	if out.Len() != 0 || c["COMPOSE_PROFILES"] != "cloudflare,supervisor" {
		t.Errorf("second run changed things: %q %v", out.String(), c)
	}
	s, _, _ = openLocal(dir, false)
	if again, _ := s.Get("/shared", supervisorToken); again != tok {
		t.Error("token rotated on a second run")
	}
}

func TestUpgradeEnablesSupervisorWithNoProfiles(t *testing.T) {
	dir := bootServerDir(t, "SECRETS_BACKEND=local\nBORDO_PAIR_BOOTSTRAP_HASH=abc\n")
	if err := enableSupervisorForBootServer(dir, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if c, _ := readConf(confPath(dir)); c["COMPOSE_PROFILES"] != "supervisor" {
		t.Fatalf("%v", c)
	}
}

func TestUpgradeLeavesClassicInstallsAlone(t *testing.T) {
	for name, conf := range map[string]string{
		"infisical":         "SECRETS_BACKEND=infisical\nINFISICAL_PROJECT_ID=p\nBORDO_PAIR_BOOTSTRAP_HASH=abc\n",
		"local, no pairing": "SECRETS_BACKEND=local\nCOMPOSE_PROFILES=cloudflare\n",
		"nothing":           "AGENT_PORT=7402\n",
	} {
		dir := t.TempDir()
		if err := os.WriteFile(confPath(dir), []byte(conf), 0o644); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := enableSupervisorForBootServer(dir, &out); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, _ := os.ReadFile(confPath(dir))
		if string(got) != conf || out.Len() != 0 {
			t.Errorf("%s: touched:\n%s\n%q", name, got, out.String())
		}
		if _, err := os.Stat(dir + "/secrets"); err == nil {
			t.Errorf("%s: created a secrets store", name)
		}
	}
	// A missing bordo.conf (hand-managed directory) is not an error either.
	if err := enableSupervisorForBootServer(t.TempDir(), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
}
