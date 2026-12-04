package mcpauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrNeedsClientID means the authorization server offers no dynamic registration and the user gave
	// no client id.
	ErrNeedsClientID = errors.New("this server does not support automatic client registration: add the OAuth client id (and secret) you registered with the provider")
	// ErrInvalidGrant means the refresh token was rejected for good: the user must sign in again.
	ErrInvalidGrant = errors.New("the saved sign-in was rejected or revoked")

	redirectRe = regexp.MustCompile(`^[a-z][a-z0-9+.-]*:(//)?[A-Za-z0-9._~/-]*$`)
	scopeRe    = regexp.MustCompile(`^[\x21\x23-\x5B\x5D-\x7E]+$`)
)

// blockedRedirectSchemes cannot be a native-app redirect: web schemes would send the code to a web
// server, the others are script or file vectors.
var blockedRedirectSchemes = map[string]bool{
	"http": true, "https": true, "javascript": true, "data": true, "file": true, "ftp": true, "blob": true, "about": true, "vbscript": true,
}

// ValidateRedirectURI accepts only a custom-scheme redirect (RFC 8252 §7.1), such as bordo://oauth/callback
// or com.googleusercontent.apps.123:/oauth2redirect. The app, not a web server, receives the code.
func ValidateRedirectURI(raw string) error {
	if raw == "" || len(raw) > 200 {
		return errors.New("redirect_uri is empty or too long")
	}
	if !redirectRe.MatchString(raw) {
		return errors.New("redirect_uri has characters that are not allowed")
	}
	scheme := raw[:strings.Index(raw, ":")]
	if blockedRedirectSchemes[scheme] {
		return fmt.Errorf("redirect_uri must use the app's own scheme, not %s", scheme)
	}
	return nil
}

// Client performs the OAuth steps. The zero value is not usable; call New.
type Client struct {
	HTTP *http.Client
	// AllowHTTP lets tests use plain-http local servers. Production never sets it.
	AllowHTTP bool
	// ClientName is shown to the user by providers that display the registered name.
	ClientName string
	// Now is the clock (tests).
	Now func() time.Time
}

// New returns a Client with the SSRF-safe HTTP client.
func New() *Client { return &Client{HTTP: SafeClient(), ClientName: "Bordo"} }

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// ── discovery ────────────────────────────────────────────────────────────────

// ASMetadata is the part of the authorization server's metadata the flow uses.
type ASMetadata struct {
	Issuer                string   `json:"issuer"`
	AuthorizationEndpoint string   `json:"authorization_endpoint"`
	TokenEndpoint         string   `json:"token_endpoint"`
	RegistrationEndpoint  string   `json:"registration_endpoint"`
	CodeChallengeMethods  []string `json:"code_challenge_methods_supported"`
	TokenAuthMethods      []string `json:"token_endpoint_auth_methods_supported"`
	ScopesSupported       []string `json:"scopes_supported"`
}

// Discovery is what is learned about a protected MCP server.
type Discovery struct {
	// Resource is the canonical resource indicator sent as the `resource` parameter (RFC 8707).
	Resource string
	// Scopes the resource says it supports.
	Scopes []string
	AS     ASMetadata
}

type protectedResource struct {
	Resource      string   `json:"resource"`
	AuthServers   []string `json:"authorization_servers"`
	ScopesSupport []string `json:"scopes_supported"`
}

// canonical lower-cases the scheme and host and drops query, fragment and a trailing slash.
func canonical(u *url.URL) string {
	path := strings.TrimSuffix(u.EscapedPath(), "/")
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + path
}

// sameResource reports whether the resource named by the metadata covers the server URL: same origin
// and a path prefix. Without this check a hostile metadata document could claim another resource.
func sameResource(claimed, server *url.URL) bool {
	if !strings.EqualFold(claimed.Scheme, server.Scheme) || !strings.EqualFold(claimed.Host, server.Host) {
		return false
	}
	cp, sp := strings.TrimSuffix(claimed.Path, "/"), strings.TrimSuffix(server.Path, "/")
	return sp == cp || strings.HasPrefix(sp, cp+"/")
}

func (c *Client) getJSON(ctx context.Context, raw string, out any) error {
	u, err := checkURL(raw, c.AllowHTTP)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("fetching %s: %w", u.Host, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody))
		return fmt.Errorf("%s answered %d", u.Host, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(out)
}

// Discover finds the authorization server of the MCP server at serverURL. resourceMetadata is the
// URL from the server's 401 challenge, if it gave one.
func (c *Client) Discover(ctx context.Context, serverURL, resourceMetadata string) (*Discovery, error) {
	su, err := checkURL(serverURL, c.AllowHTTP)
	if err != nil {
		return nil, fmt.Errorf("server URL: %w", err)
	}
	origin := su.Scheme + "://" + su.Host

	var candidates []string
	if resourceMetadata != "" {
		candidates = append(candidates, resourceMetadata)
	}
	if p := strings.TrimSuffix(su.Path, "/"); p != "" {
		candidates = append(candidates, origin+"/.well-known/oauth-protected-resource"+p)
	}
	candidates = append(candidates, origin+"/.well-known/oauth-protected-resource")

	d := &Discovery{Resource: canonical(su)}
	issuer := origin // legacy servers are their own authorization server
	for _, cand := range candidates {
		var prm protectedResource
		if err := c.getJSON(ctx, cand, &prm); err != nil || len(prm.AuthServers) == 0 {
			continue
		}
		if prm.Resource != "" {
			ru, err := url.Parse(prm.Resource)
			if err != nil || !sameResource(ru, su) {
				return nil, errors.New("the server's metadata describes a different resource; refusing to sign in")
			}
			d.Resource = canonical(ru)
		}
		issuer = prm.AuthServers[0]
		d.Scopes = prm.ScopesSupport
		break
	}

	iu, err := checkURL(issuer, c.AllowHTTP)
	if err != nil {
		return nil, fmt.Errorf("authorization server: %w", err)
	}
	var meta ASMetadata
	var lastErr error
	for _, u := range asMetadataURLs(iu) {
		var m ASMetadata
		if err := c.getJSON(ctx, u, &m); err != nil {
			lastErr = err
			continue
		}
		if m.Issuer != "" && strings.TrimSuffix(m.Issuer, "/") != strings.TrimSuffix(iu.String(), "/") {
			lastErr = errors.New("authorization server metadata names a different issuer")
			continue
		}
		meta = m
		lastErr = nil
		break
	}
	if meta.AuthorizationEndpoint == "" || meta.TokenEndpoint == "" {
		if lastErr == nil {
			lastErr = errors.New("metadata has no authorization or token endpoint")
		}
		return nil, fmt.Errorf("could not discover the authorization server (%s): %w", iu.Host, lastErr)
	}
	for name, u := range map[string]string{"authorization_endpoint": meta.AuthorizationEndpoint, "token_endpoint": meta.TokenEndpoint, "registration_endpoint": meta.RegistrationEndpoint} {
		if u == "" {
			continue
		}
		if _, err := checkURL(u, c.AllowHTTP); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
	}
	if len(meta.CodeChallengeMethods) > 0 && !contains(meta.CodeChallengeMethods, "S256") {
		return nil, errors.New("the authorization server does not support PKCE S256")
	}
	if len(d.Scopes) == 0 {
		d.Scopes = meta.ScopesSupported
	}
	d.AS = meta
	return d, nil
}

func asMetadataURLs(issuer *url.URL) []string {
	origin := issuer.Scheme + "://" + issuer.Host
	path := strings.TrimSuffix(issuer.Path, "/")
	if path == "" {
		return []string{origin + "/.well-known/oauth-authorization-server", origin + "/.well-known/openid-configuration"}
	}
	return []string{
		origin + "/.well-known/oauth-authorization-server" + path,
		origin + "/.well-known/openid-configuration" + path,
		origin + path + "/.well-known/openid-configuration",
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// ── registration ─────────────────────────────────────────────────────────────

// Registration is the client a provider issued.
type Registration struct {
	ClientID     string
	ClientSecret string
}

// Register creates a public native client by Dynamic Client Registration (RFC 7591).
func (c *Client) Register(ctx context.Context, meta ASMetadata, redirectURI string) (*Registration, error) {
	if meta.RegistrationEndpoint == "" {
		return nil, ErrNeedsClientID
	}
	name := c.ClientName
	if name == "" {
		name = "Bordo"
	}
	body, _ := json.Marshal(map[string]any{
		"client_name":                name,
		"redirect_uris":              []string{redirectURI},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
		"application_type":           "native",
	})
	u, err := checkURL(meta.RegistrationEndpoint, c.AllowHTTP)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("registering a client: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return nil, fmt.Errorf("client registration was refused (%d): %s", resp.StatusCode, oauthError(raw))
	}
	var r struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	if err := json.Unmarshal(raw, &r); err != nil || r.ClientID == "" {
		return nil, errors.New("client registration returned no client_id")
	}
	return &Registration{ClientID: r.ClientID, ClientSecret: r.ClientSecret}, nil
}

// ── start ────────────────────────────────────────────────────────────────────

// StartParams describes the sign-in the app asked for.
type StartParams struct {
	Server           string // the name of the MCP server in Bordo: the state is bound to it
	ServerURL        string
	ResourceMetadata string // from the server's 401 challenge, may be empty
	RedirectURI      string
	ClientID         string // user-registered client; empty means register dynamically
	ClientSecret     string
	Scopes           []string
	ScopeHint        string // the scope parameter of the 401 challenge
}

// StartResult is what the app needs to open the browser.
type StartResult struct {
	AuthorizationURL string
	State            string
	ExpiresIn        int
}

func randomB64(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// Challenge is the PKCE S256 code_challenge for verifier.
func Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// Start discovers the server's authorization endpoints, obtains a client id, builds the PKCE
// authorization URL and records the sign-in in store.
func (c *Client) Start(ctx context.Context, store *Store, p StartParams) (*StartResult, error) {
	if err := ValidateRedirectURI(p.RedirectURI); err != nil {
		return nil, err
	}
	d, err := c.Discover(ctx, p.ServerURL, p.ResourceMetadata)
	if err != nil {
		return nil, err
	}
	clientID, clientSecret := p.ClientID, p.ClientSecret
	if clientID == "" {
		reg, err := c.Register(ctx, d.AS, p.RedirectURI)
		if err != nil {
			return nil, err
		}
		clientID, clientSecret = reg.ClientID, reg.ClientSecret
	}

	scopes := p.Scopes
	if len(scopes) == 0 {
		scopes = strings.Fields(p.ScopeHint)
	}
	if len(scopes) == 0 {
		scopes = d.Scopes
	}
	for _, s := range scopes {
		if !scopeRe.MatchString(s) {
			return nil, fmt.Errorf("invalid scope %q", truncate(s, 40))
		}
	}

	verifier, err := randomB64(32)
	if err != nil {
		return nil, err
	}
	state, err := randomB64(16)
	if err != nil {
		return nil, err
	}
	au, err := url.Parse(d.AS.AuthorizationEndpoint)
	if err != nil {
		return nil, err
	}
	q := au.Query()
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", p.RedirectURI)
	q.Set("code_challenge", Challenge(verifier))
	q.Set("code_challenge_method", "S256")
	q.Set("state", state)
	q.Set("resource", d.Resource)
	if len(scopes) > 0 {
		q.Set("scope", strings.Join(scopes, " "))
	}
	au.RawQuery = q.Encode()

	store.Put(&Pending{
		State: state, Server: p.Server, RedirectURI: p.RedirectURI, Verifier: verifier,
		ClientID: clientID, ClientSecret: clientSecret, TokenEndpoint: d.AS.TokenEndpoint,
		TokenAuthMethod: authMethod(d.AS, clientSecret), Resource: d.Resource, Scopes: scopes,
	})
	return &StartResult{AuthorizationURL: au.String(), State: state, ExpiresIn: int(StateTTL / time.Second)}, nil
}

// authMethod picks how the client authenticates at the token endpoint.
func authMethod(meta ASMetadata, secret string) string {
	if secret == "" {
		return "none"
	}
	if len(meta.TokenAuthMethods) == 0 || contains(meta.TokenAuthMethods, "client_secret_post") {
		return "post"
	}
	if contains(meta.TokenAuthMethods, "client_secret_basic") {
		return "basic"
	}
	return "post"
}

// ── tokens ───────────────────────────────────────────────────────────────────

// Tokens is a token endpoint's answer.
type Tokens struct {
	AccessToken  string
	RefreshToken string // empty when the server did not (re)issue one
	ExpiresAt    time.Time
	Scope        string
}

// Completed is the outcome of a finished sign-in.
type Completed struct {
	Server          string
	Tokens          *Tokens
	ClientID        string
	ClientSecret    string
	TokenEndpoint   string
	TokenAuthMethod string
	Resource        string
	Scopes          []string
}

// Complete finishes a sign-in: it consumes the state (single use), exchanges the code with the saved
// PKCE verifier and returns the tokens together with the client that obtained them.
func (c *Client) Complete(ctx context.Context, store *Store, state, code string) (*Completed, error) {
	p, err := store.Take(state)
	if err != nil {
		return nil, err
	}
	if code == "" {
		return nil, errors.New("no authorization code")
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {p.RedirectURI},
		"client_id":     {p.ClientID},
		"code_verifier": {p.Verifier},
		"resource":      {p.Resource},
	}
	tok, err := c.tokenRequest(ctx, p.TokenEndpoint, p.TokenAuthMethod, p.ClientID, p.ClientSecret, form)
	if err != nil {
		return nil, err
	}
	return &Completed{
		Server: p.Server, Tokens: tok, ClientID: p.ClientID, ClientSecret: p.ClientSecret,
		TokenEndpoint: p.TokenEndpoint, TokenAuthMethod: p.TokenAuthMethod, Resource: p.Resource, Scopes: p.Scopes,
	}, nil
}

// RefreshParams identifies the saved sign-in to renew.
type RefreshParams struct {
	TokenEndpoint string
	AuthMethod    string
	ClientID      string
	ClientSecret  string
	RefreshToken  string
	Resource      string
}

// Refresh exchanges a refresh token for a new access token. ErrInvalidGrant means the user has to
// sign in again; any other error may be transient, so the saved tokens should be kept.
func (c *Client) Refresh(ctx context.Context, p RefreshParams) (*Tokens, error) {
	if p.RefreshToken == "" {
		return nil, ErrInvalidGrant
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {p.RefreshToken},
		"client_id":     {p.ClientID},
	}
	if p.Resource != "" {
		form.Set("resource", p.Resource)
	}
	return c.tokenRequest(ctx, p.TokenEndpoint, p.AuthMethod, p.ClientID, p.ClientSecret, form)
}

func (c *Client) tokenRequest(ctx context.Context, endpoint, method, clientID, secret string, form url.Values) (*Tokens, error) {
	u, err := checkURL(endpoint, c.AllowHTTP)
	if err != nil {
		return nil, fmt.Errorf("token endpoint: %w", err)
	}
	if secret != "" && method != "basic" {
		form.Set("client_secret", secret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if secret != "" && method == "basic" {
		req.SetBasicAuth(url.QueryEscape(clientID), url.QueryEscape(secret))
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token request to %s failed: %w", u.Host, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		if e.Error == "invalid_grant" || e.Error == "invalid_token" {
			return nil, fmt.Errorf("%w (%s)", ErrInvalidGrant, oauthError(raw))
		}
		return nil, fmt.Errorf("token endpoint answered %d: %s", resp.StatusCode, oauthError(raw))
	}
	var r struct {
		AccessToken  string `json:"access_token"`
		TokenType    string `json:"token_type"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    any    `json:"expires_in"`
		Scope        string `json:"scope"`
	}
	if err := json.Unmarshal(raw, &r); err != nil || r.AccessToken == "" {
		return nil, errors.New("token endpoint returned no access token")
	}
	if r.TokenType != "" && !strings.EqualFold(r.TokenType, "bearer") {
		return nil, fmt.Errorf("unsupported token type %q", truncate(r.TokenType, 20))
	}
	t := &Tokens{AccessToken: r.AccessToken, RefreshToken: r.RefreshToken, Scope: r.Scope}
	if secs := seconds(r.ExpiresIn); secs > 0 {
		t.ExpiresAt = c.now().Add(time.Duration(secs) * time.Second)
	}
	return t, nil
}

// seconds reads expires_in, which some providers send as a string.
func seconds(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case string:
		n, _ := strconv.ParseInt(x, 10, 64)
		return n
	}
	return 0
}

// oauthError renders a provider's error body as "code: description" without echoing anything else.
func oauthError(raw []byte) string {
	var e struct {
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if json.Unmarshal(raw, &e) != nil || e.Error == "" {
		return "no details"
	}
	s := truncate(e.Error, 60)
	if e.Description != "" {
		s += ": " + truncate(e.Description, 200)
	}
	return s
}
