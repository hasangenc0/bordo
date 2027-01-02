// Package server implements the bordo-agent HTTP server.
package server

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
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/hasangenc0/bordo/agent/internal/chatstore"
	"github.com/hasangenc0/bordo/agent/internal/harness"
	"github.com/hasangenc0/bordo/agent/internal/mcpclient"
	"github.com/hasangenc0/bordo/agent/internal/pairing"
	"github.com/hasangenc0/bordo/agent/internal/push"
	"github.com/hasangenc0/bordo/agent/internal/selfcare"
	"github.com/hasangenc0/bordo/agent/internal/tools"
)

// Config holds agent server configuration.
type Config struct {
	Port     int
	APIKey   string
	LogLevel string
}

// Server is the bordo-agent HTTP server.
type Server struct {
	cfg      Config
	logger   *slog.Logger
	router   *chi.Mux
	http     *http.Server
	sessions *SessionStore
	tools    *tools.ToolRegistry
	llm      *LLMClient
	upgrader websocket.Upgrader
	chats    *chatstore.Store
	cpClient *tools.CPClient
	runs     *runs
	swarm    swarmState // sub-agents (swarm.go)
	push     *push.Notifier
	pair     *pairing.Manager // paired phones; see pair.go
	accepted idSet            // client message ids already taken, so a resend does not run twice

	// The harness (ADR-0007): standing instructions, skills, MCP servers and sub-agents.
	home      string
	skills    *harness.Skills
	memory    *harness.Memory
	mcp       *mcpclient.Manager
	subagents *harness.SubAgents
	work      *tools.WorkTools

	// Managed from the phone app (ADR-0009): MCP servers and their sign-in, and service operations.
	integ *integrations
	ops   *ops
	sched *schedulerState
	care  *selfcare.Service

	// Lazy LLM-config refresh: the agent may start before 'bordo setup'
	// stores the key, and the key can change later. These let handleChat
	// re-fetch runtime-config from the control plane on demand (throttled).
	cpURL           string
	cpToken         string
	providerFromEnv bool // DEEPSEEK_API_KEY set in env — never override
	provMu          sync.Mutex
	provFetched     time.Time
	orActive        bool   // an OpenRouter sign-in is in use (guarded by provMu)
	or              orFlow // sign-ins waiting for OpenRouter to send the user back
}

// Run creates and starts the server, blocking until ctx is cancelled.
func Run(ctx context.Context, cfg Config) error {
	if cfg.Port == 0 {
		cfg.Port = 7402
	}

	cpURL := os.Getenv("BORDO_CP_URL")
	if cpURL == "" {
		cpURL = "http://localhost:7401"
	}
	cpToken := os.Getenv("BORDO_TOKEN")
	cpClient := tools.NewCPClient(cpURL, cpToken)

	// Fetch LLM config from bordod if not already set via env.
	// This lets the admin configure the AI key once via the setup wizard
	// rather than needing it in docker-compose env vars.
	if cfg.APIKey == "" {
		if rc, err := fetchRuntimeConfig(cpURL, cpToken); err == nil {
			if cfg.APIKey == "" {
				cfg.APIKey = rc.DeepSeekAPIKey
			}
			if os.Getenv("BORDO_LLM_MODEL") == "" && rc.LLMModel != "" {
				os.Setenv("BORDO_LLM_MODEL", rc.LLMModel)
			}
			if os.Getenv("BORDO_LLM_URL") == "" && rc.LLMURL != "" {
				os.Setenv("BORDO_LLM_URL", rc.LLMURL)
			}
		}
	}

	chatDBPath := os.Getenv("BORDO_CHAT_DB")
	if chatDBPath == "" {
		home, _ := os.UserHomeDir()
		chatDBPath = filepath.Join(home, ".bordo", "agent-chats.db")
	}
	chatDB, err := chatstore.Open(chatDBPath)
	if err != nil {
		return fmt.Errorf("open chat store: %w", err)
	}

	s := &Server{
		cfg:             cfg,
		logger:          newLogger(cfg.LogLevel),
		router:          chi.NewRouter(),
		sessions:        NewSessionStore(),
		tools:           tools.NewBordoToolRegistry(cpClient),
		llm:             NewLLMClient(cfg.APIKey),
		chats:           chatDB,
		cpClient:        cpClient,
		runs:            newRuns(),
		cpURL:           cpURL,
		cpToken:         cpToken,
		providerFromEnv: os.Getenv("DEEPSEEK_API_KEY") != "",
		upgrader: websocket.Upgrader{
			CheckOrigin: func(r *http.Request) bool { return true },
		},
	}

	s.tools.Register(tools.WebSearchTool(os.Getenv("BORDO_SEARCH_URL"), s.searchKey))

	s.mcp = mcpclient.NewManager(s.logger)
	s.registerHarnessTools()
	if err := s.mcp.LoadFile(filepath.Join(s.home, "mcp.json")); err != nil {
		s.logger.Error("reading mcp.json", "error", err)
	}
	if integ, err := newIntegrations(s); err != nil {
		s.logger.Error("integrations unavailable", "error", err)
	} else {
		s.integ = integ
		tools.EnableGitHubForAgent = s.enableGitHubForAgent
	}
	s.initPairing()
	s.initOpenRouter()
	s.ops = newOps(s)
	s.initSchedules(ctx)
	s.initSelfcare(ctx)
	go s.mcp.Start(ctx)
	defer s.mcp.Close()

	// Remove checkouts of deleted projects and clean ones unused for 30 days.
	go s.tools.Code.Janitor(ctx, 6*time.Hour, 30*24*time.Hour)

	s.router.Use(middleware.RequestID)
	s.router.Use(middleware.Recoverer)

	agentToken := os.Getenv("BORDO_AGENT_TOKEN")
	s.router.Use(s.authMiddleware(agentToken))

	s.pairRoutes(s.router)
	s.router.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	s.router.Get("/ws/chat", s.handleChat)
	s.router.Get("/sessions", s.handleListSessions)
	// MCP endpoints
	s.router.Get("/mcp", s.handleMCPManifest)
	s.router.Post("/mcp", s.handleMCP)
	s.router.Post("/mcp/call", s.handleMCPCall)
	s.router.Get("/mcp/tools", s.handleListTools)
	if s.integ != nil {
		s.integ.routes(s.router)
	}
	s.ops.routes(s.router)
	s.scheduleRoutes(s.router)
	s.router.Get("/mcp/servers", s.handleMCPServers)
	s.router.Post("/mcp/servers/reload", s.handleMCPReload)
	s.router.Post("/mcp/tools/{name}", s.handleCallTool)

	// Chat persistence routes
	s.router.Get("/commands", s.handleCommands)
	s.router.Get("/usage", s.handleUsage)
	s.router.Get("/chats", s.handleListChats)
	s.router.Post("/chats", s.handleCreateChat)
	s.router.Get("/chats/{id}", s.handleGetChat)
	s.router.Delete("/chats/{id}", s.handleDeleteChat)
	s.router.Get("/chats/{id}/images/{name}", s.handleChatImage)
	s.router.Put("/chats/{id}/title", s.handleUpdateChatTitle)
	s.router.Post("/chats/{id}/truncate", s.handleTruncateChat)
	s.router.Post("/chats/{id}/fork", s.handleForkChat)

	// Approval shortcuts (proxy to control plane)
	s.router.Get("/push/status", s.handlePushStatus)
	s.router.Post("/push/register", s.handlePushRegister)
	s.router.Post("/push/test", s.handlePushTest)
	s.router.Delete("/push/register", s.handlePushUnregister)

	// Model provider: sign in with OpenRouter instead of pasting a key
	s.router.Get("/llm/status", s.handleLLMStatus)
	s.router.Post("/llm/openrouter/start", s.handleOpenRouterStart)
	s.router.Get(orCallbackPath, s.handleOpenRouterCallback)
	s.router.Delete("/llm/openrouter", s.handleOpenRouterDisconnect)

	// Cloudflare connection, repaired from the phone app
	s.router.Get("/cloudflare/status", s.handleCloudflareStatus)
	s.router.Put("/cloudflare/token", s.handleCloudflareToken)
	s.router.Delete("/cloudflare/token", s.handleCloudflareDisconnect)

	s.router.Post("/approvals/{id}/approve", s.makeApprovalHandler("approve"))
	s.router.Post("/approvals/{id}/reject", s.makeApprovalHandler("reject"))

	// Passthrough proxy: all /v1/* requests go to the control plane
	s.router.Mount("/v1", s.handleCPProxy())

	s.http = &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Port),
		Handler:           s.router,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ln, err := net.Listen("tcp", s.http.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", s.http.Addr, err)
	}
	s.logger.Info("bordo-agent listening", "addr", s.http.Addr)

	errCh := make(chan error, 1)
	go func() {
		if err := s.http.Serve(ln); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		s.logger.Info("bordo-agent shutting down")
		s.runs.stopAll() // let each run record that it was interrupted
		time.Sleep(500 * time.Millisecond)
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return s.http.Shutdown(shutCtx)
	}
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"sessions": s.sessions.List(),
	})
}

func (s *Server) handleListChats(w http.ResponseWriter, r *http.Request) {
	sessions, err := s.chats.ListSessions(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if sessions == nil {
		sessions = []chatstore.ChatSession{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"chats": sessions})
}

func (s *Server) handleCreateChat(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Title string `json:"title"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	id := uuid.New().String()
	if err := s.chats.CreateSession(r.Context(), id, req.Title); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	sess, _ := s.chats.GetSession(r.Context(), id)
	writeJSON(w, http.StatusCreated, sess)
}

func (s *Server) handleGetChat(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	sess, err := s.chats.GetSession(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if sess == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	msgs, _ := s.chats.GetMessages(r.Context(), id)
	if msgs == nil {
		msgs = []chatstore.ChatMessage{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"session": sess, "messages": msgs})
}

func (s *Server) handleDeleteChat(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	s.stopChildren(id) // its sub-agents go with it
	if err := s.chats.DeleteSession(r.Context(), id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.runs.forget(id)
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (s *Server) handleUpdateChatTitle(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req struct {
		Title string `json:"title"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Title == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "title required"})
		return
	}
	if err := s.chats.UpdateTitle(r.Context(), id, req.Title); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	var req MCPRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, MCPResponse{Error: "invalid request"})
		return
	}

	tool := s.tools.Get(req.Tool)
	if tool == nil {
		writeJSON(w, http.StatusNotFound, MCPResponse{Error: "tool not found: " + req.Tool})
		return
	}

	result, err := tool.Call(r.Context(), req.Params)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, MCPResponse{Error: err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, MCPResponse{Result: result})
}

func (s *Server) handleListTools(w http.ResponseWriter, r *http.Request) {
	type toolInfo struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Schema      map[string]any `json:"schema,omitempty"`
	}
	all := s.tools.List()
	out := make([]toolInfo, 0, len(all))
	for _, t := range all {
		out = append(out, toolInfo{Name: t.Name, Description: t.Description, Schema: t.Schema})
	}
	writeJSON(w, http.StatusOK, map[string]any{"tools": out})
}

func (s *Server) handleCallTool(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	tool := s.tools.Get(name)
	if tool == nil {
		writeJSON(w, http.StatusNotFound, MCPResponse{Error: "tool not found: " + name})
		return
	}
	var params map[string]any
	if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
		params = map[string]any{}
	}
	result, err := tool.Call(r.Context(), params)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, MCPResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, MCPResponse{Result: result})
}

// handleMCPManifest returns the MCP server manifest at GET /mcp.
func (s *Server) handleMCPManifest(w http.ResponseWriter, r *http.Request) {
	type toolInfo struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Schema      map[string]any `json:"schema,omitempty"`
	}
	all := s.tools.List()
	out := make([]toolInfo, 0, len(all))
	for _, t := range all {
		out = append(out, toolInfo{Name: t.Name, Description: t.Description, Schema: t.Schema})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"protocol":    "mcp/1.0",
		"name":        "bordo",
		"description": "Bordo software factory — deploy, build, observe your services",
		"tools":       out,
	})
}

// handleMCPCall handles POST /mcp/call with {"tool":"<name>","arguments":{...}}.
func (s *Server) handleMCPCall(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Tool      string         `json:"tool"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, MCPResponse{Error: "invalid request"})
		return
	}
	tool := s.tools.Get(req.Tool)
	if tool == nil {
		writeJSON(w, http.StatusNotFound, MCPResponse{Error: "tool not found: " + req.Tool})
		return
	}
	if req.Arguments == nil {
		req.Arguments = map[string]any{}
	}
	result, err := tool.Call(r.Context(), req.Arguments)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, MCPResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"result": result})
}

// handleCPProxy returns an http.Handler that proxies all requests to the control plane.
// chi's Mount does not rewrite r.URL.Path (only the routing context), so the
// /v1 prefix is still present and must be stripped before re-prefixing.
func (s *Server) handleCPProxy() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		subPath := strings.TrimPrefix(r.URL.Path, "/v1")
		if subPath == "" {
			subPath = "/"
		}
		target := s.cpClient.BaseURL + "/v1" + subPath
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		req, err := http.NewRequestWithContext(r.Context(), r.Method, target, r.Body)
		if err != nil {
			http.Error(w, "proxy error", http.StatusBadGateway)
			return
		}
		req.Header = r.Header.Clone()
		if s.cpClient.Token != "" {
			req.Header.Set("Authorization", "Bearer "+s.cpClient.Token)
		}
		req.Header.Del("Host")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, "upstream unavailable", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vv := range resp.Header {
			for _, v := range vv {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})
}

// makeApprovalHandler returns a handler that proxies approval/rejection to the control plane.
func (s *Server) makeApprovalHandler(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		target := s.cpClient.BaseURL + "/v1/approvals/" + id + "/" + action
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target, r.Body)
		if err != nil {
			http.Error(w, "proxy error", http.StatusBadGateway)
			return
		}
		req.Header = r.Header.Clone()
		if s.cpClient.Token != "" {
			req.Header.Set("Authorization", "Bearer "+s.cpClient.Token)
		}
		req.Header.Del("Host")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, "upstream unavailable", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vv := range resp.Header {
			for _, v := range vv {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}
}

// actionKindFromTool maps a tool name to an action kind.
func actionKindFromTool(name string) string {
	switch {
	case strings.HasPrefix(name, "deploy") || name == "rollback":
		if name == "rollback" {
			return "rollback"
		}
		return "deploy"
	case strings.HasPrefix(name, "build"):
		return "build"
	case strings.HasPrefix(name, "delete"):
		return "delete"
	case strings.HasPrefix(name, "restart"):
		return "restart"
	case name == "code_merge_pr":
		return "merge"
	default:
		return name
	}
}

// actionTargetFromInput extracts a human-readable target from tool arguments.
func actionTargetFromInput(input map[string]any) string {
	for _, key := range []string{"project_id", "service_id", "name", "id", "region"} {
		if v, ok := input[key]; ok {
			return fmt.Sprintf("%v", v)
		}
	}
	return ""
}

// searchKey is the API key for web_search: BORDO_SEARCH_API_KEY if set, otherwise the LLM key when
// the LLM endpoint is DeepSeek's own (the search API shares its key). A gateway-issued LLM token
// is not a DeepSeek key, so it is never sent there.
func (s *Server) searchKey() string {
	if k := os.Getenv("BORDO_SEARCH_API_KEY"); k != "" {
		return k
	}
	s.provMu.Lock()
	defer s.provMu.Unlock()
	if u, err := url.Parse(s.llm.APIURL); err == nil && u.Hostname() == "api.deepseek.com" {
		return s.llm.Token
	}
	return ""
}

type runtimeConfig struct {
	DeepSeekAPIKey string `json:"deepseek_api_key"`
	LLMModel       string `json:"llm_model"`
	LLMURL         string `json:"llm_url"`
}

// refreshModelProvider re-fetches LLM config from the control plane so the
// agent picks up a key configured via 'bordo setup' after it started, and key
// changes made later. It is a no-op when the key is pinned via env. When a key
// is already set it refreshes at most once per 30s to avoid per-message load.
func (s *Server) refreshModelProvider() {
	if s.providerFromEnv {
		return
	}
	s.provMu.Lock()
	defer s.provMu.Unlock()
	if s.orActive {
		return // an OpenRouter sign-in outranks the control plane's key
	}
	if s.llm.Token != "" && time.Since(s.provFetched) < 30*time.Second {
		return
	}
	rc, err := fetchRuntimeConfig(s.cpURL, s.cpToken)
	if err != nil {
		return
	}
	s.provFetched = time.Now()
	if rc.DeepSeekAPIKey != "" {
		s.llm.Token = rc.DeepSeekAPIKey
	}
	if rc.LLMModel != "" {
		s.llm.Model = rc.LLMModel
	}
	if rc.LLMURL != "" {
		s.llm.APIURL = rc.LLMURL
	}
}

func fetchRuntimeConfig(cpURL, token string) (*runtimeConfig, error) {
	req, err := http.NewRequest(http.MethodGet, cpURL+"/v1/runtime-config", nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("runtime-config: status %d", resp.StatusCode)
	}
	var rc runtimeConfig
	if err := json.NewDecoder(resp.Body).Decode(&rc); err != nil {
		return nil, err
	}
	return &rc, nil
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch level {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeWSError(conn *websocket.Conn, msg string) {
	b, _ := json.Marshal(map[string]string{"error": msg})
	_ = conn.WriteMessage(websocket.TextMessage, b)
}

// userIndex reads {"user_index": n}: which of the chat's user messages (0-based) an edit, retry or
// fork starts from.
func userIndex(r *http.Request) (int, bool) {
	var req struct {
		UserIndex *int `json:"user_index"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.UserIndex == nil || *req.UserIndex < 0 {
		return 0, false
	}
	return *req.UserIndex, true
}

func (s *Server) chatStoreError(w http.ResponseWriter, err error) {
	if errors.Is(err, chatstore.ErrNoSuchMessage) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "that message no longer exists in this chat"})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
}

// handleTruncateChat drops a user message and everything after it, ahead of a retry or an edit.
// It refuses while a turn is running: that turn would write its reply after the cut.
func (s *Server) handleTruncateChat(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	n, ok := userIndex(r)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "user_index required"})
		return
	}
	if s.runs.get(id) != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "The agent is still working on this chat. Stop it first."})
		return
	}
	if err := s.chats.TruncateFromUser(r.Context(), id, n); err != nil {
		s.chatStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleForkChat copies the conversation before a user message into a new chat.
func (s *Server) handleForkChat(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	n, ok := userIndex(r)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "user_index required"})
		return
	}
	sess, err := s.chats.Fork(r.Context(), id, uuid.New().String(), n)
	if err != nil {
		s.chatStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, sess)
}

// tokenOK reports whether the Authorization header ("Bearer <token>") or the query token matches
// want. Comparing digests in constant time keeps response timing from leaking how much of a
// guessed token was right.
func tokenOK(authHeader, queryToken, want string) bool {
	if tok, ok := strings.CutPrefix(authHeader, "Bearer "); ok && safeEqual(tok, want) {
		return true
	}
	return queryToken != "" && safeEqual(queryToken, want)
}

func safeEqual(got, want string) bool {
	a, b := sha256.Sum256([]byte(got)), sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

// handleMCPServers reports the state of each configured MCP server: connected, failed (with the
// error and the server's last stderr lines) or disabled.
func (s *Server) handleMCPServers(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"servers": s.mcp.Status()})
}

// handleMCPReload re-reads mcp.json and reconnects.
func (s *Server) handleMCPReload(w http.ResponseWriter, r *http.Request) {
	if err := s.mcp.LoadFile(filepath.Join(s.home, "mcp.json")); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.mcp.Reload(context.WithoutCancel(r.Context()))
	writeJSON(w, http.StatusOK, map[string]any{"servers": s.mcp.Status()})
}
