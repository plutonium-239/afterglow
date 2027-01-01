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
//
// When an embedder is set, Build also cuts each session's text into chunks
// (chunk.go) and stores each chunk's dense vector in a vec0 table and its
// sparse terms in a term table, so that queries can be answered by meaning.
package index

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/database"

	_ "modernc.org/sqlite"
	_ "modernc.org/sqlite/vec"

	"afterglow/internal/crushdb"
	"afterglow/internal/models"
)

// Column weights passed to bm25(). Order matches the conversations FTS5 schema
// below: session_id(0), title, body, written_files, read_files.
var bm25Weights = []float64{0.0, 2.0, 1.0, 4.0, 0.4}

//go:embed migrations/*.sql
var migrations embed.FS

// embeddingDim is the width of the vectors stored in chunk_vectors. It is
// fixed in the schema, so NewEmbedder rejects a dense model with another width.
const embeddingDim = 256

// The kinds stored in sessions.kind. A session has a kind when another
// session's tool call started it.
const (
	KindSubagent     = "subagent"
	KindAgenticFetch = "agentic_fetch"
)

// KindFilter selects the sessions the list and the searches return by their
// kind. The numbering list (ListSessions with oldest) always has every session.
type KindFilter int

const (
	KindAll KindFilter = iota
	KindTopLevel
	KindSubagents
)

// condition is the SQL that keeps out the kinds the filter leaves out of a
// query over sessions with the given alias, such as "s". It starts with
// " AND " or is empty, so it can follow any number of other conditions.
func (f KindFilter) condition(alias string) string {
	if t := f.test(alias); t != "" {
		return " AND " + t
	}
	return ""
}

// test is the SQL condition on the kind column of the sessions table with the
// given alias, or "" when every kind passes.
func (f KindFilter) test(alias string) string {
	col := "kind"
	if alias != "" {
		col = alias + "." + col
	}
	switch f {
	case KindTopLevel:
		return col + " = ''"
	case KindSubagents:
		return col + " <> ''"
	}
	return ""
}

// SetKindFilter decides which kinds take part in the list, the searches and
// the conversation count. Call it while no query is running.
func (i *Index) SetKindFilter(f KindFilter) { i.kindFilter = f }

// Index owns the sidecar index database.
type Index struct {
	conn     *sql.DB
	embedder *Embedder // nil until SetEmbedder; keyword-only indexing when nil
	// showDeleted keeps sessions that crush deleted in the list and the
	// searches. See SetShowDeleted.
	showDeleted bool
	// kindFilter leaves kinds out of the list and the searches. See
	// SetKindFilter.
	kindFilter KindFilter
}

// Open opens (creating if absent) the index database at path.
func Open(path string) (*Index, error) {
	conn, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout=5000&_pragma=journal_mode=WAL&_pragma=synchronous=NORMAL")
	if err != nil {
		return nil, fmt.Errorf("open index: %w", err)
	}
	ctx := context.Background()
	if err := adoptLegacyIndex(ctx, conn); err != nil {
		conn.Close()
		return nil, fmt.Errorf("adopt index: %w", err)
	}
	// goose logs every migration to stdout, which would break the TUI.
	files, err := fs.Sub(migrations, "migrations")
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("migrations: %w", err)
	}
	migrator, err := goose.NewProvider(goose.DialectSQLite3, conn, files, goose.WithLogger(goose.NopLogger()))
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("migrations: %w", err)
	}
	if _, err := migrator.Up(ctx); err != nil {
		conn.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	idx := &Index{conn: conn}
	return idx, nil
}

// adoptLegacyIndex prepares an index made before goose, which has its version
// in meta.schema_version and no goose_db_version table. Versions 3, 4 and 5
// are the first three migrations with one, two or three of them applied, so
// goose is told as much and then runs the rest on the stored data. Versions 1
// and 2 were never released and their shape is unknown, so any other version
// is dropped and built again.
func adoptLegacyIndex(ctx context.Context, conn *sql.DB) error {
	var tracked, hasMeta int
	const q = `SELECT (SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?),
		(SELECT count(*) FROM sqlite_master WHERE type='table' AND name='meta')`
	if err := conn.QueryRow(q, goose.DefaultTablename).Scan(&tracked, &hasMeta); err != nil {
		return err
	}
	if tracked > 0 {
		return nil
	}
	if hasMeta == 0 {
		return dropLegacyTables(conn)
	}
	var version sql.NullString
	if err := conn.QueryRow(`SELECT value FROM meta WHERE key='schema_version'`).Scan(&version); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read schema_version: %w", err)
	}
	applied := 0
	if v, err := strconv.Atoi(version.String); err == nil && v >= 3 && v <= 5 {
		applied = v - 2
	}
	if applied == 0 {
		return dropLegacyTables(conn)
	}
	store, err := database.NewStore(goose.DialectSQLite3, goose.DefaultTablename)
	if err != nil {
		return err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := store.CreateVersionTable(ctx, tx); err != nil {
		return fmt.Errorf("adopt version %s: %w", version.String, err)
	}
	// goose cannot tell whether its table exists on SQLite. It looks for the
	// row of version 0 that it writes when it creates the table, and would
	// fail on a table without it.
	if err := store.Insert(ctx, tx, database.InsertRequest{Version: 0}); err != nil {
		return fmt.Errorf("adopt version %s: %w", version.String, err)
	}
	for v := int64(1); v <= int64(applied); v++ {
		if err := store.Insert(ctx, tx, database.InsertRequest{Version: v}); err != nil {
			return fmt.Errorf("adopt version %s: %w", version.String, err)
		}
	}
	// goose's table is the only record of the schema from now on.
	if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key='schema_version'`); err != nil {
		return fmt.Errorf("remove schema_version: %w", err)
	}
	return tx.Commit()
}

// dropLegacyTables removes every table an index made before goose can have.
// Order matters: drop the virtual tables and the tables that reference chunk
// rowids first. IF EXISTS keeps this a no-op on a fresh file.
func dropLegacyTables(conn *sql.DB) error {
	for _, t := range []string{"chunk_terms", "chunk_vectors", "chunks", "conversations", "indexed_at", "sessions", "meta"} {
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

// embeddedFlagSet reports whether the last complete build ran with an
// embedder. The flag is written when such a build commits; one that fails or
// is cancelled leaves it as it was.
func (i *Index) embeddedFlagSet() bool {
	var v sql.NullString
	_ = i.conn.QueryRow(`SELECT value FROM meta WHERE key='embedded'`).Scan(&v)
	return v.Valid && v.String == "1"
}

// NeedsEncoding reports whether the next Build will index every session again
// because this index has never completed a build with an embedder. It is
// false without an embedder.
func (i *Index) NeedsEncoding() bool { return i.embedder != nil && !i.embeddedFlagSet() }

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

// SetShowDeleted decides whether sessions that crush deleted take part in the
// list, the searches and the conversation count. They are left out until this
// is called with true. Call it while no query is running.
func (i *Index) SetShowDeleted(show bool) { i.showDeleted = show }

// Stats reports how many sessions the list can show.
func (i *Index) Stats() (int64, error) {
	var where []string
	if !i.showDeleted {
		where = append(where, "deleted = 0")
	}
	if t := i.kindFilter.test(""); t != "" {
		where = append(where, t)
	}
	q := `SELECT count(*) FROM sessions`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	var n int64
	err := i.conn.QueryRow(q).Scan(&n)
	return n, err
}

// collectedSession is the result of collectSession, produced by a worker and
// consumed by the single-goroutine inserter inside Build's transaction.
type collectedSession struct {
	at      int // position in the sessions slice
	session crushdb.Session
	body    string // the message texts joined with a newline, the FTS document
	// texts, chunks, vectors and terms are only filled when an embedder is set.
	texts        []string
	chunks       []string
	vectors      [][]float32
	terms        [][]models.SparseTerm
	writtenFiles string
	readFiles    string
	kind         string // "", KindSubagent or KindAgenticFetch
	err          error
}

// Build incrementally indexes sessions from src that changed since the last run.
// A session that crush deleted stays in the index, marked as deleted, and one
// that crush renamed is indexed again under its new title.
//
// ctx cancels the build mid-flight; workers check ctx.Done() between sessions.
// What was collected before that is kept, and the next build starts from the
// last second that was reached. Collection (JSON parsing + source DB reads) is
// parallelized across a worker pool; insertion into the FTS index is serialized
// in a single transaction (SQLite writes are serial regardless), in the order
// the workers finish the sessions.
func (i *Index) Build(ctx context.Context, src *crushdb.DB) (int, error) {
	since, err := i.LastIndexedAt()
	if err != nil {
		return 0, err
	}
	if err := i.fillKinds(src); err != nil {
		return 0, err
	}
	// An index built without models has no chunks. Index it again in full so
	// they are added, now that models are available.
	if i.embedder != nil && !i.embeddedFlagSet() {
		since = 0
	}
	sessions, err := src.SessionsChangedSince(since)
	if err != nil {
		return 0, err
	}
	titles, err := src.SessionTitles()
	if err != nil {
		return 0, err
	}
	gone, reindex, err := i.goneOrChanged(titles, sessions)
	if err != nil {
		return 0, err
	}
	if len(reindex) > 0 {
		// A renamed or returned session does not count as changed, because
		// crush leaves updated_at alone when it renames.
		back, err := src.SessionsWithIDs(reindex)
		if err != nil {
			return 0, err
		}
		sessions = append(sessions, back...)
	}
	if len(sessions) == 0 && len(gone) == 0 {
		return 0, nil
	}

	// Workers stop on this context. It is also cancelled when the build fails,
	// so the workers do not keep collecting sessions nobody will store.
	work, cancel := context.WithCancel(ctx)
	defer cancel()

	// Bounded channel: workers block when the inserter falls behind, so the
	// bodies of finished sessions do not pile up.
	numWorkers := runtime.NumCPU()
	if numWorkers < 1 {
		numWorkers = 1
	}
	if numWorkers > len(sessions) {
		numWorkers = len(sessions)
	}
	ch := make(chan collectedSession, numWorkers*2)

	// Worker pool: each worker pulls session indices and collects them.
	jobs := make(chan int, len(sessions))
	for j := range sessions {
		jobs <- j
	}
	close(jobs)
	var wg sync.WaitGroup
	for w := 0; w < numWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				select {
				case <-work.Done():
					return
				default:
				}
				s := sessions[j]
				c := collectedSession{at: j, session: s}
				c.kind, c.err = i.sessionKind(src, s)
				if c.err == nil {
					c.texts, c.writtenFiles, c.readFiles, c.err = i.collectSession(src, s.ID)
				}
				c.body = strings.Join(c.texts, "\n")
				// Tokenizing is the slow part of embedding, so it runs here in the
				// worker pool rather than in the serial inserter.
				if c.err == nil && i.embedder != nil && len(c.texts) > 0 {
					c.chunks = chunkSession(c.texts)
					c.vectors, c.terms, c.err = i.embedder.Embed(c.chunks)
					if c.err != nil {
						c.err = fmt.Errorf("embed chunks: %w", c.err)
					}
				}
				ch <- c
			}
		}()
	}
	// Closer goroutine: once all workers finish, close the results channel
	// so the inserter's range loop exits.
	go func() {
		wg.Wait()
		close(ch)
	}()

	tx, err := i.conn.Begin()
	if err != nil {
		return 0, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback()

	// fail stops the workers and takes what they still send, so they exit
	// before the transaction rolls back.
	processed := 0
	fail := func(err error) (int, error) {
		cancel()
		for range ch {
		}
		return processed, err
	}

	updSession, err := tx.Prepare(`INSERT INTO sessions
		(id,title,parent_session_id,message_count,prompt_tokens,completion_tokens,cost,created_at,updated_at,deleted,kind)
		VALUES (?,?,?,?,?,?,?,?,?,0,?)
		ON CONFLICT(id) DO UPDATE SET
			title=excluded.title, parent_session_id=excluded.parent_session_id,
			message_count=excluded.message_count, prompt_tokens=excluded.prompt_tokens,
			completion_tokens=excluded.completion_tokens, cost=excluded.cost,
			created_at=excluded.created_at, updated_at=excluded.updated_at,
			deleted=0, kind=excluded.kind`)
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

	markGone, err := tx.Prepare(`UPDATE sessions SET deleted = 1 WHERE id = ?`)
	if err != nil {
		return 0, fmt.Errorf("prepare deleted mark: %w", err)
	}
	defer markGone.Close()

	// vec0 rejects INSERT OR REPLACE on an existing rowid, so old rows are
	// always deleted before new ones are inserted.
	delVectors, err := tx.Prepare(`DELETE FROM chunk_vectors WHERE rowid IN
		(SELECT rowid FROM chunks WHERE session_id = ?)`)
	if err != nil {
		return 0, fmt.Errorf("prepare chunk vector delete: %w", err)
	}
	defer delVectors.Close()

	delTerms, err := tx.Prepare(`DELETE FROM chunk_terms WHERE chunk IN
		(SELECT rowid FROM chunks WHERE session_id = ?)`)
	if err != nil {
		return 0, fmt.Errorf("prepare chunk term delete: %w", err)
	}
	defer delTerms.Close()

	delChunks, err := tx.Prepare(`DELETE FROM chunks WHERE session_id = ?`)
	if err != nil {
		return 0, fmt.Errorf("prepare chunk delete: %w", err)
	}
	defer delChunks.Close()

	insChunks, err := tx.Prepare(`INSERT INTO chunks(session_id, ordinal, text) VALUES (?,?,?)`)
	if err != nil {
		return 0, fmt.Errorf("prepare chunk insert: %w", err)
	}
	defer insChunks.Close()

	insVectors, err := tx.Prepare(`INSERT INTO chunk_vectors(rowid, embedding) VALUES (?,?)`)
	if err != nil {
		return 0, fmt.Errorf("prepare chunk vector insert: %w", err)
	}
	defer insVectors.Close()

	insTerms, err := tx.Prepare(`INSERT INTO chunk_terms(term, chunk, weight) VALUES (?,?,?)`)
	if err != nil {
		return 0, fmt.Errorf("prepare chunk term insert: %w", err)
	}
	defer insTerms.Close()

	newMax := since
	stored := make([]bool, len(sessions))
	for r := range ch {
		if r.err != nil {
			return fail(fmt.Errorf("collect %s: %w", r.session.ID, r.err))
		}
		s := r.session
		if s.UpdatedAt > newMax {
			newMax = s.UpdatedAt
		}
		if _, err := updSession.Exec(s.ID, s.Title, s.ParentSessionID, s.MessageCount,
			s.PromptTokens, s.CompletionTokens, s.Cost, s.CreatedAt, s.UpdatedAt, r.kind); err != nil {
			return fail(fmt.Errorf("upsert session %s: %w", s.ID, err))
		}
		if _, err := delFTS.Exec(s.ID); err != nil {
			return fail(fmt.Errorf("delete fts %s: %w", s.ID, err))
		}
		if _, err := insFTS.Exec(s.ID, s.Title, r.body, r.writtenFiles, r.readFiles); err != nil {
			return fail(fmt.Errorf("insert fts %s: %w", s.ID, err))
		}
		// The deletes are run even without an embedder, so chunks left by an
		// earlier build with one do not outlive the text they were made from.
		if err := deleteSessionChunks(delVectors, delTerms, delChunks, s.ID); err != nil {
			return fail(err)
		}
		if err := insertSessionChunks(insChunks, insVectors, insTerms, s.ID, r); err != nil {
			return fail(err)
		}
		stored[r.at] = true
		processed++
	}

	for _, id := range gone {
		if _, err := markGone.Exec(id); err != nil {
			return processed, fmt.Errorf("mark %s deleted: %w", id, err)
		}
	}

	// A stopped build may have skipped sessions. The next one starts from the
	// first gap, so every session from there on is indexed again, whatever
	// order the workers finished in. Sessions sharing that second are
	// included, because the comparison is strictly greater.
	if ctx.Err() != nil {
		newMax = since
		for n, ok := range stored {
			if !ok {
				break
			}
			newMax = max(newMax, sessions[n].UpdatedAt)
		}
	}
	if _, err := tx.Exec(`INSERT INTO meta(key,value) VALUES('last_indexed_at',?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, fmt.Sprint(newMax)); err != nil {
		return processed, fmt.Errorf("update last_indexed_at: %w", err)
	}

	if i.embedder != nil {
		if _, err := tx.Exec(`INSERT INTO meta(key,value) VALUES('embedded','1')
			ON CONFLICT(key) DO UPDATE SET value=excluded.value`); err != nil {
			return processed, fmt.Errorf("set embedded flag: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return processed, fmt.Errorf("commit: %w", err)
	}
	return processed, nil
}

// goneOrChanged compares the index with the titles of every session in the
// source. It returns the sessions that the source no longer has, which are
// marked as deleted, and those that have to be indexed again although their
// updated_at did not move: a session that is back after being deleted, or one
// whose title changed. changed holds the sessions this build already indexes.
func (i *Index) goneOrChanged(titles map[string]string, changed []crushdb.Session) (gone, reindex []string, err error) {
	changedIDs := make(map[string]bool, len(changed))
	for _, s := range changed {
		changedIDs[s.ID] = true
	}
	rows, err := i.conn.Query(`SELECT id, title, deleted FROM sessions`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, title string
		var deleted int
		if err := rows.Scan(&id, &title, &deleted); err != nil {
			return nil, nil, err
		}
		sourceTitle, exists := titles[id]
		switch {
		case !exists:
			gone = append(gone, id)
		case changedIDs[id]:
		case deleted == 1 || title != sourceTitle:
			reindex = append(reindex, id)
		}
	}
	return gone, reindex, rows.Err()
}

// deleteSessionChunks removes a session's chunks, their vectors and their terms.
func deleteSessionChunks(delVectors, delTerms, delChunks *sql.Stmt, sessionID string) error {
	if _, err := delVectors.Exec(sessionID); err != nil {
		return fmt.Errorf("delete chunk vectors %s: %w", sessionID, err)
	}
	if _, err := delTerms.Exec(sessionID); err != nil {
		return fmt.Errorf("delete chunk terms %s: %w", sessionID, err)
	}
	if _, err := delChunks.Exec(sessionID); err != nil {
		return fmt.Errorf("delete chunks %s: %w", sessionID, err)
	}
	return nil
}

// insertSessionChunks stores a session's chunks and their embeddings. Each
// chunk's rowid is the key of its vector and terms.
func insertSessionChunks(insChunks, insVectors, insTerms *sql.Stmt, sessionID string, r collectedSession) error {
	for n, text := range r.chunks {
		res, err := insChunks.Exec(sessionID, n, text)
		if err != nil {
			return fmt.Errorf("insert chunk %d of %s: %w", n, sessionID, err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return fmt.Errorf("chunk id %d of %s: %w", n, sessionID, err)
		}
		if n < len(r.vectors) {
			if _, err := insVectors.Exec(id, vectorBlob(r.vectors[n])); err != nil {
				return fmt.Errorf("insert chunk vector %d of %s: %w", n, sessionID, err)
			}
		}
		if n >= len(r.terms) {
			continue
		}
		for _, t := range r.terms[n] {
			if _, err := insTerms.Exec(t.Term, id, t.Weight); err != nil {
				return fmt.Errorf("insert chunk term %d of %s: %w", n, sessionID, err)
			}
		}
	}
	return nil
}

// fillKinds gives their kind to the sessions that were stored before kinds
// existed: those with a parent and no kind. Only the column is written, so the
// text, chunks, vectors and terms of the session stay as they are. The lookup
// reads the parent, so it also works for a child that crush deleted since.
func (i *Index) fillKinds(src *crushdb.DB) error {
	rows, err := i.conn.Query(`SELECT id, parent_session_id FROM sessions WHERE kind = '' AND parent_session_id <> ''`)
	if err != nil {
		return fmt.Errorf("find sessions without a kind: %w", err)
	}
	var pending []crushdb.Session
	for rows.Next() {
		var s crushdb.Session
		if err := rows.Scan(&s.ID, &s.ParentSessionID); err != nil {
			rows.Close()
			return fmt.Errorf("scan session without a kind: %w", err)
		}
		pending = append(pending, s)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, s := range pending {
		kind, err := i.sessionKind(src, s)
		if err != nil {
			return err
		}
		if _, err := i.conn.Exec(`UPDATE sessions SET kind = ? WHERE id = ?`, kind, s.ID); err != nil {
			return fmt.Errorf("set kind of %s: %w", s.ID, err)
		}
	}
	return nil
}

// sessionKind says what started a session. A session that the user started has
// no kind. One that a tool call in another session started is a subagent, and
// an agentic fetch when that tool call was agentic_fetch. crush builds the id
// of such a session from a message id, "$$" and the id of the tool call, so
// the tool call is found in the parent session by that id. The title cannot
// tell the two apart: crush gives a fetch session a title of its own and
// renames it later.
func (i *Index) sessionKind(src *crushdb.DB, s crushdb.Session) (string, error) {
	if s.ParentSessionID == "" {
		return "", nil
	}
	_, callID, found := strings.Cut(s.ID, "$$")
	if !found {
		return KindSubagent, nil
	}
	name, err := src.ToolCallName(s.ParentSessionID, callID)
	if err != nil {
		return "", fmt.Errorf("tool call of %s: %w", s.ID, err)
	}
	if name == KindAgenticFetch {
		return KindAgenticFetch, nil
	}
	return KindSubagent, nil
}

// collectSession assembles the FTS document for a session: the searchable
// text of each message, newline-joined written file paths, and read file paths.
// Written paths come from both the authoritative files table and tool-call
// touches; read paths come from read_files plus binary attachments and view
// tool calls.
func (i *Index) collectSession(src *crushdb.DB, sessionID string) (texts []string, writtenFiles, readFiles string, err error) {
	messages, err := src.Messages(sessionID)
	if err != nil {
		return nil, "", "", err
	}

	writeSet := map[string]struct{}{}
	readSet := map[string]struct{}{}

	// Prefer the files table (authoritative) for written paths.
	wp, err := src.FilePaths(sessionID, true)
	if err != nil {
		return nil, "", "", err
	}
	for _, p := range wp {
		writeSet[normalizePath(p)] = struct{}{}
	}
	// And read_files for read paths.
	rp, err := src.FilePaths(sessionID, false)
	if err != nil {
		return nil, "", "", err
	}
	for _, p := range rp {
		readSet[normalizePath(p)] = struct{}{}
	}

	for _, m := range messages {
		txt, touches := crushdb.PartsExtract(m.Parts)
		if txt != "" {
			texts = append(texts, txt)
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
	return texts, writtenFiles, readFiles, nil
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
	sort.Strings(paths)
	return strings.Join(paths, "\n")
}
