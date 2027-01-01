package index

import (
	"fmt"
	"sort"
	"strings"
	"unicode"
)

// rrfConstant is the k of Reciprocal Rank Fusion.
const rrfConstant = 60

// chunkSnippetRunes is how much of a chunk is shown as the snippet of a
// conversation that the keyword search did not find.
const chunkSnippetRunes = 400

// legLimit is the number of chunks each semantic leg looks at: three times
// the number of results, but at least 100 and at most 300. Several chunks of
// one conversation can be close to the query, so looking further finds more
// conversations.
func legLimit(limit int) int {
	n := limit * 3
	if n < 100 {
		n = 100
	}
	if n > 300 {
		n = 300
	}
	return n
}

// SearchBlended answers a query with keyword search, dense vectors and sparse
// terms ranked together. Without an embedder or without stored chunks it
// is exactly Search.
//
// Each leg gives a ranked list of sessions. The lists are merged with
// Reciprocal Rank Fusion (see fuseRanks). A session that only the semantic
// legs found gets the text of its best chunk as its snippet and a keyword
// score of 0.
func (i *Index) SearchBlended(query string, limit int) ([]Result, error) {
	keyword, err := i.Search(query, limit)
	if err != nil || i.embedder == nil || !i.HasChunks() || BuildMatchExpr(query) == "" {
		return keyword, err
	}
	vec, terms, err := i.embedder.EmbedQuery(query)
	if err != nil {
		return nil, err
	}
	denseHits, err := i.NearestChunks(vec, legLimit(limit))
	if err != nil {
		return nil, err
	}
	sparseHits, err := i.ChunksByTerms(terms, legLimit(limit))
	if err != nil {
		return nil, err
	}
	denseOf, dense := collapseLeg(denseHits)
	sparseOf, sparse := collapseLeg(sparseHits)
	fused := fuseRanks([][]string{resultIDs(keyword), dense, sparse})

	keywordOf := make(map[string]int, len(keyword))
	for n, r := range keyword {
		keywordOf[r.SessionID] = n
	}
	out := make([]Result, 0, len(fused))
	var newIDs []string
	for _, f := range fused {
		r := Result{SessionID: f.SessionID, FusedScore: f.Score}
		d, hasD := denseOf[f.SessionID]
		if hasD {
			r.DenseScore, r.ChunkID, r.BodySnippet = d.score, d.chunkID, chunkSnippet(d.text)
		}
		if s, hasS := sparseOf[f.SessionID]; hasS {
			r.SparseScore = s.score
			if !hasD {
				r.ChunkID, r.BodySnippet = s.chunkID, chunkSnippet(s.text)
			}
		}
		if n, ok := keywordOf[f.SessionID]; ok {
			r.Title = keyword[n].Title
			r.Score = keyword[n].Score
			r.MessageCount = keyword[n].MessageCount
			r.CreatedAt = keyword[n].CreatedAt
			r.UpdatedAt = keyword[n].UpdatedAt
			r.TitleSnippet = keyword[n].TitleSnippet
			r.BodySnippet = keyword[n].BodySnippet
			r.WrittenFilesSnippet = keyword[n].WrittenFilesSnippet
			r.ReadFilesSnippet = keyword[n].ReadFilesSnippet
			r.Deleted = keyword[n].Deleted
			r.Kind = keyword[n].Kind
		} else {
			newIDs = append(newIDs, f.SessionID)
		}
		out = append(out, r)
	}
	if len(newIDs) > 0 {
		rows, err := i.sessionRows(newIDs)
		if err != nil {
			return nil, err
		}
		for n := range out {
			if m, ok := rows[out[n].SessionID]; ok {
				out[n].Title = m.Title
				out[n].MessageCount = m.MessageCount
				out[n].CreatedAt = m.CreatedAt
				out[n].UpdatedAt = m.UpdatedAt
				out[n].Deleted = m.Deleted
				out[n].Kind = m.Kind
			}
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// fusedHit is a session with its fused score.
type fusedHit struct {
	SessionID string
	Score     float64
}

// fuseRanks merges ranked lists of session ids into one ranked list, best
// first. A session scores 1/(rrfConstant + rank) in every list it is in,
// with rank counted from 1. Equal scores are ordered by the rank in the
// first list (a session missing there comes last) and then by id, so the
// result does not depend on map order.
func fuseRanks(lists [][]string) []fusedHit {
	type entry struct {
		ranks []int
		score float64
	}
	entries := map[string]*entry{}
	for li, list := range lists {
		for rank, id := range list {
			e := entries[id]
			if e == nil {
				e = &entry{ranks: make([]int, len(lists))}
				for n := range e.ranks {
					e.ranks[n] = -1
				}
				entries[id] = e
			}
			e.ranks[li] = rank
		}
	}
	// The terms of each entry are summed in order of size, so that entries
	// with the same terms get exactly the same float and compare as tied.
	type ranked struct {
		hit         fusedHit
		keywordRank int
	}
	out := make([]ranked, 0, len(entries))
	for id, e := range entries {
		terms := make([]float64, 0, len(lists))
		for _, r := range e.ranks {
			if r >= 0 {
				terms = append(terms, 1/float64(rrfConstant+r+1))
			}
		}
		sort.Float64s(terms)
		score := 0.0
		for _, t := range terms {
			score += t
		}
		keywordRank := int(^uint(0) >> 1)
		if len(e.ranks) > 0 && e.ranks[0] >= 0 {
			keywordRank = e.ranks[0]
		}
		out = append(out, ranked{fusedHit{id, score}, keywordRank})
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].hit.Score != out[b].hit.Score {
			return out[a].hit.Score > out[b].hit.Score
		}
		if out[a].keywordRank != out[b].keywordRank {
			return out[a].keywordRank < out[b].keywordRank
		}
		return out[a].hit.SessionID < out[b].hit.SessionID
	})
	hits := make([]fusedHit, len(out))
	for n := range out {
		hits[n] = out[n].hit
	}
	return hits
}

// sessionHit is a session's best chunk in one semantic leg.
type sessionHit struct {
	score   float64
	chunkID int64
	text    string
}

// collapseLeg keeps the best chunk of each session and lists the sessions in
// the order of those best scores. Hits arrive best first.
func collapseLeg(hits []ChunkHit) (map[string]sessionHit, []string) {
	best := map[string]sessionHit{}
	var order []string
	for _, h := range hits {
		if _, seen := best[h.SessionID]; !seen {
			best[h.SessionID] = sessionHit{score: h.Score, chunkID: h.ChunkID, text: h.Text}
			order = append(order, h.SessionID)
		}
	}
	return best, order
}

func resultIDs(results []Result) []string {
	ids := make([]string, len(results))
	for n, r := range results {
		ids[n] = r.SessionID
	}
	return ids
}

// sessionRows loads the session table rows of ids.
func (i *Index) sessionRows(ids []string) (map[string]Result, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	q := `SELECT id, COALESCE(title,''), COALESCE(message_count,0), COALESCE(created_at,0), COALESCE(updated_at,0), deleted, kind
		FROM sessions WHERE id IN (` + strings.Repeat("?,", len(ids)-1) + `?)`
	args := make([]any, len(ids))
	for n, id := range ids {
		args[n] = id
	}
	rows, err := i.conn.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("load sessions: %w", err)
	}
	defer rows.Close()
	out := map[string]Result{}
	for rows.Next() {
		var r Result
		if err := rows.Scan(&r.SessionID, &r.Title, &r.MessageCount, &r.CreatedAt, &r.UpdatedAt, &r.Deleted, &r.Kind); err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}
		out[r.SessionID] = r
	}
	return out, rows.Err()
}

// chunkSnippet makes a chunk readable on one line and bounds its length.
func chunkSnippet(text string) string {
	var b strings.Builder
	pendingSpace := false
	n := 0
	for _, r := range text {
		if unicode.IsSpace(r) {
			pendingSpace = true
			continue
		}
		if n >= chunkSnippetRunes {
			break
		}
		if pendingSpace {
			b.WriteByte(' ')
			n++
		}
		b.WriteRune(r)
		n++
		pendingSpace = false
	}
	return b.String()
}
