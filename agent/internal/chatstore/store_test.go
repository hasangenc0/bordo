package chatstore

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

func seeded(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := s.CreateSession(ctx, "a", "Ship it"); err != nil {
		t.Fatal(err)
	}
	for _, m := range [][2]string{{"user", "one"}, {"assistant", "r1"}, {"user", "two"}, {"assistant", "r2"}, {"user", "three"}} {
		if err := s.AppendMessage(ctx, "a", m[0], m[1]); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func contents(t *testing.T, s *Store, id string) []string {
	t.Helper()
	msgs, _ := s.GetMessages(context.Background(), id)
	var out []string
	for _, m := range msgs {
		out = append(out, m.Content)
	}
	return out
}

func eq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestTruncateFromUserDropsThatMessageAndAfter(t *testing.T) {
	s := seeded(t)
	if err := s.TruncateFromUser(context.Background(), "a", 1); err != nil {
		t.Fatal(err)
	}
	if got := contents(t, s, "a"); !eq(got, []string{"one", "r1"}) {
		t.Fatalf("got %v", got)
	}
}

func TestTruncateRejectsOutOfRange(t *testing.T) {
	s := seeded(t)
	for _, n := range []int{-1, 3, 99} {
		if err := s.TruncateFromUser(context.Background(), "a", n); !errors.Is(err, ErrNoSuchMessage) {
			t.Errorf("n=%d: got %v", n, err)
		}
	}
	if got := contents(t, s, "a"); len(got) != 5 {
		t.Fatalf("a rejected truncate must not delete anything: %v", got)
	}
}

func TestForkCopiesEarlierMessagesAndLeavesSourceAlone(t *testing.T) {
	s := seeded(t)
	ctx := context.Background()
	f, err := s.Fork(ctx, "a", "b", 1)
	if err != nil {
		t.Fatal(err)
	}
	if f.Title != "Ship it (fork)" {
		t.Errorf("title %q", f.Title)
	}
	if got := contents(t, s, "b"); !eq(got, []string{"one", "r1"}) {
		t.Fatalf("fork has %v", got)
	}
	if got := contents(t, s, "a"); len(got) != 5 {
		t.Fatalf("source changed: %v", got)
	}
	// Forking the very first message gives an empty chat to start over in.
	if _, err := s.Fork(ctx, "a", "c", 0); err != nil {
		t.Fatal(err)
	}
	if got := contents(t, s, "c"); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
	if _, err := s.Fork(ctx, "a", "d", 7); !errors.Is(err, ErrNoSuchMessage) {
		t.Fatalf("got %v", err)
	}
	if _, err := s.Fork(ctx, "nope", "e", 0); err == nil {
		t.Fatal("forking a missing chat must fail")
	}
}

// Several chats write at once. A writer must wait for the lock, not fail with SQLITE_BUSY and lose its message.
func TestConcurrentWritersDoNotFailWithBusy(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("chat-%d", i)
			if err := s.CreateSession(context.Background(), id, ""); err != nil {
				errs <- err
				return
			}
			for j := 0; j < 5; j++ {
				if err := s.AppendMessage(context.Background(), id, "user", "hi"); err != nil {
					errs <- err
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent write failed: %v", err)
	}
}

func TestUsageIsStoredWithTheReplyAndSurvivesAFork(t *testing.T) {
	s := seeded(t)
	ctx := context.Background()
	if err := s.AppendTurnUsage(ctx, "a", "r3", "", `{"input_tokens":1200,"output_tokens":30,"model_calls":2,"tool_calls":1,"seconds":4}`); err != nil {
		t.Fatal(err)
	}
	msgs, _ := s.GetMessages(ctx, "a")
	last := msgs[len(msgs)-1]
	if string(last.Usage) == "" || msgs[0].Usage != nil {
		t.Fatalf("usage must be on the reply only: reply=%q first=%q", last.Usage, msgs[0].Usage)
	}
	if err := s.AppendMessage(ctx, "a", "user", "four"); err != nil {
		t.Fatal(err)
	}
	fork, err := s.Fork(ctx, "a", "b", 3) // everything before "four", including the costed reply
	if err != nil {
		t.Fatal(err)
	}
	fm, _ := s.GetMessages(ctx, fork.ID)
	if string(fm[len(fm)-1].Usage) != string(last.Usage) {
		t.Fatalf("fork lost the usage: %q", fm[len(fm)-1].Usage)
	}
}

func TestCompactionRowsFollowAForkAndGoWithTruncation(t *testing.T) {
	s := seeded(t) // user one, r1, user two, r2, user three
	ctx := context.Background()
	if err := s.AppendCompaction(ctx, "a", "Compacted", "SUMMARY", 4); err != nil {
		t.Fatal(err)
	}
	turns, _ := s.GetTurns(ctx, "a")
	last := turns[len(turns)-1]
	if last.Summary != "SUMMARY" || last.Covers != 4 {
		t.Fatalf("compaction row = %+v", last)
	}
	if err := s.AppendMessage(ctx, "a", "user", "four"); err != nil {
		t.Fatal(err)
	}
	// A fork taken after the compaction keeps it, with the messages it covers.
	if _, err := s.Fork(ctx, "a", "b", 3); err != nil {
		t.Fatal(err)
	}
	ft, _ := s.GetTurns(ctx, "b")
	if got := ft[len(ft)-1]; got.Summary != "SUMMARY" || got.Covers != 4 || len(ft) != 6 {
		t.Fatalf("fork turns = %+v", ft)
	}
	// Rewinding to before the compaction removes it, so the model sees the real history again.
	if err := s.TruncateFromUser(ctx, "a", 2); err != nil {
		t.Fatal(err)
	}
	for _, tr := range func() []Turn { x, _ := s.GetTurns(ctx, "a"); return x }() {
		if tr.Summary != "" {
			t.Fatalf("a compaction covering removed messages must go too: %+v", tr)
		}
	}
}

func TestUsageByDayAddsUpTurnsAndRanksChats(t *testing.T) {
	s := seeded(t)
	ctx := context.Background()
	if err := s.CreateSession(ctx, "big", "Big build"); err != nil {
		t.Fatal(err)
	}
	add := func(chat, usage string) {
		t.Helper()
		if err := s.AppendTurnUsage(ctx, chat, "reply", "", usage); err != nil {
			t.Fatal(err)
		}
	}
	add("a", `{"input_tokens":1000,"output_tokens":100,"cache_read_tokens":500,"model_calls":2,"tool_calls":1,"seconds":4}`)
	add("big", `{"input_tokens":50000,"output_tokens":4000,"model_calls":30,"tool_calls":29,"seconds":300}`)
	add("big", `{"input_tokens":20000,"output_tokens":1000,"model_calls":10,"tool_calls":9,"seconds":60}`)
	_ = s.AppendTurn(ctx, "a", "an old reply with no usage", "")

	days, total, top, err := s.UsageByDay(ctx, 30, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(days) != 1 || days[0].Turns != 3 {
		t.Fatalf("days = %+v", days)
	}
	if total.InputTokens != 71000 || total.OutputTokens != 5100 || total.CacheReadTokens != 500 || total.ToolCalls != 39 || total.Turns != 3 {
		t.Fatalf("total = %+v", total)
	}
	if len(top) != 2 || top[0].ID != "big" || top[0].Title != "Big build" || top[0].Turns != 2 || top[0].InputTokens != 70000 {
		t.Fatalf("top = %+v", top)
	}
	if d, _, _, _ := s.UsageByDay(ctx, 1, 5); len(d) != 1 {
		t.Fatalf("today is inside a 1 day window: %+v", d)
	}
}

func TestUsageByDayWithNoUsageIsEmptyNotAnError(t *testing.T) {
	days, total, top, err := seeded(t).UsageByDay(context.Background(), 30, 5)
	if err != nil || len(days) != 0 || total.Turns != 0 || len(top) != 0 {
		t.Fatalf("%v %+v %+v %+v", err, days, total, top)
	}
}
