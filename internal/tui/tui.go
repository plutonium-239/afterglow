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
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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
	"github.com/walles/twin"

	"afterglow/internal/crushdb"
	"afterglow/internal/index"
	"afterglow/internal/models"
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
	colOnScore = lipgloss.Color("#1c1826")
	paneBorder = lipgloss.Color("#3a3650")

	styleAppTitle = lipgloss.NewStyle().Foreground(colAccent).Bold(true)
	styleBrand    = lipgloss.NewStyle().Foreground(colYellow).Bold(true)
	styleDim      = lipgloss.NewStyle().Foreground(colDim)
	styleDimmer   = lipgloss.NewStyle().Foreground(colDimmer)
	styleTitle    = lipgloss.NewStyle().Foreground(colFg).Bold(true)
	styleMeta     = lipgloss.NewStyle().Foreground(colDim)
	styleScore    = lipgloss.NewStyle().Foreground(colOrange).Faint(true)
	styleRank     = lipgloss.NewStyle().Foreground(lipgloss.Color("#9a93b0")).Bold(true)
	styleSel      = lipgloss.NewStyle().Bold(true).Background(lipgloss.Color("#4f46e5")).Foreground(lipgloss.Color("#ffffff"))
	styleBar      = lipgloss.NewStyle().Foreground(colAccent2)
	styleMatch    = lipgloss.NewStyle().Foreground(colYellow).Bold(true)
	styleCounter  = lipgloss.NewStyle().Foreground(colCyan)
	styleSearch   = lipgloss.NewStyle().Border(lipgloss.NormalBorder(), false, false, true, false).BorderForeground(paneBorder)
	stylePrompt   = lipgloss.NewStyle().Foreground(colAccent).Bold(true)
	styleHint     = lipgloss.NewStyle().Foreground(colDim)
	styleHintKey  = lipgloss.NewStyle().Foreground(colPurple).Bold(true)
	stylePill     = lipgloss.NewStyle().Foreground(colFg).Background(lipgloss.Color("#2c2740"))
	// The two kind tags have one space of padding on each side inside their text, so the background of the style covers it.
	styleTagSubagent = lipgloss.NewStyle().Foreground(lipgloss.Color("#c4b5fd")).Background(lipgloss.Color("#3d2f7a"))
	styleTagFetch    = lipgloss.NewStyle().Foreground(lipgloss.Color("#9ae6ff")).Background(lipgloss.Color("#1f4d5a"))
	styleTreeConn    = lipgloss.NewStyle().Foreground(colDimmer)
	styleTreePath    = lipgloss.NewStyle().Foreground(colAccent2)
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
	// goroutine stops, saves what it collected and reports back.
	buildCancel context.CancelFunc
	// quitting is set when the user asked to leave while the index build is
	// still running. The program ends when the build reports back.
	quitting bool

	// loading
	spinner spinner

	// search / results
	input      textinput.Model
	results    []index.Result
	selected   int
	itemStride int // rows per result item (rendered lines + 1 separator)
	resultsVP  viewport.Model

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
	detailScreen  *bubbleScreen
	detailID      string // session UUID (the index key, also accepted by crush)
	detailCrushID string // short crush hash id for display, from crush session show
	detailTitle   string
	detailMeta    string            // "#N" — shown before the title
	detailMeta2   string            // "date  ·  messages  ·  id" — shown after the title
	detailMetaRow index.SessionMeta // cached from openDetail; reused when the crush id arrives
	detailOpen    bool
	focus         focus

	width, height int
	leftW, rightW int

	err    error
	status string // transient status line (e.g. crush exit message)

	// ctx is the program's context. Cancelling it stops a model download in
	// progress when afterglow quits.
	ctx context.Context
	// semantic is what the status line says about semantic search: "on",
	// "off (reason)", or "" until the models were loaded or given up on.
	semantic string
	// loadingStatus names the step the loading screen is on.
	loadingStatus string
	// blended is true when the current results carry fused scores.
	blended bool
	// kindFilter is the state of the ctrl+s filter. It starts with every kind
	// shown and the index is told about it by cycleKindFilter.
	kindFilter index.KindFilter

	// sessionIndex maps session_id → stable 1-based position in the full
	// (unfiltered) conversation list, so search results can display their
	// original index rather than a filtered 1,2,3,4. sessionIndexValid is
	// false when the map needs rebuilding (after Build adds sessions).
	sessionIndex      map[string]int
	sessionIndexValid bool
	// sessionCountVal caches the indexed-session count shown in the header.
	// Invalidated after Build; headerView is called twice per frame so caching
	// avoids ~120 count queries/second.
	sessionCountVal   int64
	sessionCountValid bool
	// maxScore is the highest retrieval score in the current results, used for
	// the red→green score colormap.
	maxScore float64
}

// New constructs the root model. src must be open; idx is opened by the caller.
func New(src *crushdb.DB, idx *index.Index, dbPath string, ctx context.Context) Model {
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

		ctx:           ctx,
		loadingStatus: "checking models",
	}
}

// Init starts model loading, which then starts the index build, and the
// loading spinner.
func (m Model) Init() tea.Cmd {
	return tea.Batch(m.spinner.tick(), startCheckModels(m))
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

// modelsMissingMsg says how many model files are not in the cache yet.
type modelsMissingMsg struct {
	missing int
	err     error
}

// modelsReadyMsg says that the model files are in the cache, or why not.
type modelsReadyMsg struct {
	err error
}

// modelsLoadedMsg carries the loaded models, or the error that stopped them.
type modelsLoadedMsg struct {
	models *models.Models
	err    error
}

type indexBuildMsg struct {
	built int
	num   int64 // total indexed sessions after this build
	err   error
}

// quitGrace is how long after quit a running index build has to stop and save
// what it collected. After that the program ends anyway.
const quitGrace = 5 * time.Second

// quitTimeoutMsg is delivered when quitGrace has passed since quit asked the
// index build to stop.
type quitTimeoutMsg struct{}

func quitTimer() tea.Cmd {
	return tea.Tick(quitGrace, func(time.Time) tea.Msg { return quitTimeoutMsg{} })
}

// searchTriggerMsg carries the debounce sequence number; Update only runs the
// search if it matches the latest scheduled sequence (so fast typing keeps
// rescheduling instead of firing multiple searches).
type searchTriggerMsg struct{ seq uint64 }

// moorDoneMsg is delivered when the embedded moor pager exits (user pressed q,
// crush finished and moor saw EOF, or the detail pane was closed). id identifies
// the session whose moor exited, so a stale done message from a
// previously-closed session is ignored.
type moorDoneMsg struct {
	id  string
	err error
}

// startCheckModels looks for the model files in the cache. It touches no
// network, so the loading screen only announces a download when there is one.
func startCheckModels(m Model) tea.Cmd {
	return func() tea.Msg {
		missing, err := models.MissingModelFiles()
		return modelsMissingMsg{missing: missing, err: err}
	}
}

func startEnsureModels(m Model) tea.Cmd {
	return func() tea.Msg {
		_, err := models.EnsureModels(m.ctx)
		return modelsReadyMsg{err: err}
	}
}

func startLoadModels(m Model) tea.Cmd {
	return func() tea.Msg {
		dir, err := models.EnsureModels(m.ctx)
		if err != nil {
			return modelsLoadedMsg{err: err}
		}
		loaded, err := models.LoadModels(dir)
		return modelsLoadedMsg{models: loaded, err: err}
	}
}

// buildLabel is what the loading screen shows while the index is built.
func (m Model) buildLabel() string {
	label := "indexing " + m.path
	if m.idx.NeedsEncoding() {
		label += " (full rebuild, encoding chunks)"
	}
	return label
}

// giveUpModels keeps keyword-only search and shows the reason in the status
// line. The reason is shortened because the line is narrow.
func (m *Model) giveUpModels(err error) {
	reason := strings.ReplaceAll(err.Error(), "\n", "; ")
	if n := len([]rune(reason)); n > 60 {
		reason = string([]rune(reason)[:60]) + "..."
	}
	m.semantic = "off (" + reason + ")"
}

// startIndexBuild starts the index build in the background. The build stops
// when quit cancels it, and reports through indexBuildMsg either way.
func startIndexBuild(m Model) (tea.Model, tea.Cmd) {
	ctx, cancel := context.WithCancel(m.ctx)
	m.buildCancel = cancel
	return m, func() tea.Msg {
		built, err := m.idx.Build(ctx, m.src)
		if err != nil {
			return indexBuildMsg{built: built, err: err}
		}
		num, err := m.idx.Stats()
		if err != nil {
			return indexBuildMsg{built: built, err: err}
		}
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

	case modelsMissingMsg:
		switch {
		case msg.err != nil:
			m.giveUpModels(msg.err)
			m.loadingStatus = m.buildLabel()
			return startIndexBuild(m)
		case msg.missing > 0:
			m.loadingStatus = "downloading models"
			return m, startEnsureModels(m)
		}
		m.loadingStatus = "loading models"
		return m, startLoadModels(m)

	case modelsReadyMsg:
		if msg.err != nil {
			m.giveUpModels(msg.err)
			m.loadingStatus = m.buildLabel()
			return startIndexBuild(m)
		}
		m.loadingStatus = "loading models"
		return m, startLoadModels(m)

	case modelsLoadedMsg:
		if msg.err != nil {
			m.giveUpModels(msg.err)
		} else if emb, err := index.NewEmbedder(msg.models.Dense, msg.models.Sparse); err != nil {
			m.giveUpModels(err)
		} else {
			m.idx.SetEmbedder(emb)
			m.semantic = "on"
		}
		m.loadingStatus = m.buildLabel()
		return startIndexBuild(m)

	case indexBuildMsg:
		m.buildCancel = nil
		if m.quitting {
			// The build has stopped and saved what it collected.
			return m, tea.Quit
		}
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

	case quitTimeoutMsg:
		// The build did not stop in time; end the program anyway.
		if m.quitting {
			return m, tea.Quit
		}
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

	// ctrl+c quits even while models are being fetched or the index is
	// being built; other keys are ignored during loading.
	if k, ok := msg.(tea.KeyMsg); ok && k.String() == "ctrl+c" {
		return m.quit()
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
			case "ctrl+s":
				return m.cycleKindFilter(), nil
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
		case "ctrl+s":
			return m.cycleKindFilter(), nil
		}
	}

	// Search pane navigation.
	if isKey && m.focus == focusSearch {
		switch kmsg.String() {
		case "/":
			// While typing, the slash belongs to the query, so it goes to the
			// input instead of focusing it.
			if m.input.Focused() {
				break
			}
			m.input.Focus()
			return m, nil
		case "ctrl+f":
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
			m.moveSelection(m.halfPage())
			return m, nil
		case "ctrl+up":
			m.moveSelection(-m.halfPage())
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
		// The build keeps what it collected and sends indexBuildMsg, which ends
		// the program. The timer ends it anyway if the build does not answer.
		m.buildCancel()
		m.quitting = true
		m.loadingStatus = "stopping the index build"
		return m, quitTimer()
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
			// Dropped, not blocked on: moor may have quit and nobody may be
			// reading the events any more.
			select {
			case m.detailScreen.Events() <- twin.EventMouse{Buttons: twin.MouseWheelUp}:
			default:
			}
		} else {
			m.moveSelection(-1)
		}
		return m, nil
	case msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonWheelDown:
		if onRight && m.detailOpen && m.detailScreen != nil {
			select {
			case m.detailScreen.Events() <- twin.EventMouse{Buttons: twin.MouseWheelDown}:
			default:
			}
		} else {
			m.moveSelection(1)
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

// openDetail loads the conversation into the right pane by streaming
// `crush session show` output through an embedded moor pager. The PTY reader
// is passed directly to moor via PageFromStreamWithScreen — moor starts
// rendering the first chunk before crush has finished writing, instead of
// waiting for the full conversation to be buffered.
func (m Model) openDetail(sessionID string) (tea.Model, tea.Cmd) {
	// Tear down any previously-open detail so the pane shows the loading
	// text instead of stale content while the new session fetches.
	if m.detailScreen != nil {
		m.detailScreen.Close()
		m.detailScreen = nil
	}
	if m.detailCancel != nil {
		m.detailCancel()
		m.detailCancel = nil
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
	// Create the moor screen now so it's ready to receive content as soon as
	// the PTY stream starts. Size it to the detail pane.
	w := max(10, m.rightW-2)
	h := max(1, m.height-1-1-2)
	screen := newBubbleScreen(w, h)
	screen.moorDone = make(chan struct{})
	m.detailScreen = screen
	// Size the PTY to the detail pane width (capped at 120) so crush wraps to
	// what will actually be displayed — moor's WrapLongLines handles
	// re-wrapping on resize.
	cols := max(10, m.rightW-2)
	if cols > 120 {
		cols = 120
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.detailCancel = cancel
	return m, tea.Batch(m.startDetailStream(ctx, sessionID, cols, screen), moorTick())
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

// startDetailStream runs `crush session show` on a PTY and pipes the PTY reader
// directly into moor via PageFromStreamWithScreen. moor starts rendering the
// first chunk before crush has finished writing — no full-conversation buffering.
//
// Lifecycle (three exit paths, all converge on moorDoneMsg):
//   - crush exits naturally → moor reader gets EOF (via ptyEofReader) → moor returns.
//   - user presses q in moor → moor returns → kill crush → close ptyFile.
//   - user closes detail (esc/backspace) → closeDetail cancels ctx (kills crush)
//     and calls screen.Close() (sends EventExit to moor) → moor returns.
//
// ctx is tied to detailCancel; closeDetail calls it. The 30s deadline guards
// against a runaway crush process.
func (m Model) startDetailStream(ctx context.Context, sessionID string, cols int, screen *bubbleScreen) tea.Cmd {
	return func() tea.Msg {
		path, err := exec.LookPath("crush")
		if err != nil {
			return moorDoneMsg{id: sessionID, err: fmt.Errorf("crush not found on PATH: %w", err)}
		}
		cmd := exec.CommandContext(ctx, path, "session", "show", sessionID, "--data-dir", m.dataDir)
		if cols < 40 {
			cols = 40
		}
		const ptyRows = 10000
		ptyFile, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(cols), Rows: uint16(ptyRows)})
		if err != nil {
			return moorDoneMsg{id: sessionID, err: fmt.Errorf("start crush on pty: %w", err)}
		}
		defer ptyFile.Close()

		// ptyEofReader wraps the PTY file so that read errors after the slave
		// side closes (EIO on macOS, EOF on Linux) are translated to io.EOF.
		// Without this, moor's stream reader sees EIO as a fatal error instead
		// of "end of stream" and fails to render the last chunk.
		reader := &ptyEofReader{f: ptyFile}

		moorErr := make(chan error, 1)
		go func() {
			err := moor.PageFromStreamWithScreen(
				reader,
				screen,
				moor.Options{NoLineNumbers: true, WrapLongLines: true},
			)
			close(screen.moorDone)
			moorErr <- err
		}()

		waitCh := make(chan error, 1)
		go func() { waitCh <- cmd.Wait() }()

		const deadline = 30 * time.Second
		timer := time.NewTimer(deadline)
		defer timer.Stop()

		select {
		case <-waitCh:
			// crush exited. Don't close ptyFile yet — the slave closing
			// causes the reader to return EOF (via ptyEofReader), so moor
			// drains remaining buffered data and finishes on its own.
			// defer ptyFile.Close() handles cleanup after moor returns.
			err = <-moorErr
			return moorDoneMsg{id: sessionID, err: err}
		case err = <-moorErr:
			// moor exited (user pressed q); kill crush and reap it.
			_ = cmd.Process.Kill()
			<-waitCh
			return moorDoneMsg{id: sessionID, err: nil}
		case <-ctx.Done():
			// detail pane closed; kill crush, close PTY so moor sees EOF.
			_ = cmd.Process.Kill()
			<-waitCh
			ptyFile.Close()
			err = <-moorErr
			return moorDoneMsg{id: sessionID, err: ctx.Err()}
		case <-timer.C:
			_ = cmd.Process.Kill()
			<-waitCh
			ptyFile.Close()
			err = <-moorErr
			return moorDoneMsg{id: sessionID, err: fmt.Errorf("crush session show timed out after %s", deadline)}
		}
	}
}

// ptyEofReader wraps a *os.File (PTY master) and translates any read error to
// io.EOF. On macOS, when the PTY slave (crush) exits, the master Read returns
// EIO — moor's stream reader checks `err == io.EOF` exactly and treats any
// other error as fatal, so EIO must be translated. moor processes any returned
// bytes before checking the error, so returning (n, io.EOF) is safe.
type ptyEofReader struct {
	f *os.File
}

func (r *ptyEofReader) Read(p []byte) (int, error) {
	n, err := r.f.Read(p)
	if err != nil {
		return n, io.EOF
	}
	return n, nil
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
			m.itemStride = len(lines) + 1 // +1 for the line after the result
		}
		for _, l := range lines {
			b.WriteString(l)
			b.WriteString("\n")
		}
		// The line after a result carries its strip, so the strip is one
		// unbroken thread from the first result to the last.
		b.WriteString(stripLine(r, m.maxScore, i+1))
		b.WriteString("\n")
	}
	m.resultsVP.SetContent(b.String())
	m.scrollToSelection()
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
	// The selection is the only scroll position: the view can never be away
	// from it, so every rebuild keeps it on screen.
	m.rebuildResultsView()
}

// halfPage is how many results ctrl+up/ctrl+down move, half a viewport.
func (m Model) halfPage() int {
	if m.itemStride == 0 {
		return 1
	}
	return max(1, m.resultsVP.Height/m.itemStride/2)
}

// kindFilterNames is what the status line says about each state of the kind
// filter, or "" when every kind is shown.
var kindFilterNames = [...]string{index.KindAll: "", index.KindTopLevel: "subagents: hidden", index.KindSubagents: "subagents: only"}

// cycleKindFilter moves the kind filter to its next state: every session, then
// the ones the user started, then the ones subagent tools started. The list
// and the conversation count follow at once.
func (m Model) cycleKindFilter() Model {
	m.kindFilter = (m.kindFilter + 1) % index.KindFilter(len(kindFilterNames))
	m.idx.SetKindFilter(m.kindFilter)
	m.sessionCountVal, _ = m.idx.Stats()
	m.sessionCountValid = true
	m.runSearch()
	m.rebuildResultsView()
	return m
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
		res, err = m.idx.ListSessions(false, defaultListCap)
	} else {
		res, err = m.idx.SearchBlended(q, defaultListCap)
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
		all, err := m.idx.ListSessions(true, defaultListCap)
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

	// Track the max score for the red→green colormap. A blended result set
	// is colored by fused rank score, any other by keyword score as before.
	m.blended = false
	m.maxScore = 0
	for _, r := range res {
		if r.FusedScore > 0 {
			m.blended = true
			if r.FusedScore > m.maxScore {
				m.maxScore = r.FusedScore
			}
		} else if !m.blended && r.Score > m.maxScore {
			m.maxScore = r.Score
		}
	}

	if m.selected >= len(m.results) {
		m.selected = len(m.results) - 1
	}
	if m.selected < 0 {
		m.selected = 0
	}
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

// resultScore is the score a result is ordered and colored by: the fused rank
// score when there is one, else the keyword score.
func resultScore(r index.Result) float64 {
	if r.FusedScore > 0 {
		return r.FusedScore
	}
	return r.Score
}

// stripStyle is the style of the strip of a result: the score color as its
// background in search mode, nothing in browse mode.
func stripStyle(r index.Result, maxScore float64) lipgloss.Style {
	if maxScore <= 0 {
		return lipgloss.Style{}
	}
	return lipgloss.NewStyle().Background(scoreColor(resultScore(r), maxScore))
}

// stripWidth is the width of the strip of the result at rank n: as many cells
// as the rank has digits, and one for rank 0 or less.
func stripWidth(n int) int {
	w := 1
	for n >= 10 {
		w++
		n /= 10
	}
	return w
}

// stripLine is the line after the result at rank n: the strip of that result,
// as wide as its rank, so the strip runs through the whole list without a gap.
// In browse mode the line is blank.
func stripLine(r index.Result, maxScore float64, n int) string {
	if maxScore <= 0 {
		return ""
	}
	return stripStyle(r, maxScore).Render(strings.Repeat(" ", stripWidth(n)))
}

// rankLabelled says whether the rank of a result in its result set is written
// on the strip: the first three and then every fifth. A number a few rows
// apart is enough to find a place in a long list.
func rankLabelled(rank int) bool {
	return rank <= 3 || rank%5 == 0
}

func renderResult(i int, r index.Result, selected bool, width int, sessionIdx map[string]int, maxScore float64, truncate bool) []string {
	title := r.Title
	if title == "" {
		title = "(untitled)"
	}

	// The conversation's number comes from the list of all conversations, so it
	// does not change between searches. Without that list the place in the
	// result set is used.
	convNum := i + 1
	if sessionIdx != nil {
		if n, ok := sessionIdx[r.SessionID]; ok {
			convNum = n
		}
	}
	number := fmt.Sprintf("%2d", convNum)

	// The end of the title line shows the score the list is sorted by. We
	// only show it in search mode (maxScore > 0); in browse mode (the list
	// without a query) every score is 0 and we omit it. A blended result set
	// shows the fused rank score, which lies between 1/61 and 3/61, so it
	// needs three decimals to tell two results apart.
	score, digits := resultScore(r), 2
	if r.FusedScore > 0 {
		digits = 3
	}
	var scoreStr string
	if maxScore > 0 && score > 0 {
		scoreStr = fmt.Sprintf("(%.*f)", digits, score)
	}
	// Only the semantic legs found this conversation when it has a fused
	// score but no keyword score. Its title is marked so that it can be told
	// from keyword hits.
	markerPlain := ""
	if r.FusedScore > 0 && r.Score == 0 {
		markerPlain = "~ "
	}
	// Score color: red→green based on relative score.
	scoreStyleDyn := lipgloss.NewStyle().Foreground(scoreColor(score, maxScore)).Faint(true)

	// The strip stands on the left of every line of a result, and is as wide
	// as the rank of the result has digits (see stripWidth): one cell for
	// ranks 1 to 9, two for 10 to 99, so that the rank fits inside it and
	// results with ranks of the same length start at the same place. In
	// search mode it has the score color, in browse mode it is one blank
	// cell. The strip keeps its own colors on a selected row, like the kind
	// tag. The rank is written inside the strip on the first line only, and
	// only for some ranks (see rankLabelled).
	stripW := 1
	if maxScore > 0 {
		stripW = stripWidth(i + 1)
	}
	stripSt := stripStyle(r, maxScore)
	strip := seg{strings.Repeat(" ", stripW), stripSt, &stripSt}
	stripFirst := strip
	if rank := i + 1; maxScore > 0 && rankLabelled(rank) {
		rankSt := stripSt.Foreground(colOnScore).Bold(true)
		stripFirst = seg{fmt.Sprintf("%-*s", stripW, strconv.Itoa(rank)), rankSt, &rankSt}
	}
	// The lines of a result are described once, as pieces of text with a style,
	// and renderSegs draws them for a selected or an unselected row. The first
	// line is the strip, the number, the kind tag, the marker and the title.
	line1 := append([]seg{stripFirst},
		seg{" ", lipgloss.Style{}, nil},
		seg{number, styleRank, nil},
		seg{"  ", lipgloss.Style{}, nil})
	if tag, ok := kindTag(r.Kind); ok {
		line1 = append(line1, tag, seg{" ", lipgloss.Style{}, nil})
	}
	line1 = append(line1, seg{markerPlain, styleDimmer, nil})
	// When not truncating (no conversation selected), use the full title.
	titleTrunc := title
	if truncate {
		titleTrunc = truncateText(title, width-lineWidth(line1)-len(scoreStr)-6)
	}
	line1 = append(line1, seg{titleTrunc, styleTitle, nil})
	if scoreStr != "" {
		line1 = append(line1, seg{"  " + scoreStr, scoreStyleDyn, nil})
	}
	fileSnipPath := ""
	fileSnipIcon := ""
	if r.WrittenFilesSnippet != "" {
		fileSnipPath = relativePaths(cleanSnippet(r.WrittenFilesSnippet))
		fileSnipIcon = "✎ "
	} else if r.ReadFilesSnippet != "" {
		fileSnipPath = relativePaths(cleanSnippet(r.ReadFilesSnippet))
		fileSnipIcon = "□ "
	}
	if fileSnipPath != "" && truncate {
		fileSnipPath = truncateText(fileSnipPath, width-18)
	}
	// A conversation that crush deleted says so in the line under its title.
	marks := []string{}
	if r.Deleted {
		marks = append(marks, "deleted")
	}
	// The second line is the strip, the time, the message count, the file and
	// the marks.
	line2 := []seg{
		strip,
		{"  ", lipgloss.Style{}, nil},
		{index.FormatTime(r.UpdatedAt), styleMeta, nil},
		{"  ·  ", styleDim, nil},
		{fmt.Sprintf("%d msgs", r.MessageCount), styleMeta, nil},
	}
	if fileSnipPath != "" {
		line2 = append(line2,
			seg{"  ·  ", styleDim, nil},
			seg{fileSnipIcon, styleMeta, nil},
			seg{fileSnipPath, styleTreePath, nil})
	}
	for _, m := range marks {
		line2 = append(line2, seg{"  ·  ", styleDim, nil}, seg{m, styleDimmer, nil})
	}
	// The third line is the excerpt, with the matched words highlighted.
	body := snippetSegs(r.BodySnippet)
	if len(body) == 0 {
		body = snippetSegs(r.TitleSnippet)
	}
	// When the match hit only file-path columns (not title/body), there's no
	// body excerpt to show. Use a placeholder so every search result renders
	// the same number of lines — this lets the list use a fixed stride instead
	// of per-item height tracking. Browse mode (all snippets empty) stays
	// 2 lines since fileSnipPath is also empty there.
	if len(body) == 0 && fileSnipPath != "" {
		placeholder := "matched in read file"
		if r.WrittenFilesSnippet != "" {
			placeholder = "matched in written file"
		}
		body = []seg{{placeholder, styleDim, nil}}
	}
	if len(body) > 0 {
		if truncate {
			body = truncateSegs(body, width-4)
		}
		body = append([]seg{strip, {"  ", lipgloss.Style{}, nil}}, body...)
	}
	lines := []string{renderSegs(line1, selected), renderSegs(line2, selected)}
	if len(body) > 0 {
		lines = append(lines, renderSegs(body, selected))
	}
	if selected {
		for n := range lines {
			lines[n] += padSel(lines[n], width)
		}
	}
	return lines
}

// seg is one piece of a line of a result: its text, its style on an unselected
// row and its style on a selected row. A nil sel is the selection style, so
// the piece takes the color of the bar.
type seg struct {
	text  string
	style lipgloss.Style
	sel   *lipgloss.Style
}

// renderSegs draws the pieces of a line for a selected or an unselected row.
func renderSegs(segs []seg, selected bool) string {
	var b strings.Builder
	for _, s := range segs {
		switch {
		case !selected:
			b.WriteString(s.style.Render(s.text))
		case s.sel != nil:
			b.WriteString(s.sel.Render(s.text))
		default:
			b.WriteString(styleSel.Render(s.text))
		}
	}
	return b.String()
}

// lineWidth is the width the pieces take on screen.
func lineWidth(segs []seg) int {
	w := 0
	for _, s := range segs {
		w += lipgloss.Width(s.text)
	}
	return w
}

// padSel returns the spaces that fill a selected line up to width.
func padSel(line string, width int) string {
	fill := width - lipgloss.Width(line)
	if fill <= 0 {
		return ""
	}
	return styleSel.Render(strings.Repeat(" ", fill))
}

// truncateSegs shortens the pieces to the width w, ending with an ellipsis
// when something was cut.
func truncateSegs(segs []seg, w int) []seg {
	if lineWidth(segs) <= w {
		return segs
	}
	var out []seg
	used := 0
	for _, s := range segs {
		left := w - 1 - used
		if left <= 0 {
			out = append(out, seg{"…", lipgloss.Style{}, nil})
			break
		}
		t := truncateText(s.text, left)
		out = append(out, seg{t, s.style, s.sel})
		if t != s.text {
			// truncateText already ends the cut piece with an ellipsis.
			break
		}
		used += lipgloss.Width(t)
	}
	return out
}

// kindTag makes the tag that names what started a session, before its title.
// The text carries one space of padding on each side, so the background of
// the style covers it. ok is false for a conversation the user started.
func kindTag(kind string) (tag seg, ok bool) {
	label := ""
	style := styleTagSubagent
	switch kind {
	case index.KindSubagent:
		label = "subagent"
	case index.KindAgenticFetch:
		label, style = "agentic fetch", styleTagFetch
	}
	if label == "" {
		return seg{}, false
	}
	// The tag keeps its own colors on a selected row.
	return seg{" " + label + " ", style, &style}, true
}

// selMatch is the style of a matched word on a selected row: its own color on
// the color of the selection bar.
var selMatch = styleSel.Foreground(colYellow).Bold(true)

// snippetSegs splits a snippet from the index into its pieces. The text
// between the « » markers is a match, which keeps its color on a selected
// row too. Newlines become spaces and the text is trimmed.
func snippetSegs(s string) []seg {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	if s == "" {
		return nil
	}
	var out []seg
	var b strings.Builder
	in := false
	flush := func() {
		if b.Len() == 0 {
			return
		}
		if in {
			style := styleMatch
			out = append(out, seg{b.String(), style, &selMatch})
		} else {
			out = append(out, seg{b.String(), lipgloss.Style{}, nil})
		}
		b.Reset()
	}
	for _, r := range s {
		switch r {
		case '«':
			flush()
			in = true
		case '»':
			flush()
			in = false
		default:
			b.WriteRune(r)
		}
	}
	// An unterminated highlight run is a match up to the end.
	flush()
	return out
}

// cleanSnippet replaces the « » snippet markers of a snippet with styled
// highlight spans and collapses newlines to spaces.
func cleanSnippet(s string) string {
	return renderSegs(snippetSegs(s), false)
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
// openDetail and startDetailStream. Nothing here is hand-rolled — by
// design, so the view stays in sync with crush's own formatting and we don't
// reimplement rendering.

// teaKeyToTwinEvent translates a bubbletea KeyMsg into a twin.Event for the
// embedded moor pager. Returns nil for keys we don't know how to translate
// (moor will never see them).
func teaKeyToTwinEvent(k tea.KeyMsg) twin.Event {
	s := k.String()
	switch s {
	case "up":
		return twin.EventKeyCode{KeyCode: twin.KeyUp}
	case "down":
		return twin.EventKeyCode{KeyCode: twin.KeyDown}
	case "left":
		return twin.EventKeyCode{KeyCode: twin.KeyLeft}
	case "right":
		return twin.EventKeyCode{KeyCode: twin.KeyRight}
	case "home", "ctrl+a":
		return twin.EventKeyCode{KeyCode: twin.KeyHome}
	case "end", "ctrl+e":
		return twin.EventKeyCode{KeyCode: twin.KeyEnd}
	case "pgup", "ctrl+u":
		return twin.EventKeyCode{KeyCode: twin.KeyPgUp}
	case "pgdown", "ctrl+d", " ":
		return twin.EventKeyCode{KeyCode: twin.KeyPgDown}
	case "enter":
		return twin.EventKeyCode{KeyCode: twin.KeyEnter}
	case "esc":
		return twin.EventKeyCode{KeyCode: twin.KeyEscape}
	case "backspace":
		return twin.EventKeyCode{KeyCode: twin.KeyBackspace}
	case "delete":
		return twin.EventKeyCode{KeyCode: twin.KeyDelete}
	}
	// Runes: send the first rune as an EventRune. If bubbletea coalesced
	// multiple runes (e.g. "jjj"), the caller (handleDetailKeys) sends each
	// rune individually via sendRunesToMoor.
	if k.Type == tea.KeyRunes && len(k.Runes) > 0 {
		return twin.EventRune{Rune: k.Runes[0]}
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
		case screen.Events() <- twin.EventRune{Rune: r}:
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
		styleDim.Render(m.loadingStatus),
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
	// The left pane is narrow when a conversation is open, so the reason is
	// only shown in the full-width view.
	if m.semantic != "" {
		sem := m.semantic
		if m.detailOpen {
			sem = strings.SplitN(sem, " (", 2)[0]
		}
		status += styleDim.Render("  ·  semantic: ") + styleCounter.Render(sem)
	}
	if name := kindFilterNames[m.kindFilter]; name != "" {
		status += styleDim.Render("  ·  ") + styleCounter.Render(name)
	}
	return block + "\n" + count + "\n" + status
}

func (m Model) footer() string {
	if m.status != "" {
		return styleHint.Render(m.status)
	}
	// The hints name the keys that work where the focus is, in the same three
	// cases updateBrowse tells apart.
	var parts []string
	switch {
	case m.focus == focusDetail && m.detailOpen:
		// moor shows its own help (search, filter, scroll); we only show
		// afterglow-specific shortcuts that moor doesn't know about.
		parts = []string{
			keyHint("ctrl+c", "quit"),
			keyHint("q", "close conversation"),
			keyHint("ctrl+y", "copy id"),
			keyHint("ctrl+o", "open in crush"),
			keyHint("ctrl+s", "filter subagents"),
			keyHint("tab", "search box"),
		}
	case m.input.Focused():
		parts = []string{
			keyHint("type", "search"),
			keyHint("enter", "open"),
			keyHint("↑↓", "move"),
			keyHint("ctrl+↑↓", "move half page"),
			keyHint("esc", "leave search box"),
		}
		if m.detailOpen {
			parts = append(parts, keyHint("tab", "conversation"))
		}
		parts = append(parts, keyHint("ctrl+s", "filter subagents"), keyHint("ctrl+c", "quit"))
	default:
		parts = []string{
			keyHint("/", "search"),
			keyHint("↑↓", "move"),
			keyHint("ctrl+↑↓", "move half page"),
			keyHint("enter", "open"),
			keyHint("y", "copy id"),
			keyHint("ctrl+o", "open in crush"),
			keyHint("ctrl+s", "filter subagents"),
		}
		if m.detailOpen {
			parts = append(parts,
				keyHint("tab", "conversation"),
				keyHint("backspace", "close conversation"))
		} else {
			parts = append(parts, keyHint("backspace", "search box"))
		}
		parts = append(parts, keyHint("q", "quit"))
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
