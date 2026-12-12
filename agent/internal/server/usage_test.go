package server

import (
	"testing"

	"github.com/hasangenc0/bordo/agent/internal/harness"
)

func TestUsageTotalCacheHitRate(t *testing.T) {
	var u usageTotal
	if u.hitRate() != 0 {
		t.Fatal("empty total must be 0")
	}
	u.add(harness.Usage{InputTokens: 100, CacheReadTokens: 800, CacheWriteTokens: 100, OutputTokens: 50})
	u.add(harness.Usage{InputTokens: 0, CacheReadTokens: 100})
	if got := u.hitRate(); got < 0.81 || got > 0.82 { // 900 of 1100
		t.Fatalf("hit rate %v", got)
	}
}
