package selfcare

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const day = 24 * time.Hour

type fixture struct {
	t        *testing.T
	root     string
	svc      *Service
	now      time.Time
	pct      float64 // disk used percent the fake statfs reports
	act      Activity
	actErr   error
	mu       sync.Mutex
	notified []string
}

func newFixture(t *testing.T) *fixture {
	root := t.TempDir()
	f := &fixture{t: t, root: root, now: time.Now().Truncate(time.Second), pct: 50, act: Activity{Updated: map[string]time.Time{}, Running: map[string]bool{}}}
	for _, d := range []string{"data", "sessions", "workspaces", "cache"} {
		mustMkdir(t, filepath.Join(root, d))
	}
	f.svc = New(Config{
		Paths: Paths{Data: filepath.Join(root, "data"), Sessions: filepath.Join(root, "sessions"),
			Workspaces: filepath.Join(root, "workspaces"), Cache: filepath.Join(root, "cache"), ChatDB: filepath.Join(root, "data", "chats.db")},
		ProcDir:   filepath.Join(root, "proc"),
		CgroupDir: filepath.Join(root, "cg"),
		Now:       func() time.Time { return f.now },
		Statfs: func(string) (uint64, uint64, error) {
			return 1000 << 20, uint64((100 - f.pct) / 100 * float64(1000<<20)), nil
		},
		Activity: func(context.Context) (Activity, error) { return f.act, f.actErr },
		Notify: func(title, body string) {
			f.mu.Lock()
			f.notified = append(f.notified, title+" | "+body)
			f.mu.Unlock()
		},
		StatePath: filepath.Join(root, "state.json"),
	})
	return f
}

func mustMkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
}

// file writes n bytes at p and sets its mtime.
func (f *fixture) file(p string, n int, age time.Duration) {
	f.t.Helper()
	mustMkdir(f.t, filepath.Dir(p))
	if err := os.WriteFile(p, make([]byte, n), 0o644); err != nil {
		f.t.Fatal(err)
	}
	mt := f.now.Add(-age)
	if err := os.Chtimes(p, mt, mt); err != nil {
		f.t.Fatal(err)
	}
	// Directories carry the mtime of their newest entry, as they do once files have sat there a while.
	for d := filepath.Dir(p); d != f.root && strings.HasPrefix(d, f.root); d = filepath.Dir(d) {
		_ = os.Chtimes(d, mt, mt)
	}
}

// age sets the mtime of every file and directory under p, so the tree looks untouched since then.
func (f *fixture) age(p string, age time.Duration) {
	mt := f.now.Add(-age)
	_ = filepath.Walk(p, func(path string, _ os.FileInfo, _ error) error { return os.Chtimes(path, mt, mt) })
}

func (f *fixture) pushes() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.notified) }

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

// ---- measurement ----

const sampleMeminfo = `MemTotal:       16384000 kB
MemFree:         1000000 kB
MemAvailable:    4096000 kB
Buffers:          200000 kB
Cached:          3000000 kB
SwapTotal:             0 kB
`

func TestParseMeminfo(t *testing.T) {
	total, avail, ok := ParseMeminfo(strings.NewReader(sampleMeminfo))
	if !ok || total != 16384000*1024 || avail != 4096000*1024 {
		t.Fatalf("total=%d avail=%d ok=%v", total, avail, ok)
	}
	// Old kernels have no MemAvailable.
	total, avail, _ = ParseMeminfo(strings.NewReader("MemTotal: 1000 kB\nMemFree: 100 kB\nBuffers: 50 kB\nCached: 150 kB\n"))
	if total != 1000*1024 || avail != 300*1024 {
		t.Fatalf("fallback: total=%d avail=%d", total, avail)
	}
	if _, _, ok := ParseMeminfo(strings.NewReader("garbage")); ok {
		t.Fatal("garbage parsed")
	}
}

func TestParseCgroupMemory(t *testing.T) {
	// v2: usage minus inactive file cache.
	l, u, ok := ParseCgroupMemory("536870912\n", "400000000\n", "anon 1\ninactive_file 100000000\nactive_file 5\n")
	if !ok || l != 536870912 || u != 300000000 {
		t.Fatalf("v2: %d %d %v", l, u, ok)
	}
	for _, limit := range []string{"max\n", "", "9223372036854771712", "0"} {
		if _, _, ok := ParseCgroupMemory(limit, "1", ""); ok {
			t.Errorf("limit %q should mean no limit", limit)
		}
	}
	// inactive_file larger than usage never underflows.
	if _, u, _ := ParseCgroupMemory("1000", "10", "inactive_file 99999"); u != 10 {
		t.Errorf("underflow: %d", u)
	}
}

func TestMeasureMemoryUsesTheCgroupWhenItIsTighterThanTheHost(t *testing.T) {
	f := newFixture(t)
	f.file(filepath.Join(f.root, "proc", "meminfo"), 0, 0)
	if err := os.WriteFile(filepath.Join(f.root, "proc", "meminfo"), []byte(sampleMeminfo), 0o644); err != nil {
		t.Fatal(err)
	}
	m := f.svc.measureMemory(LevelOK)
	if m.Source != "host" || m.Level != LevelOK || int(m.HostUsedPercent) != 75 {
		t.Fatalf("host only: %+v", m)
	}
	cg := filepath.Join(f.root, "cg")
	mustMkdir(t, cg)
	_ = os.WriteFile(filepath.Join(cg, "memory.max"), []byte("536870912\n"), 0o644)
	_ = os.WriteFile(filepath.Join(cg, "memory.current"), []byte("483183821\n"), 0o644) // 90%
	m = f.svc.measureMemory(LevelOK)
	if m.Source != "cgroup" || m.Level != LevelCritical {
		t.Fatalf("cgroup: %+v", m)
	}
}

func TestMeasureMemoryReadsCgroupV1(t *testing.T) {
	f := newFixture(t)
	v1 := filepath.Join(f.root, "cg", "memory")
	mustMkdir(t, v1)
	_ = os.WriteFile(filepath.Join(v1, "memory.limit_in_bytes"), []byte("1000000\n"), 0o644)
	_ = os.WriteFile(filepath.Join(v1, "memory.usage_in_bytes"), []byte("850000\n"), 0o644)
	if m := f.svc.measureMemory(LevelOK); m.Source != "cgroup" || m.Level != LevelWarn {
		t.Fatalf("%+v", m)
	}
}

func TestLevelsHaveHysteresis(t *testing.T) {
	th := DefaultThresholds()
	cases := []struct {
		p     float64
		prior Level
		want  Level
	}{
		{79, LevelOK, LevelOK}, {80, LevelOK, LevelWarn}, {90, LevelOK, LevelCritical},
		{79, LevelWarn, LevelWarn}, {77, LevelWarn, LevelOK},
		{89, LevelCritical, LevelCritical}, {87, LevelCritical, LevelWarn},
	}
	for _, c := range cases {
		if got := th.level(c.p, c.prior); got != c.want {
			t.Errorf("level(%v, %s) = %s, want %s", c.p, c.prior, got, c.want)
		}
	}
}

func TestConsumeSizesTheKnownBigThings(t *testing.T) {
	f := newFixture(t)
	f.file(filepath.Join(f.root, "cache", "slot-0", "go-build", "a"), 5000, 1*day)
	f.file(filepath.Join(f.root, "sessions", "chat-a", "x"), 3000, 2*day)
	f.file(filepath.Join(f.root, "sessions", "chat-b", "x"), 1000, 40*day)
	f.file(filepath.Join(f.root, "workspaces", "p-1", "src"), 2000, 1*day)
	f.file(filepath.Join(f.root, "data", "chats.db"), 700, 0)
	f.file(filepath.Join(f.root, "data", "chats.db-wal"), 300, 0)
	c := f.svc.Consume(context.Background())
	if c.ChatDBBytes != 1000 {
		t.Errorf("chat db = %d", c.ChatDBBytes)
	}
	if len(c.Top) < 4 || c.Top[0].Name != "slot-0/go-build" || c.Top[0].Bytes != 5000 {
		t.Fatalf("top = %+v", c.Top)
	}
	counts := map[string]int{}
	for _, b := range c.SessionsByAge {
		counts[b.Label] = b.Count
	}
	if counts["1 to 7 days"] != 1 || counts["over 30 days"] != 1 {
		t.Errorf("age buckets = %+v", c.SessionsByAge)
	}
}

// ---- the check: thresholds, dedupe, cooldown, recovery ----

func TestCheckPushesOnceOnCrossingAndClearsOnRecovery(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.svc.Check(ctx)
	if f.pushes() != 0 {
		t.Fatal("a healthy machine must not push")
	}

	f.pct = 82 // below the cleanup threshold, above warn
	r := f.svc.Check(ctx)
	if f.pushes() != 1 || len(r.Notified) == 0 {
		t.Fatalf("crossing warn: pushes=%d", f.pushes())
	}
	if !strings.Contains(f.notified[0], "82%") {
		t.Errorf("message lacks the number: %s", f.notified[0])
	}
	// Same level on the next checks: nothing more, even though it is still a problem.
	for i := 0; i < 5; i++ {
		f.now = f.now.Add(15 * time.Minute)
		f.svc.Check(ctx)
	}
	if f.pushes() != 1 {
		t.Fatalf("spammed: %d pushes", f.pushes())
	}
	if len(f.svc.Health(ctx, false).Active) == 0 {
		t.Fatal("the open problem should be listed")
	}

	f.pct = 70 // recovered (below warn minus hysteresis)
	f.now = f.now.Add(15 * time.Minute)
	f.svc.Check(ctx)
	if len(f.svc.Health(ctx, false).Active) != 0 {
		t.Fatal("state not cleared on recovery")
	}
	if f.pushes() != 1 {
		t.Fatal("recovery must not push")
	}
}

func TestCheckEscalationPushesAgainButReminderWaits(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.pct = 82
	f.svc.Check(ctx)
	f.now = f.now.Add(15 * time.Minute)
	f.pct = 93 // worse: critical must not wait for a cooldown
	f.svc.Check(ctx)
	if f.pushes() != 2 {
		t.Fatalf("escalation pushes = %d", f.pushes())
	}
	f.now = f.now.Add(23 * time.Hour)
	f.svc.Check(ctx)
	if f.pushes() != 2 {
		t.Fatal("reminded too early")
	}
	f.now = f.now.Add(2 * time.Hour) // past 24h since the last push
	f.svc.Check(ctx)
	if f.pushes() != 3 {
		t.Fatalf("no reminder after a day: %d", f.pushes())
	}
}

func TestCheckCooldownSuppressesAFlappingWarning(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.pct = 82
	f.svc.Check(ctx) // push 1
	f.pct = 60
	f.now = f.now.Add(15 * time.Minute)
	f.svc.Check(ctx) // recovered
	f.pct = 82
	f.now = f.now.Add(15 * time.Minute)
	f.svc.Check(ctx) // relapse inside the 6h cooldown
	if f.pushes() != 1 {
		t.Fatalf("a relapse within the cooldown pushed: %d", f.pushes())
	}
	// It is still a problem when the cooldown ends, so the phone hears about it then.
	f.now = f.now.Add(7 * time.Hour)
	f.svc.Check(ctx)
	if f.pushes() != 2 {
		t.Fatalf("not announced after the cooldown: %d", f.pushes())
	}
}

func TestCheckRelapseIntoCriticalIgnoresTheCooldown(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.pct = 82
	f.svc.Check(ctx)
	f.pct = 60
	f.now = f.now.Add(time.Minute)
	f.svc.Check(ctx)
	f.pct = 96
	f.now = f.now.Add(time.Minute)
	f.svc.Check(ctx)
	if f.pushes() != 2 {
		t.Fatalf("critical relapse: %d", f.pushes())
	}
}

func TestStateSurvivesARestart(t *testing.T) {
	f := newFixture(t)
	f.pct = 82
	f.svc.Check(context.Background())
	again := New(f.svc.cfg)
	f.now = f.now.Add(time.Hour)
	again.Check(context.Background())
	if f.pushes() != 1 {
		t.Fatalf("a restart re-announced the same problem: %d", f.pushes())
	}
}

func TestCheckCoversMemoryToo(t *testing.T) {
	f := newFixture(t)
	cg := filepath.Join(f.root, "cg")
	mustMkdir(t, cg)
	_ = os.WriteFile(filepath.Join(cg, "memory.max"), []byte("1000\n"), 0o644)
	_ = os.WriteFile(filepath.Join(cg, "memory.current"), []byte("920\n"), 0o644)
	f.svc.Check(context.Background())
	if f.pushes() != 1 || !strings.Contains(f.notified[0], "Memory") {
		t.Fatalf("memory: %v", f.notified)
	}
}

// ---- cleanup ----

func TestAutomaticCleanupRunsAtTheThresholdAndIsRateLimited(t *testing.T) {
	f := newFixture(t)
	old := filepath.Join(f.root, "cache", "slot-0", "npm")
	f.file(filepath.Join(old, "pkg"), 4096, 30*day)
	ctx := context.Background()

	f.pct = 84 // below the cleanup threshold
	f.svc.Check(ctx)
	if !exists(old) {
		t.Fatal("cleaned below the threshold")
	}
	f.pct = 91
	r := f.svc.Check(ctx)
	if exists(old) || r.Cleanup == nil || r.Cleanup.BytesFreed != 4096 || !r.Cleanup.Automatic {
		t.Fatalf("cleanup: %+v exists=%v", r.Cleanup, exists(old))
	}
	if !strings.Contains(f.notified[len(f.notified)-1], "Cleanup freed") {
		t.Errorf("the push should say what cleanup freed: %v", f.notified)
	}
	// Another old cache appears; within the cooldown the automatic cleanup waits.
	f.file(filepath.Join(old, "pkg2"), 10, 30*day)
	f.age(old, 30*day)
	f.now = f.now.Add(10 * time.Minute)
	f.svc.Check(ctx)
	if !exists(old) {
		t.Fatal("automatic cleanup ran twice within its cooldown")
	}
}

func TestPlanNeverIncludesActiveChats(t *testing.T) {
	f := newFixture(t)
	for _, id := range []string{"running", "recent-chat", "idle-chat", "orphan"} {
		f.file(filepath.Join(f.root, "sessions", id, "work", "big"), 1000, 30*day)
		f.age(filepath.Join(f.root, "sessions", id), 30*day)
	}
	f.act.Running["running"] = true                    // old files but a run is in flight
	f.act.Updated["recent-chat"] = f.now.Add(-1 * day) // files old, chat spoke yesterday
	f.act.Updated["idle-chat"] = f.now.Add(-30 * day)

	plan, err := f.svc.BuildPlan(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, it := range plan.Items {
		names = append(names, it.Name)
	}
	got := strings.Join(names, ",")
	if !strings.Contains(got, "chat idle-cha") || !strings.Contains(got, "chat orphan") {
		t.Fatalf("idle chats missing from the plan: %s", got)
	}
	if strings.Contains(got, "running") || strings.Contains(got, "recent-c") {
		t.Fatalf("an active chat is in the plan: %s", got)
	}
	var reasons []string
	for _, s := range plan.Skipped {
		reasons = append(reasons, s.Name+": "+s.Reason)
	}
	if !strings.Contains(strings.Join(reasons, ";"), "a run is in progress") {
		t.Errorf("skipped = %v", reasons)
	}
}

func TestPlanLeavesChatWorkspacesAloneWhenActivityIsUnknown(t *testing.T) {
	f := newFixture(t)
	f.file(filepath.Join(f.root, "sessions", "old", "x"), 1000, 90*day)
	f.age(filepath.Join(f.root, "sessions", "old"), 90*day)
	f.actErr = os.ErrDeadlineExceeded
	plan, _ := f.svc.BuildPlan(context.Background(), nil)
	if len(plan.Items) != 0 {
		t.Fatalf("planned without knowing which chats are active: %+v", plan.Items)
	}
	f.svc.cfg.Activity = nil
	if plan, _ = f.svc.BuildPlan(context.Background(), nil); len(plan.Items) != 0 {
		t.Fatal("planned with no activity source")
	}
}

func TestSandboxMetaKeepsASessionTheSandboxStillUses(t *testing.T) {
	f := newFixture(t)
	f.file(filepath.Join(f.root, "sessions", "chat1", "x"), 100, 30*day)
	f.age(filepath.Join(f.root, "sessions", "chat1"), 30*day)
	f.file(filepath.Join(f.root, "sessions", ".meta", "chat1"), 0, 1*day) // a command ran yesterday
	plan, _ := f.svc.BuildPlan(context.Background(), nil)
	if len(plan.Items) != 0 {
		t.Fatalf("a session with a recent command was planned: %+v", plan.Items)
	}
}

func TestPlanCachesOnlyOldOnes(t *testing.T) {
	f := newFixture(t)
	f.file(filepath.Join(f.root, "cache", "slot-0", "old-tool", "a"), 2000, 20*day)
	f.file(filepath.Join(f.root, "cache", "slot-0", "fresh-tool", "a"), 9000, 20*day)
	f.file(filepath.Join(f.root, "cache", "slot-0", "fresh-tool", "b"), 1, 1*day) // one recent write keeps the whole cache
	f.file(filepath.Join(f.root, "cache", "stray-file"), 50, 90*day)
	plan, _ := f.svc.BuildPlan(context.Background(), []string{CatCache})
	if len(plan.Items) != 1 || plan.Items[0].Name != "slot-0/old-tool" || plan.TotalBytes != 2000 {
		t.Fatalf("plan = %+v", plan)
	}
}

func TestPlanTempFilesOnlyOldOnesInAnIdleOrBusyChat(t *testing.T) {
	f := newFixture(t)
	sess := filepath.Join(f.root, "sessions", "chat1")
	f.file(filepath.Join(sess, ".bordo", "transcripts", "old.md"), 500, 10*day)
	f.file(filepath.Join(sess, ".bordo", "transcripts", "new.md"), 500, 1*day)
	f.file(filepath.Join(sess, "keep.txt"), 500, 10*day) // real work is never "temp"
	f.act.Updated["chat1"] = f.now.Add(-1 * day)
	plan, _ := f.svc.BuildPlan(context.Background(), nil)
	if len(plan.Items) != 1 || plan.Items[0].Category != CatTemp || !strings.HasSuffix(plan.Items[0].Name, "old.md") {
		t.Fatalf("plan = %+v", plan.Items)
	}
	res, _ := f.svc.Cleanup(context.Background(), nil, false)
	if res.BytesFreed != 500 || exists(filepath.Join(sess, ".bordo", "transcripts", "old.md")) ||
		!exists(filepath.Join(sess, ".bordo", "transcripts", "new.md")) || !exists(filepath.Join(sess, "keep.txt")) {
		t.Fatalf("result = %+v", res)
	}
	// A run in flight protects even its old archived files.
	f.file(filepath.Join(sess, ".bordo", "transcripts", "old2.md"), 10, 10*day)
	f.act.Running["chat1"] = true
	if plan, _ = f.svc.BuildPlan(context.Background(), nil); len(plan.Items) != 0 {
		t.Fatalf("temp files of a running chat planned: %+v", plan.Items)
	}
}

func TestDryRunDeletesNothingAndRealRunDeletesExactlyThePlan(t *testing.T) {
	f := newFixture(t)
	cache := filepath.Join(f.root, "cache", "slot-1", "pip")
	idle := filepath.Join(f.root, "sessions", "idle")
	active := filepath.Join(f.root, "sessions", "active")
	freshCache := filepath.Join(f.root, "cache", "slot-1", "go")
	f.file(filepath.Join(cache, "w"), 1000, 30*day)
	f.file(filepath.Join(idle, "w"), 2000, 30*day)
	f.age(idle, 30*day)
	f.file(filepath.Join(active, "w"), 4000, 30*day)
	f.age(active, 30*day)
	f.file(filepath.Join(freshCache, "w"), 8000, 1*day)
	f.act.Running["active"] = true
	f.file(filepath.Join(f.root, "sessions", ".meta", "idle"), 0, 30*day)
	ctx := context.Background()

	dry, err := f.svc.Cleanup(ctx, nil, true)
	if err != nil || !dry.DryRun || len(dry.Deleted) != 2 || dry.BytesFreed != 3000 {
		t.Fatalf("dry run: %+v err=%v", dry, err)
	}
	for _, p := range []string{cache, idle, active, freshCache} {
		if !exists(p) {
			t.Fatalf("a dry run deleted %s", p)
		}
	}
	if f.svc.st.LastCleanup != nil {
		t.Error("a dry run must not count as a cleanup")
	}

	real, _ := f.svc.Cleanup(ctx, nil, false)
	if real.BytesFreed != 3000 || len(real.Deleted) != 2 || len(real.Failed) != 0 {
		t.Fatalf("real run: %+v", real)
	}
	if exists(cache) || exists(idle) || exists(filepath.Join(f.root, "sessions", ".meta", "idle")) {
		t.Fatal("planned items survived")
	}
	if !exists(active) || !exists(freshCache) {
		t.Fatal("something outside the plan was deleted")
	}
	// Idempotent: nothing more to do.
	again, _ := f.svc.Cleanup(ctx, nil, false)
	if len(again.Deleted) != 0 || again.BytesFreed != 0 {
		t.Fatalf("second run: %+v", again)
	}
	if f.svc.st.LastCleanup == nil || f.svc.st.LastCleanup.BytesFreed != 0 {
		t.Errorf("last cleanup = %+v", f.svc.st.LastCleanup)
	}
}

func TestExecuteRechecksAChatThatStartedRunningAfterThePlan(t *testing.T) {
	f := newFixture(t)
	idle := filepath.Join(f.root, "sessions", "idle")
	f.file(filepath.Join(idle, "w"), 100, 30*day)
	f.age(idle, 30*day)
	plan, _ := f.svc.BuildPlan(context.Background(), nil)
	if len(plan.Items) != 1 {
		t.Fatal("setup")
	}
	f.act.Running["idle"] = true // the user came back between the plan and the delete
	res := f.svc.execute(context.Background(), plan, false)
	if !exists(idle) || len(res.Deleted) != 0 || len(res.Skipped) != 1 {
		t.Fatalf("%+v", res)
	}
}

func TestExecuteRefusesPathsOutsideTheAllowList(t *testing.T) {
	f := newFixture(t)
	outside := filepath.Join(f.root, "data", "precious")
	f.file(outside, 10, 90*day)
	cases := []Item{
		{Category: CatSession, Path: outside, Name: "x"},
		{Category: CatCache, Path: filepath.Join(f.root, "cache"), Name: "root of the cache"},
		{Category: CatCache, Path: filepath.Join(f.root, "cache", "slot-0"), Name: "a whole slot"},
		{Category: CatSession, Path: filepath.Join(f.root, "sessions", ".meta"), Name: "meta"},
		{Category: CatSession, Path: filepath.Join(f.root, "sessions", "..", "data"), Name: "dotdot"},
		{Category: CatCheckout, Path: f.root, Name: "everything"},
		{Category: "something_else", Path: outside, Name: "unknown category"},
	}
	res := f.svc.execute(context.Background(), Plan{Items: cases}, false)
	if len(res.Failed) != len(cases) || len(res.Deleted) != 0 || !exists(outside) {
		t.Fatalf("%+v", res)
	}
}

func TestExecuteNeverFollowsASymlink(t *testing.T) {
	f := newFixture(t)
	target := filepath.Join(f.root, "data", "precious")
	f.file(filepath.Join(target, "f"), 10, 0)
	link := filepath.Join(f.root, "sessions", "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skip("no symlinks")
	}
	res := f.svc.execute(context.Background(), Plan{Items: []Item{{Category: CatSession, Path: link, Name: "link"}}}, false)
	if len(res.Failed) != 1 || !exists(filepath.Join(target, "f")) {
		t.Fatalf("%+v", res)
	}
}

func TestUnknownCategoryIsRejected(t *testing.T) {
	f := newFixture(t)
	if _, err := f.svc.Cleanup(context.Background(), []string{"everything"}, true); err == nil {
		t.Fatal("unknown category accepted")
	}
}

// ---- checkouts, with real git ----

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// checkoutFixture makes an origin and clones it under workspaces/<id>.
func (f *fixture) checkout(id string) string {
	if _, err := exec.LookPath("git"); err != nil {
		f.t.Skip("git not installed")
	}
	origin := filepath.Join(f.root, "origin-"+id+".git")
	gitIn(f.t, f.root, "init", "--bare", "-b", "main", origin)
	seed := filepath.Join(f.root, "seed-"+id)
	gitIn(f.t, f.root, "clone", origin, seed)
	gitIn(f.t, seed, "checkout", "-b", "main")
	f.file(filepath.Join(seed, "README"), 10, 0)
	gitIn(f.t, seed, "add", "-A")
	gitIn(f.t, seed, "commit", "-m", "init")
	gitIn(f.t, seed, "push", "origin", "main")
	dir := filepath.Join(f.root, "workspaces", id)
	gitIn(f.t, f.root, "clone", origin, dir)
	return dir
}

func (f *fixture) idleCheckout(dir string) { f.age(dir, 30*day) }

func TestPlanIncludesOnlyCleanIdleCheckouts(t *testing.T) {
	f := newFixture(t)
	clean := f.checkout("clean")
	dirty := f.checkout("dirty")
	unpushed := f.checkout("unpushed")
	untracked := f.checkout("untracked")
	stashed := f.checkout("stashed")
	fresh := f.checkout("fresh")

	f.file(filepath.Join(dirty, "README"), 99, 0)
	f.file(filepath.Join(unpushed, "new.txt"), 5, 0)
	gitIn(t, unpushed, "add", "-A")
	gitIn(t, unpushed, "commit", "-m", "local only")
	f.file(filepath.Join(untracked, "notes.txt"), 5, 0)
	f.file(filepath.Join(stashed, "README"), 77, 0)
	gitIn(t, stashed, "stash")
	for _, d := range []string{clean, dirty, unpushed, untracked, stashed} {
		f.idleCheckout(d)
	}
	// "fresh" is clean but was used a moment ago.
	_ = fresh

	plan, err := f.svc.BuildPlan(context.Background(), []string{CatCheckout})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Items) != 1 || plan.Items[0].Name != "checkout clean" {
		t.Fatalf("plan = %+v", plan.Items)
	}
	skipped := map[string]bool{}
	for _, s := range plan.Skipped {
		skipped[s.Name] = true
	}
	for _, id := range []string{"dirty", "unpushed", "untracked", "stashed"} {
		if !skipped["checkout "+id] {
			t.Errorf("checkout %s should be reported as skipped", id)
		}
	}

	res, _ := f.svc.Cleanup(context.Background(), []string{CatCheckout}, false)
	if len(res.Deleted) != 1 || exists(clean) {
		t.Fatalf("%+v", res)
	}
	for _, d := range []string{dirty, unpushed, untracked, stashed, fresh} {
		if !exists(d) {
			t.Errorf("%s was deleted", filepath.Base(d))
		}
	}
}

func TestCheckoutWithoutGitIsNeverClean(t *testing.T) {
	f := newFixture(t)
	d := filepath.Join(f.root, "workspaces", "p-x")
	f.file(filepath.Join(d, "a"), 10, 90*day)
	f.age(d, 90*day)
	plan, _ := f.svc.BuildPlan(context.Background(), []string{CatCheckout})
	if len(plan.Items) != 0 {
		t.Fatal("a directory that is not a git checkout was planned")
	}
}

func TestCheckoutLockIsHeldWhileChecking(t *testing.T) {
	f := newFixture(t)
	d := f.checkout("p-1")
	f.idleCheckout(d)
	var locked []string
	f.svc.cfg.LockCheckout = func(id string) func() {
		locked = append(locked, id)
		return func() {}
	}
	if _, err := f.svc.BuildPlan(context.Background(), []string{CatCheckout}); err != nil {
		t.Fatal(err)
	}
	if len(locked) != 1 || locked[0] != "p-1" {
		t.Fatalf("locks = %v", locked)
	}
}

func TestHealthReportsWhatItKnows(t *testing.T) {
	f := newFixture(t)
	f.pct = 82
	f.svc.Check(context.Background())
	rep := f.svc.Health(context.Background(), true)
	if len(rep.Reading.Disks) != 4 || rep.Reading.Disks[0].Level != LevelWarn || rep.Consumers == nil || rep.LastCheck.IsZero() || len(rep.Active) == 0 {
		t.Fatalf("%+v", rep)
	}
	if rep.Policy[CatSession] != 7 || rep.Thresholds.Critical != 90 {
		t.Fatalf("policy/thresholds: %+v", rep)
	}
	f.svc.cfg.Paths.Cache = ""
	if rep = f.svc.Health(context.Background(), false); rep.Note == "" {
		t.Error("a cache volume that is not mounted should be said")
	}
}

func TestRunStopsWithItsContext(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.svc.Run(ctx); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}
