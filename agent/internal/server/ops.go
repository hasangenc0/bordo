package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/hasangenc0/bordo/agent/internal/infisical"
	"github.com/hasangenc0/bordo/agent/internal/supervisor"
)

// The /ops endpoints let the owner's phone see whether Bordo's secrets are in place and restart
// services so changed secrets apply, without a shell on the server. They are plain HTTP handlers
// behind the agent token. They are NOT tools: nothing the model reads or writes can reach them, so a
// prompt-injected page cannot restart the stack.

const (
	opsDefaultSecretFile = "/run/secrets/infisical_client_secret"
	opsMaxBody           = 4 << 10
)

// opsSecretSpec is one secret Bordo knows about. The table mirrors secretPaths in cli/cmd/secrets.go
// (the CLI module cannot be imported from the agent).
type opsSecretSpec struct {
	Name string
	Path string
}

var (
	opsRequiredSecrets = []opsSecretSpec{
		{"BORDO_INTERNAL_TOKEN", "/shared"},
		{"BORDO_AGENT_TOKEN", "/shared"},
		{"BORDO_CONSOLE_PASSWORD", "/console"},
	}
	opsOptionalSecrets = []opsSecretSpec{
		{"BORDO_SUPERVISOR_TOKEN", "/shared"},
		{"ANTHROPIC_API_KEY", "/agent"},
		{"DEEPSEEK_API_KEY", "/agent"},
		{"CLOUDFLARE_TUNNEL_TOKEN", "/cloudflared"},
		{"CLOUDFLARE_API_TOKEN", "/cloudflare"},
		{"HCLOUD_TOKEN", "/cloud"},
		{"BORDO_CF_ACCESS_CLIENT_ID", "/access"},
		{"BORDO_CF_ACCESS_CLIENT_SECRET", "/access"},
	}
)

type ops struct {
	s  *Server
	hc *http.Client
}

// newOps returns the handlers for /ops. Configuration is read from the environment on each call, so
// tests (and a restart with new settings) need no extra plumbing.
func newOps(s *Server) *ops {
	return &ops{s: s, hc: &http.Client{
		Timeout: 8 * time.Second,
		// The supervisor token must never follow a redirect to somewhere else.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// routes registers /ops/status, /ops/restart, /ops/secrets and /ops/health on r.
func (o *ops) routes(r chi.Router) {
	r.Get("/ops/status", o.handleStatus)
	r.Post("/ops/restart", o.handleRestart)
	r.Get("/ops/secrets", o.handleSecrets)
	r.Get("/ops/health", o.handleHealth)
	o.updateRoutes(r)
}

// opsSupervisorConn is where and how to reach the supervisor; ok is false when it is not configured.
func opsSupervisorConn() (url, token string, ok bool) {
	url = strings.TrimRight(os.Getenv("BORDO_SUPERVISOR_URL"), "/")
	token = os.Getenv("BORDO_SUPERVISOR_TOKEN")
	return url, token, url != "" && token != ""
}

func (o *ops) callSupervisor(ctx context.Context, method, path string, body any) (int, []byte, error) {
	base, token, ok := opsSupervisorConn()
	if !ok {
		return 0, nil, errors.New("supervisor not configured")
	}
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := o.hc.Do(req)
	if err != nil {
		return 0, nil, errors.New("the supervisor did not answer")
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, raw, nil
}

// opsSupervisorError is the short "error" text the supervisor (our own service) returned, capped.
func opsSupervisorError(raw []byte, fallback string) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &e) != nil || e.Error == "" {
		return fallback
	}
	if len(e.Error) > 200 {
		e.Error = e.Error[:200] + "…"
	}
	return e.Error
}

// ---- GET /ops/status ----

func (o *ops) handleStatus(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"supervisor": false, "services": []any{}, "restartable": supervisor.Allowed}
	if _, _, ok := opsSupervisorConn(); !ok {
		writeJSON(w, http.StatusOK, out)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	code, raw, err := o.callSupervisor(ctx, http.MethodGet, "/services", nil)
	if err != nil || code != http.StatusOK {
		msg := "the supervisor did not answer"
		if err == nil {
			msg = opsSupervisorError(raw, fmt.Sprintf("the supervisor answered HTTP %d", code))
		}
		out["error"] = msg
		writeJSON(w, http.StatusOK, out)
		return
	}
	var sv struct {
		Services []supervisor.ServiceInfo `json:"services"`
	}
	if json.Unmarshal(raw, &sv) != nil {
		out["error"] = "the supervisor sent an unreadable answer"
		writeJSON(w, http.StatusOK, out)
		return
	}
	out["supervisor"] = true
	out["services"] = sv.Services
	writeJSON(w, http.StatusOK, out)
}

// ---- POST /ops/restart ----

func (o *ops) handleRestart(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Services []string `json:"services"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, opsMaxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	if len(req.Services) == 0 || len(req.Services) > len(supervisor.Allowed) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name between one and four services"})
		return
	}
	for _, n := range req.Services {
		if !opsAllowedService(n) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("%q cannot be restarted (allowed: %s)", n, strings.Join(supervisor.Allowed, ", "))})
			return
		}
	}
	if _, _, ok := opsSupervisorConn(); !ok {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "the supervisor is not set up: start it with the 'supervisor' Compose profile (docs/guides/secrets.md)"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	code, raw, err := o.callSupervisor(ctx, http.MethodPost, "/restart", map[string]any{"services": req.Services})
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "the supervisor is not running or did not answer"})
		return
	}
	switch code {
	case http.StatusAccepted:
		var ok struct {
			Restarting []string `json:"restarting"`
		}
		if json.Unmarshal(raw, &ok) != nil || len(ok.Restarting) == 0 {
			ok.Restarting = req.Services
		}
		o.s.logger.Info("restart requested from the app", "services", ok.Restarting)
		writeJSON(w, http.StatusAccepted, map[string]any{"restarting": ok.Restarting})
	case http.StatusConflict, http.StatusNotFound, http.StatusBadRequest:
		body := map[string]any{"error": opsSupervisorError(raw, "the supervisor refused the request")}
		var extra struct {
			RetryAfter int `json:"retry_after_seconds"`
		}
		if json.Unmarshal(raw, &extra) == nil && extra.RetryAfter > 0 {
			body["retry_after_seconds"] = extra.RetryAfter
		}
		status := code
		if code == http.StatusNotFound || code == http.StatusBadRequest {
			status = http.StatusConflict // the agent's own 404/400 mean something else to the app
		}
		writeJSON(w, status, body)
	default:
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": opsSupervisorError(raw, fmt.Sprintf("the supervisor answered HTTP %d", code))})
	}
}

func opsAllowedService(n string) bool {
	for _, a := range supervisor.Allowed {
		if a == n {
			return true
		}
	}
	return false
}

// ---- GET /ops/secrets ----

type opsSecretStatus struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Present bool   `json:"present"`
}

func (o *ops) handleSecrets(w http.ResponseWriter, r *http.Request) {
	site := opsFirstNonEmpty(os.Getenv("INFISICAL_SITE_URL"), infisical.DefaultSiteURL)
	project, env, clientID := os.Getenv("INFISICAL_PROJECT_ID"), opsFirstNonEmpty(os.Getenv("INFISICAL_ENVIRONMENT"), "prod"), os.Getenv("INFISICAL_CLIENT_ID")
	req, opt := opsStatusList(opsRequiredSecrets, nil), opsStatusList(opsOptionalSecrets, nil)
	out := map[string]any{
		"configured": false, "checked": false,
		"site_url": site, "project_id": project, "environment": env,
		"required": req, "optional": opt,
	}
	secretFile := opsFirstNonEmpty(os.Getenv("BORDO_INFISICAL_SECRET_FILE"), opsDefaultSecretFile)
	raw, ferr := os.ReadFile(secretFile)
	secret := strings.TrimRight(string(raw), "\r\n")

	// The built-in local store is the default for servers made from the app. Use it unless the
	// operator chose Infisical (SECRETS_BACKEND=infisical) or only Infisical is set up.
	infisicalReady := project != "" && clientID != "" && ferr == nil && secret != ""
	if b := os.Getenv("SECRETS_BACKEND"); b == "local" || (b == "" && !infisicalReady) {
		localStore, localKey := opsFirstNonEmpty(os.Getenv("BORDO_LOCAL_VAULT_STORE"), opsLocalStoreFile), opsFirstNonEmpty(os.Getenv("BORDO_LOCAL_VAULT_KEY"), opsLocalKeyFile)
		if have, present, err := opsLocalNames(localStore, localKey); present {
			out["backend"] = "local"
			out["configured"] = true
			if err != nil {
				out["error"] = "The secrets stored on this server cannot be read (wrong key, or the file was changed or damaged)"
				writeJSON(w, http.StatusOK, out)
				return
			}
			out["checked"] = true
			out["required"] = opsStatusList(opsRequiredSecrets, have)
			out["optional"] = opsStatusList(opsOptionalSecrets, have)
			writeJSON(w, http.StatusOK, out)
			return
		}
	}
	out["backend"] = "infisical"
	if project == "" || clientID == "" || ferr != nil || secret == "" {
		out["error"] = "Infisical is not set up on this server (run 'bordo secrets init' once; see docs/guides/secrets.md)"
		writeJSON(w, http.StatusOK, out)
		return
	}
	out["configured"] = true

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	c := infisical.New(site)
	token, err := c.Login(ctx, clientID, secret)
	if err != nil {
		o.s.logger.Warn("ops: infisical login failed", "kind", opsErrKind(err))
		out["error"] = opsShortInfisicalError(ctx, err)
		writeJSON(w, http.StatusOK, out)
		return
	}
	have := map[string]map[string]bool{}
	for _, spec := range append(append([]opsSecretSpec{}, opsRequiredSecrets...), opsOptionalSecrets...) {
		if _, done := have[spec.Path]; done {
			continue
		}
		names, err := c.Names(ctx, token, infisical.Scope{ProjectID: project, Environment: env, Path: spec.Path})
		if err != nil {
			o.s.logger.Warn("ops: infisical list failed", "path", spec.Path, "kind", opsErrKind(err))
			out["error"] = opsShortInfisicalError(ctx, err)
			writeJSON(w, http.StatusOK, out)
			return
		}
		have[spec.Path] = map[string]bool{}
		for _, n := range names {
			have[spec.Path][n] = true
		}
	}
	out["checked"] = true
	out["required"] = opsStatusList(opsRequiredSecrets, have)
	out["optional"] = opsStatusList(opsOptionalSecrets, have)
	writeJSON(w, http.StatusOK, out)
}

func opsStatusList(specs []opsSecretSpec, have map[string]map[string]bool) []opsSecretStatus {
	out := make([]opsSecretStatus, 0, len(specs))
	for _, s := range specs {
		out = append(out, opsSecretStatus{Name: s.Name, Path: s.Path, Present: have[s.Path][s.Name]})
	}
	return out
}

func opsErrKind(err error) string {
	var ae *infisical.APIError
	if errors.As(err, &ae) {
		return fmt.Sprintf("http_%d", ae.Status)
	}
	return "transport"
}

// opsShortInfisicalError says what went wrong without repeating anything the upstream returned.
func opsShortInfisicalError(ctx context.Context, err error) string {
	var ae *infisical.APIError
	switch {
	case errors.As(err, &ae) && (ae.Status == http.StatusUnauthorized || ae.Status == http.StatusForbidden):
		return fmt.Sprintf("Infisical rejected the runtime identity (HTTP %d): check its client secret and that it can read the project", ae.Status)
	case errors.As(err, &ae) && ae.Status == http.StatusNotFound:
		return "Infisical could not find the project or environment: check INFISICAL_PROJECT_ID and INFISICAL_ENVIRONMENT"
	case errors.As(err, &ae):
		return fmt.Sprintf("Infisical answered HTTP %d", ae.Status)
	case ctx.Err() != nil:
		return "Infisical did not answer in time"
	default:
		return "could not reach Infisical"
	}
}

func opsFirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
