// Command afterglow is a TUI for searching conversations stored in a
// charmbracelet/crush database.
//
// Usage:
//
//	afterglow [path/to/crush.db]
//
// If no path is given it defaults to .crush/crush.db (relative to the current
// directory). A sidecar full-text index is written next to the source database
// ("<name>.afterglow.idx"); the source crush.db itself is opened read-only and
// is never modified.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"afterglow/internal/crushdb"
	"afterglow/internal/index"
	"afterglow/internal/tui"
)

func main() {
	dbPath := ".crush/crush.db"
	if len(os.Args) > 1 {
		dbPath = os.Args[1]
	}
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

	p := tea.NewProgram(
		tui.New(src, idx, abs),
		tea.WithAltScreen(),
		tea.WithMouseCellMotion(),
	)
	if _, err := p.Run(); err != nil {
		fail("run: %v", err)
	}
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
