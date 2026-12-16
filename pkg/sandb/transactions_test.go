package sandb_test

import (
	"context"
	stdsql "database/sql"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"sandb/pkg/sandb"
)

func TestTransactionSavepointsAndNestedRollbacks(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mustExec(t, db, `
		CREATE TABLE ledger (
			id INT PRIMARY KEY,
			code TEXT UNIQUE,
			amt INT NOT NULL
		);
		INSERT INTO ledger VALUES (1, 'A', 100);
	`)

	// 1. SQL syntax variants: START TRANSACTION, SAVEPOINT, nested ROLLBACK TO, repeated ROLLBACK TO, RELEASE, END WORK
	sess := db.NewSession()
	defer sess.Close()

	if _, err := sess.Exec(`START TRANSACTION`); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.Exec(`INSERT INTO ledger VALUES (2, 'B', 200)`); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.Exec(`SAVEPOINT sp1`); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.Exec(`INSERT INTO ledger VALUES (3, 'C', 300)`); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.Exec(`SAVEPOINT sp2`); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.Exec(`UPDATE ledger SET amt = 999 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.Exec(`DELETE FROM ledger WHERE id = 2`); err != nil {
		t.Fatal(err)
	}

	// Roll back to sp2: id=1 back to 100, id=2 back to 200, id=3 still present, sp2 remains active!
	if _, err := sess.Exec(`ROLLBACK TO SAVEPOINT sp2`); err != nil {
		t.Fatal(err)
	}
	r := mustSessExec(t, sess, `SELECT id, amt FROM ledger ORDER BY id`).Rows
	if len(r) != 3 || r[0][1].AsInt() != 100 || r[1][1].AsInt() != 200 || r[2][1].AsInt() != 300 {
		t.Fatalf("after ROLLBACK TO sp2 mismatch: %v", r)
	}

	// Mutate again after ROLLBACK TO sp2, then ROLLBACK TO sp2 a SECOND time (verifies snapshot cloning!)
	if _, err := sess.Exec(`INSERT INTO ledger VALUES (4, 'D', 400)`); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.Exec(`ROLLBACK WORK TO sp2`); err != nil {
		t.Fatal(err)
	}
	if cnt := mustSessExec(t, sess, `SELECT COUNT(*) FROM ledger`).Rows[0][0].AsInt(); cnt != 3 {
		t.Fatalf("second ROLLBACK TO sp2 expected 3 rows, got %d", cnt)
	}

	// Roll back to outer sp1: id=3 ('C') removed AND its UNIQUE index entry 'C' freed!
	if _, err := sess.Exec(`ROLLBACK TRANSACTION TO sp1`); err != nil {
		t.Fatal(err)
	}
	// sp2 was created after sp1, so it must now be destroyed
	if _, err := sess.Exec(`ROLLBACK TO sp2`); !errors.Is(err, sandb.ErrSavepointNotFound) {
		t.Fatalf("expected ErrSavepointNotFound for destroyed nested sp2, got: %v", err)
	}
	// Re-using UNIQUE code 'C' on a new PK id=30 MUST succeed after rollback freed 'C'!
	if _, err := sess.Exec(`INSERT INTO ledger VALUES (30, 'C', 350)`); err != nil {
		t.Fatalf("expected UNIQUE code 'C' to be reusable after ROLLBACK TO sp1: %v", err)
	}
	if _, err := sess.Exec(`RELEASE SAVEPOINT sp1`); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.Exec(`RELEASE sp1`); !errors.Is(err, sandb.ErrSavepointNotFound) {
		t.Fatalf("expected ErrSavepointNotFound after RELEASE sp1, got: %v", err)
	}
	if _, err := sess.Exec(`END WORK`); err != nil {
		t.Fatal(err)
	}
	if sess.InTx() {
		t.Fatalf("expected session not in tx after END WORK")
	}

	// Verify both primary scan and UNIQUE secondary index scan match post-commit!
	rFinal := mustExec(t, db, `SELECT id, code, amt FROM ledger ORDER BY id`).Rows
	if len(rFinal) != 3 ||
		rFinal[0][0].AsInt() != 1 || rFinal[0][2].AsInt() != 100 ||
		rFinal[1][0].AsInt() != 2 || rFinal[1][2].AsInt() != 200 ||
		rFinal[2][0].AsInt() != 30 || rFinal[2][1].AsText() != "C" || rFinal[2][2].AsInt() != 350 {
		t.Fatalf("final ledger mismatch: %v", rFinal)
	}
	rIdx := mustExec(t, db, `SELECT id FROM ledger WHERE code = 'C'`).Rows
	if len(rIdx) != 1 || rIdx[0][0].AsInt() != 30 {
		t.Fatalf("UNIQUE index after savepoint rollback mismatch: %v", rIdx)
	}

	// 2. Duplicate/shadowed savepoint names + Go Tx API (tx.Savepoint / RollbackTo / ReleaseSavepoint)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Savepoint("s"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO ledger VALUES (40, 'X1', 10)`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Savepoint("s"); err != nil { // shadows outer "s"
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO ledger VALUES (41, 'X2', 20)`); err != nil {
		t.Fatal(err)
	}
	if err := tx.RollbackTo("s"); err != nil { // rolls back to inner "s" (keeps 40, drops 41)
		t.Fatal(err)
	}
	if cnt := mustTxExec(t, tx, `SELECT COUNT(*) FROM ledger WHERE id >= 40`).Rows[0][0].AsInt(); cnt != 1 {
		t.Fatalf("inner shadowed savepoint rollback expected 1 row (>=40), got %d", cnt)
	}
	if err := tx.ReleaseSavepoint("s"); err != nil { // pops inner "s", exposing outer "s"
		t.Fatal(err)
	}
	if err := tx.RollbackTo("s"); err != nil { // rolls back to outer "s" (drops 40 too!)
		t.Fatal(err)
	}
	if cnt := mustTxExec(t, tx, `SELECT COUNT(*) FROM ledger WHERE id >= 40`).Rows[0][0].AsInt(); cnt != 0 {
		t.Fatalf("outer shadowed savepoint rollback expected 0 rows (>=40), got %d", cnt)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// 3. Multi-statement script with savepoint executed directly via db.Exec
	mustExec(t, db, `
		BEGIN WORK;
		INSERT INTO ledger VALUES (50, 'M1', 500);
		SAVEPOINT mid;
		INSERT INTO ledger VALUES (51, 'M2', 600);
		ROLLBACK TO SAVEPOINT mid;
		COMMIT WORK;
	`)
	rScript := mustExec(t, db, `SELECT id FROM ledger WHERE id >= 50 ORDER BY id`).Rows
	if len(rScript) != 1 || rScript[0][0].AsInt() != 50 {
		t.Fatalf("multi-statement script savepoint mismatch: %v", rScript)
	}

	// 4. Error when savepoint commands used outside transaction
	if _, err := sess.Exec(`SAVEPOINT bad`); err == nil {
		t.Fatalf("expected error on SAVEPOINT outside tx")
	}
	if _, err := sess.Exec(`RELEASE SAVEPOINT bad`); err == nil {
		t.Fatalf("expected error on RELEASE SAVEPOINT outside tx")
	}
}

func TestTransactionReadOnlyEnforcement(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mustExec(t, db, `CREATE TABLE ro_tbl (id INT PRIMARY KEY, v INT); INSERT INTO ro_tbl VALUES (1, 10);`)

	// 1. SQL BEGIN READ ONLY + CURRENT_SETTING('transaction_read_only')
	sess := db.NewSession()
	defer sess.Close()
	if _, err := sess.Exec(`BEGIN TRANSACTION READ ONLY`); err != nil {
		t.Fatal(err)
	}
	if !sess.TxReadOnly() {
		t.Fatalf("expected sess.TxReadOnly() == true")
	}
	if got := mustSessExec(t, sess, `SELECT CURRENT_SETTING('transaction_read_only')`).Rows[0][0].AsText(); got != "on" {
		t.Fatalf("expected transaction_read_only='on', got %q", got)
	}
	if got := mustSessExec(t, sess, `SELECT v FROM ro_tbl WHERE id = 1`).Rows[0][0].AsInt(); got != 10 {
		t.Fatalf("read inside READ ONLY tx failed: got %d", got)
	}
	for _, writeSQL := range []string{
		`INSERT INTO ro_tbl VALUES (2, 20)`,
		`UPDATE ro_tbl SET v = 99 WHERE id = 1`,
		`DELETE FROM ro_tbl WHERE id = 1`,
		`CREATE TABLE ro_fail (id INT PRIMARY KEY)`,
		`DROP TABLE ro_tbl`,
		`ALTER TABLE ro_tbl ADD COLUMN extra INT`,
		`CREATE INDEX idx_ro_v ON ro_tbl (v)`,
		`CREATE FUNCTION ro_fn() RETURNS INT RETURN 1`,
	} {
		if _, err := sess.Exec(writeSQL); !errors.Is(err, sandb.ErrReadOnlyTx) {
			t.Fatalf("expected ErrReadOnlyTx for %q, got: %v", writeSQL, err)
		}
	}
	if _, err := sess.Exec(`COMMIT`); err != nil {
		t.Fatal(err)
	}

	// 2. SET SESSION CHARACTERISTICS AS TRANSACTION READ ONLY + override with BEGIN READ WRITE
	if _, err := sess.Exec(`SET SESSION CHARACTERISTICS AS TRANSACTION ISOLATION LEVEL SERIALIZABLE, READ ONLY`); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.Exec(`BEGIN`); err != nil {
		t.Fatal(err)
	}
	if !sess.TxReadOnly() || sess.TxIsolation() != sandb.LevelSerializable {
		t.Fatalf("expected session defaults (serializable, read-only), got iso=%v ro=%v", sess.TxIsolation(), sess.TxReadOnly())
	}
	if _, err := sess.Exec(`INSERT INTO ro_tbl VALUES (2, 20)`); !errors.Is(err, sandb.ErrReadOnlyTx) {
		t.Fatalf("expected ErrReadOnlyTx from session default, got: %v", err)
	}
	if _, err := sess.Exec(`ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	// Explicit BEGIN READ WRITE overrides session READ ONLY default
	if _, err := sess.Exec(`BEGIN READ WRITE`); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.Exec(`INSERT INTO ro_tbl VALUES (2, 20)`); err != nil {
		t.Fatalf("BEGIN READ WRITE should override session read-only default: %v", err)
	}
	if _, err := sess.Exec(`COMMIT`); err != nil {
		t.Fatal(err)
	}

	// 3. SET TRANSACTION inside tx works before first query, fails after a query has executed
	if _, err := sess.Exec(`SET SESSION CHARACTERISTICS AS TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ WRITE`); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.Exec(`BEGIN`); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.Exec(`SET TRANSACTION ISOLATION LEVEL READ COMMITTED, READ ONLY`); err != nil {
		t.Fatal(err)
	}
	if !sess.TxReadOnly() || sess.TxIsolation() != sandb.LevelReadCommitted {
		t.Fatalf("SET TRANSACTION failed to apply: iso=%v ro=%v", sess.TxIsolation(), sess.TxReadOnly())
	}
	_ = mustSessExec(t, sess, `SELECT COUNT(*) FROM ro_tbl`)
	if _, err := sess.Exec(`SET TRANSACTION READ WRITE`); err == nil {
		t.Fatalf("expected error calling SET TRANSACTION after a query already ran")
	}
	_ = mustSessExec(t, sess, `ROLLBACK`)

	// 4. Go API db.BeginReadOnly()
	roTx, err := db.BeginReadOnly()
	if err != nil {
		t.Fatal(err)
	}
	defer roTx.Rollback()
	if !roTx.ReadOnly() {
		t.Fatalf("expected roTx.ReadOnly() == true")
	}
	if _, err := roTx.Exec(`DELETE FROM ro_tbl`); !errors.Is(err, sandb.ErrReadOnlyTx) {
		t.Fatalf("expected ErrReadOnlyTx on db.BeginReadOnly(), got: %v", err)
	}
}

func TestTransactionIsolationLevelsReadCommittedRepeatableReadSerializable(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mustExec(t, db, `
		CREATE TABLE acc (id INT PRIMARY KEY, bal INT NOT NULL);
		INSERT INTO acc VALUES (1, 100), (2, 200);
	`)

	// --- A. READ COMMITTED: sees commits from other transactions between statements ---
	rcTx, err := db.BeginTx(context.Background(), sandb.TxOptions{Isolation: sandb.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	if got := mustTxExec(t, rcTx, `SHOW TRANSACTION ISOLATION LEVEL`).Rows[0][0].AsText(); got != "read committed" {
		t.Fatalf("want 'read committed', got %q", got)
	}
	if v := mustTxExec(t, rcTx, `SELECT bal FROM acc WHERE id = 1`).Rows[0][0].AsInt(); v != 100 {
		t.Fatalf("READ COMMITTED initial read want 100, got %d", v)
	}
	// Concurrent commit updates id=1 -> 150
	mustExec(t, db, `UPDATE acc SET bal = 150 WHERE id = 1`)
	// Next statement in READ COMMITTED sees 150 and can update without false conflict!
	if v := mustTxExec(t, rcTx, `SELECT bal FROM acc WHERE id = 1`).Rows[0][0].AsInt(); v != 150 {
		t.Fatalf("READ COMMITTED second read should see committed 150, got %d", v)
	}
	if _, err := rcTx.Exec(`UPDATE acc SET bal = bal + 25 WHERE id = 1`); err != nil {
		t.Fatalf("READ COMMITTED update after refresh failed: %v", err)
	}
	if err := rcTx.Commit(); err != nil {
		t.Fatal(err)
	}
	if v := mustExec(t, db, `SELECT bal FROM acc WHERE id = 1`).Rows[0][0].AsInt(); v != 175 {
		t.Fatalf("after READ COMMITTED commit want 175, got %d", v)
	}

	// --- B. REPEATABLE READ (Snapshot Isolation): keeps frozen snapshot & rejects write-write conflict ---
	rrTx, err := db.BeginTx(context.Background(), sandb.TxOptions{Isolation: sandb.LevelRepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	if got := mustTxExec(t, rrTx, `SELECT CURRENT_SETTING('transaction_isolation')`).Rows[0][0].AsText(); got != "repeatable read" {
		t.Fatalf("want 'repeatable read', got %q", got)
	}
	if v := mustTxExec(t, rrTx, `SELECT bal FROM acc WHERE id = 1`).Rows[0][0].AsInt(); v != 175 {
		t.Fatalf("want 175, got %d", v)
	}
	mustExec(t, db, `UPDATE acc SET bal = 300 WHERE id = 1`)
	// Snapshot stays frozen at 175!
	if v := mustTxExec(t, rrTx, `SELECT bal FROM acc WHERE id = 1`).Rows[0][0].AsInt(); v != 175 {
		t.Fatalf("REPEATABLE READ snapshot must stay frozen at 175, got %d", v)
	}
	// Updating the concurrently-modified row MUST fail under Snapshot Isolation!
	if _, err := rrTx.Exec(`UPDATE acc SET bal = 999 WHERE id = 1`); err == nil {
		t.Fatalf("expected write-write conflict under REPEATABLE READ")
	}
	_ = rrTx.Rollback()

	// --- C. SERIALIZABLE: prevents classic write-skew anomaly while allowing disjoint PK commits ---
	mustExec(t, db, `
		CREATE TABLE doctors (id INT PRIMARY KEY, name TEXT, on_call BOOLEAN NOT NULL);
		INSERT INTO doctors VALUES (1, 'Alice', true), (2, 'Bob', true);
	`)
	s1, err := db.BeginTx(context.Background(), sandb.TxOptions{Isolation: sandb.LevelSerializable})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := db.BeginTx(context.Background(), sandb.TxOptions{Isolation: sandb.LevelSerializable})
	if err != nil {
		t.Fatal(err)
	}
	if got := mustTxExec(t, s1, `SHOW TRANSACTION ISOLATION LEVEL`).Rows[0][0].AsText(); got != "serializable" {
		t.Fatalf("want 'serializable', got %q", got)
	}
	// Both check invariant: at least 2 doctors currently on call -> safe to go off call
	c1 := mustTxExec(t, s1, `SELECT COUNT(*) FROM doctors WHERE on_call = true`).Rows[0][0].AsInt()
	c2 := mustTxExec(t, s2, `SELECT COUNT(*) FROM doctors WHERE on_call = true`).Rows[0][0].AsInt()
	if c1 != 2 || c2 != 2 {
		t.Fatalf("expected both serializable txs to see 2 on-call doctors, got %d and %d", c1, c2)
	}
	// Each updates a DIFFERENT row (Alice vs Bob) — Snapshot Isolation would allow write skew, SERIALIZABLE MUST NOT!
	mustTxExec(t, s1, `UPDATE doctors SET on_call = false WHERE id = 1`)
	mustTxExec(t, s2, `UPDATE doctors SET on_call = false WHERE id = 2`)
	if err := s1.Commit(); err != nil {
		t.Fatalf("first SERIALIZABLE commit should succeed: %v", err)
	}
	if err := s2.Commit(); !errors.Is(err, sandb.ErrSerializationFailure) {
		t.Fatalf("second SERIALIZABLE commit MUST fail with ErrSerializationFailure (write-skew), got: %v", err)
	}
	// Invariant preserved: exactly 1 doctor remains on call!
	if left := mustExec(t, db, `SELECT COUNT(*) FROM doctors WHERE on_call = true`).Rows[0][0].AsInt(); left != 1 {
		t.Fatalf("write-skew invariant violated: %d doctors on call (want 1)", left)
	}

	// Disjoint PK point reads + updates under SERIALIZABLE MUST BOTH COMMIT!
	p1, err := db.BeginTx(context.Background(), sandb.TxOptions{Isolation: sandb.LevelSerializable})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := db.BeginTx(context.Background(), sandb.TxOptions{Isolation: sandb.LevelSerializable})
	if err != nil {
		t.Fatal(err)
	}
	_ = mustTxExec(t, p1, `SELECT bal FROM acc WHERE id = 1`)
	_ = mustTxExec(t, p2, `SELECT bal FROM acc WHERE id = 2`)
	mustTxExec(t, p1, `UPDATE acc SET bal = 301 WHERE id = 1`)
	mustTxExec(t, p2, `UPDATE acc SET bal = 202 WHERE id = 2`)
	if err := p1.Commit(); err != nil {
		t.Fatalf("disjoint PK serializable p1 failed: %v", err)
	}
	if err := p2.Commit(); err != nil {
		t.Fatalf("disjoint PK serializable p2 should succeed without false conflict: %v", err)
	}

	// --- D. Concurrent SERIALIZABLE write-skew hammer under -race ---
	mustExec(t, db, `UPDATE doctors SET on_call = true`)
	var wg sync.WaitGroup
	var succeeded atomic.Int64
	var aborts atomic.Int64
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			docID := int64((gid % 2) + 1)
			for i := 0; i < 20; i++ {
				tx, err := db.BeginTx(context.Background(), sandb.TxOptions{Isolation: sandb.LevelSerializable})
				if err != nil {
					t.Errorf("BeginTx failed: %v", err)
					return
				}
				res, err := tx.Query(`SELECT COUNT(*) FROM doctors WHERE on_call = true`)
				if err != nil {
					_ = tx.Rollback()
					continue
				}
				onCall := res.Rows[0][0].AsInt()
				if onCall >= 2 {
					if _, err := tx.Exec(`UPDATE doctors SET on_call = false WHERE id = $1`, docID); err != nil {
						_ = tx.Rollback()
						aborts.Add(1)
						continue
					}
				} else {
					if _, err := tx.Exec(`UPDATE doctors SET on_call = true WHERE id = $1`, docID); err != nil {
						_ = tx.Rollback()
						aborts.Add(1)
						continue
					}
				}
				if err := tx.Commit(); err != nil {
					aborts.Add(1)
					continue
				}
				succeeded.Add(1)
			}
		}(g)
	}
	wg.Wait()
	if left := mustExec(t, db, `SELECT COUNT(*) FROM doctors WHERE on_call = true`).Rows[0][0].AsInt(); left < 1 {
		t.Fatalf("concurrent SERIALIZABLE invariant violated: on_call=%d (want >= 1)", left)
	}
	if succeeded.Load() == 0 {
		t.Fatalf("expected concurrent SERIALIZABLE commits > 0")
	}
}

func TestDatabaseSQLDriverTransactionsAndCrashRecovery(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "tx_driver.sdb")

	// 1. Standard Go database/sql BeginTx with ReadOnly, LevelReadCommitted, LevelSerializable
	sqldb, err := stdsql.Open("sandb", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sqldb.Exec(`CREATE TABLE kv (k INT PRIMARY KEY, v TEXT)`); err != nil {
		t.Fatal(err)
	}

	// ReadOnly via database/sql
	roTx, err := sqldb.BeginTx(context.Background(), &stdsql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := roTx.Exec(`INSERT INTO kv VALUES (1, 'fail')`); err == nil {
		t.Fatalf("expected database/sql ReadOnly tx to reject INSERT")
	}
	_ = roTx.Rollback()

	// Serializable with SQL savepoint via database/sql
	tx, err := sqldb.BeginTx(context.Background(), &stdsql.TxOptions{Isolation: stdsql.LevelSerializable})
	if err != nil {
		t.Fatal(err)
	}
	var iso string
	if err := tx.QueryRow(`SHOW TRANSACTION ISOLATION LEVEL`).Scan(&iso); err != nil {
		t.Fatal(err)
	}
	if iso != "serializable" {
		t.Fatalf("database/sql LevelSerializable mismatch: got %q", iso)
	}
	if _, err := tx.Exec(`INSERT INTO kv VALUES (1, 'keep')`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`SAVEPOINT sp1`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO kv VALUES (2, 'discard')`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`ROLLBACK TO SAVEPOINT sp1`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Rolled-back transaction must never survive reopen
	abTx, err := sqldb.BeginTx(context.Background(), &stdsql.TxOptions{Isolation: stdsql.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := abTx.Exec(`INSERT INTO kv VALUES (3, 'aborted')`); err != nil {
		t.Fatal(err)
	}
	if err := abTx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := sqldb.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen via sandb.Open and verify durability + WAL crash recovery!
	db2, err := sandb.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	r := mustExec(t, db2, `SELECT k, v FROM kv ORDER BY k`).Rows
	if len(r) != 1 || r[0][0].AsInt() != 1 || r[0][1].AsText() != "keep" {
		t.Fatalf("reopened kv mismatch: %v", r)
	}

	// Simulate WAL crash recovery with savepoint commit + rolled-back tx after CHECKPOINT
	mustExec(t, db2, `CHECKPOINT`)
	mustExec(t, db2, `
		BEGIN;
		INSERT INTO kv VALUES (10, 'wal_keep');
		SAVEPOINT s1;
		INSERT INTO kv VALUES (11, 'wal_discard');
		ROLLBACK TO s1;
		COMMIT;
		BEGIN;
		INSERT INTO kv VALUES (12, 'wal_abort');
		ROLLBACK;
	`)
	crashPath := filepath.Join(dir, "tx_crash.sdb")
	copyFile(t, dbPath, crashPath)
	copyFile(t, dbPath+".wal", crashPath+".wal")
	_ = db2.Close()

	rec, err := sandb.Open(crashPath)
	if err != nil {
		t.Fatalf("WAL recovery failed: %v", err)
	}
	defer rec.Close()
	rRec := mustExec(t, rec, `SELECT k, v FROM kv ORDER BY k`).Rows
	if len(rRec) != 2 || rRec[0][0].AsInt() != 1 || rRec[1][0].AsInt() != 10 || rRec[1][1].AsText() != "wal_keep" {
		t.Fatalf("WAL recovered kv mismatch: %v", rRec)
	}
}

func mustSessExec(t *testing.T, s *sandb.Session, q string, args ...any) *sandb.Result {
	t.Helper()
	res, err := s.Exec(q, args...)
	if err != nil {
		t.Fatalf("session exec %q failed: %v", q, err)
	}
	return res
}
