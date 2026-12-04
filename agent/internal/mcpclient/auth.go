package mcpclient

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// TokenSource supplies the bearer token for an OAuth-protected server. It is asked before every HTTP
// request, so it can hand out a refreshed token without the connection being rebuilt.
type TokenSource interface {
	// Token returns the current access token. ErrNeedsAuth means there is none and the user must
	// sign in; any other error is transient.
	Token(ctx context.Context) (string, error)
	// Invalidate is told that the server rejected token (401). The next Token call should renew it.
	Invalidate(rejected string)
}

// ErrNeedsAuth is returned by a TokenSource that has no usable token.
var ErrNeedsAuth = errors.New("sign-in required")

// AuthRequiredError is what a connection fails with when the server answers 401 and no token (or
// no new token after one retry) helps. ResourceMetadata is the URL from the WWW-Authenticate
// challenge (RFC 9728), the starting point of OAuth discovery.
type AuthRequiredError struct {
	ResourceMetadata string
	Scope            string
}

func (e *AuthRequiredError) Error() string { return "the server requires sign-in (401)" }

var (
	resourceMetadataRe = regexp.MustCompile(`(?i)resource_metadata="?([^",\s]+)"?`)
	scopeRe            = regexp.MustCompile(`(?i)\bscope="([^"]*)"`)
)

var bearerRe = regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._~+/=-]{6,}`)

// redact removes credentials from text that is about to be stored in a status or written to a log:
// anything after "Bearer", and the values of the server's static headers. A server that echoes our
// Authorization header in an error body must not make us repeat it.
func (s *server) redact(msg string) string {
	msg = bearerRe.ReplaceAllString(msg, "${1}[redacted]")
	for _, v := range s.cfg.expand().Headers {
		v = strings.TrimPrefix(v, "Bearer ")
		if len(v) >= 6 {
			msg = strings.ReplaceAll(msg, v, "[redacted]")
		}
	}
	return msg
}

// challengeFrom reads the Bearer challenge of a 401 response.
func challengeFrom(h http.Header) *AuthRequiredError {
	e := &AuthRequiredError{}
	for _, v := range h.Values("WWW-Authenticate") {
		if m := resourceMetadataRe.FindStringSubmatch(v); m != nil && e.ResourceMetadata == "" {
			// Only an absolute https/http URL is worth following; the integrations layer re-checks it.
			if u, err := url.Parse(m[1]); err == nil && (u.Scheme == "https" || u.Scheme == "http") {
				e.ResourceMetadata = m[1]
			}
		}
		if m := scopeRe.FindStringSubmatch(v); m != nil && e.Scope == "" {
			e.Scope = strings.TrimSpace(m[1])
		}
	}
	return e
}
