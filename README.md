# afterglow

A terminal UI for searching conversations stored in a
[`charmbracelet/crush`](https://github.com/charmbracelet/crush) database
(`crush.db`). It parses the crush database, builds a full-text search index over
your conversations, and lets you search them by message text and the files that
were written/edited.

The source `crush.db` is opened **read-only** and is never modified. A sidecar
FTS5 index is written next to it (`<name>.afterglow.idx`).

## Build

```sh
go build -o afterglow .
```

No CGO is required (`modernc.org/sqlite` is a pure-Go SQLite with FTS5 enabled
by default). The ASCII title banner is rendered with the
[`bit`](https://github.com/paulilaaso/bit) ansifonts library: the `kubasta`
font, 2-pixel character spacing, a pink→blue gradient, a 1-pixel shadow at full
scale, and an automatic 0.5× scale on short terminals (no shadow at that scale).
On terminals too narrow or short for the banner it falls back to a compact
styled title.

## Run

```sh
./afterglow [path/to/crush.db]
# default path: .crush/crush.db
```

On first launch it builds the index (a second or two for a typical crush.db);
subsequent runs are incremental — only sessions whose `updated_at` advanced are
re-indexed.

### Companion tools

The conversation view is delegated to crush itself, so `crush` must be on your
`PATH`. Search/filter inside a conversation uses [`moor`](https://github.com/walles/moor)
if installed (`brew install moor`); without it you still get the scrollable
crush-rendered view, just no moor pager.

## Keys

The UI is two panes: a search pane on the left and a conversation pane on the
right. When a conversation is opened the right pane expands to ~70% width and
grows to the **full terminal height** (the header moves into the left pane so
the conversation gets maximum vertical space). The left pane is truncated, not
reflowed.

Search is debounced (~160ms) so fast typing only fires one search.

| Key            | Action                                  |
| -------------- | --------------------------------------- |
| `/`            | Focus the search box                    |
| type           | Live-filter results (debounced)         |
| `↑` / `↓`      | Move selection (left pane)             |
| `Enter`        | Open the conversation in the right pane |
| `Tab`          | Switch focus between panes             |
| `j` / `k`      | Scroll the conversation (detail pane)   |
| `g` / `G`      | Top / bottom of conversation            |
| `Ctrl-↑` / `Ctrl-↓`| Page up / down                          |
| `m`            | Page the conversation through `moor` (search/filter) |
| `y`            | Copy the session id to the clipboard    |
| `Ctrl-O`       | Open the current session in `crush`     |
| `Backspace`    | Close the conversation pane (back to search) |
| `q`            | Quit                                    |

### Mouse

- **Scroll wheel** scrolls whichever pane is under the cursor (results on the
  left, conversation on the right).
- **Left-click** a result to open it in the conversation pane; click the search
  box to focus it; click the conversation pane to focus scrolling there.
- **Right-click** a result (or the open conversation) to resume that session in
  an external `crush` process (same as `Ctrl-O`).

### Opening a session in crush

`Ctrl-O` (or a right-click) suspends afterglow and runs
`crush --session <id> --data-dir <dir>` in the current terminal; when crush
exits, afterglow resumes. It acts on the conversation currently shown in the
right pane, or the selected result if none is open.

### Session view

The conversation pane renders `crush session show <id>` directly — crush's own
pre-formatted view of the session — rather than afterglow re-rendering it. Press
`m` to hand the same output to `moor` for find-as-you-type search and `&`
filtering; `q` in moor returns you to afterglow.

Session ids are crush's short XXH3 hashes of the session UUID (e.g. `f0e252f`),
the same ones `crush session list` shows, so anything you copy with `y` or see
in the header works with `crush session show`/`--session`.

## How the index works

One FTS5 row per session, with weighted columns so `bm25` ranking prefers written
files over merely-read ones:

| column        | source                              | bm25 weight |
| ------------- | ----------------------------------- | -----------: |
| `title`       | session title                       | 2.0          |
| `body`        | message `text` + `reasoning` parts | 1.0          |
| `written_files` | distinct paths from the `files` table + write/edit/multiedit tool calls | 4.0 |
| `read_files`  | distinct paths from `read_files` + `view`/binary attachment paths | 0.4 |

Large/noisy payloads (tool results, shell output, base64 attachment bodies) are
deliberately **not** indexed.

The FTS5 table uses the `porter trigram` tokenizer: trigram matching gives
robust substring search for code identifiers and file paths (so "user form"
still matches `userForm` or `add_user_form` inside indexed code, which a
whole-word tokenizer would miss), and the porter stemmer is layered on top for
light stemming. Because trigram bm25 scores have tiny absolute values (common
trigrams have near-zero IDF), result scores are shown as a percentage of the
strongest hit in the result set, not the raw bm25 number.

Search turns a free-text query into an FTS5 MATCH expression by quoting each
whitespace-separated token as a phrase and AND-ing them, so every token must
appear (after stemming) in at least one indexed column. Result scores are shown
as a percentage of the strongest hit in the result set.

## Project layout

```
main.go                     entry point
internal/crushdb/           read-only reader for a crush.db
internal/index/             FTS5 index builder + searcher
internal/tui/               bubbletea TUI (search, results, detail view)
```
