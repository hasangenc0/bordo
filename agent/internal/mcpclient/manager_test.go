package mcpclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hasangenc0/bordo/agent/internal/tools"
)

func fakeStdioCfg(env map[string]string) ServerConfig {
	e := map[string]string{"MCP_FAKE": "1"}
	for k, v := range env {
		e[k] = v
	}
	return ServerConfig{Command: os.Args[0], Env: e}
}

func startMgr(t *testing.T, servers map[string]ServerConfig) *Manager {
	t.Helper()
	m := NewManager(nil)
	m.cfg = Config{Servers: servers}
	m.Start(context.Background())
	t.Cleanup(m.Close)
	return m
}

func findTool(t *testing.T, m *Manager, name string) *tools.Tool {
	t.Helper()
	for _, tl := range m.Tools() {
		if tl.Name == name {
			return tl
		}
	}
	t.Fatalf("tool %s not found; have %d tools", name, len(m.Tools()))
	return nil
}

func call(t *testing.T, m *Manager, name string, args map[string]any) map[string]any {
	t.Helper()
	res, err := findTool(t, m, name).Call(context.Background(), args)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return res.(map[string]any)
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestStdioHandshakeToolsAndNaming(t *testing.T) {
	m := startMgr(t, map[string]ServerConfig{"fake": fakeStdioCfg(nil)})
	st := m.Status()
	if len(st) != 1 || st[0].State != "connected" || st[0].Transport != "stdio" || st[0].Tools != 14 {
		t.Fatalf("status = %+v", st)
	}
	// 14 tools over two pages of the fake server.
	if got := len(m.Tools()); got != 14 {
		t.Fatalf("tools = %d", got)
	}
	echo := findTool(t, m, "mcp__fake__echo")
	if !strings.HasPrefix(echo.Description, "[fake] ") {
		t.Errorf("description = %q", echo.Description)
	}
	if echo.Schema["type"] != "object" || echo.Schema["properties"] == nil {
		t.Errorf("schema = %v", echo.Schema)
	}
	findTool(t, m, "mcp__fake__weird_name_")
	long := ""
	for _, tl := range m.Tools() {
		if strings.HasPrefix(tl.Name, "mcp__fake__aaaa") {
			long = tl.Name
			if tl.Schema["type"] != "object" || tl.Schema["properties"] == nil {
				t.Errorf("nil input schema not normalised: %v", tl.Schema)
			}
		}
	}
	if len(long) != 64 || long != toolName("fake", strings.Repeat("a", 80)) {
		t.Errorf("long name = %q (%d)", long, len(long))
	}
	if toolName("fake", strings.Repeat("a", 80)) == toolName("fake", strings.Repeat("a", 79)+"b") {
		t.Error("truncated names of different tools collide")
	}
}

func TestToolResults(t *testing.T) {
	m := startMgr(t, map[string]ServerConfig{"fake": fakeStdioCfg(nil)})
	if r := call(t, m, "mcp__fake__echo", map[string]any{"text": "hi"}); r["content"] != "hi" || r["is_error"] != false {
		t.Errorf("echo = %v", r)
	}
	if r := call(t, m, "mcp__fake__fail", nil); r["content"] != "boom" || r["is_error"] != true {
		t.Errorf("fail = %v", r)
	}
	img := call(t, m, "mcp__fake__img", nil)["content"].(string)
	if !strings.Contains(img, "[image: image/png") || !strings.Contains(img, "[resource: file:///x") {
		t.Errorf("img = %q", img)
	}
	if r := call(t, m, "mcp__fake__structured", nil); r["content"] != `{"answer":42}` {
		t.Errorf("structured = %v", r)
	}
	big := call(t, m, "mcp__fake__big", nil)["content"].(string)
	if len(big) > maxResultBytes+50 || !strings.HasSuffix(big, "[truncated]") {
		t.Errorf("big len = %d", len(big))
	}
}

func TestApprovalRules(t *testing.T) {
	cfg := fakeStdioCfg(nil)
	auto := fakeStdioCfg(nil)
	auto.AutoApprove = true
	some := fakeStdioCfg(nil)
	some.AutoApproveTools = []string{"write"}
	m := startMgr(t, map[string]ServerConfig{"plain": cfg, "auto": auto, "some": some})

	if findTool(t, m, "mcp__plain__echo").ApprovalSummary != nil {
		t.Error("readOnlyHint tool must not ask")
	}
	w := findTool(t, m, "mcp__plain__write")
	if w.ApprovalSummary == nil {
		t.Fatal("write tool must ask")
	}
	sum := w.ApprovalSummary(map[string]any{"text": strings.Repeat("y", 1000)})
	if !strings.HasPrefix(sum, "plain: write {") || len(sum) > 450 {
		t.Errorf("summary = %q (%d)", sum, len(sum))
	}
	if findTool(t, m, "mcp__auto__write").ApprovalSummary != nil {
		t.Error("autoApprove server must not ask")
	}
	if findTool(t, m, "mcp__some__write").ApprovalSummary != nil || findTool(t, m, "mcp__some__fail").ApprovalSummary == nil {
		t.Error("autoApproveTools must exempt only the listed tool")
	}

	m.RequireApproval = func(server, tool string, ro bool) bool { return server == "auto" && tool == "echo" }
	if findTool(t, m, "mcp__auto__echo").ApprovalSummary == nil || findTool(t, m, "mcp__plain__write").ApprovalSummary != nil {
		t.Error("RequireApproval option must override the default")
	}
}

func TestEnvExpansionAndIsolation(t *testing.T) {
	t.Setenv("MCP_TEST_SECRET", "s3cret")
	t.Setenv("AGENT_PRIVATE_TOKEN", "leak")
	m := startMgr(t, map[string]ServerConfig{"fake": fakeStdioCfg(map[string]string{"SECRET": "pre-${MCP_TEST_SECRET}"})})
	if r := call(t, m, "mcp__fake__env", map[string]any{"name": "SECRET"}); r["content"] != "pre-s3cret" {
		t.Errorf("SECRET = %v", r)
	}
	if r := call(t, m, "mcp__fake__env", map[string]any{"name": "AGENT_PRIVATE_TOKEN"}); r["content"] != "" {
		t.Errorf("the agent's environment leaked into the server: %v", r)
	}
	if got := expandVars("a${NOPE_NOT_SET}b${MCP_TEST_SECRET}"); got != "abs3cret" {
		t.Errorf("expandVars = %q", got)
	}
}

func TestServerRefusesSampling(t *testing.T) {
	m := startMgr(t, map[string]ServerConfig{"fake": fakeStdioCfg(nil)})
	eventually(t, "sampling refusal", func() bool {
		return call(t, m, "mcp__fake__sampling_code", nil)["content"] == "-32601"
	})
}

func TestOneServerFailsOthersWork(t *testing.T) {
	disabled := fakeStdioCfg(nil)
	disabled.Disabled = true
	m := startMgr(t, map[string]ServerConfig{
		"good":    fakeStdioCfg(nil),
		"missing": {Command: "/nonexistent/mcp-server"},
		"badver":  fakeStdioCfg(map[string]string{"MCP_FAKE_VERSION": "1999-01-01"}),
		"off":     disabled,
	})
	states := map[string]ServerStatus{}
	for _, s := range m.Status() {
		states[s.Name] = s
	}
	if states["good"].State != "connected" || states["off"].State != "disabled" {
		t.Errorf("states = %+v", states)
	}
	if states["missing"].State != "failed" || states["missing"].Error == "" {
		t.Errorf("missing = %+v", states["missing"])
	}
	if states["badver"].State != "failed" || !strings.Contains(states["badver"].Error, "unsupported MCP version") {
		t.Errorf("badver = %+v", states["badver"])
	}
	call(t, m, "mcp__good__echo", map[string]any{"text": "x"})
}

func TestListChangedRefresh(t *testing.T) {
	m := startMgr(t, map[string]ServerConfig{"fake": fakeStdioCfg(nil)})
	call(t, m, "mcp__fake__change", nil)
	eventually(t, "refreshed tool list", func() bool {
		for _, tl := range m.Tools() {
			if tl.Name == "mcp__fake__added" {
				return true
			}
		}
		return false
	})
}

func TestTimeoutAndCancel(t *testing.T) {
	m := startMgr(t, map[string]ServerConfig{"fake": fakeStdioCfg(nil)})
	m.CallTimeout = 150 * time.Millisecond
	start := time.Now()
	_, err := findTool(t, m, "mcp__fake__sleep").Call(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "deadline exceeded") || time.Since(start) > 3*time.Second {
		t.Fatalf("err = %v after %s", err, time.Since(start))
	}
	// The caller's own cancellation works too, and the server hears about both.
	m.CallTimeout = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	if _, err := findTool(t, m, "mcp__fake__sleep").Call(ctx, nil); err == nil || !strings.Contains(err.Error(), "canceled") {
		t.Fatalf("err = %v", err)
	}
	eventually(t, "server to receive both cancellations", func() bool {
		return call(t, m, "mcp__fake__cancels", nil)["content"] == "2"
	})
}

func TestStdioCrashRestart(t *testing.T) {
	old := restartBackoff
	restartBackoff = 10 * time.Millisecond
	defer func() { restartBackoff = old }()

	m := startMgr(t, map[string]ServerConfig{"fake": fakeStdioCfg(nil)})
	if _, err := findTool(t, m, "mcp__fake__crash").Call(context.Background(), nil); err == nil {
		t.Fatal("a crash mid-call must fail the call")
	}
	eventually(t, "restart", func() bool {
		s := m.Status()[0]
		return s.State == "connected" && s.Tools == 14
	})
	call(t, m, "mcp__fake__echo", map[string]any{"text": "again"})
}

func TestStdioRestartGivesUp(t *testing.T) {
	old, oldN := restartBackoff, maxRestarts
	restartBackoff, maxRestarts = 5*time.Millisecond, 2
	defer func() { restartBackoff, maxRestarts = old, oldN }()

	dir := t.TempDir()
	flag := filepath.Join(dir, "up")
	sh := ServerConfig{Command: "sh", Args: []string{"-c", "exit 3"}}
	_ = flag
	m := NewManager(nil)
	m.cfg = Config{Servers: map[string]ServerConfig{"dead": sh}}
	m.Start(context.Background())
	defer m.Close()
	if s := m.Status()[0]; s.State != "failed" {
		t.Errorf("state = %+v", s)
	}
}

// httpFake is a fake streamable HTTP MCP server.
type httpFake struct {
	st       *fakeState
	mu       sync.Mutex
	session  string
	sessions int
	expire   bool
	auth     string
	protoHdr string
}

func (f *httpFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		w.WriteHeader(http.StatusOK)
		return
	}
	f.mu.Lock()
	f.auth = r.Header.Get("Authorization")
	if p := r.Header.Get("MCP-Protocol-Version"); p != "" {
		f.protoHdr = p
	}
	var m message
	_ = json.NewDecoder(r.Body).Decode(&m)
	if m.Method != "initialize" && r.Header.Get("Mcp-Session-Id") != f.session {
		f.mu.Unlock()
		http.Error(w, "no such session", http.StatusNotFound)
		return
	}
	if m.Method == "tools/call" && f.expire {
		f.expire = false
		f.session = "" // drop the session
		f.mu.Unlock()
		http.Error(w, "session gone", http.StatusNotFound)
		return
	}
	if m.Method == "initialize" {
		f.sessions++
		f.session = fmt.Sprintf("sess-%d", f.sessions)
		w.Header().Set("Mcp-Session-Id", f.session)
	}
	f.mu.Unlock()
	if len(m.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	res, rerr, _ := fakeCall(f.st, m.Method, m.Params)
	resp := map[string]any{"jsonrpc": "2.0", "id": m.ID}
	if rerr != nil {
		resp["error"] = rerr
	} else {
		resp["result"] = res
	}
	b, _ := json.Marshal(resp)
	if m.Method == "tools/call" && strings.Contains(string(m.Params), `"echo"`) {
		// Answer over SSE, with a notification first.
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\"}\n\n")
		fmt.Fprintf(w, "event: message\ndata: %s\n\n", b)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}

func TestHTTPTransport(t *testing.T) {
	t.Setenv("MCP_TEST_TOKEN", "tok123")
	f := &httpFake{st: &fakeState{}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	m := startMgr(t, map[string]ServerConfig{"web": {
		URL: srv.URL, Trusted: true, Headers: map[string]string{"Authorization": "Bearer ${MCP_TEST_TOKEN}"},
	}})
	st := m.Status()[0]
	if st.State != "connected" || st.Transport != "http" || st.Tools != 14 {
		t.Fatalf("status = %+v (%s)", st, st.Error)
	}
	if f.auth != "Bearer tok123" {
		t.Errorf("auth header = %q", f.auth)
	}
	if r := call(t, m, "mcp__web__echo", map[string]any{"text": "sse"}); r["content"] != "sse" { // SSE reply
		t.Errorf("echo = %v", r)
	}
	if r := call(t, m, "mcp__web__fail", nil); r["is_error"] != true { // JSON reply
		t.Errorf("fail = %v", r)
	}
	if f.protoHdr != protocolVersion {
		t.Errorf("MCP-Protocol-Version = %q", f.protoHdr)
	}

	// The server forgets the session; the client starts a new one and retries.
	f.mu.Lock()
	f.expire = true
	f.mu.Unlock()
	if r := call(t, m, "mcp__web__write", map[string]any{"text": "after"}); r["content"] != "after" {
		t.Errorf("after expiry = %v", r)
	}
	if f.sessions != 2 {
		t.Errorf("sessions = %d", f.sessions)
	}
}

func TestHTTPPrivateAddressBlockedUnlessTrusted(t *testing.T) {
	srv := httptest.NewServer(&httpFake{st: &fakeState{}}) // listens on loopback
	defer srv.Close()
	m := startMgr(t, map[string]ServerConfig{
		"blocked": {URL: srv.URL},
		"allowed": {URL: srv.URL, Trusted: true},
	})
	states := map[string]ServerStatus{}
	for _, s := range m.Status() {
		states[s.Name] = s
	}
	if states["blocked"].State != "failed" || !strings.Contains(states["blocked"].Error, "non-public address") {
		t.Errorf("blocked = %+v", states["blocked"])
	}
	if states["allowed"].State != "connected" {
		t.Errorf("allowed = %+v", states["allowed"])
	}
}

func TestHTTPErrorStatusIsReported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusMethodNotAllowed)
	}))
	defer srv.Close()
	m := startMgr(t, map[string]ServerConfig{"old": {URL: srv.URL, Trusted: true}})
	if s := m.Status()[0]; s.State != "failed" || !strings.Contains(s.Error, "405") {
		t.Errorf("status = %+v", s)
	}
}

func TestBlockedIP(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "10.1.2.3", "192.168.0.1", "172.16.0.1", "169.254.169.254", "100.64.0.1", "::1", "fe80::1", "0.0.0.0"} {
		if !blockedIP(netIP(ip)) {
			t.Errorf("%s must be blocked", ip)
		}
	}
	for _, ip := range []string{"8.8.8.8", "1.1.1.1", "2606:4700::1111"} {
		if blockedIP(netIP(ip)) {
			t.Errorf("%s must be allowed", ip)
		}
	}
}

func TestConfigFile(t *testing.T) {
	m := NewManager(nil)
	if err := m.LoadFile(filepath.Join(t.TempDir(), "missing.json")); err != nil {
		t.Fatalf("a missing file is not an error: %v", err)
	}
	m.Start(context.Background())
	if len(m.Status()) != 0 || len(m.Tools()) != 0 {
		t.Error("no config, no servers")
	}

	dir := t.TempDir()
	write := func(body string) string {
		p := filepath.Join(dir, "mcp.json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for body, want := range map[string]string{
		`{"mcpServers":{"Bad Name":{"command":"x"}}}`:   "must match",
		`{"mcpServers":{"a":{}}}`:                       "command is required",
		`{"mcpServers":{"a":{"type":"http"}}}`:          "url is required",
		`{"mcpServers":{"a":{"type":"sse","url":"x"}}}`: "unsupported type",
		`{not json`: "parsing mcp config",
	} {
		if err := NewManager(nil).LoadFile(write(body)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", body, err, want)
		}
	}

	// Reload picks up changes to the file.
	p := write(`{"mcpServers":{"one":` + mustJSON(t, fakeStdioCfg(nil)) + `}}`)
	if err := m.LoadFile(p); err != nil {
		t.Fatal(err)
	}
	m.Start(context.Background())
	defer m.Close()
	if s := m.Status(); len(s) != 1 || s[0].Name != "one" || s[0].State != "connected" {
		t.Fatalf("status = %+v", s)
	}
	write(`{"mcpServers":{"two":` + mustJSON(t, fakeStdioCfg(nil)) + `}}`)
	m.Reload(context.Background())
	if s := m.Status(); len(s) != 1 || s[0].Name != "two" || s[0].State != "connected" {
		t.Fatalf("after reload status = %+v", s)
	}
	findTool(t, m, "mcp__two__echo")
}

func TestStderrCaptured(t *testing.T) {
	m := startMgr(t, map[string]ServerConfig{"noisy": {
		Command: "sh", Args: []string{"-c", "echo 'oops: bad config' >&2; exit 1"},
	}})
	eventually(t, "stderr in status", func() bool {
		s := m.Status()[0]
		return len(s.Stderr) > 0 && strings.Contains(strings.Join(s.Stderr, "\n"), "oops: bad config")
	})
}

func netIP(s string) net.IP { return net.ParseIP(s) }

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
