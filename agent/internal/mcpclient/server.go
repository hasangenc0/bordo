package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sync"
	"time"
)

const (
	protocolVersion = "2025-06-18"
	clientName      = "bordo-agent"
)

var supportedVersions = map[string]bool{"2025-06-18": true, "2025-03-26": true, "2024-11-05": true}

const (
	stateConnecting = "connecting"
	stateConnected  = "connected"
	stateRestarting = "restarting"
	stateFailed     = "failed"
	stateDisabled   = "disabled"
	// stateNeedsAuth means the server answered 401 and no token (or no renewable one) is available:
	// the user has to sign in. It is not a failure of the server.
	stateNeedsAuth = "needs_auth"

	// SourceFile marks servers from mcp.json, SourceApp servers added at runtime through AddServer.
	SourceFile = "file"
	SourceApp  = "app"
)

// server is one configured MCP server and its live connection.
type server struct {
	m      *Manager
	name   string
	cfg    ServerConfig
	source string
	stderr *ring

	mu      sync.Mutex
	cl      *client
	state   string
	err     string
	tools   []toolDef
	closing bool
	// challenge is the last 401 challenge, kept for sign-in discovery.
	challenge *AuthRequiredError
}

func newServer(m *Manager, name string, cfg ServerConfig) *server {
	s := &server{m: m, name: name, cfg: cfg, source: SourceFile, stderr: &ring{}, state: stateConnecting}
	if cfg.Disabled {
		s.state = stateDisabled
	}
	return s
}

func (s *server) status() ServerStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := ServerStatus{
		Name: s.name, Transport: s.cfg.transport(), State: s.state, Error: s.err,
		Tools: len(s.tools), Stderr: s.stderr.last(),
		URL: redactURL(s.cfg.URL), Source: s.source, Auth: s.cfg.authKind(),
		AutoApprove: s.cfg.AutoApprove,
	}
	if s.challenge != nil {
		st.ResourceMetadata, st.Scope = s.challenge.ResourceMetadata, s.challenge.Scope
	}
	return st
}

// redactURL drops what a URL may carry as a credential: userinfo, query and fragment.
func redactURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(expandVars(raw))
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host + u.EscapedPath()
}

// setFailed records why a connection failed. A 401 is not a failure of the server: the state is
// needs_auth and the challenge is kept so the app can start the sign-in.
func (s *server) setFailed(err error) {
	var ar *AuthRequiredError
	s.mu.Lock()
	defer s.mu.Unlock()
	if errors.As(err, &ar) {
		s.state, s.err, s.challenge = stateNeedsAuth, ar.Error(), ar
		return
	}
	s.state, s.err = stateFailed, s.redact(err.Error())
}

func (s *server) toolDefs() []toolDef {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != stateConnected {
		return nil
	}
	return append([]toolDef(nil), s.tools...)
}

func (s *server) client() *client {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cl
}

// connect starts the transport, runs the handshake and loads the tool list.
func (s *server) connect(ctx context.Context) error {
	cfg := s.cfg.expand()
	c := newClient()
	c.onNotify = func(method string, _ json.RawMessage) {
		if method == "notifications/tools/list_changed" {
			go s.refresh(c)
		}
	}
	switch cfg.transport() {
	case "stdio":
		// Hold incoming messages until c.tr is set: answering a server request needs it.
		ready := make(chan struct{})
		tr, err := startStdio(cfg, s.stderr, func(b []byte) { <-ready; c.deliver(b) }, c.fail)
		if err != nil {
			return fmt.Errorf("starting %q: %w", cfg.Command, err)
		}
		c.tr = tr
		close(ready)
	default:
		c.tr = newHTTPTransport(cfg, c.deliver)
	}

	fail := func(err error) error {
		c.close()
		return err
	}
	raw, err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": clientName, "version": "1"},
	})
	if err != nil {
		return fail(err)
	}
	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := json.Unmarshal(raw, &init); err != nil {
		return fail(fmt.Errorf("initialize: %w", err))
	}
	if !supportedVersions[init.ProtocolVersion] {
		return fail(fmt.Errorf("server speaks unsupported MCP version %q", init.ProtocolVersion))
	}
	if h, ok := c.tr.(*httpTransport); ok {
		h.setProtocol(init.ProtocolVersion)
	}
	if err := c.notify(ctx, "notifications/initialized", nil); err != nil {
		return fail(err)
	}
	defs, err := listTools(ctx, c)
	if err != nil {
		return fail(err)
	}

	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		c.close()
		return errClosed
	}
	s.cl, s.tools, s.state, s.err, s.challenge = c, defs, stateConnected, "", nil
	s.mu.Unlock()
	if cfg.transport() == "stdio" {
		go s.watch(c)
	}
	return nil
}

func listTools(ctx context.Context, c *client) ([]toolDef, error) {
	var all []toolDef
	cursor := ""
	for page := 0; page < 100; page++ {
		var params any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		}
		raw, err := c.call(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var res struct {
			Tools      []toolDef `json:"tools"`
			NextCursor string    `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return nil, fmt.Errorf("tools/list: %w", err)
		}
		all = append(all, res.Tools...)
		if res.NextCursor == "" {
			return all, nil
		}
		cursor = res.NextCursor
	}
	return all, nil
}

// refresh reloads the tool list after the server said it changed.
func (s *server) refresh(c *client) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	defs, err := listTools(ctx, c)
	if err != nil {
		s.m.logger.Warn("mcp tools refresh failed", "server", s.name, "error", err)
		return
	}
	s.mu.Lock()
	if s.cl == c {
		s.tools = defs
	}
	s.mu.Unlock()
}

// watch restarts a stdio server that exited, with backoff, a few times in a row.
func (s *server) watch(c *client) {
	<-c.done
	s.mu.Lock()
	if s.closing || s.cl != c {
		s.mu.Unlock()
		return
	}
	s.cl, s.state, s.err = nil, stateRestarting, "server exited: "+c.doneErr.Error()
	s.mu.Unlock()
	s.m.logger.Warn("mcp server exited", "server", s.name, "error", c.doneErr)

	backoff := restartBackoff
	for i := 0; i < maxRestarts; i++ {
		time.Sleep(backoff)
		backoff *= 2
		s.mu.Lock()
		stop := s.closing
		s.mu.Unlock()
		if stop {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), connectTimeout)
		err := s.connect(ctx)
		cancel()
		if err == nil {
			s.m.logger.Info("mcp server restarted", "server", s.name)
			return
		}
		s.m.logger.Warn("mcp server restart failed", "server", s.name, "attempt", i+1, "error", err)
		s.mu.Lock()
		s.err = err.Error()
		s.mu.Unlock()
	}
	s.mu.Lock()
	if !s.closing {
		s.state = stateFailed
	}
	s.mu.Unlock()
}

// reconnect drops the current connection and connects again, recording a failure in the state. A
// server that was closed for good (removed) stays closed.
func (s *server) reconnect(ctx context.Context) {
	s.mu.Lock()
	if s.closing || s.cfg.Disabled {
		s.mu.Unlock()
		return
	}
	c := s.cl
	s.cl, s.state, s.err, s.tools = nil, stateConnecting, "", nil
	s.mu.Unlock()
	if c != nil {
		c.close()
	}
	if err := s.connect(ctx); err != nil {
		s.setFailed(err)
	}
}

func (s *server) close() {
	s.mu.Lock()
	s.closing = true
	c := s.cl
	s.cl = nil
	s.mu.Unlock()
	if c != nil {
		c.close()
	}
}

// callTool runs tools/call and flattens the result. A tool that reports isError comes back as a
// normal result with is_error set, so the model can read the message and recover.
func (s *server) callTool(ctx context.Context, tool string, args map[string]any) (any, error) {
	for attempt := 0; ; attempt++ {
		c := s.client()
		if c == nil {
			s.mu.Lock()
			st, e := s.state, s.err
			s.mu.Unlock()
			return nil, fmt.Errorf("mcp server %q is %s: %s", s.name, st, e)
		}
		timeout := s.m.CallTimeout
		if timeout <= 0 {
			timeout = 120 * time.Second
		}
		cctx, cancel := context.WithTimeout(ctx, timeout)
		if args == nil {
			args = map[string]any{}
		}
		raw, err := c.call(cctx, "tools/call", map[string]any{"name": tool, "arguments": args})
		cancel()
		if errors.Is(err, errSessionExpired) && attempt == 0 {
			// The HTTP session was dropped on the server side: start a new one and retry once.
			c.close()
			rctx, rcancel := context.WithTimeout(ctx, connectTimeout)
			rerr := s.connect(rctx)
			rcancel()
			if rerr != nil {
				return nil, rerr
			}
			continue
		}
		var ar *AuthRequiredError
		if errors.As(err, &ar) {
			// The sign-in was lost (revoked, or the refresh failed): stop offering the tools.
			s.mu.Lock()
			if s.cl == c {
				s.cl, s.tools = nil, nil
			}
			s.mu.Unlock()
			c.close()
			s.setFailed(err)
			return nil, fmt.Errorf("mcp server %q needs sign-in again", s.name)
		}
		if err != nil {
			return nil, err
		}
		return flatten(raw)
	}
}
