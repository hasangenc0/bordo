package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/hasangenc0/bordo/agent/internal/harness"
)

func orTestServer(t *testing.T, exchange http.HandlerFunc) (*Server, *httptest.Server) {
	t.Helper()
	t.Setenv("BORDO_TOKEN", "agent-secret")
	t.Setenv("BORDO_PUBLIC_HOSTNAME", "agent.example.com")
	t.Setenv("ANTHROPIC_API_KEY", "")
	keys := httptest.NewServer(exchange)
	t.Cleanup(keys.Close)
	s := &Server{home: t.TempDir(), logger: newLogger("error"), llm: &LLMClient{Token: "old-ds", Model: "deepseek-flash", APIURL: "https://api.deepseek.com/chat/completions"}}
	s.or.keysURL = keys.URL
	return s, keys
}

func startSignIn(t *testing.T, s *Server) (state, challenge, callback string) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.handleOpenRouterStart(rec, httptest.NewRequest(http.MethodPost, "/llm/openrouter/start", nil))
	if rec.Code != 200 {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	var out struct{ URL string }
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	u, err := url.Parse(out.URL)
	if err != nil || u.Host != "openrouter.ai" {
		t.Fatalf("bad sign-in url %q", out.URL)
	}
	q := u.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("state") == "" {
		t.Fatalf("PKCE parameters missing: %v", q)
	}
	return q.Get("state"), q.Get("code_challenge"), q.Get("callback_url")
}

func TestOpenRouterSignInSwitchesTheModelAndSurvivesARestart(t *testing.T) {
	var gotVerifier string
	s, _ := orTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		gotVerifier = b["code_verifier"]
		if b["code"] != "the-code" {
			w.WriteHeader(400)
			return
		}
		_, _ = w.Write([]byte(`{"key":"sk-or-user-key"}`))
	})
	state, challenge, callback := startSignIn(t, s)
	if callback != "https://agent.example.com"+orCallbackPath {
		t.Fatalf("callback %q", callback)
	}

	rec := httptest.NewRecorder()
	s.handleOpenRouterCallback(rec, httptest.NewRequest(http.MethodGet, orCallbackPath+"?code=the-code&state="+state, nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Connected") {
		t.Fatalf("callback: %d %s", rec.Code, rec.Body)
	}
	if pkceChallenge(gotVerifier) != challenge {
		t.Fatal("the verifier sent to OpenRouter does not match the challenge in the sign-in link")
	}
	if strings.Contains(rec.Body.String(), "sk-or-user-key") {
		t.Fatal("the key must never be shown")
	}
	p, _ := s.newProvider("")
	oa, ok := p.(*harness.OpenAI)
	if !ok || oa.Token != "sk-or-user-key" || oa.APIURL != orChatURL || oa.Model != orDefaultModel || !oa.Vision() {
		t.Fatalf("provider not switched: %#v", p)
	}

	// A restart reads the key back from the vault.
	s2 := &Server{home: s.home, logger: newLogger("error"), llm: &LLMClient{}}
	s2.initOpenRouter()
	if p2, _ := s2.newProvider(""); p2 == nil || p2.(*harness.OpenAI).Token != "sk-or-user-key" {
		t.Fatal("sign-in did not survive a restart")
	}

	// The control plane's key must not take over again.
	s.refreshModelProvider()
	if s.llm.Token != "sk-or-user-key" {
		t.Fatal("refresh overwrote the OpenRouter key")
	}

	// Disconnecting returns to the previous setup.
	rec = httptest.NewRecorder()
	s.handleOpenRouterDisconnect(rec, httptest.NewRequest(http.MethodDelete, "/llm/openrouter", nil))
	if s.orIsActive() || s.orStoredKey() != "" {
		t.Fatal("disconnect left the sign-in active")
	}
}

func TestOpenRouterCallbackRejectsUnknownOrReusedState(t *testing.T) {
	s, _ := orTestServer(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{"key":"k"}`)) })
	rec := httptest.NewRecorder()
	s.handleOpenRouterCallback(rec, httptest.NewRequest(http.MethodGet, orCallbackPath+"?code=c&state=forged", nil))
	if rec.Code != http.StatusBadRequest || s.orIsActive() {
		t.Fatalf("a forged state was accepted: %d", rec.Code)
	}
	state, _, _ := startSignIn(t, s)
	for i, want := range []int{200, 400} {
		rec = httptest.NewRecorder()
		s.handleOpenRouterCallback(rec, httptest.NewRequest(http.MethodGet, orCallbackPath+"?code=c&state="+state, nil))
		if rec.Code != want {
			t.Fatalf("attempt %d: want %d got %d", i, want, rec.Code)
		}
	}
}

func TestOpenRouterNeedsAPublicAddressAndBeatsAnAnthropicKey(t *testing.T) {
	s, _ := orTestServer(t, func(w http.ResponseWriter, r *http.Request) {})
	t.Setenv("BORDO_PUBLIC_HOSTNAME", "")
	rec := httptest.NewRecorder()
	s.handleOpenRouterStart(rec, httptest.NewRequest(http.MethodPost, "/llm/openrouter/start", nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("want 409 without a public address, got %d", rec.Code)
	}
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant")
	if p, _ := s.newProvider(""); p == nil {
		t.Fatal("no provider")
	} else if _, isAnthropic := p.(*harness.Anthropic); !isAnthropic {
		t.Fatal("with an Anthropic key and no sign-in, Anthropic is used")
	}
	s.applyOpenRouter("sk-or")
	if p, _ := s.newProvider(""); p.(*harness.OpenAI).Token != "sk-or" {
		t.Fatal("an OpenRouter sign-in must win over an Anthropic key")
	}
}

func TestOpenRouterCallbackIsPublicButTheRestIsNot(t *testing.T) {
	s := &Server{}
	h := s.authMiddleware("secret")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	for path, want := range map[string]int{orCallbackPath: 204, "/llm/status": 401, "/llm/openrouter/start": 401} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != want {
			t.Errorf("%s: want %d got %d", path, want, rec.Code)
		}
	}
}

// A server made by an older CLI has no BORDO_PUBLIC_HOSTNAME. The name the phone used to reach it
// is then the return address, as long as it is a real name reached over https.
func TestOpenRouterFallsBackToTheNameTheRequestCameIn(t *testing.T) {
	s, _ := orTestServer(t, func(w http.ResponseWriter, r *http.Request) {})
	t.Setenv("BORDO_PUBLIC_HOSTNAME", "")
	req := func(host, proto string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/llm/openrouter/start", nil)
		r.Host = host
		if proto != "" {
			r.Header.Set("X-Forwarded-Proto", proto)
		}
		return r
	}
	for _, c := range []struct{ host, proto, want string }{
		{"agent.example.com", "https", "agent.example.com"},
		{"Agent.Example.com:443", "https", "agent.example.com"},
		{"agent.example.com", "", ""},     // not https
		{"localhost:7402", "https", ""},   // not a public name
		{"203.0.113.7:7402", "https", ""}, // an address, not a name
		{"bordo-agent:7402", "https", ""}, // an internal name
	} {
		if got := s.publicHost(req(c.host, c.proto)); got != c.want {
			t.Errorf("host %q proto %q: got %q, want %q", c.host, c.proto, got, c.want)
		}
	}
	t.Setenv("BORDO_PUBLIC_HOSTNAME", "set.example.com")
	if got := s.publicHost(req("other.example.com", "https")); got != "set.example.com" {
		t.Errorf("the setting wins over the request, got %q", got)
	}
}
