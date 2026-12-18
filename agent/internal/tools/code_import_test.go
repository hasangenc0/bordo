package tools

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The agent builds in its chat workspace and commits from the repo checkout. code_import must move
// the exact bytes between them so the model never has to re-type files.
func TestCodeImportCopiesWorkspaceIntoRepo(t *testing.T) {
	c, bare := setup(t)
	c.sessions = t.TempDir()
	const chat = "chat-1"
	work := filepath.Join(c.sessions, chat)
	binary := []byte{0, 1, 2, 0xff, 0xfe, 0, 'a'}
	write := func(rel string, b []byte) {
		p := filepath.Join(work, rel)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("app/main.go", []byte("package main\n"))
	write("app/lib/libwebp.a", binary)
	write("app/.env", []byte("SECRET=1"))
	write("app/.env.example", []byte("SECRET=\n"))
	write("app/deploy.pem", []byte("-----BEGIN"))
	write("app/node_modules/x/index.js", []byte("x"))
	write("app/.github/workflows/ci.yml", []byte("on: push"))
	write("app/big.bin", bytes.Repeat([]byte("x"), importMaxFile+1))

	ctx := ContextWithSession(context.Background(), chat)
	callCtx := func(name string, params map[string]any) (any, error) {
		for _, tl := range c.Tools() {
			if tl.Name == name {
				return tl.Call(ctx, params)
			}
		}
		t.Fatalf("no tool %s", name)
		return nil, nil
	}
	proj := func(kv ...any) map[string]any {
		m := map[string]any{"project": "my-app"}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}

	if _, err := callCtx("code_import", proj("from", "app")); err == nil || !strings.Contains(err.Error(), "code_checkout") {
		t.Fatalf("import before checkout: %v", err)
	}
	if _, err := callCtx("code_checkout", proj()); err != nil {
		t.Fatal(err)
	}
	res, err := callCtx("code_import", proj("from", "app"))
	if err != nil {
		t.Fatal(err)
	}
	out := res.(map[string]any)
	if out["copied"] != 3 { // main.go, libwebp.a, .env.example
		t.Fatalf("copied = %v, want 3: %v", out["copied"], out)
	}
	repo := filepath.Join(c.root, "p-1")
	if got, _ := os.ReadFile(filepath.Join(repo, "lib", "libwebp.a")); !bytes.Equal(got, binary) {
		t.Fatalf("binary file changed: %v", got)
	}
	for _, rel := range []string{".env", "deploy.pem", "node_modules", ".github", "big.bin"} {
		if _, err := os.Stat(filepath.Join(repo, rel)); err == nil {
			t.Errorf("%s must not be imported", rel)
		}
	}
	skipped := strings.Join(toStrings(out["skipped"]), "\n")
	for _, want := range []string{".env: looks like a secret", "deploy.pem", "big.bin", "ci.yml"} {
		if !strings.Contains(skipped, want) {
			t.Errorf("skipped should mention %q:\n%s", want, skipped)
		}
	}

	if _, err := callCtx("code_commit_push", proj("message", "import")); err != nil {
		t.Fatal(err)
	}
	if tree := run(t, bare, "ls-tree", "-r", "--name-only", "HEAD"); strings.Contains(tree, "main.go") {
		t.Fatalf("default branch changed: %s", tree)
	}
	branches := run(t, bare, "branch", "--list")
	if !strings.Contains(branches, "bordo/") {
		t.Fatalf("no working branch pushed: %s", branches)
	}
}

func TestCodeImportRefusesPathsOutsideTheWorkspace(t *testing.T) {
	c, _ := setup(t)
	c.sessions = t.TempDir()
	_ = os.MkdirAll(filepath.Join(c.sessions, "chat-1"), 0o755)
	_ = os.WriteFile(filepath.Join(c.sessions, "secret"), []byte("x"), 0o644)
	_ = os.Symlink(c.sessions, filepath.Join(c.sessions, "chat-1", "escape"))
	ctx := ContextWithSession(context.Background(), "chat-1")
	call := func(params map[string]any) error {
		params["project"] = "my-app"
		for _, tl := range c.Tools() {
			if tl.Name == "code_import" {
				_, err := tl.Call(ctx, params)
				return err
			}
		}
		t.Fatal("no code_import")
		return nil
	}
	for _, p := range []map[string]any{
		{"from": "../"}, {"from": "/etc"}, {"from": "escape"}, {"to": "../x"}, {"to": ".github/workflows"},
	} {
		if err := call(p); err == nil {
			t.Errorf("%v should be refused", p)
		}
	}
}

func toStrings(v any) []string {
	s, _ := v.([]string)
	return s
}

// Publishing is one call: code_commit_push with import_from copies the workspace files first.
func TestCommitPushCanImportTheWorkspaceInTheSameCall(t *testing.T) {
	c, bare := setup(t)
	c.sessions = t.TempDir()
	const chat = "chat-2"
	for rel, body := range map[string]string{"site/index.html": "<h1>hi</h1>", "site/css/a.css": "a{}"} {
		p := filepath.Join(c.sessions, chat, rel)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ctx := ContextWithSession(context.Background(), chat)
	call := func(name string, params map[string]any) (any, error) {
		for _, tl := range c.Tools() {
			if tl.Name == name {
				return tl.Call(ctx, params)
			}
		}
		t.Fatalf("no tool %s", name)
		return nil, nil
	}
	if _, err := call("code_checkout", map[string]any{"project": "my-app"}); err != nil {
		t.Fatal(err)
	}
	res, err := call("code_commit_push", map[string]any{"project": "my-app", "message": "ship", "import_from": "site"})
	if err != nil {
		t.Fatal(err)
	}
	out := res.(map[string]any)
	if out["pushed"] != true || out["imported"] == nil {
		t.Fatalf("got %v", out)
	}
	branch := strings.TrimSpace(run(t, bare, "for-each-ref", "--format=%(refname:short)", "refs/heads/bordo/"))
	if tree := run(t, bare, "ls-tree", "-r", "--name-only", branch); !strings.Contains(tree, "index.html") || !strings.Contains(tree, "css/a.css") {
		t.Fatalf("tree on %s: %s", branch, tree)
	}
	if _, err := call("code_commit_push", map[string]any{"project": "my-app", "message": "again", "import_from": "../.."}); err == nil {
		t.Fatal("import_from must not escape the workspace")
	}
}
