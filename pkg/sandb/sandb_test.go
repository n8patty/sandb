package sandb_test

import (
	"bufio"
	stdsql "database/sql"
	"encoding/binary"
	"errors"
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

	"sandb/internal/txn"
	"sandb/pkg/sandb"
)

func mustExec(t *testing.T, db *sandb.DB, query string, args ...any) *sandb.Result {
	t.Helper()
	r, err := db.Exec(query, args...)
	if err != nil {
		t.Fatalf("Exec(%q) failed: %v", query, err)
	}
	return r
}

func TestSQLConformanceSuite(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 1. DDL + constraints + defaults + AUTO_INCREMENT
	mustExec(t, db, `
		CREATE TABLE users (
			id INTEGER PRIMARY KEY AUTO_INCREMENT,
			email TEXT NOT NULL UNIQUE,
			name TEXT NOT NULL,
			age INTEGER DEFAULT 21,
			balance DOUBLE PRECISION DEFAULT 0.0,
			active BOOLEAN DEFAULT TRUE,
			created_at TIMESTAMP
		)
	`)
	mustExec(t, db, `CREATE INDEX idx_users_age ON users (age ASC, balance DESC)`)

	// Insert with RETURNING + defaults + auto_increment
	res := mustExec(t, db, `
		INSERT INTO users (email, name, age, balance, created_at)
		VALUES ('alice@x.com', 'Alice', 30, 1500.50, '2026-01-15T10:00:00Z'),
		       ('bob@x.com', 'Bob', 25, 800.00, '2026-02-20T12:30:00Z'),
		       ('carol@x.com', 'Carol', 35, 2200.75, '2026-03-01T08:15:00Z')
		RETURNING id, email
	`)
	if len(res.Rows) != 3 || res.Rows[0][0].AsInt() != 1 || res.Rows[2][0].AsInt() != 3 {
		t.Fatalf("unexpected RETURNING rows: %v", res.Rows)
	}

	// Default value check
	mustExec(t, db, `INSERT INTO users (email, name) VALUES ('dave@x.com', 'Dave')`)
	res = mustExec(t, db, `SELECT age, active, balance FROM users WHERE email = 'dave@x.com'`)
	if len(res.Rows) != 1 || res.Rows[0][0].AsInt() != 21 || !res.Rows[0][1].AsBool() || res.Rows[0][2].AsFloat() != 0 {
		t.Fatalf("defaults mismatch: %v", res.Rows)
	}

	// UNIQUE violation check
	if _, err := db.Exec(`INSERT INTO users (email, name) VALUES ('alice@x.com', 'Dup')`); err == nil {
		t.Fatalf("expected UNIQUE constraint violation")
	}
	// NOT NULL violation check
	if _, err := db.Exec(`INSERT INTO users (email, name) VALUES ('e@x.com', NULL)`); err == nil {
		t.Fatalf("expected NOT NULL constraint violation")
	}

	// ALTER TABLE ADD COLUMN (O(1) schema evolution)
	mustExec(t, db, `ALTER TABLE users ADD COLUMN tier TEXT DEFAULT 'standard'`)
	res = mustExec(t, db, `SELECT name, tier FROM users WHERE id = 1`)
	if len(res.Rows) != 1 || res.Rows[0][1].AsText() != "standard" {
		t.Fatalf("ALTER TABLE default mismatch: %v", res.Rows)
	}

	// UPDATE with RETURNING and secondary index maintenance
	res = mustExec(t, db, `UPDATE users SET balance = balance + 500, tier = 'gold' WHERE id = 1 RETURNING id, balance, tier`)
	if len(res.Rows) != 1 || res.Rows[0][1].AsFloat() != 2000.50 || res.Rows[0][2].AsText() != "gold" {
		t.Fatalf("UPDATE RETURNING mismatch: %v", res.Rows)
	}

	// Orders table for joins, subqueries, CTEs, aggregates
	mustExec(t, db, `
		CREATE TABLE orders (
			id INTEGER PRIMARY KEY AUTO_INCREMENT,
			user_id INTEGER NOT NULL,
			amount DOUBLE PRECISION NOT NULL,
			status TEXT NOT NULL
		);
		CREATE INDEX idx_orders_user ON orders (user_id);
		INSERT INTO orders (user_id, amount, status) VALUES
			(1, 100.0, 'paid'),
			(1, 250.0, 'paid'),
			(1, 50.0, 'refunded'),
			(2, 300.0, 'paid'),
			(3, 500.0, 'pending'),
			(999, 75.0, 'paid');
	`)

	// INNER JOIN + GROUP BY + HAVING + ORDER BY aggregate
	res = mustExec(t, db, `
		SELECT u.name, COUNT(*) AS cnt, SUM(o.amount) AS total
		FROM users u
		JOIN orders o ON u.id = o.user_id
		WHERE o.status = 'paid'
		GROUP BY u.name
		HAVING SUM(o.amount) >= 300
		ORDER BY total DESC
	`)
	if len(res.Rows) != 2 || res.Rows[0][0].AsText() != "Alice" || res.Rows[0][2].AsFloat() != 350.0 ||
		res.Rows[1][0].AsText() != "Bob" || res.Rows[1][2].AsFloat() != 300.0 {
		t.Fatalf("JOIN+GROUP BY mismatch: %v", res.Rows)
	}

	// LEFT JOIN
	res = mustExec(t, db, `
		SELECT u.name, COALESCE(SUM(o.amount), 0) AS spend
		FROM users u
		LEFT JOIN orders o ON u.id = o.user_id AND o.status = 'paid'
		GROUP BY u.name
		ORDER BY spend DESC, u.name ASC
	`)
	if len(res.Rows) != 4 || res.Rows[3][0].AsText() != "Dave" || res.Rows[3][1].AsFloat() != 0 {
		t.Fatalf("LEFT JOIN mismatch: %v", res.Rows)
	}

	// FULL OUTER JOIN (Dave has no orders, user_id=999 has no user)
	res = mustExec(t, db, `
		SELECT u.name, o.amount
		FROM users u
		FULL OUTER JOIN orders o ON u.id = o.user_id
	`)
	foundOrphanOrder := false
	foundUnmatchedUser := false
	for _, r := range res.Rows {
		if r[0].IsNull() && r[1].AsFloat() == 75.0 {
			foundOrphanOrder = true
		}
		if !r[0].IsNull() && r[0].AsText() == "Dave" && r[1].IsNull() {
			foundUnmatchedUser = true
		}
	}
	if !foundOrphanOrder || !foundUnmatchedUser {
		t.Fatalf("FULL OUTER JOIN missing unmatched rows: orphan=%v dave=%v", foundOrphanOrder, foundUnmatchedUser)
	}

	// CTE + Correlated EXISTS + Scalar Subquery + CASE + Scalar Functions
	res = mustExec(t, db, `
		WITH paid_totals AS (
			SELECT user_id, SUM(amount) AS total FROM orders WHERE status = 'paid' GROUP BY user_id
		)
		SELECT UPPER(u.name),
		       CASE WHEN u.balance > (SELECT AVG(balance) FROM users) THEN 'high' ELSE 'low' END AS bracket
		FROM users u
		WHERE EXISTS (SELECT 1 FROM paid_totals p WHERE p.user_id = u.id)
		ORDER BY u.id ASC
	`)
	if len(res.Rows) != 2 || res.Rows[0][0].AsText() != "ALICE" || res.Rows[0][1].AsText() != "high" ||
		res.Rows[1][0].AsText() != "BOB" || res.Rows[1][1].AsText() != "low" {
		t.Fatalf("CTE+EXISTS+Scalar mismatch: %v", res.Rows)
	}

	// IN subquery & LIKE / ILIKE & BETWEEN
	res = mustExec(t, db, `SELECT name FROM users WHERE id IN (SELECT user_id FROM orders WHERE amount BETWEEN 200 AND 400) AND email ILIKE '%@X.COM' ORDER BY name`)
	if len(res.Rows) != 2 || res.Rows[0][0].AsText() != "Alice" || res.Rows[1][0].AsText() != "Bob" {
		t.Fatalf("IN+BETWEEN+ILIKE mismatch: %v", res.Rows)
	}

	// UNION / INTERSECT / EXCEPT
	res = mustExec(t, db, `SELECT id FROM users WHERE id <= 2 UNION SELECT id FROM users WHERE id >= 2 AND id <= 3 ORDER BY id ASC`)
	if len(res.Rows) != 3 {
		t.Fatalf("UNION want 3 rows got %d", len(res.Rows))
	}
	res = mustExec(t, db, `SELECT id FROM users WHERE id <= 3 EXCEPT SELECT id FROM users WHERE id = 2 ORDER BY id ASC`)
	if len(res.Rows) != 2 || res.Rows[0][0].AsInt() != 1 || res.Rows[1][0].AsInt() != 3 {
		t.Fatalf("EXCEPT mismatch: %v", res.Rows)
	}

	// COUNT(DISTINCT ...) & empty table aggregates
	res = mustExec(t, db, `SELECT COUNT(DISTINCT status) FROM orders`)
	if res.Rows[0][0].AsInt() != 3 {
		t.Fatalf("COUNT DISTINCT want 3 got %v", res.Rows[0][0])
	}
	res = mustExec(t, db, `SELECT COUNT(*), SUM(amount) FROM orders WHERE id < 0`)
	if len(res.Rows) != 1 || res.Rows[0][0].AsInt() != 0 || !res.Rows[0][1].IsNull() {
		t.Fatalf("empty aggregate mismatch: %v", res.Rows)
	}

	// DELETE with RETURNING
	res = mustExec(t, db, `DELETE FROM users WHERE id = 4 RETURNING name`)
	if len(res.Rows) != 1 || res.Rows[0][0].AsText() != "Dave" {
		t.Fatalf("DELETE RETURNING mismatch: %v", res.Rows)
	}
}

func TestOptimizerExplainPlans(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mustExec(t, db, `
		CREATE TABLE items (id INTEGER PRIMARY KEY, cat TEXT, price DOUBLE PRECISION, label TEXT);
		CREATE INDEX idx_cat_price ON items (cat ASC, price DESC);
	`)
	for i := 1; i <= 500; i++ {
		mustExec(t, db, `INSERT INTO items VALUES ($1, $2, $3, $4)`, i, fmt.Sprintf("c%d", i%5), float64(i)*1.5, "lbl")
	}
	mustExec(t, db, `ANALYZE items`)

	explainText := func(q string) string {
		r := mustExec(t, db, "EXPLAIN "+q)
		var lines []string
		for _, row := range r.Rows {
			lines = append(lines, row[0].AsText())
		}
		return strings.Join(lines, "\n")
	}

	// 1. Primary Key Point Lookup
	p1 := explainText(`SELECT label FROM items WHERE id = 42`)
	if !strings.Contains(p1, "PKLookup") {
		t.Fatalf("expected PKLookup, got:\n%s", p1)
	}

	// 2. Covering Index Scan (id, cat, price are all in idx_cat_price + PK!)
	p2 := explainText(`SELECT id, price FROM items WHERE cat = 'c1' ORDER BY price DESC LIMIT 5`)
	if !strings.Contains(p2, "CoveringIndexScan") {
		t.Fatalf("expected CoveringIndexScan, got:\n%s", p2)
	}
	if strings.Contains(p2, "Sort") {
		t.Fatalf("expected index-ordered scan to ELIMINATE Sort, got:\n%s", p2)
	}

	// 3. Top-N Heap Sort when ORDER BY is on non-indexed column with LIMIT
	p3 := explainText(`SELECT id, label FROM items ORDER BY label DESC LIMIT 10`)
	if !strings.Contains(p3, "TopNHeapSort") {
		t.Fatalf("expected TopNHeapSort, got:\n%s", p3)
	}
}

func TestMVCCSnapshotIsolationAndConflicts(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mustExec(t, db, `CREATE TABLE kv (k INTEGER PRIMARY KEY, v TEXT); CREATE INDEX idx_kv_v ON kv (v);`)
	mustExec(t, db, `INSERT INTO kv VALUES (1, 'initial'), (2, 'two')`)

	// Start Tx1 (reads snapshot at initial state)
	tx1, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}

	// Start Tx2, update row 1 and insert row 3, then commit!
	tx2, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx2.Exec(`UPDATE kv SET v = 'updated_by_tx2' WHERE k = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx2.Exec(`INSERT INTO kv VALUES (3, 'three')`); err != nil {
		t.Fatal(err)
	}
	// Tx2 reads its own writes before commit!
	r2, err := tx2.Query(`SELECT v FROM kv WHERE k = 1`)
	if err != nil || len(r2.Rows) != 1 || r2.Rows[0][0].AsText() != "updated_by_tx2" {
		t.Fatalf("tx2 read-your-own-writes failed: %v %v", r2, err)
	}
	if err := tx2.Commit(); err != nil {
		t.Fatal(err)
	}

	// Tx1 MUST still see old snapshot via PK lookup, full scan, AND secondary index!
	r1pk, err := tx1.Query(`SELECT v FROM kv WHERE k = 1`)
	if err != nil || len(r1pk.Rows) != 1 || r1pk.Rows[0][0].AsText() != "initial" {
		t.Fatalf("MVCC PK snapshot broken: got %v err=%v", r1pk, err)
	}
	r1scan, err := tx1.Query(`SELECT COUNT(*) FROM kv`)
	if err != nil || r1scan.Rows[0][0].AsInt() != 2 {
		t.Fatalf("MVCC scan snapshot broken: want 2 got %v", r1scan)
	}
	r1idx, err := tx1.Query(`SELECT k FROM kv WHERE v = 'initial'`)
	if err != nil || len(r1idx.Rows) != 1 || r1idx.Rows[0][0].AsInt() != 1 {
		t.Fatalf("MVCC secondary index snapshot broken: got %v err=%v", r1idx, err)
	}

	// First-Committer-Wins: Tx1 tries to update row 1 (which Tx2 committed after Tx1 began) -> MUST conflict!
	_, err = tx1.Exec(`UPDATE kv SET v = 'conflict' WHERE k = 1`)
	if !errors.Is(err, txn.ErrWriteConflict) {
		t.Fatalf("expected ErrWriteConflict, got %v", err)
	}
	_ = tx1.Rollback()

	// New reader sees Tx2's committed state!
	rNew := mustExec(t, db, `SELECT v FROM kv WHERE k = 1`)
	if rNew.Rows[0][0].AsText() != "updated_by_tx2" {
		t.Fatalf("post-commit read mismatch: %v", rNew.Rows)
	}

	// Rollback test: uncommitted mutations disappear completely
	tx3, _ := db.Begin()
	_, _ = tx3.Exec(`INSERT INTO kv VALUES (4, 'ghost')`)
	_, _ = tx3.Exec(`DELETE FROM kv WHERE k = 2`)
	_ = tx3.Rollback()

	rAfter := mustExec(t, db, `SELECT COUNT(*) FROM kv`)
	if rAfter.Rows[0][0].AsInt() != 3 {
		t.Fatalf("rollback leaked mutations: count=%v", rAfter.Rows[0][0])
	}

	// Vacuum test after 30 updates
	for i := 0; i < 30; i++ {
		mustExec(t, db, `UPDATE kv SET v = $1 WHERE k = 1`, fmt.Sprintf("v-%d", i))
	}
	pruned, err := db.Vacuum()
	if err != nil {
		t.Fatal(err)
	}
	_ = pruned
	rFinal := mustExec(t, db, `SELECT v FROM kv WHERE k = 1`)
	if rFinal.Rows[0][0].AsText() != "v-29" {
		t.Fatalf("post-vacuum value wrong: %v", rFinal.Rows)
	}
}

func TestConcurrentBankTransfersInvariant(t *testing.T) {
	dir := t.TempDir()
	db, err := sandb.Open(filepath.Join(dir, "bank.sdb"), sandb.WithSyncMode(sandb.SyncNormal))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	const numAccounts = 50
	const initialBalance = int64(1000)
	const expectedTotal = numAccounts * initialBalance

	mustExec(t, db, `CREATE TABLE accounts (id INTEGER PRIMARY KEY, balance INTEGER NOT NULL)`)
	for i := 0; i < numAccounts; i++ {
		mustExec(t, db, `INSERT INTO accounts VALUES ($1, $2)`, i, initialBalance)
	}

	var wg sync.WaitGroup
	var stopAudit atomic.Bool
	var committedTransfers atomic.Int64
	var auditChecks atomic.Int64
	var auditErr atomic.Value

	// 4 concurrent MVCC auditors continuously verifying total sum == expectedTotal!
	for a := 0; a < 4; a++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stopAudit.Load() {
				res, err := db.Query(`SELECT SUM(balance) FROM accounts`)
				if err != nil {
					auditErr.Store(err)
					return
				}
				got := res.Rows[0][0].AsInt()
				if got != expectedTotal {
					auditErr.Store(fmt.Errorf("ACID VIOLATION: total balance=%d, want %d", got, expectedTotal))
					return
				}
				auditChecks.Add(1)
			}
		}()
	}

	// 8 concurrent writers transferring money between random pairs of accounts!
	var writersWG sync.WaitGroup
	for w := 0; w < 8; w++ {
		writersWG.Add(1)
		go func(seed int64) {
			defer writersWG.Done()
			rng := rand.New(rand.NewSource(seed))
			for i := 0; i < 40; i++ {
				from := rng.Intn(numAccounts)
				to := rng.Intn(numAccounts)
				if from == to {
					continue
				}
				// Lock in consistent ID order (or retry on conflict)
				amt := int64(1 + rng.Intn(50))
				for attempt := 0; attempt < 10; attempt++ {
					tx, err := db.Begin()
					if err != nil {
						break
					}
					_, err1 := tx.Exec(`UPDATE accounts SET balance = balance - $1 WHERE id = $2`, amt, from)
					if err1 != nil {
						_ = tx.Rollback()
						continue
					}
					_, err2 := tx.Exec(`UPDATE accounts SET balance = balance + $1 WHERE id = $2`, amt, to)
					if err2 != nil {
						_ = tx.Rollback()
						continue
					}
					if err := tx.Commit(); err != nil {
						_ = tx.Rollback()
						continue
					}
					committedTransfers.Add(1)
					break
				}
			}
		}(int64(w + 100))
	}

	writersWG.Wait()
	stopAudit.Store(true)
	wg.Wait()

	if v := auditErr.Load(); v != nil {
		t.Fatal(v)
	}
	res := mustExec(t, db, `SELECT SUM(balance) FROM accounts`)
	if res.Rows[0][0].AsInt() != expectedTotal {
		t.Fatalf("final balance=%d, want %d", res.Rows[0][0].AsInt(), expectedTotal)
	}
	t.Logf("Verified %d concurrent transfers across %d MVCC snapshot audits (exact total $%d)",
		committedTransfers.Load(), auditChecks.Load(), expectedTotal)
}

func TestDiskPersistenceAndSimulatedCrashRecovery(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "crash.sdb")

	db, err := sandb.Open(dbPath, sandb.WithSyncMode(sandb.SyncFull))
	if err != nil {
		t.Fatal(err)
	}

	mustExec(t, db, `CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT NOT NULL); CREATE INDEX idx_body ON notes (body);`)
	for i := 1; i <= 50; i++ {
		mustExec(t, db, `INSERT INTO notes VALUES ($1, $2)`, i, fmt.Sprintf("note-%03d", i))
	}
	// Checkpoint first 50 rows
	if err := db.Checkpoint(); err != nil {
		t.Fatal(err)
	}

	// Now write rows 51..100 + update row 1 + delete row 2 + DDL new table WITHOUT checkpointing!
	for i := 51; i <= 100; i++ {
		mustExec(t, db, `INSERT INTO notes VALUES ($1, $2)`, i, fmt.Sprintf("note-%03d", i))
	}
	mustExec(t, db, `UPDATE notes SET body = 'edited-001' WHERE id = 1`)
	mustExec(t, db, `DELETE FROM notes WHERE id = 2`)
	mustExec(t, db, `CREATE TABLE logs (id INTEGER PRIMARY KEY, msg TEXT)`)
	mustExec(t, db, `INSERT INTO logs VALUES (10, 'survived-crash')`)

	// Snapshot the raw files BEFORE db.Close() to simulate sudden SIGKILL / power loss!
	crashDir := t.TempDir()
	crashDB := filepath.Join(crashDir, "crash.sdb")
	copyFile(t, dbPath, crashDB)
	copyFile(t, dbPath+".wal", crashDB+".wal")

	// Also append partial/corrupted garbage bytes to the WAL tail to simulate torn write!
	wf, err := os.OpenFile(crashDB+".wal", os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = wf.Write([]byte{0x10, 0x00, 0x00, 0x00, 0xDE, 0xAD, 0xBE})
	_ = wf.Close()

	// Also drop a partial/incomplete .ckpt file to verify Phase A crash recovery discards it!
	_ = os.WriteFile(crashDB+".ckpt", []byte("SDBCKPT1partial_garbage"), 0644)

	_ = db.Close()

	// Reopen the crashed copy and verify 100% ACID WAL recovery!
	recovered, err := sandb.Open(crashDB, sandb.WithSyncMode(sandb.SyncFull))
	if err != nil {
		t.Fatalf("crash recovery failed: %v", err)
	}
	defer recovered.Close()

	rCnt := mustExec(t, recovered, `SELECT COUNT(*) FROM notes`)
	if rCnt.Rows[0][0].AsInt() != 99 { // 100 - 1 deleted
		t.Fatalf("recovered count want 99 got %v", rCnt.Rows[0][0])
	}
	r1 := mustExec(t, recovered, `SELECT body FROM notes WHERE id = 1`)
	if len(r1.Rows) != 1 || r1.Rows[0][0].AsText() != "edited-001" {
		t.Fatalf("recovered row 1 mismatch: %v", r1.Rows)
	}
	rIdx := mustExec(t, recovered, `SELECT id FROM notes WHERE body = 'note-099'`)
	if len(rIdx.Rows) != 1 || rIdx.Rows[0][0].AsInt() != 99 {
		t.Fatalf("recovered secondary index mismatch: %v", rIdx.Rows)
	}
	rLog := mustExec(t, recovered, `SELECT msg FROM logs WHERE id = 10`)
	if len(rLog.Rows) != 1 || rLog.Rows[0][0].AsText() != "survived-crash" {
		t.Fatalf("recovered DDL table mismatch: %v", rLog.Rows)
	}
}

func TestDatabaseSQLDriver(t *testing.T) {
	dir := t.TempDir()
	dsn := filepath.Join(dir, "driver.sdb") + "?sync=normal"

	db, err := stdsql.Open("sandb", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if _, err := db.Exec(`CREATE TABLE books (id INTEGER PRIMARY KEY AUTO_INCREMENT, title TEXT NOT NULL, pages INTEGER)`); err != nil {
		t.Fatal(err)
	}

	stmt, err := db.Prepare(`INSERT INTO books (title, pages) VALUES (?, ?)`)
	if err != nil {
		t.Fatal(err)
	}
	res, err := stmt.Exec("Database Internals", 376)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	if id != 1 {
		t.Fatalf("want LastInsertId=1 got %d", id)
	}
	_, _ = stmt.Exec("Designing Data-Intensive Applications", 616)
	_ = stmt.Close()

	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE books SET pages = pages + 10 WHERE id = ?`, 1); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	var title string
	var pages int
	if err := db.QueryRow(`SELECT title, pages FROM books WHERE id = ?`, 1).Scan(&title, &pages); err != nil {
		t.Fatal(err)
	}
	if title != "Database Internals" || pages != 386 {
		t.Fatalf("unexpected row: %q %d", title, pages)
	}
}

func TestPGWireProtocolServer(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mustExec(t, db, `CREATE TABLE greetings (id INTEGER PRIMARY KEY, msg TEXT); INSERT INTO greetings VALUES (1, 'hello wire')`)

	srv, err := db.ListenAndServePG("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	conn, err := net.DialTimeout("tcp", srv.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	br := bufio.NewReader(conn)

	// Send StartupMessage (protocol 3.0 = 196608)
	startup := []byte{0, 0, 0, 8, 0, 3, 0, 0}
	if _, err := conn.Write(startup); err != nil {
		t.Fatal(err)
	}

	// Read until ReadyForQuery ('Z')
	readUntilReady := func() (rows [][]string) {
		for {
			typ, err := br.ReadByte()
			if err != nil {
				t.Fatalf("read PG msg type: %v", err)
			}
			var lb [4]byte
			if _, err := io.ReadFull(br, lb[:]); err != nil {
				t.Fatalf("read PG msg len: %v", err)
			}
			n := int(binary.BigEndian.Uint32(lb[:])) - 4
			body := make([]byte, n)
			if n > 0 {
				if _, err := io.ReadFull(br, body); err != nil {
					t.Fatalf("read PG body: %v", err)
				}
			}
			if typ == 'D' {
				cols := int(binary.BigEndian.Uint16(body[0:2]))
				pos := 2
				row := make([]string, cols)
				for i := 0; i < cols; i++ {
					clen := int(int32(binary.BigEndian.Uint32(body[pos : pos+4])))
					pos += 4
					if clen >= 0 {
						row[i] = string(body[pos : pos+clen])
						pos += clen
					}
				}
				rows = append(rows, row)
			}
			if typ == 'E' {
				t.Fatalf("unexpected PG error: %q", string(body))
			}
			if typ == 'Z' {
				return rows
			}
		}
	}

	readUntilReady()

	// Send Simple Query ('Q')
	q := "SELECT id, msg FROM greetings WHERE id = 1\x00"
	var qHdr [5]byte
	qHdr[0] = 'Q'
	binary.BigEndian.PutUint32(qHdr[1:5], uint32(4+len(q)))
	_, _ = conn.Write(qHdr[:])
	_, _ = conn.Write([]byte(q))

	rows := readUntilReady()
	if len(rows) != 1 || rows[0][0] != "1" || rows[0][1] != "hello wire" {
		t.Fatalf("PG wire query mismatch: %v", rows)
	}

	// Terminate ('X')
	_, _ = conn.Write([]byte{'X', 0, 0, 0, 4})
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read %s: %v", src, err)
	}
	if err := os.WriteFile(dst, data, 0644); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}
}

// --- Go Benchmarks ---

func BenchmarkPKPointLookup(b *testing.B) {
	db, _ := sandb.Open(":memory:")
	defer db.Close()
	_, _ = db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, name TEXT, val INTEGER)`)
	ins, _ := db.Prepare(`INSERT INTO t VALUES ($1, $2, $3)`)
	tx, _ := db.Begin()
	for i := 0; i < 20000; i++ {
		_, _ = tx.ExecPrepared(nil, ins, i, "payload-data-string", i*7)
	}
	_ = tx.Commit()

	sel, _ := db.Prepare(`SELECT id, val FROM t WHERE id = $1`)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := sel.Query(i % 20000)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkConcurrentPKLookups(b *testing.B) {
	db, _ := sandb.Open(":memory:")
	defer db.Close()
	_, _ = db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, name TEXT, val INTEGER)`)
	ins, _ := db.Prepare(`INSERT INTO t VALUES ($1, $2, $3)`)
	tx, _ := db.Begin()
	for i := 0; i < 20000; i++ {
		_, _ = tx.ExecPrepared(nil, ins, i, "payload-data-string", i*7)
	}
	_ = tx.Commit()

	sel, _ := db.Prepare(`SELECT id, val FROM t WHERE id = $1`)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		k := 0
		for pb.Next() {
			k++
			_, err := sel.Query(k % 20000)
			if err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func BenchmarkHashJoin50k(b *testing.B) {
	db, _ := sandb.Open(":memory:")
	defer db.Close()
	_, _ = db.Exec(`CREATE TABLE a (id INTEGER PRIMARY KEY, grp INTEGER); CREATE TABLE b (id INTEGER PRIMARY KEY, a_id INTEGER, amt DOUBLE PRECISION)`)
	tx, _ := db.Begin()
	insA, _ := db.Prepare(`INSERT INTO a VALUES ($1, $2)`)
	for i := 0; i < 5000; i++ {
		_, _ = tx.ExecPrepared(nil, insA, i, i%20)
	}
	insB, _ := db.Prepare(`INSERT INTO b VALUES ($1, $2, $3)`)
	for i := 0; i < 20000; i++ {
		_, _ = tx.ExecPrepared(nil, insB, i, i%5000, float64(i%100))
	}
	_ = tx.Commit()
	_, _ = db.Exec(`ANALYZE`)

	q, _ := db.Prepare(`SELECT a.grp, COUNT(*), SUM(b.amt) FROM b JOIN a ON b.a_id = a.id GROUP BY a.grp ORDER BY SUM(b.amt) DESC LIMIT 5`)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := q.Query()
		if err != nil || len(res.Rows) != 5 {
			b.Fatalf("err=%v rows=%d", err, len(res.Rows))
		}
	}
}
