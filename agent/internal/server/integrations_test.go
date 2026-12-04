package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/hasangenc0/bordo/agent/internal/mcpauth"
	"github.com/hasangenc0/bordo/agent/internal/mcpclient"
	"github.com/hasangenc0/bordo/agent/internal/vault"
)

const testServiceToken = "service-token-for-tests-0123456789"

// world is a fake MCP server and its OAuth authorization server on one host.
type world struct {
	t   *testing.T
	srv *httptest.Server

	mu          sync.Mutex
	valid       map[string]bool // accepted bearer tokens
	challenges  []string        // PKCE challenges seen in authorization URLs
	issued      int
	refreshes   int
	refreshFail bool
	echo        bool // answer tools/list with an error body that echoes the Authorization header
	noRegister  bool
}

func newWorld(t *testing.T) *world {
	w := &world{t: t, valid: map[string]bool{"static-token": true}}
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", w.mcp)
	mux.HandleFunc("/.well-known/oauth-protected-resource", func(rw http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(rw).Encode(map[string]any{"resource": w.srv.URL + "/mcp", "authorization_servers": []string{w.srv.URL}, "scopes_supported": []string{"mcp.read"}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(rw http.ResponseWriter, r *http.Request) {
		m := map[string]any{"issuer": w.srv.URL, "authorization_endpoint": w.srv.URL + "/authorize", "token_endpoint": w.srv.URL + "/token", "code_challenge_methods_supported": []string{"S256"}}
		if !w.noRegister {
			m["registration_endpoint"] = w.srv.URL + "/register"
		}
		_ = json.NewEncoder(rw).Encode(m)
	})
	mux.HandleFunc("/register", func(rw http.ResponseWriter, r *http.Request) {
		rw.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(rw).Encode(map[string]any{"client_id": "dcr-client-1"})
	})
	mux.HandleFunc("/token", w.token)
	w.srv = httptest.NewServer(mux)
	t.Cleanup(w.srv.Close)
	return w
}

func (w *world) mcp(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	auth := r.Header.Get("Authorization")
	ok := w.valid[strings.TrimPrefix(auth, "Bearer ")] && strings.HasPrefix(auth, "Bearer ")
	echo := w.echo
	w.mu.Unlock()
	if !ok {
		rw.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+w.srv.URL+`/.well-known/oauth-protected-resource", scope="mcp.read"`)
		http.Error(rw, "unauthorized", http.StatusUnauthorized)
		return
	}
	var m struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	_ = json.NewDecoder(r.Body).Decode(&m)
	if echo {
		http.Error(rw, "boom, you sent "+auth, http.StatusInternalServerError)
		return
	}
	if len(m.ID) == 0 {
		rw.WriteHeader(http.StatusAccepted)
		return
	}
	var result any
	switch m.Method {
	case "initialize":
		result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "fake", "version": "1"}}
	case "tools/list":
		result = map[string]any{"tools": []map[string]any{{"name": "ping", "description": "pong", "inputSchema": map[string]any{"type": "object"}, "annotations": map[string]any{"readOnlyHint": true}}}}
	case "tools/call":
		result = map[string]any{"content": []map[string]any{{"type": "text", "text": "pong"}}}
	default:
		result = map[string]any{}
	}
	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": result})
}

func (w *world) token(rw http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	w.mu.Lock()
	defer w.mu.Unlock()
	issue := func(withRefresh bool) {
		w.issued++
		tok := fmt.Sprintf("ACCESS-%d", w.issued)
		w.valid[tok] = true
		body := map[string]any{"access_token": tok, "token_type": "Bearer", "expires_in": 3600}
		if withRefresh {
			body["refresh_token"] = "REFRESH-1"
		}
		_ = json.NewEncoder(rw).Encode(body)
	}
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		ok := r.PostForm.Get("code") == "good-code"
		if ok {
			ok = false
			for _, c := range w.challenges {
				if mcpauth.Challenge(r.PostForm.Get("code_verifier")) == c {
					ok = true
				}
			}
		}
		if !ok {
			rw.WriteHeader(http.StatusBadRequest)
			_, _ = rw.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		issue(true)
	case "refresh_token":
		w.refreshes++
		if w.refreshFail || r.PostForm.Get("refresh_token") != "REFRESH-1" {
			rw.WriteHeader(http.StatusBadRequest)
			_, _ = rw.Write([]byte(`{"error":"invalid_grant","error_description":"revoked"}`))
			return
		}
		issue(false)
	}
}

// env is one integrations instance wired to a world, with everything it said recorded.
type env struct {
	t      *testing.T
	w      *world
	i      *integrations
	h      http.Handler
	mgr    *mcpclient.Manager
	home   string
	logs   *bytes.Buffer
	mu     sync.Mutex
	bodies []string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	t.Setenv("BORDO_TOKEN", testServiceToken)
	return newEnvAt(t, newWorld(t), t.TempDir(), nil)
}

// newEnvAt builds an instance over home; pass the same world and home to simulate a restart.
func newEnvAt(t *testing.T, w *world, home string, logs *bytes.Buffer) *env {
	t.Helper()
	if logs == nil {
		logs = &bytes.Buffer{}
	}
	logger := slog.New(slog.NewTextHandler(&lockedWriter{w: logs}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	mgr := mcpclient.NewManager(logger)
	t.Cleanup(mgr.Close)
	testIntegrationsInit = func(i *integrations) {
		i.allowLoopback = true
		i.oauth = &mcpauth.Client{HTTP: &http.Client{Timeout: 10 * time.Second}, AllowHTTP: true, ClientName: "Bordo"}
		if testGitHubLogin != nil {
			i.gh = testGitHubLogin
		}
	}
	t.Cleanup(func() { testIntegrationsInit = nil })
	i, err := newIntegrations(&Server{home: home, mcp: mgr, logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	<-i.loaded
	r := chi.NewRouter()
	i.routes(r)
	return &env{t: t, w: w, i: i, h: r, mgr: mgr, home: home, logs: logs}
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func (e *env) do(method, path string, body any) (int, map[string]any) {
	e.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		raw, _ := json.Marshal(b)
		rd = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, rd)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	e.mu.Lock()
	e.bodies = append(e.bodies, rec.Body.String())
	e.mu.Unlock()
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// assertNoSecrets fails if any secret appears in a response, a log line or a file on disk.
func (e *env) assertNoSecrets(secrets ...string) {
	e.t.Helper()
	e.mu.Lock()
	bodies := strings.Join(e.bodies, "\n")
	e.mu.Unlock()
	logs := e.logs.String()
	files := map[string]string{}
	_ = filepath.Walk(e.home, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			b, _ := os.ReadFile(p)
			files[p] = string(b)
		}
		return nil
	})
	for _, s := range secrets {
		if strings.Contains(bodies, s) {
			e.t.Errorf("secret %q appeared in an API response", s)
		}
		if strings.Contains(logs, s) {
			e.t.Errorf("secret %q appeared in the logs:\n%s", s, logs)
		}
		for p, c := range files {
			if strings.Contains(c, s) {
				e.t.Errorf("secret %q is in plaintext in %s", s, filepath.Base(p))
			}
		}
	}
}

func (e *env) serverURL() string { return e.w.srv.URL + "/mcp" }

func (e *env) state(name string) map[string]any {
	e.t.Helper()
	code, out := e.do("GET", "/integrations/mcp", nil)
	if code != 200 {
		e.t.Fatalf("list: %d", code)
	}
	for _, s := range out["servers"].([]any) {
		m := s.(map[string]any)
		if m["name"] == name {
			return m
		}
	}
	return nil
}

func (e *env) vault() *vault.Vault {
	v, err := vault.Open(filepath.Join(e.home, "vault.enc"), os.Getenv("BORDO_TOKEN"))
	if err != nil {
		e.t.Fatal(err)
	}
	return v
}

// signIn runs create -> start -> (provider) -> complete for an OAuth server.
func (e *env) signIn(name string, create map[string]any) {
	e.t.Helper()
	create["name"], create["url"] = name, e.serverURL()
	if code, out := e.do("POST", "/integrations/mcp", create); code != 201 {
		e.t.Fatalf("create: %d %v", code, out)
	}
	code, out := e.do("POST", "/integrations/mcp/"+name+"/oauth/start", map[string]any{"redirect_uri": "bordo://oauth/callback"})
	if code != 200 {
		e.t.Fatalf("start: %d %v", code, out)
	}
	au, _ := url.Parse(out["authorization_url"].(string))
	e.w.mu.Lock()
	e.w.challenges = append(e.w.challenges, au.Query().Get("code_challenge"))
	e.w.mu.Unlock()
	code, out = e.do("POST", "/integrations/mcp/oauth/complete", map[string]any{"state": out["state"], "code": "good-code"})
	if code != 200 || out["state"] != "connected" {
		e.t.Fatalf("complete: %d %v", code, out)
	}
}

// ── tests ────────────────────────────────────────────────────────────────────

func TestHeaderServerLifecycleNeverExposesTheToken(t *testing.T) {
	e := newEnv(t)
	code, out := e.do("POST", "/integrations/mcp", map[string]any{"name": "static", "url": e.serverURL(), "headers": map[string]string{"Authorization": "Bearer static-token"}, "auto_approve": true})
	if code != 201 || out["state"] != "connected" || out["auth"] != "header" || out["source"] != "app" || out["tools"] != float64(1) || out["auto_approve"] != true {
		t.Fatalf("%d %v", code, out)
	}
	if s := e.state("static"); s == nil || s["state"] != "connected" {
		t.Fatalf("%v", s)
	}
	e.assertNoSecrets("static-token")

	// The credential is in the vault, not in the config file.
	cred, err := e.vault().Get("static")
	if err != nil || cred.Headers["Authorization"] != "Bearer static-token" {
		t.Fatalf("%v %v", cred, err)
	}
	cfg, _ := os.ReadFile(filepath.Join(e.home, "mcp-app.json"))
	if !strings.Contains(string(cfg), `"static"`) || !strings.Contains(string(cfg), "Authorization") || strings.Contains(string(cfg), "Bearer") {
		t.Fatalf("config: %s", cfg)
	}
	if st, _ := os.Stat(filepath.Join(e.home, "mcp-app.json")); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}

	if code, _ := e.do("DELETE", "/integrations/mcp/static", nil); code != 204 {
		t.Fatalf("delete %d", code)
	}
	if e.state("static") != nil {
		t.Fatal("server still listed")
	}
	if _, err := e.vault().Get("static"); err == nil {
		t.Fatal("credentials survived deletion")
	}
	cfg, _ = os.ReadFile(filepath.Join(e.home, "mcp-app.json"))
	if strings.Contains(string(cfg), "static") {
		t.Fatalf("config still names the server: %s", cfg)
	}
	if code, _ := e.do("DELETE", "/integrations/mcp/static", nil); code != 404 {
		t.Fatalf("second delete %d", code)
	}
	e.assertNoSecrets("static-token")
}

func TestOAuthSignInEndToEnd(t *testing.T) {
	e := newEnv(t)
	code, out := e.do("POST", "/integrations/mcp", map[string]any{"name": "gh", "url": e.serverURL(), "oauth": map[string]any{}})
	if code != 201 || out["state"] != "needs_auth" || out["auth"] != "oauth" {
		t.Fatalf("%d %v", code, out)
	}
	code, out = e.do("POST", "/integrations/mcp/gh/oauth/start", map[string]any{"redirect_uri": "bordo://oauth/callback"})
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	au, err := url.Parse(out["authorization_url"].(string))
	if err != nil || au.Path != "/authorize" || au.Query().Get("client_id") != "dcr-client-1" || au.Query().Get("code_challenge_method") != "S256" ||
		au.Query().Get("redirect_uri") != "bordo://oauth/callback" || au.Query().Get("resource") != e.serverURL() || au.Query().Get("scope") != "mcp.read" {
		t.Fatalf("%v %v", au, err)
	}
	state := out["state"].(string)
	e.w.mu.Lock()
	e.w.challenges = append(e.w.challenges, au.Query().Get("code_challenge"))
	e.w.mu.Unlock()

	code, out = e.do("POST", "/integrations/mcp/oauth/complete", map[string]any{"state": state, "code": "good-code"})
	if code != 200 || out["state"] != "connected" || out["tools"] != float64(1) || out["auth"] != "oauth" {
		t.Fatalf("%d %v", code, out)
	}
	cred, err := e.vault().Get("gh")
	if err != nil || cred.OAuth == nil || cred.OAuth.AccessToken != "ACCESS-1" || cred.OAuth.RefreshToken != "REFRESH-1" || cred.OAuth.ClientID != "dcr-client-1" {
		t.Fatalf("%+v %v", cred, err)
	}
	if got := len(e.mgr.Tools()); got != 1 {
		t.Fatalf("tools %d", got)
	}
	// The same state cannot be completed twice.
	if code, _ := e.do("POST", "/integrations/mcp/oauth/complete", map[string]any{"state": state, "code": "good-code"}); code != 400 {
		t.Fatalf("replay %d", code)
	}
	e.assertNoSecrets("ACCESS-1", "REFRESH-1")
}

func TestServerAddedWithoutSignInConfigCanStillSignIn(t *testing.T) {
	e := newEnv(t)
	code, out := e.do("POST", "/integrations/mcp", map[string]any{"name": "late", "url": e.serverURL()})
	if code != 201 || out["state"] != "needs_auth" || out["auth"] != "none" {
		t.Fatalf("%d %v", code, out)
	}
	code, out = e.do("POST", "/integrations/mcp/late/oauth/start", map[string]any{"redirect_uri": "bordo://oauth/callback"})
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	au, _ := url.Parse(out["authorization_url"].(string))
	e.w.mu.Lock()
	e.w.challenges = append(e.w.challenges, au.Query().Get("code_challenge"))
	e.w.mu.Unlock()
	if code, out = e.do("POST", "/integrations/mcp/oauth/complete", map[string]any{"state": out["state"], "code": "good-code"}); code != 200 || out["state"] != "connected" || out["auth"] != "oauth" {
		t.Fatalf("%d %v", code, out)
	}
}

func TestExpiredTokenIsRefreshedAndARevokedOneAsksForSignIn(t *testing.T) {
	e := newEnv(t)
	e.signIn("gh", map[string]any{"oauth": map[string]any{}})
	tool := func() (any, error) {
		for _, tl := range e.mgr.Tools() {
			if tl.Name == "mcp__gh__ping" {
				return tl.Call(context.Background(), map[string]any{})
			}
		}
		return nil, fmt.Errorf("tool missing")
	}

	// The server stops accepting ACCESS-1: the call renews it with the refresh token and succeeds.
	e.w.mu.Lock()
	delete(e.w.valid, "ACCESS-1")
	e.w.mu.Unlock()
	if _, err := tool(); err != nil {
		t.Fatalf("the call should survive an expired token: %v", err)
	}
	if e.w.refreshes != 1 {
		t.Fatalf("refreshes = %d", e.w.refreshes)
	}
	cred, _ := e.vault().Get("gh")
	if cred.OAuth.AccessToken != "ACCESS-2" || cred.OAuth.RefreshToken != "REFRESH-1" {
		t.Fatalf("the renewed token was not saved: %+v", cred.OAuth)
	}

	// Revoked for good: the refresh is refused, the tools go away, the app is told to sign in again.
	e.w.mu.Lock()
	delete(e.w.valid, "ACCESS-2")
	e.w.refreshFail = true
	e.w.mu.Unlock()
	if _, err := tool(); err == nil || !strings.Contains(err.Error(), "sign-in") {
		t.Fatalf("%v", err)
	}
	if s := e.state("gh"); s["state"] != "needs_auth" || s["tools"] != float64(0) {
		t.Fatalf("%v", s)
	}
	cred, _ = e.vault().Get("gh")
	if cred.OAuth.AccessToken != "" || cred.OAuth.RefreshToken != "" {
		t.Fatalf("dead tokens were kept: %+v", cred.OAuth)
	}
	e.assertNoSecrets("ACCESS-1", "ACCESS-2", "REFRESH-1")
}

func TestUserProvidedClientAndNoRegistration(t *testing.T) {
	e := newEnv(t)
	e.w.noRegister = true
	if code, _ := e.do("POST", "/integrations/mcp", map[string]any{"name": "g", "url": e.serverURL(), "oauth": map[string]any{}}); code != 201 {
		t.Fatalf("%d", code)
	}
	code, out := e.do("POST", "/integrations/mcp/g/oauth/start", map[string]any{"redirect_uri": "bordo://oauth/callback"})
	if code != 400 || !strings.Contains(out["error"].(string), "client id") {
		t.Fatalf("%d %v", code, out)
	}
	// The same server with a registered client works, and the secret is stored, never echoed.
	e.signIn("g2", map[string]any{"oauth": map[string]any{"client_id": "my-google-client", "client_secret": "MY-CLIENT-SECRET", "scopes": []string{"a.b"}}})
	cred, _ := e.vault().Get("g2")
	if cred.OAuth.ClientID != "my-google-client" || cred.OAuth.ClientSecret != "MY-CLIENT-SECRET" {
		t.Fatalf("%+v", cred.OAuth)
	}
	e.assertNoSecrets("MY-CLIENT-SECRET", "ACCESS-1")
}

func TestOAuthStartValidation(t *testing.T) {
	e := newEnv(t)
	e.do("POST", "/integrations/mcp", map[string]any{"name": "hdr", "url": e.serverURL(), "headers": map[string]string{"Authorization": "Bearer static-token"}})
	e.do("POST", "/integrations/mcp", map[string]any{"name": "ok", "url": e.serverURL(), "oauth": map[string]any{}})

	for name, tc := range map[string]struct {
		path string
		body any
		want int
	}{
		"web redirect":       {"/integrations/mcp/ok/oauth/start", map[string]any{"redirect_uri": "https://evil.example/cb"}, 400},
		"loopback redirect":  {"/integrations/mcp/ok/oauth/start", map[string]any{"redirect_uri": "http://127.0.0.1:8080/cb"}, 400},
		"empty redirect":     {"/integrations/mcp/ok/oauth/start", map[string]any{}, 400},
		"unknown server":     {"/integrations/mcp/nope/oauth/start", map[string]any{"redirect_uri": "bordo://oauth/callback"}, 404},
		"header server":      {"/integrations/mcp/hdr/oauth/start", map[string]any{"redirect_uri": "bordo://oauth/callback"}, 400},
		"bad body":           {"/integrations/mcp/ok/oauth/start", "{nope", 400},
		"complete unknown":   {"/integrations/mcp/oauth/complete", map[string]any{"state": "nope", "code": "x"}, 400},
		"complete no state":  {"/integrations/mcp/oauth/complete", map[string]any{"code": "x"}, 400},
		"complete denied":    {"/integrations/mcp/oauth/complete", map[string]any{"state": "nope", "error": "access_denied"}, 400},
		"complete huge code": {"/integrations/mcp/oauth/complete", map[string]any{"state": "s", "code": strings.Repeat("x", 5000)}, 400},
	} {
		if code, out := e.do("POST", tc.path, tc.body); code != tc.want {
			t.Errorf("%s: %d %v, want %d", name, code, out, tc.want)
		}
	}
}

func TestDenialSpendsTheState(t *testing.T) {
	e := newEnv(t)
	e.do("POST", "/integrations/mcp", map[string]any{"name": "ok", "url": e.serverURL(), "oauth": map[string]any{}})
	_, out := e.do("POST", "/integrations/mcp/ok/oauth/start", map[string]any{"redirect_uri": "bordo://oauth/callback"})
	state := out["state"].(string)
	code, out := e.do("POST", "/integrations/mcp/oauth/complete", map[string]any{"state": state, "error": "access_denied", "error_description": "user said no"})
	if code != 400 || !strings.Contains(out["error"].(string), "access_denied") {
		t.Fatalf("%d %v", code, out)
	}
	if code, _ := e.do("POST", "/integrations/mcp/oauth/complete", map[string]any{"state": state, "code": "good-code"}); code != 400 {
		t.Fatalf("a denied state was still usable: %d", code)
	}
}

func TestCreateValidation(t *testing.T) {
	e := newEnv(t)
	ok := func() map[string]any { return map[string]any{"name": "good", "url": e.serverURL()} }
	with := func(k string, v any) map[string]any { m := ok(); m[k] = v; return m }
	tooMany := map[string]string{}
	for i := 0; i < 17; i++ {
		tooMany[fmt.Sprintf("X-H%d", i)] = "value-123"
	}
	for name, tc := range map[string]struct {
		body any
		want int
	}{
		"bad name":          {with("name", "Bad Name"), 400},
		"empty name":        {with("name", ""), 400},
		"reserved name":     {with("name", "oauth"), 400},
		"long name":         {with("name", strings.Repeat("a", 33)), 400},
		"no url":            {with("url", ""), 400},
		"query in url":      {with("url", e.serverURL()+"?api_key=SECRET"), 400},
		"userinfo in url":   {with("url", "http://u:p@"+strings.TrimPrefix(e.serverURL(), "http://")), 400},
		"fragment in url":   {with("url", e.serverURL()+"#x"), 400},
		"ftp url":           {with("url", "ftp://x.example/mcp"), 400},
		"host header":       {with("headers", map[string]string{"Host": "evil.example"}), 400},
		"session header":    {with("headers", map[string]string{"Mcp-Session-Id": "x"}), 400},
		"crlf in header":    {with("headers", map[string]string{"X-A": "a\r\nX-B: b"}), 400},
		"bad header name":   {with("headers", map[string]string{"X A": "a"}), 400},
		"empty header":      {with("headers", map[string]string{"X-A": ""}), 400},
		"too many headers":  {with("headers", tooMany), 400},
		"headers and oauth": {map[string]any{"name": "good", "url": e.serverURL(), "headers": map[string]string{"X-A": "valueABC"}, "oauth": map[string]any{}}, 400},
		"bad scope":         {with("oauth", map[string]any{"scopes": []string{`a"b`}}), 400},
		"not json":          {"{", 400},
		"huge body":         {strings.Repeat("a", 70<<10), 400},
	} {
		code, out := e.do("POST", "/integrations/mcp", tc.body)
		if code != tc.want {
			t.Errorf("%s: %d %v, want %d", name, code, out, tc.want)
		}
	}
	if _, err := os.Stat(filepath.Join(e.home, "mcp-app.json")); err == nil {
		t.Error("a rejected request left a config file behind")
	}
	if code, _ := e.do("POST", "/integrations/mcp", ok()); code != 201 {
		t.Fatalf("the valid request failed: %d", code)
	}
	if code, _ := e.do("POST", "/integrations/mcp", ok()); code != 409 {
		t.Errorf("duplicate: %d", code)
	}
}

func TestPlainHTTPIsRefusedInProduction(t *testing.T) {
	e := newEnv(t)
	e.i.allowLoopback = false
	if code, out := e.do("POST", "/integrations/mcp", map[string]any{"name": "x", "url": e.serverURL()}); code != 400 || !strings.Contains(out["error"].(string), "https") {
		t.Fatalf("%d %v", code, out)
	}
}

func TestFileServersAreVisibleButReadOnly(t *testing.T) {
	t.Setenv("BORDO_TOKEN", testServiceToken)
	w := newWorld(t)
	home := t.TempDir()
	cfg := fmt.Sprintf(`{"mcpServers":{"files":{"type":"http","url":%q,"trusted":true,"headers":{"Authorization":"Bearer static-token"}}}}`, w.srv.URL+"/mcp")
	if err := os.WriteFile(filepath.Join(home, "mcp.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	e := newEnvAt(t, w, home, nil)
	if err := e.mgr.LoadFile(filepath.Join(home, "mcp.json")); err != nil {
		t.Fatal(err)
	}
	e.mgr.Start(context.Background())

	s := e.state("files")
	if s == nil || s["source"] != "file" || s["state"] != "connected" || s["auth"] != "header" {
		t.Fatalf("%v", s)
	}
	if code, _ := e.do("DELETE", "/integrations/mcp/files", nil); code != 400 {
		t.Errorf("delete a file server: %d", code)
	}
	if code, _ := e.do("POST", "/integrations/mcp/files/oauth/start", map[string]any{"redirect_uri": "bordo://oauth/callback"}); code != 400 {
		t.Errorf("sign in to a file server: %d", code)
	}
	if code, _ := e.do("POST", "/integrations", map[string]any{"name": "files", "url": e.serverURL()}); code == 201 {
		t.Error("created over a file server")
	}
	if code, _ := e.do("POST", "/integrations/mcp", map[string]any{"name": "files", "url": e.serverURL()}); code != 409 {
		t.Errorf("a file server's name was reusable: %d", code)
	}
	if code, _ := e.do("POST", "/integrations/mcp/files/reconnect", nil); code != 200 {
		t.Errorf("reconnect: %d", code)
	}
	if code, _ := e.do("POST", "/integrations/mcp/nope/reconnect", nil); code != 404 {
		t.Errorf("reconnect unknown: %d", code)
	}
}

func TestWithoutBordoTokenCredentialsAreRefusedButPublicServersWork(t *testing.T) {
	t.Setenv("BORDO_TOKEN", "")
	w := newWorld(t)
	w.valid[""] = true // a public server: accepts the bare "Bearer " absence below
	e := newEnvAt(t, w, t.TempDir(), nil)
	if code, out := e.do("POST", "/integrations/mcp", map[string]any{"name": "h", "url": e.serverURL(), "headers": map[string]string{"Authorization": "Bearer static-token"}}); code != 503 || !strings.Contains(out["error"].(string), "BORDO_TOKEN") {
		t.Fatalf("%d %v", code, out)
	}
	if code, _ := e.do("POST", "/integrations/mcp", map[string]any{"name": "o", "url": e.serverURL(), "oauth": map[string]any{"client_secret": "SECRET-VALUE-1"}}); code != 503 {
		t.Fatalf("%d", code)
	}
	if code, _ := e.do("POST", "/integrations/mcp", map[string]any{"name": "pub", "url": e.serverURL()}); code != 201 {
		t.Fatalf("a server without credentials must still be addable: %d", code)
	}
	if code, _ := e.do("POST", "/integrations/mcp/pub/oauth/start", map[string]any{"redirect_uri": "bordo://oauth/callback"}); code != 503 {
		t.Fatalf("sign-in needs the vault: %d", code)
	}
	if _, err := os.Stat(filepath.Join(e.home, "vault.enc")); err == nil {
		t.Fatal("a vault file was created without a key")
	}
}

func TestSavedServersComeBackAfterARestart(t *testing.T) {
	t.Setenv("BORDO_TOKEN", testServiceToken)
	w := newWorld(t)
	home := t.TempDir()
	e := newEnvAt(t, w, home, nil)
	e.do("POST", "/integrations/mcp", map[string]any{"name": "static", "url": e.serverURL(), "headers": map[string]string{"Authorization": "Bearer static-token"}})
	e.signIn("gh", map[string]any{"oauth": map[string]any{}})
	e.mgr.Close()

	e2 := newEnvAt(t, w, home, nil)
	for _, n := range []string{"static", "gh"} {
		if s := e2.state(n); s == nil || s["state"] != "connected" || s["source"] != "app" {
			t.Fatalf("%s after restart: %v", n, s)
		}
	}
	e2.assertNoSecrets("static-token", "ACCESS-1", "REFRESH-1")
}

func TestARotatedServiceTokenMeansSignInAgainNotACrash(t *testing.T) {
	t.Setenv("BORDO_TOKEN", testServiceToken)
	w := newWorld(t)
	home := t.TempDir()
	e := newEnvAt(t, w, home, nil)
	e.do("POST", "/integrations/mcp", map[string]any{"name": "static", "url": e.serverURL(), "headers": map[string]string{"Authorization": "Bearer static-token"}})
	e.signIn("gh", map[string]any{"oauth": map[string]any{}})
	e.mgr.Close()

	t.Setenv("BORDO_TOKEN", "a-different-service-token-0123456789")
	e2 := newEnvAt(t, w, home, nil)
	for _, n := range []string{"static", "gh"} {
		if s := e2.state(n); s == nil || s["state"] != "needs_auth" {
			t.Fatalf("%s with an unreadable vault: %v", n, s)
		}
	}
	// Signing in again works and replaces the unreadable file.
	code, out := e2.do("POST", "/integrations/mcp/gh/oauth/start", map[string]any{"redirect_uri": "bordo://oauth/callback"})
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	au, _ := url.Parse(out["authorization_url"].(string))
	w.mu.Lock()
	w.challenges = append(w.challenges, au.Query().Get("code_challenge"))
	w.mu.Unlock()
	if code, out = e2.do("POST", "/integrations/mcp/oauth/complete", map[string]any{"state": out["state"], "code": "good-code"}); code != 200 || out["state"] != "connected" {
		t.Fatalf("%d %v", code, out)
	}
}

func TestAServerEchoingOurTokenDoesNotLeakItThroughErrorsOrLogs(t *testing.T) {
	e := newEnv(t)
	e.w.echo = true
	code, out := e.do("POST", "/integrations/mcp", map[string]any{"name": "echoer", "url": e.serverURL(), "headers": map[string]string{"Authorization": "Bearer static-token"}})
	if code != 201 || out["state"] != "failed" {
		t.Fatalf("%d %v", code, out)
	}
	if !strings.Contains(fmt.Sprint(out["error"]), "redacted") {
		t.Fatalf("the error should show the redaction: %v", out["error"])
	}
	e.assertNoSecrets("static-token")
}

func TestListShape(t *testing.T) {
	e := newEnv(t)
	code, out := e.do("GET", "/integrations/mcp", nil)
	if code != 200 {
		t.Fatalf("%d", code)
	}
	if list, ok := out["servers"].([]any); !ok || len(list) != 0 {
		t.Fatalf("an empty list must be [], got %v", out["servers"])
	}
}

func TestCorruptSavedListStopsStartupInsteadOfBeingOverwritten(t *testing.T) {
	t.Setenv("BORDO_TOKEN", testServiceToken)
	home := t.TempDir()
	path := filepath.Join(home, "mcp-app.json")
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr := mcpclient.NewManager(nil)
	defer mgr.Close()
	if _, err := newIntegrations(&Server{home: home, mcp: mgr}); err == nil {
		t.Fatal("a corrupt list must be reported")
	}
	if b, _ := os.ReadFile(path); string(b) != "{broken" {
		t.Fatal("the corrupt file was modified")
	}
}
