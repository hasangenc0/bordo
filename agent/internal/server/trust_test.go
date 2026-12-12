package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/hasangenc0/bordo/agent/internal/harness"
	"strings"

	"github.com/hasangenc0/bordo/agent/internal/tools"
)

func TestUntrustedToolClassification(t *testing.T) {
	for _, n := range []string{"web_search", "http_fetch", "deep_research", "task", "mcp__github__get_issue"} {
		if !untrustedTool(n) {
			t.Errorf("%s should be untrusted", n)
		}
	}
	for _, n := range []string{"read", "bash", "deploy", "code_read_file", "remember"} {
		if untrustedTool(n) {
			t.Errorf("%s should be trusted", n)
		}
	}
}

// fakeCP is a control plane that approves everything and records the approval cards.
func fakeCP(t *testing.T) (*tools.CPClient, *[]string) {
	var mu sync.Mutex
	var targets []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var body map[string]string
			_ = decodeBody(r, &body)
			mu.Lock()
			targets = append(targets, body["target"])
			mu.Unlock()
			w.Write([]byte(`{"id":"a1"}`))
			return
		}
		w.Write([]byte(`{"status":"approved"}`))
	}))
	t.Cleanup(srv.Close)
	return tools.NewCPClient(srv.URL, "t"), &targets
}

func newTrustServer(t *testing.T, ran *[]string) (*Server, *[]string) {
	reg := tools.NewToolRegistry()
	mk := func(name string, auto bool) {
		reg.Register(&tools.Tool{Name: name, AutoApproved: auto, CallFn: func(context.Context, map[string]any) (any, error) {
			*ran = append(*ran, name)
			return "ok", nil
		}})
	}
	mk("web_search", false)
	mk("code_commit_push", false)
	mk("read", false)
	cp, targets := fakeCP(t)
	return &Server{tools: reg, cpClient: cp, logger: newLogger("error")}, targets
}

func TestSensitiveToolsAskOnlyAfterUntrustedContent(t *testing.T) {
	var ran []string
	s, targets := newTrustServer(t, &ran)
	r := &run{}
	exec := s.execTool(r)
	ctx := context.Background()

	// Before anything untrusted was read: runs without a card.
	if _, err := exec(ctx, harness.ToolCall{Name: "code_commit_push"}); err != nil {
		t.Fatal(err)
	}
	if len(*targets) != 0 {
		t.Fatalf("asked before taint: %v", *targets)
	}

	if _, err := exec(ctx, harness.ToolCall{Name: "web_search"}); err != nil {
		t.Fatal(err)
	}
	if !r.tainted.Load() {
		t.Fatal("reading the web did not mark the run")
	}
	if _, err := exec(ctx, harness.ToolCall{Name: "read"}); err != nil || len(*targets) != 0 {
		t.Fatalf("a harmless tool asked: %v %v", err, *targets)
	}
	if _, err := exec(ctx, harness.ToolCall{Name: "code_commit_push"}); err != nil {
		t.Fatal(err)
	}
	if len(*targets) != 1 || !containsAll((*targets)[0], "code_commit_push", "outside") {
		t.Fatalf("expected one approval card naming the tool and the warning, got %v", *targets)
	}
}

func TestAutoApprovedMCPToolAsksAfterTaint(t *testing.T) {
	tool := &tools.Tool{Name: "mcp__x__send", AutoApproved: true}
	if !needsTaintApproval(tool) {
		t.Fatal("an auto-approved MCP tool must ask after untrusted content")
	}
	if needsTaintApproval(&tools.Tool{Name: "mcp__x__list"}) {
		t.Fatal("a read-only MCP tool must not ask")
	}
}

func containsAll(s string, subs ...string) bool {
	for _, x := range subs {
		if !contains(s, x) {
			return false
		}
	}
	return true
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func decodeBody(r *http.Request, v any) error { return json.NewDecoder(r.Body).Decode(v) }

// What a turn read from outside stays in the chat's history, so the next turn is just as exposed.
func TestTaintCarriesToTheNextTurnOfTheSameChat(t *testing.T) {
	rs := newRuns()
	r, _, ok := rs.begin("chat-1")
	if !ok {
		t.Fatal("begin failed")
	}
	if r.tainted.Load() {
		t.Fatal("a fresh chat must start clean")
	}
	r.tainted.Store(true)
	rs.end(r)

	next, _, _ := rs.begin("chat-1")
	if !next.tainted.Load() {
		t.Fatal("the next turn of a tainted chat must start tainted")
	}
	rs.end(next)

	other, _, _ := rs.begin("chat-2")
	if other.tainted.Load() {
		t.Fatal("another chat must not inherit the taint")
	}
	rs.end(other)

	rs.forget("chat-1")
	again, _, _ := rs.begin("chat-1")
	if again.tainted.Load() {
		t.Fatal("a deleted chat's taint must be forgotten")
	}
}

// Deleting a project is permanent: it always needs the user's approval, tainted chat or not.
func TestProjectDeleteAlwaysAsksForApproval(t *testing.T) {
	s := &Server{tools: tools.NewBordoToolRegistry(nil), logger: newLogger("error")}
	tool := s.tools.Get("project_delete")
	if tool == nil {
		t.Skip("project_delete is not registered without a control plane client")
	}
	if tool.ApprovalSummary == nil {
		t.Fatal("project_delete must carry an approval summary")
	}
	if got := tool.ApprovalSummary(map[string]any{"id": "web-landing"}); !strings.Contains(got, "web-landing") {
		t.Fatalf("approval text should name the project, got %q", got)
	}
}
