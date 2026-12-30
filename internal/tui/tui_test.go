package tui

import (
	"context"
	"fmt"
	"testing"

	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"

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
