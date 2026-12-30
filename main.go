// Command afterglow is a TUI for searching conversations stored in a
// charmbracelet/crush database.
//
//	Usage:
//
//	afterglow [--show-deleted] [--version] [path/to/crush.db]
//
// If no path is given it defaults to .crush/crush.db (relative to the current
// directory). A sidecar full-text index is written next to the source database
// ("<name>.afterglow.idx"); the source crush.db itself is opened read-only and
// is never modified.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/term"

	"afterglow/internal/crushdb"
	"afterglow/internal/index"
	"afterglow/internal/tui"
)

// Version, Commit and BuildDate are filled in at build time by GoReleaser;
// a plain "go build" leaves them empty.
var (
	Version   = ""
	Commit    = ""
	BuildDate = ""
)

func main() {
	dbPath, showDeleted := parseArgs(os.Args[1:])
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		abs = dbPath
	}

	src, err := crushdb.Open(abs)
	if err != nil {
		fail("open crush.db: %v", err)
	}
	defer src.Close()
	if err := src.VerifySchema(); err != nil {
		fail("verify crush.db: %v", err)
	}

	idxPath := indexPathFor(abs)
	idx, err := index.Open(idxPath)
	if err != nil {
		fail("open index: %v", err)
	}
	defer idx.Close()
	idx.SetShowDeleted(showDeleted)

	// The TUI loads the model files for semantic search while its loading
	// screen is up, and searches by keywords alone if they cannot be loaded.
	// ctx is cancelled when afterglow exits, which stops a download in flight.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := tea.NewProgram(
		tui.New(src, idx, abs, ctx),
		tea.WithContext(ctx),
		tea.WithAltScreen(),
		tea.WithMouseCellMotion(),
	)
	if _, err := p.Run(); err != nil && !errors.Is(err, tea.ErrProgramKilled) {
		fail("run: %v", err)
	}
}

// defaultDBPath is the crush database that is searched when no path is given.
const defaultDBPath = ".crush/crush.db"

// parseArgs returns the path of the crush database and whether sessions that
// crush deleted are shown. The order of the arguments does not matter.
func parseArgs(args []string) (dbPath string, showDeleted bool) {
	dbPath = defaultDBPath
	for _, arg := range args {
		switch arg {
		case "--show-deleted":
			showDeleted = true
		case "-v", "--version":
			printWithBanner(os.Stdout, "afterglow version %s\nCommit: %s\nBuilt: %s", Version, Commit, BuildDate)
			os.Exit(0)
		case "-h", "--help":
			printWithBanner(os.Stderr, "usage: afterglow [--show-deleted] [--version] [path/to/crush.db]")
			os.Exit(0)
		default:
			if strings.HasPrefix(arg, "-") {
				fail("unknown flag %q; usage: afterglow [--show-deleted] [--version] [path/to/crush.db]", arg)
			}
			dbPath = arg
		}
	}
	return dbPath, showDeleted
}

func printWithBanner(out *os.File, format string, args ...any) {
	width := 80
	if w, _, err := term.GetSize(out.Fd()); err == nil {
		width = w
	}
	fmt.Fprintln(out, tui.BannerText(width))
	fmt.Fprintln(out)
	fmt.Fprintf(out, format+"\n", args...)
}

// indexPathFor derives a sidecar index path from the source db path so the two
// stay colocated and the user does not have to manage it.
func indexPathFor(dbPath string) string {
	dir := filepath.Dir(dbPath)
	base := filepath.Base(dbPath)
	// Strip a known sqlite-ish extension so we don't get "crush.db.afterglow.idx".
	for _, ext := range []string{".db", ".sqlite", ".sqlite3"} {
		if strings.HasSuffix(base, ext) {
			base = strings.TrimSuffix(base, ext)
			break
		}
	}
	return filepath.Join(dir, base+".afterglow.idx")
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "afterglow: "+format+"\n", args...)
	os.Exit(1)
}
