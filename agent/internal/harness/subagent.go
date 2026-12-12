package harness

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/hasangenc0/bordo/agent/internal/tools"
)

const (
	maxSubagentSteps  = 40
	maxSubagentOutput = 20 << 10
	// MaxDepth is how many levels of sub-agents may start further sub-agents. One level: a
	// sub-agent works alone.
	MaxDepth = 1
)

// SubAgents runs the task tool: a fresh loop with its own context window and a limited tool set,
// whose final message is all the parent sees. That keeps long searches and file reads out of the
// parent's context and lets independent pieces of work run side by side (several task calls in
// one assistant message execute concurrently).
type SubAgents struct {
	// Provider builds the model client for sub-agents; it may be a cheaper model than the parent's.
	Provider func() Provider
	// Defs are all tools a sub-agent could use; Deferred are those it must load with tool search.
	Defs     func() []ToolDef
	Deferred func() []ToolDef
	// Exec runs a tool, with approvals, exactly as for the parent.
	Exec ExecFunc
	// ReadOnly reports tools that cannot change anything outside the sandbox.
	ReadOnly func(name string) bool
	// System builds a sub-agent's system prompt.
	System func(profile string) string
	// SaveReport stores a finished deep_research report as a file and returns its path; optional.
	SaveReport func(ctx context.Context, name, content string) (string, error)
	// Untrusted and Archive are passed on to every sub-agent loop (see Agent).
	Untrusted func(name string) bool
	Archive   func(ctx context.Context, kind, content string) (string, error)
	// CheckURL reports whether a cited URL still resolves: alive, dead, or unsure (blocked, rate
	// limited). deep_research uses it to drop sources that do not exist. Optional.
	CheckURL func(ctx context.Context, url string) URLState
	// ContextTokens bounds a sub-agent's transcript.
	ContextTokens int
}

// Profiles a task can run as.
const (
	ProfileResearch = "research" // reads and searches; may use bash in the sandbox; changes nothing else
	ProfileGeneral  = "general"  // the parent's tools except task and remember
)

// never offered to a sub-agent whatever the profile.
var subExclude = map[string]bool{"task": true, "deep_research": true, "remember": true, "todo_write": true}

func (s *SubAgents) allowed(profile string) (func(string) bool, error) {
	switch profile {
	case "", ProfileGeneral:
		return func(n string) bool { return !subExclude[n] }, nil
	case ProfileResearch:
		return func(n string) bool {
			if subExclude[n] {
				return false
			}
			return n == "bash" || (s.ReadOnly != nil && s.ReadOnly(n))
		}, nil
	}
	return nil, fmt.Errorf("unknown agent %q (use %q or %q)", profile, ProfileResearch, ProfileGeneral)
}

// Tool is the task tool.
func (s *SubAgents) Tool() *tools.Tool {
	return &tools.Tool{
		Name: "task",
		Description: "Delegate a self-contained piece of work to a sub-agent that has its own context window, and get back only its final report. " +
			"Use it for work that reads a lot (searching the web, exploring a codebase, going through many files or pages) and for independent pieces that can run in parallel: call task several times in ONE message to run them at once. " +
			"The sub-agent knows nothing of this conversation: the prompt must contain everything it needs (goal, paths, URLs, constraints) and say what to report and how long. " +
			"Agents: \"research\" (reads, searches, runs commands in the sandbox, changes nothing else) and \"general\" (all tools except those that talk to the user). It cannot start sub-agents. Do not use it for a step you can do in one or two tool calls.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"description": map[string]any{"type": "string", "description": "Three to six words naming the task"},
				"prompt":      map[string]any{"type": "string", "description": "The complete brief for the sub-agent"},
				"agent":       map[string]any{"type": "string", "enum": []string{ProfileResearch, ProfileGeneral}, "description": "Defaults to general"},
			},
			"required": []string{"description", "prompt"},
		},
		CallFn: s.run,
	}
}

func (s *SubAgents) run(ctx context.Context, p map[string]any) (any, error) {
	prompt, _ := p["prompt"].(string)
	if strings.TrimSpace(prompt) == "" {
		return nil, errors.New("prompt is required")
	}
	if Depth(ctx) >= MaxDepth {
		return nil, errors.New("a sub-agent cannot start another sub-agent")
	}
	profile, _ := p["agent"].(string)
	ok, err := s.allowed(profile)
	if err != nil {
		return nil, err
	}
	var defs, deferred []ToolDef
	for _, d := range s.Defs() {
		if ok(d.Name) {
			defs = append(defs, d)
		}
	}
	if s.Deferred != nil {
		for _, d := range s.Deferred() {
			if ok(d.Name) {
				deferred = append(deferred, d)
			}
		}
	}
	exec := s.Exec
	if exec == nil {
		exec = execFrom(ctx) // the running loop's executor, with its approvals
	}
	if exec == nil {
		return nil, errors.New("sub-agents are not available: no tool executor")
	}
	parent := EventsFrom(ctx)
	desc, _ := p["description"].(string)
	a := &Agent{
		Provider: s.Provider(),
		System:   func() string { return s.System(profile) },
		Tools:    defs,
		Deferred: deferred,
		Exec: func(ctx context.Context, c ToolCall) (any, error) {
			if !ok(c.Name) {
				return nil, fmt.Errorf("tool %q is not available to this sub-agent", c.Name)
			}
			return exec(ctx, c)
		},
		Untrusted:     s.Untrusted,
		Archive:       s.Archive,
		MaxSteps:      maxSubagentSteps,
		ContextTokens: s.ContextTokens,
		Events: Events{ToolCall: func(c ToolCall) {
			if parent.ToolCall != nil {
				c.Name = "↳ " + c.Name
				if desc != "" {
					c.Name += " (" + desc + ")"
				}
				parent.ToolCall(c)
			}
		}},
	}
	added, err := a.Run(withDepth(ctx, Depth(ctx)+1), []Message{{Role: "user", Text: prompt}})
	report := lastAssistantText(added)
	if err != nil {
		if report == "" {
			return nil, fmt.Errorf("sub-agent failed: %w", err)
		}
		report += "\n\n(the sub-agent stopped early: " + err.Error() + ")"
	}
	if strings.TrimSpace(report) == "" {
		report = "(the sub-agent finished without a report)"
	}
	if len(report) > maxSubagentOutput {
		report = report[:maxSubagentOutput] + "\n…(report truncated)"
	}
	return report, nil
}

func lastAssistantText(msgs []Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" && strings.TrimSpace(msgs[i].Text) != "" {
			return msgs[i].Text
		}
	}
	return ""
}

// URLState is the outcome of checking a cited link.
type URLState int

const (
	URLAlive URLState = iota
	URLUnsure
	URLDead
)
