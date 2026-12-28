package index

import (
	"context"
	"math"
	"reflect"
	"testing"
)

func TestFuseRanks(t *testing.T) {
	tests := []struct {
		name  string
		lists [][]string
		want  []string
	}{
		{"no lists", nil, nil},
		{"only empty lists", [][]string{{}, {}, {}}, nil},
		{"one list", [][]string{{"a", "b", "c"}}, []string{"a", "b", "c"}},
		{"in all three lists", [][]string{{"b", "a"}, {"a"}, {"a"}}, []string{"a", "b"}},
		{"each in one list", [][]string{{"a"}, {"b"}, {"c"}}, []string{"a", "b", "c"}},
		{"tie goes to the better keyword rank", [][]string{{"x", "y"}, {"y", "x"}, {}}, []string{"x", "y"}},
		{"tie without keyword hits goes to the lower id", [][]string{{}, {"b", "a"}, {"a", "b"}}, []string{"a", "b"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, h := range fuseRanks(tc.lists) {
				got = append(got, h.SessionID)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestFuseRanksScores(t *testing.T) {
	got := fuseRanks([][]string{{"a", "b"}, {"a"}, {"b"}})
	if len(got) != 2 || got[0].SessionID != "a" {
		t.Fatalf("ranking %+v, want a first: it is first in two lists and b only in one", got)
	}
	// a is first in the keyword list and in the second list.
	if s := got[0].Score; math.Abs(s-2.0/61) > 1e-12 {
		t.Errorf("score %v, want %v", s, 2.0/61)
	}
	// b is second in the keyword list and first in the third.
	if s := got[1].Score; math.Abs(s-(1.0/62+1.0/61)) > 1e-12 {
		t.Errorf("score %v, want %v", s, 1.0/62+1.0/61)
	}
}

func TestSearchBlendedSemanticOnly(t *testing.T) {
	src, _ := openTestCrushDB(t,
		testSource{id: "s1", texts: []string{"alpha beta", "gamma"}, updatedAt: 3},
		testSource{id: "s2", texts: []string{"epsilon"}, updatedAt: 2},
	)
	idx := openTestIndex(t)
	idx.SetEmbedder(fakeEmbedder())
	if _, err := idx.Build(context.Background(), src); err != nil {
		t.Fatal(err)
	}

	// "force" is in no conversation, so the keyword search finds nothing. The
	// fake dense vector of the query is the vector of "epsilon", which is s2.
	got, err := idx.SearchBlended("epsilon force", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("%d results %+v, want the two sessions with chunks", len(got), got)
	}
	if got[0].SessionID != "s2" {
		t.Errorf("first result is %s, want s2", got[0].SessionID)
	}
	s2 := got[0]
	if s2.Score != 0 || s2.DenseScore != 1 || s2.SparseScore != 1 || s2.FusedScore == 0 {
		t.Errorf("s2 scores %+v, want keyword 0, dense 1, sparse 1 and a fused score", s2)
	}
	if s2.BodySnippet != "epsilon" || s2.ChunkID == 0 {
		t.Errorf("s2 snippet %q and chunk %d, want its chunk as the snippet", s2.BodySnippet, s2.ChunkID)
	}
	if s2.Title != "title of s2" || s2.UpdatedAt != 2 {
		t.Errorf("s2 title %q and updated %d were not loaded from the session table", s2.Title, s2.UpdatedAt)
	}
	if s1 := got[1]; s1.SessionID != "s1" || s1.DenseScore != 0 || s1.FusedScore == 0 {
		t.Errorf("second result %+v, want s1 with no dense similarity and a fused score", s1)
	}

	// A keyword hit keeps its keyword score and snippet and gains the others.
	got, err = idx.SearchBlended("epsilon", 10)
	var hit *Result
	for n := range got {
		if got[n].SessionID == "s2" {
			hit = &got[n]
		}
	}
	if err != nil || len(got) != 2 || hit == nil {
		t.Fatalf("blended search for epsilon: %+v, %v", got, err)
	}
	if hit.Score == 0 || hit.DenseScore != 1 || hit.SparseScore != 1 || hit.FusedScore == 0 {
		t.Errorf("scores of the keyword hit %+v", hit)
	}
	if hit.BodySnippet != "«epsilon»" {
		t.Errorf("snippet of the keyword hit is %q, want the keyword snippet", hit.BodySnippet)
	}
}

func TestSearchBlendedWithoutChunks(t *testing.T) {
	src, _ := openTestCrushDB(t,
		testSource{id: "s1", texts: []string{"alpha beta", "gamma"}, updatedAt: 3},
		testSource{id: "s2", texts: []string{"epsilon"}, updatedAt: 2},
	)
	idx := openTestIndex(t)
	if _, err := idx.Build(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"gamma", "nothing here", "gamma epsilon"} {
		plain, err := idx.Search(q, 10)
		if err != nil {
			t.Fatal(err)
		}
		got, err := idx.SearchBlended(q, 10)
		if err != nil || !reflect.DeepEqual(got, plain) {
			t.Errorf("SearchBlended for %q without an embedder: %+v, %v; want Search's %+v", q, got, err, plain)
		}
	}

	// The same holds with an embedder on an index that has no chunks.
	idx.SetEmbedder(fakeEmbedder())
	got, err := idx.SearchBlended("gamma", 10)
	if err != nil || len(got) != 1 || got[0].SessionID != "s1" || got[0].FusedScore != 0 {
		t.Errorf("SearchBlended without chunks: %+v, %v, want the plain keyword result", got, err)
	}
}
