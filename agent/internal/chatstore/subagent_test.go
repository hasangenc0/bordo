package chatstore

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func TestChildChatsRecordTheirParentAndAreDeletedWithIt(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	_ = s.CreateSession(ctx, "p", "parent")
	_ = s.CreateChildSession(ctx, "c1", "first", "p")
	_ = s.CreateChildSession(ctx, "g1", "grand", "c1")
	_ = s.CreateSession(ctx, "other", "other")

	got, _ := s.GetSession(ctx, "c1")
	if got.ParentID != "p" {
		t.Fatalf("parent = %q", got.ParentID)
	}
	if top, _ := s.GetSession(ctx, "p"); top.ParentID != "" {
		t.Fatalf("an ordinary chat has no parent: %q", top.ParentID)
	}
	kids, _ := s.Children(ctx, "p")
	if len(kids) != 1 || kids[0].ID != "c1" {
		t.Fatalf("children = %+v", kids)
	}
	all, _ := s.ListSessions(ctx)
	if len(all) != 4 {
		t.Fatalf("list = %d chats", len(all))
	}

	if err := s.DeleteSession(ctx, "p"); err != nil {
		t.Fatal(err)
	}
	left, _ := s.ListSessions(ctx)
	if len(left) != 1 || left[0].ID != "other" {
		t.Fatalf("deleting a chat must delete its sub-agent chats at every depth, left %+v", left)
	}
}

func TestTreeUsageAndTopChatsCountASwarmUnderItsRoot(t *testing.T) {
	ctx := context.Background()
	s, _ := Open(filepath.Join(t.TempDir(), "c.db"))
	_ = s.CreateSession(ctx, "p", "parent")
	_ = s.CreateChildSession(ctx, "c", "child", "p")
	_ = s.CreateChildSession(ctx, "g", "grand", "c")
	_ = s.CreateSession(ctx, "solo", "solo")
	for id, in := range map[string]int{"p": 10, "c": 20, "g": 30, "solo": 5} {
		_ = s.AppendTurnUsage(ctx, id, "r", "", `{"input_tokens":`+itoa(in)+`,"output_tokens":1,"model_calls":1}`)
	}
	tree, err := s.TreeUsage(ctx, "p")
	if err != nil || tree.InputTokens != 60 || tree.ModelCalls != 3 {
		t.Fatalf("tree = %+v, %v", tree, err)
	}
	if sub, _ := s.TreeUsage(ctx, "c"); sub.InputTokens != 50 {
		t.Fatalf("a subtree counts only itself and below: %+v", sub)
	}
	_, total, top, err := s.UsageByDay(ctx, 1, 5)
	if err != nil || total.InputTokens != 65 || len(top) != 2 || top[0].ID != "p" || top[0].InputTokens != 60 || top[0].Title != "parent" {
		t.Fatalf("total %+v top %+v, %v", total, top, err)
	}
}

func itoa(n int) string {
	b := []byte{}
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

// A database written before sub-agents existed has no parent_id column; opening it adds the column
// and every old chat becomes an ordinary chat.
func TestOpenAddsParentIDToAnOlderDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrateTables(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO chat_sessions (id, title) VALUES ('old', 'Old chat')`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.GetSession(context.Background(), "old")
	if err != nil || got == nil || got.ParentID != "" || got.Title != "Old chat" {
		t.Fatalf("old chat = %+v, %v", got, err)
	}
	if _, err := Open(path); err != nil { // and opening again is harmless
		t.Fatal(err)
	}
}
