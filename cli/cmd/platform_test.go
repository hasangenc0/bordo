package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestComposeArgvPassesTheEnvFileNotACwdDotEnv(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(confPath(dir), []byte("BORDOD_PORT=7401\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := composeInDir(dir, "up", "-d")
	args := strings.Join(c.Args, " ")
	want := "docker compose --env-file " + confPath(dir) + " -f " + filepath.Join(dir, "docker-compose.yml") + " up -d"
	if args != want {
		t.Fatalf("argv:\n got %s\nwant %s", args, want)
	}
	// Without bordo.conf the flag is omitted (so 'down' and 'logs' still work), never a dangling path.
	empty := t.TempDir()
	if a := strings.Join(composeInDir(empty, "down").Args, " "); strings.Contains(a, "--env-file") {
		t.Errorf("--env-file for a missing file: %s", a)
	}
}

func TestPlatformRefusesWithoutSecretsSetup(t *testing.T) {
	dir := t.TempDir()
	err := requireConf(dir)
	if err == nil || !strings.Contains(err.Error(), "bordo secrets init") {
		t.Fatalf("%v", err)
	}
	// A legacy .env gets the one-command migration.
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("BORDO_INTERNAL_TOKEN=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := requireConf(dir); err == nil || !strings.Contains(err.Error(), "moves the .env into Infisical") || !strings.Contains(err.Error(), "bordo upgrade") {
		t.Fatalf("%v", err)
	}
	// bordo.conf alone is not enough: the bootstrap secret is needed too.
	_ = os.WriteFile(confPath(dir), []byte("INFISICAL_PROJECT_ID=p\n"), 0o644)
	if err := requireConf(dir); err == nil || !strings.Contains(err.Error(), "infisical_client_secret") {
		t.Fatalf("%v", err)
	}
	_ = writeClientSecret(dir, "s")
	if err := requireConf(dir); err != nil {
		t.Fatalf("%v", err)
	}
}

func TestInstallRefusesWithoutBordoConf(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := t.TempDir()
	// A docker stand-in so the check that matters (secrets) is what fails.
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	err := runPlatformInstall(false, true)
	if err == nil || !strings.Contains(err.Error(), "bordo secrets init") {
		t.Fatalf("%v", err)
	}
	if _, err := os.Stat(filepath.Join(platformDir(), "docker-compose.yml")); err == nil {
		t.Error("compose file written although secrets are not set up")
	}
	if _, err := os.Stat(filepath.Join(platformDir(), ".env")); err == nil {
		t.Error("install must never create a .env")
	}
}

func TestConsolePasswordComesFromInfisical(t *testing.T) {
	f, dir := seeded(t)
	want, _ := f.get("/console", "BORDO_CONSOLE_PASSWORD")
	got, err := consolePassword(context.Background(), dir, strings.NewReader(""))
	if err != nil || got != want {
		t.Fatalf("%q %v", got, err)
	}
	f.mu.Lock()
	delete(f.secrets, "/console|BORDO_CONSOLE_PASSWORD")
	f.mu.Unlock()
	if _, err := consolePassword(context.Background(), dir, strings.NewReader("")); err == nil || !strings.Contains(err.Error(), "secrets init") {
		t.Fatalf("%v", err)
	}
}
