package cfoauth

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Cloudflare endpoints and Bordo's public client registration.
const (
	DefaultAuthURL     = "https://dash.cloudflare.com/oauth2/auth"
	DefaultTokenURL    = "https://dash.cloudflare.com/oauth2/token"
	DefaultClientID    = "ed02269e4e5b954a3faf77a28a0f51b8"
	DefaultRedirectURI = "https://oauth.pairagent.com/callback"

	ScopeUserAPITokensWrite = "user-api-tokens.write"
)

// DefaultScopes are the scopes the client holds.
var DefaultScopes = []string{
	"offline_access", "teams-connectors.write", "dns.write", "zone.write",
	"access-app.write", "access-service-token.write", ScopeUserAPITokensWrite,
}

// Endpoints configures the flow; tests point AuthURL/TokenURL at httptest servers.
type Endpoints struct {
	AuthURL     string
	TokenURL    string
	ClientID    string
	RedirectURI string
	// Now is the clock used to compute ExpiresAt; nil means time.Now.
	Now func() time.Time
}

// DefaultEndpoints returns the production Cloudflare configuration.
func DefaultEndpoints() Endpoints {
	return Endpoints{DefaultAuthURL, DefaultTokenURL, DefaultClientID, DefaultRedirectURI, nil}
}

func (e Endpoints) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// AuthParams are the per-attempt inputs of AuthURL.
type AuthParams struct {
	Scopes    []string // defaults to DefaultScopes
	State     string
	Challenge string
}

// BuildAuthURL builds the authorization URL the user opens in a browser.
func (e Endpoints) BuildAuthURL(p AuthParams) string {
	scopes := p.Scopes
	if len(scopes) == 0 {
		scopes = DefaultScopes
	}
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", e.ClientID)
	q.Set("redirect_uri", e.RedirectURI)
	q.Set("scope", strings.Join(scopes, " "))
	q.Set("state", p.State)
	q.Set("code_challenge", p.Challenge)
	q.Set("code_challenge_method", "S256")
	sep := "?"
	if strings.Contains(e.AuthURL, "?") {
		sep = "&"
	}
	return e.AuthURL + sep + q.Encode()
}

// Errors.
var (
	ErrStateMismatch = errors.New("cfoauth: state mismatch")
	ErrNoCode        = errors.New("cfoauth: callback has no authorization code")
	// ErrInvalidGrant matches (errors.Is) an *OAuthError with code invalid_grant, which means the
	// code or refresh token is expired, revoked or already used and the user must sign in again.
	ErrInvalidGrant = errors.New("cfoauth: invalid_grant")
)

// OAuthError is an RFC 6749 error from the callback or the token endpoint.
type OAuthError struct {
	Code        string
	Description string
	Status      int // HTTP status for token endpoint errors, 0 for callbacks
}

func (e *OAuthError) Error() string {
	s := "cfoauth: " + e.Code
	if e.Description != "" {
		s += ": " + e.Description
	}
	return s
}

// Is lets errors.Is(err, ErrInvalidGrant) match.
func (e *OAuthError) Is(target error) bool {
	return target == ErrInvalidGrant && e.Code == "invalid_grant"
}

// ParseCallback extracts the code and granted scopes from a callback. raw may be the https
// callback URL, the bordo://cloudflare/callback?... form, or a bare query string. The state is
// compared in constant time.
func ParseCallback(raw, expectedState string) (code string, scopes []string, err error) {
	query := raw
	if i := strings.Index(raw, "?"); i >= 0 {
		query = raw[i+1:]
	}
	if i := strings.Index(query, "#"); i >= 0 {
		query = query[:i]
	}
	q, perr := url.ParseQuery(query)
	if perr != nil {
		return "", nil, fmt.Errorf("cfoauth: parse callback: %w", perr)
	}
	if st := q.Get("state"); st != "" || q.Get("error") == "" {
		if expectedState == "" || subtle.ConstantTimeCompare([]byte(st), []byte(expectedState)) != 1 {
			return "", nil, ErrStateMismatch
		}
	}
	if c := q.Get("error"); c != "" {
		return "", nil, &OAuthError{Code: c, Description: q.Get("error_description")}
	}
	code = q.Get("code")
	if code == "" {
		return "", nil, ErrNoCode
	}
	return code, strings.Fields(q.Get("scope")), nil
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
	Error        string `json:"error"`
	ErrorDesc    string `json:"error_description"`
}

// Exchange trades an authorization code and PKCE verifier for a Token.
func (e Endpoints) Exchange(ctx context.Context, hc *http.Client, code, verifier string) (Token, error) {
	return e.tokenRequest(ctx, hc, url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {e.ClientID},
		"redirect_uri":  {e.RedirectURI},
		"code":          {code},
		"code_verifier": {verifier},
	}, Token{})
}

// Refresh renews prev. If the server rotates the refresh token the new one is stored; otherwise
// the old one is kept. Scopes are kept when the response omits them.
func (e Endpoints) Refresh(ctx context.Context, hc *http.Client, prev Token) (Token, error) {
	if prev.RefreshToken == "" {
		return Token{}, errors.New("cfoauth: no refresh token (was offline_access granted?)")
	}
	return e.tokenRequest(ctx, hc, url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {e.ClientID},
		"refresh_token": {prev.RefreshToken},
	}, prev)
}

func (e Endpoints) tokenRequest(ctx context.Context, hc *http.Client, form url.Values, prev Token) (Token, error) {
	if hc == nil {
		hc = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return Token{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return Token{}, fmt.Errorf("cfoauth: token request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Token{}, fmt.Errorf("cfoauth: read token response: %w", err)
	}
	var tr tokenResponse
	jerr := json.Unmarshal(body, &tr)
	if resp.StatusCode/100 != 2 || tr.Error != "" {
		if tr.Error != "" {
			return Token{}, &OAuthError{Code: tr.Error, Description: tr.ErrorDesc, Status: resp.StatusCode}
		}
		// Never echo the body: it could carry secrets.
		return Token{}, fmt.Errorf("cfoauth: token endpoint returned HTTP %d", resp.StatusCode)
	}
	if jerr != nil {
		return Token{}, fmt.Errorf("cfoauth: decode token response: %w", jerr)
	}
	if tr.AccessToken == "" {
		return Token{}, errors.New("cfoauth: token response has no access_token")
	}
	t := Token{
		AccessToken:  tr.AccessToken,
		RefreshToken: tr.RefreshToken,
		TokenType:    tr.TokenType,
		Scopes:       strings.Fields(tr.Scope),
		ExpiresAt:    e.now().Add(time.Duration(tr.ExpiresIn) * time.Second),
		clock:        e.Now,
	}
	if t.RefreshToken == "" {
		t.RefreshToken = prev.RefreshToken
	}
	if tr.Scope == "" {
		t.Scopes = prev.Scopes
	}
	return t, nil
}
