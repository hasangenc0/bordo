package cfoauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// fakeServer records form posts and replies with handler's JSON.
func fakeServer(t *testing.T, status int, h func(form url.Values) any) (*httptest.Server, *[]url.Values) {
	t.Helper()
	var mu sync.Mutex
	var got []url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
			t.Errorf("bad request %s %s", r.Method, r.Header.Get("Content-Type"))
		}
		_ = r.ParseForm()
		mu.Lock()
		got = append(got, r.PostForm)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(h(r.PostForm))
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

func eps(tokenURL string, clk *fakeClock) Endpoints {
	e := DefaultEndpoints()
	e.TokenURL = tokenURL
	if clk != nil {
		e.Now = clk.Now
	}
	return e
}

func TestPKCEVector(t *testing.T) {
	// RFC 7636 appendix B.
	got := Challenge("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk")
	if want := "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"; got != want {
		t.Fatalf("challenge = %s, want %s", got, want)
	}
}

func TestNewPKCEAndState(t *testing.T) {
	p, err := NewPKCE()
	if err != nil {
		t.Fatal(err)
	}
	if n := len(p.Verifier); n < 43 || n > 128 {
		t.Fatalf("verifier length %d", n)
	}
	if p.Challenge != Challenge(p.Verifier) {
		t.Fatal("challenge mismatch")
	}
	p2, _ := NewPKCE()
	s1, _ := NewState()
	s2, _ := NewState()
	if p.Verifier == p2.Verifier || s1 == s2 || s1 == "" {
		t.Fatal("not random")
	}
}

func TestAuthURL(t *testing.T) {
	u := DefaultEndpoints().BuildAuthURL(AuthParams{State: "st&te", Challenge: "ch"})
	pu, err := url.Parse(u)
	if err != nil {
		t.Fatal(err)
	}
	q := pu.Query()
	if pu.Host != "dash.cloudflare.com" || pu.Path != "/oauth2/auth" {
		t.Fatal(u)
	}
	want := map[string]string{
		"response_type": "code", "client_id": DefaultClientID, "redirect_uri": DefaultRedirectURI,
		"state": "st&te", "code_challenge": "ch", "code_challenge_method": "S256",
		"scope": strings.Join(DefaultScopes, " "),
	}
	for k, v := range want {
		if q.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, q.Get(k), v)
		}
	}
}

func TestParseCallback(t *testing.T) {
	tests := []struct {
		name, raw string
		wantCode  string
		wantScope []string
		wantErr   string
		is        error
	}{
		{name: "https", raw: "https://oauth.pairagent.com/callback?code=abc&state=S&scope=dns.write+zone.write", wantCode: "abc", wantScope: []string{"dns.write", "zone.write"}},
		{name: "custom scheme", raw: "bordo://cloudflare/callback?code=abc&state=S&scope=offline_access", wantCode: "abc", wantScope: []string{"offline_access"}},
		{name: "bare query", raw: "code=abc&state=S", wantCode: "abc"},
		{name: "fragment ignored", raw: "bordo://cloudflare/callback?code=abc&state=S#x", wantCode: "abc"},
		{name: "state mismatch", raw: "bordo://cloudflare/callback?code=abc&state=X", is: ErrStateMismatch},
		{name: "state missing", raw: "bordo://cloudflare/callback?code=abc", is: ErrStateMismatch},
		{name: "error callback", raw: "https://oauth.pairagent.com/callback?error=invalid_scope&error_description=bad+scope&state=S", wantErr: "cfoauth: invalid_scope: bad scope"},
		{name: "error wrong state", raw: "https://x/callback?error=access_denied&state=X", is: ErrStateMismatch},
		{name: "error without state", raw: "https://x/callback?error=access_denied", wantErr: "cfoauth: access_denied"},
		{name: "no code", raw: "https://x/callback?state=S", is: ErrNoCode},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			code, scopes, err := ParseCallback(tc.raw, "S")
			switch {
			case tc.is != nil:
				if !errors.Is(err, tc.is) {
					t.Fatalf("err = %v, want %v", err, tc.is)
				}
			case tc.wantErr != "":
				var oe *OAuthError
				if !errors.As(err, &oe) || err.Error() != tc.wantErr {
					t.Fatalf("err = %v, want %s", err, tc.wantErr)
				}
			default:
				if err != nil || code != tc.wantCode || fmt.Sprint(scopes) != fmt.Sprint(tc.wantScope) {
					t.Fatalf("got %q %v %v", code, scopes, err)
				}
			}
		})
	}
	if _, _, err := ParseCallback("code=a&state=", ""); !errors.Is(err, ErrStateMismatch) {
		t.Fatal("empty expected state must fail")
	}
}

func TestExchangeHappyPath(t *testing.T) {
	clk := &fakeClock{t: t0}
	srv, got := fakeServer(t, 200, func(url.Values) any {
		return map[string]any{"access_token": "AT", "refresh_token": "RT", "expires_in": 3600,
			"scope": "offline_access dns.write", "token_type": "bearer"}
	})
	tok, err := eps(srv.URL, clk).Exchange(context.Background(), srv.Client(), "the-code", "the-verifier")
	if err != nil {
		t.Fatal(err)
	}
	f := (*got)[0]
	for k, v := range map[string]string{"grant_type": "authorization_code", "client_id": DefaultClientID,
		"redirect_uri": DefaultRedirectURI, "code": "the-code", "code_verifier": "the-verifier"} {
		if f.Get(k) != v {
			t.Errorf("%s = %q", k, f.Get(k))
		}
	}
	if tok.AccessToken != "AT" || tok.RefreshToken != "RT" || !tok.ExpiresAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("token wrong: %+v", tok.Export())
	}
	if !tok.HasScope("dns.write") || tok.HasScope(ScopeUserAPITokensWrite) {
		t.Fatal("HasScope wrong")
	}
}

func TestExpiredSkew(t *testing.T) {
	clk := &fakeClock{t: t0}
	tok := Token{ExpiresAt: t0.Add(time.Hour), clock: clk.Now}
	if tok.Expired(RefreshSkew) {
		t.Fatal("fresh token expired")
	}
	clk.Add(time.Hour - 61*time.Second)
	if tok.Expired(RefreshSkew) {
		t.Fatal("61s left should not be expired")
	}
	clk.Add(time.Second)
	if !tok.Expired(RefreshSkew) {
		t.Fatal("60s left should be expired with 60s skew")
	}
	if tok.Expired(0) {
		t.Fatal("still valid with no skew")
	}
	clk.Add(time.Minute)
	if !tok.Expired(0) {
		t.Fatal("past expiry")
	}
}

func TestRefresh(t *testing.T) {
	tests := []struct {
		name     string
		resp     map[string]any
		wantRT   string
		wantScop string
	}{
		{"rotated", map[string]any{"access_token": "AT2", "refresh_token": "RT2", "expires_in": 3600, "scope": "dns.write"}, "RT2", "dns.write"},
		{"not rotated", map[string]any{"access_token": "AT2", "expires_in": 3600}, "RT1", "offline_access zone.write"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clk := &fakeClock{t: t0}
			srv, got := fakeServer(t, 200, func(url.Values) any { return tc.resp })
			prev := Token{AccessToken: "AT1", RefreshToken: "RT1", Scopes: []string{"offline_access", "zone.write"}}
			tok, err := eps(srv.URL, clk).Refresh(context.Background(), srv.Client(), prev)
			if err != nil {
				t.Fatal(err)
			}
			f := (*got)[0]
			if f.Get("grant_type") != "refresh_token" || f.Get("refresh_token") != "RT1" || f.Get("client_id") != DefaultClientID {
				t.Fatalf("form %v", f)
			}
			if tok.AccessToken != "AT2" || tok.RefreshToken != tc.wantRT || strings.Join(tok.Scopes, " ") != tc.wantScop {
				t.Fatalf("got %+v", tok.Export())
			}
			if !tok.ExpiresAt.Equal(t0.Add(time.Hour)) {
				t.Fatal("expiry")
			}
		})
	}
	if _, err := (Endpoints{}).Refresh(context.Background(), nil, Token{}); err == nil {
		t.Fatal("refresh without refresh token must fail")
	}
}

func TestInvalidGrantTyped(t *testing.T) {
	srv, _ := fakeServer(t, 400, func(url.Values) any {
		return map[string]any{"error": "invalid_grant", "error_description": "code expired"}
	})
	_, err := eps(srv.URL, nil).Exchange(context.Background(), srv.Client(), "c", "v")
	var oe *OAuthError
	if !errors.Is(err, ErrInvalidGrant) || !errors.As(err, &oe) || oe.Status != 400 || oe.Description != "code expired" {
		t.Fatalf("err = %v", err)
	}
	// Other errors are typed but are not invalid_grant.
	srv2, _ := fakeServer(t, 400, func(url.Values) any { return map[string]any{"error": "invalid_client"} })
	_, err = eps(srv2.URL, nil).Exchange(context.Background(), srv2.Client(), "c", "v")
	if errors.Is(err, ErrInvalidGrant) || !errors.As(err, &oe) {
		t.Fatalf("err = %v", err)
	}
	// Non-JSON 500 does not echo the body.
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(500)
		_, _ = w.Write([]byte("SECRET-BODY"))
	}))
	defer bad.Close()
	_, err = eps(bad.URL, nil).Exchange(context.Background(), bad.Client(), "c", "v")
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("err = %v", err)
	}
}

func TestRedaction(t *testing.T) {
	tok := Token{AccessToken: "SECRET-A", RefreshToken: "SECRET-R"}
	for _, s := range []string{
		fmt.Sprintf("%v", tok), fmt.Sprintf("%+v", tok), fmt.Sprintf("%#v", tok), fmt.Sprintf("%s", tok),
		fmt.Sprintf("%v", &tok), fmt.Sprint(tok.Export()), fmt.Sprintf("%+v", tok.Export()), tok.String(),
	} {
		if s != "<redacted>" {
			t.Errorf("leaked: %q", s)
		}
	}
	b, err := json.Marshal(map[string]any{"t": tok})
	if err != nil || strings.Contains(string(b), "SECRET") {
		t.Fatalf("json leaked: %s %v", b, err)
	}
	// Deliberate export round-trips.
	b, _ = json.Marshal(tok.Export())
	var st StoredToken
	if err := json.Unmarshal(b, &st); err != nil || st.Token().RefreshToken != "SECRET-R" {
		t.Fatal("export roundtrip")
	}
}

func TestSourceRefreshesAndRotates(t *testing.T) {
	clk := &fakeClock{t: t0}
	var n atomic.Int32
	srv, _ := fakeServer(t, 200, func(f url.Values) any {
		i := n.Add(1)
		return map[string]any{"access_token": fmt.Sprintf("AT%d", i+1), "refresh_token": fmt.Sprintf("RT%d", i+1), "expires_in": 3600}
	})
	ep := eps(srv.URL, clk)
	var rotated []Token
	src := NewSource(ep, srv.Client(), Token{AccessToken: "AT1", RefreshToken: "RT1", ExpiresAt: t0.Add(time.Hour)})
	src.OnRotate = func(t Token) { rotated = append(rotated, t) }
	ctx := context.Background()

	if a, err := src.AccessToken(ctx); err != nil || a != "AT1" || n.Load() != 0 {
		t.Fatalf("fresh: %q %v", a, err)
	}
	clk.Add(time.Hour - 30*time.Second) // inside the 60s window
	if a, err := src.AccessToken(ctx); err != nil || a != "AT2" || len(rotated) != 1 || rotated[0].RefreshToken != "RT2" {
		t.Fatalf("refresh: %q %v", a, err)
	}
	if a, _ := src.AccessToken(ctx); a != "AT2" || n.Load() != 1 {
		t.Fatal("should not refresh again")
	}
}

func TestSourceRefreshError(t *testing.T) {
	clk := &fakeClock{t: t0}
	srv, _ := fakeServer(t, 400, func(url.Values) any { return map[string]any{"error": "invalid_grant"} })
	src := NewSource(eps(srv.URL, clk), srv.Client(), Token{AccessToken: "A", RefreshToken: "R", ExpiresAt: t0})
	if _, err := src.AccessToken(context.Background()); !errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("err = %v", err)
	}
}

func TestSourceConcurrent(t *testing.T) {
	clk := &fakeClock{t: t0}
	var n atomic.Int32
	srv, _ := fakeServer(t, 200, func(url.Values) any {
		n.Add(1)
		time.Sleep(10 * time.Millisecond)
		return map[string]any{"access_token": "NEW", "refresh_token": "RT2", "expires_in": 3600}
	})
	src := NewSource(eps(srv.URL, clk), srv.Client(), Token{AccessToken: "OLD", RefreshToken: "RT1", ExpiresAt: t0})
	var rot atomic.Int32
	src.OnRotate = func(Token) { rot.Add(1) }
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, err := src.AccessToken(context.Background())
			if err != nil || a != "NEW" {
				t.Errorf("got %q %v", a, err)
			}
			_ = src.Token()
		}()
	}
	wg.Wait()
	if n.Load() != 1 || rot.Load() != 1 {
		t.Fatalf("refreshes=%d rotations=%d, want 1", n.Load(), rot.Load())
	}
}
