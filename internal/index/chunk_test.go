package index

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestChunkSession(t *testing.T) {
	rep := strings.Repeat
	tests := []struct {
		name  string
		texts []string
		want  []string
	}{
		{"empty", nil, nil},
		{"only empty messages", []string{"", ""}, nil},
		{"short messages joined", []string{"Hello there", "", "How are you?"},
			[]string{"Hello there\nHow are you?"}},
		{"one short message", []string{"abc"}, []string{"abc"}},
		{"long message split at paragraph breaks",
			[]string{rep("a", 500) + "\n\n" + rep("b", 500) + "\n\n" + rep("c", 500)},
			[]string{rep("a", 500), rep("b", 500), rep("c", 500)}},
		{"message with only line breaks",
			[]string{strings.Repeat(rep("x", 100)+"\n", 9) + rep("x", 108)},
			[]string{strings.Repeat(rep("x", 100)+"\n", 6) + rep("x", 100), strings.Repeat(rep("x", 100)+"\n", 2) + rep("x", 108)}},
		{"message with no breaks", []string{rep("a", 1700)},
			[]string{rep("a", 800), rep("a", 900)}}, // the leftover is glued to the hard cut
		{"multi-byte character at the boundary", []string{rep("a", 799) + "世" + rep("b", 700)},
			[]string{rep("a", 799) + "世", rep("b", 700)}},
		{"tiny last piece joined", []string{rep("a", 800), rep("b", 100)},
			[]string{rep("a", 800) + "\n" + rep("b", 100)}},
		{"tiny paragraph joined", []string{rep("a", 750) + "\n\n" + rep("b", 500) + "\n\n" + rep("c", 100)},
			[]string{rep("a", 750), rep("b", 500) + "\n\n" + rep("c", 100)}},
		{"break too close to the start is skipped", []string{rep("a", 50) + "\n\n" + rep("c", 900)},
			[]string{rep("a", 50) + "\n\n" + rep("c", 900)}},
		{"line break used when no paragraph break is far enough",
			[]string{rep("a", 50) + "\n\n" + rep("c", 650) + "\n" + rep("d", 300)},
			[]string{rep("a", 50) + "\n\n" + rep("c", 650), rep("d", 300)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := chunkSession(tc.texts)
			if len(got) != len(tc.want) {
				t.Fatalf("got %d pieces %q, want %d", len(got), got, len(tc.want))
			}
			for n, p := range got {
				if p != tc.want[n] {
					t.Errorf("piece %d: got %q, want %q", n, p, tc.want[n])
				}
				if !utf8.ValidString(p) {
					t.Errorf("piece %d is not valid UTF-8", n)
				}
			}
		})
	}
}

func TestChunkSessionKeepsEveryCharacter(t *testing.T) {
	texts := []string{"first message\n\nsecond paragraph\n" + strings.Repeat("z", 900), "", "日本語のテキストです。" + strings.Repeat("。", 500)}
	var want strings.Builder
	for n, s := range texts {
		if s == "" {
			continue
		}
		if n > 0 {
			want.WriteString("\n")
		}
		want.WriteString(s)
	}
	pieces := chunkSession(texts)
	joined := strings.Join(pieces, "")
	// Each cut drops at most the whitespace around it, so every character that
	// is not whitespace survives, in order.
	strip := func(s string) string {
		return strings.Map(func(r rune) rune {
			if r == '\n' || r == ' ' {
				return -1
			}
			return r
		}, s)
	}
	if got, w := strip(joined), strip(want.String()); got != w {
		t.Errorf("chunks lost or changed text:\n got %q\nwant %q", got, w)
	}
	for _, p := range pieces {
		if n := len([]rune(p)); n > 1000 {
			t.Errorf("piece has %d characters, more than the limit plus a joined leftover", n)
		}
	}
}
