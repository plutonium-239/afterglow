# AGENTS.md

Guide for AI agents working in the `afterglow` repository.

## What this is

`afterglow` is a Go TUI (bubbletea) for full-text searching conversations stored in a [`charmbracelet/crush`](https://github.com/charmbracelet/crush) database (`crush.db`). It parses the source DB **read-only**, builds a sidecar SQLite FTS5 index next to it (`<name>.afterglow.idx`), and serves a two-pane search/browse UI over it. The original `crush.db` is never written to.

The original project spec lives in `TASK.md`; `README.md` is the user-facing doc and is kept in sync with behavior.

## Commands

```sh
go build -o afterglow .        # build the binary into ./afterglow
go build -trimpath -ldflags="-s -w" -o afterglow .   # the same, without debug information (a quarter smaller)
go run . [path/to/crush.db]   # build + run in one step (default db: .crush/crush.db)
go vet ./...                  # there is no linter config; use go vet
go test ./...                 # plain unit tests, fast, no model files needed
go test -race ./...          # the same with the race detector
# Tests behind the `fixtures` build tag need the model files and the sample
# crush.db; they skip when the files are absent.
go test -race -tags fixtures ./internal/models/
go test -tags fixtures -run TestQueryComparison -v ./internal/index/
```

- No CGO is required. SQLite is `modernc.org/sqlite` (pure Go) with FTS5 enabled by default — do not swap in `mattn/go-sqlite3`, it would break the no-CGO build and the FTS5 `porter trigram` tokenizer usage. Keep it at v1.62.0 or newer, which includes the `vec` extension.
- Go 1.27 or newer is required (`go 1.27` in `go.mod`), because GoMLX needs it. That line is a minimum version, not a pin: raise it when a dependency needs a newer Go.
- Runtime deps on PATH: `crush` (for the session view and `--session` resume) and `moor` (embedded as a Go library for the in-conversation pager). afterglow degrades gracefully if `crush` is missing.

## Releases

- `CHANGELOG.md` is written by hand and is the source of truth for what changed. Every release gets a `## <tag>` section below `## Unreleased`, newest first. It is written as a user-facing document.
- `.goreleaser.yml` builds six binaries (`linux`, `darwin` and `windows`, each `amd64` and `arm64`) with `CGO_ENABLED=0`, `-s -w` and the version, commit and build date passed to the `Version`, `Commit` and `BuildDate` variables of `main.go`. It makes a `.tar.gz` per target (a `.zip` for Windows) and one checksum file. The release is a draft, so it is published by hand.
- `.github/workflows/goreleaser.yml` runs on one Linux runner. It builds a tag and makes the draft release `afterglow-<tag>` when a tag is pushed, or when started by hand with the tag given as input. The input allows releasing an old commit: the tag must already exist, the binaries are built from the tagged commit, and the release notes are always copied from the section of that tag in `CHANGELOG.md` on `main`. The section is cut out by the Linux binary of the `markdown-extract` fork (`plutonium-239/markdown-extract`, release `v2.1.1`), which the workflow downloads with `curl`; the pattern matches the heading text alone, so it is `^<tag>\b` without the `##`. A commit that lacks `.goreleaser.yml` gets the file from `main`, which is why the by-hand run passes `--config`. A tag pushed on a commit that lacks the workflow file starts nothing, so use the input for those. Started by hand without a tag it makes a snapshot build of the branch with no release and uploads the archives as a build artifact.
- `.github/workflows/test.yml` runs on pull requests: `go vet ./...` and `go test ./...` on Linux, macOS and Windows. It uses no build tags and no race detector.
- Both workflows install the Go named in the `go` line of `go.mod`.

## Project layout

```
main.go                        entry point: arg parsing, opens src + index, runs TUI
internal/crushdb/              READ-ONLY reader for a crush.db
  reader.go                     DB handle, schema verify, sessions/messages/files queries, HashID/ShortID
  parts.go                      message-parts JSON parsing for indexing (PartsExtract)
internal/index/                sidecar index: FTS5 keyword index + chunk vectors and terms
  index.go                      Open/Close, adoption of indexes made before goose, incremental Build, collectSession
  migrations/*.sql              goose migrations: 00001_init, 00002_chunks, 00003_keep_deleted, 00004_session_kind
  search.go                     Search, ListSessions, BuildMatchExpr, FormatTime
  excerpt.go                    body excerpt built in Go: excerpt, queryWords
  blended.go                    SearchBlended and Reciprocal Rank Fusion
  chunk.go                      chunkSession: cutting a session's text into pieces
  embedder.go                   Embedder, SetEmbedder, vectorBlob, NearestChunks, ChunksByTerms
internal/models/               tokenizer and embedding models for semantic search
  tokenizer.go                  tokenizer.json loader and Encode (via gomlx go-huggingface)
  dense.go                      blink-code: token id lookup, mean pooling, normalization
  sparse.go                     shimmer: document and query vectors as weighted terms
  safetensors.go                reader for the model.safetensors files
  files.go                      pinned model files: sha256 check, download, cache, LoadModels
  testdata/make_fixtures.py     writes the parity fixtures from the Python reference
internal/tui/                  bubbletea UI
  tui.go                        root model, Update/View, layout, results + embedded-moor detail view
  moorscreen.go                 bubbleScreen: twin.Screen impl that renders to a string for bubbletea
  banner.go                     ASCII "afterglow" banner via bit ansifonts
  spinner.go                    loading spinner
```

`cmd/` exists but is empty. Do not assume a `cmd/afterglow` layout — the binary is built from `main.go` at the repo root.

The repo also contains build artifacts checked in alongside source: `afterglow` (binary), `crush.db` + `crush.db-shm`/`-wal` (sample source DB), `crush.afterglow.idx` (sample sidecar index), and `bit-test-*.txt` (banner render scratch files). These are **not** source and should not be edited as code.

## Session ids

The source `crush.db` keys sessions by UUID, but crush's UI and CLI use a short **XXH3 hash** of that UUID (e.g. UUID `ff9d80a5-…` → hash `f0e252f92841a1e7`, shown as `f0e252f`). `crush session show`/`--session` accept either the full UUID or the hash prefix, but **not** a UUID prefix. afterglow reproduces crush's `internal/session.HashID` in `crushdb.HashID` (and `ShortID` for display) so it can show the same id crush shows for any crush.db, including copies crush itself can't see. `y` and `ctrl+y` copy the crush hash id.

## Architecture and data flow

1. **`main.go`** parses the arguments (`--show-deleted`, `--version`, `parseArgs`), resolves the db path (default `.crush/crush.db`, relative to the current directory), opens the source read-only via `crushdb.Open`, verifies the schema, derives the sidecar index path by stripping `.db`/`.sqlite`/`.sqlite3` and appending `.afterglow.idx`, opens it via `index.Open`, passes the flag on with `SetShowDeleted`, and starts the bubbletea program with `tea.WithAltScreen` + `tea.WithMouseCellMotion`. One context is passed to both the program and the TUI and is cancelled when afterglow exits.
2. **Loading phase** (`tui.go` `phaseLoading`): `Init` batches a spinner tick with a chain of commands. First the model cache is checked (`models.MissingModelFiles`); files that are missing are downloaded (`models.EnsureModels`) and then loaded (`models.LoadModels`). Each step names itself on the loading screen. Whatever fails, the index build starts next (`startIndexBuild`, which runs `index.Build` in a command goroutine) and the reason is shown as `semantic: off (...)`. On `indexBuildMsg` the model flips to `phaseBrowse` and runs an initial empty-query search. Quitting while the build runs only asks it to stop (`quitting`); the program ends when `indexBuildMsg` arrives, or after `quitGrace` (5 s) whatever happened.
3. **Index build** (`index.Build`): incremental. It reads `meta.last_indexed_at` and asks the source DB for sessions with `updated_at > since`. Collection (JSON parsing + source DB reads) and, when an embedder is set, chunking and embedding, run in a worker pool (`runtime.NumCPU()` goroutines), because tokenizing is the slow part (about 0.7 ms per piece); results feed through a bounded channel to a single-goroutine inserter that upserts into the `sessions` table, deletes+reinserts into the `conversations` FTS5 table, replaces the session's `chunks`, `chunk_vectors` and `chunk_terms` rows, all in one transaction. `last_indexed_at` is advanced to the max `updated_at` stored. `Build` accepts a `context.Context` so it can be stopped on quit: a stopped build commits what it stored, and `last_indexed_at` then stops at the first session it did not store, so the next build picks up from there. A failed build stops its workers. The build also compares the index with the titles in the source (`goneOrChanged`): a session the source no longer has is marked `deleted = 1` instead of being removed, and a session that is back after a delete or whose title changed is indexed again. crush renames without moving `updated_at`, so a rename cannot be found any other way.
4. **Search** (`index.SearchBlended`, which `runSearch` calls): the keyword leg is `index.Search`, which builds an FTS5 MATCH expression from the user's free-text query (see "FTS5 query building" below), runs a JOIN against the `sessions` table for metadata, ranks by negated `bm25()` with column weights `[0, 2.0, 1.0, 4.0, 0.4]` (title, body, written_files, read_files), and returns snippet excerpts. The title and file snippets come from SQLite's `snippet()`; the body excerpt is built in Go from the stored text (see "Known slow keyword queries"). When an embedder is set and chunks are stored, the dense and sparse legs are fused with it (see "Semantic search").
5. **Browse**: empty query calls `ListSessions(false, …)` (newest `updated_at` first); the stable `#N` numbering shown next to each result comes from `ListSessions(true, …)`, rebuilt on empty-query so new conversations append at the end without renumbering existing ones.
6. **Detail view**: opens a session in the right pane, which expands to ~70% width (`detailProportion`) and grows to **full terminal height** (the header moves into the left pane). afterglow does **not** render the conversation itself; it runs `crush session show <id> --data-dir <dir>` on a PTY (see gotcha below) and pipes the PTY reader **directly** into an **embedded moor pager** via `moor.PageFromStreamWithScreen`. moor starts rendering the first chunk before crush has finished writing — no full-conversation buffering. `startDetailStream` manages the lifecycle: crush exits → close PTY → moor sees EOF; user presses q → moor returns → kill crush; detail closed → context cancel + EventExit → both converge. A 16ms tick (`moorTickMsg`) causes bubbletea to re-render and pick up moor's latest output. `openInCrush` (`Ctrl-O`) runs `crush --session <id> --data-dir <dir>` via `tea.ExecProcess`. When the detail pane is focused, all keys except `ctrl+c`, `ctrl+o`, `ctrl+y`, `ctrl+s`, and `tab` are forwarded to moor; moor handles `q` (exit), `esc` (cancel search), `/` (search), `&` (filter), scrolling, etc.

### Parts parsing is indexing-only now

`crushdb.PartsExtract` walks `messages.parts` JSON to return searchable `body` (text + reasoning "thinking") and `FileTouch` paths (write/edit/multiedit/lsp_* = "write", view/read/etc = "read"; binary attachments = "read"). It deliberately **skips** tool results and shell output — they are large/noisy and would dominate the index. The old `PartsDisplay`/path-tree renderer was removed when the detail view moved to `crush session show`; don't re-add hand-rolled message rendering — use crush's output.

### FTS5 query building

`index.BuildMatchExpr` (`search.go`) turns free text into a MATCH expression by splitting on whitespace, quoting each token as a phrase, and AND-ing the phrases. With the trigram tokenizer this means every token must appear as a substring of an indexed column (so `user` matches `userForm` / `add_user_form`, which a whole-word tokenizer would miss). Embedded `"` is escaped by doubling (`""`), the only quoting rule FTS5 string literals need. Bare FTS5 keywords (AND/OR/NOT/NEAR) are also quoted so they match literally. Do not "simplify" this to a bare token stream — quoting is what prevents users from crafting malformed or overly broad queries.

The FTS5 table uses `tokenize = 'porter trigram'`. Trigram matching gives substring search for code identifiers and paths (so `user` matches `userForm`, `add_user_form`), which is the whole point for a crush-search tool — a whole-word tokenizer like unicode61 was tried and dropped because it stops matching camelCase/snake_case identifiers. Trigram bm25 scores vary with the tokenizer (common trigrams have near-zero IDF), so the TUI colours each result by its score as a share of the strongest hit in the result set. Don't switch to a whole-word tokenizer without checking that code-identifier substring search still works.

The number at the end of each result's title line is its **score as it is**, two decimals for a keyword score and three for a fused rank score (which lies between 1/61 and 3/61), as `(0.049)`. The rank of a result is not written as text: it is on the strip (see "Result strip"). The `#N` at the start of the line is the conversation's number, which comes from `ListSessions(true, …)` and does not change between searches.

#### Result strip

Every line of a result starts with the strip (`renderResult` in `tui.go`), and the line after a result has it too (`stripLine`, written by `rebuildResultsView`), so the strip is one unbroken thread from the first result to the last. In search mode it has the result's score color as its background; in browse mode it is blank. The strip keeps its color on a selected row, like the kind tag, by being a `seg` with its own `sel` style. `resultScore` picks the score it is colored by, so that `renderResult` and `stripLine` agree.

The width of the strip of a result comes from `stripWidth(rank)`: as many cells as its rank has digits, one for ranks 1 to 9, two for 10 to 99 and three from 100, so the rank fits inside it and results whose ranks have the same number of digits start at the same place. `renderResult` finds the width itself from the result's place in the list; in browse mode, where there is no rank, the strip is one blank cell.

The rank of a result in its result set is written inside the strip on its first line only, with dark bold digits (`colOnScore`) on the score color, and only for the ranks `rankLabelled` returns true for: 1, 2, 3 and then every fifth. The other lines of the result have a blank strip of the same width; an unlabelled result has a blank strip everywhere.

### Index schema versioning

The index schema is managed by goose (`github.com/pressly/goose/v3`), run as a library by `index.Open` on every start. The migrations are the embedded SQL files in `internal/index/migrations/`, numbered from 1. goose records the applied ones in the `goose_db_version` table of the index; there is no schema version in `meta` any more and no `schemaVersion` constant.

- **To change the schema, add a migration file** with the next number. Write it so that it keeps the stored data: goose runs it on the user's existing index. There are no Down sections, because the app never rolls back.
- **Goose runs each migration in a transaction.** A statement with semicolons inside it needs `-- +goose StatementBegin` and `-- +goose StatementEnd` around it.
- **A change to the stored text, chunks, vectors or terms needs a new index of every session.** goose only changes the tables; it does not know how to fill them. Only then make the migration delete the `embedded` key and set `last_indexed_at` to `0` in `meta`, so the next build indexes and encodes every session again. That throws away work that takes about 10 seconds on the sample database, so never do it for a column that can be filled another way: a column whose values come from the source DB gets a fill step in `Build` that only writes the column, like `fillKinds`.
- **A fill step must be able to tell the rows it still has to do.** `kind` is `''` for a session the user started, so a row with a parent and no kind is one that was stored before the column existed. The step runs on every build and finds nothing once it is done.
- **The `conversations` tokenizer is fixed when the table is created.** To change it, a migration has to drop and recreate the table, and fill it again as above.
- **A statement that must not fail on an index that already has it uses `IF NOT EXISTS`.** The first two migrations are written this way, because they also run on an index made before goose (see below).

#### Indexes made before goose

An index made by a release before goose has no `goose_db_version` table and its schema version in `meta.schema_version`. `adoptLegacyIndex` (`index.go`) runs before goose on every start and leaves such a file ready for goose:

| Stored version | What happens |
| ---: | --- |
| 5 | goose is told migrations 1, 2 and 3 are applied. Nothing else changes. |
| 4 | goose is told migrations 1 and 2 are applied. The stored sessions, chunks, vectors and terms are kept. |
| 3 | goose is told migration 1 is applied. The stored sessions are kept; the chunks are filled by the next build with an embedder. |
| anything else, or no `meta` table | Every table is dropped and all migrations run. Versions 1 and 2 were never released, so their shape is unknown. |

The migrations goose is not told about are the ones it runs next.

After adoption the `schema_version` key is removed from `meta`, so goose's table is the only record. goose cannot tell whether its table exists on SQLite: it looks for the row of version 0 that it writes when it creates the table. An adoption that writes the table must write that row too, or goose fails with "table goose_db_version already exists".

## Deleted and renamed sessions

- A session that `crush session delete` removed from the source stays in the index with `sessions.deleted = 1`. It is never removed from the index, because the `#N` numbers come from the list of all sessions by `created_at` and must not change. Do not turn this into a hard delete.
- `SetShowDeleted(false)` (the default) leaves deleted sessions out of the browse list, of the keyword leg and of both semantic legs. The filtering is done in SQL (`visible` in `Search`, `liveChunks` in the chunk queries, `WHERE deleted = 0` in the list and `Stats`), so a deleted session does not use up a place in a result set. `ListSessions(true, …)`, which gives the numbers, always includes them.
- `--show-deleted` (`main.go` `parseArgs`) turns this around. Deleted sessions then appear with `Deleted` set in `index.Result` and a `deleted` label in the list.
- `goneOrChanged` runs in every build. Besides marking deleted sessions, it finds sessions that must be indexed again although `updated_at` did not move: one that is back in the source after a delete, and one whose title differs from the source. crush's `Rename` updates only the title and does not fire the `updated_at` trigger, so titles are compared on every start. Do not remove that comparison.

## Subagent and agentic fetch sessions

- A tool that starts a subagent (`agent_dispatch`, the older `agent` tool, `agentic_fetch`) makes crush store a session of its own for it, with `parent_session_id` set and an id of the form `<message id>$$<tool call id>`. In the sample database 21 of the 60 sessions are such children, 2 of them from `agentic_fetch`.
- `sessions.kind` (migration 4) says what started a session: `''` for one the user started, `subagent` for a child of a dispatch tool and `agentic_fetch` for a child of `agentic_fetch` (`KindSubagent` and `KindAgenticFetch` in `index.go`). The migration only adds the column. Sessions stored before it get their kind from `fillKinds` (`index.go`), which `Build` runs first: it looks up every stored session with a parent and no kind, and writes only the column. The text, chunks, vectors and terms are kept and nothing is encoded again.
- `sessionKind` (`index.go`) finds the kind. A session with a parent is a `subagent`. When its id has a `$$` tail, `crushdb.ToolCallName` looks for a `tool_call` part with that id in the parent's messages, and the name `agentic_fetch` gives `agentic_fetch`. A lookup that finds nothing leaves `subagent`. The title cannot tell the two apart: crush names a fetch child "Fetch Analysis" and renames it later, so the two fetch children of the sample database have titles like any other session.
- `Index.SetKindFilter` (`index.go`) sets which kinds the list and the searches return: every session, the ones without a kind, or only the ones with a kind. The filter is part of the SQL, in the same places as `deleted`: `visible` in `Search`, the `WHERE` of `ListSessions` and `Stats`, and `liveChunks` in the chunk queries. `ListSessions(true, …)`, which gives the numbers, always has every session. `Result.Kind` carries the kind to the TUI.
- `ctrl+s` (`cycleKindFilter` in `tui.go`) steps through the three states and runs the search again. The state shows in the status line (`subagents: hidden`, `subagents: only`, nothing for every session) and the footer names the key. `renderResult` puts a tag before the title for a session with a kind (`kindTag`): a pill with one space of padding on each side, `subagent` in purple and `agentic fetch` in teal. A row is described once, as `seg` pieces of text with a style for an unselected row and one for a selected row, and `renderSegs` draws that one description for both looks. Do not build a line twice, once per look: the two copies drift apart. The strip, the tag and the highlighted words of an excerpt are the only pieces that keep their own color on a selected row. The title is shortened by the width of the tag.
- Every kind is shown at the start. Tool results are not indexed, so the text a subagent or a fetch found is in no other session; hiding the children by default would leave it out of every search.

## Semantic search

Every non-empty query is answered by three legs: keywords (`Search`), dense vectors (`NearestChunks`) and sparse terms (`ChunksByTerms`). `PLAN-semantic-search.md` holds the decisions; this is how the code follows them.

### Model files

- Two models, pinned by revision with the sha256 of each file in `models/files.go`: `minishlab/blink-code-16M-int8` (dense, 256 dimensions) and `minishlab/shimmer` (sparse). About 18MB in total.
- They are downloaded once from `https://huggingface.co/<repo>/resolve/<revision>/<file>` into `<cache>/afterglow/models/<repo with / replaced by -->/<revision>/`. The cache directory comes from `xdg.CacheHome`. A file is used only if its sha256 matches; a wrong or missing file is downloaded to a temporary file, checked and renamed into place. Nothing is embedded in the binary.
- `main.go` runs no model code itself. The TUI loads the models in commands during the loading phase, so the screen can show progress, and continues with keyword-only search when loading fails. Search then behaves exactly as before the models existed.
- The two tokenizers have different vocabularies (62,500 tokens for blink-code, 30,001 for shimmer), so there are two `Tokenizer` instances.

### Chunks and their storage

- `chunkSession` (`chunk.go`) cuts the per-message texts of a session in order. Pieces are about 800 characters. A cut sits after the last paragraph break before the limit, else after the last line break, else at the limit itself on a character boundary, so a multi-byte character is never split. A cut never sits within 200 characters of the start of a piece. A leftover under 200 characters is joined to the previous piece unless it is the only piece.
- Migration 2 (`00002_chunks.sql`) added `chunks(rowid, session_id, ordinal, text)`, `chunk_vectors` (a vec0 table, `float[256]` with cosine distance, rowid equal to the chunk rowid) and `chunk_terms(term, chunk, weight)`. `chunk_vectors` needs the blank import of `modernc.org/sqlite/vec`, which `index.go` has. Vectors are passed as little-endian float32 blobs (`vectorBlob`).
- vec0 rejects `INSERT OR REPLACE` on an existing rowid, so replacing a session's chunks is always a delete followed by an insert.
- `meta.embedded` is set to `1` when a build with an embedder commits. When an embedder is set and the key is absent, `Build` indexes every session again, which fills the chunks of an index that was built without models. A build that fails or is cancelled does not set the key.
- For the sample database: about 7,700 pieces, a 64MB index file, and about 10 seconds for the first build on 60 conversations.

### Ranking

- The keyword leg returns up to `limit` sessions. Each semantic leg looks at the nearest `3 * limit` pieces, at least 100 and at most 300, and keeps each session's best piece.
- `fuseRanks` merges the three lists with Reciprocal Rank Fusion: a session scores `1 / (60 + rank)` in every list it is in, rank counted from 1. Equal scores go to the better keyword rank, then to the lower session id, so the order is deterministic. No rule puts keyword matches first. The user chose this on purpose; do not add one.
- A session only the semantic legs found gets `Score` 0, its best piece as `BodySnippet`, and a `~` before its title in the list. `DenseScore` is the cosine similarity of its best piece and `SparseScore` the weight sum.
- The end of the title line shows each result's fused rank score with three decimals, as `(0.049)`, and the strip on the left of the result has the red-to-green color of the score as a share of the top result. Without models the number is the keyword score with two decimals in the same place, and the strip follows that score.

### Fixture tests and parity

- The `fixtures` build tag marks tests that need the real model files. They read them from the Hugging Face cache at `~/.cache/huggingface/hub/models--minishlab--blink-code-16M-int8/snapshots/fab6ed20c9564d7c2b285cabcb977b21544bcd2c/` and `~/.cache/huggingface/hub/models--minishlab--shimmer/snapshots/5340bba846fb05cd1f1b8f027f2659f5fdbf2f06/`, and skip when the files are absent. `TestQueryComparison` also needs `crush.db`.
- The plain test run stays fast and works offline. It uses a fake embedder (`fakeEmbedder` in `index_test.go`).
- The parity fixtures in `internal/models/testdata` are made by the Python reference: `uv run python internal/models/testdata/make_fixtures.py`, run from the repo root. It needs the `model2vec` and `tokenizers` packages in the `uv` environment.
- Parity results: token ids are exactly the Python ones on 203 texts for both tokenizers. Dense vectors differ from the reference by at most 3e-08 in any dimension (the test allows 1e-6). Sparse weights differ by at most a relative 1e-4 (the test's limit).

### Body excerpts are built in Go

Keyword queries used to take seconds because SQLite built the excerpt under each result. The cause was not the query builder or common words: the MATCH and the bm25 ranking take 1 to 6 ms. Nearly all the time went into the FTS5 `snippet()` call on the `body` column, whose cost grows with the length of the matched conversation (about 3 seconds for one of 1.2MB).

`Search` (`search.go`) no longer asks SQLite for the body excerpt. It reads the stored body of every result in one statement (about 1 ms for up to 3MB) and builds the excerpt with `excerpt` in `internal/index/excerpt.go`:

- The words are the ones `BuildMatchExpr` quotes (`queryWords`). Every occurrence of every word is found, ignoring case and accents as the trigram index does. Matching uses `golang.org/x/text/search`; when the word and the text are both ASCII, a plain byte search finds the same occurrences in a fraction of the time (1 to 2 ms instead of 16 to 29 ms for 1MB and one word). Every body of the sample database contains characters outside ASCII, so there the matcher is used.
- A window of 200 characters is swept over the occurrences with two pointers and a counter per word. The window with the most different words wins; ties go to the window with more occurrences, then to the earlier one.
- The window is then stretched to end at a sentence end or line break within 40 characters of either side, as long as the excerpt stays under 1.5 times the width, and no matched word is dropped. It never cuts a multi-byte character. A text at most 1.5 times the width long is returned whole.
- Query words are wrapped in the existing `« »` markers, `…` marks the sides where text was cut, and the result is at most 400 runes.
- When no word is found (a word shorter than 3 characters cannot match the index, or the match came from another column), the excerpt is the first 200 characters of the body, ending at a line break where possible.
- The excerpts are built by at most 8 goroutines. `Search` has no context, so there is nothing to cancel.

Results and their order are the same as before; only the excerpt text changed. Measured on the sample database, median of 5 runs, an index built without models:

| Query | Before | Now, 50 results | Now, 200 results |
| --- | ---: | ---: | ---: |
| the conversation where we discussed the database schema | 9.5 s | 103 ms | 105 ms |
| fix the login bug | 2.75 s | 74 ms | 75 ms |
| database schema migration | 0.41 s | 56 ms | 56 ms |
| forgot password handler | 0.21 s | 55 ms | 54 ms |
| make the loading indicator move | 0.22 s | 24 ms | 23 ms |
| handleCreateSubmit | 26 ms | 4 ms | 5 ms |
| add_user_form | 0.14 ms | 0.14 ms | 0.14 ms |

The remaining time is the word search in the longest conversations: one body of 1.2MB takes about 100 to 120 ms for the seven words of the first query, and the other bodies are searched in parallel with it. The title, written-files and read-files snippets stayed in the SQL query; measured together they add at most 1 ms to the rows alone (both 1 to 6 ms depending on the query).

## Embedded moor pager

The detail pane uses moor as a Go library, not a subprocess. The architecture:

- **`bubbleScreen`** (`moorscreen.go`) implements `twin.Screen` with a double-buffered cell grid. moor writes to the back buffer (`cells`) via `Clear`/`SetCell`; `Show()` snapshots to the front buffer (`frontCells`); `Render()` converts the front buffer to an ANSI string for bubbletea's `View`. This double-buffering prevents flicker — `Render()` always sees a complete frame, never a half-updated grid mid-redraw.
- **Render caching**: `Render()` skips work if `version == lastRenderedVersion`. `resize()` invalidates the cache (`lastRenderedVersion = version + 1`, `cachedRender = ""`) so stale content at old dimensions is never returned.
- **Event forwarding**: `handleDetailKeys` translates `tea.KeyMsg` → `twin.Event` via `teaKeyToTwinEvent` and sends to `screen.Events()`. Coalesced runes ("jjj") are sent individually via `sendRunesToMoor`. Mouse wheel events are forwarded as `twin.NewEventMouse`.
- **Key conflict resolution**: when the detail pane is focused, `updateBrowse` only intercepts `ctrl+c`, `ctrl+o`, `ctrl+y`, `ctrl+s`, and `tab`. Everything else goes to moor. moor handles `q` (exit → `moorDoneMsg` → `closeDetail`), `esc`, `/`, `&`, `j`/`k`, etc.
- **Lifecycle**: `openDetail` fetches `crush session show` via PTY → `moorContentMsg` → creates `bubbleScreen` + starts `moor.PageFromStreamWithScreen` in a goroutine + starts `moorTick`. `closeDetail` is the **single owner of the `bubbleScreen` lifecycle**: it calls `screen.Close()` (which sends `EventExit` to unblock the moor goroutine) whether moor exited on its own (`q` → `moorDoneMsg` → `closeDetail`) or the user closed the pane (`esc` → `closeDetail`). moor no longer closes a caller-supplied screen — the caller owns the lifecycle per the `PageFromStreamWithScreen` contract. `moorDoneMsg` just sets status and delegates to `closeDetail`; it does not touch `detailScreen` itself.
- **Rendering**: `Render()` mirrors twin's `renderLine` — wide-rune continuation cells are skipped, trailing whitespace is stripped with background-color awareness, `\x1b[K` clears stale EOL content.

### Why moor is embedded, not subprocessed

moor is a full-screen pager that uses `twin` (its own terminal screen library). It cannot be rendered inside a bubbletea pane as a subprocess — `tea.ExecProcess` takes over the whole terminal. `PageFromStreamWithScreen(reader, screen, options)` in moor (since v2.19.0) accepts a custom `twin.Screen`, enabling moor to render into our `bubbleScreen` instead of the real terminal. Events are sent to `screen.Events()` as plain `twin.EventRune` / `twin.EventMouse` values.

## Conventions and gotchas

- **Timestamp units are inconsistent.** The crush schema comments say "milliseconds" but the stored `created_at`/`updated_at` values are actually **Unix seconds**. `index.FormatTime` uses `time.Unix(sec, 0)`. Don't "fix" this to milliseconds — display will break.
- **Source DB is read-only by construction.** `crushdb.Open` uses `?mode=ro` and `SetMaxOpenConns(runtime.NumCPU())` (min 2) to allow concurrent reads during parallel index builds. Never add writes against the source DB; all writes go to the sidecar index.
- **Index DB uses WAL.** `index.Open` sets `journal_mode=WAL` and `synchronous=NORMAL` for fast incremental builds. The `crush.db-wal` / `crush.db-shm` files in the repo belong to the sample source DB and are unrelated to the index's own WAL.
- **Path normalization is minimal.** `normalizePath` only trims whitespace and strips a `file://` prefix; the leading home/repo prefix is kept on purpose so trigram matches on path components (e.g. `Sidebar.svelte`) still work. Display-time shortening is done separately by `relativePath` in `tui.go`, which strips `/Users/<name>/<repo>/` (and `/home/...`) prefixes. The two functions exist for different stages; do not merge them.
- **Written files come from two sources.** `collectSession` prefers the authoritative `files` table (via `crushdb.FilePaths(sessionID, true)`) and also collects paths from tool calls in `PartsExtract` (`write`/`edit`/`multiedit`/`lsp_replace_symbol`/`lsp_rename` — the `writeTools` set in `parts.go`). Read paths come from `read_files` plus `view`/read-tool touches and binary attachments. Paths that appear in both sets are removed from the read set so they aren't double-counted.
- **The selection is the only scroll position of the result list.** The arrow keys, the wheel and `ctrl+up` / `ctrl+down` all go through `moveSelection`, and `rebuildResultsView` always ends with `scrollToSelection`, so the view is never away from the selected result. Do not move `resultsVP.YOffset` on its own, the highlight would scroll off screen and the next arrow key would snap the view back.
- **Selection scroll math.** Every result renders the same number of lines (see `renderResult`), so `resultIndexAt` and `scrollToSelection` use one fixed row stride (`m.itemStride`). If you change how `renderResult` emits lines, check that the count is still the same for every result, or clicks land on the wrong rows.
- **No emoji/log symbols in source code.** Match the existing terse comment style — comments explain *why*, not *what*. Banner colors and gradient are hardcoded in `banner.go`; the pink→blue pair (`#ff8cf0`/`#8db5ff`) is reused across the TUI palette.
- **Banner is pre-rendered once.** `bannerFor` uses `sync.Once` to render both 1.0× and 0.5× banners on first use; terminal height and whether a conversation is open decide which (or none) is shown. A conversation being open forces the compact 0.5× banner. Don't re-render per frame. Shadow is only applied at 1.0× scale, never at 0.5×. Outside the TUI, `--version` and `--help` print it through `tui.BannerText(width)` (`banner.go`), which picks the full banner, then the compact one, then the plain title; `main.go` `printWithBanner` measures the terminal for it.
- **Header height uses `lipgloss.Height(m.headerView())`, not a separate function.** Do not reintroduce a `headerHeight()` function that tries to predict the line count — any mismatch between the prediction and the actual rendered output causes the layout to overflow the terminal and scroll up. The header is always multi-line: title (banner or compact text) on line(s) 1, conversation count on the next line, sort status on the next. `layout()` sets `m.leftW` first, then computes `headerH` from the actual rendered `headerView()` so the banner width check uses the correct left pane width.
- **lipgloss `Width().Render()` on ANSI-heavy content breaks line counts.** Do not render the left column (which contains the banner's dense ANSI gradient) through `lipgloss.NewStyle().Width(w).Render()` — lipgloss miscounts visible width of lines containing many ANSI escape codes and inserts spurious line breaks, producing extra lines that overflow the terminal. The left column content is already the correct width from its sub-components; pass it through raw. `dimText` uses `lipgloss.NewStyle().Faint(true).Render(s)` (no `Width`/`Height`) for the same reason.
- **Keys depend on the focus.** `updateBrowse` tells apart three cases and `footer()` lists the keys of each: the search box focused, the search pane with the box not focused (after one `esc`), and the conversation pane. Keep the two in step. `/` goes to the search box as text while the box is focused.
- **`q` quits only when the search box is not focused.** When the input is focused, `q` is a normal search character. When the detail pane (moor) is focused, `q` is forwarded to moor (which exits the pager → `moorDoneMsg` → `closeDetail`).
- **`openInCrush` suspends the TUI.** `Ctrl-O` runs `crush --session <id> --data-dir <dir>` via `tea.ExecProcess`; afterglow resumes when crush exits. `crush` must be on `PATH` or a status hint is shown.
- **`crush session show` runs on a PTY, not a pipe.** crush computes its wrap width as `min(term.GetSize(os.Stdout), 120)` with a fallback of 80 when stdout isn't a TTY, and emits ANSI colors only when it sees a real terminal. Capturing via `cmd.Output()` gave crush a pipe, so it fell back to 80 columns and stripped colors. `startDetailStream` therefore runs crush on a PTY sized to the detail pane via `creack/pty`: crush sees a terminal of the pane's width, wraps to `min(paneWidth, 120)`, and emits truecolor natively. The PTY reader is passed **directly** to moor via `PageFromStreamWithScreen` — moor reads from the PTY fd, so it starts rendering the first chunk before crush has finished writing. When crush exits, closing the PTY fd gives moor EOF. If moor exits first (user q), crush is killed and the PTY closed. A 30s deadline guards against a runaway child. `ptyRows` is set to 10000 so crush never spawns its own pager (`less -R`) inside the PTY, which would block forever waiting for keystrokes. The output is piped into moor verbatim — do not `wrapText` it or re-wrap it in a lipgloss style. crush ignores `COLUMNS`; only a PTY (TIOCGWINSZ) changes its width.
- **Score colormap.** `scoreColor` interpolates red (255,60,60) → green (100,220,80) by relative score against `m.maxScore`. It colors the number at the end of the title line and the background of the strip. In browse mode (no scores) it returns dim orange, which the strip does not use: there it is blank.
- **Race detection.** Use `go build -race` and `go test -race` to catch data races, especially in the moor embedding (moor runs in a goroutine, `bubbleScreen` is accessed from both the goroutine and bubbletea's main loop). The `sync.Mutex` in `bubbleScreen` protects all shared state.

## Non-obvious files in the repo root

- `bit-test-1.txt`, `bit-test-2.txt` — manual banner-render scratch outputs, not source. Safe to ignore.
- `crush.db`, `crush.db-shm`, `crush.db-wal` — a sample source database committed for local testing. Do not assume the user's real `crush.db` has the same contents.
- `crush.afterglow.idx` — the sidecar index for the sample DB; safe to delete, will be rebuilt on next run.
- `afterglow` — a checked-in build of the binary; rebuild with `go build -o afterglow .` rather than editing it.

## When making changes

- After changing the index schema, add a goose migration instead of changing an old one, and keep the stored data (see "Index schema versioning"). Extend `TestOpenMigratesOldSchema` when the change affects how an old index is adopted, and confirm a fresh index and the sample index both start.
- After touching `PartsExtract`, rebuild the index and re-open a conversation to verify both indexing and the detail view still render sensibly.
- After touching `renderResult` or anything that changes the number of lines per result, check that every result still renders the same number of lines (see "Selection scroll math").
- After touching layout/header/banner code, test the total output height at multiple terminal sizes (e.g. 52 rows × 120/176/200 cols) with both banner and compact header — the total must equal the terminal height exactly or the terminal scrolls. Use `lipgloss.Height(m.headerView())` as the single source of truth for header height; never reintroduce a separate `headerHeight()` function.
- After touching the moor embedding or `bubbleScreen`, run with `-race` to catch data races between the moor goroutine and bubbletea's main loop.
- Keep `README.md` in sync with user-visible behavior (keys, index columns, run/build instructions).
- At the end of a task, check what you changed against `README.md` and this file: names of functions and files, keys, flags and behavior that the task changed. Update whatever no longer matches before you report the task as done. Update `CHANGELOG.md` for any user-facing changes.
- `crushdb.HashID` must stay byte-for-byte identical to crush's `internal/session.HashID` (hex XXH3 of the UUID) — if crush ever changes it, session ids and `crush session show` resolution break.
- moor and twin are the released modules named in `go.mod`; there is no `replace` and no fork to rebase. `moor.PageFromStreamWithScreen` (v2.19.0) does not close a caller-supplied screen and rejects `Options.QuitIfOneScreen`, and `twin.Screen` requires `SetProgress(state, percent)` (OSC 9;4 progress bar), which `bubbleScreen` implements as a no-op since the host TUI owns the terminal. Afterglow's `closeDetail` is the single owner of the `bubbleScreen` lifecycle — it calls `screen.Close()` whether moor exited on its own (`q` → `moorDoneMsg`) or the user closed the pane (`esc`). Check that these three still hold before upgrading either module.
