// Package selfcare is how the platform looks after its own machine: it measures disk and memory,
// names what is using the space, cleans what is safe to clean and pushes a notification to the phone
// when something nears a limit. The failures it exists to prevent (a full disk taking a region
// offline, a cache that grew unnoticed) used to be found over SSH with `df -h`.
//
// Everything that touches the machine takes its paths and clock from Config, so tests run on temp
// directories and sample /proc files.
package selfcare

import (
	"bufio"
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Level says how close a measurement is to its limit.
type Level string

const (
	LevelOK       Level = "ok"
	LevelWarn     Level = "warn"
	LevelCritical Level = "critical"
)

func (l Level) rank() int {
	switch l {
	case LevelCritical:
		return 2
	case LevelWarn:
		return 1
	}
	return 0
}

// Thresholds are percentages of a filesystem or memory limit that is in use.
type Thresholds struct {
	Warn     float64 `json:"warn"`
	Critical float64 `json:"critical"`
	// Cleanup is the disk usage at which the automatic cleanup runs.
	Cleanup float64 `json:"cleanup"`
}

// DefaultThresholds match the CLI's disk check (80 warn, 90 critical) and start cleaning at 85.
func DefaultThresholds() Thresholds { return Thresholds{Warn: 80, Critical: 90, Cleanup: 85} }

// hysteresis keeps a reading that hovers around a threshold from flapping between levels: a level is
// only left once the reading is this many points below its threshold.
const hysteresis = 2.0

func (t Thresholds) level(percent float64, prior Level) Level {
	switch {
	case percent >= t.Critical:
		return LevelCritical
	case prior == LevelCritical && percent >= t.Critical-hysteresis:
		return LevelCritical
	case percent >= t.Warn:
		return LevelWarn
	case prior.rank() >= 1 && percent >= t.Warn-hysteresis:
		return LevelWarn
	}
	return LevelOK
}

// Disk is one filesystem the agent can see.
type Disk struct {
	Label       string  `json:"label"`
	Path        string  `json:"-"` // server paths stay out of what the phone and the model see
	TotalBytes  uint64  `json:"total_bytes"`
	FreeBytes   uint64  `json:"free_bytes"`
	UsedPercent float64 `json:"used_percent"`
	Level       Level   `json:"level"`
}

// Memory is host memory plus, when the agent runs in a container with a limit, the cgroup's.
type Memory struct {
	HostTotalBytes     uint64  `json:"host_total_bytes"`
	HostAvailableBytes uint64  `json:"host_available_bytes"`
	HostUsedPercent    float64 `json:"host_used_percent"`

	// CgroupLimitBytes is 0 when the container has no memory limit.
	CgroupLimitBytes  uint64  `json:"cgroup_limit_bytes,omitempty"`
	CgroupUsedBytes   uint64  `json:"cgroup_used_bytes,omitempty"`
	CgroupUsedPercent float64 `json:"cgroup_used_percent,omitempty"`

	// UsedPercent is the figure the thresholds apply to: the cgroup's when it has a limit below the
	// host's memory (that is what the OOM killer enforces), otherwise the host's.
	UsedPercent float64 `json:"used_percent"`
	Source      string  `json:"source"` // "cgroup" or "host"
	Level       Level   `json:"level"`
}

// ParseMeminfo reads /proc/meminfo. MemAvailable is the kernel's estimate of what can be allocated
// without swapping; older kernels lack it, so it is rebuilt from free, buffers and cache.
func ParseMeminfo(r io.Reader) (total, available uint64, ok bool) {
	vals := map[string]uint64{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		name, rest, found := strings.Cut(sc.Text(), ":")
		if !found {
			continue
		}
		f := strings.Fields(rest)
		if len(f) == 0 {
			continue
		}
		n, err := strconv.ParseUint(f[0], 10, 64)
		if err != nil {
			continue
		}
		if len(f) > 1 && strings.EqualFold(f[1], "kB") {
			n *= 1024
		}
		vals[name] = n
	}
	total = vals["MemTotal"]
	if total == 0 {
		return 0, 0, false
	}
	available, has := vals["MemAvailable"]
	if !has {
		available = vals["MemFree"] + vals["Buffers"] + vals["Cached"]
	}
	if available > total {
		available = total
	}
	return total, available, true
}

// unlimited is how cgroup v1 spells "no limit": a number close to 2^63.
const unlimited = 1 << 60

// ParseCgroupMemory reads a container's memory limit and working set from the cgroup files, given
// as their text. A limit of "max" (v2) or a huge number (v1) means none. The working set excludes
// inactive file cache, which the kernel drops under pressure, so a container that merely read many
// files does not look full.
func ParseCgroupMemory(limit, current, stat string) (limitBytes, usedBytes uint64, ok bool) {
	limit = strings.TrimSpace(limit)
	if limit == "" || limit == "max" {
		return 0, 0, false
	}
	l, err := strconv.ParseUint(limit, 10, 64)
	if err != nil || l == 0 || l >= unlimited {
		return 0, 0, false
	}
	u, err := strconv.ParseUint(strings.TrimSpace(current), 10, 64)
	if err != nil {
		return 0, 0, false
	}
	for _, line := range strings.Split(stat, "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && (f[0] == "inactive_file" || f[0] == "total_inactive_file") {
			if n, err := strconv.ParseUint(f[1], 10, 64); err == nil && n < u {
				u -= n
			}
			break
		}
	}
	return l, u, true
}

func readText(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

func (s *Service) measureMemory(prior Level) Memory {
	var m Memory
	if f, err := os.Open(filepath.Join(s.cfg.ProcDir, "meminfo")); err == nil {
		total, avail, ok := ParseMeminfo(f)
		_ = f.Close()
		if ok {
			m.HostTotalBytes, m.HostAvailableBytes = total, avail
			m.HostUsedPercent = pct(total-avail, total)
		}
	}
	// cgroup v2 first, then v1.
	cg := s.cfg.CgroupDir
	limit, used, ok := ParseCgroupMemory(readText(filepath.Join(cg, "memory.max")), readText(filepath.Join(cg, "memory.current")), readText(filepath.Join(cg, "memory.stat")))
	if !ok {
		v1 := filepath.Join(cg, "memory")
		limit, used, ok = ParseCgroupMemory(readText(filepath.Join(v1, "memory.limit_in_bytes")), readText(filepath.Join(v1, "memory.usage_in_bytes")), readText(filepath.Join(v1, "memory.stat")))
	}
	m.Source, m.UsedPercent = "host", m.HostUsedPercent
	if ok {
		m.CgroupLimitBytes, m.CgroupUsedBytes = limit, used
		m.CgroupUsedPercent = pct(used, limit)
		if m.HostTotalBytes == 0 || limit < m.HostTotalBytes {
			m.Source, m.UsedPercent = "cgroup", m.CgroupUsedPercent
		}
	}
	m.Level = s.cfg.Thresholds.level(m.UsedPercent, prior)
	return m
}

func pct(used, total uint64) float64 {
	if total == 0 {
		return 0
	}
	return float64(used) / float64(total) * 100
}

func statfs(path string) (total, free uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	bs := uint64(st.Bsize)
	return uint64(st.Blocks) * bs, uint64(st.Bavail) * bs, nil
}

// watchedPaths are the directories whose filesystems matter, in the order they are reported.
func (s *Service) watchedPaths() []struct{ label, path string } {
	p := s.cfg.Paths
	var out []struct{ label, path string }
	for _, w := range []struct{ label, path string }{
		{"data", p.Data}, {"sessions", p.Sessions}, {"workspaces", p.Workspaces}, {"cache", p.Cache},
	} {
		if w.path != "" {
			out = append(out, w)
		}
	}
	return out
}

func (s *Service) measureDisks(prior func(key string) Level) []Disk {
	var out []Disk
	for _, w := range s.watchedPaths() {
		total, free, err := s.cfg.Statfs(w.path)
		if err != nil || total == 0 {
			continue // a volume this agent does not mount is simply not visible
		}
		d := Disk{Label: w.label, Path: w.path, TotalBytes: total, FreeBytes: free, UsedPercent: pct(total-free, total)}
		d.Level = s.cfg.Thresholds.level(d.UsedPercent, prior("disk:"+w.label))
		out = append(out, d)
	}
	return out
}

// Consumer is something that takes disk space and can be named.
type Consumer struct {
	Category string    `json:"category"`
	Name     string    `json:"name"`
	Bytes    int64     `json:"bytes"`
	Files    int       `json:"files,omitempty"`
	Newest   time.Time `json:"last_modified,omitempty"`
}

// walkLimit bounds how many entries one size scan visits, so a runaway tree cannot stall a check.
const walkLimit = 1_000_000

// dirStats sums the apparent size of the files under root (symlinks are counted as links, never
// followed) and finds the newest modification time. Unreadable entries are skipped.
func dirStats(ctx context.Context, root string) (bytes int64, files int, newest time.Time) {
	seen := 0
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if seen++; seen > walkLimit || ctx.Err() != nil {
			return fs.SkipAll
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		if d.Type().IsRegular() {
			bytes += info.Size()
			files++
		}
		return nil
	})
	return
}

// AgeBucket counts chat workspaces by how long they have been idle.
type AgeBucket struct {
	Label string `json:"label"`
	Count int    `json:"count"`
	Bytes int64  `json:"bytes"`
}

// Consumers is what is using the space, largest first within each group.
type Consumers struct {
	Top           []Consumer  `json:"top"`
	SessionsByAge []AgeBucket `json:"sessions_by_age"`
	ChatDBBytes   int64       `json:"chat_db_bytes"`
}

var ageBuckets = []struct {
	label string
	max   time.Duration
}{
	{"under 1 day", 24 * time.Hour}, {"1 to 7 days", 7 * 24 * time.Hour},
	{"7 to 30 days", 30 * 24 * time.Hour}, {"over 30 days", 0},
}

const topConsumers = 12

// Consume measures the known big consumers. It reads the whole tree of every cache, workspace and
// checkout, so it is meant for a person asking, not for every check.
func (s *Service) Consume(ctx context.Context) Consumers {
	p, now := s.cfg.Paths, s.cfg.Now()
	var all []Consumer
	out := Consumers{SessionsByAge: make([]AgeBucket, len(ageBuckets))}
	for i, b := range ageBuckets {
		out.SessionsByAge[i].Label = b.label
	}

	// Sandbox dependency caches: one per tool inside each slot.
	for _, slot := range subdirs(p.Cache) {
		for _, tool := range subdirs(filepath.Join(p.Cache, slot)) {
			n, f, newest := dirStats(ctx, filepath.Join(p.Cache, slot, tool))
			all = append(all, Consumer{Category: "sandbox_cache", Name: slot + "/" + tool, Bytes: n, Files: f, Newest: newest})
		}
	}
	// Chat workspaces, bucketed by idleness.
	for _, id := range subdirs(p.Sessions) {
		if strings.HasPrefix(id, ".") {
			continue
		}
		n, f, newest := dirStats(ctx, filepath.Join(p.Sessions, id))
		all = append(all, Consumer{Category: "session_workspace", Name: id, Bytes: n, Files: f, Newest: newest})
		age := now.Sub(newest)
		for i, b := range ageBuckets {
			if b.max == 0 || age < b.max {
				out.SessionsByAge[i].Count++
				out.SessionsByAge[i].Bytes += n
				break
			}
		}
	}
	// Per-project checkouts.
	for _, id := range subdirs(p.Workspaces) {
		n, f, newest := dirStats(ctx, filepath.Join(p.Workspaces, id))
		all = append(all, Consumer{Category: "project_checkout", Name: id, Bytes: n, Files: f, Newest: newest})
	}
	// The chat database and its write-ahead log.
	if p.ChatDB != "" {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if st, err := os.Stat(p.ChatDB + suffix); err == nil {
				out.ChatDBBytes += st.Size()
			}
		}
		if out.ChatDBBytes > 0 {
			all = append(all, Consumer{Category: "chat_db", Name: filepath.Base(p.ChatDB), Bytes: out.ChatDBBytes, Files: 1})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Bytes > all[j].Bytes })
	if len(all) > topConsumers {
		all = all[:topConsumers]
	}
	out.Top = all
	return out
}

func subdirs(dir string) []string {
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out
}
