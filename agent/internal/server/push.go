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

// watched reports whether a client is attached to the run right now.
func (r *run) watched() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.subs) > 0
}

// notify sends a phone notification in the background. It does nothing when notifications are off.
func (s *Server) notify(kind, title, body, thread string) {
	if s.push == nil || !s.push.Enabled() {
		return
	}
	body = strings.Join(strings.Fields(body), " ")
	if rs := []rune(body); len(rs) > 140 {
		body = string(rs[:140]) + "…"
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if _, err := s.push.Send(ctx, kind, title, body, thread); err != nil {
			s.logger.Warn("push notification failed", "error", err)
		}
	}()
}

// notifyDone tells the owner's phone that a long run finished, when nobody is watching it.
func (s *Server) notifyDone(r *run, chatID, reply string) {
	r.mu.Lock()
	skip := r.stopped || r.shutdown || r.parentKey != "" || (r.scheduled == "" && time.Since(r.started) < notifyAfter) // a sub-agent reports to its parent, not the phone
	r.mu.Unlock()
	if skip || r.watched() {
		return
	}
	if strings.TrimSpace(reply) == "" {
		reply = "Your request is done."
	}
	title := "Bordo finished"
	if r.scheduled != "" {
		title = r.scheduled // a scheduled task reports every time, however short
	}
	s.notify(push.KindFinished, title, reply, chatID)
}

// notifyFailed tells the phone that a long run ended in an error.
func (s *Server) notifyFailed(r *run, chatID string, err error) {
	r.mu.Lock()
	skip := r.stopped || r.shutdown || r.parentKey != "" || (r.scheduled == "" && time.Since(r.started) < notifyAfter) // a sub-agent reports to its parent, not the phone
	r.mu.Unlock()
	if skip || r.watched() {
		return
	}
	title := "Bordo hit a problem"
	if r.scheduled != "" {
		title = r.scheduled + " failed"
	}
	s.notify(push.KindFailed, title, err.Error(), chatID)
}

// notifyApproval tells the phone that the agent is waiting for a decision, when the app is closed.
func (s *Server) notifyApproval(r *run, summary string) {
	if r.watched() {
		return
	}
	s.notify(push.KindApproval, "Bordo needs your approval", summary, r.key)
}

type pushRegistration struct {
	Token   string   `json:"token"`
	Sandbox bool     `json:"sandbox"`
	Mute    []string `json:"mute"`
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
	if err := s.push.Register(req.Token, req.Sandbox, req.Mute); err != nil {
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

// handlePushTest sends a test notification so the owner can tell whether notifications reach the
// phone, and why not when they do not.
func (s *Server) handlePushTest(w http.ResponseWriter, r *http.Request) {
	switch {
	case s.push == nil || !s.push.Enabled():
		writeJSON(w, http.StatusOK, map[string]any{"sent": 0, "problem": "The server has no Apple push key configured (see docs/guides/notifications.md)."})
	case s.push.Count() == 0:
		writeJSON(w, http.StatusOK, map[string]any{"sent": 0, "problem": "No phone is registered. Open the app, allow notifications, and try again."})
	default:
		n, err := s.push.Send(r.Context(), push.KindTest, "Bordo", "Notifications work.", "test")
		out := map[string]any{"sent": n}
		if err != nil {
			out["problem"] = err.Error()
		} else if n == 0 {
			out["problem"] = "Apple accepted no device. Re-open the app to register again."
		}
		writeJSON(w, http.StatusOK, out)
	}
}
