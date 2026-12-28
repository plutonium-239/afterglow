package index

import (
	"strings"
	"unicode/utf8"
)

const (
	// chunkLimit is the target size of a piece, in characters.
	chunkLimit = 800
	// chunkMin is the size below which a leftover is joined to the previous
	// piece, and the shortest distance a cut may sit from the start of a piece.
	chunkMin = 200
)

// chunkSession cuts the texts of a session's messages, in order, into pieces
// of about chunkLimit characters. Messages are joined with a single newline.
// A piece that would grow past the limit is cut at the last paragraph break
// before the limit, or at the last line break, or at the limit itself on a
// character boundary, in that order of preference. A cut never sits closer
// than chunkMin characters to the start of the piece. A leftover shorter than
// chunkMin is joined to the previous piece unless it is the only piece.
func chunkSession(texts []string) []string {
	var b strings.Builder
	for _, t := range texts {
		if t == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(t)
	}

	var pieces []string
	// atBreak tells whether the last cut dropped a line break. A leftover is
	// then joined with a newline, and otherwise glued straight on.
	for rest, atBreak := b.String(), false; ; {
		cut, cutAtBreak := chunkCut(rest)
		if cut > 0 {
			pieces = append(pieces, rest[:cut])
			rest, atBreak = rest[cut:], cutAtBreak
			continue
		}
		if len(pieces) > 0 && utf8.RuneCountInString(rest) < chunkMin {
			if atBreak {
				pieces[len(pieces)-1] += "\n"
			}
			pieces[len(pieces)-1] += rest
		} else {
			pieces = append(pieces, rest)
		}
		break
	}

	var out []string
	for _, p := range pieces {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// chunkCut returns the byte index in s where the first piece of s ends and
// whether that cut sits after a line break. It returns 0 when all of s is one
// piece.
func chunkCut(s string) (int, bool) {
	limit := runeIndex(s, chunkLimit)
	if limit == len(s) {
		return 0, false
	}
	for _, sep := range []string{"\n\n", "\n"} {
		if i := strings.LastIndex(s[:limit], sep); i >= 0 && utf8.RuneCountInString(s[:i]) >= chunkMin {
			// Take the blank lines after the break too, so the next piece
			// does not start with them.
			end := i + len(sep)
			for end < limit && s[end] == '\n' {
				end++
			}
			return end, true
		}
	}
	// limit is the first byte of a character, so this cut splits no character.
	return limit, false
}

// runeIndex returns the byte index of the n-th character of s, or len(s) when
// s is shorter than n characters.
func runeIndex(s string, n int) int {
	for i := range s {
		if n == 0 {
			return i
		}
		n--
	}
	return len(s)
}
