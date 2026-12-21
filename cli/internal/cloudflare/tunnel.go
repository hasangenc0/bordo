package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// TunnelSpec describes the tunnel a server needs.
type TunnelSpec struct {
	Name      string // tunnel name; an existing non-deleted tunnel with this name is reused
	Hostname  string // public hostname routed through the tunnel
	Service   string // origin the connector forwards to, e.g. http://localhost:8080
	AccountID string // optional; taken from the hostname's zone when empty
}

// TunnelResult is what a provider hands back after EnsureTunnel.
type TunnelResult struct {
	AccountID      string
	TunnelID       string
	ConnectorToken string // secret: redacted by String and %v
	Hostname       string
	ZoneID         string

	// Created is true when this call created the tunnel (it is then removed on rollback).
	Created bool
}

const redacted = "[redacted]"

// String redacts the connector token so a result is safe to log or print.
func (r TunnelResult) String() string {
	tok := ""
	if r.ConnectorToken != "" {
		tok = redacted
	}
	return fmt.Sprintf("TunnelResult{AccountID:%s TunnelID:%s ConnectorToken:%s Hostname:%s ZoneID:%s}",
		r.AccountID, r.TunnelID, tok, r.Hostname, r.ZoneID)
}

// GoString redacts for %#v.
func (r TunnelResult) GoString() string { return r.String() }

// TunnelProvider is the seam between the CLI and wherever tunnels come from: the user's own
// Cloudflare account (*Client) today, a Bordo-hosted service later.
type TunnelProvider interface {
	EnsureTunnel(ctx context.Context, spec TunnelSpec) (TunnelResult, error)
	DeleteTunnel(ctx context.Context, res TunnelResult) error
}

var _ TunnelProvider = (*Client)(nil)

// ErrForeignDNSRecord means the hostname already has a DNS record Bordo did not create.
var ErrForeignDNSRecord = errors.New("cloudflare: hostname already has a DNS record that Bordo did not create")

type tunnelObj struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	DeletedAt string `json:"deleted_at"`
}

type dnsRecord struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	Comment string `json:"comment"`
}

// EnsureTunnel creates (or reuses) a remotely managed tunnel, routes spec.Hostname to spec.Service and
// points a proxied CNAME at it. It is idempotent. If a step fails after the tunnel was created by this
// call, the tunnel is deleted again.
func (c *Client) EnsureTunnel(ctx context.Context, spec TunnelSpec) (res TunnelResult, err error) {
	spec.Hostname = strings.ToLower(strings.TrimSpace(spec.Hostname))
	if spec.Name == "" || spec.Hostname == "" || spec.Service == "" {
		return TunnelResult{}, errors.New("cloudflare: tunnel name, hostname and service are required")
	}
	zone, err := c.ZoneByHostname(ctx, spec.Hostname)
	if err != nil {
		return TunnelResult{}, err
	}
	account := spec.AccountID
	if account == "" {
		account = zone.AccountID()
	}
	if account == "" {
		return TunnelResult{}, errors.New("cloudflare: could not determine the account for this zone; pass AccountID")
	}

	// Refuse a foreign DNS record before creating anything.
	existing, err := c.dnsRecords(ctx, zone.ID, spec.Hostname)
	if err != nil {
		return TunnelResult{}, err
	}
	if len(existing) > 0 && !ours(existing[0]) {
		return TunnelResult{}, fmt.Errorf("%w: %s has a %s record (%s); remove it or pick another hostname",
			ErrForeignDNSRecord, spec.Hostname, existing[0].Type, existing[0].Content)
	}

	tunnel, created, err := c.findOrCreateTunnel(ctx, account, spec.Name)
	if err != nil {
		return TunnelResult{}, err
	}
	res = TunnelResult{AccountID: account, TunnelID: tunnel.ID, Hostname: spec.Hostname, ZoneID: zone.ID, Created: created}
	defer func() {
		if err != nil && created {
			// Best effort, and on a fresh context so a cancelled ctx does not leave a stray tunnel.
			_ = c.DeleteTunnel(context.WithoutCancel(ctx), res)
		}
		if err != nil {
			res = TunnelResult{}
		}
	}()

	if err = c.putIngress(ctx, account, tunnel.ID, spec.Hostname, spec.Service); err != nil {
		return res, fmt.Errorf("configuring tunnel ingress: %w", err)
	}
	if err = c.upsertCNAME(ctx, zone.ID, spec.Hostname, tunnel.ID); err != nil {
		return res, err
	}
	var tok string
	if _, err = c.do(ctx, http.MethodGet, "/accounts/"+account+"/cfd_tunnel/"+tunnel.ID+"/token", nil, &tok); err != nil {
		return res, fmt.Errorf("fetching connector token: %w", err)
	}
	res.ConnectorToken = tok
	return res, nil
}

func (c *Client) findOrCreateTunnel(ctx context.Context, account, name string) (tunnelObj, bool, error) {
	var ts []tunnelObj
	if _, err := c.do(ctx, http.MethodGet, "/accounts/"+account+"/cfd_tunnel?is_deleted=false&name="+url.QueryEscape(name), nil, &ts); err != nil {
		return tunnelObj{}, false, err
	}
	for _, t := range ts {
		if t.Name == name && t.DeletedAt == "" {
			return t, false, nil
		}
	}
	var t tunnelObj
	if _, err := c.do(ctx, http.MethodPost, "/accounts/"+account+"/cfd_tunnel", map[string]any{"name": name, "config_src": "cloudflare"}, &t); err != nil {
		return tunnelObj{}, false, fmt.Errorf("creating tunnel: %w", err)
	}
	return t, true, nil
}

func (c *Client) putIngress(ctx context.Context, account, tunnel, host, service string) error {
	body := map[string]any{"config": map[string]any{"ingress": []map[string]string{
		{"hostname": host, "service": service},
		{"service": "http_status:404"},
	}}}
	_, err := c.do(ctx, http.MethodPut, "/accounts/"+account+"/cfd_tunnel/"+tunnel+"/configurations", body, nil)
	return err
}

func (c *Client) dnsRecords(ctx context.Context, zone, host string) ([]dnsRecord, error) {
	var recs []dnsRecord
	_, err := c.do(ctx, http.MethodGet, "/zones/"+zone+"/dns_records?name="+url.QueryEscape(host), nil, &recs)
	return recs, err
}

func ours(r dnsRecord) bool { return r.Comment == managedComment }

func (c *Client) upsertCNAME(ctx context.Context, zone, host, tunnel string) error {
	target := tunnel + ".cfargotunnel.com"
	body := map[string]any{"type": "CNAME", "name": host, "content": target, "proxied": true, "comment": managedComment}
	recs, err := c.dnsRecords(ctx, zone, host)
	if err != nil {
		return err
	}
	if len(recs) == 0 {
		_, err = c.do(ctx, http.MethodPost, "/zones/"+zone+"/dns_records", body, nil)
		if err != nil {
			return fmt.Errorf("creating DNS record: %w", err)
		}
		return nil
	}
	r := recs[0]
	if !ours(r) {
		return fmt.Errorf("%w: %s has a %s record (%s)", ErrForeignDNSRecord, host, r.Type, r.Content)
	}
	if r.Type == "CNAME" && r.Content == target {
		return nil
	}
	if _, err = c.do(ctx, http.MethodPut, "/zones/"+zone+"/dns_records/"+r.ID, body, nil); err != nil {
		return fmt.Errorf("updating DNS record: %w", err)
	}
	return nil
}

// DeleteTunnel removes the tunnel and the DNS record this package created for it. A tunnel that is
// already gone is not an error. The record is deleted only when it is ours (the managed comment) and
// still points at this tunnel, so a record that was repointed or belongs to someone else is never
// touched. Connections that linger after the connector's host went away are cleared first, because
// Cloudflare refuses to delete a tunnel it believes is still connected.
func (c *Client) DeleteTunnel(ctx context.Context, res TunnelResult) error {
	if res.AccountID == "" || res.TunnelID == "" {
		return errors.New("cloudflare: tunnel result has no account or tunnel id")
	}
	base := "/accounts/" + res.AccountID + "/cfd_tunnel/" + res.TunnelID
	// Best effort: nothing to clean up is the common case.
	_, _ = c.do(ctx, http.MethodDelete, base+"/connections", nil, nil)
	if _, err := c.do(ctx, http.MethodDelete, base, nil, nil); err != nil && !IsNotFound(err) {
		return err
	}
	return c.deleteOwnCNAME(ctx, res)
}

// deleteOwnCNAME removes the CNAME that points the hostname at this tunnel, if (and only if) it is ours.
func (c *Client) deleteOwnCNAME(ctx context.Context, res TunnelResult) error {
	if res.ZoneID == "" || res.Hostname == "" {
		return nil
	}
	recs, err := c.dnsRecords(ctx, res.ZoneID, res.Hostname)
	if err != nil {
		return fmt.Errorf("looking up DNS record to remove: %w", err)
	}
	target := res.TunnelID + ".cfargotunnel.com"
	for _, r := range recs {
		if r.Type != "CNAME" || r.Content != target || !ours(r) {
			continue
		}
		if _, err := c.do(ctx, http.MethodDelete, "/zones/"+res.ZoneID+"/dns_records/"+r.ID, nil, nil); err != nil && !IsNotFound(err) {
			return fmt.Errorf("removing DNS record: %w", err)
		}
	}
	return nil
}
