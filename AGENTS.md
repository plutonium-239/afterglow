# AGENTS.md

Guide for AI agents working in the `afterglow` repository.

## What this is

`afterglow` is a Go TUI (bubbletea) for full-text searching conversations stored in a [`charmbracelet/crush`](https://github.com/charmbracelet/crush) database (`crush.db`). It parses the source DB **read-only**, builds a sidecar SQLite FTS5 index next to it (`<name>.afterglow.idx`), and serves a two-pane search/browse UI over it. The original `crush.db` is never written to.

The original project spec lives in `TASK.md`; `README.md` is the user-facing doc and is kept in sync with behavior.

## Commands

```sh
go build -o afterglow .        # build the binary into ./afterglow
go run . [path/to/crush.db]   # build + run in one step (default db: .crush/crush.db)
go vet ./...                  # there is no linter config; use go vet
go test ./...                 # the suite is tiny (tmpunit was a one-off); add real tests next to code
```

- No CGO is required. SQLite is `modernc.org/sqlite` (pure Go) with FTS5 enabled by default — do not swap in `mattn/go-sqlite3`, it would break the no-CGO build and the FTS5 `porter trigram` tokenizer usage.
- Go 1.25+ is required (`go.mod` pins `go 1.25.4`).
- Runtime deps on PATH: `crush` (for the session view and `--session` resume) and `moor` (embedded as a Go library for the in-conversation pager). afterglow degrades gracefully if `crush` is missing.
- `go.mod` has a `replace` directive pointing `github.com/walles/moor/v2` at a local fork (`/Users/pu239/moor`) on branch `pu239/embed-custom-screen`. The fork adds `PageFromStreamWithScreen` (accepts a custom `twin.Screen`) and `NewEventRune`/`NewEventKeyCode`/`NewEventMouse` constructors. Do not remove the `replace` or upgrade moor without rebasing the fork.

## Project layout

```
main.go                        entry point: arg parsing, opens src + index, runs TUI
internal/crushdb/              READ-ONLY reader for a crush.db
  reader.go                     DB handle, schema verify, sessions/messages/files queries, HashID/ShortID
  parts.go                      message-parts JSON parsing for indexing (PartsExtract)
internal/index/                sidecar FTS5 index builder + searcher
  index.go                      schema + migration, Open/Close, incremental Build, collectSession
  search.go                     Search, ListRecent, ListOldest, BuildMatchExpr, FormatTime
internal/tui/                  bubbletea UI
  tui.go                        root model, Update/View, layout, results + embedded-moor detail view
  moorscreen.go                 bubbleScreen: twin.Screen impl that renders to a string for bubbletea
  banner.go                     ASCII "afterglow" banner via bit ansifonts
  spinner.go                    loading spinner
  textwrap.go                   word-wrap helpers (no CJK width tables — see gotchas)
```

`cmd/` exists but is empty. Do not assume a `cmd/afterglow` layout — the binary is built from `main.go` at the repo root.

The repo also contains build artifacts checked in alongside source: `afterglow` (binary), `crush.db` + `crush.db-shm`/`-wal` (sample source DB), `crush.afterglow.idx` (sample sidecar index), and `bit-test-*.txt` (banner render scratch files). These are **not** source and should not be edited as code.

## Session ids

The source `crush.db` keys sessions by UUID, but crush's UI and CLI use a short **XXH3 hash** of that UUID (e.g. UUID `ff9d80a5-…` → hash `f0e252f92841a1e7`, shown as `f0e252f`). `crush session show`/`--session` accept either the full UUID or the hash prefix, but **not** a UUID prefix. afterglow reproduces crush's `internal/session.HashID` in `crushdb.HashID` (and `ShortID` for display) so it can show the same id crush shows for any crush.db, including copies crush itself can't see. The detail header also parses the `ID:` line out of `crush session show`'s output as a cross-check. `y` copies the crush hash id (full UUID as fallback).

## Architecture and data flow

1. **`main.go`** resolves the db path (default `.crush/crush.db`, relative to the current directory), opens the source read-only via `crushdb.Open`, verifies the schema, derives the sidecar index path by stripping `.db`/`.sqlite`/`.sqlite3` and appending `.afterglow.idx`, opens it via `index.Open`, and starts the bubbletea program with `tea.WithAltScreen` + `tea.WithMouseCellMotion`.
2. **Loading phase** (`tui.go` `phaseLoading`): `Init` batches a spinner tick with `startIndexBuild`, which calls `index.Build` synchronously. On `indexBuildMsg` the model flips to `phaseBrowse` and runs an initial empty-query search.
3. **Index build** (`index.Build`): incremental. It reads `meta.last_indexed_at` and asks the source DB for sessions with `updated_at > since`. Collection (JSON parsing + source DB reads) is parallelized across a worker pool (`runtime.NumCPU()` goroutines); results feed through a bounded channel to a single-goroutine inserter that upserts into the `sessions` table, deletes+reinserts into the `conversations` FTS5 table, and tracks in `indexed_at`, all in one transaction. `last_indexed_at` is advanced to the max `updated_at` seen. `Build` accepts a `context.Context` so it can be cancelled on quit.
4. **Search** (`index.Search`): builds an FTS5 MATCH expression from the user's free-text query (see "FTS5 query building" below), runs a JOIN against the `sessions` table for metadata, ranks by negated `bm25()` with column weights `[0, 2.0, 1.0, 4.0, 0.4]` (title, body, written_files, read_files), and returns snippet excerpts.
5. **Browse**: empty query calls `ListRecent` (newest `updated_at` first); the stable `#N` numbering shown next to each result comes from `ListOldest`, rebuilt on empty-query so new conversations append at the end without renumbering existing ones.
6. **Detail view**: opens a session in the right pane, which expands to ~70% width (`detailProportion`) and grows to **full terminal height** (the header moves into the left pane). afterglow does **not** render the conversation itself; it runs `crush session show <id> --data-dir <dir>` on a PTY (see gotcha below) and pipes the PTY reader **directly** into an **embedded moor pager** via `moor.PageFromStreamWithScreen`. moor starts rendering the first chunk before crush has finished writing — no full-conversation buffering. `startDetailStream` manages the lifecycle: crush exits → close PTY → moor sees EOF; user presses q → moor returns → kill crush; detail closed → context cancel + EventExit → both converge. A 16ms tick (`moorTickMsg`) causes bubbletea to re-render and pick up moor's latest output. `openInCrush` (`Ctrl-O`) runs `crush --session <id> --data-dir <dir>` via `tea.ExecProcess`. When the detail pane is focused, all keys except `ctrl+c`, `ctrl+o`, `ctrl+y`, and `tab` are forwarded to moor; moor handles `q` (exit), `esc` (cancel search), `/` (search), `&` (filter), scrolling, etc.

### Parts parsing is indexing-only now

`crushdb.PartsExtract` walks `messages.parts` JSON to return searchable `body` (text + reasoning "thinking") and `FileTouch` paths (write/edit/multiedit/lsp_* = "write", view/read/etc = "read"; binary attachments = "read"). It deliberately **skips** tool results and shell output — they are large/noisy and would dominate the index. The old `PartsDisplay`/path-tree renderer was removed when the detail view moved to `crush session show`; don't re-add hand-rolled message rendering — use crush's output.

### FTS5 query building

`index.BuildMatchExpr` (`search.go`) turns free text into a MATCH expression by splitting on whitespace, quoting each token as a phrase, and AND-ing the phrases. With the trigram tokenizer this means every token must appear as a substring of an indexed column (so `user` matches `userForm` / `add_user_form`, which a whole-word tokenizer would miss). Embedded `"` is escaped by doubling (`""`), the only quoting rule FTS5 string literals need. Bare FTS5 keywords (AND/OR/NOT/NEAR) are also quoted so they match literally. Do not "simplify" this to a bare token stream — quoting is what prevents users from crafting malformed or overly broad queries.

The FTS5 table uses `tokenize = 'porter trigram'`. Trigram matching gives substring search for code identifiers and paths (so `user` matches `userForm`, `add_user_form`), which is the whole point for a crush-search tool — a whole-word tokenizer like unicode61 was tried and dropped because it stops matching camelCase/snake_case identifiers. Trigram bm25 scores have tiny absolute values (common trigrams have near-zero IDF), so the TUI shows each result's score as a percentage of the strongest hit in the result set, not the raw bm25 number. Don't switch to a whole-word tokenizer without checking that code-identifier substring search still works.

Result scores are shown as a **percentage of the strongest hit** in the result set, not raw bm25 — raw bm25 values are tokenizer-dependent and tiny and read as `0.00`.

### Index schema versioning

`index.schemaVersion` (currently **3**) is stored in the `meta` table. On `Open`, `migrateSchema` drops every index table when the stored version differs from the current one, then `schema` is re-applied and a full rebuild repopulates it. So changing the schema or tokenizer just requires bumping `schemaVersion` — no manual `.afterglow.idx` deletion needed.

## Embedded moor pager

The detail pane uses moor as a Go library, not a subprocess. The architecture:

- **`bubbleScreen`** (`moorscreen.go`) implements `twin.Screen` with a double-buffered cell grid. moor writes to the back buffer (`cells`) via `Clear`/`SetCell`; `Show()` snapshots to the front buffer (`frontCells`); `Render()` converts the front buffer to an ANSI string for bubbletea's `View`. This double-buffering prevents flicker — `Render()` always sees a complete frame, never a half-updated grid mid-redraw.
- **Render caching**: `Render()` skips work if `version == lastRenderedVersion`. `resize()` invalidates the cache (`lastRenderedVersion = version + 1`, `cachedRender = ""`) so stale content at old dimensions is never returned.
- **Event forwarding**: `handleDetailKeys` translates `tea.KeyMsg` → `twin.Event` via `teaKeyToTwinEvent` and sends to `screen.Events()`. Coalesced runes ("jjj") are sent individually via `sendRunesToMoor`. Mouse wheel events are forwarded as `twin.NewEventMouse`.
- **Key conflict resolution**: when the detail pane is focused, `updateBrowse` only intercepts `ctrl+c`, `ctrl+o`, `ctrl+y`, and `tab`. Everything else goes to moor. moor handles `q` (exit → `moorDoneMsg` → `closeDetail`), `esc`, `/`, `&`, `j`/`k`, etc.
- **Lifecycle**: `openDetail` fetches `crush session show` via PTY → `moorContentMsg` → creates `bubbleScreen` + starts `moor.PageFromStreamWithScreen` in a goroutine + starts `moorTick`. `closeDetail` is the **single owner of the `bubbleScreen` lifecycle**: it calls `screen.Close()` (which sends `EventExit` to unblock the moor goroutine) whether moor exited on its own (`q` → `moorDoneMsg` → `closeDetail`) or the user closed the pane (`esc` → `closeDetail`). moor no longer closes a caller-supplied screen — the caller owns the lifecycle per the fork's `PageFromStreamWithScreen` contract. `moorDoneMsg` just sets status and delegates to `closeDetail`; it does not touch `detailScreen` itself.
- **Rendering**: `Render()` mirrors twin's `renderLine` — wide-rune continuation cells are skipped, trailing whitespace is stripped with background-color awareness, `\x1b[K` clears stale EOL content.

### Why moor is embedded, not subprocessed

moor is a full-screen pager that uses `twin` (its own terminal screen library). It cannot be rendered inside a bubbletea pane as a subprocess — `tea.ExecProcess` takes over the whole terminal. The fork adds `PageFromStreamWithScreen(reader, screen, options)` which accepts a custom `twin.Screen`, enabling moor to render into our `bubbleScreen` instead of the real terminal. The fork also adds `NewEventRune`/`NewEventKeyCode`/`NewEventMouse` constructors because `twin`'s event structs have unexported fields — without these, external code cannot create events to feed into a custom screen.

## Conventions and gotchas

- **Timestamp units are inconsistent.** The crush schema comments say "milliseconds" but the stored `created_at`/`updated_at` values are actually **Unix seconds**. `index.FormatTime` uses `time.Unix(sec, 0)`. Don't "fix" this to milliseconds — display will break.
- **Source DB is read-only by construction.** `crushdb.Open` uses `?mode=ro` and `SetMaxOpenConns(runtime.NumCPU())` (min 2) to allow concurrent reads during parallel index builds. Never add writes against the source DB; all writes go to the sidecar index.
- **Index DB uses WAL.** `index.Open` sets `journal_mode=WAL` and `synchronous=NORMAL` for fast incremental builds. The `crush.db-wal` / `crush.db-shm` files in the repo belong to the sample source DB and are unrelated to the index's own WAL.
- **Path normalization is minimal.** `normalizePath` only trims whitespace and strips a `file://` prefix; the leading home/repo prefix is kept on purpose so trigram matches on path components (e.g. `Sidebar.svelte`) still work. Display-time shortening is done separately by `relativePath` in `tui.go`, which strips `/Users/<name>/<repo>/` (and `/home/...`) prefixes. The two functions exist for different stages; do not merge them.
- **Written files come from two sources.** `collectSession` prefers the authoritative `files` table (via `WrittenFilePaths`) and also collects paths from tool calls in `PartsExtract` (`write`/`edit`/`multiedit`/`lsp_replace_symbol`/`lsp_rename` — the `writeTools` set in `parts.go`). Read paths come from `read_files` plus `view`/read-tool touches and binary attachments. Paths that appear in both sets are removed from the read set so they aren't double-counted.
- **Hand-rolled sort and width tables.** `index.go` uses an insertion sort (`sortStrings`) instead of importing `sort` — kept tiny on purpose because the slice is small. `textwrap.go`'s `runeWidth` treats every non-ASCII rune as width 1; wide CJK runes are not handled correctly. A real width table was deliberately not imported. Don't add one unless you're willing to take the dependency.
- **No emoji/log symbols in source code.** Match the existing terse comment style — comments explain *why*, not *what*. Banner colors and gradient are hardcoded in `banner.go`; the pink→blue pair (`#ff8cf0`/`#8db5ff`) is reused across the TUI palette.
- **Banner is pre-rendered once.** `bannerFor` uses `sync.Once` to render both 1.0× and 0.5× banners on first use; terminal height and whether a conversation is open decide which (or none) is shown. A conversation being open forces the compact 0.5× banner. Don't re-render per frame. Shadow is only applied at 1.0× scale, never at 0.5×.
- **Header height uses `lipgloss.Height(m.headerView())`, not a separate function.** Do not reintroduce a `headerHeight()` function that tries to predict the line count — any mismatch between the prediction and the actual rendered output causes the layout to overflow the terminal and scroll up. The header is always multi-line: title (banner or compact text) on line(s) 1, conversation count on the next line, sort status on the next. `layout()` sets `m.leftW` first, then computes `headerH` from the actual rendered `headerView()` so the banner width check uses the correct left pane width.
- **lipgloss `Width().Render()` on ANSI-heavy content breaks line counts.** Do not render the left column (which contains the banner's dense ANSI gradient) through `lipgloss.NewStyle().Width(w).Render()` — lipgloss miscounts visible width of lines containing many ANSI escape codes and inserts spurious line breaks, producing extra lines that overflow the terminal. The left column content is already the correct width from its sub-components; pass it through raw. `dimText` uses `lipgloss.NewStyle().Faint(true).Render(s)` (no `Width`/`Height`) for the same reason.
- **Selection scroll math.** Results have **variable per-item heights** (`m.itemHeights`), so `resultIndexAt` and `scrollToSelection` accumulate heights rather than using a fixed row stride. If you change how `renderResult` emits lines, update `itemHeights` accounting in `rebuildResultsView` (it appends `len(lines)+1` to account for the blank separator).
- **`q` quits only when the search box is not focused.** When the input is focused, `q` is a normal search character. When the detail pane (moor) is focused, `q` is forwarded to moor (which exits the pager → `moorDoneMsg` → `closeDetail`).
- **`openInCrush` suspends the TUI.** `Ctrl-O` runs `crush --session <id> --data-dir <dir>` via `tea.ExecProcess`; afterglow resumes when crush exits. `crush` must be on `PATH` or a status hint is shown.
- **`crush session show` runs on a PTY, not a pipe.** crush computes its wrap width as `min(term.GetSize(os.Stdout), 120)` with a fallback of 80 when stdout isn't a TTY, and emits ANSI colors only when it sees a real terminal. Capturing via `cmd.Output()` gave crush a pipe, so it fell back to 80 columns and stripped colors. `startDetailStream` therefore runs crush on a PTY sized to the detail pane via `creack/pty`: crush sees a terminal of the pane's width, wraps to `min(paneWidth, 120)`, and emits truecolor natively. The PTY reader is passed **directly** to moor via `PageFromStreamWithScreen` — moor reads from the PTY fd, so it starts rendering the first chunk before crush has finished writing. When crush exits, closing the PTY fd gives moor EOF. If moor exits first (user q), crush is killed and the PTY closed. A 30s deadline guards against a runaway child. `ptyRows` is set to 10000 so crush never spawns its own pager (`less -R`) inside the PTY, which would block forever waiting for keystrokes. The output is piped into moor verbatim — do not `wrapText` it or re-wrap it in a lipgloss style. crush ignores `COLUMNS`; only a PTY (TIOCGWINSZ) changes its width.
- **Score colormap.** `scoreColor` interpolates red (255,60,60) → green (100,220,80) by relative score against `m.maxScore`. In browse mode (no scores) it returns dim orange so the result list isn't a flat color.
- **Race detection.** Use `go build -race` and `go test -race` to catch data races, especially in the moor embedding (moor runs in a goroutine, `bubbleScreen` is accessed from both the goroutine and bubbletea's main loop). The `sync.Mutex` in `bubbleScreen` protects all shared state.

## Non-obvious files in the repo root

- `bit-test-1.txt`, `bit-test-2.txt` — manual banner-render scratch outputs, not source. Safe to ignore.
- `crush.db`, `crush.db-shm`, `crush.db-wal` — a sample source database committed for local testing. Do not assume the user's real `crush.db` has the same contents.
- `crush.afterglow.idx` — the sidecar index for the sample DB; safe to delete, will be rebuilt on next run.
- `afterglow` — a checked-in build of the binary; rebuild with `go build -o afterglow .` rather than editing it.

## When making changes

- After touching the index schema, tokenizer, or `Build`, bump `index.schemaVersion` so `migrateSchema` drops and rebuilds; then run and confirm a clean rebuild works. (No need to delete `.afterglow.idx` by hand.)
- After touching `PartsExtract`, rebuild the index and re-open a conversation to verify both indexing and the detail view still render sensibly.
- After touching `renderResult` or anything that changes the number of lines per result, verify the variable-height scroll in `rebuildResultsView`/`scrollToSelection` still tracks correctly.
- After touching layout/header/banner code, test the total output height at multiple terminal sizes (e.g. 52 rows × 120/176/200 cols) with both banner and compact header — the total must equal the terminal height exactly or the terminal scrolls. Use `lipgloss.Height(m.headerView())` as the single source of truth for header height; never reintroduce a separate `headerHeight()` function.
- After touching the moor embedding or `bubbleScreen`, run with `-race` to catch data races between the moor goroutine and bubbletea's main loop.
- Keep `README.md` in sync with user-visible behavior (keys, index columns, run/build instructions).
- `crushdb.HashID` must stay byte-for-byte identical to crush's `internal/session.HashID` (hex XXH3 of the UUID) — if crush ever changes it, session ids and `crush session show` resolution break.
- The moor fork (`replace` in `go.mod`) has three commits: `PageFromStreamWithScreen`, event constructors, and the screen-ownership fix (moor no longer closes a caller-supplied screen; the caller owns the lifecycle, and `Options.QuitIfOneScreen` is rejected for caller-supplied screens). afterglow's `closeDetail` is the single owner of the `bubbleScreen` lifecycle — it calls `screen.Close()` whether moor exited on its own (`q` → `moorDoneMsg`) or the user closed the pane (`esc`). The fork's `twin.Screen` also now requires a no-op `SetProgress(state, percent)` (OSC 9;4 progress bar); `bubbleScreen` implements it as a no-op since the host TUI owns the terminal. If you need to change `twin` or `pkg/moor`, do it in the fork at `/Users/pu239/moor` on branch `pu239/embed-custom-screen`, not in this repo.
