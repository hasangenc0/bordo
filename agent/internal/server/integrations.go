package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/hasangenc0/bordo/agent/internal/mcpauth"
	"github.com/hasangenc0/bordo/agent/internal/mcpclient"
	"github.com/hasangenc0/bordo/agent/internal/vault"
)

// Integrations: MCP servers the user adds, and signs in to, from the phone.
//
// These are plain HTTP handlers behind the agent token. They are deliberately not tools: the model
// must never be able to add a server, read a credential or complete a sign-in, because a page it
// reads could ask it to. Credentials (header values, OAuth client secret, tokens) are written only to
// the encrypted vault and are never returned, logged or put into an error.

const (
	maxIntegrationBody = 64 << 10
	maxAppServers      = 32
	maxHeaders         = 16
	appConfigFile      = "mcp-app.json"
	vaultFile          = "vault.enc"
	// refreshMargin renews an access token this long before it expires.
	refreshMargin = 60 * time.Second
)

var (
	appNameRe    = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)
	headerNameRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	scopeTokenRe = regexp.MustCompile(`^[\x21\x23-\x5B\x5D-\x7E]{1,128}$`)
	// Headers the transport owns: letting a client set them would break the protocol or smuggle requests.
	reservedHeaders = map[string]bool{
		"host": true, "content-length": true, "content-type": true, "accept": true, "transfer-encoding": true,
		"connection": true, "upgrade": true, "mcp-session-id": true, "mcp-protocol-version": true, "te": true, "trailer": true,
	}
)

// appServer is the non-secret record of a server added from the app (mcp-app.json).
type appServer struct {
	Name        string   `json:"name"`
	URL         string   `json:"url"`
	AutoApprove bool     `json:"auto_approve,omitempty"`
	Auth        string   `json:"auth"` // none, header, oauth, github (the control plane's GitHub login)
	HeaderNames []string `json:"header_names,omitempty"`
}

type appConfig struct {
	Servers []*appServer `json:"servers"`
}

type integrations struct {
	log     *slog.Logger
	mcp     *mcpclient.Manager
	vault   *vault.Vault
	vaultEr error
	oauth   *mcpauth.Client
	pending *mcpauth.Store
	path    string

	mu   sync.Mutex // guards apps and the config file
	apps map[string]*appServer

	// gh is Bordo's GitHub login (the control plane's); ghSrc holds one token source per server that
	// uses it. Tests replace gh with a fake.
	gh    githubLogin
	ghMu  sync.Mutex
	ghSrc map[string]*githubTokens

	// allowLoopback lets tests use plain-http servers on loopback. Production never sets it.
	allowLoopback bool
	loaded        chan struct{} // closed once the saved servers have been started
}

// testIntegrationsInit lets a test relax what production forbids (plain http, loopback, a local
// authorization server) before the saved servers start. It is nil outside tests.
var testIntegrationsInit func(*integrations)

// newIntegrations opens the vault and the saved server list and starts the saved servers in the
// background. A missing BORDO_TOKEN does not stop the agent: servers without credentials still work and
// anything that would store a credential is refused with a clear message.
func newIntegrations(s *Server) (*integrations, error) {
	if s.mcp == nil {
		return nil, errors.New("integrations: the MCP manager is not set up")
	}
	home := s.home
	if home == "" {
		home = bordoHome()
	}
	log := s.logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	i := &integrations{
		log: log, mcp: s.mcp, oauth: mcpauth.New(), pending: mcpauth.NewStore(),
		path: filepath.Join(home, appConfigFile), apps: map[string]*appServer{}, loaded: make(chan struct{}),
		ghSrc: map[string]*githubTokens{},
	}
	if s.cpClient != nil {
		i.gh = &cpGitHubLogin{cp: s.cpClient}
	}
	v, err := vault.Open(filepath.Join(home, vaultFile), os.Getenv("BORDO_TOKEN"))
	if err != nil {
		i.vaultEr = err
		log.Warn("integrations: credential storage is unavailable", "reason", err.Error())
	} else {
		i.vault = v
	}
	if err := i.readApps(); err != nil {
		return nil, err
	}
	if testIntegrationsInit != nil {
		testIntegrationsInit(i)
	}
	go func() {
		defer close(i.loaded)
		i.loadAll(context.Background())
	}()
	return i, nil
}

func (i *integrations) routes(r chi.Router) {
	r.Get("/integrations/mcp", i.list)
	r.Post("/integrations/mcp", i.create)
	r.Get("/integrations/catalog", i.catalogList)
	r.Post("/integrations/mcp/catalog", i.catalogAdd)
	r.Post("/integrations/mcp/oauth/complete", i.oauthComplete)
	r.Delete("/integrations/mcp/{name}", i.remove)
	r.Post("/integrations/mcp/{name}/reconnect", i.reconnect)
	r.Post("/integrations/mcp/{name}/oauth/start", i.oauthStart)
}

// ── saved servers ────────────────────────────────────────────────────────────

func (i *integrations) readApps() error {
	raw, err := os.ReadFile(i.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var cfg appConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		// Overwriting a file we cannot parse would silently destroy the user's list.
		return fmt.Errorf("%s is not valid JSON; fix or remove it: %w", i.path, err)
	}
	for _, a := range cfg.Servers {
		if a != nil && appNameRe.MatchString(a.Name) {
			i.apps[a.Name] = a
		}
	}
	return nil
}

// writeApps persists the list atomically with mode 0600. The caller holds i.mu.
func (i *integrations) writeApps() error {
	list := make([]*appServer, 0, len(i.apps))
	for _, a := range i.apps {
		list = append(list, a)
	}
	sort.Slice(list, func(x, y int) bool { return list[x].Name < list[y].Name })
	raw, err := json.MarshalIndent(appConfig{Servers: list}, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(i.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".mcp-app-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), i.path)
}

// loadAll starts every saved server. Credentials are read from the vault here, in memory only.
func (i *integrations) loadAll(ctx context.Context) {
	i.mu.Lock()
	list := make([]*appServer, 0, len(i.apps))
	for _, a := range i.apps {
		list = append(list, a)
	}
	i.mu.Unlock()
	var wg sync.WaitGroup
	for _, a := range list {
		wg.Add(1)
		go func(a *appServer) {
			defer wg.Done()
			cfg := i.serverConfig(a)
			if a.Auth == "header" {
				if i.vault == nil {
					i.log.Warn("integrations: no credential storage, starting without headers", "server", a.Name)
				} else if cred, err := i.vault.Get(a.Name); err != nil {
					i.log.Warn("integrations: saved headers are unreadable, sign in again", "server", a.Name, "reason", err.Error())
				} else {
					cfg.Headers = cred.Headers
				}
			}
			if err := i.mcp.AddServer(ctx, a.Name, cfg); err != nil {
				i.log.Warn("integrations: could not start a saved server", "server", a.Name, "reason", err.Error())
			}
		}(a)
	}
	wg.Wait()
}

// serverConfig is the manager configuration for a saved server, without headers.
func (i *integrations) serverConfig(a *appServer) mcpclient.ServerConfig {
	cfg := mcpclient.ServerConfig{Type: "http", URL: a.URL, AutoApprove: a.AutoApprove, Trusted: i.allowLoopback}
	switch a.Auth {
	case "oauth":
		cfg.Auth = &vaultTokens{i: i, name: a.Name}
	case "github":
		cfg.Auth = i.githubSource(a.Name)
	}
	return cfg
}

// ── OAuth token source ───────────────────────────────────────────────────────

// vaultTokens serves access tokens from the vault and renews them with the refresh token.
type vaultTokens struct {
	i    *integrations
	name string

	mu       sync.Mutex
	rejected string // an access token the server refused: renew instead of handing it out again
}

func (t *vaultTokens) Token(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.i.vault == nil {
		return "", mcpclient.ErrNeedsAuth
	}
	cred, err := t.i.vault.Get(t.name)
	switch {
	case errors.Is(err, vault.ErrNotFound), errors.Is(err, vault.ErrUnreadable):
		return "", mcpclient.ErrNeedsAuth
	case err != nil:
		return "", err
	}
	o := cred.OAuth
	if o == nil || (o.AccessToken == "" && o.RefreshToken == "") {
		return "", mcpclient.ErrNeedsAuth
	}
	expired := !o.ExpiresAt.IsZero() && time.Until(o.ExpiresAt) < refreshMargin
	if o.AccessToken != "" && !expired && o.AccessToken != t.rejected {
		return o.AccessToken, nil
	}
	if o.RefreshToken == "" {
		return "", mcpclient.ErrNeedsAuth
	}
	tok, err := t.i.oauth.Refresh(ctx, mcpauth.RefreshParams{
		TokenEndpoint: o.TokenEndpoint, AuthMethod: o.TokenAuthMethod, ClientID: o.ClientID,
		ClientSecret: o.ClientSecret, RefreshToken: o.RefreshToken, Resource: o.Resource,
	})
	if errors.Is(err, mcpauth.ErrInvalidGrant) {
		// Revoked or expired for good: forget the tokens so nothing keeps retrying.
		o.AccessToken, o.RefreshToken, o.ExpiresAt = "", "", time.Time{}
		_ = t.i.vault.Put(t.name, cred)
		t.i.log.Info("integrations: a saved sign-in was rejected", "server", t.name)
		return "", mcpclient.ErrNeedsAuth
	}
	if err != nil {
		return "", errors.New("could not renew the sign-in: " + t.i.scrub(t.name, err.Error()))
	}
	o.AccessToken, o.ExpiresAt = tok.AccessToken, tok.ExpiresAt
	if tok.RefreshToken != "" {
		o.RefreshToken = tok.RefreshToken
	}
	if err := t.i.vault.Put(t.name, cred); err != nil {
		t.i.log.Warn("integrations: could not save a renewed token", "server", t.name, "reason", err.Error())
	}
	t.rejected = ""
	return tok.AccessToken, nil
}

func (t *vaultTokens) Invalidate(rejected string) {
	t.mu.Lock()
	t.rejected = rejected
	t.mu.Unlock()
}

// scrub removes every stored secret of a server from text that is about to leave the process.
func (i *integrations) scrub(name, s string) string {
	if src := i.githubSourceFor(name); src != nil && s != "" {
		if tok := src.peek(); len(tok) >= 6 {
			s = strings.ReplaceAll(s, tok, "[redacted]")
		}
	}
	if s == "" || i.vault == nil {
		return s
	}
	cred, err := i.vault.Get(name)
	if err != nil {
		return s
	}
	var secrets []string
	for _, v := range cred.Headers {
		secrets = append(secrets, v, strings.TrimPrefix(v, "Bearer "))
	}
	if o := cred.OAuth; o != nil {
		secrets = append(secrets, o.ClientSecret, o.AccessToken, o.RefreshToken)
	}
	for _, sec := range secrets {
		if len(sec) >= 6 {
			s = strings.ReplaceAll(s, sec, "[redacted]")
		}
	}
	return s
}

// ── responses ────────────────────────────────────────────────────────────────

type apiServer struct {
	Name        string `json:"name"`
	URL         string `json:"url,omitempty"`
	Transport   string `json:"transport"`
	Source      string `json:"source"`
	State       string `json:"state"`
	Error       string `json:"error,omitempty"`
	Tools       int    `json:"tools"`
	Auth        string `json:"auth"`
	AutoApprove bool   `json:"auto_approve"`
}

func (i *integrations) view(st mcpclient.ServerStatus) apiServer {
	a := apiServer{
		Name: st.Name, URL: st.URL, Transport: st.Transport, Source: st.Source, State: st.State,
		Tools: st.Tools, Auth: st.Auth, AutoApprove: st.AutoApprove,
	}
	a.Error = st.Error
	if st.Source == mcpclient.SourceApp {
		a.Error = i.scrub(st.Name, st.Error)
	}
	return a
}

func (i *integrations) viewOf(name string) (apiServer, bool) {
	st, ok := i.mcp.ServerStatus(name)
	if !ok {
		return apiServer{}, false
	}
	i.mu.Lock()
	app := i.apps[name]
	i.mu.Unlock()
	v := i.view(st)
	if app != nil { // the saved kind is authoritative once a sign-in has been set up
		v.Auth = app.Auth
		if app.Auth == "github" && v.State == "needs_auth" {
			v.Error = i.githubHint(name)
		}
	}
	return v, true
}

func fail(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxIntegrationBody)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		fail(w, http.StatusBadRequest, "invalid request body")
		return false
	}
	return true
}

// ── handlers ─────────────────────────────────────────────────────────────────

func (i *integrations) list(w http.ResponseWriter, r *http.Request) {
	status := i.mcp.Status()
	out := make([]apiServer, 0, len(status))
	for _, st := range status {
		if v, ok := i.viewOf(st.Name); ok {
			out = append(out, v)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"servers": out})
}

type oauthReq struct {
	ClientID     string   `json:"client_id"`
	ClientSecret string   `json:"client_secret"`
	Scopes       []string `json:"scopes"`
}

type createReq struct {
	Name        string            `json:"name"`
	URL         string            `json:"url"`
	Headers     map[string]string `json:"headers"`
	OAuth       *oauthReq         `json:"oauth"`
	AutoApprove bool              `json:"auto_approve"`
}

func (i *integrations) checkServerURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return errors.New("url is not valid")
	}
	if u.Scheme != "https" && !(i.allowLoopback && u.Scheme == "http") {
		return errors.New("url must be https")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("url must not contain credentials, a query or a fragment: put tokens in headers")
	}
	if len(raw) > 512 {
		return errors.New("url is too long")
	}
	return nil
}

func validateHeaders(h map[string]string) error {
	if len(h) > maxHeaders {
		return fmt.Errorf("at most %d headers", maxHeaders)
	}
	for k, v := range h {
		if !headerNameRe.MatchString(k) || reservedHeaders[strings.ToLower(k)] {
			return fmt.Errorf("header name %q is not allowed", truncateStr(k, 40))
		}
		if len(v) == 0 || len(v) > 4096 || strings.ContainsAny(v, "\r\n\x00") {
			return fmt.Errorf("header %q has an invalid value", k)
		}
	}
	return nil
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func (i *integrations) create(w http.ResponseWriter, r *http.Request) {
	var req createReq
	if !decode(w, r, &req) {
		return
	}
	switch {
	case !appNameRe.MatchString(req.Name) || req.Name == "oauth" || req.Name == "catalog":
		fail(w, http.StatusBadRequest, "name must be 1-32 characters of a-z, 0-9, _ or -")
		return
	}
	if err := i.checkServerURL(req.URL); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateHeaders(req.Headers); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.OAuth != nil {
		if len(req.OAuth.ClientID) > 256 || len(req.OAuth.ClientSecret) > 512 || len(req.OAuth.Scopes) > 32 {
			fail(w, http.StatusBadRequest, "oauth settings are too long")
			return
		}
		for _, s := range req.OAuth.Scopes {
			if !scopeTokenRe.MatchString(s) {
				fail(w, http.StatusBadRequest, "oauth scopes contain invalid characters")
				return
			}
		}
		if len(req.Headers) > 0 {
			fail(w, http.StatusBadRequest, "use either headers or oauth for one server")
			return
		}
	}
	v, code, msg := i.addServer(r.Context(), addSpec{Name: req.Name, URL: req.URL, Headers: req.Headers, OAuth: req.OAuth, AutoApprove: req.AutoApprove})
	if msg != "" {
		fail(w, code, msg)
		return
	}
	writeJSON(w, http.StatusCreated, v)
}

// addSpec is a validated request to add a server: the shared input of the manual add and the catalog.
type addSpec struct {
	Name        string
	URL         string
	Headers     map[string]string
	OAuth       *oauthReq
	GitHub      bool // use Bordo's GitHub login as the bearer (no credential is stored)
	AutoApprove bool
}

// addServer stores a server's configuration and credentials, starts it and returns its view. The
// caller has already validated every field. On failure it returns an HTTP status and a message that
// is safe to show, and leaves nothing behind.
func (i *integrations) addServer(ctx context.Context, spec addSpec) (apiServer, int, string) {
	hasCreds := len(spec.Headers) > 0 || (spec.OAuth != nil && (spec.OAuth.ClientSecret != "" || spec.OAuth.ClientID != "" || len(spec.OAuth.Scopes) > 0))
	if hasCreds && i.vault == nil {
		return apiServer{}, http.StatusServiceUnavailable, "credentials cannot be stored on this server: " + i.vaultEr.Error()
	}

	app := &appServer{Name: spec.Name, URL: spec.URL, AutoApprove: spec.AutoApprove, Auth: "none"}
	switch {
	case len(spec.Headers) > 0:
		app.Auth = "header"
		for k := range spec.Headers {
			app.HeaderNames = append(app.HeaderNames, k)
		}
		sort.Strings(app.HeaderNames)
	case spec.OAuth != nil:
		app.Auth = "oauth"
	case spec.GitHub:
		app.Auth = "github"
	}

	i.mu.Lock()
	if _, exists := i.apps[spec.Name]; exists {
		i.mu.Unlock()
		return apiServer{}, http.StatusConflict, "a server with that name already exists"
	}
	if _, exists := i.mcp.ServerStatus(spec.Name); exists {
		i.mu.Unlock()
		return apiServer{}, http.StatusConflict, "a server with that name already exists"
	}
	if len(i.apps) >= maxAppServers {
		i.mu.Unlock()
		return apiServer{}, http.StatusBadRequest, "too many servers"
	}
	if hasCreds {
		cred := &vault.Credential{Headers: spec.Headers}
		if spec.OAuth != nil {
			cred.OAuth = &vault.OAuthCreds{ClientID: spec.OAuth.ClientID, ClientSecret: spec.OAuth.ClientSecret, Scopes: spec.OAuth.Scopes}
		}
		if err := i.vault.Put(spec.Name, cred); err != nil {
			i.mu.Unlock()
			i.log.Error("integrations: storing credentials failed", "server", spec.Name)
			return apiServer{}, http.StatusInternalServerError, "could not store the credentials"
		}
	}
	i.apps[spec.Name] = app
	if err := i.writeApps(); err != nil {
		delete(i.apps, spec.Name)
		if hasCreds {
			_ = i.vault.Delete(spec.Name)
		}
		i.mu.Unlock()
		i.log.Error("integrations: saving the server list failed", "reason", err.Error())
		return apiServer{}, http.StatusInternalServerError, "could not save the server"
	}
	i.mu.Unlock()

	cfg := i.serverConfig(app)
	cfg.Headers = spec.Headers
	if err := i.mcp.AddServer(ctx, spec.Name, cfg); err != nil {
		i.dropApp(spec.Name)
		return apiServer{}, http.StatusBadRequest, err.Error()
	}
	i.log.Info("integrations: server added", "server", spec.Name, "auth", app.Auth)
	v, _ := i.viewOf(spec.Name)
	return v, http.StatusCreated, ""
}

// dropApp forgets a server everywhere: list, config file and vault.
func (i *integrations) dropApp(name string) {
	i.mu.Lock()
	delete(i.apps, name)
	if err := i.writeApps(); err != nil {
		i.log.Error("integrations: saving the server list failed", "reason", err.Error())
	}
	i.mu.Unlock()
	if i.vault != nil {
		_ = i.vault.Delete(name)
	}
}

func (i *integrations) remove(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	i.mu.Lock()
	_, isApp := i.apps[name]
	i.mu.Unlock()
	if !isApp {
		if _, ok := i.mcp.ServerStatus(name); ok {
			fail(w, http.StatusBadRequest, "that server is configured in mcp.json and cannot be removed here")
		} else {
			fail(w, http.StatusNotFound, "no such server")
		}
		return
	}
	if err := i.mcp.RemoveServer(name); err != nil && !errors.Is(err, mcpclient.ErrNoServer) {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	i.dropApp(name)
	i.log.Info("integrations: server removed", "server", name)
	w.WriteHeader(http.StatusNoContent)
}

func (i *integrations) reconnect(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := i.mcp.ReconnectServer(r.Context(), name); err != nil {
		fail(w, http.StatusNotFound, "no such server")
		return
	}
	v, _ := i.viewOf(name)
	writeJSON(w, http.StatusOK, v)
}

type startReq struct {
	RedirectURI string `json:"redirect_uri"`
}

func (i *integrations) oauthStart(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	var req startReq
	if !decode(w, r, &req) {
		return
	}
	if err := mcpauth.ValidateRedirectURI(req.RedirectURI); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	i.mu.Lock()
	app := i.apps[name]
	i.mu.Unlock()
	if app == nil {
		if _, ok := i.mcp.ServerStatus(name); ok {
			fail(w, http.StatusBadRequest, "sign-in is only available for servers added from the app")
		} else {
			fail(w, http.StatusNotFound, "no such server")
		}
		return
	}
	if app.Auth == "header" {
		fail(w, http.StatusBadRequest, "this server uses a header token, not a sign-in; remove it and add it again to change that")
		return
	}
	if app.Auth == "github" {
		fail(w, http.StatusBadRequest, "this server uses your Bordo GitHub login: connect GitHub in the app instead")
		return
	}
	if i.vault == nil {
		fail(w, http.StatusServiceUnavailable, "sign-in tokens cannot be stored on this server: "+i.vaultEr.Error())
		return
	}
	params := mcpauth.StartParams{Server: name, ServerURL: app.URL, RedirectURI: req.RedirectURI}
	if st, ok := i.mcp.ServerStatus(name); ok {
		params.ResourceMetadata, params.ScopeHint = st.ResourceMetadata, st.Scope
	}
	if cred, err := i.vault.Get(name); err == nil && cred.OAuth != nil {
		params.ClientID, params.ClientSecret, params.Scopes = cred.OAuth.ClientID, cred.OAuth.ClientSecret, cred.OAuth.Scopes
	}
	res, err := i.oauth.Start(r.Context(), i.pending, params)
	if err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, mcpauth.ErrNeedsClientID) {
			code = http.StatusBadRequest
		}
		i.log.Info("integrations: sign-in could not start", "server", name)
		fail(w, code, i.scrub(name, err.Error()))
		return
	}
	// A server added without any sign-in configuration becomes an OAuth server now, so its token source
	// is in place when the app comes back with the code.
	if app.Auth != "oauth" {
		i.mu.Lock()
		app.Auth = "oauth"
		_ = i.writeApps()
		i.mu.Unlock()
		cfg := i.serverConfig(app)
		if err := i.mcp.AddServer(r.Context(), name, cfg); err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"authorization_url": res.AuthorizationURL, "state": res.State, "expires_in": res.ExpiresIn})
}

type completeReq struct {
	State            string `json:"state"`
	Code             string `json:"code"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

func (i *integrations) oauthComplete(w http.ResponseWriter, r *http.Request) {
	var req completeReq
	if !decode(w, r, &req) {
		return
	}
	if len(req.State) > 200 || len(req.Code) > 4096 {
		fail(w, http.StatusBadRequest, "invalid request")
		return
	}
	if req.Error != "" {
		// The user said no (or the provider failed). Spend the state so it cannot be replayed.
		_, _ = i.pending.Take(req.State)
		fail(w, http.StatusBadRequest, "sign-in was not completed: "+truncateStr(req.Error, 60)+descSuffix(req.ErrorDescription))
		return
	}
	if i.vault == nil {
		fail(w, http.StatusServiceUnavailable, "sign-in tokens cannot be stored on this server: "+i.vaultEr.Error())
		return
	}
	done, err := i.oauth.Complete(r.Context(), i.pending, req.State, req.Code)
	if err != nil {
		if errors.Is(err, mcpauth.ErrBadState) {
			fail(w, http.StatusBadRequest, err.Error())
			return
		}
		i.log.Info("integrations: sign-in failed")
		fail(w, http.StatusBadRequest, i.scrubAll(err.Error(), req.Code))
		return
	}
	i.mu.Lock()
	app := i.apps[done.Server]
	i.mu.Unlock()
	if app == nil {
		fail(w, http.StatusNotFound, "that server was removed while you were signing in")
		return
	}
	cred, err := i.vault.Get(done.Server)
	if err != nil || cred == nil {
		cred = &vault.Credential{}
	}
	cred.OAuth = &vault.OAuthCreds{
		ClientID: done.ClientID, ClientSecret: done.ClientSecret, AccessToken: done.Tokens.AccessToken,
		RefreshToken: done.Tokens.RefreshToken, ExpiresAt: done.Tokens.ExpiresAt, TokenEndpoint: done.TokenEndpoint,
		TokenAuthMethod: done.TokenAuthMethod, Resource: done.Resource, Scopes: done.Scopes,
	}
	if err := i.vault.Put(done.Server, cred); err != nil {
		i.log.Error("integrations: storing the sign-in failed", "server", done.Server)
		fail(w, http.StatusInternalServerError, "could not store the sign-in")
		return
	}
	i.mu.Lock()
	if app.Auth != "oauth" {
		app.Auth = "oauth"
		_ = i.writeApps()
	}
	i.mu.Unlock()
	if err := i.mcp.ReconnectServer(r.Context(), done.Server); err != nil {
		// The server vanished between the lookup and now; the sign-in is stored for its re-creation.
		fail(w, http.StatusNotFound, "no such server")
		return
	}
	i.log.Info("integrations: signed in", "server", done.Server)
	v, _ := i.viewOf(done.Server)
	writeJSON(w, http.StatusOK, v)
}

func descSuffix(d string) string {
	d = strings.TrimSpace(d)
	if d == "" {
		return ""
	}
	return ": " + truncateStr(d, 120)
}

// scrubAll removes the given secrets from text.
func (i *integrations) scrubAll(s string, secrets ...string) string {
	for _, sec := range secrets {
		if len(sec) >= 6 {
			s = strings.ReplaceAll(s, sec, "[redacted]")
		}
	}
	return s
}
