package index

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"

	"afterglow/internal/models"
)

// Embedder turns chunk texts into dense vectors and sparse terms. An
// embedder can be used from several goroutines at once.
type Embedder struct {
	dense  *models.DenseModel
	sparse *models.SparseModel
	// embed replaces the models. It is nil except in tests, which cannot load
	// the real model files.
	embed func(texts []string) ([][]float32, [][]models.SparseTerm, error)
	// query does the same for one query text. It is nil except in tests.
	query func(text string) ([]float32, []models.SparseTerm, error)
}

// NewEmbedder wraps a dense model and a sparse model so that Build can index
// chunks. The dense model must produce vectors of embeddingDim.
func NewEmbedder(dense *models.DenseModel, sparse *models.SparseModel) (*Embedder, error) {
	if dense == nil || sparse == nil {
		return nil, errors.New("dense and sparse models are both required")
	}
	if d := dense.Dim(); d != embeddingDim {
		return nil, fmt.Errorf("dense model has %d dimensions but the index stores %d", d, embeddingDim)
	}
	return &Embedder{dense: dense, sparse: sparse}, nil
}

// Embed returns one vector and one term list per text, in order.
func (e *Embedder) Embed(texts []string) (vectors [][]float32, terms [][]models.SparseTerm, err error) {
	if e.embed != nil {
		return e.embed(texts)
	}
	if vectors, err = e.dense.Encode(texts); err != nil {
		return nil, nil, fmt.Errorf("encode dense vectors: %w", err)
	}
	if terms, err = e.sparse.EncodeDocuments(texts); err != nil {
		return nil, nil, fmt.Errorf("encode sparse terms: %w", err)
	}
	return vectors, terms, nil
}

// EmbedQuery encodes the text the user typed, the way the query side of each
// model expects. The dense vector can be matched against stored chunk vectors
// and the terms against the term table.
func (e *Embedder) EmbedQuery(text string) ([]float32, []models.SparseTerm, error) {
	if e.query != nil {
		return e.query(text)
	}
	vectors, err := e.dense.Encode([]string{text})
	if err != nil {
		return nil, nil, fmt.Errorf("encode query vector: %w", err)
	}
	terms, err := e.sparse.EncodeQuery(text)
	if err != nil {
		return nil, nil, fmt.Errorf("encode query terms: %w", err)
	}
	return vectors[0], terms, nil
}

// SetEmbedder makes Build index chunks and their embeddings. Pass nil to index
// keywords only. Call it before Build, never while a build is running.
func (i *Index) SetEmbedder(e *Embedder) {
	i.embedder = e
}

// HasChunks reports whether any chunk embeddings are stored. Without them a
// query can only be answered by keywords.
func (i *Index) HasChunks() bool {
	return i.conn.QueryRow(`SELECT 1 FROM chunks LIMIT 1`).Scan(new(int)) == nil
}

// liveChunks is the JOIN that keeps the chunks of deleted sessions and of
// the kinds the filter leaves out of a query over chunks c, or "" when every
// chunk passes.
func (i *Index) liveChunks() string {
	var keep []string
	if !i.showDeleted {
		keep = append(keep, "s.deleted = 0")
	}
	if t := i.kindFilter.test("s"); t != "" {
		keep = append(keep, t)
	}
	if len(keep) == 0 {
		return ""
	}
	return ` JOIN sessions s ON s.id = c.session_id AND ` + strings.Join(keep, " AND ")
}

// vectorBlob encodes v in the format vec0 reads: little-endian float32 values.
func vectorBlob(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(f))
	}
	return b
}

// ChunkHit is one chunk that is close to a query. Score is the cosine
// similarity for a dense search and the weight sum for a sparse search.
type ChunkHit struct {
	ChunkID   int64
	SessionID string
	Score     float64
	// Text is the chunk's text, to be shown as a snippet.
	Text string
}

// NearestChunks returns the k chunks whose stored vectors are closest to vec,
// best first. Score is the cosine similarity, from -1 to 1.
func (i *Index) NearestChunks(vec []float32, k int) ([]ChunkHit, error) {
	if k <= 0 {
		return nil, nil
	}
	rows, err := i.conn.Query(`
		SELECT c.rowid, c.session_id, 1 - v.distance, c.text
		FROM (
			SELECT rowid, distance FROM chunk_vectors
			WHERE embedding MATCH ? AND k = ?
			ORDER BY distance
		) v
		JOIN chunks c ON c.rowid = v.rowid`+i.liveChunks()+`
		ORDER BY v.distance`, vectorBlob(vec), k)
	if err != nil {
		return nil, fmt.Errorf("nearest chunks: %w", err)
	}
	defer rows.Close()
	var out []ChunkHit
	for rows.Next() {
		var h ChunkHit
		if err := rows.Scan(&h.ChunkID, &h.SessionID, &h.Score, &h.Text); err != nil {
			return nil, fmt.Errorf("scan nearest chunk: %w", err)
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// ChunksByTerms returns the k chunks that best match a query's sparse terms,
// best first. Score is the sum over query terms of the query weight times the
// chunk weight.
func (i *Index) ChunksByTerms(terms []models.SparseTerm, k int) ([]ChunkHit, error) {
	if k <= 0 || len(terms) == 0 {
		return nil, nil
	}
	var query strings.Builder
	var args []any
	for _, t := range terms {
		if t.Weight == 0 {
			continue
		}
		if query.Len() > 0 {
			query.WriteString(" UNION ALL ")
		}
		query.WriteString("SELECT ? AS term, ? AS weight")
		args = append(args, t.Term, t.Weight)
	}
	rows, err := i.conn.Query(`
		SELECT ct.chunk, c.session_id, SUM(ct.weight * q.weight) AS score, c.text
		FROM (`+query.String()+`) q
		JOIN chunk_terms ct ON ct.term = q.term
		JOIN chunks c ON c.rowid = ct.chunk`+i.liveChunks()+`
		GROUP BY ct.chunk, c.session_id
		ORDER BY score DESC
		LIMIT ?`, append(args, k)...)
	if err != nil {
		return nil, fmt.Errorf("chunks by terms: %w", err)
	}
	defer rows.Close()
	var out []ChunkHit
	for rows.Next() {
		var h ChunkHit
		if err := rows.Scan(&h.ChunkID, &h.SessionID, &h.Score, &h.Text); err != nil {
			return nil, fmt.Errorf("scan chunk by terms: %w", err)
		}
		out = append(out, h)
	}
	return out, rows.Err()
}
