package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeDocker puts a `docker` on PATH that reports one running bordod container
// from another stack for `ps`, and records every other invocation.
func fakeDocker(t *testing.T, psOutput string) (calls func() string) {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(bin, "calls.log")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = ps ]; then printf '%s' '" + psOutput + "'; exit 0; fi\n" +
		"echo \"$@\" >> '" + log + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() string { b, _ := os.ReadFile(log); return string(b) }
}

// withSecrets gives dir what 'bordo secrets init' leaves behind: bordo.conf and the bootstrap secret.
func withSecrets(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(confPath(dir), []byte("INFISICAL_PROJECT_ID=p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeClientSecret(dir, "client-secret"); err != nil {
		t.Fatal(err)
	}
}

func managedDir(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	dir := platformDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	withSecrets(t, dir)
	return dir
}

const otherStack = "bordo-bordod-1\t0.0.0.0:7401->7401/tcp\n"

func TestUpgradeRefusesWhenAnotherStackOwnsThePorts(t *testing.T) {
	dir := managedDir(t)
	calls := fakeDocker(t, otherStack)

	err := upgradeStack(dir, false)
	if err == nil || !strings.Contains(err.Error(), "Another Bordo stack is running") {
		t.Fatalf("want conflict error, got %v", err)
	}
	if got := calls(); got != "" {
		t.Errorf("must not pull or start anything, but ran:\n%s", got)
	}
}

func TestUpgradeForceProceedsDespiteConflict(t *testing.T) {
	dir := managedDir(t)
	calls := fakeDocker(t, otherStack)

	if err := upgradeStack(dir, true); err != nil {
		t.Fatal(err)
	}
	got := calls()
	if !strings.Contains(got, "pull") || !strings.Contains(got, "up -d") {
		t.Errorf("expected pull and up, got:\n%s", got)
	}
}

func TestUpgradeOfAnExplicitDirIsNotBlockedByItsOwnStack(t *testing.T) {
	managedDir(t)
	other := t.TempDir() // e.g. /opt/bordo/deploy/bordo: the running stack itself
	if err := os.WriteFile(filepath.Join(other, "docker-compose.yml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	withSecrets(t, other)
	calls := fakeDocker(t, otherStack)

	if err := upgradeStack(other, false); err != nil {
		t.Fatalf("upgrading the running stack's own dir must work: %v", err)
	}
	if !strings.Contains(calls(), "up -d") {
		t.Errorf("expected up, got:\n%s", calls())
	}
}

func TestUpgradeNeedsSecretsSetUpAndNeverCreatesAnEnv(t *testing.T) {
	managedDir(t)
	bare := t.TempDir()
	_ = os.WriteFile(filepath.Join(bare, "docker-compose.yml"), []byte("services: {}\n"), 0o644)
	calls := fakeDocker(t, "")

	err := upgradeStack(bare, false)
	if err == nil || !strings.Contains(err.Error(), "bordo secrets init") {
		t.Fatalf("want a pointer to 'bordo secrets init', got %v", err)
	}
	if got := calls(); got != "" {
		t.Errorf("must not pull or start anything, but ran:\n%s", got)
	}

	// Once set up it upgrades, passing bordo.conf to compose, and still creates no .env.
	withSecrets(t, bare)
	if err := upgradeStack(bare, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(calls(), "--env-file "+confPath(bare)) {
		t.Errorf("compose was not given bordo.conf:\n%s", calls())
	}
	if _, err := os.Stat(filepath.Join(bare, ".env")); !os.IsNotExist(err) {
		t.Error("must not create a .env")
	}
}

func TestUpgradeRefreshesCLIManagedComposeFile(t *testing.T) {
	dir := managedDir(t) // starts with a stale "services: {}" file
	fakeDocker(t, "")
	if err := upgradeStack(dir, true); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "docker-compose.yml"))
	if !strings.Contains(string(got), "bordo-sandbox") {
		t.Fatalf("compose file was not refreshed from the CLI's embedded copy:\n%s", got)
	}
}

func TestUpgradeLeavesHandManagedComposeFileAlone(t *testing.T) {
	managedDir(t)
	other := t.TempDir()
	orig := []byte("services: {}\n")
	_ = os.WriteFile(filepath.Join(other, "docker-compose.yml"), orig, 0o644)
	withSecrets(t, other)
	fakeDocker(t, "")
	if err := upgradeStack(other, false); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(other, "docker-compose.yml")); !strings.EqualFold(string(got), string(orig)) {
		t.Fatalf("a hand-managed compose file must not be rewritten, got:\n%s", got)
	}
}

func TestReplacedImages(t *testing.T) {
	got := replacedImages([]string{"a", "b", "c", "b"}, []string{"a", "d"})
	if len(got) != 2 || got[0] != "b" || got[1] != "c" {
		t.Fatalf("replacedImages = %v, want [b c]", got)
	}
	if got := replacedImages(nil, []string{"a"}); len(got) != 0 {
		t.Fatalf("no previous images means nothing to remove, got %v", got)
	}
}
