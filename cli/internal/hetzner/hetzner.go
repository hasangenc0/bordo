// Package hetzner is a small client for the parts of the Hetzner Cloud API that provisioning a
// Bordo server needs: servers, firewalls and their labels. It carries no CLI or prompt logic so a
// mobile or hosted flow can reuse it.
package hetzner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const DefaultBaseURL = "https://api.hetzner.cloud/v1"

// Label keys put on everything this package's callers create, so destroy can refuse anything else.
const (
	LabelManagedBy = "managed-by"
	ManagedByValue = "bordo-provision"
	// ManagedByAppValue marks servers the phone app created. 'bordo provision destroy' removes those too.
	ManagedByAppValue = "bordo-app"
)

// Client talks to the API with one project token. The token is only ever sent as a bearer
// credential and is never part of an error message.
type Client struct {
	BaseURL string
	token   string
	HTTP    *http.Client
}

func New(token string) *Client {
	return &Client{BaseURL: DefaultBaseURL, token: token, HTTP: &http.Client{Timeout: 30 * time.Second}}
}

// APIError is a non-2xx answer.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("hetzner: %s (%s, HTTP %d)", e.Message, e.Code, e.Status)
}

// IsNotFound reports a 404 from the API.
func IsNotFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		// url.Error carries the URL only, never headers, but keep the message plain anyway.
		var ue *url.Error
		if errors.As(err, &ue) {
			return fmt.Errorf("hetzner: %s %s: %w", method, path, ue.Err)
		}
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		if e.Error.Message == "" {
			e.Error.Message = http.StatusText(resp.StatusCode)
		}
		return &APIError{Status: resp.StatusCode, Code: e.Error.Code, Message: e.Error.Message}
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// Server is the subset of a server this tool reads.
type Server struct {
	ID        int64             `json:"id"`
	Name      string            `json:"name"`
	Status    string            `json:"status"` // initializing, starting, running, ...
	Labels    map[string]string `json:"labels"`
	PublicNet struct {
		IPv4 struct {
			IP string `json:"ip"`
		} `json:"ipv4"`
	} `json:"public_net"`
}

// IPv4 is the server's public address.
func (s Server) IPv4() string { return s.PublicNet.IPv4.IP }

// Managed reports whether the server carries the label this package's callers put on theirs.
func (s Server) Managed() bool { return isManaged(s.Labels) }

// Rule is one firewall rule.
type Rule struct {
	Direction string   `json:"direction"` // "in" or "out"
	Protocol  string   `json:"protocol"`
	Port      string   `json:"port,omitempty"`
	SourceIPs []string `json:"source_ips,omitempty"`
}

// Firewall is a Cloud Firewall.
type Firewall struct {
	ID     int64             `json:"id"`
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels"`
	Rules  []Rule            `json:"rules"`
}

func (f Firewall) Managed() bool { return isManaged(f.Labels) }

// isManaged reports whether a resource was created by 'bordo provision' or by the phone app.
func isManaged(labels map[string]string) bool {
	v := labels[LabelManagedBy]
	return v == ManagedByValue || v == ManagedByAppValue
}

// GetServerByName returns nil when no server has that name.
func (c *Client) GetServerByName(ctx context.Context, name string) (*Server, error) {
	var out struct {
		Servers []Server `json:"servers"`
	}
	if err := c.do(ctx, "GET", "/servers?name="+url.QueryEscape(name), nil, &out); err != nil {
		return nil, err
	}
	if len(out.Servers) == 0 {
		return nil, nil
	}
	return &out.Servers[0], nil
}

func (c *Client) GetServer(ctx context.Context, id int64) (*Server, error) {
	var out struct {
		Server Server `json:"server"`
	}
	if err := c.do(ctx, "GET", "/servers/"+strconv.FormatInt(id, 10), nil, &out); err != nil {
		return nil, err
	}
	return &out.Server, nil
}

// CreateServerReq is the body of POST /servers.
type CreateServerReq struct {
	Name       string            `json:"name"`
	ServerType string            `json:"server_type"`
	Image      string            `json:"image"`
	Location   string            `json:"location,omitempty"`
	UserData   string            `json:"user_data,omitempty"`
	SSHKeys    []string          `json:"ssh_keys,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
	Firewalls  []FirewallRef     `json:"firewalls,omitempty"`
	// Start defaults to true on Hetzner's side; spelled out so a request is self-describing.
	StartAfterCreate bool `json:"start_after_create"`
}

// FirewallRef attaches a firewall at creation, so the server is never reachable unfiltered.
type FirewallRef struct {
	Firewall int64 `json:"firewall"`
}

func (c *Client) CreateServer(ctx context.Context, req CreateServerReq) (*Server, error) {
	var out struct {
		Server Server `json:"server"`
	}
	if err := c.do(ctx, "POST", "/servers", req, &out); err != nil {
		return nil, err
	}
	return &out.Server, nil
}

func (c *Client) DeleteServer(ctx context.Context, id int64) error {
	return c.do(ctx, "DELETE", "/servers/"+strconv.FormatInt(id, 10), nil, nil)
}

// GetFirewallByName returns nil when none has that name.
func (c *Client) GetFirewallByName(ctx context.Context, name string) (*Firewall, error) {
	var out struct {
		Firewalls []Firewall `json:"firewalls"`
	}
	if err := c.do(ctx, "GET", "/firewalls?name="+url.QueryEscape(name), nil, &out); err != nil {
		return nil, err
	}
	if len(out.Firewalls) == 0 {
		return nil, nil
	}
	return &out.Firewalls[0], nil
}

// CreateFirewall makes a firewall with exactly the given rules. Rules must be a non-nil slice:
// with no inbound rule at all, Hetzner drops all inbound traffic, which is the default we want.
func (c *Client) CreateFirewall(ctx context.Context, name string, rules []Rule, labels map[string]string) (*Firewall, error) {
	if rules == nil {
		rules = []Rule{}
	}
	var out struct {
		Firewall Firewall `json:"firewall"`
	}
	body := map[string]any{"name": name, "rules": rules, "labels": labels}
	if err := c.do(ctx, "POST", "/firewalls", body, &out); err != nil {
		return nil, err
	}
	return &out.Firewall, nil
}

// SetRules replaces a firewall's rules, so a re-run with different flags converges.
func (c *Client) SetRules(ctx context.Context, id int64, rules []Rule) error {
	if rules == nil {
		rules = []Rule{}
	}
	return c.do(ctx, "POST", "/firewalls/"+strconv.FormatInt(id, 10)+"/actions/set_rules", map[string]any{"rules": rules}, nil)
}

func (c *Client) DeleteFirewall(ctx context.Context, id int64) error {
	return c.do(ctx, "DELETE", "/firewalls/"+strconv.FormatInt(id, 10), nil, nil)
}
