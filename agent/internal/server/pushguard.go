package server

import (
	"fmt"
	"strings"
)

// The GitHub connector's push_files and create_or_update_file take every file's full text as an
// argument, so the model has to write the files out again, token by token, to publish them. For
// anything beyond a small edit that is slow, expensive and error-prone, and the code_* tools do the
// same job in one call that copies the exact bytes. Prompt guidance alone did not stop the model
// from choosing the slow path, so the call is refused with the way to do it instead.
const (
	bulkPushFiles = 3
	bulkPushBytes = 8 << 10
)

// bulkPushGuard returns the refusal for a connector call that pushes a lot of file text, or "".
func bulkPushGuard(name string, input map[string]any) string {
	if !strings.HasPrefix(name, "mcp__") {
		return ""
	}
	var files, size int
	switch {
	case strings.HasSuffix(name, "__push_files"):
		list, _ := input["files"].([]any)
		for _, f := range list {
			m, _ := f.(map[string]any)
			files++
			if c, ok := m["content"].(string); ok {
				size += len(c)
			}
		}
	case strings.HasSuffix(name, "__create_or_update_file"):
		files = 1
		if c, ok := input["content"].(string); ok {
			size = len(c)
		}
	default:
		return ""
	}
	if files < bulkPushFiles && size < bulkPushBytes {
		return ""
	}
	return fmt.Sprintf("Refused: this call carries %d file(s), about %d KB of text, which you would have to write out in full. "+
		"Publish files you built in your workspace with code_commit_push instead: call code_checkout for the project if you have not, "+
		"then code_commit_push with import_from=\".\" (or the directory to publish) and a message. It copies the exact bytes server-side in one call, "+
		"no matter how many files. Do not split the files into smaller batches and do not read them back to paste them.", files, (size+1023)/1024)
}
