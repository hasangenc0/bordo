package supervisor

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const testToken = "supervisor-token-0123456789abcdef"

// fakeDocker is the slice of the Docker Engine API the supervisor uses, on a unix socket.
type fakeDocker struct {
	mu         sync.Mutex
	project    string
	containers map[string]map[string]string // service -> {id, state, status, started}
	calls      []string                     // "METHOD path?query" in order
	filters    []string
	hostname   string // answers GET /containers/<hostname>/json with the compose labels
	noLabel    bool
}

func newFakeDocker(t *testing.T, project string, services map[string]string) (*fakeDocker, string) {
	t.Helper()
	f := &fakeDocker{project: project, containers: map[string]map[string]string{}}
	for svc, state := range services {
		f.containers[svc] = map[string]string{"id": "id-" + svc, "state": state, "status": "Up 5 minutes", "started": time.Now().Add(-90 * time.Second).UTC().Format(time.RFC3339Nano)}
	}
	f.hostname, _ = os.Hostname()
	dir, err := os.MkdirTemp("/tmp", "sv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(f.handle)}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return f, sock
}

func (f *fakeDocker) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.RequestURI())
	w.Header().Set("Content-Type", "application/json")
	p := r.URL.Path
	switch {
	case r.Method == "GET" && p == "/containers/json":
		fl := r.URL.Query().Get("filters")
		f.filters = append(f.filters, fl)
		var parsed map[string][]string
		_ = json.Unmarshal([]byte(fl), &parsed)
		var out []map[string]any
		for svc, c := range f.containers {
			want := map[string]bool{"com.docker.compose.project=" + f.project: true, "com.docker.compose.service=" + svc: true}
			ok := len(parsed["label"]) == 2
			for _, l := range parsed["label"] {
				if !want[l] {
					ok = false
				}
			}
			if ok {
				out = append(out, map[string]any{"Id": c["id"], "State": c["state"], "Status": c["status"],
					"Labels": map[string]string{"com.docker.compose.project": f.project, "com.docker.compose.service": svc}})
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	case r.Method == "GET" && p == "/containers/"+f.hostname+"/json":
		labels := map[string]string{"com.docker.compose.project": f.project}
		if f.noLabel {
			labels = map[string]string{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Config": map[string]any{"Labels": labels}})
	case r.Method == "GET" && strings.HasPrefix(p, "/containers/") && strings.HasSuffix(p, "/json"):
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/containers/"), "/json")
		for _, c := range f.containers {
			if c["id"] == id {
				_ = json.NewEncoder(w).Encode(map[string]any{"State": map[string]any{"StartedAt": c["started"]}})
				return
			}
		}
		w.WriteHeader(404)
	case r.Method == "POST" && strings.HasSuffix(p, "/restart"):
		w.WriteHeader(204)
	default:
		w.WriteHeader(404)
	}
}

func (f *fakeDocker) restarts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, "POST ") {
			out = append(out, c)
		}
	}
	return out
}

func newServer(t *testing.T, f *fakeDocker, sock, project string) (*Server, *httptest.Server) {
	t.Helper()
	s, err := New(Config{Token: testToken, SocketPath: sock, Project: project, Cooldown: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return s, ts
}

func do(t *testing.T, ts *httptest.Server, method, path, token string, body any) (int, map[string]any) {
	t.Helper()
	var rd *bytes.Reader
	switch b := body.(type) {
	case nil:
		rd = bytes.NewReader(nil)
	case string:
		rd = bytes.NewReader([]byte(b))
	default:
		raw, _ := json.Marshal(b)
		rd = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, ts.URL+path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestNeedsAToken(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("a supervisor without a token must not start")
	}
	if _, err := New(Config{Token: "short"}); err == nil {
		t.Fatal("a short token must not be accepted")
	}
}

func TestAuthentication(t *testing.T) {
	f, sock := newFakeDocker(t, "bordo", map[string]string{"bordod": "running"})
	_, ts := newServer(t, f, sock, "bordo")
	for _, tok := range []string{"", "wrong-token", testToken[:len(testToken)-1], testToken + "x"} {
		if code, _ := do(t, ts, "GET", "/services", tok, nil); code != 401 {
			t.Errorf("token %q: got %d, want 401", tok, code)
		}
		if code, _ := do(t, ts, "POST", "/restart", tok, map[string]any{"services": []string{"bordod"}}); code != 401 {
			t.Errorf("restart with token %q: got %d, want 401", tok, code)
		}
	}
	if len(f.restarts()) != 0 {
		t.Fatal("an unauthenticated request restarted something")
	}
	if code, _ := do(t, ts, "GET", "/services", testToken, nil); code != 200 {
		t.Errorf("valid token: %d", code)
	}
	if code, _ := do(t, ts, "GET", "/healthz", "", nil); code != 200 {
		t.Errorf("healthz needs no token: %d", code)
	}
}

func TestServicesListedByComposeLabels(t *testing.T) {
	f, sock := newFakeDocker(t, "bordo", map[string]string{"bordod": "running", "bordo-agent": "restarting", "bordo-sandbox": "running"})
	_, ts := newServer(t, f, sock, "bordo")
	code, out := do(t, ts, "GET", "/services", testToken, nil)
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	got := map[string]map[string]any{}
	for _, s := range out["services"].([]any) {
		m := s.(map[string]any)
		got[m["name"].(string)] = m
	}
	if len(got) != 4 {
		t.Fatalf("exactly the four allow-listed services are reported: %v", got)
	}
	if got["bordod"]["state"] != "running" || got["bordod"]["uptime_seconds"].(float64) < 80 {
		t.Errorf("bordod: %v", got["bordod"])
	}
	if got["bordo-agent"]["state"] != "restarting" {
		t.Errorf("agent: %v", got["bordo-agent"])
	}
	if got["cloudflared"]["state"] != "absent" || got["bordo-console"]["state"] != "absent" {
		t.Errorf("services without a container are absent: %v", got)
	}
	if _, ok := got["bordo-sandbox"]; ok {
		t.Error("the sandbox must never be listed")
	}
	for _, fl := range f.filters {
		if !strings.Contains(fl, "com.docker.compose.project=bordo") || !strings.Contains(fl, "com.docker.compose.service=") {
			t.Errorf("filter %s lacks the compose labels", fl)
		}
	}
}

func TestProjectDiscoveredFromOwnLabels(t *testing.T) {
	f, sock := newFakeDocker(t, "myproj", map[string]string{"bordod": "running"})
	_, ts := newServer(t, f, sock, "") // no project configured
	code, out := do(t, ts, "GET", "/services", testToken, nil)
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	if !strings.Contains(strings.Join(f.filters, " "), "com.docker.compose.project=myproj") {
		t.Fatalf("project not taken from own labels: %v", f.filters)
	}
	f.mu.Lock()
	f.noLabel = true
	f.mu.Unlock()
	_, ts2 := newServer(t, f, sock, "")
	if code, _ := do(t, ts2, "GET", "/services", testToken, nil); code != 503 {
		t.Errorf("no project label must be a clear 503, got %d", code)
	}
}

func TestDockerUnavailable(t *testing.T) {
	_, ts := newServer(t, &fakeDocker{}, "/tmp/definitely-not-a-socket.sock", "bordo")
	if code, out := do(t, ts, "GET", "/services", testToken, nil); code != 502 {
		t.Errorf("got %d %v", code, out)
	}
	if code, _ := do(t, ts, "POST", "/restart", testToken, map[string]any{"services": []string{"bordod"}}); code != 502 {
		t.Errorf("restart: %d", code)
	}
}

func TestRestartCallShapeAndOrder(t *testing.T) {
	f, sock := newFakeDocker(t, "bordo", map[string]string{"bordod": "running", "bordo-agent": "running", "bordo-console": "running"})
	s, ts := newServer(t, f, sock, "bordo")
	code, out := do(t, ts, "POST", "/restart", testToken, map[string]any{"services": []string{"bordo-agent", "bordod", "bordod", "bordo-console"}})
	if code != 202 {
		t.Fatalf("%d %v", code, out)
	}
	s.Wait()
	got := f.restarts()
	want := []string{"POST /containers/id-bordod/restart?t=10", "POST /containers/id-bordo-console/restart?t=10", "POST /containers/id-bordo-agent/restart?t=10"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("restarts (duplicates removed, the agent last):\n got %v\nwant %v", got, want)
	}
}

func TestOnlyTheAllowListCanBeRestarted(t *testing.T) {
	f, sock := newFakeDocker(t, "bordo", map[string]string{"bordod": "running", "bordo-sandbox": "running", "bordo-supervisor": "running", "victoriametrics": "running"})
	s, ts := newServer(t, f, sock, "bordo")
	bad := [][]string{{"bordo-sandbox"}, {"bordo-supervisor"}, {"victoriametrics"}, {"bordod", "caddy"}, {""}, {"../bordod"}, {"bordod;id"}, {}, nil, {"a", "b", "c", "d", "e"}}
	for _, svc := range bad {
		code, out := do(t, ts, "POST", "/restart", testToken, map[string]any{"services": svc})
		if code != 400 {
			t.Errorf("%q: got %d %v, want 400", svc, code, out)
		}
	}
	for _, body := range []string{`not json`, `{"services":["bordod"],"extra":1}`, `{"services":"bordod"}`, `{"services":["` + strings.Repeat("x", 8000) + `"]}`} {
		if code, _ := do(t, ts, "POST", "/restart", testToken, body); code != 400 {
			t.Errorf("body %.40q: got %d, want 400", body, code)
		}
	}
	s.Wait()
	if len(f.restarts()) != 0 {
		t.Fatalf("a rejected request restarted %v", f.restarts())
	}
}

func TestUnknownContainerIsNotFoundAndNothingIsRestarted(t *testing.T) {
	f, sock := newFakeDocker(t, "bordo", map[string]string{"bordod": "running"}) // no cloudflared
	s, ts := newServer(t, f, sock, "bordo")
	code, out := do(t, ts, "POST", "/restart", testToken, map[string]any{"services": []string{"bordod", "cloudflared"}})
	if code != 404 || !strings.Contains(out["error"].(string), "cloudflared") {
		t.Fatalf("%d %v", code, out)
	}
	s.Wait()
	if len(f.restarts()) != 0 {
		t.Fatalf("a partly resolvable request must restart nothing, did %v", f.restarts())
	}
}

func TestRateLimitPerServiceAndAllOrNothing(t *testing.T) {
	f, sock := newFakeDocker(t, "bordo", map[string]string{"bordod": "running", "bordo-console": "running"})
	s, ts := newServer(t, f, sock, "bordo")
	clock := time.Now()
	s.now = func() time.Time { return clock }

	if code, _ := do(t, ts, "POST", "/restart", testToken, map[string]any{"services": []string{"bordod"}}); code != 202 {
		t.Fatalf("first restart: %d", code)
	}
	clock = clock.Add(3 * time.Second)
	code, out := do(t, ts, "POST", "/restart", testToken, map[string]any{"services": []string{"bordod"}})
	if code != 409 || out["retry_after_seconds"] == nil {
		t.Fatalf("too soon: %d %v", code, out)
	}
	// One service in cooldown blocks the whole request: the console must not be restarted either.
	if code, _ := do(t, ts, "POST", "/restart", testToken, map[string]any{"services": []string{"bordo-console", "bordod"}}); code != 409 {
		t.Fatalf("mixed request: %d", code)
	}
	s.Wait()
	if got := f.restarts(); len(got) != 1 || !strings.Contains(got[0], "id-bordod") {
		t.Fatalf("only the first restart may have happened: %v", got)
	}
	// A different service is unaffected, and the first becomes available again after the cooldown.
	if code, _ := do(t, ts, "POST", "/restart", testToken, map[string]any{"services": []string{"bordo-console"}}); code != 202 {
		t.Fatalf("other service: %d", code)
	}
	clock = clock.Add(11 * time.Second)
	if code, _ := do(t, ts, "POST", "/restart", testToken, map[string]any{"services": []string{"bordod"}}); code != 202 {
		t.Fatalf("after the cooldown: %d", code)
	}
	s.Wait()
	if n := len(f.restarts()); n != 3 {
		t.Fatalf("want 3 restarts in total, got %d", n)
	}
}

func TestOnlyTheDocumentedDockerCallsAreMade(t *testing.T) {
	f, sock := newFakeDocker(t, "bordo", map[string]string{"bordod": "running", "bordo-agent": "running", "bordo-console": "running", "cloudflared": "running"})
	s, ts := newServer(t, f, sock, "bordo")
	do(t, ts, "GET", "/services", testToken, nil)
	do(t, ts, "POST", "/restart", testToken, map[string]any{"services": []string{"bordod", "bordo-agent"}})
	s.Wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		ok := strings.HasPrefix(c, "GET /containers/json?") ||
			(strings.HasPrefix(c, "GET /containers/id-") && strings.HasSuffix(c, "/json")) ||
			(strings.HasPrefix(c, "POST /containers/id-") && strings.Contains(c, "/restart?t=10"))
		if !ok {
			t.Errorf("unexpected Docker call: %s", c)
		}
		if strings.Contains(c, "/exec") || strings.Contains(c, "/create") || strings.Contains(c, "DELETE") || strings.Contains(c, "/kill") {
			t.Errorf("forbidden Docker operation: %s", c)
		}
	}
}
