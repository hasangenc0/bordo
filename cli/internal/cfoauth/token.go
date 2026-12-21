package cfoauth

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const redacted = "<redacted>"

// Token is an OAuth token set. It never prints its secrets.
type Token struct {
	AccessToken  string
	RefreshToken string
	TokenType    string
	Scopes       []string
	ExpiresAt    time.Time

	clock func() time.Time // injectable; nil means time.Now
}

// String implements fmt.Stringer.
func (Token) String() string { return redacted }

// GoString implements fmt.GoStringer.
func (Token) GoString() string { return redacted }

// Format redacts every fmt verb (%v, %+v, %#v, %s, %q, %x).
func (Token) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(redacted)) }

// MarshalJSON emits a redacted placeholder; use Export to persist deliberately.
func (Token) MarshalJSON() ([]byte, error) { return json.Marshal(redacted) }

// Expired reports whether the token expires within skew of now (by the token's clock).
func (t Token) Expired(skew time.Duration) bool {
	now := time.Now
	if t.clock != nil {
		now = t.clock
	}
	return !now().Add(skew).Before(t.ExpiresAt)
}

// HasScope reports whether the scope was granted.
func (t Token) HasScope(s string) bool {
	for _, g := range t.Scopes {
		if g == s {
			return true
		}
	}
	return false
}

// Export returns the plain, serializable form for deliberate persistence.
func (t Token) Export() StoredToken {
	return StoredToken{
		AccessToken: t.AccessToken, RefreshToken: t.RefreshToken, TokenType: t.TokenType,
		Scope: strings.Join(t.Scopes, " "), ExpiresAt: t.ExpiresAt,
	}
}

// StoredToken is the unredacted persistence form of a Token.
type StoredToken struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	TokenType    string    `json:"token_type,omitempty"`
	Scope        string    `json:"scope,omitempty"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// Token converts back to a Token.
func (s StoredToken) Token() Token {
	return Token{
		AccessToken: s.AccessToken, RefreshToken: s.RefreshToken, TokenType: s.TokenType,
		Scopes: strings.Fields(s.Scope), ExpiresAt: s.ExpiresAt,
	}
}

// String and GoString keep StoredToken from leaking through fmt as well.
func (StoredToken) String() string   { return redacted }
func (StoredToken) GoString() string { return redacted }
func (StoredToken) Format(f fmt.State, _ rune) {
	_, _ = f.Write([]byte(redacted))
}
