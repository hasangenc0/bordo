package mcpclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hasangenc0/bordo/agent/internal/tools"
)

const (
	maxResultBytes = 30 * 1024
	maxToolName    = 64
	summaryLimit   = 400
)

var (
	connectTimeout = 30 * time.Second
	restartBackoff = 500 * time.Millisecond
	maxRestarts    = 3

	badNameChars = regexp.MustCompile(`[^a-zA-Z0-9_-]`)
)

// Manager owns the configured MCP servers and turns their tools into tools.Tool values.
type Manager struct {
	// RequireApproval decides whether a tool call waits for the user's approval. When nil, a call is
	// approved by the user unless the tool declares readOnlyHint, or the server config sets
	// autoApprove or lists the tool in autoApproveTools. readOnlyHint is the server's own claim, so
	// only list servers you trust.
	RequireApproval func(server, tool string, readOnly bool) bool
	// CallTimeout bounds one tool call (default 120s).
	CallTimeout time.Duration

	logger *slog.Logger

	mu      sync.RWMutex
	path    string
	cfg     Config
	servers map[string]*server
}

// ServerStatus is one server's state for status displays.
type ServerStatus struct {
	Name      string   `json:"name"`
	Transport string   `json:"transport"`
	State     string   `json:"state"` // connected, connecting, restarting, failed, disabled, needs_auth
	Error     string   `json:"error,omitempty"`
	Tools     int      `json:"tools"`
	Stderr    []string `json:"stderr,omitempty"`
	// URL is the server's address without userinfo or query (HTTP servers only).
	URL string `json:"url,omitempty"`
	// Source is "file" (mcp.json) or "app" (added through AddServer).
	Source string `json:"source"`
	// Auth is "oauth", "header" or "none".
	Auth        string `json:"auth"`
	AutoApprove bool   `json:"auto_approve"`
	// ResourceMetadata and Scope come from the last 401 challenge (needs_auth only).
	ResourceMetadata string `json:"resource_metadata,omitempty"`
	Scope            string `json:"scope,omitempty"`
}

var (
	// ErrServerExists means a server of that name is already configured and cannot be replaced.
	ErrServerExists = errors.New("an MCP server with that name already exists")
	// ErrNoServer means there is no server of that name.
	ErrNoServer = errors.New("no such MCP server")
	// ErrNotAppServer means the operation only applies to servers added through AddServer.
	ErrNotAppServer = errors.New("that MCP server is configured in mcp.json and cannot be changed here")
)

// NewManager returns a Manager with no servers; call LoadFile and Start.
func NewManager(logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Manager{logger: logger, CallTimeout: 120 * time.Second, servers: map[string]*server{}}
}

// LoadFile reads the config file. A missing file means no servers.
func (m *Manager) LoadFile(path string) error {
	cfg, err := readConfigFile(path)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.path, m.cfg = path, cfg
	m.mu.Unlock()
	return nil
}

// Start connects every server of the config file concurrently. A server that fails is recorded in
// Status; it never fails the others. Servers added with AddServer keep running: Start only replaces
// the file-sourced ones (an app server whose name a file server now claims is dropped).
func (m *Manager) Start(ctx context.Context) {
	m.mu.Lock()
	old := m.servers
	m.servers = map[string]*server{}
	var drop, servers []*server
	for name, s := range old {
		if _, clash := m.cfg.Servers[name]; s.source == SourceApp && !clash {
			m.servers[name] = s
			continue
		}
		drop = append(drop, s)
	}
	for name, sc := range m.cfg.Servers {
		s := newServer(m, name, sc)
		m.servers[name] = s
		servers = append(servers, s)
	}
	m.mu.Unlock()
	for _, s := range drop {
		s.close()
	}

	var wg sync.WaitGroup
	for _, s := range servers {
		if s.cfg.Disabled {
			continue
		}
		wg.Add(1)
		go func(s *server) {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, connectTimeout)
			defer cancel()
			if err := s.connect(cctx); err != nil {
				s.setFailed(err)
				m.logger.Warn("mcp server failed to connect", "server", s.name, "error", s.redact(err.Error()))
			}
		}(s)
	}
	wg.Wait()
}

// AddServer configures and connects one server at runtime, leaving every other server alone. A
// connection failure is not an error here: it is recorded in the server's state (a 401 becomes
// needs_auth). An existing app server of the same name is replaced; a server from the config file is
// never overridden.
func (m *Manager) AddServer(ctx context.Context, name string, cfg ServerConfig) error {
	if err := cfg.validate(name); err != nil {
		return err
	}
	m.mu.Lock()
	if _, inFile := m.cfg.Servers[name]; inFile {
		m.mu.Unlock()
		return ErrServerExists
	}
	prev := m.servers[name]
	if prev != nil && prev.source != SourceApp {
		m.mu.Unlock()
		return ErrServerExists
	}
	s := newServer(m, name, cfg)
	s.source = SourceApp
	m.servers[name] = s
	m.mu.Unlock()
	if prev != nil {
		prev.close()
	}
	if cfg.Disabled {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	if err := s.connect(cctx); err != nil {
		s.setFailed(err)
		m.logger.Warn("mcp server failed to connect", "server", name, "error", s.redact(err.Error()))
	}
	return nil
}

// RemoveServer disconnects and forgets a server added with AddServer.
func (m *Manager) RemoveServer(name string) error {
	m.mu.Lock()
	s := m.servers[name]
	if s == nil {
		m.mu.Unlock()
		return ErrNoServer
	}
	if s.source != SourceApp {
		m.mu.Unlock()
		return ErrNotAppServer
	}
	delete(m.servers, name)
	m.mu.Unlock()
	s.close()
	return nil
}

// ReconnectServer drops and re-establishes one server's connection (after a sign-in, for example).
// The outcome is in Status; the error is only for an unknown name.
func (m *Manager) ReconnectServer(ctx context.Context, name string) error {
	s := m.server(name)
	if s == nil {
		return ErrNoServer
	}
	cctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	s.reconnect(cctx)
	return nil
}

// ServerStatus returns one server's status.
func (m *Manager) ServerStatus(name string) (ServerStatus, bool) {
	s := m.server(name)
	if s == nil {
		return ServerStatus{}, false
	}
	return s.status(), true
}

// Reload re-reads the config file and reconnects everything.
func (m *Manager) Reload(ctx context.Context) {
	m.mu.RLock()
	path := m.path
	m.mu.RUnlock()
	if path != "" {
		if err := m.LoadFile(path); err != nil {
			m.logger.Warn("mcp reload: keeping the previous config", "error", err)
		}
	}
	m.Start(ctx)
}

// Close stops every server.
func (m *Manager) Close() {
	m.mu.Lock()
	old := m.servers
	m.servers = map[string]*server{}
	m.mu.Unlock()
	for _, s := range old {
		s.close()
	}
}

// Status lists the servers, sorted by name.
func (m *Manager) Status() []ServerStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ServerStatus, 0, len(m.servers))
	for _, s := range m.servers {
		out = append(out, s.status())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (m *Manager) server(name string) *server {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.servers[name]
}

func (m *Manager) needsApproval(s *server, tool string, readOnly bool) bool {
	if m.RequireApproval != nil {
		return m.RequireApproval(s.name, tool, readOnly)
	}
	if readOnly || s.cfg.AutoApprove {
		return false
	}
	for _, t := range s.cfg.AutoApproveTools {
		if t == tool {
			return false
		}
	}
	return true
}

// Tools returns the current tools of every connected server.
func (m *Manager) Tools() []*tools.Tool {
	m.mu.RLock()
	names := make([]string, 0, len(m.servers))
	for n := range m.servers {
		names = append(names, n)
	}
	m.mu.RUnlock()
	sort.Strings(names)

	var out []*tools.Tool
	seen := map[string]bool{}
	for _, n := range names {
		s := m.server(n)
		if s == nil {
			continue
		}
		for _, def := range s.toolDefs() {
			name := toolName(n, def.Name)
			if seen[name] {
				name = dedupe(name, n, def.Name)
			}
			seen[name] = true
			out = append(out, m.makeTool(s, def, name))
		}
	}
	return out
}

func (m *Manager) makeTool(s *server, def toolDef, name string) *tools.Tool {
	serverName, toolOrig := s.name, def.Name
	schema := map[string]any{}
	if len(def.InputSchema) > 0 {
		_ = json.Unmarshal(def.InputSchema, &schema)
	}
	if schema == nil {
		schema = map[string]any{}
	}
	if schema["type"] == nil {
		schema["type"] = "object"
	}
	if schema["properties"] == nil {
		schema["properties"] = map[string]any{}
	}
	desc := "[" + serverName + "] " + def.Description
	if def.Description == "" {
		desc = "[" + serverName + "] " + toolOrig
	}
	t := &tools.Tool{
		Name:        name,
		Description: desc,
		Schema:      schema,
		CallFn: func(ctx context.Context, params map[string]any) (any, error) {
			cur := m.server(serverName)
			if cur == nil {
				return nil, fmt.Errorf("mcp server %q is not available", serverName)
			}
			return cur.callTool(ctx, toolOrig, params)
		},
	}
	if m.needsApproval(s, toolOrig, def.readOnly()) {
		t.ApprovalSummary = func(params map[string]any) string {
			b, _ := json.Marshal(params)
			return fmt.Sprintf("%s: %s %s", serverName, toolOrig, truncate(string(b), summaryLimit))
		}
	} else {
		t.AutoApproved = !def.readOnly()
	}
	return t
}

// toolName is mcp__<server>__<tool> with characters outside [a-zA-Z0-9_-] replaced, shortened to
// 64 characters with a stable hash suffix when needed.
func toolName(server, tool string) string {
	full := "mcp__" + server + "__" + badNameChars.ReplaceAllString(tool, "_")
	if len(full) <= maxToolName {
		return full
	}
	sum := sha256.Sum256([]byte(server + "\x00" + tool))
	suffix := "_" + hex.EncodeToString(sum[:4])
	return full[:maxToolName-len(suffix)] + suffix
}

// dedupe makes a name unique when sanitising made two tools collide.
func dedupe(name, server, tool string) string {
	sum := sha256.Sum256([]byte(server + "\x00" + tool))
	suffix := "_" + hex.EncodeToString(sum[:4])
	if len(name)+len(suffix) > maxToolName {
		name = name[:maxToolName-len(suffix)]
	}
	return name + suffix
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !isRuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }

// ── tool results ─────────────────────────────────────────────────────────────

type toolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Annotations struct {
		ReadOnlyHint *bool `json:"readOnlyHint"`
	} `json:"annotations"`
}

func (d toolDef) readOnly() bool {
	return d.Annotations.ReadOnlyHint != nil && *d.Annotations.ReadOnlyHint
}

type callResult struct {
	Content []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Data     string `json:"data"`
		MimeType string `json:"mimeType"`
		URI      string `json:"uri"`
		Name     string `json:"name"`
		Resource *struct {
			URI  string `json:"uri"`
			Text string `json:"text"`
			Blob string `json:"blob"`
			Mime string `json:"mimeType"`
		} `json:"resource"`
	} `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent"`
	IsError           bool            `json:"isError"`
}

// flatten turns a tools/call result into the text the model reads.
func flatten(raw json.RawMessage) (map[string]any, error) {
	var r callResult
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("decoding tool result: %w", err)
	}
	var parts []string
	hasText := false
	for _, c := range r.Content {
		switch c.Type {
		case "text":
			hasText = true
			parts = append(parts, c.Text)
		case "image", "audio":
			parts = append(parts, fmt.Sprintf("[%s: %s, %d bytes base64]", c.Type, c.MimeType, len(c.Data)))
		case "resource":
			if c.Resource != nil && c.Resource.Text != "" {
				hasText = true
				parts = append(parts, c.Resource.Text)
			} else if c.Resource != nil {
				parts = append(parts, fmt.Sprintf("[resource: %s %s]", c.Resource.URI, c.Resource.Mime))
			}
		case "resource_link":
			parts = append(parts, fmt.Sprintf("[resource link: %s %s]", c.URI, c.Name))
		}
	}
	text := strings.Join(parts, "\n")
	if !hasText && len(r.StructuredContent) > 0 && string(r.StructuredContent) != "null" {
		if text != "" {
			text += "\n"
		}
		text += string(r.StructuredContent)
	}
	if len(text) > maxResultBytes {
		text = truncate(text, maxResultBytes) + "\n…[truncated]"
	}
	return map[string]any{"content": text, "is_error": r.IsError}, nil
}
