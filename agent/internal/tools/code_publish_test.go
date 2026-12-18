package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func publishCtx(c *CodeTools, chat string) func(t *testing.T, name string, params map[string]any) (any, error) {
	ctx := ContextWithSession(context.Background(), chat)
	return func(t *testing.T, name string, params map[string]any) (any, error) {
		t.Helper()
		params["project"] = "my-app"
		for _, tl := range c.Tools() {
			if tl.Name == name {
				return tl.Call(ctx, params)
			}
		}
		t.Fatalf("no tool %s", name)
		return nil, nil
	}
}

func put(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, rel)
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Importing the workspace root must not drag in the agent's own bookkeeping.
func TestImportSkipsTheAgentsOwnDirectories(t *testing.T) {
	c, _ := setup(t)
	c.sessions = t.TempDir()
	work := filepath.Join(c.sessions, "chat-3")
	put(t, work, "app/main.go", "package main\n")
	put(t, work, ".bordo/transcripts/t.json", "{}")
	put(t, work, ".tmp/lib.tar.gz", "x")
	put(t, work, ".config/x", "x")
	put(t, work, "node-compile-cache/a", "x")
	call := publishCtx(c, "chat-3")
	if _, err := call(t, "code_checkout", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, "code_import", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(c.root, "p-1")
	for _, rel := range []string{".bordo", ".tmp", ".config", "node-compile-cache"} {
		if _, err := os.Stat(filepath.Join(repo, rel)); err == nil {
			t.Errorf("%s was imported", rel)
		}
	}
	if _, err := os.Stat(filepath.Join(repo, "app", "main.go")); err != nil {
		t.Errorf("project file missing: %v", err)
	}
}

// A commit far bigger than source code is refused before anything is committed, and
// code_checkout reset=true puts the checkout right again.
func TestCommitPushRefusesAnOversizedCommitAndCheckoutCanReset(t *testing.T) {
	c, _ := setup(t)
	call := publishCtx(c, "chat-4")
	if _, err := call(t, "code_checkout", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(c.root, "p-1")
	for i := 0; i <= maxCommitFiles; i++ {
		put(t, repo, fmt.Sprintf("junk/%d.txt", i), "x")
	}
	_, err := call(t, "code_commit_push", map[string]any{"message": "oops"})
	if err == nil || !strings.Contains(err.Error(), "junk/") || !strings.Contains(err.Error(), "reset=true") {
		t.Fatalf("got %v", err)
	}
	if _, err := call(t, "code_checkout", map[string]any{"reset": true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repo, "junk")); err == nil {
		t.Fatal("reset left the junk behind")
	}
	if _, err := os.Stat(filepath.Join(repo, "README.md")); err != nil {
		t.Fatal("reset removed tracked files")
	}
}

// GitHub got commits on the working branch that this checkout lacks (the model also pushed through
// the connector). Pushing must replay ours on top of them, not fail.
func TestCommitPushRebasesOntoCommitsAddedElsewhere(t *testing.T) {
	c, bare := setup(t)
	call := publishCtx(c, "chat-5")
	if _, err := call(t, "code_checkout", map[string]any{"branch": "bordo/work"}); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "other")
	run(t, filepath.Dir(other), "clone", bare, other)
	run(t, other, "checkout", "-b", "bordo/work", "origin/main")
	put(t, other, "from_github.txt", "remote\n")
	run(t, other, "add", "-A")
	run(t, other, "commit", "-m", "remote commit")
	run(t, other, "push", "origin", "bordo/work")

	repo := filepath.Join(c.root, "p-1")
	put(t, repo, "ours.txt", "local\n")
	if _, err := call(t, "code_commit_push", map[string]any{"message": "ours"}); err != nil {
		t.Fatalf("push must rebase onto the remote commits: %v", err)
	}
	tree := run(t, bare, "ls-tree", "-r", "--name-only", "bordo/work")
	if !strings.Contains(tree, "ours.txt") || !strings.Contains(tree, "from_github.txt") {
		t.Fatalf("tree: %s", tree)
	}
}
