package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hasangenc0/bordo/agent/internal/chatstore"
	"github.com/hasangenc0/bordo/agent/internal/harness"
	"github.com/hasangenc0/bordo/agent/internal/tools"
)

// swarmLLM is a fake model whose behaviour is chosen by the first word of the task it was given
// ("quick", "slow", "pair", "tool", "boom", "loop", "fail", "echo"), so one server can run a
// parent and its children with different scripts.
type swarmLLM struct {
	mu      sync.Mutex
	bodies  map[string][]string // task -> every request body
	gate    chan struct{}       // closing it lets "slow" tasks answer
	arrived int                 // "pair" tasks that have started
	tool    string              // tool a "tool" task calls
	n       atomic.Int64
}

func reply(text string, in, out int) string {
	b, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": text}, "finish_reason": "stop"}},
		"usage":   map[string]any{"prompt_tokens": in, "completion_tokens": out},
	})
	return string(b)
}

func callReply(name, args string, id int64) string {
	b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
		"message": map[string]any{"role": "assistant", "content": "", "tool_calls": []any{map[string]any{
			"id": fmt.Sprintf("c%d", id), "type": "function", "function": map[string]any{"name": name, "arguments": args}}}},
		"finish_reason": "tool_calls"}},
		"usage": map[string]any{"prompt_tokens": 50, "completion_tokens": 5}})
	return string(b)
}

func (l *swarmLLM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(raw, &req)
	task, afterTool := "", false
	for _, m := range req.Messages {
		if m.Role == "user" && task == "" {
			task, _ = m.Content.(string)
		}
		if m.Role == "tool" {
			afterTool = true
		}
	}
	l.mu.Lock()
	if l.bodies == nil {
		l.bodies = map[string][]string{}
	}
	l.bodies[task] = append(l.bodies[task], string(raw))
	l.mu.Unlock()

	kind, _, _ := strings.Cut(task, " ")
	result := "RESULT(" + task + ")"
	switch kind {
	case "slow":
		select {
		case <-l.gate:
		case <-r.Context().Done():
			return
		}
	case "pair": // answers only once its sibling is running too, which proves they overlap
		l.mu.Lock()
		l.arrived++
		l.mu.Unlock()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			l.mu.Lock()
			n := l.arrived
			l.mu.Unlock()
			if n >= 2 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		l.mu.Lock()
		n := l.arrived
		l.mu.Unlock()
		if n < 2 {
			result = "NOT PARALLEL"
		}
	case "tool", "boom":
		name := l.tool
		if kind == "boom" {
			name = "boom"
		}
		if !afterTool {
			_, _ = w.Write([]byte(callReply(name, "{}", l.n.Add(1))))
			return
		}
		result = "AFTER-TOOL(" + task + ")"
	case "loop":
		id := l.n.Add(1)
		_, _ = w.Write([]byte(callReply("boom", fmt.Sprintf(`{"n":%d}`, id), id)))
		return
	case "fail":
		http.Error(w, `{"error":{"message":"bad request"}}`, http.StatusBadRequest)
		return
	}
	_, _ = w.Write([]byte(reply(result, 100, 20)))
}

func (l *swarmLLM) requests(task string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.bodies[task]...)
}

// swarmServer is a Server with real runs and a real chat store whose model is swarmLLM.
type swarmServer struct {
	*Server
	llm      *swarmLLM
	dangerN  atomic.Int64 // times the approval-gated tool actually ran
	mutateN  atomic.Int64
	cpStatus atomic.Value // "pending" | "approved" | "rejected"
	posts    chan string  // targets of approvals created at the control plane
}

func newSwarmServer(t *testing.T) *swarmServer {
	t.Helper()
	t.Setenv("ANTHROPIC_API_KEY", "")
	ss := &swarmServer{llm: &swarmLLM{gate: make(chan struct{}), tool: "danger"}, posts: make(chan string, 16)}
	ss.cpStatus.Store("approved")
	srv := httptest.NewServer(ss.llm)
	t.Cleanup(srv.Close)

	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/approvals":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			ss.posts <- body["target"]
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"ap-1","status":"pending"}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/approvals/"):
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "ap-1", "status": ss.cpStatus.Load().(string)})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(cp.Close)

	chats, err := chatstore.Open(filepath.Join(t.TempDir(), "chats.db"))
	if err != nil {
		t.Fatal(err)
	}
	reg := tools.NewToolRegistry()
	reg.Register(&tools.Tool{Name: "danger", Description: "needs approval", Schema: map[string]any{"type": "object", "properties": map[string]any{}},
		ApprovalSummary: func(map[string]any) string { return "do the dangerous thing" },
		CallFn:          func(context.Context, map[string]any) (any, error) { ss.dangerN.Add(1); return "danger done", nil }})
	reg.Register(&tools.Tool{Name: "mutate", Description: "changes things", Schema: map[string]any{"type": "object", "properties": map[string]any{}},
		CallFn: func(context.Context, map[string]any) (any, error) { ss.mutateN.Add(1); return "mutated", nil }})
	reg.Register(&tools.Tool{Name: "boom", Description: "always fails", Schema: map[string]any{"type": "object", "properties": map[string]any{}},
		CallFn: func(context.Context, map[string]any) (any, error) { return nil, fmt.Errorf("kaboom") }})

	ss.Server = &Server{
		logger: newLogger("error"), sessions: NewSessionStore(), tools: reg,
		llm:   &LLMClient{Token: "t", Model: "m", APIURL: srv.URL, http: srv.Client()},
		chats: chats, runs: newRuns(), providerFromEnv: true,
		cpClient: tools.NewCPClient(cp.URL, ""),
		upgrader: websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }},
	}
	ss.registerSwarmTools()
	t.Cleanup(func() {
		// Stop every run, then wait for them to finish writing: t.TempDir is removed right after the
		// cleanups, and a child still saving its last message into the chat database would make that
		// removal fail with "directory not empty".
		ss.runs.mu.Lock()
		live := make([]*run, 0, len(ss.runs.m))
		for _, r := range ss.runs.m {
			live = append(live, r)
		}
		ss.runs.mu.Unlock()
		ss.runs.stopAll()
		deadline := time.After(5 * time.Second)
		for _, r := range live {
			select {
			case <-r.done:
			case <-deadline:
				return
			}
		}
		time.Sleep(50 * time.Millisecond) // the settle goroutines record each child's end right after done
	})
	return ss
}

// parentRun starts a run that stands in for the user's chat turn and returns the context its tools
// are called with.
func (ss *swarmServer) parentRun(t *testing.T, key string, depth int) (*run, context.Context) {
	t.Helper()
	if err := ss.chats.CreateSession(context.Background(), key, key); err != nil {
		t.Fatal(err)
	}
	r, ctx, ok := ss.runs.begin(key)
	if !ok {
		t.Fatal("run already exists")
	}
	r.depth = depth
	t.Cleanup(func() { ss.runs.end(r) })
	return r, withRun(ctx, r)
}

func (ss *swarmServer) call(ctx context.Context, name string, in map[string]any) (map[string]any, error) {
	out, err := ss.tools.Get(name).Call(ctx, in)
	if err != nil {
		return nil, err
	}
	b, _ := json.Marshal(out)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m, nil
}

func (ss *swarmServer) spawn(t *testing.T, ctx context.Context, task string, extra ...string) string {
	t.Helper()
	in := map[string]any{"task": task, "name": strings.Fields(task)[len(strings.Fields(task))-1]}
	if len(extra) > 0 {
		in["profile"] = extra[0]
	}
	out, err := ss.call(ctx, "agent_spawn", in)
	if err != nil {
		t.Fatalf("spawn %q: %v", task, err)
	}
	return out["id"].(string)
}

func list(v any) []map[string]any {
	var out []map[string]any
	for _, x := range v.([]any) {
		out = append(out, x.(map[string]any))
	}
	return out
}

func byTask(items []map[string]any) map[string]map[string]any {
	m := map[string]map[string]any{}
	for _, it := range items {
		m[it["name"].(string)] = it
	}
	return m
}

func TestTwoChildrenRunInParallelAndBothAreCollected(t *testing.T) {
	ss := newSwarmServer(t)
	_, ctx := ss.parentRun(t, "parent", 0)

	a := ss.spawn(t, ctx, "pair research A")
	b := ss.spawn(t, ctx, "pair research B")
	out, err := ss.call(ctx, "agent_wait", map[string]any{"ids": []any{a, b}, "timeout_seconds": 10})
	if err != nil {
		t.Fatal(err)
	}
	done := byTask(list(out["finished"]))
	if len(done) != 2 || len(list(out["still_running"])) != 0 {
		t.Fatalf("wait = %v", out)
	}
	for _, task := range []string{"A", "B"} {
		d := done[task]
		if d["state"] != "done" || d["reply"] != "RESULT(pair research "+task+")" {
			t.Errorf("child %s = %v (a reply of NOT PARALLEL means they did not overlap)", task, d)
		}
	}

	// Each child is its own chat under the parent, with the task as its first message.
	kids, err := ss.chats.Children(context.Background(), "parent")
	if err != nil || len(kids) != 2 {
		t.Fatalf("children = %v, %v", kids, err)
	}
	msgs, _ := ss.chats.GetMessages(context.Background(), a)
	if len(msgs) < 2 || msgs[0].Content != "pair research A" || msgs[1].Role != "assistant" {
		t.Fatalf("child chat = %+v", msgs)
	}
	// ... and the chat list says so.
	all, _ := ss.chats.ListSessions(context.Background())
	grouped := 0
	for _, c := range all {
		if c.ParentID == "parent" {
			grouped++
		}
	}
	if grouped != 2 {
		t.Errorf("the chat list shows %d children under the parent, want 2", grouped)
	}
	// A child gets the sub-agent brief; the model is told what to do and what it may not.
	if req := ss.llm.requests("pair research A")[0]; !strings.Contains(req, "You are a sub-agent") {
		t.Error("the child's system prompt lacks the sub-agent brief")
	}
}

func TestSpawnIsRefusedBeyondTheParallelLimit(t *testing.T) {
	t.Setenv("BORDO_MAX_PARALLEL", "2")
	ss := newSwarmServer(t)
	_, ctx := ss.parentRun(t, "parent", 0)

	ss.spawn(t, ctx, "slow one")
	second := ss.spawn(t, ctx, "slow two")
	_, err := ss.call(ctx, "agent_spawn", map[string]any{"task": "slow three"})
	if err == nil || !strings.Contains(err.Error(), "BORDO_MAX_PARALLEL=2") || !strings.Contains(err.Error(), "agent_wait") {
		t.Fatalf("third spawn: %v", err)
	}
	if kids, _ := ss.chats.Children(context.Background(), "parent"); len(kids) != 2 {
		t.Fatalf("a refused spawn left %d chats behind", len(kids))
	}

	// Room again once one ends.
	if _, err := ss.call(ctx, "agent_stop", map[string]any{"id": second}); err != nil {
		t.Fatal(err)
	}
	ss.spawn(t, ctx, "quick three")
	close(ss.llm.gate)
}

func TestDefaultParallelLimitIsFour(t *testing.T) {
	t.Setenv("BORDO_MAX_PARALLEL", "")
	if maxParallel() != 4 {
		t.Fatalf("default = %d", maxParallel())
	}
	t.Setenv("BORDO_MAX_PARALLEL", "nonsense")
	if maxParallel() != 4 {
		t.Fatalf("bad value = %d", maxParallel())
	}
}

func TestDepthIsLimited(t *testing.T) {
	ss := newSwarmServer(t)
	_, ctx := ss.parentRun(t, "chat", 0)

	childID := ss.spawn(t, ctx, "slow child")
	child := ss.swarm.get(childID)
	if child.depth != 1 {
		t.Fatalf("depth = %d", child.depth)
	}
	// The child may start a grandchild...
	grandID := ss.spawn(t, withRun(context.Background(), child.run), "slow grandchild")
	grand := ss.swarm.get(grandID)
	if grand.depth != 2 {
		t.Fatalf("grandchild depth = %d", grand.depth)
	}
	// ... but the grandchild cannot go further, and is not even offered the tool.
	_, err := ss.call(withRun(context.Background(), grand.run), "agent_spawn", map[string]any{"task": "quick deeper"})
	if err == nil || !strings.Contains(err.Error(), "levels deep") {
		t.Fatalf("depth 3 spawn: %v", err)
	}
	defs := ss.withinSwarmLimits(grand.run, []harness.ToolDef{{Name: "agent_spawn"}, {Name: "agent_wait"}})
	if len(defs) != 1 || defs[0].Name != "agent_wait" {
		t.Fatalf("a depth-2 run still sees agent_spawn: %v", defs)
	}
	if defs := ss.withinSwarmLimits(child.run, []harness.ToolDef{{Name: "agent_spawn"}}); len(defs) != 1 {
		t.Fatal("a depth-1 run must keep agent_spawn")
	}
	close(ss.llm.gate)
}

func TestWaitReturnsWhatFinishedAndNamesTheRest(t *testing.T) {
	ss := newSwarmServer(t)
	_, ctx := ss.parentRun(t, "parent", 0)
	fast := ss.spawn(t, ctx, "quick fast")
	slow := ss.spawn(t, ctx, "slow slowpoke")

	start := time.Now()
	out, err := ss.call(ctx, "agent_wait", map[string]any{"ids": []any{fast, slow}, "timeout_seconds": 1})
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Fatalf("wait ignored its timeout: %v", took)
	}
	fin, run := list(out["finished"]), list(out["still_running"])
	if len(fin) != 1 || fin[0]["id"] != fast || fin[0]["reply"] != "RESULT(quick fast)" {
		t.Fatalf("finished = %v", fin)
	}
	if len(run) != 1 || run[0]["id"] != slow || run[0]["state"] != "running" {
		t.Fatalf("still running = %v", run)
	}
	if _, has := run[0]["reply"]; has {
		t.Error("a running child has no reply yet")
	}
	if msg, _ := out["message"].(string); !strings.Contains(msg, "1 still running") {
		t.Errorf("message = %q", msg)
	}

	// Once released, waiting again collects it.
	close(ss.llm.gate)
	out, err = ss.call(ctx, "agent_wait", map[string]any{"ids": []any{slow}, "timeout_seconds": 5})
	if err != nil || len(list(out["finished"])) != 1 {
		t.Fatalf("second wait = %v, %v", out, err)
	}

	// Waiting on something that is not this chat's child is reported, not trusted.
	out, _ = ss.call(ctx, "agent_wait", map[string]any{"ids": []any{fast, "nope"}, "timeout_seconds": 1})
	if u, _ := out["unknown_ids"].([]any); len(u) != 1 || u[0] != "nope" {
		t.Errorf("unknown ids = %v", out["unknown_ids"])
	}
}

func TestStoppingTheParentStopsEveryDescendant(t *testing.T) {
	ss := newSwarmServer(t)
	parent, ctx := ss.parentRun(t, "parent", 0)
	childID := ss.spawn(t, ctx, "slow child")
	sibling := ss.spawn(t, ctx, "slow sibling")
	grandID := ss.spawn(t, withRun(context.Background(), ss.swarm.get(childID).run), "slow grandchild")

	if !ss.runs.stop(parent.key) {
		t.Fatal("stop found no run")
	}
	for _, id := range []string{childID, sibling, grandID} {
		c := ss.swarm.get(id)
		select {
		case <-c.run.done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s still running after the parent was stopped", c.name)
		}
		ss.settleIfEnded(c)
		if v := ss.view(c, 100); v["state"] != "stopped" {
			t.Errorf("%s state = %v", c.name, v["state"])
		}
	}
}

func TestAgentStopStopsOneChildOnly(t *testing.T) {
	ss := newSwarmServer(t)
	_, ctx := ss.parentRun(t, "parent", 0)
	a := ss.spawn(t, ctx, "slow a")
	b := ss.spawn(t, ctx, "slow b")
	out, err := ss.call(ctx, "agent_stop", map[string]any{"id": a})
	if err != nil || out["state"] != "stopped" {
		t.Fatalf("stop = %v, %v", out, err)
	}
	l, _ := ss.call(ctx, "agent_list", nil)
	states := map[string]any{}
	for _, c := range list(l["sub_agents"]) {
		states[c["id"].(string)] = c["state"]
	}
	if states[a] != "stopped" || states[b] != "running" {
		t.Fatalf("states = %v", states)
	}
	// Another chat cannot see or stop this chat's children.
	_, other := ss.parentRun(t, "other", 0)
	if _, err := ss.call(other, "agent_stop", map[string]any{"id": b}); err == nil {
		t.Fatal("a chat stopped a child it does not own")
	}
	close(ss.llm.gate)
}

// A child's approval reaches the user, names the child, and nothing runs until the user says yes.
func TestChildApprovalIsSurfacedAndNeverAutoApproved(t *testing.T) {
	withFastApproval(t)
	ss := newSwarmServer(t)
	ss.cpStatus.Store("pending")
	parent, ctx := ss.parentRun(t, "parent", 0)

	var mu sync.Mutex
	var seen []map[string]any
	parent.attach(&subscriber{send: func(b []byte) error {
		var f map[string]any
		_ = json.Unmarshal(b, &f)
		mu.Lock()
		seen = append(seen, f)
		mu.Unlock()
		return nil
	}})

	id := ss.spawn(t, ctx, "tool review", profileFull)
	var target string
	select {
	case target = <-ss.posts:
	case <-time.After(5 * time.Second):
		t.Fatal("the child never asked for approval")
	}
	if !strings.HasPrefix(target, "[sub-agent review] ") || !strings.Contains(target, "do the dangerous thing") {
		t.Fatalf("approval not attributed to the child: %q", target)
	}
	time.Sleep(100 * time.Millisecond)
	if ss.dangerN.Load() != 0 {
		t.Fatal("the tool ran before anyone approved it")
	}
	if c := ss.swarm.get(id); ss.view(c, 10)["state"] != "running" {
		t.Fatal("the child should be waiting on the user")
	}
	waitFor(t, "pending card in the parent's stream", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, f := range seen {
			if f["type"] == "action" && f["action_status"] == "pending" && strings.Contains(toStr(f["action_target"]), "[sub-agent review]") {
				return true
			}
		}
		return false
	})

	ss.cpStatus.Store("approved")
	out, err := ss.call(ctx, "agent_wait", map[string]any{"ids": []any{id}, "timeout_seconds": 10})
	if err != nil {
		t.Fatal(err)
	}
	if fin := list(out["finished"]); len(fin) != 1 || fin[0]["reply"] != "AFTER-TOOL(tool review)" || ss.dangerN.Load() != 1 {
		t.Fatalf("after approval: %v (ran %d times)", out, ss.dangerN.Load())
	}
}

func TestChildRejectedApprovalDoesNotRunTheTool(t *testing.T) {
	withFastApproval(t)
	ss := newSwarmServer(t)
	ss.cpStatus.Store("rejected")
	_, ctx := ss.parentRun(t, "parent", 0)
	id := ss.spawn(t, ctx, "tool cleanup")
	out, err := ss.call(ctx, "agent_wait", map[string]any{"ids": []any{id}, "timeout_seconds": 10})
	if err != nil || len(list(out["finished"])) != 1 {
		t.Fatalf("wait = %v, %v", out, err)
	}
	if ss.dangerN.Load() != 0 {
		t.Fatal("a rejected action ran")
	}
}

func TestChildToolFailureAndModelFailureDoNotTouchTheParent(t *testing.T) {
	ss := newSwarmServer(t)
	_, ctx := ss.parentRun(t, "parent", 0)
	boom := ss.spawn(t, ctx, "boom bad-tool")
	fail := ss.spawn(t, ctx, "fail bad-model")
	out, err := ss.call(ctx, "agent_wait", map[string]any{"timeout_seconds": 10})
	if err != nil {
		t.Fatalf("the parent's wait failed: %v", err)
	}
	got := map[string]map[string]any{}
	for _, c := range list(out["finished"]) {
		got[c["id"].(string)] = c
	}
	if got[boom]["state"] != "done" || got[boom]["reply"] != "AFTER-TOOL(boom bad-tool)" {
		t.Errorf("a failing tool should be reported to the child's model, which carries on: %v", got[boom])
	}
	if got[fail]["state"] != "failed" {
		t.Errorf("a model error should mark the child failed: %v", got[fail])
	}
	if _, err := ss.call(ctx, "agent_list", nil); err != nil {
		t.Fatal(err)
	}
}

func TestChildStepLimitAndTimeout(t *testing.T) {
	t.Setenv("BORDO_CHILD_MAX_STEPS", "3")
	ss := newSwarmServer(t)
	_, ctx := ss.parentRun(t, "parent", 0)
	id := ss.spawn(t, ctx, "loop forever")
	out, err := ss.call(ctx, "agent_wait", map[string]any{"ids": []any{id}, "timeout_seconds": 10})
	if err != nil {
		t.Fatal(err)
	}
	fin := list(out["finished"])
	if len(fin) != 1 || fin[0]["steps"].(float64) > 3 {
		t.Fatalf("a runaway child was not held to its step limit: %v", out)
	}
	if !strings.Contains(fin[0]["reply"].(string), "limit of 3 steps") {
		t.Errorf("reply = %v", fin[0]["reply"])
	}

	t.Setenv("BORDO_CHILD_TIMEOUT", "150ms")
	slow := ss.spawn(t, ctx, "slow sleepy")
	out, err = ss.call(ctx, "agent_wait", map[string]any{"ids": []any{slow}, "timeout_seconds": 10})
	if err != nil {
		t.Fatal(err)
	}
	if fin := list(out["finished"]); len(fin) != 1 || fin[0]["state"] != "timed_out" {
		t.Fatalf("a child past its wall-clock limit should be timed_out: %v", out)
	}
}

func TestReadOnlyChildCannotChangeAnythingAndItsChildrenInheritThat(t *testing.T) {
	ss := newSwarmServer(t)
	ss.llm.tool = "mutate"
	_, ctx := ss.parentRun(t, "parent", 0)
	id := ss.spawn(t, ctx, "tool inspect", profileReadOnly)
	if _, err := ss.call(ctx, "agent_wait", map[string]any{"ids": []any{id}, "timeout_seconds": 10}); err != nil {
		t.Fatal(err)
	}
	if ss.mutateN.Load() != 0 {
		t.Fatal("a read-only sub-agent changed something")
	}
	if req := ss.llm.requests("tool inspect")[0]; strings.Contains(req, `"mutate"`) {
		t.Error("the read-only sub-agent was even offered the mutating tool")
	}
	c := ss.swarm.get(id)
	grand := ss.swarm.get(ss.spawn(t, withRun(context.Background(), c.run), "quick sub", profileFull))
	if !grand.run.readOnly {
		t.Fatal("a child cannot have more rights than its parent")
	}
	// The full profile is offered it.
	full := ss.spawn(t, ctx, "tool change", profileFull)
	if _, err := ss.call(ctx, "agent_wait", map[string]any{"ids": []any{full}, "timeout_seconds": 10}); err != nil {
		t.Fatal(err)
	}
	if ss.mutateN.Load() != 1 {
		t.Fatalf("the full profile should be able to use its tools, ran %d times", ss.mutateN.Load())
	}
}

func TestTaintFlowsDownToChildrenAndBackUpThroughTheirReplies(t *testing.T) {
	ss := newSwarmServer(t)
	parent, ctx := ss.parentRun(t, "parent", 0)

	// Down: what the parent read from outside also applies to its children.
	parent.tainted.Store(true)
	tainted := ss.swarm.get(ss.spawn(t, ctx, "slow tainted"))
	if !tainted.run.tainted.Load() {
		t.Fatal("a child of a tainted run must start tainted")
	}

	// Up: a child that read outside content taints the run that reads its reply.
	parent2, ctx2 := ss.parentRun(t, "parent2", 0)
	child := ss.swarm.get(ss.spawn(t, ctx2, "slow reader"))
	child.run.tainted.Store(true) // it reads a web page while working
	close(ss.llm.gate)
	if _, err := ss.call(ctx2, "agent_wait", map[string]any{"ids": []any{child.id}, "timeout_seconds": 5}); err != nil {
		t.Fatal(err)
	}
	if !parent2.tainted.Load() {
		t.Fatal("reading a tainted sub-agent's reply must taint the parent")
	}
}

func TestSwarmUsageIsRecordedAndRolledUpUnderTheParent(t *testing.T) {
	ss := newSwarmServer(t)
	_, ctx := ss.parentRun(t, "parent", 0)
	a := ss.spawn(t, ctx, "quick usage-a")
	b := ss.spawn(t, ctx, "quick usage-b")
	out, err := ss.call(ctx, "agent_wait", map[string]any{"ids": []any{a, b}, "timeout_seconds": 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range list(out["finished"]) {
		tok := c["tokens"].(map[string]any)
		if tok["input"].(float64) != 100 || tok["output"].(float64) != 20 || c["steps"].(float64) != 1 {
			t.Errorf("child usage = %v", c)
		}
	}
	total := out["total"].(map[string]any)
	if tk := total["tokens"].(map[string]any); total["sub_agents"].(float64) != 2 || tk["input"].(float64) != 200 || tk["output"].(float64) != 40 {
		t.Fatalf("swarm total = %v", total)
	}

	// Each child's turn was stored with its usage (the Observe totals count it) ...
	for _, id := range []string{a, b} {
		waitFor(t, "child usage stored", func() bool {
			ms, _ := ss.chats.GetMessages(context.Background(), id)
			return len(ms) == 2 && len(ms[1].Usage) > 0
		})
	}
	// ... and the parent's own turn adds to it: the tree total is the whole swarm's cost.
	_ = ss.chats.AppendTurnUsage(context.Background(), "parent", "synthesis", "", `{"input_tokens":300,"output_tokens":60,"model_calls":2}`)
	tree, err := ss.chats.TreeUsage(context.Background(), "parent")
	if err != nil || tree.InputTokens != 500 || tree.OutputTokens != 100 || tree.ModelCalls != 4 {
		t.Fatalf("tree usage = %+v, %v", tree, err)
	}
	_, _, top, err := ss.chats.UsageByDay(context.Background(), 1, 5)
	if err != nil || len(top) != 1 || top[0].ID != "parent" || top[0].InputTokens != 500 {
		t.Fatalf("top chats should show the swarm under its parent: %+v, %v", top, err)
	}
}

func TestSpawnNeedsATaskAndAKnownProfile(t *testing.T) {
	ss := newSwarmServer(t)
	_, ctx := ss.parentRun(t, "parent", 0)
	if _, err := ss.call(ctx, "agent_spawn", map[string]any{"task": "  "}); err == nil {
		t.Error("an empty task was accepted")
	}
	if _, err := ss.call(ctx, "agent_spawn", map[string]any{"task": "quick x", "profile": "root"}); err == nil {
		t.Error("an unknown profile was accepted")
	}
	if _, err := ss.call(context.Background(), "agent_spawn", map[string]any{"task": "quick x"}); err == nil {
		t.Error("spawn worked outside a run")
	}
}
