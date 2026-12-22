package harness

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// DefaultAnthropicModel is used when BORDO_LLM_MODEL is unset.
	DefaultAnthropicModel = "claude-sonnet-5-5"
	// DefaultAnthropicURL is the Messages API endpoint.
	DefaultAnthropicURL = "https://api.anthropic.com/v1/messages"
	anthropicVersion    = "2023-06-01"

	betaFallbacks       = "server-side-fallback-2026-07-01"
	betaThinkingBinding = "thinking-binding-controls-2026-08-01"
)

// Anthropic talks to the Anthropic Messages API.
//
// What it does, and why (checked against the API docs, not guessed):
//   - Caching: one explicit breakpoint on the system prompt (which also covers the tools, since
//     they render first) plus top-level automatic caching for the conversation tail. That is two of
//     the four allowed breakpoints and keeps working however many blocks a step adds.
//   - Thinking: Claude 5.x models think by default. Their thinking blocks are kept on the message
//     (Message.Raw) and replayed unchanged while the run continues. The request sets
//     prefix_mismatch_behavior to drop_block, so a block that no longer matches its history is
//     dropped by the API instead of failing the request.
//   - Tool search: deferred tools are sent flagged defer_loading with the server-side search tool,
//     so the tool list never changes mid-run.
//   - Safeguards: stop_reason "refusal" is surfaced to the user, and server-side fallbacks route a
//     declined request to another model.
//   - The beta features above are optional: if the API rejects them for an account the provider
//     stops sending them and retries once.
type Anthropic struct {
	Token  string
	Model  string
	APIURL string
	HTTP   *http.Client
	// Effort is output_config.effort (low, medium, high, xhigh, max). Empty uses the model default.
	Effort string

	noExtras atomic.Bool // the account or model rejected the optional beta features
}

// NewAnthropic returns a provider for the Anthropic API.
func NewAnthropic(token, model, url string) *Anthropic {
	if model == "" {
		model = DefaultAnthropicModel
	}
	if url == "" {
		url = DefaultAnthropicURL
	}
	return &Anthropic{Token: token, Model: model, APIURL: url, HTTP: &http.Client{Timeout: 300 * time.Second}, Effort: os.Getenv("BORDO_LLM_EFFORT")}
}

func (a *Anthropic) Name() string { return "anthropic:" + a.Model }

// NativeToolSearch reports that deferred tools are loaded by the API.
func (a *Anthropic) NativeToolSearch() bool { return true }

// Vision: Claude models take pictures.
func (a *Anthropic) Vision() bool { return true }

type antCache struct {
	Type string `json:"type"`
}

type antBlock struct {
	Type         string    `json:"type"`
	Text         string    `json:"text,omitempty"`
	ID           string    `json:"id,omitempty"`
	Name         string    `json:"name,omitempty"`
	Input        any       `json:"input,omitempty"`
	ToolUseID    string    `json:"tool_use_id,omitempty"`
	Content      string    `json:"content,omitempty"`
	IsError      bool      `json:"is_error,omitempty"`
	CacheControl *antCache `json:"cache_control,omitempty"`
	// Source is set on an image block.
	Source *antImage `json:"source,omitempty"`
}

type antImage struct {
	Type      string `json:"type"` // base64
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type antMessage struct {
	Role    string `json:"role"`
	Content []any  `json:"content"`
}

type antTool struct {
	Name         string         `json:"name"`
	Description  string         `json:"description"`
	InputSchema  map[string]any `json:"input_schema"`
	DeferLoading bool           `json:"defer_loading,omitempty"`
}

type antRequest struct {
	Model        string         `json:"model"`
	MaxTokens    int            `json:"max_tokens"`
	System       []antBlock     `json:"system,omitempty"`
	Messages     []antMessage   `json:"messages"`
	Tools        []any          `json:"tools,omitempty"`
	CacheControl *antCache      `json:"cache_control,omitempty"`
	Thinking     map[string]any `json:"thinking,omitempty"`
	OutputConfig map[string]any `json:"output_config,omitempty"`
	Fallbacks    string         `json:"fallbacks,omitempty"`
}

type antResponse struct {
	Content    []json.RawMessage `json:"content"`
	StopReason string            `json:"stop_reason"`
	StopDetail *struct {
		Category    string `json:"category"`
		Explanation string `json:"explanation"`
	} `json:"stop_details"`
	Usage struct {
		InputTokens              int `json:"input_tokens"`
		OutputTokens             int `json:"output_tokens"`
		CacheReadInputTokens     int `json:"cache_read_input_tokens"`
		CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	} `json:"usage"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func toAnthropic(msgs []Message) []antMessage {
	var out []antMessage
	for _, m := range msgs {
		if m.Role == "assistant" {
			var blocks []any
			if len(m.Raw) > 0 {
				for _, b := range m.Raw {
					blocks = append(blocks, b)
				}
			} else {
				if m.Text != "" {
					blocks = append(blocks, antBlock{Type: "text", Text: m.Text})
				}
				for _, c := range m.ToolCalls {
					in := c.Input
					if in == nil {
						in = map[string]any{}
					}
					blocks = append(blocks, antBlock{Type: "tool_use", ID: c.ID, Name: c.Name, Input: in})
				}
			}
			if len(blocks) == 0 {
				blocks = append(blocks, antBlock{Type: "text", Text: "(no reply)"})
			}
			out = append(out, antMessage{Role: "assistant", Content: blocks})
			continue
		}
		// tool_result blocks come first in the user turn, then any text.
		var blocks []any
		for _, r := range m.ToolResults {
			c := r.Content
			if c == "" {
				c = "(no output)"
			}
			blocks = append(blocks, antBlock{Type: "tool_result", ToolUseID: r.ID, Content: c, IsError: r.IsError})
		}
		// Pictures go before the text, as Anthropic recommends.
		for _, im := range m.Images {
			blocks = append(blocks, antBlock{Type: "image", Source: &antImage{Type: "base64", MediaType: im.MediaType, Data: base64.StdEncoding.EncodeToString(im.Data)}})
		}
		if m.Text != "" {
			blocks = append(blocks, antBlock{Type: "text", Text: m.Text})
		}
		if len(blocks) == 0 {
			continue
		}
		out = append(out, antMessage{Role: "user", Content: blocks})
	}
	return out
}

// modelFamilies lists the model prefixes that take adaptive thinking and thinking-block binding.
var adaptiveModels = []string{
	"claude-fable-5", "claude-mythos-5", "claude-opus-5", "claude-opus-4-8", "claude-opus-4-7", "claude-opus-4-6",
	"claude-sonnet-5", "claude-sonnet-4-6", "claude-haiku-5",
}

// fallbackModels lists the prefixes whose safeguards support server-side fallbacks.
var fallbackModels = []string{"claude-fable-5", "claude-mythos-5", "claude-opus-5", "claude-sonnet-5-5"}

func hasPrefix(model string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(model, p) {
			return true
		}
	}
	return false
}

func (a *Anthropic) Complete(ctx context.Context, req Request) (*Response, error) {
	resp, err := withRetry(ctx, func() (*Response, error) { return a.once(ctx, req, !a.noExtras.Load()) })
	if err != nil && !a.noExtras.Load() && rejectsExtras(err) {
		a.noExtras.Store(true)
		return withRetry(ctx, func() (*Response, error) { return a.once(ctx, req, false) })
	}
	return resp, err
}

// rejectsExtras reports a 400 that names one of the optional beta features.
func rejectsExtras(err error) bool {
	se, ok := err.(*StatusError)
	if !ok || se.Status != http.StatusBadRequest {
		return false
	}
	b := strings.ToLower(se.Body)
	for _, k := range []string{"fallback", "block_binding", "thinking-binding", "prefix_mismatch", "anthropic-beta", "unknown beta"} {
		if strings.Contains(b, k) {
			return true
		}
	}
	return false
}

func (a *Anthropic) once(ctx context.Context, req Request, extras bool) (*Response, error) {
	body := antRequest{Model: a.Model, MaxTokens: req.MaxTokens, Messages: toAnthropic(req.Messages), CacheControl: &antCache{Type: "ephemeral"}}
	if body.MaxTokens <= 0 {
		body.MaxTokens = 16000
	}
	if req.System != "" {
		body.System = []antBlock{{Type: "text", Text: req.System, CacheControl: &antCache{Type: "ephemeral"}}}
	}
	deferred := false
	for _, t := range req.Tools {
		if t.Deferred {
			deferred = true
		}
	}
	if deferred {
		body.Tools = append(body.Tools, map[string]any{"type": "tool_search_tool_bm25_20251119", "name": "tool_search_tool_bm25"})
	}
	for _, t := range req.Tools {
		schema := t.Schema
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		body.Tools = append(body.Tools, antTool{Name: t.Name, Description: t.Description, InputSchema: schema, DeferLoading: t.Deferred})
	}
	if a.Effort != "" {
		body.OutputConfig = map[string]any{"effort": a.Effort}
	}
	var betas []string
	if extras && hasPrefix(a.Model, adaptiveModels) {
		body.Thinking = map[string]any{"type": "adaptive", "block_binding": map[string]any{"prefix_mismatch_behavior": "drop_block"}}
		betas = append(betas, betaThinkingBinding)
	}
	if extras && hasPrefix(a.Model, fallbackModels) {
		body.Fallbacks = "default"
		betas = append(betas, betaFallbacks)
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, a.APIURL, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("x-api-key", a.Token)
	hr.Header.Set("anthropic-version", anthropicVersion)
	hr.Header.Set("Content-Type", "application/json")
	if len(betas) > 0 {
		hr.Header.Set("anthropic-beta", strings.Join(betas, ","))
	}
	resp, err := a.HTTP.Do(hr)
	if err != nil {
		return nil, fmt.Errorf("model API: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading model response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		se := &StatusError{Status: resp.StatusCode, Body: string(raw)}
		if s, err := strconv.Atoi(resp.Header.Get("retry-after")); err == nil && s > 0 {
			se.RetryAfter = time.Duration(s) * time.Second
		}
		return nil, se
	}
	var r antResponse
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("decoding model response: %w", err)
	}
	if r.Error != nil {
		return nil, fmt.Errorf("model %s: %s", r.Error.Type, r.Error.Message)
	}
	out := &Response{Usage: Usage{
		InputTokens: r.Usage.InputTokens, OutputTokens: r.Usage.OutputTokens,
		CacheReadTokens: r.Usage.CacheReadInputTokens, CacheWriteTokens: r.Usage.CacheCreationInputTokens,
	}}
	for _, b := range r.Content {
		var head struct {
			Type  string         `json:"type"`
			Text  string         `json:"text"`
			ID    string         `json:"id"`
			Name  string         `json:"name"`
			Input map[string]any `json:"input"`
		}
		if json.Unmarshal(b, &head) != nil {
			continue
		}
		if head.Type == "text" && head.Text == "" {
			continue // the API rejects empty text blocks on replay
		}
		out.Raw = append(out.Raw, sanitizeBlock(head.Type, b))
		switch head.Type {
		case "text":
			out.Text += head.Text
		case "tool_use":
			out.ToolCalls = append(out.ToolCalls, ToolCall{ID: head.ID, Name: head.Name, Input: head.Input})
		}
	}
	switch r.StopReason {
	case "tool_use":
		out.Stop = StopToolUse
	case "max_tokens":
		out.Stop = StopMaxTokens
	case "pause_turn":
		out.Stop = StopPause
	case "refusal":
		out.Stop = StopRefusal
		out.Note = "The model declined to continue (its safety classifier stopped this request)"
		if r.StopDetail != nil && r.StopDetail.Category != "" {
			out.Note += " [" + r.StopDetail.Category + "]"
		}
		if r.StopDetail != nil && r.StopDetail.Explanation != "" {
			out.Note += ": " + r.StopDetail.Explanation
		}
		out.Note += ". Rephrase the request or try a different approach."
	default: // end_turn, stop_sequence, model_context_window_exceeded
		out.Stop = StopEnd
		if len(out.ToolCalls) > 0 {
			out.Stop = StopToolUse
		}
	}
	return out, nil
}

// allowedFields are the fields of each response block type that may be sent back. Response blocks
// can carry fields (such as citations) that the request schema does not accept.
var allowedFields = map[string][]string{
	"text":                    {"type", "text"},
	"thinking":                {"type", "thinking", "signature"},
	"redacted_thinking":       {"type", "data"},
	"tool_use":                {"type", "id", "name", "input"},
	"server_tool_use":         {"type", "id", "name", "input"},
	"tool_search_tool_result": {"type", "tool_use_id", "content"},
}

// sanitizeBlock keeps only the fields of a response block that can be replayed. Unknown block
// types are kept whole: dropping a block the API produced would make the history differ from what
// it expects.
func sanitizeBlock(typ string, b json.RawMessage) json.RawMessage {
	fields, ok := allowedFields[typ]
	if !ok {
		return b
	}
	var all map[string]json.RawMessage
	if json.Unmarshal(b, &all) != nil {
		return b
	}
	keep := make(map[string]json.RawMessage, len(fields))
	for _, f := range fields {
		if v, ok := all[f]; ok {
			keep[f] = v
		}
	}
	out, err := json.Marshal(keep)
	if err != nil {
		return b
	}
	return out
}

// WithEffort returns a provider for the same account and model at a different effort setting.
func (a *Anthropic) WithEffort(effort string) *Anthropic {
	return &Anthropic{Token: a.Token, Model: a.Model, APIURL: a.APIURL, HTTP: a.HTTP, Effort: effort}
}
