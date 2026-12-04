package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hasangenc0/bordo/agent/internal/mcpclient"
	"github.com/hasangenc0/bordo/agent/internal/tools"
)

// testGitHubLogin, when set, is the GitHub login newEnvAt gives the integrations (a restart in a test
// builds a new instance, so it has to be injected rather than assigned afterwards).
var testGitHubLogin githubLogin

// fakeGitHub is a control plane that holds (or does not hold) a GitHub login.
type fakeGitHub struct {
	mu        sync.Mutex
	tok       string
	connected bool
	err       error
	calls     int
}

func (f *fakeGitHub) Token(context.Context) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.tok, f.connected && f.err == nil, f.err
}

func (f *fakeGitHub) set(tok string, connected bool) {
	f.mu.Lock()
	f.tok, f.connected, f.err = tok, connected, nil
	f.mu.Unlock()
}

func (f *fakeGitHub) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

const ghToken1, ghToken2 = "gho_connected_token_AAAA1111", "gho_rotated_token_BBBB2222"

func (e *env) accept(tokens ...string) {
	e.w.mu.Lock()
	e.w.valid = map[string]bool{}
	for _, t := range tokens {
		e.w.valid[t] = true
	}
	e.w.mu.Unlock()
}

// newGitHubEnv is an environment whose catalog has a "github" entry pointing at the fake MCP server.
func newGitHubEnv(t *testing.T, fake *fakeGitHub) *env {
	t.Helper()
	testGitHubLogin = fake
	t.Cleanup(func() { testGitHubLogin = nil })
	e := newEnv(t)
	useCatalog(t, catalogEntry{ID: "github", Name: "GitHub", Description: "d", Category: "Code", Auth: "github", URL: e.serverURL(), Token: bearer})
	return e
}

func serverState(t *testing.T, e *env, name string) map[string]any {
	t.Helper()
	s := e.state(name)
	if s == nil {
		t.Fatalf("server %q is not listed", name)
	}
	return s
}

func TestGitHubServerUsesTheConnectedLoginAsItsBearer(t *testing.T) {
	fake := &fakeGitHub{tok: ghToken1, connected: true}
	e := newGitHubEnv(t, fake)
	e.accept(ghToken1) // the MCP server only answers to the control plane's token

	code, out := e.do("POST", "/integrations/mcp/catalog", map[string]any{"id": "github"})
	if code != 201 || out["state"] != "connected" || out["auth"] != "github" || out["tools"] != float64(1) || out["auto_approve"] != false {
		t.Fatalf("%d %v", code, out)
	}
	// Nothing about the login is stored: not in the vault, not in the config file.
	if _, err := e.vault().Get("github"); err == nil {
		t.Fatal("the GitHub token was copied into the vault")
	}
	cfg, _ := os.ReadFile(filepath.Join(e.home, "mcp-app.json"))
	if !strings.Contains(string(cfg), `"auth": "github"`) {
		t.Fatalf("the non-secret marker is missing: %s", cfg)
	}
	e.assertNoSecrets(ghToken1)

	// The catalog reports it as installed, and the list shows the same kind.
	_, list := e.do("GET", "/integrations/catalog", nil)
	if m := list["entries"].([]any)[0].(map[string]any); m["installed"] != true || m["state"] != "connected" {
		t.Fatalf("%v", m)
	}
	if s := serverState(t, e, "github"); s["auth"] != "github" {
		t.Fatalf("%v", s)
	}
}

func TestARotatedLoginIsPickedUpWithoutARestart(t *testing.T) {
	t.Run("after the cache expires", func(t *testing.T) {
		old := githubTokenTTL
		githubTokenTTL = 10 * time.Millisecond
		t.Cleanup(func() { githubTokenTTL = old })
		fake := &fakeGitHub{tok: ghToken1, connected: true}
		e := newGitHubEnv(t, fake)
		e.accept(ghToken1)
		if code, out := e.do("POST", "/integrations/mcp/catalog", map[string]any{"id": "github"}); code != 201 || out["state"] != "connected" {
			t.Fatalf("%d %v", code, out)
		}
		fake.set(ghToken2, true)
		e.accept(ghToken2) // the old token no longer works
		time.Sleep(30 * time.Millisecond)
		if code, out := e.do("POST", "/integrations/mcp/github/reconnect", nil); code != 200 || out["state"] != "connected" {
			t.Fatalf("%d %v", code, out)
		}
		e.assertNoSecrets(ghToken1, ghToken2)
	})
	t.Run("after a 401 within the cache window", func(t *testing.T) {
		fake := &fakeGitHub{tok: ghToken1, connected: true}
		e := newGitHubEnv(t, fake)
		e.accept(ghToken1)
		if code, out := e.do("POST", "/integrations/mcp/catalog", map[string]any{"id": "github"}); code != 201 || out["state"] != "connected" {
			t.Fatalf("%d %v", code, out)
		}
		// The login is replaced while the 60 s cache still holds the old token: the 401 must make
		// the source ask the control plane again instead of failing.
		fake.set(ghToken2, true)
		e.accept(ghToken2)
		if code, out := e.do("POST", "/integrations/mcp/github/reconnect", nil); code != 200 || out["state"] != "connected" {
			t.Fatalf("%d %v", code, out)
		}
		e.assertNoSecrets(ghToken1, ghToken2)
	})
}

func TestAddingGitHubWhenItIsNotConnectedAsksToConnectFirst(t *testing.T) {
	fake := &fakeGitHub{}
	e := newGitHubEnv(t, fake)
	code, out := e.do("POST", "/integrations/mcp/catalog", map[string]any{"id": "github"})
	if code != 409 || out["code"] != "github_not_connected" || !strings.Contains(out["error"].(string), "not connected") {
		t.Fatalf("%d %v", code, out)
	}
	if e.state("github") != nil {
		t.Fatal("a server was added anyway")
	}
	cfg, _ := os.ReadFile(filepath.Join(e.home, "mcp-app.json"))
	if strings.Contains(string(cfg), "github") {
		t.Fatalf("saved anyway: %s", cfg)
	}
	// Other errors keep the plain shape: no "code".
	code, out = e.do("POST", "/integrations/mcp/catalog", map[string]any{"id": "nope"})
	if code != 400 || out["code"] != nil {
		t.Fatalf("%d %v", code, out)
	}
	// A control plane that cannot be asked is a 502, not a claim that GitHub is disconnected.
	fake.mu.Lock()
	fake.err = errors.New("boom with " + ghToken1)
	fake.mu.Unlock()
	code, out = e.do("POST", "/integrations/mcp/catalog", map[string]any{"id": "github"})
	if code != 502 || out["code"] != nil {
		t.Fatalf("%d %v", code, out)
	}
	e.assertNoSecrets(ghToken1)
}

func TestLosingTheLoginMeansSignInAgainNotACrash(t *testing.T) {
	fake := &fakeGitHub{tok: ghToken1, connected: true}
	e := newGitHubEnv(t, fake)
	e.accept(ghToken1)
	if code, out := e.do("POST", "/integrations/mcp/catalog", map[string]any{"id": "github"}); code != 201 || out["state"] != "connected" {
		t.Fatalf("%d %v", code, out)
	}
	fake.set("", false) // GitHub disconnected in Bordo
	if src := e.i.githubSourceFor("github"); src != nil {
		src.Invalidate(ghToken1) // as the transport does on a 401
	}
	code, out := e.do("POST", "/integrations/mcp/github/reconnect", nil)
	if code != 200 || out["state"] != "needs_auth" {
		t.Fatalf("%d %v", code, out)
	}
	msg, _ := out["error"].(string)
	if !strings.Contains(msg, "not connected") || !strings.Contains(msg, "personal access token") {
		t.Fatalf("the hint must say what happened and the way out: %q", msg)
	}
	// Connecting again fixes it.
	fake.set(ghToken1, true)
	if code, out = e.do("POST", "/integrations/mcp/github/reconnect", nil); code != 200 || out["state"] != "connected" {
		t.Fatalf("%d %v", code, out)
	}
	e.assertNoSecrets(ghToken1)
}

func TestARejectedLoginIsNeedsAuthWithThePersonalTokenHint(t *testing.T) {
	// GitHub's MCP server may refuse tokens minted by a third-party OAuth app. The app must be told
	// to offer the personal-token route, and the server must not claim to be connected.
	fake := &fakeGitHub{tok: ghToken1, connected: true}
	e := newGitHubEnv(t, fake)
	e.accept("some-other-token")
	code, out := e.do("POST", "/integrations/mcp/catalog", map[string]any{"id": "github"})
	if code != 201 || out["state"] != "needs_auth" || out["state"] == "connected" {
		t.Fatalf("%d %v", code, out)
	}
	msg, _ := out["error"].(string)
	if !strings.Contains(msg, "personal access token") || !strings.Contains(msg, "did not accept") {
		t.Fatalf("%q", msg)
	}
	if s := serverState(t, e, "github"); s["state"] != "needs_auth" || s["tools"] != float64(0) {
		t.Fatalf("%v", s)
	}
	e.assertNoSecrets(ghToken1)
}

func TestGitHubServerComesBackAfterARestart(t *testing.T) {
	fake := &fakeGitHub{tok: ghToken1, connected: true}
	testGitHubLogin = fake
	t.Cleanup(func() { testGitHubLogin = nil })
	t.Setenv("BORDO_TOKEN", testServiceToken)
	w := newWorld(t)
	home := t.TempDir()
	e1 := newEnvAt(t, w, home, nil)
	useCatalog(t, catalogEntry{ID: "github", Name: "GitHub", Description: "d", Category: "Code", Auth: "github", URL: e1.serverURL(), Token: bearer})
	e1.accept(ghToken1)
	if code, out := e1.do("POST", "/integrations/mcp/catalog", map[string]any{"id": "github"}); code != 201 || out["state"] != "connected" {
		t.Fatalf("%d %v", code, out)
	}
	e1.mgr.Close()

	// A new process over the same home: the token source is re-attached from the saved marker alone.
	e2 := newEnvAt(t, w, home, nil)
	if s := serverState(t, e2, "github"); s["state"] != "connected" || s["auth"] != "github" {
		t.Fatalf("after the restart: %v", s)
	}
	e2.assertNoSecrets(ghToken1)
}

func TestPastingATokenStillWorksForGitHub(t *testing.T) {
	fake := &fakeGitHub{tok: ghToken1, connected: true}
	e := newGitHubEnv(t, fake)
	const pat = "ghp_pasted_personal_token_CCCC3333"
	e.accept(pat)
	code, out := e.do("POST", "/integrations/mcp/catalog", map[string]any{"id": "github", "token": pat})
	if code != 201 || out["state"] != "connected" || out["auth"] != "header" {
		t.Fatalf("%d %v", code, out)
	}
	if fake.callCount() != 0 {
		t.Fatalf("the control plane was asked %d times although a token was pasted", fake.callCount())
	}
	cred, err := e.vault().Get("github")
	if err != nil || cred.Headers["Authorization"] != "Bearer "+pat {
		t.Fatalf("%v %v", cred, err)
	}
	e.assertNoSecrets(pat)
	// A bad pasted token is still rejected the way the token path always did.
	if code, _ := e.do("POST", "/integrations/mcp/catalog", map[string]any{"id": "github", "token": "has space"}); code != 400 {
		t.Fatalf("%d", code)
	}
}

func TestSignInEndpointRefusesAGitHubServer(t *testing.T) {
	fake := &fakeGitHub{tok: ghToken1, connected: true}
	e := newGitHubEnv(t, fake)
	e.accept(ghToken1)
	e.do("POST", "/integrations/mcp/catalog", map[string]any{"id": "github"})
	code, out := e.do("POST", "/integrations/mcp/github/oauth/start", map[string]any{"redirect_uri": "bordo://oauth/callback"})
	if code != 400 || !strings.Contains(out["error"].(string), "GitHub") {
		t.Fatalf("%d %v", code, out)
	}
}

func TestGitHubEntryNeedsTheTokenFallbackInTheCatalog(t *testing.T) {
	good := catalogEntry{ID: "gh", Name: "GitHub", Description: "d", Category: "c", Auth: "github", URL: "https://a.example/mcp", Token: bearer}
	if err := validateCatalog([]catalogEntry{good}); err != nil {
		t.Fatalf("a github entry with its fallback must be valid: %v", err)
	}
	noToken := good
	noToken.Token = nil
	if validateCatalog([]catalogEntry{noToken}) == nil {
		t.Error("a github entry without the personal-token fallback was accepted")
	}
	entries, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if e.ID == "github" {
			found = e.Auth == "github" && e.Token != nil
		}
	}
	if !found {
		t.Error("the embedded catalog's github entry is not auth github with a token fallback")
	}
}

func TestGitHubTokensCacheForTheTTLAndRefetchAfterInvalidate(t *testing.T) {
	fake := &fakeGitHub{tok: ghToken1, connected: true}
	now := time.Unix(1000, 0)
	g := newGitHubTokens(fake)
	g.now = func() time.Time { return now }
	ctx := context.Background()
	for k := 0; k < 3; k++ {
		if tok, err := g.Token(ctx); err != nil || tok != ghToken1 {
			t.Fatalf("%q %v", tok, err)
		}
	}
	if fake.callCount() != 1 {
		t.Fatalf("calls within the TTL: %d, want 1", fake.callCount())
	}
	now = now.Add(61 * time.Second)
	g.Token(ctx)
	if fake.callCount() != 2 {
		t.Fatalf("calls after the TTL: %d, want 2", fake.callCount())
	}
	g.Invalidate(ghToken1)
	fake.set(ghToken2, true)
	if tok, _ := g.Token(ctx); tok != ghToken2 || fake.callCount() != 3 {
		t.Fatalf("after invalidate: %q, %d calls", tok, fake.callCount())
	}
	// An invalidation of a token we no longer hold does not throw away the current one.
	g.Invalidate("some-older-token")
	g.Token(ctx)
	if fake.callCount() != 3 {
		t.Fatalf("a stale invalidation caused a fetch: %d", fake.callCount())
	}
	fake.set("", false)
	g.Invalidate(ghToken2)
	if _, err := g.Token(ctx); !errors.Is(err, mcpclient.ErrNeedsAuth) {
		t.Fatalf("not connected must surface as ErrNeedsAuth, got %v", err)
	}
	if nc, _ := g.state(); !nc {
		t.Fatal("state did not record the lost login")
	}
}

func TestControlPlaneGitHubLogin(t *testing.T) {
	var status int
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/github/token" || r.Header.Get("Authorization") != "Bearer cp-secret" {
			http.Error(w, "no", http.StatusTeapot)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	login := &cpGitHubLogin{cp: tools.NewCPClient(srv.URL, "cp-secret")}
	ctx := context.Background()

	status, body = 200, `{"token":"`+ghToken1+`","type":"user"}`
	if tok, ok, err := login.Token(ctx); err != nil || !ok || tok != ghToken1 {
		t.Fatalf("%q %v %v", tok, ok, err)
	}
	status, body = 404, `{"error":"github not configured"}`
	if _, ok, err := login.Token(ctx); err != nil || ok {
		t.Fatalf("404 means not connected, not an error: %v %v", ok, err)
	}
	status, body = 500, `{"error":"database is on fire `+ghToken1+`"}`
	_, ok, err := login.Token(ctx)
	if err == nil || ok || strings.Contains(err.Error(), ghToken1) || strings.Contains(err.Error(), "fire") {
		t.Fatalf("a server error must be generic and leak nothing: %v", err)
	}
}
