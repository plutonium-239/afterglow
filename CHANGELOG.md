# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## Unreleased

### Added
### Changed
### Removed
### Fixed

## v0.3.0 - 2027-01-02

### Added

- Sessions that a subagent tool started, and those that `agentic_fetch` started, have a corresponding tag before their title in the list. `Ctrl-S` filters them, in the list and in searches.
- Added a continuous strip running all along the results, coloured with their score. Ranks are indicated for 1, 2, 3 and every multiple of 5. 

### Changed

- `--version` and `--help` print the banner above the text.
- Changed the score display from %age of the best score to the absolute value itself.

### Fixed

- The scroll wheel and `Ctrl-↑` / `Ctrl-↓` move the selection in the result list, instead of scrolling the list past it.

## v0.2.1 - 2026-12-30

### Added

- `--version` prints the version, the commit and the build date. `-h` and `--help` print the usage.
- `--show-deleted` lists conversations that were deleted in crush, with a `deleted` label, and finds them in searches.
- Prebuilt binaries for Linux, macOS and Windows (x64 and arm64).

### Changed

- Conversations deleted in crush are hidden by default. The `#N` number of a conversation no longer changes when another one is deleted.
- A conversation renamed in crush now shows its new title.
- The help line at the bottom shows only the keys that work where the focus is.
- `Ctrl-Y` copies the session id while a conversation is open.
- A new release can change the index without deleting it, so the stored conversations are kept.

### Fixed

- Quitting while the index is being built keeps what was built so far, and the next start continues from there.
- Directories used with `ls`, `glob` and `grep` are indexed as read files.
- Scrolling a conversation with the mouse wheel could freeze afterglow once its pager had closed.

## v0.2.0 - 2026-12-28

### Added

- Semantic search. Two small models (about 18MB) are downloaded once from Hugging Face and run locally. A search now also finds conversations whose meaning is close to the query, even when they share no word with it.
- Results found only by meaning have a `~` before their title, and their excerpt is the part of the conversation that matched best.
- The status line says `semantic: on`, or `semantic: off` with the reason. Without the models, search works by keywords only, as before.

### Changed

- The excerpt under each result shows the searched words from the part of the conversation where they sit closest together.
- Searches on long conversations are much faster. One that took 9.5 seconds now takes about 0.1 seconds.
- The first start takes longer (about 10 seconds for 60 conversations) and the index file is larger (about 64MB for 60 conversations).
- Go 1.27 or newer is required to build afterglow.

## v0.1.0 - 2026-12-24

### Added

- Search of a `crush.db` by message text, title, and the files a conversation wrote or read. Code identifiers and file paths match as substrings.
- A list of the most recently updated conversations when the search box is empty.
- A conversation view that shows crush's own rendering of the conversation, with search and filter inside it.
- Mouse support: scroll either pane, click a result to open it, right-click to open the conversation in crush.
- `y` copies the session id, and `Ctrl-O` opens the conversation in crush.
- The search index is written next to `crush.db` and is updated only for conversations that changed.
