// Package mcpclient connects the agent to MCP servers (stdio or streamable HTTP) and exposes their
// tools as tools.Tool values named mcp__<server>__<tool>.
//
// The config file has the same shape as Claude Code's .mcp.json.
package mcpclient

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
)

var (
	serverNameRe = regexp.MustCompile(`^[a-z0-9_-]+$`)
	envVarRe     = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)
)

// Config is the file format: {"mcpServers": {"name": {...}}}.
type Config struct {
	Servers map[string]ServerConfig `json:"mcpServers"`
}

// ServerConfig describes one MCP server. A server with Command is a stdio server; one with URL is a
// streamable HTTP server.
type ServerConfig struct {
	Type    string            `json:"type,omitempty"` // "stdio", "http" or "streamable-http"; inferred when empty
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Cwd     string            `json:"cwd,omitempty"`

	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	// Auth supplies a bearer token per request (OAuth). It is set in code, never read from the file.
	Auth TokenSource `json:"-"`
	// Trusted lets an HTTP server live on a private or loopback address. Without it those addresses
	// are refused when dialled, so a config (or a redirect) cannot aim the agent at internal services.
	Trusted bool `json:"trusted,omitempty"`

	Disabled bool `json:"disabled,omitempty"`
	// AutoApprove skips the approval card for every tool of this server; AutoApproveTools for the
	// named tools only.
	AutoApprove      bool     `json:"autoApprove,omitempty"`
	AutoApproveTools []string `json:"autoApproveTools,omitempty"`
}

func (c ServerConfig) transport() string {
	switch c.Type {
	case "stdio":
		return "stdio"
	case "http", "streamable-http", "streamableHttp":
		return "http"
	case "":
		if c.URL != "" {
			return "http"
		}
		return "stdio"
	}
	return c.Type
}

// authKind says how the server is authenticated, for status displays: oauth (a token source),
// header (static headers, typically a token) or none.
func (c ServerConfig) authKind() string {
	switch {
	case c.Auth != nil:
		return "oauth"
	case len(c.Headers) > 0:
		return "header"
	}
	return "none"
}

func (c ServerConfig) validate(name string) error {
	if !serverNameRe.MatchString(name) {
		return fmt.Errorf("mcp server name %q must match %s", name, serverNameRe)
	}
	switch c.transport() {
	case "stdio":
		if strings.TrimSpace(c.Command) == "" {
			return fmt.Errorf("mcp server %q: command is required", name)
		}
	case "http":
		if strings.TrimSpace(c.URL) == "" {
			return fmt.Errorf("mcp server %q: url is required", name)
		}
	default:
		return fmt.Errorf("mcp server %q: unsupported type %q (use stdio or http)", name, c.Type)
	}
	return nil
}

// expand returns a copy with ${VAR} replaced from the process environment.
func (c ServerConfig) expand() ServerConfig {
	out := c
	out.Command = expandVars(c.Command)
	out.Cwd = expandVars(c.Cwd)
	out.URL = expandVars(c.URL)
	out.Args = make([]string, len(c.Args))
	for i, a := range c.Args {
		out.Args[i] = expandVars(a)
	}
	out.Env = make(map[string]string, len(c.Env))
	for k, v := range c.Env {
		out.Env[k] = expandVars(v)
	}
	out.Headers = make(map[string]string, len(c.Headers))
	for k, v := range c.Headers {
		out.Headers[k] = expandVars(v)
	}
	return out
}

func expandVars(s string) string {
	if !strings.Contains(s, "${") {
		return s
	}
	return envVarRe.ReplaceAllStringFunc(s, func(m string) string {
		return os.Getenv(envVarRe.FindStringSubmatch(m)[1])
	})
}

func parseConfig(data []byte) (Config, error) {
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("parsing mcp config: %w", err)
	}
	for name, sc := range cfg.Servers {
		if err := sc.validate(name); err != nil {
			return Config{}, err
		}
	}
	return cfg, nil
}

func readConfigFile(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Config{}, nil
	}
	if err != nil {
		return Config{}, err
	}
	return parseConfig(data)
}
