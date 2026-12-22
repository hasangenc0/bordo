package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// region_add_machine and region_remove_machine let the agent create and delete a deploy machine on the
// user's Hetzner account. They are approval-gated like domain_publish. The Hetzner token is the
// server's HCLOUD_TOKEN (the phone app stores it at setup); it never reaches the model.
//
// How a machine joins: its cloud-init runs install-node.sh, which redeems a single-use join token over
// HTTPS against the control plane. On a server made by the phone app bordod is not reachable from the
// internet (the tunnel only routes the agent hostname to the agent), so the tool first adds a second
// tunnel route for exactly the node-facing paths of the agent's own hostname:
//
//	{hostname: <agent host>, path: "^/fleet/(redeem|register|desired-state|status)$", service: "http://bordod:7401"}
//
// placed before the agent rule. Those four endpoints are the ones nodes and the in-cluster reconciler
// call; each is gated by a single-use join/register token or a region cluster token (see
// control-plane/internal/server/server.go). The admin API lives under /v1 and is not routed.

const (
	labelManagedBy = "managed-by"
	managedByApp   = "bordo-app"
	labelRegion    = "bordo-region"
	labelParent    = "bordo-parent"

	fleetRoutePath    = "^/fleet/(redeem|register|desired-state|status)$"
	fleetRouteService = "http://bordod:7401"
	agentServicePfx   = "http://bordo-agent:"

	installNodeURL = "https://raw.githubusercontent.com/hasangenc0/bordo/master/install-node.sh"

	// nodePortRange is Kubernetes' default NodePort range, where deployed apps listen on the machine.
	nodePortRange = "30000-32767"
)

var (
	regionNameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,28}[a-z0-9])?$`)
	// Hetzner server types and locations are short lowercase identifiers.
	hcIdentRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,30}$`)
	// A join token is URL-safe; this is checked before it is put in a shell command.
	joinTokenRE = regexp.MustCompile(`^[A-Za-z0-9._~-]{8,256}$`)
)

// parentLabel is the name the phone app gives the server it creates for an agent hostname
// (ServerSetupCoordinator.serverName(for:) in the iOS app). The phone's removal flow deletes children
// by this label, so the rule must stay identical: lowercase, every character that is not a letter or
// digit becomes "-", prefixed "bordo-", cut to 60 characters, then leading/trailing "-" trimmed.
func parentLabel(hostname string) string {
	var b []rune
	for _, r := range strings.ToLower(hostname) {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			b = append(b, r)
		} else {
			b = append(b, '-')
		}
	}
	s := []rune("bordo-" + string(b))
	if len(s) > 60 {
		s = s[:60]
	}
	return strings.Trim(string(s), "-")
}

func machineLabels(region, parent string) map[string]string {
	return map[string]string{labelManagedBy: managedByApp, labelRegion: region, labelParent: parent}
}

func machineSelector(region, parent string) string {
	return fmt.Sprintf("%s=%s,%s=%s,%s=%s", labelManagedBy, managedByApp, labelRegion, region, labelParent, parent)
}

// ownedBy re-checks the labels on something the API returned, so nothing is deleted on a selector bug.
func ownedBy(labels map[string]string, region, parent string) bool {
	return labels[labelManagedBy] == managedByApp && labels[labelRegion] == region && labels[labelParent] == parent
}

func machineName(parent, region string) string {
	n := parent + "-" + region
	if len(n) > 63 {
		n = n[:63]
	}
	return strings.Trim(n, "-")
}

// ---- Cloudflare: the agent's tunnel, its public hostname and the fleet route ----

func (r ingressRule) path() string { s, _ := r["path"].(string); return s }

// agentTunnel is the tunnel that routes the agent's public hostname, with its configuration.
type agentTunnel struct {
	account, tunnel string
	cfg             tunnelConfig
	rules           []ingressRule
	host            string // the agent's public hostname
}

// locateAgentTunnel finds the tunnel that routes the agent. With a known hostname it looks in that
// hostname's account; without one it takes the account of the first zone the token can see. It scans
// the account's tunnels for the one with a rule that sends the (given or any) hostname to bordo-agent,
// so it does not depend on the tunnel's name (the phone app names it after the server).
func (c *cfClient) locateAgentTunnel(ctx context.Context, host string) (*agentTunnel, error) {
	var account string
	if host != "" {
		z, err := c.zoneFor(ctx, host)
		if err != nil {
			return nil, err
		}
		account = z.Account.ID
	} else {
		var zones []cfZone
		if err := c.do(ctx, http.MethodGet, "/zones?per_page=50", nil, &zones); err != nil {
			return nil, err
		}
		if len(zones) == 0 {
			return nil, errors.New("no domains on this Cloudflare account")
		}
		account = zones[0].Account.ID
	}
	return c.agentTunnelIn(ctx, account, host)
}

// agentTunnelIn scans the account's tunnels for the one with a rule that sends host (or any
// hostname, when host is empty) to bordo-agent.
func (c *cfClient) agentTunnelIn(ctx context.Context, account, host string) (*agentTunnel, error) {
	var ts []struct {
		ID string `json:"id"`
	}
	if err := c.do(ctx, http.MethodGet, "/accounts/"+account+"/cfd_tunnel?is_deleted=false", nil, &ts); err != nil {
		return nil, err
	}
	for _, t := range ts {
		cfg, rules, err := c.getConfig(ctx, account, t.ID)
		if err != nil {
			continue
		}
		for _, r := range rules {
			if r.hostname() != "" && r.path() == "" && strings.HasPrefix(r.service(), agentServicePfx) &&
				(host == "" || strings.EqualFold(r.hostname(), host)) {
				return &agentTunnel{account: account, tunnel: t.ID, cfg: cfg, rules: rules, host: strings.ToLower(r.hostname())}, nil
			}
		}
	}
	return nil, errors.New("could not find the Cloudflare Tunnel route for the agent")
}

// publicHostname is the agent's public hostname: BORDO_PUBLIC_HOSTNAME when set, otherwise found from
// the tunnel's ingress rules (servers made before that setting existed).
func publicHostname(ctx context.Context, cf *cfClient) (string, error) {
	if h := strings.TrimSpace(os.Getenv("BORDO_PUBLIC_HOSTNAME")); h != "" {
		return validHostname(h)
	}
	if cf == nil || cf.token == "" {
		return "", errors.New("the agent's public hostname is unknown: BORDO_PUBLIC_HOSTNAME is not set on this server and the Cloudflare connection that could reveal it is missing. " +
			"Ask the user for the hostname (for example agent.example.com) and set BORDO_PUBLIC_HOSTNAME in the server's bordo.conf, then restart the agent")
	}
	t, err := cf.locateAgentTunnel(ctx, "")
	if err != nil {
		return "", fmt.Errorf("the agent's public hostname is unknown: BORDO_PUBLIC_HOSTNAME is not set and it could not be found from Cloudflare (%v). "+
			"Ask the user for the hostname and set BORDO_PUBLIC_HOSTNAME in the server's bordo.conf, then restart the agent", err)
	}
	return t.host, nil
}

// withFleetRule returns rules with the node-facing fleet route for host placed immediately before the
// host's agent rule (a rule earlier in the list wins). changed is false when it was already in place.
func withFleetRule(rules []ingressRule, host string) ([]ingressRule, bool) {
	want := ingressRule{"hostname": host, "path": fleetRoutePath, "service": fleetRouteService}
	isFleet := func(r ingressRule) bool {
		return strings.EqualFold(r.hostname(), host) && r.path() != "" && strings.HasPrefix(r.path(), "^/fleet/")
	}
	// Already exactly right and ahead of the agent rule?
	fleetAt, agentAt := -1, -1
	for i, r := range rules {
		switch {
		case isFleet(r) && fleetAt < 0:
			fleetAt = i
		case strings.EqualFold(r.hostname(), host) && r.path() == "" && agentAt < 0:
			agentAt = i
		}
	}
	if fleetAt >= 0 && rules[fleetAt].path() == fleetRoutePath && rules[fleetAt].service() == fleetRouteService &&
		(agentAt < 0 || fleetAt < agentAt) {
		return rules, false
	}
	var out []ingressRule
	for _, r := range rules {
		if isFleet(r) {
			continue // replaced below
		}
		out = append(out, r)
	}
	// Insert before the host's agent rule, else before the catch-all, else at the end.
	at := -1
	for i, r := range out {
		if strings.EqualFold(r.hostname(), host) && r.path() == "" {
			at = i
			break
		}
	}
	if at < 0 {
		for i, r := range out {
			if r.hostname() == "" {
				at = i
				break
			}
		}
	}
	if at < 0 {
		out = append(out, want)
		return out, true
	}
	out = append(out[:at], append([]ingressRule{want}, out[at:]...)...)
	return out, true
}

// ensureFleetRoute makes sure the tunnel routes the node-facing /fleet paths of host to bordod.
func (c *cfClient) ensureFleetRoute(ctx context.Context, host string) error {
	t, err := c.locateAgentTunnel(ctx, host)
	if err != nil {
		return err
	}
	rules, changed := withFleetRule(t.rules, host)
	if !changed {
		return nil
	}
	return c.putConfig(ctx, t.account, t.tunnel, t.cfg, rules)
}

// ---- Shared region logic ----

// registerRegion registers name (an existing region is kept) and mints a fresh single-use join token.
func registerRegion(ctx context.Context, cp *CPClient, name string) (existed bool, token, expires string, err error) {
	if _, e := cp.Post(ctx, "/v1/regions", map[string]any{"name": name}); e != nil {
		if !strings.Contains(e.Error(), " 409 ") {
			return false, "", "", fmt.Errorf("register region: %w", e)
		}
		existed = true
	}
	raw, e := cp.Post(ctx, "/v1/regions/"+name+"/join-tokens", map[string]any{})
	if e != nil {
		return existed, "", "", fmt.Errorf("mint join token: %w", e)
	}
	var tok struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
	}
	_ = json.Unmarshal(raw, &tok)
	return existed, tok.Token, tok.ExpiresAt, nil
}

func setRegionHost(ctx context.Context, cp *CPClient, name, host string) (any, error) {
	return cp.Post(ctx, "/v1/regions/"+name+"/public-host", map[string]any{"public_host": host})
}

func joinCommand(cpURL, token string) string {
	return "curl -fsSL " + installNodeURL + " | \\\n" +
		"  BORDO_CP_URL=" + cpURL + " \\\n" +
		"  BORDO_JOIN_TOKEN=" + token + " sh"
}

// nodeUserData is the cloud-init that joins the new machine to the fleet. The values are checked
// against strict patterns first, so nothing can break out of the quoting.
func nodeUserData(cpURL, token string) string {
	return "#cloud-config\nruncmd:\n  - |\n    curl -fsSL " + installNodeURL +
		" | BORDO_CP_URL='" + cpURL + "' BORDO_JOIN_TOKEN='" + token + "' sh\n"
}

// machineFirewallRules is the firewall for a deploy machine, and why it is this small:
//
//   - Outbound is left open (Hetzner allows all outbound when there is no "out" rule). The machine only
//     ever calls out: the control plane over HTTPS (redeem, register, desired-state, status), the
//     k3s/GitHub/registry downloads and the image registry.
//   - Nothing in the platform connects IN to a node: the reconciler pulls, there is no SSH (docs/guides/no-ssh.md),
//     and the control plane holds no route to the cluster API. So no port 22 and no 6443.
//   - The one inbound need is the app NodePort range, which the agent uses for app_probe and
//     http_fetch against http://<region host>:<nodePort> (app_endpoints). Tunnel routes
//     (domain_publish) only reach apps on the agent's own machine, so they do not need it here.
//     It is opened to the agent server's public IP only. If that IP cannot be found, no inbound rule
//     is added at all, which is safe: apps on this machine are then not reachable from outside until
//     the user asks for a public port.
func machineFirewallRules(agentIP string) []hcRule {
	rules := []hcRule{}
	if agentIP != "" {
		rules = append(rules, hcRule{Direction: "in", Protocol: "tcp", Port: nodePortRange, SourceIPs: []string{agentIP + "/32"}})
	}
	return rules
}

// parentServer finds the Hetzner server the phone app made for this agent, for its public IP.
func parentServer(ctx context.Context, hc *hcClient, parent string) *hcServer {
	s, err := hc.serverByName(ctx, parent)
	if err != nil || s == nil || s.Labels[labelManagedBy] != managedByApp || s.ip() == "" {
		return nil
	}
	return s
}

// pollEvery and pollFor bound how long region_add_machine waits to see the new server running.
var (
	pollEvery = 3 * time.Second
	pollFor   = 45 * time.Second
)

func waitRunning(ctx context.Context, hc *hcClient, s *hcServer) *hcServer {
	deadline := time.Now().Add(pollFor)
	for s.Status != "running" && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return s
		case <-time.After(pollEvery):
		}
		got, err := hc.getServer(ctx, s.ID)
		if err != nil || got == nil {
			return s
		}
		s = got
	}
	return s
}

func machineInfo(s *hcServer) map[string]any {
	return map[string]any{"server_id": s.ID, "name": s.Name, "ip": s.ip(), "status": s.Status,
		"location": s.Datacenter.Location.Name, "server_type": s.ServerType.Name}
}

const afterCreateNote = "The machine is booting. It installs k3s and joins on its own, which usually takes 3 to 6 minutes. " +
	"Call region_health for this region until its status is healthy, then deploy. The deploy tool will not work before then."

func regionAddMachineTool(cp *CPClient, cf *cfClient, hc *hcClient) *Tool {
	return &Tool{
		Name: "region_add_machine",
		Description: "Create a new deploy machine for a region on the user's Hetzner account and join it to the fleet, all by itself: " +
			"registers the region, opens the control plane's node route, creates a firewalled server whose first boot installs k3s and joins, " +
			"and records its IP. This costs money on the user's Hetzner account and asks the user to approve first, so say what it will create before calling it. " +
			"Calling it again for a region that already has a machine returns that machine instead of creating a second one. " +
			"Afterwards call region_health until the region is healthy, then deploy. " +
			"If the Hetzner token is not on the server it returns the manual join command for the user to run on a machine instead.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":        map[string]any{"type": "string", "description": "Region name, e.g. us-east (lowercase letters, digits and dashes)"},
				"location":    map[string]any{"type": "string", "description": "Hetzner location, default fsn1 (nbg1 and hel1 are tried if it has no capacity)"},
				"server_type": map[string]any{"type": "string", "description": "Hetzner server type, default cx23"},
			},
			"required": []string{"name"},
		},
		ApprovalSummary: func(p map[string]any) string {
			typ, loc := optStr(p, "server_type", defaultServerType), optStr(p, "location", defaultLocation)
			return fmt.Sprintf("Create a new server for region %s on your Hetzner account: type %s in %s (Ubuntu 24.04), with a firewall, "+
				"and join it to Bordo as a deploy target. This costs money on your Hetzner account for as long as the server exists, "+
				"and it adds a route on your Cloudflare Tunnel so the new machine can reach Bordo's control plane.", str(p, "name"), typ, loc)
		},
		CallFn: func(ctx context.Context, p map[string]any) (any, error) {
			name := str(p, "name")
			if !regionNameRE.MatchString(name) {
				return nil, errors.New("name must be lowercase letters, digits and dashes (for example us-east), at most 30 characters")
			}
			typ, loc := optStr(p, "server_type", defaultServerType), optStr(p, "location", defaultLocation)
			if !hcIdentRE.MatchString(typ) || !hcIdentRE.MatchString(loc) {
				return nil, errors.New("server_type and location must be Hetzner identifiers like cx23 and fsn1")
			}

			host, err := publicHostname(ctx, cf)
			if err != nil {
				return nil, err
			}
			if err := cf.ensureFleetRoute(ctx, host); err != nil {
				return nil, fmt.Errorf("could not open the control plane's node route on the Cloudflare Tunnel: %w", err)
			}
			cpURL := "https://" + host

			if !hc.configured() {
				existed, tok, exp, err := registerRegion(ctx, cp, name)
				if err != nil {
					return nil, err
				}
				return map[string]any{
					"created":            false,
					"hetzner_token":      "missing",
					"already_registered": existed,
					"region":             name,
					"expires_at":         exp,
					"join_command":       joinCommand(cpURL, tok),
					"instructions": "The Hetzner token is not on this server, so no machine was created. Tell the user that, and that they can add a machine " +
						"themselves: create any Ubuntu server and run join_command on it as root (the control plane address is already filled in). " +
						"The token is single-use and expires soon; call this tool again for a fresh one. Then call region_health until the region is healthy.",
				}, nil
			}

			parent := parentLabel(host)
			selector := machineSelector(name, parent)

			// Idempotent: a machine already labelled for this region is returned, not duplicated.
			if have, err := hc.listServers(ctx, selector); err != nil {
				return nil, err
			} else if len(have) > 0 {
				s := have[0]
				out := machineInfo(&s)
				out["created"] = false
				out["region"] = name
				out["note"] = "This region already has a machine, so no second one was created. " + afterCreateNote
				if s.ip() != "" {
					if _, err := setRegionHost(ctx, cp, name, s.ip()); err != nil {
						out["warning"] = "could not record the machine's address: " + err.Error()
					}
				}
				return out, nil
			}

			existed, tok, _, err := registerRegion(ctx, cp, name)
			if err != nil {
				return nil, err
			}
			if !joinTokenRE.MatchString(tok) {
				return nil, errors.New("the control plane returned a join token in an unexpected format")
			}

			labels := machineLabels(name, parent)
			agentIP := ""
			if ps := parentServer(ctx, hc, parent); ps != nil {
				agentIP = ps.ip()
			}
			fwID, fwCreated, err := ensureFirewall(ctx, hc, name, parent, labels, machineFirewallRules(agentIP))
			if err != nil {
				return nil, fmt.Errorf("create firewall: %w", err)
			}
			srv, usedLoc, err := hc.createServerFallback(ctx, hcCreateServer{
				Name: machineName(parent, name), ServerType: typ, Image: defaultImage, Location: loc,
				UserData: nodeUserData(cpURL, tok), Labels: labels, Firewalls: []int64{fwID},
			})
			if err != nil {
				if fwCreated { // do not leave an orphaned firewall behind
					_ = hc.deleteFirewall(ctx, fwID)
				}
				return nil, fmt.Errorf("create server: %w", err)
			}
			srv = waitRunning(ctx, hc, srv)

			out := machineInfo(srv)
			out["created"] = true
			out["region"] = name
			out["already_registered"] = existed
			out["location"] = usedLoc
			out["firewall_id"] = fwID
			out["inbound"] = inboundNote(agentIP)
			if srv.ip() != "" {
				if _, err := setRegionHost(ctx, cp, name, srv.ip()); err != nil {
					out["warning"] = "the machine was created but its address could not be recorded: " + err.Error() + ". Call region_set_host with host " + srv.ip()
				}
			}
			out["note"] = afterCreateNote
			return out, nil
		},
	}
}

func inboundNote(agentIP string) string {
	if agentIP == "" {
		return "No inbound ports are open (the agent server's address could not be found). Apps on this machine are not reachable from outside."
	}
	return "Only TCP " + nodePortRange + " (app ports) from the agent server " + agentIP + " is open inbound. No SSH."
}

// ensureFirewall reuses a firewall already labelled for the region, or creates one.
func ensureFirewall(ctx context.Context, hc *hcClient, region, parent string, labels map[string]string, rules []hcRule) (id int64, created bool, err error) {
	have, err := hc.listFirewalls(ctx, machineSelector(region, parent))
	if err != nil {
		return 0, false, err
	}
	if len(have) > 0 {
		return have[0].ID, false, nil
	}
	fw, err := hc.createFirewall(ctx, machineName(parent, region)+"-fw", rules, labels)
	if err != nil {
		return 0, false, err
	}
	return fw.ID, true, nil
}

func regionRemoveMachineTool(cf *cfClient, hc *hcClient) *Tool {
	return &Tool{
		Name: "region_remove_machine",
		Description: "Delete the machine(s) and firewall that region_add_machine (or the phone app) created for a region, found by their Bordo labels. " +
			"Nothing without those labels is ever deleted. Everything on the machine is lost and apps running in that region go down. Asks the user to approve. " +
			"The region record stays registered in Bordo (it will show as unreachable).",
		Schema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"name": map[string]any{"type": "string", "description": "Region name"}},
			"required":   []string{"name"},
		},
		ApprovalSummary: func(p map[string]any) string {
			return fmt.Sprintf("Delete the server and firewall of region %s from your Hetzner account. Everything on that machine is lost and apps running in this region go down. This cannot be undone.", str(p, "name"))
		},
		CallFn: func(ctx context.Context, p map[string]any) (any, error) {
			name := str(p, "name")
			if !regionNameRE.MatchString(name) {
				return nil, errors.New("name must be a region name like us-east")
			}
			if !hc.configured() {
				return nil, errors.New(hcloudMissingToken)
			}
			host, err := publicHostname(ctx, cf)
			if err != nil {
				return nil, err
			}
			parent := parentLabel(host)
			selector := machineSelector(name, parent)
			servers, err := hc.listServers(ctx, selector)
			if err != nil {
				return nil, err
			}
			fws, err := hc.listFirewalls(ctx, selector)
			if err != nil {
				return nil, err
			}
			var delServers []int64
			for _, s := range servers {
				if ownedBy(s.Labels, name, parent) {
					delServers = append(delServers, s.ID)
				}
			}
			var delFWs []int64
			for _, f := range fws {
				if ownedBy(f.Labels, name, parent) {
					delFWs = append(delFWs, f.ID)
				}
			}
			if len(delServers) == 0 && len(delFWs) == 0 {
				return nil, fmt.Errorf("no machine labelled for region %s was found on this Hetzner account, so nothing was deleted", name)
			}
			for _, id := range delServers {
				if err := hc.deleteServer(ctx, id); err != nil {
					return nil, fmt.Errorf("delete server: %w", err)
				}
			}
			for _, id := range delFWs {
				if err := hc.deleteFirewall(ctx, id); err != nil {
					return nil, fmt.Errorf("the server was deleted but its firewall was not: %w", err)
				}
			}
			return map[string]any{"region": name, "servers_deleted": len(delServers), "firewalls_deleted": len(delFWs),
				"note": "The machine is gone. The region is still registered in Bordo and will show as unreachable."}, nil
		},
	}
}

func optStr(p map[string]any, k, def string) string {
	if s := strings.TrimSpace(str(p, k)); s != "" {
		return strings.ToLower(s)
	}
	return def
}
