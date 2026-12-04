// Package infisical is the read side of a small Infisical REST client: log in with a machine
// identity (Universal Auth) and list the NAMES of the secrets in a folder. The agent uses it to tell
// the owner, from the phone, which secrets exist; it never reads a value.
//
// This is a deliberate, trimmed copy of cli/internal/infisical (the CLI module is separate and
// cannot be imported from here). The request shapes are those of Infisical's own SDK client as
// bundled in Varlock's @varlock/infisical-plugin 2.1.3. Nothing here has been run against a live
// Infisical.
//
// Client secrets and access tokens never appear in an error message.
package infisical

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	// DefaultSiteURL is Infisical Cloud (US).
	DefaultSiteURL = "https://app.infisical.com"

	maxBody     = 1 << 20
	maxAttempts = 2
)

// retryDelay is the wait between attempts (a variable so tests can shorten it).
var retryDelay = 300 * time.Millisecond

// Scope says where secrets live: a project, an environment slug and a folder path.
type Scope struct {
	ProjectID   string
	Environment string
	Path        string
}

func (s Scope) path() string {
	if s.Path == "" {
		return "/"
	}
	return s.Path
}

func (s Scope) check() error {
	if s.ProjectID == "" || s.Environment == "" {
		return errors.New("infisical: project id and environment are required")
	}
	if !strings.HasPrefix(s.path(), "/") {
		return fmt.Errorf("infisical: secret path %q must start with /", s.Path)
	}
	return nil
}

// Client talks to one Infisical instance.
type Client struct {
	SiteURL string
	HTTP    *http.Client
}

// New returns a client for siteURL (DefaultSiteURL when empty).
func New(siteURL string) *Client {
	if siteURL == "" {
		siteURL = DefaultSiteURL
	}
	return &Client{SiteURL: siteURL, HTTP: &http.Client{Timeout: 15 * time.Second}}
}

// APIError is a non-2xx answer. Message is the server's message field with secrets scrubbed.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("infisical: HTTP %d", e.Status)
	}
	return fmt.Sprintf("infisical: HTTP %d: %s", e.Status, e.Message)
}

// base validates SiteURL: https, or plain http only for a loopback host. Credentials must not cross
// the network in the clear.
func (c *Client) base() (string, error) {
	u, err := url.Parse(strings.TrimRight(c.SiteURL, "/"))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("infisical: invalid site URL %q", c.SiteURL)
	}
	if u.RawQuery != "" || u.Fragment != "" || u.User != nil || (u.Path != "" && u.Path != "/") {
		return "", fmt.Errorf("infisical: site URL %q must be just scheme and host", c.SiteURL)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopback(u.Hostname()) {
			return "", fmt.Errorf("infisical: site URL %q must use https (http is only allowed for localhost)", c.SiteURL)
		}
	default:
		return "", fmt.Errorf("infisical: site URL %q must use https", c.SiteURL)
	}
	return u.Scheme + "://" + u.Host, nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (c *Client) call(ctx context.Context, method, path string, query url.Values, token string, body, out any, redact ...string) error {
	base, err := c.base()
	if err != nil {
		return err
	}
	u := base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var payload []byte
	if body != nil {
		if payload, err = json.Marshal(body); err != nil {
			return fmt.Errorf("infisical: encoding request: %w", err)
		}
	}
	redact = append(redact, token)
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	var last error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(retryDelay):
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/json")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := hc.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			cause := err
			if u := errors.Unwrap(err); u != nil {
				cause = u
			}
			last = fmt.Errorf("infisical: %s %s: %s", method, path, scrub(cause.Error(), redact))
			continue
		}
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, maxBody))
		resp.Body.Close()
		if rerr != nil {
			last = fmt.Errorf("infisical: reading response: %w", rerr)
			continue
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if out == nil || len(bytes.TrimSpace(raw)) == 0 {
				return nil
			}
			if err := json.Unmarshal(raw, out); err != nil {
				return fmt.Errorf("infisical: decoding response from %s: %w", path, err)
			}
			return nil
		}
		last = &APIError{Status: resp.StatusCode, Message: scrub(serverMessage(raw), redact)}
		if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
			return last
		}
	}
	return last
}

// serverMessage extracts the "message" field of an error body, or nothing: a raw body could echo
// request data.
func serverMessage(raw []byte) string {
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &e) != nil {
		return ""
	}
	if len(e.Message) > 200 {
		e.Message = e.Message[:200] + "…"
	}
	return e.Message
}

func scrub(s string, secrets []string) string {
	for _, v := range secrets {
		if len(v) >= 4 {
			s = strings.ReplaceAll(s, v, "[redacted]")
		}
	}
	return s
}

// Login exchanges a machine identity's client id and secret (Universal Auth) for an access token.
func (c *Client) Login(ctx context.Context, clientID, clientSecret string) (string, error) {
	if clientID == "" || clientSecret == "" {
		return "", errors.New("infisical: client id and client secret are required")
	}
	var out struct {
		AccessToken string `json:"accessToken"`
	}
	err := c.call(ctx, http.MethodPost, "/api/v1/auth/universal-auth/login", nil, "",
		map[string]string{"clientId": clientID, "clientSecret": clientSecret}, &out, clientSecret)
	if err != nil {
		return "", fmt.Errorf("logging in to Infisical: %w", err)
	}
	if out.AccessToken == "" {
		return "", errors.New("infisical: login returned no access token")
	}
	return out.AccessToken, nil
}

// Names lists the secret names in one folder, without their values (viewSecretValue=false, and only
// the secretKey field of each entry is read).
func (c *Client) Names(ctx context.Context, token string, scope Scope) ([]string, error) {
	if err := scope.check(); err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("workspaceId", scope.ProjectID)
	q.Set("environment", scope.Environment)
	q.Set("secretPath", scope.path())
	q.Set("type", "shared")
	q.Set("viewSecretValue", "false")
	q.Set("expandSecretReferences", "false")
	var out struct {
		Secrets []struct {
			SecretKey string `json:"secretKey"`
		} `json:"secrets"`
	}
	err := c.call(ctx, http.MethodGet, "/api/v3/secrets/raw", q, token, nil, &out)
	if err != nil {
		// A folder that was never created has no secrets; that is the answer, not a failure.
		var ae *APIError
		if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
			return nil, nil
		}
		return nil, fmt.Errorf("listing %s: %w", scope.path(), err)
	}
	names := make([]string, 0, len(out.Secrets))
	for _, s := range out.Secrets {
		names = append(names, s.SecretKey)
	}
	sort.Strings(names)
	return names, nil
}
