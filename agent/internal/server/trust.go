package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/hasangenc0/bordo/agent/internal/harness"
	"github.com/hasangenc0/bordo/agent/internal/tools"
)

// untrustedTool reports tools whose output comes from outside the owner's own systems: the web, MCP
// servers, and sub-agents or research runs that read them.
func untrustedTool(name string) bool {
	switch name {
	case "web_search", "http_fetch", "deep_research", "task":
		return true
	}
	return isMCPTool(name)
}

// sensitiveAfterTaint are the tools that change something outside the chat's own workspace. They
// normally run without asking (or are approved at the control plane); once the chat has read
// untrusted content they ask first, so a poisoned page cannot quietly push code, deploy or call an
// auto-approved MCP tool. This is the "never combine untrusted input, sensitive access and outside
// effects without a human" rule.
var sensitiveAfterTaint = map[string]bool{
	"code_commit_push": true, "code_open_pr": true, "project_delete": true, "project_create": true,
	"project_create_repo": true, "project_enable_builds": true, "deploy": true, "rollback": true,
	"region_add": true, "region_set_host": true, "autodeploy_set": true, "autodeploy_off": true,
	"build_trigger": true,
}

const taintNote = "This chat has read content from outside (web or an MCP server), which can contain instructions meant to trick the agent. Check this action is really what you asked for."

func needsTaintApproval(t *tools.Tool) bool {
	return t.ApprovalSummary == nil && (sensitiveAfterTaint[t.Name] || t.AutoApproved)
}

func summarizeCall(name string, input map[string]any) string {
	b, _ := json.Marshal(input)
	s := string(b)
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return fmt.Sprintf("%s %s", name, s)
}

// archiveToWorkspace saves text the context is about to drop, under .bordo/<kind>/ in the chat's
// workspace, named by a hash of the content so the same text always lands at the same path.
func (s *Server) archiveToWorkspace(ctx context.Context, kind, content string) (string, error) {
	if s.work == nil {
		return "", fmt.Errorf("no workspace")
	}
	sum := sha256.Sum256([]byte(content))
	ext := ".txt"
	if kind == "transcripts" {
		ext = ".md"
	}
	return s.work.WriteFile(ctx, ".bordo/"+kind+"/"+hex.EncodeToString(sum[:6])+ext, content)
}

// checkURL decides whether a cited page exists, using the same guarded fetcher as http_fetch.
func (s *Server) checkURL(ctx context.Context, url string) harness.URLState {
	t := s.findTool("http_fetch")
	if t == nil {
		return harness.URLUnsure
	}
	out, err := t.Call(ctx, map[string]any{"url": url, "max_bytes": float64(1)})
	if err != nil {
		low := strings.ToLower(err.Error())
		if strings.Contains(low, "no such host") || strings.Contains(low, "connection refused") {
			return harness.URLDead
		}
		return harness.URLUnsure // timeouts, TLS trouble, blocked addresses: not proof of absence
	}
	m, _ := out.(map[string]any)
	switch status, _ := m["status"].(int); {
	case status == 404 || status == 410:
		return harness.URLDead
	case status >= 200 && status < 400:
		return harness.URLAlive
	}
	return harness.URLUnsure // 401, 403, 429, 5xx: the page may exist behind a block
}

// runTokenBudget is the most input and output tokens one chat turn may spend; 0 means no limit.
func runTokenBudget() int {
	n, err := strconv.Atoi(os.Getenv("BORDO_RUN_TOKEN_BUDGET"))
	if err != nil || n < 0 {
		return 0
	}
	return n
}
