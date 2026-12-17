package harness

import (
	"context"
	"sync"
	"testing"
	"time"
)

// A model call that hangs or fails must be visible: otherwise the retries make a stuck provider
// look like an agent that accepted a message and never answered (seen on the live agent).
func TestModelWaitReportsASlowCall(t *testing.T) {
	old := slowCall
	slowCall = 30 * time.Millisecond
	defer func() { slowCall = old }()

	var mu sync.Mutex
	var slow []int
	ctx := WithEvents(context.Background(), Events{ModelWait: func(attempt int, _ time.Duration, err error) {
		mu.Lock()
		defer mu.Unlock()
		if err == nil {
			slow = append(slow, attempt)
		}
	}})
	if _, err := withRetry(ctx, func() (*Response, error) {
		time.Sleep(120 * time.Millisecond)
		return &Response{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(slow) != 1 || slow[0] != 1 {
		t.Fatalf("slow reports = %v, want [1]", slow)
	}
}

func TestModelWaitReportsEveryFailedAttempt(t *testing.T) {
	oldDelay := retryDelay
	retryDelay = time.Millisecond
	defer func() { retryDelay = oldDelay }()

	var errs []string
	ctx := WithEvents(context.Background(), Events{ModelWait: func(_ int, _ time.Duration, err error) {
		if err != nil {
			errs = append(errs, err.Error())
		}
	}})
	calls := 0
	resp, err := withRetry(ctx, func() (*Response, error) {
		calls++
		if calls < 3 {
			return nil, &StatusError{Status: 429, Body: "rate limited"}
		}
		return &Response{}, nil
	})
	if err != nil || resp == nil {
		t.Fatalf("resp=%v err=%v", resp, err)
	}
	if len(errs) != 2 || errs[0] != "model API 429: rate limited" {
		t.Fatalf("reported = %v, want two 429s", errs)
	}

	// A call that succeeds quickly reports nothing.
	errs = nil
	if _, err := withRetry(ctx, func() (*Response, error) { return &Response{}, nil }); err != nil || len(errs) != 0 {
		t.Fatalf("quiet success reported %v (%v)", errs, err)
	}
}
