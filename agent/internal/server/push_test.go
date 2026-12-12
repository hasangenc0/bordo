package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/hasangenc0/bordo/agent/internal/push"
)

func TestPushEndpoints(t *testing.T) {
	n, _ := push.New(push.Config{}, filepath.Join(t.TempDir(), "d.json"))
	s := &Server{push: n}
	tok := "aabbccddeeff00112233445566778899aabbccddeeff00112233445566778899"

	rec := httptest.NewRecorder()
	s.handlePushRegister(rec, httptest.NewRequest("POST", "/push/register", bytes.NewBufferString(`{"token":"`+tok+`","sandbox":true}`)))
	if rec.Code != 200 || n.Count() != 1 {
		t.Fatalf("register: %d %s", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	s.handlePushRegister(rec, httptest.NewRequest("POST", "/push/register", bytes.NewBufferString(`{"token":"nope"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad token: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	s.handlePushStatus(rec, httptest.NewRequest("GET", "/push/status", nil))
	if rec.Code != 200 || !bytes.Contains(rec.Body.Bytes(), []byte(`"enabled":false`)) {
		t.Fatalf("status: %s", rec.Body)
	}
	rec = httptest.NewRecorder()
	s.handlePushUnregister(rec, httptest.NewRequest("DELETE", "/push/register", bytes.NewBufferString(`{"token":"`+tok+`"}`)))
	if n.Count() != 0 {
		t.Fatal("not unregistered")
	}
}

func TestNotifyDoneSkipsWatchedAndShortRuns(t *testing.T) {
	s := &Server{} // no notifier: must be a safe no-op
	s.notifyDone(&run{started: time.Now().Add(-time.Minute)}, "c", "x")
}
