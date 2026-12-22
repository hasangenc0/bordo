// Package ratelimit holds the small, memory-bounded limiters that protect the node-facing /fleet
// endpoints. Those endpoints are reachable through the public Cloudflare tunnel and are gated only
// by a token, so they need two things on top of the token: a per-client request budget, and a
// back-off that makes guessing tokens impractical. Both keep their state in memory with a hard cap
// on the number of clients tracked, so an attacker rotating addresses cannot grow them without bound.
package ratelimit

import (
	"math"
	"sync"
	"time"
)

// Limiter is a per-key token bucket: `burst` requests at once, refilled at `rate` per second.
type Limiter struct {
	mu       sync.Mutex
	rate     float64
	burst    float64
	maxKeys  int
	buckets  map[string]*bucket
	lastScan time.Time
	now      func() time.Time
}

type bucket struct {
	tokens float64
	last   time.Time
}

// New returns a Limiter allowing `burst` requests at once and `perMinute` sustained, tracking at
// most maxKeys clients.
func New(perMinute float64, burst, maxKeys int) *Limiter {
	return &Limiter{
		rate:    perMinute / 60,
		burst:   float64(burst),
		maxKeys: maxKeys,
		buckets: map[string]*bucket{},
		now:     time.Now,
	}
}

// Allow spends one token for key. When there is none it reports how long until one is available.
func (l *Limiter) Allow(key string) (ok bool, retryAfter time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b, found := l.buckets[key]
	if !found {
		l.makeRoom(now)
		b = &bucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	} else {
		b.tokens = math.Min(l.burst, b.tokens+now.Sub(b.last).Seconds()*l.rate)
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	if l.rate <= 0 {
		return false, time.Hour
	}
	return false, time.Duration((1 - b.tokens) / l.rate * float64(time.Second))
}

// Len is the number of clients currently tracked.
func (l *Limiter) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}

// makeRoom keeps the map under maxKeys. It first drops clients that have fully refilled (they carry
// no information), at most once a second so a flood of new keys cannot make every request O(n); if
// that is not enough it drops the least recently seen client.
func (l *Limiter) makeRoom(now time.Time) {
	if len(l.buckets) < l.maxKeys {
		return
	}
	if now.Sub(l.lastScan) >= time.Second {
		l.lastScan = now
		for k, b := range l.buckets {
			if b.tokens+now.Sub(b.last).Seconds()*l.rate >= l.burst {
				delete(l.buckets, k)
			}
		}
		if len(l.buckets) < l.maxKeys {
			return
		}
	}
	var oldestKey string
	var oldest time.Time
	first := true
	// Sample a bounded number of entries so eviction stays cheap under attack.
	n := 0
	for k, b := range l.buckets {
		if first || b.last.Before(oldest) {
			oldestKey, oldest, first = k, b.last, false
		}
		if n++; n >= 64 {
			break
		}
	}
	delete(l.buckets, oldestKey)
}

// Backoff blocks a client after repeated failed authentications, for longer each time it keeps
// failing. A success clears it.
type Backoff struct {
	mu        sync.Mutex
	free      int           // failures tolerated before blocking starts
	base, max time.Duration // first block, and the longest block
	maxKeys   int
	entries   map[string]*failure
	now       func() time.Time
}

type failure struct {
	count        int
	blockedUntil time.Time
	last         time.Time
}

// NewBackoff tolerates `free` failures per client, then blocks for base, doubling up to max.
func NewBackoff(free int, base, max time.Duration, maxKeys int) *Backoff {
	return &Backoff{free: free, base: base, max: max, maxKeys: maxKeys, entries: map[string]*failure{}, now: time.Now}
}

// Blocked reports whether key is currently blocked and for how much longer.
func (b *Backoff) Blocked(key string) (bool, time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f, ok := b.entries[key]
	if !ok {
		return false, 0
	}
	now := b.now()
	if now.Before(f.blockedUntil) {
		return true, f.blockedUntil.Sub(now)
	}
	// A client that has been quiet for a full max block starts over.
	if now.Sub(f.last) > b.max {
		delete(b.entries, key)
	}
	return false, 0
}

// Fail records a failed authentication for key.
func (b *Backoff) Fail(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	f, ok := b.entries[key]
	if !ok {
		if len(b.entries) >= b.maxKeys {
			b.evict(now)
		}
		f = &failure{}
		b.entries[key] = f
	}
	f.count++
	f.last = now
	if over := f.count - b.free; over > 0 {
		d := b.base
		for i := 1; i < over && d < b.max; i++ {
			d *= 2
		}
		if d > b.max {
			d = b.max
		}
		f.blockedUntil = now.Add(d)
	}
}

// Succeed clears key's failures.
func (b *Backoff) Succeed(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.entries, key)
}

// Len is the number of clients with failures on record.
func (b *Backoff) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.entries)
}

// evict drops expired entries, or failing that the least recently failed one. Clients that are
// currently blocked are kept while any other entry can go.
func (b *Backoff) evict(now time.Time) {
	var victim string
	var victimLast time.Time
	first := true
	for k, f := range b.entries {
		if !now.Before(f.blockedUntil) && now.Sub(f.last) > b.max {
			delete(b.entries, k)
			continue
		}
		blocked := now.Before(f.blockedUntil)
		if blocked {
			continue
		}
		if first || f.last.Before(victimLast) {
			victim, victimLast, first = k, f.last, false
		}
	}
	if len(b.entries) < b.maxKeys {
		return
	}
	if !first {
		delete(b.entries, victim)
		return
	}
	// Everything is blocked: drop the entry whose block ends soonest.
	var soonest time.Time
	for k, f := range b.entries {
		if victim == "" || f.blockedUntil.Before(soonest) {
			victim, soonest = k, f.blockedUntil
		}
	}
	delete(b.entries, victim)
}
