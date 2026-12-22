package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/hasangenc0/bordo/agent/internal/chatstore"
	"github.com/hasangenc0/bordo/agent/internal/harness"
	"github.com/hasangenc0/bordo/agent/internal/mcpclient"
	"github.com/hasangenc0/bordo/agent/internal/schedule"
	"github.com/hasangenc0/bordo/agent/internal/selfcare"
	"github.com/hasangenc0/bordo/agent/internal/tools"
)

// A name in readOnlyTools that no tool carries would silently grant nothing; a typo that matches a
// different, mutating tool would grant research sub-agents too much. Keep the list honest.
func TestReadOnlyToolNamesExistAndNeverGateAnApproval(t *testing.T) {
	t.Setenv("BORDO_SANDBOX_URL", "http://sandbox.invalid")
	s := &Server{tools: tools.NewBordoToolRegistry(nil), logger: newLogger("error")}
	s.tools.Register(tools.WebSearchTool("", func() string { return "" }))
	s.registerHarnessTools()
	store, err := schedule.Open(filepath.Join(t.TempDir(), "s.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	s.sched = &schedulerState{store: store, running: map[string]bool{}}
	s.registerScheduleTools()
	s.registerSelfcareTools(selfcare.New(selfcare.Config{}))
	for name := range readOnlyTools {
		tool := s.tools.Get(name)
		if tool == nil {
			t.Errorf("readOnlyTools lists %q, which is not registered", name)
			continue
		}
		if tool.ApprovalSummary != nil {
			t.Errorf("%q needs approval, so it cannot be read-only", name)
		}
	}
	for _, mutating := range []string{"code_write_file", "code_edit_file", "code_commit_push", "code_merge_pr", "deploy", "rollback", "project_delete", "region_add", "region_add_machine", "region_remove_machine", "write", "edit", "bash", "remember", "task"} {
		if readOnlyTools[mutating] {
			t.Errorf("%q must not be read-only", mutating)
		}
	}
	for _, gated := range []string{"region_add_machine", "region_remove_machine", "domain_publish"} {
		if tool := s.tools.Get(gated); tool == nil || tool.ApprovalSummary == nil {
			t.Errorf("%q must ask the user to approve", gated)
		}
	}
	for _, want := range []string{"bash", "read", "write", "edit", "glob", "grep", "skill", "todo_write", "remember", "task"} {
		if s.tools.Get(want) == nil {
			t.Errorf("harness tool %q is not registered", want)
		}
	}
}

func TestToolListIsSortedAndDefersManyMCPTools(t *testing.T) {
	reg := tools.NewToolRegistry()
	for _, n := range []string{"zeta", "alpha", "mcp__a__1", "mcp__a__2", "mcp__a__3"} {
		reg.Register(&tools.Tool{Name: n, Description: n})
	}
	s := &Server{tools: reg}
	t.Setenv("BORDO_TOOL_SEARCH_THRESHOLD", "2")
	core, deferred := s.toolDefs()
	if len(core) != 2 || core[0].Name != "alpha" || core[1].Name != "zeta" || len(deferred) != 3 || deferred[0].Name != "mcp__a__1" {
		t.Fatalf("core=%v deferred=%v", core, deferred)
	}
	t.Setenv("BORDO_TOOL_SEARCH_THRESHOLD", "10")
	core, deferred = s.toolDefs()
	if len(core) != 5 || len(deferred) != 0 {
		t.Fatalf("below the threshold nothing is deferred: core=%d deferred=%d", len(core), len(deferred))
	}
}

func TestProviderSelection(t *testing.T) {
	s := &Server{llm: &LLMClient{Token: "ds", Model: "deepseek-chat", APIURL: "http://x"}}
	t.Setenv("ANTHROPIC_API_KEY", "")
	if p, _ := s.newProvider(""); p == nil || !strings.HasPrefix(p.Name(), "openai-compatible") {
		t.Fatalf("%v", p)
	}
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant")
	if p, _ := s.newProvider(""); p == nil || p.Name() != "anthropic:"+harness.DefaultAnthropicModel {
		t.Fatalf("%v", p)
	}
	t.Setenv("BORDO_ANTHROPIC_MODEL", "claude-opus-5-5")
	if p, _ := s.newProvider(""); p.Name() != "anthropic:claude-opus-5-5" {
		t.Fatalf("%v", p.Name())
	}
	if p, _ := s.newProvider("claude-haiku-5-5"); p.Name() != "anthropic:claude-haiku-5-5" {
		t.Fatalf("sub-agent override: %v", p.Name())
	}
	t.Setenv("BORDO_LLM_PROVIDER", "openai")
	if p, _ := s.newProvider(""); !strings.HasPrefix(p.Name(), "openai-compatible") {
		t.Fatalf("explicit openai: %v", p.Name())
	}
	empty := &Server{llm: &LLMClient{}}
	t.Setenv("ANTHROPIC_API_KEY", "")
	if p, why := empty.newProvider(""); p != nil || !strings.Contains(why, "ANTHROPIC_API_KEY") {
		t.Fatalf("no key: %v %q", p, why)
	}
}

// The second message of a chat must see what the tools returned during the first, not only the
// first reply's prose: that is what lets "continue" or "now fix the second one" work.
func TestNextMessageSeesTheToolResultsOfThePreviousTurn(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		n := len(bodies)
		mu.Unlock()
		if n == 1 {
			_, _ = w.Write([]byte(toolReply()))
			return
		}
		_, _ = w.Write([]byte(textReply("fine.", "stop")))
	}))
	defer llm.Close()

	chats, err := chatstore.Open(filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	reg := tools.NewToolRegistry()
	reg.Register(&tools.Tool{Name: "t", Description: "d", CallFn: func(context.Context, map[string]any) (any, error) { return "SECRET-TOOL-OUTPUT-42", nil }})
	s := &Server{
		logger: newLogger("error"), sessions: NewSessionStore(), tools: reg, chats: chats, runs: newRuns(), providerFromEnv: true,
		llm:      &LLMClient{Token: "t", Model: "m", APIURL: llm.URL, http: llm.Client()},
		upgrader: websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }},
	}
	t.Cleanup(s.runs.stopAll)
	srv := httptest.NewServer(http.HandlerFunc(s.handleChat))
	defer srv.Close()
	_ = chats.CreateSession(context.Background(), "c1", "t")
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"?chat_id=c1", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	t.Setenv("ANTHROPIC_API_KEY", "")

	send(t, c, map[string]any{"type": "message", "content": "first"})
	frames(t, c, "done")
	send(t, c, map[string]any{"type": "message", "content": "second"})
	frames(t, c, "done")

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 3 {
		t.Fatalf("model calls: %d", len(bodies))
	}
	last := bodies[2]
	if !strings.Contains(last, "SECRET-TOOL-OUTPUT-42") || !strings.Contains(last, `"tool_call_id":"c1"`) || !strings.Contains(last, "second") {
		t.Fatalf("the second turn lost the first turn's tool exchange:\n%s", last)
	}
	// The stored chat still looks like a chat: the user's two messages and two replies.
	msgs, _ := chats.GetMessages(context.Background(), "c1")
	if len(msgs) != 4 || msgs[1].Role != "assistant" || msgs[3].Content != "fine." {
		t.Fatalf("%+v", msgs)
	}
	turns, _ := chats.GetTurns(context.Background(), "c1")
	var m []harness.Message
	if err := json.Unmarshal([]byte(turns[1].TurnJSON), &m); err != nil || len(m) != 3 {
		t.Fatalf("turn transcript: %v %v", err, turns[1].TurnJSON)
	}
}

func TestMCPEndpointsReportStatus(t *testing.T) {
	s := &Server{tools: tools.NewToolRegistry(), logger: newLogger("error"), home: t.TempDir()}
	w := httptest.NewRecorder()
	s.mcp = newTestMCP(t, s)
	s.handleMCPServers(w, httptest.NewRequest("GET", "/mcp/servers", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"servers"`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func newTestMCP(t *testing.T, s *Server) *mcpclient.Manager {
	t.Helper()
	m := mcpclient.NewManager(s.logger)
	if err := m.LoadFile(filepath.Join(s.home, "mcp.json")); err != nil { // missing file: no servers
		t.Fatal(err)
	}
	return m
}
