package server

import (
	"net/http"
	"os"
	"strings"

	"github.com/hasangenc0/bordo/agent/internal/tools"
)

// The phone app logs in to Cloudflare itself. When this server has no usable Cloudflare token (it was
// made without one, the permission was declined, or the token was revoked) the app mints a narrow one
// and sends it here, so domains and tunnel routes work again without a dashboard step.

type cloudflareTokenRequest struct {
	Token string `json:"token"`
}

// GET /cloudflare/status
func (s *Server) handleCloudflareStatus(w http.ResponseWriter, r *http.Request) {
	src := tools.CloudflareSource()
	writeJSON(w, http.StatusOK, map[string]any{"connected": src != "", "source": src, "hostname": strings.TrimSpace(os.Getenv("BORDO_PUBLIC_HOSTNAME"))})
}

// PUT /cloudflare/token
func (s *Server) handleCloudflareToken(w http.ResponseWriter, r *http.Request) {
	var req cloudflareTokenRequest
	if !decode(w, r, &req) {
		return
	}
	if req.Token == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "token is required"})
		return
	}
	if err := tools.StoreCloudflareToken(r.Context(), req.Token); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.logger.Info("cloudflare token stored from the app")
	writeJSON(w, http.StatusOK, map[string]any{"connected": true, "source": "phone"})
}

// DELETE /cloudflare/token
func (s *Server) handleCloudflareDisconnect(w http.ResponseWriter, r *http.Request) {
	if err := tools.StoreCloudflareToken(r.Context(), ""); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	src := tools.CloudflareSource()
	writeJSON(w, http.StatusOK, map[string]any{"connected": src != "", "source": src})
}
