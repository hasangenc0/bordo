package server

import (
	"log/slog"
	"sync"
	"time"

	"github.com/hasangenc0/bordo/agent/internal/harness"
)

// usageTotal adds up the model usage of one chat turn, so cost and cache behaviour can be read per
// run from the log (sub-agents report through the same events).
type usageTotal struct {
	mu                             sync.Mutex
	calls, in, out, cacheR, cacheW int
}

func (t *usageTotal) add(u harness.Usage) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls++
	t.in += u.InputTokens
	t.out += u.OutputTokens
	t.cacheR += u.CacheReadTokens
	t.cacheW += u.CacheWriteTokens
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
