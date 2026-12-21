package cfoauth

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// RefreshSkew is how close to expiry a Source refreshes.
const RefreshSkew = 60 * time.Second

// Source returns a valid access token, refreshing when needed. Safe for concurrent use.
type Source struct {
	// OnRotate, if set, is called after every successful refresh with the new token so the caller
	// can persist it. It runs under the Source's lock; keep it quick.
	OnRotate func(Token)

	ep  Endpoints
	hc  *http.Client
	mu  sync.Mutex
	tok Token
}

// NewSource wraps an existing token.
func NewSource(ep Endpoints, hc *http.Client, tok Token) *Source {
	if tok.clock == nil {
		tok.clock = ep.Now
	}
	return &Source{ep: ep, hc: hc, tok: tok}
}

// AccessToken returns a valid access token, refreshing first if it expires within RefreshSkew.
func (s *Source) AccessToken(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.tok.Expired(RefreshSkew) {
		return s.tok.AccessToken, nil
	}
	nt, err := s.ep.Refresh(ctx, s.hc, s.tok)
	if err != nil {
		return "", err
	}
	s.tok = nt
	if s.OnRotate != nil {
		s.OnRotate(nt)
	}
	return nt.AccessToken, nil
}

// Token returns a copy of the current token (possibly expired).
func (s *Source) Token() Token {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tok
}
