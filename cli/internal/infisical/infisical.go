// Package infisical is a small client for the parts of the Infisical REST API Bordo needs: log in
// with a machine identity (Universal Auth), read, write and list secrets, and create folders.
//
// The request shapes are those of Infisical's own SDK client (as bundled in Varlock's
// @varlock/infisical-plugin 2.1.3), so the services (which read secrets through that plugin) and the
// CLI (which seeds them) agree on the wire format. Nothing here has been run against a live
// Infisical: see the notes on Get and EnsureFolder for the status codes that are assumed.
//
// Secret values, client secrets and access tokens never appear in an error message: every error
// carries only the HTTP status and the server's own "message" field with those values scrubbed.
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
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	// DefaultSiteURL is Infisical Cloud (US). EU and self-hosted instances pass their own.
	DefaultSiteURL = "https://app.infisical.com"

	maxBody     = 1 << 20 // responses are small; anything bigger is a mistake
	maxAttempts = 3
)

// retryDelay is the base wait between attempts (a variable so tests can shorten it).
var retryDelay = 300 * time.Millisecond

var nameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Scope says where a secret lives: a project, an environment slug and a folder path.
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
	return &Client{SiteURL: siteURL, HTTP: &http.Client{Timeout: 30 * time.Second}}
}

// APIError is a non-2xx answer. Message is the server's message with secrets scrubbed.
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

// base validates SiteURL: https, or plain http only for a loopback host (a self-hosted instance
// being tried out on this machine). Credentials must not cross the network in the clear.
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

// call sends one request, retrying 429 and 5xx (and dropped connections) a few times. redact lists
// strings that must not appear in any error. A nil out discards the body.
func (c *Client) call(ctx context.Context, method, path string, query url.Values, token string, body any, out any, redact ...string) error {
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
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	var last error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * retryDelay):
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
			// url.Error text carries the URL (query holds only ids, never values) and the cause.
			last = fmt.Errorf("infisical: %s %s: %s", method, path, scrub(errors.Unwrap(err).Error(), redact))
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
	if len(e.Message) > 300 {
		e.Message = e.Message[:300] + "…"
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

func secretQuery(scope Scope, viewValue bool) url.Values {
	q := url.Values{}
	q.Set("workspaceId", scope.ProjectID)
	q.Set("environment", scope.Environment)
	q.Set("secretPath", scope.path())
	q.Set("type", "shared")
	q.Set("viewSecretValue", fmt.Sprint(viewValue))
	q.Set("expandSecretReferences", "true")
	return q
}

func checkName(name string) error {
	if !nameRe.MatchString(name) {
		return fmt.Errorf("infisical: invalid secret name %q", name)
	}
	return nil
}

// Get reads one secret. A missing secret is (“”, false, nil). Infisical answers 404 for a secret
// that does not exist; that status is assumed from its documentation, not observed.
func (c *Client) Get(ctx context.Context, token string, scope Scope, name string) (string, bool, error) {
	return c.get(ctx, token, scope, name)
}

// get is Get with extra strings to scrub from errors (Set passes the value it is about to write).
func (c *Client) get(ctx context.Context, token string, scope Scope, name string, redact ...string) (string, bool, error) {
	if err := scope.check(); err != nil {
		return "", false, err
	}
	if err := checkName(name); err != nil {
		return "", false, err
	}
	var out struct {
		Secret struct {
			SecretValue string `json:"secretValue"`
		} `json:"secret"`
	}
	err := c.call(ctx, http.MethodGet, "/api/v3/secrets/raw/"+url.PathEscape(name), secretQuery(scope, true), token, nil, &out, redact...)
	var ae *APIError
	if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("reading %s from %s: %w", name, scope.path(), err)
	}
	return out.Secret.SecretValue, true, nil
}

// Set creates the secret, or updates it when it exists. Existence is decided by Get, so no guess
// about the status code of a duplicate create is involved.
func (c *Client) Set(ctx context.Context, token string, scope Scope, name, value string) (created bool, err error) {
	_, exists, err := c.get(ctx, token, scope, name, value)
	if err != nil {
		return false, err
	}
	method := http.MethodPost
	if exists {
		method = http.MethodPatch
	}
	body := map[string]string{
		"workspaceId": scope.ProjectID,
		"environment": scope.Environment,
		"secretPath":  scope.path(),
		"secretValue": value,
		"type":        "shared",
	}
	if err := c.call(ctx, method, "/api/v3/secrets/raw/"+url.PathEscape(name), nil, token, body, nil, value); err != nil {
		return false, fmt.Errorf("writing %s to %s: %w", name, scope.path(), err)
	}
	return !exists, nil
}

// Names lists the secret names in one folder, without their values.
func (c *Client) Names(ctx context.Context, token string, scope Scope) ([]string, error) {
	if err := scope.check(); err != nil {
		return nil, err
	}
	var out struct {
		Secrets []struct {
			SecretKey string `json:"secretKey"`
		} `json:"secrets"`
	}
	err := c.call(ctx, http.MethodGet, "/api/v3/secrets/raw", secretQuery(scope, false), token, nil, &out)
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

// EnsureFolder creates every missing segment of path ("/a/b" makes "a", then "b" inside it).
//
// What Infisical answers when a folder already exists is not documented where I could read it, so
// this does not depend on it: if a create is rejected with any 4xx, the parent is listed, and the
// segment counts as done when it is there. A rejection for another reason (no permission, bad
// project) leaves the segment missing and is returned.
func (c *Client) EnsureFolder(ctx context.Context, token, projectID, env, path string) error {
	if projectID == "" || env == "" {
		return errors.New("infisical: project id and environment are required")
	}
	path = strings.Trim(path, "/")
	if path == "" {
		return nil
	}
	parent := "/"
	for _, seg := range strings.Split(path, "/") {
		if seg == "" || strings.ContainsAny(seg, " \t\n") {
			return fmt.Errorf("infisical: invalid folder path %q", path)
		}
		err := c.call(ctx, http.MethodPost, "/api/v1/folders", nil, token,
			map[string]string{"name": seg, "path": parent, "workspaceId": projectID, "environment": env}, nil)
		if err != nil {
			var ae *APIError
			if !errors.As(err, &ae) || ae.Status < 400 || ae.Status >= 500 {
				return fmt.Errorf("creating folder %s: %w", join(parent, seg), err)
			}
			has, lerr := c.hasFolder(ctx, token, projectID, env, parent, seg)
			if lerr != nil || !has {
				return fmt.Errorf("creating folder %s: %w", join(parent, seg), err)
			}
		}
		parent = join(parent, seg)
	}
	return nil
}

func (c *Client) hasFolder(ctx context.Context, token, projectID, env, parent, name string) (bool, error) {
	q := url.Values{}
	q.Set("workspaceId", projectID)
	q.Set("environment", env)
	q.Set("path", parent)
	var out struct {
		Folders []struct {
			Name string `json:"name"`
		} `json:"folders"`
	}
	if err := c.call(ctx, http.MethodGet, "/api/v1/folders", q, token, nil, &out); err != nil {
		return false, err
	}
	for _, f := range out.Folders {
		if f.Name == name {
			return true, nil
		}
	}
	return false, nil
}

func join(parent, seg string) string {
	if parent == "/" {
		return "/" + seg
	}
	return parent + "/" + seg
}
