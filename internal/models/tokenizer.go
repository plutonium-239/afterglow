package models

import (
	"fmt"

	"github.com/gomlx/go-huggingface/tokenizers/api"
	"github.com/gomlx/go-huggingface/tokenizers/hftokenizer"
)

// Tokenizer turns text into token ids for one model. A loaded Tokenizer is
// read-only and can be used from several goroutines at once.
type Tokenizer struct {
	tok *hftokenizer.Tokenizer
}

// LoadTokenizer parses a tokenizer.json file. Special tokens are never added:
// embedding models take the bare ids of the text.
func LoadTokenizer(data []byte) (*Tokenizer, error) {
	tok, err := hftokenizer.NewFromContent(nil, data)
	if err != nil {
		return nil, fmt.Errorf("parsing tokenizer.json: %w", err)
	}
	// hftokenizer adds special tokens by default, so the option is turned off
	// once here, before the tokenizer is shared.
	if err := tok.With(api.EncodeOptions{AddSpecialTokens: false}); err != nil {
		return nil, fmt.Errorf("configuring tokenizer: %w", err)
	}
	return &Tokenizer{tok: tok}, nil
}

// Encode returns the token ids of text, without truncation. Ids equal to unkID
// are dropped, because a model2vec model has no row for the unknown token.
func (t *Tokenizer) Encode(text string, unkID int) []int {
	return dropUnknown(t.tokenize(text), unkID)
}

// tokenize returns every token id of text, the unknown token included.
func (t *Tokenizer) tokenize(text string) []int {
	return t.tok.Encode(text)
}

// limitTokens cuts the ids to at most limit tokens and then drops the unknown
// token. The order matters: the reference models let the unknown token use up
// a slot of the limit, so text with unknown characters is cut earlier.
func limitTokens(ids []int, limit, unkID int) []int {
	if limit > 0 && len(ids) > limit {
		ids = ids[:limit]
	}
	return dropUnknown(ids, unkID)
}

func dropUnknown(ids []int, unkID int) []int {
	kept := ids[:0:0]
	for _, id := range ids {
		if id != unkID {
			kept = append(kept, id)
		}
	}
	return kept
}
