package selfcare

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Paths are the directories the agent can see.
type Paths struct {
	Data       string // the agent's home volume (BORDO_HOME)
	Sessions   string // one workspace per chat, shared with the sandbox
	Workspaces string // one git checkout per project
	Cache      string // the sandbox's dependency caches, when that volume is mounted here
	ChatDB     string // the chat database file
}

// Policy is how old something must be before cleanup may touch it.
type Policy struct {
	CacheMaxAge  time.Duration // a sandbox tool cache nobody has written to for this long
	SessionIdle  time.Duration // a chat workspace of a chat with no activity for this long
	CheckoutIdle time.Duration // a clean project checkout nobody has used for this long
	TempMaxAge   time.Duration // archived tool output and transcripts inside a workspace
}

func DefaultPolicy() Policy {
	const day = 24 * time.Hour
	return Policy{CacheMaxAge: 14 * day, SessionIdle: 7 * day, CheckoutIdle: 7 * day, TempMaxAge: 7 * day}
}

// Activity is what the agent knows about its chats right now.
type Activity struct {
	Updated map[string]time.Time // chat id -> last message
	Running map[string]bool      // ids of chats (workspaces) with a run in flight
}

// Config wires a Service. Zero values get defaults; Activity and Notify are optional.
type Config struct {
	Paths      Paths
	ProcDir    string // default /proc
	CgroupDir  string // default /sys/fs/cgroup
	Thresholds Thresholds
	Policy     Policy

	Interval        time.Duration // between checks (default 15 minutes)
	Cooldown        time.Duration // a level is not announced again within this long of its last announcement (default 6 hours)
	Reminder        time.Duration // a problem that stays is mentioned again after this long (default 24 hours)
	CleanupCooldown time.Duration // between automatic cleanups (default 1 hour)

	// Activity reports which chats exist and which are running. Without it no chat workspace is ever
	// planned for removal: not knowing which chats are active must not look like none being active.
	Activity func(ctx context.Context) (Activity, error)
	// Notify sends one phone notification.
	Notify func(title, body string)
	// LockCheckout takes the project's checkout lock so cleanup never removes one a tool is using.
	LockCheckout func(id string) (unlock func())
	// StatePath persists alert state across restarts, so an upgrade does not re-announce old news.
	StatePath string

	// Injection points for tests.
	Statfs func(path string) (total, free uint64, err error)
	Now    func() time.Time
	Git    func(ctx context.Context, dir string, args ...string) (string, error)
}

// Service measures, checks and cleans.
type Service struct {
	cfg Config

	mu    sync.Mutex // guards st
	st    state
	clean sync.Mutex // one cleanup at a time
}

// alertState is what is remembered about one thing that can run out (a filesystem or memory).
type alertState struct {
	Level       Level     `json:"level"`                  // current, ok when recovered
	Announced   Level     `json:"announced"`              // the level last pushed for the open problem
	AnnouncedAt time.Time `json:"announced_at,omitempty"` // when anything was last pushed for it
	LastPercent float64   `json:"last_percent"`
}

// CleanupRecord is what the last cleanup did.
type CleanupRecord struct {
	At         time.Time `json:"at"`
	Automatic  bool      `json:"automatic"`
	DryRun     bool      `json:"dry_run"`
	BytesFreed int64     `json:"bytes_freed"`
	Items      int       `json:"items"`
	Failed     int       `json:"failed"`
}

type state struct {
	Alerts      map[string]*alertState `json:"alerts"`
	LastCheck   time.Time              `json:"last_check,omitempty"`
	LastCleanup *CleanupRecord         `json:"last_cleanup,omitempty"`
}

// New returns a Service with defaults filled in and any saved state loaded.
func New(cfg Config) *Service {
	if cfg.ProcDir == "" {
		cfg.ProcDir = "/proc"
	}
	if cfg.CgroupDir == "" {
		cfg.CgroupDir = "/sys/fs/cgroup"
	}
	if cfg.Thresholds == (Thresholds{}) {
		cfg.Thresholds = DefaultThresholds()
	}
	if cfg.Policy == (Policy{}) {
		cfg.Policy = DefaultPolicy()
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 15 * time.Minute
	}
	if cfg.Cooldown <= 0 {
		cfg.Cooldown = 6 * time.Hour
	}
	if cfg.Reminder <= 0 {
		cfg.Reminder = 24 * time.Hour
	}
	if cfg.CleanupCooldown <= 0 {
		cfg.CleanupCooldown = time.Hour
	}
	if cfg.Statfs == nil {
		cfg.Statfs = statfs
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Git == nil {
		cfg.Git = runGit
	}
	s := &Service{cfg: cfg, st: state{Alerts: map[string]*alertState{}}}
	if cfg.StatePath != "" {
		if raw, err := os.ReadFile(cfg.StatePath); err == nil {
			var loaded state
			if json.Unmarshal(raw, &loaded) == nil && loaded.Alerts != nil {
				s.st = loaded
			}
		}
	}
	return s
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	// A prompt for credentials would hang the check; fail instead.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	return string(out), err
}

func (s *Service) save() {
	if s.cfg.StatePath == "" {
		return
	}
	raw, err := json.Marshal(s.st)
	if err != nil {
		return
	}
	tmp := s.cfg.StatePath + ".tmp"
	if os.WriteFile(tmp, raw, 0o600) == nil {
		_ = os.Rename(tmp, s.cfg.StatePath)
	}
}

func (s *Service) priorLevel(key string) Level {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a := s.st.Alerts[key]; a != nil {
		return a.Level
	}
	return LevelOK
}

// Reading is one measurement of the machine.
type Reading struct {
	At     time.Time `json:"at"`
	Disks  []Disk    `json:"disks"`
	Memory Memory    `json:"memory"`
}

// Measure reads disk and memory. It is cheap (a few syscalls), so the check loop calls it freely.
func (s *Service) Measure() Reading {
	return Reading{
		At:     s.cfg.Now(),
		Disks:  s.measureDisks(s.priorLevel),
		Memory: s.measureMemory(s.priorLevel("memory")),
	}
}

// CheckResult is what one pass of the check did.
type CheckResult struct {
	Reading  Reading        `json:"reading"`
	Notified []string       `json:"notified,omitempty"` // keys announced in this pass
	Cleanup  *CleanupRecord `json:"cleanup,omitempty"`
}

// Check measures, cleans automatically if a disk is at the cleanup threshold, and pushes one
// notification covering everything that newly crossed a threshold.
func (s *Service) Check(ctx context.Context) CheckResult {
	r := s.Measure()
	var rec *CleanupRecord
	if s.needsCleanup(r) && s.cleanupDue() {
		if res, err := s.runCleanup(ctx, nil, false, true); err == nil {
			rec = &CleanupRecord{At: res.At, Automatic: true, BytesFreed: res.BytesFreed, Items: len(res.Deleted), Failed: len(res.Failed)}
			r = s.Measure() // judge the alert by what is left after cleaning
		}
	}

	now := s.cfg.Now()
	type line struct {
		what   string
		labels []string
		tail   string
	}
	var lines []line
	var keys []string
	worst := LevelOK
	s.mu.Lock()
	s.st.LastCheck = now
	observe := func(key, what, label string, percent float64, level Level, detail string) {
		a := s.st.Alerts[key]
		if a == nil {
			a = &alertState{}
			s.st.Alerts[key] = a
		}
		a.Level, a.LastPercent = level, percent
		if level == LevelOK {
			// Recovered: the problem is closed. AnnouncedAt stays so a quick relapse is still inside the
			// cooldown of what the phone was last told.
			a.Announced = LevelOK
			return
		}
		announce := false
		switch {
		case a.Announced == LevelOK:
			// A fresh crossing. A relapse within the cooldown stays quiet, except into critical.
			announce = a.AnnouncedAt.IsZero() || now.Sub(a.AnnouncedAt) >= s.cfg.Cooldown || level == LevelCritical
		case level.rank() > a.Announced.rank():
			announce = true // the open problem got worse
		default:
			announce = now.Sub(a.AnnouncedAt) >= s.cfg.Reminder // still there: remind rarely
		}
		if !announce {
			return
		}
		a.Announced, a.AnnouncedAt = level, now
		keys = append(keys, key)
		tail := fmt.Sprintf("is %.0f%% used%s.", percent, detail)
		// Volumes on one filesystem read the same: say it once.
		merged := false
		for i := range lines {
			if lines[i].tail == tail && lines[i].what == what {
				lines[i].labels = append(lines[i].labels, label)
				merged = true
				break
			}
		}
		if !merged {
			lines = append(lines, line{what, []string{label}, tail})
		}
		if level.rank() > worst.rank() {
			worst = level
		}
	}
	for _, d := range r.Disks {
		observe("disk:"+d.Label, "Disk", d.Label, d.UsedPercent, d.Level, ", "+humanBytes(d.FreeBytes)+" free")
	}
	observe("memory", "Memory", r.Memory.Source, r.Memory.UsedPercent, r.Memory.Level, "")
	s.save()
	s.mu.Unlock()

	if len(lines) > 0 && s.cfg.Notify != nil {
		title := "Bordo is running low on space"
		if worst == LevelCritical {
			title = "Bordo is almost out of space"
		}
		var parts []string
		for _, l := range lines {
			parts = append(parts, l.what+" ("+strings.Join(l.labels, ", ")+") "+l.tail)
		}
		body := strings.Join(parts, " ")
		if rec != nil && rec.BytesFreed > 0 {
			body += " Cleanup freed " + humanBytes(uint64(rec.BytesFreed)) + "."
		}
		s.cfg.Notify(title, body)
	}
	return CheckResult{Reading: r, Notified: keys, Cleanup: rec}
}

func (s *Service) needsCleanup(r Reading) bool {
	for _, d := range r.Disks {
		if d.UsedPercent >= s.cfg.Thresholds.Cleanup {
			return true
		}
	}
	return false
}

func (s *Service) cleanupDue() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	lc := s.st.LastCleanup
	return lc == nil || !lc.Automatic || s.cfg.Now().Sub(lc.At) >= s.cfg.CleanupCooldown
}

// Run checks every interval until ctx is done.
func (s *Service) Run(ctx context.Context) {
	s.Check(ctx)
	t := time.NewTicker(s.cfg.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Check(ctx)
		}
	}
}

// Report is the answer to "how is the machine".
type Report struct {
	Reading     Reading        `json:"reading"`
	Consumers   *Consumers     `json:"consumers,omitempty"`
	Thresholds  Thresholds     `json:"thresholds"`
	Policy      map[string]int `json:"cleanup_after_days"`
	LastCheck   time.Time      `json:"last_check,omitempty"`
	LastCleanup *CleanupRecord `json:"last_cleanup,omitempty"`
	Active      []string       `json:"active_alerts"`
	Note        string         `json:"note,omitempty"`
}

// Health measures now. With consumers it also sizes the big consumers, which reads whole trees.
func (s *Service) Health(ctx context.Context, consumers bool) Report {
	r := Report{
		Reading:    s.Measure(),
		Thresholds: s.cfg.Thresholds,
		Policy: map[string]int{
			"sandbox_cache":     days(s.cfg.Policy.CacheMaxAge),
			"session_workspace": days(s.cfg.Policy.SessionIdle),
			"project_checkout":  days(s.cfg.Policy.CheckoutIdle),
			"temp_files":        days(s.cfg.Policy.TempMaxAge),
		},
		Active: []string{},
	}
	if consumers {
		c := s.Consume(ctx)
		r.Consumers = &c
	}
	s.mu.Lock()
	r.LastCheck = s.st.LastCheck
	if s.st.LastCleanup != nil {
		lc := *s.st.LastCleanup
		r.LastCleanup = &lc
	}
	for k, a := range s.st.Alerts {
		if a.Level != LevelOK {
			r.Active = append(r.Active, k+":"+string(a.Level))
		}
	}
	s.mu.Unlock()
	if s.cfg.Paths.Cache == "" {
		r.Note = "The sandbox dependency cache volume is not mounted in the agent, so it is neither measured nor cleaned."
	} else if _, err := os.Stat(s.cfg.Paths.Cache); err != nil {
		r.Note = "The sandbox dependency cache directory is not present here, so it is neither measured nor cleaned."
	}
	return r
}

func days(d time.Duration) int { return int(d / (24 * time.Hour)) }

func humanBytes(n uint64) string {
	const gb, mb, kb = 1 << 30, 1 << 20, 1 << 10
	switch {
	case n >= gb:
		return fmt.Sprintf("%.1f GB", float64(n)/gb)
	case n >= mb:
		return fmt.Sprintf("%.0f MB", float64(n)/mb)
	case n >= kb:
		return fmt.Sprintf("%.0f KB", float64(n)/kb)
	}
	return fmt.Sprintf("%d B", n)
}

// rel is a path for messages: relative to the volume it is on, so absolute server paths stay out of
// what the phone and the model see.
func (s *Service) rel(p string) string {
	for _, root := range []string{s.cfg.Paths.Cache, s.cfg.Paths.Sessions, s.cfg.Paths.Workspaces} {
		if root != "" {
			if r, err := filepath.Rel(root, p); err == nil && !strings.HasPrefix(r, "..") {
				return r
			}
		}
	}
	return filepath.Base(p)
}
