package chatstore

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestImagesAreStoredOnDiskAndFollowTheirChat(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "chats.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_ = s.CreateSession(ctx, "c1", "t")
	png := append([]byte("\x89PNG\r\n\x1a\n"), 1, 2, 3)

	ref, err := s.SaveImage("c1", "image/png", png)
	if err != nil {
		t.Fatal(err)
	}
	again, _ := s.SaveImage("c1", "image/png", png)
	if again != ref {
		t.Fatalf("the same picture should keep its name: %v %v", ref, again)
	}
	if err := s.AppendMessageImages(ctx, "c1", "user", "look", []ImageRef{ref}); err != nil {
		t.Fatal(err)
	}
	_ = s.AppendTurn(ctx, "c1", "ok", "")

	msgs, _ := s.GetMessages(ctx, "c1")
	if len(msgs) != 2 || len(msgs[0].Images) != 1 || msgs[0].Images[0] != ref || len(msgs[1].Images) != 0 {
		t.Fatalf("%+v", msgs)
	}
	turns, _ := s.GetTurns(ctx, "c1")
	if len(turns[0].Images) != 1 {
		t.Fatalf("%+v", turns)
	}
	got, mt, err := s.LoadImage("c1", ref.Name)
	if err != nil || mt != "image/png" || !bytes.Equal(got, png) {
		t.Fatalf("%v %s", err, mt)
	}
	// The bytes are not in the database file.
	if db, _ := os.ReadFile(filepath.Join(dir, "chats.db")); bytes.Contains(db, png) {
		t.Error("picture bytes must live on disk, not in the database")
	}

	// A fork gets its own copy and keeps showing the picture; deleting one chat leaves the other's.
	if _, err := s.Fork(ctx, "c1", "c2", 1); err == nil {
		// fork before the first user message copies nothing; fork at index 2 is out of range: only check copy via a later fork
	}
	_ = s.AppendMessage(ctx, "c1", "user", "second")
	if _, err := s.Fork(ctx, "c1", "c2", 1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.LoadImage("c2", ref.Name); err != nil {
		t.Fatalf("the fork lost the picture: %v", err)
	}
	if err := s.DeleteSession(ctx, "c1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.LoadImage("c1", ref.Name); err == nil {
		t.Error("deleting a chat should delete its pictures")
	}
	if _, _, err := s.LoadImage("c2", ref.Name); err != nil {
		t.Errorf("the fork's copy must survive: %v", err)
	}
}

func TestImageNamesCannotEscapeTheFolder(t *testing.T) {
	s, _ := Open(filepath.Join(t.TempDir(), "chats.db"))
	for _, id := range []string{"..", "../x", "a/b", "", ".hidden"} {
		if _, err := s.SaveImage(id, "image/png", []byte("x")); err == nil {
			t.Errorf("chat id %q accepted", id)
		}
		if _, _, err := s.LoadImage(id, "0123456789abcdef.png"); err == nil {
			t.Errorf("chat id %q accepted for read", id)
		}
	}
	if _, err := s.SaveImage("c1", "text/html", []byte("x")); err == nil {
		t.Error("only image types may be stored")
	}
	for _, n := range []string{"../chats.db", "0123456789abcdef.svg", "0123456789abcdef", "ABCDEF0123456789.png"} {
		if _, _, err := s.LoadImage("c1", n); err == nil {
			t.Errorf("name %q accepted", n)
		}
	}
}
