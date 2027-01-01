package server

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/hasangenc0/bordo/agent/internal/vault"
)

// "Continue with OpenRouter" replaces pasting a model API key. OpenRouter signs the user in and
// issues a key on their own account (OAuth with PKCE), and it serves DeepSeek and other models, so
// one sign-in works for them all.
//
// The flow runs on this server, not on the phone: the app asks for a sign-in link, opens it, and
// OpenRouter sends the browser back to this agent's public address, which trades the code for the key
// and keeps it in the encrypted vault. The key never passes through the phone. The code is useless
// without the verifier held here (PKCE), and a pending sign-in expires in ten minutes.

const (
	orAuthURL      = "https://openrouter.ai/auth"
	orKeysURL      = "https://openrouter.ai/api/v1/auth/keys"
	orChatURL      = "https://openrouter.ai/api/v1/chat/completions"
	orDefaultModel = "deepseek/deepseek-v4.1-flash" // reads images, like the direct DeepSeek default
	orVaultFile    = "llm.vault.enc"
	orVaultName    = "openrouter"
	orCallbackPath = "/llm/openrouter/callback"
	orPendingTTL   = 10 * time.Minute
	orMaxPending   = 8
)

type orPending struct {
	verifier string
	expires  time.Time
}

type orFlow struct {
	mu      sync.Mutex
	pending map[string]orPending
	keysURL string // tests point this at a fake
	now     func() time.Time
}

func (f *orFlow) clock() time.Time {
	if f.now != nil {
		return f.now()
	}
	return time.Now()
}

func (f *orFlow) exchangeURL() string {
	if f.keysURL != "" {
		return f.keysURL
	}
	return orKeysURL
}

func randomB64(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func pkceChallenge(verifier string) string {
	h := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

func (s *Server) orVault() (*vault.Vault, error) {
	secret := os.Getenv("BORDO_TOKEN")
	if secret == "" {
		return nil, fmt.Errorf("this server cannot store credentials (no BORDO_TOKEN)")
	}
	return vault.Open(filepath.Join(s.home, orVaultFile), secret)
}

// orStoredKey is the key kept from a sign-in, or "".
func (s *Server) orStoredKey() string {
	v, err := s.orVault()
	if err != nil {
		return ""
	}
	c, err := v.Get(orVaultName)
	if err != nil || c == nil {
		return ""
	}
	return strings.TrimSpace(c.Headers["key"])
}

// applyOpenRouter points the model client at OpenRouter with key. It wins over the environment and
// control-plane settings (including an Anthropic key) until the user disconnects.
func (s *Server) applyOpenRouter(key string) {
	model := strings.TrimSpace(os.Getenv("BORDO_OPENROUTER_MODEL"))
	if model == "" {
		model = orDefaultModel
	}
	s.provMu.Lock()
	defer s.provMu.Unlock()
	if s.llm == nil {
		s.llm = &LLMClient{http: &http.Client{Timeout: 180 * time.Second}}
	}
	s.llm.Token, s.llm.APIURL, s.llm.Model = key, orChatURL, model
	s.orActive = true
}

// clearOpenRouter goes back to whatever the environment and control plane configure.
func (s *Server) clearOpenRouter() {
	fresh := NewLLMClient(s.cfg.APIKey)
	s.provMu.Lock()
	defer s.provMu.Unlock()
	if s.llm == nil {
		s.llm = fresh
	} else {
		s.llm.Token, s.llm.APIURL, s.llm.Model = fresh.Token, fresh.APIURL, fresh.Model
	}
	s.orActive = false
	s.provFetched = time.Time{}
}

func (s *Server) orIsActive() bool {
	s.provMu.Lock()
	defer s.provMu.Unlock()
	return s.orActive
}

// initOpenRouter restores a saved sign-in after a restart.
func (s *Server) initOpenRouter() {
	if k := s.orStoredKey(); k != "" {
		s.applyOpenRouter(k)
	}
}

// GET /llm/status
func (s *Server) handleLLMStatus(w http.ResponseWriter, r *http.Request) {
	s.provMu.Lock()
	active, token, model := s.orActive, "", ""
	if s.llm != nil {
		token, model = s.llm.Token, s.llm.Model
	}
	s.provMu.Unlock()
	provider := "none"
	switch {
	case active:
		provider = "openrouter"
	case os.Getenv("ANTHROPIC_API_KEY") != "" && os.Getenv("BORDO_LLM_PROVIDER") != "openai":
		provider = "anthropic"
		model = os.Getenv("BORDO_ANTHROPIC_MODEL")
	case token != "":
		provider = "api-key"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"provider": provider, "model": model,
		"can_sign_in": s.publicHost(r) != "",
	})
}

// publicHost is the name OpenRouter sends the browser back to. It is BORDO_PUBLIC_HOSTNAME when that
// is set. Otherwise it is the name the phone used to reach this server, when that is a real https
// name: a server made by an older CLI never had the variable, but the request itself says where it
// came in. Only a caller holding the agent token gets here, so the Host header is not attacker input.
func (s *Server) publicHost(r *http.Request) string {
	h := strings.TrimSpace(os.Getenv("BORDO_PUBLIC_HOSTNAME"))
	h = strings.TrimPrefix(strings.TrimPrefix(h, "https://"), "http://")
	h = strings.Trim(h, "/")
	if h != "" || r == nil {
		return h
	}
	viaHTTPS := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") || strings.Contains(r.Header.Get("Cf-Visitor"), `"https"`)
	if !viaHTTPS {
		return ""
	}
	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	if host == "" || !strings.Contains(host, ".") || net.ParseIP(host) != nil || host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return ""
	}
	return host
}

// POST /llm/openrouter/start
func (s *Server) handleOpenRouterStart(w http.ResponseWriter, r *http.Request) {
	host := s.publicHost(r)
	if host == "" {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this server has no public address for OpenRouter to send you back to, so sign-in is not available. Paste an API key instead."})
		return
	}
	verifier, err1 := randomB64(32)
	state, err2 := randomB64(16)
	if err1 != nil || err2 != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not start the sign-in"})
		return
	}
	f := &s.or
	f.mu.Lock()
	if f.pending == nil {
		f.pending = map[string]orPending{}
	}
	now := f.clock()
	for k, p := range f.pending {
		if now.After(p.expires) {
			delete(f.pending, k)
		}
	}
	if len(f.pending) >= orMaxPending {
		f.mu.Unlock()
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many sign-ins are waiting; try again in a few minutes"})
		return
	}
	f.pending[state] = orPending{verifier: verifier, expires: now.Add(orPendingTTL)}
	f.mu.Unlock()

	q := url.Values{}
	q.Set("callback_url", "https://"+host+orCallbackPath)
	q.Set("code_challenge", pkceChallenge(verifier))
	q.Set("code_challenge_method", "S256")
	q.Set("state", state)
	q.Set("key_label", "Bordo")
	writeJSON(w, http.StatusOK, map[string]any{"url": orAuthURL + "?" + q.Encode(), "expires_in": int(orPendingTTL.Seconds())})
}

// GET /llm/openrouter/callback: public, because it is the browser coming back from OpenRouter. The
// random state ties it to a sign-in this server started, and each state works once.
func (s *Server) handleOpenRouterCallback(w http.ResponseWriter, r *http.Request) {
	page := func(code int, title, msg string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(code)
		fmt.Fprintf(w, `<!doctype html><meta name=viewport content="width=device-width,initial-scale=1"><title>%s</title><body style="font-family:-apple-system,sans-serif;text-align:center;padding:3rem 1.5rem"><h2>%s</h2><p>%s</p>`,
			html.EscapeString(title), html.EscapeString(title), html.EscapeString(msg))
	}
	q := r.URL.Query()
	state, code := q.Get("state"), q.Get("code")
	f := &s.or
	f.mu.Lock()
	p, ok := f.pending[state]
	delete(f.pending, state)
	f.mu.Unlock()
	if !ok || f.clock().After(p.expires) {
		page(http.StatusBadRequest, "Sign-in expired", "Go back to the Bordo app and start the sign-in again.")
		return
	}
	if code == "" {
		page(http.StatusBadRequest, "Sign-in was cancelled", "Nothing was changed. You can close this page.")
		return
	}
	body, _ := json.Marshal(map[string]string{"code": code, "code_verifier": p.verifier, "code_challenge_method": "S256"})
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, f.exchangeURL(), bytes.NewReader(body))
	if err != nil {
		page(http.StatusInternalServerError, "Sign-in failed", "Try again from the Bordo app.")
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		page(http.StatusBadGateway, "Could not reach OpenRouter", "Try again from the Bordo app.")
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var out struct {
		Key string `json:"key"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &out) != nil || out.Key == "" {
		page(http.StatusBadGateway, "OpenRouter did not accept the sign-in", "Try again from the Bordo app.")
		return
	}
	v, err := s.orVault()
	if err == nil {
		err = v.Put(orVaultName, &vault.Credential{Headers: map[string]string{"key": out.Key}})
	}
	if err != nil {
		page(http.StatusInternalServerError, "Could not save the key", "This server cannot store credentials. Try again after checking its setup.")
		return
	}
	s.applyOpenRouter(out.Key)
	s.logger.Info("model provider switched to OpenRouter through sign-in")
	page(http.StatusOK, "Connected to OpenRouter", "You can close this page and go back to Bordo.")
}

// DELETE /llm/openrouter
func (s *Server) handleOpenRouterDisconnect(w http.ResponseWriter, r *http.Request) {
	if v, err := s.orVault(); err == nil {
		if err := v.Delete(orVaultName); err != nil && err != vault.ErrNotFound {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}
	s.clearOpenRouter()
	s.handleLLMStatus(w, r)
}
