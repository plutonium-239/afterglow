package index

import (
	"cmp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/language"
	"golang.org/x/text/search"
)

const (
	excerptWidth    = 200 // size of the window that holds the query words
	excerptMargin   = 40  // how far the excerpt may stretch to reach a sentence end or line break
	excerptMaxRunes = 400 // longest excerpt, markers and ellipses included
	excerptMinWord  = 3   // shorter words cannot match the trigram index
	excerptWorkers  = 8   // goroutines that build the excerpts of one search
)

// excerptMatcher finds words the way the trigram index does, without regard
// to case or accents.
var excerptMatcher = search.New(language.Und, search.IgnoreCase, search.IgnoreDiacritics)

// occurrence is one place where a query word is found in the body text.
type occurrence struct {
	start, end int // byte offsets in the text
	word       int
}

// queryWords splits a query into the words that BuildMatchExpr quotes as
// phrases and that the body excerpt looks for.
func queryWords(query string) []string {
	return strings.Fields(query)
}

// excerptWords returns the distinct words that can be found. One shorter than
// excerptMinWord characters cannot match the index.
func excerptWords(words []string) []string {
	var out []string
	for _, w := range words {
		if utf8.RuneCountInString(w) >= excerptMinWord && !slices.Contains(out, w) {
			out = append(out, w)
		}
	}
	return out
}

// allOccurrences returns every occurrence of every word in text, in text order.
func allOccurrences(text string, words []string) []occurrence {
	var occs []occurrence
	ascii := isASCII(text)
	for w, word := range words {
		if ascii && isASCII(word) {
			// The same matches as the matcher would find, in a fraction of the time.
			for off := 0; off+len(word) <= len(text); {
				s := indexFold(text[off:], word)
				if s < 0 {
					break
				}
				s += off
				occs = append(occs, occurrence{start: s, end: s + len(word), word: w})
				off = s + len(word)
			}
			continue
		}
		pat := excerptMatcher.CompileString(word)
		for off := 0; off < len(text); {
			s, e := pat.IndexString(text[off:])
			if s < 0 {
				break
			}
			occs = append(occs, occurrence{start: off + s, end: off + e, word: w})
			off += e
		}
	}
	slices.SortFunc(occs, func(a, b occurrence) int {
		if c := cmp.Compare(a.start, b.start); c != 0 {
			return c
		}
		return cmp.Compare(a.end, b.end)
	})
	return occs
}

// excerpt returns a short piece of text that shows the query words, in place
// of the FTS5 snippet() on the body, whose cost grows with the length of the
// conversation.
//
// A window of width characters is swept over every occurrence of every word
// and the one holding the most different words is kept. Ties go to the window
// with more occurrences, then to the earlier one. The window is stretched to
// a nearby sentence end or line break, every word inside it is wrapped in « »,
// and … marks the sides where text was cut. A text that is too short to need
// a window is returned whole.
func excerpt(text string, words []string, width int) string {
	if width < 1 {
		width = excerptWidth
	}
	words = excerptWords(words)
	occs := allOccurrences(text, words)
	if len(occs) == 0 {
		return excerptStart(text, width)
	}
	start, end := 0, len(text)
	if utf8.RuneCountInString(text) > width*3/2 {
		start, end = bestWindow(text, occs, words, width)
	}
	// A word that starts inside the excerpt ends inside it too.
	for k := 0; k < len(occs) && occs[k].start < end; k++ {
		end = max(end, occs[k].end)
	}

	cutBefore := start > 0 && strings.TrimSpace(text[:start]) != ""
	rest := end < len(text) && strings.TrimSpace(text[end:]) != ""
	limit := excerptMaxRunes
	if cutBefore {
		limit--
	}
	if rest {
		limit--
	}
	var b strings.Builder
	if cutBefore {
		b.WriteString("…")
	}
	if markWithin(&b, text, start, end, occs, limit) {
		rest = true
	}
	if rest {
		b.WriteString("…")
	}
	return b.String()
}

// bestWindow returns the byte range of the window of width characters that
// holds the most different query words, stretched to a sentence end or line
// break within excerptMargin characters of either side, as long as the
// excerpt stays under one and a half times the width.
func bestWindow(text string, occs []occurrence, words []string, width int) (start, end int) {
	// The sweep counts characters and the excerpt is cut at bytes, so every
	// occurrence carries both offsets.
	starts := make([]int, len(occs)) // first character of the occurrence
	ends := make([]int, len(occs))   // first character after it
	runes, prev := 0, 0
	for k, o := range occs {
		runes += utf8.RuneCountInString(text[prev:o.start])
		n := utf8.RuneCountInString(text[o.start:o.end])
		starts[k], ends[k] = runes, runes+n
		runes, prev = runes+n, o.end
	}

	// For each first occurrence i, j is the last one that still fits in a
	// window starting there. A window that starts earlier holds nothing more,
	// so these are all the candidates.
	count := make([]int, len(words))
	distinct, total := 0, 0
	bestDistinct, bestTotal := 0, 0
	bestI, bestJ := 0, 0
	j := -1
	for i := range occs {
		if i > 0 {
			w := occs[i-1].word
			count[w]--
			if count[w] == 0 {
				distinct--
			}
			total--
		}
		for j < i || (j+1 < len(occs) && ends[j+1]-starts[i] <= width) {
			j++
			w := occs[j].word
			count[w]++
			if count[w] == 1 {
				distinct++
			}
			total++
		}
		// Later windows need to be strictly better, so ties keep the earlier.
		if distinct > bestDistinct || (distinct == bestDistinct && total > bestTotal) {
			bestDistinct, bestTotal, bestI, bestJ = distinct, total, i, j
		}
	}

	maxLen := width * 3 / 2
	start, end = occs[bestI].start, occs[bestJ].end
	endRune := ends[bestJ]

	// End at the next sentence end or line break that is close by.
	pos, seen, found := end, 0, false
	for pos < len(text) && seen < excerptMargin {
		r, size := utf8.DecodeRuneInString(text[pos:])
		seen++
		pos += size
		if closesSentence(r, nextRune(text[pos:])) {
			end, endRune, found = pos, endRune+seen, true
			break
		}
	}
	if !found {
		// Otherwise fill the window to its width and end it between words.
		pos = end
		for endRune < starts[bestI]+width && pos < len(text) {
			_, size := utf8.DecodeRuneInString(text[pos:])
			pos += size
			endRune++
		}
		if i := strings.LastIndexFunc(text[end:pos], unicode.IsSpace); i > 0 {
			pos = end + i
		}
		end = pos
	}

	// Start right after the sentence end or line break before the window.
	pos, seen = start, 0
	for pos > 0 && seen < excerptMargin {
		r, size := utf8.DecodeLastRuneInString(text[:pos])
		seen++
		pos -= size
		if closesSentence(r, nextRune(text[pos+size:])) {
			if endRune-(starts[bestI]-seen) <= maxLen {
				start = pos + size
			}
			break
		}
	}
	return start, end
}

// closesSentence reports whether the rune r ends a sentence or a line, given
// the rune that follows it. A '.' or '!' must be followed by whitespace, the
// end of the text or a closing bracket, so that "v1.2", "a.b" and "a != b" do
// not count.
func closesSentence(r, next rune) bool {
	switch r {
	case '\n':
		return true
	case '.', '!', '?':
		return !unicode.IsLetter(next) && !unicode.IsDigit(next) && next != '='
	}
	return false
}

func nextRune(s string) rune {
	r, _ := utf8.DecodeRuneInString(s)
	return r
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// indexFold returns the byte offset of the first occurrence of needle in hay
// ignoring case, or -1. Both must be ASCII. Without accents or other
// characters that the matcher equates with ASCII ones, plain byte search finds
// the same occurrences.
func indexFold(hay, needle string) int {
	// One scan for both cases of the first byte: a second IndexByte for a
	// letter that never occurs would scan the rest of the text every time.
	first := needle[:1]
	if up := foldUpper(needle[0]); up != needle[0] {
		first += string(up)
	} else if low := foldLower(needle[0]); low != needle[0] {
		first += string(low)
	}
	for base := 0; base+len(needle) <= len(hay); {
		i := strings.IndexAny(hay[base:len(hay)-len(needle)+1], first)
		if i < 0 {
			return -1
		}
		if equalFold(hay[base+i:base+i+len(needle)], needle) {
			return base + i
		}
		base += i + 1
	}
	return -1
}

func equalFold(s, needle string) bool {
	for i := 0; i < len(needle); i++ {
		if foldUpper(s[i]) != foldUpper(needle[i]) {
			return false
		}
	}
	return true
}

func foldUpper(b byte) byte {
	if b >= 'a' && b <= 'z' {
		return b - 'a' + 'A'
	}
	return b
}

func foldLower(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + 'a' - 'A'
	}
	return b
}

// markWithin writes text[start:end] to b with every occurrence that lies
// inside it wrapped in « ». It stops at limit runes, never inside a marked
// word, and then reports that the text was cut.
func markWithin(b *strings.Builder, text string, start, end int, occs []occurrence, limit int) bool {
	n := 0 // runes written, markers included
	stopped := false
	add := func(s string, marked bool) {
		if stopped {
			return
		}
		l := utf8.RuneCountInString(s)
		if marked {
			l += 2
		}
		if l > limit-n {
			stopped = true
			if !marked && n < limit {
				b.WriteString(s[:runeIndex(s, limit-n)])
			}
			return
		}
		if marked {
			b.WriteString("«")
		}
		b.WriteString(s)
		if marked {
			b.WriteString("»")
		}
		n += l
	}
	k, _ := slices.BinarySearchFunc(occs, start, func(o occurrence, v int) int {
		return cmp.Compare(o.start, v)
	})
	pos := start
	for ; k < len(occs); k++ {
		o := occs[k]
		if o.end > end {
			break
		}
		// Overlapping occurrences share one pair of markers.
		for k+1 < len(occs) && occs[k+1].start < o.end {
			k++
			o.end = max(o.end, occs[k].end)
		}
		plain := text[pos:o.start]
		if pos == start {
			plain = strings.TrimLeftFunc(plain, unicode.IsSpace)
		}
		add(plain, false)
		if stopped {
			break
		}
		add(text[o.start:o.end], true)
		pos = o.end
	}
	if !stopped {
		// The excerpt does not start or end on whitespace that is not a match.
		tail := strings.TrimRightFunc(text[pos:end], unicode.IsSpace)
		if pos == start {
			tail = strings.TrimLeftFunc(tail, unicode.IsSpace)
		}
		add(tail, false)
	}
	return stopped
}

// excerptStart returns the beginning of the text, for a match that left no
// word in the body.
func excerptStart(text string, width int) string {
	if utf8.RuneCountInString(text) <= width {
		return text
	}
	limit := runeIndex(text, width)
	if i := strings.LastIndex(text[:limit], "\n"); i > 0 {
		limit = i
	} else if i := strings.LastIndexFunc(text[:limit], unicode.IsSpace); i > 0 {
		limit = i
	}
	return strings.TrimRight(text[:limit], " \t\r\n") + "…"
}
