//go:build fixtures

package index

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"afterglow/internal/crushdb"
	"afterglow/internal/models"
)

// The sample database and the model files live outside the test's own
// fixtures, so tests that need them skip when they are absent.
const (
	sampleDB          = "../../crush.db"
	comparisonLimit  = 50
	comparisonRuns   = 5
	slowKeywordLimit = 200 * time.Millisecond
)

// comparisonQueries mixes exact code identifiers, short natural-language
// phrases and paraphrases that share no word with the text they look for.
var comparisonQueries = []string{
	// exact code identifiers and paths
	"moorscreen.go",
	"lsp_rename",
	"bubbleScreen",
	"chunk_terms",
	"handleCreateSubmit",
	"generated_question_sessions",
	"showCreateForm",
	// short natural-language phrases
	"spinner animation",
	"fix the login bug",
	"database schema migration",
	"copy session id to clipboard",
	"forgot password handler",
	"loading spinner disabled button",
	// paraphrases that use none of the words of the target text
	"make the loading indicator move",
	"put the conversation hash on the clipboard",
	"search conversations by meaning",
	"the embedded pager drawn inside a pane",
	"create a new database migration",
	"combine box for selecting a value",
	"write the file picker component",
}

// loadRealEmbedder makes the embedder of the real models, or skips.
func loadRealEmbedder(t *testing.T) *Embedder {
	t.Helper()
	dir, err := models.EnsureModels(context.Background())
	if err != nil {
		t.Skipf("model files not available: %v", err)
	}
	loaded, err := models.LoadModels(dir)
	if err != nil {
		t.Skipf("model files could not be loaded: %v", err)
	}
	emb, err := NewEmbedder(loaded.Dense, loaded.Sparse)
	if err != nil {
		t.Fatal(err)
	}
	return emb
}

// openSampleIndex builds a fresh index of the sample database with the real
// models, in a temporary directory.
func openSampleIndex(t *testing.T) (*Index, *crushdb.DB) {
	t.Helper()
	src, err := crushdb.Open(sampleDB)
	if err != nil {
		t.Skipf("sample database not available: %v", err)
	}
	t.Cleanup(func() { src.Close() })
	idx, err := Open(filepath.Join(t.TempDir(), "sample.afterglow.idx"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { idx.Close() })
	idx.SetEmbedder(loadRealEmbedder(t))
	if _, err := idx.Build(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	return idx, src
}

func medianTime(runs int, fn func()) time.Duration {
	var times []time.Duration
	for range runs {
		start := time.Now()
		fn()
		times = append(times, time.Since(start))
	}
	sort.Slice(times, func(a, b int) bool { return times[a] < times[b] })
	return times[len(times)/2]
}

func sessionIDs(results []Result) []string {
	ids := make([]string, len(results))
	for n, r := range results {
		ids[n] = crushdb.ShortID(r.SessionID)
	}
	return ids
}

// TestQueryComparison prints how keyword-only and blended search differ on
// the sample database. It measures and reports; it asserts only that both
// searches work.
func TestQueryComparison(t *testing.T) {
	idx, _ := openSampleIndex(t)
	for _, q := range comparisonQueries {
		var keyword, blended []Result
		keywordTime := medianTime(comparisonRuns, func() {
			var err error
			if keyword, err = idx.Search(q, comparisonLimit); err != nil {
				t.Fatal(err)
			}
		})
		blendedTime := medianTime(comparisonRuns, func() {
			var err error
			if blended, err = idx.SearchBlended(q, comparisonLimit); err != nil {
				t.Fatal(err)
			}
		})

		keywordOf := map[string]bool{}
		for _, r := range keyword {
			keywordOf[r.SessionID] = true
		}
		blendedOf := map[string]bool{}
		shared := 0
		for _, r := range blended {
			blendedOf[r.SessionID] = true
			if keywordOf[r.SessionID] {
				shared++
			}
		}
		firstNew := "none"
		for n, r := range blended {
			if !keywordOf[r.SessionID] {
				firstNew = fmt.Sprint(n + 1)
				break
			}
		}
		slow := ""
		if keywordTime > slowKeywordLimit {
			slow = " SLOW"
		}
		t.Logf("query: %s", q)
		t.Logf("  keyword %d results in %v%s | blended %d results in %v | %d shared | first blended result not found by keywords: rank %s",
			len(keyword), keywordTime.Round(time.Millisecond), slow, len(blended), blendedTime.Round(time.Millisecond), shared, firstNew)
		t.Logf("  blended top 5: %s", strings.Join(sessionIDs(blended[:min(5, len(blended))]), " "))
		t.Logf("  keyword top 5: %s", strings.Join(sessionIDs(keyword[:min(5, len(keyword))]), " "))
	}
}
