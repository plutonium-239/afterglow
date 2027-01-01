package index

import (
	"fmt"
	"strings"
	"sync"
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
	// DenseScore and SparseScore are the best scores of the session's chunks
	// in the two semantic legs of SearchBlended, 0 when the leg did not
	// return the session. FusedScore is its Reciprocal Rank Fusion score, 0
	// when the results were not blended. For a session only the semantic
	// legs found, Score is 0 and BodySnippet is its best chunk.
	DenseScore  float64
	SparseScore float64
	FusedScore  float64
	ChunkID     int64
	// Deleted is true for a session that crush deleted, which only shows
	// when deleted sessions are shown (Index.SetShowDeleted).
	Deleted bool
	// Kind is "" for a conversation the user started, KindSubagent for a
	// session a subagent tool started and KindAgenticFetch for one that
	// agentic_fetch started.
	Kind string
}

// Search runs the user's free-text query against the conversations FTS5 table
// and returns up to limit results ordered by relevance (bm25, lower is better
// so we negate for "higher score = better" intuition).
//
// The body excerpt of each result is built in Go from the stored body (see
// excerpt), because snippet() on the body is slow on long conversations.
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

	// Deleted sessions are left out unless they are shown, and so are the
	// kinds the filter leaves out. Done in SQL, so they do not use up places in
	// the result set.
	visible := ""
	if !i.showDeleted {
		visible = " AND s.deleted = 0"
	}
	visible += i.kindFilter.condition("s")
	q := `
		SELECT
			c.session_id,
			COALESCE(s.title,''),
			-bm25(conversations, ?, ?, ?, ?, ?) AS score,
			COALESCE(s.message_count,0),
			COALESCE(s.created_at,0),
			COALESCE(s.updated_at,0),
			substring(snippet(conversations, 1, '«', '»', '…', 8), 1, 160) AS title_snip,
			substring(replace(replace(c.written_files, char(10), ' '), char(13), ' '), 1, 200) AS wfiles_snip,
			substring(replace(replace(c.read_files, char(10), ' '), char(13), ' '), 1, 200) AS rfiles_snip,
			COALESCE(s.deleted, 0),
			COALESCE(s.kind, '')
		FROM conversations c
		JOIN sessions s ON s.id = c.session_id
		WHERE conversations MATCH ?` + visible + `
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
			&r.TitleSnippet,
			&r.WrittenFilesSnippet, &r.ReadFilesSnippet, &r.Deleted, &r.Kind); err != nil {
			return nil, fmt.Errorf("scan result: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := i.addBodyExcerpts(out, queryWords(query)); err != nil {
		return nil, err
	}
	return out, nil
}

// addBodyExcerpts replaces the body snippet of every result with an excerpt
// built in Go. The bodies of all results are read in one statement, then the
// excerpts are built by a few goroutines at once, because finding the words
// in a long conversation is the slow part.
func (i *Index) addBodyExcerpts(results []Result, words []string) error {
	if len(results) == 0 {
		return nil
	}
	args := make([]any, len(results))
	var marks strings.Builder
	for n, r := range results {
		if n > 0 {
			marks.WriteByte(',')
		}
		marks.WriteByte('?')
		args[n] = r.SessionID
	}
	rows, err := i.conn.Query(`SELECT session_id, body FROM conversations WHERE session_id IN (`+marks.String()+`)`, args...)
	if err != nil {
		return fmt.Errorf("read bodies: %w", err)
	}
	defer rows.Close()
	bodies := make(map[string]string, len(results))
	for rows.Next() {
		var id, body string
		if err := rows.Scan(&id, &body); err != nil {
			return fmt.Errorf("scan body: %w", err)
		}
		bodies[id] = body
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read bodies: %w", err)
	}
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range min(excerptWorkers, len(results)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range jobs {
				results[n].BodySnippet = excerpt(bodies[results[n].SessionID], words, excerptWidth)
			}
		}()
	}
	for n := range results {
		jobs <- n
	}
	close(jobs)
	wg.Wait()
	return nil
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
// Quoting every token — including bare FTS5 operators like AND/OR/NOT/NEAR —
// neutralizes their special meaning, so a user cannot accidentally craft a
// malformed or overly broad query; searches stay substring style.
func BuildMatchExpr(query string) string {
	tokens := queryWords(query)
	var parts []string
	for _, tok := range tokens {
		t := strings.TrimSpace(tok)
		if t == "" {
			continue
		}
		// Escape any embedded double quote by doubling it.
		escaped := strings.ReplaceAll(t, `"`, `""`)
		// Wrap as a phrase so the whole token is matched as a unit.
		parts = append(parts, `"`+escaped+`"`)
	}
	return strings.Join(parts, " ")
}

// FormatTime renders a crush Unix-second timestamp for display. (The crush
// schema comments say "milliseconds" but the stored values are Unix seconds.)
func FormatTime(sec int64) string {
	if sec <= 0 {
		return "—"
	}
	return time.Unix(sec, 0).Format("2006-01-02 15:04")
}

// ListSessions returns sessions without search snippets, for the browse list.
// With oldest true they come by created_at ascending, oldest first, which
// gives the stable numbering of the conversations and includes the sessions
// crush deleted, so the numbers of the others do not change. Otherwise they
// come by updated_at descending, newest first, without the deleted ones unless
// they are shown and without the kinds the filter leaves out.
func (i *Index) ListSessions(oldest bool, limit int) ([]Result, error) {
	if limit <= 0 {
		limit = 100
	}
	order, visible := "updated_at DESC", ""
	if oldest {
		order = "created_at ASC, id ASC"
	} else {
		var where []string
		if !i.showDeleted {
			where = append(where, "deleted = 0")
		}
		if c := i.kindFilter.test(""); c != "" {
			where = append(where, c)
		}
		if len(where) > 0 {
			visible = " WHERE " + strings.Join(where, " AND ")
		}
	}
	rows, err := i.conn.Query(`
		SELECT id, title, message_count, created_at, updated_at, deleted, kind
		FROM sessions`+visible+`
		ORDER BY `+order+`
		LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close()
	var out []Result
	for rows.Next() {
		var r Result
		var deleted int
		if err := rows.Scan(&r.SessionID, &r.Title, &r.MessageCount,
			&r.CreatedAt, &r.UpdatedAt, &deleted, &r.Kind); err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}
		r.Deleted = deleted == 1
		out = append(out, r)
	}
	return out, rows.Err()
}
