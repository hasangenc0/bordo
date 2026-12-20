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
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/hasangenc0/bordo/agent/internal/release"
)

// /ops/update/* lets the owner's phone see that a new Bordo release exists and move the whole stack
// to it in one tap, with the supervisor doing the work (pull, recreate, health check, automatic
// rollback). Like the rest of /ops these are plain handlers behind the agent token and are not
// tools: nothing a model reads or writes can start an update, so a prompt-injected page cannot
// swap the images the stack runs.

// opsUpdateClient outlasts the shared ops client: the supervisor fetches the release manifest and
// asks Docker about five services before it answers a status request.
var opsUpdateClient = &http.Client{
	Timeout: 30 * time.Second,
	// The supervisor token must never follow a redirect to somewhere else.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (o *ops) updateRoutes(r chi.Router) {
	r.Get("/ops/update/status", o.handleUpdateStatus)
	r.Post("/ops/update/apply", o.handleUpdateApply)
	r.Post("/ops/update/rollback", o.handleUpdateRollback)
}

func (o *ops) callUpdate(ctx context.Context, method, path string, body any) (int, []byte, error) {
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
	resp, err := opsUpdateClient.Do(req)
	if err != nil {
		return 0, nil, errors.New("the supervisor did not answer")
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, raw, nil
}

const opsNoSupervisor = "the supervisor is not set up: start it with the 'supervisor' Compose profile (docs/guides/secrets.md)"

// ---- GET /ops/update/status ----

func (o *ops) handleUpdateStatus(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := opsSupervisorConn(); !ok {
		writeJSON(w, http.StatusOK, map[string]any{"supervisor": false, "update_available": false, "error": opsNoSupervisor})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 28*time.Second)
	defer cancel()
	code, raw, err := o.callUpdate(ctx, http.MethodGet, "/update/status", nil)
	out := map[string]any{"supervisor": false, "update_available": false}
	if err != nil || code != http.StatusOK {
		msg := "the supervisor did not answer"
		if err == nil {
			msg = opsSupervisorError(raw, fmt.Sprintf("the supervisor answered HTTP %d", code))
		}
		out["error"] = msg
		writeJSON(w, http.StatusOK, out)
		return
	}
	if json.Unmarshal(raw, &out) != nil {
		out["error"] = "the supervisor sent an unreadable answer"
		writeJSON(w, http.StatusOK, out)
		return
	}
	out["supervisor"] = true
	writeJSON(w, http.StatusOK, out)
}

// ---- POST /ops/update/apply and /ops/update/rollback ----

func (o *ops) handleUpdateApply(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Version string `json:"version"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, opsMaxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	var body map[string]any
	if req.Version != "" {
		// Only a well-formed version is passed on: the supervisor compares it, never uses it as an image.
		if _, err := release.ParseVersion(req.Version); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "version must look like v1.4.0"})
			return
		}
		body = map[string]any{"version": req.Version}
	}
	o.proxyUpdateAction(w, r, "/update/apply", body, "update")
}

func (o *ops) handleUpdateRollback(w http.ResponseWriter, r *http.Request) {
	o.proxyUpdateAction(w, r, "/update/rollback", nil, "rollback")
}

func (o *ops) proxyUpdateAction(w http.ResponseWriter, r *http.Request, path string, body map[string]any, what string) {
	// With no agent token configured the whole API is open (a local dev setup). Changing the images
	// the stack runs is not something to leave open: it needs a configured token.
	if os.Getenv("BORDO_AGENT_TOKEN") == "" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "updates need BORDO_AGENT_TOKEN to be set"})
		return
	}
	if _, _, ok := opsSupervisorConn(); !ok {
		writeJSON(w, http.StatusConflict, map[string]string{"error": opsNoSupervisor})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 28*time.Second)
	defer cancel()
	var payload any
	if body != nil {
		payload = body
	}
	code, raw, err := o.callUpdate(ctx, http.MethodPost, path, payload)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "the supervisor is not running or did not answer"})
		return
	}
	switch code {
	case http.StatusAccepted:
		var ok map[string]any
		if json.Unmarshal(raw, &ok) != nil {
			ok = map[string]any{}
		}
		o.s.logger.Info(what+" requested from the app", "services", ok["updating"], "version", ok["version"])
		writeJSON(w, http.StatusAccepted, ok)
	case http.StatusConflict, http.StatusNotFound, http.StatusBadRequest:
		// The agent's own 404/400 mean something else to the app.
		writeJSON(w, http.StatusConflict, map[string]any{"error": opsSupervisorError(raw, "the supervisor refused the request")})
	default:
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": opsSupervisorError(raw, fmt.Sprintf("the supervisor answered HTTP %d", code))})
	}
}
