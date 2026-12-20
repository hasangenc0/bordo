package selfcare

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Cleanup only ever touches four allow-listed categories, each recreated on demand:
//   - sandbox_cache:     a tool's dependency cache (module and npm downloads) nobody has written to lately
//   - session_workspace: a chat's scratch directory, for a chat idle for days with no run in flight
//   - temp_files:        archived tool output and transcripts inside a chat workspace
//   - project_checkout:  a git checkout with nothing that exists only there, idle for days
//
// A plan is always computed first and every item is re-checked at the moment it is deleted.
const (
	CatCache    = "sandbox_cache"
	CatSession  = "session_workspace"
	CatTemp     = "temp_files"
	CatCheckout = "project_checkout"
)

// Categories lists every category, for validation and documentation.
var Categories = []string{CatCache, CatSession, CatTemp, CatCheckout}

var (
	sessionIDRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	checkoutIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

// sessionMetaDir is where the sandbox keeps the time of each session's last command.
const sessionMetaDir = ".meta"

// maxPlanItems keeps a plan readable and bounded; the next cleanup picks up the rest.
const maxPlanItems = 2000

// Item is one thing a cleanup would delete.
type Item struct {
	Category string    `json:"category"`
	Path     string    `json:"-"` // never shown: callers see Name
	Name     string    `json:"name"`
	Bytes    int64     `json:"bytes"`
	Idle     time.Time `json:"last_activity,omitempty"`
	Reason   string    `json:"reason"`
}

// Skipped is something that looked old but was left alone, and why.
type Skipped struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// Plan is what a cleanup would delete right now.
type Plan struct {
	Items      []Item    `json:"items"`
	TotalBytes int64     `json:"total_bytes"`
	Skipped    []Skipped `json:"skipped,omitempty"`
}

// Failure is an item that could not be deleted.
type Failure struct {
	Name  string `json:"name"`
	Error string `json:"error"`
}

// Result is what a cleanup did, or in a dry run what it would do.
type Result struct {
	At         time.Time `json:"at"`
	DryRun     bool      `json:"dry_run"`
	Deleted    []Item    `json:"deleted"` // in a dry run: the items that would be deleted
	Failed     []Failure `json:"failed,omitempty"`
	Skipped    []Skipped `json:"skipped,omitempty"`
	BytesFreed int64     `json:"bytes_freed"` // in a dry run: bytes that would be freed
}

func newer(ts ...time.Time) time.Time {
	var m time.Time
	for _, t := range ts {
		if t.After(m) {
			m = t
		}
	}
	return m
}

// BuildPlan works out what is safe to delete. categories filters it (nil means all).
func (s *Service) BuildPlan(ctx context.Context, categories []string) (Plan, error) {
	want := map[string]bool{}
	for _, c := range categories {
		want[c] = true
	}
	use := func(c string) bool { return len(want) == 0 || want[c] }

	var plan Plan
	add := func(it Item) {
		if len(plan.Items) >= maxPlanItems {
			return
		}
		plan.Items = append(plan.Items, it)
		plan.TotalBytes += it.Bytes
	}
	skip := func(name, reason string) { plan.Skipped = append(plan.Skipped, Skipped{name, reason}) }

	if use(CatCache) {
		s.planCaches(ctx, add)
	}
	if use(CatSession) || use(CatTemp) {
		if err := s.planSessions(ctx, use(CatSession), use(CatTemp), add, skip); err != nil {
			skip("chat workspaces", err.Error())
		}
	}
	if use(CatCheckout) {
		s.planCheckouts(ctx, add, skip)
	}
	sort.SliceStable(plan.Items, func(i, j int) bool { return plan.Items[i].Bytes > plan.Items[j].Bytes })
	return plan, ctx.Err()
}

func (s *Service) planCaches(ctx context.Context, add func(Item)) {
	root, now := s.cfg.Paths.Cache, s.cfg.Now()
	for _, slot := range subdirs(root) {
		for _, tool := range subdirs(filepath.Join(root, slot)) {
			p := filepath.Join(root, slot, tool)
			n, _, newest := dirStats(ctx, p)
			if n == 0 || newest.IsZero() || now.Sub(newest) <= s.cfg.Policy.CacheMaxAge {
				continue
			}
			add(Item{Category: CatCache, Path: p, Name: slot + "/" + tool, Bytes: n, Idle: newest,
				Reason: "dependency cache not written to for " + humanDays(now.Sub(newest)) + "; it is downloaded again on the next build"})
		}
	}
}

func (s *Service) planSessions(ctx context.Context, doSessions, doTemp bool, add func(Item), skip func(name, reason string)) error {
	root, now := s.cfg.Paths.Sessions, s.cfg.Now()
	ids := subdirs(root)
	if len(ids) == 0 {
		return nil
	}
	if s.cfg.Activity == nil {
		return errors.New("not cleaned: the agent could not tell which chats are active")
	}
	act, err := s.cfg.Activity(ctx)
	if err != nil {
		return errors.New("not cleaned: the agent could not tell which chats are active")
	}
	for _, id := range ids {
		if strings.HasPrefix(id, ".") || !sessionIDRe.MatchString(id) {
			continue
		}
		dir := filepath.Join(root, id)
		if act.Running[id] {
			skip("chat "+shortID(id), "a run is in progress")
			continue
		}
		n, _, newest := dirStats(ctx, dir)
		last := newer(newest, act.Updated[id])
		if st, err := os.Stat(filepath.Join(root, sessionMetaDir, id)); err == nil {
			last = newer(last, st.ModTime())
		}
		if doSessions && !last.IsZero() && now.Sub(last) > s.cfg.Policy.SessionIdle {
			add(Item{Category: CatSession, Path: dir, Name: "chat " + shortID(id), Bytes: n, Idle: last,
				Reason: "chat workspace idle for " + humanDays(now.Sub(last)) + "; the chat and its history are kept"})
			continue
		}
		if doTemp {
			s.planTemp(dir, id, now, add)
		}
	}
	return nil
}

// planTemp lists old files the agent archived for itself under <workspace>/.bordo/<kind>/.
func (s *Service) planTemp(dir, id string, now time.Time, add func(Item)) {
	for _, kind := range subdirs(filepath.Join(dir, ".bordo")) {
		kd := filepath.Join(dir, ".bordo", kind)
		entries, err := os.ReadDir(kd)
		if err != nil {
			continue
		}
		for _, e := range entries {
			info, err := e.Info()
			if err != nil || !info.Mode().IsRegular() || now.Sub(info.ModTime()) <= s.cfg.Policy.TempMaxAge {
				continue
			}
			add(Item{Category: CatTemp, Path: filepath.Join(kd, e.Name()), Name: "chat " + shortID(id) + "/.bordo/" + kind + "/" + e.Name(),
				Bytes: info.Size(), Idle: info.ModTime(), Reason: "archived output older than " + humanDays(s.cfg.Policy.TempMaxAge)})
		}
	}
}

func (s *Service) planCheckouts(ctx context.Context, add func(Item), skip func(name, reason string)) {
	root, now := s.cfg.Paths.Workspaces, s.cfg.Now()
	for _, id := range subdirs(root) {
		if !checkoutIDRe.MatchString(id) || id == "." || id == ".." {
			continue
		}
		dir := filepath.Join(root, id)
		used := lastUsed(dir)
		if now.Sub(used) <= s.cfg.Policy.CheckoutIdle {
			continue
		}
		unlock := s.lockCheckout(id)
		clean := s.checkoutClean(ctx, dir)
		unlock()
		if !clean {
			skip("checkout "+id, "has uncommitted or unpushed work, or git could not confirm it does not")
			continue
		}
		n, _, _ := dirStats(ctx, dir)
		add(Item{Category: CatCheckout, Path: dir, Name: "checkout " + id, Bytes: n, Idle: used,
			Reason: "everything is pushed and nobody used it for " + humanDays(now.Sub(used)) + "; code_checkout clones it again"})
	}
}

func (s *Service) lockCheckout(id string) func() {
	if s.cfg.LockCheckout != nil {
		return s.cfg.LockCheckout(id)
	}
	return func() {}
}

// checkoutClean reports whether the checkout has nothing that exists only here: no uncommitted
// changes, no untracked files, no stash, and no commits missing from the remote. Anything that
// cannot be checked counts as not clean.
func (s *Service) checkoutClean(ctx context.Context, dir string) bool {
	if st, err := os.Stat(filepath.Join(dir, ".git")); err != nil || st == nil {
		return false // not a checkout we can reason about
	}
	if out, err := s.cfg.Git(ctx, dir, "--no-optional-locks", "status", "--porcelain"); err != nil || strings.TrimSpace(out) != "" {
		return false
	}
	out, err := s.cfg.Git(ctx, dir, "log", "--branches", "--not", "--remotes", "--oneline", "-1")
	if err != nil || strings.TrimSpace(out) != "" {
		return false
	}
	// A stash holds work that is in no branch.
	out, err = s.cfg.Git(ctx, dir, "stash", "list")
	return err == nil && strings.TrimSpace(out) == ""
}

// lastUsed is the newest modification time among the paths git and the code tools touch when a
// checkout is used.
func lastUsed(dir string) time.Time {
	var latest time.Time
	for _, p := range []string{dir, filepath.Join(dir, ".git"), filepath.Join(dir, ".git", "index"), filepath.Join(dir, ".git", "HEAD"), filepath.Join(dir, ".git", "FETCH_HEAD")} {
		if st, err := os.Stat(p); err == nil && st.ModTime().After(latest) {
			latest = st.ModTime()
		}
	}
	return latest
}

// Cleanup builds a plan and, unless dryRun, deletes exactly it. categories filters (nil means all).
func (s *Service) Cleanup(ctx context.Context, categories []string, dryRun bool) (Result, error) {
	return s.runCleanup(ctx, categories, dryRun, false)
}

func (s *Service) runCleanup(ctx context.Context, categories []string, dryRun, automatic bool) (Result, error) {
	for _, c := range categories {
		if !contains(Categories, c) {
			return Result{}, errors.New("unknown category " + c + " (allowed: " + strings.Join(Categories, ", ") + ")")
		}
	}
	s.clean.Lock()
	defer s.clean.Unlock()
	plan, err := s.BuildPlan(ctx, categories)
	if err != nil {
		return Result{}, err
	}
	res := s.execute(ctx, plan, dryRun)
	if !dryRun {
		s.mu.Lock()
		s.st.LastCleanup = &CleanupRecord{At: res.At, Automatic: automatic, BytesFreed: res.BytesFreed, Items: len(res.Deleted), Failed: len(res.Failed)}
		s.save()
		s.mu.Unlock()
	}
	return res, nil
}

// execute deletes the plan's items. Each one is validated again first: it must still be in the place
// its category allows, and for a chat workspace the chat must still not be running.
func (s *Service) execute(ctx context.Context, plan Plan, dryRun bool) Result {
	res := Result{At: s.cfg.Now(), DryRun: dryRun, Deleted: []Item{}, Skipped: plan.Skipped}
	var act Activity
	actOK := false
	if s.cfg.Activity != nil {
		var err error
		act, err = s.cfg.Activity(ctx)
		actOK = err == nil
	}
	for _, it := range plan.Items {
		if ctx.Err() != nil {
			break
		}
		if !s.allowed(it) {
			res.Failed = append(res.Failed, Failure{it.Name, "refused: outside the places cleanup may touch"})
			continue
		}
		if dryRun {
			res.Deleted = append(res.Deleted, it)
			res.BytesFreed += it.Bytes
			continue
		}
		if why := s.recheck(ctx, it, act, actOK); why != "" {
			res.Skipped = append(res.Skipped, Skipped{it.Name, why})
			continue
		}
		if _, err := os.Lstat(it.Path); os.IsNotExist(err) {
			continue // already gone: running cleanup twice is harmless
		}
		if err := os.RemoveAll(it.Path); err != nil {
			res.Failed = append(res.Failed, Failure{it.Name, scrubErr(err)})
			continue
		}
		if it.Category == CatSession {
			_ = os.Remove(filepath.Join(s.cfg.Paths.Sessions, sessionMetaDir, filepath.Base(it.Path)))
		}
		res.Deleted = append(res.Deleted, it)
		res.BytesFreed += it.Bytes
	}
	return res
}

// recheck is the last look before deleting. It returns why the item must be left alone, or "".
func (s *Service) recheck(ctx context.Context, it Item, act Activity, actOK bool) string {
	switch it.Category {
	case CatSession, CatTemp:
		id := filepath.Base(it.Path)
		if it.Category == CatTemp {
			id = filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(it.Path))))
		}
		if !actOK {
			return "could not confirm the chat is idle"
		}
		if act.Running[id] {
			return "a run started in the meantime"
		}
		if it.Category == CatSession {
			if t := act.Updated[id]; !t.IsZero() && s.cfg.Now().Sub(t) <= s.cfg.Policy.SessionIdle {
				return "the chat became active in the meantime"
			}
		}
	case CatCheckout:
		id := filepath.Base(it.Path)
		unlock := s.lockCheckout(id)
		defer unlock()
		idle := s.cfg.Now().Sub(lastUsed(it.Path)) > s.cfg.Policy.CheckoutIdle
		if !idle || !s.checkoutClean(ctx, it.Path) {
			return "was used or changed in the meantime"
		}
	}
	return ""
}

// allowed holds the line independently of how the plan was made: a path is deleted only if it sits
// exactly where its category's items live.
func (s *Service) allowed(it Item) bool {
	p := filepath.Clean(it.Path)
	if st, err := os.Lstat(p); err == nil && st.Mode()&os.ModeSymlink != 0 {
		return false
	}
	pp := s.cfg.Paths
	switch it.Category {
	case CatCache:
		return pp.Cache != "" && depthUnder(pp.Cache, p) == 2
	case CatSession:
		return pp.Sessions != "" && depthUnder(pp.Sessions, p) == 1 && sessionIDRe.MatchString(filepath.Base(p)) && !strings.HasPrefix(filepath.Base(p), ".")
	case CatTemp:
		return pp.Sessions != "" && depthUnder(pp.Sessions, p) == 4 && strings.Contains(p, string(filepath.Separator)+".bordo"+string(filepath.Separator))
	case CatCheckout:
		return pp.Workspaces != "" && depthUnder(pp.Workspaces, p) == 1 && checkoutIDRe.MatchString(filepath.Base(p))
	}
	return false
}

// depthUnder is how many path elements p is below root, or -1 when it is not below it.
func depthUnder(root, p string) int {
	rel, err := filepath.Rel(filepath.Clean(root), p)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return -1
	}
	return len(strings.Split(rel, string(filepath.Separator)))
}

func contains(l []string, s string) bool {
	for _, v := range l {
		if v == s {
			return true
		}
	}
	return false
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func humanDays(d time.Duration) string {
	n := int(d / (24 * time.Hour))
	if n < 1 {
		return "under a day"
	}
	if n == 1 {
		return "1 day"
	}
	return strconv.Itoa(n) + " days"
}

// scrubErr drops the absolute path an *os.PathError carries.
func scrubErr(err error) string {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Op + ": " + pe.Err.Error()
	}
	return err.Error()
}
