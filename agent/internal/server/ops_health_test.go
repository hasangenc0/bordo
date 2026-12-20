package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/hasangenc0/bordo/agent/internal/chatstore"
	"github.com/hasangenc0/bordo/agent/internal/selfcare"
)

func healthDo(t *testing.T, s *Server, path string) (int, string) {
	t.Helper()
	r := chi.NewRouter()
	newOps(s).routes(r)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w.Code, w.Body.String()
}

func TestOpsHealthReportsDiskAndNeverServerPaths(t *testing.T) {
	root := t.TempDir()
	s := &Server{logger: newLogger("error")}
	s.care = selfcare.New(selfcare.Config{
		Paths:   selfcare.Paths{Data: root},
		ProcDir: filepath.Join(root, "proc"), CgroupDir: filepath.Join(root, "cg"),
		Statfs: func(string) (uint64, uint64, error) { return 1000, 100, nil },
	})
	code, body := healthDo(t, s, "/ops/health")
	if code != http.StatusOK || !strings.Contains(body, `"used_percent":90`) || !strings.Contains(body, `"level":"critical"`) {
		t.Fatalf("%d %s", code, body)
	}
	if strings.Contains(body, root) || strings.Contains(body, `"consumers"`) {
		t.Fatalf("leaked a path or sized consumers unasked: %s", body)
	}
	if _, body = healthDo(t, s, "/ops/health?consumers=1"); !strings.Contains(body, `"consumers"`) {
		t.Fatalf("consumers=1 ignored: %s", body)
	}
}

func TestOpsHealthWithoutSelfcare(t *testing.T) {
	code, body := healthDo(t, &Server{logger: newLogger("error")}, "/ops/health")
	if code != http.StatusOK || !strings.Contains(body, `"enabled":false`) {
		t.Fatalf("%d %s", code, body)
	}
}

func TestSelfcareActivityMarksRunningChatsAndUnsavedRunKeys(t *testing.T) {
	chats, err := chatstore.Open(filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := chats.CreateSession(context.Background(), "chat-1", "t"); err != nil {
		t.Fatal(err)
	}
	s := &Server{chats: chats, runs: newRuns()}
	if _, _, ok := s.runs.begin("chat-1"); !ok {
		t.Fatal("begin")
	}
	if _, _, ok := s.runs.begin("session:abc"); !ok {
		t.Fatal("begin")
	}
	act, err := s.selfcareActivity(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !act.Running["chat-1"] || !act.Running["session-abc"] || act.Running["other"] {
		t.Fatalf("running = %v", act.Running)
	}
	if act.Updated["chat-1"].IsZero() || time.Since(act.Updated["chat-1"]) > time.Hour {
		t.Fatalf("updated = %v", act.Updated)
	}
	// Without a chat list the activity is an error, which makes cleanup leave chat workspaces alone.
	if _, err := (&Server{}).selfcareActivity(context.Background()); err == nil {
		t.Fatal("no chat list must be an error")
	}
}

func TestSelfcareConfigReadsTheEnvironment(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BORDO_SESSIONS", filepath.Join(home, "s"))
	t.Setenv("BORDO_SANDBOX_CACHE", filepath.Join(home, "c"))
	t.Setenv("BORDO_CHAT_DB", filepath.Join(home, "chats.db"))
	t.Setenv("BORDO_SELFCARE_INTERVAL", "30m")
	s := &Server{home: home, logger: newLogger("error")}
	cfg := s.selfcareConfig()
	if cfg.Paths.Sessions != filepath.Join(home, "s") || cfg.Paths.Cache != filepath.Join(home, "c") || cfg.Interval != 30*time.Minute || cfg.StatePath != filepath.Join(home, "selfcare-state.json") {
		t.Fatalf("%+v", cfg)
	}
	t.Setenv("BORDO_SELFCARE_INTERVAL", "1s") // too tight to be sensible: ignored
	if got := s.selfcareConfig().Interval; got != 0 {
		t.Fatalf("interval = %v", got)
	}
	_ = os.Remove(cfg.StatePath)
}
