package tui

import (
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// spinner is a tiny self-contained loading indicator.
type spinner struct {
	frames []string
	idx    int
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

func (s spinner) view() string {
	frame := s.frames[s.idx]
	return fmt.Sprintf("%s working…", frame)
}
