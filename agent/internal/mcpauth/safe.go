// Package mcpauth signs the agent in to OAuth-protected MCP servers on behalf of a native app: it
// discovers the authorization server, registers a client, builds the PKCE authorization URL the app
// opens, and exchanges the code the app brings back. See the MCP authorization spec, RFC 8252
// (native apps), RFC 9728 and RFC 8414 (discovery), RFC 7591 (registration) and RFC 8707 (resource).
//
// Every URL this package fetches was learned from a remote response, so the HTTP client refuses
// anything that is not https and any address that is not public.
package mcpauth

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"syscall"
	"time"
)

const (
	maxBody      = 1 << 20
	maxRedirects = 5
)

// blockedIP reports addresses a discovered URL must never lead to: this machine, private networks,
// link-local (cloud metadata), CGNAT/tailnet ranges, multicast and the unspecified address.
func blockedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	if v4 := ip.To4(); v4 != nil && v4[0] == 100 && v4[1]&0xC0 == 64 { // 100.64.0.0/10
		return true
	}
	return false
}

// SafeClient is the default HTTP client: no proxy (it would dial on our behalf and skip the check),
// the address of every connection is verified after DNS resolution, redirects are bounded and must
// stay on https.
func SafeClient() *http.Client {
	dialer := &net.Dialer{
		Timeout: 10 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			if blockedIP(net.ParseIP(host)) {
				return fmt.Errorf("refusing to connect to non-public address %s", host)
			}
			return nil
		},
	}
	return &http.Client{
		Timeout: 20 * time.Second,
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         dialer.DialContext,
			TLSHandshakeTimeout: 10 * time.Second,
			MaxIdleConns:        4,
			IdleConnTimeout:     30 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "https" {
				return fmt.Errorf("refusing to follow a redirect to %s", req.URL.Scheme)
			}
			if ip := net.ParseIP(req.URL.Hostname()); ip != nil && blockedIP(ip) {
				return fmt.Errorf("refusing to follow a redirect to %s", ip)
			}
			return nil
		},
	}
}

// checkURL accepts only well-formed https URLs without credentials or fragments. allowHTTP exists
// for tests that talk to local servers; production code never sets it.
func checkURL(raw string, allowHTTP bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid URL %q", truncate(raw, 80))
	}
	if u.Scheme != "https" && !(allowHTTP && u.Scheme == "http") {
		return nil, fmt.Errorf("URL must be https: %q", truncate(raw, 80))
	}
	if u.User != nil {
		return nil, errors.New("URL must not contain credentials")
	}
	if u.Fragment != "" {
		return nil, errors.New("URL must not contain a fragment")
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil && blockedIP(ip) && !allowHTTP {
		return nil, fmt.Errorf("URL points at a non-public address: %s", u.Hostname())
	}
	return u, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
