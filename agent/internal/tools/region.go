package tools

import (
	"context"
	"fmt"
)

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

func regionAddTool(cp *CPClient) *Tool {
	return &Tool{
		Name: "region_add",
		Description: "Register a new deploy target (region) and mint a one-time join token. " +
			"If the region already exists, it is kept and a fresh token is minted for it (use this when a token expired). " +
			"Returns a command the user runs ON the target machine to join the fleet — " +
			"it installs k3s and connects outbound (no SSH key is ever needed or stored). " +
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
			tok := struct{ Token, ExpiresAt string }{token, expires}
			joinCmd := "curl -fsSL https://raw.githubusercontent.com/hasangenc0/bordo/master/install-node.sh | \\\n" +
				"  BORDO_CP_URL=<control-plane-url-reachable-from-the-machine> \\\n" +
				"  BORDO_JOIN_TOKEN=" + tok.Token + " sh"
			return map[string]any{
				"already_registered": existed,
				"region":             name,
				"expires_at":         tok.ExpiresAt,
				"join_command":       joinCmd,
				"instructions": "Tell the user to run join_command ON the target machine. " +
					"Replace <control-plane-url-reachable-from-the-machine> with the Bordo " +
					"server's address (e.g. http://<server-ip>:7401). The token is single-use " +
					"and expires soon; call region_add again to mint another if needed. Use this for a NEW machine, " +
					"or when the reconciler logs say 'invalid cluster token'. Do not offer it as the fix for an " +
					"unreachable region without checking region_health's disk and hint first.",
			}, nil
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
