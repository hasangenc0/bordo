package chatstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct {
	db *sql.DB
	// imgDir holds the pictures attached to messages, one folder per chat. They live on disk, not in
	// the database, so a screenshot does not bloat every query that reads messages.
	imgDir string
}

type ChatSession struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// ParentID is the chat whose agent started this one as a sub-agent; empty for ordinary chats.
	// Clients group children under their parent with it.
	ParentID string `json:"parent_id,omitempty"`
}

type ChatMessage struct {
	ID        int64     `json:"id"`
	SessionID string    `json:"session_id"`
	Role      string    `json:"role"`
	Content   string    `json:"content"`
	CreatedAt time.Time `json:"created_at"`
	// Usage is what the turn cost, as JSON: tokens in and out, model calls, tool calls, seconds. Only
	// assistant messages written after usage was recorded have it.
	Usage json.RawMessage `json:"usage,omitempty"`
	// Images are the pictures the user attached to this message (see SaveImage).
	Images []ImageRef `json:"images,omitempty"`
}

func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, fmt.Errorf("mkdir: %w", err)
	}
	// Several chats write at once (every finished turn, every new chat). Without a busy timeout a
	// concurrent writer fails at once with SQLITE_BUSY and its messages are lost, so wait for the
	// lock instead, and use WAL so readers do not block the writer.
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	if err := migrate(db); err != nil {
		return nil, err
	}
	return &Store{db: db, imgDir: filepath.Join(filepath.Dir(path), "chat-images")}, nil
}

func migrate(db *sql.DB) error {
	if err := migrateTables(db); err != nil {
		return err
	}
	// turn_json holds the structured model transcript of an assistant turn (tool calls and their
	// results), so a later message sees what the tools returned, not only the final prose. Older
	// databases get the column added.
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('chat_messages') WHERE name = 'turn_json'`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		if _, err := db.Exec(`ALTER TABLE chat_messages ADD COLUMN turn_json TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	// usage_json is what an assistant turn cost (tokens, calls, time), shown next to its reply.
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('chat_messages') WHERE name = 'usage_json'`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		if _, err := db.Exec(`ALTER TABLE chat_messages ADD COLUMN usage_json TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	// A compaction row replaces the first `covers` messages of the chat in what the model sees,
	// with `summary`. The messages stay stored and shown; only the model's view is shorter.
	for _, col := range []struct{ name, def string }{{"summary", "TEXT NOT NULL DEFAULT ''"}, {"covers", "INTEGER NOT NULL DEFAULT 0"}} {
		if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('chat_messages') WHERE name = ?`, col.name).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := db.Exec(`ALTER TABLE chat_messages ADD COLUMN ` + col.name + ` ` + col.def); err != nil {
				return err
			}
		}
	}
	// images_json lists the pictures attached to a user message (the files are on disk, see SaveImage).
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('chat_messages') WHERE name = 'images_json'`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		if _, err := db.Exec(`ALTER TABLE chat_messages ADD COLUMN images_json TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	// parent_id links a sub-agent's chat to the chat that spawned it. Older databases get the column
	// added; every existing chat keeps '' (no parent), so nothing about them changes.
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('chat_sessions') WHERE name = 'parent_id'`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		if _, err := db.Exec(`ALTER TABLE chat_sessions ADD COLUMN parent_id TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	return nil
}

func migrateTables(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS chat_sessions (
			id         TEXT PRIMARY KEY,
			title      TEXT NOT NULL DEFAULT 'New Chat',
			created_at DATETIME NOT NULL DEFAULT (datetime('now')),
			updated_at DATETIME NOT NULL DEFAULT (datetime('now'))
		);
		CREATE TABLE IF NOT EXISTS chat_messages (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL REFERENCES chat_sessions(id) ON DELETE CASCADE,
			role       TEXT NOT NULL,
			content    TEXT NOT NULL,
			created_at DATETIME NOT NULL DEFAULT (datetime('now'))
		);
		CREATE INDEX IF NOT EXISTS idx_messages_session ON chat_messages(session_id);
	`)
	return err
}

func (s *Store) CreateSession(ctx context.Context, id, title string) error {
	if title == "" {
		title = "New Chat"
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO chat_sessions (id, title) VALUES (?, ?)`, id, title)
	return err
}

// CreateChildSession is CreateSession for a sub-agent's chat, recording the chat that spawned it.
func (s *Store) CreateChildSession(ctx context.Context, id, title, parentID string) error {
	if title == "" {
		title = "New Chat"
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO chat_sessions (id, title, parent_id) VALUES (?, ?, ?)`, id, title, parentID)
	return err
}

// Children lists the chats spawned directly by parentID, oldest first.
func (s *Store) Children(ctx context.Context, parentID string) ([]ChatSession, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, title, created_at, updated_at, parent_id FROM chat_sessions WHERE parent_id = ? ORDER BY created_at, rowid`, parentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChatSession
	for rows.Next() {
		var sess ChatSession
		var ca, ua string
		if err := rows.Scan(&sess.ID, &sess.Title, &ca, &ua, &sess.ParentID); err != nil {
			return nil, err
		}
		sess.CreatedAt, _ = time.Parse("2006-01-02T15:04:05Z", ca)
		sess.UpdatedAt, _ = time.Parse("2006-01-02T15:04:05Z", ua)
		out = append(out, sess)
	}
	return out, rows.Err()
}

func (s *Store) ListSessions(ctx context.Context) ([]ChatSession, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, title, created_at, updated_at, parent_id FROM chat_sessions ORDER BY updated_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChatSession
	for rows.Next() {
		var sess ChatSession
		var ca, ua string
		if err := rows.Scan(&sess.ID, &sess.Title, &ca, &ua, &sess.ParentID); err != nil {
			continue
		}
		sess.CreatedAt, _ = time.Parse("2006-01-02T15:04:05Z", ca)
		sess.UpdatedAt, _ = time.Parse("2006-01-02T15:04:05Z", ua)
		out = append(out, sess)
	}
	return out, nil
}

func (s *Store) GetSession(ctx context.Context, id string) (*ChatSession, error) {
	var sess ChatSession
	var ca, ua string
	err := s.db.QueryRowContext(ctx,
		`SELECT id, title, created_at, updated_at, parent_id FROM chat_sessions WHERE id = ?`, id).
		Scan(&sess.ID, &sess.Title, &ca, &ua, &sess.ParentID)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sess.CreatedAt, _ = time.Parse("2006-01-02T15:04:05Z", ca)
	sess.UpdatedAt, _ = time.Parse("2006-01-02T15:04:05Z", ua)
	return &sess, nil
}

// DeleteSession deletes a chat and the sub-agent chats below it: they only make sense next to the
// chat that started them.
func (s *Store) DeleteSession(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx,
		`WITH RECURSIVE tree(id) AS (SELECT ? UNION SELECT c.id FROM chat_sessions c JOIN tree t ON c.parent_id = t.id)
		 DELETE FROM chat_sessions WHERE id IN (SELECT id FROM tree)`, id)
	if err == nil {
		s.removeImages(id)
	}
	return err
}

func (s *Store) AppendMessage(ctx context.Context, sessionID, role, content string) error {
	return s.AppendMessageImages(ctx, sessionID, role, content, nil)
}

// AppendMessageImages is AppendMessage for a message that carries pictures saved with SaveImage.
func (s *Store) AppendMessageImages(ctx context.Context, sessionID, role, content string, images []ImageRef) error {
	imagesJSON := ""
	if len(images) > 0 {
		b, _ := json.Marshal(images)
		imagesJSON = string(b)
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO chat_messages (session_id, role, content, images_json) VALUES (?, ?, ?, ?)`,
		sessionID, role, content, imagesJSON)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`UPDATE chat_sessions SET updated_at = datetime('now') WHERE id = ?`, sessionID)
	return err
}

// AppendTurn stores an assistant message together with the model transcript of the turn that
// produced it (opaque JSON owned by the caller).
func (s *Store) AppendTurn(ctx context.Context, sessionID, content, turnJSON string) error {
	return s.AppendTurnUsage(ctx, sessionID, content, turnJSON, "")
}

// AppendTurnUsage is AppendTurn that also records what the turn cost (a JSON object, or "").
func (s *Store) AppendTurnUsage(ctx context.Context, sessionID, content, turnJSON, usageJSON string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO chat_messages (session_id, role, content, turn_json, usage_json) VALUES (?, 'assistant', ?, ?, ?)`,
		sessionID, content, turnJSON, usageJSON)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`UPDATE chat_sessions SET updated_at = datetime('now') WHERE id = ?`, sessionID)
	return err
}

// Turn is one stored message with its model transcript, if it has one.
type Turn struct {
	Role     string
	Content  string
	TurnJSON string
	// Summary is set on a compaction row: the model sees it in place of the first Covers messages
	// (compaction rows not counted).
	Summary string
	Covers  int
	// Images are the pictures attached to a user message.
	Images []ImageRef
}

// AppendCompaction records that the chat's first `covers` messages are, for the model, replaced by
// summary. note is the line shown in the chat.
func (s *Store) AppendCompaction(ctx context.Context, sessionID, note, summary string, covers int) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO chat_messages (session_id, role, content, summary, covers) VALUES (?, 'assistant', ?, ?, ?)`,
		sessionID, note, summary, covers)
	return err
}

// GetTurns returns the chat's messages in order, with the model transcripts of assistant turns.
func (s *Store) GetTurns(ctx context.Context, sessionID string) ([]Turn, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT role, content, turn_json, summary, covers, images_json FROM chat_messages WHERE session_id = ? ORDER BY id`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Turn
	for rows.Next() {
		var t Turn
		var images string
		if err := rows.Scan(&t.Role, &t.Content, &t.TurnJSON, &t.Summary, &t.Covers, &images); err != nil {
			return nil, err
		}
		t.Images = parseImageRefs(images)
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) GetMessages(ctx context.Context, sessionID string) ([]ChatMessage, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, session_id, role, content, created_at, usage_json, images_json FROM chat_messages WHERE session_id = ? ORDER BY id`,
		sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChatMessage
	for rows.Next() {
		var m ChatMessage
		var ca, usage, images string
		if err := rows.Scan(&m.ID, &m.SessionID, &m.Role, &m.Content, &ca, &usage, &images); err != nil {
			continue
		}
		m.Images = parseImageRefs(images)
		if json.Valid([]byte(usage)) {
			m.Usage = json.RawMessage(usage)
		}
		m.CreatedAt, _ = time.Parse("2006-01-02T15:04:05Z", ca)
		out = append(out, m)
	}
	return out, nil
}

func (s *Store) UpdateTitle(ctx context.Context, sessionID, title string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE chat_sessions SET title = ?, updated_at = datetime('now') WHERE id = ?`,
		title, sessionID)
	return err
}

// ErrNoSuchMessage means the chat has fewer user messages than the index asked for.
var ErrNoSuchMessage = errors.New("no such message")

// userMessageID is the row id of the chat's n-th (0-based) user message. Counting user messages
// rather than rows lets a client that never sees row ids (tool cards and mid-turn notes are not
// stored) still name a message.
func (s *Store) userMessageID(ctx context.Context, sessionID string, n int) (int64, error) {
	if n < 0 {
		return 0, ErrNoSuchMessage
	}
	var id int64
	err := s.db.QueryRowContext(ctx,
		`SELECT id FROM chat_messages WHERE session_id = ? AND role = 'user' ORDER BY id LIMIT 1 OFFSET ?`,
		sessionID, n).Scan(&id)
	if err == sql.ErrNoRows {
		return 0, ErrNoSuchMessage
	}
	return id, err
}

// TruncateFromUser deletes the chat's n-th user message and everything after it, so that message
// can be retried or replaced by an edit.
func (s *Store) TruncateFromUser(ctx context.Context, sessionID string, n int) error {
	id, err := s.userMessageID(ctx, sessionID, n)
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM chat_messages WHERE session_id = ? AND id >= ?`, sessionID, id); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE chat_sessions SET updated_at = datetime('now') WHERE id = ?`, sessionID)
	return err
}

// Fork copies everything before the source chat's n-th user message into a new chat, leaving the
// source untouched. The new chat is where an alternative to that message can be tried.
func (s *Store) Fork(ctx context.Context, srcID, newID string, n int) (*ChatSession, error) {
	src, err := s.GetSession(ctx, srcID)
	if err != nil {
		return nil, err
	}
	if src == nil {
		return nil, ErrNoSuchMessage
	}
	cut, err := s.userMessageID(ctx, srcID, n)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO chat_sessions (id, title) VALUES (?, ?)`, newID, src.Title+" (fork)"); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO chat_messages (session_id, role, content, turn_json, usage_json, summary, covers, created_at, images_json)
		 SELECT ?, role, content, turn_json, usage_json, summary, covers, created_at, images_json FROM chat_messages WHERE session_id = ? AND id < ? ORDER BY id`,
		newID, srcID, cut); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.copyImages(srcID, newID) // the forked messages point at pictures; give the new chat its own copies
	return s.GetSession(ctx, newID)
}

// UsageTotals is what a set of assistant turns cost.
type UsageTotals struct {
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	ModelCalls       int64   `json:"model_calls"`
	ToolCalls        int64   `json:"tool_calls"`
	Turns            int64   `json:"turns"`
	Seconds          float64 `json:"seconds"`
}

// DayUsage is one day's totals.
type DayUsage struct {
	Date string `json:"date"` // YYYY-MM-DD, UTC
	UsageTotals
}

// ChatUsage is one chat's totals over the period.
type ChatUsage struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	UsageTotals
}

// rootsCTE maps every chat to the top of its sub-agent tree (a chat without a parent maps to itself).
const rootsCTE = `WITH RECURSIVE roots(id, root_id) AS (
	SELECT id, id FROM chat_sessions WHERE parent_id = ''
	UNION ALL SELECT c.id, r.root_id FROM chat_sessions c JOIN roots r ON c.parent_id = r.id) `

const usageSums = `COUNT(*),
	COALESCE(SUM(json_extract(m.usage_json,'$.input_tokens')),0), COALESCE(SUM(json_extract(m.usage_json,'$.output_tokens')),0),
	COALESCE(SUM(json_extract(m.usage_json,'$.cache_read_tokens')),0), COALESCE(SUM(json_extract(m.usage_json,'$.cache_write_tokens')),0),
	COALESCE(SUM(json_extract(m.usage_json,'$.model_calls')),0), COALESCE(SUM(json_extract(m.usage_json,'$.tool_calls')),0),
	COALESCE(SUM(json_extract(m.usage_json,'$.seconds')),0)`

func (u *UsageTotals) scan() []any {
	return []any{&u.Turns, &u.InputTokens, &u.OutputTokens, &u.CacheReadTokens, &u.CacheWriteTokens, &u.ModelCalls, &u.ToolCalls, &u.Seconds}
}

// UsageByDay returns the cost of assistant turns over the last `days` days (oldest first, days with
// no turns left out), the totals over the whole period, and the chats that cost the most.
func (s *Store) UsageByDay(ctx context.Context, days, topChats int) (perDay []DayUsage, total UsageTotals, top []ChatUsage, err error) {
	since := fmt.Sprintf("-%d days", days)
	rows, err := s.db.QueryContext(ctx,
		`SELECT date(m.created_at) AS d, `+usageSums+` FROM chat_messages m
		 WHERE m.usage_json != '' AND date(m.created_at) >= date('now', ?) GROUP BY d ORDER BY d`, since)
	if err != nil {
		return nil, total, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var d DayUsage
		if err := rows.Scan(append([]any{&d.Date}, d.scan()...)...); err != nil {
			return nil, total, nil, err
		}
		perDay = append(perDay, d)
	}
	if err := rows.Err(); err != nil {
		return nil, total, nil, err
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT `+usageSums+` FROM chat_messages m WHERE m.usage_json != '' AND date(m.created_at) >= date('now', ?)`, since).Scan(total.scan()...); err != nil {
		return nil, total, nil, err
	}
	// A swarm's cost is the whole tree's: sub-agent chats count under the chat they descend from.
	crow, err := s.db.QueryContext(ctx,
		rootsCTE+`SELECT COALESCE(r.root_id, m.session_id), COALESCE(c.title, ''), `+usageSums+` FROM chat_messages m
		 LEFT JOIN roots r ON r.id = m.session_id LEFT JOIN chat_sessions c ON c.id = COALESCE(r.root_id, m.session_id)
		 WHERE m.usage_json != '' AND date(m.created_at) >= date('now', ?) GROUP BY COALESCE(r.root_id, m.session_id)
		 ORDER BY SUM(json_extract(m.usage_json,'$.input_tokens') + json_extract(m.usage_json,'$.output_tokens')) DESC LIMIT ?`, since, topChats)
	if err != nil {
		return nil, total, nil, err
	}
	defer crow.Close()
	for crow.Next() {
		var c ChatUsage
		if err := crow.Scan(append([]any{&c.ID, &c.Title}, c.scan()...)...); err != nil {
			return nil, total, nil, err
		}
		top = append(top, c)
	}
	return perDay, total, top, crow.Err()
}

// TreeUsage is what the chat and every sub-agent chat below it cost: the total of a swarm.
func (s *Store) TreeUsage(ctx context.Context, id string) (UsageTotals, error) {
	var u UsageTotals
	err := s.db.QueryRowContext(ctx,
		`WITH RECURSIVE tree(id) AS (SELECT ? UNION SELECT c.id FROM chat_sessions c JOIN tree t ON c.parent_id = t.id)
		 SELECT `+usageSums+` FROM chat_messages m WHERE m.usage_json != '' AND m.session_id IN (SELECT id FROM tree)`, id).Scan(u.scan()...)
	return u, err
}
