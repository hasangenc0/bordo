package server

import (
	"sync"
	"time"

	"github.com/hasangenc0/bordo/agent/internal/harness"
)

// Message is a single chat turn.
type Message struct {
	Role      string    `json:"role"`
	Content   string    `json:"content"`
	Timestamp time.Time `json:"timestamp"`
}

// Session holds the message history for one chat session.
type Session struct {
	ID         string
	messages   []Message
	transcript []harness.Message // the model's view, for chats that are not stored
	mu         sync.Mutex
}

// Transcript returns a copy of the model transcript kept for this connection.
func (s *Session) Transcript() []harness.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]harness.Message(nil), s.transcript...)
}

// AppendTranscript records a finished turn: the user message that started it and what the agent
// added.
func (s *Session) AppendTranscript(user []harness.Message, turn []harness.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.transcript = append(s.transcript, user...)
	s.transcript = append(s.transcript, turn...)
}

func (s *Session) AddMessage(role, content string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages = append(s.messages, Message{
		Role:      role,
		Content:   content,
		Timestamp: time.Now(),
	})
}

// Messages returns a snapshot of the session history.
func (s *Session) Messages() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Message, len(s.messages))
	copy(out, s.messages)
	return out
}

// SessionStore manages active chat sessions.
type SessionStore struct {
	mu       sync.Mutex
	sessions map[string]*Session
}

func NewSessionStore() *SessionStore {
	return &SessionStore{sessions: make(map[string]*Session)}
}

func (s *SessionStore) Create(id string) *Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := &Session{ID: id}
	s.sessions[id] = sess
	return sess
}

func (s *SessionStore) List() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.sessions))
	for id := range s.sessions {
		ids = append(ids, id)
	}
	return ids
}
