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
