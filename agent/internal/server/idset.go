package server

import "sync"

const maxAcceptedIDs = 2000

// idSet remembers the most recent message ids the app sent. The zero value is ready to use.
type idSet struct {
	mu    sync.Mutex
	seen  map[string]struct{}
	order []string
}

func (s *idSet) has(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.seen[id]
	return ok
}

func (s *idSet) add(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen == nil {
		s.seen = map[string]struct{}{}
	}
	if _, ok := s.seen[id]; ok {
		return
	}
	s.seen[id] = struct{}{}
	s.order = append(s.order, id)
	if len(s.order) > maxAcceptedIDs {
		delete(s.seen, s.order[0])
		s.order = s.order[1:]
	}
}
