package models

import (
	"math"
	"testing"
)

// sparseTestTable has three tokens over three terms.
var sparseTestTable = [][]SparseTerm{
	{{Term: 0, Weight: 2}, {Term: 2, Weight: 1}},
	{{Term: 1, Weight: 1}},
	{{Term: 0, Weight: 0.5}, {Term: 2, Weight: 3}},
}

// newSparseTestModel builds a model with the reference parameters of shimmer:
// k1 0.2, norm_coefficient 2.0, length_exponent 0.4 and pool_exponent 0.7.
func newSparseTestModel(t *testing.T) *SparseModel {
	t.Helper()
	model, err := newSparseFromTable(sparseTestTable, 0, 0.2, 2.0, 0.4, nil)
	if err != nil {
		t.Fatalf("building the model: %v", err)
	}
	return model
}

func closeTerms(t *testing.T, want, got []SparseTerm) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("got %d terms %v, want %d terms %v", len(got), got, len(want), want)
	}
	for i := range want {
		if want[i].Term != got[i].Term || math.Abs(float64(want[i].Weight-got[i].Weight)) > 1e-6 {
			t.Errorf("term %d: got %v, want %v", i, got[i], want[i])
		}
	}
}

func max32(a, b float32) float32 {
	if a > b {
		return a
	}
	return b
}

func TestSparseDocument(t *testing.T) {
	model := newSparseTestModel(t)
	if model.Dim() != 3 {
		t.Fatalf("Dim() = %d, want 3", model.Dim())
	}
	// The text has tokens 0, 1, 2, 2.
	got, err := model.encodeDocuments([][]int32{{0, 1, 2}}, [][]float32{{1, 1, 2}})
	if err != nil {
		t.Fatalf("encoding: %v", err)
	}

	// Length: 1 * diag(0) + 1 * diag(1) + 2 * diag(2).
	length := float32(1*2 + 1*1 + 2*3)
	lengthNorm := float32(math.Pow(float64(max32(length, 1)), -0.4))
	// Accumulated sums: token 0 once, token 1 once and token 2 twice.
	// Term 0: 1*2 + 2*0.5; term 1: 1*1; term 2: 1*1 + 2*3.
	sums := []float32{float32(float32(1*2) + float32(2*float32(0.5))), 1, float32(float32(1*1) + float32(2*3))}
	var want []SparseTerm
	for term, sum := range sums {
		weight := float32(math.Pow(float64(sum), 0.7)) * lengthNorm
		value := float32(1.2) / float32(1+float32(0.2)/weight)
		want = append(want, SparseTerm{Term: uint32(term), Weight: value})
	}
	closeTerms(t, want, got[0])
}

func TestSparseQuery(t *testing.T) {
	model := newSparseTestModel(t)
	// An empty query has no terms.
	if got := model.queryTerms(nil, nil); len(got) != 0 {
		t.Fatalf("an empty query gave %v", got)
	}

	// The query has tokens 0, 2, 2: term 0 once, term 2 twice.
	got := model.queryTerms([]int32{0, 2}, []float32{1, 2})
	term0 := float32(1) * float32(math.Pow(2, 2))
	term2 := float32(math.Sqrt(2)) * float32(math.Pow(float64(float32(3)), 2))
	closeTerms(t, []SparseTerm{{Term: 0, Weight: term0}, {Term: 2, Weight: term2}}, got)
}

func TestSparseEmptyAndRepeated(t *testing.T) {
	model := newSparseTestModel(t)
	// Texts without tokens, and one text with only token 2 three times.
	got, err := model.encodeDocuments([][]int32{nil, {2}, {}}, [][]float32{nil, {3}, {}})
	if err != nil {
		t.Fatalf("encoding: %v", err)
	}
	if len(got[0]) != 0 || len(got[2]) != 0 {
		t.Errorf("texts without tokens got %v and %v", got[0], got[2])
	}
	// Only token 2, three times: length 9, term 0 gets 3 * 0.5 and term 2 gets 3 * 3.
	// Their weights are then saturated like every document weight.
	lengthNorm := float32(math.Pow(9, -0.4))
	saturate := func(sum float64) float32 {
		weight := float32(math.Pow(sum, 0.7)) * lengthNorm
		return float32(1.2) / float32(1+float32(0.2)/weight)
	}
	want := []SparseTerm{
		{Term: 0, Weight: saturate(1.5)},
		{Term: 2, Weight: saturate(9)},
	}
	closeTerms(t, want, got[1])
}

// Encoding at a time or in different groupings must give the same
// terms and weights.
func TestSparseBatching(t *testing.T) {
	model := newSparseTestModel(t)
	var ids [][]int32
	var counts [][]float32
	for i := 0; i < 3*sparseMaxBatch+1; i++ {
		ids = append(ids, []int32{int32(i % 3), int32((i + 1) % 3)})
		counts = append(counts, []float32{float32(1 + i%4), 1})
	}
	all, err := model.encodeDocuments(ids, counts)
	if err != nil {
		t.Fatalf("encoding: %v", err)
	}
	if len(all) != len(ids) {
		t.Fatalf("got %d vectors, want %d", len(all), len(ids))
	}
	for i := range ids {
		one, err := model.encodeDocuments(ids[i:i+1], counts[i:i+1])
		if err != nil {
			t.Fatalf("encoding text %d: %v", i, err)
		}
		closeTerms(t, all[i], one[0])
	}
	middle := len(ids) / 2
	pair := [][]int32{ids[0], ids[middle], ids[len(ids)-1]}
	pairCounts := [][]float32{counts[0], counts[middle], counts[len(ids)-1]}
	other, err := model.encodeDocuments(pair, pairCounts)
	if err != nil {
		t.Fatalf("encoding: %v", err)
	}
	closeTerms(t, all[0], other[0])
	closeTerms(t, all[middle], other[1])
	closeTerms(t, all[len(ids)-1], other[2])
}

func TestSparseTokenOutsideTable(t *testing.T) {
	model := newSparseTestModel(t)
	if _, err := model.encodeDocuments([][]int32{{0}, {7}}, [][]float32{{1}, {1}}); err == nil {
		t.Fatal("encoding a token id beyond the table did not fail")
	}
}

// The unknown token (id 0 here) uses up a slot of the limit and is then dropped.
func TestLimitTokensKeepsUnknownInCount(t *testing.T) {
	ids := limitTokens([]int{5, 0, 6, 7, 0, 8}, 3, 0)
	if len(ids) != 2 || ids[0] != 5 || ids[1] != 6 {
		t.Errorf("limitTokens kept %v, want [5 6]", ids)
	}
	if ids := limitTokens([]int{5, 0, 6}, 0, 0); len(ids) != 2 || ids[0] != 5 || ids[1] != 6 {
		t.Errorf("without a limit limitTokens kept %v, want [5 6]", ids)
	}
}
