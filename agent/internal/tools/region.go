package tools

import (
	"context"
	"fmt"
)

// joinControlPlaneURL is the address a joining machine uses to reach the control plane, and it opens the
// tunnel route the join needs. cpURL is empty only when no public hostname can be found; warning says what
// could not be done (the route could not be verified, or the hostname is unknown).
func joinControlPlaneURL(ctx context.Context, cf *cfClient) (cpURL, warning string) {
	host, err := publicHostname(ctx, cf)
	if err != nil {
		return "", err.Error()
	}
	cpURL = "https://" + host
	if cf == nil || cf.token == "" {
		return cpURL, "The Cloudflare connection is missing, so the control plane's node route on the tunnel could not be checked. If the join fails with 'unauthorized', that route (^/fleet/ to http://bordod:7401) is missing."
	}
	if err := cf.ensureFleetRoute(ctx, host); err != nil {
		return cpURL, "The control plane's node route on the Cloudflare Tunnel could not be verified (" + err.Error() + "). If the join fails with 'unauthorized', that route (^/fleet/ to http://bordod:7401) is missing."
	}
	return cpURL, ""
}

func regionListTool(cp *CPClient) *Tool {
	return &Tool{
		Name:        "region_list",
		Description: "List all registered fleet regions with their status",
		Schema: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
		CallFn: func(ctx context.Context, _ map[string]any) (any, error) {
			return cp.Get(ctx, "/v1/regions")
		},
	}
}

func regionAddTool(cp *CPClient, cf *cfClient) *Tool {
	return &Tool{
		Name: "region_add",
		Description: "Register a new deploy target (region) and mint a one-time join token. " +
			"If the region already exists, it is kept and a fresh token is minted for it (use this when a token expired). " +
			"Returns a complete command (the control plane address is already filled in) that the user runs ON the target machine's own shell to join the fleet — " +
			"it installs k3s and connects outbound (no SSH key is ever needed or stored). " +
			"It must never be run in the agent's sandbox (code_exec): the sandbox is a container, not the machine, and the script refuses to run there. " +
			"It also opens the control plane's node route on the Cloudflare Tunnel when it is missing. " +
			"Prefer region_add_machine, which creates the machine itself; use this only when the Hetzner token is missing or the user brings their own machine. There is no SSH-bootstrap path.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string", "description": "Region name, e.g. us-east"},
			},
			"required": []string{"name"},
		},
		CallFn: func(ctx context.Context, params map[string]any) (any, error) {
			name, ok := params["name"].(string)
			if !ok || name == "" {
				return nil, fmt.Errorf("name is required")
			}
			// A region that already exists (e.g. the first join token expired) is not an
			// error: a fresh token is minted for it.
			existed, token, expires, err := registerRegion(ctx, cp, name)
			if err != nil {
				return nil, err
			}
			out := map[string]any{
				"already_registered": existed,
				"region":             name,
				"expires_at":         expires,
			}
			cpURL, warning := joinControlPlaneURL(ctx, cf)
			if cpURL == "" {
				out["warning"] = warning
				out["join_token"] = token
				out["instructions"] = "No join command could be built because the agent's public hostname is unknown. " + warning +
					" Once the hostname is known, call region_add again for a complete command; a new token is minted each time."
				return out, nil
			}
			out["join_command"] = joinCommand(cpURL, token)
			if warning != "" {
				out["warning"] = warning
			}
			out["instructions"] = "Tell the user to run join_command in the shell of the TARGET machine, as root (the control plane address is already filled in; do not ask the user to edit it). " +
				"Never run it yourself with code_exec or any other tool: that runs inside the agent's sandbox container, not on the machine, and the script refuses to run in a container. " +
				"If the target is the server Bordo itself runs on, the user must run it in that server's own shell (Hetzner console or SSH), not in the chat. " +
				"The token is single-use and expires soon (expires_at); call region_add again to mint another if needed. Use this for a NEW machine, " +
				"or when the reconciler logs say 'invalid cluster token'. Do not offer it as the fix for an " +
				"unreachable region without checking region_health's disk and hint first. Afterwards call region_health until the region is healthy."
			return out, nil
		},
	}
}

func regionHealthTool(cp *CPClient) *Tool {
	return &Tool{
		Name:        "region_health",
		Description: "Get a region's health: its status, the nodes reporting in, the machine's disk usage (disk: used_percent, free_bytes, level, reported_at) and, when the region is unreachable, a hint with the likely causes. Check this first when a region is unreachable or a deploy is stuck.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string", "description": "Region name"},
			},
			"required": []string{"name"},
		},
		CallFn: func(ctx context.Context, params map[string]any) (any, error) {
			name, ok := params["name"].(string)
			if !ok || name == "" {
				return nil, fmt.Errorf("name is required")
			}
			return cp.Get(ctx, "/v1/regions/"+name+"/health")
		},
	}
}

func fleetOverviewTool(cp *CPClient) *Tool {
	return &Tool{
		Name:        "fleet_overview",
		Description: "Get a fleet-wide overview: all regions with their status, disk usage, unreachable hint and latest deployed services, plus platform_disk (the disk of the machine Bordo itself runs on)",
		Schema: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
		CallFn: func(ctx context.Context, _ map[string]any) (any, error) {
			return cp.Get(ctx, "/v1/fleet")
		},
	}
}

func regionSetHostTool(cp *CPClient) *Tool {
	return &Tool{
		Name: "region_set_host",
		Description: "Record the public IP or DNS name of a region's machine so app_endpoints can return full NodePort URLs. " +
			"Use when the user tells you the machine's address. Pass an empty host to clear it.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string", "description": "Region name, e.g. eu-central"},
				"host": map[string]any{"type": "string", "description": "IP address or hostname only (no scheme, port or path)"},
			},
			"required": []string{"name", "host"},
		},
		CallFn: func(ctx context.Context, params map[string]any) (any, error) {
			name, _ := params["name"].(string)
			host, _ := params["host"].(string)
			if name == "" {
				return nil, fmt.Errorf("name is required")
			}
			return setRegionHost(ctx, cp, name, host)
		},
	}
}
