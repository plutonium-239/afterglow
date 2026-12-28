package index

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// filler makes text longer than a window can be stretched, with no punctuation
// and none of the words the tests look for.
func filler(n int) string { return strings.Repeat("lorem ipsum ", n) }

func TestExcerpt(t *testing.T) {
	long := "Intro. " + filler(60)
	cases := []struct {
		name  string
		text  string
		words []string
		want  string
	}{
		{"one word once", "nothing to see here", []string{"nothing"}, "«nothing» to see here"},
		{"word is the whole text", "epsilon", []string{"epsilon"}, "«epsilon»"},
		{"case", "open the UserForm and the login", []string{"user"}, "open the «User»Form and the login"},
		{"accent in the text", "a café and a bar", []string{"cafe"}, "a «café» and a bar"},
		{"accent in the word", "a cafe and a bar", []string{"café"}, "a «cafe» and a bar"},
		{"short word ignored", "a ab abc", []string{"ab"}, "a ab abc"},
		{"no word found", "never here", []string{"needle"}, "never here"},
		{"every occurrence marked", "one alpha, one ALPHA and one alpha.", []string{"alpha"},
			"one «alpha», one «ALPHA» and one «alpha»."},
		{"ends at a sentence end",
			long + "Old sentence ends. We fix the schema now. Then we go on and on.", []string{"schema"},
			"…We fix the «schema» now.…"},
		{"starts after a line break",
			filler(60) + "\nsecond line has alpha here\nthird line continues", []string{"alpha"},
			"…second line has «alpha» here…"},
		{"not found, cut at a line break",
			"first line\nsecond line" + filler(50), []string{"needle"}, "first line…"},
		{"not found, cut at the width",
			strings.Repeat("ab", 120), []string{"zzz"}, strings.Repeat("ab", 100) + "…"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := excerpt(tc.text, tc.words, excerptWidth); got != tc.want {
				t.Errorf("excerpt = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestExcerptChoosesWindow(t *testing.T) {
	far := filler(100) // more than one window

	// One word at each end: the window holds one word and keeps the earlier.
	got := excerpt("alpha "+far+"omega", []string{"alpha", "omega"}, excerptWidth)
	if !strings.HasPrefix(got, "«alpha» lorem") || strings.Contains(got, "omega") {
		t.Errorf("two words far apart: got %q, want the window at the first word", got)
	}

	// One word against three: the denser window wins.
	got = excerpt("alpha "+far+"beta beta beta", []string{"alpha", "beta"}, excerptWidth)
	if !strings.HasSuffix(got, "«beta» «beta» «beta»") || strings.Contains(got, "alpha") {
		t.Errorf("one word against three: got %q, want the window with the three", got)
	}

	// Two of three words are close together: the window holds those two.
	got = excerpt("alpha "+far+"beta gamma "+far+"delta", []string{"alpha", "beta", "gamma", "delta"}, excerptWidth)
	if !strings.HasPrefix(got, "…«beta» «gamma» lorem") {
		t.Errorf("three words: got %q, want the window with beta and gamma", got)
	}
	if strings.Contains(got, "alpha") || strings.Contains(got, "delta") {
		t.Errorf("three words: got %q, want neither alpha nor delta", got)
	}
}

func TestExcerptKeepsCharactersWhole(t *testing.T) {
	cjk := strings.Repeat("日本語", 300)
	text := cjk + " the target is here" + strings.Repeat("日本語", 100)
	got := excerpt(text, []string{"target"}, excerptWidth)
	if !utf8.ValidString(got) || !strings.HasPrefix(got, "…«target» is") || !strings.HasSuffix(got, "…") {
		t.Errorf("window with multi-byte characters on both sides: got %q", got)
	}

	got = excerpt(cjk+"x", []string{"needle"}, excerptWidth)
	if !utf8.ValidString(got) || utf8.RuneCountInString(got) != 201 || !strings.HasPrefix(cjk+"x", got[:len(got)-len("…")]) {
		t.Errorf("fallback cut: got %d runes, want the first 200 characters of the text and …", utf8.RuneCountInString(got))
	}
}

func TestExcerptCap(t *testing.T) {
	// Adjacent three-character words make the markers outnumber the text.
	text := strings.Repeat("abc", 200)
	occs := allOccurrences(text, []string{"abc"})
	var b strings.Builder
	if !markWithin(&b, text, 0, len(text), occs, excerptMaxRunes) {
		t.Fatalf("markWithin wrote the whole text, want it to stop at the cap")
	}
	got := b.String()
	if n := utf8.RuneCountInString(got); n > excerptMaxRunes || !strings.HasSuffix(got, "»") {
		t.Errorf("marked text is %d runes and ends %q, want at most %d and a closed marker", n, got[len(got)-6:], excerptMaxRunes)
	}

	got = excerpt(text, []string{"abc"}, excerptWidth)
	if n := utf8.RuneCountInString(got); n > excerptMaxRunes {
		t.Errorf("excerpt is %d runes, want at most %d", n, excerptMaxRunes)
	}
	if strings.Count(got, "«") != strings.Count(got, "»") {
		t.Errorf("excerpt %q has an unclosed marker", got)
	}
}

func TestExcerptASCIIPath(t *testing.T) {
	// An ASCII text takes the plain byte search, so check that it marks the
	// same occurrences as the matcher, including inside longer words.
	text := "The UserForm, the USER and one more user."
	got := excerpt(text, []string{"user"}, excerptWidth)
	want := "The «User»Form, the «USER» and one more «user»."
	if got != want {
		t.Errorf("ascii text: got %q, want %q", got, want)
	}
	if got := excerpt("xYz and XY and xy", []string{"xyz"}, excerptWidth); got != "«xYz» and XY and xy" {
		t.Errorf("first byte in both cases: got %q", got)
	}
}

func TestExcerptLongText(t *testing.T) {
	half := strings.Repeat("lorem ipsum dolor sit amet ", 19000)
	text := "alpha " + half + " here alpha beta sit " + half + " beta"
	if len(text) < 1_000_000 {
		t.Fatalf("text is %d bytes, want more than 1MB", len(text))
	}
	// alpha and beta also occur on their own, far from each other. Only the
	// window in the middle holds both.
	got := excerpt(text, []string{"alpha", "beta"}, excerptWidth)
	if !strings.HasPrefix(got, "…«alpha» «beta» sit lorem") || !strings.HasSuffix(got, "…") {
		t.Errorf("got %q, want the window that holds alpha and beta", got)
	}
}
