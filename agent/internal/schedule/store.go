package schedule

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// MaxTasks bounds how many schedules one agent keeps.
	MaxTasks = 50
	// MaxFailures disables a task after this many failed runs in a row, so a broken task does not
	// burn model calls forever.
	MaxFailures = 5
	maxPrompt   = 8000
)

// Task is one scheduled prompt.
type Task struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Prompt   string `json:"prompt"`
	Schedule string `json:"schedule"`
	Enabled  bool   `json:"enabled"`
	// Writes lets the run use tools that change things. They behave as in a chat: the ones that always
	// ask (delete, merge, remember) still ask and the owner is notified, and once the run has read
	// outside content the sensitive ones ask too. Without Writes the run can only read.
	Writes bool `json:"writes"`

	Created    time.Time `json:"created"`
	Next       time.Time `json:"next,omitzero"`
	LastRun    time.Time `json:"last_run,omitzero"`
	LastStatus string    `json:"last_status,omitempty"` // ok | error | skipped
	LastChat   string    `json:"last_chat,omitempty"`
	LastError  string    `json:"last_error,omitempty"`
	Failures   int       `json:"failures,omitempty"`
	Runs       int       `json:"runs"`
}

// Store keeps tasks in a JSON file under the agent's home.
type Store struct {
	mu    sync.Mutex
	path  string
	loc   *time.Location
	tasks map[string]*Task
}

// Open loads the schedules in path (created on first save). loc is the time zone cron fields mean.
func Open(path string, loc *time.Location) (*Store, error) {
	if loc == nil {
		loc = time.Local
	}
	s := &Store{path: path, loc: loc, tasks: map[string]*Task{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	var list []*Task
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	now := time.Now().In(loc)
	for _, t := range list {
		s.tasks[t.ID] = t
		// A run missed while the agent was down is not made up: that could mean a burst of runs on
		// start. The task just waits for its next time.
		if t.Enabled {
			if sp, err := Parse(t.Schedule); err == nil && !t.Next.After(now) {
				t.Next = sp.Next(now)
			}
		}
	}
	return s, nil
}

func (s *Store) save() error {
	list := make([]*Task, 0, len(s.tasks))
	for _, t := range s.tasks {
		list = append(list, t)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Created.Before(list[j].Created) })
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// Location is the time zone cron fields are read in.
func (s *Store) Location() *time.Location { return s.loc }

// Input is what the owner provides for a task.
type Input struct {
	Name     string
	Prompt   string
	Schedule string
	Writes   bool
}

func validate(in Input) (*Spec, error) {
	in.Name, in.Prompt = strings.TrimSpace(in.Name), strings.TrimSpace(in.Prompt)
	switch {
	case in.Name == "":
		return nil, errors.New("name is required")
	case len(in.Name) > 80:
		return nil, errors.New("name is too long (80 characters)")
	case in.Prompt == "":
		return nil, errors.New("prompt is required")
	case len(in.Prompt) > maxPrompt:
		return nil, fmt.Errorf("prompt is too long (%d characters, max %d)", len(in.Prompt), maxPrompt)
	}
	return Parse(in.Schedule)
}

// Create adds an enabled task.
func (s *Store) Create(in Input) (*Task, error) {
	sp, err := validate(in)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.tasks) >= MaxTasks {
		return nil, fmt.Errorf("there are already %d scheduled tasks; delete one first", MaxTasks)
	}
	id := make([]byte, 6)
	_, _ = rand.Read(id)
	now := time.Now().In(s.loc)
	t := &Task{ID: hex.EncodeToString(id), Name: strings.TrimSpace(in.Name), Prompt: strings.TrimSpace(in.Prompt),
		Schedule: strings.TrimSpace(in.Schedule), Enabled: true, Writes: in.Writes, Created: now, Next: sp.Next(now)}
	s.tasks[t.ID] = t
	if err := s.save(); err != nil {
		delete(s.tasks, t.ID)
		return nil, err
	}
	c := *t
	return &c, nil
}

// Update changes a task's fields; nil leaves a field as it is.
func (s *Store) Update(id string, name, prompt, schedule *string, enabled, writes *bool) (*Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.tasks[id]
	if t == nil {
		return nil, ErrNotFound
	}
	n := *t
	if name != nil {
		n.Name = *name
	}
	if prompt != nil {
		n.Prompt = *prompt
	}
	if schedule != nil {
		n.Schedule = *schedule
	}
	if writes != nil {
		n.Writes = *writes
	}
	sp, err := validate(Input{Name: n.Name, Prompt: n.Prompt, Schedule: n.Schedule})
	if err != nil {
		return nil, err
	}
	n.Name, n.Prompt, n.Schedule = strings.TrimSpace(n.Name), strings.TrimSpace(n.Prompt), strings.TrimSpace(n.Schedule)
	if enabled != nil {
		n.Enabled = *enabled
		if *enabled {
			n.Failures = 0 // turning it back on is a fresh start
		}
	}
	if n.Enabled {
		n.Next = sp.Next(time.Now().In(s.loc))
	} else {
		n.Next = time.Time{}
	}
	*t = n
	if err := s.save(); err != nil {
		return nil, err
	}
	c := *t
	return &c, nil
}

// ErrNotFound means there is no task with that id.
var ErrNotFound = errors.New("no such scheduled task")

// Delete removes a task.
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tasks[id] == nil {
		return ErrNotFound
	}
	delete(s.tasks, id)
	return s.save()
}

// Get returns a copy of one task.
func (s *Store) Get(id string) (*Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.tasks[id]
	if t == nil {
		return nil, ErrNotFound
	}
	c := *t
	return &c, nil
}

// List returns every task, oldest first.
func (s *Store) List() []Task {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Task, 0, len(s.tasks))
	for _, t := range s.tasks {
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.Before(out[j].Created) })
	return out
}

// Due returns the enabled tasks whose time has come, and moves each to its next time so it is
// returned once per occurrence.
func (s *Store) Due(now time.Time) []Task {
	s.mu.Lock()
	defer s.mu.Unlock()
	var due []Task
	for _, t := range s.tasks {
		if !t.Enabled || t.Next.IsZero() || t.Next.After(now) {
			continue
		}
		due = append(due, *t)
		if sp, err := Parse(t.Schedule); err == nil {
			t.Next = sp.Next(now.In(s.loc))
		} else {
			t.Enabled = false
		}
	}
	if len(due) > 0 {
		_ = s.save()
	}
	sort.Slice(due, func(i, j int) bool { return due[i].Created.Before(due[j].Created) })
	return due
}

// Started records that a run began.
func (s *Store) Started(id, chatID string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.tasks[id]; t != nil {
		t.LastRun, t.LastChat, t.LastStatus, t.LastError = at, chatID, "running", ""
		t.Runs++
		_ = s.save()
	}
}

// Finished records how a run ended. After MaxFailures failures in a row the task is switched off.
func (s *Store) Finished(id string, runErr error) (disabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.tasks[id]
	if t == nil {
		return false
	}
	if runErr == nil {
		t.LastStatus, t.LastError, t.Failures = "ok", "", 0
	} else {
		t.LastStatus, t.LastError = "error", runErr.Error()
		t.Failures++
		if t.Failures >= MaxFailures {
			t.Enabled, t.Next, disabled = false, time.Time{}, true
		}
	}
	_ = s.save()
	return disabled
}

// Skipped records that a due run was not started (the previous one was still going).
func (s *Store) Skipped(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.tasks[id]; t != nil {
		t.LastStatus = "skipped"
		_ = s.save()
	}
}
