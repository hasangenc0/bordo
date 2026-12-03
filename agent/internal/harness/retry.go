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
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			wait := time.Duration(attempt) * retryDelay
			var se *StatusError
			if errors.As(last, &se) && se.RetryAfter > wait {
				wait = min(se.RetryAfter, time.Minute)
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
		}
		resp, err := call()
		if err == nil {
			return resp, nil
		}
		last = err
		if !retryable(err) || ctx.Err() != nil {
			break
		}
	}
	return nil, last
}
