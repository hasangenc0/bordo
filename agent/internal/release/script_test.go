package release

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The release workflow builds bordo-release.json with .github/scripts/release-manifest.sh. Run it
// against a stub registry and feed the output to the same parser the supervisor uses, so a change to
// either side that the other would reject fails here and not on the first update.
func TestReleaseManifestScriptOutputParses(t *testing.T) {
	for _, tool := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	dir := t.TempDir()
	stub := "#!/usr/bin/env bash\n" +
		"# docker buildx imagetools inspect <ref> --format ...\n" +
		"printf 'sha256:%064d\\n' 7\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	script, _ := filepath.Abs("../../../.github/scripts/release-manifest.sh")
	cmd := exec.Command("bash", script, "v1.2.3", "0123456789abcdef0123456789abcdef01234567")
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "WAIT_SECONDS=1", "POLL_SECONDS=1")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("script: %v", err)
	}
	m, err := Parse(out)
	if err != nil {
		t.Fatalf("manifest rejected: %v\n%s", err, out)
	}
	if m.Version != "v1.2.3" || m.MinSupervisor != "v0.0.0" {
		t.Errorf("version fields: %+v", m)
	}
	for _, c := range Components {
		img := m.Images[c.Key]
		if img.Image != c.Repository || !strings.HasPrefix(img.Digest, "sha256:") || img.Tag != "0123456789abcdef0123456789abcdef01234567" {
			t.Errorf("%s: %+v", c.Key, img)
		}
	}
}

func TestReleaseManifestScriptFailsWhenImagesMissing(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not installed")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/usr/bin/env bash\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	script, _ := filepath.Abs("../../../.github/scripts/release-manifest.sh")
	cmd := exec.Command("bash", script, "v1.2.3", "abc")
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "WAIT_SECONDS=1", "POLL_SECONDS=1")
	if out, err := cmd.Output(); err == nil {
		t.Fatalf("expected failure, got %s", out)
	}
}
