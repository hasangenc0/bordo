package server

import (
	"context"
	"fmt"
	"strings"

	"github.com/hasangenc0/bordo/agent/internal/harness"
)

// ContextReport is how the model's context window is used, in estimated tokens. The parts are what
// every request carries (prompt, instructions, skills, tools) plus the conversation itself.
type ContextReport struct {
	Window       int `json:"window"`
	SystemPrompt int `json:"system_prompt"`
	Instructions int `json:"instructions"`
	Skills       int `json:"skills"`
	Tools        int `json:"tools"`
	Messages     int `json:"messages"`
	// Deferred is the size of the tools that wait behind tool search. They are not in the window
	// until the model loads them, so they are not part of Used.
	Deferred    int `json:"deferred_tools"`
	Used        int `json:"used"`
	Free        int `json:"free"`
	AutoCompact int `json:"auto_compact_at"` // history size that triggers auto compaction; 0 is off
}

// contextReport measures the window for a chat whose model transcript is history.
func (s *Server) contextReport(history []harness.Message) ContextReport {
	info := s.promptInfo()
	core, deferred := s.toolDefs()

	full := harness.SystemPrompt(info)
	noSkills := info
	noSkills.Skills = nil
	noSkills.Instructions = ""
	base := harness.SystemPrompt(noSkills)
	noInstr := info
	noInstr.Instructions = ""
	withSkills := harness.SystemPrompt(noInstr)

	rep := ContextReport{
		Window:       s.contextTokens(),
		SystemPrompt: harness.EstimatePrompt(base, nil),
		Skills:       harness.EstimatePrompt(withSkills, nil) - harness.EstimatePrompt(base, nil),
		Tools:        harness.EstimatePrompt("", core),
		Deferred:     harness.EstimatePrompt("", deferred),
		Messages:     harness.EstimateTokens(history),
		AutoCompact:  autoCompactTokens(),
	}
	rep.Instructions = harness.EstimatePrompt(full, nil) - harness.EstimatePrompt(withSkills, nil)
	if rep.Skills < 0 {
		rep.Skills = 0
	}
	if rep.Instructions < 0 {
		rep.Instructions = 0
	}
	rep.Used = rep.SystemPrompt + rep.Instructions + rep.Skills + rep.Tools + rep.Messages
	if rep.Free = rep.Window - rep.Used; rep.Free < 0 {
		rep.Free = 0
	}
	return rep
}

func pct(n, of int) string {
	if of <= 0 {
		return "0%"
	}
	p := float64(n) * 100 / float64(of)
	if p > 0 && p < 0.1 {
		return "<0.1%"
	}
	return fmt.Sprintf("%.1f%%", p)
}

// Markdown renders the report as the reply to /context.
func (r ContextReport) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "**Context usage:** about %s of %s tokens (%s)\n\n", compactCount(r.Used), compactCount(r.Window), pct(r.Used, r.Window))
	b.WriteString("| Part | Tokens | Share |\n|---|---:|---:|\n")
	row := func(name string, n int) {
		fmt.Fprintf(&b, "| %s | %s | %s |\n", name, compactCount(n), pct(n, r.Window))
	}
	row("System prompt", r.SystemPrompt)
	row("Instructions (AGENT.md)", r.Instructions)
	row("Skills", r.Skills)
	row("Tools", r.Tools)
	row("Messages", r.Messages)
	row("Free space", r.Free)
	if r.Deferred > 0 {
		fmt.Fprintf(&b, "\n%s more tokens of tools are connected but not loaded; the model loads them when it needs them.\n", compactCount(r.Deferred))
	}
	switch {
	case r.AutoCompact <= 0:
		b.WriteString("\nAuto-compact is off. Use /compact when the chat gets long.")
	case r.Messages >= r.AutoCompact:
		fmt.Fprintf(&b, "\nThe messages are past %s tokens, so the next message compacts the chat first.", compactCount(r.AutoCompact))
	default:
		fmt.Fprintf(&b, "\nThe chat compacts itself when the messages pass %s tokens (now %s).", compactCount(r.AutoCompact), compactCount(r.Messages))
	}
	return b.String()
}

// runContext answers /context without calling the model.
func (s *Server) runContext(ctx context.Context, r *run, chatID string, session *Session) {
	defer s.runs.end(r)
	rep := s.contextReport(s.history(ctx, chatID, session, "", nil))
	r.emit(WSFrame{Type: "message", Role: "assistant", Content: rep.Markdown()})
	r.mu.Lock()
	r.persisted = true
	r.mu.Unlock()
	r.emit(WSFrame{Type: "done"})
}
