package models

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"unicode/utf8"

	"github.com/gomlx/compute/gobackend"
	"github.com/gomlx/gomlx/core/graph"
	"github.com/gomlx/gomlx/core/tensors"
)

const (
	// denseMaxBatch is the largest number of texts in one graph call.
	denseMaxBatch = 64
	// denseMaxGatheredValues bounds the embedding values one graph call gathers,
	// so a batch of long texts does not need hundreds of megabytes.
	denseMaxGatheredValues = 1 << 22
	// The norm of a zero vector is clamped to this before dividing.
	denseNormEpsilon = 1e-12
)

// DenseModel encodes text into fixed-size float32 vectors by averaging the
// embedding rows of its token ids. A loaded model can be used from several
// goroutines at once.
type DenseModel struct {
	tok               *Tokenizer
	exec              *graph.Exec
	rows              int
	dim               int
	maxLength         int
	normalize         bool
	medianTokenLength int
}

type denseConfig struct {
	MaxLength int  `json:"max_length"`
	Normalize bool `json:"normalize"`
}

// LoadDense loads a static embedding model from its config.json and
// model.safetensors files. The safetensors file must hold one tensor named
// "embeddings" of int8 or float32 rows; the table has a row for every token id.
func LoadDense(modelJSON, modelSafetensors []byte, tok *Tokenizer) (*DenseModel, error) {
	var config denseConfig
	if err := json.Unmarshal(modelJSON, &config); err != nil {
		return nil, fmt.Errorf("parsing config.json: %w", err)
	}
	table, dim, err := denseTableFromSafetensors(modelSafetensors)
	if err != nil {
		return nil, err
	}
	model, err := newDenseFromTable(table, dim, config.MaxLength, config.Normalize, tok)
	if err != nil {
		return nil, err
	}
	if vocab := tok.tok.VocabSize(); vocab > model.rows {
		return nil, fmt.Errorf("model has %d embedding rows but the tokenizer has %d tokens", model.rows, vocab)
	}
	return model, nil
}

// denseTableFromSafetensors reads the "embeddings" tensor of a safetensors file
// as float32 rows.
func denseTableFromSafetensors(data []byte) ([]float32, int, error) {
	tensorsRead, err := readSafetensors(data)
	if err != nil {
		return nil, 0, err
	}
	tensor, ok := tensorsRead["embeddings"]
	if !ok {
		return nil, 0, errors.New("safetensors file has no tensor named embeddings")
	}
	if len(tensor.Shape) != 2 {
		return nil, 0, fmt.Errorf("embeddings tensor has shape %v, want [rows, dimensions]", tensor.Shape)
	}
	dim := tensor.Shape[1]
	switch tensor.DType {
	case "I8":
		values, err := tensor.Int8s()
		if err != nil {
			return nil, 0, fmt.Errorf("embeddings tensor: %w", err)
		}
		table := make([]float32, len(values))
		for i, v := range values {
			table[i] = float32(v)
		}
		return table, dim, nil
	case "F32":
		table, err := tensor.Float32s()
		if err != nil {
			return nil, 0, fmt.Errorf("embeddings tensor: %w", err)
		}
		return table, dim, nil
	default:
		return nil, 0, fmt.Errorf("embeddings tensor has dtype %q, want I8 or F32", tensor.DType)
	}
}

// newDenseFromTable builds the model around table, a rows by dim float32 table
// given row by row. maxLength limits the tokens per text (0 for no limit).
func newDenseFromTable(table []float32, dim, maxLength int, normalize bool, tok *Tokenizer) (*DenseModel, error) {
	if dim <= 0 || len(table) == 0 || len(table)%dim != 0 {
		return nil, fmt.Errorf("embedding table has %d values in %d dimensions", len(table), dim)
	}
	rows := len(table) / dim
	tableTensor := tensors.FromFlatDataAndDimensions(table, rows, dim)
	exec, err := graph.NewExec(gobackend.GetBackend(), func(ids, mask *graph.Node) *graph.Node {
		g := ids.Graph()
		// ids and mask are [batch, tokens]; the extra axis of size 1 lets the
		// mask and the per-text sums broadcast over the embedding dimension.
		gathered := graph.Gather(graph.Const(g, tableTensor), graph.ExpandAxes(ids, 2))
		masked := graph.Mul(gathered, graph.ExpandAxes(mask, 2))
		sum := graph.ReduceSum(masked, 1)
		count := graph.ReduceAndKeep(mask, graph.ReduceSum, 1)
		mean := graph.Div(sum, graph.MaxScalar(count, 1))
		if !normalize {
			return mean
		}
		norm := graph.Sqrt(graph.ReduceAndKeep(graph.Square(mean), graph.ReduceSum, 1))
		return graph.Div(mean, graph.MaxScalar(norm, float32(denseNormEpsilon)))
	})
	if err != nil {
		return nil, fmt.Errorf("building the embedding graph: %w", err)
	}
	// One compiled graph serves every batch size and text length.
	exec.WithDynamicAxes([]string{"batch", "tokens"}, []string{"batch", "tokens"})

	model := &DenseModel{
		exec:      exec,
		rows:      rows,
		dim:       dim,
		maxLength: maxLength,
		normalize: normalize,
		tok:       tok,
	}
	if tok != nil {
		model.medianTokenLength = tok.medianTokenLength()
	}
	return model, nil
}

// Dim returns the number of dimensions of the vectors Encode returns.
func (d *DenseModel) Dim() int {
	return d.dim
}

// Encode returns one vector per text. Texts with no tokens get the zero vector.
func (d *DenseModel) Encode(texts []string) ([][]float32, error) {
	idsOfText := make([][]int, len(texts))
	for i, text := range texts {
		idsOfText[i] = limitTokens(d.tok.tokenize(cutText(text, d.maxLength, d.medianTokenLength)), d.maxLength, 1)
	}
	return d.encodeIDs(idsOfText)
}

// cutText keeps the first maxLength * medianTokenLength characters of text,
// like the reference models do before tokenizing. A maxLength of 0 disables the cut.
func cutText(text string, maxLength, medianTokenLength int) string {
	if maxLength <= 0 || medianTokenLength <= 0 {
		return text
	}
	limit := maxLength * medianTokenLength
	if len(text) <= limit {
		return text
	}
	seen := 0
	for at := range text {
		if seen == limit {
			return text[:at]
		}
		seen++
	}
	return text
}

// encodeIDs averages the embedding rows of each id list, padding every batch
// to its longest list. Ids must be smaller than the table's row count.
func (d *DenseModel) encodeIDs(ids [][]int) ([][]float32, error) {
	out := make([][]float32, len(ids))
	order := make([]int, len(ids))
	for i := range order {
		order[i] = i
	}
	// Grouping texts of similar length keeps the padding small.
	slices.SortStableFunc(order, func(a, b int) int { return len(ids[b]) - len(ids[a]) })

	for at := 0; at < len(order); {
		size := min(denseMaxBatch, len(order)-at)
		longest := len(ids[order[at]])
		if size > 1 && size*longest*d.dim > denseMaxGatheredValues {
			size = max(denseMaxGatheredValues/(longest*d.dim), 1)
		}
		batch := order[at : at+size]
		at += size
		vectors, err := d.encodeBatch(ids, batch, longest)
		if err != nil {
			return nil, err
		}
		for i, textIndex := range batch {
			out[textIndex] = vectors[i]
		}
	}
	return out, nil
}

func (d *DenseModel) encodeBatch(ids [][]int, batch []int, longest int) ([][]float32, error) {
	rows := len(batch)
	idData := make([]int32, rows*longest)
	maskData := make([]float32, rows*longest)
	for r, textIndex := range batch {
		for c, id := range ids[textIndex] {
			if id < 0 || id >= d.rows {
				return nil, fmt.Errorf("token id %d is outside the embedding table of %d rows", id, d.rows)
			}
			idData[r*longest+c] = int32(id)
			maskData[r*longest+c] = 1
		}
	}
	idTensor := tensors.FromFlatDataAndDimensions(idData, rows, longest)
	maskTensor := tensors.FromFlatDataAndDimensions(maskData, rows, longest)
	defer idTensor.FinalizeAll()
	defer maskTensor.FinalizeAll()

	outputs, err := d.exec.Call(idTensor, maskTensor)
	if err != nil {
		return nil, fmt.Errorf("running the embedding graph: %w", err)
	}
	out := outputs[0]
	defer out.FinalizeAll()
	vectors := make([][]float32, rows)
	var flat []float32
	err = out.ConstFlatData(func(data any) {
		flat = data.([]float32)
	})
	if err != nil {
		return nil, fmt.Errorf("reading the embedding result: %w", err)
	}
	for r := range vectors {
		vectors[r] = slices.Clone(flat[r*d.dim : (r+1)*d.dim])
	}
	return vectors, nil
}

// medianTokenLength is the median number of characters in the tokenizer's
// vocabulary tokens.
func (t *Tokenizer) medianTokenLength() int {
	vocab := t.tok.GetVocab()
	lengths := make([]int, 0, len(vocab))
	for token := range vocab {
		lengths = append(lengths, utf8.RuneCountInString(token))
	}
	slices.Sort(lengths)
	return lengths[(len(lengths)-1)/2]
}
