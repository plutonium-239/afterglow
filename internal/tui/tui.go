// Package tui is a bubbletea front-end for browsing and searching a crush.db
// conversation index. It presents a two-pane layout: a search pane on the left
// and a conversation pane on the right that grows to full terminal height when a
// conversation is opened. The conversation view is delegated to crush itself
// (`crush session show <id>`) rather than re-rendered by hand; press `m` to
// page through it with moor for battle-tested search and filtering.
package tui

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/atotto/clipboard"
	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/creack/pty"
	ptruncate "github.com/muesli/reflow/truncate"
	"github.com/walles/moor/v2/pkg/moor"
	"github.com/walles/moor/v2/twin"

	"afterglow/internal/crushdb"
	"afterglow/internal/index"
)

// phase controls the active screen.
type phase int

const (
	phaseLoading phase = iota // building the index
	phaseBrowse               // two-pane search + detail
)

// focus identifies which pane receives navigation keys.
type focus int

const (
	focusSearch focus = iota // search box + results list
	focusDetail              // conversation view
)

const (
	debounceDelay    = 160 * time.Millisecond
	defaultListCap   = 200
	detailProportion = 0.7 // right pane width fraction when a conversation is open
	searchH          = 2   // rows occupied by the (bordered) search box
)

// Palette. Centralized so the whole UI shares one consistent color language.
var (
	colFg      = lipgloss.Color("#e6e1ef")
	colDim     = lipgloss.Color("#6b6480")
	colDimmer  = lipgloss.Color("#4a4660")
	colAccent  = lipgloss.Color("#ff8cf0")
	colAccent2 = lipgloss.Color("#8db5ff")
	colCyan    = lipgloss.Color("#6be3d6")
	colYellow  = lipgloss.Color("#ffe06b")
	colGreen   = lipgloss.Color("#9ddc6a")
	colRed     = lipgloss.Color("#ff7a7a")
	colOrange  = lipgloss.Color("#ffb86b")
	colPurple  = lipgloss.Color("#b78bff")
	paneBorder = lipgloss.Color("#3a3650")

	styleAppTitle = lipgloss.NewStyle().Foreground(colAccent).Bold(true)
	styleBrand    = lipgloss.NewStyle().Foreground(colYellow).Bold(true)
	styleDim      = lipgloss.NewStyle().Foreground(colDim)
	styleDimmer   = lipgloss.NewStyle().Foreground(colDimmer)
	styleTitle    = lipgloss.NewStyle().Foreground(colFg).Bold(true)
	styleTitleHi  = lipgloss.NewStyle().Foreground(colFg).Bold(true)
	styleMeta     = lipgloss.NewStyle().Foreground(colDim)
	styleScore    = lipgloss.NewStyle().Foreground(colOrange).Faint(true)
	styleRank     = lipgloss.NewStyle().Foreground(lipgloss.Color("#9a93b0")).Bold(true)
	styleSel      = lipgloss.NewStyle().Bold(true).Background(lipgloss.Color("#4f46e5")).Foreground(lipgloss.Color("#ffffff"))
	styleBar      = lipgloss.NewStyle().Foreground(colAccent2)
	styleMatch    = lipgloss.NewStyle().Foreground(colYellow).Bold(true)
	styleCounter  = lipgloss.NewStyle().Foreground(colCyan)
	styleSearch   = lipgloss.NewStyle().Border(lipgloss.NormalBorder(), false, false, true, false).
			BorderForeground(paneBorder)
	stylePrompt   = lipgloss.NewStyle().Foreground(colAccent).Bold(true)
	styleHint     = lipgloss.NewStyle().Foreground(colDim)
	styleHintKey  = lipgloss.NewStyle().Foreground(colPurple).Bold(true)
	stylePill     = lipgloss.NewStyle().Foreground(colFg).Background(lipgloss.Color("#2c2740"))
	styleTreeConn = lipgloss.NewStyle().Foreground(colDimmer)
	styleTreePath = lipgloss.NewStyle().Foreground(colAccent2)
)

// Model is the root bubbletea model.
type Model struct {
	phase phase

	src  *crushdb.DB
	idx  *index.Index
	path string
	// dataDir is the directory containing the source crush.db, passed to crush
	// subcommands via --data-dir so `crush session show`/`--session` resolve
	// against the same database afterglow is reading (important when the user
	// opens a crush.db that isn't crush's default ~/.crush).
	dataDir string

	// buildCancel cancels an in-flight index Build. Called on quit so the Build
	// goroutine doesn't outlive the program.
	buildCancel context.CancelFunc

	// loading
	spinner spinner

	// search / results
	input       textinput.Model
	results     []index.Result
	selected    int
	itemStride  int // rows per result item (rendered lines + 1 separator)
	resultsVP   viewport.Model
	needScroll  bool

	// debounced search
	pending   string // query typed but not yet executed
	searchSeq uint64
	lastQuery string // last query actually executed

	// detail — the conversation pane is an embedded moor pager, not a
	// viewport. moor.PageFromStreamWithScreen runs in a goroutine and
	// renders into a bubbleScreen; we feed it key/mouse events from
	// bubbletea's Update and read the rendered string in View.
	// detailCancel cancels an in-flight `crush session show` fetch. Called when
	// the detail pane closes (esc/backspace/reopen) so the subprocess is killed
	// instead of running to its 30s deadline.
	detailCancel  context.CancelFunc
	detailScreen   *bubbleScreen
	detailID       string        // session UUID (the index key, also accepted by crush)
	detailCrushID  string        // short crush hash id for display, from crush session show
	detailTitle    string
	detailMeta     string // "#N" — shown before the title
	detailMeta2    string // "date  ·  messages  ·  id" — shown after the title
	detailMetaRow  index.SessionMeta // cached from openDetail; reused when the crush id arrives
	detailOpen     bool
	focus          focus

	width, height int
	leftW, rightW int

	err    error
	status string // transient status line (e.g. crush exit message)

	// sessionIndex maps session_id → stable 1-based position in the full
	// (unfiltered) conversation list, so search results can display their
	// original index rather than a filtered 1,2,3,4. sessionIndexValid is
	// false when the map needs rebuilding (after Build adds sessions).
	sessionIndex      map[string]int
	sessionIndexValid bool
	// sessionCountVal caches the indexed-session count shown in the header.
	// Invalidated after Build; headerView is called twice per frame so caching
	// avoids ~120 count queries/second.
	sessionCountVal    int64
	sessionCountValid  bool
	// maxScore is the highest retrieval score in the current results, used for
	// the red→green score colormap.
	maxScore float64
}

// New constructs the root model. src must be open; idx is opened by the caller.
func New(src *crushdb.DB, idx *index.Index, dbPath string) Model {
	ti := textinput.New()
	ti.Prompt = ""
	ti.Placeholder = "search conversations  (e.g. sidebar navigation, drizzle schema)…"
	ti.PlaceholderStyle = styleDim
	ti.CharLimit = 200
	ti.TextStyle = lipgloss.NewStyle().Foreground(colFg)
	ti.Cursor.Style = lipgloss.NewStyle().Foreground(colAccent)
	ti.Focus()

	return Model{
		phase:     phaseLoading,
		src:       src,
		idx:       idx,
		path:      dbPath,
		dataDir:   filepath.Dir(dbPath),
		input:     ti,
		resultsVP: viewport.New(0, 0),
		spinner:   newSpinner(),
	}
}

// Init starts the index build and the loading spinner.
func (m Model) Init() tea.Cmd {
	return tea.Batch(m.spinner.tick(), startIndexBuild(m))
}

// moorTickMsg triggers a re-render of the detail pane so the embedded moor
// pager's latest output is picked up from the bubbleScreen. Without this,
// bubbletea wouldn't know moor called Show() inside its goroutine.
type moorTickMsg struct{}

func moorTick() tea.Cmd {
	return tea.Tick(16*time.Millisecond, func(time.Time) tea.Msg {
		return moorTickMsg{}
	})
}

// --- messages -------------------------------------------------------------

type indexBuildMsg struct {
	built  int
	num    int64 // total indexed sessions after this build
	err    error
}

// searchTriggerMsg carries the debounce sequence number; Update only runs the
// search if it matches the latest scheduled sequence (so fast typing keeps
// rescheduling instead of firing multiple searches).
type searchTriggerMsg struct{ seq uint64 }

// moorContentMsg carries the fetched `crush session show` output that will be
// piped into moor via PageFromStreamWithScreen. The "ID:" line inside it gives
// us the short crush hash id for display.
type moorContentMsg struct {
	id      string
	content string
	err     error
}

// moorDoneMsg is delivered when the embedded moor pager exits (user pressed q).
// id identifies the session whose moor exited, so a stale done message from a
// previously-closed session is ignored (tearing it down would clobber the new one).
type moorDoneMsg struct {
	id  string
	err error
}

func startIndexBuild(m Model) tea.Cmd {
	ctx, cancel := context.WithCancel(context.Background())
	m.buildCancel = cancel
	return func() tea.Msg {
		built, err := m.idx.Build(ctx, m.src)
		if err != nil {
			return indexBuildMsg{built: built, err: err}
		}
		num, _ := m.idx.Stats()
		return indexBuildMsg{built: built, num: num}
	}
}

// scheduleSearch arms the debounce timer, returning a command that fires after
// debounceDelay. Each call bumps the sequence so only the most recent tick
// wins.
func (m *Model) scheduleSearch() tea.Cmd {
	m.searchSeq++
	seq := m.searchSeq
	return tea.Tick(debounceDelay, func(time.Time) tea.Msg {
		return searchTriggerMsg{seq: seq}
	})
}

// --- Update ---------------------------------------------------------------

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.layout()
		return m, nil

	case spinnerTick:
		var cmds []tea.Cmd
		m.spinner, cmds = m.spinner.update()
		if m.phase == phaseLoading {
			cmds = append(cmds, m.spinner.tick())
		}
		return m, tea.Batch(cmds...)

	case indexBuildMsg:
		if msg.err != nil {
			m.err = msg.err
		}
		m.phase = phaseBrowse
		// Build may have added sessions: invalidate caches so they repopulate.
		m.sessionIndexValid = false
		// Pre-cache the session count from the build result so headerView doesn't
		// hit the index on every frame.
		if msg.err == nil {
			m.sessionCountVal = msg.num
			m.sessionCountValid = true
		}
		m.runSearch() // initial browse list (empty query → recent)
		m.rebuildResultsView()
		return m, nil

	case searchTriggerMsg:
		if m.phase != phaseBrowse {
			return m, nil
		}
		if msg.seq != m.searchSeq {
			return m, nil
		}
		m.runSearch()
		m.rebuildResultsView()
		return m, nil

	case moorContentMsg:
		// crush session show output arrived; pipe it into moor.
		if m.detailID != msg.id {
			return m, nil // stale
		}
		if msg.err != nil {
			m.status = "crush session show failed: " + msg.err.Error()
			return m.closeDetail(), nil
		}
		if id := parseCrushID(msg.content); id != "" {
			m.detailCrushID = truncID(id)
		}
		// Reuse the meta cached in openDetail; only the crush id changed, so no
		// need to re-query SessionHeader.
		m.rebuildDetailMeta2With(m.detailMetaRow)
		// Start the embedded moor pager in a goroutine.
		w := max(10, m.rightW-2)
		h := max(1, m.height-1-1-2)
		screen := newBubbleScreen(w, h)
		screen.moorDone = make(chan struct{})
		m.detailScreen = screen
		content := msg.content
		startMoor := func() tea.Msg {
			err := moor.PageFromStreamWithScreen(
				strings.NewReader(content),
				screen,
				moor.Options{NoLineNumbers: true, WrapLongLines: true},
			)
			// Signal moor's exit to screen.Close(): once closed, Close drops
			// EventExit instead of spawning a blocking-sender goroutine that
			// would leak (nobody drains events after moor returns).
			close(screen.moorDone)
			return moorDoneMsg{id: msg.id, err: err}
		}
		// Start moor in a goroutine and a render tick so bubbletea picks up
		// moor's Show() calls.
		return m, tea.Batch(startMoor, moorTick())

	case moorDoneMsg:
		// Ignore stale done messages from a previously-closed session —
		// its goroutine exits when openDetail tears down the old screen,
		// and that done message must not close the newly-opened one.
		if msg.id != m.detailID {
			return m, nil
		}
		if msg.err != nil {
			m.status = "moor error: " + msg.err.Error()
		} else {
			m.status = ""
		}
		return m.closeDetail(), nil

	case moorTickMsg:
		// Re-render the detail pane if moor is still active. The tick
		// continues until moor exits.
		if m.detailScreen != nil {
			return m, moorTick()
		}
		return m, nil

	case crushExitMsg:
		if msg.err != nil {
			m.status = "crush exited with error: " + msg.err.Error()
		} else {
			m.status = "resumed from crush"
		}
		return m, nil
	}

	if m.phase == phaseLoading {
		return m, nil
	}
	// Mouse first so clicks/scroll route regardless of keyboard focus.
	if mm, ok := msg.(tea.MouseMsg); ok {
		return m.handleMouse(mm)
	}
	return m.updateBrowse(msg)
}

func (m Model) updateBrowse(msg tea.Msg) (tea.Model, tea.Cmd) {
	kmsg, isKey := msg.(tea.KeyMsg)
	if isKey {
		s := kmsg.String()
		// When the detail pane (moor) is focused, forward most keys to moor
		// via handleDetailKeys. Only intercept ctrl-key shortcuts moor
		// doesn't use, and ctrl+c (always quit). moor handles q, esc,
		// backspace, etc. internally.
		if m.focus == focusDetail && m.detailOpen {
			switch s {
			case "ctrl+c":
				return m.quit()
			case "ctrl+o":
				if id, ok := m.currentSessionID(); ok {
					return m.openInCrush(id)
				}
				return m, nil
			case "ctrl+y":
				return m.copySessionID()
			case "tab":
				m.focus = focusSearch
				m.input.Focus()
				return m, nil
			}
			return m.handleDetailKeys(kmsg)
		}

		// Search pane / no detail open: standard afterglow key handling.
		// q is "quit" only when not typing into the search box.
		if s == "q" && !m.input.Focused() {
			return m.quit()
		}
		// backspace closes the detail pane (if open) or focuses the input.
		if s == "backspace" {
			if !m.input.Focused() {
				if m.detailOpen {
					return m.closeDetail(), nil
				}
				m.input.Focus()
				return m, nil
			}
			// input focused: fall through so textinput deletes a character.
		}
		switch s {
		case "ctrl+c":
			return m.quit()
		case "tab":
			if m.detailOpen {
				m.focus = focusDetail
				m.input.Blur()
			}
			return m, nil
		case "esc":
			return m.handleEsc(), nil
		case "ctrl+o":
			if id, ok := m.currentSessionID(); ok {
				return m.openInCrush(id)
			}
			return m, nil
		case "ctrl+y", "y":
			if m.input.Focused() {
				break
			}
			return m.copySessionID()
		}
	}

	// Search pane navigation.
	if isKey && m.focus == focusSearch {
		switch kmsg.String() {
		case "/", "ctrl+f":
			m.input.Focus()
			return m, nil
		case "ctrl+j", "down":
			m.moveSelection(1)
			return m, nil
		case "ctrl+k", "up":
			m.moveSelection(-1)
			return m, nil
		case "enter":
			if len(m.results) > 0 {
				return m.openDetail(m.results[m.selected].SessionID)
			}
		case "ctrl+down":
			m.resultsVP.HalfViewDown()
			return m, nil
		case "ctrl+up":
			m.resultsVP.HalfViewUp()
			return m, nil
		}
	}

	// Forward printable/edit keys to the text input. If the input was blurred,
	// a printable rune re-focuses it first so typing always works.
	var cmd tea.Cmd
	if isKey && !m.input.Focused() && kmsg.Type == tea.KeyRunes && len(kmsg.Runes) > 0 {
		m.input.Focus()
	}
	m.input, cmd = m.input.Update(msg)
	if m.input.Value() != m.pending {
		m.pending = m.input.Value()
		cmd = tea.Batch(cmd, m.scheduleSearch())
	}
	return m, tea.Batch(cmd)
}

// closeDetail closes the conversation pane and returns focus to the search
// list, expanding it back to full width. It is the single owner of the
// bubbleScreen lifecycle: closeDetail calls screen.Close() (which sends
// EventExit to unblock the moor goroutine) whether moor exited on its own
// (user pressed q) or the user closed the pane (esc). moor no longer closes
// the caller-supplied screen itself.
func (m Model) closeDetail() Model {
	if m.detailScreen != nil {
		m.detailScreen.Close()
		m.detailScreen = nil
	}
	if m.detailCancel != nil {
		m.detailCancel()
		m.detailCancel = nil
	}
	m.detailOpen = false
	m.focus = focusSearch
	m.input.Focus()
	m.layout()
	return m
}

// handleEsc closes the conversation view ("back to search"); when already in
// the search pane it first blurs the input, then re-focuses it on a second Esc.
func (m Model) handleEsc() Model {
	if m.focus == focusDetail || m.detailOpen {
		return m.closeDetail()
	}
	if m.input.Focused() {
		m.input.Blur()
	} else {
		m.input.Focus()
	}
	return m
}

func (m Model) quit() (tea.Model, tea.Cmd) {
	if m.buildCancel != nil {
		m.buildCancel()
	}
	if m.detailCancel != nil {
		m.detailCancel()
	}
	return m, tea.Quit
}

// --- mouse ----------------------------------------------------------------

// crushExitMsg is delivered when an external `crush --session` run via
// tea.ExecProcess returns control to afterglow.
type crushExitMsg struct{ err error }

// handleMouse routes a mouse event to the pane under the cursor.
func (m Model) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	panesTop := lipgloss.Height(m.headerView())
	inResults := func(y int) bool {
		return y >= panesTop+searchH
	}
	onRight := msg.X >= m.leftW

	switch {
	case msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonWheelUp:
		if onRight && m.detailOpen && m.detailScreen != nil {
			m.detailScreen.Events() <- twin.NewEventMouse(twin.MouseWheelUp)
		} else {
			m.resultsVP.LineUp(3)
		}
		return m, nil
	case msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonWheelDown:
		if onRight && m.detailOpen && m.detailScreen != nil {
			m.detailScreen.Events() <- twin.NewEventMouse(twin.MouseWheelDown)
		} else {
			m.resultsVP.LineDown(3)
		}
		return m, nil
	}

	// Left click.
	if msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonLeft {
		m.status = ""
		if onRight && m.detailOpen {
			m.focus = focusDetail
			m.input.Blur()
			return m, nil
		}
		if msg.Y < panesTop {
			return m, nil // header
		}
		if !inResults(msg.Y) {
			// search box area → focus the search input
			m.focus = focusSearch
			m.input.Focus()
			return m, nil
		}
		row := msg.Y - (panesTop + searchH)
		idx := m.resultIndexAt(row)
		if idx < 0 {
			return m, nil
		}
		m.selected = idx
		m.needScroll = true
		m.rebuildResultsView()
		return m.openDetail(m.results[idx].SessionID)
	}

	// Right click → open the session in an external crush process.
	if msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonRight {
		if onRight && m.detailOpen && m.detailID != "" {
			return m.openInCrush(m.detailID)
		}
		if !onRight && inResults(msg.Y) {
			row := msg.Y - (panesTop + searchH)
			if idx := m.resultIndexAt(row); idx >= 0 {
				return m.openInCrush(m.results[idx].SessionID)
			}
		}
	}
	return m, nil
}

// resultIndexAt maps a viewport-relative row in the results list to a result
// index, or -1 if it lands on empty space.
func (m Model) resultIndexAt(row int) int {
	if row < 0 || m.itemStride == 0 || len(m.results) == 0 {
		return -1
	}
	line := row + m.resultsVP.YOffset
	idx := line / m.itemStride
	if idx < 0 || idx >= len(m.results) {
		return -1
	}
	return idx
}

// currentSessionID returns the session currently being viewed (if the detail
// pane is open) or the selected result, so shortcuts act on the obvious target.
func (m Model) currentSessionID() (string, bool) {
	if m.detailOpen && m.detailID != "" {
		return m.detailID, true
	}
	if len(m.results) > 0 && m.selected >= 0 && m.selected < len(m.results) {
		return m.results[m.selected].SessionID, true
	}
	return "", false
}

// openInCrush suspends afterglow and runs `crush --session <id>` in the current
// terminal, resuming when crush exits. --data-dir is passed so crush resolves
// the session against the same database afterglow is reading.
func (m Model) openInCrush(sessionID string) (tea.Model, tea.Cmd) {
	path, err := exec.LookPath("crush")
	if err != nil {
		m.status = "crush not found on PATH"
		return m, nil
	}
	m.status = ""
	cmd := exec.Command(path, "--session", sessionID, "--data-dir", m.dataDir)
	return m, tea.ExecProcess(cmd, func(err error) tea.Msg {
		return crushExitMsg{err: err}
	})
}

// copySessionID copies the current session's id to the system clipboard. The
// crush short hash is preferred (it's what crush shows and accepts); the full
// UUID is used as a fallback and is also accepted by `crush session show` and
// `crush --session`.
func (m Model) copySessionID() (tea.Model, tea.Cmd) {
	id, ok := m.currentSessionID()
	if !ok {
		return m, nil
	}
	copyID := id
	if m.detailOpen && m.detailCrushID != "" {
		copyID = m.detailCrushID
	} else if h := crushdb.HashID(id); h != "" {
		copyID = truncID(h)
	}
	if err := clipboard.WriteAll(copyID); err != nil {
		m.status = "copy failed: " + err.Error()
	} else {
		m.status = "copied session id: " + copyID
	}
	return m, nil
}

// handleDetailKeys forwards keyboard events to the embedded moor pager. moor
// handles all scrolling, search, filtering, and quitting internally; we just
// translate and send. ctrl-key shortcuts (ctrl+o, ctrl+y, tab) are intercepted
// in updateBrowse before this is called.
func (m Model) handleDetailKeys(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.detailScreen == nil {
		return m, nil
	}

	// For coalesced rune events (e.g. "jjj" from holding j), send each rune
	// individually so moor sees them all.
	if k.Type == tea.KeyRunes && len(k.Runes) > 1 {
		sendRunesToMoor(m.detailScreen, k.Runes)
		return m, nil
	}

	// Single key: translate and send.
	if ev := teaKeyToTwinEvent(k); ev != nil {
		select {
		case m.detailScreen.Events() <- ev:
		default:
		}
	}
	return m, nil
}

// openDetail loads the conversation into the right pane by fetching
// `crush session show` output and piping it into an embedded moor pager.
func (m Model) openDetail(sessionID string) (tea.Model, tea.Cmd) {
	// Tear down any previously-open detail so the pane shows the loading
	// text instead of stale content while the new session fetches.
	if m.detailScreen != nil {
		m.detailScreen.Close()
		m.detailScreen = nil
	}
	meta, err := m.idx.SessionHeader(sessionID)
	if err != nil {
		m.err = err
		return m, nil
	}
	m.detailID = sessionID
	m.detailCrushID = truncID(crushdb.HashID(sessionID))
	// Build header components: index goes before the title, the rest after.
	idxStr := ""
	if n, ok := m.sessionIndex[sessionID]; ok {
		idxStr = fmt.Sprintf("#%d", n)
	}
	m.detailTitle = meta.Title
	m.detailMeta = idxStr
	m.detailMetaRow = meta
	m.rebuildDetailMeta2With(meta)
	m.detailOpen = true
	m.focus = focusDetail
	m.input.Blur()
	m.layout()
	// Fetch crush session show output via PTY. Size the PTY to the detail
	// pane width (capped at 120) so crush wraps to what will actually be
	// displayed — moor's WrapLongLines handles re-wrapping on resize.
	cols := max(10, m.rightW-2)
	if cols > 120 {
		cols = 120
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.detailCancel = cancel
	return m, m.fetchSessionShow(ctx, sessionID, cols)
}

// rebuildDetailMeta2With recomputes the "date · messages · id" suffix of the
// detail header from an already-fetched SessionMeta, using the crush short hash
// id once known.
func (m *Model) rebuildDetailMeta2With(meta index.SessionMeta) {
	id := m.detailCrushID
	if id == "" {
		id = truncID(crushdb.HashID(m.detailID))
	}
	m.detailMeta2 = fmt.Sprintf("%s  ·  %d messages  ·  %s",
		index.FormatTime(meta.CreatedAt), meta.MessageCount, id)
}

// fetchSessionShow runs `crush session show <id> --data-dir <dir>` on a PTY
// sized to the detail pane so crush wraps to min(paneWidth, 120) and emits ANSI
// colors natively. The output is piped into moor via PageFromStreamWithScreen.
// ctx cancels the fetch (killing the crush subprocess) when the detail pane
// closes before the fetch completes.
func (m Model) fetchSessionShow(ctx context.Context, sessionID string, cols int) tea.Cmd {
	return func() tea.Msg {
		select {
		case <-ctx.Done():
			return moorContentMsg{id: sessionID, err: ctx.Err()}
		default:
		}
		path, err := exec.LookPath("crush")
		if err != nil {
			return moorContentMsg{id: sessionID, err: fmt.Errorf("crush not found on PATH: %w", err)}
		}
		cmd := exec.CommandContext(ctx, path, "session", "show", sessionID, "--data-dir", m.dataDir)
		out, err := runOnPty(ctx, cmd, cols)
		if err != nil {
			return moorContentMsg{id: sessionID, err: err}
		}
		return moorContentMsg{id: sessionID, content: string(out)}
	}
}

// runOnPty runs cmd on a pseudo-terminal sized cols×rows and returns everything
// the child writes. Rows are set very large so crush never spawns its own pager.
// See AGENTS.md for the full rationale. ctx cancels the child process and
// unblocks the read loop.
func runOnPty(ctx context.Context, cmd *exec.Cmd, cols int) ([]byte, error) {
	if cols < 40 {
		cols = 40
	}
	const ptyRows = 10000
	ptyFile, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(cols), Rows: uint16(ptyRows)})
	if err != nil {
		return nil, fmt.Errorf("start crush on pty: %w", err)
	}
	defer ptyFile.Close() // guard against fd leaks on panic between branches

	type readResult struct {
		out []byte
		err error
	}
	resultCh := make(chan readResult, 1)
	go func() {
		var out []byte
		buf := make([]byte, 8192)
		for {
			n, err := ptyFile.Read(buf)
			if n > 0 {
				out = append(out, buf[:n]...)
			}
			if err != nil {
				resultCh <- readResult{out: out, err: err}
				return
			}
		}
	}()

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	const deadline = 30 * time.Second
	timer := time.NewTimer(deadline)
	defer timer.Stop()
	select {
	case r := <-resultCh:
		_ = ptyFile.Close()
		<-waitCh
		if r.err != nil && len(r.out) == 0 {
			return nil, fmt.Errorf("crush session show: %w", r.err)
		}
		return r.out, nil
	case err := <-waitCh:
		_ = ptyFile.Close()
		r := <-resultCh
		_ = err
		if len(r.out) == 0 && r.err != nil {
			return nil, fmt.Errorf("crush session show: %w", r.err)
		}
		return r.out, nil
	case <-timer.C:
		_ = cmd.Process.Kill()
		_ = ptyFile.Close()
		<-waitCh
		r := <-resultCh
		return r.out, fmt.Errorf("crush session show timed out after %s", deadline)
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		_ = ptyFile.Close()
		<-waitCh
		r := <-resultCh
		return r.out, ctx.Err()
	}
}

// parseCrushID extracts the short crush hash id from the "ID:" header line that
// `crush session show` prints. Empty if not found (we fall back to HashID).
var crushIDRe = regexp.MustCompile(`(?m)^ID:\s+(\S+)`)

func parseCrushID(show string) string {
	if m := crushIDRe.FindStringSubmatch(show); len(m) >= 2 {
		return m[1]
	}
	return ""
}

// truncID shortens a crush hash id to 12 hex chars — the length crush prints in
// its `session show` ID: heading. Used for both display and clipboard so the
// user sees and copies the same id.
func truncID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// --- layout ---------------------------------------------------------------

func (m *Model) layout() {
	if m.width == 0 || m.height == 0 {
		return
	}
	const footerH = 1

	if m.detailOpen {
		// Header moves into the LEFT pane only, so the right (conversation)
		// pane gets the full terminal height.
		m.rightW = max(20, int(float64(m.width)*detailProportion))
		m.leftW = m.width - m.rightW
		if m.leftW < 16 {
			m.leftW = 16
			m.rightW = m.width - m.leftW
		}
		// Now that leftW is set, the header height check uses the actual
		// left pane width.
		headerH := lipgloss.Height(m.headerView())
		leftH := m.height - footerH
		if leftH < 1 {
			leftH = 1
		}
		resultsH := max(1, leftH-headerH-searchH)
		m.resultsVP.Width = m.leftW
		m.resultsVP.Height = resultsH
		// Right pane: full height minus footer, title line, and 2 border rows.
		detailW := max(10, m.rightW-2)
		detailH := max(1, m.height-footerH-1-2)
		if m.detailScreen != nil {
			m.detailScreen.resize(detailW, detailH)
		}
	} else {
		// No conversation open: single column, header spans full width above.
		m.leftW = m.width
		m.rightW = 0
		headerH := lipgloss.Height(m.headerView())
		paneH := m.height - headerH - footerH
		if paneH < 1 {
			paneH = 1
		}
		resultsH := max(1, paneH-searchH)
		m.resultsVP.Width = m.leftW
		m.resultsVP.Height = resultsH
	}

	m.input.Width = max(8, m.leftW-6)
	m.rebuildResultsView()
}

// rebuildResultsView re-renders the result list into the results viewport.
func (m *Model) rebuildResultsView() {
	if len(m.results) == 0 {
		var msg string
		switch {
		case m.err != nil:
			msg = fmt.Sprintf("error: %v", m.err)
		case strings.TrimSpace(m.input.Value()) == "":
			if m.sessionCount() == 0 {
				msg = "no conversations indexed yet"
			} else {
				msg = ""
			}
		default:
			msg = "no matches"
		}
		if msg != "" {
			m.resultsVP.SetContent(styleDim.Render(msg))
		} else {
			m.resultsVP.SetContent("")
		}
		return
	}
	var b strings.Builder
	leftContentW := m.leftW
	truncate := m.detailOpen // only truncate when left pane is narrow
	for i, r := range m.results {
		lines := renderResult(i, r, m.selected == i, leftContentW, m.sessionIndex, m.maxScore, truncate)
		// All results render the same number of lines (see renderResult's
		// file-match fallback), so a fixed stride suffices and we avoid the
		// per-item height tracking that the variable-height layout needed.
		if i == 0 {
			m.itemStride = len(lines) + 1 // +1 for the blank separator
		}
		for _, l := range lines {
			b.WriteString(l)
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}
	if len(m.results) == 0 {
		m.itemStride = 0
	}
	m.resultsVP.SetContent(b.String())
	if m.needScroll {
		m.scrollToSelection()
		m.needScroll = false
	}
}

func (m *Model) scrollToSelection() {
	if len(m.results) == 0 || m.itemStride == 0 {
		return
	}
	target := m.selected * m.itemStride
	height := m.itemStride
	vh := m.resultsVP.Height
	cur := m.resultsVP.YOffset
	if target < cur {
		m.resultsVP.SetYOffset(target)
	} else if target+height > cur+vh {
		m.resultsVP.SetYOffset(max(0, target-vh+height))
	}
}

func (m *Model) moveSelection(delta int) {
	if len(m.results) == 0 {
		return
	}
	m.selected += delta
	if m.selected < 0 {
		m.selected = 0
	}
	if m.selected >= len(m.results) {
		m.selected = len(m.results) - 1
	}
	m.needScroll = true
	m.rebuildResultsView()
}

// runSearch executes the search (or recent-list when empty) immediately.
func (m *Model) runSearch() {
	q := strings.TrimSpace(m.input.Value())
	m.lastQuery = q
	var (
		res []index.Result
		err error
	)
	if q == "" {
		res, err = m.idx.ListRecent(defaultListCap)
	} else {
		res, err = m.idx.Search(q, defaultListCap)
	}
	if err != nil {
		m.err = err
		m.results = nil
	} else {
		m.err = nil
	}
	m.results = res

	// Build (or rebuild) the stable session index from the oldest-first list
	// so new conversations get appended at the end without renumbering. The
	// map is cached across searches and only rebuilt when Build adds sessions.
	if !m.sessionIndexValid {
		all, err := m.idx.ListOldest(100000)
		if err != nil {
			m.err = err
		} else {
			m.sessionIndex = make(map[string]int, len(all))
			for i, r := range all {
				m.sessionIndex[r.SessionID] = i + 1
			}
			m.sessionIndexValid = true
		}
	}

	// Track the max score for the red→green colormap.
	m.maxScore = 0
	for _, r := range res {
		if r.Score > m.maxScore {
			m.maxScore = r.Score
		}
	}

	if m.selected >= len(m.results) {
		m.selected = len(m.results) - 1
	}
	if m.selected < 0 {
		m.selected = 0
	}
	m.needScroll = true
}

// --- result rendering -----------------------------------------------------

// scoreColors is a precomputed 256-entry red→green gradient so scoreColor
// avoids fmt.Sprintf + lipgloss.Color (which re-parses the hex string) on every
// call. scoreColor is invoked once per result per rebuildResultsView, which runs
// on every selection move / search / resize.
var scoreColors [256]lipgloss.Color

func init() {
	const (
		rStart, rEnd = 255, 100
		gStart, gEnd = 60, 220
		bStart, bEnd = 60, 80
	)
	for i := 0; i < 256; i++ {
		t := float64(i) / 255.0
		r := int(float64(rStart) + t*float64(rEnd-rStart))
		g := int(float64(gStart) + t*float64(gEnd-gStart))
		b := int(float64(bStart) + t*float64(bEnd-bStart))
		scoreColors[i] = lipgloss.Color(fmt.Sprintf("#%02x%02x%02x", r, g, b))
	}
}

// scoreColor maps a retrieval score to a color interpolated from red (0) to
// green (max). When max is 0 (no scores / browse mode), returns dim orange.
func scoreColor(score, max float64) lipgloss.Color {
	if max <= 0 {
		return colOrange
	}
	t := score / max
	if t < 0 {
		t = 0
	}
	if t > 1 {
		t = 1
	}
	return scoreColors[int(t*255)]
}

func renderResult(i int, r index.Result, selected bool, width int, sessionIdx map[string]int, maxScore float64, truncate bool) []string {
	title := r.Title
	if title == "" {
		title = "(untitled)"
	}

	// Use the conversation's stable index (its position in the full list),
	// falling back to the display order if not found.
	rankNum := i + 1
	if sessionIdx != nil {
		if n, ok := sessionIdx[r.SessionID]; ok {
			rankNum = n
		}
	}
	rank := fmt.Sprintf("%2d", rankNum)

	// Score is shown as a relative percentage of the strongest hit in this
	// result set. Absolute bm25 values are tiny and tokenizer-dependent, so a
	// raw number reads as "0.00"; the relative share is intuitive and stable
	// regardless of tokenizer. We only show it in search mode (maxScore > 0);
	// in browse mode (ListRecent/ListOldest) every score is 0 and we omit it.
	var scoreStr string
	if maxScore > 0 && r.Score > 0 {
		pct := r.Score / maxScore * 100
		scoreStr = fmt.Sprintf("%d%%", int(pct+0.5))
	}

	// When not truncating (no conversation selected), use the full title.
	titleTrunc := title
	if truncate {
		titleTrunc = truncateText(title, width-len(rank)-len(scoreStr)-6)
	}
	// Compute the file-snippet path once; the plain (selected) and styled
	// (non-selected) branches only differ in truncation width, so we reuse
	// the same cleaned+relativized string instead of recomputing it.
	fileSnipPath := ""
	fileSnipIcon := ""
	if r.WrittenFilesSnippet != "" {
		fileSnipPath = relativePaths(cleanSnippet(r.WrittenFilesSnippet))
		fileSnipIcon = "✎ "
	} else if r.ReadFilesSnippet != "" {
		fileSnipPath = relativePaths(cleanSnippet(r.ReadFilesSnippet))
		fileSnipIcon = "□ "
	}
	fileSnip := ""
	if fileSnipPath != "" {
		fs := fileSnipPath
		if truncate {
			fs = truncateText(fs, width-22)
		}
		fileSnip = "  ·  " + fileSnipIcon + fs
	}
	metaPlain := index.FormatTime(r.UpdatedAt) + "  ·  " + fmt.Sprintf("%d msgs", r.MessageCount) + fileSnip
	bodyPlain := cleanSnippet(r.BodySnippet)
	if bodyPlain == "" {
		bodyPlain = cleanSnippet(r.TitleSnippet)
	}
	// When the match hit only file-path columns (not title/body), there's no
	// body excerpt to show. Use a placeholder so every search result renders
	// the same number of lines — this lets the list use a fixed stride instead
	// of per-item height tracking. Browse mode (all snippets empty) stays
	// 2 lines since fileSnipPath is also empty there.
	if bodyPlain == "" && fileSnipPath != "" {
		if r.WrittenFilesSnippet != "" {
			bodyPlain = styleDim.Render("matched in written file")
		} else {
			bodyPlain = styleDim.Render("matched in read file")
		}
	}

	// Score color: red→green based on relative score.
	sc := scoreColor(r.Score, maxScore)
	scoreStyleDyn := lipgloss.NewStyle().Foreground(sc).Faint(true)

	// Styled segments for non-selected items.
	titleStyled := styleTitle.Render(titleTrunc)
	if selected {
		titleStyled = styleTitleHi.Render(titleTrunc)
	}
	line1Styled := fmt.Sprintf("%s  %s", styleRank.Render(rank), titleStyled)
	if scoreStr != "" {
		line1Styled += "  " + scoreStyleDyn.Render(scoreStr)
	}

	var metaB strings.Builder
	metaB.WriteString(styleMeta.Render(index.FormatTime(r.UpdatedAt)))
	metaB.WriteString(styleDim.Render("  · "))
	metaB.WriteString(styleMeta.Render(fmt.Sprintf("%d msgs", r.MessageCount)))
	if fileSnipPath != "" {
		metaB.WriteString(styleDim.Render("  · "))
		metaB.WriteString(styleMeta.Render(fileSnipIcon))
		fs := fileSnipPath
		if truncate {
			fs = truncateText(fs, width-18)
		}
		metaB.WriteString(styleTreePath.Render(fs))
	}
	line2Styled := "  " + metaB.String()

	if selected {
		lines := []string{
			styleSel.Width(width).Render(rank + "  " + titleTrunc + padScore(scoreStr)),
			styleSel.Width(width).Render("  " + metaPlain),
		}
		if bodyPlain != "" {
			bp := bodyPlain
			if truncate {
				bp = truncateText(bodyPlain, width-4)
			}
			lines = append(lines, styleSel.Width(width).Render("  "+bp))
		}
		return lines
	}

	lines := []string{line1Styled, line2Styled}
	if bodyPlain != "" {
		bp := bodyPlain
		if truncate {
			bp = truncateText(bodyPlain, width-4)
		}
		lines = append(lines, "  "+styleDim.Render(bp))
	}
	return lines
}

// padScore renders the score string with a leading separator for the selected
// bar (plain, no color), or empty when there is no score.
func padScore(scoreStr string) string {
	if scoreStr == "" {
		return ""
	}
	return "  " + scoreStr
}

// cleanSnippet replaces the «» snippet markers with styled highlight spans and
// collapses newlines to spaces. Contiguous highlighted runs are rendered in a
// single styleMatch.Render call instead of one per rune, so a snippet with many
// matches emits one escape sequence per run rather than per rune.
func cleanSnippet(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	var b strings.Builder
	var hi strings.Builder
	in := false
	for _, r := range s {
		switch r {
		case '«':
			in = true
			hi.Reset()
		case '»':
			if in && hi.Len() > 0 {
				b.WriteString(styleMatch.Render(hi.String()))
			}
			in = false
			hi.Reset()
		default:
			if in {
				hi.WriteRune(r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	// Unterminated highlight run: flush what accumulated.
	if hi.Len() > 0 {
		b.WriteString(styleMatch.Render(hi.String()))
	}
	return b.String()
}

// truncateText shortens s with an ellipsis if its visible width exceeds w.
func truncateText(s string, w int) string {
	if w < 4 {
		return ptruncate.StringWithTail(s, uint(3), "…")
	}
	return ptruncate.StringWithTail(s, uint(w), "…")
}

// relativePath strips the common home/repo prefixes from an absolute path so
// search-result snippets show a short relative path. It handles paths like
// /Users/<name>/<repo>/rest → rest, /Users/<name>/<repo> → <repo>.
func relativePath(p string) string {
	p = strings.TrimSpace(p)
	if strings.HasPrefix(p, "/Users/") || strings.HasPrefix(p, "/home/") {
		segs := strings.Split(p, "/")
		// segs[0]="" segs[1]="Users" segs[2]=<name> segs[3]=<repo> segs[4:]=rest
		if len(segs) >= 5 {
			return strings.Join(segs[4:], "/")
		}
		if len(segs) == 4 {
			return segs[3] // just the repo name
		}
	}
	// Also strip ../ prefix for relative paths stored by crush
	p = strings.TrimPrefix(p, "../")
	return p
}

// relativePaths applies relativePath to each whitespace-separated path in s,
// keeps only the first 3, and re-joins them. Used for file-path snippets that
// may contain many paths.
func relativePaths(s string) string {
	parts := strings.Fields(s)
	if len(parts) > 3 {
		parts = parts[:3]
		parts = append(parts, "…")
	}
	for i, p := range parts {
		parts[i] = relativePath(p)
	}
	return strings.Join(parts, " ")
}

// --- conversation (detail) rendering -------------------------------------

// The conversation view is delegated to crush (`crush session show <id>`); see
// openDetail / fetchSessionShow / renderDetailContent above. Nothing here is
// hand-rolled — by design, so the view stays in sync with crush's own
// formatting and we don't reimplement rendering.

// teaKeyToTwinEvent translates a bubbletea KeyMsg into a twin.Event for the
// embedded moor pager. Returns nil for keys we don't know how to translate
// (moor will never see them).
func teaKeyToTwinEvent(k tea.KeyMsg) twin.Event {
	s := k.String()
	switch s {
	case "up":
		return twin.NewEventKeyCode(twin.KeyUp)
	case "down":
		return twin.NewEventKeyCode(twin.KeyDown)
	case "left":
		return twin.NewEventKeyCode(twin.KeyLeft)
	case "right":
		return twin.NewEventKeyCode(twin.KeyRight)
	case "home", "ctrl+a":
		return twin.NewEventKeyCode(twin.KeyHome)
	case "end", "ctrl+e":
		return twin.NewEventKeyCode(twin.KeyEnd)
	case "pgup", "ctrl+u":
		return twin.NewEventKeyCode(twin.KeyPgUp)
	case "pgdown", "ctrl+d", " ":
		return twin.NewEventKeyCode(twin.KeyPgDown)
	case "enter":
		return twin.NewEventKeyCode(twin.KeyEnter)
	case "esc":
		return twin.NewEventKeyCode(twin.KeyEscape)
	case "backspace":
		return twin.NewEventKeyCode(twin.KeyBackspace)
	case "delete":
		return twin.NewEventKeyCode(twin.KeyDelete)
	}
	// Runes: send the first rune as an EventRune. If bubbletea coalesced
	// multiple runes (e.g. "jjj"), the caller (handleDetailKeys) sends each
	// rune individually via sendRunesToMoor.
	if k.Type == tea.KeyRunes && len(k.Runes) > 0 {
		return twin.NewEventRune(k.Runes[0])
	}
	return nil
}

// sendRunesToMoor sends each rune in a KeyRunes event as a separate EventRune
// to moor's event channel. bubbletea coalesces repeated keys (e.g. "jjj" from
// holding j) into a single KeyMsg; moor processes one event per loop iteration,
// so we need to send them individually.
func sendRunesToMoor(screen *bubbleScreen, runes []rune) {
	for _, r := range runes {
		select {
		case screen.Events() <- twin.NewEventRune(r):
		default:
		}
	}
}

// --- View -----------------------------------------------------------------

func (m Model) View() string {
	if m.phase == phaseLoading {
		return m.loadingView()
	}
	return m.browseView()
}

func (m Model) loadingView() string {
	var top string
	if b, ok := bannerFor(m.height, m.width, m.detailOpen); ok {
		top = strings.Join(b.lines, "\n")
	} else {
		top = styleAppTitle.Render("afterglow")
	}
	return lipgloss.JoinVertical(lipgloss.Left,
		top,
		styleDim.Render("indexing "+m.path),
		"",
		m.spinner.view(),
	)
}

func (m Model) browseView() string {
	if m.width == 0 {
		return ""
	}
	header := m.headerView()
	searchBox := styleSearch.Width(m.leftW - 1).Render(
		stylePrompt.Render("›") + " " + m.input.View(),
	)
	if !m.detailOpen {
		// Single column: header spans full width above the search box + results.
		left := lipgloss.JoinVertical(lipgloss.Left,
			header,
			searchBox,
			m.resultsVP.View(),
		)
		return lipgloss.JoinVertical(lipgloss.Left,
			left,
			m.footer(),
		)
	}

	// Detail open: header lives inside the LEFT pane only, so the RIGHT pane
	// can use the full terminal height.
	searchFocused := m.focus == focusSearch
	left := lipgloss.JoinVertical(lipgloss.Left,
		header,
		searchBox,
		m.resultsVP.View(),
	)
	// Don't render leftCol through lipgloss.Width() — the banner's dense
	// ANSI codes confuse lipgloss's line wrapping, producing extra lines that
	// overflow the terminal. The content is already the correct width from
	// its sub-components (banner, search box, viewport).
	leftCol := left
	if !searchFocused {
		leftCol = dimText(leftCol)
	}

	// Right pane: a single header line above a bordered area showing the
	// embedded moor pager's rendered output.
	titleText := fmt.Sprintf(" ❲ %s  %s  ·  %s ", m.detailMeta, m.detailTitle, m.detailMeta2)
	titleLine := styleAppTitle.Render(truncateText(titleText, max(4, m.rightW-2)))
	borderColor := colAccent
	paneHeight := max(1, m.height-1-1-2) // footer + title line + 2 border rows

	var detailContent string
	if m.detailScreen != nil {
		detailContent = m.detailScreen.Render()
	} else {
		detailContent = styleDim.Render("loading conversation from crush…")
	}
	if searchFocused {
		borderColor = paneBorder
	}
	bordered := lipgloss.NewStyle().
		Width(max(4, m.rightW-2)).
		Height(paneHeight).
		Border(lipgloss.RoundedBorder()).
		BorderForeground(borderColor).
		Render(detailContent)
	rightCol := lipgloss.JoinVertical(lipgloss.Left, titleLine, bordered)
	if searchFocused {
		rightCol = lipgloss.NewStyle().Foreground(colDim).Render(rightCol)
	}

	panes := lipgloss.JoinHorizontal(lipgloss.Top, leftCol, rightCol)
	return lipgloss.JoinVertical(lipgloss.Left,
		panes,
		m.footer(),
	)
}

// dimText applies a faint/dim filter to rendered content. We use lipgloss's
// Faint style without Width/Height — re-processing content that already
// contains ANSI codes (like the banner's gradient) through Width/Height
// enforcement confuses lipgloss's line counting and produces extra lines.
func dimText(s string) string {
	return lipgloss.NewStyle().Faint(true).Render(s)
}

func (m Model) headerView() string {
	var block string
	checkW := m.width
	if m.detailOpen && m.leftW > 0 {
		checkW = m.leftW
	}
	if b, ok := bannerFor(m.height, checkW, m.detailOpen); ok {
		block = strings.Join(b.lines, "\n")
	} else {
		block = styleAppTitle.Render("afterglow")
	}
	count := styleDim.Render(fmt.Sprintf("· %d conversations", m.sessionCount()))
	var status string
	if strings.TrimSpace(m.input.Value()) == "" {
		status = styleDimmer.Render("sorted by time")
	} else {
		status = lipgloss.NewStyle().Foreground(colCyan).Render("⌕ ") + styleCounter.Render(fmt.Sprintf("%d results", len(m.results)))
	}
	return block + "\n" + count + "\n" + status
}

func (m Model) footer() string {
	if m.status != "" {
		return styleHint.Render(m.status)
	}
	if m.focus == focusDetail && m.detailOpen {
		// moor shows its own help (search, filter, scroll); we only show
		// afterglow-specific shortcuts that moor doesn't know about.
		parts := []string{
			keyHint("ctrl+y", "copy id"),
			keyHint("ctrl+o", "open in crush"),
			keyHint("tab", "focus search pane"),
			keyHint("q", "quit"),
		}
		return styleHint.Render(strings.Join(parts, "  "))
	}
	parts := []string{
		keyHint("/", "search"),
		keyHint("↑↓", "navigate"),
		keyHint("enter", "open"),
		keyHint("ctrl+↑↓", "scroll"),
		keyHint("y", "copy id"),
		keyHint("ctrl+o", "open in crush"),
		keyHint("tab", "focus detail pane"),
		keyHint("backspace", "close detail"),
		keyHint("q", "quit"),
	}
	return styleHint.Render(strings.Join(parts, "  "))
}

func keyHint(k, label string) string {
	return styleHintKey.Render(k) + " " + styleHint.Render(label)
}

func (m Model) sessionCount() int64 {
	if m.sessionCountValid {
		return m.sessionCountVal
	}
	// Fallback (e.g. before first build completes). Don't cache here — the
	// value receiver can't persist the write. The indexBuildMsg handler
	// pre-caches the real count.
	n, _ := m.idx.Stats()
	return n
}
