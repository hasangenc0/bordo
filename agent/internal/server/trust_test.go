package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/hasangenc0/bordo/agent/internal/harness"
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
