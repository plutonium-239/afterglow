//go:build fixtures

package models

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"slices"
	"sync"
	"testing"
	"time"
)

const shimmerDir = hubSnapshots + "models--minishlab--shimmer/snapshots/5340bba846fb05cd1f1b8f027f2659f5fdbf2f06/"

// The relative difference allowed between a Go weight and the reference weight.
const maxRelativeWeightDiff = 1e-4

type sparseFixture struct {
	K1                float32 `json:"k1"`
	NormCoefficient   float32 `json:"norm_coefficient"`
	LengthExponent    float32 `json:"length_exponent"`
	PoolExponent      float32 `json:"pool_exponent"`
	MaxLength         int     `json:"max_length"`
	MedianTokenLength int     `json:"median_token_length"`
	Dim               int     `json:"dim"`
	Documents         []sparseFixtureText
	Queries           []sparseFixtureText
}

type sparseFixtureText struct {
	Text  string       `json:"text"`
	Terms [][2]float64 `json:"terms"`
}

func loadSparseFixture(t *testing.T) (*SparseModel, sparseFixture) {
	t.Helper()
	var missing []string
	files := map[string][]byte{}
	for _, name := range []string{"config.json", "model.safetensors", "tokenizer.json"} {
		if files[name] = readModelFile(t, shimmerDir+name); files[name] == nil {
			missing = append(missing, shimmerDir+name)
		}
	}
	if len(missing) > 0 {
		t.Skipf("model files not found, skipping the sparse parity test: %v", missing)
	}
	tok, err := LoadTokenizer(files["tokenizer.json"])
	if err != nil {
		t.Fatalf("loading the tokenizer: %v", err)
	}
	model, err := LoadSparse(files["config.json"], files["model.safetensors"], tok)
	if err != nil {
		t.Fatalf("loading the model: %v", err)
	}
	data, err := os.ReadFile("testdata/sparse_shimmer.json")
	if err != nil {
		t.Fatalf("reading the fixture: %v", err)
	}
	var fixture sparseFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatalf("parsing the fixture: %v", err)
	}
	return model, fixture
}

// compareSparse checks one Go vector against the reference and returns the
// largest relative weight difference and the largest absolute one.
func compareSparse(t *testing.T, label string, got []SparseTerm, want [][2]float64) (relative, absolute float64) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: got %d terms, the reference has %d", label, len(got), len(want))
	}
	for i := 0; i < min(len(got), len(want)); i++ {
		if i > 0 && got[i].Term <= got[i-1].Term {
			t.Errorf("%s: terms are not sorted by id at position %d", label, i)
		}
		if got[i].Weight <= 0 {
			t.Errorf("%s: term %d has weight %v", label, got[i].Term, got[i].Weight)
		}
		if int(got[i].Term) != int(want[i][0]) {
			t.Errorf("%s: term ids differ at position %d: got %d, the reference has %d", label, i, got[i].Term, int(want[i][0]))
			continue
		}
		diff := math.Abs(float64(got[i].Weight) - want[i][1])
		absolute = math.Max(absolute, diff)
		relative = math.Max(relative, diff/math.Abs(want[i][1]))
	}
	return relative, absolute
}

func TestSparseMatchesReference(t *testing.T) {
	model, fixture := loadSparseFixture(t)
	if model.Dim() != fixture.Dim {
		t.Errorf("Dim() = %d, the reference reports %d", model.Dim(), fixture.Dim)
	}
	if model.maxLength != fixture.MaxLength || model.medianTokenLength != fixture.MedianTokenLength {
		t.Errorf("max_length and median token length are %d and %d, the reference reports %d and %d",
			model.maxLength, model.medianTokenLength, fixture.MaxLength, fixture.MedianTokenLength)
	}
	if model.k1 != fixture.K1 || model.normCoefficient != fixture.NormCoefficient || model.lengthExponent != fixture.LengthExponent {
		t.Errorf("k1, norm_coefficient and length_exponent are %v, %v and %v, the reference reports %v, %v and %v",
			model.k1, model.normCoefficient, model.lengthExponent, fixture.K1, fixture.NormCoefficient, fixture.LengthExponent)
	}

	texts := make([]string, len(fixture.Documents))
	for i, document := range fixture.Documents {
		texts[i] = document.Text
	}
	start := time.Now()
	got, err := model.EncodeDocuments(texts)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("encoding: %v", err)
	}
	total := 0
	empty := 0
	for _, vector := range got {
		total += len(vector)
		if len(vector) == 0 {
			empty++
		}
	}
	t.Logf("encoding %d documents took %v (%.3f ms per text), %.1f terms per document on average, %d without terms",
		len(got), elapsed, float64(elapsed.Microseconds())/1000/float64(len(got)), float64(total)/float64(len(got)), empty)

	type worst struct {
		index    int
		relative float64
		absolute float64
	}
	var all []worst
	for i, want := range fixture.Documents {
		relative, absolute := compareSparse(t, fmt.Sprintf("document %d (%d chars)", i, len(want.Text)), got[i], want.Terms)
		all = append(all, worst{index: i, relative: relative, absolute: absolute})
	}
	slices.SortFunc(all, func(a, b worst) int {
		switch {
		case a.relative > b.relative:
			return -1
		case a.relative < b.relative:
			return 1
		}
		return 0
	})
	t.Logf("documents: largest relative weight difference %g, largest absolute difference %g", all[0].relative, all[0].absolute)
	for _, w := range all[:min(5, len(all))] {
		t.Logf("document %d (%d chars, %d terms): relative difference %g, absolute difference %g",
			w.index, len(fixture.Documents[w.index].Text), len(got[w.index]), w.relative, w.absolute)
	}
	if all[0].relative > maxRelativeWeightDiff {
		t.Errorf("the largest relative weight difference %g is above %g", all[0].relative, maxRelativeWeightDiff)
	}
}

func TestSparseQueriesMatchReference(t *testing.T) {
	model, fixture := loadSparseFixture(t)
	maxRelative, maxAbsolute := 0.0, 0.0
	for _, query := range fixture.Queries {
		got, err := model.EncodeQuery(query.Text)
		if err != nil {
			t.Fatalf("encoding %q: %v", query.Text, err)
		}
		relative, absolute := compareSparse(t, fmt.Sprintf("query %q", query.Text), got, query.Terms)
		maxRelative = math.Max(maxRelative, relative)
		maxAbsolute = math.Max(maxAbsolute, absolute)
	}
	t.Logf("%d queries: largest relative weight difference %g, largest absolute difference %g", len(fixture.Queries), maxRelative, maxAbsolute)
	if maxRelative > maxRelativeWeightDiff {
		t.Errorf("the largest relative query weight difference %g is above %g", maxRelative, maxRelativeWeightDiff)
	}
}

// Encoding the same texts one at a time, all at once or in another order must
// give the same vectors.
func TestSparseBatchesGiveSameVectors(t *testing.T) {
	model, fixture := loadSparseFixture(t)
	all, err := model.EncodeDocuments(textsOf(fixture.Documents))
	if err != nil {
		t.Fatalf("encoding: %v", err)
	}
	oneByOne := make([][]SparseTerm, len(fixture.Documents))
	for i, document := range fixture.Documents {
		one, err := model.EncodeDocuments([]string{document.Text})
		if err != nil {
			t.Fatalf("encoding: %v", err)
		}
		oneByOne[i] = one[0]
	}
	backward := textsOf(fixture.Documents)
	slices.Reverse(backward)
	inAnotherOrder, err := model.EncodeDocuments(backward)
	if err != nil {
		t.Fatalf("encoding: %v", err)
	}
	identical, differing := 0, 0
	for i := range all {
		if slices.Equal(all[i], oneByOne[i]) && slices.Equal(all[i], inAnotherOrder[len(all)-1-i]) {
			identical++
		} else {
			differing++
		}
	}
	t.Logf("%d of %d documents give identical vectors in every batching, %d differ", identical, len(all), differing)
	if differing > 0 {
		t.Errorf("%d documents give different vectors depending on the batching", differing)
	}
}

func textsOf(documents []sparseFixtureText) []string {
	texts := make([]string, len(documents))
	for i, document := range documents {
		texts[i] = document.Text
	}
	return texts
}

func TestSparseConcurrent(t *testing.T) {
	const goroutines = 8
	model, fixture := loadSparseFixture(t)
	texts := textsOf(fixture.Documents)
	want, err := model.EncodeDocuments(texts)
	if err != nil {
		t.Fatalf("encoding: %v", err)
	}
	queryWant, err := model.EncodeQuery(fixture.Queries[0].Text)
	if err != nil {
		t.Fatalf("encoding the query: %v", err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, goroutines)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for round := 0; round < 3; round++ {
				order := slices.Clone(texts)
				if (g+round)%2 == 1 {
					slices.Reverse(order)
				}
				got, err := model.EncodeDocuments(order)
				if err != nil {
					errs <- err
					return
				}
				for i := range got {
					wantIndex := i
					if (g+round)%2 == 1 {
						wantIndex = len(got) - 1 - i
					}
					if !slices.Equal(got[i], want[wantIndex]) {
						errs <- fmt.Errorf("goroutine %d: document %d differs from the sequential result", g, wantIndex)
						return
					}
				}
				query, err := model.EncodeQuery(fixture.Queries[g%len(fixture.Queries)].Text)
				if err != nil {
					errs <- err
					return
				}
				if g%len(fixture.Queries) == 0 && !slices.Equal(query, queryWant) {
					errs <- fmt.Errorf("goroutine %d: the query differs from the sequential result", g)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}
