package tui

import (
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/walles/twin"
)

// bubbleScreen implements twin.Screen for embedding moor inside a bubbletea
// pane. Instead of taking over the real terminal, it renders moor's cell grid
// to an ANSI string that bubbletea's View() can place inside a pane, and
// receives events from a channel that the host TUI feeds from its own Update.
//
// Double-buffering: moor writes to the back buffer (cells) via Clear/SetCell.
// Show() snapshots the back buffer into frontCells under the lock, so Render()
// always reads a complete, consistent frame — never a half-updated grid mid-
// redraw. This is the same pattern twin's terminalScreen uses (lastRendered
// snapshot taken inside Show/PrintLines, not during SetCell).
type bubbleScreen struct {
	mu sync.Mutex

	width  int
	height int

	// Back buffer: moor writes here via Clear/SetCell.
	cells [][]twin.StyledRune

	// Front buffer: Render() reads here. Swapped from cells by Show().
	frontCells [][]twin.StyledRune

	events chan twin.Event

	closed bool
	// moorDone is closed by the host once the moor goroutine has exited on
	// its own (user pressed q). Close() consults it to avoid spawning a
	// blocking sender that would leak when nobody is draining events.
	moorDone chan struct{}

	// version is bumped on every Show(). Render() skips work if version
	// hasn't changed since the last render.
	version             uint64
	lastRenderedVersion uint64
	cachedRender        string
}

func newBubbleScreen(width, height int) *bubbleScreen {
	if width < 1 {
		width = 1
	}
	if height < 1 {
		height = 1
	}
	s := &bubbleScreen{
		width:  width,
		height: height,
		// 160 matches moor's own UnixScreen buffer, which it comments as
		// "too-small-at-40" but still uses. A larger buffer means the
		// non-blocking sends in the event-forwarding path drop far less often
		// when the user holds a key down.
		events: make(chan twin.Event, 160),
	}
	grid := newCellGrid(width, height)
	s.cells = grid
	s.frontCells = copyCellGrid(grid)
	return s
}

func newCellGrid(width, height int) [][]twin.StyledRune {
	cells := make([][]twin.StyledRune, height)
	space := twin.StyledRune{Rune: ' ', Style: twin.StyleDefault}
	for row := range cells {
		cells[row] = make([]twin.StyledRune, width)
		for col := range cells[row] {
			cells[row][col] = space
		}
	}
	return cells
}

func copyCellGrid(src [][]twin.StyledRune) [][]twin.StyledRune {
	dst := make([][]twin.StyledRune, len(src))
	for row := range src {
		dst[row] = make([]twin.StyledRune, len(src[row]))
		copy(dst[row], src[row])
	}
	return dst
}

// Close marks the screen as closed and sends EventExit so a still-running
// moor goroutine can exit. Safe to call multiple times.
//
// If moor already exited on its own (moorDone closed), there is no reader on
// the events channel, so the exit event is dropped instead of spawning a
// goroutine that would block forever — this fixes a per-open-then-q-close
// goroutine leak. When moor is still alive, EventExit is sent with a short
// timeout bound so a full channel can't wedge Close().
func (s *bubbleScreen) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	done := s.moorDone
	s.mu.Unlock()
	if done != nil {
		select {
		case <-done:
			// moor already exited; nobody drains events. Drop the exit
			// event rather than leak a blocking-sender goroutine.
			return
		default:
		}
	}
	select {
	case s.events <- twin.EventExit{}:
	case <-time.After(50 * time.Millisecond):
		// Channel full and moor not draining within 50ms; drop rather
		// than block indefinitely. moor will still exit when it finishes
		// its current work or when the host tears it down.
	}
}

// Clear resets the back buffer to spaces. The grid is reused across frames
// (moor calls Clear once per render cycle) and filled with a cached space
// rune rather than reallocated, to avoid per-frame allocation churn.
func (s *bubbleScreen) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	space := twin.StyledRune{Rune: ' ', Style: twin.StyleDefault}
	if len(s.cells) < s.height {
		s.cells = make([][]twin.StyledRune, s.height)
	}
	s.cells = s.cells[:s.height]
	for row := 0; row < s.height; row++ {
		if cap(s.cells[row]) < s.width {
			s.cells[row] = make([]twin.StyledRune, s.width)
		} else {
			s.cells[row] = s.cells[row][:s.width]
		}
		for col := range s.cells[row] {
			s.cells[row][col] = space
		}
	}
}

// SetCell places a styled rune at (column, row) in the back buffer.
func (s *bubbleScreen) SetCell(column int, row int, styledRune twin.StyledRune) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if column < 0 || row < 0 || column >= s.width || row >= s.height {
		return styledRune.Width()
	}
	w := styledRune.Width()
	if column+w > s.width {
		s.cells[row][column] = twin.StyledRune{Rune: ' ', Style: styledRune.Style}
		return w
	}
	s.cells[row][column] = styledRune
	return w
}

// GetCell returns the styled rune at (column, row) from the back buffer.
func (s *bubbleScreen) GetCell(column int, row int) twin.StyledRune {
	s.mu.Lock()
	defer s.mu.Unlock()
	if column < 0 || row < 0 || column >= s.width || row >= s.height {
		return twin.StyledRune{Rune: ' ', Style: twin.StyleDefault}
	}
	return s.cells[row][column]
}

// Show snapshots the back buffer into the front buffer and bumps the version.
// This is the only point where frontCells is updated, so Render() always sees
// a complete frame — never a partial redraw mid-SetCell.
func (s *bubbleScreen) Show() {
	s.mu.Lock()
	s.frontCells = copyCellGrid(s.cells)
	s.version++
	s.mu.Unlock()
}

// PrintLines is like Show but only renders the first N lines. We treat it the
// same as Show since the host viewport handles clipping.
func (s *bubbleScreen) PrintLines(lineCountToShow int) {
	s.Show()
}

// Size returns the screen dimensions.
func (s *bubbleScreen) Size() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.width, s.height
}

// TerminalBackground returns nil (unknown).
func (s *bubbleScreen) TerminalBackground() *twin.Color {
	return nil
}

// Events returns the channel the host feeds twin events into.
func (s *bubbleScreen) Events() chan twin.Event {
	return s.events
}

// PauseAndCall is a no-op for the embedded screen.
func (s *bubbleScreen) PauseAndCall(run func() error) error {
	return run()
}

// SetProgress is a no-op; the embedded screen has no terminal progress bar to
// drive. Required by twin.Screen (OSC 9;4); the host TUI owns the terminal.
func (s *bubbleScreen) SetProgress(state twin.ProgressState, percent int) {
}

// resize updates the screen dimensions, reallocates both buffers, and sends
// EventResize so moor redraws. The render cache is invalidated so Render()
// doesn't return stale content at the old dimensions.
func (s *bubbleScreen) resize(width, height int) {
	if width < 1 {
		width = 1
	}
	if height < 1 {
		height = 1
	}
	s.mu.Lock()
	s.width = width
	s.height = height
	s.cells = newCellGrid(width, height)
	s.frontCells = newCellGrid(width, height)
	s.lastRenderedVersion = s.version + 1 // force re-render on next Render()
	s.cachedRender = ""
	s.mu.Unlock()
	// Block briefly rather than drop silently: a dropped EventResize leaves
	// moor rendering at stale dimensions until the next event unblocks it.
	select {
	case s.events <- twin.EventResize{}:
	case <-time.After(50 * time.Millisecond):
	}
}

// Render converts the front buffer to an ANSI string for bubbletea's View.
//
// Mirrors twin.UnixScreen's renderLine/renderWithNewline:
//   - Wide runes (CJK, emoji) occupy 2 cells; the continuation cell is hidden.
//   - Trailing whitespace is stripped per-line with background-color awareness.
//   - Style transitions use Style.RenderUpdateFrom for minimal escape output.
//   - \x1b[K (clear-to-EOL) after short lines prevents stale content bleed.
//
// Caching: if version hasn't changed since the last call, returns cached output.
func (s *bubbleScreen) Render() string {
	s.mu.Lock()
	if s.version == s.lastRenderedVersion {
		s.mu.Unlock()
		return s.cachedRender
	}
	cells := s.frontCells
	height := s.height
	width := s.width
	s.mu.Unlock()

	const colorCount = twin.ColorCount24bit

	var b strings.Builder
	lastStyle := twin.StyleDefault
	for row := 0; row < height; row++ {
		if cells == nil || row >= len(cells) {
			break
		}
		line := cells[row]

		// Strip trailing whitespace, tracking the background color of the
		// trailing run so \x1b[K clears with the right background.
		trailerBg := twin.ColorDefault
		trailerBgSet := false
		lastSig := len(line) - 1
		for ; lastSig >= 0; lastSig-- {
			cell := line[lastSig]
			if cell.Rune != ' ' && cell.Rune != 0 {
				break
			}
			bg := cell.Style.Background()
			if bg == twin.ColorDefault {
				break
			}
			if !trailerBgSet {
				trailerBg = bg
				trailerBgSet = true
			}
			if bg != trailerBg {
				break
			}
		}

		lineLen := lastSig + 1
		for col := 0; col < lineLen; col++ {
			// Skip hidden continuation cells (second cell of a wide rune).
			if col > 0 && line[col-1].Width() == 2 {
				continue
			}

			cell := line[col]
			style := cell.Style
			if style != lastStyle {
				b.WriteString(style.RenderUpdateFrom(lastStyle, colorCount))
				lastStyle = style
			}
			r := cell.Rune
			if r == 0 || (!unicode.IsPrint(r) && r != 0xa0) {
				r = ' '
			}
			b.WriteRune(r)
		}

		if lastStyle != twin.StyleDefault {
			b.WriteString("\x1b[m")
			lastStyle = twin.StyleDefault
		}

		if lineLen < width {
			b.WriteString("\x1b[K")
		}

		b.WriteByte('\n')
	}

	result := strings.TrimRight(b.String(), "\n")
	s.mu.Lock()
	s.cachedRender = result
	s.lastRenderedVersion = s.version
	s.mu.Unlock()
	return result
}
