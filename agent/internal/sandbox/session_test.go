package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newSessionServer(t *testing.T) (*Server, string) {
	t.Helper()
	root := t.TempDir()
	s := New(Config{
		WorkspaceRoot: filepath.Join(root, "ws"),
		WorkRoot:      filepath.Join(root, "work"),
		CacheDir:      filepath.Join(root, "cache"),
		SessionRoot:   filepath.Join(root, "sessions"),
	})
	if err := s.Prepare(); err != nil {
		t.Fatal(err)
	}
	return s, filepath.Join(root, "sessions")
}

func TestSessionFilesPersistBetweenCommands(t *testing.T) {
	s, root := newSessionServer(t)
	ctx := context.Background()
	if _, err := s.RunSession(ctx, "chat-1", "echo hi > note.txt && mkdir -p a/b && echo deep > a/b/c.txt", 10*time.Second); err != nil {
		t.Fatal(err)
	}
	res, err := s.RunSession(ctx, "chat-1", "cat note.txt a/b/c.txt; pwd", 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 0 || !strings.Contains(res.Output, "hi") || !strings.Contains(res.Output, "deep") {
		t.Fatalf("result = %+v", res)
	}
	if !strings.Contains(res.Output, filepath.Join(root, "chat-1")) {
		t.Errorf("working directory is not the session directory: %q", res.Output)
	}
	// Another session does not see it.
	res, err = s.RunSession(ctx, "chat-2", "ls | wc -l", 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(res.Output) != "0" {
		t.Errorf("sessions are not isolated: %q", res.Output)
	}
	info, err := os.Stat(filepath.Join(root, "chat-1"))
	if err != nil || info.Mode().Perm() != 0o777 {
		t.Errorf("session directory should be open to the agent's file tools: %v %v", info, err)
	}
}

func TestSessionEnvironmentIsScrubbed(t *testing.T) {
	t.Setenv("BORDO_AGENT_TOKEN", "super-secret")
	t.Setenv("ANTHROPIC_API_KEY", "key")
	s, _ := newSessionServer(t)
	res, err := s.RunSession(context.Background(), "chat-1", "env", 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"super-secret", "ANTHROPIC", "BORDO_"} {
		if strings.Contains(res.Output, leak) {
			t.Errorf("environment leaked %q: %s", leak, res.Output)
		}
	}
}

func TestSessionTimeoutKillsTheCommand(t *testing.T) {
	s, _ := newSessionServer(t)
	start := time.Now()
	res, err := s.RunSession(context.Background(), "chat-1", "sleep 30", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut || time.Since(start) > 10*time.Second {
		t.Fatalf("result = %+v after %s", res, time.Since(start))
	}
}

func TestSessionBackgroundJobsDoNotSurviveTheCall(t *testing.T) {
	s, _ := newSessionServer(t)
	ctx := context.Background()
	if _, err := s.RunSession(ctx, "chat-1", "(sleep 1; echo late > late.txt) & echo started", 10*time.Second); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
	res, err := s.RunSession(ctx, "chat-1", "ls", 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Output, "late.txt") {
		t.Errorf("a background job outlived its command: %q", res.Output)
	}
}

func TestSessionRejectsBadIDs(t *testing.T) {
	s, _ := newSessionServer(t)
	for _, id := range []string{"", "../x", "a/b", ".meta", "-x", strings.Repeat("a", 200)} {
		if _, err := s.RunSession(context.Background(), id, "true", time.Second); err == nil {
			t.Errorf("session %q was accepted", id)
		}
	}
}

func TestSessionsDisabledWithoutRoot(t *testing.T) {
	s, _ := newTestServer(t)
	if _, err := s.RunSession(context.Background(), "chat-1", "true", time.Second); err == nil {
		t.Fatal("sessions must be off when no root is configured")
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/session/exec", strings.NewReader(`{}`)))
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d", rec.Code)
	}
}

func TestSessionHTTPAndDelete(t *testing.T) {
	s, root := newSessionServer(t)
	h := s.Handler()
	post := func(path string, body any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b)))
		return rec
	}
	rec := post("/session/exec", SessionRequest{Session: "chat-1", Command: "echo ok > f && cat f"})
	var res Result
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &res) != nil || strings.TrimSpace(res.Output) != "ok" {
		t.Fatalf("exec: %d %s", rec.Code, rec.Body)
	}
	if rec := post("/session/exec", SessionRequest{Session: "chat-1", Command: "true", Background: true}); rec.Code != 400 {
		t.Errorf("background must be rejected, got %d", rec.Code)
	}
	if rec := post("/session/exec", SessionRequest{Session: "../etc", Command: "true"}); rec.Code != 400 {
		t.Errorf("bad session id must be rejected, got %d", rec.Code)
	}
	if rec := post("/session/exec", SessionRequest{Session: "chat-1"}); rec.Code != 400 {
		t.Errorf("empty command must be rejected, got %d", rec.Code)
	}
	if rec := post("/session/delete", map[string]string{"session": "chat-1"}); rec.Code != 200 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(filepath.Join(root, "chat-1")); !os.IsNotExist(err) {
		t.Errorf("session directory survived delete: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, sessionMetaDir, "chat-1")); !os.IsNotExist(err) {
		t.Errorf("session marker survived delete: %v", err)
	}
}

func TestSweepSessionsRemovesOnlyIdleOnes(t *testing.T) {
	s, root := newSessionServer(t)
	s.cfg.SessionTTL = time.Hour
	ctx := context.Background()
	for _, id := range []string{"old", "fresh"} {
		if _, err := s.RunSession(ctx, id, "echo x > f", 10*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-2 * time.Hour)
	for _, p := range []string{filepath.Join(root, "old"), filepath.Join(root, sessionMetaDir, "old")} {
		if err := os.Chtimes(p, past, past); err != nil {
			t.Fatal(err)
		}
	}
	s.sweepSessions()
	if _, err := os.Stat(filepath.Join(root, "old")); !os.IsNotExist(err) {
		t.Errorf("idle session was kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "fresh", "f")); err != nil {
		t.Errorf("active session was removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, sessionMetaDir)); err != nil {
		t.Errorf("meta directory must never be swept: %v", err)
	}
}

func TestSessionCommandsRunOneAtATime(t *testing.T) {
	s, _ := newSessionServer(t)
	ctx := context.Background()
	done := make(chan string, 2)
	run := func(id, cmd string) {
		res, err := s.RunSession(ctx, id, cmd, 10*time.Second)
		if err != nil {
			done <- "err:" + err.Error()
			return
		}
		done <- strings.TrimSpace(res.Output)
	}
	go run("a", "echo a1; sleep 0.5; echo a2")
	time.Sleep(100 * time.Millisecond)
	go run("b", "echo b")
	first, second := <-done, <-done
	if first != "a1\na2" || second != "b" {
		t.Errorf("commands overlapped or failed: %q then %q", first, second)
	}
}
