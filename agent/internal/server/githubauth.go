package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/hasangenc0/bordo/agent/internal/mcpclient"
	"github.com/hasangenc0/bordo/agent/internal/tools"
)

// The GitHub MCP server can sign in with the GitHub login Bordo already holds (the device flow, kept by
// the control plane). The agent asks the control plane for that token when it needs it and uses it as
// the bearer: it is never copied into the vault, the config file or a response, so a refreshed or
// replaced login is picked up without any action in the app.

// githubTokenTTL is how long a fetched token is reused before the control plane is asked again.
// A variable so tests can shorten it.
var githubTokenTTL = 60 * time.Second

// githubLogin is the GitHub login of the control plane.
type githubLogin interface {
	// Token returns the connected account's access token. connected is false (with a nil error) when
	// GitHub is not connected; an error means the control plane could not be asked.
	Token(ctx context.Context) (token string, connected bool, err error)
}

// cpGitHubLogin reads the token from the control plane (GET /v1/github/token).
type cpGitHubLogin struct{ cp *tools.CPClient }

func (c *cpGitHubLogin) Token(ctx context.Context) (string, bool, error) {
	raw, err := c.cp.Get(ctx, "/v1/github/token")
	if err != nil {
		// The client reports non-2xx answers as "control-plane GET <path>: <status> <body>"; the control
		// plane answers 404 when no GitHub login is stored.
		if strings.Contains(err.Error(), ": 404 ") {
			return "", false, nil
		}
		return "", false, errors.New("the control plane could not be reached for the GitHub login")
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Token == "" {
		return "", false, nil
	}
	return out.Token, true, nil
}

// githubTokens is the mcpclient.TokenSource for a server that uses Bordo's GitHub login.
type githubTokens struct {
	login githubLogin
	ttl   time.Duration
	now   func() time.Time

	mu           sync.Mutex
	tok          string
	fetched      time.Time
	rejected     bool // the MCP server refused the token we gave it
	notConnected bool // the control plane has no GitHub login
}

func newGitHubTokens(login githubLogin) *githubTokens {
	return &githubTokens{login: login, ttl: githubTokenTTL, now: time.Now}
}

func (g *githubTokens) Token(ctx context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.tok != "" && g.now().Sub(g.fetched) < g.ttl {
		return g.tok, nil
	}
	tok, connected, err := g.login.Token(ctx)
	switch {
	case err != nil:
		// Generic on purpose: the text of an error from another service never reaches a status or a log.
		return "", errors.New("could not get the GitHub login from the control plane")
	case !connected:
		g.tok, g.notConnected = "", true
		return "", mcpclient.ErrNeedsAuth
	}
	g.tok, g.fetched, g.notConnected = tok, g.now(), false
	return tok, nil
}

// Invalidate is told the MCP server refused rejected: ask the control plane again on the next call,
// which picks up a refreshed or replaced login.
func (g *githubTokens) Invalidate(rejected string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.tok == rejected {
		g.tok = ""
	}
	g.rejected = true
}

// state reports why the server may need attention: the login is gone, or the MCP server refused it.
func (g *githubTokens) state() (notConnected, rejected bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.notConnected, g.rejected
}

// peek is the token currently held, for scrubbing it out of text that leaves the process.
func (g *githubTokens) peek() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.tok
}

// githubSource returns the token source of the server called name, creating it on first use.
func (i *integrations) githubSource(name string) mcpclient.TokenSource {
	i.ghMu.Lock()
	defer i.ghMu.Unlock()
	if src, ok := i.ghSrc[name]; ok {
		return src
	}
	var login githubLogin = unavailableGitHub{}
	if i.gh != nil {
		login = i.gh
	}
	src := newGitHubTokens(login)
	i.ghSrc[name] = src
	return src
}

func (i *integrations) githubSourceFor(name string) *githubTokens {
	i.ghMu.Lock()
	defer i.ghMu.Unlock()
	return i.ghSrc[name]
}

// unavailableGitHub is used when the agent has no control-plane client (tests, odd setups).
type unavailableGitHub struct{}

func (unavailableGitHub) Token(context.Context) (string, bool, error) {
	return "", false, errors.New("GitHub sign-in is not available on this server")
}

// githubHint is what the app shows next to a GitHub server that needs attention. It always names the
// way out: a personal access token.
func (i *integrations) githubHint(name string) string {
	if src := i.githubSourceFor(name); src != nil {
		if notConnected, _ := src.state(); notConnected {
			return "GitHub is not connected to Bordo any more. Connect GitHub again, or use a personal access token instead."
		}
	}
	return "GitHub's MCP server did not accept the token of the connected GitHub account. Use a personal access token instead: remove this server and add GitHub again with a token."
}
