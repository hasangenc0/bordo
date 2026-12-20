// Package supervisor is a tiny, token-gated service that restarts Bordo's own containers.
//
// Why it exists: secrets are read when a container starts, so a secret changed in Infisical (from a
// phone, say) only applies after a restart, and nothing else in Bordo may touch Docker. This service
// is the one place that does, and it is deliberately narrow:
//
//   - it speaks only the Docker Engine API over the local socket (no docker CLI, no shell, no exec);
//   - the only operations are listing the allow-listed Compose services and restarting them;
//   - the allow-list is fixed in code and never includes the supervisor itself or the sandbox;
//   - every request needs a bearer token, compared in constant time, and the service listens only on
//     a private Compose network shared with the agent.
//
// The Docker socket is root-equivalent on the host. Whoever can call this service cannot do anything
// but restart those four services, but a bug here would be a host takeover, so it is opt-in (the
// "supervisor" Compose profile) and kept small enough to read in one sitting.
//
// It also upgrades the stack (update.go): it compares the running images with the latest release
// manifest, pulls the new ones, recreates the services in dependency order, checks health and rolls
// back by itself when a service does not come up. That adds create/rename/stop/remove of containers
// and image pulls to what it does with the Docker socket, still only for the allow-listed services
// and only with images from Bordo's own ghcr.io repositories. It never recreates itself: it is not
// in the manifest, and a release names the oldest supervisor that may apply it (min_supervisor), so
// an out-of-date supervisor refuses and the owner updates it once by hand
// (docker compose pull bordo-supervisor && docker compose up -d bordo-supervisor).
package supervisor

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// Allowed are the Compose services that may be listed and restarted.
var Allowed = []string{"bordod", "bordo-agent", "bordo-console", "cloudflared"}

const (
	projectLabel = "com.docker.compose.project"
	serviceLabel = "com.docker.compose.service"

	maxRequestBody = 4 << 10
	restartGrace   = 10 // seconds Docker waits before killing a container on restart
)

// Config configures a Server.
type Config struct {
	// Token is the bearer token callers must present. Required.
	Token string
	// SocketPath is the Docker socket (default /var/run/docker.sock).
	SocketPath string
	// Project is the Compose project name. When empty it is read from this container's own labels.
	Project string
	// Cooldown is the minimum time between two restarts of one service (default 10s).
	Cooldown time.Duration
	// Logger receives operational messages (never tokens).
	Logger *slog.Logger
	// HealthURLs optionally maps a service ("bordod", "bordo-agent") to a /healthz URL the updater
	// probes after recreating it, when the supervisor can reach it over a network. Without one the
	// container's own Docker health status is used. Defaults come from BORDO_UPDATE_HEALTH_BORDOD_URL
	// and BORDO_UPDATE_HEALTH_AGENT_URL.
	HealthURLs map[string]string
	// HealthTimeout bounds how long a recreated service has to become healthy (default 120s).
	HealthTimeout time.Duration
	// HealthPoll is the pause between health probes (default 2s).
	HealthPoll time.Duration
	// Settle is how long a service without a Docker health check must stay up without restarting
	// before it counts as healthy (default 8s).
	Settle time.Duration
}

// Server serves the supervisor API.
type Server struct {
	cfg    Config
	docker *http.Client
	// dockerLong has no overall timeout; callers bound it with a context.
	dockerLong *http.Client
	tokenH     [sha256.Size]byte
	allowed    map[string]bool
	log        *slog.Logger

	mu       sync.Mutex
	project  string
	lastKick map[string]time.Time
	wg       sync.WaitGroup
	now      func() time.Time

	upd *updater
}

// New returns a Server. It fails when no token is configured: a supervisor without one would let any
// container on the network restart the stack.
func New(cfg Config) (*Server, error) {
	if len(cfg.Token) < 16 {
		return nil, errors.New("supervisor: BORDO_SUPERVISOR_TOKEN is missing or too short")
	}
	if cfg.SocketPath == "" {
		cfg.SocketPath = "/var/run/docker.sock"
	}
	if cfg.Cooldown <= 0 {
		cfg.Cooldown = 10 * time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	s := &Server{
		cfg:      cfg,
		tokenH:   sha256.Sum256([]byte(cfg.Token)),
		allowed:  map[string]bool{},
		log:      cfg.Logger,
		project:  cfg.Project,
		lastKick: map[string]time.Time{},
		now:      time.Now,
		upd:      newUpdater(cfg),
		docker: &http.Client{
			Timeout: 30 * time.Second,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", cfg.SocketPath)
				},
				DisableKeepAlives: true,
			},
		},
	}
	s.dockerLong = &http.Client{Transport: s.docker.Transport} // image pulls outlast 30 seconds
	for _, n := range Allowed {
		s.allowed[n] = true
	}
	return s, nil
}

// Wait blocks until background restarts have finished (for tests and graceful shutdown).
func (s *Server) Wait() { s.wg.Wait() }

// Handler returns the HTTP handler: GET /healthz, GET /services, POST /restart.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	mux.HandleFunc("GET /services", s.auth(s.handleServices))
	mux.HandleFunc("POST /restart", s.auth(s.handleRestart))
	s.updateRoutes(mux)
	return mux
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		got := sha256.Sum256([]byte(tok))
		if !ok || subtle.ConstantTimeCompare(got[:], s.tokenH[:]) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// ---- Docker Engine API (the only three calls this service makes) ----

type container struct {
	ID     string            `json:"Id"`
	State  string            `json:"State"`
	Status string            `json:"Status"`
	Labels map[string]string `json:"Labels"`
	// Created lets find prefer the newest container while an update has an old one parked beside it.
	Created int64 `json:"Created"`
}

func (s *Server) dockerDo(ctx context.Context, method, path string, q url.Values, out any) (int, error) {
	u := "http://docker" + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return 0, err
	}
	resp, err := s.docker.Do(req)
	if err != nil {
		return 0, fmt.Errorf("docker socket: %w", errors.Unwrap(err))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("docker answered %d", resp.StatusCode)
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decoding docker response: %w", err)
		}
	}
	return resp.StatusCode, nil
}

// projectName is the Compose project this stack runs under: configured, or read once from this
// container's own labels (a container's hostname is its short ID by default).
func (s *Server) projectName(ctx context.Context) (string, error) {
	s.mu.Lock()
	p := s.project
	s.mu.Unlock()
	if p != "" {
		return p, nil
	}
	host, err := os.Hostname()
	if err != nil || host == "" {
		return "", errors.New("cannot tell which Compose project this is: set BORDO_COMPOSE_PROJECT")
	}
	var self struct {
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	if _, err := s.dockerDo(ctx, http.MethodGet, "/containers/"+url.PathEscape(host)+"/json", nil, &self); err != nil {
		return "", fmt.Errorf("cannot tell which Compose project this is (%v): set BORDO_COMPOSE_PROJECT", err)
	}
	p = self.Config.Labels[projectLabel]
	if p == "" {
		return "", errors.New("this container has no Compose project label: set BORDO_COMPOSE_PROJECT")
	}
	s.mu.Lock()
	s.project = p
	s.mu.Unlock()
	return p, nil
}

// find returns the container of one allow-listed service, or nil.
func (s *Server) find(ctx context.Context, project, service string) (*container, error) {
	f, _ := json.Marshal(map[string][]string{"label": {projectLabel + "=" + project, serviceLabel + "=" + service}})
	q := url.Values{"all": {"true"}, "filters": {string(f)}}
	var list []container
	if _, err := s.dockerDo(ctx, http.MethodGet, "/containers/json", q, &list); err != nil {
		return nil, err
	}
	var best *container
	for i := range list {
		// The filter is a prefix-free label match, but verify: never act on anything else.
		if list[i].Labels[projectLabel] == project && list[i].Labels[serviceLabel] == service &&
			(best == nil || list[i].Created > best.Created) {
			best = &list[i]
		}
	}
	return best, nil
}

// ---- handlers ----

// ServiceInfo is one entry of GET /services.
type ServiceInfo struct {
	Name          string `json:"name"`
	State         string `json:"state"` // running, restarting, exited, ..., or absent (no container)
	Status        string `json:"status,omitempty"`
	UptimeSeconds int64  `json:"uptime_seconds,omitempty"`
}

func (s *Server) handleServices(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	project, err := s.projectName(ctx)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	out := make([]ServiceInfo, 0, len(Allowed))
	for _, name := range Allowed {
		c, err := s.find(ctx, project, name)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		info := ServiceInfo{Name: name, State: "absent"}
		if c != nil {
			info.State, info.Status = c.State, c.Status
			if c.State == "running" {
				var in struct {
					State struct {
						StartedAt string `json:"StartedAt"`
					} `json:"State"`
				}
				if _, err := s.dockerDo(ctx, http.MethodGet, "/containers/"+c.ID+"/json", nil, &in); err == nil {
					if t, err := time.Parse(time.RFC3339Nano, in.State.StartedAt); err == nil {
						info.UptimeSeconds = int64(s.now().Sub(t).Seconds())
					}
				}
			}
		}
		out = append(out, info)
	}
	writeJSON(w, http.StatusOK, map[string]any{"services": out})
}

type restartRequest struct {
	Services []string `json:"services"`
}

func (s *Server) handleRestart(w http.ResponseWriter, r *http.Request) {
	var req restartRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	names, err := s.validate(req.Services)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	project, err := s.projectName(ctx)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	// Resolve every container first: either all can be restarted or none is touched.
	ids := make([]string, len(names))
	for i, n := range names {
		c, err := s.find(ctx, project, n)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		if c == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no container for service " + n + " (is it part of this stack and started?)"})
			return
		}
		ids[i] = c.ID
	}
	// Rate limit per service, also all-or-nothing.
	s.mu.Lock()
	now := s.now()
	for _, n := range names {
		if last, ok := s.lastKick[n]; ok && now.Sub(last) < s.cfg.Cooldown {
			wait := int((s.cfg.Cooldown - now.Sub(last)).Seconds()) + 1
			s.mu.Unlock()
			w.Header().Set("Retry-After", fmt.Sprint(wait))
			writeJSON(w, http.StatusConflict, map[string]any{"error": n + " was restarted a moment ago; wait before restarting it again", "retry_after_seconds": wait})
			return
		}
	}
	for _, n := range names {
		s.lastKick[n] = now
	}
	s.mu.Unlock()

	// Answer first: restarting the agent kills the caller, and its connection must not be what
	// decides whether the restart happens.
	writeJSON(w, http.StatusAccepted, map[string]any{"restarting": names})
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		time.Sleep(200 * time.Millisecond) // let the response leave
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		for i, n := range names {
			path := "/containers/" + ids[i] + "/restart"
			if _, err := s.dockerDo(ctx, http.MethodPost, path, url.Values{"t": {fmt.Sprint(restartGrace)}}, nil); err != nil {
				s.log.Error("restart failed", "service", n, "error", err)
				continue
			}
			s.log.Info("restarted", "service", n)
		}
	}()
}

// validate checks the names against the allow-list, removes duplicates and orders them so the agent
// (which calls this service) is restarted last, after everything it asked for.
func (s *Server) validate(in []string) ([]string, error) {
	if len(in) == 0 || len(in) > len(Allowed) {
		return nil, fmt.Errorf("services must list between 1 and %d names", len(Allowed))
	}
	seen := map[string]bool{}
	var names []string
	for _, n := range in {
		switch {
		case n == "bordo-supervisor" || n == "bordo-sandbox":
			return nil, fmt.Errorf("%s cannot be restarted from here", n)
		case !s.allowed[n]:
			return nil, fmt.Errorf("unknown service %q (allowed: %s)", n, strings.Join(Allowed, ", "))
		}
		if !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	sort.SliceStable(names, func(i, j int) bool { return names[i] != "bordo-agent" && names[j] == "bordo-agent" })
	return names, nil
}
