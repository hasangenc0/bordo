package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/hasangenc0/bordo/agent/internal/tools"
)

// fakeUpdateSupervisor scripts the supervisor's /update/* routes and records what it was sent.
type fakeUpdateSupervisor struct {
	mu     sync.Mutex
	auth   []string
	calls  []string
	status func(w http.ResponseWriter)
	apply  func(w http.ResponseWriter, body string)
	rollbk func(w http.ResponseWriter)
}

func newFakeUpdateSupervisor(t *testing.T) *fakeUpdateSupervisor {
	t.Helper()
	f := &fakeUpdateSupervisor{}
	f.status = func(w http.ResponseWriter) {
		_, _ = io.WriteString(w, `{"update_available":true,"latest_version":"v1.4.0","current_version":"v1.3.0","services":[{"name":"bordod","up_to_date":false}],"update":{"phase":"idle","steps":[]}}`)
	}
	f.apply = func(w http.ResponseWriter, _ string) {
		w.WriteHeader(202)
		_, _ = io.WriteString(w, `{"updating":["bordod","bordo-agent"],"version":"v1.4.0"}`)
	}
	f.rollbk = func(w http.ResponseWriter) {
		w.WriteHeader(202)
		_, _ = io.WriteString(w, `{"rolling_back":["bordod"]}`)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		f.calls = append(f.calls, r.Method+" "+r.URL.Path+" "+string(b))
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && r.URL.Path == "/update/status":
			f.status(w)
		case r.Method == "POST" && r.URL.Path == "/update/apply":
			f.apply(w, string(b))
		case r.Method == "POST" && r.URL.Path == "/update/rollback":
			f.rollbk(w)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BORDO_SUPERVISOR_URL", srv.URL)
	t.Setenv("BORDO_SUPERVISOR_TOKEN", opsSupToken)
	t.Setenv("BORDO_AGENT_TOKEN", "agent-token-0123456789")
	return f
}

func (f *fakeUpdateSupervisor) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.calls...)
}

func TestUpdateStatusIsProxiedWithTheToken(t *testing.T) {
	f := newFakeUpdateSupervisor(t)
	code, out, _ := opsDo(t, "GET", "/ops/update/status", nil)
	if code != 200 || out["supervisor"] != true || out["update_available"] != true || out["latest_version"] != "v1.4.0" {
		t.Fatalf("%d %v", code, out)
	}
	if len(f.auth) != 1 || f.auth[0] != "Bearer "+opsSupToken {
		t.Fatalf("%v", f.auth)
	}
}

func TestUpdateStatusWithoutOrWithBrokenSupervisor(t *testing.T) {
	t.Setenv("BORDO_SUPERVISOR_URL", "")
	t.Setenv("BORDO_SUPERVISOR_TOKEN", "")
	code, out, _ := opsDo(t, "GET", "/ops/update/status", nil)
	if code != 200 || out["supervisor"] != false || out["update_available"] != false || out["error"] == nil {
		t.Fatalf("%d %v", code, out)
	}
	f := newFakeUpdateSupervisor(t)
	f.status = func(w http.ResponseWriter) {
		w.WriteHeader(502)
		_, _ = io.WriteString(w, `{"error":"docker socket: no such file"}`)
	}
	_, out, _ = opsDo(t, "GET", "/ops/update/status", nil)
	if out["supervisor"] != false || !strings.Contains(out["error"].(string), "docker socket") {
		t.Fatalf("%v", out)
	}
	f.status = func(w http.ResponseWriter) { _, _ = io.WriteString(w, `<html>`) }
	_, out, _ = opsDo(t, "GET", "/ops/update/status", nil)
	if out["supervisor"] != false || out["error"] == nil {
		t.Fatalf("%v", out)
	}
}

func TestUpdateApplyIsForwarded(t *testing.T) {
	f := newFakeUpdateSupervisor(t)
	code, out, _ := opsDo(t, "POST", "/ops/update/apply", nil)
	if code != 202 || out["version"] != "v1.4.0" || len(out["updating"].([]any)) != 2 {
		t.Fatalf("%d %v", code, out)
	}
	code, _, _ = opsDo(t, "POST", "/ops/update/apply", map[string]string{"version": "v1.4.0"})
	if code != 202 {
		t.Fatal(code)
	}
	got := f.sent()
	if len(got) != 2 || got[0] != "POST /update/apply " || got[1] != `POST /update/apply {"version":"v1.4.0"}` {
		t.Fatalf("%q", got)
	}
	for _, a := range f.auth {
		if a != "Bearer "+opsSupToken {
			t.Fatalf("%v", f.auth)
		}
	}
}

func TestUpdateApplyValidatesWhatItForwards(t *testing.T) {
	f := newFakeUpdateSupervisor(t)
	for name, body := range map[string]any{
		"image smuggled": `{"image":"docker.io/evil/x"}`,
		"bad version":    map[string]string{"version": "latest"},
		"injection":      map[string]string{"version": "v1.0.0\"},\"x\":{"},
		"not json":       `update now`,
		"huge":           `{"version":"` + strings.Repeat("1", 9000) + `"}`,
	} {
		if code, _, _ := opsDo(t, "POST", "/ops/update/apply", body); code != 400 {
			t.Errorf("%s: %d", name, code)
		}
	}
	if len(f.sent()) != 0 {
		t.Fatalf("a bad request reached the supervisor: %v", f.sent())
	}
}

func TestUpdateActionsNeedAConfiguredAgentToken(t *testing.T) {
	f := newFakeUpdateSupervisor(t)
	t.Setenv("BORDO_AGENT_TOKEN", "")
	for _, p := range []string{"/ops/update/apply", "/ops/update/rollback"} {
		if code, _, _ := opsDo(t, "POST", p, nil); code != 403 {
			t.Errorf("%s: %d", p, code)
		}
	}
	if len(f.sent()) != 0 {
		t.Fatal("reached the supervisor")
	}
}

func TestUpdateActionsWithoutASupervisor(t *testing.T) {
	t.Setenv("BORDO_AGENT_TOKEN", "agent-token-0123456789")
	t.Setenv("BORDO_SUPERVISOR_URL", "")
	t.Setenv("BORDO_SUPERVISOR_TOKEN", "")
	for _, p := range []string{"/ops/update/apply", "/ops/update/rollback"} {
		if code, out, _ := opsDo(t, "POST", p, nil); code != 409 || !strings.Contains(out["error"].(string), "supervisor") {
			t.Errorf("%s: %d %v", p, code, out)
		}
	}
	t.Setenv("BORDO_SUPERVISOR_URL", "http://127.0.0.1:1")
	t.Setenv("BORDO_SUPERVISOR_TOKEN", opsSupToken)
	if code, _, _ := opsDo(t, "POST", "/ops/update/apply", nil); code != 409 {
		t.Errorf("unreachable supervisor: %d", code)
	}
}

func TestUpdateRefusalsAreRelayed(t *testing.T) {
	f := newFakeUpdateSupervisor(t)
	f.apply = func(w http.ResponseWriter, _ string) {
		w.WriteHeader(409)
		_, _ = io.WriteString(w, `{"error":"an update is already running"}`)
	}
	code, out, _ := opsDo(t, "POST", "/ops/update/apply", nil)
	if code != 409 || out["error"] != "an update is already running" {
		t.Fatalf("%d %v", code, out)
	}
	f.apply = func(w http.ResponseWriter, _ string) { w.WriteHeader(404) }
	if code, _, _ := opsDo(t, "POST", "/ops/update/apply", nil); code != 409 {
		t.Fatalf("a supervisor 404 must not look like a missing agent route: %d", code)
	}
	f.apply = func(w http.ResponseWriter, _ string) { w.WriteHeader(401) }
	if code, _, _ := opsDo(t, "POST", "/ops/update/apply", nil); code != 502 {
		t.Fatalf("a rejected token is a gateway problem: %d", code)
	}
}

func TestUpdateRollbackIsForwarded(t *testing.T) {
	f := newFakeUpdateSupervisor(t)
	code, out, _ := opsDo(t, "POST", "/ops/update/rollback", nil)
	if code != 202 || len(out["rolling_back"].([]any)) != 1 {
		t.Fatalf("%d %v", code, out)
	}
	if got := f.sent(); len(got) != 1 || got[0] != "POST /update/rollback " {
		t.Fatalf("%q", got)
	}
}

func TestUpdateIsNotATool(t *testing.T) {
	for _, tl := range tools.NewBordoToolRegistry(nil).List() {
		n := strings.ToLower(tl.Name)
		if strings.Contains(n, "update_stack") || strings.Contains(n, "self_update") || strings.Contains(n, "release") {
			t.Errorf("tool %q looks like the updater", tl.Name)
		}
	}
}
