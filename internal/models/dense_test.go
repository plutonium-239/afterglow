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

const (
	blinkCodeDir = hubSnapshots + "models--minishlab--blink-code-16M-int8/snapshots/fab6ed20c9564d7c2b285cabcb977b21544bcd2c/"

	// The Go vector must be this close to the reference vector.
	minCosine     = 0.99999
	normTolerance = 1e-4
)

type denseFixture struct {
	MaxLength         int         `json:"max_length"`
	MedianTokenLength int         `json:"median_token_length"`
	Normalize         bool        `json:"normalize"`
	Dim               int         `json:"dim"`
	Texts             []string    `json:"texts"`
	Vectors           [][]float32 `json:"vectors"`
}

// readModelFile returns the file's bytes, or nil if the file does not exist.
func readModelFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return data
}

func loadDenseFixture(t *testing.T) (*DenseModel, denseFixture) {
	t.Helper()
	var missing []string
	files := map[string][]byte{}
	for _, name := range []string{"config.json", "model.safetensors", "tokenizer.json"} {
		if files[name] = readModelFile(t, blinkCodeDir+name); files[name] == nil {
			missing = append(missing, blinkCodeDir+name)
		}
	}
	if len(missing) > 0 {
		t.Skipf("model files not found, skipping the dense parity test: %v", missing)
	}
	tok, err := LoadTokenizer(files["tokenizer.json"])
	if err != nil {
		t.Fatalf("loading the tokenizer: %v", err)
	}
	model, err := LoadDense(files["config.json"], files["model.safetensors"], tok)
	if err != nil {
		t.Fatalf("loading the model: %v", err)
	}
	data, err := os.ReadFile("testdata/dense_blink_code.json")
	if err != nil {
		t.Fatalf("reading the fixture: %v", err)
	}
	var fixture denseFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatalf("parsing the fixture: %v", err)
	}
	if len(fixture.Texts) != len(fixture.Vectors) {
		t.Fatalf("the fixture has %d texts and %d vectors", len(fixture.Texts), len(fixture.Vectors))
	}
	return model, fixture
}

func cosine(a, b []float32) float64 {
	var dot, aa, bb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		aa += float64(a[i]) * float64(a[i])
		bb += float64(b[i]) * float64(b[i])
	}
	return dot / math.Sqrt(aa*bb)
}

func norm(v []float32) float64 {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	return math.Sqrt(sum)
}

func maxAbsDiff(a, b []float32) float64 {
	diff := 0.0
	for i := range a {
		diff = math.Max(diff, math.Abs(float64(a[i])-float64(b[i])))
	}
	return diff
}

func TestDenseMatchesReference(t *testing.T) {
	model, fixture := loadDenseFixture(t)
	if model.Dim() != fixture.Dim {
		t.Errorf("Dim() = %d, the reference reports %d", model.Dim(), fixture.Dim)
	}
	if model.maxLength != fixture.MaxLength {
		t.Errorf("max_length = %d, the reference reports %d", model.maxLength, fixture.MaxLength)
	}
	if model.medianTokenLength != fixture.MedianTokenLength {
		t.Errorf("median token length = %d, the reference reports %d", model.medianTokenLength, fixture.MedianTokenLength)
	}
	if model.normalize != fixture.Normalize {
		t.Errorf("normalize = %v, the reference reports %v", model.normalize, fixture.Normalize)
	}

	start := time.Now()
	got, err := model.Encode(fixture.Texts)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("encoding: %v", err)
	}
	t.Logf("encoding %d texts took %v (%.3f ms per text)", len(fixture.Texts), elapsed, float64(elapsed.Microseconds())/1000/float64(len(fixture.Texts)))

	type worst struct {
		index    int
		diff     float64
		cosine   float64
		nonEmpty bool
	}
	var worstTexts []worst
	maxDiff := 0.0
	minCos := 1.0
	differing := 0
	empty := 0
	for i, want := range fixture.Vectors {
		w := worst{index: i, diff: maxAbsDiff(got[i], want)}
		if norm(want) == 0 {
			empty++
			if norm(got[i]) != 0 {
				t.Errorf("fixture %d: the reference vector is zero, the Go vector has norm %v", i, norm(got[i]))
			}
			continue
		}
		w.nonEmpty = true
		w.cosine = cosine(got[i], want)
		if math.Abs(norm(got[i])-1) > normTolerance {
			t.Errorf("fixture %d: the Go vector has norm %v", i, norm(got[i]))
		}
		if w.diff > 0 {
			differing++
		}
		maxDiff = math.Max(maxDiff, w.diff)
		minCos = math.Min(minCos, w.cosine)
		worstTexts = append(worstTexts, w)
	}
	slices.SortFunc(worstTexts, func(a, b worst) int {
		switch {
		case a.cosine < b.cosine:
			return -1
		case a.cosine > b.cosine:
			return 1
		}
		return 0
	})
	t.Logf("%d texts, %d without tokens: max abs diff %g over all dimensions, min cosine %g, %d texts differ from the reference", len(got), empty, maxDiff, minCos, differing)
	for _, w := range worstTexts[:min(5, len(worstTexts))] {
		t.Logf("lowest cosine: fixture %d (%d chars): cosine %.9f, max abs diff %g", w.index, len(fixture.Texts[w.index]), w.cosine, w.diff)
	}
	for _, w := range worstTexts {
		if w.cosine < minCosine {
			t.Errorf("fixture %d (%d chars): cosine %g is below %g, max abs diff %g, text: %s", w.index, len(fixture.Texts[w.index]), w.cosine, minCosine, w.diff, quoteText(fixture.Texts[w.index]))
		}
	}
}

// Encoding the same texts one at a time, all at once or in another order must
// give the same vectors whatever batches they end up in.
func TestDenseBatchesGiveSameVectors(t *testing.T) {
	model, fixture := loadDenseFixture(t)
	all, err := model.Encode(fixture.Texts)
	if err != nil {
		t.Fatalf("encoding: %v", err)
	}
	shuffled := slices.Clone(fixture.Texts)
	slices.Reverse(shuffled)
	other, err := model.Encode(shuffled)
	if err != nil {
		t.Fatalf("encoding: %v", err)
	}
	maxDiff := 0.0
	identical := 0
	for i := range all {
		diff := maxAbsDiff(all[i], other[len(other)-1-i])
		maxDiff = math.Max(maxDiff, diff)
		if diff == 0 {
			identical++
		}
	}
	t.Logf("%d of %d vectors are identical in the two batchings, largest difference %g", identical, len(all), maxDiff)
	if maxDiff > 1e-6 {
		t.Errorf("the vectors differ by up to %g between two batchings", maxDiff)
	}
}

func TestDenseConcurrent(t *testing.T) {
	const goroutines = 8
	model, fixture := loadDenseFixture(t)
	// A mix of lengths and empty texts, taken from the whole fixture.
	var texts []string
	for i := 0; i < len(fixture.Texts); i += 7 {
		texts = append(texts, fixture.Texts[i])
	}
	want, err := model.Encode(texts)
	if err != nil {
		t.Fatalf("encoding: %v", err)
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
				got, err := model.Encode(order)
				if err != nil {
					errs <- err
					return
				}
				for i := range got {
					wantIndex := i
					if (g+round)%2 == 1 {
						wantIndex = len(got) - 1 - i
					}
					if diff := maxAbsDiff(got[i], want[wantIndex]); diff > 1e-6 {
						errs <- fmt.Errorf("goroutine %d: text %d differs from the sequential result by %g", g, wantIndex, diff)
						return
					}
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
