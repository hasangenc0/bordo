package harness

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// maxAttempts is tries per model call; a rate limit, a server error or a dropped connection is
// retried, anything else is not.
const maxAttempts = 4

// slowCall is how long one model attempt may run before ModelWait reports it.
var slowCall = 20 * time.Second

// retryDelay is the base wait between attempts (a variable so tests can shorten it).
var retryDelay = 2 * time.Second

// StatusError is a non-2xx answer from a model API.
type StatusError struct {
	Status int
	Body   string
	// RetryAfter is the wait the API asked for, if it said.
	RetryAfter time.Duration
}

func (e *StatusError) Error() string { return fmt.Sprintf("model API %d: %s", e.Status, e.Body) }

func retryable(err error) bool {
	var se *StatusError
	if errors.As(err, &se) {
		return se.Status == http.StatusTooManyRequests || se.Status >= 500
	}
	return !errors.Is(err, context.Canceled)
}

// withRetry runs call until it succeeds, fails for good or the attempts run out.
func withRetry(ctx context.Context, call func() (*Response, error)) (*Response, error) {
	var last error
	wait := EventsFrom(ctx).ModelWait
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			pause := time.Duration(attempt) * retryDelay
			var se *StatusError
			if errors.As(last, &se) && se.RetryAfter > pause {
				pause = min(se.RetryAfter, time.Minute)
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(pause):
			}
		}
		started := time.Now()
		var slow *time.Timer
		if wait != nil {
			n := attempt + 1
			slow = time.AfterFunc(slowCall, func() { wait(n, slowCall, nil) })
		}
		resp, err := call()
		if slow != nil {
			slow.Stop()
		}
		if err == nil {
			return resp, nil
		}
		if wait != nil {
			wait(attempt+1, time.Since(started), err)
		}
		last = err
		if !retryable(err) || ctx.Err() != nil {
			break
		}
	}
	return nil, last
}
