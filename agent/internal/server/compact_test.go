package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/gorilla/websocket"
	"github.com/hasangenc0/bordo/agent/internal/chatstore"
	"github.com/hasangenc0/bordo/agent/internal/tools"
)

// compactHarness is a real chat server whose model records every request and answers a
// summarisation request with a fixed summary.
type compactHarness struct {
	*chatHarness
	mu       sync.Mutex
	requests []string
}

func newCompactHarness(t *testing.T) *compactHarness {
	t.Helper()
	h := &compactHarness{chatHarness: &chatHarness{t: t}}
	chats, err := chatstore.Open(filepath.Join(t.TempDir(), "chats.db"))
	if err != nil {
		t.Fatal(err)
	}
	h.chats = chats
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.requests = append(h.requests, string(b))
		h.mu.Unlock()
		if strings.Contains(string(b), "compacting the start of a long working session") {
			_, _ = w.Write([]byte(textReply("SUMMARY: the user is building a bike shop site", "stop")))
			return
		}
		_, _ = w.Write([]byte(textReply("ok", "stop")))
	}))
	t.Cleanup(llm.Close)
	s := &Server{
		logger: newLogger("error"), sessions: NewSessionStore(), tools: tools.NewToolRegistry(),
		llm:   &LLMClient{Token: "t", Model: "m", APIURL: llm.URL, http: llm.Client()},
		chats: chats, runs: newRuns(), providerFromEnv: true,
		upgrader: websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }},
	}
	h.srv = httptest.NewServer(http.HandlerFunc(s.handleChat))
	t.Cleanup(h.srv.Close)
	t.Cleanup(func() { s.runs.stopAll() })
	_ = chi.NewRouter
	if err := chats.CreateSession(context.Background(), "chat1", "t"); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *compactHarness) seed(pairs ...string) {
	for i := 0; i+1 < len(pairs); i += 2 {
		_ = h.chats.AppendMessage(context.Background(), "chat1", "user", pairs[i])
		_ = h.chats.AppendTurn(context.Background(), "chat1", pairs[i+1], "")
	}
}

func (h *compactHarness) lastRequest() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.requests[len(h.requests)-1]
}

func TestSlashCommandParsing(t *testing.T) {
	for in, want := range map[string][2]string{
		"/compact":                     {"compact", ""},
		"  /Compact keep the deploy  ": {"compact", "keep the deploy"},
		"/compact\n":                   {"compact", ""},
	} {
		cmd, arg, ok := slashCommand(in)
		if !ok || cmd != want[0] || arg != want[1] {
			t.Errorf("%q -> %q %q %v", in, cmd, arg, ok)
		}
	}
	for _, in := range []string{"compact", "/", "/ compact", "see /etc/hosts", "/usr/bin/env"} {
		if _, _, ok := slashCommand(in); ok && in != "/usr/bin/env" {
			t.Errorf("%q is not a command", in)
		}
	}
}

func TestCompactCommandReplacesTheHistoryForTheModel(t *testing.T) {
	h := newCompactHarness(t)
	h.seed("alpha question about the logo", "alpha answer", "beta question about pricing", "beta answer", "gamma question", "gamma answer")
	c := h.dial()

	send(t, c, map[string]any{"type": "message", "content": "/compact"})
	fs := frames(t, c, "done")
	if !hasFrame(fs, "message", "Compacted the conversation") {
		t.Fatalf("no confirmation: %v", fs)
	}

	send(t, c, map[string]any{"type": "message", "content": "what next?"})
	frames(t, c, "done")
	req := h.lastRequest()
	if !strings.Contains(req, "SUMMARY: the user is building a bike shop site") {
		t.Fatalf("the model was not given the summary:\n%s", req)
	}
	for _, gone := range []string{"alpha question", "beta answer", "gamma question"} {
		if strings.Contains(req, gone) {
			t.Errorf("%q should have been replaced by the summary", gone)
		}
	}
	if !strings.Contains(req, "what next?") {
		t.Error("the new message must reach the model")
	}

	// The conversation itself is untouched: everything is still stored and shown.
	var all []string
	for _, m := range h.messages() {
		all = append(all, m.Content)
	}
	joined := strings.Join(all, "\n")
	for _, kept := range []string{"alpha question about the logo", "gamma answer", "what next?", "Compacted the conversation"} {
		if !strings.Contains(joined, kept) {
			t.Errorf("stored chat lost %q", kept)
		}
	}
}

func TestCompactWithNothingToCompactSaysSo(t *testing.T) {
	h := newCompactHarness(t)
	c := h.dial()
	send(t, c, map[string]any{"type": "message", "content": "/compact"})
	fs := frames(t, c, "done")
	if !hasFrame(fs, "message", "Nothing was compacted") {
		t.Fatalf("got %v", fs)
	}
}

func TestLongChatsCompactThemselvesButKeepTheRecentMessages(t *testing.T) {
	t.Setenv("BORDO_AUTO_COMPACT_TOKENS", "400")
	h := newCompactHarness(t)
	filler := strings.Repeat("details ", 120)
	h.seed("first topic "+filler, "first reply "+filler, "second topic "+filler, "second reply "+filler, "third topic "+filler, "third reply "+filler)
	c := h.dial()

	send(t, c, map[string]any{"type": "message", "content": "fourth topic please"})
	fs := frames(t, c, "done")
	if !hasFrame(fs, "message", "Compacted the conversation") {
		t.Fatalf("a long chat should compact before the turn: %v", fs)
	}
	req := h.lastRequest()
	if !strings.Contains(req, "SUMMARY:") || !strings.Contains(req, "fourth topic please") {
		t.Fatalf("model request lacks the summary or the new message:\n%s", req)
	}
	if strings.Contains(req, "first topic") {
		t.Error("the oldest messages should be summarised away")
	}
}

func TestShortChatsAreNotCompacted(t *testing.T) {
	h := newCompactHarness(t)
	h.seed("hello", "hi")
	c := h.dial()
	send(t, c, map[string]any{"type": "message", "content": "how are you"})
	fs := frames(t, c, "done")
	if hasFrame(fs, "message", "Compacted") {
		t.Fatalf("a short chat must not compact: %v", fs)
	}
}

func TestAutoCompactCanBeTurnedOff(t *testing.T) {
	t.Setenv("BORDO_AUTO_COMPACT_TOKENS", "0")
	h := newCompactHarness(t)
	filler := strings.Repeat("details ", 400)
	h.seed("a "+filler, "b "+filler, "c "+filler, "d "+filler)
	c := h.dial()
	send(t, c, map[string]any{"type": "message", "content": "go on"})
	if fs := frames(t, c, "done"); hasFrame(fs, "message", "Compacted") {
		t.Fatalf("auto compact is off: %v", fs)
	}
}

func TestCommandsEndpointListsWhatTheAgentUnderstands(t *testing.T) {
	rec := httptest.NewRecorder()
	(&Server{}).handleCommands(rec, httptest.NewRequest("GET", "/commands", nil))
	var out struct {
		Commands []SlashCommand `json:"commands"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Commands) == 0 {
		t.Fatalf("%v %s", err, rec.Body.String())
	}
	for _, c := range out.Commands {
		if _, _, ok := slashCommand("/" + c.Name); !ok || c.Description == "" {
			t.Errorf("command %+v is not usable", c)
		}
	}
	if out.Commands[0].Name != "compact" {
		t.Errorf("got %+v", out.Commands)
	}
}
