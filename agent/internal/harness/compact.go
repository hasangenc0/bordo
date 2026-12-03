package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

const (
	// keepRecentResults is how many of the newest tool results are never cleared.
	keepRecentResults = 8
	// clearableBytes is the smallest tool result worth replacing with a placeholder.
	clearableBytes = 400
	// charsPerToken is the rough text-to-token ratio used to size a transcript without a tokenizer.
	charsPerToken = 3.5
)

// estimate is the approximate token count of a request.
func estimate(system string, tools []ToolDef, msgs []Message) int {
	n := len(system)
	if len(tools) > 0 {
		b, _ := json.Marshal(tools)
		n += len(b)
	}
	for _, m := range msgs {
		n += size(m)
	}
	return int(float64(n) / charsPerToken)
}

func size(m Message) int {
	n := len(m.Text)
	for _, c := range m.ToolCalls {
		b, _ := json.Marshal(c.Input)
		n += len(c.Name) + len(b)
	}
	for _, r := range m.ToolResults {
		n += len(r.Content)
	}
	return n
}

// fit returns the transcript to send: unchanged while it is comfortably inside the context window,
// otherwise with old tool output cleared and, if that is not enough, the oldest part replaced by a
// summary. The stored transcript is never changed; a compacted view is rebuilt on each call.
func (a *Agent) fit(ctx context.Context, system string, transcript []Message) ([]Message, string) {
	budget := a.ContextTokens
	if budget <= 0 {
		return transcript, ""
	}
	toolsForSize := append(append([]ToolDef(nil), a.Tools...), toolSearchDef())
	if estimate(system, toolsForSize, transcript) <= budget {
		return transcript, ""
	}
	// Any edit to earlier messages makes the thinking blocks after it invalid, so an edited view
	// carries none.
	view, cleared := clearOldResults(StripThinking(transcript), budget*3/4-estimate(system, toolsForSize, nil))
	if estimate(system, toolsForSize, view) <= budget {
		return view, fmt.Sprintf("cleared %d old tool outputs to fit the context window", cleared)
	}
	// Still too big: summarise the head, keep the tail.
	tailBudget := budget * 2 / 5
	split := splitPoint(view, int(float64(tailBudget)*charsPerToken))
	if split <= 0 {
		return view, ""
	}
	summary, err := a.summarise(ctx, view[:split])
	if err != nil || strings.TrimSpace(summary) == "" {
		summary = "(the earlier part of this conversation was dropped to fit the context window; its details are no longer available)"
	}
	out := append([]Message{{Role: "user", Text: "[Summary of the earlier conversation, replacing it to save space]\n" + summary}}, view[split:]...)
	return out, "summarised the earlier conversation to fit the context window"
}

// clearOldResults replaces the oldest large tool results with a placeholder until the transcript
// is at most target characters... in tokens. It copies; the input is untouched.
func clearOldResults(msgs []Message, targetTokens int) ([]Message, int) {
	out := make([]Message, len(msgs))
	copy(out, msgs)
	// Result messages from the newest backwards; the newest keepRecentResults stay as they are.
	var idx []int
	for i := len(out) - 1; i >= 0; i-- {
		if len(out[i].ToolResults) > 0 {
			idx = append(idx, i)
		}
	}
	if len(idx) <= keepRecentResults {
		return out, 0
	}
	old := idx[keepRecentResults:] // newest-first, so oldest are last
	cleared := 0
	total := 0
	for _, m := range out {
		total += size(m)
	}
	for k := len(old) - 1; k >= 0; k-- { // oldest first
		if int(float64(total)/charsPerToken) <= targetTokens {
			break
		}
		i := old[k]
		rs := make([]ToolResult, len(out[i].ToolResults))
		for j, r := range out[i].ToolResults {
			if len(r.Content) > clearableBytes {
				total -= len(r.Content)
				r.Content = fmt.Sprintf("[output cleared to save space: %d bytes. Run the tool again if you need it.]", len(r.Content))
				total += len(r.Content)
				cleared++
			}
			rs[j] = r
		}
		m := out[i]
		m.ToolResults = rs
		out[i] = m
	}
	return out, cleared
}

// splitPoint is the index of the first message to keep so the kept tail is about tailChars long,
// chosen at a user message that is not a tool-result carrier, so a call is never separated from its
// results. It returns 0 when there is no such point.
func splitPoint(msgs []Message, tailChars int) int {
	acc := 0
	best := 0
	for i := len(msgs) - 1; i > 0; i-- {
		acc += size(msgs[i])
		if msgs[i].Role == "user" && len(msgs[i].ToolResults) == 0 && msgs[i].Text != "" {
			if acc >= tailChars {
				if best == 0 {
					best = i
				}
				break
			}
			best = i
		}
	}
	return best
}

const summarisePrompt = `You are compacting the start of a long working session so the work can continue with less text. Write a dense summary that a fresh assistant could continue from. Include: the user's goals and constraints in their own terms; decisions made and why; what was done (files changed, commands run, services touched), with exact names, paths, URLs and identifiers; what is still open or failing; facts learned that are not obvious. Omit pleasantries and anything that can be re-derived by a tool call. No preamble.`

func (a *Agent) summarise(ctx context.Context, head []Message) (string, error) {
	var b strings.Builder
	for _, m := range head {
		switch {
		case m.Role == "assistant":
			if m.Text != "" {
				fmt.Fprintf(&b, "ASSISTANT: %s\n", m.Text)
			}
			for _, c := range m.ToolCalls {
				in, _ := json.Marshal(c.Input)
				fmt.Fprintf(&b, "TOOL CALL %s %s\n", c.Name, clip(string(in), 600))
			}
		default:
			for _, r := range m.ToolResults {
				fmt.Fprintf(&b, "TOOL RESULT: %s\n", clip(r.Content, 1200))
			}
			if m.Text != "" {
				fmt.Fprintf(&b, "USER: %s\n", m.Text)
			}
		}
	}
	text := b.String()
	const maxIn = 400_000
	if len(text) > maxIn {
		text = text[len(text)-maxIn:]
	}
	resp, err := a.Provider.Complete(ctx, Request{
		System:    summarisePrompt,
		Messages:  []Message{{Role: "user", Text: text}},
		MaxTokens: 4000,
	})
	if err != nil {
		return "", err
	}
	return resp.Text, nil
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
