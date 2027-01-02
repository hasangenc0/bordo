package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// EnableGitHubForAgent gives the chat agent its GitHub tools once Bordo has a GitHub login. The
// server sets it; the tools package cannot reach the MCP list itself. Nil in tests and odd setups.
var EnableGitHubForAgent func(ctx context.Context) error

// service_connect helps the user connect an outside service from the chat, so they do not have to
// find a settings screen or run a command. GitHub is the first: it runs GitHub's device flow on the
// server, and the user only opens a link and types a short code.
func serviceConnectTool(cp *CPClient) *Tool {
	return &Tool{
		Name: "service_connect",
		Description: "Connect an outside service for the user, in this chat. service=github: action=start begins the GitHub sign-in and returns a link and a short code for the user to enter; " +
			"after they say they approved it, call action=check. When it reports connected, GitHub is also switched on for you (the github MCP tools). " +
			"Tell the user exactly: open the link, enter the code, approve. Never ask for a GitHub token in the chat. " +
			"Use connections_status first to see whether the service is already connected. Other services (Cloudflare, Hetzner, the model) are connected from the app's Settings > Connect screen; say so instead of calling this.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"service": map[string]any{"type": "string", "enum": []string{"github"}},
				"action":  map[string]any{"type": "string", "enum": []string{"start", "check"}, "description": "start a sign-in, or check whether the user finished it"},
			},
			"required": []string{"service", "action"},
		},
		CallFn: func(ctx context.Context, in map[string]any) (any, error) {
			service, _ := in["service"].(string)
			action, _ := in["action"].(string)
			if service != "github" {
				return nil, errors.New("only service=github can be connected from the chat. Cloudflare, Hetzner and the model are connected from the app: Settings > Connect")
			}
			switch action {
			case "start":
				return githubConnectStart(ctx, cp)
			case "check":
				return githubConnectCheck(ctx, cp)
			}
			return nil, errors.New(`action must be "start" or "check"`)
		},
	}
}

func githubConnected(ctx context.Context, cp *CPClient) bool {
	raw, err := cp.Get(ctx, "/v1/setup/status")
	if err != nil {
		return false
	}
	var st struct {
		GithubConnected bool `json:"github_connected"`
	}
	return json.Unmarshal(raw, &st) == nil && st.GithubConnected
}

func enableGitHubTools(ctx context.Context) string {
	if EnableGitHubForAgent == nil {
		return ""
	}
	if err := EnableGitHubForAgent(ctx); err != nil {
		return "GitHub is connected, but switching on the GitHub tools for the agent failed: " + err.Error() + ". The user can turn it on in Settings > Connect."
	}
	return "The GitHub tools are on for you now."
}

func githubConnectStart(ctx context.Context, cp *CPClient) (any, error) {
	if githubConnected(ctx, cp) {
		out := map[string]any{"status": "connected", "note": "GitHub was already connected."}
		if n := enableGitHubTools(ctx); n != "" {
			out["agent_access"] = n
		}
		return out, nil
	}
	raw, err := cp.Post(ctx, "/v1/github/device/start", map[string]any{})
	if err != nil {
		return nil, fmt.Errorf("could not start the GitHub sign-in: %w. If the server has no GitHub OAuth app, the user can paste a personal access token in the app: Settings > Connect > GitHub", err)
	}
	var ds struct {
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int    `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &ds); err != nil || ds.UserCode == "" || ds.VerificationURI == "" {
		return nil, errors.New("the server answered the GitHub sign-in with something unexpected")
	}
	return map[string]any{
		"status":     "waiting_for_user",
		"link":       ds.VerificationURI,
		"code":       ds.UserCode,
		"expires_in": ds.ExpiresIn,
		"say":        "Open " + ds.VerificationURI + " and enter the code " + ds.UserCode + ", then approve. Tell me when you are done and I will finish connecting it.",
	}, nil
}

func githubConnectCheck(ctx context.Context, cp *CPClient) (any, error) {
	raw, err := cp.Get(ctx, "/v1/github/device/status")
	if err != nil {
		return nil, fmt.Errorf("could not check the GitHub sign-in: %w", err)
	}
	var st struct {
		Status  string `json:"status"`
		Login   string `json:"login"`
		Warning string `json:"warning"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, errors.New("the server answered the GitHub check with something unexpected")
	}
	switch st.Status {
	case "connected":
		out := map[string]any{"status": "connected", "login": st.Login}
		if st.Warning != "" {
			out["warning"] = st.Warning
		}
		if n := enableGitHubTools(ctx); n != "" {
			out["agent_access"] = n
		}
		return out, nil
	case "pending":
		return map[string]any{"status": "waiting_for_user", "say": "GitHub is still waiting for the code. Ask the user to finish it, then check again."}, nil
	case "expired":
		return map[string]any{"status": "expired", "say": "The code expired. Call action=start for a new one."}, nil
	case "denied":
		return map[string]any{"status": "denied", "say": "The user declined on GitHub. Nothing was connected."}, nil
	case "idle":
		return map[string]any{"status": "not_started", "say": "No sign-in is running. Call action=start."}, nil
	}
	msg := strings.TrimSpace(st.Error)
	if msg == "" {
		msg = "the sign-in failed"
	}
	return nil, errors.New(msg)
}
