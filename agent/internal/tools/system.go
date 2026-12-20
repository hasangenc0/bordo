package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/hasangenc0/bordo/agent/internal/selfcare"
)

// LockProject takes a project's checkout lock, so housekeeping outside this package (the self-care
// cleanup) never removes a checkout a tool is using. The returned func releases it.
func (c *CodeTools) LockProject(id string) func() { return c.lock(id) }

// Root is the directory holding one checkout per project.
func (c *CodeTools) Root() string { return c.root }

// SystemHealthTool reports how full the machine's disks and memory are and what is using the space.
func SystemHealthTool(svc *selfcare.Service) *Tool {
	return &Tool{
		Name: "system_health",
		Description: "How the machine Bordo runs on is doing: disk usage of the data, chat-workspace, " +
			"project-checkout and sandbox-cache volumes, memory (host and container limit), the biggest " +
			"consumers, thresholds (warn 80%, critical 90%), when the last self-check and the last cleanup ran, " +
			"and which alerts are open. Read-only. Call it when the user reports slowness, a full disk, memory " +
			"trouble or an unreachable region, before suggesting any fix. Pair it with system_cleanup (dry run first).",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"consumers": map[string]any{"type": "boolean", "description": "Also size the biggest consumers (reads every cache and workspace; a few seconds). Default true."},
			},
		},
		CallFn: func(ctx context.Context, p map[string]any) (any, error) {
			consumers := true
			if v, ok := p["consumers"].(bool); ok {
				consumers = v
			}
			return svc.Health(ctx, consumers), nil
		},
	}
}

// SystemCleanupTool frees disk space by deleting an allow-list of things that are safe to lose.
func SystemCleanupTool(svc *selfcare.Service) *Tool {
	return &Tool{
		Name: "system_cleanup",
		Description: "Free disk space on the Bordo machine. It only ever deletes allow-listed things that come back on demand: " +
			"sandbox dependency caches nobody has written to for 14 days, chat workspaces idle for 7 days with no run in progress " +
			"(the chats and their history are kept), archived tool output and transcripts older than 7 days, and project checkouts " +
			"that are fully pushed and unused for 7 days. It never touches an active chat or anything with uncommitted or unpushed work. " +
			"dry_run defaults to true and only lists what would be freed: always do that first and show the user the numbers, then run again with dry_run=false " +
			"(the user approves that). `categories` limits it to some of: " + strings.Join(selfcare.Categories, ", ") + ".",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"dry_run":    map[string]any{"type": "boolean", "description": "true (default) lists what would be deleted and deletes nothing; false deletes."},
				"categories": map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": selfcare.Categories}, "description": "Only these categories. Default all."},
			},
		},
		// Only a real run needs the user's approval; a dry run changes nothing.
		ApprovalSummary: func(p map[string]any) string {
			if systemDryRun(p) {
				return ""
			}
			what := "old sandbox caches, idle chat workspaces, old archived output and idle, fully pushed checkouts"
			if cats := systemCategories(p); len(cats) > 0 {
				what = strings.Join(cats, ", ")
			}
			return fmt.Sprintf("Free disk space by deleting: %s. Nothing with unpushed work or an active chat is touched.", what)
		},
		CallFn: func(ctx context.Context, p map[string]any) (any, error) {
			return svc.Cleanup(ctx, systemCategories(p), systemDryRun(p))
		},
	}
}

// systemDryRun is true unless the caller explicitly passed false: anything else is a dry run.
func systemDryRun(p map[string]any) bool {
	if v, ok := p["dry_run"].(bool); ok {
		return v
	}
	return true
}

func systemCategories(p map[string]any) []string {
	raw, _ := p["categories"].([]any)
	var out []string
	for _, v := range raw {
		if s, ok := v.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	if ss, ok := p["categories"].([]string); ok {
		out = append(out, ss...)
	}
	return out
}
