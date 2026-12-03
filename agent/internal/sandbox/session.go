package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Persistent sessions give the agent a real working directory, like a developer's laptop: files
// written by one command (or by the agent's file tools) are there for the next, across calls and
// across restarts. Everything else matches /exec: scrubbed environment, hard timeout, output cap,
// no tokens, and every process the command started is killed when it returns.
//
// All session commands run as ONE reserved uid (UID + MaxParallel, a user no /exec slot uses) and
// one at a time. Teardown works by killing every process of the user, so two sessions sharing a
// uid concurrently would kill each other's commands; one at a time keeps the guarantee. A personal
// agent rarely runs two shell commands at the same instant, and /exec runs stay parallel.

const (
	defaultSessionTTL = 14 * 24 * time.Hour
	sessionMetaDir    = ".meta"
	sessionCacheName  = "session"
)

// SessionRequest is the body of POST /session/exec.
type SessionRequest struct {
	Session        string `json:"session"`
	Command        string `json:"command"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	// Background is reserved. Processes do not outlive a command, so true is rejected rather than
	// silently ignored.
	Background bool `json:"background,omitempty"`
}

func (s *Server) sessionsEnabled() bool { return s.cfg.SessionRoot != "" }

// sessionUID is the reserved user all session commands run as.
func (s *Server) sessionUID() int { return int(s.cfg.UID) + cap(s.slots) }

func (s *Server) sessionTTL() time.Duration {
	if s.cfg.SessionTTL > 0 {
		return s.cfg.SessionTTL
	}
	return defaultSessionTTL
}

func (s *Server) sessionCacheDir() string {
	if s.cfg.CacheDir == "" {
		return ""
	}
	return filepath.Join(s.cfg.CacheDir, sessionCacheName)
}

// lockSession takes the single session slot, or gives up when ctx is done.
func (s *Server) lockSession(ctx context.Context) error {
	select {
	case s.sessionSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) unlockSession() { <-s.sessionSem }

// prepareSessions creates the session root and the reserved user's dependency cache, and removes
// processes a previous instance left behind.
func (s *Server) prepareSessions() error {
	if !s.sessionsEnabled() {
		return nil
	}
	if err := os.MkdirAll(filepath.Join(s.cfg.SessionRoot, sessionMetaDir), 0o755); err != nil {
		return err
	}
	if s.cfg.DropPrivileges {
		// Root has no DAC_OVERRIDE: it must own the root to create directories in it.
		_ = os.Lchown(s.cfg.SessionRoot, 0, 0)
		_ = os.Chmod(s.cfg.SessionRoot, 0o755)
	}
	s.reap(s.sessionUID(), "")
	if dir := s.sessionCacheDir(); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			log.Printf("bordo-sandbox: session dependency cache unavailable: %v", err)
		} else if s.cfg.DropPrivileges {
			if err := chownTreeIfNeeded(dir, s.sessionUID(), int(s.cfg.GID)); err != nil {
				log.Printf("bordo-sandbox: session dependency cache unavailable: %v", err)
			}
		}
	}
	return nil
}

func (s *Server) sessionDir(id string) string { return filepath.Join(s.cfg.SessionRoot, id) }

func (s *Server) touchSession(id string) {
	meta := filepath.Join(s.cfg.SessionRoot, sessionMetaDir, id)
	now := time.Now()
	if err := os.Chtimes(meta, now, now); err != nil {
		if f, err := os.OpenFile(meta, os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			f.Close()
		}
	}
}

// RunSession runs command in the persistent directory of session, creating it on first use.
// Whatever the command started is killed before RunSession returns; its files stay.
func (s *Server) RunSession(ctx context.Context, session, command string, timeout time.Duration) (*Result, error) {
	if !s.sessionsEnabled() {
		return nil, errors.New("sessions are not enabled on this sandbox")
	}
	if !projectRe.MatchString(session) {
		return nil, errors.New("invalid session")
	}
	if err := s.lockSession(ctx); err != nil {
		return nil, err
	}
	defer s.unlockSession()

	uid := s.sessionUID()
	dir := s.sessionDir(session)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return nil, err
	}
	// MkdirAll applies the umask; the agent's file tools write into the same directory as another
	// user, so the directory must be open to both.
	_ = os.Chmod(dir, 0o777)
	if s.cfg.DropPrivileges {
		if err := chownTreeIfNeeded(dir, uid, int(s.cfg.GID)); err != nil {
			return nil, fmt.Errorf("preparing session directory: %w", err)
		}
	}
	s.touchSession(session)

	cache := s.sessionCacheDir()
	if cache == "" {
		cache = filepath.Join(dir, ".cache")
	} else if st, err := os.Stat(cache); err != nil || !st.IsDir() {
		cache = filepath.Join(dir, ".cache")
	}
	// A previous call's leftovers are gone (reaped on return), but a crash could skip that.
	s.reap(uid, "")
	defer s.reap(uid, "")
	return s.execute(ctx, dir, cache, uid, command, timeout)
}

// DeleteSession removes a session's directory.
func (s *Server) DeleteSession(ctx context.Context, session string) error {
	if !s.sessionsEnabled() {
		return errors.New("sessions are not enabled on this sandbox")
	}
	if !projectRe.MatchString(session) {
		return errors.New("invalid session")
	}
	if err := s.lockSession(ctx); err != nil {
		return err
	}
	defer s.unlockSession()
	return s.removeSession(session)
}

func (s *Server) removeSession(session string) error {
	dir := s.sessionDir(session)
	err := s.removeTree(dir, s.sessionUID())
	_ = os.Remove(filepath.Join(s.cfg.SessionRoot, sessionMetaDir, session))
	return err
}

// sweepSessions deletes sessions idle longer than the TTL. Idle means neither the last command nor
// the directory itself changed.
func (s *Server) sweepSessions() {
	if !s.sessionsEnabled() {
		return
	}
	entries, err := os.ReadDir(s.cfg.SessionRoot)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-s.sessionTTL())
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || !projectRe.MatchString(name) {
			continue
		}
		last := time.Time{}
		if info, err := e.Info(); err == nil {
			last = info.ModTime()
		}
		if info, err := os.Stat(filepath.Join(s.cfg.SessionRoot, sessionMetaDir, name)); err == nil && info.ModTime().After(last) {
			last = info.ModTime()
		}
		if !last.Before(cutoff) {
			continue
		}
		// Take the slot without waiting: a busy sandbox sweeps next time.
		select {
		case s.sessionSem <- struct{}{}:
		default:
			return
		}
		if err := s.removeSession(name); err != nil {
			log.Printf("bordo-sandbox: removing idle session %s: %v", name, err)
		} else {
			log.Printf("bordo-sandbox: removed session %s idle since %s", name, last.Format(time.RFC3339))
		}
		<-s.sessionSem
	}
}

func (s *Server) handleSessionExec(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !s.sessionsEnabled() {
		writeErr(w, http.StatusNotFound, "sessions are not enabled on this sandbox")
		return
	}
	var req SessionRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if !projectRe.MatchString(req.Session) {
		writeErr(w, http.StatusBadRequest, "invalid session")
		return
	}
	if strings.TrimSpace(req.Command) == "" {
		writeErr(w, http.StatusBadRequest, "command is required")
		return
	}
	if req.Background {
		writeErr(w, http.StatusBadRequest, "background processes are not supported: everything a command started is stopped when it returns")
		return
	}
	timeout := defaultTimeout
	if req.TimeoutSeconds > 0 {
		timeout = time.Duration(req.TimeoutSeconds) * time.Second
	}
	if timeout > maxTimeout {
		timeout = maxTimeout
	}
	res, err := s.RunSession(r.Context(), req.Session, req.Command, timeout)
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

func (s *Server) handleSessionDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Session string `json:"session"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := s.DeleteSession(r.Context(), req.Session); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"deleted":true}`)
}
