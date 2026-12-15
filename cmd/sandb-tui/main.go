package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"sandb/internal/tui"
	"sandb/pkg/sandb"
)

func main() {
	dbPath := flag.String("db", "", "Database file path (or :memory:; can also be passed as positional arg)")
	cacheMB := flag.Int("cache-mb", 64, "Buffer pool cache size in MB")
	syncMode := flag.String("sync", "full", "WAL sync mode: full, normal, off")
	flag.Parse()

	path := strings.TrimSpace(*dbPath)
	if path == "" && flag.NArg() > 0 {
		path = flag.Arg(0)
	}
	if path == "" {
		path = ":memory:"
	}

	var sm sandb.SyncMode
	switch strings.ToLower(*syncMode) {
	case "full":
		sm = sandb.SyncFull
	case "normal":
		sm = sandb.SyncNormal
	case "off":
		sm = sandb.SyncOff
	default:
		fmt.Fprintf(os.Stderr, "invalid -sync mode %q (use full, normal, off)\n", *syncMode)
		os.Exit(1)
	}

	db, err := sandb.Open(path,
		sandb.WithBufferPoolMB(*cacheMB),
		sandb.WithSyncMode(sm),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to open database %q: %v\n", path, err)
		os.Exit(1)
	}
	defer db.Close()

	if err := tui.Run(db, path); err != nil {
		fmt.Fprintf(os.Stderr, "sandb-tui: %v\n", err)
		os.Exit(1)
	}
}
