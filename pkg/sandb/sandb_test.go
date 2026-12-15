package sandb_test

import (
	"bufio"
	"bytes"
	stdsql "database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/csv"
	"encoding/json"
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
	"sandb/internal/types"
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

func TestAutoIncrementAndIdentityPKs(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "identity.sdb")

	db, err := sandb.Open(dbPath, sandb.WithSyncMode(sandb.SyncFull))
	if err != nil {
		t.Fatal(err)
	}

	// 1. PostgreSQL SERIAL / BIGSERIAL PRIMARY KEY
	mustExec(t, db, `CREATE TABLE serial_tbl (id BIGSERIAL PRIMARY KEY, name TEXT NOT NULL)`)
	r := mustExec(t, db, `INSERT INTO serial_tbl (name) VALUES ('a'), ('b') RETURNING id, name`)
	if len(r.Rows) != 2 || r.Rows[0][0].AsInt() != 1 || r.Rows[1][0].AsInt() != 2 {
		t.Fatalf("SERIAL ids mismatch: %v", r.Rows)
	}
	r = mustExec(t, db, `INSERT INTO serial_tbl VALUES (DEFAULT, 'c') RETURNING id`)
	if r.Rows[0][0].AsInt() != 3 {
		t.Fatalf("SERIAL DEFAULT expected 3, got %v", r.Rows)
	}
	// Explicit ID bumps sequence so subsequent auto-generated IDs don't collide
	mustExec(t, db, `INSERT INTO serial_tbl (id, name) VALUES (50, 'jump')`)
	r = mustExec(t, db, `INSERT INTO serial_tbl (name) VALUES ('after-jump') RETURNING id`)
	if r.Rows[0][0].AsInt() != 51 {
		t.Fatalf("expected 51 after explicit jump to 50, got %v", r.Rows)
	}

	// 2. GENERATED ALWAYS AS IDENTITY
	mustExec(t, db, `CREATE TABLE always_id (id INTEGER PRIMARY KEY GENERATED ALWAYS AS IDENTITY, label TEXT)`)
	r = mustExec(t, db, `INSERT INTO always_id (label) VALUES ('first') RETURNING id`)
	if r.Rows[0][0].AsInt() != 1 {
		t.Fatalf("GENERATED ALWAYS expected 1, got %v", r.Rows)
	}
	r = mustExec(t, db, `INSERT INTO always_id VALUES (DEFAULT, 'second') RETURNING id`)
	if r.Rows[0][0].AsInt() != 2 {
		t.Fatalf("GENERATED ALWAYS DEFAULT expected 2, got %v", r.Rows)
	}
	// Explicit non-DEFAULT value MUST be rejected
	if _, err := db.Exec(`INSERT INTO always_id (id, label) VALUES (99, 'bad')`); err == nil {
		t.Fatalf("expected error inserting explicit value into GENERATED ALWAYS AS IDENTITY")
	}
	// Updating GENERATED ALWAYS column MUST be rejected
	if _, err := db.Exec(`UPDATE always_id SET id = 99 WHERE id = 1`); err == nil {
		t.Fatalf("expected error updating GENERATED ALWAYS AS IDENTITY column")
	}

	// 3. GENERATED BY DEFAULT AS IDENTITY
	mustExec(t, db, `CREATE TABLE bydef_id (id INTEGER PRIMARY KEY GENERATED BY DEFAULT AS IDENTITY, label TEXT)`)
	r = mustExec(t, db, `INSERT INTO bydef_id (label) VALUES ('auto1') RETURNING id`)
	if r.Rows[0][0].AsInt() != 1 {
		t.Fatalf("GENERATED BY DEFAULT expected 1, got %v", r.Rows)
	}
	mustExec(t, db, `INSERT INTO bydef_id (id, label) VALUES (10, 'explicit10')`)
	r = mustExec(t, db, `INSERT INTO bydef_id (label) VALUES ('auto11') RETURNING id`)
	if r.Rows[0][0].AsInt() != 11 {
		t.Fatalf("GENERATED BY DEFAULT expected 11, got %v", r.Rows)
	}

	// 4. Crash recovery (WAL-only, NO checkpoint!) MUST preserve auto-increment watermark!
	crashDir := t.TempDir()
	crashDB := filepath.Join(crashDir, "identity.sdb")
	copyFile(t, dbPath, crashDB)
	copyFile(t, dbPath+".wal", crashDB+".wal")
	_ = db.Close()

	rec, err := sandb.Open(crashDB, sandb.WithSyncMode(sandb.SyncFull))
	if err != nil {
		t.Fatal(err)
	}
	defer rec.Close()

	r = mustExec(t, rec, `INSERT INTO serial_tbl (name) VALUES ('post-crash') RETURNING id`)
	if r.Rows[0][0].AsInt() != 52 {
		t.Fatalf("post-crash SERIAL expected 52, got %v", r.Rows)
	}
	r = mustExec(t, rec, `INSERT INTO always_id (label) VALUES ('post-crash') RETURNING id`)
	if r.Rows[0][0].AsInt() != 3 {
		t.Fatalf("post-crash IDENTITY expected 3, got %v", r.Rows)
	}
}

func TestUniqueConstraints(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mustExec(t, db, `
		CREATE TABLE hosts (
			id SERIAL PRIMARY KEY,
			wwpn TEXT CONSTRAINT uq_host_wwpn UNIQUE,
			dc_id INTEGER NOT NULL,
			hostname TEXT,
			CONSTRAINT uq_dc_hostname UNIQUE (dc_id, hostname)
		)
	`)

	mustExec(t, db, `INSERT INTO hosts (wwpn, dc_id, hostname) VALUES ('50:06:0e:80:01', 1, 'esx01')`)
	// Same hostname in different DC succeeds
	mustExec(t, db, `INSERT INTO hosts (wwpn, dc_id, hostname) VALUES ('50:06:0e:80:02', 2, 'esx01')`)
	// SQL standard: NULLs do not collide in UNIQUE constraints (single or composite)
	mustExec(t, db, `INSERT INTO hosts (wwpn, dc_id, hostname) VALUES (NULL, 1, NULL)`)
	mustExec(t, db, `INSERT INTO hosts (wwpn, dc_id, hostname) VALUES (NULL, 1, NULL)`)

	// Duplicate inline UNIQUE must fail
	if _, err := db.Exec(`INSERT INTO hosts (wwpn, dc_id, hostname) VALUES ('50:06:0e:80:01', 2, 'esx99')`); err == nil {
		t.Fatalf("expected inline UNIQUE violation")
	}
	// Duplicate composite UNIQUE must fail
	if _, err := db.Exec(`INSERT INTO hosts (wwpn, dc_id, hostname) VALUES ('50:06:0e:80:03', 1, 'esx01')`); err == nil {
		t.Fatalf("expected composite UNIQUE violation")
	}
	// Duplicate within a single multi-row INSERT must fail atomically
	if _, err := db.Exec(`INSERT INTO hosts (wwpn, dc_id, hostname) VALUES ('50:06:0e:80:10', 1, 'h10'), ('50:06:0e:80:10', 1, 'h11')`); err == nil {
		t.Fatalf("expected multi-row UNIQUE violation")
	}
	// UPDATE violating UNIQUE must fail
	if _, err := db.Exec(`UPDATE hosts SET wwpn = '50:06:0e:80:01' WHERE id = 2`); err == nil {
		t.Fatalf("expected UPDATE UNIQUE violation")
	}

	// ALTER TABLE ADD CONSTRAINT UNIQUE + DROP CONSTRAINT
	mustExec(t, db, `CREATE TABLE tags (id SERIAL PRIMARY KEY, slug TEXT)`)
	mustExec(t, db, `INSERT INTO tags (slug) VALUES ('prod'), ('prod')`)
	if _, err := db.Exec(`ALTER TABLE tags ADD CONSTRAINT uq_tags_slug UNIQUE (slug)`); err == nil {
		t.Fatalf("expected ALTER TABLE ADD UNIQUE to fail when duplicates already exist")
	}
	mustExec(t, db, `DELETE FROM tags WHERE id = 2`)
	mustExec(t, db, `ALTER TABLE tags ADD CONSTRAINT uq_tags_slug UNIQUE (slug)`)
	if _, err := db.Exec(`INSERT INTO tags (slug) VALUES ('prod')`); err == nil {
		t.Fatalf("expected new UNIQUE constraint to reject duplicate")
	}
	mustExec(t, db, `ALTER TABLE tags DROP CONSTRAINT uq_tags_slug`)
	mustExec(t, db, `INSERT INTO tags (slug) VALUES ('prod')`)
}

func TestPostgresStyleCheckConstraints(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "checks.sdb")

	db, err := sandb.Open(dbPath, sandb.WithSyncMode(sandb.SyncFull))
	if err != nil {
		t.Fatal(err)
	}

	// Invalid CHECK referencing unknown column must fail at CREATE TABLE
	if _, err := db.Exec(`CREATE TABLE bad1 (a INT CHECK (no_such_col > 0))`); err == nil {
		t.Fatalf("expected CREATE TABLE to reject CHECK with unknown column")
	}
	// Subquery inside CHECK must be rejected
	if _, err := db.Exec(`CREATE TABLE bad2 (a INT CHECK (a IN (SELECT 1)))`); err == nil {
		t.Fatalf("expected CREATE TABLE to reject subquery in CHECK")
	}

	mustExec(t, db, `
		CREATE TABLE storage_pools (
			id SERIAL PRIMARY KEY,
			name TEXT NOT NULL CHECK (LENGTH(name) >= 3),
			status TEXT NOT NULL CONSTRAINT chk_pool_status CHECK (status IN ('NORMAL', 'WARNING', 'DEGRADED')),
			total_gb DOUBLE PRECISION NOT NULL CHECK (total_gb > 0),
			used_gb DOUBLE PRECISION NOT NULL DEFAULT 0.0,
			warn_pct INTEGER NOT NULL DEFAULT 70,
			crit_pct INTEGER NOT NULL DEFAULT 85,
			rx_power_dbm DOUBLE PRECISION CHECK (rx_power_dbm BETWEEN -40.0 AND 10.0),
			CONSTRAINT chk_used_bounds CHECK (used_gb >= 0 AND used_gb <= total_gb),
			CONSTRAINT chk_pct_order CHECK (warn_pct > 0 AND warn_pct < crit_pct AND crit_pct <= 100)
		)
	`)

	// Valid row (including NULL rx_power_dbm -> PostgreSQL CHECK passes on NULL!)
	mustExec(t, db, `INSERT INTO storage_pools (name, status, total_gb, used_gb, rx_power_dbm) VALUES ('HDP_01', 'NORMAL', 10000, 4000, NULL)`)
	mustExec(t, db, `INSERT INTO storage_pools (name, status, total_gb, used_gb, rx_power_dbm) VALUES ('HDP_02', 'WARNING', 5000, 3500, -3.2)`)

	// Violate inline function CHECK
	if _, err := db.Exec(`INSERT INTO storage_pools (name, status, total_gb) VALUES ('AB', 'NORMAL', 1000)`); err == nil {
		t.Fatalf("expected LENGTH CHECK violation")
	}
	// Violate named IN CHECK
	if _, err := db.Exec(`INSERT INTO storage_pools (name, status, total_gb) VALUES ('HDP_03', 'BROKEN', 1000)`); err == nil {
		t.Fatalf("expected status IN CHECK violation")
	}
	// Violate BETWEEN CHECK (non-null out of range)
	if _, err := db.Exec(`INSERT INTO storage_pools (name, status, total_gb, rx_power_dbm) VALUES ('HDP_03', 'NORMAL', 1000, -55.0)`); err == nil {
		t.Fatalf("expected BETWEEN CHECK violation")
	}
	// Violate multi-column table CHECK on INSERT
	if _, err := db.Exec(`INSERT INTO storage_pools (name, status, total_gb, used_gb) VALUES ('HDP_03', 'NORMAL', 1000, 1500)`); err == nil {
		t.Fatalf("expected multi-column used_gb <= total_gb CHECK violation")
	}
	// Violate multi-column table CHECK on UPDATE
	if _, err := db.Exec(`UPDATE storage_pools SET used_gb = 12000 WHERE name = 'HDP_01'`); err == nil {
		t.Fatalf("expected UPDATE CHECK violation")
	}
	// Violate threshold ordering CHECK on UPDATE
	if _, err := db.Exec(`UPDATE storage_pools SET warn_pct = 90, crit_pct = 85 WHERE name = 'HDP_01'`); err == nil {
		t.Fatalf("expected warn_pct < crit_pct CHECK violation on UPDATE")
	}

	// ALTER TABLE ADD CONSTRAINT CHECK validates existing rows!
	if _, err := db.Exec(`ALTER TABLE storage_pools ADD CONSTRAINT chk_min_total CHECK (total_gb >= 8000)`); err == nil {
		t.Fatalf("expected ALTER TABLE ADD CHECK to fail due to HDP_02 (total_gb=5000)")
	}
	mustExec(t, db, `ALTER TABLE storage_pools ADD CONSTRAINT chk_min_total CHECK (total_gb >= 1000)`)
	if _, err := db.Exec(`INSERT INTO storage_pools (name, status, total_gb) VALUES ('HDP_SMALL', 'NORMAL', 500)`); err == nil {
		t.Fatalf("expected new ALTER TABLE CHECK to reject total_gb=500")
	}

	// ALTER TABLE ADD COLUMN with inline CHECK
	mustExec(t, db, `ALTER TABLE storage_pools ADD COLUMN tier TEXT DEFAULT 'tier0' CHECK (tier IN ('tier0', 'tier1', 'archive'))`)
	if _, err := db.Exec(`UPDATE storage_pools SET tier = 'invalid' WHERE id = 1`); err == nil {
		t.Fatalf("expected added column CHECK violation")
	}

	// SHOW CONSTRAINTS introspection
	rCons := mustExec(t, db, `SHOW CONSTRAINTS FROM storage_pools`)
	if len(rCons.Rows) < 7 {
		t.Fatalf("expected >=7 constraints listed by SHOW CONSTRAINTS, got %d", len(rCons.Rows))
	}

	// Verify CHECK constraints persist across DB restart!
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := sandb.Open(dbPath, sandb.WithSyncMode(sandb.SyncFull))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	if _, err := reopened.Exec(`INSERT INTO storage_pools (name, status, total_gb) VALUES ('HDP_SMALL', 'NORMAL', 500)`); err == nil {
		t.Fatalf("expected persisted CHECK constraint to enforce after restart")
	}

	// DROP CONSTRAINT allows previously disallowed value
	mustExec(t, reopened, `ALTER TABLE storage_pools DROP CONSTRAINT chk_min_total`)
	mustExec(t, reopened, `ALTER TABLE storage_pools DROP CONSTRAINT IF EXISTS does_not_exist`)
	mustExec(t, reopened, `INSERT INTO storage_pools (name, status, total_gb) VALUES ('HDP_SMALL', 'NORMAL', 500)`)
}

func TestJSONAndCSVSerialization(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mustExec(t, db, `
		CREATE TABLE assets (
			id SERIAL PRIMARY KEY,
			name TEXT NOT NULL,
			tb DOUBLE PRECISION,
			online BOOLEAN NOT NULL,
			raw_meta BLOB,
			created_at TIMESTAMP
		);
		CREATE TABLE sites (
			id INTEGER PRIMARY KEY,
			code TEXT NOT NULL UNIQUE
		);
		INSERT INTO sites VALUES (1, 'DC1-EAST'), (2, 'DC2-WEST');
	`)
	mustExec(t, db, `INSERT INTO assets (name, tb, online, raw_meta, created_at) VALUES ($1, $2, $3, $4, $5)`,
		`VSP "5600H", line1`, 860.5, true, []byte{0xDE, 0xAD, 0xBE, 0xEF}, "2026-12-14T16:00:00Z")
	mustExec(t, db, `INSERT INTO assets (name, tb, online, raw_meta, created_at) VALUES ($1, $2, $3, $4, $5)`,
		"HNAS 5300\nNode1", nil, false, nil, nil)

	res := mustExec(t, db, `SELECT id, name, tb, online, raw_meta, created_at FROM assets ORDER BY id ASC`)

	// 1. Compact & Pretty JSON (verify exact column order + valid JSON types)
	jsonBytes, err := res.ToJSON()
	if err != nil {
		t.Fatalf("ToJSON failed: %v", err)
	}
	// Column order check: "id" must appear before "name", before "tb", before "online"
	jsStr := string(jsonBytes)
	if !(strings.Index(jsStr, `"id":1`) < strings.Index(jsStr, `"name":`) &&
		strings.Index(jsStr, `"name":`) < strings.Index(jsStr, `"tb":860.5`) &&
		strings.Index(jsStr, `"tb":860.5`) < strings.Index(jsStr, `"online":true`)) {
		t.Fatalf("JSON column ordering not preserved: %s", jsStr)
	}
	var parsed []map[string]any
	if err := json.Unmarshal(jsonBytes, &parsed); err != nil {
		t.Fatalf("ToJSON produced invalid JSON: %v\n%s", err, jsStr)
	}
	if len(parsed) != 2 {
		t.Fatalf("want 2 JSON objects, got %d", len(parsed))
	}
	if parsed[0]["name"] != `VSP "5600H", line1` || parsed[0]["tb"] != 860.5 || parsed[0]["online"] != true {
		t.Fatalf("row 0 JSON mismatch: %+v", parsed[0])
	}
	wantB64 := base64.StdEncoding.EncodeToString([]byte{0xDE, 0xAD, 0xBE, 0xEF})
	if parsed[0]["raw_meta"] != wantB64 {
		t.Fatalf("row 0 blob base64 want %q got %v", wantB64, parsed[0]["raw_meta"])
	}
	if parsed[1]["tb"] != nil || parsed[1]["online"] != false || parsed[1]["name"] != "HNAS 5300\nNode1" {
		t.Fatalf("row 1 JSON mismatch: %+v", parsed[1])
	}

	// Pretty JSON validity
	prettyBytes, err := res.ToJSONIndent()
	if err != nil {
		t.Fatal(err)
	}
	var parsedPretty []map[string]any
	if err := json.Unmarshal(prettyBytes, &parsedPretty); err != nil || len(parsedPretty) != 2 {
		t.Fatalf("ToJSONIndent invalid: %v", err)
	}

	// 2. JSON Lines (NDJSON)
	jsonlBytes, err := res.ToJSONLines()
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(jsonlBytes)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 NDJSON lines, got %d", len(lines))
	}
	for i, line := range lines {
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("NDJSON line %d invalid: %v", i, err)
		}
	}

	// 3. RFC 4180 CSV (with embedded quotes, commas, newlines, NULLs)
	csvBytes, err := res.ToCSV()
	if err != nil {
		t.Fatal(err)
	}
	records, err := csv.NewReader(bytes.NewReader(csvBytes)).ReadAll()
	if err != nil {
		t.Fatalf("ToCSV produced invalid CSV: %v\n%s", err, string(csvBytes))
	}
	if len(records) != 3 { // header + 2 rows
		t.Fatalf("want 3 CSV records, got %d", len(records))
	}
	if records[0][0] != "id" || records[0][1] != "name" || records[1][1] != `VSP "5600H", line1` ||
		records[1][4] != wantB64 || records[2][1] != "HNAS 5300\nNode1" || records[2][2] != "" {
		t.Fatalf("CSV content mismatch: %#v", records)
	}

	// 4. SQL COPY ... TO '<file>' & COPY ... TO STDOUT
	tmpDir := t.TempDir()
	csvOut := filepath.Join(tmpDir, "assets.csv")
	jsonOut := filepath.Join(tmpDir, "online_assets.json")
	jsonlOut := filepath.Join(tmpDir, "sites.jsonl")
	pipeOut := filepath.Join(tmpDir, "sites_pipe.csv")

	rCopy := mustExec(t, db, fmt.Sprintf(`COPY assets TO '%s' WITH (FORMAT csv, HEADER true)`, csvOut))
	if rCopy.RowsAffected != 2 {
		t.Fatalf("COPY csv expected 2 rows, got %d", rCopy.RowsAffected)
	}
	mustExec(t, db, fmt.Sprintf(`COPY (SELECT id, name, tb FROM assets WHERE online = TRUE) TO '%s' WITH (FORMAT json, PRETTY true)`, jsonOut))
	mustExec(t, db, fmt.Sprintf(`COPY sites TO '%s' WITH (FORMAT jsonl)`, jsonlOut))
	mustExec(t, db, fmt.Sprintf(`COPY sites (code) TO '%s' WITH (FORMAT csv, HEADER false, DELIMITER '|')`, pipeOut))

	rawJSON, err := os.ReadFile(jsonOut)
	if err != nil {
		t.Fatal(err)
	}
	var filtered []map[string]any
	if err := json.Unmarshal(rawJSON, &filtered); err != nil || len(filtered) != 1 || filtered[0]["tb"] != 860.5 {
		t.Fatalf("COPY query JSON mismatch: %v %s", err, string(rawJSON))
	}
	rawPipe, err := os.ReadFile(pipeOut)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(rawPipe)) != "DC1-EAST\nDC2-WEST" {
		t.Fatalf("COPY no-header CSV mismatch: %q", string(rawPipe))
	}

	rStdout := mustExec(t, db, `COPY sites TO STDOUT WITH (FORMAT json)`)
	if len(rStdout.Rows) != 1 || !strings.Contains(rStdout.Rows[0][0].AsText(), `"DC1-EAST"`) {
		t.Fatalf("COPY TO STDOUT json mismatch: %v", rStdout.Rows)
	}

	// 5. Full Database Snapshot Exports (ExportJSON & ExportCSVDir)
	var snapBuf bytes.Buffer
	if err := db.ExportJSON(&snapBuf, true); err != nil {
		t.Fatal(err)
	}
	var dbSnap struct {
		Tables map[string][]map[string]any `json:"tables"`
	}
	if err := json.Unmarshal(snapBuf.Bytes(), &dbSnap); err != nil {
		t.Fatalf("ExportJSON invalid: %v\n%s", err, snapBuf.String())
	}
	if len(dbSnap.Tables["assets"]) != 2 || len(dbSnap.Tables["sites"]) != 2 {
		t.Fatalf("ExportJSON table row counts wrong: %+v", dbSnap.Tables)
	}

	csvDir := filepath.Join(tmpDir, "dump_csv")
	nTables, err := db.ExportCSVDir(csvDir)
	if err != nil || nTables != 2 {
		t.Fatalf("ExportCSVDir failed: n=%d err=%v", nTables, err)
	}
	if _, err := os.Stat(filepath.Join(csvDir, "assets.csv")); err != nil {
		t.Fatalf("missing assets.csv: %v", err)
	}
	if _, err := os.Stat(filepath.Join(csvDir, "sites.csv")); err != nil {
		t.Fatalf("missing sites.csv: %v", err)
	}
}

func TestForeignKeysAndReferentialActions(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "fk.sdb")
	db, err := sandb.Open(dbPath, sandb.WithSyncMode(sandb.SyncFull))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Parent tables (PK and UNIQUE parent keys, plus composite PK)
	mustExec(t, db, `
		CREATE TABLE orgs (
			id INTEGER PRIMARY KEY,
			code TEXT NOT NULL UNIQUE,
			name TEXT NOT NULL
		);
		CREATE TABLE products (
			org_id INTEGER NOT NULL,
			sku TEXT NOT NULL,
			title TEXT NOT NULL,
			PRIMARY KEY (org_id, sku),
			CONSTRAINT fk_prod_org FOREIGN KEY (org_id) REFERENCES orgs(id) ON DELETE CASCADE ON UPDATE CASCADE
		);
	`)

	// Invalid FK DDL checks
	if _, err := db.Exec(`CREATE TABLE bad_ref_tbl (id INT PRIMARY KEY, x INT REFERENCES nonexistent(id))`); err == nil {
		t.Fatalf("expected error referencing nonexistent table")
	}
	if _, err := db.Exec(`CREATE TABLE bad_non_unique (id INT PRIMARY KEY, nm TEXT REFERENCES orgs(name))`); err == nil {
		t.Fatalf("expected error referencing non-unique column")
	}
	if _, err := db.Exec(`CREATE TABLE bad_type_fk (id INT PRIMARY KEY, org_id TEXT REFERENCES orgs(id))`); err == nil {
		t.Fatalf("expected error for incompatible FK column types")
	}
	if _, err := db.Exec(`CREATE TABLE bad_arity_fk (id INT PRIMARY KEY, a INT, FOREIGN KEY (a) REFERENCES products(org_id, sku))`); err == nil {
		t.Fatalf("expected error for mismatched FK column count")
	}

	// 2. Child tables exercising RESTRICT, CASCADE, SET NULL, SET DEFAULT, UNIQUE-ref, composite FK, and self-referencing FK
	mustExec(t, db, `
		CREATE TABLE order_lines (
			id SERIAL PRIMARY KEY,
			org_id INTEGER,
			sku TEXT,
			qty INTEGER NOT NULL CHECK (qty > 0),
			CONSTRAINT fk_line_prod FOREIGN KEY (org_id, sku) REFERENCES products(org_id, sku) ON DELETE CASCADE ON UPDATE CASCADE
		);
		CREATE TABLE audits (
			id SERIAL PRIMARY KEY,
			org_code TEXT REFERENCES orgs(code) ON DELETE RESTRICT ON UPDATE CASCADE
		);
		CREATE TABLE tickets (
			id SERIAL PRIMARY KEY,
			owner_org INTEGER REFERENCES orgs(id) ON DELETE SET NULL,
			fallback_org INTEGER NOT NULL DEFAULT 0 REFERENCES orgs(id) ON DELETE SET DEFAULT
		);
		CREATE TABLE employees (
			id INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			manager_id INTEGER REFERENCES employees(id) ON DELETE RESTRICT ON UPDATE CASCADE
		);
	`)

	// Seed orgs (including fallback org 0)
	mustExec(t, db, `INSERT INTO orgs VALUES (0, 'DEFAULT', 'Unassigned'), (1, 'ENG', 'Engineering'), (2, 'OPS', 'Operations')`)
	mustExec(t, db, `INSERT INTO products VALUES (1, 'VSP-5600', 'Hitachi VSP 5600'), (1, 'HNAS-5300', 'Hitachi NAS 5300'), (2, 'MDS-9710', 'Cisco MDS 9710')`)

	// Reject orphan insert on single & composite FKs
	if _, err := db.Exec(`INSERT INTO products VALUES (99, 'BAD', 'No Org')`); err == nil {
		t.Fatalf("expected FK violation inserting product with unknown org_id")
	}
	if _, err := db.Exec(`INSERT INTO order_lines (org_id, sku, qty) VALUES (1, 'NO-SUCH-SKU', 2)`); err == nil {
		t.Fatalf("expected composite FK violation")
	}
	// MATCH SIMPLE: partial NULL in composite FK must be permitted!
	mustExec(t, db, `INSERT INTO order_lines (org_id, sku, qty) VALUES (1, NULL, 5)`)
	mustExec(t, db, `INSERT INTO order_lines (org_id, sku, qty) VALUES (1, 'VSP-5600', 2), (1, 'HNAS-5300', 3), (2, 'MDS-9710', 1)`)

	// 3. ON UPDATE CASCADE (multi-level: orgs -> products -> order_lines, plus UNIQUE ref audits)
	mustExec(t, db, `INSERT INTO audits (org_code) VALUES ('ENG')`)
	mustExec(t, db, `UPDATE orgs SET id = 10, code = 'ENG-CORE' WHERE id = 1`)
	rProd := mustExec(t, db, `SELECT org_id, sku FROM products WHERE sku = 'VSP-5600'`)
	if len(rProd.Rows) != 1 || rProd.Rows[0][0].AsInt() != 10 {
		t.Fatalf("ON UPDATE CASCADE to products failed: %v", rProd.Rows)
	}
	rLines := mustExec(t, db, `SELECT COUNT(*) FROM order_lines WHERE org_id = 10 AND sku IS NOT NULL`)
	if rLines.Rows[0][0].AsInt() != 2 {
		t.Fatalf("2-level ON UPDATE CASCADE to order_lines expected 2 rows, got %v", rLines.Rows[0][0])
	}
	rAud := mustExec(t, db, `SELECT org_code FROM audits`)
	if len(rAud.Rows) != 1 || rAud.Rows[0][0].AsText() != "ENG-CORE" {
		t.Fatalf("ON UPDATE CASCADE via UNIQUE column failed: %v", rAud.Rows)
	}

	// 4. ON DELETE RESTRICT blocks deleting org 10 while audit references 'ENG-CORE'
	if _, err := db.Exec(`DELETE FROM orgs WHERE id = 10`); err == nil {
		t.Fatalf("expected ON DELETE RESTRICT on audits to block deleting org 10")
	}
	// Atomicity check: products & order_lines must NOT have been deleted when sibling RESTRICT failed!
	rStill := mustExec(t, db, `SELECT COUNT(*) FROM order_lines WHERE org_id = 10 AND sku IS NOT NULL`)
	if rStill.Rows[0][0].AsInt() != 2 {
		t.Fatalf("expected rollback of cascade on RESTRICT error; got %v order_lines", rStill.Rows[0][0])
	}

	// 5. Remove blocking audit row, add ticket referencing org 10, then delete org 10:
	//    - products + order_lines CASCADE delete
	//    - tickets.owner_org SET NULL
	//    - tickets.fallback_org SET DEFAULT (0)
	mustExec(t, db, `DELETE FROM audits WHERE org_code = 'ENG-CORE'`)
	mustExec(t, db, `INSERT INTO tickets (owner_org, fallback_org) VALUES (10, 10)`)
	mustExec(t, db, `DELETE FROM orgs WHERE id = 10`)

	rProdAfter := mustExec(t, db, `SELECT COUNT(*) FROM products WHERE org_id = 10`)
	if rProdAfter.Rows[0][0].AsInt() != 0 {
		t.Fatalf("expected products for org 10 to cascade-delete, got %v", rProdAfter.Rows[0][0])
	}
	rLinesAfter := mustExec(t, db, `SELECT COUNT(*) FROM order_lines WHERE org_id = 10 AND sku IS NOT NULL`)
	if rLinesAfter.Rows[0][0].AsInt() != 0 {
		t.Fatalf("expected order_lines for org 10 to 2-level cascade-delete, got %v", rLinesAfter.Rows[0][0])
	}
	rTkt := mustExec(t, db, `SELECT owner_org, fallback_org FROM tickets`)
	if len(rTkt.Rows) != 1 || !rTkt.Rows[0][0].IsNull() || rTkt.Rows[0][1].AsInt() != 0 {
		t.Fatalf("expected ON DELETE SET NULL & SET DEFAULT -> (NULL, 0), got %v", rTkt.Rows)
	}

	// 6. ON DELETE SET NULL on a NOT NULL column must fail and roll back cleanly inside explicit tx!
	mustExec(t, db, `CREATE TABLE strict_child (id SERIAL PRIMARY KEY, org_id INT NOT NULL REFERENCES orgs(id) ON DELETE SET NULL)`)
	mustExec(t, db, `INSERT INTO strict_child (org_id) VALUES (2)`)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`DELETE FROM orgs WHERE id = 2`); err == nil {
		t.Fatalf("expected ON DELETE SET NULL on NOT NULL column to fail")
	}
	// Transaction write buffer must remain clean after statement rollback
	rOrg2, err := tx.Query(`SELECT COUNT(*) FROM orgs WHERE id = 2`)
	if err != nil || rOrg2.Rows[0][0].AsInt() != 1 {
		t.Fatalf("expected org 2 to remain intact after failed statement rollback: rows=%v err=%v", rOrg2.Rows, err)
	}
	_ = tx.Rollback()

	// 7. Self-referencing FK: self-loop insert, out-of-order multi-row insert, self ON UPDATE CASCADE, multi-row DELETE
	mustExec(t, db, `INSERT INTO employees VALUES (1, 'CEO', 1)`) // self-referencing row
	mustExec(t, db, `INSERT INTO employees VALUES (3, 'Dev', 2), (2, 'VP', 1)`)
	if _, err := db.Exec(`DELETE FROM employees WHERE id = 1`); err == nil {
		t.Fatalf("expected ON DELETE RESTRICT on self-referencing FK when VP references CEO")
	}
	// Self-referencing ON UPDATE CASCADE (CEO id 1 -> 100 updates both CEO.manager_id and VP.manager_id!)
	mustExec(t, db, `UPDATE employees SET id = 100 WHERE id = 1`)
	rEmp := mustExec(t, db, `SELECT id, manager_id FROM employees ORDER BY id ASC`)
	if len(rEmp.Rows) != 3 ||
		rEmp.Rows[0][0].AsInt() != 2 || rEmp.Rows[0][1].AsInt() != 100 ||
		rEmp.Rows[1][0].AsInt() != 3 || rEmp.Rows[1][1].AsInt() != 2 ||
		rEmp.Rows[2][0].AsInt() != 100 || rEmp.Rows[2][1].AsInt() != 100 {
		t.Fatalf("self-referencing ON UPDATE CASCADE mismatch: %v", rEmp.Rows)
	}
	// Multi-row DELETE removing entire self-referencing hierarchy at once must succeed!
	mustExec(t, db, `DELETE FROM employees`)

	// 8. DROP TABLE / DROP UNIQUE dependency protection
	if _, err := db.Exec(`DROP TABLE orgs`); err == nil {
		t.Fatalf("expected DROP TABLE orgs to be blocked by FK dependencies")
	}
	if _, err := db.Exec(`ALTER TABLE orgs DROP CONSTRAINT orgs_code_key`); err == nil {
		t.Fatalf("expected dropping UNIQUE constraint referenced by audits FK to fail")
	}

	// 9. ALTER TABLE ADD CONSTRAINT FOREIGN KEY validates existing rows + SHOW CONSTRAINTS + persistence
	mustExec(t, db, `CREATE TABLE notes (id SERIAL PRIMARY KEY, org_id INT)`)
	mustExec(t, db, `INSERT INTO notes (org_id) VALUES (999)`)
	if _, err := db.Exec(`ALTER TABLE notes ADD CONSTRAINT fk_notes_org FOREIGN KEY (org_id) REFERENCES orgs(id)`); err == nil {
		t.Fatalf("expected ALTER TABLE ADD FOREIGN KEY to fail on orphan row org_id=999")
	}
	mustExec(t, db, `UPDATE notes SET org_id = 2`)
	mustExec(t, db, `ALTER TABLE notes ADD CONSTRAINT fk_notes_org FOREIGN KEY (org_id) REFERENCES orgs(id) ON DELETE RESTRICT`)

	rCons := mustExec(t, db, `SHOW CONSTRAINTS FROM notes`)
	foundFK := false
	for _, r := range rCons.Rows {
		if r[0].AsText() == "fk_notes_org" && r[2].AsText() == "FOREIGN KEY" {
			foundFK = true
		}
	}
	if !foundFK {
		t.Fatalf("SHOW CONSTRAINTS did not report fk_notes_org: %v", rCons.Rows)
	}

	// Persist across Close + Reopen (catalog & WAL recovery)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := sandb.Open(dbPath, sandb.WithSyncMode(sandb.SyncFull))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	if _, err := reopened.Exec(`INSERT INTO notes (org_id) VALUES (777)`); err == nil {
		t.Fatalf("expected persisted FK constraint to reject orphan insert after restart")
	}
	// DROP CONSTRAINT disables FK check
	mustExec(t, reopened, `ALTER TABLE notes DROP CONSTRAINT fk_notes_org`)
	mustExec(t, reopened, `INSERT INTO notes (org_id) VALUES (777)`)

	// DROP TABLE ... CASCADE removes dependent FKs on child tables and drops parent table!
	mustExec(t, reopened, `DROP TABLE orgs CASCADE`)
	// Child table strict_child still exists and now accepts any org_id
	mustExec(t, reopened, `INSERT INTO strict_child (org_id) VALUES (4242)`)
}

func TestTimezonesAndTimestamptz(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "tz.sdb")
	db, err := sandb.Open(dbPath, sandb.WithSyncMode(sandb.SyncFull))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Default session timezone is UTC
	rTZ := mustExec(t, db, `SHOW TIME ZONE`)
	if len(rTZ.Rows) != 1 || rTZ.Rows[0][0].AsText() != "UTC" {
		t.Fatalf("expected default TimeZone UTC, got %v", rTZ.Rows)
	}

	mustExec(t, db, `
		CREATE TABLE events (
			id SERIAL PRIMARY KEY,
			label TEXT NOT NULL,
			occurred_at TIMESTAMPTZ NOT NULL,
			recorded_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP,
			wall_time TIMESTAMP WITHOUT TIME ZONE
		);
		CREATE INDEX idx_events_occurred ON events (occurred_at);
	`)

	// 2. Insert the EXACT same UTC instant (2026-12-14T16:00:00Z) in 5 different timezone formats + Go time.Time!
	tokyoLoc, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatal(err)
	}
	goInstant := time.Date(2026, 12, 15, 1, 0, 0, 0, tokyoLoc) // == 2026-12-14T16:00:00Z

	mustExec(t, db, `INSERT INTO events (label, occurred_at, wall_time) VALUES
		('utc', '2026-12-14T16:00:00Z', '2026-12-14 16:00:00'),
		('chicago_offset', '2026-12-14 10:00:00-06:00', '2026-12-14 10:00:00'),
		('ny_offset', '2026-12-14 11:00:00-05', '2026-12-14 11:00:00'),
		('tokyo_offset', '2026-12-15 01:00:00+09:00', '2026-12-15 01:00:00'),
		('chicago_iana', '2026-12-14 10:00:00 America/Chicago', '2026-12-14 10:00:00')
	`)
	mustExec(t, db, `INSERT INTO events (label, occurred_at) VALUES ($1, $2)`, "go_tokyo", goInstant)

	// All 6 rows must match exact UTC equality via index scan AND have populated DEFAULT CURRENT_TIMESTAMP!
	rEq := mustExec(t, db, `SELECT COUNT(*) FROM events WHERE occurred_at = '2026-12-14T16:00:00Z'`)
	if rEq.Rows[0][0].AsInt() != 6 {
		t.Fatalf("expected all 6 timezone representations to equal 2026-12-14T16:00:00Z, got %v", rEq.Rows[0][0])
	}
	rDef := mustExec(t, db, `SELECT recorded_at FROM events WHERE label = 'utc'`)
	if rDef.Rows[0][0].IsNull() || rDef.Rows[0][0].Type != types.TypeTimestamptz {
		t.Fatalf("expected DEFAULT CURRENT_TIMESTAMP to populate TIMESTAMPTZ, got %v", rDef.Rows[0][0])
	}

	// 3. SET TIME ZONE affects display, zone-less parsing, WHERE comparisons, and JSON/CSV export!
	if _, err := db.Exec(`SET TIME ZONE 'Invalid/ZoneName'`); err == nil {
		t.Fatalf("expected error for invalid timezone")
	}
	mustExec(t, db, `SET TIME ZONE 'America/Chicago'`)
	rTZ2 := mustExec(t, db, `SHOW TIMEZONE`)
	if rTZ2.Rows[0][0].AsText() != "America/Chicago" {
		t.Fatalf("expected America/Chicago, got %v", rTZ2.Rows)
	}
	rCurSet := mustExec(t, db, `SELECT CURRENT_SETTING('TIMEZONE')`)
	if rCurSet.Rows[0][0].AsText() != "America/Chicago" {
		t.Fatalf("CURRENT_SETTING mismatch: %v", rCurSet.Rows)
	}

	// Display in America/Chicago (winter CST = -06:00)
	rDisp := mustExec(t, db, `SELECT occurred_at FROM events WHERE label = 'utc'`)
	if got := rDisp.Rows[0][0].String(); got != "2026-12-14T10:00:00-06:00" {
		t.Fatalf("expected America/Chicago display 2026-12-14T10:00:00-06:00, got %q", got)
	}
	// JSON serialization preserves session timezone RFC3339 offset!
	jb, err := rDisp.ToJSON()
	if err != nil || !strings.Contains(string(jb), "2026-12-14T10:00:00-06:00") {
		t.Fatalf("JSON TIMESTAMPTZ serialization mismatch: %s err=%v", string(jb), err)
	}

	// Zone-less insert under America/Chicago interprets DST accurately!
	// Summer (2026-07-15) in America/Chicago is CDT (-05:00) -> 17:00:00Z!
	// Winter (2026-01-15) in America/Chicago is CST (-06:00) -> 18:00:00Z!
	mustExec(t, db, `INSERT INTO events (label, occurred_at) VALUES
		('summer_chi', '2026-07-15 12:00:00'),
		('winter_chi', '2026-01-15 12:00:00')
	`)

	// Querying using zone-less literal in America/Chicago hits idx_events_occurred accurately!
	rSum := mustExec(t, db, `SELECT label, occurred_at FROM events WHERE occurred_at = '2026-07-15 12:00:00'`)
	if len(rSum.Rows) != 1 || rSum.Rows[0][0].AsText() != "summer_chi" || rSum.Rows[0][1].String() != "2026-07-15T12:00:00-05:00" {
		t.Fatalf("summer DST lookup mismatch: %v", rSum.Rows)
	}

	// Switch to Asia/Tokyo (+09:00) and inspect the exact same instants!
	mustExec(t, db, `SET TIME ZONE 'Asia/Tokyo'`)
	rTok := mustExec(t, db, `SELECT occurred_at FROM events WHERE label = 'summer_chi'`)
	// 2026-07-15 12:00 CDT = 17:00 UTC = 2026-07-16 02:00+09:00 JST!
	if got := rTok.Rows[0][0].String(); got != "2026-07-16T02:00:00+09:00" {
		t.Fatalf("expected 2026-07-16T02:00:00+09:00 in Asia/Tokyo, got %q", got)
	}

	// 4. AT TIME ZONE (both directions + chaining) & TIMEZONE() function + no-DST America/Phoenix
	mustExec(t, db, `SET TIME ZONE 'UTC'`)
	rAt := mustExec(t, db, `
		SELECT
			TIMESTAMPTZ '2026-07-15 17:00:00Z' AT TIME ZONE 'America/Chicago' AS chi_wall,
			TIMESTAMPTZ '2026-07-15 17:00:00Z' AT TIME ZONE 'America/Phoenix' AS phx_wall,
			TIMESTAMP '2026-07-15 12:00:00' AT TIME ZONE 'America/Chicago' AS back_utc,
			TIMESTAMP '2026-07-15 12:00:00' AT TIME ZONE 'America/Chicago' AT TIME ZONE 'Asia/Tokyo' AS chained_tokyo,
			TIMEZONE('America/New_York', TIMESTAMPTZ '2026-07-15 17:00:00Z') AS ny_func
	`)
	if rAt.Rows[0][0].Type != types.TypeTimestamp || rAt.Rows[0][0].AsTime().Hour() != 12 {
		t.Fatalf("chi_wall mismatch: %v", rAt.Rows[0][0])
	}
	if rAt.Rows[0][1].Type != types.TypeTimestamp || rAt.Rows[0][1].AsTime().Hour() != 10 {
		t.Fatalf("phx_wall (UTC-7 no DST) mismatch: %v", rAt.Rows[0][1])
	}
	if rAt.Rows[0][2].Type != types.TypeTimestamptz || rAt.Rows[0][2].String() != "2026-07-15T17:00:00Z" {
		t.Fatalf("back_utc mismatch: %v", rAt.Rows[0][2])
	}
	if rAt.Rows[0][3].Type != types.TypeTimestamp || rAt.Rows[0][3].AsTime().Day() != 16 || rAt.Rows[0][3].AsTime().Hour() != 2 {
		t.Fatalf("chained AT TIME ZONE mismatch: %v", rAt.Rows[0][3])
	}
	if rAt.Rows[0][4].Type != types.TypeTimestamp || rAt.Rows[0][4].AsTime().Hour() != 13 {
		t.Fatalf("TIMEZONE() func mismatch: %v", rAt.Rows[0][4])
	}

	// 5. EXTRACT & DATE_TRUNC & TO_TIMESTAMP (respecting session timezone!)
	mustExec(t, db, `SET TIME ZONE 'America/Chicago'`)
	rExt := mustExec(t, db, `
		SELECT
			EXTRACT(YEAR FROM occurred_at),
			EXTRACT(MONTH FROM occurred_at),
			EXTRACT(DAY FROM occurred_at),
			EXTRACT(HOUR FROM occurred_at),
			EXTRACT(TIMEZONE_HOUR FROM occurred_at),
			EXTRACT(EPOCH FROM occurred_at),
			DATE_TRUNC('day', occurred_at),
			DATE_TRUNC('day', occurred_at, 'Asia/Tokyo'),
			TO_TIMESTAMP(1768500000)
		FROM events WHERE label = 'winter_chi'
	`)
	// winter_chi = 2026-01-15 12:00:00-06:00 (18:00:00Z, 2026-01-16 03:00:00+09:00)
	if rExt.Rows[0][0].AsInt() != 2026 || rExt.Rows[0][1].AsInt() != 1 || rExt.Rows[0][2].AsInt() != 15 ||
		rExt.Rows[0][3].AsInt() != 12 || rExt.Rows[0][4].AsInt() != -6 {
		t.Fatalf("EXTRACT mismatch: %v", rExt.Rows[0][:5])
	}
	wantEpoch := time.Date(2026, 1, 15, 18, 0, 0, 0, time.UTC).Unix()
	if rExt.Rows[0][5].AsInt() != wantEpoch {
		t.Fatalf("EXTRACT(EPOCH) want %d got %v", wantEpoch, rExt.Rows[0][5])
	}
	// DATE_TRUNC('day') in Chicago -> 2026-01-15T00:00:00-06:00 (= 06:00:00Z)
	if got := rExt.Rows[0][6].String(); got != "2026-01-15T00:00:00-06:00" {
		t.Fatalf("DATE_TRUNC('day') in Chicago mismatch: got %q", got)
	}
	// DATE_TRUNC('day', ..., 'Asia/Tokyo') -> 2026-01-16T00:00:00+09:00 = 2026-01-15T15:00:00Z = 2026-01-15T09:00:00-06:00
	if got := rExt.Rows[0][7].AsTime().UTC().Format(time.RFC3339); got != "2026-01-15T15:00:00Z" {
		t.Fatalf("DATE_TRUNC('day', ..., 'Asia/Tokyo') UTC mismatch: got %q", got)
	}
	if rExt.Rows[0][8].Type != types.TypeTimestamptz || rExt.Rows[0][8].AsTime().Unix() != 1768500000 {
		t.Fatalf("TO_TIMESTAMP mismatch: %v", rExt.Rows[0][8])
	}

	// 6. Verify chronological B+Tree range ordering & disk persistence across restart!
	mustExec(t, db, `SET TIME ZONE DEFAULT`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := sandb.Open(dbPath, sandb.WithSyncMode(sandb.SyncFull))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	rOrd := mustExec(t, reopened, `SELECT label FROM events WHERE label IN ('winter_chi', 'summer_chi', 'utc') ORDER BY occurred_at ASC`)
	if len(rOrd.Rows) != 3 || rOrd.Rows[0][0].AsText() != "winter_chi" || rOrd.Rows[1][0].AsText() != "summer_chi" || rOrd.Rows[2][0].AsText() != "utc" {
		t.Fatalf("persisted chronological TIMESTAMPTZ ordering mismatch: %v", rOrd.Rows)
	}
}

func TestAlterTableDropColumn(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "dropcol.sdb")

	db, err := sandb.Open(dbPath, sandb.WithSyncMode(sandb.SyncFull))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Table with leading column BEFORE auto-increment PK, secondary index, CHECK, and UNIQUE!
	mustExec(t, db, `
		CREATE TABLE parents (
			legacy_tag TEXT,
			pid INTEGER PRIMARY KEY GENERATED BY DEFAULT AS IDENTITY,
			drop_me INT CHECK (drop_me > 0),
			code TEXT NOT NULL UNIQUE,
			score INT NOT NULL CHECK (score >= 0),
			CONSTRAINT chk_combo CHECK (drop_me < score)
		)
	`)
	mustExec(t, db, `CREATE INDEX idx_parents_drop ON parents (drop_me)`)
	mustExec(t, db, `CREATE INDEX idx_parents_score ON parents (score)`)

	mustExec(t, db, `
		CREATE TABLE children (
			cid INTEGER PRIMARY KEY,
			p_id INTEGER NOT NULL REFERENCES parents(pid) ON DELETE RESTRICT,
			p_code TEXT REFERENCES parents(code) ON DELETE SET NULL,
			note TEXT
		)
	`)

	mustExec(t, db, `INSERT INTO parents (legacy_tag, drop_me, code, score) VALUES ('old1', 5, 'A1', 100), ('old2', 10, 'B2', 200), ('old3', 15, 'C3', 300)`)
	// Create an MVCC updated version + a tombstone so physical rewrite covers both historical versions & tombstones!
	mustExec(t, db, `UPDATE parents SET score = 150 WHERE pid = 1`)
	mustExec(t, db, `DELETE FROM parents WHERE pid = 3`)
	mustExec(t, db, `INSERT INTO children VALUES (10, 1, 'A1', 'first'), (20, 2, 'B2', 'second')`)

	// Add a trailing column with a DEFAULT (O(1) schema change without rewriting tuples), then drop an earlier column!
	mustExec(t, db, `ALTER TABLE parents ADD COLUMN tier TEXT DEFAULT 'gold'`)
	mustExec(t, db, `ANALYZE parents`)

	// 2. Reject dropping PK column, missing column (without IF EXISTS), and FK-referenced column without CASCADE
	if _, err := db.Exec(`ALTER TABLE parents DROP COLUMN pid`); err == nil {
		t.Fatalf("expected error dropping PRIMARY KEY column")
	}
	if _, err := db.Exec(`ALTER TABLE parents DROP COLUMN nonexistent`); err == nil {
		t.Fatalf("expected error dropping nonexistent column without IF EXISTS")
	}
	// IF EXISTS on missing column must succeed cleanly as a no-op
	mustExec(t, db, `ALTER TABLE parents DROP COLUMN IF EXISTS nonexistent`)

	if _, err := db.Exec(`ALTER TABLE parents DROP COLUMN code`); err == nil {
		t.Fatalf("expected FK dependency error dropping parents.code without CASCADE")
	}
	if _, err := db.Exec(`ALTER TABLE parents DROP COLUMN code RESTRICT`); err == nil {
		t.Fatalf("expected FK dependency error dropping parents.code with RESTRICT")
	}

	// 3. Drop leading column 'legacy_tag' BEFORE PK (pid), AutoIncCol, indexes, and parent FK RefColIndices!
	mustExec(t, db, `ALTER TABLE parents DROP COLUMN legacy_tag`)

	// Verify existing rows, shifted default 'tier', and tombstoned row 3 staying deleted!
	r := mustExec(t, db, `SELECT * FROM parents ORDER BY pid`)
	if len(r.Columns) != 5 || r.Columns[0] != "pid" || r.Columns[4] != "tier" {
		t.Fatalf("unexpected columns after dropping legacy_tag: %v", r.Columns)
	}
	if len(r.Rows) != 2 || r.Rows[0][0].AsInt() != 1 || r.Rows[0][2].AsText() != "A1" || r.Rows[0][3].AsInt() != 150 || r.Rows[0][4].AsText() != "gold" {
		t.Fatalf("unexpected row check: cols=%v rows=%v", r.Columns, r.Rows)
	}

	// Verify AutoIncCol shifted to index 0 and allocates pid=4 (since 1..3 were used)!
	mustExec(t, db, `INSERT INTO parents (drop_me, code, score) VALUES (20, 'D4', 400)`)
	rNew := mustExec(t, db, `SELECT pid, code, score, tier FROM parents WHERE score = 400`)
	if len(rNew.Rows) != 1 || rNew.Rows[0][0].AsInt() != 4 || rNew.Rows[0][1].AsText() != "D4" || rNew.Rows[0][3].AsText() != "gold" {
		t.Fatalf("shifted AutoIncCol + secondary index scan mismatch: %v", rNew.Rows)
	}

	// Verify child FK on shifted parents.pid & parents.code still enforces integrity!
	if _, err := db.Exec(`INSERT INTO children VALUES (30, 999, 'A1', 'bad pid')`); err == nil {
		t.Fatalf("expected FK violation on shifted parents.pid")
	}
	if _, err := db.Exec(`INSERT INTO children VALUES (31, 4, 'NOPE', 'bad code')`); err == nil {
		t.Fatalf("expected FK violation on shifted parents.code")
	}
	mustExec(t, db, `INSERT INTO children VALUES (32, 4, 'D4', 'valid after shift')`)

	// 4. Drop 'drop_me': must auto-drop idx_parents_drop, drop_me's inline CHECK, AND multi-col chk_combo, while keeping idx_parents_score & score CHECK!
	mustExec(t, db, `ALTER TABLE parents DROP COLUMN drop_me`)

	rIdx := mustExec(t, db, `SHOW INDEXES FROM parents`)
	for _, row := range rIdx.Rows {
		if row[0].AsText() == "idx_parents_drop" {
			t.Fatalf("expected idx_parents_drop to be automatically dropped")
		}
	}
	// Verify score CHECK still enforced after dropping drop_me's CHECKs
	if _, err := db.Exec(`INSERT INTO parents (code, score) VALUES ('E5', -10)`); err == nil {
		t.Fatalf("expected remaining score CHECK (>= 0) to still reject -10")
	}
	// Verify chk_combo was dropped (no error about missing column drop_me!)
	mustExec(t, db, `INSERT INTO parents (code, score) VALUES ('E5', 5)`)

	// Verify secondary index idx_parents_score works after its ColIndices shifted AGAIN!
	rScore := mustExec(t, db, `SELECT pid, code FROM parents WHERE score = 200`)
	if len(rScore.Rows) != 1 || rScore.Rows[0][0].AsInt() != 2 || rScore.Rows[0][1].AsText() != "B2" {
		t.Fatalf("expected score=200 via shifted index to return (2, B2), got %v", rScore.Rows)
	}

	// 5. Drop 'code' WITH CASCADE: must drop children's FK on p_code while keeping children table & children's FK on p_id!
	mustExec(t, db, `ALTER TABLE parents DROP COLUMN code CASCADE`)
	// Now children can store arbitrary p_code (FK dropped), while p_id FK is STILL enforced!
	mustExec(t, db, `INSERT INTO children VALUES (40, 1, 'ANYTHING', 'fk on code dropped')`)
	if _, err := db.Exec(`INSERT INTO children VALUES (41, 888, 'ANYTHING', 'bad pid')`); err == nil {
		t.Fatalf("expected children's p_id FK to remain active after CASCADE drop of parents.code")
	}

	// 6. Drop outgoing FK column on child table directly (auto-drops child's own FK)
	mustExec(t, db, `ALTER TABLE children DROP p_id`)
	// Now parent row 1 can be deleted since children no longer references parents!
	mustExec(t, db, `DELETE FROM parents WHERE pid = 1`)

	// 7. Implicit-rowid table: can drop columns down to 1, but cannot drop the last remaining column
	mustExec(t, db, `CREATE TABLE notes (a TEXT, b INT)`)
	mustExec(t, db, `INSERT INTO notes VALUES ('x', 11), ('y', 22)`)
	mustExec(t, db, `ALTER TABLE notes DROP COLUMN a`)
	rNotes := mustExec(t, db, `SELECT * FROM notes ORDER BY b`)
	if len(rNotes.Columns) != 1 || rNotes.Columns[0] != "b" || len(rNotes.Rows) != 2 || rNotes.Rows[0][0].AsInt() != 11 {
		t.Fatalf("implicit-rowid drop column mismatch: cols=%v rows=%v", rNotes.Columns, rNotes.Rows)
	}
	if _, err := db.Exec(`ALTER TABLE notes DROP COLUMN b`); err == nil {
		t.Fatalf("expected error dropping the only remaining column")
	}

	// 8. Clean disk restart verification
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := sandb.Open(dbPath, sandb.WithSyncMode(sandb.SyncFull))
	if err != nil {
		t.Fatal(err)
	}
	rAfterClose := mustExec(t, reopened, `SELECT pid, score, tier FROM parents ORDER BY pid`)
	if len(rAfterClose.Rows) != 3 || rAfterClose.Rows[0][0].AsInt() != 2 || rAfterClose.Rows[1][0].AsInt() != 4 || rAfterClose.Rows[2][0].AsInt() != 6 {
		t.Fatalf("unexpected rows after clean restart: %v", rAfterClose.Rows)
	}

	// 9. Simulated WAL crash recovery (NO checkpoint after DROP COLUMN + subsequent INSERT!)
	mustExec(t, reopened, `CHECKPOINT`)
	mustExec(t, reopened, `CREATE TABLE crash_tbl (id INT PRIMARY KEY, drop_col TEXT, keep_val INT)`)
	mustExec(t, reopened, `INSERT INTO crash_tbl VALUES (1, 'gone', 100), (2, 'bye', 200)`)
	mustExec(t, reopened, `CHECKPOINT`)

	// Snapshot disk file at checkpoint (pre-DROP COLUMN), then run DROP COLUMN + INSERT without checkpointing!
	mustExec(t, reopened, `ALTER TABLE crash_tbl DROP COLUMN drop_col`)
	mustExec(t, reopened, `INSERT INTO crash_tbl VALUES (3, 300)`)

	crashDBPath := filepath.Join(dir, "crash_copy.sdb")
	copyFile(t, dbPath, crashDBPath)
	copyFile(t, dbPath+".wal", crashDBPath+".wal")
	_ = reopened.Close()

	recovered, err := sandb.Open(crashDBPath, sandb.WithSyncMode(sandb.SyncFull))
	if err != nil {
		t.Fatalf("WAL crash recovery after DROP COLUMN failed: %v", err)
	}
	defer recovered.Close()

	rCrash := mustExec(t, recovered, `SELECT * FROM crash_tbl ORDER BY id`)
	if len(rCrash.Columns) != 2 || rCrash.Columns[0] != "id" || rCrash.Columns[1] != "keep_val" {
		t.Fatalf("recovered columns mismatch: %v", rCrash.Columns)
	}
	if len(rCrash.Rows) != 3 || rCrash.Rows[0][1].AsInt() != 100 || rCrash.Rows[1][1].AsInt() != 200 || rCrash.Rows[2][1].AsInt() != 300 {
		t.Fatalf("recovered rows mismatch: %v", rCrash.Rows)
	}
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
