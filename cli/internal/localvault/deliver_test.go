package localvault

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const agentLike = `# @defaultRequired=true
# @plugin(@varlock/infisical-plugin@2.1.3)
# @internal @type=string(minLength=8)
INFISICAL_CLIENT_SECRET=exec(` + "`tr -d '\\r\\n' < /run/secrets/x`" + `)

# @type=string(minLength=32)
BORDO_TOKEN=infisical("_default", "BORDO_INTERNAL_TOKEN", "/shared")
# @optional @type=string(startsWith=sk-ant-)
ANTHROPIC_API_KEY=fallback(infisical("_default", "ANTHROPIC_API_KEY", "/agent", allowMissing=true), undefined)
#   GITHUB_MCP_TOKEN=infisical("_default", "GITHUB_MCP_TOKEN", "/agent")
`

func TestParseSchema(t *testing.T) {
	got := ParseSchema(agentLike)
	want := []Item{
		{"BORDO_TOKEN", "BORDO_INTERNAL_TOKEN", "/shared", false},
		{"ANTHROPIC_API_KEY", "ANTHROPIC_API_KEY", "/agent", true},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%d: %+v want %+v", i, got[i], want[i])
		}
	}
}

// The real schemas are the contract: every one must parse, and what it asks for must be a secret
// the CLI knows how to create.
func TestRealSchemasParse(t *testing.T) {
	files, _ := filepath.Glob("../../../deploy/bordo/schemas/*.env.schema")
	if len(files) == 0 {
		t.Skip("schemas not found")
	}
	for _, f := range files {
		b, _ := os.ReadFile(f)
		items := ParseSchema(string(b))
		if len(items) == 0 {
			t.Errorf("%s: no items parsed", f)
		}
		for _, it := range items {
			if !strings.HasPrefix(it.Folder, "/") || it.Name == "" || it.Env == "" {
				t.Errorf("%s: bad item %+v", f, it)
			}
		}
	}
}

func TestResolveRequiredAndOptional(t *testing.T) {
	s, _ := Open(filepath.Join(t.TempDir(), "v"), newKey(t))
	items := ParseSchema(agentLike)
	_, err := Resolve(s, items)
	if err == nil || !strings.Contains(err.Error(), "/shared/BORDO_INTERNAL_TOKEN") {
		t.Fatalf("%v", err)
	}
	s.Set("/shared", "BORDO_INTERNAL_TOKEN", "super-secret-value")
	env, err := Resolve(s, items)
	if err != nil {
		t.Fatal(err)
	}
	if env["BORDO_TOKEN"] != "super-secret-value" {
		t.Fatalf("%v", env)
	}
	if _, ok := env["ANTHROPIC_API_KEY"]; ok {
		t.Fatal("an optional missing secret was exported")
	}
	// The error names the secret, never a value.
	s.Set("/shared", "BORDO_INTERNAL_TOKEN", "")
	if _, err := Resolve(s, items); err == nil || strings.Contains(err.Error(), "super-secret-value") {
		t.Fatalf("%v", err)
	}
}

func TestEnvironOverridesInherited(t *testing.T) {
	out := Environ([]string{"A=1", "BORDO_TOKEN=stale", "PATH=/bin"}, map[string]string{"BORDO_TOKEN": "fresh"})
	joined := strings.Join(out, "\n")
	if strings.Contains(joined, "stale") || !strings.Contains(joined, "BORDO_TOKEN=fresh") || !strings.Contains(joined, "A=1") {
		t.Fatalf("%v", out)
	}
}

func TestExecFailsClosed(t *testing.T) {
	dir := t.TempDir()
	schema := filepath.Join(dir, "s.schema")
	_ = os.WriteFile(schema, []byte(agentLike), 0o600)
	store, key := filepath.Join(dir, "vault.enc"), filepath.Join(dir, "vault.key")
	if err := Exec(schema, store, key, []string{"true"}); err == nil || !strings.Contains(err.Error(), "store is missing") {
		t.Fatalf("%v", err)
	}
	k := newKey(t)
	_ = WriteKey(key, k)
	s, _ := Open(store, k)
	_ = s.Save()
	// Store opens but the required secret is absent: the service must not start.
	if err := Exec(schema, store, key, []string{"true"}); err == nil || !strings.Contains(err.Error(), "BORDO_INTERNAL_TOKEN") {
		t.Fatalf("%v", err)
	}
	if err := Exec(schema, store, key, nil); err == nil {
		t.Fatal("no command accepted")
	}
}
