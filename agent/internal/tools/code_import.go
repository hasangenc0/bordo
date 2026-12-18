package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// The agent builds in its chat workspace (bash and the file tools, shared with the sandbox) but
// commits from the project's git checkout. These are two directories. Without a bridge between
// them the model has to read every file and write it out again through code_write_file, which
// costs tokens on every byte, hits the step limit, and lets it "remember" a file wrongly.
// code_import copies a directory from one to the other inside the agent process.

const (
	importMaxFile  = 10 * 1024 * 1024
	importMaxTotal = 100 * 1024 * 1024
	importMaxFiles = 5000
	importMaxNotes = 25
)

// importSkipDirs are never copied: the agent's own bookkeeping that lives in every chat workspace
// (.bordo transcripts and tool outputs, .tmp, .config), package caches and VCS data. Importing the
// workspace root once pushed 50 MB of these.
var importSkipDirs = map[string]bool{
	".git": true, "node_modules": true, ".cache": true,
	".bordo": true, ".tmp": true, ".config": true, ".local": true, ".npm": true,
	"node-compile-cache": true, "__pycache__": true,
}

// importDenied reports files that must never be copied into a repository.
func importDenied(name string) bool {
	l := strings.ToLower(name)
	switch {
	case l == ".env" || strings.HasPrefix(l, ".env."):
		return !strings.HasSuffix(l, ".example") && !strings.HasSuffix(l, ".sample") && !strings.HasSuffix(l, ".template")
	case strings.HasSuffix(l, ".pem"), strings.HasSuffix(l, ".key"), strings.HasSuffix(l, ".p12"), strings.HasSuffix(l, ".pfx"):
		return true
	case l == "id_rsa" || l == "id_ed25519" || l == "id_ecdsa" || l == ".npmrc" || l == ".netrc":
		return true
	}
	return false
}

func (c *CodeTools) sessionsRoot() string {
	if c.sessions != "" {
		return c.sessions
	}
	if r := os.Getenv("BORDO_SESSIONS"); r != "" {
		return r
	}
	return "/sessions"
}

func (c *CodeTools) importTool() *Tool {
	return c.tool("code_import",
		"Copy files you built in your chat workspace (where bash and the file tools run) into the project's repository checkout, without re-typing them. "+
			"Use this instead of reading files and calling code_write_file for each one: it is instant and copies the exact bytes, binary files included. "+
			"Then call code_commit_push. `from` is a directory in your workspace (default: the whole workspace); `to` is the directory in the repo to put it in (default: the repo root). "+
			"Existing files are overwritten; nothing is deleted. Skips .git, node_modules, .cache, secrets (.env, *.pem, *.key, ssh keys), files over 10MB, symlinks and anything under .github/workflows. "+
			"Files your .gitignore covers are copied but not committed. Run code_checkout first.",
		map[string]any{
			"from": prop("string", "Directory in your workspace to copy from (optional; default: everything)"),
			"to":   prop("string", "Directory in the repo to copy into (optional; default: repo root)"),
		}, nil, c.importFiles)
}

func (c *CodeTools) importFiles(ctx context.Context, w *ws, params map[string]any) (any, error) {
	if err := w.requireCloned(); err != nil {
		return nil, err
	}
	id := SessionFrom(ctx)
	if !sessionIDRe.MatchString(id) {
		return nil, errors.New("no workspace is available for this conversation")
	}
	base := filepath.Join(c.sessionsRoot(), id)
	if st, err := os.Stat(base); err != nil || !st.IsDir() {
		return nil, errors.New("your workspace is empty: there is nothing to import. Build something with bash first")
	}
	fromRel, err := SafeRel(str(params, "from"))
	if err != nil {
		return nil, fmt.Errorf("from: %w", err)
	}
	toRel, err := SafeRel(str(params, "to"))
	if err != nil {
		return nil, fmt.Errorf("to: %w", err)
	}
	if IsWorkflowPath(toRel) {
		return nil, errWorkflow
	}
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		return nil, err
	}
	src := filepath.Join(realBase, filepath.FromSlash(fromRel))
	if real, err := filepath.EvalSymlinks(src); err != nil {
		return nil, fmt.Errorf("from %q does not exist in your workspace", fromRel)
	} else if real != realBase && !strings.HasPrefix(real, realBase+string(filepath.Separator)) {
		return nil, errors.New("from resolves outside your workspace")
	} else {
		src = real
	}
	if st, err := os.Stat(src); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("from %q is not a directory", fromRel)
	}
	dstRoot, err := w.resolvePath(toRel)
	if err != nil {
		return nil, err
	}

	var copied, total int
	var bytes int64
	var skipped []string
	skip := func(rel, why string) {
		if len(skipped) < importMaxNotes {
			skipped = append(skipped, rel+": "+why)
		}
		total++
	}
	walkErr := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if rel == "." {
			return nil
		}
		slash := filepath.ToSlash(rel)
		if d.IsDir() {
			if importSkipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		repoRel := filepath.ToSlash(filepath.Join(filepath.FromSlash(toRel), rel))
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			skip(slash, "symlink")
			return nil
		case !d.Type().IsRegular():
			return nil
		case IsWorkflowPath(repoRel):
			skip(slash, "under .github/workflows (ask the user to add it)")
			return nil
		case importDenied(d.Name()):
			skip(slash, "looks like a secret")
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		switch {
		case info.Size() > importMaxFile:
			skip(slash, fmt.Sprintf("%.1fMB is over the 10MB limit", float64(info.Size())/1048576))
			return nil
		case total >= importMaxFiles:
			return errors.New("too many files: import a smaller directory with `from`")
		case bytes+info.Size() > importMaxTotal:
			return errors.New("over 100MB in total: import a smaller directory with `from`")
		}
		total++
		dst := filepath.Join(dstRoot, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := copyFile(p, dst); err != nil {
			return err
		}
		copied++
		bytes += info.Size()
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}
	if copied == 0 && len(skipped) == 0 {
		return nil, fmt.Errorf("%q has no files to import", fromRel)
	}
	out := map[string]any{
		"copied": copied,
		"bytes":  bytes,
		"to":     toRel,
		"next":   "call code_diff to review, then code_commit_push",
	}
	if len(skipped) > 0 {
		out["skipped"] = skipped
	}
	return out, nil
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
