package server

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/hasangenc0/bordo/agent/internal/push"
	"github.com/hasangenc0/bordo/agent/internal/selfcare"
	"github.com/hasangenc0/bordo/agent/internal/tools"
)

// initSelfcare starts the machine's self-check (disk and memory every 15 minutes, automatic cleanup
// of safe things at 85% disk, one phone notification per problem) and registers system_health and
// system_cleanup. BORDO_SELFCARE=off turns the loop off; the tools stay.
func (s *Server) initSelfcare(ctx context.Context) {
	s.care = selfcare.New(s.selfcareConfig())
	s.registerSelfcareTools(s.care)
	if os.Getenv("BORDO_SELFCARE") == "off" {
		s.logger.Info("self-care checks are off (BORDO_SELFCARE=off)")
		return
	}
	go s.care.Run(ctx)
}

func (s *Server) selfcareConfig() selfcare.Config {
	env := func(k, def string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return def
	}
	home, _ := os.UserHomeDir()
	cfg := selfcare.Config{
		Paths: selfcare.Paths{
			Data:     s.home,
			Sessions: env("BORDO_SESSIONS", "/sessions"),
			// The sandbox's dependency caches live on a volume the agent only sees when it is mounted here.
			Cache:  env("BORDO_SANDBOX_CACHE", "/cache"),
			ChatDB: env("BORDO_CHAT_DB", filepath.Join(home, ".bordo", "agent-chats.db")),
		},
		StatePath: filepath.Join(s.home, "selfcare-state.json"),
		Notify: func(title, body string) {
			s.notify(push.KindFailed, title, body, "")
		},
		Activity: s.selfcareActivity,
	}
	if s.tools != nil && s.tools.Code != nil {
		cfg.Paths.Workspaces = s.tools.Code.Root()
		cfg.LockCheckout = s.tools.Code.LockProject
	}
	if d, err := time.ParseDuration(os.Getenv("BORDO_SELFCARE_INTERVAL")); err == nil && d >= time.Minute {
		cfg.Interval = d
	}
	return cfg
}

// selfcareActivity tells cleanup which chats exist, when each last spoke and which are running.
// A workspace is named after its chat, or for an unsaved chat after its run key.
func (s *Server) selfcareActivity(ctx context.Context) (selfcare.Activity, error) {
	act := selfcare.Activity{Updated: map[string]time.Time{}, Running: map[string]bool{}}
	if s.chats == nil || s.runs == nil {
		return act, errNoActivity
	}
	chats, err := s.chats.ListSessions(ctx)
	if err != nil {
		return act, err
	}
	for _, c := range chats {
		act.Updated[c.ID] = c.UpdatedAt
	}
	s.runs.mu.Lock()
	for key := range s.runs.m {
		act.Running[workspaceID("", key)] = true
	}
	s.runs.mu.Unlock()
	return act, nil
}

var errNoActivity = &activityError{"the chat list is not available"}

type activityError struct{ msg string }

func (e *activityError) Error() string { return e.msg }

func (s *Server) registerSelfcareTools(svc *selfcare.Service) {
	s.tools.Register(tools.SystemHealthTool(svc))
	s.tools.Register(tools.SystemCleanupTool(svc))
}

// handleHealth is GET /ops/health: disk, memory and alerts for the phone. ?consumers=1 also sizes
// the biggest consumers, which reads whole directory trees and so is left to an explicit ask.
func (o *ops) handleHealth(w http.ResponseWriter, r *http.Request) {
	if o.s.care == nil {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	writeJSON(w, http.StatusOK, o.s.care.Health(ctx, r.URL.Query().Get("consumers") == "1"))
}
