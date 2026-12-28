package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// The domain tools publish an app Bordo deployed on a public hostname through the Cloudflare Tunnel
// the platform already runs: a tunnel route plus a proxied DNS record, so the server's IP and the
// app's NodePort never become public. The Cloudflare API token stays in this process; the model only
// sees the tool's results. Publishing and unpublishing ask the user first.

const (
	cfAPIBase        = "https://api.cloudflare.com/client/v4"
	cfManagedComment = "managed by bordo"
	// appOrigin is where the tunnel connector (a container) reaches apps on the same machine.
	appOriginPrefix = "http://host.docker.internal:"
	cfMissingToken  = "Cloudflare is not connected to this server yet. Tell the user to open the Bordo app, go to this server's settings and tap " +
		"Reconnect Cloudflare (it uses their Cloudflare login, nothing to copy). Without the app: create an API token at dash.cloudflare.com/profile/api-tokens " +
		"with Account > Cloudflare Tunnel > Edit, Zone > DNS > Edit and Zone > Zone > Read, then run: bordo secrets set CLOUDFLARE_API_TOKEN"
)

var hostnameRE = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)

// cfClient is a minimal Cloudflare API client.
type cfClient struct {
	base  string
	token string
	hc    *http.Client
	// stored, when set, supplies a token the phone app sent to this server (see StoreCloudflareToken).
	// It wins over token so "Reconnect Cloudflare" fixes a missing or broken environment token.
	stored func() string
}

// tok is the token to use now: the one the phone sent, else the one from the environment.
func (c *cfClient) tok() string {
	if c == nil {
		return ""
	}
	if c.stored != nil {
		if t := c.stored(); t != "" {
			return t
		}
	}
	return c.token
}

// connected reports whether any Cloudflare token is available. Nil-safe.
func (c *cfClient) connected() bool { return c.tok() != "" }

func newCFClient(token string) *cfClient {
	return &cfClient{base: cfAPIBase, token: token, hc: &http.Client{Timeout: 20 * time.Second}}
}

// do calls the Cloudflare API and decodes the "result" field into out (when non-nil).
func (c *cfClient) do(ctx context.Context, method, path string, body, out any) error {
	token := c.tok()
	if token == "" {
		return errors.New(cfMissingToken)
	}
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("could not reach Cloudflare: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var env struct {
		Success bool `json:"success"`
		Errors  []struct {
			Message string `json:"message"`
		} `json:"errors"`
		Result json.RawMessage `json:"result"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return fmt.Errorf("Cloudflare answered %d with something unexpected", resp.StatusCode)
	}
	if !env.Success {
		msg := "request failed"
		if len(env.Errors) > 0 {
			msg = env.Errors[0].Message
		}
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
			msg += " (the API token may be missing a permission for this action; see the token instructions in the Cloudflare connection message)"
		}
		return fmt.Errorf("Cloudflare: %s", msg)
	}
	if out != nil && len(env.Result) > 0 {
		return json.Unmarshal(env.Result, out)
	}
	return nil
}

type cfZone struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Account struct {
		ID string `json:"id"`
	} `json:"account"`
}

// zoneFor finds the zone that owns hostname by trying its parent domains, longest first.
func (c *cfClient) zoneFor(ctx context.Context, hostname string) (*cfZone, error) {
	labels := strings.Split(hostname, ".")
	for i := 0; i <= len(labels)-2; i++ {
		name := strings.Join(labels[i:], ".")
		var zones []cfZone
		if err := c.do(ctx, http.MethodGet, "/zones?name="+url.QueryEscape(name), nil, &zones); err != nil {
			return nil, err
		}
		if len(zones) > 0 {
			return &zones[0], nil
		}
	}
	return nil, fmt.Errorf("%s is not on this Cloudflare account: add the domain to Cloudflare first (or use a domain that is)", hostname)
}

// tunnelID finds the platform's tunnel: by BORDO_TUNNEL_NAME when set, otherwise the tunnel that
// routes the agent (servers made from the phone app name their tunnel after the server, so the
// default name "bordo" would not exist), and finally one named "bordo".
func (c *cfClient) tunnelID(ctx context.Context, account string) (string, error) {
	name := os.Getenv("BORDO_TUNNEL_NAME")
	if name == "" {
		if t, err := c.agentTunnelIn(ctx, account, ""); err == nil {
			return t.tunnel, nil
		}
		name = "bordo"
	}
	var ts []struct {
		ID string `json:"id"`
	}
	if err := c.do(ctx, http.MethodGet, "/accounts/"+account+"/cfd_tunnel?is_deleted=false&name="+url.QueryEscape(name), nil, &ts); err != nil {
		return "", err
	}
	if len(ts) == 0 {
		return "", fmt.Errorf("no Cloudflare Tunnel named %q on this account", name)
	}
	return ts[0].ID, nil
}

type ingressRule map[string]any

func (r ingressRule) hostname() string { s, _ := r["hostname"].(string); return s }
func (r ingressRule) service() string  { s, _ := r["service"].(string); return s }

// tunnelConfig is the tunnel's remote configuration. Fields other than ingress are kept as they were.
type tunnelConfig map[string]any

func (c *cfClient) getConfig(ctx context.Context, account, tunnel string) (tunnelConfig, []ingressRule, error) {
	var res struct {
		Config tunnelConfig `json:"config"`
	}
	if err := c.do(ctx, http.MethodGet, "/accounts/"+account+"/cfd_tunnel/"+tunnel+"/configurations", nil, &res); err != nil {
		return nil, nil, err
	}
	if res.Config == nil {
		res.Config = tunnelConfig{}
	}
	var rules []ingressRule
	if raw, ok := res.Config["ingress"]; ok {
		b, _ := json.Marshal(raw)
		if err := json.Unmarshal(b, &rules); err != nil {
			return nil, nil, err
		}
	}
	return res.Config, rules, nil
}

func (c *cfClient) putConfig(ctx context.Context, account, tunnel string, cfg tunnelConfig, rules []ingressRule) error {
	cfg["ingress"] = rules
	return c.do(ctx, http.MethodPut, "/accounts/"+account+"/cfd_tunnel/"+tunnel+"/configurations", map[string]any{"config": cfg}, nil)
}

// withRule returns rules with host routed to service: an existing app rule is replaced, a new one goes
// before the catch-all (the rule without a hostname, which must stay last). Routes that do not point
// at an app (the console, the API) are never touched.
func withRule(rules []ingressRule, host, service string) ([]ingressRule, error) {
	rule := ingressRule{"hostname": host, "service": service}
	var out []ingressRule
	placed := false
	for _, r := range rules {
		if r.hostname() == host {
			if !strings.HasPrefix(r.service(), appOriginPrefix) {
				return nil, fmt.Errorf("%s is already used by a Bordo service, not an app: pick another hostname", host)
			}
			out = append(out, rule)
			placed = true
			continue
		}
		if r.hostname() == "" && !placed { // the catch-all
			out = append(out, rule)
			placed = true
		}
		out = append(out, r)
	}
	if !placed {
		out = append(out, rule, ingressRule{"service": "http_status:404"})
	}
	return out, nil
}

// withoutRule drops an app rule; it refuses to drop anything that is not an app route.
func withoutRule(rules []ingressRule, host string) ([]ingressRule, bool, error) {
	var out []ingressRule
	found := false
	for _, r := range rules {
		if r.hostname() == host {
			if !strings.HasPrefix(r.service(), appOriginPrefix) {
				return nil, false, fmt.Errorf("%s is a Bordo service, not an app: it cannot be unpublished here", host)
			}
			found = true
			continue
		}
		out = append(out, r)
	}
	return out, found, nil
}

type cfDNSRecord struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	Comment string `json:"comment"`
}

func (c *cfClient) dnsRecords(ctx context.Context, zone, host string) ([]cfDNSRecord, error) {
	var recs []cfDNSRecord
	err := c.do(ctx, http.MethodGet, "/zones/"+zone+"/dns_records?name="+url.QueryEscape(host), nil, &recs)
	return recs, err
}

// ensureDNS points host at the tunnel with a proxied CNAME. It never overwrites a record it did not
// make: an existing record for the name is left alone and reported.
func (c *cfClient) ensureDNS(ctx context.Context, zone, host, tunnel string) (created bool, err error) {
	target := tunnel + ".cfargotunnel.com"
	recs, err := c.dnsRecords(ctx, zone, host)
	if err != nil {
		return false, err
	}
	if len(recs) > 0 {
		if recs[0].Type == "CNAME" && recs[0].Content == target {
			return false, nil // already pointing at the tunnel
		}
		return false, fmt.Errorf("%s already has a DNS record (%s %s) that Bordo did not create: remove it first or pick another hostname", host, recs[0].Type, recs[0].Content)
	}
	err = c.do(ctx, http.MethodPost, "/zones/"+zone+"/dns_records", map[string]any{
		"type": "CNAME", "name": host, "content": target, "proxied": true, "comment": cfManagedComment,
	}, nil)
	return err == nil, err
}

func validHostname(h string) (string, error) {
	h = strings.ToLower(strings.TrimSpace(h))
	if !hostnameRE.MatchString(h) {
		return "", fmt.Errorf("%q is not a valid hostname (use something like app.example.com)", h)
	}
	return h, nil
}

func domainPublishTool(cp *CPClient, cf *cfClient) *Tool {
	return &Tool{
		Name: "domain_publish",
		Description: "Publish a deployed app on a public https hostname (for example app.example.com) through Cloudflare: " +
			"adds a route on the platform's Cloudflare Tunnel and a proxied DNS record. The server's IP and the app's port stay hidden, " +
			"and the TLS certificate is automatic. The domain must already be on the user's Cloudflare account. " +
			"The app must run in the region whose server also runs the tunnel (the default setup). " +
			"Run app_endpoints first for the region and node_port. Asks the user to approve. Afterwards verify with http_fetch on the new https URL " +
			"(a brand-new name can take a minute to resolve).",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"hostname":  map[string]any{"type": "string", "description": "Public hostname, e.g. app.example.com"},
				"region":    map[string]any{"type": "string", "description": "Region the app runs in"},
				"node_port": map[string]any{"type": "integer", "description": "The app's NodePort from app_endpoints (optional when the region has exactly one)"},
			},
			"required": []string{"hostname", "region"},
		},
		ApprovalSummary: func(p map[string]any) string {
			h, _ := p["hostname"].(string)
			r, _ := p["region"].(string)
			return fmt.Sprintf("Publish the app in region %s at https://%s. This creates a DNS record and a Cloudflare Tunnel route, and anyone on the internet will be able to open it.", r, h)
		},
		CallFn: func(ctx context.Context, p map[string]any) (any, error) {
			host, err := validHostname(str(p, "hostname"))
			if err != nil {
				return nil, err
			}
			region := str(p, "region")
			if region == "" {
				return nil, errors.New("region is required")
			}
			port := 0
			if f, ok := p["node_port"].(float64); ok {
				port = int(f)
			}
			raw, err := cp.Get(ctx, "/v1/fleet/workloads?region="+url.QueryEscape(region))
			if err != nil {
				return nil, err
			}
			_, port, err = reportedEndpoint(raw, region, port)
			if err != nil {
				return nil, err
			}
			zone, err := cf.zoneFor(ctx, host)
			if err != nil {
				return nil, err
			}
			tunnel, err := cf.tunnelID(ctx, zone.Account.ID)
			if err != nil {
				return nil, err
			}
			cfg, rules, err := cf.getConfig(ctx, zone.Account.ID, tunnel)
			if err != nil {
				return nil, err
			}
			rules, err = withRule(rules, host, fmt.Sprintf("%s%d", appOriginPrefix, port))
			if err != nil {
				return nil, err
			}
			// DNS first: it fails cleanly on a name clash before any route is changed.
			created, err := cf.ensureDNS(ctx, zone.ID, host, tunnel)
			if err != nil {
				return nil, err
			}
			if err := cf.putConfig(ctx, zone.Account.ID, tunnel, cfg, rules); err != nil {
				return nil, err
			}
			return map[string]any{
				"url":         "https://" + host,
				"hostname":    host,
				"region":      region,
				"node_port":   port,
				"dns_created": created,
				"note":        "Live within about a minute. Verify with http_fetch on the url.",
			}, nil
		},
	}
}

func domainUnpublishTool(cf *cfClient) *Tool {
	return &Tool{
		Name:        "domain_unpublish",
		Description: "Take an app off its public hostname: removes the Cloudflare Tunnel route and the DNS record Bordo created for it. Only works on app hostnames published with domain_publish. Asks the user to approve.",
		Schema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"hostname": map[string]any{"type": "string"}},
			"required":   []string{"hostname"},
		},
		ApprovalSummary: func(p map[string]any) string {
			return fmt.Sprintf("Take https://%s offline: remove its Cloudflare Tunnel route and DNS record.", str(p, "hostname"))
		},
		CallFn: func(ctx context.Context, p map[string]any) (any, error) {
			host, err := validHostname(str(p, "hostname"))
			if err != nil {
				return nil, err
			}
			zone, err := cf.zoneFor(ctx, host)
			if err != nil {
				return nil, err
			}
			tunnel, err := cf.tunnelID(ctx, zone.Account.ID)
			if err != nil {
				return nil, err
			}
			cfg, rules, err := cf.getConfig(ctx, zone.Account.ID, tunnel)
			if err != nil {
				return nil, err
			}
			rules, found, err := withoutRule(rules, host)
			if err != nil {
				return nil, err
			}
			if found {
				if err := cf.putConfig(ctx, zone.Account.ID, tunnel, cfg, rules); err != nil {
					return nil, err
				}
			}
			removedDNS := false
			recs, err := cf.dnsRecords(ctx, zone.ID, host)
			if err != nil {
				return nil, err
			}
			for _, r := range recs {
				// Only the record Bordo made: a CNAME to this tunnel.
				if r.Type == "CNAME" && r.Content == tunnel+".cfargotunnel.com" {
					if err := cf.do(ctx, http.MethodDelete, "/zones/"+zone.ID+"/dns_records/"+r.ID, nil, nil); err != nil {
						return nil, err
					}
					removedDNS = true
				}
			}
			if !found && !removedDNS {
				return nil, fmt.Errorf("%s is not published by Bordo", host)
			}
			return map[string]any{"hostname": host, "route_removed": found, "dns_removed": removedDNS}, nil
		},
	}
}

func domainListTool(cf *cfClient) *Tool {
	return &Tool{
		Name:        "domain_list",
		Description: "List the public hostnames Bordo serves through its Cloudflare Tunnel, and whether each is an app or a Bordo service. Needs the Cloudflare connection (a Cloudflare API token).",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"zone": map[string]any{"type": "string", "description": "A domain on the account (e.g. example.com), used to find the account"},
			},
			"required": []string{"zone"},
		},
		CallFn: func(ctx context.Context, p map[string]any) (any, error) {
			zone, err := cf.zoneFor(ctx, str(p, "zone"))
			if err != nil {
				return nil, err
			}
			tunnel, err := cf.tunnelID(ctx, zone.Account.ID)
			if err != nil {
				return nil, err
			}
			_, rules, err := cf.getConfig(ctx, zone.Account.ID, tunnel)
			if err != nil {
				return nil, err
			}
			var out []map[string]string
			for _, r := range rules {
				if r.hostname() == "" {
					continue
				}
				kind := "bordo-service"
				if strings.HasPrefix(r.service(), appOriginPrefix) {
					kind = "app"
				}
				out = append(out, map[string]string{"hostname": r.hostname(), "kind": kind, "origin": r.service()})
			}
			return map[string]any{"hostnames": out}, nil
		},
	}
}

// publishedApps maps each app NodePort to the public hostnames the tunnel serves it on. It finds the
// account from the zones the token can see, so it needs no extra setting.
func (c *cfClient) publishedApps(ctx context.Context) (map[int][]string, error) {
	var zones []cfZone
	if err := c.do(ctx, http.MethodGet, "/zones?per_page=50", nil, &zones); err != nil {
		return nil, err
	}
	if len(zones) == 0 {
		return nil, errors.New("no domains on this Cloudflare account")
	}
	account := zones[0].Account.ID
	tunnel, err := c.tunnelID(ctx, account)
	if err != nil {
		return nil, err
	}
	_, rules, err := c.getConfig(ctx, account, tunnel)
	if err != nil {
		return nil, err
	}
	out := map[int][]string{}
	for _, r := range rules {
		if r.hostname() == "" || !strings.HasPrefix(r.service(), appOriginPrefix) {
			continue
		}
		var port int
		if _, err := fmt.Sscanf(strings.TrimPrefix(r.service(), appOriginPrefix), "%d", &port); err == nil && port > 0 {
			out[port] = append(out[port], r.hostname())
		}
	}
	return out, nil
}

// withPublicURLs adds "public_urls" to an app_endpoints response when Cloudflare is connected. It is
// best effort: without a token, or when Cloudflare does not answer, the response is returned as is.
func withPublicURLs(ctx context.Context, raw json.RawMessage, cf *cfClient) any {
	if !cf.connected() {
		return raw
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	apps, err := cf.publishedApps(ctx)
	if err != nil || len(apps) == 0 {
		return raw
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return raw
	}
	var urls []map[string]any
	for port, hosts := range apps {
		for _, h := range hosts {
			urls = append(urls, map[string]any{"url": "https://" + h, "node_port": port})
		}
	}
	m["public_urls"] = urls
	return m
}
