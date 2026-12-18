package server

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/hasangenc0/bordo/agent/internal/harness"
)

func TestModelErrorsAreExplainedNotDumped(t *testing.T) {
	deepseek402 := &harness.StatusError{Status: 402, Body: `{"error":{"message":"Insufficient Balance (request_id: 1ec8)","type":"insufficient_balance_error","param":null,"code":"insufficient_balance_error"}}`}
	for _, c := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("model API: %w", deepseek402), "no credit left"},
		{&harness.StatusError{Status: 400, Body: `{"error":{"message":"Your credit balance is too low"}}`}, "no credit left"},
		{&harness.StatusError{Status: 401, Body: "bad key"}, "rejected the API key"},
		{&harness.StatusError{Status: 429, Body: "slow down"}, "rate limiting"},
		{&harness.StatusError{Status: 503, Body: "overloaded"}, "provider had an error"},
		{&harness.StatusError{Status: 400, Body: "context too long"}, "model error: model API 400"},
		{errors.New("dial tcp: no route to host"), "model error: dial tcp"},
	} {
		got := modelErrorText(c.err)
		if !strings.Contains(got, c.want) {
			t.Errorf("%v -> %q, want it to contain %q", c.err, got, c.want)
		}
		if strings.Contains(got, "request_id") || strings.Contains(got, `{"error"`) && c.want != "model error: model API 400" {
			t.Errorf("raw provider JSON leaked: %q", got)
		}
	}
}
