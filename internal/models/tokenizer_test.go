//go:build fixtures

package models

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
)

const (
	hubSnapshots = "/Users/pu239/.cache/huggingface/hub/"

	blinkCodeTokenizer = hubSnapshots + "models--minishlab--blink-code-16M-int8/snapshots/fab6ed20c9564d7c2b285cabcb977b21544bcd2c/tokenizer.json"
	shimmerTokenizer   = hubSnapshots + "models--minishlab--shimmer/snapshots/5340bba846fb05cd1f1b8f027f2659f5fdbf2f06/tokenizer.json"

	// A mismatch report shows this many ids on each side of the first difference.
	reportContext = 60
	// At most this many mismatches are reported per tokenizer; the rest are counted.
	maxReports = 10
)

type tokenizerCase struct {
	name      string
	tokenizer string
	unkID     int
}

var tokenizerCases = []tokenizerCase{
	{name: "blink_code", tokenizer: blinkCodeTokenizer, unkID: 1},
	{name: "shimmer", tokenizer: shimmerTokenizer, unkID: 0},
}

type fixtureEntry struct {
	Text string `json:"text"`
	IDs  []int  `json:"ids"`
}

func loadFixtureTokenizer(t *testing.T, path string) *Tokenizer {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		t.Skipf("tokenizer.json not found, skipping the parity test: %s", path)
	}
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	tok, err := LoadTokenizer(data)
	if err != nil {
		t.Fatalf("loading %s: %v", path, err)
	}
	return tok
}

func loadFixture(t *testing.T, name string) []fixtureEntry {
	t.Helper()
	data, err := os.ReadFile("testdata/tokenizer_" + name + ".json")
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}
	var entries []fixtureEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		t.Fatalf("parsing fixture: %v", err)
	}
	return entries
}

// around prints the ids from pos-context to pos+context, marking the id at pos with [].
func around(ids []int, pos int) string {
	lo := max(pos-reportContext, 0)
	hi := min(pos+reportContext, len(ids))
	var b strings.Builder
	for i := lo; i < hi; i++ {
		if i == pos {
			fmt.Fprintf(&b, "[%d] ", ids[i])
		} else {
			fmt.Fprintf(&b, "%d ", ids[i])
		}
	}
	if hi < len(ids) {
		fmt.Fprintf(&b, "... (%d ids total)", len(ids))
	}
	return b.String()
}

// quoteText quotes a fixture text, keeping only the head of long texts.
func quoteText(s string) string {
	const head = 400
	if len(s) <= head {
		return fmt.Sprintf("%q", s)
	}
	return fmt.Sprintf("%q... (%d chars in total)", s[:head], len(s))
}

func firstDiff(a, b []int) int {
	n := min(len(a), len(b))
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

func encodeAll(tok *Tokenizer, entries []fixtureEntry, unkID int) [][]int {
	got := make([][]int, len(entries))
	for i, e := range entries {
		got[i] = tok.Encode(e.Text, unkID)
	}
	return got
}

func TestTokenizerMatchesReference(t *testing.T) {
	for _, tc := range tokenizerCases {
		t.Run(tc.name, func(t *testing.T) {
			tok := loadFixtureTokenizer(t, tc.tokenizer)
			entries := loadFixture(t, tc.name)
			got := encodeAll(tok, entries, tc.unkID)

			differing := 0
			totalIDs := 0
			for i, e := range entries {
				totalIDs += len(e.IDs)
				pos := firstDiff(e.IDs, got[i])
				if pos == len(e.IDs) && pos == len(got[i]) {
					continue
				}
				differing++
				if differing > maxReports {
					continue
				}
				t.Errorf("fixture %d (%d chars, reference %d ids, go %d ids) differs at id position %d:\n  text: %s\n  reference ids: %s\n  go ids:       %s",
					i, len(e.Text), len(e.IDs), len(got[i]), pos, quoteText(e.Text), around(e.IDs, pos), around(got[i], pos))
			}
			t.Logf("%s: %d texts, %d reference ids, %d texts differ", tc.name, len(entries), totalIDs, differing)
			if differing > 0 {
				t.Errorf("%s: %d of %d texts differ from the reference", tc.name, differing, len(entries))
			}
			if differing > maxReports {
				t.Errorf("%s: only the first %d mismatches are printed above", tc.name, maxReports)
			}
		})
	}
}

func TestTokenizerConcurrent(t *testing.T) {
	const goroutines = 8
	for _, tc := range tokenizerCases {
		t.Run(tc.name, func(t *testing.T) {
			tok := loadFixtureTokenizer(t, tc.tokenizer)
			entries := loadFixture(t, tc.name)
			want := encodeAll(tok, entries, tc.unkID)

			var wg sync.WaitGroup
			errs := make(chan error, goroutines)
			for g := 0; g < goroutines; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for round := 0; round < 3; round++ {
						got := encodeAll(tok, entries, tc.unkID)
						for i := range entries {
							if fmt.Sprint(got[i]) != fmt.Sprint(want[i]) {
								errs <- fmt.Errorf("concurrent encode of fixture %d differs from the sequential result", i)
								return
							}
						}
					}
				}()
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				t.Error(err)
			}
		})
	}
}
