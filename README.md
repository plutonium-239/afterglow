![logo](logo.svg)

# afterglow

A TUI for remembering your conversations with [`charmbracelet/crush`](https://github.com/charmbracelet/crush). 

It parses the crush database (`crush.db`), builds a full-text search index over your conversations, and lets you search them by message text and the files that were written/edited. Every search also looks at the **meaning** of what you typed, so a conversation turns up even when it shares no word with your query.

The source `crush.db` is opened **read-only** and is never modified. A sidecar FTS5 index is written next to it (`<name>.afterglow.idx`).

## Build

```sh
go build -o afterglow .
```

A build without debug information is about a quarter smaller:

```sh
go build -trimpath -ldflags="-s -w" -o afterglow .
```

Releases are built by GoReleaser from `.goreleaser.yml` for Linux, macOS and Windows (all x64 and arm64); see [`CHANGELOG.md`](CHANGELOG.md) for the changes of each release. 
`./afterglow --version` prints the banner, the version, the commit and the build date. `-h` and `--help` print the banner and the usage.

Go 1.27 or newer is required (the embedding models run on GoMLX). No CGO is required (`modernc.org/sqlite` is a pure-Go SQLite with FTS5 enabled by default). The ASCII title banner is rendered with the [`bit`](https://github.com/paulilaaso/bit) ansifonts library: the `kubasta` font, 2-pixel character spacing, a pink→blue gradient, a 1-pixel shadow at full scale, and an automatic 0.5× scale on short terminals (no shadow at that scale). On terminals too narrow or short for the banner it falls back to a compact styled title.

## Run

```sh
./afterglow [--show-deleted] [path/to/crush.db]
# default path: .crush/crush.db
```

With `--show-deleted`, conversations that were deleted in crush are listed and found again, with a `deleted` label. Without the flag they are left out. The number of a conversation (`#N`) does not change when another one is removed, because deleted conversations keep their place in the numbering.

On first launch it builds the index. The keyword part (sqlite FTS5) takes a second or two for a typical crush.db; when the embedding models are available every conversation is also cut into pieces of about 800 characters and encoded, which takes about 10 seconds for a sample database of 60 conversations (the encoding runs across all CPU cores). Subsequent runs are incremental — only sessions whose `updated_at` advanced are re-indexed, plus sessions that were renamed in crush, which does not move `updated_at`.

Quitting while the index is being built keeps what was built so far, so the next start continues from there.

The schema of the index is managed with [goose](https://github.com/pressly/goose), run as a library on every start. When a new release changes the schema, the change is applied to the existing index and the stored conversations are kept. To rebuild the index from scratch anyway, simply delete the `.afterglow.idx` file.

### Companion tools

The conversation view is delegated to crush itself, so `crush` must be on your `PATH`. Searching and filtering inside a conversation is done by [`moor`](https://github.com/walles/moor), which is built into afterglow; nothing else needs to be installed.

## Search

Each query is answered three ways and the three lists are merged:

- **Keywords**: the exact text, including code identifiers and file paths.
- **Dense vectors**: a small embedding model (`blink-code`) finds pieces of conversation with a similar meaning.
- **Sparse terms**: a second model (`shimmer`) finds pieces that share the model's weighted terms with the query.

afterglow merges the three lists by rank using Rank Reciprocal Fusion (RRF). A conversation gets `1 / (60 + rank)` points from each list it is in, rank 1 being the top, and afterglow adds them up. All three lists count the same, so a phrase that describes what you meant can outrank a match on a single keyword. _I'm working on a much better way to combine these results than RRF._

### Model files

The two models are downloaded once from Hugging Face (about 18MB in total, pinned to one revision and checked by sha256) into the cache folder, for example `~/Library/Caches/afterglow/models` on macOS or `~/.cache/afterglow/models` on Linux. After that no network access is needed. If the files are missing, cannot be downloaded or cannot be loaded, afterglow continues with keyword-only search, which works exactly as before.

### Reading the results

- The status line at the top of the results says `semantic: on`, or `semantic: off` with the reason when the models are unavailable.
- The status line says which state is on (`subagents: hidden` or `subagents: only`), and searches follow the same filter.
- A `~` before the title marks a conversation that no keyword matched: only its meaning was close to the query. Its excerpt is the piece of the conversation that matched best.
- A `subagent` or `agentic fetch` tag before the title marks a session that a subagent tool started, not you.
- A strip runs down the left of the results without a gap, coloured with the score of each result, red for the weakest and green for the strongest. Each result's strip is as wide as its rank: one character for ranks 1 to 9, two for 10 to 99, three from 100. The rank is written inside the strip on the first line of a result, for ranks 1, 2, 3 and then every fifth (5, 10, 15 and so on); the other results leave it blank. Without a query the strip is blank.
- The score itself is at the end of each result's title line, for example `(4.49)`. It is the score the list is sorted by: two decimals for a keyword score and three for a score where keywords and meaning are combined.
- The `#N` at the start of the line is the conversation's number in the list of all conversations, which does not change between searches.
- The excerpt under each result shows the words you searched for, taken from the part of the conversation where they sit closest together. afterglow builds it itself, so a very long conversation no longer slows a search down. (it turned out sqlite fts5 was very slow on this task)

## Keys

The UI is two panes: a search pane on the left and a conversation pane on the right. When a conversation is opened the right pane expands to ~70% width and grows to the **full terminal height** (the header moves into the left pane so the conversation gets maximum vertical space). The left pane is truncated, not reflowed.

Search is debounced (~160ms) so fast typing only fires one search.

The keys depend on where the focus is. The help line at the bottom always shows the keys that work right now.

**In the search box** (after `/`, or after typing a letter anywhere in the search pane):

| Key                 | Action                            |
|---------------------|-----------------------------------|
| type                | Search (debounced)                |
| `↑` / `↓`           | Move the selection                |
| `Ctrl-↑` / `Ctrl-↓` | Move the selection by half a page |
| `Enter`             | Open the selected conversation    |
| `Ctrl-S`            | Filter subagent sessions          |
| `Esc`               | Leave the search box              |
| `Tab`               | Go to the open conversation       |
| `Ctrl-C`            | Quit                              |

**In the search pane, outside the search box** (after one `Esc`):

| Key                 | Action                                                          |
|---------------------|-----------------------------------------------------------------|
| `/`                 | Focus the search box                                            |
| any letter          | Focus the search box and type it                                |
| `↑` / `↓`           | Move the selection                                              |
| `Ctrl-↑` / `Ctrl-↓` | Move the selection by half a page                               |
| `Enter`             | Open the selected conversation                                  |
| `y`                 | Copy the session id to the clipboard                            |
| `Ctrl-O`            | Open the current session in `crush`                             |
| `Ctrl-S`            | Filter subagent sessions                                        |
| `Tab`               | Focus the open conversation                                     |
| `Backspace`         | Close the conversation, or focus the search box if none is open |
| `q`, `Ctrl-C`       | Quit                                                            |

**In the conversation pane** (after `Enter` on a result or `Tab`):

The keys go to the `moor` pager that is built into afterglow, which handles scrolling, `/` to search inside the conversation and `&` to filter it.

| Key        | Action                                               |
|------------|------------------------------------------------------|
| `q`, `Esc` | Close the conversation and return to the search pane |
| `Ctrl-Y`   | Copy the session id to the clipboard                 |
| `Ctrl-O`   | Open the current session in `crush`                  |
| `Ctrl-S`   | Filter subagent sessions                             |
| `Tab`      | Back to the search box                               |
| `Ctrl-C`   | Quit                                                 |

### Mouse

- **Scroll wheel** moves the selection to the next or previous result when the cursor is on the results pane, and scrolls the conversation when it is on the conversation pane.
- **Left-click** a result to open it in the conversation pane; click the search box to focus it; click the conversation pane to focus scrolling there.
- **Right-click** a result (or the open conversation) to resume that session in an external `crush` process (same as `Ctrl-O`).

### Opening a session in crush

`Ctrl-O` (or a right-click) suspends afterglow and runs `crush --session <id> --data-dir <dir>` in the current terminal; when crush exits, afterglow resumes. It acts on the conversation currently shown in the right pane, or the selected result if none is open.

### Session view

The conversation pane renders `crush session show <id>` directly — crush's own pre-formatted view of the session — rather than afterglow re-rendering it. The output is paged by the `moor` pager that is built into afterglow: `/` searches inside the conversation and `&` filters it.

Session ids are crush's short XXH3 hashes of the session UUID (e.g. `f0e252f`), the same ones `crush session list` shows, so anything you copy with `y` or see in the header works with `crush session show`/`--session`.

## How the index works

One FTS5 row per session, with weighted columns so `bm25` ranking prefers written files over merely-read ones:

| column          | source                                                                  | bm25 weight |
|-----------------|-------------------------------------------------------------------------|------------:|
| `title`         | session title                                                           |         2.0 |
| `body`          | message `text` + `reasoning` parts                                      |         1.0 |
| `written_files` | distinct paths from the `files` table + write/edit/multiedit tool calls |         4.0 |
| `read_files`    | distinct paths from `read_files` + `view`/binary attachment paths       |         0.4 |

Large/noisy payloads (tool results, shell output, base64 attachment bodies) are deliberately **not** indexed.

The FTS5 table uses the `porter trigram` tokenizer: trigram matching gives robust substring search for code identifiers and file paths (so "user form" still matches `userForm` or `add_user_form` inside indexed code, which a whole-word tokenizer would miss), and the porter stemmer is layered on top for light stemming. Because trigram bm25 scores vary with the tokenizer, each result is coloured by its score as a share of the strongest hit in the result set, and the number shown is the score itself.

Search turns a free-text query into an FTS5 MATCH expression by quoting each whitespace-separated token as a phrase and AND-ing them, so every token must appear (after stemming) in at least one indexed column. Result scores are shown as they are, and each result is coloured by its score as a share of the strongest hit in the result set.

Besides the keyword index, the index file stores the conversation pieces (`chunks`) with a dense vector for each (`chunk_vectors`, a vec0 table) and their sparse terms (`chunk_terms`). For the sample database (60 conversations) this makes the file about 64MB.

## Project layout

```
main.go                     entry point
internal/crushdb/           read-only reader for a crush.db
internal/index/             FTS5 index + chunk vectors and terms, builder + searcher
internal/models/            tokenizer and the two embedding models, model file download
internal/tui/               bubbletea TUI (search, results, detail view)
```
