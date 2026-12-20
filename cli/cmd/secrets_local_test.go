package cmd

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hasangenc0/bordo/cli/internal/localvault"
)

func localDir(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	return filepath.Join(t.TempDir(), "deploy")
}

func mustLocalInit(t *testing.T, dir string, mod func(*initOpts)) string {
	t.Helper()
	o := initOpts{Dir: dir}
	if mod != nil {
		mod(&o)
	}
	var out bytes.Buffer
	if err := runLocalInit(o, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	return out.String()
}

func localGet(t *testing.T, dir, name string) string {
	t.Helper()
	var out bytes.Buffer
	if err := runLocalGet(dir, name, "", &out); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out.String())
}

func TestBackendSelection(t *testing.T) {
	dir := t.TempDir()
	if backendOf(dir) != backendLocal {
		t.Error("a new install must default to local")
	}
	// An install from before the setting, with Infisical coordinates, keeps Infisical.
	_ = os.WriteFile(confPath(dir), []byte("INFISICAL_PROJECT_ID=p\n"), 0o644)
	if backendOf(dir) != backendInfisical {
		t.Error("an existing Infisical install must stay on Infisical")
	}
	// Explicit wins, both ways.
	_ = os.WriteFile(confPath(dir), []byte("INFISICAL_PROJECT_ID=p\nSECRETS_BACKEND=local\n"), 0o644)
	if backendOf(dir) != backendLocal {
		t.Error("explicit local ignored")
	}
	_ = os.WriteFile(confPath(dir), []byte("SECRETS_BACKEND=infisical\n"), 0o644)
	if backendOf(dir) != backendInfisical {
		t.Error("explicit infisical ignored")
	}
	_ = os.WriteFile(confPath(dir), []byte("SECRETS_BACKEND=bogus\n"), 0o644)
	if backendOf(dir) != backendLocal {
		t.Error("an unknown value must fall back to the default")
	}
	// The setting is not a secret even though its name contains SECRET.
	if err := mergeConf(confPath(dir), map[string]string{confBackend: backendLocal}); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		flag string
		o    initOpts
		want string
	}{
		{"", initOpts{Dir: t.TempDir()}, backendLocal},
		{"", initOpts{Dir: t.TempDir(), ProjectID: "p"}, backendInfisical},
		{"", initOpts{Dir: t.TempDir(), RuntimeID: "r"}, backendInfisical},
		{"local", initOpts{Dir: t.TempDir(), ProjectID: "p"}, backendLocal},
		{"infisical", initOpts{Dir: t.TempDir()}, backendInfisical},
	} {
		if got, err := initBackend(c.flag, c.o); err != nil || got != c.want {
			t.Errorf("%+v: %q %v", c, got, err)
		}
	}
	if _, err := initBackend("vault", initOpts{}); err == nil {
		t.Error("an unknown --backend was accepted")
	}
}

func TestLocalInitCreatesEverythingWithoutAsking(t *testing.T) {
	dir := localDir(t)
	out := mustLocalInit(t, dir, nil)
	sp, kp := localvault.Paths(dir)
	for p, want := range map[string]os.FileMode{sp: 0o600, kp: 0o400, filepath.Dir(sp): 0o700} {
		st, err := os.Stat(p)
		if err != nil || st.Mode().Perm() != want {
			t.Fatalf("%s: %v %v", p, st, err)
		}
	}
	for _, n := range []string{"BORDO_INTERNAL_TOKEN", "BORDO_AGENT_TOKEN", "BORDO_SUPERVISOR_TOKEN"} {
		if v := localGet(t, dir, n); len(v) != 64 {
			t.Errorf("%s: %q", n, v)
		}
	}
	pw := localGet(t, dir, "BORDO_CONSOLE_PASSWORD")
	if len(pw) < 12 || !strings.Contains(out, pw) {
		t.Error("the console password must exist and be shown once at creation")
	}
	conf, _ := readConf(confPath(dir))
	if conf[confBackend] != backendLocal || conf["BORDOD_PORT"] != "7401" {
		t.Fatalf("%v", conf)
	}
	// Nothing secret in the config file or in the store file in the clear.
	for path, content := range allFiles(t, dir) {
		for _, n := range []string{"BORDO_INTERNAL_TOKEN", "BORDO_AGENT_TOKEN"} {
			if strings.Contains(content, localGet(t, dir, n)) {
				t.Errorf("%s holds a secret value in the clear", path)
			}
		}
	}
	if err := requireConf(dir); err != nil {
		t.Fatalf("requireConf: %v", err)
	}
}

func TestLocalInitIsIdempotentAndRotates(t *testing.T) {
	dir := localDir(t)
	mustLocalInit(t, dir, nil)
	_, kp := localvault.Paths(dir)
	key1, _ := os.ReadFile(kp)
	tok, agent, sup, pw := localGet(t, dir, "BORDO_INTERNAL_TOKEN"), localGet(t, dir, "BORDO_AGENT_TOKEN"), localGet(t, dir, "BORDO_SUPERVISOR_TOKEN"), localGet(t, dir, "BORDO_CONSOLE_PASSWORD")
	out := mustLocalInit(t, dir, nil)
	key2, _ := os.ReadFile(kp)
	if !bytes.Equal(key1, key2) || localGet(t, dir, "BORDO_INTERNAL_TOKEN") != tok || localGet(t, dir, "BORDO_CONSOLE_PASSWORD") != pw {
		t.Fatal("a second init changed existing values")
	}
	if strings.Contains(out, pw) || strings.Contains(out, tok) {
		t.Fatal("a second init printed a secret")
	}
	mustLocalInit(t, dir, func(o *initOpts) { o.Rotate = true })
	if localGet(t, dir, "BORDO_INTERNAL_TOKEN") == tok || localGet(t, dir, "BORDO_AGENT_TOKEN") == agent {
		t.Error("--rotate did not replace the tokens")
	}
	if localGet(t, dir, "BORDO_SUPERVISOR_TOKEN") != sup || localGet(t, dir, "BORDO_CONSOLE_PASSWORD") != pw {
		t.Error("--rotate changed the supervisor token or console password")
	}
	mustLocalInit(t, dir, func(o *initOpts) { o.RotateConsole = true })
	if localGet(t, dir, "BORDO_CONSOLE_PASSWORD") == pw {
		t.Error("--rotate-console did not replace the password")
	}
}

func TestLocalInitNeverReplacesAMissingKey(t *testing.T) {
	dir := localDir(t)
	mustLocalInit(t, dir, nil)
	sp, kp := localvault.Paths(dir)
	before, _ := os.ReadFile(sp)
	if err := os.Remove(kp); err != nil {
		t.Fatal(err)
	}
	err := runLocalInit(initOpts{Dir: dir}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "key file is missing") {
		t.Fatalf("%v", err)
	}
	if fileExists(kp) {
		t.Error("a new key was generated over an existing store")
	}
	if after, _ := os.ReadFile(sp); !bytes.Equal(before, after) {
		t.Error("the store was modified")
	}
	if err := requireConf(dir); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("%v", err)
	}
}

func TestLocalInitFromLegacyEnvKeepsValues(t *testing.T) {
	dir := localDir(t)
	env := writeTemp(t, t.TempDir(), ".env", "BORDO_INTERNAL_TOKEN=old-internal\nBORDO_CONSOLE_PASSWORD=old-console-pw\nANTHROPIC_API_KEY=sk-ant-old\nBORDOD_PORT=9999\n")
	mustLocalInit(t, dir, func(o *initOpts) { o.FromEnv = env })
	if localGet(t, dir, "BORDO_INTERNAL_TOKEN") != "old-internal" || localGet(t, dir, "ANTHROPIC_API_KEY") != "sk-ant-old" {
		t.Fatal("legacy values were not kept")
	}
	// The old agent fell back to the internal token.
	if localGet(t, dir, "BORDO_AGENT_TOKEN") != "old-internal" {
		t.Error("agent token fallback missing")
	}
	if conf, _ := readConf(confPath(dir)); conf["BORDOD_PORT"] != "9999" {
		t.Errorf("%v", conf)
	}
}

func TestLocalSetGetAndPaths(t *testing.T) {
	dir := localDir(t)
	mustLocalInit(t, dir, nil)
	var out bytes.Buffer
	if err := runSecretsSet(context.Background(), dir, "ANTHROPIC_API_KEY", "", "", "", "", strings.NewReader("sk-ant-abc123\n"), &out, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "created ANTHROPIC_API_KEY in /agent") || strings.Contains(out.String(), "sk-ant-abc123") {
		t.Fatalf("%q", out.String())
	}
	if localGet(t, dir, "ANTHROPIC_API_KEY") != "sk-ant-abc123" {
		t.Fatal("not stored")
	}
	out.Reset()
	_ = runSecretsSet(context.Background(), dir, "ANTHROPIC_API_KEY", "", "", "", "", strings.NewReader("sk-ant-new"), &out, false)
	if !strings.Contains(out.String(), "updated") {
		t.Fatalf("%q", out.String())
	}
	// A custom name needs --path, like the Infisical backend.
	if err := runSecretsSet(context.Background(), dir, "GITHUB_MCP_TOKEN", "", "", "", "", strings.NewReader("x"), io.Discard, false); err == nil {
		t.Error("an unknown name without --path was accepted")
	}
	if err := runSecretsSet(context.Background(), dir, "GITHUB_MCP_TOKEN", "/agent", "", "", "", strings.NewReader("ghp_1"), io.Discard, false); err != nil {
		t.Fatal(err)
	}
	if err := runLocalGet(dir, "GITHUB_MCP_TOKEN", "/agent", io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := runSecretsSet(context.Background(), dir, "ANTHROPIC_API_KEY", "", "", "", "", strings.NewReader("v"), io.Discard, true); err == nil {
		t.Error("a terminal stdin was accepted")
	}
	if err := runSecretsSet(context.Background(), dir, "ANTHROPIC_API_KEY", "", "", "", "", strings.NewReader("\n"), io.Discard, false); err == nil {
		t.Error("an empty value was accepted")
	}
	if err := runLocalGet(dir, "DEEPSEEK_API_KEY", "", io.Discard); err == nil {
		t.Error("a missing secret was reported as found")
	}
	// Files keep their modes after rewrites.
	sp, kp := localvault.Paths(dir)
	if st, _ := os.Stat(sp); st.Mode().Perm() != 0o600 {
		t.Errorf("store mode %v", st.Mode().Perm())
	}
	if st, _ := os.Stat(kp); st.Mode().Perm() != 0o400 {
		t.Errorf("key mode %v", st.Mode().Perm())
	}
}

func TestLocalSetWithoutInitFails(t *testing.T) {
	dir := localDir(t)
	err := runSecretsSet(context.Background(), dir, "ANTHROPIC_API_KEY", "", "", "", "", strings.NewReader("v"), io.Discard, false)
	if err == nil || !strings.Contains(err.Error(), "bordo secrets init") {
		t.Fatalf("%v", err)
	}
	if fileExists(filepath.Join(dir, "secrets", localvault.KeyFile)) {
		t.Error("set created a key")
	}
}

func TestLocalStatusNeverPrintsValues(t *testing.T) {
	dir := localDir(t)
	mustLocalInit(t, dir, nil)
	_ = runSecretsSet(context.Background(), dir, "ANTHROPIC_API_KEY", "", "", "", "", strings.NewReader("sk-ant-visible?"), io.Discard, false)
	var out bytes.Buffer
	if err := runSecretsStatus(context.Background(), dir, strings.NewReader(""), &out); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	for _, n := range []string{"BORDO_INTERNAL_TOKEN", "BORDO_AGENT_TOKEN", "BORDO_CONSOLE_PASSWORD", "ANTHROPIC_API_KEY", "BORDO_SUPERVISOR_TOKEN"} {
		if v := localGet(t, dir, n); strings.Contains(s, v) {
			t.Errorf("status printed the value of %s", n)
		}
	}
	if !strings.Contains(s, "ok       ANTHROPIC_API_KEY") || !strings.Contains(s, "not set  DEEPSEEK_API_KEY") {
		t.Fatalf("%s", s)
	}
	// A required secret that is gone fails the check.
	sp, kp := localvault.Paths(dir)
	key, _ := localvault.ReadKey(kp)
	st, _ := localvault.Open(sp, key)
	st.Set("/shared", "BORDO_AGENT_TOKEN", "")
	_ = st.Save()
	out.Reset()
	err := runSecretsStatus(context.Background(), dir, strings.NewReader(""), &out)
	if err == nil || !strings.Contains(out.String(), "MISSING  BORDO_AGENT_TOKEN") {
		t.Fatalf("%v\n%s", err, out.String())
	}
}

func TestLocalStatusReportsTamperedStore(t *testing.T) {
	dir := localDir(t)
	mustLocalInit(t, dir, nil)
	sp, _ := localvault.Paths(dir)
	b, _ := os.ReadFile(sp)
	b[len(b)-1] ^= 1
	_ = os.WriteFile(sp, b, 0o600)
	if err := runSecretsStatus(context.Background(), dir, strings.NewReader(""), io.Discard); err == nil || !strings.Contains(err.Error(), "cannot be read") {
		t.Fatalf("%v", err)
	}
}

func TestConsolePasswordFromLocalStore(t *testing.T) {
	dir := localDir(t)
	mustLocalInit(t, dir, nil)
	pw, err := consolePassword(context.Background(), dir, strings.NewReader(""))
	if err != nil || pw != localGet(t, dir, "BORDO_CONSOLE_PASSWORD") {
		t.Fatalf("%q %v", pw, err)
	}
}

func TestMigrateInfisicalToLocal(t *testing.T) {
	f, dir := seeded(t) // an Infisical install with generated tokens
	f.put("/agent", "ANTHROPIC_API_KEY", "sk-ant-from-infisical")
	infToken, _ := f.get("/shared", "BORDO_INTERNAL_TOKEN")
	var out bytes.Buffer
	if err := runSecretsMigrate(context.Background(), dir, false, strings.NewReader(""), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), infToken) || strings.Contains(out.String(), "sk-ant-from-infisical") {
		t.Fatal("migrate printed a value")
	}
	// Not switched yet: the platform keeps using Infisical until asked.
	if backendOf(dir) != backendInfisical {
		t.Fatal("migrate switched the backend without --activate")
	}
	s, _, err := openLocal(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := s.Get("/shared", "BORDO_INTERNAL_TOKEN"); v != infToken {
		t.Error("token not copied")
	}
	if v, _ := s.Get("/agent", "ANTHROPIC_API_KEY"); v != "sk-ant-from-infisical" {
		t.Error("api key not copied")
	}
	// Infisical is untouched.
	if v, ok := f.get("/shared", "BORDO_INTERNAL_TOKEN"); !ok || v != infToken {
		t.Error("migrate changed Infisical")
	}
	// A value already local is kept, and --activate flips the backend while keeping Infisical settings.
	s.Set("/agent", "ANTHROPIC_API_KEY", "local-wins")
	_ = s.Save()
	out.Reset()
	if err := runSecretsMigrate(context.Background(), dir, true, strings.NewReader(""), &out); err != nil {
		t.Fatal(err)
	}
	s, _, _ = openLocal(dir, false)
	if v, _ := s.Get("/agent", "ANTHROPIC_API_KEY"); v != "local-wins" {
		t.Error("an existing local value was overwritten")
	}
	if backendOf(dir) != backendLocal {
		t.Error("--activate did not switch")
	}
	if conf, _ := readConf(confPath(dir)); conf[confProjectID] != projID {
		t.Error("the Infisical settings were dropped")
	}
	if err := requireConf(dir); err != nil {
		t.Fatal(err)
	}
}

func TestInfisicalInitRecordsItsBackend(t *testing.T) {
	_, dir := seeded(t)
	if conf, _ := readConf(confPath(dir)); conf[confBackend] != backendInfisical {
		t.Fatalf("%v", conf)
	}
}
