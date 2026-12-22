package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// install-node.sh must refuse to run inside a container (the agent's sandbox is one): it would join the
// wrong thing. A fake grep that reports a container cgroup stands in for running inside one.
func TestInstallNodeRefusesInsideAContainer(t *testing.T) {
	script, err := filepath.Abs("../../../install-node.sh")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(script); err != nil {
		t.Skip("install-node.sh not found")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "grep"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", script)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "BORDO_CP_URL=https://x.example.com", "BORDO_JOIN_TOKEN=t", "BORDO_ALLOW_CONTAINER=")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("must refuse, got success: %s", out)
	}
	if !strings.Contains(string(out), "looks like a container") || !strings.Contains(string(out), "BORDO_ALLOW_CONTAINER=1") {
		t.Errorf("message = %q", out)
	}
}
