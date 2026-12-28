package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/hasangenc0/bordo/agent/internal/harness"
	"github.com/hasangenc0/bordo/agent/internal/tools"
)

const (
	defaultContextTokens = 150_000
	// defaultToolSearchThreshold is how many MCP tools are loaded up front; above it they are all
	// deferred behind tool search.
	defaultToolSearchThreshold = 20
)

// readOnlyTools cannot change anything outside the sandbox, so research sub-agents may use them
// and they can run alongside other tools. MCP tools count as read-only only when the server marked
// them so and no approval is required (see isReadOnly).
var readOnlyTools = map[string]bool{
	"ping": true, "skill": true, "schedule_list": true, "show_ui": true, "todo_write": true, "deep_research": true, "web_search": true, "http_fetch": true,
	"read": true, "glob": true, "grep": true,
	"template_list": true, "project_list": true, "project_get": true,
	"build_list": true, "build_status": true, "build_logs": true,
	"deploy_list": true, "deploy_status": true, "deploy_group_status": true, "deploy_logs": true, "deploy_wait": true,
	"app_endpoints": true, "app_probe": true, "metrics_query": true, "logs_query": true,
	"region_list": true, "region_health": true, "fleet_overview": true, "autodeploy_status": true,
	"system_health": true, "connections_status": true, "code_read_file": true, "code_list_files": true, "code_search": true, "code_diff": true, "code_pr_status": true,
	// A read-only run may start sub-agents: they inherit its read-only limit (see spawnChild).
	"agent_spawn": true, "agent_wait": true, "agent_status": true, "agent_list": true, "agent_stop": true,
}

func isMCPTool(name string) bool { return strings.HasPrefix(name, "mcp__") }

// bordoHome is where the agent keeps its own files: instructions, skills, MCP config.
func bordoHome() string {
	if h := os.Getenv("BORDO_HOME"); h != "" {
		return h
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".bordo")
}

// newProvider builds the model client. Anthropic is used when ANTHROPIC_API_KEY is set (unless
// BORDO_LLM_PROVIDER=openai); otherwise the OpenAI-compatible endpoint (DeepSeek by default) from
// the environment or 'bordo setup'. model overrides the model for sub-agents.
func (s *Server) newProvider(model string) (harness.Provider, string) {
	if key := os.Getenv("ANTHROPIC_API_KEY"); key != "" && os.Getenv("BORDO_LLM_PROVIDER") != "openai" && !s.orIsActive() {
		m := model
		if m == "" {
			m = os.Getenv("BORDO_ANTHROPIC_MODEL")
		}
		return harness.NewAnthropic(key, m, os.Getenv("BORDO_ANTHROPIC_URL")), ""
	}
	s.provMu.Lock()
	token, m, apiURL, client := s.llm.Token, s.llm.Model, s.llm.APIURL, s.llm.http
	s.provMu.Unlock()
	if token == "" {
		return nil, "(no model provider configured: set ANTHROPIC_API_KEY, or run 'bordo setup' to set the DeepSeek key)"
	}
	if model != "" {
		m = model
	}
	p := harness.NewOpenAI(token, m, apiURL)
	p.Headers = harness.ParseHeaders(os.Getenv("BORDO_LLM_HEADERS"))
	// BORDO_LLM_VISION=1 / 0 overrides the guess made from the model name.
	switch strings.ToLower(strings.TrimSpace(os.Getenv("BORDO_LLM_VISION"))) {
	case "1", "true", "yes":
		v := true
		p.VisionOn = &v
	case "0", "false", "no":
		v := false
		p.VisionOn = &v
	}
	if client != nil {
		p.HTTP = client
	}
	return p, ""
}

// subagentProvider is the model for sub-agents: BORDO_SUBAGENT_MODEL if set (for example a cheaper
// one), otherwise the main model.
func (s *Server) subagentProvider() harness.Provider {
	p, _ := s.newProvider(os.Getenv("BORDO_SUBAGENT_MODEL"))
	// Sub-agents search and read; they can run at lower effort than the main loop.
	if a, ok := p.(*harness.Anthropic); ok {
		if e := os.Getenv("BORDO_SUBAGENT_EFFORT"); e != "" {
			return a.WithEffort(e)
		}
	}
	return p
}

func (s *Server) contextTokens() int {
	if n, err := strconv.Atoi(os.Getenv("BORDO_CONTEXT_TOKENS")); err == nil && n >= 0 {
		return n
	}
	return defaultContextTokens
}

// allTools is every tool the agent can call right now: the built-in registry plus whatever the MCP
// servers currently offer, sorted by name so the tool list is identical from one turn to the next
// (a different order would break the model's prompt cache).
func (s *Server) allTools() []*tools.Tool {
	all := s.tools.List()
	if s.mcp != nil {
		all = append(all, s.mcp.Tools()...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Name < all[j].Name })
	return all
}

func (s *Server) findTool(name string) *tools.Tool {
	if t := s.tools.Get(name); t != nil {
		return t
	}
	if s.mcp != nil && isMCPTool(name) {
		for _, t := range s.mcp.Tools() {
			if t.Name == name {
				return t
			}
		}
	}
	return nil
}

// isReadOnly reports whether a tool can only read. An MCP tool qualifies when its server declared it
// read-only (no approval needed); that is the server's own claim, so research sub-agents get such
// tools but nothing in the approval path depends on it.
func isReadOnly(t *tools.Tool) bool {
	if isMCPTool(t.Name) {
		return t.ApprovalSummary == nil
	}
	return readOnlyTools[t.Name]
}

// toolDefs splits the tools into those sent up front and those the model loads on demand: when many
// MCP tools are connected, all of them wait behind tool search.
func (s *Server) toolDefs() (core, deferred []harness.ToolDef) {
	threshold := defaultToolSearchThreshold
	if n, err := strconv.Atoi(os.Getenv("BORDO_TOOL_SEARCH_THRESHOLD")); err == nil && n >= 0 {
		threshold = n
	}
	all := s.allTools()
	mcpCount := 0
	for _, t := range all {
		if isMCPTool(t.Name) {
			mcpCount++
		}
	}
	for _, t := range all {
		schema := t.Schema
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		d := harness.ToolDef{Name: t.Name, Description: t.Description, Schema: schema}
		if isMCPTool(t.Name) && mcpCount > threshold {
			deferred = append(deferred, d)
		} else {
			core = append(core, d)
		}
	}
	return core, deferred
}

// workspaceID names the directory of this chat's workspace in the sandbox volume.
func workspaceID(chatID, runKey string) string {
	if chatID != "" {
		return chatID
	}
	return strings.NewReplacer(":", "-", "/", "-").Replace(runKey)
}

// registerHarnessTools adds the tools that are not Bordo operations: workspace files and shell,
// skills, todos, memory and sub-agents.
func (s *Server) registerHarnessTools() {
	s.home = bordoHome()
	s.initPush()
	var warn []string
	s.skills, warn = harness.LoadSkills(filepath.Join(s.home, "skills"))
	for _, w := range warn {
		s.logger.Warn("skipped a skill", "reason", w)
	}
	s.memory = harness.NewMemory(s.home)

	work := tools.NewWorkTools(os.Getenv("BORDO_SANDBOX_URL"), "")
	s.work = work
	for _, t := range work.Tools(nil) {
		s.tools.Register(t)
	}
	s.tools.Register(s.skills.Tool())
	s.tools.Register(harness.TodoTool())
	s.tools.Register(s.memory.Tool())
	s.tools.Register(showUITool())

	sub := &harness.SubAgents{
		Provider: s.subagentProvider,
		Defs: func() []harness.ToolDef {
			core, _ := s.toolDefs()
			return core
		},
		Deferred: func() []harness.ToolDef {
			_, d := s.toolDefs()
			return d
		},
		ReadOnly: func(name string) bool {
			t := s.findTool(name)
			return t != nil && isReadOnly(t)
		},
		ContextTokens: s.contextTokens(),
		SaveReport:    work.WriteFile,
		Untrusted:     untrustedTool,
		Archive:       s.archiveToWorkspace,
		CheckURL:      s.checkURL,
	}
	sub.System = func(profile string) string {
		return harness.SystemPrompt(harness.PromptInfo{Now: time.Now(), Profile: profile})
	}
	s.subagents = sub
	s.tools.Register(sub.Tool())
	s.tools.Register(sub.DeepResearchTool())
	s.registerSwarmTools()
}

// systemPrompt renders the prompt for one run.
func (s *Server) systemPrompt() string { return harness.SystemPrompt(s.promptInfo()) }

// promptInfo is what the prompt of one run is built from.
func (s *Server) promptInfo() harness.PromptInfo {
	info := harness.PromptInfo{
		Now:        time.Now(),
		Skills:     s.skills,
		HasSandbox: os.Getenv("BORDO_SANDBOX_URL") != "",
	}
	if s.memory != nil {
		info.Instructions = s.memory.Text()
	}
	if s.subagents != nil {
		info.HasSubAgents = true
	}
	if s.mcp != nil {
		for _, st := range s.mcp.Status() {
			if st.State == "connected" {
				info.MCPServers = append(info.MCPServers, st.Name)
			}
		}
	}
	_, deferred := s.toolDefs()
	for i, d := range deferred {
		if i >= 300 {
			break
		}
		info.DeferredTools = append(info.DeferredTools, d.Name)
	}
	return info
}

// execTool runs one tool call for a run: it asks for approval when the tool needs it, streams the
// result to the client, and records the action.
func (s *Server) execTool(r *run) harness.ExecFunc {
	return func(ctx context.Context, c harness.ToolCall) (any, error) {
		name, input := c.Name, c.Input
		tool := s.findTool(name)
		if tool == nil {
			return nil, fmt.Errorf("unknown tool: %s", name)
		}
		if (r.scheduled != "" || r.noSchedules) && strings.HasPrefix(name, "schedule_") && name != "schedule_list" {
			err := fmt.Errorf("%s is not allowed inside a scheduled task: a task cannot change schedules", name)
			r.emit(WSFrame{Type: "tool_result", ToolName: name, Error: err.Error()})
			return nil, err
		}
		if r.readOnly && !isReadOnly(tool) {
			err := fmt.Errorf("%s is not allowed: this run is read-only", name)
			r.emit(WSFrame{Type: "tool_result", ToolName: name, Error: err.Error()})
			return nil, err
		}
		if msg := hostCommandGuard(name, input); msg != "" {
			r.emit(WSFrame{Type: "tool_result", ToolName: name, Error: msg})
			return nil, errors.New(msg)
		}
		if msg := bulkPushGuard(name, input); msg != "" {
			r.emit(WSFrame{Type: "tool_result", ToolName: name, Error: msg})
			return nil, errors.New(msg)
		}
		tainted := r.tainted.Load()
		approvalText := ""
		switch {
		case tool.ApprovalSummary != nil:
			approvalText = tool.ApprovalSummary(input)
		case tainted && needsTaintApproval(tool):
			approvalText = summarizeCall(name, input)
		}
		gated := approvalText != ""
		if gated {
			if tainted {
				approvalText += "\n⚠ " + taintNote
			}
			approvalText = s.attributeApproval(r, approvalText)
			s.notifyApproval(r, approvalText)
			if aerr := s.requestApproval(ctx, name, actionKindFromTool(name), approvalText, input, func(ev ActionEvent) { s.emitApproval(r, ev) }); aerr != nil {
				r.emit(WSFrame{Type: "tool_result", ToolName: name, Error: aerr.Error()})
				return nil, aerr
			}
		}
		result, err := tool.Call(ctx, input)
		if err == nil && untrustedTool(name) {
			r.tainted.Store(true)
		}
		trf := WSFrame{Type: "tool_result", ToolName: name}
		if err != nil {
			trf.Error = err.Error()
		} else if raw, ok := result.(json.RawMessage); ok {
			var decoded any
			if json.Unmarshal(raw, &decoded) == nil {
				trf.Data = decoded
			} else {
				trf.Data = string(raw)
			}
		} else {
			trf.Data = result
		}
		r.emit(trf)
		if gated {
			return result, err // its approval card already showed the outcome
		}
		r.emit(ActionEvent{
			Type:         "action",
			ActionID:     uuid.New().String(),
			ActionKind:   actionKindFromTool(name),
			ActionTarget: actionTargetFromInput(input),
			ActionStatus: "auto_approved",
			ActionTs:     time.Now().UnixMilli(),
		})
		return result, err
	}
}

// buildAgent assembles the loop for one run.
func (s *Server) buildAgent(r *run, prov harness.Provider, events harness.Events) *harness.Agent {
	core, deferred := s.toolDefs()
	if r.readOnly {
		core, deferred = s.onlyReadOnly(core), s.onlyReadOnly(deferred)
	}
	core = s.withinSwarmLimits(r, core)
	return &harness.Agent{
		Provider: prov,
		System:   s.runPrompt(r),
		Tools:    core,
		Deferred: deferred,
		Exec:     s.execTool(r),
		Sequential: func(name string) bool {
			t := s.findTool(name)
			return t != nil && (name == "show_ui" || t.ApprovalSummary != nil || (r.tainted.Load() && needsTaintApproval(t)))
		},
		Untrusted:     untrustedTool,
		Archive:       s.archiveToWorkspace,
		TokenBudget:   runTokenBudget(),
		Events:        events,
		ContextTokens: s.contextTokens(),
		MaxSteps:      s.stepLimit(r),
	}
}

// onlyReadOnly keeps the tools that cannot change anything.
func (s *Server) onlyReadOnly(defs []harness.ToolDef) []harness.ToolDef {
	var out []harness.ToolDef
	for _, d := range defs {
		if t := s.findTool(d.Name); t != nil && isReadOnly(t) {
			out = append(out, d)
		}
	}
	return out
}

// maxSteps is how many model steps one turn may take before it stops and asks to continue. It is a
// backstop: repeated identical calls, the turn timeout and the token budget end real runaways. A
// long build (dozens of files, tests, a deploy) needs far more than a short chat does, and each
// stop costs the user a manual "continue". BORDO_MAX_STEPS overrides it.
func maxSteps() int {
	if n, err := strconv.Atoi(os.Getenv("BORDO_MAX_STEPS")); err == nil && n > 0 {
		return n
	}
	return 0 // the harness default
}
