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
