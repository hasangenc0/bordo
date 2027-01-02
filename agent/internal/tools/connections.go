package tools

import (
	"context"
	"encoding/json"
	"os"
	"strings"
)

// connections_status tells the model what the platform is connected to, so it checks instead of
// guessing: a model that was asked to "use Hetzner" asked the user whether a token existed, and one
// asked to publish a domain claimed Cloudflare was connected when it was not. It reports only whether
// each connection exists, never a value.
func connectionsStatusTool(cp *CPClient, cf *cfClient, hc *hcClient) *Tool {
	return &Tool{
		Name: "connections_status",
		Description: "Which outside services this Bordo server is connected to: GitHub, Cloudflare (domains and the tunnel), Hetzner (creating machines), " +
			"the public hostname and which regions exist. Read-only, shows no secrets. Call it before you say a service is or is not connected, " +
			"and before asking the user whether a token exists. Never infer these from your sandbox: its network, IP addresses and files are not the server's.",
		Schema: map[string]any{"type": "object", "properties": map[string]any{}},
		CallFn: func(ctx context.Context, _ map[string]any) (any, error) {
			out := map[string]any{
				"cloudflare": map[string]any{"connected": cf.connected(), "source": CloudflareSource(),
					"enables": "domain_publish, domain_list, region_add_machine's node route"},
				"hetzner": map[string]any{"connected": hc != nil && hc.configured(),
					"enables": "region_add_machine, region_remove_machine"},
				"public_hostname": strings.TrimSpace(os.Getenv("BORDO_PUBLIC_HOSTNAME")),
			}
			if raw, err := cp.Get(ctx, "/v1/setup/status"); err == nil {
				var st struct {
					GithubConnected bool `json:"github_connected"`
				}
				if json.Unmarshal(raw, &st) == nil {
					out["github"] = map[string]any{"connected": st.GithubConnected, "fix": "call service_connect (service=github, action=start) and give the user the link and code"}
				}
			}
			if raw, err := cp.Get(ctx, "/v1/regions"); err == nil {
				var rs []struct {
					Name   string `json:"name"`
					Status string `json:"status"`
				}
				if json.Unmarshal(raw, &rs) == nil {
					out["regions"] = rs
				}
			}
			return out, nil
		},
	}
}
