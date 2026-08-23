package tui

import (
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// spinner is a tiny self-contained loading indicator with progress note.
type spinner struct {
	frames []string
	idx    int
	done   int
	total  int
	title  string
}

type spinnerTick time.Time

func newSpinner() spinner {
	return spinner{frames: []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}}
}

func (s spinner) tick() tea.Cmd {
	return tea.Tick(time.Millisecond*80, func(t time.Time) tea.Msg {
		return spinnerTick(t)
	})
}

func (s spinner) update() (spinner, []tea.Cmd) {
	s.idx = (s.idx + 1) % len(s.frames)
	return s, nil
}

func (s spinner) note(done, total int, title string) {
	s.done = done
	s.total = total
	s.title = title
}

func (s spinner) view() string {
	frame := s.frames[s.idx]
	if s.total > 0 {
		return fmt.Sprintf("%s indexing %d/%d %s", frame, s.done, s.total, truncate(s.title, 50))
	}
	return fmt.Sprintf("%s working…", frame)
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
