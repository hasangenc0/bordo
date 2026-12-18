package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// OpenAI talks to any OpenAI-compatible chat completions endpoint (DeepSeek, OpenAI, vLLM, ...).
type OpenAI struct {
	Token  string
	Model  string
	APIURL string
	HTTP   *http.Client
	// Headers are sent on every request in addition to the bearer token, for gateways that
	// authenticate separately (Cloudflare AI Gateway's cf-aig-authorization, for one).
	Headers map[string]string
}

// ParseHeaders reads "Name: value; Name2: value2" (the BORDO_LLM_HEADERS format). Entries without a
// colon are ignored; the token header name is never taken from here.
func ParseHeaders(s string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(s, ";") {
		name, value, ok := strings.Cut(part, ":")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if !ok || name == "" || value == "" {
			continue
		}
		out[name] = value
	}
	return out
}

// NewOpenAI returns a provider for an OpenAI-compatible endpoint.
func NewOpenAI(token, model, url string) *OpenAI {
	return &OpenAI{Token: token, Model: model, APIURL: url, HTTP: &http.Client{Timeout: 180 * time.Second}}
}

func (o *OpenAI) Name() string { return "openai-compatible:" + o.Model }

type oaiTool struct {
	Type     string      `json:"type"`
	Function oaiFunction `json:"function"`
}

type oaiFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type oaiMessage struct {
	Role       string        `json:"role"`
	Content    string        `json:"content"`
	ToolCalls  []oaiToolCall `json:"tool_calls,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
	// ReasoningContent is DeepSeek's chain of thought. With tools in the request it must be sent
	// back on every earlier assistant turn that had one, or the API answers 400; without tools it
	// is ignored. Other providers never set it.
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

type oaiToolCall struct {
	ID       string      `json:"id"`
	Type     string      `json:"type"`
	Function oaiFuncCall `json:"function"`
}

type oaiFuncCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type oaiRequest struct {
	Model     string       `json:"model"`
	MaxTokens int          `json:"max_tokens"`
	Messages  []oaiMessage `json:"messages"`
	Tools     []oaiTool    `json:"tools,omitempty"`
}

type oaiResponse struct {
	Choices []struct {
		Message      oaiMessage `json:"message"`
		FinishReason string     `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		// DeepSeek reports how much of the prompt came from its prefix cache; OpenAI nests the same figure.
		PromptCacheHit int `json:"prompt_cache_hit_tokens"`
		Details        struct {
			Cached int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

// toOAI converts the transcript. "content" is always present: strict providers reject a
// tool-calling assistant turn without it.
func toOAI(system string, msgs []Message) []oaiMessage {
	out := []oaiMessage{{Role: "system", Content: system}}
	for _, m := range msgs {
		switch {
		case m.Role == "assistant":
			om := oaiMessage{Role: "assistant", Content: m.Text, ReasoningContent: m.Reasoning}
			for _, c := range m.ToolCalls {
				args, _ := json.Marshal(c.Input)
				if len(args) == 0 || string(args) == "null" {
					args = []byte("{}")
				}
				om.ToolCalls = append(om.ToolCalls, oaiToolCall{ID: c.ID, Type: "function", Function: oaiFuncCall{Name: c.Name, Arguments: string(args)}})
			}
			out = append(out, om)
		default:
			for _, r := range m.ToolResults {
				out = append(out, oaiMessage{Role: "tool", ToolCallID: r.ID, Content: r.Content})
			}
			if m.Text != "" {
				out = append(out, oaiMessage{Role: "user", Content: m.Text})
			}
		}
	}
	return out
}

func (o *OpenAI) Complete(ctx context.Context, req Request) (*Response, error) {
	return withRetry(ctx, func() (*Response, error) { return o.once(ctx, req) })
}

func (o *OpenAI) once(ctx context.Context, req Request) (*Response, error) {
	body := oaiRequest{Model: o.Model, MaxTokens: req.MaxTokens, Messages: toOAI(req.System, req.Messages)}
	if body.MaxTokens <= 0 {
		body.MaxTokens = 8192
	}
	for _, t := range req.Tools {
		params := t.Schema
		if params == nil {
			params = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		body.Tools = append(body.Tools, oaiTool{Type: "function", Function: oaiFunction{Name: t.Name, Description: t.Description, Parameters: params}})
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, o.APIURL, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	for k, v := range o.Headers {
		hr.Header.Set(k, v)
	}
	hr.Header.Set("Authorization", "Bearer "+o.Token)
	hr.Header.Set("Content-Type", "application/json")
	resp, err := o.HTTP.Do(hr)
	if err != nil {
		return nil, fmt.Errorf("model API: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading model response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &StatusError{Status: resp.StatusCode, Body: string(raw)}
	}
	var r oaiResponse
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("decoding model response: %w", err)
	}
	if r.Error != nil {
		return nil, fmt.Errorf("model %s: %s", r.Error.Type, r.Error.Message)
	}
	// prompt_tokens includes the cached part; Usage.InputTokens is only what was not cached, as
	// with Anthropic, so the two add up to the context size.
	hit := r.Usage.PromptCacheHit
	if hit == 0 {
		hit = r.Usage.Details.Cached
	}
	if hit > r.Usage.PromptTokens {
		hit = r.Usage.PromptTokens
	}
	out := &Response{Usage: Usage{InputTokens: r.Usage.PromptTokens - hit, OutputTokens: r.Usage.CompletionTokens, CacheReadTokens: hit}}
	if len(r.Choices) == 0 {
		out.Stop = StopEnd
		return out, nil
	}
	ch := r.Choices[0]
	out.Text = ch.Message.Content
	out.Reasoning = ch.Message.ReasoningContent
	for _, tc := range ch.Message.ToolCalls {
		var in map[string]any
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &in)
		out.ToolCalls = append(out.ToolCalls, ToolCall{ID: tc.ID, Name: tc.Function.Name, Input: in})
	}
	switch {
	case len(out.ToolCalls) > 0:
		out.Stop = StopToolUse
	case ch.FinishReason == "length":
		out.Stop = StopMaxTokens
	case ch.FinishReason == "content_filter":
		out.Stop = StopRefusal
	default:
		out.Stop = StopEnd
	}
	return out, nil
}
