package server

import (
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/hasangenc0/bordo/agent/internal/chatstore"
	"github.com/hasangenc0/bordo/agent/internal/harness"
)

// usageTotal adds up the model usage of one chat turn, so cost and cache behaviour can be read per
// run from the log (sub-agents report through the same events).
type usageTotal struct {
	mu                             sync.Mutex
	calls, in, out, cacheR, cacheW int
	tools                          int
	lastContext                    int // input tokens of the latest model call: how full the context is
}

// TurnUsage is what one assistant turn cost, sent with the "done" frame and stored with the reply
// so the app can show it next to the message.
type TurnUsage struct {
	InputTokens      int     `json:"input_tokens"`
	OutputTokens     int     `json:"output_tokens"`
	CacheReadTokens  int     `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int     `json:"cache_write_tokens,omitempty"`
	ContextTokens    int     `json:"context_tokens,omitempty"`
	ModelCalls       int     `json:"model_calls"`
	ToolCalls        int     `json:"tool_calls"`
	Seconds          float64 `json:"seconds"`
}

func (t *usageTotal) addTool() {
	t.mu.Lock()
	t.tools++
	t.mu.Unlock()
}

// snapshot returns the totals so far, or nil when no model call was made (a canned reply).
func (t *usageTotal) snapshot(took time.Duration) *TurnUsage {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.calls == 0 {
		return nil
	}
	return &TurnUsage{
		InputTokens: t.in, OutputTokens: t.out, CacheReadTokens: t.cacheR, CacheWriteTokens: t.cacheW,
		ContextTokens: t.lastContext, ModelCalls: t.calls, ToolCalls: t.tools, Seconds: took.Round(100 * time.Millisecond).Seconds(),
	}
}

func (t *usageTotal) add(u harness.Usage) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls++
	t.in += u.InputTokens
	t.out += u.OutputTokens
	t.cacheR += u.CacheReadTokens
	t.cacheW += u.CacheWriteTokens
	t.lastContext = u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens
}

// hitRate is the share of input tokens served from the prompt cache.
func (t *usageTotal) hitRate() float64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	if d := t.in + t.cacheR + t.cacheW; d > 0 {
		return float64(t.cacheR) / float64(d)
	}
	return 0
}

func (t *usageTotal) log(l *slog.Logger, chatID string, took time.Duration) {
	t.mu.Lock()
	calls, in, out, cr, cw := t.calls, t.in, t.out, t.cacheR, t.cacheW
	t.mu.Unlock()
	if calls == 0 {
		return
	}
	l.Info("run usage", "chat", chatID, "model_calls", calls, "input", in, "output", out,
		"cache_read", cr, "cache_write", cw, "cache_hit_rate", t.hitRate(), "seconds", int(took.Seconds()))
}

// handleUsage reports what the chats cost over the last N days (default 30), for the Observe screens.
func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	days := 30
	if n, err := strconv.Atoi(r.URL.Query().Get("days")); err == nil && n > 0 {
		days = min(n, 365)
	}
	if s.chats == nil {
		writeJSON(w, http.StatusOK, map[string]any{"days": []any{}, "total": chatstore.UsageTotals{}, "chats": []any{}, "period_days": days})
		return
	}
	perDay, total, top, err := s.chats.UsageByDay(r.Context(), days, 5)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if perDay == nil {
		perDay = []chatstore.DayUsage{}
	}
	if top == nil {
		top = []chatstore.ChatUsage{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"period_days": days, "days": perDay, "total": total, "chats": top})
}
