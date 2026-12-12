package server

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hasangenc0/bordo/agent/internal/push"
)

// A run shorter than this finishes while the user is most likely still looking at the app.
const notifyAfter = 20 * time.Second

// initPush sets up phone notifications. They need an Apple Developer key (see docs/guides/notifications.md);
// without one the register endpoint still works and the status endpoint says they are off.
func (s *Server) initPush() {
	cfg := push.Config{
		Key:    os.Getenv("BORDO_APNS_KEY"),
		KeyID:  os.Getenv("BORDO_APNS_KEY_ID"),
		TeamID: os.Getenv("BORDO_APNS_TEAM_ID"),
		Topic:  os.Getenv("BORDO_APNS_TOPIC"),
	}
	n, err := push.New(cfg, filepath.Join(s.home, "push-devices.json"))
	if err != nil {
		s.logger.Warn("push notifications disabled", "error", err)
		cfg.Key = ""
		n, _ = push.New(cfg, filepath.Join(s.home, "push-devices.json"))
	}
	s.push = n
}

// notifyDone tells the owner's phone that a long run finished, when nobody is watching it.
func (s *Server) notifyDone(r *run, chatID, reply string) {
	if s.push == nil || !s.push.Enabled() {
		return
	}
	r.mu.Lock()
	skip := r.stopped || r.shutdown || len(r.subs) > 0 || time.Since(r.started) < notifyAfter
	r.mu.Unlock()
	if skip {
		return
	}
	body := strings.Join(strings.Fields(reply), " ")
	if body == "" {
		body = "Your request is done."
	}
	if rs := []rune(body); len(rs) > 140 {
		body = string(rs[:140]) + "…"
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if _, err := s.push.Send(ctx, "Bordo finished", body, chatID); err != nil {
			s.logger.Warn("push notification failed", "error", err)
		}
	}()
}

type pushRegistration struct {
	Token   string `json:"token"`
	Sandbox bool   `json:"sandbox"`
}

func (s *Server) handlePushRegister(w http.ResponseWriter, r *http.Request) {
	if s.push == nil {
		fail(w, http.StatusServiceUnavailable, "notifications are not available")
		return
	}
	var req pushRegistration
	if !decode(w, r, &req) {
		return
	}
	if err := s.push.Register(req.Token, req.Sandbox); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": s.push.Enabled()})
}

func (s *Server) handlePushUnregister(w http.ResponseWriter, r *http.Request) {
	if s.push == nil {
		fail(w, http.StatusServiceUnavailable, "notifications are not available")
		return
	}
	var req pushRegistration
	if !decode(w, r, &req) {
		return
	}
	_ = s.push.Unregister(req.Token)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePushStatus(w http.ResponseWriter, _ *http.Request) {
	if s.push == nil {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "devices": 0})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": s.push.Enabled(), "devices": s.push.Count()})
}
