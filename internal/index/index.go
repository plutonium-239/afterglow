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
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"sync"

	"afterglow/internal/crushdb"
	"afterglow/internal/models"

	_ "modernc.org/sqlite"
	_ "modernc.org/sqlite/vec"
)

// Column weights passed to bm25(). Order matches the conversations FTS5 schema
// below: session_id(0), title, body, written_files, read_files.
var bm25Weights = []float64{0.0, 2.0, 1.0, 4.0, 0.4}

// schemaVersion is bumped whenever the index schema or tokenizer changes. On
// mismatch with an existing index file the whole index is dropped and rebuilt
// from scratch; there is no in-place migration.
const schemaVersion = 4

// embeddingDim is the width of the vectors stored in chunk_vectors. It is
// fixed in the schema, so NewEmbedder rejects a dense model with another width.
const embeddingDim = 256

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
CREATE TABLE IF NOT EXISTS chunks (
	rowid      INTEGER PRIMARY KEY,
	session_id TEXT NOT NULL,
	ordinal    INTEGER NOT NULL,
	text       TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS chunks_by_session ON chunks(session_id);
CREATE VIRTUAL TABLE IF NOT EXISTS chunk_vectors USING vec0(
	embedding float[256] distance_metric=cosine
);
CREATE TABLE IF NOT EXISTS chunk_terms (
	term   INTEGER NOT NULL,
	chunk  INTEGER NOT NULL,
	weight REAL NOT NULL,
	PRIMARY KEY(term, chunk)
) WITHOUT ROWID;
`

// Index owns the sidecar index database.
type Index struct {
	path     string
	conn     *sql.DB
	embedder *Embedder // nil until SetEmbedder; keyword-only indexing when nil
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
	// Order matters: drop the virtual tables and the tables that reference
	// chunk rowids first. IF EXISTS keeps this a no-op on a fresh file.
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

// embeddedFlagSet reports whether the last complete build ran with an
// embedder. The flag is written when such a build commits; one that fails or
// is cancelled leaves it as it was, so the next build starts over in full.
// NeedsEncoding reports whether the next Build will index every session again
// because this index has never completed a build with an embedder. It is
// false without an embedder.
func (i *Index) NeedsEncoding() bool { return i.embedder != nil && !i.embeddedFlagSet() }

func (i *Index) embeddedFlagSet() bool {
	var v sql.NullString
	_ = i.conn.QueryRow(`SELECT value FROM meta WHERE key='embedded'`).Scan(&v)
	return v.Valid && v.String == "1"
}

// Stats reports how many sessions are indexed.
func (i *Index) Stats() (int64, error) {
	var n int64
	err := i.conn.QueryRow(`SELECT count(*) FROM indexed_at`).Scan(&n)
	return n, err
}

// collectedSession is the result of collectSession, produced by a worker and
// consumed by the single-goroutine inserter inside Build's transaction.
type collectedSession struct {
	index   int // position in the sessions slice, for stable ordering
	session crushdb.Session
	body    string // the message texts joined with a newline, the FTS document
	// texts, chunks, vectors and terms are only filled when an embedder is set.
	texts        []string
	chunks       []string
	vectors      [][]float32
	terms        [][]models.SparseTerm
	writtenFiles string
	readFiles    string
	err          error
}

// Build incrementally indexes sessions from src that changed since the last run.
// ctx cancels the build mid-flight; workers check ctx.Done() between sessions.
// Collection (JSON parsing + source DB reads) is parallelized across a worker
// pool; insertion into the FTS index is serialized in a single transaction
// (SQLite writes are serial regardless). Workers feed results through a bounded
// channel so memory is capped even for large rebuilds.
func (i *Index) Build(ctx context.Context, src *crushdb.DB) (int, error) {
	since, err := i.LastIndexedAt()
	if err != nil {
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
	if len(sessions) == 0 {
		return 0, nil
	}

	// Bounded channel: workers block when the inserter falls behind, capping
	// memory at cap × max-tuple-size (a large body string can be ~1MB).
	numWorkers := runtime.NumCPU()
	if numWorkers < 1 {
		numWorkers = 1
	}
	if numWorkers > len(sessions) {
		numWorkers = len(sessions)
	}
	ch := make(chan collectedSession, numWorkers*2)

	// Worker pool: each worker pulls session indices and collects them.
	type job struct{ index int }
	jobs := make(chan job, len(sessions))
	for j := 0; j < len(sessions); j++ {
		jobs <- job{index: j}
	}
	close(jobs)
	var wg sync.WaitGroup
	for w := 0; w < numWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				select {
				case <-ctx.Done():
					return
				default:
				}
				s := sessions[j.index]
				c := collectedSession{index: j.index, session: s}
				c.texts, c.writtenFiles, c.readFiles, c.err = i.collectSession(src, s.ID)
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

	// Collect results keyed by index so insertion is in the same stable order
	// as the sessions slice (deterministic FTS row order, reproducible indexes).
	results := make([]collectedSession, len(sessions))
	newMax := since
	processed := 0
	for r := range ch {
		if r.err != nil {
			// Drain remaining results so workers can exit (their jobs channel
			// is already exhausted and close(ch) is pending from the closer
			// goroutine). The transaction is rolled back via defer.
			go func() {
				for range ch {
				}
			}()
			return r.index, fmt.Errorf("collect %s: %w", r.session.ID, r.err)
		}
		if r.session.UpdatedAt > newMax {
			newMax = r.session.UpdatedAt
		}
		results[r.index] = r
		processed++
	}

	for n, r := range results {
		// Workers that stop on cancellation leave empty slots.
		if r.session.ID == "" {
			continue
		}
		s := r.session
		if _, err := updSession.Exec(s.ID, s.Title, s.ParentSessionID, s.MessageCount,
			s.PromptTokens, s.CompletionTokens, s.Cost, s.CreatedAt, s.UpdatedAt); err != nil {
			return n, fmt.Errorf("upsert session %s: %w", s.ID, err)
		}
		if _, err := delFTS.Exec(s.ID); err != nil {
			return n, fmt.Errorf("delete fts %s: %w", s.ID, err)
		}
		if _, err := insFTS.Exec(s.ID, s.Title, r.body, r.writtenFiles, r.readFiles); err != nil {
			return n, fmt.Errorf("insert fts %s: %w", s.ID, err)
		}
		// The deletes are run even without an embedder, so chunks left by an
		// earlier build with one do not outlive the text they were made from.
		if err := deleteSessionChunks(delVectors, delTerms, delChunks, s.ID); err != nil {
			return n, err
		}
		if err := insertSessionChunks(insChunks, insVectors, insTerms, s.ID, r); err != nil {
			return n, err
		}
		if _, err := updIndexedAt.Exec(s.ID, s.UpdatedAt); err != nil {
			return n, fmt.Errorf("update indexed_at %s: %w", s.ID, err)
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
	wp, err := src.WrittenFilePaths(sessionID)
	if err != nil {
		return nil, "", "", err
	}
	for _, p := range wp {
		writeSet[normalizePath(p)] = struct{}{}
	}
	// And read_files for read paths.
	rp, err := src.ReadFilePaths(sessionID)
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
