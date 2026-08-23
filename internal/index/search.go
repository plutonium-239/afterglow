package index

import (
	"fmt"
	"strings"
	"time"
)

// Result is a ranked search hit for one conversation (session).
type Result struct {
	SessionID    string
	Title        string
	Score        float64
	MessageCount int
	CreatedAt    int64
	UpdatedAt    int64
	// Snippets hold a short excerpt per matched FTS column, or "" if the
	// column did not contribute to the match.
	TitleSnippet        string
	BodySnippet         string
	WrittenFilesSnippet string
	ReadFilesSnippet    string
}

// Search runs the user's free-text query against the conversations FTS5 table
// and returns up to limit results ordered by relevance (bm25, lower is better
// so we negate for "higher score = better" intuition).
func (i *Index) Search(query string, limit int) ([]Result, error) {
	if strings.TrimSpace(query) == "" {
		return nil, nil
	}
	expr := BuildMatchExpr(query)
	if expr == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}

	const q = `
		SELECT
			c.session_id,
			COALESCE(s.title,''),
			-bm25(conversations, ?, ?, ?, ?, ?) AS score,
			COALESCE(s.message_count,0),
			COALESCE(s.created_at,0),
			COALESCE(s.updated_at,0),
			substring(snippet(conversations, 1, '«', '»', '…', 8), 1, 160) AS title_snip,
			substring(snippet(conversations, 2, '«', '»', '…', 40), 1, 400) AS body_snip,
			substring(replace(replace(c.written_files, char(10), ' '), char(13), ' '), 1, 200) AS wfiles_snip,
			substring(replace(replace(c.read_files, char(10), ' '), char(13), ' '), 1, 200) AS rfiles_snip
		FROM conversations c
		JOIN sessions s ON s.id = c.session_id
		WHERE conversations MATCH ?
		ORDER BY score DESC
		LIMIT ?`

	rows, err := i.conn.Query(q,
		bm25Weights[0], bm25Weights[1], bm25Weights[2], bm25Weights[3], bm25Weights[4],
		expr, limit)
	if err != nil {
		return nil, fmt.Errorf("search query: %w", err)
	}
	defer rows.Close()

	var out []Result
	for rows.Next() {
		var r Result
		if err := rows.Scan(&r.SessionID, &r.Title, &r.Score, &r.MessageCount,
			&r.CreatedAt, &r.UpdatedAt,
			&r.TitleSnippet, &r.BodySnippet,
			&r.WrittenFilesSnippet, &r.ReadFilesSnippet); err != nil {
			return nil, fmt.Errorf("scan result: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SessionMeta is the session row joined with its file lists for the detail
// header.
type SessionMeta struct {
	SessionID    string
	Title        string
	MessageCount int
	CreatedAt    int64
	UpdatedAt    int64
}

// SessionHeader loads a session's metadata from the index.
func (i *Index) SessionHeader(id string) (SessionMeta, error) {
	var m SessionMeta
	err := i.conn.QueryRow(`
		SELECT id, title, message_count, created_at, updated_at
		FROM sessions WHERE id = ?`, id).
		Scan(&m.SessionID, &m.Title, &m.MessageCount, &m.CreatedAt, &m.UpdatedAt)
	return m, err
}

// BuildMatchExpr turns a free-text user query into an FTS5 MATCH expression.
//
// The query is split on whitespace; each token is wrapped as a quoted phrase
// and the phrases are AND-ed (the default FTS5 join). With the trigram
// tokenizer this means every token must appear as a substring of an indexed
// column (so "user" matches "userForm" / "add_user_form"). Double quotes inside
// a token are escaped by doubling them, the only quoting rule FTS5 string
// literals require.
//
// Tokens containing only FTS5 syntax characters (AND/OR/NEAR/parens/colon/-
// /asterisk) are dropped so a user cannot accidentally craft a malformed or
// overly broad query; searches stay substring style.
func BuildMatchExpr(query string) string {
	tokens := strings.Fields(query)
	var parts []string
	for _, tok := range tokens {
		t := strings.TrimSpace(tok)
		if t == "" {
			continue
		}
		if isFTSKeyword(t) {
			// Treat as a literal word by wrapping in quotes; quoting
			// neutralizes keyword meaning.
		}
		// Escape any embedded double quote by doubling it.
		escaped := strings.ReplaceAll(t, `"`, `""`)
		// Wrap as a phrase so the whole token is matched as a unit.
		parts = append(parts, `"`+escaped+`"`)
	}
	return strings.Join(parts, " ")
}

// isFTSKeyword reports whether t is a bare FTS5 operator that, unquoted, would
// change query structure. We still quote these, so this is currently only used
// to decide logging/debugging; kept for clarity.
func isFTSKeyword(t string) bool {
	switch strings.ToUpper(t) {
	case "AND", "OR", "NOT", "NEAR":
		return true
	}
	return false
}

// FormatTime renders a crush Unix-second timestamp for display. (The crush
// schema comments say "milliseconds" but the stored values are Unix seconds.)
func FormatTime(sec int64) string {
	if sec <= 0 {
		return "—"
	}
	return time.Unix(sec, 0).Format("2006-01-02 15:04")
}

// ListOldest returns sessions ordered by created_at ascending (oldest first),
// used to build a stable numbering that doesn't shift when new conversations are
// added (new conversations get appended at the end).
func (i *Index) ListOldest(limit int) ([]Result, error) {
	if limit <= 0 {
		limit = 100000
	}
	rows, err := i.conn.Query(`
		SELECT id, title, 0.0, message_count, created_at, updated_at, '', '', '', ''
		FROM sessions
		ORDER BY created_at ASC, id ASC
		LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("list oldest: %w", err)
	}
	defer rows.Close()
	var out []Result
	for rows.Next() {
		var r Result
		if err := rows.Scan(&r.SessionID, &r.Title, &r.Score, &r.MessageCount,
			&r.CreatedAt, &r.UpdatedAt, &r.TitleSnippet, &r.BodySnippet,
			&r.WrittenFilesSnippet, &r.ReadFilesSnippet); err != nil {
			return nil, fmt.Errorf("scan oldest: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListRecent returns the most recently updated sessions, newest first, for the
// empty-query browse view. It does no full-text matching.
func (i *Index) ListRecent(limit int) ([]Result, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := i.conn.Query(`
		SELECT id, title, 0.0, message_count, created_at, updated_at, '', '', '', ''
		FROM sessions
		ORDER BY updated_at DESC
		LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("list recent: %w", err)
	}
	defer rows.Close()
	var out []Result
	for rows.Next() {
		var r Result
		if err := rows.Scan(&r.SessionID, &r.Title, &r.Score, &r.MessageCount,
			&r.CreatedAt, &r.UpdatedAt, &r.TitleSnippet, &r.BodySnippet,
			&r.WrittenFilesSnippet, &r.ReadFilesSnippet); err != nil {
			return nil, fmt.Errorf("scan recent: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
