package ratelimit

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func TestLimiterBurstThenRefill(t *testing.T) {
	c := &clock{t: time.Unix(1000, 0)}
	l := New(60, 3, 100) // 1/s, burst 3
	l.now = c.now
	for i := 0; i < 3; i++ {
		if ok, _ := l.Allow("a"); !ok {
			t.Fatalf("request %d refused within burst", i)
		}
	}
	ok, retry := l.Allow("a")
	if ok || retry <= 0 || retry > time.Second+time.Millisecond {
		t.Fatalf("4th request: ok=%v retry=%v", ok, retry)
	}
	if ok, _ := l.Allow("b"); !ok {
		t.Fatal("another client must have its own budget")
	}
	c.add(1100 * time.Millisecond)
	if ok, _ := l.Allow("a"); !ok {
		t.Fatal("budget should have refilled")
	}
}

func TestLimiterIsBounded(t *testing.T) {
	c := &clock{t: time.Unix(1000, 0)}
	l := New(6, 1, 50)
	l.now = c.now
	for i := 0; i < 5000; i++ {
		l.Allow(fmt.Sprintf("ip-%d", i))
		c.add(time.Millisecond)
		if l.Len() > 50 {
			t.Fatalf("tracking %d clients, cap is 50", l.Len())
		}
	}
}

func TestLimiterEvictsRefilledFirst(t *testing.T) {
	c := &clock{t: time.Unix(1000, 0)}
	l := New(60, 2, 3)
	l.now = c.now
	l.Allow("hot")
	l.Allow("hot") // drained
	l.Allow("x")
	l.Allow("y")
	c.add(5 * time.Second) // x and y refill; hot too, so make hot drained again
	l.Allow("hot")
	l.Allow("hot")
	l.Allow("new") // forces eviction; the drained client must survive
	if ok, _ := l.Allow("hot"); ok {
		t.Fatal("a client being limited must not be forgotten by eviction")
	}
}

func TestLimiterRace(t *testing.T) {
	l := New(600, 10, 100)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				l.Allow(fmt.Sprintf("k%d", (g*500+i)%300))
			}
		}(g)
	}
	wg.Wait()
	if l.Len() > 100 {
		t.Fatalf("len %d over cap", l.Len())
	}
}

func TestBackoffEscalatesAndClears(t *testing.T) {
	c := &clock{t: time.Unix(1000, 0)}
	b := NewBackoff(3, 10*time.Second, time.Minute, 100)
	b.now = c.now
	for i := 0; i < 3; i++ {
		b.Fail("a")
		if blocked, _ := b.Blocked("a"); blocked {
			t.Fatalf("blocked after only %d failures", i+1)
		}
	}
	b.Fail("a") // 4th: block 10s
	blocked, d := b.Blocked("a")
	if !blocked || d != 10*time.Second {
		t.Fatalf("blocked=%v d=%v, want 10s", blocked, d)
	}
	if blocked, _ := b.Blocked("other"); blocked {
		t.Fatal("other clients must be unaffected")
	}
	c.add(11 * time.Second)
	if blocked, _ := b.Blocked("a"); blocked {
		t.Fatal("block should have ended")
	}
	b.Fail("a") // 5th: 20s
	if _, d := b.Blocked("a"); d != 20*time.Second {
		t.Fatalf("second block %v, want 20s", d)
	}
	for i := 0; i < 20; i++ {
		c.add(2 * time.Minute)
		b.Fail("a")
	}
	if _, d := b.Blocked("a"); d != time.Minute {
		t.Fatalf("block %v should cap at 1m", d)
	}
	b.Succeed("a")
	if blocked, _ := b.Blocked("a"); blocked {
		t.Fatal("success must clear the block")
	}
}

func TestBackoffIsBounded(t *testing.T) {
	c := &clock{t: time.Unix(1000, 0)}
	b := NewBackoff(0, time.Minute, time.Hour, 40)
	b.now = c.now
	for i := 0; i < 3000; i++ {
		b.Fail(fmt.Sprintf("ip-%d", i))
		c.add(time.Millisecond)
		if b.Len() > 40 {
			t.Fatalf("tracking %d, cap 40", b.Len())
		}
	}
}

func TestBackoffRace(t *testing.T) {
	b := NewBackoff(2, time.Second, time.Minute, 50)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				k := fmt.Sprintf("k%d", (g+i)%120)
				b.Blocked(k)
				b.Fail(k)
				if i%7 == 0 {
					b.Succeed(k)
				}
			}
		}(g)
	}
	wg.Wait()
}
