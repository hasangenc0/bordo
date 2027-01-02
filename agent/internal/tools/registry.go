// Package tools implements the full Bordo MCP tool surface.
package tools

import "os"

// NewBordoToolRegistry creates and registers all Bordo MCP tools.
func NewBordoToolRegistry(cp *CPClient) *ToolRegistry {
	r := NewToolRegistry()
	cf := newCFClient(os.Getenv("CLOUDFLARE_API_TOKEN"))
	cf.stored = StoredCloudflareToken
	hc := newHCClient(os.Getenv("HCLOUD_TOKEN"))

	r.Register(PingTool())

	// Template catalog
	r.Register(templateListTool(cp))

	// Project tools
	r.Register(projectCreateTool(cp))
	r.Register(projectEnableBuildsTool(cp))
	r.Register(projectCreateRepoTool(cp))
	r.Register(projectListTool(cp))
	r.Register(projectGetTool(cp))
	r.Register(projectDeleteTool(cp))

	// Build tools
	r.Register(buildListTool(cp))
	r.Register(buildTriggerTool(cp))
	r.Register(buildStatusTool(cp))
	r.Register(buildLogsTool(cp))

	// Deploy / release tools
	r.Register(deployListTool(cp))
	r.Register(deployTool(cp))
	r.Register(deployStatusTool(cp))
	r.Register(deployGroupStatusTool(cp))
	r.Register(deployLogsTool(cp))
	r.Register(rollbackTool(cp))
	r.Register(deployWaitTool(cp))
	r.Register(appEndpointsTool(cp, cf))
	r.Register(appProbeTool(cp))
	r.Register(httpFetchTool())

	// Public hostnames through the platform's Cloudflare Tunnel
	r.Register(domainPublishTool(cp, cf))
	r.Register(domainUnpublishTool(cf))
	r.Register(domainListTool(cf))

	// Managed databases and object storage the apps use (credentials never reach the model)
	registerServiceTools(r, cp, cf)

	// Observe tools
	r.Register(metricsQueryTool(cp))
	r.Register(logsQueryTool(cp))

	// Code tools (workspace git: checkout, edit, diff, commit, PR)
	r.Code = NewCodeTools(cp, "")
	for _, t := range r.Code.Tools() {
		r.Register(t)
	}

	// Deploy-on-merge
	r.Register(autodeploySetTool(cp))
	r.Register(autodeployStatusTool(cp))
	r.Register(autodeployOffTool(cp))

	// Region / fleet tools
	r.Register(regionListTool(cp))
	r.Register(regionAddTool(cp, cf))
	r.Register(regionAddMachineTool(cp, cf, hc))
	r.Register(regionRemoveMachineTool(cf, hc))
	r.Register(regionSetHostTool(cp))
	r.Register(regionHealthTool(cp))
	r.Register(fleetOverviewTool(cp))
	r.Register(connectionsStatusTool(cp, cf, hc))
	r.Register(serviceConnectTool(cp))

	return r
}

func registerServiceTools(r *ToolRegistry, cp *CPClient, cf *cfClient) {
	s := newServices(cp, cf, newNeonClient(os.Getenv("NEON_API_KEY")), bordoHomeDir(), os.Getenv("BORDO_TOKEN"))
	r.Register(serviceProvisionTool(s))
	r.Register(serviceListTool(s))
	r.Register(serviceBindTool(s))
	r.Register(serviceDestroyTool(s))
}
