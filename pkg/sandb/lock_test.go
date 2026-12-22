package sandb

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// Two open copies of one file used to overwrite each other: a script's committed rows
// vanished when a TUI opened earlier was closed.
func TestSecondOpenIsRefusedAndHarmless(t *testing.T) {
	if runtime.GOOS == "aix" || runtime.GOOS == "solaris" || runtime.GOOS == "plan9" {
		t.Skip("no file locking on this platform")
	}
	path := filepath.Join(t.TempDir(), "t.sdb")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE a (id INTEGER PRIMARY KEY); INSERT INTO a VALUES (1), (2)"); err != nil {
		t.Fatal(err)
	}

	// A refused open must not alter the files, including the log of the live process.
	read := func() string {
		var all string
		for _, suffix := range []string{"", ".wal"} {
			if b, err := os.ReadFile(path + suffix); err == nil {
				all += suffix + string(b)
			}
		}
		return all
	}
	before := read()
	link := filepath.Join(t.TempDir(), "link.sdb")
	paths := []string{path}
	if os.Symlink(path, link) == nil {
		paths = append(paths, link)
	}
	for _, p := range paths {
		if db2, err := Open(p); !errors.Is(err, ErrDatabaseInUse) {
			if err == nil {
				db2.Close()
			}
			t.Fatalf("second Open(%s) = %v, want ErrDatabaseInUse", p, err)
		}
	}
	if read() != before {
		t.Fatal("refused open changed the database files")
	}

	if _, err := db.Exec("INSERT INTO a VALUES (3)"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Closing releases the lock.
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	res, err := db.Query("SELECT COUNT(*) FROM a")
	if err != nil || res.Rows[0][0].AsInt() != 3 {
		t.Fatalf("rows after reopen: %v %v", res, err)
	}
}
