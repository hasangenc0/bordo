package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hasangenc0/bordo/agent/internal/tools"
)

// A proxy such as Cloudflare closes a WebSocket that is idle for about 100 seconds, which would cut a
// long, quiet turn off from the phone. The agent therefore pings an idle socket on its own.
func TestChatSocketIsPingedWhileIdle(t *testing.T) {
	old := wsPingEvery
	wsPingEvery = 20 * time.Millisecond
	t.Cleanup(func() { wsPingEvery = old })

	s := &Server{
		logger: newLogger("error"), sessions: NewSessionStore(), tools: tools.NewToolRegistry(), runs: newRuns(),
		upgrader: websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }},
	}
	srv := httptest.NewServer(http.HandlerFunc(s.handleChat))
	t.Cleanup(srv.Close)

	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"?chat_id=", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var pings atomic.Int32
	c.SetPingHandler(func(string) error { pings.Add(1); return nil })
	go func() { // the client reads (and so answers control frames) only inside ReadMessage
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for pings.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if pings.Load() < 2 {
		t.Fatalf("an idle socket should be pinged repeatedly, got %d pings", pings.Load())
	}
}
