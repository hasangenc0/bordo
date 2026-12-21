package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/hasangenc0/bordo/cli/internal/cloudflare"
)

// The Cloudflare Tunnel path of 'bordo provision hetzner'. Everything here is written against the
// TunnelProvider interface below, which mirrors cli/internal/cloudflare so this file does not
// depend on that package; the real client is plugged in through newTunnelProvider.

// TunnelSpec asks for a named tunnel that publishes Service at Hostname.
type TunnelSpec struct{ Name, Hostname, Service, AccountID string }

// TunnelResult describes what was created. ConnectorToken is a secret: it must never be printed,
// logged, put in an error, or kept anywhere but the server's root-only token file.
type TunnelResult struct{ AccountID, TunnelID, ConnectorToken, Hostname, ZoneID string }

// TunnelProvider creates and removes the tunnel and its DNS record.
type TunnelProvider interface {
	EnsureTunnel(ctx context.Context, s TunnelSpec) (TunnelResult, error)
	DeleteTunnel(ctx context.Context, r TunnelResult) error
}

// ErrTunnelNotFound may be returned (or wrapped) by DeleteTunnel when the tunnel is already gone.
// Destroy treats it, like a nil error, as success.
var ErrTunnelNotFound = errors.New("tunnel not found")

// newTunnelProvider builds the provider from a Cloudflare bearer token (an API token or an OAuth
// access token). It is a variable so tests can substitute a fake; the default talks to Cloudflare.
var newTunnelProvider = func(token string) TunnelProvider { return cloudflareProvider{c: cloudflare.New(token)} }

// cloudflareProvider adapts cli/internal/cloudflare to the local TunnelProvider types, so the
// provision flow stays testable against a fake while the real client is a one-line swap (for
// example a Bordo-hosted service that hands out name.bordo.app hostnames).
type cloudflareProvider struct{ c *cloudflare.Client }

func (p cloudflareProvider) EnsureTunnel(ctx context.Context, s TunnelSpec) (TunnelResult, error) {
	r, err := p.c.EnsureTunnel(ctx, cloudflare.TunnelSpec{Name: s.Name, Hostname: s.Hostname, Service: s.Service, AccountID: s.AccountID})
	if err != nil {
		return TunnelResult{}, err
	}
	return TunnelResult{AccountID: r.AccountID, TunnelID: r.TunnelID, ConnectorToken: r.ConnectorToken, Hostname: r.Hostname, ZoneID: r.ZoneID}, nil
}

func (p cloudflareProvider) DeleteTunnel(ctx context.Context, r TunnelResult) error {
	err := p.c.DeleteTunnel(ctx, cloudflare.TunnelResult{AccountID: r.AccountID, TunnelID: r.TunnelID, Hostname: r.Hostname, ZoneID: r.ZoneID})
	if cloudflare.IsNotFound(err) {
		return ErrTunnelNotFound
	}
	return err
}

const (
	// agentTunnelService is where cloudflared reaches the agent: both run on the stack's compose network.
	agentTunnelService = "http://bordo-agent:7402"

	// Server labels that let 'provision destroy' find the tunnel (none of them is a secret).
	labelCFAccount = "bordo-cf-account"
	labelCFTunnel  = "bordo-cf-tunnel"
	labelCFZone    = "bordo-cf-zone"
	labelCFHost    = "bordo-cf-host"

	// A Hetzner label value is at most 63 characters, and the hostname is stored in one.
	maxLabelValue = 63

	// dryRunTunnelToken stands in for the connector token in --dry-run; it is replaced in the output.
	dryRunTunnelToken = "DRY-RUN-PLACEHOLDER-TUNNEL-TOKEN-000000"
)

var hostLabelRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// validateTunnelHostname accepts a bare, lowercase fully qualified domain name: no scheme, port,
// path, query, wildcard or trailing dot.
func validateTunnelHostname(h string) error {
	if h == "" {
		return errors.New("--cloudflare-hostname is empty")
	}
	if strings.ContainsAny(h, "/:?#@ \t*") {
		return fmt.Errorf("--cloudflare-hostname must be a bare hostname like agent.example.com (no scheme, port or path), got %q", h)
	}
	if len(h) > maxLabelValue {
		return fmt.Errorf("--cloudflare-hostname is longer than %d characters", maxLabelValue)
	}
	labels := strings.Split(h, ".")
	if len(labels) < 2 {
		return fmt.Errorf("--cloudflare-hostname must be a fully qualified domain name like agent.example.com, got %q", h)
	}
	for _, l := range labels {
		if !hostLabelRE.MatchString(l) {
			return fmt.Errorf("--cloudflare-hostname %q is not a valid lowercase hostname", h)
		}
	}
	if labels[len(labels)-1] == "" || isAllDigits(labels[len(labels)-1]) {
		return fmt.Errorf("--cloudflare-hostname %q is not a valid domain name", h)
	}
	return nil
}

func isAllDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

// cloudflareToken reads CLOUDFLARE_API_TOKEN, else asks without echo. Like hetznerToken, the value
// is only used for API calls from this machine.
func cloudflareToken(getenv func(string) string) (string, error) {
	if v := strings.TrimSpace(getenv("CLOUDFLARE_API_TOKEN")); v != "" {
		return v, nil
	}
	if !isInteractive() {
		return "", errors.New("no Cloudflare API token: set CLOUDFLARE_API_TOKEN (a token with Cloudflare Tunnel: Edit, DNS: Edit and Zone: Read)")
	}
	v, err := promptHidden(os.Stderr, "Cloudflare API token (input hidden): ")
	if err != nil {
		return "", err
	}
	if v = strings.TrimSpace(v); v == "" {
		return "", errors.New("no token entered")
	}
	return v, nil
}

// redactSecrets replaces every non-empty secret in s with <redacted>.
func redactSecrets(s string, secrets ...string) string {
	for _, sec := range secrets {
		if sec != "" {
			s = strings.ReplaceAll(s, sec, "<redacted>")
		}
	}
	return s
}

// scrubbed returns err with the secrets removed from its text (the chain is flattened).
func scrubbed(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	msg := redactSecrets(err.Error(), secrets...)
	if errors.Is(err, ErrTunnelNotFound) {
		return fmt.Errorf("%s: %w", msg, ErrTunnelNotFound)
	}
	return errors.New(msg)
}

// tunnelLabels records what destroy needs to remove the tunnel again.
func tunnelLabels(r TunnelResult) map[string]string {
	l := map[string]string{labelCFTunnel: r.TunnelID, labelCFHost: r.Hostname}
	if r.AccountID != "" {
		l[labelCFAccount] = r.AccountID
	}
	if r.ZoneID != "" {
		l[labelCFZone] = r.ZoneID
	}
	return l
}

// tunnelFromLabels is the inverse; ok is false when the server has no tunnel.
func tunnelFromLabels(l map[string]string) (TunnelResult, bool) {
	if l[labelCFTunnel] == "" {
		return TunnelResult{}, false
	}
	return TunnelResult{AccountID: l[labelCFAccount], TunnelID: l[labelCFTunnel], Hostname: l[labelCFHost], ZoneID: l[labelCFZone]}, true
}

// rollbackTunnel removes a tunnel created by this run. It uses its own deadline: the caller's
// context may be the very thing that failed.
func rollbackTunnel(ctx context.Context, p TunnelProvider, r TunnelResult, secrets ...string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if err := p.DeleteTunnel(ctx, r); err != nil && !errors.Is(err, ErrTunnelNotFound) {
		return scrubbed(err, secrets...)
	}
	return nil
}
