package index

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"afterglow/internal/crushdb"
	"afterglow/internal/models"
)

// testSource is one session of a test crush.db. Each text becomes one message.
type testSource struct {
	id        string
	texts     []string
	updatedAt int64
}

// writeTestSource builds a small database with the tables of a crush.db and
// returns a writable handle to it.
func writeTestSource(t *testing.T, path string, sessions []testSource) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, s := range []string{
		`CREATE TABLE sessions (id TEXT PRIMARY KEY, parent_session_id TEXT, title TEXT NOT NULL,
			message_count INTEGER, prompt_tokens INTEGER, completion_tokens INTEGER, cost REAL,
			created_at INTEGER, updated_at INTEGER)`,
		`CREATE TABLE messages (id TEXT PRIMARY KEY, session_id TEXT NOT NULL, role TEXT NOT NULL,
			parts TEXT NOT NULL, model TEXT, created_at INTEGER, finished_at INTEGER)`,
		`CREATE TABLE files (session_id TEXT NOT NULL, path TEXT)`,
		`CREATE TABLE read_files (session_id TEXT NOT NULL, path TEXT)`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("create test source: %v", err)
		}
	}
	for _, s := range sessions {
		if _, err := db.Exec(`INSERT INTO sessions VALUES (?, '', ?, ?, 0, 0, 0, 1, ?)`,
			s.id, "title of "+s.id, len(s.texts), s.updatedAt); err != nil {
			t.Fatal(err)
		}
		for n, text := range s.texts {
			parts, _ := json.Marshal([]map[string]any{{"type": "text", "data": map[string]string{"text": text}}})
			if _, err := db.Exec(`INSERT INTO messages VALUES (?,?,?,?,NULL,1,NULL)`,
				s.id+"-"+string(rune('a'+n)), s.id, "user", string(parts)); err != nil {
				t.Fatal(err)
			}
		}
	}
	return db
}

func openTestIndex(t *testing.T) *Index {
	t.Helper()
	idx, err := Open(filepath.Join(t.TempDir(), "test.afterglow.idx"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { idx.Close() })
	return idx
}

// openTestCrushDB writes a test source and opens it read-only. The second
// result is a writable handle to the same file.
func openTestCrushDB(t *testing.T, sessions ...testSource) (*crushdb.DB, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "crush.db")
	raw := writeTestSource(t, path, sessions)
	src, err := crushdb.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { src.Close() })
	return src, raw
}

// fakeEmbed makes a one-hot vector from the first word and one term per word.
// It stands in for the real models, which tests cannot load.
func fakeEmbed(texts []string) ([][]float32, [][]models.SparseTerm, error) {
	vectors := make([][]float32, len(texts))
	terms := make([][]models.SparseTerm, len(texts))
	for i, text := range texts {
		vectors[i] = fakeVector(firstWord(text))
		terms[i] = fakeTerms(text)
	}
	return vectors, terms, nil
}

// fakeQuery encodes a query the way fakeEmbed encodes a chunk.
func fakeQuery(text string) ([]float32, []models.SparseTerm, error) {
	return fakeVector(firstWord(text)), fakeTerms(text), nil
}

func fakeEmbedder() *Embedder { return &Embedder{embed: fakeEmbed, query: fakeQuery} }

func fakeVector(word string) []float32 {
	v := make([]float32, embeddingDim)
	v[wordHash(word)%embeddingDim] = 1
	return v
}

// fakeTerms lists the distinct words of text, in order of first appearance.
func fakeTerms(text string) []models.SparseTerm {
	seen := map[uint32]bool{}
	var out []models.SparseTerm
	for _, w := range strings.Fields(text) {
		h := uint32(wordHash(w) % 30000)
		if !seen[h] {
			seen[h] = true
			out = append(out, models.SparseTerm{Term: h, Weight: 1})
		}
	}
	return out
}

func wordHash(s string) uint32 {
	var h uint32 = 5381
	for _, r := range s {
		h = h*33 + uint32(r)
	}
	return h
}

func firstWord(text string) string {
	if i := strings.IndexAny(text, " \t\n"); i >= 0 {
		return text[:i]
	}
	return text
}

func countRows(t *testing.T, idx *Index, table string) int64 {
	t.Helper()
	var n int64
	// The table name comes from the test, not from a user.
	if err := idx.conn.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func sessionChunkIDs(t *testing.T, idx *Index, sessionID string) []int64 {
	t.Helper()
	rows, err := idx.conn.Query(`SELECT rowid FROM chunks WHERE session_id = ? ORDER BY ordinal`, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

func chunkText(t *testing.T, idx *Index, sessionID string) []string {
	t.Helper()
	rows, err := idx.conn.Query(`SELECT text FROM chunks WHERE session_id = ? ORDER BY ordinal`, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			t.Fatal(err)
		}
		out = append(out, text)
	}
	return out
}

func storedVector(t *testing.T, idx *Index, chunkID int64) []float32 {
	t.Helper()
	var b []byte
	if err := idx.conn.QueryRow(`SELECT embedding FROM chunk_vectors WHERE rowid = ?`, chunkID).Scan(&b); err != nil {
		t.Fatalf("read vector %d: %v", chunkID, err)
	}
	if len(b) != 4*embeddingDim {
		t.Fatalf("stored vector has %d bytes, want %d", len(b), 4*embeddingDim)
	}
	v := make([]float32, embeddingDim)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return v
}

func TestBuildStoresChunks(t *testing.T) {
	src, _ := openTestCrushDB(t,
		testSource{id: "s1", texts: []string{"alpha beta", "gamma"}, updatedAt: 3},
		testSource{id: "s2", texts: []string{"delta"}, updatedAt: 2},
		testSource{id: "s3", updatedAt: 1},
	)
	idx := openTestIndex(t)
	idx.SetEmbedder(fakeEmbedder())
	if n, err := idx.Build(context.Background(), src); err != nil || n != 3 {
		t.Fatalf("build indexed %d sessions, err %v; want 3, nil", n, err)
	}
	if n, err := idx.Stats(); err != nil || n != 3 {
		t.Fatalf("stats %d, %v; want 3, nil", n, err)
	}

	// Chunks are stored with their session, and a session without text has none.
	if got := chunkText(t, idx, "s1"); len(got) != 1 || got[0] != "alpha beta\ngamma" {
		t.Errorf("chunks of s1 are %q, want one chunk holding both messages", got)
	}
	if got := chunkText(t, idx, "s3"); len(got) != 0 {
		t.Errorf("session s3 has chunks %q, want none", got)
	}

	// Vectors round-trip through the vec0 table.
	s1 := sessionChunkIDs(t, idx, "s1")[0]
	want := fakeVector("alpha")
	got := storedVector(t, idx, s1)
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("stored vector differs from the one that was written at %d", i)
		}
	}
	hits, err := idx.NearestChunks(want, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 || hits[0].ChunkID != s1 || hits[0].SessionID != "s1" {
		t.Fatalf("nearest hits %+v, want chunk %d of s1 first", hits, s1)
	}
	if d := math.Abs(hits[0].Score - 1); d > 1e-5 {
		t.Errorf("similarity of a vector with itself is %v, want 1", hits[0].Score)
	}

	// Terms round-trip.
	rows, err := idx.conn.Query(`SELECT term, weight FROM chunk_terms WHERE chunk = ? ORDER BY term`, s1)
	if err != nil {
		t.Fatal(err)
	}
	var stored []models.SparseTerm
	for rows.Next() {
		var term models.SparseTerm
		if err := rows.Scan(&term.Term, &term.Weight); err != nil {
			t.Fatal(err)
		}
		stored = append(stored, term)
	}
	rows.Close()
	for _, wt := range fakeTerms("alpha beta\ngamma") {
		found := false
		for _, gt := range stored {
			found = found || (gt.Term == wt.Term && gt.Weight == wt.Weight)
		}
		if !found {
			t.Errorf("term %v of chunk %d was not stored", wt, s1)
		}
	}

	hits, err = idx.ChunksByTerms(fakeTerms("gamma"), 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].ChunkID != s1 || hits[0].SessionID != "s1" || hits[0].Score != 1 {
		t.Errorf("hits for one term %+v, want chunk %d of s1 with score 1", hits, s1)
	}
	hits, err = idx.ChunksByTerms(fakeTerms("alpha gamma"), 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Score != 2 {
		t.Errorf("hits for two terms %+v, want score 2", hits)
	}
	if hits, err := idx.ChunksByTerms(fakeTerms("nothing here"), 5); err != nil || len(hits) != 0 {
		t.Errorf("hits for unknown terms %+v, %v; want none", hits, err)
	}
}

func TestBuildReplacesChunks(t *testing.T) {
	src, raw := openTestCrushDB(t,
		testSource{id: "s1", texts: []string{"alpha beta", "gamma"}, updatedAt: 3},
		testSource{id: "s2", texts: []string{"delta"}, updatedAt: 2},
	)
	idx := openTestIndex(t)
	idx.SetEmbedder(fakeEmbedder())
	if _, err := idx.Build(context.Background(), src); err != nil {
		t.Fatal(err)
	}

	// Only s2 changed. Its old chunks, vectors and terms must be replaced.
	if _, err := raw.Exec(`UPDATE messages SET parts = ? WHERE session_id = 's2'`,
		`[{"type":"text","data":{"text":"epsilon"}}]`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`UPDATE sessions SET updated_at = 4 WHERE id = 's2'`); err != nil {
		t.Fatal(err)
	}
	if n, err := idx.Build(context.Background(), src); err != nil || n != 1 {
		t.Fatalf("second build indexed %d sessions, err %v; want 1, nil", n, err)
	}
	if n, err := idx.Stats(); err != nil || n != 2 {
		t.Errorf("stats %d, %v; want 2, nil", n, err)
	}
	wantTerms := int64(len(fakeTerms("alpha beta\ngamma")) + len(fakeTerms("epsilon")))
	for table, want := range map[string]int64{"chunks": 2, "chunk_vectors": 2, "chunk_terms": wantTerms} {
		if got := countRows(t, idx, table); got != want {
			t.Errorf("%s has %d rows after re-indexing, want %d", table, got, want)
		}
	}
	if got := chunkText(t, idx, "s2"); len(got) != 1 || got[0] != "epsilon" {
		t.Errorf("chunks of s2 are %q, want the new text", got)
	}
	if hits, err := idx.ChunksByTerms(fakeTerms("delta"), 5); err != nil || len(hits) != 0 {
		t.Errorf("hits for a term of the old text: %+v, %v; want none", hits, err)
	}

	// Nothing changed, so nothing is re-indexed.
	if n, err := idx.Build(context.Background(), src); err != nil || n != 0 {
		t.Errorf("third build indexed %d sessions, err %v; want 0, nil", n, err)
	}
}

func TestBuildWithoutEmbedder(t *testing.T) {
	src, _ := openTestCrushDB(t,
		testSource{id: "s1", texts: []string{"alpha beta", "gamma"}, updatedAt: 3},
		testSource{id: "s2", texts: []string{"delta"}, updatedAt: 2},
	)
	idx := openTestIndex(t)
	if n, err := idx.Build(context.Background(), src); err != nil || n != 2 {
		t.Fatalf("build indexed %d sessions, err %v; want 2, nil", n, err)
	}
	for _, table := range []string{"chunks", "chunk_vectors", "chunk_terms"} {
		if got := countRows(t, idx, table); got != 0 {
			t.Errorf("%s has %d rows in a keyword-only index, want 0", table, got)
		}
	}
	if res, err := idx.Search("gamma", 10); err != nil || len(res) != 1 || res[0].SessionID != "s1" {
		t.Errorf("search for gamma: %+v, %v; want session s1", res, err)
	}

	// A later build with an embedder indexes every session again, because the
	// index has not completed a build with one yet.
	idx.SetEmbedder(fakeEmbedder())
	if n, err := idx.Build(context.Background(), src); err != nil || n != 2 {
		t.Fatalf("second build indexed %d sessions, err %v; want 2, nil", n, err)
	}
	if got := countRows(t, idx, "chunk_vectors"); got != 2 {
		t.Errorf("%d vectors after the second build, want 2", got)
	}
}

func TestBuildRemovesChunksOfSessionWithoutText(t *testing.T) {
	src, raw := openTestCrushDB(t, testSource{id: "s1", texts: []string{"alpha"}, updatedAt: 3})
	idx := openTestIndex(t)
	idx.SetEmbedder(fakeEmbedder())
	if _, err := idx.Build(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, idx, "chunks"); got != 1 {
		t.Fatalf("%d chunks, want 1", got)
	}
	if _, err := raw.Exec(`DELETE FROM messages WHERE session_id = 's1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`UPDATE sessions SET updated_at = 5 WHERE id = 's1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Build(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"chunks", "chunk_vectors", "chunk_terms"} {
		if got := countRows(t, idx, table); got != 0 {
			t.Errorf("%s has %d rows for a session without text, want 0", table, got)
		}
	}
}

func TestBuildCancels(t *testing.T) {
	src, _ := openTestCrushDB(t,
		testSource{id: "s1", texts: []string{"alpha"}, updatedAt: 3},
		testSource{id: "s2", texts: []string{"delta"}, updatedAt: 2},
	)
	idx := openTestIndex(t)
	idx.SetEmbedder(fakeEmbedder())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// A build that is cancelled before it starts stores nothing.
	if n, err := idx.Build(ctx, src); err != nil || n != 0 {
		t.Fatalf("cancelled build indexed %d sessions, err %v; want 0, nil", n, err)
	}
	for _, table := range []string{"sessions", "chunks", "chunk_vectors", "chunk_terms"} {
		if got := countRows(t, idx, table); got != 0 {
			t.Errorf("%s has %d rows after a cancelled build, want 0", table, got)
		}
	}
}

func TestOpenMigratesOldSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.afterglow.idx")
	old := writeTestSource(t, path, nil)
	if _, err := old.Exec(`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`INSERT INTO meta VALUES ('schema_version', '3')`); err != nil {
		t.Fatal(err)
	}
	old.Close()
	idx, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	var version string
	if err := idx.conn.QueryRow(`SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&version); err != nil || version != fmt.Sprint(schemaVersion) {
		t.Errorf("stored schema version %q, %v; want %d", version, err, schemaVersion)
	}
}

func TestBuildKeepsDeletedSessionsOutOfTheWay(t *testing.T) {
	src, raw := openTestCrushDB(t,
		testSource{id: "s1", texts: []string{"alpha"}, updatedAt: 1},
		testSource{id: "s2", texts: []string{"beta"}, updatedAt: 2},
		testSource{id: "s3", texts: []string{"gamma"}, updatedAt: 3},
	)
	idx := openTestIndex(t)
	if _, err := idx.Build(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	// crush deletes s2.
	if _, err := raw.Exec(`DELETE FROM sessions WHERE id = 's2'`); err != nil {
		t.Fatal(err)
	}
	if n, err := idx.Build(context.Background(), src); err != nil || n != 0 {
		t.Fatalf("build after a delete indexed %d sessions, err %v; want 0, nil", n, err)
	}

	// Deleted sessions are left out of the list and the searches, and of the
	// conversation count.
	if n, err := idx.Stats(); err != nil || n != 2 {
		t.Errorf("stats %d, %v; want 2, nil", n, err)
	}
	if res, err := idx.ListSessions(false, 10); err != nil || len(res) != 2 {
		t.Errorf("list has %+v, %v; want two sessions", res, err)
	}
	if res, err := idx.Search("beta", 10); err != nil || len(res) != 0 {
		t.Errorf("search for beta: %+v, %v; want no results", res, err)
	}

	// The numbering keeps the deleted session, so no number changes.
	oldest, err := idx.ListSessions(true, 10)
	if err != nil || len(oldest) != 3 || oldest[1].SessionID != "s2" {
		t.Errorf("oldest list is %+v, %v; want s1, s2, s3", oldest, err)
	}

	// With deleted sessions shown they take part again, marked as deleted.
	idx.SetShowDeleted(true)
	if n, err := idx.Stats(); err != nil || n != 3 {
		t.Errorf("stats with deleted shown %d, %v; want 3, nil", n, err)
	}
	res, err := idx.Search("beta", 10)
	if err != nil || len(res) != 1 || !res[0].Deleted || res[0].Title != "title of s2" {
		t.Errorf("search for beta with deleted shown: %+v, %v; want s2, marked deleted", res, err)
	}
	if res, err := idx.ListSessions(false, 10); err != nil || len(res) != 3 {
		t.Errorf("list with deleted shown is %+v, %v; want three sessions", res, err)
	}
	listed, _ := idx.ListSessions(false, 10)
	for _, r := range listed {
		if r.SessionID == "s2" && !r.Deleted {
			t.Errorf("the list shows s2 as not deleted; want it marked deleted")
		}
	}

	// A session that is back is indexed again and no longer deleted.
	idx.SetShowDeleted(false)
	if _, err := raw.Exec(`INSERT INTO sessions VALUES ('s2', '', 'title of s2', 1, 0, 0, 0, 1, 2)`); err != nil {
		t.Fatal(err)
	}
	if n, err := idx.Build(context.Background(), src); err != nil || n != 1 {
		t.Fatalf("build after the session is back indexed %d sessions, err %v; want 1, nil", n, err)
	}
	if res, err := idx.Search("beta", 10); err != nil || len(res) != 1 || res[0].Deleted {
		t.Errorf("search for beta after it came back: %+v, %v; want s2, not deleted", res, err)
	}
}

func TestBuildIndexesRenamedSession(t *testing.T) {
	src, raw := openTestCrushDB(t, testSource{id: "s1", texts: []string{"alpha"}, updatedAt: 1})
	idx := openTestIndex(t)
	if _, err := idx.Build(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	// crush renames without touching updated_at.
	if _, err := raw.Exec(`UPDATE sessions SET title = 'renamed' WHERE id = 's1'`); err != nil {
		t.Fatal(err)
	}
	if n, err := idx.Build(context.Background(), src); err != nil || n != 1 {
		t.Fatalf("build after a rename indexed %d sessions, err %v; want 1, nil", n, err)
	}
	for _, query := range []string{"renamed", "alpha"} {
		res, err := idx.Search(query, 10)
		if err != nil || len(res) != 1 || res[0].Title != "renamed" {
			t.Errorf("search for %s: %+v, %v; want one result titled renamed", query, res, err)
		}
	}
	// Nothing else changed, so the next build has nothing to do.
	if n, err := idx.Build(context.Background(), src); err != nil || n != 0 {
		t.Errorf("build after the rename indexed %d sessions, err %v; want 0, nil", n, err)
	}
}

// The build is cancelled from inside the embedder, after its first call, so
// it stops while sessions are still waiting.
func TestBuildStoppedKeepsWhatItCollected(t *testing.T) {
	sessions := make([]testSource, 40)
	for n := range sessions {
		sessions[n] = testSource{id: fmt.Sprintf("s%02d", n), texts: []string{"alpha"}, updatedAt: int64(n + 1)}
	}
	src, raw := openTestCrushDB(t, sessions...)
	idx := openTestIndex(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var first sync.Once
	idx.SetEmbedder(&Embedder{
		embed: func(texts []string) ([][]float32, [][]models.SparseTerm, error) {
			first.Do(cancel)
			return fakeEmbed(texts)
		},
		query: fakeQuery,
	})
	if _, err := idx.Build(ctx, src); err != nil {
		t.Fatalf("a stopped build returned %v; want no error", err)
	}

	// Some sessions were indexed and the rest were not.
	indexed := countRows(t, idx, "sessions")
	if indexed == 0 || indexed == int64(len(sessions)) {
		t.Fatalf("a stopped build indexed %d of %d sessions; want some of them", indexed, len(sessions))
	}
	// Every session up to the point the build reached is stored, those of the
	// last second included.
	since, err := idx.LastIndexedAt()
	if err != nil {
		t.Fatal(err)
	}
	var stored int64
	if err := idx.conn.QueryRow(`SELECT count(*) FROM sessions WHERE updated_at <= ?`, since).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	var reached int64
	if err := raw.QueryRow(`SELECT count(*) FROM sessions WHERE updated_at <= ?`, since).Scan(&reached); err != nil {
		t.Fatal(err)
	}
	if stored != reached {
		t.Errorf("%d of the %d sessions up to %d are stored; want all of them", stored, reached, since)
	}
	// The sessions the next build picks up are exactly the missing ones.
	picked, err := src.SessionsChangedSince(since)
	if err != nil {
		t.Fatal(err)
	}
	var unindexed int64
	if err := idx.conn.QueryRow(`SELECT count(*) FROM sessions WHERE updated_at > ?`, since).Scan(&unindexed); err != nil {
		t.Fatal(err)
	}
	missing := len(sessions) - int(indexed)
	if len(picked) != missing || unindexed != 0 {
		t.Errorf("the next build picks up %d sessions, %d are not stored; want %d", len(picked), int64(len(sessions))-indexed-unindexed, missing)
	}
	// Finishing the work stores everything.
	idx.SetEmbedder(fakeEmbedder())
	if _, err := idx.Build(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	if n, err := idx.Stats(); err != nil || n != int64(len(sessions)) {
		t.Errorf("stats %d, %v after the second build; want %d, nil", n, err, len(sessions))
	}
}

func TestNewEmbedderRejectsMissingModels(t *testing.T) {
	if _, err := NewEmbedder(nil, nil); err == nil {
		t.Error("an embedder without models was accepted")
	}
}

func TestVectorBlobIsLittleEndian(t *testing.T) {
	got := vectorBlob([]float32{1, -2})
	want := []byte{0, 0, 128, 63, 0, 0, 0, 192}
	if string(got) != string(want) {
		t.Errorf("vectorBlob gave % x, want % x", got, want)
	}
}

func TestSearchBodySnippetFromLongBody(t *testing.T) {
	// Each filler is about 2,900 characters, so the body is far longer than a
	// window and the only needle is in its middle message.
	filler := strings.Repeat("intro paragraph lorem ipsum ", 100)
	src, _ := openTestCrushDB(t, testSource{id: "s1", updatedAt: 3, texts: []string{
		filler,
		"We keep the needle in the third message of this session.",
		filler,
	}})
	idx := openTestIndex(t)
	if _, err := idx.Build(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	res, err := idx.Search("needle", 10)
	if err != nil || len(res) != 1 {
		t.Fatalf("search for needle: %+v, %v", res, err)
	}
	want := "…We keep the «needle» in the third message of this session.…"
	if got := res[0].BodySnippet; got != want {
		t.Errorf("body snippet is %q, want %q", got, want)
	}
}
