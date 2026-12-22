package cmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestScrubBootTraces(t *testing.T) {
	root := t.TempDir()
	loc := traceLocations{cloudDir: filepath.Join(root, "cloud"), runDir: filepath.Join(root, "run")}
	inst := filepath.Join(loc.cloudDir, "instances", "i-123")
	for _, n := range cloudInitCopies {
		write(t, filepath.Join(inst, n), "secret user data")
	}
	write(t, filepath.Join(inst, "scripts", "runcmd"), "x")
	write(t, filepath.Join(inst, "sem", "config_write_files"), "keep") // not boot data: left alone
	write(t, filepath.Join(loc.runDir, "instance-data-sensitive.json"), "userdata")
	outside := filepath.Join(root, "outside")
	write(t, outside, "must survive")
	if err := os.Symlink(outside, filepath.Join(inst, "vendor-data.txt.x")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(loc.cloudDir, "instances", "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(inst, "obj.pkl.link")); err != nil {
		t.Fatal(err)
	}
	// A symlinked copy must not be followed.
	_ = os.Remove(filepath.Join(inst, "user-data.txt"))
	if err := os.Symlink(outside, filepath.Join(inst, "user-data.txt")); err != nil {
		t.Fatal(err)
	}

	raw := `{"version":1,"tunnel_token":"tunnel-secret-aaaaaaaaaaaa"}`
	b64 := base64.StdEncoding.EncodeToString([]byte(raw))
	log := filepath.Join(root, "cloud-init.log")
	write(t, log, "a tunnel-secret-aaaaaaaaaaaa b\ncontent: "+b64+"\nunrelated line\n")
	loc.logs = []string{log, filepath.Join(root, "missing.log")}

	needles := bootNeedles([]string{"tunnel-secret-aaaaaaaaaaaa", "short"}, []byte(raw))
	if err := scrubBootTraces(loc, needles); err != nil {
		t.Fatal(err)
	}
	for _, n := range cloudInitCopies {
		if n == "user-data.txt" {
			continue
		}
		if _, err := os.Stat(filepath.Join(inst, n)); !os.IsNotExist(err) {
			t.Errorf("%s still there", n)
		}
	}
	if _, err := os.Stat(filepath.Join(inst, "scripts", "runcmd")); !os.IsNotExist(err) {
		t.Error("script copy still there")
	}
	if _, err := os.Stat(filepath.Join(inst, "sem", "config_write_files")); err != nil {
		t.Error("cloud-init's own state was removed")
	}
	if _, err := os.Stat(filepath.Join(loc.runDir, "instance-data-sensitive.json")); !os.IsNotExist(err) {
		t.Error("sensitive instance data still there")
	}
	if got, _ := os.ReadFile(outside); string(got) != "must survive" {
		t.Errorf("a link was followed: %q", got)
	}
	got, _ := os.ReadFile(log)
	if strings.Contains(string(got), "SECRET") || strings.Contains(string(got), b64) {
		t.Errorf("log still has boot data: %q", got)
	}
	if !strings.Contains(string(got), "unrelated line") || len(got) == 0 {
		t.Errorf("log lost its other content: %q", got)
	}
}

func TestRedactFileKeepsSizeAndShortSecretsOut(t *testing.T) {
	p := filepath.Join(t.TempDir(), "log")
	write(t, p, "x token-0123456789 y")
	if err := redactFile(p, bootNeedles([]string{"token-0123456789", "tiny"})); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(p)
	if string(got) != "x **************** y" {
		t.Errorf("%q", got)
	}
}

func TestBootRunsGuardBeforePlatformAndScrubsAfter(t *testing.T) {
	r := newBootRig(t, fullBoot)
	var needles [][]byte
	r.env.guardMetadata = func() error { r.calls = append(r.calls, "guard"); return nil }
	r.env.scrubTraces = func(n [][]byte) error { r.calls = append(r.calls, "scrub"); needles = n; return nil }
	if err := runBoot(context.Background(), r.env, r.cfgPath); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(r.calls, ","); got != "guard,install,up,setup,scrub" {
		t.Errorf("order %s", got)
	}
	var all []byte
	for _, n := range needles {
		all = append(all, n...)
		all = append(all, '\n')
	}
	for _, s := range fullBoot.Secrets() {
		if !bytes.Contains(all, []byte(s)) {
			t.Errorf("secret %q not among the redaction needles", s[:6])
		}
	}
}

func TestBootHygieneFailuresAreNotFatal(t *testing.T) {
	r := newBootRig(t, fullBoot)
	r.env.guardMetadata = func() error { return errors.New("no iptables") }
	r.env.scrubTraces = func([][]byte) error { return errors.New("read-only") }
	if err := runBoot(context.Background(), r.env, r.cfgPath); err != nil {
		t.Fatalf("boot must not fail on best-effort cleanup: %v", err)
	}
	if !fileExists(filepath.Join(r.env.stateDir, "provisioned")) {
		t.Error("marker missing")
	}
	if !strings.Contains(r.log.String(), "warning: could not block containers") || !strings.Contains(r.log.String(), "warning: could not remove every copy") {
		t.Errorf("warnings not logged: %s", r.log)
	}
	for _, s := range fullBoot.Secrets() {
		if strings.Contains(r.log.String(), s) {
			t.Error("secret in log")
		}
	}
}

func TestBootScrubsOnlyAfterSuccess(t *testing.T) {
	r := newBootRig(t, fullBoot)
	scrubbed := false
	r.env.scrubTraces = func([][]byte) error { scrubbed = true; return nil }
	r.failStep = "up"
	if err := runBoot(context.Background(), r.env, r.cfgPath); err == nil {
		t.Fatal("expected failure")
	}
	if scrubbed {
		t.Error("traces scrubbed although boot failed; a re-run still needs the user data")
	}
	if _, err := os.Stat(r.cfgPath); err != nil {
		t.Error("boot.json must stay for the re-run")
	}
}

func TestInstallMetadataGuard(t *testing.T) {
	dir := t.TempDir()
	var cmds []string
	run := func(a ...string) error { cmds = append(cmds, strings.Join(a, " ")); return nil }
	if err := installMetadataGuard(dir, run); err != nil {
		t.Fatal(err)
	}
	unit, err := os.ReadFile(filepath.Join(dir, metadataGuardUnit))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"169.254.169.254", "DOCKER-USER", "-j DROP", "iptables -C", "PartOf=docker.service", "After=docker.service"} {
		if !strings.Contains(string(unit), want) {
			t.Errorf("unit lacks %q", want)
		}
	}
	if got := strings.Join(cmds, ";"); got != "daemon-reload;enable --now "+metadataGuardUnit {
		t.Errorf("systemctl calls %q", got)
	}
	if err := installMetadataGuard(dir, func(...string) error { return errors.New("boom") }); err == nil {
		t.Error("a systemctl failure must be reported")
	}
}
