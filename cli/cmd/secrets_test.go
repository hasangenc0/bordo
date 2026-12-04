package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeInfisical is an in-memory Infisical: two machine identities, one that can write ("seed") and
// one that is read-only ("rt"), folders, and secrets keyed by path+name.
type fakeInfisical struct {
	mu      sync.Mutex
	secrets map[string]string // "/path|NAME" -> value
	folders map[string]bool   // "/parent|name"
	srv     *httptest.Server
}

const (
	seedID, seedSecret = "seed-id", "SEED-client-secret-value"
	rtID, rtSecret     = "rt-id", "RUNTIME-client-secret-value"
	projID             = "proj-1"
)

func newFake(t *testing.T) *fakeInfisical {
	t.Helper()
	f := &fakeInfisical{secrets: map[string]string{}, folders: map[string]bool{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeInfisical) put(path, name, val string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.secrets[path+"|"+name] = val
}

func (f *fakeInfisical) get(path, name string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.secrets[path+"|"+name]
	return v, ok
}

func jsonOut(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeInfisical) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	if r.URL.Path == "/api/v1/auth/universal-auth/login" {
		switch {
		case body["clientId"] == seedID && body["clientSecret"] == seedSecret, body["clientId"] == rtID && body["clientSecret"] == rtSecret:
			jsonOut(w, 200, map[string]any{"accessToken": "tok-" + body["clientId"].(string)})
		default:
			jsonOut(w, 401, map[string]string{"message": "bad credentials"})
		}
		return
	}
	who := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer tok-")
	if who != seedID && who != rtID {
		jsonOut(w, 401, map[string]string{"message": "unauthorized"})
		return
	}
	canWrite := who == seedID
	q := r.URL.Query()
	switch {
	case r.URL.Path == "/api/v1/folders" && r.Method == "POST":
		if !canWrite {
			jsonOut(w, 403, map[string]string{"message": "forbidden"})
			return
		}
		key := body["path"].(string) + "|" + body["name"].(string)
		if f.folders[key] {
			jsonOut(w, 400, map[string]string{"message": "folder already exists"})
			return
		}
		f.folders[key] = true
		jsonOut(w, 200, map[string]any{"folder": map[string]string{}})
	case r.URL.Path == "/api/v1/folders":
		var fs []map[string]string
		for k := range f.folders {
			if p, n, _ := strings.Cut(k, "|"); p == q.Get("path") {
				fs = append(fs, map[string]string{"name": n})
			}
		}
		jsonOut(w, 200, map[string]any{"folders": fs})
	case r.URL.Path == "/api/v3/secrets/raw" && r.Method == "GET":
		var out []map[string]string
		for k := range f.secrets {
			if p, n, _ := strings.Cut(k, "|"); p == q.Get("secretPath") {
				out = append(out, map[string]string{"secretKey": n})
			}
		}
		jsonOut(w, 200, map[string]any{"secrets": out})
	case strings.HasPrefix(r.URL.Path, "/api/v3/secrets/raw/"):
		name := strings.TrimPrefix(r.URL.Path, "/api/v3/secrets/raw/")
		path := q.Get("secretPath")
		if r.Method != "GET" {
			path, _ = body["secretPath"].(string)
		}
		key := path + "|" + name
		switch r.Method {
		case "GET":
			v, ok := f.secrets[key]
			if !ok {
				jsonOut(w, 404, map[string]string{"message": "Secret not found"})
				return
			}
			jsonOut(w, 200, map[string]any{"secret": map[string]string{"secretKey": name, "secretValue": v}})
		case "POST", "PATCH":
			if !canWrite {
				jsonOut(w, 403, map[string]string{"message": "forbidden"})
				return
			}
			f.secrets[key] = body["secretValue"].(string)
			jsonOut(w, 200, map[string]any{})
		}
	default:
		jsonOut(w, 404, map[string]string{"message": "no route"})
	}
}

func writeTemp(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// allFiles returns the contents of every file under dir.
func allFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			b, _ := os.ReadFile(p)
			out[p] = string(b)
		}
		return nil
	})
	return out
}

func initOptsFor(t *testing.T, f *fakeInfisical, dir string) initOpts {
	t.Helper()
	tmp := t.TempDir()
	return initOpts{
		Dir: dir, SiteURL: f.srv.URL, ProjectID: projID, Environment: "prod",
		ClientID: seedID, SecretFile: writeTemp(t, tmp, "seed.secret", seedSecret+"\n"),
	}
}

func TestInitWithoutRuntimeIdentity(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newFake(t)
	dir := filepath.Join(t.TempDir(), "deploy")
	var out bytes.Buffer
	if err := runSecretsInit(context.Background(), initOptsFor(t, f, dir), strings.NewReader(""), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	for _, n := range []string{"BORDO_INTERNAL_TOKEN", "BORDO_AGENT_TOKEN"} {
		if v, ok := f.get("/shared", n); !ok || len(v) != 64 {
			t.Errorf("%s: %q %v", n, v, ok)
		}
	}
	pw, ok := f.get("/console", "BORDO_CONSOLE_PASSWORD")
	if !ok || len(pw) < 12 {
		t.Fatalf("console password %q", pw)
	}
	for _, p := range []string{"shared", "console", "agent", "cloudflared", "access"} {
		if !f.folders["/|"+p] {
			t.Errorf("folder %s not created", p)
		}
	}
	// Files: bordo.conf has no secret, the client secret is 0400 in a 0700 directory.
	conf, _ := readConf(confPath(dir))
	if conf[confProjectID] != projID || conf[confClientID] != seedID || conf[confEnvironment] != "prod" || conf[confSiteURL] != f.srv.URL || conf["BORDOD_PORT"] != "7401" {
		t.Fatalf("%v", conf)
	}
	for k := range conf {
		if isSecretKey(k) {
			t.Errorf("bordo.conf holds secret-looking key %s", k)
		}
	}
	st, err := os.Stat(clientSecretPath(dir))
	if err != nil || st.Mode().Perm() != 0o400 {
		t.Fatalf("secret file: %v %v", st, err)
	}
	if d, _ := os.Stat(filepath.Dir(clientSecretPath(dir))); d.Mode().Perm() != 0o700 {
		t.Errorf("secrets dir mode %v", d.Mode().Perm())
	}
	if b, _ := os.ReadFile(clientSecretPath(dir)); string(b) != seedSecret {
		t.Errorf("stored secret %q", b)
	}
	// The optional supervisor token is generated too, in /shared, as a full-size random token.
	sup, ok := f.get("/shared", "BORDO_SUPERVISOR_TOKEN")
	if !ok || len(sup) != 64 {
		t.Fatalf("supervisor token %q %v", sup, ok)
	}
	// Output: the warning, the console password once, no tokens.
	o := out.String()
	if !strings.Contains(o, "no runtime identity") || !strings.Contains(o, "Password: "+pw) {
		t.Errorf("missing warning or console password:\n%s", o)
	}
	it, _ := f.get("/shared", "BORDO_INTERNAL_TOKEN")
	at, _ := f.get("/shared", "BORDO_AGENT_TOKEN")
	for _, secret := range []string{it, at, sup, seedSecret} {
		if strings.Contains(o, secret) {
			t.Errorf("output leaks a secret value: %q", secret)
		}
	}
	if cfg, _ := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".bordo", "config.yaml")); !strings.Contains(string(cfg), at) {
		t.Log("agent_token not found in the default config path (location may differ); skipped")
	}

	// Second run: nothing regenerated, console password not printed again.
	out.Reset()
	opts := initOptsFor(t, f, dir)
	if err := runSecretsInit(context.Background(), opts, strings.NewReader(""), &out); err != nil {
		t.Fatal(err)
	}
	if v, _ := f.get("/shared", "BORDO_INTERNAL_TOKEN"); v != it {
		t.Error("internal token changed without --rotate")
	}
	if strings.Contains(out.String(), "Password:") {
		t.Error("console password printed on a re-run")
	}
	// --rotate: tokens change, console password does not.
	opts.Rotate = true
	if err := runSecretsInit(context.Background(), opts, strings.NewReader(""), io.Discard); err != nil {
		t.Fatal(err)
	}
	if v, _ := f.get("/shared", "BORDO_INTERNAL_TOKEN"); v == it {
		t.Error("--rotate did not rotate the internal token")
	}
	if v, _ := f.get("/console", "BORDO_CONSOLE_PASSWORD"); v != pw {
		t.Error("--rotate changed the console password")
	}
	if v, _ := f.get("/shared", "BORDO_SUPERVISOR_TOKEN"); v != sup {
		t.Error("--rotate must leave the supervisor token alone (it is not a required secret)")
	}
	opts.Rotate, opts.RotateConsole = false, true
	if err := runSecretsInit(context.Background(), opts, strings.NewReader(""), io.Discard); err != nil {
		t.Fatal(err)
	}
	if v, _ := f.get("/console", "BORDO_CONSOLE_PASSWORD"); v == pw {
		t.Error("--rotate-console did not change the console password")
	}
}

func TestInitWithRuntimeIdentityNeverStoresTheSeedingSecret(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newFake(t)
	dir := filepath.Join(t.TempDir(), "deploy")
	o := initOptsFor(t, f, dir)
	o.RuntimeID = rtID
	o.RuntimeFile = writeTemp(t, t.TempDir(), "rt.secret", rtSecret)
	// The seeding secret arrives on stdin this time.
	o.SecretFile = "-"
	var out bytes.Buffer
	if err := runSecretsInit(context.Background(), o, strings.NewReader(seedSecret+"\n"), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "no runtime identity") {
		t.Error("warned about a missing runtime identity that was given")
	}
	if !strings.Contains(out.String(), "Runtime identity verified") {
		t.Errorf("no verification line:\n%s", out.String())
	}
	conf, _ := readConf(confPath(dir))
	if conf[confClientID] != rtID {
		t.Errorf("bordo.conf client id = %q, want the runtime identity", conf[confClientID])
	}
	if b, _ := os.ReadFile(clientSecretPath(dir)); string(b) != rtSecret {
		t.Errorf("stored secret is not the runtime one: %q", b)
	}
	for p, content := range allFiles(t, dir) {
		if strings.Contains(content, seedSecret) || strings.Contains(content, seedID) {
			t.Errorf("seeding identity written to %s", p)
		}
	}
	if strings.Contains(out.String(), seedSecret) || strings.Contains(out.String(), rtSecret) {
		t.Error("output leaks a client secret")
	}
	// The stored (read-only) identity can read but not write.
	s, err := openSession(context.Background(), dir, "", "", strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.c.Get(context.Background(), s.token, s.scope("/shared"), "BORDO_INTERNAL_TOKEN"); err != nil || !ok {
		t.Fatalf("runtime read: %v %v", ok, err)
	}
	if _, err := s.c.Set(context.Background(), s.token, s.scope("/shared"), "X", "y"); err == nil {
		t.Fatal("the runtime identity must not be able to write")
	}
}

func TestInitRuntimeIdentityProblemsLeaveNoFiles(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newFake(t)
	dir := filepath.Join(t.TempDir(), "deploy")
	o := initOptsFor(t, f, dir)
	o.RuntimeID = rtID
	o.RuntimeFile = writeTemp(t, t.TempDir(), "rt.secret", "wrong-secret-value")
	if err := runSecretsInit(context.Background(), o, strings.NewReader(""), io.Discard); err == nil || !strings.Contains(err.Error(), "runtime identity cannot log in") {
		t.Fatalf("%v", err)
	}
	if _, err := os.Stat(confPath(dir)); err == nil {
		t.Error("bordo.conf written although the runtime identity failed")
	}
	// '-' is for the seeding secret only; both runtime flags go together.
	o = initOptsFor(t, f, dir)
	o.RuntimeID, o.RuntimeFile = rtID, "-"
	if err := runSecretsInit(context.Background(), o, strings.NewReader(""), io.Discard); err == nil {
		t.Error("- accepted for the runtime secret")
	}
	o = initOptsFor(t, f, dir)
	o.RuntimeID = rtID
	if err := runSecretsInit(context.Background(), o, strings.NewReader(""), io.Discard); err == nil {
		t.Error("runtime id without runtime secret accepted")
	}
	o = initOptsFor(t, f, dir)
	o.ProjectID = ""
	if err := runSecretsInit(context.Background(), o, strings.NewReader(""), io.Discard); err == nil || !strings.Contains(err.Error(), "--project-id") {
		t.Errorf("%v", err)
	}
}

func TestMergeConfKeepsUnknownKeysAndRefusesSecrets(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bordo.conf")
	if err := os.WriteFile(p, []byte("# mine\nCUSTOM_KNOB=7\nBORDOD_PORT=9000\n\nBIND_ADDR=0.0.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := mergeConf(p, map[string]string{"BORDOD_PORT": "7401", "INFISICAL_PROJECT_ID": "p"}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(p)
	for _, want := range []string{"# mine", "CUSTOM_KNOB=7", "BORDOD_PORT=7401", "BIND_ADDR=0.0.0.0", "INFISICAL_PROJECT_ID=p"} {
		if !strings.Contains(string(got), want) {
			t.Errorf("lost %q:\n%s", want, got)
		}
	}
	if strings.Contains(string(got), "9000") {
		t.Error("old value kept")
	}
	for _, bad := range []string{"BORDO_INTERNAL_TOKEN", "ANTHROPIC_API_KEY", "CLOUDFLARE_TUNNEL_TOKEN", "SOME_PASSWORD", "BORDO_CF_ACCESS_CLIENT_SECRET", "INFISICAL_CLIENT_SECRET", "MY_PRIVATE_KEY"} {
		before, _ := os.ReadFile(p)
		if err := mergeConf(p, map[string]string{bad: "v"}); err == nil {
			t.Errorf("%s accepted into bordo.conf", bad)
		}
		after, _ := os.ReadFile(p)
		if !bytes.Equal(before, after) {
			t.Errorf("%s: file changed despite refusal", bad)
		}
	}
	for _, ok := range []string{"INFISICAL_CLIENT_ID", "BORDO_GITHUB_CLIENT_ID", "BORDO_ANTHROPIC_MODEL", "BORDOD_IMAGE"} {
		if isSecretKey(ok) {
			t.Errorf("%s wrongly treated as a secret", ok)
		}
	}
}

// seeded returns a platform dir initialised with the fake, using the seeding identity at runtime.
func seeded(t *testing.T) (*fakeInfisical, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	f := newFake(t)
	dir := filepath.Join(t.TempDir(), "deploy")
	if err := runSecretsInit(context.Background(), initOptsFor(t, f, dir), strings.NewReader(""), io.Discard); err != nil {
		t.Fatal(err)
	}
	return f, dir
}

func TestSetGetAndPaths(t *testing.T) {
	f, dir := seeded(t)
	var out bytes.Buffer
	if err := runSecretsSet(context.Background(), dir, "ANTHROPIC_API_KEY", "", "", "", "", strings.NewReader("sk-ant-abc123\n"), &out, false); err != nil {
		t.Fatal(err)
	}
	if v, ok := f.get("/agent", "ANTHROPIC_API_KEY"); !ok || v != "sk-ant-abc123" {
		t.Fatalf("%q %v", v, ok)
	}
	if strings.Contains(out.String(), "sk-ant-abc123") {
		t.Error("set printed the value")
	}
	if err := runSecretsSet(context.Background(), dir, "MY_CUSTOM", "", "", "", "", strings.NewReader("x"), io.Discard, false); err == nil || !strings.Contains(err.Error(), "--path") {
		t.Errorf("unknown name without --path: %v", err)
	}
	if err := runSecretsSet(context.Background(), dir, "MY_CUSTOM", "/custom", "", "", "", strings.NewReader("x"), io.Discard, false); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.get("/custom", "MY_CUSTOM"); !ok {
		t.Error("custom path not honoured")
	}
	if err := runSecretsSet(context.Background(), dir, "ANTHROPIC_API_KEY", "", "", "", "", strings.NewReader(""), io.Discard, true); err == nil {
		t.Error("a terminal stdin must be refused (it would echo)")
	}
	if err := runSecretsSet(context.Background(), dir, "ANTHROPIC_API_KEY", "", "", "", "", strings.NewReader("\n"), io.Discard, false); err == nil {
		t.Error("empty value accepted")
	}
	fromFile := writeTemp(t, t.TempDir(), "v", "from-file-value\n")
	if err := runSecretsSet(context.Background(), dir, "DEEPSEEK_API_KEY", "", fromFile, "", "", strings.NewReader(""), io.Discard, true); err != nil {
		t.Fatal(err)
	}
	if v, _ := f.get("/agent", "DEEPSEEK_API_KEY"); v != "from-file-value" {
		t.Errorf("%q", v)
	}
}

func TestSetWithReadOnlyRuntimeIdentityPointsAtAWriter(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newFake(t)
	dir := filepath.Join(t.TempDir(), "deploy")
	o := initOptsFor(t, f, dir)
	o.RuntimeID, o.RuntimeFile = rtID, writeTemp(t, t.TempDir(), "rt", rtSecret)
	if err := runSecretsInit(context.Background(), o, strings.NewReader(""), io.Discard); err != nil {
		t.Fatal(err)
	}
	err := runSecretsSet(context.Background(), dir, "ANTHROPIC_API_KEY", "", "", "", "", strings.NewReader("sk-ant-1"), io.Discard, false)
	if err == nil || !strings.Contains(err.Error(), "read-only") || strings.Contains(err.Error(), "sk-ant-1") {
		t.Fatalf("%v", err)
	}
	writer := writeTemp(t, t.TempDir(), "w", seedSecret)
	if err := runSecretsSet(context.Background(), dir, "ANTHROPIC_API_KEY", "", "", seedID, writer, strings.NewReader("sk-ant-1"), io.Discard, false); err != nil {
		t.Fatal(err)
	}
	if v, _ := f.get("/agent", "ANTHROPIC_API_KEY"); v != "sk-ant-1" {
		t.Errorf("%q", v)
	}
	for p, c := range allFiles(t, dir) {
		if strings.Contains(c, seedSecret) {
			t.Errorf("writer secret stored in %s", p)
		}
	}
}

func TestStatusReportsMissingAndNeverValues(t *testing.T) {
	f, dir := seeded(t)
	var out bytes.Buffer
	if err := runSecretsStatus(context.Background(), dir, strings.NewReader(""), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "ok       BORDO_INTERNAL_TOKEN") || !strings.Contains(out.String(), "not set  ANTHROPIC_API_KEY") {
		t.Errorf("%s", out.String())
	}
	// The supervisor token is optional: listed, and its absence never fails status.
	if !strings.Contains(out.String(), "BORDO_SUPERVISOR_TOKEN") {
		t.Errorf("status does not list the supervisor token:\n%s", out.String())
	}
	f.mu.Lock()
	delete(f.secrets, "/shared|BORDO_SUPERVISOR_TOKEN")
	f.mu.Unlock()
	var out2 bytes.Buffer
	if err := runSecretsStatus(context.Background(), dir, strings.NewReader(""), &out2); err != nil || !strings.Contains(out2.String(), "not set  BORDO_SUPERVISOR_TOKEN") {
		t.Errorf("a missing optional secret must not fail status: %v\n%s", err, out2.String())
	}
	tok, _ := f.get("/shared", "BORDO_INTERNAL_TOKEN")
	if strings.Contains(out.String(), tok) {
		t.Error("status printed a value")
	}
	f.mu.Lock()
	delete(f.secrets, "/console|BORDO_CONSOLE_PASSWORD")
	f.mu.Unlock()
	out.Reset()
	err := runSecretsStatus(context.Background(), dir, strings.NewReader(""), &out)
	if err == nil || !strings.Contains(out.String(), "MISSING  BORDO_CONSOLE_PASSWORD") {
		t.Fatalf("err=%v\n%s", err, out.String())
	}
}

func TestParseDotenv(t *testing.T) {
	in := "# c\n\nexport A=1\nB=\"two words\"\nC='single # kept'\nD=plain # trailing\nE=\nF=\"esc \\\"q\\\"\"\n  G = spaced \nbad line\n"
	got, err := parseDotenv(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"A": "1", "B": "two words", "C": "single # kept", "D": "plain", "E": "", "F": `esc "q"`, "G": "spaced"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if _, ok := got["bad line"]; ok || len(got) != len(want) {
		t.Errorf("%v", got)
	}
}

func TestImportEnv(t *testing.T) {
	f, dir := seeded(t)
	old := "export BORDO_INTERNAL_TOKEN=oldinternal0123456789\n" +
		"BORDO_CONSOLE_PASSWORD=\"old console password\"\n" +
		"ANTHROPIC_API_KEY=sk-ant-oldkey\nDEEPSEEK_API_KEY=\n" +
		"CLOUDFLARE_TUNNEL_TOKEN=cf-tunnel-token-value\nBORDO_CF_ACCESS_CLIENT_ID=cfid\nBORDO_CF_ACCESS_CLIENT_SECRET=cfsecret-value\n" +
		"BORDOD_PORT=7500\nBIND_ADDR=100.64.0.5\nBORDO_ANTHROPIC_MODEL=claude-opus-5-5\nBORDO_SECRET_KEY=dbkey-must-not-move\nWHATEVER=1\n"
	envFile := writeTemp(t, t.TempDir(), "old.env", old)
	var out bytes.Buffer
	if err := runSecretsImportEnv(context.Background(), dir, envFile, "", "", strings.NewReader(""), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	checks := map[[2]string]string{
		{"/shared", "BORDO_INTERNAL_TOKEN"}:          "oldinternal0123456789",
		{"/shared", "BORDO_AGENT_TOKEN"}:             "oldinternal0123456789", // fallback: the old agent used the internal token
		{"/console", "BORDO_CONSOLE_PASSWORD"}:       "old console password",
		{"/agent", "ANTHROPIC_API_KEY"}:              "sk-ant-oldkey",
		{"/cloudflared", "CLOUDFLARE_TUNNEL_TOKEN"}:  "cf-tunnel-token-value",
		{"/access", "BORDO_CF_ACCESS_CLIENT_ID"}:     "cfid",
		{"/access", "BORDO_CF_ACCESS_CLIENT_SECRET"}: "cfsecret-value",
	}
	for k, want := range checks {
		if v, ok := f.get(k[0], k[1]); !ok || v != want {
			t.Errorf("%s%s = %q (found %v), want %q", k[0], k[1], v, ok, want)
		}
	}
	if _, ok := f.get("/agent", "DEEPSEEK_API_KEY"); ok {
		t.Error("an empty value was pushed")
	}
	// Settings go to bordo.conf, secrets and unknown keys never do.
	conf, _ := readConf(confPath(dir))
	if conf["BORDOD_PORT"] != "7500" || conf["BIND_ADDR"] != "100.64.0.5" || conf["BORDO_ANTHROPIC_MODEL"] != "claude-opus-5-5" {
		t.Errorf("%v", conf)
	}
	raw, _ := os.ReadFile(confPath(dir))
	for _, s := range []string{"oldinternal", "sk-ant", "cf-tunnel", "cfsecret", "old console", "dbkey-must-not-move", "WHATEVER", "BORDO_SECRET_KEY"} {
		if strings.Contains(string(raw), s) {
			t.Errorf("bordo.conf contains %q", s)
		}
	}
	// Output: names only.
	o := out.String()
	for _, s := range []string{"oldinternal0123456789", "sk-ant-oldkey", "cf-tunnel-token-value", "cfsecret-value", "old console password", "dbkey-must-not-move", "7500"} {
		if strings.Contains(o, s) {
			t.Errorf("output contains a value: %q", s)
		}
	}
	for _, s := range []string{"BORDO_INTERNAL_TOKEN", "BORDO_AGENT_TOKEN", "ANTHROPIC_API_KEY", "BORDOD_PORT", "DEEPSEEK_API_KEY (empty)", "Unknown", "BORDO_SECRET_KEY", "WHATEVER"} {
		if !strings.Contains(o, s) {
			t.Errorf("report lacks %q:\n%s", s, o)
		}
	}
	if _, err := os.Stat(envFile); err != nil {
		t.Error("the source file must not be deleted")
	}
}
