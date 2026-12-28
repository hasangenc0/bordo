package server

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/hasangenc0/bordo/agent/internal/pairing"
)

// bootstrapCodeTTL is how long the code a provisioning tool seeded stays valid: someone installs
// the phone app after the server finishes booting, which can be well past ten minutes.
const bootstrapCodeTTL = 24 * time.Hour

// initPairing opens the device store. A failure leaves pairing off (the legacy token still works)
// rather than stopping the agent.
func (s *Server) initPairing() {
	p, err := pairing.New(filepath.Join(s.home, "paired-devices.json"))
	if err != nil {
		s.logger.Error("device pairing disabled", "error", err)
		return
	}
	s.pair = p
	// A server created by 'bordo provision' is handed only the hash of its first pairing code.
	// Only while nothing is paired: the hash stays in the environment, and a restart after the first
	// phone paired must not bring the burned code back.
	if h := os.Getenv("BORDO_PAIR_BOOTSTRAP_HASH"); h != "" && len(p.List()) == 0 {
		if err := p.SeedHash(h, bootstrapCodeTTL); err != nil {
			s.logger.Warn("ignoring BORDO_PAIR_BOOTSTRAP_HASH", "error", err)
		}
	}
}

// pairRoutes registers pairing and device management. /pair/complete is the one unauthenticated
// route (see authMiddleware): the phone has no credential until it succeeds.
func (s *Server) pairRoutes(r chi.Router) {
	r.Post("/pair/start", s.handlePairStart)
	r.Post("/pair/complete", s.handlePairComplete)
	r.Get("/devices", s.handleListDevices)
	r.Delete("/devices/{id}", s.handleRevokeDevice)
}

// authMiddleware admits requests carrying the legacy BORDO_AGENT_TOKEN or the token of a paired
// device. With no legacy token configured the agent is open, as before.
func (s *Server) authMiddleware(agentToken string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if agentToken == "" || r.URL.Path == "/healthz" || r.URL.Path == "/pair/complete" || r.URL.Path == orCallbackPath {
				next.ServeHTTP(w, r)
				return
			}
			// Accept token via Authorization header or ?token= query param
			// (query param lets the browser WebSocket connect without custom headers).
			authz, qtok := r.Header.Get("Authorization"), r.URL.Query().Get("token")
			if tokenOK(authz, qtok, agentToken) || s.deviceTokenOK(authz, qtok) {
				next.ServeHTTP(w, r)
				return
			}
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		})
	}
}

func (s *Server) deviceTokenOK(authz, qtok string) bool {
	if s.pair == nil {
		return false
	}
	tok, ok := strings.CutPrefix(authz, "Bearer ")
	if !ok {
		tok = qtok
	}
	if tok == "" {
		return false
	}
	_, ok = s.pair.Verify(tok)
	return ok
}

func (s *Server) handlePairStart(w http.ResponseWriter, r *http.Request) {
	if s.pair == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "pairing unavailable"})
		return
	}
	code, exp, err := s.pair.Start(0)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create a code"})
		return
	}
	s.logger.Info("pairing code issued", "expires", exp.UTC().Format(time.RFC3339)) // never the code
	writeJSON(w, http.StatusOK, map[string]any{
		"code":       code,
		"expires_at": exp.UTC(),
		"expires_in": int(time.Until(exp).Seconds()),
	})
}

func (s *Server) handlePairComplete(w http.ResponseWriter, r *http.Request) {
	if s.pair == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "pairing unavailable"})
		return
	}
	var req struct {
		Code       string `json:"code"`
		DeviceName string `json:"device_name"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
		return
	}
	ip := clientIP(r)
	dev, tok, err := s.pair.Complete(ip, req.Code, req.DeviceName)
	switch {
	case errors.Is(err, pairing.ErrRateLimited):
		s.logger.Warn("pairing attempt refused: rate limited", "ip", ip)
		w.Header().Set("Retry-After", "60")
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": err.Error()})
	case errors.Is(err, pairing.ErrInvalidCode):
		s.logger.Warn("pairing attempt failed", "ip", ip)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
	case errors.Is(err, pairing.ErrTooMany):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	case err != nil:
		s.logger.Error("pairing failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "pairing failed"})
	default:
		s.logger.Info("device paired", "device_id", dev.ID, "name", dev.Name, "ip", ip)
		// The only time the token leaves the server; it is not stored.
		writeJSON(w, http.StatusOK, map[string]any{"device_id": dev.ID, "name": dev.Name, "token": tok})
	}
}

func (s *Server) handleListDevices(w http.ResponseWriter, r *http.Request) {
	devs := []pairing.Device{}
	if s.pair != nil {
		devs = s.pair.List()
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": devs})
}

func (s *Server) handleRevokeDevice(w http.ResponseWriter, r *http.Request) {
	if s.pair == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "device not found"})
		return
	}
	dev, err := s.pair.Revoke(chi.URLParam(r, "id"))
	if errors.Is(err, pairing.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "device not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not revoke"})
		return
	}
	s.logger.Info("device revoked", "device_id", dev.ID, "name", dev.Name)
	writeJSON(w, http.StatusOK, map[string]string{"status": "revoked"})
}

// clientIP is the caller's address. Behind the Cloudflare tunnel every connection comes from the
// local connector, so Cloudflare's header names the real caller. It can be forged by anyone who
// reaches the port directly; the global limit and the burn-all-codes rule cover that case.
func clientIP(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); v != "" {
		return v
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
