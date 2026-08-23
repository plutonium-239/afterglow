package tui

import (
	"strings"
)

// wrapText word-wraps s to width, preserving explicit newlines. Long
// unbreakable tokens (e.g. URLs) are hard-split at width so they never exceed
// the line length.
func wrapText(s string, width int) string {
	if width < 1 {
		width = 1
	}
	var out strings.Builder
	for _, line := range strings.Split(s, "\n") {
		out.WriteString(wrapLine(strings.TrimRight(line, " "), width))
		out.WriteByte('\n')
	}
	// strings.Join would add trailing newline; trim one to mirror input shape.
	return strings.TrimRight(out.String(), "\n")
}

func wrapLine(line string, width int) string {
	if visibleWidth(line) <= width {
		return line
	}
	var out strings.Builder
	col := 0
	// Split keeping tokens and the spaces between them; this preserves
	// indentation on the first line.
	tokens := strings.Fields(line)
	// Capture leading indentation so continuation lines can re-apply it.
	indent := leadingIndent(line)
	first := true
	for _, tok := range tokens {
		for visibleWidth(tok) > width {
			// hard-split a token longer than the whole line
			if col > 0 {
				out.WriteByte('\n')
				if !first {
					out.WriteString(indent)
				}
				col = visibleWidth(indent)
			}
			chunk := takeRunes(tok, width-col)
			out.WriteString(chunk)
			tok = tok[len(chunk):]
			out.WriteByte('\n')
			if !first {
				out.WriteString(indent)
			}
			col = visibleWidth(indent)
			first = false
		}
		if col == 0 {
			out.WriteString(tok)
			col = visibleWidth(tok)
		} else if col+1+visibleWidth(tok) > width {
			out.WriteByte('\n')
			out.WriteString(indent)
			out.WriteString(tok)
			col = visibleWidth(indent) + visibleWidth(tok)
			first = false
		} else {
			out.WriteByte(' ')
			out.WriteString(tok)
			col += 1 + visibleWidth(tok)
		}
	}
	return out.String()
}

func leadingIndent(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r == ' ' || r == '\t' {
			b.WriteRune(r)
			continue
		}
		break
	}
	return b.String()
}

// takeRunes returns the prefix of s whose visible rune width is <= w. Used to
// hard-split long tokens.
func takeRunes(s string, w int) string {
	var b strings.Builder
	width := 0
	for _, r := range s {
		rw := runeWidth(r)
		if width+rw > w {
			break
		}
		b.WriteRune(r)
		width += rw
	}
	return b.String()
}

func visibleWidth(s string) int {
	n := 0
	for _, r := range s {
		n += runeWidth(r)
	}
	return n
}

func runeWidth(r rune) int {
	// Treat most non-ASCII as width 1; wide CJK runes would ideally be 2 but
	// pulling in a width table is overkill for this use case.
	if r < 0x80 {
		return 1
	}
	return 1
}
