// Package crushdb provides read-only access to a crush.db produced by
// charmbracelet/crush.
package crushdb

import (
	"database/sql"
	"errors"
	"fmt"
	"runtime"
	"strings"

	"github.com/zeebo/xxh3"
	_ "modernc.org/sqlite"
)

// DB is a read-only handle to a crush.db file.
type DB struct {
	path string
	conn *sql.DB
}

// Open opens a crush.db file in read-only mode. The source file is never
// written to. MaxOpenConns is set to runtime.NumCPU() (min 2) to allow
// concurrent reads during parallel index builds — the source DB is read-only
// and SQLite WAL permits unlimited concurrent readers.
func Open(path string) (*DB, error) {
	conn, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout=5000")
	if err != nil {
		return nil, fmt.Errorf("open crushdb: %w", err)
	}
	n := runtime.NumCPU()
	if n < 2 {
		n = 2
	}
	conn.SetMaxOpenConns(n)
	if err := conn.Ping(); err != nil {
		conn.Close()
		return nil, fmt.Errorf("ping crushdb: %w", err)
	}
	return &DB{path: path, conn: conn}, nil
}

// Close releases the underlying connection.
func (d *DB) Close() error {
	if d.conn == nil {
		return nil
	}
	return d.conn.Close()
}

// Path returns the filesystem path of the source database.
func (d *DB) Path() string { return d.path }

// Session is a flattened row from the sessions table plus derived stats.
type Session struct {
	ID               string
	ParentSessionID  string
	Title            string
	MessageCount     int
	PromptTokens     int
	CompletionTokens int
	Cost             float64
	CreatedAt        int64
	UpdatedAt        int64
}

// SessionsChangedSince returns sessions whose updated_at is strictly greater
// than since (Unix milliseconds). Pass 0 to return every session. Rows are
// ordered by updated_at ascending so the caller can stream in stable order.
func (d *DB) SessionsChangedSince(since int64) ([]Session, error) {
	rows, err := d.conn.Query(`
		SELECT id, COALESCE(parent_session_id,''), title, message_count,
		       prompt_tokens, completion_tokens, cost, created_at, updated_at
		FROM sessions
		WHERE updated_at > ?
		ORDER BY updated_at ASC`, since)
	if err != nil {
		return nil, fmt.Errorf("query sessions: %w", err)
	}
	defer rows.Close()

	var out []Session
	for rows.Next() {
		var s Session
		var parent sql.NullString
		if err := rows.Scan(&s.ID, &parent, &s.Title, &s.MessageCount,
			&s.PromptTokens, &s.CompletionTokens, &s.Cost, &s.CreatedAt, &s.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}
		s.ParentSessionID = parent.String
		out = append(out, s)
	}
	return out, rows.Err()
}

// MaxUpdatedAt returns the highest updated_at across all sessions, or 0 if
// there are none. Used by the indexer to track progress without re-scanning.
func (d *DB) MaxUpdatedAt() (int64, error) {
	var ts sql.NullInt64
	err := d.conn.QueryRow(`SELECT MAX(updated_at) FROM sessions`).Scan(&ts)
	if err != nil {
		return 0, fmt.Errorf("max updated_at: %w", err)
	}
	if !ts.Valid {
		return 0, nil
	}
	return ts.Int64, nil
}

// File is a row from the files table (a versioned snapshot of a written file).
type File struct {
	ID        string
	SessionID string
	Path      string
	Version   int
	CreatedAt int64
	UpdatedAt int64
}

// WrittenFilePaths returns distinct file paths that were created/edited in a
// session, drawn from the files table. These are the authoritative record of
// files crush actually persisted.
func (d *DB) WrittenFilePaths(sessionID string) ([]string, error) {
	rows, err := d.conn.Query(`
		SELECT DISTINCT path FROM files WHERE session_id = ? ORDER BY path`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("query files: %w", err)
	}
	defer rows.Close()
	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		paths = append(paths, p)
	}
	return paths, rows.Err()
}

// ReadFilePaths returns distinct paths recorded as read by the session.
func (d *DB) ReadFilePaths(sessionID string) ([]string, error) {
	rows, err := d.conn.Query(`
		SELECT DISTINCT path FROM read_files WHERE session_id = ? ORDER BY path`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("query read_files: %w", err)
	}
	defer rows.Close()
	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		paths = append(paths, p)
	}
	return paths, rows.Err()
}

// Message is one row from the messages table. Parts is the raw JSON array; use
// the Part helpers to extract searchable text from it.
type Message struct {
	ID         string
	SessionID  string
	Role       string
	Parts      string
	Model      string
	CreatedAt  int64
	FinishedAt sql.NullInt64
}

// Messages returns all messages for a session ordered by creation time.
func (d *DB) Messages(sessionID string) ([]Message, error) {
	rows, err := d.conn.Query(`
		SELECT id, session_id, role, parts, COALESCE(model,''),
		       created_at, finished_at
		FROM messages
		WHERE session_id = ?
		ORDER BY created_at ASC, rowid ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("query messages: %w", err)
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.ID, &m.SessionID, &m.Role, &m.Parts, &m.Model,
			&m.CreatedAt, &m.FinishedAt); err != nil {
			return nil, fmt.Errorf("scan message: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ErrNoSchema is returned when the database does not look like a crush.db.
var ErrNoSchema = errors.New("not a crush database (sessions table missing)")

// VerifySchema sanity-checks that the expected tables exist.
func (d *DB) VerifySchema() error {
	var n int
	err := d.conn.QueryRow(`SELECT count(*) FROM sqlite_master
		WHERE type='table' AND name IN ('sessions','messages','files','read_files')`).Scan(&n)
	if err != nil {
		return err
	}
	if n < 4 {
		return ErrNoSchema
	}
	return nil
}

// HashID mirrors charmbracelet/crush's internal/session.HashID so afterglow can
// show the same short id crush uses (e.g. in `crush session list`). crush derives
// it as the hex XXH3 of the session UUID. We reproduce the algorithm rather than
// shelling out so it works for any crush.db, including copies crush itself can't
// see. The full hash is 16 hex chars; crush's list view shows the first 7.
func HashID(id string) string {
	h := xxh3.New()
	h.WriteString(id)
	return fmt.Sprintf("%x", h.Sum(nil))
}

// ShortID returns the short form of a session id used for display: the first 7
// characters of HashID for plain UUIDs, and for sub-session ids of the form
// "<uuid>$$call_..." it shows "<short>…<tail>" so the call branch is visible.
// For ids that are already short it returns them unchanged.
func ShortID(id string) string {
	base := id
	tail := ""
	if i := strings.Index(id, "$$"); i > 0 {
		base = id[:i]
		tail = id[i:]
	}
	full := HashID(base)
	if len(full) <= 7 {
		return full
	}
	short := full[:7]
	if tail != "" {
		return short + "…" + tail
	}
	return short
}
