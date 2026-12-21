package boot

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const fixtureDir = "../../../deploy/boot/testdata"

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(fixtureDir, name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func fixtureConfig(t *testing.T) Config {
	t.Helper()
	var c Config
	if err := json.Unmarshal(readFixture(t, "input.json"), &c); err != nil {
		t.Fatal(err)
	}
	return c
}

// The fixtures are shared with the Swift implementation. UPDATE_GOLDEN=1 rewrites them.
func TestContractFixtures(t *testing.T) {
	c := fixtureConfig(t)
	bj, err := c.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	ud, err := UserData(c)
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		_ = os.WriteFile(filepath.Join(fixtureDir, "boot.json"), bj, 0o644)
		_ = os.WriteFile(filepath.Join(fixtureDir, "user-data.golden"), []byte(ud), 0o644)
	}
	if want := readFixture(t, "boot.json"); !bytes.Equal(bj, want) {
		t.Errorf("boot.json differs from the fixture:\n got %s\nwant %s", bj, want)
	}
	if want := readFixture(t, "user-data.golden"); ud != string(want) {
		t.Errorf("user data differs from the fixture:\n%s", ud)
	}
}

func TestScriptMatchesDeploy(t *testing.T) {
	deploy, err := os.ReadFile("../../../deploy/boot/first-boot.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(deploy, FirstBootScript) {
		t.Fatal("cli/internal/boot/first-boot.sh differs from deploy/boot/first-boot.sh: copy the deploy one over it")
	}
}

func TestCanonicalForm(t *testing.T) {
	bj := string(readFixture(t, "boot.json"))
	if strings.ContainsAny(bj, "\n ") && !strings.Contains(bj, "sk-ant") {
		t.Fatal("not compact")
	}
	if !strings.HasPrefix(bj, `{"version":1,"hostname":"agent.example.com","tunnel_token":"`) {
		t.Fatalf("key order: %s", bj)
	}
	for _, lit := range []string{"<&>", `\"`, `\\`} {
		if !strings.Contains(bj, lit) {
			t.Errorf("fixture lacks %q (HTML must stay literal, quote and backslash escaped): %s", lit, bj)
		}
	}
	order := []string{`"version"`, `"hostname"`, `"tunnel_token"`, `"pair_hash"`, `"llm_provider"`, `"llm_key"`, `"cloudflare_api_token"`, `"cli_version"`}
	last := -1
	for _, k := range order {
		i := strings.Index(bj, k)
		if i <= last {
			t.Fatalf("%s out of order in %s", k, bj)
		}
		last = i
	}
}

func TestOmitsEmptyFields(t *testing.T) {
	bj, err := Config{}.Marshal()
	if err != nil || string(bj) != `{"version":1}` {
		t.Fatalf("got %s, %v", bj, err)
	}
	bj, _ = Config{Hostname: "a.example.com", PairHash: strings.Repeat("a", 64)}.Marshal()
	if string(bj) != `{"version":1,"hostname":"a.example.com","pair_hash":"`+strings.Repeat("a", 64)+`"}` {
		t.Fatalf("got %s", bj)
	}
}

func TestUserDataLayout(t *testing.T) {
	ud, err := UserData(fixtureConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`(?s)^#cloud-config\nwrite_files:\n` +
		`  - path: /etc/bordo/boot\.json\n    owner: root:root\n    permissions: "0600"\n    encoding: b64\n    content: ([A-Za-z0-9+/]+=*)\n` +
		`  - path: /usr/local/sbin/bordo-first-boot\n    owner: root:root\n    permissions: "0755"\n    encoding: b64\n    content: ([A-Za-z0-9+/]+=*)\n` +
		`runcmd:\n  - \[ /usr/local/sbin/bordo-first-boot \]\n$`)
	m := re.FindStringSubmatch(ud)
	if m == nil {
		t.Fatalf("layout mismatch:\n%s", ud)
	}
	bj, _ := base64.StdEncoding.DecodeString(m[1])
	if !bytes.Equal(bj, readFixture(t, "boot.json")) {
		t.Error("boot.json content does not round-trip")
	}
	sc, _ := base64.StdEncoding.DecodeString(m[2])
	if !bytes.Equal(sc, FirstBootScript) {
		t.Error("script content does not round-trip")
	}
}

func TestUserDataSizeLimit(t *testing.T) {
	ud, err := UserData(fixtureConfig(t))
	if err != nil || len(ud) >= MaxUserData {
		t.Fatalf("fixture is %d bytes: %v", len(ud), err)
	}
	// Secrets are capped at 1000 characters each, so valid input cannot reach the limit; shrink the
	// script to prove the assertion itself fires.
	saved := FirstBootScript
	defer func() { FirstBootScript = saved }()
	FirstBootScript = bytes.Repeat([]byte("# pad\n"), 6000)
	if _, err := UserData(fixtureConfig(t)); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("oversized user data accepted: %v", err)
	}
}

func TestParseRefusesBadInput(t *testing.T) {
	for name, in := range map[string]string{
		"not json":        `nope`,
		"no version":      `{"hostname":"a.example.com"}`,
		"future version":  `{"version":2}`,
		"bad hash":        `{"version":1,"pair_hash":"xyz"}`,
		"bad provider":    `{"version":1,"llm_provider":"gpt","llm_key":"abcdefgh12"}`,
		"key no provider": `{"version":1,"llm_key":"abcdefgh12"}`,
		"bad hostname":    `{"version":1,"hostname":"Agent_X"}`,
		"bad cli version": `{"version":1,"cli_version":"latest; rm -rf /"}`,
		"space in secret": `{"version":1,"tunnel_token":"aaaa bbbbbbbb"}`,
	} {
		if _, err := Parse([]byte(in)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestErrorsNeverContainSecrets(t *testing.T) {
	c := fixtureConfig(t)
	c.LLMProvider = "bogus"
	_, err := c.Marshal()
	if err == nil {
		t.Fatal("want error")
	}
	_, err = Parse([]byte(`{"version":1,"llm_provider":"deepseek","llm_key":"has space in it SECRETVALUE"}`))
	if err == nil || strings.Contains(err.Error(), "SECRETVALUE") {
		t.Fatalf("error leaks the value: %v", err)
	}
	_, err = Parse([]byte(`{"version":1,"llm_key": SECRETVALUE`))
	if err == nil || strings.Contains(err.Error(), "SECRETVALUE") {
		t.Fatalf("json error leaks the value: %v", err)
	}
}

func TestDescribeRedacts(t *testing.T) {
	c := fixtureConfig(t)
	out, err := DescribeUserData(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range c.Secrets() {
		if strings.Contains(out, s) {
			t.Fatalf("dry-run view leaks a secret")
		}
	}
	if strings.Count(out, Redacted) != 3 || !strings.Contains(out, "agent.example.com") || !strings.Contains(out, "get.docker.com") {
		t.Fatalf("unexpected view:\n%s", out)
	}
}
