// Package harness is the general-purpose agent loop: a provider-neutral transcript, model
// providers (Anthropic, OpenAI-compatible), the tool-calling loop with parallel execution and
// context compaction, sub-agents, skills and the system prompt. See ADR-0007.
package harness

import (
	"context"
	"encoding/json"
)

// Message is one entry of the transcript the model sees. An assistant message carries text and/or
// tool calls; the user message that follows carries the matching tool results.
type Message struct {
	Role        string       `json:"role"` // "user" | "assistant"
	Text        string       `json:"text,omitempty"`
	ToolCalls   []ToolCall   `json:"tool_calls,omitempty"`
	ToolResults []ToolResult `json:"tool_results,omitempty"`
	// Images are pictures the user attached to this message. They are never part of the stored
	// transcript (json:"-"): the chat store keeps the files, and the server loads them back for the
	// few most recent messages that carry them.
	Images []Image `json:"-"`

	// Reasoning is the model's chain of thought as an OpenAI-compatible API returns it
	// (DeepSeek's reasoning_content). DeepSeek rejects a request that has tools but omits it from
	// earlier assistant turns, so it is stored with the transcript.
	Reasoning string `json:"reasoning,omitempty"`
	// Raw is the assistant turn exactly as the Anthropic API produced it (content blocks in order,
	// including thinking and server-tool blocks). It is replayed instead of Text and ToolCalls so
	// the model keeps its own reasoning between tool calls. Thinking blocks are only valid while
	// the conversation before them is unchanged, so they are removed (see StripThinking) before a
	// transcript is stored or edited.
	Raw []json.RawMessage `json:"raw,omitempty"`
}

// Image is one picture attached to a user message. MediaType is image/png, image/jpeg, image/gif or
// image/webp, already checked against the bytes.
type Image struct {
	MediaType string
	Data      []byte
}

// VisionProvider is implemented by providers whose model can look at pictures. A provider without it
// is never sent an image: the server tells the user instead.
type VisionProvider interface {
	Vision() bool
}

// ToolCall is the model asking for a tool.
type ToolCall struct {
	ID    string         `json:"id"`
	Name  string         `json:"name"`
	Input map[string]any `json:"input,omitempty"`
}

// ToolResult answers one ToolCall.
type ToolResult struct {
	ID      string `json:"id"`
	Content string `json:"content"`
	IsError bool   `json:"is_error,omitempty"`
}

// ToolDef describes a tool to the model.
type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Schema      map[string]any `json:"schema"`
	// Deferred tools are available but not loaded into the model's context until it searches for
	// them (see ToolSearcher). Providers without native search never see this flag: the loop
	// handles deferral itself.
	Deferred bool `json:"deferred,omitempty"`
}

// Stop reasons a Provider reports, normalised across APIs.
const (
	StopEnd       = "end"        // the model finished its turn
	StopToolUse   = "tool_use"   // the model wants tools run
	StopMaxTokens = "max_tokens" // the reply was cut off
	StopRefusal   = "refusal"
	StopPause     = "pause" // a server-side tool needs another call to finish; resend as is
)

// Request is one model call.
type Request struct {
	System    string
	Messages  []Message
	Tools     []ToolDef
	MaxTokens int
}

// Usage is the token accounting of one call, as far as the API reports it.
type Usage struct {
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	CacheReadTokens  int `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
}

// Response is the model's reply to one Request.
type Response struct {
	Text      string
	ToolCalls []ToolCall
	Stop      string
	Usage     Usage
	// Reasoning and Raw carry provider-specific state to store on the assistant message.
	Reasoning string
	Raw       []json.RawMessage
	// Note is a provider message for the user, such as why a request was declined.
	Note string
}

// ToolSearcher is implemented by providers that load deferred tools themselves (Anthropic's tool
// search). The loop then sends every tool on every request, flagged, so the tool list never
// changes mid-run and the prompt cache stays valid.
type ToolSearcher interface {
	NativeToolSearch() bool
}

// Provider calls one model API.
type Provider interface {
	Name() string
	Complete(ctx context.Context, req Request) (*Response, error)
}

// Marshal encodes messages for storage.
func Marshal(msgs []Message) string {
	b, _ := json.Marshal(msgs)
	return string(b)
}

// Unmarshal decodes messages written by Marshal. Bad input yields nil.
func Unmarshal(s string) []Message {
	if s == "" {
		return nil
	}
	var out []Message
	if json.Unmarshal([]byte(s), &out) != nil {
		return nil
	}
	return out
}

// Repair makes a transcript valid for every provider: each tool call is answered (an interrupted
// turn leaves calls without results) and no result is orphaned. It returns a fresh slice.
func Repair(msgs []Message) []Message {
	out := make([]Message, 0, len(msgs))
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		if m.Role == "user" && len(m.ToolResults) > 0 {
			// Results are kept only when the previous message is the assistant turn that made the
			// calls; they are re-emitted below with that turn, so skip them here.
			continue
		}
		out = append(out, m)
		if m.Role != "assistant" || len(m.ToolCalls) == 0 {
			continue
		}
		have := map[string]ToolResult{}
		if i+1 < len(msgs) && msgs[i+1].Role == "user" {
			for _, r := range msgs[i+1].ToolResults {
				have[r.ID] = r
			}
		}
		results := make([]ToolResult, 0, len(m.ToolCalls))
		for _, c := range m.ToolCalls {
			if r, ok := have[c.ID]; ok {
				results = append(results, r)
			} else {
				results = append(results, ToolResult{ID: c.ID, Content: "(interrupted before this tool finished)", IsError: true})
			}
		}
		out = append(out, Message{Role: "user", ToolResults: results})
	}
	return out
}

// StripThinking returns msgs without thinking blocks. It copies what it changes.
func StripThinking(msgs []Message) []Message {
	out := make([]Message, len(msgs))
	for i, m := range msgs {
		if len(m.Raw) > 0 {
			var keep []json.RawMessage
			for _, b := range m.Raw {
				var t struct {
					Type string `json:"type"`
				}
				_ = json.Unmarshal(b, &t)
				if t.Type == "thinking" || t.Type == "redacted_thinking" {
					continue
				}
				keep = append(keep, b)
			}
			m.Raw = keep
		}
		out[i] = m
	}
	return out
}
