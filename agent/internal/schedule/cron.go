// Package schedule holds the agent's scheduled tasks: a prompt, and when to run it.
package schedule

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// MinEvery is the shortest repeat interval for "@every": a task runs a whole agent turn, which costs
// model calls, so a typo must not be able to run one every few seconds.
const MinEvery = 5 * time.Minute

// Spec is a parsed schedule.
type Spec struct {
	every time.Duration // @every; zero for cron schedules

	minute, hour, dom, month, dow uint64 // bit sets
	domStar, dowStar              bool
}

// Parse reads a schedule: a five-field cron expression ("30 8 * * 1-5"), a shortcut (@hourly,
// @daily, @weekly, @monthly) or "@every 30m".
func Parse(s string) (*Spec, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("schedule is empty")
	}
	switch s {
	case "@hourly":
		s = "0 * * * *"
	case "@daily", "@midnight":
		s = "0 0 * * *"
	case "@weekly":
		s = "0 0 * * 0"
	case "@monthly":
		s = "0 0 1 * *"
	}
	if strings.HasPrefix(s, "@every") {
		d, err := time.ParseDuration(strings.TrimSpace(strings.TrimPrefix(s, "@every")))
		if err != nil {
			return nil, fmt.Errorf("@every needs a duration such as 30m or 2h: %w", err)
		}
		if d < MinEvery {
			return nil, fmt.Errorf("@every must be at least %s", MinEvery)
		}
		return &Spec{every: d}, nil
	}
	if strings.HasPrefix(s, "@") {
		return nil, fmt.Errorf("unknown shortcut %q (use @hourly, @daily, @weekly, @monthly or @every <duration>)", s)
	}
	f := strings.Fields(s)
	if len(f) != 5 {
		return nil, fmt.Errorf("a cron schedule has 5 fields (minute hour day-of-month month day-of-week), got %d", len(f))
	}
	var sp Spec
	var err error
	if sp.minute, _, err = field(f[0], 0, 59); err != nil {
		return nil, fmt.Errorf("minute: %w", err)
	}
	if sp.hour, _, err = field(f[1], 0, 23); err != nil {
		return nil, fmt.Errorf("hour: %w", err)
	}
	if sp.dom, sp.domStar, err = field(f[2], 1, 31); err != nil {
		return nil, fmt.Errorf("day of month: %w", err)
	}
	if sp.month, _, err = field(f[3], 1, 12); err != nil {
		return nil, fmt.Errorf("month: %w", err)
	}
	if sp.dow, sp.dowStar, err = field(f[4], 0, 7); err != nil {
		return nil, fmt.Errorf("day of week: %w", err)
	}
	if sp.dow&(1<<7) != 0 { // 7 is Sunday too
		sp.dow |= 1
	}
	return &sp, nil
}

// field parses one cron field into a bit set. star reports that it was a bare "*" (or "*/n").
func field(s string, lo, hi int) (bits uint64, star bool, err error) {
	for _, part := range strings.Split(s, ",") {
		step := 1
		if i := strings.Index(part, "/"); i >= 0 {
			step, err = strconv.Atoi(part[i+1:])
			if err != nil || step < 1 {
				return 0, false, fmt.Errorf("bad step in %q", part)
			}
			part = part[:i]
		}
		a, b := lo, hi
		switch {
		case part == "*":
			star = true
		case strings.Contains(part, "-"):
			p := strings.SplitN(part, "-", 2)
			if a, err = strconv.Atoi(p[0]); err != nil {
				return 0, false, fmt.Errorf("bad number in %q", part)
			}
			if b, err = strconv.Atoi(p[1]); err != nil {
				return 0, false, fmt.Errorf("bad number in %q", part)
			}
		default:
			if a, err = strconv.Atoi(part); err != nil {
				return 0, false, fmt.Errorf("bad number in %q", part)
			}
			b = a
			if step != 1 { // "5/10" means from 5 onwards
				b = hi
			}
		}
		if a < lo || b > hi || a > b {
			return 0, false, fmt.Errorf("%q is outside %d-%d", part, lo, hi)
		}
		for v := a; v <= b; v += step {
			bits |= 1 << uint(v)
		}
	}
	return bits, star, nil
}

// Next returns the first run time strictly after t, in t's location, or the zero time when the
// schedule never fires (for example February 31st).
func (s *Spec) Next(t time.Time) time.Time {
	if s.every > 0 {
		return t.Add(s.every)
	}
	t = t.Truncate(time.Minute).Add(time.Minute)
	limit := t.AddDate(5, 0, 0)
	for t.Before(limit) {
		switch {
		case s.month&(1<<uint(t.Month())) == 0:
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, t.Location())
		case !s.dayOK(t):
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, t.Location())
		case s.hour&(1<<uint(t.Hour())) == 0:
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, t.Location())
		case s.minute&(1<<uint(t.Minute())) == 0:
			t = t.Add(time.Minute)
		default:
			return t
		}
	}
	return time.Time{}
}

// dayOK follows cron: when both day-of-month and day-of-week are restricted, either may match.
func (s *Spec) dayOK(t time.Time) bool {
	dom := s.dom&(1<<uint(t.Day())) != 0
	dow := s.dow&(1<<uint(t.Weekday())) != 0
	if !s.domStar && !s.dowStar {
		return dom || dow
	}
	return dom && dow
}
