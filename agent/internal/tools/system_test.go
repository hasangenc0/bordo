package tools

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hasangenc0/bordo/agent/internal/selfcare"
)

func systemFixture(t *testing.T) (*selfcare.Service, string) {
	root := t.TempDir()
	cache := filepath.Join(root, "cache")
	old := filepath.Join(cache, "slot-0", "npm")
	if err := os.MkdirAll(old, 0o755); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(old, "pkg")
	if err := os.WriteFile(f, make([]byte, 2048), 0o644); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-40 * 24 * time.Hour)
	for _, p := range []string{f, old, filepath.Dir(old)} {
		_ = os.Chtimes(p, past, past)
	}
	svc := selfcare.New(selfcare.Config{
		Paths:   selfcare.Paths{Cache: cache},
		ProcDir: filepath.Join(root, "proc"), CgroupDir: filepath.Join(root, "cg"),
		Statfs: func(string) (uint64, uint64, error) { return 1000, 500, nil },
	})
	return svc, old
}

func TestSystemCleanupDefaultsToADryRunThatNeedsNoApproval(t *testing.T) {
	svc, old := systemFixture(t)
	tool := SystemCleanupTool(svc)
	if tool.ApprovalSummary == nil {
		t.Fatal("system_cleanup must be able to ask for approval")
	}
	if got := tool.ApprovalSummary(map[string]any{}); got != "" {
		t.Errorf("a dry run asks for approval: %q", got)
	}
	if got := tool.ApprovalSummary(map[string]any{"dry_run": "no"}); got != "" {
		t.Errorf("a non-boolean dry_run must stay a dry run: %q", got)
	}
	if got := tool.ApprovalSummary(map[string]any{"dry_run": false}); got == "" {
		t.Error("a real run must ask for approval")
	}
	out, err := tool.Call(context.Background(), map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	res := out.(selfcare.Result)
	if !res.DryRun || len(res.Deleted) != 1 || res.BytesFreed != 2048 {
		t.Fatalf("%+v", res)
	}
	if _, err := os.Stat(old); err != nil {
		t.Fatal("the default call deleted something")
	}

	out, err = tool.Call(context.Background(), map[string]any{"dry_run": false, "categories": []any{"sandbox_cache"}})
	if err != nil {
		t.Fatal(err)
	}
	if res = out.(selfcare.Result); res.DryRun || res.BytesFreed != 2048 {
		t.Fatalf("%+v", res)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("the real run did not delete")
	}
	if _, err := tool.Call(context.Background(), map[string]any{"categories": []any{"data"}}); err == nil {
		t.Fatal("an unknown category must be an error")
	}
}

func TestSystemHealthIsReadOnlyAndReportsDisks(t *testing.T) {
	svc, _ := systemFixture(t)
	tool := SystemHealthTool(svc)
	if tool.ApprovalSummary != nil {
		t.Fatal("system_health is read-only")
	}
	out, err := tool.Call(context.Background(), map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	rep := out.(selfcare.Report)
	if len(rep.Reading.Disks) != 1 || rep.Reading.Disks[0].UsedPercent != 50 || rep.Consumers == nil {
		t.Fatalf("%+v", rep)
	}
	out, _ = tool.Call(context.Background(), map[string]any{"consumers": false})
	if out.(selfcare.Report).Consumers != nil {
		t.Error("consumers=false should skip the sizing")
	}
}

func TestLockProjectSharesTheCodeToolsLock(t *testing.T) {
	c := NewCodeTools(nil, t.TempDir())
	unlock := c.LockProject("p-1")
	got := make(chan struct{})
	go func() { c.lock("p-1")(); close(got) }()
	select {
	case <-got:
		t.Fatal("the lock was not exclusive")
	case <-time.After(50 * time.Millisecond):
	}
	unlock()
	<-got
}
