package models

import (
	"encoding/binary"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"testing"
)

var denseTestTable = []float32{
	1, 0, // id 0
	0, 2, // id 1
	3, 4, // id 2
	-1, 2, // id 3
	0, 0, // id 4
}

func newDenseTestModel(t *testing.T, normalize bool) *DenseModel {
	t.Helper()
	model, err := newDenseFromTable(slices.Clone(denseTestTable), 2, 0, normalize, nil)
	if err != nil {
		t.Fatalf("building the model: %v", err)
	}
	return model
}

func closeTo(t *testing.T, want, got []float32) bool {
	t.Helper()
	if len(want) != len(got) {
		t.Errorf("got %d values, want %d", len(got), len(want))
		return false
	}
	for i := range want {
		if math.Abs(float64(want[i]-got[i])) > 1e-6 {
			t.Errorf("got %v, want %v", got, want)
			return false
		}
	}
	return true
}

func TestDenseMeanAndNormalize(t *testing.T) {
	model := newDenseTestModel(t, true)
	if model.Dim() != 2 {
		t.Fatalf("Dim() = %d, want 2", model.Dim())
	}
	cases := []struct {
		name string
		ids  []int
		want []float32
	}{
		{name: "mean of two rows", ids: []int{0, 1}, want: []float32{0.4472136, 0.8944272}},
		{name: "repeated row", ids: []int{1, 1}, want: []float32{0, 1}},
		{name: "four rows", ids: []int{0, 0, 1, 2}, want: []float32{0.6401844, 0.7682213}},
		{name: "single row with a negative value", ids: []int{3}, want: []float32{-0.4472136, 0.8944272}},
		{name: "no tokens", ids: nil, want: []float32{0, 0}},
	}
	var ids [][]int
	for _, c := range cases {
		ids = append(ids, c.ids)
	}
	// Every text is padded to the longest, so the shorter ones run with padding.
	got, err := model.encodeIDs(ids)
	if err != nil {
		t.Fatalf("encoding: %v", err)
	}
	for i, c := range cases {
		if !closeTo(t, c.want, got[i]) {
			t.Errorf("%s: ids %v", c.name, c.ids)
		}
	}
}

func TestDenseWithoutNormalize(t *testing.T) {
	model := newDenseTestModel(t, false)
	got, err := model.encodeIDs([][]int{{0, 1}, {1, 1}, nil})
	if err != nil {
		t.Fatalf("encoding: %v", err)
	}
	closeTo(t, []float32{0.5, 1}, got[0])
	closeTo(t, []float32{0, 2}, got[1])
	closeTo(t, []float32{0, 0}, got[2])
}

// Encoding one text at a time or all at once must give the same vectors, even
// when the texts are split over several batches.
func TestDenseBatching(t *testing.T) {
	model := newDenseTestModel(t, true)
	texts := make([][]int, 3*denseMaxBatch+1)
	for i := range texts {
		texts[i] = []int{i % 5, (i + 1) % 5, (i + 2) % 5}
	}
	all, err := model.encodeIDs(texts)
	if err != nil {
		t.Fatalf("encoding: %v", err)
	}
	if len(all) != len(texts) {
		t.Fatalf("got %d vectors, want %d", len(all), len(texts))
	}
	for i := range texts {
		one, err := model.encodeIDs(texts[i : i+1])
		if err != nil {
			t.Fatalf("encoding text %d: %v", i, err)
		}
		if !slices.Equal(one[0], all[i]) {
			t.Errorf("text %d: encoded alone %v, in a batch %v", i, one[0], all[i])
		}
	}
}

// A batch of very long texts is split so that one graph call stays small.
func TestDenseLongTextsAreSplitIntoSmallBatches(t *testing.T) {
	model := newDenseTestModel(t, true)
	const tokens = 300000
	long := make([]int, tokens)
	texts := make([][]int, 5)
	for i := range texts {
		texts[i] = long
	}
	got, err := model.encodeIDs(texts)
	if err != nil {
		t.Fatalf("encoding: %v", err)
	}
	for i := range got {
		closeTo(t, []float32{1, 0}, got[i])
	}
}

func TestDenseTokenIdOutsideTable(t *testing.T) {
	model := newDenseTestModel(t, true)
	if _, err := model.encodeIDs([][]int{{2}, {7}}); err == nil {
		t.Fatal("encoding a token id beyond the table did not fail")
	}
}

func TestDenseCutText(t *testing.T) {
	text := strings.Repeat("a", 5) + "\u00e9\u00e9" + strings.Repeat("b", 20)
	got := cutText(text, 2, 3)
	if got != strings.Repeat("a", 5)+"\u00e9" {
		t.Errorf("cutText kept %q, want the first 6 characters", got)
	}
	if got := cutText(text, 0, 3); got != text {
		t.Errorf("cutText cut the text although there is no length limit: %q", got)
	}
}

// safetensorsFile builds a file holding raw as its only tensor, named embeddings.
func safetensorsFile(t *testing.T, dtype string, shape []int, raw []byte) []byte {
	t.Helper()
	header, err := json.Marshal(map[string]any{
		"embeddings": map[string]any{
			"dtype":        dtype,
			"shape":        shape,
			"data_offsets": []int{0, len(raw)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	file := make([]byte, 8+len(header)+len(raw))
	binary.LittleEndian.PutUint64(file, uint64(len(header)))
	copy(file[8:], header)
	copy(file[8+len(header):], raw)
	return file
}

func TestDenseTableFromSafetensors(t *testing.T) {
	int8File := safetensorsFile(t, "I8", []int{3, 2}, []byte{1, 255, 0, 2, 128, 127})
	table, dim, err := denseTableFromSafetensors(int8File)
	if err != nil {
		t.Fatalf("reading the int8 file: %v", err)
	}
	if dim != 2 || !slices.Equal(table, []float32{1, -1, 0, 2, -128, 127}) {
		t.Errorf("got table %v in %d dimensions", table, dim)
	}

	floatBytes := make([]byte, 8)
	binary.LittleEndian.PutUint32(floatBytes[0:], math.Float32bits(0.5))
	binary.LittleEndian.PutUint32(floatBytes[4:], math.Float32bits(-2.25))
	floatFile := safetensorsFile(t, "F32", []int{2, 1}, floatBytes)
	table, dim, err = denseTableFromSafetensors(floatFile)
	if err != nil {
		t.Fatalf("reading the float32 file: %v", err)
	}
	if dim != 1 || !slices.Equal(table, []float32{0.5, -2.25}) {
		t.Errorf("got table %v in %d dimensions", table, dim)
	}

	if _, _, err := denseTableFromSafetensors(safetensorsFile(t, "F16", []int{1, 1}, make([]byte, 2))); err == nil {
		t.Error("reading a float16 tensor did not fail")
	}
	if _, _, err := denseTableFromSafetensors([]byte{1, 2, 3}); err == nil {
		t.Error("reading a truncated file did not fail")
	}
}

func TestDenseMedianTokenLength(t *testing.T) {
	vocab := map[string]int{"a": 0, "bb": 1, "ccc": 2, "dddd": 3, "eeeee": 4, "f": 5}
	tokenizerJSON, err := json.Marshal(map[string]any{
		"model":        map[string]any{"type": "WordPiece", "vocab": vocab},
		"added_tokens": []any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := LoadTokenizer(tokenizerJSON)
	if err != nil {
		t.Fatalf("loading the tokenizer: %v", err)
	}
	if got := tok.medianTokenLength(); got != 2 {
		t.Errorf("median token length = %d, want 2", got)
	}
}
