package mcpclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// tokenSrc is a TokenSource the test steers.
type tokenSrc struct {
	mu        sync.Mutex
	tok       string
	err       error
	renewTo   string // what Invalidate switches to; "" means the sign-in is lost
	invalid   []string
	tokenCall int
}

func (s *tokenSrc) Token(context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokenCall++
	if s.err != nil {
		return "", s.err
	}
	return s.tok, nil
}

func (s *tokenSrc) Invalidate(rejected string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.invalid = append(s.invalid, rejected)
	if s.renewTo != "" {
		s.tok, s.renewTo = s.renewTo, ""
		return
	}
	s.tok, s.err = "", ErrNeedsAuth
}

// gate answers 401 unless the bearer token is the valid one, and otherwise serves the fake MCP server.
type gate struct {
	mu    sync.Mutex
	valid string
	hits  []string
	inner *httpFake
}

func (g *gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	got := r.Header.Get("Authorization")
	g.hits = append(g.hits, got)
	valid := g.valid
	g.mu.Unlock()
	if got != "Bearer "+valid {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="https://mcp.example/.well-known/oauth-protected-resource", scope="read write"`)
		http.Error(w, "no", http.StatusUnauthorized)
		return
	}
	g.inner.ServeHTTP(w, r)
}

func newGate(valid string) (*gate, *httptest.Server) {
	g := &gate{valid: valid, inner: &httpFake{st: &fakeState{}}}
	srv := httptest.NewServer(g)
	return g, srv
}

func addApp(t *testing.T, m *Manager, name string, cfg ServerConfig) ServerStatus {
	t.Helper()
	if err := m.AddServer(context.Background(), name, cfg); err != nil {
		t.Fatal(err)
	}
	st, ok := m.ServerStatus(name)
	if !ok {
		t.Fatalf("%s missing", name)
	}
	return st
}

func newMgr(t *testing.T) *Manager {
	t.Helper()
	m := NewManager(nil)
	t.Cleanup(m.Close)
	return m
}

func TestA401BecomesNeedsAuthWithTheChallenge(t *testing.T) {
	_, srv := newGate("secret")
	defer srv.Close()
	m := newMgr(t)
	st := addApp(t, m, "web", ServerConfig{URL: srv.URL, Trusted: true})
	if st.State != "needs_auth" || st.ResourceMetadata != "https://mcp.example/.well-known/oauth-protected-resource" || st.Scope != "read write" {
		t.Fatalf("%+v", st)
	}
	if st.Auth != "none" || st.Source != "app" || len(m.Tools()) != 0 {
		t.Fatalf("%+v tools=%d", st, len(m.Tools()))
	}
}

func TestTokenIsAttachedAndConnects(t *testing.T) {
	g, srv := newGate("tok-1")
	defer srv.Close()
	src := &tokenSrc{tok: "tok-1"}
	m := newMgr(t)
	st := addApp(t, m, "web", ServerConfig{URL: srv.URL, Trusted: true, Auth: src})
	if st.State != "connected" || st.Auth != "oauth" || st.Tools != 14 {
		t.Fatalf("%+v", st)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, h := range g.hits {
		if h != "Bearer tok-1" {
			t.Fatalf("a request carried %q", h)
		}
	}
}

func TestAnExpiredTokenIsRenewedOnceAndTheCallSucceeds(t *testing.T) {
	g, srv := newGate("new")
	defer srv.Close()
	src := &tokenSrc{tok: "old", renewTo: "new"}
	m := newMgr(t)
	st := addApp(t, m, "web", ServerConfig{URL: srv.URL, Trusted: true, Auth: src})
	if st.State != "connected" {
		t.Fatalf("%+v", st)
	}
	if len(src.invalid) != 1 || src.invalid[0] != "old" {
		t.Fatalf("the rejected token was not reported: %v", src.invalid)
	}

	// Mid-session the server starts requiring another token; the next call renews and retries.
	g.mu.Lock()
	g.valid = "newer"
	g.mu.Unlock()
	src.mu.Lock()
	src.renewTo = "newer"
	src.mu.Unlock()
	if r := call(t, m, "mcp__web__write", map[string]any{"text": "hello"}); r["content"] != "hello" {
		t.Fatalf("%v", r)
	}
	if st, _ := m.ServerStatus("web"); st.State != "connected" {
		t.Fatalf("%+v", st)
	}
}

func TestALostSignInMidSessionStopsTheToolsAndAsksForSignIn(t *testing.T) {
	g, srv := newGate("tok")
	defer srv.Close()
	src := &tokenSrc{tok: "tok"} // cannot renew
	m := newMgr(t)
	addApp(t, m, "web", ServerConfig{URL: srv.URL, Trusted: true, Auth: src})
	tool := findTool(t, m, "mcp__web__echo")

	g.mu.Lock()
	g.valid = "revoked-everything"
	g.mu.Unlock()
	_, err := tool.Call(context.Background(), map[string]any{"text": "x"})
	if err == nil || !strings.Contains(err.Error(), "sign-in") {
		t.Fatalf("%v", err)
	}
	st, _ := m.ServerStatus("web")
	if st.State != "needs_auth" || len(m.Tools()) != 0 {
		t.Fatalf("%+v tools=%d", st, len(m.Tools()))
	}
}

func TestNoTokenYetSendsAnUnauthenticatedProbe(t *testing.T) {
	g, srv := newGate("tok")
	defer srv.Close()
	src := &tokenSrc{err: ErrNeedsAuth}
	m := newMgr(t)
	st := addApp(t, m, "web", ServerConfig{URL: srv.URL, Trusted: true, Auth: src})
	if st.State != "needs_auth" || st.ResourceMetadata == "" || st.Auth != "oauth" {
		t.Fatalf("%+v", st)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.hits) == 0 || g.hits[0] != "" {
		t.Fatalf("the probe must carry no Authorization header: %v", g.hits)
	}
}

func TestATransientTokenErrorIsAFailureNotASignInRequest(t *testing.T) {
	_, srv := newGate("tok")
	defer srv.Close()
	m := newMgr(t)
	st := addApp(t, m, "web", ServerConfig{URL: srv.URL, Trusted: true, Auth: &tokenSrc{err: errors.New("disk read error")}})
	if st.State != "failed" || !strings.Contains(st.Error, "disk read error") {
		t.Fatalf("%+v", st)
	}
}

func TestStatusNeverShowsURLCredentials(t *testing.T) {
	_, srv := newGate("tok")
	defer srv.Close()
	m := newMgr(t)
	st := addApp(t, m, "web", ServerConfig{URL: strings.Replace(srv.URL, "http://", "http://user:pw@", 1) + "/mcp?api_key=QUERYSECRET", Trusted: true})
	if strings.Contains(st.URL, "pw") || strings.Contains(st.URL, "QUERYSECRET") || !strings.HasSuffix(st.URL, "/mcp") {
		t.Fatalf("url = %q", st.URL)
	}
}

func TestAddAndRemoveDoNotTouchOtherServers(t *testing.T) {
	m := startMgr(t, map[string]ServerConfig{"fake": fakeStdioCfg(nil)})
	g, srv := newGate("tok")
	_ = g
	defer srv.Close()
	fileBefore := m.server("fake")

	st := addApp(t, m, "web", ServerConfig{URL: srv.URL, Trusted: true, Headers: map[string]string{"Authorization": "Bearer tok"}})
	if st.State != "connected" || st.Auth != "header" {
		t.Fatalf("%+v", st)
	}
	if m.server("fake") != fileBefore {
		t.Fatal("adding a server replaced a file server")
	}
	srcs := map[string]string{}
	for _, s := range m.Status() {
		srcs[s.Name] = s.Source
	}
	if srcs["fake"] != "file" || srcs["web"] != "app" {
		t.Fatalf("sources %v", srcs)
	}
	if len(m.Tools()) != 28 {
		t.Fatalf("tools = %d", len(m.Tools()))
	}

	// A file server's name cannot be taken, and a file server cannot be removed here.
	if err := m.AddServer(context.Background(), "fake", ServerConfig{URL: srv.URL, Trusted: true}); !errors.Is(err, ErrServerExists) {
		t.Fatalf("%v", err)
	}
	if err := m.RemoveServer("fake"); !errors.Is(err, ErrNotAppServer) {
		t.Fatalf("%v", err)
	}
	if err := m.RemoveServer("nope"); !errors.Is(err, ErrNoServer) {
		t.Fatalf("%v", err)
	}

	if err := m.RemoveServer("web"); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.ServerStatus("web"); ok {
		t.Fatal("web survived removal")
	}
	if st, _ := m.ServerStatus("fake"); st.State != "connected" || len(m.Tools()) != 14 {
		t.Fatalf("the file server was disturbed: %+v tools=%d", st, len(m.Tools()))
	}
}

func TestReloadKeepsAppServersRunning(t *testing.T) {
	m := startMgr(t, map[string]ServerConfig{"fake": fakeStdioCfg(nil)})
	_, srv := newGate("tok")
	defer srv.Close()
	addApp(t, m, "web", ServerConfig{URL: srv.URL, Trusted: true, Headers: map[string]string{"Authorization": "Bearer tok"}})
	app := m.server("web")

	m.Start(context.Background()) // what Reload does after re-reading the file
	if m.server("web") != app {
		t.Fatal("Start replaced the app server")
	}
	if st, _ := m.ServerStatus("web"); st.State != "connected" || st.Source != "app" {
		t.Fatalf("%+v", st)
	}
	if st, _ := m.ServerStatus("fake"); st.State != "connected" {
		t.Fatalf("%+v", st)
	}
}

func TestAddServerReplacesAnAppServerOfTheSameName(t *testing.T) {
	_, srv := newGate("tok")
	defer srv.Close()
	m := newMgr(t)
	addApp(t, m, "web", ServerConfig{URL: srv.URL, Trusted: true})
	if st, _ := m.ServerStatus("web"); st.State != "needs_auth" {
		t.Fatalf("%+v", st)
	}
	st := addApp(t, m, "web", ServerConfig{URL: srv.URL, Trusted: true, Headers: map[string]string{"Authorization": "Bearer tok"}})
	if st.State != "connected" {
		t.Fatalf("%+v", st)
	}
	if n := len(m.Status()); n != 1 {
		t.Fatalf("%d servers", n)
	}
}

func TestReconnectServerPicksUpANewToken(t *testing.T) {
	_, srv := newGate("tok")
	defer srv.Close()
	src := &tokenSrc{err: ErrNeedsAuth}
	m := newMgr(t)
	addApp(t, m, "web", ServerConfig{URL: srv.URL, Trusted: true, Auth: src})
	if st, _ := m.ServerStatus("web"); st.State != "needs_auth" {
		t.Fatalf("%+v", st)
	}
	src.mu.Lock()
	src.err, src.tok = nil, "tok"
	src.mu.Unlock()
	if err := m.ReconnectServer(context.Background(), "web"); err != nil {
		t.Fatal(err)
	}
	if st, _ := m.ServerStatus("web"); st.State != "connected" || st.ResourceMetadata != "" || st.Tools != 14 {
		t.Fatalf("%+v", st)
	}
	if err := m.ReconnectServer(context.Background(), "nope"); !errors.Is(err, ErrNoServer) {
		t.Fatalf("%v", err)
	}
}

func TestChallengeParsing(t *testing.T) {
	h := http.Header{}
	h.Add("WWW-Authenticate", `Bearer realm="x", resource_metadata="https://a.example/.well-known/oauth-protected-resource", scope="a b"`)
	c := challengeFrom(h)
	if c.ResourceMetadata != "https://a.example/.well-known/oauth-protected-resource" || c.Scope != "a b" {
		t.Fatalf("%+v", c)
	}
	h2 := http.Header{}
	h2.Add("WWW-Authenticate", `Bearer resource_metadata=javascript:alert(1)`)
	if c := challengeFrom(h2); c.ResourceMetadata != "" {
		t.Fatalf("a non-http metadata URL was accepted: %+v", c)
	}
	if c := challengeFrom(http.Header{}); c.ResourceMetadata != "" || c.Scope != "" {
		t.Fatalf("%+v", c)
	}
}
