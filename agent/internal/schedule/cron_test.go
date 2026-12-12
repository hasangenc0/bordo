package schedule

import (
	"path/filepath"
	"testing"
	"time"
)

func at(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, time.UTC)
	if err != nil {
		panic(err)
	}
	return t
}

func TestNext(t *testing.T) {
	cases := []struct{ spec, from, want string }{
		{"*/15 * * * *", "2026-12-12 10:07", "2026-12-12 10:15"},
		{"*/15 * * * *", "2026-12-12 10:45", "2026-12-12 11:00"},
		{"30 8 * * 1-5", "2026-12-12 10:00", "2026-12-14 08:30"}, // Saturday -> Monday
		{"0 9 * * *", "2026-12-12 09:00", "2026-12-13 09:00"},    // strictly after
		{"0 0 1 * *", "2026-12-12 10:00", "2027-01-01 00:00"},
		{"@hourly", "2026-12-12 10:30", "2026-12-12 11:00"},
		{"@daily", "2026-12-31 23:59", "2027-01-01 00:00"},
		{"@weekly", "2026-12-12 10:00", "2026-12-13 00:00"},
		{"0 12 29 2 *", "2026-12-12 10:00", "2028-02-29 12:00"}, // leap day
		{"0 8 * * 7", "2026-12-12 10:00", "2026-12-13 08:00"},   // 7 is Sunday
		{"0 8 13 * 5", "2026-12-12 10:00", "2026-12-13 08:00"},  // day-of-month OR day-of-week: Sun 13th? no: Fri or 13th
		{"5,35 * * * *", "2026-12-12 10:10", "2026-12-12 10:35"},
		{"10-12 3 * * *", "2026-12-12 03:11", "2026-12-12 03:12"},
		{"@every 30m", "2026-12-12 10:10", "2026-12-12 10:40"},
	}
	for _, c := range cases {
		sp, err := Parse(c.spec)
		if err != nil {
			t.Fatalf("%s: %v", c.spec, err)
		}
		got := sp.Next(at(c.from))
		want := at(c.want)
		if c.spec == "0 8 13 * 5" {
			want = at("2026-12-13 08:00") // the 13th (Sunday) comes before the next Friday (the 18th)
		}
		if !got.Equal(want) {
			t.Errorf("%s from %s: got %s, want %s", c.spec, c.from, got.Format("2006-01-02 15:04"), want.Format("2006-01-02 15:04"))
		}
	}
}

func TestNeverFires(t *testing.T) {
	sp, err := Parse("0 0 31 2 *")
	if err != nil {
		t.Fatal(err)
	}
	if got := sp.Next(at("2026-01-01 00:00")); !got.IsZero() {
		t.Fatalf("February 31st must never fire, got %s", got)
	}
}

func TestParseRejects(t *testing.T) {
	for _, bad := range []string{"", "* * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * * 13 *", "*/0 * * * *", "a * * * *", "@every 1m", "@every soon", "@yearly", "5-1 * * * *"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

func TestStoreLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.json")
	s, err := Open(path, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(Input{Name: "", Prompt: "p", Schedule: "@daily"}); err == nil {
		t.Fatal("empty name must fail")
	}
	if _, err := s.Create(Input{Name: "n", Prompt: "p", Schedule: "nonsense"}); err == nil {
		t.Fatal("bad schedule must fail")
	}
	task, err := s.Create(Input{Name: "digest", Prompt: "summarise errors", Schedule: "*/10 * * * *"})
	if err != nil || !task.Enabled || task.Next.IsZero() || task.Writes {
		t.Fatalf("create: %+v %v", task, err)
	}

	// Due only once per occurrence.
	if len(s.Due(task.Next.Add(-time.Second))) != 0 {
		t.Fatal("not due yet")
	}
	now := task.Next.Add(time.Second)
	if d := s.Due(now); len(d) != 1 || d[0].ID != task.ID {
		t.Fatalf("expected it due, got %v", d)
	}
	if len(s.Due(now)) != 0 {
		t.Fatal("the same occurrence must not be returned twice")
	}

	// Persisted across a restart; a missed time is not made up.
	s2, err := Open(path, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s2.Get(task.ID)
	if err != nil || got.Name != "digest" {
		t.Fatalf("reload: %+v %v", got, err)
	}
	if !got.Next.After(time.Now()) {
		t.Fatalf("next run after a restart must be in the future, got %s", got.Next)
	}

	// Pause, resume, edit.
	off := false
	if u, err := s2.Update(task.ID, nil, nil, nil, &off, nil); err != nil || u.Enabled || !u.Next.IsZero() {
		t.Fatalf("pause: %+v %v", u, err)
	}
	bad := "oops"
	if _, err := s2.Update(task.ID, nil, nil, &bad, nil, nil); err == nil {
		t.Fatal("editing to a bad schedule must fail")
	}
	if err := s2.Delete(task.ID); err != nil {
		t.Fatal(err)
	}
	if err := s2.Delete(task.ID); err != ErrNotFound {
		t.Fatalf("second delete: %v", err)
	}
}

func TestRepeatedFailuresSwitchTheTaskOff(t *testing.T) {
	s, _ := Open(filepath.Join(t.TempDir(), "s.json"), time.UTC)
	task, _ := s.Create(Input{Name: "n", Prompt: "p", Schedule: "@hourly"})
	var disabled bool
	for i := 0; i < MaxFailures; i++ {
		disabled = s.Finished(task.ID, errTest)
	}
	got, _ := s.Get(task.ID)
	if !disabled || got.Enabled {
		t.Fatalf("task must be disabled after %d failures: %+v", MaxFailures, got)
	}
	on := true
	u, _ := s.Update(task.ID, nil, nil, nil, &on, nil)
	if !u.Enabled || u.Failures != 0 {
		t.Fatalf("re-enabling should reset the failure count: %+v", u)
	}
}

var errTest = &testErr{}

type testErr struct{}

func (*testErr) Error() string { return "boom" }

func TestMaxTasks(t *testing.T) {
	s, _ := Open(filepath.Join(t.TempDir(), "s.json"), time.UTC)
	for i := 0; i < MaxTasks; i++ {
		if _, err := s.Create(Input{Name: "n", Prompt: "p", Schedule: "@daily"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Create(Input{Name: "n", Prompt: "p", Schedule: "@daily"}); err == nil {
		t.Fatal("the limit must hold")
	}
}
