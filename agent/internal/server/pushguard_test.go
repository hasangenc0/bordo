package server

import (
	"strings"
	"testing"
)

func TestBulkPushGuardRefusesWholeProjectsThroughTheConnector(t *testing.T) {
	file := func(n int) map[string]any { return map[string]any{"path": "a", "content": strings.Repeat("x", n)} }
	cases := []struct {
		name   string
		tool   string
		input  map[string]any
		refuse bool
	}{
		{"many files", "mcp__github__push_files", map[string]any{"files": []any{file(10), file(10), file(10)}}, true},
		{"one big file", "mcp__github__push_files", map[string]any{"files": []any{file(bulkPushBytes)}}, true},
		{"single small edit", "mcp__github__push_files", map[string]any{"files": []any{file(100)}}, false},
		{"two small files", "mcp__github__push_files", map[string]any{"files": []any{file(100), file(100)}}, false},
		{"big single file", "mcp__github__create_or_update_file", map[string]any{"content": strings.Repeat("x", bulkPushBytes)}, true},
		{"small single file", "mcp__github__create_or_update_file", map[string]any{"content": "hi"}, false},
		{"other tool", "mcp__github__get_file_contents", map[string]any{"files": []any{file(99999)}}, false},
		{"not mcp", "code_write_file", map[string]any{"content": strings.Repeat("x", 99999)}, false},
	}
	for _, c := range cases {
		msg := bulkPushGuard(c.tool, c.input)
		if (msg != "") != c.refuse {
			t.Errorf("%s: refused=%v want %v (%q)", c.name, msg != "", c.refuse, msg)
		}
		if c.refuse && !strings.Contains(msg, "code_commit_push") {
			t.Errorf("%s: refusal must name the right tool: %q", c.name, msg)
		}
	}
}
