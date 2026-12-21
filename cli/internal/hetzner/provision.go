package hetzner

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrNotManaged is returned when asked to touch a server this tool did not create.
var ErrNotManaged = errors.New("server was not created by 'bordo provision' (missing its label); refusing to touch it")

// Spec describes the server to ensure.
type Spec struct {
	Name       string
	ServerType string
	Image      string
	Location   string
	AllowSSH   bool     // add an inbound TCP 22 rule; otherwise the firewall allows nothing in
	SSHKeys    []string // names or ids of keys already in the Hetzner project
	UserData   string
	// ServerLabels are added to the server only (not the firewall), e.g. to remember what else was
	// created for it. They cannot override the labels this package sets.
	ServerLabels map[string]string
}

// FirewallName is derived from the server name so a re-run finds the same firewall.
func FirewallName(server string) string { return server + "-fw" }

// Rules is the inbound rule set a Spec asks for. By default there are none: the server is reached
// through an outbound tunnel, so nothing needs to be open to the internet.
func (s Spec) Rules() []Rule {
	rules := []Rule{}
	if s.AllowSSH {
		rules = append(rules, Rule{Direction: "in", Protocol: "tcp", Port: "22", SourceIPs: []string{"0.0.0.0/0", "::/0"}})
	}
	return rules
}

func labels(name string) map[string]string {
	return map[string]string{LabelManagedBy: ManagedByValue, "bordo-server": name}
}

func serverLabels(spec Spec) map[string]string {
	l := map[string]string{}
	for k, v := range spec.ServerLabels {
		l[k] = v
	}
	for k, v := range labels(spec.Name) {
		l[k] = v
	}
	return l
}

// Ensure makes the firewall and the server exist, creating only what is missing, so running it
// twice with the same name never makes a second server. It returns created=false when the server
// was already there. A server of that name that this tool did not create is an error.
func (c *Client) Ensure(ctx context.Context, spec Spec) (srv *Server, created bool, err error) {
	existing, err := c.GetServerByName(ctx, spec.Name)
	if err != nil {
		return nil, false, err
	}
	if existing != nil && !existing.Managed() {
		return nil, false, fmt.Errorf("a server named %q already exists and is not managed by bordo: pick another --name", spec.Name)
	}

	fw, err := c.GetFirewallByName(ctx, FirewallName(spec.Name))
	if err != nil {
		return nil, false, err
	}
	switch {
	case fw == nil:
		if fw, err = c.CreateFirewall(ctx, FirewallName(spec.Name), spec.Rules(), labels(spec.Name)); err != nil {
			return nil, false, fmt.Errorf("creating firewall: %w", err)
		}
	case !fw.Managed():
		return nil, false, fmt.Errorf("a firewall named %q already exists and is not managed by bordo", fw.Name)
	default:
		// Converge: a re-run with/without --allow-ssh changes the rules.
		if err := c.SetRules(ctx, fw.ID, spec.Rules()); err != nil {
			return nil, false, fmt.Errorf("updating firewall: %w", err)
		}
	}

	if existing != nil {
		return existing, false, nil
	}
	srv, err = c.CreateServer(ctx, CreateServerReq{
		Name:             spec.Name,
		ServerType:       spec.ServerType,
		Image:            spec.Image,
		Location:         spec.Location,
		UserData:         spec.UserData,
		SSHKeys:          spec.SSHKeys,
		Labels:           serverLabels(spec),
		Firewalls:        []FirewallRef{{Firewall: fw.ID}},
		StartAfterCreate: true,
	})
	if err != nil {
		return nil, false, fmt.Errorf("creating server: %w", err)
	}
	return srv, true, nil
}

// WaitRunning polls until the server reports "running" (the VM is up; cloud-init is still working).
func (c *Client) WaitRunning(ctx context.Context, id int64, every time.Duration) (*Server, error) {
	for {
		s, err := c.GetServer(ctx, id)
		if err != nil {
			return nil, err
		}
		if s.Status == "running" {
			return s, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for the server to start: %w", ctx.Err())
		case <-time.After(every):
		}
	}
}

// Destroy deletes a server this tool created, and its firewall. confirm is asked before anything is
// deleted and may return false to abort. An unlabeled server is refused before confirm is called.
func (c *Client) Destroy(ctx context.Context, name string, confirm func(Server) bool, retryEvery time.Duration) error {
	srv, err := c.GetServerByName(ctx, name)
	if err != nil {
		return err
	}
	if srv == nil {
		return fmt.Errorf("no server named %q", name)
	}
	if !srv.Managed() {
		return ErrNotManaged
	}
	if confirm != nil && !confirm(*srv) {
		return errors.New("aborted")
	}
	if err := c.DeleteServer(ctx, srv.ID); err != nil && !IsNotFound(err) {
		return fmt.Errorf("deleting server: %w", err)
	}

	fw, err := c.GetFirewallByName(ctx, FirewallName(name))
	if err != nil || fw == nil || !fw.Managed() {
		return err // never delete a firewall that is not ours
	}
	// A firewall cannot be deleted while still attached, and the server detaches asynchronously.
	var last error
	for i := 0; i < 20; i++ {
		last = c.DeleteFirewall(ctx, fw.ID)
		if last == nil || IsNotFound(last) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retryEvery):
		}
	}
	return fmt.Errorf("server deleted, but the firewall %q could not be: %w", fw.Name, last)
}
