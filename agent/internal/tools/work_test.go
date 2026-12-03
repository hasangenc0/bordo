package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newWork(t *testing.T, sandboxURL string) (*WorkTools, map[string]*Tool, string) {
	t.Helper()
	root := t.TempDir()
	w := NewWorkTools(sandboxURL, root)
	m := map[string]*Tool{}
	for _, tl := range w.Tools(nil) {
		m[tl.Name] = tl
	}
	return w, m, root
}

func callWork(t *testing.T, tl *Tool, params map[string]any) (map[string]any, error) {
	t.Helper()
	res, err := tl.Call(ContextWithSession(context.Background(), "chat-1"), params)
	if err != nil {
		return nil, err
	}
	b, _ := json.Marshal(res)
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out, nil
}

func TestWorkBashOnlyWithSandbox(t *testing.T) {
	_, m, _ := newWork(t, "")
	if m["bash"] != nil {
		t.Fatal("bash must not be registered without a sandbox")
	}
	for _, n := range []string{"read", "write", "edit", "glob", "grep"} {
		if m[n] == nil {
			t.Errorf("missing tool %s", n)
		}
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	_, m, _ = newWork(t, srv.URL)
	if m["bash"] == nil {
		t.Fatal("bash must be registered with a sandbox")
	}
}

func TestWorkBashCallsSessionExec(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/session/exec" || r.Method != http.MethodPost {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"exit_code":0,"output":"hi\n","duration_ms":3}`))
	}))
	defer srv.Close()
	_, m, _ := newWork(t, srv.URL)
	res, err := callWork(t, m["bash"], map[string]any{"command": "echo hi", "timeout_seconds": float64(9999)})
	if err != nil {
		t.Fatal(err)
	}
	if got["session"] != "chat-1" || got["command"] != "echo hi" || got["timeout_seconds"] != float64(600) {
		t.Errorf("request = %v", got)
	}
	if res["output"] != "hi\n" {
		t.Errorf("result = %v", res)
	}
	if _, err := m["bash"].Call(context.Background(), map[string]any{"command": "x"}); err == nil {
		t.Error("a call without a session must fail")
	}
}

func TestWorkBashSurfacesSandboxError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(422)
		_, _ = w.Write([]byte(`{"error":"sessions are not enabled on this sandbox"}`))
	}))
	defer srv.Close()
	_, m, _ := newWork(t, srv.URL)
	_, err := callWork(t, m["bash"], map[string]any{"command": "true"})
	if err == nil || !strings.Contains(err.Error(), "sessions are not enabled") {
		t.Fatalf("err = %v", err)
	}
}

func TestWorkWriteReadEdit(t *testing.T) {
	_, m, root := newWork(t, "")
	res, err := callWork(t, m["write"], map[string]any{"path": "a/b/c.txt", "content": "one\ntwo\nthree\n"})
	if err != nil || res["created"] != true {
		t.Fatalf("write: %v %v", res, err)
	}
	st, err := os.Stat(filepath.Join(root, "chat-1", "a", "b", "c.txt"))
	if err != nil || st.Mode().Perm() != 0o666 {
		t.Errorf("file mode = %v %v", st, err)
	}
	if st, _ := os.Stat(filepath.Join(root, "chat-1", "a", "b")); st.Mode().Perm() != 0o777 {
		t.Errorf("dir mode = %v", st.Mode())
	}
	res, err = callWork(t, m["read"], map[string]any{"path": "a/b/c.txt", "numbered": true, "offset": float64(2), "limit": float64(1)})
	if err != nil || !strings.Contains(res["content"].(string), "     2\ttwo") || strings.Contains(res["content"].(string), "three") {
		t.Fatalf("read: %v %v", res, err)
	}
	if res["truncated"] != true || res["next_offset"] != float64(3) {
		t.Errorf("a limited read must say there is more: %v", res)
	}
	if _, err := callWork(t, m["edit"], map[string]any{"path": "a/b/c.txt", "old_string": "two", "new_string": "2"}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(root, "chat-1", "a", "b", "c.txt"))
	if string(data) != "one\n2\nthree\n" {
		t.Errorf("content = %q", data)
	}
}

func TestWorkEditNeedsUniqueMatch(t *testing.T) {
	_, m, _ := newWork(t, "")
	_, _ = callWork(t, m["write"], map[string]any{"path": "f", "content": "x x x"})
	if _, err := callWork(t, m["edit"], map[string]any{"path": "f", "old_string": "x", "new_string": "y"}); err == nil || !strings.Contains(err.Error(), "3 times") {
		t.Errorf("err = %v", err)
	}
	res, err := callWork(t, m["edit"], map[string]any{"path": "f", "old_string": "x", "new_string": "y", "replace_all": true})
	if err != nil || res["replacements"] != float64(3) {
		t.Errorf("replace_all: %v %v", res, err)
	}
	if _, err := callWork(t, m["edit"], map[string]any{"path": "f", "old_string": "zzz", "new_string": "y"}); err == nil {
		t.Error("a missing old_string must fail")
	}
	if _, err := callWork(t, m["edit"], map[string]any{"path": "nope", "old_string": "a", "new_string": "b"}); err == nil {
		t.Error("editing a missing file must fail")
	}
}

func TestWorkRejectsEscapes(t *testing.T) {
	_, m, root := newWork(t, "")
	outside := filepath.Join(root, "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _ = callWork(t, m["write"], map[string]any{"path": "ok.txt", "content": "ok"})
	dir := filepath.Join(root, "chat-1")
	if err := os.Symlink(outside, filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, filepath.Join(dir, "dirlink")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"../secret.txt", "a/../../secret.txt", outside, "/etc/passwd", "link.txt", "dirlink/secret.txt", "dirlink/new.txt"} {
		if _, err := callWork(t, m["read"], map[string]any{"path": p}); err == nil {
			t.Errorf("read %q was allowed", p)
		}
		if _, err := callWork(t, m["write"], map[string]any{"path": p, "content": "pwn"}); err == nil {
			t.Errorf("write %q was allowed", p)
		}
		if _, err := callWork(t, m["edit"], map[string]any{"path": p, "old_string": "a", "new_string": "b"}); err == nil {
			t.Errorf("edit %q was allowed", p)
		}
	}
	if got, _ := os.ReadFile(outside); string(got) != "secret" {
		t.Errorf("a file outside the workspace changed: %q", got)
	}
	if _, err := os.Stat(filepath.Join(root, "new.txt")); err == nil {
		t.Error("write followed a symlink out of the workspace")
	}
	// An absolute path inside the workspace is fine.
	if _, err := callWork(t, m["read"], map[string]any{"path": filepath.Join(dir, "ok.txt")}); err != nil {
		t.Errorf("absolute path inside the workspace: %v", err)
	}
	// Glob and grep must not follow the directory symlink either.
	res, err := callWork(t, m["grep"], map[string]any{"pattern": "secret"})
	if err != nil || res["matches"] != float64(0) {
		t.Errorf("grep followed a symlink: %v %v", res, err)
	}
	if _, err := callWork(t, m["grep"], map[string]any{"pattern": "secret", "path": "dirlink"}); err == nil {
		t.Error("grep path through a symlink was allowed")
	}
}

func TestWorkRequiresValidSession(t *testing.T) {
	w, m, _ := newWork(t, "")
	for _, id := range []string{"", "../x", "a/b", ".hidden"} {
		_, err := m["read"].Call(ContextWithSession(context.Background(), id), map[string]any{"path": "x"})
		if err == nil {
			t.Errorf("session %q was accepted", id)
		}
	}
	// A custom session function is honoured.
	var custom *Tool
	for _, tl := range w.Tools(func(context.Context) string { return "fixed" }) {
		if tl.Name == "write" {
			custom = tl
		}
	}
	if _, err := custom.Call(context.Background(), map[string]any{"path": "f", "content": "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(w.root, "fixed", "f")); err != nil {
		t.Error(err)
	}
}

func TestWorkReadDirectoryAndBinary(t *testing.T) {
	_, m, root := newWork(t, "")
	_, _ = callWork(t, m["write"], map[string]any{"path": "d/x.txt", "content": "x"})
	res, err := callWork(t, m["read"], map[string]any{"path": "d"})
	if err != nil || res["directory"] != true || len(res["entries"].([]any)) != 1 {
		t.Fatalf("dir: %v %v", res, err)
	}
	if err := os.WriteFile(filepath.Join(root, "chat-1", "bin"), []byte{1, 2, 0, 3}, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := callWork(t, m["read"], map[string]any{"path": "bin"}); err == nil || !strings.Contains(err.Error(), "binary") {
		t.Errorf("binary read: %v", err)
	}
	if _, err := callWork(t, m["read"], map[string]any{"path": "missing"}); err == nil {
		t.Error("missing file must fail")
	}
}

func seedTree(t *testing.T, m map[string]*Tool, files map[string]string) {
	t.Helper()
	for p, c := range files {
		if _, err := callWork(t, m["write"], map[string]any{"path": p, "content": c}); err != nil {
			t.Fatal(err)
		}
	}
}

func names(res map[string]any, key string) []string {
	var out []string
	for _, v := range res[key].([]any) {
		out = append(out, v.(string))
	}
	return out
}

func TestWorkGlob(t *testing.T) {
	_, m, root := newWork(t, "")
	seedTree(t, m, map[string]string{
		"main.go":               "package main",
		"pkg/a.go":              "package pkg",
		"pkg/deep/b.go":         "package deep",
		"pkg/deep/c.ts":         "x",
		"web/app.tsx":           "x",
		"node_modules/dep/z.go": "skip",
		".git/objects/o.go":     "skip",
		"README.md":             "# hi",
	})
	set := func(pattern, path string) map[string]bool {
		p := map[string]any{"pattern": pattern}
		if path != "" {
			p["path"] = path
		}
		res, err := callWork(t, m["glob"], p)
		if err != nil {
			t.Fatalf("%s: %v", pattern, err)
		}
		out := map[string]bool{}
		for _, n := range names(res, "files") {
			out[n] = true
		}
		return out
	}
	if got := set("**/*.go", ""); len(got) != 3 || !got["main.go"] || !got["pkg/deep/b.go"] {
		t.Errorf("**/*.go = %v", got)
	}
	if got := set("*.go", ""); len(got) != 3 {
		t.Errorf("a slash-less pattern matches at any depth: %v", got)
	}
	if got := set("pkg/*.go", ""); len(got) != 1 || !got["pkg/a.go"] {
		t.Errorf("pkg/*.go = %v", got)
	}
	if got := set("**/*.{ts,tsx}", ""); len(got) != 2 {
		t.Errorf("braces = %v", got)
	}
	if got := set("*.go", "pkg"); len(got) != 2 || !got["pkg/a.go"] {
		t.Errorf("with path = %v", got)
	}
	if got := set("**", "pkg/deep"); len(got) != 2 {
		t.Errorf("** = %v", got)
	}
	// Newest first.
	old := filepath.Join(root, "chat-1", "main.go")
	past := mustTime(t, "2020-01-01T00:00:00Z")
	_ = os.Chtimes(old, past, past)
	res, _ := callWork(t, m["glob"], map[string]any{"pattern": "**/*.go"})
	if list := names(res, "files"); list[len(list)-1] != "main.go" {
		t.Errorf("not sorted by modification time: %v", list)
	}
	if _, err := callWork(t, m["glob"], map[string]any{"pattern": "{a"}); err == nil {
		t.Error("an unbalanced brace must fail")
	}
}

func TestWorkGrep(t *testing.T) {
	_, m, root := newWork(t, "")
	seedTree(t, m, map[string]string{
		"a.go":              "package a\n\nfunc Hello() {}\nfunc hello2() {}\n",
		"sub/b.go":          "package b\nvar Hello = 1\n",
		"sub/notes.md":      "say Hello\n",
		"node_modules/x.go": "Hello\n",
	})
	if err := os.WriteFile(filepath.Join(root, "chat-1", "blob.bin"), []byte("Hello\x00\x01"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := callWork(t, m["grep"], map[string]any{"pattern": "Hello", "glob": "*.go"})
	if err != nil || res["matches"] != float64(2) {
		t.Fatalf("content: %v %v", res, err)
	}
	lines := names(res, "lines")
	if lines[0] != "a.go:3:func Hello() {}" || lines[1] != "sub/b.go:2:var Hello = 1" {
		t.Errorf("lines = %v", lines)
	}
	res, _ = callWork(t, m["grep"], map[string]any{"pattern": "hello", "ignore_case": true, "output_mode": "files"})
	if got := names(res, "paths"); len(got) != 3 {
		t.Errorf("files (binary and node_modules skipped) = %v", got)
	}
	res, _ = callWork(t, m["grep"], map[string]any{"pattern": "Hello", "output_mode": "count", "path": "sub"})
	counts := res["counts"].(map[string]any)
	if counts["sub/b.go"] != float64(1) || counts["sub/notes.md"] != float64(1) || len(counts) != 2 {
		t.Errorf("counts = %v", counts)
	}
	res, _ = callWork(t, m["grep"], map[string]any{"pattern": "hello2", "context": float64(1)})
	if got := names(res, "lines"); len(got) != 2 || got[0] != "a.go-3-func Hello() {}" || got[1] != "a.go:4:func hello2() {}" {
		t.Errorf("context = %v", got)
	}
	res, _ = callWork(t, m["grep"], map[string]any{"pattern": "Hello", "path": "a.go"})
	if got := names(res, "lines"); len(got) != 1 || !strings.HasPrefix(got[0], "a.go:3:") {
		t.Errorf("single file = %v", got)
	}
	if _, err := callWork(t, m["grep"], map[string]any{"pattern": "("}); err == nil {
		t.Error("a bad regexp must fail")
	}
	if _, err := callWork(t, m["grep"], map[string]any{"pattern": "x", "output_mode": "nope"}); err == nil {
		t.Error("a bad output_mode must fail")
	}
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
