package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// The workspace tools give the agent a persistent working directory per chat, like a developer's
// laptop: bash runs in the sandbox container (no tokens, egress filtered), and the file tools act on
// the same directory from the agent process.
//
// The directory is shared by two users: the sandbox's reserved session user and the agent. The
// file tools therefore create directories 0777 and files 0666 (set with chmod, not the process
// umask, so concurrent code is unaffected), and edit files in place so a file keeps its owner.
// The directory is a scratch area for one chat, not a place for secrets.

const (
	workMaxRead     = 200 * 1024
	workMaxWrite    = 2 * 1024 * 1024
	workMaxGlob     = 500
	workMaxScan     = 20000 // files a grep or glob walks at most
	workMaxGrepOut  = 250   // result lines a grep returns at most
	workMaxFileGrep = 2 * 1024 * 1024
)

var workSkipDirs = map[string]bool{".git": true, "node_modules": true, ".cache": true}

var sessionIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

type sessionKey struct{}

// ContextWithSession returns ctx carrying the id of the chat whose workspace the tools use.
func ContextWithSession(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, sessionKey{}, id)
}

// SessionFrom returns the session id set by ContextWithSession, or "".
func SessionFrom(ctx context.Context) string {
	id, _ := ctx.Value(sessionKey{}).(string)
	return id
}

// WorkTools are the bash and file tools of the agent's workspace.
type WorkTools struct {
	sandboxURL string
	root       string
	client     *http.Client
}

// NewWorkTools returns the workspace tools. root is the directory holding one subdirectory per
// session (the volume the sandbox mounts at its own sessions path). With an empty sandboxURL the
// bash tool is not registered.
func NewWorkTools(sandboxURL, root string) *WorkTools {
	if root == "" {
		root = os.Getenv("BORDO_SESSIONS")
	}
	if root == "" {
		root = "/sessions"
	}
	return &WorkTools{sandboxURL: strings.TrimRight(sandboxURL, "/"), root: root, client: &http.Client{}}
}

// Tools returns bash (when a sandbox is configured), read, write, edit, glob and grep. session
// names the workspace for a call; nil means SessionFrom.
func (w *WorkTools) Tools(session func(ctx context.Context) string) []*Tool {
	if session == nil {
		session = SessionFrom
	}
	mk := func(name, desc string, props map[string]any, required []string,
		fn func(ctx context.Context, dir string, p map[string]any) (any, error)) *Tool {
		return &Tool{
			Name:        name,
			Description: desc,
			Schema:      map[string]any{"type": "object", "properties": props, "required": required},
			CallFn: func(ctx context.Context, p map[string]any) (any, error) {
				dir, err := w.sessionDir(session(ctx))
				if err != nil {
					return nil, err
				}
				return fn(ctx, dir, p)
			},
		}
	}
	var out []*Tool
	if w.sandboxURL != "" {
		out = append(out, &Tool{
			Name: "bash",
			Description: "Run a shell command (sh -c) in your persistent workspace directory, inside an isolated sandbox. " +
				"Use it for what only a shell does: builds, tests, git, curl, python, package installs, running scripts, data processing. " +
				"Files persist between calls and are the same files read, write, edit, glob and grep use, so prefer those for reading, changing and searching files. " +
				"Each call is a fresh shell: `cd` and exported variables do not carry over, so chain with && or use paths. " +
				"Everything a command starts is stopped when it returns: background servers and daemons do not survive, so run work to completion and use a timeout. " +
				"No access to Bordo or its tokens; the internet works, private addresses do not. Output is capped, so filter with grep/head/tail. " +
				"Returns exit_code, output, timed_out and duration_ms. Report real output, never guesses.",
			Schema: map[string]any{"type": "object", "properties": map[string]any{
				"command":         prop("string", "The command, run with sh -c in the workspace root"),
				"timeout_seconds": prop("integer", "Default 120, max 600"),
			}, "required": []string{"command"}},
			CallFn: func(ctx context.Context, p map[string]any) (any, error) {
				id := session(ctx)
				if !sessionIDRe.MatchString(id) {
					return nil, errors.New("no workspace is available for this conversation")
				}
				cmd := strings.TrimSpace(str(p, "command"))
				if cmd == "" {
					return nil, errors.New("command is required")
				}
				timeout := intParam(p, "timeout_seconds")
				if timeout <= 0 {
					timeout = 120
				}
				if timeout > 600 {
					timeout = 600
				}
				return w.exec(ctx, id, cmd, timeout)
			},
		})
	}
	out = append(out,
		mk("read",
			"Read a file from your workspace, or list a directory. Relative paths are inside the workspace; absolute paths must be inside it too. "+
				"Returns up to ~200KB: use offset (1-based first line) and limit (line count) for large files. Set numbered=true to prefix line numbers. Binary files are refused. "+
				"Read a file before you edit it.",
			map[string]any{
				"path":     prop("string", "File or directory path"),
				"offset":   prop("integer", "1-based first line (optional)"),
				"limit":    prop("integer", "Maximum number of lines (optional)"),
				"numbered": prop("boolean", "Prefix each line with its number"),
			}, []string{"path"}, w.read),
		mk("write",
			"Create or overwrite a file in your workspace with the given content. Parent directories are created. Prefer edit for changing an existing file; use write for new files or complete rewrites.",
			map[string]any{
				"path":    prop("string", "File path"),
				"content": prop("string", "Full file content"),
			}, []string{"path", "content"}, w.write),
		mk("edit",
			"Replace old_string with new_string in a file. old_string must match exactly once (include enough surrounding lines to make it unique) unless replace_all is true. Read the file first.",
			map[string]any{
				"path":        prop("string", "File path"),
				"old_string":  prop("string", "Exact text to replace"),
				"new_string":  prop("string", "Replacement text"),
				"replace_all": prop("boolean", "Replace every occurrence"),
			}, []string{"path", "old_string", "new_string"}, w.edit),
		mk("glob",
			"Find files by name pattern, newest first (max 500). Supports * ? [abc] {a,b} and ** for any depth, e.g. `**/*.go` or `src/**/*.{ts,tsx}`. Skips .git, node_modules and .cache.",
			map[string]any{
				"pattern": prop("string", "Glob pattern, relative to path"),
				"path":    prop("string", "Directory to search (optional, default workspace root)"),
			}, []string{"pattern"}, w.glob),
		mk("grep",
			"Search file contents with a regular expression (Go/RE2 syntax). Skips binary files, .git and node_modules. "+
				"output_mode: `content` (matching lines with file:line, the default), `files` (only paths) or `count` (matches per file). "+
				"Use glob to limit files (e.g. `*.py`), context for lines around each match, ignore_case for case-insensitive.",
			map[string]any{
				"pattern":     prop("string", "Regular expression"),
				"path":        prop("string", "File or directory to search (optional)"),
				"glob":        prop("string", "Only files matching this glob (optional)"),
				"output_mode": prop("string", "content | files | count"),
				"ignore_case": prop("boolean", "Case-insensitive"),
				"context":     prop("integer", "Lines of context around each match (content mode)"),
			}, []string{"pattern"}, w.grep),
	)
	return out
}

// ── bash ─────────────────────────────────────────────────────────────────────

func (w *WorkTools) exec(ctx context.Context, session, command string, timeoutSeconds int) (any, error) {
	body, _ := json.Marshal(map[string]any{"session": session, "command": command, "timeout_seconds": timeoutSeconds})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.sandboxURL+"/session/exec", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := *w.client
	client.Timeout = time.Duration(timeoutSeconds+60) * time.Second
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("the sandbox is not reachable: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		if e.Error == "" {
			e.Error = resp.Status
		}
		return nil, errors.New("sandbox: " + e.Error)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ── paths ────────────────────────────────────────────────────────────────────

// sessionDir returns the workspace directory of a session, creating it open to both users.
func (w *WorkTools) sessionDir(id string) (string, error) {
	if !sessionIDRe.MatchString(id) {
		return "", errors.New("no workspace is available for this conversation")
	}
	dir := filepath.Join(w.root, id)
	if err := mkdirOpen(w.root, dir); err != nil {
		return "", err
	}
	return dir, nil
}

// mkdirOpen creates dir (and missing parents below stop) with mode 0777.
func mkdirOpen(stop, dir string) error {
	if st, err := os.Stat(dir); err == nil {
		if !st.IsDir() {
			return fmt.Errorf("%s is not a directory", dir)
		}
		return nil
	}
	parent := filepath.Dir(dir)
	if parent != dir && parent != stop {
		if err := mkdirOpen(stop, parent); err != nil {
			return err
		}
	} else if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o777); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return os.Chmod(dir, 0o777)
}

// resolve maps a user path to an absolute path inside the session directory. Absolute paths are
// accepted only inside it. It rejects `..` that escapes and any path whose deepest existing part
// resolves, through symlinks, outside the directory.
func resolveInDir(dir, p string) (abs, rel string, err error) {
	if strings.ContainsRune(p, 0) {
		return "", "", errors.New("invalid path")
	}
	if p == "" {
		p = "."
	}
	cleanDir := filepath.Clean(dir)
	if filepath.IsAbs(p) {
		abs = filepath.Clean(p)
	} else {
		abs = filepath.Join(cleanDir, filepath.FromSlash(p))
	}
	if abs != cleanDir && !strings.HasPrefix(abs, cleanDir+string(filepath.Separator)) {
		return "", "", errors.New("path is outside the workspace")
	}
	realRoot, err := filepath.EvalSymlinks(cleanDir)
	if err != nil {
		return "", "", err
	}
	probe := abs
	for {
		real, err := filepath.EvalSymlinks(probe)
		if err == nil {
			if real != realRoot && !strings.HasPrefix(real, realRoot+string(filepath.Separator)) {
				return "", "", errors.New("path resolves outside the workspace")
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", "", err
		}
		next := filepath.Dir(probe)
		if next == probe {
			break
		}
		probe = next
	}
	rel, _ = filepath.Rel(cleanDir, abs)
	return abs, filepath.ToSlash(rel), nil
}

// ── read ─────────────────────────────────────────────────────────────────────

func isBinary(b []byte) bool {
	n := len(b)
	if n > 8192 {
		n = 8192
	}
	return bytes.IndexByte(b[:n], 0) >= 0
}

func (w *WorkTools) read(_ context.Context, dir string, p map[string]any) (any, error) {
	abs, rel, err := resolveInDir(dir, str(p, "path"))
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(abs)
	if err != nil {
		return nil, fmt.Errorf("%s: no such file or directory", rel)
	}
	if st.IsDir() {
		entries, err := os.ReadDir(abs)
		if err != nil {
			return nil, err
		}
		type ent struct {
			Name string `json:"name"`
			Dir  bool   `json:"dir,omitempty"`
			Size int64  `json:"size,omitempty"`
		}
		var list []ent
		for _, e := range entries {
			if len(list) >= maxListEntries {
				break
			}
			info, _ := e.Info()
			en := ent{Name: e.Name(), Dir: e.IsDir()}
			if info != nil && !e.IsDir() {
				en.Size = info.Size()
			}
			list = append(list, en)
		}
		return map[string]any{"path": rel, "directory": true, "entries": list, "truncated": len(entries) > len(list)}, nil
	}
	f, err := os.Open(abs)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	head := make([]byte, 8192)
	n, _ := io.ReadFull(f, head)
	if isBinary(head[:n]) {
		return nil, fmt.Errorf("%s looks like a binary file (%d bytes); use bash to inspect it", rel, st.Size())
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	offset := intParam(p, "offset")
	if offset < 1 {
		offset = 1
	}
	limit := intParam(p, "limit")
	numbered := boolParam(p, "numbered")

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var sb strings.Builder
	line, shown := 0, 0
	truncated := false
	for sc.Scan() {
		line++
		if line < offset {
			continue
		}
		if limit > 0 && shown >= limit {
			truncated = true
			break
		}
		text := sc.Text()
		if numbered {
			text = fmt.Sprintf("%6d\t%s", line, text)
		}
		if sb.Len()+len(text)+1 > workMaxRead {
			truncated = true
			break
		}
		sb.WriteString(text)
		sb.WriteByte('\n')
		shown++
	}
	if err := sc.Err(); err != nil && !errors.Is(err, bufio.ErrTooLong) {
		return nil, err
	}
	res := map[string]any{
		"path":    rel,
		"content": strings.ToValidUTF8(sb.String(), "�"),
		"lines":   shown,
	}
	if truncated {
		res["truncated"] = true
		res["next_offset"] = offset + shown
	}
	return res, nil
}

// ── write / edit ─────────────────────────────────────────────────────────────

// putFile writes data to abs. A new file is created 0666 in a 0777 directory; an existing file is
// truncated in place, which keeps its owner and mode.
func putFile(dir, abs string, data []byte) (created bool, err error) {
	if err := mkdirOpen(dir, filepath.Dir(abs)); err != nil {
		return false, err
	}
	_, statErr := os.Lstat(abs)
	created = errors.Is(statErr, os.ErrNotExist)
	f, err := os.OpenFile(abs, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		return false, err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return false, err
	}
	if created {
		_ = f.Chmod(0o666)
	}
	return created, f.Close()
}

func (w *WorkTools) write(_ context.Context, dir string, p map[string]any) (any, error) {
	abs, rel, err := resolveInDir(dir, str(p, "path"))
	if err != nil {
		return nil, err
	}
	if rel == "." {
		return nil, errors.New("path must name a file")
	}
	content, _ := p["content"].(string)
	if len(content) > workMaxWrite {
		return nil, fmt.Errorf("content is larger than %d MB", workMaxWrite>>20)
	}
	if st, err := os.Stat(abs); err == nil && st.IsDir() {
		return nil, fmt.Errorf("%s is a directory", rel)
	}
	created, err := putFile(dir, abs, []byte(content))
	if err != nil {
		return nil, err
	}
	return map[string]any{"path": rel, "bytes": len(content), "created": created}, nil
}

func (w *WorkTools) edit(_ context.Context, dir string, p map[string]any) (any, error) {
	abs, rel, err := resolveInDir(dir, str(p, "path"))
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(abs)
	if err != nil || st.IsDir() {
		return nil, fmt.Errorf("%s: no such file", rel)
	}
	if st.Size() > workMaxWrite {
		return nil, fmt.Errorf("%s is larger than %d MB", rel, workMaxWrite>>20)
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, err
	}
	if isBinary(data) {
		return nil, fmt.Errorf("%s looks like a binary file", rel)
	}
	out, n, err := ReplaceUnique(string(data), str(p, "old_string"), str(p, "new_string"), boolParam(p, "replace_all"))
	if err != nil {
		return nil, err
	}
	if _, err := putFile(dir, abs, []byte(out)); err != nil {
		return nil, err
	}
	return map[string]any{"path": rel, "replacements": n}, nil
}

// ── glob ─────────────────────────────────────────────────────────────────────

// globToRegexp compiles a glob (* ? [..] {a,b} **) over slash-separated paths.
func globToRegexp(glob string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	inBrace := 0
	for i := 0; i < len(glob); i++ {
		c := glob[i]
		switch c {
		case '*':
			if i+1 < len(glob) && glob[i+1] == '*' {
				i++
				if i+1 < len(glob) && glob[i+1] == '/' {
					i++
					b.WriteString("(?:.*/)?") // `**/` also matches no directory at all
				} else {
					b.WriteString(".*")
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		case '{':
			inBrace++
			b.WriteString("(?:")
		case '}':
			if inBrace > 0 {
				inBrace--
				b.WriteString(")")
			} else {
				b.WriteString(`\}`)
			}
		case ',':
			if inBrace > 0 {
				b.WriteString("|")
			} else {
				b.WriteString(",")
			}
		case '[':
			j := strings.IndexByte(glob[i:], ']')
			if j < 0 {
				b.WriteString(`\[`)
				break
			}
			class := glob[i+1 : i+j]
			if strings.HasPrefix(class, "!") {
				class = "^" + class[1:]
			}
			b.WriteString("[" + class + "]")
			i += j
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	if inBrace > 0 {
		return nil, errors.New("unbalanced { in pattern")
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

type walked struct {
	rel  string // relative to the search root, slash separated
	abs  string
	mod  time.Time
	size int64
}

// walkFiles lists regular files under root, skipping vendored and VCS directories and symlinks.
func walkFiles(root string, keep func(rel string) bool) (files []walked, scanned int, capped bool) {
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path != root && workSkipDirs[d.Name()] {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		scanned++
		if scanned > workMaxScan {
			capped = true
			return fs.SkipAll
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if keep != nil && !keep(rel) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		files = append(files, walked{rel: rel, abs: path, mod: info.ModTime(), size: info.Size()})
		return nil
	})
	return files, scanned, capped
}

func (w *WorkTools) glob(_ context.Context, dir string, p map[string]any) (any, error) {
	pattern := strings.TrimPrefix(strings.TrimSpace(str(p, "pattern")), "./")
	if pattern == "" {
		return nil, errors.New("pattern is required")
	}
	base, baseRel, err := resolveInDir(dir, str(p, "path"))
	if err != nil {
		return nil, err
	}
	if st, err := os.Stat(base); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", baseRel)
	}
	re, err := globToRegexp(pattern)
	if err != nil {
		return nil, fmt.Errorf("bad pattern: %w", err)
	}
	// A pattern without a slash names files at any depth, like `*.go` does in a shell with globstar.
	matchBase := !strings.Contains(pattern, "/")
	files, _, capped := walkFiles(base, func(rel string) bool {
		if matchBase {
			rel = rel[strings.LastIndex(rel, "/")+1:]
		}
		return re.MatchString(rel)
	})
	sort.Slice(files, func(i, j int) bool {
		if !files[i].mod.Equal(files[j].mod) {
			return files[i].mod.After(files[j].mod)
		}
		return files[i].rel < files[j].rel
	})
	truncated := capped || len(files) > workMaxGlob
	if len(files) > workMaxGlob {
		files = files[:workMaxGlob]
	}
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = joinRel(baseRel, f.rel)
	}
	return map[string]any{"files": names, "count": len(names), "truncated": truncated}, nil
}

func joinRel(base, rel string) string {
	if base == "." || base == "" {
		return rel
	}
	return base + "/" + rel
}

// ── grep ─────────────────────────────────────────────────────────────────────

func (w *WorkTools) grep(ctx context.Context, dir string, p map[string]any) (any, error) {
	pat := str(p, "pattern")
	if pat == "" {
		return nil, errors.New("pattern is required")
	}
	if boolParam(p, "ignore_case") {
		pat = "(?i)" + pat
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return nil, fmt.Errorf("bad pattern: %w", err)
	}
	mode := str(p, "output_mode")
	switch mode {
	case "", "content":
		mode = "content"
	case "files", "count":
	default:
		return nil, errors.New("output_mode must be content, files or count")
	}
	ctxLines := intParam(p, "context")
	if ctxLines < 0 {
		ctxLines = 0
	}
	if ctxLines > 10 {
		ctxLines = 10
	}
	var fileRe *regexp.Regexp
	fileGlob := strings.TrimSpace(str(p, "glob"))
	if fileGlob != "" {
		if fileRe, err = globToRegexp(strings.TrimPrefix(fileGlob, "./")); err != nil {
			return nil, fmt.Errorf("bad glob: %w", err)
		}
	}
	abs, rel, err := resolveInDir(dir, str(p, "path"))
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(abs)
	if err != nil {
		return nil, fmt.Errorf("%s: no such file or directory", rel)
	}
	var files []walked
	capped := false
	if st.IsDir() {
		matchBase := fileGlob != "" && !strings.Contains(fileGlob, "/")
		files, _, capped = walkFiles(abs, func(r string) bool {
			if fileRe == nil {
				return true
			}
			if matchBase {
				r = r[strings.LastIndex(r, "/")+1:]
			}
			return fileRe.MatchString(r)
		})
		sort.Slice(files, func(i, j int) bool { return files[i].rel < files[j].rel })
	} else {
		files = []walked{{rel: filepath.Base(abs), abs: abs, size: st.Size()}}
		rel = filepath.ToSlash(filepath.Dir(rel))
	}

	var lines []string
	var matchedFiles []string
	counts := map[string]int{}
	total, truncated := 0, false
scan:
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if f.size > workMaxFileGrep {
			continue
		}
		data, err := os.ReadFile(f.abs)
		if err != nil || isBinary(data) {
			continue
		}
		name := joinRel(rel, f.rel)
		src := strings.Split(string(data), "\n")
		if n := len(src); n > 0 && src[n-1] == "" {
			src = src[:n-1]
		}
		hits := 0
		last := -1 // last line index already printed, so context blocks do not repeat lines
		for i, line := range src {
			if !re.MatchString(line) {
				continue
			}
			hits++
			total++
			if mode != "content" {
				continue
			}
			from, to := max(0, i-ctxLines), min(len(src)-1, i+ctxLines)
			if ctxLines > 0 && from > last+1 && last >= 0 {
				lines = append(lines, "--")
			}
			for k := max(from, last+1); k <= to; k++ {
				sep := "-"
				if k == i {
					sep = ":"
				}
				lines = append(lines, fmt.Sprintf("%s%s%d%s%s", name, sep, k+1, sep, truncLine(src[k])))
			}
			last = to
			if len(lines) >= workMaxGrepOut {
				truncated = true
				break scan
			}
		}
		if hits > 0 {
			matchedFiles = append(matchedFiles, name)
			counts[name] = hits
			if mode == "files" && len(matchedFiles) >= workMaxGrepOut {
				truncated = true
				break
			}
		}
	}
	res := map[string]any{"matches": total, "files": len(matchedFiles), "truncated": truncated || capped}
	switch mode {
	case "content":
		res["lines"] = lines
	case "files":
		res["paths"] = matchedFiles
	case "count":
		res["counts"] = counts
	}
	return res, nil
}

// truncLine keeps one very long line (minified JS, a data row) from filling the result.
func truncLine(s string) string {
	const limit = 300
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// WriteFile saves a file in the workspace of the chat ctx belongs to, for code that produces a
// file itself (a research report) rather than through the model's write tool.
func (w *WorkTools) WriteFile(ctx context.Context, path, content string) (string, error) {
	dir, err := w.sessionDir(SessionFrom(ctx))
	if err != nil {
		return "", err
	}
	out, err := w.write(ctx, dir, map[string]any{"path": path, "content": content})
	if err != nil {
		return "", err
	}
	return out.(map[string]any)["path"].(string), nil
}
