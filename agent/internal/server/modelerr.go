package server

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/hasangenc0/bordo/agent/internal/harness"
)

// modelErrorText says what went wrong with a model call in words the user can act on. The raw
// answer from the provider is JSON meant for developers; the phone should not show it.
func modelErrorText(err error) string {
	var se *harness.StatusError
	if !errors.As(err, &se) {
		return "model error: " + err.Error()
	}
	low := strings.ToLower(se.Body)
	switch {
	case se.Status == http.StatusPaymentRequired || strings.Contains(low, "insufficient") && strings.Contains(low, "balance"),
		strings.Contains(low, "credit balance") || strings.Contains(low, "insufficient_quota"):
		return "The model provider says this account has no credit left (HTTP " + fmt.Sprint(se.Status) + "). Add credit with your provider, then say \"continue\": nothing was lost."
	case se.Status == http.StatusUnauthorized || se.Status == http.StatusForbidden:
		return "The model provider rejected the API key (HTTP " + fmt.Sprint(se.Status) + "). Check the key in the server's settings."
	case se.Status == http.StatusTooManyRequests:
		return "The model provider is rate limiting this account (HTTP 429) and retrying did not help. Wait a minute, then say \"continue\"."
	case se.Status >= 500:
		return fmt.Sprintf("The model provider had an error (HTTP %d) and retrying did not help. Say \"continue\" to try again.", se.Status)
	}
	return "model error: " + err.Error()
}
