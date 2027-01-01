package tui

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"

	"afterglow/internal/index"
)

// newBrowseModel returns a model in the browse phase with n results in a
// viewport that shows a few of them, so the list has to scroll.
func newBrowseModel(t *testing.T, n, vpHeight int) Model {
	t.Helper()
	m := New(nil, nil, "crush.db", context.Background())
	m.phase = phaseBrowse
	m.leftW = 120
	m.resultsVP = viewport.New(120, vpHeight)
	m.results = make([]index.Result, n)
	for i := range m.results {
		m.results[i] = index.Result{SessionID: fmt.Sprintf("s%02d", i), Title: fmt.Sprintf("result %02d", i)}
	}
	// The header shows the conversation count, which reads the index.
	m.sessionCountValid = true
	m.sessionCountVal = int64(n)
	m.rebuildResultsView()
	return m
}

// selectionOnScreen reports whether every line of the selected result is
// inside the viewport.
func (m Model) selectionOnScreen() bool {
	start := m.selected * m.itemStride
	end := start + m.itemStride
	top := m.resultsVP.YOffset
	return start >= top && end <= top+m.resultsVP.Height
}

func press(m Model, k tea.KeyMsg) Model {
	nm, _ := m.Update(k)
	return nm.(Model)
}

func wheel(m Model, button tea.MouseButton) Model {
	nm, _ := m.Update(tea.MouseMsg{X: 1, Y: 40, Button: button, Action: tea.MouseActionPress})
	return nm.(Model)
}

func TestWheelMovesSelection(t *testing.T) {
	m := newBrowseModel(t, 40, 20)
	if m.itemStride == 0 || 20/m.itemStride >= 40 {
		t.Fatalf("the list must be taller than the viewport: stride %d", m.itemStride)
	}
	if m.selected != 0 {
		t.Fatalf("starts on result %d, want 0", m.selected)
	}
	for i := 1; i <= 6; i++ {
		m = wheel(m, tea.MouseButtonWheelDown)
		if m.selected != i {
			t.Fatalf("after %d notches the selection is on %d, want %d", i, m.selected, i)
		}
		if !m.selectionOnScreen() {
			t.Fatalf("result %d is off screen: offset %d", m.selected, m.resultsVP.YOffset)
		}
	}
	for i := 5; i >= 0; i-- {
		m = wheel(m, tea.MouseButtonWheelUp)
		if m.selected != i {
			t.Fatalf("after scrolling back the selection is on %d, want %d", m.selected, i)
		}
	}
	m = wheel(m, tea.MouseButtonWheelUp)
	if m.selected != 0 {
		t.Fatalf("scrolling up at the top moved the selection to %d", m.selected)
	}
	for i := 0; i < 60; i++ {
		m = wheel(m, tea.MouseButtonWheelDown)
	}
	if m.selected != 39 {
		t.Fatalf("scrolling down past the end left the selection on %d, want 39", m.selected)
	}
	if !m.selectionOnScreen() {
		t.Fatalf("the last result is off screen: offset %d", m.resultsVP.YOffset)
	}
}

func TestCtrlUpDownMoveHalfPage(t *testing.T) {
	m := newBrowseModel(t, 40, 20)
	// Nine results fit, so half a page is four.
	m.resultsVP.Height = 9 * m.itemStride
	m.rebuildResultsView()
	if got := m.halfPage(); got != 4 {
		t.Fatalf("halfPage = %d, want 4", got)
	}

	m = press(m, tea.KeyMsg{Type: tea.KeyCtrlDown})
	if m.selected != 4 {
		t.Fatalf("ctrl+down moved the selection to %d, want 4", m.selected)
	}
	if !m.selectionOnScreen() {
		t.Fatalf("result %d is off screen: offset %d", m.selected, m.resultsVP.YOffset)
	}
	m = press(m, tea.KeyMsg{Type: tea.KeyCtrlDown})
	if m.selected != 8 {
		t.Fatalf("a second ctrl+down moved the selection to %d, want 8", m.selected)
	}
	m = press(m, tea.KeyMsg{Type: tea.KeyCtrlUp})
	if m.selected != 4 {
		t.Fatalf("ctrl+up moved the selection to %d, want 4", m.selected)
	}

	for i := 0; i < 20; i++ {
		m = press(m, tea.KeyMsg{Type: tea.KeyCtrlDown})
	}
	if m.selected != 39 {
		t.Fatalf("ctrl+down past the end left the selection on %d, want 39", m.selected)
	}
	for i := 0; i < 20; i++ {
		m = press(m, tea.KeyMsg{Type: tea.KeyCtrlUp})
	}
	if m.selected != 0 {
		t.Fatalf("ctrl+up past the start left the selection on %d, want 0", m.selected)
	}
}

func TestResizeKeepsSelectionOnScreen(t *testing.T) {
	m := newBrowseModel(t, 40, 20)
	for i := 0; i < 6; i++ {
		m = wheel(m, tea.MouseButtonWheelDown)
	}
	// A shrink of the viewport runs through layout, which rebuilds the view.
	m.width, m.height = 120, 20
	m.layout()
	if m.selected != 6 {
		t.Fatalf("the resize moved the selection to %d, want 6", m.selected)
	}
	if !m.selectionOnScreen() {
		t.Fatalf("result %d is off screen after the resize: offset %d", m.selected, m.resultsVP.YOffset)
	}
}

func TestRenderResultSameTextSelectedOrNot(t *testing.T) {
	// A row is described once and drawn for both looks, so the selected row
	// shows the same text as the unselected one and fills the width.
	full := index.Result{
		Title:               "Hono RPC client type inference with zod-openapi and more words than fit",
		Kind:                index.KindAgenticFetch,
		BodySnippet:         "we discussed «Hono» and «zod» at length",
		WrittenFilesSnippet: "/Users/x/repo/frontend/src/routes/a/very/long/path/to/a/file.ts",
		Deleted:             true,
		FusedScore:          0.5,
	}
	for _, truncate := range []bool{false, true} {
		plain := renderResult(0, full, false, 60, nil, 1, truncate)
		sel := renderResult(0, full, true, 60, nil, 1, truncate)
		if len(plain) != len(sel) {
			t.Fatalf("truncate %v: the row has %d lines unselected and %d selected", truncate, len(plain), len(sel))
		}
		for n := range plain {
			want, got := ansi.Strip(plain[n]), ansi.Strip(sel[n])
			if strings.TrimRight(want, " ") != strings.TrimRight(got, " ") {
				t.Errorf("truncate %v, line %d: the text differs\n unselected %q\n selected   %q", truncate, n, want, got)
			}
			if w := lipgloss.Width(sel[n]); truncate && n == 0 && w != 60 {
				t.Errorf("the selected title line is %d wide, want 60", w)
			}
		}
	}
}

func TestRenderResultRankAndScore(t *testing.T) {
	// The strip stands at the start of every line, as wide as the rank has
	// digits. A labelled rank is written inside it on the first line only,
	// then come the conversation's number and the title, and the score ends
	// the title line.
	keyword := index.Result{Title: "keyword hit", Score: 4.4884}
	blended := index.Result{Title: "blended hit", Score: 1.2, FusedScore: 0.0492}
	cases := []struct {
		name     string
		r        index.Result
		i        int
		maxScore float64
		want     string
	}{
		{"keyword score gets two decimals", keyword, 0, 4.4884, "1 37  keyword hit  (4.49)"},
		{"a rank without a label leaves a blank strip", keyword, 6, 4.4884, "  37  keyword hit  (4.49)"},
		{"a two-digit rank makes a two-cell strip", keyword, 14, 4.4884, "15 37  keyword hit  (4.49)"},
		{"fused score gets three decimals", blended, 1, 0.0492, "2 37  blended hit  (0.049)"},
		{"a blank one-cell strip and no score in browse mode", keyword, 14, 0, "  37  keyword hit"},
	}
	idx := map[string]int{"s1": 37}
	for _, c := range cases {
		r := c.r
		r.SessionID = "s1"
		r.BodySnippet = "an excerpt"
		lines := renderResult(c.i, r, false, 120, idx, c.maxScore, false)
		if got := ansi.Strip(lines[0]); got != c.want {
			t.Errorf("%s: the title line is %q, want %q", c.name, got, c.want)
		}
		// The rank is on the first line only; the other lines have a blank
		// strip of the same width, then the indent of the line.
		if len(lines) < 3 {
			t.Fatalf("%s: the result has %d lines, want three", c.name, len(lines))
		}
		for n, l := range lines[1:] {
			text := ansi.Strip(l)
			want := 3
			if c.maxScore > 0 {
				want = 2 + stripWidth(c.i+1)
			}
			if w := len(text) - len(strings.TrimLeft(text, " ")); w != want {
				t.Errorf("%s: line %d starts with %d spaces, want %d", c.name, n+1, w, want)
			}
			if strings.Contains(strings.TrimLeft(text, " "), "(") {
				t.Errorf("%s: the score is repeated on line %d", c.name, n+1)
			}
		}
	}
	// A three-digit rank makes a three-cell strip.
	three := keyword
	three.SessionID = "s1"
	threeLine := ansi.Strip(renderResult(99, three, false, 120, idx, 4.4884, false)[0])
	if !strings.HasPrefix(threeLine, "100 37 ") {
		t.Errorf("a three-cell strip starts with %q, want %q", threeLine, "100 37 ")
	}
}

func TestStripWidth(t *testing.T) {
	for n, want := range map[int]int{0: 1, 1: 1, 9: 1, 10: 2, 57: 2, 99: 2, 100: 3, 200: 3} {
		if got := stripWidth(n); got != want {
			t.Errorf("%d results: the strip is %d cells wide, want %d", n, got, want)
		}
	}
}

func TestStripRunsThroughList(t *testing.T) {
	// The strip runs through the whole list: the line after a result has it
	// too, in the color of that result, so it is not cut between two results.
	old := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(old) })

	m := newBrowseModel(t, 3, 20)
	for n := range m.results {
		m.results[n].Score = float64(3 - n)
		m.results[n].BodySnippet = "an excerpt"
	}
	m.maxScore = 3
	m.rebuildResultsView()
	lines := strings.Split(m.resultsVP.View(), "\n")
	stride := m.itemStride
	for n := 0; n < 3; n++ {
		row := background(lines[n*stride])
		for l := 0; l <= stride-1; l++ {
			if got := background(lines[n*stride+l]); got == "" || got != row {
				t.Errorf("result %d, line %d has the background %q, want the strip color %q", n, l, got, row)
			}
		}
	}
	// The next result has another score, so its strip has another color.
	if background(lines[stride]) == background(lines[2*stride]) {
		t.Error("the strip of the first result and of the second have the same color, want different ones")
	}
	// In browse mode the strip is blank, so the line after a result is empty.
	m.maxScore = 0
	m.rebuildResultsView()
	lines = strings.Split(m.resultsVP.View(), "\n")
	if strings.TrimSpace(lines[stride-1]) != "" {
		t.Errorf("in browse mode the line after a result is %q, want an empty line", lines[stride-1])
	}
}

// background returns the escape sequence that sets the background color at
// the start of a line, or "" when the line has none.
func background(line string) string {
	i := strings.Index(line, "48;2;")
	if i < 0 || !strings.HasPrefix(line[:i], "\x1b[") {
		return ""
	}
	if end := strings.Index(line[i:], "m"); end >= 0 {
		return line[i : i+end+1]
	}
	return ""
}

func TestRankLabelled(t *testing.T) {
	want := ""
	for n := 1; n <= 21; n++ {
		if rankLabelled(n) {
			want += fmt.Sprint(n, " ")
		}
	}
	if got := want; got != "1 2 3 5 10 15 20 " {
		t.Errorf("the labelled ranks up to 21 are %q", got)
	}
	if rankLabelled(4) || rankLabelled(6) {
		t.Error("ranks 4 and 6 must not be labelled")
	}
}

func TestRenderResultStripKeepsColor(t *testing.T) {
	// The strip keeps its own color on a selected row, where the rest of the
	// line is drawn in the color of the selection. Without a terminal
	// lipgloss leaves the colors out, so the test asks it for all of them.
	old := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(old) })

	r := index.Result{SessionID: "s1", Title: "a title", Score: 4.4884}
	plain := renderResult(0, r, false, 60, nil, 4.4884, true)
	sel := renderResult(0, r, true, 60, nil, 4.4884, true)
	for n := range plain {
		if len(sel) != len(plain) {
			t.Fatalf("the row has %d lines unselected and %d selected", len(plain), len(sel))
		}
		want, got := firstEscape(plain[n]), firstEscape(sel[n])
		if want == "" || want != got {
			t.Errorf("line %d: the strip starts with %q unselected and %q selected, want the same color", n, want, got)
		}
	}
	if len(plain) < 2 {
		t.Fatalf("the row has %d lines, want the strip on the title line and the line under it", len(plain))
	}
	// A rank without a label leaves the strip blank, so the title line and
	// the line under it start the same way.
	rank4 := index.Result{SessionID: "s1", Title: "a title", Score: 2}
	lines := renderResult(3, rank4, false, 60, nil, 4.4884, true)
	if firstEscape(lines[0]) != firstEscape(lines[1]) {
		t.Errorf("without a label the title line starts with %q and the next line with %q, want the same color", firstEscape(lines[0]), firstEscape(lines[1]))
	}
	// The rank is written inside the strip, with dark digits on its color.
	first := ansi.Strip(plain[0])
	if !strings.HasPrefix(first, "1 ") {
		t.Errorf("the title line starts with %q, want rank 1 inside the strip", first)
	}
	browse := renderResult(0, r, false, 60, nil, 0, true)
	if firstEscape(browse[0]) != "" {
		t.Errorf("in browse mode the strip starts with %q, want a blank cell", firstEscape(browse[0]))
	}
}

// firstEscape returns the first escape sequence of a line, or "" when the
// line has none.
func firstEscape(line string) string {
	if strings.HasPrefix(line, "\x1b[") {
		if end := strings.Index(line, "m"); end >= 0 {
			return line[:end+1]
		}
	}
	return ""
}

func TestCtrlSCyclesKindFilter(t *testing.T) {
	idx, err := index.Open(filepath.Join(t.TempDir(), "test.afterglow.idx"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { idx.Close() })
	m := newBrowseModel(t, 3, 20)
	m.idx = idx
	m.sessionIndexValid = true
	ctrlS := tea.KeyMsg{Type: tea.KeyCtrlS}

	// Three presses go through the three states and back to the first.
	for step, want := range []string{"", "subagents: hidden", "subagents: only", ""} {
		if got := m.headerView(); !strings.Contains(got, want) || (want == "" && strings.Contains(got, "subagents:")) {
			t.Fatalf("step %d: the status line is %q, want it to say %q", step, got, want)
		}
		m = press(m, ctrlS)
	}
	// The key also works while the search box is focused. The filter is on
	// "hidden" after the loop, so this press moves it to "only".
	m.input.Focus()
	m = press(m, ctrlS)
	if !strings.Contains(m.headerView(), "subagents: only") {
		t.Errorf("ctrl+s in the search box did not move the filter: %q", m.headerView())
	}
	for _, hint := range []string{m.footer()} {
		if !strings.Contains(hint, "ctrl+s") {
			t.Errorf("the footer does not name ctrl+s: %q", hint)
		}
	}
}

func TestRenderResultNamesKind(t *testing.T) {
	// The tag comes before the title on the first line, whether the row is
	// selected or not.
	for _, selected := range []bool{false, true} {
		lines := renderResult(0, index.Result{Title: "child", Kind: index.KindSubagent}, selected, 120, nil, 0, false)
		if len(lines) < 2 || !strings.Contains(lines[0], " subagent ") {
			t.Errorf("selected %v: a subagent session shows %q, want its tag before the title", selected, lines)
		}
		if !strings.Contains(lines[0], "child") {
			t.Errorf("selected %v: the title is missing from %q", selected, lines)
		}
		lines = renderResult(0, index.Result{Title: "child", Kind: index.KindAgenticFetch}, selected, 120, nil, 0, false)
		if len(lines) < 2 || !strings.Contains(lines[0], " agentic fetch ") {
			t.Errorf("selected %v: an agentic fetch shows %q, want its tag before the title", selected, lines)
		}
	}
	// No tag for a conversation the user started, and none in the line under the
	// title, where the tag was before.
	for _, selected := range []bool{false, true} {
		lines := renderResult(0, index.Result{Title: "top"}, selected, 120, nil, 0, false)
		for _, l := range lines {
			if strings.Contains(l, "subagent") || strings.Contains(l, "agentic fetch") {
				t.Errorf("selected %v: a conversation the user started shows %q, want no kind", selected, lines)
			}
		}
	}
	// Every result renders the same number of lines, selected or not.
	one := len(renderResult(0, index.Result{Title: "child", Kind: index.KindSubagent}, false, 120, nil, 0, false))
	two := len(renderResult(0, index.Result{Title: "top"}, true, 120, nil, 0, false))
	if one != two {
		t.Errorf("a subagent result has %d lines and a selected plain one %d, want the same count", one, two)
	}
}
