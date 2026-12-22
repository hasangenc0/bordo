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
	"strconv"
	"strings"
	"time"
)

// A minimal Hetzner Cloud client for the machine tools: servers and firewalls, found by label. It uses
// plain net/http. The token is only sent as a bearer credential and is scrubbed from every error and
// result, so it never reaches the model, the logs or the chat.

const (
	hcloudAPIBase = "https://api.hetzner.cloud/v1"

	hcloudMissingToken = "The Hetzner token is not on this server, so the agent cannot create machines itself. " +
		"Servers made by the Bordo phone app get it at setup; otherwise store one with: bordo secrets set HCLOUD_TOKEN, then restart the agent."

	defaultServerType = "cx23"
	defaultImage      = "ubuntu-24.04"
	defaultLocation   = "fsn1"
)

// fallbackLocations are tried, in order, when a location has no capacity for the server type.
var fallbackLocations = []string{"fsn1", "nbg1", "hel1"}

type hcClient struct {
	base  string
	token string
	hc    *http.Client
}

func newHCClient(token string) *hcClient {
	return &hcClient{base: hcloudAPIBase, token: token, hc: &http.Client{Timeout: 30 * time.Second}}
}

func (c *hcClient) configured() bool { return c != nil && c.token != "" }

// hcError is a non-2xx answer from Hetzner. Its text carries the API's message, never the token.
type hcError struct {
	Status  int
	Code    string
	Message string
}

func (e *hcError) Error() string {
	return fmt.Sprintf("Hetzner: %s (%s, HTTP %d)", e.Message, e.Code, e.Status)
}

// placementFailure reports the errors that mean "no capacity here": the next location may work.
func placementFailure(err error) bool {
	var he *hcError
	if !errors.As(err, &he) {
		return false
	}
	switch he.Code {
	case "resource_unavailable", "placement_error", "server_type_unavailable":
		return true
	}
	return false
}

func (c *hcClient) scrub(s string) string {
	if c.token == "" {
		return s
	}
	return strings.ReplaceAll(s, c.token, "[hidden]")
}

func (c *hcClient) do(ctx context.Context, method, path string, in, out any) error {
	if !c.configured() {
		return errors.New(hcloudMissingToken)
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return errors.New(c.scrub(err.Error()))
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			return fmt.Errorf("could not reach Hetzner: %s", c.scrub(ue.Err.Error()))
		}
		return fmt.Errorf("could not reach Hetzner: %s", c.scrub(err.Error()))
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
		return &hcError{Status: resp.StatusCode, Code: c.scrub(e.Error.Code), Message: c.scrub(e.Error.Message)}
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return errors.New("Hetzner answered with something unexpected")
		}
	}
	return nil
}

type hcServer struct {
	ID        int64             `json:"id"`
	Name      string            `json:"name"`
	Status    string            `json:"status"`
	Labels    map[string]string `json:"labels"`
	PublicNet struct {
		IPv4 struct {
			IP string `json:"ip"`
		} `json:"ipv4"`
	} `json:"public_net"`
	Datacenter struct {
		Location struct {
			Name string `json:"name"`
		} `json:"location"`
	} `json:"datacenter"`
	ServerType struct {
		Name string `json:"name"`
	} `json:"server_type"`
}

func (s hcServer) ip() string { return s.PublicNet.IPv4.IP }

type hcFirewall struct {
	ID     int64             `json:"id"`
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels"`
}

type hcRule struct {
	Direction string   `json:"direction"`
	Protocol  string   `json:"protocol"`
	Port      string   `json:"port,omitempty"`
	SourceIPs []string `json:"source_ips,omitempty"`
}

type hcCreateServer struct {
	Name       string
	ServerType string
	Image      string
	Location   string
	UserData   string
	Labels     map[string]string
	Firewalls  []int64
}

func (c *hcClient) createServer(ctx context.Context, r hcCreateServer) (*hcServer, error) {
	fws := []map[string]int64{}
	for _, id := range r.Firewalls {
		fws = append(fws, map[string]int64{"firewall": id})
	}
	body := map[string]any{
		"name": r.Name, "server_type": r.ServerType, "image": r.Image, "location": r.Location,
		"public_net": map[string]bool{"enable_ipv4": true, "enable_ipv6": true},
		"firewalls":  fws, "user_data": r.UserData, "labels": r.Labels, "start_after_create": true,
	}
	var out struct {
		Server hcServer `json:"server"`
	}
	if err := c.do(ctx, http.MethodPost, "/servers", body, &out); err != nil {
		return nil, err
	}
	return &out.Server, nil
}

// createServerFallback tries the wanted location first, then the other known ones, moving on only
// when Hetzner says there is no capacity. It returns the location that worked.
func (c *hcClient) createServerFallback(ctx context.Context, r hcCreateServer) (*hcServer, string, error) {
	locs := []string{r.Location}
	for _, l := range fallbackLocations {
		if l != r.Location {
			locs = append(locs, l)
		}
	}
	var last error
	for _, l := range locs {
		r.Location = l
		s, err := c.createServer(ctx, r)
		if err == nil {
			return s, l, nil
		}
		if !placementFailure(err) {
			return nil, "", err
		}
		last = err
	}
	return nil, "", fmt.Errorf("Hetzner has no capacity for %s in %s right now (%w); try another server type", r.ServerType, strings.Join(locs, ", "), last)
}

func (c *hcClient) listServers(ctx context.Context, selector string) ([]hcServer, error) {
	var out struct {
		Servers []hcServer `json:"servers"`
	}
	if err := c.do(ctx, http.MethodGet, "/servers?per_page=50&label_selector="+url.QueryEscape(selector), nil, &out); err != nil {
		return nil, err
	}
	return out.Servers, nil
}

func (c *hcClient) serverByName(ctx context.Context, name string) (*hcServer, error) {
	var out struct {
		Servers []hcServer `json:"servers"`
	}
	if err := c.do(ctx, http.MethodGet, "/servers?name="+url.QueryEscape(name), nil, &out); err != nil {
		return nil, err
	}
	if len(out.Servers) == 0 {
		return nil, nil
	}
	return &out.Servers[0], nil
}

func (c *hcClient) getServer(ctx context.Context, id int64) (*hcServer, error) {
	var out struct {
		Server hcServer `json:"server"`
	}
	if err := c.do(ctx, http.MethodGet, "/servers/"+strconv.FormatInt(id, 10), nil, &out); err != nil {
		return nil, err
	}
	return &out.Server, nil
}

func (c *hcClient) deleteServer(ctx context.Context, id int64) error {
	err := c.do(ctx, http.MethodDelete, "/servers/"+strconv.FormatInt(id, 10), nil, nil)
	var he *hcError
	if errors.As(err, &he) && he.Status == http.StatusNotFound {
		return nil
	}
	return err
}

func (c *hcClient) createFirewall(ctx context.Context, name string, rules []hcRule, labels map[string]string) (*hcFirewall, error) {
	if rules == nil {
		rules = []hcRule{}
	}
	var out struct {
		Firewall hcFirewall `json:"firewall"`
	}
	if err := c.do(ctx, http.MethodPost, "/firewalls", map[string]any{"name": name, "rules": rules, "labels": labels}, &out); err != nil {
		return nil, err
	}
	return &out.Firewall, nil
}

func (c *hcClient) listFirewalls(ctx context.Context, selector string) ([]hcFirewall, error) {
	var out struct {
		Firewalls []hcFirewall `json:"firewalls"`
	}
	if err := c.do(ctx, http.MethodGet, "/firewalls?per_page=50&label_selector="+url.QueryEscape(selector), nil, &out); err != nil {
		return nil, err
	}
	return out.Firewalls, nil
}

// deleteFirewall retries while the firewall is still attached to a server that is being deleted.
func (c *hcClient) deleteFirewall(ctx context.Context, id int64) error {
	var err error
	for attempt := 0; attempt < 12; attempt++ {
		err = c.do(ctx, http.MethodDelete, "/firewalls/"+strconv.FormatInt(id, 10), nil, nil)
		var he *hcError
		if err == nil || (errors.As(err, &he) && he.Status == http.StatusNotFound) {
			return nil
		}
		if !errors.As(err, &he) || (he.Code != "resource_in_use" && he.Code != "locked") {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(firewallRetryEvery):
		}
	}
	return err
}

// firewallRetryEvery is a variable so tests do not wait.
var firewallRetryEvery = 5 * time.Second
