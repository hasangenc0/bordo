package server

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// turnTimeout bounds one chat turn, however long it waits on builds or approvals.
	turnTimeout = 2 * time.Hour
	// A reconnecting client is replayed what it missed, up to these limits.
	replayMaxFrames = 3000
	replayMaxBytes  = 8 << 20
)

// subscriber is one connected client watching a run.
type subscriber struct {
	send func([]byte) error
}

// run is one chat turn executing in the background. It belongs to the chat, not to the WebSocket
// that started it: closing the UI, switching tabs or losing the phone's connection does not stop
// it, and a client that connects later is replayed what it missed and then follows it live.
type run struct {
	key     string
	cancel  context.CancelFunc
	started time.Time

	mu        sync.Mutex
	frames    [][]byte
	bytes     int
	subs      map[*subscriber]struct{}
	stopped   bool // the user pressed stop
	shutdown  bool // the agent is shutting down
	persisted bool // the final reply is in the chat store
	// tainted is set once a tool returned content from outside (web, MCP). From then on, tools that
	// change things need approval even when they would normally run on their own.
	tainted atomic.Bool

	// A scheduled run has no one watching: scheduled names the task, readOnly limits it to tools that
	// cannot change anything, done closes when it ends and failed says whether it ended in an error.
	scheduled string
	readOnly  bool
	done      chan struct{}
	endOnce   sync.Once
	failed    atomic.Bool

	// A sub-agent's run (see swarm.go): parentKey is the run that spawned it ("" for ordinary runs),
	// depth how many spawns deep it is, name its label. maxSteps and timeout replace the turn
	// defaults when set; noSchedules bars schedule changes, as in a scheduled run.
	parentKey   string
	depth       int
	name        string
	maxSteps    int
	timeout     time.Duration
	noSchedules bool
	// usage is what the run's model calls added up to; reply is its final text, kept for whoever is
	// waiting on a sub-agent.
	usage usageTotal
	reply string
}

// emit records a frame for replay and delivers it to every attached client.
func (r *run) emit(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	r.mu.Lock()
	r.frames = append(r.frames, b)
	r.bytes += len(b)
	for len(r.frames) > 1 && (len(r.frames) > replayMaxFrames || r.bytes > replayMaxBytes) {
		r.bytes -= len(r.frames[0])
		r.frames = r.frames[1:]
	}
	subs := make([]*subscriber, 0, len(r.subs))
	for s := range r.subs {
		subs = append(subs, s)
	}
	r.mu.Unlock()
	for _, s := range subs {
		if s.send(b) != nil {
			r.detach(s)
		}
	}
}

// attach replays everything the run has emitted to s, then delivers new frames to it.
func (r *run) attach(s *subscriber) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, f := range r.frames {
		if s.send(f) != nil {
			return
		}
	}
	if r.subs == nil {
		r.subs = map[*subscriber]struct{}{}
	}
	r.subs[s] = struct{}{}
}

func (r *run) detach(s *subscriber) {
	r.mu.Lock()
	delete(r.subs, s)
	r.mu.Unlock()
}

func (r *run) isPersisted() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.persisted
}

// runs tracks the turns in flight, one per chat.
type runs struct {
	mu sync.Mutex
	m  map[string]*run
	// tainted remembers chats that have read outside content. The text stays in the chat's history,
	// so a later turn can still be steered by it: the taint outlives the run that read it.
	tainted map[string]bool
	// cascade is told when a run is stopped on purpose, so the sub-agents it started stop with it.
	cascade func(parentKey string)
}

func newRuns() *runs { return &runs{m: map[string]*run{}, tainted: map[string]bool{}} }

func (rs *runs) get(key string) *run {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.m[key]
}

// begin registers a new run for key. It returns false when one is already in flight.
func (rs *runs) begin(key string) (*run, context.Context, bool) {
	return rs.beginWithin(key, turnTimeout)
}

// beginWithin is begin with its own time limit.
func (rs *runs) beginWithin(key string, limit time.Duration) (*run, context.Context, bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.m[key] != nil {
		return nil, nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	r := &run{key: key, cancel: cancel, started: time.Now(), done: make(chan struct{}), timeout: limit}
	r.tainted.Store(rs.tainted[key])
	rs.m[key] = r
	return r, ctx, true
}

func (rs *runs) end(r *run) {
	rs.mu.Lock()
	if rs.m[r.key] == r {
		delete(rs.m, r.key)
	}
	if r.tainted.Load() && !strings.HasPrefix(r.key, "session:") { // an unsaved chat dies with its connection
		rs.tainted[r.key] = true
	}
	rs.mu.Unlock()
	r.cancel()
	r.endOnce.Do(func() { close(r.done) })
}

// stop cancels the chat's run at the user's request.
func (rs *runs) stop(key string) bool {
	r := rs.get(key)
	if r == nil {
		return false
	}
	r.mu.Lock()
	r.stopped = true
	r.mu.Unlock()
	r.cancel()
	if rs.cascade != nil {
		rs.cascade(key)
	}
	return true
}

// stopAll cancels every run because the agent is shutting down.
func (rs *runs) stopAll() {
	rs.mu.Lock()
	all := make([]*run, 0, len(rs.m))
	for _, r := range rs.m {
		all = append(all, r)
	}
	rs.mu.Unlock()
	for _, r := range all {
		r.mu.Lock()
		r.shutdown = true
		r.mu.Unlock()
		r.cancel()
	}
}

// detachEverywhere removes a disconnected client from whatever it was watching.
func (rs *runs) detachEverywhere(s *subscriber) {
	rs.mu.Lock()
	all := make([]*run, 0, len(rs.m))
	for _, r := range rs.m {
		all = append(all, r)
	}
	rs.mu.Unlock()
	for _, r := range all {
		r.detach(s)
	}
}

// forget drops what is remembered about a deleted chat.
func (rs *runs) forget(key string) {
	rs.mu.Lock()
	delete(rs.tainted, key)
	rs.mu.Unlock()
}
