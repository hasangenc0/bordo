package mcpauth

import (
	"errors"
	"sync"
	"time"
)

const (
	// StateTTL is how long a sign-in may take between start and complete.
	StateTTL   = 10 * time.Minute
	maxPending = 64
)

// Errors for a state that cannot be used. They deliberately do not say which check failed.
var ErrBadState = errors.New("sign-in state is unknown, expired or already used; start again")

// Pending is one sign-in in progress: everything complete needs, kept only in memory.
type Pending struct {
	State         string
	Server        string // the MCP server this sign-in is for: the state is bound to it
	RedirectURI   string
	Verifier      string
	ClientID      string
	ClientSecret  string
	TokenEndpoint string
	// TokenAuthMethod is how the client authenticates at the token endpoint: none, post or basic.
	TokenAuthMethod string
	Resource        string
	Scopes          []string
	Expires         time.Time
}

// Store holds the sign-ins in progress. A state is single use.
type Store struct {
	mu  sync.Mutex
	m   map[string]*Pending
	ttl time.Duration
	now func() time.Time
}

// NewStore returns a store with the default lifetime.
func NewStore() *Store { return &Store{m: map[string]*Pending{}, ttl: StateTTL, now: time.Now} }

// Put records p under p.State and stamps its expiry. Expired entries are dropped first; when the
// store is full the oldest goes, so an unauthenticated flood cannot grow it.
func (s *Store) Put(p *Pending) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for k, v := range s.m {
		if now.After(v.Expires) {
			delete(s.m, k)
		}
	}
	for len(s.m) >= maxPending {
		var oldest string
		var at time.Time
		for k, v := range s.m {
			if oldest == "" || v.Expires.Before(at) {
				oldest, at = k, v.Expires
			}
		}
		delete(s.m, oldest)
	}
	cp := *p
	cp.Expires = now.Add(s.ttl)
	s.m[p.State] = &cp
}

// Take removes and returns the sign-in for state. A second Take of the same state fails, as does one
// after expiry. A new sign-in for the same server replaces nothing: the older state stays valid until
// it expires or is used, which is harmless because each carries its own verifier.
func (s *Store) Take(state string) (*Pending, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.m[state]
	if !ok {
		return nil, ErrBadState
	}
	delete(s.m, state)
	if s.now().After(p.Expires) {
		return nil, ErrBadState
	}
	return p, nil
}

// Len reports how many sign-ins are pending (for tests).
func (s *Store) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.m)
}
