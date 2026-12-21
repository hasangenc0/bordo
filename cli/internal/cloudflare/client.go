// Package cloudflare sets up what a new Bordo server needs on the user's own Cloudflare account: a
// remotely managed tunnel, its ingress and DNS record, and optionally a narrowly scoped API token.
// It accepts any bearer token (an OAuth access token or an API token); both are sent as
// "Authorization: Bearer". Tokens are never logged or included in error text.
package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// DefaultBaseURL is the Cloudflare v4 API.
const DefaultBaseURL = "https://api.cloudflare.com/client/v4"

// managedComment marks DNS records this package created, so it never overwrites one it did not make.
// It matches the comment the agent's domain tools use.
const managedComment = "managed by bordo"

// Client talks to the Cloudflare API with one bearer token.
type Client struct {
	base  string
	token string
	hc    *http.Client
}

// Option configures a Client.
type Option func(*Client)

// WithBaseURL overrides the API base URL (used by tests).
func WithBaseURL(u string) Option { return func(c *Client) { c.base = strings.TrimRight(u, "/") } }

// WithHTTPClient replaces the HTTP client.
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.hc = h } }

// New returns a Client for the given bearer token.
func New(token string, opts ...Option) *Client {
	c := &Client{base: DefaultBaseURL, token: token, hc: &http.Client{Timeout: 30 * time.Second}}
	for _, o := range opts {
		o(c)
	}
	return c
}

// APIError is an error answer from Cloudflare.
type APIError struct {
	Status   int // HTTP status
	Method   string
	Path     string
	Messages []APIMessage
}

// APIMessage is one entry of the "errors" array of a Cloudflare envelope.
type APIMessage struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *APIError) Error() string {
	var parts []string
	for _, m := range e.Messages {
		parts = append(parts, fmt.Sprintf("%s (code %d)", m.Message, m.Code))
	}
	if len(parts) == 0 {
		parts = []string{"no details"}
	}
	return fmt.Sprintf("cloudflare: %s %s: HTTP %d: %s", e.Method, e.Path, e.Status, strings.Join(parts, "; "))
}

func asAPIError(err error) *APIError {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae
	}
	return nil
}

// IsPermission reports whether err means the token lacks a permission (HTTP 403 or code 10000).
func IsPermission(err error) bool {
	ae := asAPIError(err)
	if ae == nil {
		return false
	}
	if ae.Status == http.StatusForbidden {
		return true
	}
	for _, m := range ae.Messages {
		if m.Code == 10000 {
			return true
		}
	}
	return false
}

// IsNotFound reports whether err is an HTTP 404 from Cloudflare.
func IsNotFound(err error) bool {
	ae := asAPIError(err)
	return ae != nil && ae.Status == http.StatusNotFound
}

type envelope struct {
	Success    bool            `json:"success"`
	Errors     []APIMessage    `json:"errors"`
	Result     json.RawMessage `json:"result"`
	ResultInfo struct {
		Page       int `json:"page"`
		TotalPages int `json:"total_pages"`
	} `json:"result_info"`
}

// do sends a request and decodes the envelope's result into out (when non-nil).
func (c *Client) do(ctx context.Context, method, path string, body, out any) (*envelope, error) {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not reach Cloudflare: %w", sanitize(err))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var env envelope
	if jerr := json.Unmarshal(raw, &env); jerr != nil {
		if resp.StatusCode >= 400 {
			return nil, &APIError{Status: resp.StatusCode, Method: method, Path: path}
		}
		return nil, fmt.Errorf("cloudflare: %s %s: unexpected response (HTTP %d)", method, path, resp.StatusCode)
	}
	if resp.StatusCode >= 400 || !env.Success {
		return nil, &APIError{Status: resp.StatusCode, Method: method, Path: path, Messages: env.Errors}
	}
	if out != nil && len(env.Result) > 0 && string(env.Result) != "null" {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return nil, fmt.Errorf("cloudflare: %s %s: decoding result: %w", method, path, err)
		}
	}
	return &env, nil
}

// sanitize strips the URL from transport errors (it never holds the token, but keeps messages short).
func sanitize(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// Account is a Cloudflare account the token can see.
type Account struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Zone is a DNS zone with the account that owns it.
type Zone struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Account struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"account"`
}

// AccountID is the owning account's id.
func (z Zone) AccountID() string { return z.Account.ID }

// list pages through a list endpoint.
func list[T any](ctx context.Context, c *Client, path string) ([]T, error) {
	var all []T
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	for page := 1; page <= 100; page++ {
		var items []T
		env, err := c.do(ctx, http.MethodGet, fmt.Sprintf("%s%sper_page=50&page=%d", path, sep, page), nil, &items)
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		if env.ResultInfo.TotalPages <= page || len(items) == 0 {
			break
		}
	}
	return all, nil
}

// Accounts lists the accounts the token can access.
func (c *Client) Accounts(ctx context.Context) ([]Account, error) {
	return list[Account](ctx, c, "/accounts")
}

// Zones lists the zones the token can access, with their account ids.
func (c *Client) Zones(ctx context.Context) ([]Zone, error) {
	return list[Zone](ctx, c, "/zones")
}

// ZoneByHostname returns the zone that owns hostname: the one with the longest name that equals the
// hostname or is a dot-delimited suffix of it.
func (c *Client) ZoneByHostname(ctx context.Context, hostname string) (Zone, error) {
	zones, err := c.Zones(ctx)
	if err != nil {
		return Zone{}, err
	}
	return pickZone(zones, hostname)
}

// ErrNoZone means no zone on the account covers a hostname.
var ErrNoZone = errors.New("cloudflare: no zone on this account covers that hostname")

func pickZone(zones []Zone, hostname string) (Zone, error) {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(hostname), "."))
	var best []Zone
	for _, z := range zones {
		n := strings.ToLower(z.Name)
		if h == n || strings.HasSuffix(h, "."+n) {
			best = append(best, z)
		}
	}
	if len(best) == 0 {
		return Zone{}, fmt.Errorf("%w: %s is not on this Cloudflare account; add the domain to Cloudflare first", ErrNoZone, hostname)
	}
	sort.SliceStable(best, func(i, j int) bool { return len(best[i].Name) > len(best[j].Name) })
	return best[0], nil
}

// ErrInvalidToken means the token is rejected or lacks the access Bordo needs.
var ErrInvalidToken = errors.New("cloudflare: the token was rejected or cannot list your zones")

// Validate cheaply checks that the token works and can read zones. Errors wrap ErrInvalidToken with a
// friendly message when the token is bad or under-scoped.
func (c *Client) Validate(ctx context.Context) error {
	_, err := c.do(ctx, http.MethodGet, "/zones?per_page=1", nil, nil)
	if err == nil {
		return nil
	}
	ae := asAPIError(err)
	if ae != nil && (ae.Status == http.StatusUnauthorized || IsPermission(err)) {
		return fmt.Errorf("%w: it is invalid, expired, or missing the Zone read permission (%w)", ErrInvalidToken, err)
	}
	return err
}
