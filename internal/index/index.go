// Package index builds and queries a full-text search index over a crush.db.
//
// The index lives in a sidecar SQLite database (never the read-only source).
// Conversations are indexed as one FTS5 row per session with weighted columns
// so that bm25 ranking can prefer written files over read files:
//
//   - title           (weight 2.0)
//   - body            (weight 1.0)  text + reasoning from messages
//   - written_files   (weight 4.0)  paths the session created/edited
//   - read_files      (weight 0.4)  paths the session only read
//
// The FTS5 table uses the "porter trigram" tokenizer. Trigram matching gives
// robust substring search for code identifiers and file paths (so "user form"
// still matches "userForm" or "add_user_form" inside indexed code, which a
// whole-word tokenizer like unicode61 would miss). The porter stemmer is layered
// on top for light stemming of the trigram stream.
//
// Trigram bm25 scores have tiny absolute values (common trigrams have near-zero
// IDF), so raw scores read as 0.00; the TUI therefore displays each result's
// score as a percentage of the strongest hit in the result set, not the raw
// bm25 number.
package index

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"afterglow/internal/crushdb"

	_ "modernc.org/sqlite"
)

// Column weights passed to bm25(). Order matches the conversations FTS5 schema
// below: session_id(0), title, body, written_files, read_files.
var bm25Weights = []float64{0.0, 2.0, 1.0, 4.0, 0.4}

// schemaVersion is bumped whenever the index schema or tokenizer changes. On
// mismatch with an existing index file the whole index is dropped and rebuilt
// from scratch; there is no in-place migration.
const schemaVersion = 3

// schema is applied to a fresh index database.
const schema = `
CREATE TABLE IF NOT EXISTS meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS sessions (
	id                 TEXT PRIMARY KEY,
	title              TEXT NOT NULL,
	parent_session_id  TEXT NOT NULL DEFAULT '',
	message_count      INTEGER NOT NULL DEFAULT 0,
	prompt_tokens      INTEGER NOT NULL DEFAULT 0,
	completion_tokens  INTEGER NOT NULL DEFAULT 0,
	cost               REAL NOT NULL DEFAULT 0.0,
	created_at         INTEGER NOT NULL,
	updated_at         INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS indexed_at (
	session_id  TEXT PRIMARY KEY,
	indexed_at  INTEGER NOT NULL
);
CREATE VIRTUAL TABLE IF NOT EXISTS conversations USING fts5(
	session_id     UNINDEXED,
	title,
	body,
	written_files,
	read_files,
	tokenize = 'porter trigram'
);
`

// Index owns the sidecar index database.
type Index struct {
	path string
	conn *sql.DB
}

// Open opens (creating if absent) the index database at path.
func Open(path string) (*Index, error) {
	conn, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout=5000&_pragma=journal_mode=WAL&_pragma=synchronous=NORMAL")
	if err != nil {
		return nil, fmt.Errorf("open index: %w", err)
	}
	// If an existing index was built under a different schema version, drop it
	// and rebuild from scratch. CREATE IF NOT EXISTS then re-applies the current
	// schema. We drop *before* applying so the new tokenizer/options take
	// effect (FTS5 virtual tables keep their tokenizer at creation time).
	if err := migrateSchema(conn); err != nil {
		conn.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	if _, err := conn.Exec(schema); err != nil {
		conn.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	if _, err := conn.Exec(`INSERT INTO meta(key,value) VALUES('schema_version',?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, fmt.Sprint(schemaVersion)); err != nil {
		conn.Close()
		return nil, fmt.Errorf("set schema_version: %w", err)
	}
	idx := &Index{path: path, conn: conn}
	return idx, nil
}

// migrateSchema drops every index table when the stored schema_version differs
// from the current one (including a brand-new file where meta is absent, in
// which case there is nothing to drop). A full rebuild then repopulates it.
func migrateSchema(conn *sql.DB) error {
	var stored sql.NullString
	_ = conn.QueryRow(`SELECT value FROM meta WHERE key='schema_version'`).Scan(&stored)
	if stored.Valid && stored.String == fmt.Sprint(schemaVersion) {
		return nil
	}
	// Order matters: drop the FTS virtual table and dependents before the
	// plain tables. IF EXISTS keeps this a no-op on a fresh file.
	for _, t := range []string{"conversations", "indexed_at", "sessions", "meta"} {
		if _, err := conn.Exec(`DROP TABLE IF EXISTS ` + t); err != nil {
			return fmt.Errorf("drop %s: %w", t, err)
		}
	}
	return nil
}

// Close flushes and closes the index.
func (i *Index) Close() error {
	if i.conn == nil {
		return nil
	}
	return i.conn.Close()
}

// Path returns the index file path.
func (i *Index) Path() string { return i.path }

// LastIndexedAt returns the highest updated_at seen by the indexer, or 0 if no
// session has been indexed yet.
func (i *Index) LastIndexedAt() (int64, error) {
	var v sql.NullInt64
	err := i.conn.QueryRow(`SELECT CAST(value AS INTEGER) FROM meta WHERE key='last_indexed_at'`).Scan(&v)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if !v.Valid {
		return 0, nil
	}
	return v.Int64, nil
}

// Stats reports how many sessions are indexed.
func (i *Index) Stats() (indexed, total int64, err error) {
	err = i.conn.QueryRow(`SELECT count(*) FROM indexed_at`).Scan(&indexed)
	return
}

// Build incrementally indexes sessions from src that changed since the last run.
// progress is called (possibly from a goroutine) as each session is indexed;
// it receives the running count and the session title. It may be nil.
func (i *Index) Build(src *crushdb.DB, progress func(done int, total int, title string)) (int, error) {
	since, err := i.LastIndexedAt()
	if err != nil {
		return 0, err
	}
	sessions, err := src.SessionsChangedSince(since)
	if err != nil {
		return 0, err
	}
	if len(sessions) == 0 {
		return 0, nil
	}

	tx, err := i.conn.Begin()
	if err != nil {
		return 0, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback()

	// Prepared statements reused across sessions.
	updSession, err := tx.Prepare(`INSERT INTO sessions
		(id,title,parent_session_id,message_count,prompt_tokens,completion_tokens,cost,created_at,updated_at)
		VALUES (?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET
			title=excluded.title, parent_session_id=excluded.parent_session_id,
			message_count=excluded.message_count, prompt_tokens=excluded.prompt_tokens,
			completion_tokens=excluded.completion_tokens, cost=excluded.cost,
			created_at=excluded.created_at, updated_at=excluded.updated_at`)
	if err != nil {
		return 0, fmt.Errorf("prepare session upsert: %w", err)
	}
	defer updSession.Close()

	delFTS, err := tx.Prepare(`DELETE FROM conversations WHERE session_id = ?`)
	if err != nil {
		return 0, fmt.Errorf("prepare fts delete: %w", err)
	}
	defer delFTS.Close()

	insFTS, err := tx.Prepare(`INSERT INTO conversations
		(session_id,title,body,written_files,read_files) VALUES (?,?,?,?,?)`)
	if err != nil {
		return 0, fmt.Errorf("prepare fts insert: %w", err)
	}
	defer insFTS.Close()

	updIndexedAt, err := tx.Prepare(`INSERT INTO indexed_at(session_id,indexed_at) VALUES (?,?)
		ON CONFLICT(session_id) DO UPDATE SET indexed_at=excluded.indexed_at`)
	if err != nil {
		return 0, fmt.Errorf("prepare indexed_at: %w", err)
	}
	defer updIndexedAt.Close()

	var newMax = since
	for n, s := range sessions {
		if s.UpdatedAt > newMax {
			newMax = s.UpdatedAt
		}
		body, writtenFiles, readFiles, err := i.collectSession(src, s.ID)
		if err != nil {
			return n, fmt.Errorf("collect %s: %w", s.ID, err)
		}

		if _, err := updSession.Exec(s.ID, s.Title, s.ParentSessionID, s.MessageCount,
			s.PromptTokens, s.CompletionTokens, s.Cost, s.CreatedAt, s.UpdatedAt); err != nil {
			return n, fmt.Errorf("upsert session %s: %w", s.ID, err)
		}
		if _, err := delFTS.Exec(s.ID); err != nil {
			return n, fmt.Errorf("delete fts %s: %w", s.ID, err)
		}
		if _, err := insFTS.Exec(s.ID, s.Title, body, writtenFiles, readFiles); err != nil {
			return n, fmt.Errorf("insert fts %s: %w", s.ID, err)
		}
		if _, err := updIndexedAt.Exec(s.ID, s.UpdatedAt); err != nil {
			return n, fmt.Errorf("update indexed_at %s: %w", s.ID, err)
		}
		if progress != nil {
			progress(n+1, len(sessions), s.Title)
		}
	}

	if _, err := tx.Exec(`INSERT INTO meta(key,value) VALUES('last_indexed_at',?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, fmt.Sprint(newMax)); err != nil {
		return 0, fmt.Errorf("update last_indexed_at: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}
	return len(sessions), nil
}

// collectSession assembles the FTS document for a session: the concatenated
// searchable text body, newline-joined written file paths, and read file paths.
// Written paths come from both the authoritative files table and tool-call
// touches; read paths come from read_files plus binary attachments and view
// tool calls.
func (i *Index) collectSession(src *crushdb.DB, sessionID string) (body, writtenFiles, readFiles string, err error) {
	messages, err := src.Messages(sessionID)
	if err != nil {
		return "", "", "", err
	}

	var b strings.Builder
	writeSet := map[string]struct{}{}
	readSet := map[string]struct{}{}

	// Prefer the files table (authoritative) for written paths.
	wp, err := src.WrittenFilePaths(sessionID)
	if err != nil {
		return "", "", "", err
	}
	for _, p := range wp {
		writeSet[normalizePath(p)] = struct{}{}
	}
	// And read_files for read paths.
	rp, err := src.ReadFilePaths(sessionID)
	if err != nil {
		return "", "", "", err
	}
	for _, p := range rp {
		readSet[normalizePath(p)] = struct{}{}
	}

	for _, m := range messages {
		txt, touches := crushdb.PartsExtract(m.Parts)
		if txt != "" {
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString(txt)
		}
		for _, t := range touches {
			np := normalizePath(t.Path)
			if np == "" {
				continue
			}
			if t.Kind == "write" {
				writeSet[np] = struct{}{}
			} else {
				readSet[np] = struct{}{}
			}
		}
	}

	// Remove read paths that were also written (avoid double-counting weakly).
	for p := range writeSet {
		delete(readSet, p)
	}

	writtenFiles = joinSorted(writeSet)
	readFiles = joinSorted(readSet)
	body = b.String()
	return body, writtenFiles, readFiles, nil
}

// normalizePath trims surrounding whitespace and a leading file:// scheme. The
// leading home/repo prefix is kept because path components are useful search
// terms (word-token matches on "Sidebar.svelte" -> "Sidebar").
func normalizePath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.TrimPrefix(p, "file://")
	return p
}

func joinSorted(set map[string]struct{}) string {
	if len(set) == 0 {
		return ""
	}
	paths := make([]string, 0, len(set))
	for p := range set {
		paths = append(paths, p)
	}
	// Stable, deterministic ordering (not strictly needed for FTS but helps
	// debugging and makes snapshots reproducible).
	sortStrings(paths)
	return strings.Join(paths, "\n")
}

func sortStrings(s []string) {
	// Insertion sort: the slice is small (a session touches few distinct files)
	// and avoiding the sort package import keeps the dependency surface tiny.
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
