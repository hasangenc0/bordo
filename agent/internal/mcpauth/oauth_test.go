package mcpauth

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAS is an MCP server and its authorization server on one host.
type fakeAS struct {
	t   *testing.T
	srv *httptest.Server

	mu            sync.Mutex
	noPRM         bool
	prmResource   string // override the "resource" in the metadata
	issuer        string // override the issuer
	noRegister    bool
	authMethods   []string
	challenges    []string // PKCE code_challenge values the test saw in authorization URLs
	registrations []map[string]any
	tokenForms    []url.Values
	tokenAuth     []string // Authorization header of token requests
	tokenStatus   int
	tokenBody     string
	refreshCount  int
}

func newFakeAS(t *testing.T) *fakeAS {
	f := &fakeAS{t: t}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
		if f.noPRM {
			http.NotFound(w, r)
			return
		}
		res := f.srv.URL + "/mcp"
		if f.prmResource != "" {
			res = f.prmResource
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"resource": res, "authorization_servers": []string{f.srv.URL}, "scopes_supported": []string{"mcp.read", "mcp.write"}})
	})
	asMeta := func(w http.ResponseWriter, r *http.Request) {
		iss := f.srv.URL
		if f.issuer != "" {
			iss = f.issuer
		}
		m := map[string]any{
			"issuer": iss, "authorization_endpoint": f.srv.URL + "/authorize", "token_endpoint": f.srv.URL + "/token",
			"code_challenge_methods_supported": []string{"S256"},
		}
		if !f.noRegister {
			m["registration_endpoint"] = f.srv.URL + "/register"
		}
		if f.authMethods != nil {
			m["token_endpoint_auth_methods_supported"] = f.authMethods
		}
		_ = json.NewEncoder(w).Encode(m)
	}
	mux.HandleFunc("/.well-known/oauth-authorization-server", asMeta)
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.registrations = append(f.registrations, body)
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"client_id": "dcr-client-1"})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		f.tokenForms = append(f.tokenForms, r.PostForm)
		f.tokenAuth = append(f.tokenAuth, r.Header.Get("Authorization"))
		status, body := f.tokenStatus, f.tokenBody
		f.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
		switch r.PostForm.Get("grant_type") {
		case "authorization_code":
			// PKCE: the verifier must hash to a challenge seen at authorization time.
			ok := false
			f.mu.Lock()
			for _, ch := range f.challenges {
				if Challenge(r.PostForm.Get("code_verifier")) == ch {
					ok = true
				}
			}
			f.mu.Unlock()
			if !ok || r.PostForm.Get("code") != "good-code" {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"bad code or verifier"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "ACCESS-1", "token_type": "Bearer", "expires_in": 3600, "refresh_token": "REFRESH-1", "scope": "mcp.read"})
		case "refresh_token":
			f.mu.Lock()
			f.refreshCount++
			f.mu.Unlock()
			if r.PostForm.Get("refresh_token") != "REFRESH-1" {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "ACCESS-2", "token_type": "bearer", "expires_in": "7200"})
		}
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAS) client() *Client {
	return &Client{HTTP: f.srv.Client(), AllowHTTP: true, ClientName: "Bordo"}
}

func (f *fakeAS) params() StartParams {
	return StartParams{Server: "gh", ServerURL: f.srv.URL + "/mcp", RedirectURI: "bordo://oauth/callback"}
}

func start(t *testing.T, f *fakeAS, c *Client, st *Store, p StartParams) *StartResult {
	t.Helper()
	res, err := c.Start(context.Background(), st, p)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(res.AuthorizationURL)
	f.mu.Lock()
	f.challenges = append(f.challenges, u.Query().Get("code_challenge"))
	f.mu.Unlock()
	return res
}

func TestChallengeMatchesRFC7636Vector(t *testing.T) {
	if got := Challenge("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"); got != "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM" {
		t.Fatalf("challenge %s", got)
	}
}

func TestValidateRedirectURI(t *testing.T) {
	for _, ok := range []string{"bordo://oauth/callback", "bordo:/cb", "com.googleusercontent.apps.123-abc:/oauth2redirect", "my-app+x://a.b/c"} {
		if err := ValidateRedirectURI(ok); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"", "https://evil.example/cb", "http://127.0.0.1:8080/cb", "HTTPS://x", "javascript:alert(1)", "data:text/html,x", "file:///etc/passwd",
		"bordo://oauth/callback?x=1", "bordo://a b", "bordo://x#frag", "1abc://x", "//evil", "bordo", "ftp://x", strings.Repeat("a", 250) + "://x",
	} {
		if err := ValidateRedirectURI(bad); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

func TestFullFlowWithDynamicRegistration(t *testing.T) {
	f := newFakeAS(t)
	c, st := f.client(), NewStore()
	res := start(t, f, c, st, f.params())

	u, err := url.Parse(res.AuthorizationURL)
	if err != nil || u.Path != "/authorize" {
		t.Fatalf("%v %v", u, err)
	}
	q := u.Query()
	for k, want := range map[string]string{
		"response_type": "code", "client_id": "dcr-client-1", "redirect_uri": "bordo://oauth/callback",
		"code_challenge_method": "S256", "state": res.State, "resource": f.srv.URL + "/mcp", "scope": "mcp.read mcp.write",
	} {
		if q.Get(k) != want {
			t.Errorf("%s = %q, want %q", k, q.Get(k), want)
		}
	}
	if len(res.State) < 22 || res.ExpiresIn != 600 {
		t.Errorf("state %q expires %d", res.State, res.ExpiresIn)
	}
	reg := f.registrations[0]
	if reg["application_type"] != "native" || reg["token_endpoint_auth_method"] != "none" || reg["redirect_uris"].([]any)[0] != "bordo://oauth/callback" {
		t.Errorf("registration %v", reg)
	}

	done, err := c.Complete(context.Background(), st, res.State, "good-code")
	if err != nil {
		t.Fatal(err)
	}
	if done.Server != "gh" || done.Tokens.AccessToken != "ACCESS-1" || done.Tokens.RefreshToken != "REFRESH-1" || done.ClientID != "dcr-client-1" ||
		done.Resource != f.srv.URL+"/mcp" || done.TokenEndpoint != f.srv.URL+"/token" || done.TokenAuthMethod != "none" {
		t.Fatalf("%+v", done)
	}
	if d := time.Until(done.Tokens.ExpiresAt); d < 59*time.Minute || d > 61*time.Minute {
		t.Errorf("expiry in %v", d)
	}
	form := f.tokenForms[0]
	if form.Get("redirect_uri") != "bordo://oauth/callback" || form.Get("resource") != f.srv.URL+"/mcp" || form.Get("client_id") != "dcr-client-1" || form.Get("client_secret") != "" {
		t.Errorf("token form %v", form)
	}
}

func TestStateIsSingleUseBoundAndExpires(t *testing.T) {
	f := newFakeAS(t)
	c, st := f.client(), NewStore()
	res := start(t, f, c, st, f.params())
	if _, err := c.Complete(context.Background(), st, "not-a-state", "good-code"); !errors.Is(err, ErrBadState) {
		t.Fatalf("unknown state: %v", err)
	}
	if _, err := c.Complete(context.Background(), st, res.State, "good-code"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Complete(context.Background(), st, res.State, "good-code"); !errors.Is(err, ErrBadState) {
		t.Fatalf("a state must work once: %v", err)
	}

	res2 := start(t, f, c, st, f.params())
	now := time.Now()
	st.now = func() time.Time { return now.Add(StateTTL + time.Second) }
	if _, err := c.Complete(context.Background(), st, res2.State, "good-code"); !errors.Is(err, ErrBadState) {
		t.Fatalf("expired state: %v", err)
	}

	// The state records which server it is for: a different server cannot be confused with it.
	st.now = time.Now
	res3 := start(t, f, c, st, StartParams{Server: "other", ServerURL: f.srv.URL + "/mcp", RedirectURI: "bordo://oauth/callback"})
	done, err := c.Complete(context.Background(), st, res3.State, "good-code")
	if err != nil || done.Server != "other" {
		t.Fatalf("%v %v", done, err)
	}
}

func TestWrongVerifierOrCodeFails(t *testing.T) {
	f := newFakeAS(t)
	c, st := f.client(), NewStore()
	res := start(t, f, c, st, f.params())
	if _, err := c.Complete(context.Background(), st, res.State, "wrong-code"); err == nil {
		t.Fatal("a wrong code must fail")
	}
	// The state is gone even though the exchange failed.
	if _, err := c.Complete(context.Background(), st, res.State, "good-code"); !errors.Is(err, ErrBadState) {
		t.Fatalf("%v", err)
	}
}

func TestUserClientIDSkipsRegistration(t *testing.T) {
	f := newFakeAS(t)
	c, st := f.client(), NewStore()
	p := f.params()
	p.ClientID, p.ClientSecret = "my-client", "my-secret"
	p.Scopes = []string{"custom.scope"}
	res := start(t, f, c, st, p)
	if len(f.registrations) != 0 {
		t.Fatal("registered although a client id was given")
	}
	u, _ := url.Parse(res.AuthorizationURL)
	if u.Query().Get("client_id") != "my-client" || u.Query().Get("scope") != "custom.scope" {
		t.Fatalf("%v", u.Query())
	}
	done, err := c.Complete(context.Background(), st, res.State, "good-code")
	if err != nil {
		t.Fatal(err)
	}
	if f.tokenForms[0].Get("client_secret") != "my-secret" || done.TokenAuthMethod != "post" || done.ClientSecret != "my-secret" {
		t.Fatalf("%v %+v", f.tokenForms[0], done)
	}
}

func TestBasicAuthWhenOnlyBasicIsOffered(t *testing.T) {
	f := newFakeAS(t)
	f.authMethods = []string{"client_secret_basic"}
	c, st := f.client(), NewStore()
	p := f.params()
	p.ClientID, p.ClientSecret = "my client", "s3cret"
	res := start(t, f, c, st, p)
	if _, err := c.Complete(context.Background(), st, res.State, "good-code"); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(f.tokenAuth[0], "Basic ") || f.tokenForms[0].Get("client_secret") != "" {
		t.Fatalf("auth=%q form=%v", f.tokenAuth[0], f.tokenForms[0])
	}
}

func TestNoRegistrationAndNoClientID(t *testing.T) {
	f := newFakeAS(t)
	f.noRegister = true
	_, err := f.client().Start(context.Background(), NewStore(), f.params())
	if !errors.Is(err, ErrNeedsClientID) {
		t.Fatalf("%v", err)
	}
}

func TestScopeHintAndValidation(t *testing.T) {
	f := newFakeAS(t)
	c, st := f.client(), NewStore()
	p := f.params()
	p.ScopeHint = "from.challenge"
	res := start(t, f, c, st, p)
	u, _ := url.Parse(res.AuthorizationURL)
	if u.Query().Get("scope") != "from.challenge" {
		t.Fatalf("scope %q", u.Query().Get("scope"))
	}
	p.Scopes = []string{`bad"scope`}
	if _, err := c.Start(context.Background(), st, p); err == nil {
		t.Fatal("a scope with a quote was accepted")
	}
}

func TestStartRejectsBadRedirect(t *testing.T) {
	f := newFakeAS(t)
	p := f.params()
	p.RedirectURI = "https://evil.example/cb"
	if _, err := f.client().Start(context.Background(), NewStore(), p); err == nil {
		t.Fatal("web redirect accepted")
	}
}

func TestDiscoveryFallsBackToTheServerAsItsOwnAuthorizationServer(t *testing.T) {
	f := newFakeAS(t)
	f.noPRM = true
	d, err := f.client().Discover(context.Background(), f.srv.URL+"/mcp", "")
	if err != nil {
		t.Fatal(err)
	}
	if d.AS.TokenEndpoint != f.srv.URL+"/token" || d.Resource != f.srv.URL+"/mcp" {
		t.Fatalf("%+v", d)
	}
}

func TestDiscoveryUsesTheChallengeURL(t *testing.T) {
	f := newFakeAS(t)
	d, err := f.client().Discover(context.Background(), f.srv.URL+"/mcp", f.srv.URL+"/.well-known/oauth-protected-resource")
	if err != nil || len(d.Scopes) != 2 {
		t.Fatalf("%+v %v", d, err)
	}
}

func TestMetadataForAnotherResourceIsRefused(t *testing.T) {
	f := newFakeAS(t)
	f.prmResource = "https://other.example/mcp"
	if _, err := f.client().Discover(context.Background(), f.srv.URL+"/mcp", ""); err == nil || !strings.Contains(err.Error(), "different resource") {
		t.Fatalf("%v", err)
	}
	// A resource that covers the server (a path prefix) is fine.
	f.prmResource = f.srv.URL
	if _, err := f.client().Discover(context.Background(), f.srv.URL+"/mcp", ""); err != nil {
		t.Fatalf("a covering resource should pass: %v", err)
	}
}

func TestIssuerMismatchIsRefused(t *testing.T) {
	f := newFakeAS(t)
	f.issuer = "https://evil.example"
	if _, err := f.client().Discover(context.Background(), f.srv.URL+"/mcp", ""); err == nil {
		t.Fatal("metadata for a different issuer was accepted")
	}
}

func TestRefresh(t *testing.T) {
	f := newFakeAS(t)
	c := f.client()
	tok, err := c.Refresh(context.Background(), RefreshParams{TokenEndpoint: f.srv.URL + "/token", ClientID: "c", RefreshToken: "REFRESH-1", Resource: "https://r/mcp", AuthMethod: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != "ACCESS-2" || tok.RefreshToken != "" || time.Until(tok.ExpiresAt) < 119*time.Minute {
		t.Fatalf("%+v", tok) // expires_in sent as the string "7200"
	}
	_, err = c.Refresh(context.Background(), RefreshParams{TokenEndpoint: f.srv.URL + "/token", ClientID: "c", RefreshToken: "revoked"})
	if !errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("revoked token: %v", err)
	}
	if _, err := c.Refresh(context.Background(), RefreshParams{TokenEndpoint: f.srv.URL + "/token", ClientID: "c"}); !errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("no refresh token: %v", err)
	}
	f.tokenStatus, f.tokenBody = 503, `{"error":"temporarily_unavailable"}`
	_, err = c.Refresh(context.Background(), RefreshParams{TokenEndpoint: f.srv.URL + "/token", ClientID: "c", RefreshToken: "REFRESH-1"})
	if err == nil || errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("a 503 is transient, not a revoked grant: %v", err)
	}
}

func TestErrorsNeverEchoSecrets(t *testing.T) {
	f := newFakeAS(t)
	f.tokenStatus, f.tokenBody = 400, `{"error":"invalid_request","error_description":"nope"}`
	c, st := f.client(), NewStore()
	p := f.params()
	p.ClientID, p.ClientSecret = "cid", "TOP-SECRET-VALUE"
	res := start(t, f, c, st, p)
	_, err := c.Complete(context.Background(), st, res.State, "good-code")
	if err == nil || strings.Contains(err.Error(), "TOP-SECRET-VALUE") || strings.Contains(err.Error(), "good-code") {
		t.Fatalf("%v", err)
	}
}

func TestStoreCapsPendingAndDropsExpired(t *testing.T) {
	s := NewStore()
	now := time.Now()
	s.now = func() time.Time { return now }
	for i := 0; i < maxPending+20; i++ {
		s.Put(&Pending{State: string(rune('a'+i%26)) + strings.Repeat("x", i)})
	}
	if s.Len() > maxPending {
		t.Fatalf("store holds %d", s.Len())
	}
	now = now.Add(StateTTL + time.Minute)
	s.Put(&Pending{State: "fresh"})
	if s.Len() != 1 {
		t.Fatalf("expired entries were kept: %d", s.Len())
	}
}

// ── SSRF ─────────────────────────────────────────────────────────────────────

func TestCheckURL(t *testing.T) {
	for _, bad := range []string{"http://example.com/x", "ftp://example.com", "https://user:pw@example.com", "https://example.com/x#f", "https://127.0.0.1/x", "https://10.1.2.3/x", "https://169.254.169.254/latest", "https://[::1]/x", "https://100.64.0.1/x", "", "https:///x"} {
		if _, err := checkURL(bad, false); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := checkURL("https://example.com/.well-known/x", false); err != nil {
		t.Errorf("a public https URL was refused: %v", err)
	}
}

func TestSafeClientRefusesNonPublicAddresses(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{}`)) }))
	defer srv.Close()
	// Even a perfectly valid https server is refused when it sits on a loopback address.
	c := &Client{HTTP: SafeClient(), ClientName: "x"}
	c.HTTP.Transport.(*http.Transport).TLSClientConfig = &tls.Config{InsecureSkipVerify: true} // trust the test certificate; the dial check is what is under test
	_, err := c.Discover(context.Background(), srv.URL+"/mcp", "")
	if err == nil || !strings.Contains(err.Error(), "non-public") {
		t.Fatalf("want a non-public refusal, got %v", err)
	}
	// And with http allowed, the dial check still holds.
	c2 := &Client{HTTP: SafeClient(), AllowHTTP: true}
	plain := httptest.NewServer(http.NotFoundHandler())
	defer plain.Close()
	if _, err := c2.Discover(context.Background(), plain.URL+"/mcp", ""); err == nil || !strings.Contains(err.Error(), "non-public") {
		t.Fatalf("plain http to loopback: %v", err)
	}
}

func TestSafeClientRedirectRules(t *testing.T) {
	check := SafeClient().CheckRedirect
	mk := func(raw string) *http.Request { r, _ := http.NewRequest("GET", raw, nil); return r }
	if err := check(mk("http://example.com/x"), nil); err == nil {
		t.Error("redirect to http followed")
	}
	if err := check(mk("https://10.0.0.1/x"), nil); err == nil {
		t.Error("redirect to a private IP followed")
	}
	if err := check(mk("https://169.254.169.254/x"), nil); err == nil {
		t.Error("redirect to metadata followed")
	}
	if err := check(mk("https://example.com/x"), []*http.Request{{}}); err != nil {
		t.Errorf("a plain https redirect should pass: %v", err)
	}
	if err := check(mk("https://example.com/x"), make([]*http.Request, maxRedirects)); err == nil {
		t.Error("redirect loop not stopped")
	}
}

func TestStrictClientRefusesPrivateOrPlainServerURLs(t *testing.T) {
	strict := New()
	for _, u := range []string{"http://example.com/mcp", "https://127.0.0.1/mcp", "https://10.0.0.5/mcp", "https://169.254.169.254/mcp", "https://[::1]/mcp"} {
		if _, err := strict.Discover(context.Background(), u, ""); err == nil {
			t.Errorf("Discover(%q) was not refused", u)
		}
	}
	// The challenge URL comes from the remote server too and gets the same treatment: a private
	// metadata URL is never requested.
	var asked []string
	stub := &Client{HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		asked = append(asked, r.URL.Host)
		return nil, errors.New("offline")
	})}}
	if _, err := stub.Discover(context.Background(), "https://203.0.113.9/mcp", "https://10.0.0.5/.well-known/oauth-protected-resource"); err == nil {
		t.Error("discovery succeeded against a stub that is offline")
	}
	for _, h := range asked {
		if strings.HasPrefix(h, "10.") {
			t.Errorf("the private metadata URL was requested: %v", asked)
		}
	}
	if len(asked) == 0 {
		t.Error("the stub was never used, so this test proves nothing")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
