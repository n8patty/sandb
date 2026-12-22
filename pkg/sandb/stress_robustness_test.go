package sandb

import (
	"context"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func mustExec(t *testing.T, db interface {
	Exec(string, ...any) (*Result, error)
}, q string, args ...any) *Result {
	t.Helper()
	r, err := db.Exec(q, args...)
	if err != nil {
		t.Fatalf("exec %.120q: %v", q, err)
	}
	return r
}

func scalarInt(t *testing.T, db interface {
	Exec(string, ...any) (*Result, error)
}, q string, args ...any) int64 {
	t.Helper()
	r := mustExec(t, db, q, args...)
	if len(r.Rows) != 1 {
		t.Fatalf("%s: got %d rows, want 1", q, len(r.Rows))
	}
	return r.Rows[0][0].Int
}

// crashCopy copies the on-disk files as a crash would leave them and returns the new path.
func crashCopy(t *testing.T, path string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "crash.sdb")
	for _, suffix := range []string{"", ".wal", ".ckpt"} {
		data, err := os.ReadFile(path + suffix)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst+suffix, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dst
}

func mustOpen(t *testing.T, path string, opts ...Option) *DB {
	t.Helper()
	db, err := Open(path, opts...)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// Reopening after many read-only transactions must not start the visible snapshot
// ahead of the commit LSN sequence.
func TestRobustSnapshotIsolationAfterReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.sdb")
	db := mustOpen(t, path, WithSyncMode(SyncNormal))
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, v INT)")
	mustExec(t, db, "INSERT INTO t VALUES (1, 0)")
	for i := 0; i < 200; i++ {
		mustExec(t, db, "SELECT * FROM t")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = mustOpen(t, path, WithSyncMode(SyncNormal))
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if got := scalarInt(t, tx, "SELECT v FROM t WHERE id = 1"); got != 0 {
		t.Fatalf("v = %d, want 0", got)
	}
	mustExec(t, db, "UPDATE t SET v = 1 WHERE id = 1")
	if got := scalarInt(t, tx, "SELECT v FROM t WHERE id = 1"); got != 0 {
		t.Fatalf("snapshot changed under open transaction: v = %d, want 0", got)
	}
	if _, err := tx.Exec("UPDATE t SET v = v + 10 WHERE id = 1"); err == nil {
		if err := tx.Commit(); err == nil {
			t.Fatal("lost update: conflicting transaction committed")
		}
	}
}

// Garbage after the last valid WAL record must not hide commits appended after recovery.
func TestRobustTornWALTailThenMoreCommits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.sdb")
	db := mustOpen(t, path)
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY)")
	mustExec(t, db, "INSERT INTO t VALUES (1)")
	p2 := crashCopy(t, path)
	f, err := os.OpenFile(p2+".wal", os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte{200, 0, 0, 0, 9, 9, 9, 9, 9})
	_ = f.Close()
	db2 := mustOpen(t, p2)
	mustExec(t, db2, "INSERT INTO t VALUES (2)")
	db3 := mustOpen(t, crashCopy(t, p2))
	if got := scalarInt(t, db3, "SELECT COUNT(*) FROM t"); got != 2 {
		t.Fatalf("rows after second crash = %d, want 2", got)
	}
}

// A WAL file torn while its header was being created must not break later opens.
func TestRobustShortWALHeader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.sdb")
	db := mustOpen(t, path)
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY)")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".wal", []byte("SDB"), 0o644); err != nil {
		t.Fatal(err)
	}
	db = mustOpen(t, path)
	mustExec(t, db, "INSERT INTO t VALUES (1)")
	db2 := mustOpen(t, crashCopy(t, path))
	if got := scalarInt(t, db2, "SELECT COUNT(*) FROM t"); got != 1 {
		t.Fatalf("rows = %d, want 1", got)
	}
}

// Reopening with a different sync mode must not regress the checkpoint LSN.
func TestRobustSyncModeSwitching(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.sdb")
	db := mustOpen(t, path)
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, v INT)")
	mustExec(t, db, "CREATE INDEX t_v ON t (v)")
	mustExec(t, db, "INSERT INTO t VALUES (1, 1), (2, 2)")
	mustExec(t, db, "DROP TABLE t")
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, w TEXT)")
	mustExec(t, db, "INSERT INTO t VALUES (7, 'x')")
	path = crashCopy(t, path)
	for i, mode := range []SyncMode{SyncOff, SyncOff, SyncFull, SyncOff, SyncNormal} {
		d, err := Open(path, WithSyncMode(mode))
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
		if got := scalarInt(t, d, "SELECT COUNT(*) FROM t WHERE w = 'x'"); got != 1 {
			t.Fatalf("open %d: rows = %d, want 1", i, got)
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// Every acknowledged commit must survive a crash, even with checkpoints running constantly.
func TestRobustCheckpointDoesNotLoseCommits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.sdb")
	db := mustOpen(t, path, WithSyncMode(SyncNormal))
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY)")
	for round := 0; round < 15; round++ {
		var wg sync.WaitGroup
		stop := make(chan struct{})
		var ckpt sync.WaitGroup
		ckpt.Add(1)
		go func() {
			defer ckpt.Done()
			for {
				select {
				case <-stop:
					return
				default:
					if err := db.Checkpoint(); err != nil {
						t.Error(err)
						return
					}
				}
			}
		}()
		for w := 0; w < 8; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				for i := 0; i < 40; i++ {
					if _, err := db.Exec("INSERT INTO t VALUES ($1)", round*10000+w*1000+i); err != nil {
						t.Error(err)
					}
				}
			}(w)
		}
		wg.Wait()
		close(stop)
		ckpt.Wait()
		c, err := Open(crashCopy(t, path), WithSyncMode(SyncNormal))
		if err != nil {
			t.Fatalf("round %d: reopen after crash: %v", round, err)
		}
		got := scalarInt(t, c, "SELECT COUNT(*) FROM t")
		_ = c.Close()
		if want := int64((round + 1) * 320); got != want {
			t.Fatalf("round %d: %d rows after crash, want %d", round, got, want)
		}
	}
}

// Keys too large for the B+Tree must be rejected before they reach the WAL.
func TestRobustOversizedKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.sdb")
	db := mustOpen(t, path)
	mustExec(t, db, "CREATE TABLE p (k TEXT PRIMARY KEY)")
	mustExec(t, db, "CREATE TABLE s (id INT PRIMARY KEY, v TEXT)")
	mustExec(t, db, "INSERT INTO p VALUES ('ok')")
	big := strings.Repeat("x", 5000)
	if _, err := db.Exec("INSERT INTO p VALUES ($1)", big); err == nil {
		t.Error("oversized primary key accepted")
	}
	mustExec(t, db, "INSERT INTO s VALUES (1, $1)", big)
	if _, err := db.Exec("CREATE INDEX s_v ON s (v)"); err == nil {
		t.Error("index over oversized value accepted")
	}
	mustExec(t, db, "INSERT INTO p VALUES ('after')")
	c, err := Open(crashCopy(t, path))
	if err != nil {
		t.Fatalf("database cannot be reopened: %v", err)
	}
	defer c.Close()
	if got := scalarInt(t, c, "SELECT COUNT(*) FROM p"); got != 2 {
		t.Fatalf("rows = %d, want 2", got)
	}
}

// A tiny buffer pool under concurrent access must never mix up page contents.
func TestRobustTinyBufferPoolConcurrentReads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.sdb")
	db := mustOpen(t, path, WithBufferPoolPages(64), WithSyncMode(SyncOff))
	for tb := 0; tb < 4; tb++ {
		mustExec(t, db, fmt.Sprintf("CREATE TABLE t%d (id INT PRIMARY KEY, v TEXT)", tb))
		tx, _ := db.Begin()
		for i := 0; i < 3000; i++ {
			mustExec(t, tx, fmt.Sprintf("INSERT INTO t%d VALUES ($1, $2)", tb), i, fmt.Sprintf("%d-%d-%s", tb, i, strings.Repeat("p", 200)))
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	deadline := time.Now().Add(3 * time.Second)
	for w := 0; w < 16; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(w)))
			for time.Now().Before(deadline) {
				tb, id := rng.Intn(4), rng.Intn(3000)
				if w == 0 {
					if _, err := db.Exec(fmt.Sprintf("UPDATE t%d SET v = v WHERE id = $1", tb), id); err != nil {
						t.Errorf("update: %v", err)
						return
					}
					continue
				}
				r, err := db.Exec(fmt.Sprintf("SELECT v FROM t%d WHERE id = $1", tb), id)
				if err != nil {
					t.Errorf("select: %v", err)
					return
				}
				if len(r.Rows) != 1 || !strings.HasPrefix(r.Rows[0][0].Str, fmt.Sprintf("%d-%d-", tb, id)) {
					t.Errorf("t%d id %d: wrong result %.40v", tb, id, r.Rows)
					return
				}
			}
		}(w)
	}
	wg.Wait()
}

// Repeated checkpoints with free pages must not grow the file without bound.
func TestRobustCheckpointFreelistDoesNotLeak(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.sdb")
	db := mustOpen(t, path, WithSyncMode(SyncOff))
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, v TEXT)")
	mustExec(t, db, "INSERT INTO t VALUES (1, $1)", strings.Repeat("z", 200000))
	mustExec(t, db, "CREATE TABLE keep (id INT PRIMARY KEY)")
	mustExec(t, db, "DROP TABLE t")
	if err := db.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	before := db.Stats().TotalPages
	for i := 0; i < 50; i++ {
		if err := db.Checkpoint(); err != nil {
			t.Fatal(err)
		}
	}
	if after := db.Stats().TotalPages; after > before+2 {
		t.Fatalf("50 idle checkpoints grew the file from %d to %d pages", before, after)
	}
}

// An open snapshot must keep seeing its rows after another session creates an index.
func TestRobustOldSnapshotUsesNewIndex(t *testing.T) {
	db := mustOpen(t, ":memory:")
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, v INT, w INT)")
	for i := 0; i < 500; i++ {
		mustExec(t, db, "INSERT INTO t VALUES ($1, $2, $3)", i, i%50, i)
	}
	tx, _ := db.Begin()
	defer tx.Rollback()
	q := "SELECT COUNT(*) FROM t WHERE v = 7"
	if got := scalarInt(t, tx, q); got != 10 {
		t.Fatalf("before index: %d", got)
	}
	mustExec(t, db, "UPDATE t SET v = 1000 WHERE v = 7 AND id < 100")
	mustExec(t, db, "CREATE INDEX t_v ON t (v)")
	if got := scalarInt(t, tx, q); got != 10 {
		t.Fatalf("old snapshot through new index: %d rows, want 10", got)
	}
	r := mustExec(t, tx, "SELECT v, id FROM t WHERE v >= 48 ORDER BY v DESC, id LIMIT 3")
	if len(r.Rows) != 3 || r.Rows[0][0].Int != 49 {
		t.Fatalf("ordered old snapshot scan: %v", r.Rows)
	}
	if got := scalarInt(t, db, q); got != 8 {
		t.Fatalf("new snapshot: %d rows, want 8", got)
	}
}

// Rows buffered by a transaction before CREATE INDEX must end up in the index.
func TestRobustPendingWritesSurviveCreateIndex(t *testing.T) {
	db := mustOpen(t, ":memory:")
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, v INT)")
	for i := 0; i < 300; i++ {
		mustExec(t, db, "INSERT INTO t VALUES ($1, $1)", i)
	}
	tx, _ := db.Begin()
	mustExec(t, tx, "INSERT INTO t VALUES (1000, 5000)")
	mustExec(t, tx, "UPDATE t SET v = 6000 WHERE id = 5")
	mustExec(t, tx, "DELETE FROM t WHERE id = 6")
	mustExec(t, db, "CREATE INDEX t_v ON t (v)")
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ v, want int64 }{{5000, 1}, {6000, 1}, {5, 0}, {6, 0}, {7, 1}} {
		if got := scalarInt(t, db, "SELECT COUNT(*) FROM t WHERE v = $1", c.v); got != c.want {
			t.Errorf("v = %d: %d rows, want %d", c.v, got, c.want)
		}
	}
}

func TestRobustPendingWritesVersusUniqueIndex(t *testing.T) {
	db := mustOpen(t, ":memory:")
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, v INT)")
	mustExec(t, db, "INSERT INTO t VALUES (1, 10)")
	tx, _ := db.Begin()
	mustExec(t, tx, "INSERT INTO t VALUES (2, 10)")
	mustExec(t, db, "CREATE UNIQUE INDEX t_v ON t (v)")
	if err := tx.Commit(); err == nil {
		t.Fatalf("duplicate committed past a UNIQUE index: %v", mustExec(t, db, "SELECT * FROM t").Rows)
	}
}

// Rows buffered under the old column layout must not be committed after DROP COLUMN.
func TestRobustPendingWritesVersusDropColumn(t *testing.T) {
	db := mustOpen(t, ":memory:")
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, a TEXT, b INT)")
	mustExec(t, db, "INSERT INTO t VALUES (1, 'x', 11)")
	tx, _ := db.Begin()
	mustExec(t, tx, "INSERT INTO t VALUES (2, 'y', 22)")
	mustExec(t, db, "ALTER TABLE t DROP COLUMN a")
	err := tx.Commit()
	r := mustExec(t, db, "SELECT id, b FROM t ORDER BY id")
	for _, row := range r.Rows {
		if row[1].Int != row[0].Int*11 {
			t.Fatalf("corrupt row after DROP COLUMN (commit err=%v): %v", err, r.Rows)
		}
	}
}

func TestRobustPendingWritesVersusNewCheck(t *testing.T) {
	db := mustOpen(t, ":memory:")
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, v INT)")
	tx, _ := db.Begin()
	mustExec(t, tx, "INSERT INTO t VALUES (1, -5)")
	mustExec(t, db, "ALTER TABLE t ADD CONSTRAINT pos CHECK (v > 0)")
	_ = tx.Commit()
	if got := scalarInt(t, db, "SELECT COUNT(*) FROM t WHERE v <= 0"); got != 0 {
		t.Fatal("row violating CHECK was committed")
	}
}

func TestRobustPendingWritesVersusDropTable(t *testing.T) {
	db := mustOpen(t, ":memory:")
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY)")
	tx, _ := db.Begin()
	mustExec(t, tx, "INSERT INTO t VALUES (1)")
	mustExec(t, db, "DROP TABLE t")
	if err := tx.Commit(); err == nil {
		t.Fatal("commit into a dropped table reported success")
	}
}

func TestRobustAddColumnToPopulatedTable(t *testing.T) {
	db := mustOpen(t, ":memory:")
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY)")
	mustExec(t, db, "INSERT INTO t VALUES (1)")
	if _, err := db.Exec("ALTER TABLE t ADD COLUMN n INT NOT NULL"); err == nil {
		t.Error("ADD COLUMN NOT NULL without default accepted on a populated table")
	}
	mustExec(t, db, "ALTER TABLE t ADD COLUMN ts TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP")
	if got := scalarInt(t, db, "SELECT COUNT(*) FROM t WHERE ts IS NULL"); got != 0 {
		t.Error("existing rows have NULL in a NOT NULL DEFAULT CURRENT_TIMESTAMP column")
	}
}

// DDL racing with DML and queries must never crash, corrupt data, or desynchronise indexes.
func TestRobustConcurrentDDLAndDML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.sdb")
	db := mustOpen(t, path, WithSyncMode(SyncNormal))
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, junk TEXT, v INT)")
	for i := 0; i < 300; i++ {
		mustExec(t, db, "INSERT INTO t (id, junk, v) VALUES ($1, 'j', $1)", i)
	}
	var stop atomic.Bool
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(w)))
			for !stop.Load() {
				id := rng.Intn(600)
				switch rng.Intn(4) {
				case 0:
					_, _ = db.Exec("INSERT INTO t (id, v) VALUES ($1, $1)", id)
				case 1:
					_, _ = db.Exec("DELETE FROM t WHERE id = $1", id)
				case 2:
					_, _ = db.Exec("UPDATE t SET v = id WHERE id = $1", id)
				default:
					r, err := db.Exec("SELECT id, v FROM t WHERE v >= $1", id)
					if err != nil {
						t.Errorf("select: %v", err)
						return
					}
					for _, row := range r.Rows {
						if row[0].Int != row[1].Int {
							t.Errorf("torn row %v", row)
							return
						}
					}
				}
			}
		}(w)
	}
	for i := 0; i < 40; i++ {
		mustExec(t, db, "CREATE INDEX t_v ON t (v)")
		mustExec(t, db, "ALTER TABLE t DROP COLUMN junk")
		mustExec(t, db, "ALTER TABLE t ADD COLUMN junk TEXT DEFAULT 'j'")
		mustExec(t, db, "CREATE TABLE x (id INT PRIMARY KEY)")
		mustExec(t, db, "INSERT INTO x VALUES (1)")
		viaIdx := scalarInt(t, db, "SELECT COUNT(*) FROM t WHERE v >= 0 AND v < 100000")
		_ = viaIdx
		mustExec(t, db, "DROP TABLE x")
		mustExec(t, db, "DROP INDEX t_v")
	}
	mustExec(t, db, "CREATE INDEX t_v ON t (v)")
	time.Sleep(50 * time.Millisecond)
	stop.Store(true)
	wg.Wait()
	check := func(d *DB, label string) {
		all := mustExec(t, d, "SELECT id, v FROM t")
		for _, row := range all.Rows {
			if row[0].Int != row[1].Int {
				t.Fatalf("%s: corrupt row %v", label, row)
			}
			if got := scalarInt(t, d, "SELECT COUNT(*) FROM t WHERE v = $1", row[1].Int); got != 1 {
				t.Fatalf("%s: index lookup v=%d found %d rows", label, row[1].Int, got)
			}
		}
	}
	check(db, "live")
	check(mustOpen(t, crashCopy(t, path)), "recovered")
}

func TestRobustIntegerOverflowAndTypes(t *testing.T) {
	db := mustOpen(t, ":memory:")
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, v INT)")
	mustExec(t, db, "INSERT INTO t VALUES (1, 9223372036854775807), (2, 1)")
	for _, q := range []string{
		"SELECT 9223372036854775807 + 1",
		"SELECT -9223372036854775807 - 2",
		"SELECT 9223372036854775807 * 2",
		"SELECT SUM(v) FROM t",
		"SELECT CAST(1e30 AS INTEGER)",
		"SELECT ABS(-9223372036854775807 - 1)",
		"SELECT TRUE + 1",
		"SELECT 'abc' + 1",
		"SELECT CAST('5000-01-01' AS TIMESTAMP)",
	} {
		if r, err := db.Exec(q); err == nil {
			t.Errorf("%s = %v, want an error", q, r.Rows)
		}
	}
	for q, want := range map[string]string{
		"SELECT '%x%y' LIKE '%y'":                        "true",
		"SELECT 'a%b' LIKE 'a\\%b'":                      "true",
		"SELECT 'axb' LIKE 'a\\%b'":                      "false",
		"SELECT SUBSTR('hello', 0, 2)":                   "h",
		"SELECT SUBSTR('hello', -1, 4)":                  "he",
		"SELECT LEFT('hello', -2)":                       "hel",
		"SELECT RIGHT('hello', -2)":                      "llo",
		"SELECT '5' + 1":                                 "6",
		"SELECT SUBSTR('hello', 2.0, 2)":                 "el",
		"SELECT SUBSTR('héllo', 2, 9223372036854775807)": "éllo",
	} {
		r, err := db.Exec(q)
		if err != nil {
			t.Errorf("%s: %v", q, err)
		} else if got := r.Rows[0][0].String(); got != want {
			t.Errorf("%s = %q, want %q", q, got, want)
		}
	}
	if _, err := db.Exec("SELECT $1", uint64(1)<<63); err == nil {
		t.Error("uint64 above MaxInt64 silently wrapped")
	}
}

// Hostile or malformed SQL must return an error, never crash the process.
func TestRobustParserNoPanicOrStackOverflow(t *testing.T) {
	db := mustOpen(t, ":memory:")
	mustExec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, v TEXT)")
	seeds := []string{
		"SELECT a.id, COUNT(*) FROM t a LEFT JOIN t b ON a.id = b.id WHERE a.v LIKE 'x%' GROUP BY a.id HAVING COUNT(*) > 1 ORDER BY 1 DESC LIMIT 3 OFFSET 1",
		"INSERT INTO t (id, v) VALUES (1, 'a') ON CONFLICT (id) DO UPDATE SET v = EXCLUDED.v WHERE t.id > 0 RETURNING *",
		"WITH q AS (SELECT 1 AS x UNION ALL SELECT 2) SELECT CASE WHEN x IN (1, NULL) THEN x ELSE (SELECT MAX(id) FROM t) END FROM q",
		"UPDATE t SET v = CAST(id AS TEXT) || 'z' WHERE id BETWEEN 1 AND 5 AND NOT EXISTS (SELECT 1 FROM t z WHERE z.id = t.id)",
		"SELECT EXTRACT(YEAR FROM CAST('2020-01-01' AS TIMESTAMP)), DATE_TRUNC('month', NOW()), ROW(1, 2) < ROW(1, 3)",
	}
	rng := rand.New(rand.NewSource(1))
	try := func(q string) {
		defer func() {
			if p := recover(); p != nil {
				t.Errorf("panic on %.200q: %v", q, p)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = db.ExecContext(ctx, q)
	}
	for i := 0; i < 20000; i++ {
		toks := strings.Fields(seeds[rng.Intn(len(seeds))])
		for n := 1 + rng.Intn(3); n > 0; n-- {
			j := rng.Intn(len(toks))
			switch rng.Intn(4) {
			case 0:
				toks = append(toks[:j:j], toks[min(j+1, len(toks)):]...)
			case 1:
				o := strings.Fields(seeds[rng.Intn(len(seeds))])
				toks[j] = o[rng.Intn(len(o))]
			case 2:
				toks[j] = []string{"NULL", "''", "-1", "(", ")", "*", ",", "9999999999999999999", "$1", "\"", "t.*"}[rng.Intn(11)]
			default:
				toks = toks[:j+1]
			}
			if len(toks) == 0 {
				toks = []string{";"}
			}
		}
		try(strings.Join(toks, " "))
	}
	if os.Getenv("SANDB_SKIP_DEEP") == "" {
		for _, n := range []int{5000, 2000000} {
			try("SELECT " + strings.Repeat("(", n) + "1" + strings.Repeat(")", n))
			try("SELECT " + strings.Repeat("NOT ", n) + "TRUE")
			try("SELECT " + strings.Repeat("- ", n) + "1")
			try("SELECT 1" + strings.Repeat(" + 1", n))
		}
	}
}

func TestRobustServerCloseWithIdleClient(t *testing.T) {
	db := mustOpen(t, ":memory:")
	srv, err := db.ListenAndServePG("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", srv.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = c.Write([]byte{0, 0, 0, 9, 0, 3, 0, 0, 0})
	buf := make([]byte, 64)
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadAtLeast(c, buf, 9); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = srv.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Server.Close hangs while a client is connected")
	}
}
