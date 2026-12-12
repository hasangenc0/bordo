// Package tools defines the MCP Tool type, ToolRegistry, and all Bordo tools.
package tools

import (
	"context"
	"sync"
)

// Tool is an MCP tool the agent can invoke.
type Tool struct {
	Name        string
	Description string
	Schema      map[string]any
	CallFn      func(ctx context.Context, params map[string]any) (any, error)

	// ApprovalSummary, when set, makes the tool wait for the user's approval before it runs: the
	// returned text is what the approval card shows. Tools that change shared state (merging a PR)
	// set it; read-only and branch-local tools leave it nil.
	ApprovalSummary func(params map[string]any) string

	// AutoApproved marks a tool that changes things but was configured to run without asking (an MCP
	// server or tool the owner put on the auto-approve list). The agent still asks for it once the chat
	// has read untrusted content.
	AutoApproved bool
}

func (t *Tool) Call(ctx context.Context, params map[string]any) (any, error) {
	return t.CallFn(ctx, params)
}

// ToolRegistry holds all registered MCP tools.
type ToolRegistry struct {
	mu    sync.RWMutex
	tools map[string]*Tool
	// Code is the code tools' instance, set by NewBordoToolRegistry, so housekeeping shares its
	// per-project locks.
	Code *CodeTools
}

func NewToolRegistry() *ToolRegistry {
	return &ToolRegistry{tools: make(map[string]*Tool)}
}

func (r *ToolRegistry) Register(t *Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tools[t.Name] = t
}

func (r *ToolRegistry) Get(name string) *Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.tools[name]
}

func (r *ToolRegistry) List() []*Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*Tool, 0, len(r.tools))
	for _, t := range r.tools {
		out = append(out, t)
	}
	return out
}

// PingTool is the built-in proof-of-life tool.
func PingTool() *Tool {
	return &Tool{
		Name:        "ping",
		Description: "Returns pong — proves the MCP loop works",
		Schema: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
		CallFn: func(_ context.Context, _ map[string]any) (any, error) {
			return map[string]bool{"pong": true}, nil
		},
	}
}
