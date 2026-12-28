package models

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/gomlx/compute/dtypes"
	"github.com/gomlx/compute/gobackend"
	"github.com/gomlx/gomlx/core/graph"
	"github.com/gomlx/gomlx/core/tensors"
)

const (
	// The sparse pool exponent the reference model always uses; it is not
	// part of the model's config.json.
	sparsePoolExponent = float32(0.7)
	// sparseMaxBatch is the largest number of texts in one graph call.
	sparseMaxBatch = 64
	// sparseMaxTokens bounds the distinct tokens of all texts in one graph
	// call, which also bounds the gathered values and the accumulator.
	sparseMaxTokens = 1 << 16
)

// SparseTerm is one activated term of a sparse vector.
type SparseTerm struct {
	Term   uint32
	Weight float32
}

// SparseModel encodes text into sparse vectors over a fixed set of terms, one
// per token id. A loaded model can be used from several goroutines at once.
type SparseModel struct {
	tok               *Tokenizer
	exec              *graph.Exec
	rows              int
	dim               int
	cols              int
	diag              []float32
	maxLength         int
	medianTokenLength int
	k1                float32
	normCoefficient   float32
	lengthExponent    float32
}

type sparseConfig struct {
	MaxLength       int     `json:"max_length"`
	K1              float32 `json:"k1"`
	NormCoefficient float32 `json:"norm_coefficient"`
	LengthExponent  float32 `json:"length_exponent"`
}

// LoadSparse loads a sparse static model from its config.json and
// model.safetensors files. The safetensors file holds the token table as three
// tensors (embeddings.indptr, embeddings.indices and embeddings.data).
func LoadSparse(modelJSON, modelSafetensors []byte, tok *Tokenizer) (*SparseModel, error) {
	var config sparseConfig
	if err := json.Unmarshal(modelJSON, &config); err != nil {
		return nil, fmt.Errorf("parsing config.json: %w", err)
	}
	if config.K1 <= 0 {
		return nil, fmt.Errorf("config.json has k1 %v, want a positive number", config.K1)
	}
	table, err := sparseTableFromSafetensors(modelSafetensors)
	if err != nil {
		return nil, err
	}
	model, err := newSparseFromTable(table, config.MaxLength, config.K1, config.NormCoefficient, config.LengthExponent, tok)
	if err != nil {
		return nil, err
	}
	if vocab := tok.tok.VocabSize(); vocab > model.rows {
		return nil, fmt.Errorf("model has %d token rows but the tokenizer has %d tokens", model.rows, vocab)
	}
	return model, nil
}

// sparseTableFromSafetensors reads the token table: for every token id, the
// terms it activates with their weights, sorted by term.
func sparseTableFromSafetensors(data []byte) ([][]SparseTerm, error) {
	tensorsRead, err := readSafetensors(data)
	if err != nil {
		return nil, err
	}
	indptr, err := tensorsRead["embeddings.indptr"].Int64s()
	if err != nil {
		return nil, fmt.Errorf("embeddings.indptr: %w", err)
	}
	indices, err := tensorsRead["embeddings.indices"].Int32s()
	if err != nil {
		return nil, fmt.Errorf("embeddings.indices: %w", err)
	}
	weights, err := tensorsRead["embeddings.data"].Float32s()
	if err != nil {
		return nil, fmt.Errorf("embeddings.data: %w", err)
	}
	rows := len(indptr) - 1
	if rows <= 0 || indptr[0] != 0 || indptr[rows] > int64(len(indices)) || len(indices) != len(weights) {
		return nil, fmt.Errorf("embeddings.indptr is not a valid row index for %d values", len(indices))
	}
	table := make([][]SparseTerm, rows)
	for id := range table {
		start, end := indptr[id], indptr[id+1]
		if end < start || end > int64(len(indices)) {
			return nil, fmt.Errorf("token %d has an invalid row in embeddings.indptr", id)
		}
		for _, index := range indices[start:end] {
			if index < 0 || int(index) >= rows {
				return nil, fmt.Errorf("token %d activates term %d, outside the %d terms", id, index, rows)
			}
		}
		row := make([]SparseTerm, 0, end-start)
		for i, index := range indices[start:end] {
			row = append(row, SparseTerm{Term: uint32(index), Weight: weights[start+int64(i)]})
		}
		slices.SortFunc(row, func(a, b SparseTerm) int { return int(a.Term) - int(b.Term) })
		table[id] = row
	}
	return table, nil
}

// newSparseFromTable builds the model around table, which has one row of
// (term, weight) pairs per token id. maxLength limits the tokens per text (0
// for no limit).
func newSparseFromTable(table [][]SparseTerm, maxLength int, k1, normCoefficient, lengthExponent float32, tok *Tokenizer) (*SparseModel, error) {
	rows := len(table)
	for id, row := range table {
		for _, entry := range row {
			if int(entry.Term) >= rows || entry.Weight < 0 {
				return nil, fmt.Errorf("token %d activates term %d with weight %v, outside the %d terms", id, entry.Term, entry.Weight, rows)
			}
		}
	}
	cols := 0
	for _, row := range table {
		cols = max(cols, len(row))
	}
	if rows == 0 || cols == 0 {
		return nil, fmt.Errorf("the token table has %d rows of at most %d entries", rows, cols)
	}

	// The table is stored as two dense tensors of shape [rows, cols]. A row
	// with fewer entries than cols is padded with the dummy term (index rows)
	// and weight 0, so that padded entries add nothing.
	termData := make([]int32, rows*cols)
	weightData := make([]float32, rows*cols)
	diag := make([]float32, rows)
	for id, row := range table {
		for i, entry := range row {
			termData[id*cols+i] = int32(entry.Term)
			weightData[id*cols+i] = entry.Weight
		}
		for _, entry := range row {
			if int(entry.Term) == id {
				diag[id] = entry.Weight
			}
		}
	}
	for i := range termData {
		if weightData[i] == 0 {
			termData[i] = int32(rows)
		}
	}

	termTensor := tensors.FromFlatDataAndDimensions(termData, rows, cols)
	weightTensor := tensors.FromFlatDataAndDimensions(weightData, rows, cols)
	diagTensor := tensors.FromFlatDataAndDimensions(diag, rows, 1)
	exec, err := graph.NewExec(gobackend.GetBackend(), func(ids, counts, mask *graph.Node) *graph.Node {
		g := ids.Graph()
		byToken := graph.ExpandAxes(ids, 2)
		terms := graph.Gather(graph.Const(g, termTensor), byToken)
		weights := graph.Gather(graph.Const(g, weightTensor), byToken)
		tokenCounts := graph.Mul(counts, mask)
		contributions := graph.Mul(weights, graph.ExpandAxes(tokenCounts, 2))
		// The accumulator is one long row of batch * (rows + 1) slots. Each text
		// owns rows + 1 consecutive slots, the last of which is a dummy that the
		// padded table entries point at. A scatter has no batch axis, so every
		// entry is given the flat slot number of its term as index.
		batchSize := graph.DimensionSize(ids, 0)
		entriesPerText := graph.MulScalar(graph.DimensionSize(terms, 1), cols)
		entries := graph.NamedDynamicDim("entries", graph.Mul(batchSize, entriesPerText))
		flatTerms := graph.DynamicReshape(terms, entries, graph.StaticDim(1))
		flatContributions := graph.DynamicReshape(contributions, entries, graph.StaticDim(1))
		textOfEntry := graph.Div(graph.DynamicIota(g, dtypes.Int64, 0, entries), entriesPerText)
		slots := graph.Add(graph.MulScalar(graph.ExpandAxes(textOfEntry, -1), rows+1),
			graph.ConvertDType(flatTerms, dtypes.Int64))
		zeros := graph.DynamicBroadcastInDim(graph.ScalarZero(g, dtypes.Float32), nil,
			graph.DynamicDim(graph.MulScalar(batchSize, rows+1)), graph.StaticDim(1))
		scattered := graph.ScatterSum(zeros, slots, flatContributions, false, false)

		// The document length is the sum of count * diagonal over its tokens. It
		// is also accumulated with a scatter, into the dummy slot of each text, so
		// that the additions happen in the same order whatever the padding.
		tokenSlots := graph.NamedDynamicDim("tokenSlots", graph.Mul(batchSize, graph.DimensionSize(ids, 1)))
		textOfSlot := graph.Div(graph.DynamicIota(g, dtypes.Int64, 0, tokenSlots), graph.DimensionSize(ids, 1))
		lengthSlots := graph.ExpandAxes(graph.AddScalar(graph.MulScalar(textOfSlot, rows+1), rows), -1)
		lengthUpdates := graph.DynamicReshape(
			graph.Mul(graph.Gather(graph.Const(g, diagTensor), byToken), graph.ExpandAxes(tokenCounts, 2)),
			tokenSlots, graph.StaticDim(1))
		accumulated := graph.DynamicReshape(
			graph.ScatterSum(scattered, lengthSlots, lengthUpdates, false, false),
			graph.NamedDynamicDim("batch", batchSize), graph.StaticDim(rows+1))
		sums := graph.Slice(accumulated, graph.AxisRange(), graph.AxisRange(0, rows))
		length := graph.Slice(accumulated, graph.AxisRange(), graph.AxisRange(rows, rows+1))
		lengthNorm := graph.PowScalar(graph.MaxScalar(length, 1), -lengthExponent)
		positive := graph.GreaterThan(sums, graph.ScalarZero(g, dtypes.Float32))
		safeSums := graph.Where(positive, sums, graph.ScalarOne(g, dtypes.Float32))
		weight := graph.Mul(graph.PowScalar(safeSums, sparsePoolExponent), lengthNorm)
		value := graph.Div(graph.Scalar(g, dtypes.Float32, k1+1),
			graph.AddScalar(graph.Div(graph.Scalar(g, dtypes.Float32, k1), weight), 1))
		return graph.Where(positive, value, graph.ScalarZero(g, dtypes.Float32))
	})
	if err != nil {
		return nil, fmt.Errorf("building the sparse graph: %w", err)
	}
	// One compiled graph serves every batch size and number of tokens.
	exec.WithDynamicAxes([]string{"batch", "tokens"}, []string{"batch", "tokens"}, []string{"batch", "tokens"})

	model := &SparseModel{
		exec:            exec,
		rows:            rows,
		dim:             rows,
		cols:            cols,
		diag:            diag,
		maxLength:       maxLength,
		k1:              k1,
		normCoefficient: normCoefficient,
		lengthExponent:  lengthExponent,
		tok:             tok,
	}
	if tok != nil {
		model.medianTokenLength = tok.medianTokenLength()
	}
	return model, nil
}

// Dim returns the number of terms a vector can activate.
func (s *SparseModel) Dim() int {
	return s.dim
}

// EncodeDocuments returns one sparse vector per text, with terms sorted by id.
// A text without tokens gets an empty vector.
func (s *SparseModel) EncodeDocuments(texts []string) ([][]SparseTerm, error) {
	ids := make([][]int32, len(texts))
	counts := make([][]float32, len(texts))
	for i, text := range texts {
		ids[i], counts[i] = s.tokenCounts(text)
	}
	return s.encodeDocuments(ids, counts)
}

// EncodeQuery returns the sparse vector of one query text, with terms sorted
// by id. A query token activates only its own term.
func (s *SparseModel) EncodeQuery(text string) ([]SparseTerm, error) {
	ids, counts := s.tokenCounts(text)
	return s.queryTerms(ids, counts), nil
}

// queryTerms activates only the terms of the given token ids.
func (s *SparseModel) queryTerms(ids []int32, counts []float32) []SparseTerm {
	terms := make([]SparseTerm, 0, len(ids))
	for i, id := range ids {
		diagonal := s.diag[id]
		value := float32(math.Sqrt(float64(counts[i]))) * float32(math.Pow(float64(diagonal), float64(s.normCoefficient)))
		if diagonal != 0 && value > 0 {
			terms = append(terms, SparseTerm{Term: uint32(id), Weight: value})
		}
	}
	return terms
}

// tokenCounts tokenizes text and returns its distinct token ids in increasing
// order with how often each occurs.
func (s *SparseModel) tokenCounts(text string) ([]int32, []float32) {
	tokens := limitTokens(s.tok.tokenize(cutText(text, s.maxLength, s.medianTokenLength)), s.maxLength, 0)
	occurrences := make(map[int]int32, len(tokens))
	for _, id := range tokens {
		occurrences[id]++
	}
	tokenIDs := slices.Sorted(maps.Keys(occurrences))
	ids := make([]int32, len(tokenIDs))
	counts := make([]float32, len(ids))
	for i, id := range tokenIDs {
		ids[i] = int32(id)
		counts[i] = float32(occurrences[id])
	}
	return ids, counts
}

func (s *SparseModel) encodeDocuments(ids [][]int32, counts [][]float32) ([][]SparseTerm, error) {
	out := make([][]SparseTerm, len(ids))
	order := make([]int, len(ids))
	for i := range order {
		order[i] = i
	}
	// Grouping texts with a similar number of tokens keeps the padding small.
	slices.SortStableFunc(order, func(a, b int) int { return len(ids[b]) - len(ids[a]) })

	for at := 0; at < len(order); {
		size := min(sparseMaxBatch, len(order)-at)
		longest := len(ids[order[at]])
		if size > 1 && size*longest > sparseMaxTokens {
			size = max(sparseMaxTokens/longest, 1)
		}
		batch := order[at : at+size]
		at += size
		vectors, err := s.encodeBatch(ids, counts, batch, longest)
		if err != nil {
			return nil, err
		}
		for i, textIndex := range batch {
			out[textIndex] = vectors[i]
		}
	}
	return out, nil
}

func (s *SparseModel) encodeBatch(ids [][]int32, counts [][]float32, batch []int, longest int) ([][]SparseTerm, error) {
	rows := len(batch)
	if longest == 0 {
		return make([][]SparseTerm, rows), nil
	}
	idData := make([]int32, rows*longest)
	countData := make([]float32, rows*longest)
	maskData := make([]float32, rows*longest)
	for r, textIndex := range batch {
		for c, id := range ids[textIndex] {
			if id < 0 || int(id) >= s.rows {
				return nil, fmt.Errorf("text %d has token id %d, outside the %d rows of the model", textIndex, id, s.rows)
			}
			idData[r*longest+c] = id
			countData[r*longest+c] = counts[textIndex][c]
			maskData[r*longest+c] = 1
		}
	}
	idTensor := tensors.FromFlatDataAndDimensions(idData, rows, longest)
	countTensor := tensors.FromFlatDataAndDimensions(countData, rows, longest)
	maskTensor := tensors.FromFlatDataAndDimensions(maskData, rows, longest)
	defer idTensor.FinalizeAll()
	defer countTensor.FinalizeAll()
	defer maskTensor.FinalizeAll()

	outputs, err := s.exec.Call(idTensor, countTensor, maskTensor)
	if err != nil {
		return nil, fmt.Errorf("running the sparse graph: %w", err)
	}
	out := outputs[0]
	defer out.FinalizeAll()
	var flat []float32
	err = out.ConstFlatData(func(data any) {
		flat = data.([]float32)
	})
	if err != nil {
		return nil, fmt.Errorf("reading the sparse result: %w", err)
	}
	vectors := make([][]SparseTerm, rows)
	for r := range vectors {
		row := flat[r*s.dim : (r+1)*s.dim]
		for term, weight := range row {
			if weight > 0 {
				vectors[r] = append(vectors[r], SparseTerm{Term: uint32(term), Weight: weight})
			}
		}
	}
	return vectors, nil
}
