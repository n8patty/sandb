package sandb_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"

	"sandb/internal/types"
	"sandb/pkg/sandb"
)

// =============================================================================
// 1. SAVEPOINT + DML + UNIQUE + FK + STATEMENT-ROLLBACK STATE MACHINE ORACLE
// =============================================================================

func TestStressSavepointStateMachineOracle(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sp_oracle.sdb")
	db, err := sandb.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	mustExec(t, db, `
		CREATE TABLE dept (
			id INT PRIMARY KEY,
			code TEXT UNIQUE
		);
		CREATE TABLE emp_sp (
			id INT PRIMARY KEY,
			dept_id INT REFERENCES dept(id) ON UPDATE CASCADE ON DELETE CASCADE,
			email TEXT UNIQUE,
			salary INT NOT NULL CHECK (salary >= 0),
			grp INT NOT NULL
		);
		CREATE INDEX idx_emp_sp_grp ON emp_sp (grp, id DESC);
		INSERT INTO dept VALUES (1, 'ENG'), (2, 'OPS'), (3, 'SEC');
	`)

	type empRow struct {
		id     int64
		deptID int64
		email  *string
		salary int64
		grp    int64
	}
	cloneEmpMap := func(m map[int64]empRow) map[int64]empRow {
		cp := make(map[int64]empRow, len(m))
		for k, v := range m {
			if v.email != nil {
				s := *v.email
				v.email = &s
			}
			cp[k] = v
		}
		return cp
	}
	hasEmail := func(m map[int64]empRow, email string, ignoreID int64) bool {
		for id, r := range m {
			if id != ignoreID && r.email != nil && *r.email == email {
				return true
			}
		}
		return false
	}

	committed := make(map[int64]empRow)
	rng := rand.New(rand.NewSource(20261215))

	verifyState := func(q interface {
		Query(string, ...any) (*sandb.Result, error)
	}, expected map[int64]empRow, label string) {
		t.Helper()
		var ids []int64
		for id := range expected {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

		// 1. Primary ASC scan
		resAsc, err := q.Query(`SELECT id, dept_id, email, salary, grp FROM emp_sp ORDER BY id ASC`)
		if err != nil {
			t.Fatalf("%s primary ASC failed: %v", label, err)
		}
		if len(resAsc.Rows) != len(ids) {
			t.Fatalf("%s count mismatch: got %d want %d", label, len(resAsc.Rows), len(ids))
		}
		for i, id := range ids {
			got := resAsc.Rows[i]
			exp := expected[id]
			if got[0].AsInt() != exp.id || got[1].AsInt() != exp.deptID || got[3].AsInt() != exp.salary || got[4].AsInt() != exp.grp {
				t.Fatalf("%s row id=%d mismatch: got=%v want=%+v", label, id, got, exp)
			}
			if (exp.email == nil) != got[2].IsNull() || (exp.email != nil && got[2].AsText() != *exp.email) {
				t.Fatalf("%s email mismatch for id=%d: got=%v want=%v", label, id, got[2], exp.email)
			}
		}

		// 2. Primary DESC scan
		resDesc, err := q.Query(`SELECT id FROM emp_sp ORDER BY id DESC`)
		if err != nil {
			t.Fatalf("%s primary DESC failed: %v", label, err)
		}
		if len(resDesc.Rows) != len(ids) {
			t.Fatalf("%s DESC count mismatch: got %d want %d", label, len(resDesc.Rows), len(ids))
		}
		for i, id := range ids {
			if resDesc.Rows[len(ids)-1-i][0].AsInt() != id {
				t.Fatalf("%s DESC order mismatch at %d", label, i)
			}
		}

		// 3. Secondary composite index scan across all groups
		totalIdx := 0
		for g := int64(0); g < 5; g++ {
			rg, err := q.Query(`SELECT id FROM emp_sp WHERE grp = $1 ORDER BY id DESC`, g)
			if err != nil {
				t.Fatalf("%s index scan grp=%d failed: %v", label, g, err)
			}
			var wantIDs []int64
			for _, id := range ids {
				if expected[id].grp == g {
					wantIDs = append(wantIDs, id)
				}
			}
			sort.Slice(wantIDs, func(i, j int) bool { return wantIDs[i] > wantIDs[j] })
			if len(rg.Rows) != len(wantIDs) {
				t.Fatalf("%s index grp=%d count mismatch: got=%v want=%v", label, g, rg.Rows, wantIDs)
			}
			for i, wid := range wantIDs {
				if rg.Rows[i][0].AsInt() != wid {
					t.Fatalf("%s index grp=%d row %d mismatch: got=%d want=%d", label, g, i, rg.Rows[i][0].AsInt(), wid)
				}
			}
			totalIdx += len(rg.Rows)
		}
		if totalIdx != len(ids) {
			t.Fatalf("%s secondary index total %d != %d", label, totalIdx, len(ids))
		}

		// 4. UNIQUE email index point lookups
		for _, id := range ids {
			exp := expected[id]
			if exp.email == nil {
				continue
			}
			ru, err := q.Query(`SELECT id FROM emp_sp WHERE email = $1`, *exp.email)
			if err != nil {
				t.Fatalf("%s unique lookup failed: %v", label, err)
			}
			if len(ru.Rows) != 1 || ru.Rows[0][0].AsInt() != id {
				t.Fatalf("%s unique lookup email=%s mismatch: got=%v want id=%d", label, *exp.email, ru.Rows, id)
			}
		}
	}

	// Deterministic UNIQUE recycle torture sequence with nested savepoints first!
	mustExec(t, db, `INSERT INTO emp_sp VALUES (1, 1, 'reuse@ex.com', 100, 0)`)
	em0 := "reuse@ex.com"
	committed[1] = empRow{id: 1, deptID: 1, email: &em0, salary: 100, grp: 0}

	{
		sess := db.NewSession()
		mustSessExec(t, sess, `BEGIN`)
		mustSessExec(t, sess, `SAVEPOINT s1`)
		mustSessExec(t, sess, `DELETE FROM emp_sp WHERE id = 1`)
		mustSessExec(t, sess, `INSERT INTO emp_sp VALUES (2, 1, 'reuse@ex.com', 200, 1)`)
		mustSessExec(t, sess, `SAVEPOINT s2`)
		mustSessExec(t, sess, `DELETE FROM emp_sp WHERE id = 2`)
		mustSessExec(t, sess, `INSERT INTO emp_sp VALUES (3, 1, 'reuse@ex.com', 300, 2)`)
		mustSessExec(t, sess, `ROLLBACK TO s2`)
		// id=2 owns 'reuse@ex.com' again -> inserting id=4 with same email MUST fail!
		if _, err := sess.Exec(`INSERT INTO emp_sp VALUES (4, 1, 'reuse@ex.com', 400, 3)`); err == nil {
			t.Fatalf("expected UNIQUE violation after ROLLBACK TO s2")
		}
		mustSessExec(t, sess, `ROLLBACK TO s1`)
		// Committed id=1 owns 'reuse@ex.com' again -> inserting id=4 with same email MUST fail!
		if _, err := sess.Exec(`INSERT INTO emp_sp VALUES (4, 1, 'reuse@ex.com', 400, 3)`); err == nil {
			t.Fatalf("expected UNIQUE violation after ROLLBACK TO s1")
		}
		mustSessExec(t, sess, `DELETE FROM emp_sp WHERE id = 1`)
		mustSessExec(t, sess, `INSERT INTO emp_sp VALUES (4, 1, 'reuse@ex.com', 400, 3)`)
		mustSessExec(t, sess, `COMMIT`)
		sess.Close()
		delete(committed, 1)
		em4 := "reuse@ex.com"
		committed[4] = empRow{id: 4, deptID: 1, email: &em4, salary: 400, grp: 3}
		verifyState(db, committed, "unique-recycle-torture")
	}

	// Randomized 80-transaction savepoint + DML + error-recovery state machine!
	type spFrame struct {
		name  string
		state map[int64]empRow
	}
	spNames := []string{"sp_a", "sp_b", "sp_c"} // deliberate collisions to exercise shadowed savepoints!

	for txNum := 0; txNum < 80; txNum++ {
		sess := db.NewSession()
		iso := "REPEATABLE READ"
		switch txNum % 3 {
		case 1:
			iso = "READ COMMITTED"
		case 2:
			iso = "SERIALIZABLE"
		}
		mustSessExec(t, sess, `START TRANSACTION ISOLATION LEVEL `+iso)

		cur := cloneEmpMap(committed)
		var stack []spFrame

		nOps := 6 + rng.Intn(10)
		for step := 0; step < nOps; step++ {
			op := rng.Intn(100)
			switch {
			case op < 25: // INSERT (some intentionally conflicting on PK, UNIQUE, CHECK, or FK)
				id := int64(1 + rng.Intn(25))
				deptID := int64(1 + rng.Intn(4)) // 4 triggers FK error!
				sal := int64(rng.Intn(500) - 50) // <0 triggers CHECK error!
				grp := int64(rng.Intn(5))
				var email *string
				var emailArg any
				if rng.Intn(4) != 0 {
					e := fmt.Sprintf("u%d@ex.com", rng.Intn(18))
					email = &e
					emailArg = e
				}
				_, err := sess.Exec(`INSERT INTO emp_sp VALUES ($1, $2, $3, $4, $5)`, id, deptID, emailArg, sal, grp)
				_, pkExists := cur[id]
				dupEmail := email != nil && hasEmail(cur, *email, -1)
				badDept := deptID > 3
				badCheck := sal < 0
				wantErr := pkExists || dupEmail || badDept || badCheck
				if wantErr && err == nil {
					t.Fatalf("tx=%d step=%d INSERT id=%d dept=%d email=%v sal=%d expected error", txNum, step, id, deptID, emailArg, sal)
				}
				if !wantErr && err != nil {
					t.Fatalf("tx=%d step=%d INSERT unexpected error: %v", txNum, step, err)
				}
				if !wantErr {
					cur[id] = empRow{id: id, deptID: deptID, email: email, salary: sal, grp: grp}
				}

			case op < 45: // UPDATE single row (possibly changing UNIQUE email, grp, salary, or violating CHECK/UNIQUE)
				id := int64(1 + rng.Intn(25))
				sal := int64(rng.Intn(500) - 40)
				grp := int64(rng.Intn(5))
				var email *string
				var emailArg any
				if rng.Intn(4) != 0 {
					e := fmt.Sprintf("u%d@ex.com", rng.Intn(18))
					email = &e
					emailArg = e
				}
				_, err := sess.Exec(`UPDATE emp_sp SET email = $1, salary = $2, grp = $3 WHERE id = $4`, emailArg, sal, grp, id)
				old, exists := cur[id]
				if !exists {
					if err != nil {
						t.Fatalf("tx=%d step=%d UPDATE missing id=%d unexpected err: %v", txNum, step, id, err)
					}
					continue
				}
				dupEmail := email != nil && hasEmail(cur, *email, id)
				badCheck := sal < 0
				wantErr := dupEmail || badCheck
				if wantErr && err == nil {
					t.Fatalf("tx=%d step=%d UPDATE id=%d expected error", txNum, step, id)
				}
				if !wantErr && err != nil {
					t.Fatalf("tx=%d step=%d UPDATE unexpected error: %v", txNum, step, err)
				}
				if !wantErr {
					old.email = email
					old.salary = sal
					old.grp = grp
					cur[id] = old
				}

			case op < 58: // DELETE single row
				id := int64(1 + rng.Intn(25))
				if _, err := sess.Exec(`DELETE FROM emp_sp WHERE id = $1`, id); err != nil {
					t.Fatalf("tx=%d step=%d DELETE err: %v", txNum, step, err)
				}
				delete(cur, id)

			case op < 75: // SAVEPOINT
				sp := spNames[rng.Intn(len(spNames))]
				mustSessExec(t, sess, `SAVEPOINT `+sp)
				stack = append(stack, spFrame{name: sp, state: cloneEmpMap(cur)})

			case op < 90 && len(stack) > 0: // ROLLBACK TO SAVEPOINT
				idx := rng.Intn(len(stack))
				sp := stack[idx].name
				// SQL targets the MOST RECENT savepoint with that name!
				target := len(stack) - 1
				for target >= 0 && stack[target].name != sp {
					target--
				}
				mustSessExec(t, sess, `ROLLBACK TO SAVEPOINT `+sp)
				cur = cloneEmpMap(stack[target].state)
				stack = stack[:target+1]

			case len(stack) > 0: // RELEASE SAVEPOINT
				idx := rng.Intn(len(stack))
				sp := stack[idx].name
				target := len(stack) - 1
				for target >= 0 && stack[target].name != sp {
					target--
				}
				mustSessExec(t, sess, `RELEASE SAVEPOINT `+sp)
				stack = stack[:target]
			}

			// Verify inside-transaction read-your-own-writes matches oracle!
			verifyState(sess, cur, fmt.Sprintf("tx=%d/step=%d/in-tx", txNum, step))
		}

		// Commit 70%, Rollback 30%
		if rng.Intn(10) < 7 {
			mustSessExec(t, sess, `COMMIT`)
			committed = cur
		} else {
			mustSessExec(t, sess, `ROLLBACK`)
		}
		sess.Close()

		verifyState(db, committed, fmt.Sprintf("tx=%d/post-tx", txNum))

		if txNum%20 == 19 {
			if _, err := db.Vacuum(); err != nil {
				t.Fatalf("VACUUM failed at tx=%d: %v", txNum, err)
			}
			verifyState(db, committed, fmt.Sprintf("tx=%d/post-vacuum", txNum))
		}
		if txNum == 40 {
			if err := db.Checkpoint(); err != nil {
				t.Fatalf("CHECKPOINT failed: %v", err)
			}
		}
	}

	// Simulate WAL crash recovery + clean reopen!
	crashPath := filepath.Join(dir, "sp_crash.sdb")
	copyFile(t, dbPath, crashPath)
	copyFile(t, dbPath+".wal", crashPath+".wal")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := sandb.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	verifyState(reopened, committed, "clean-reopen")
	_ = reopened.Close()

	recovered, err := sandb.Open(crashPath)
	if err != nil {
		t.Fatalf("crash recovery failed: %v", err)
	}
	defer recovered.Close()
	verifyState(recovered, committed, "wal-crash-recovery")
}

// =============================================================================
// 2. CUSTOM FUNCTIONS ADVERSARIAL STRESS (VOLATILE, CHECK+TX, TVF JOINS,
//    SCHEMA EVOLUTION, SERIALIZABLE VIA FUNCTIONS, ERROR RECOVERY)
// =============================================================================

func TestStressCustomFunctionsAdversarial(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// --- A. VOLATILE Go function in WHERE on indexed PK column! ---
	// A VOLATILE function returning sequential values (1, 2, 3, ...) MUST NOT be evaluated
	// twice (once for PKLookup key and a second time in residual Filter!), which would drop row 1!
	mustExec(t, db, `CREATE TABLE seq_t (id INT PRIMARY KEY, v TEXT); INSERT INTO seq_t VALUES (1, 'one'), (2, 'two'), (3, 'three');`)
	var callCount atomic.Int64
	if err := db.RegisterFunction("next_seq", 0, func(ctx context.Context, args []sandb.Value) (sandb.Value, error) {
		return sandb.IntValue(callCount.Add(1)), nil
	}); err != nil {
		t.Fatal(err)
	}
	// On a 3-row table (1, 2, 3), evaluating `id = next_seq()` ONCE per row in scan order:
	// row 1: next_seq()=1 -> 1=1 TRUE!
	// row 2: next_seq()=2 -> 2=2 TRUE!
	// row 3: next_seq()=3 -> 3=3 TRUE!
	// If PKLookup pushed `id = next_seq()` into an index lookup AND re-checked Filter:
	// lookup calls next_seq()=1, fetches row 1, filter calls next_seq()=2 -> 1=2 FALSE -> 0 rows!
	rVol := mustExec(t, db, `SELECT id FROM seq_t WHERE id = next_seq()`).Rows
	if len(rVol) != 3 {
		t.Fatalf("VOLATILE function in indexed WHERE was mis-optimized (double-evaluated): got %v (calls=%d), want 3 rows", rVol, callCount.Load())
	}

	// --- B. CHECK constraint calling a query-backed SQL function inside an active transaction! ---
	// The CHECK function MUST see the transaction's own uncommitted rows!
	mustExec(t, db, `
		CREATE TABLE allowed_tags (tag TEXT PRIMARY KEY);
		CREATE FUNCTION tag_is_allowed(p_tag TEXT) RETURNS BOOLEAN
		AS $$ SELECT EXISTS (SELECT 1 FROM allowed_tags WHERE tag = p_tag) $$
		LANGUAGE SQL;

		CREATE TABLE tagged_items (
			id INT PRIMARY KEY,
			tag TEXT NOT NULL CHECK (tag_is_allowed(tag))
		);
	`)
	txChk, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	// Insert 'gold' into allowed_tags INSIDE txChk (uncommitted!), then insert tagged_item('gold')!
	if _, err := txChk.Exec(`INSERT INTO allowed_tags VALUES ('gold')`); err != nil {
		t.Fatal(err)
	}
	if _, err := txChk.Exec(`INSERT INTO tagged_items VALUES (1, 'gold')`); err != nil {
		t.Fatalf("CHECK constraint calling SQL function failed to see tx's own uncommitted row: %v", err)
	}
	if _, err := txChk.Exec(`INSERT INTO tagged_items VALUES (2, 'unlisted')`); err == nil {
		t.Fatalf("CHECK constraint calling SQL function should reject unlisted tag")
	}
	if err := txChk.Commit(); err != nil {
		t.Fatal(err)
	}

	// --- C. SERIALIZABLE write-skew detected THROUGH both scalar & table-valued SQL functions! ---
	mustExec(t, db, `
		CREATE TABLE shift_staff (id INT PRIMARY KEY, name TEXT, active BOOLEAN NOT NULL);
		INSERT INTO shift_staff VALUES (1, 'A', true), (2, 'B', true);

		CREATE FUNCTION active_staff_count() RETURNS INT
		AS $$ SELECT COUNT(*) FROM shift_staff WHERE active = true $$
		LANGUAGE SQL;

		CREATE FUNCTION active_staff_rows() RETURNS TABLE (id INT, name TEXT)
		AS $$ SELECT id, name FROM shift_staff WHERE active = true $$
		LANGUAGE SQL;
	`)
	// Test via scalar SQL function
	st1, _ := db.BeginTx(context.Background(), sandb.TxOptions{Isolation: sandb.LevelSerializable})
	st2, _ := db.BeginTx(context.Background(), sandb.TxOptions{Isolation: sandb.LevelSerializable})
	if mustTxExec(t, st1, `SELECT active_staff_count()`).Rows[0][0].AsInt() != 2 {
		t.Fatalf("st1 active_staff_count != 2")
	}
	if mustTxExec(t, st2, `SELECT active_staff_count()`).Rows[0][0].AsInt() != 2 {
		t.Fatalf("st2 active_staff_count != 2")
	}
	mustTxExec(t, st1, `UPDATE shift_staff SET active = false WHERE id = 1`)
	mustTxExec(t, st2, `UPDATE shift_staff SET active = false WHERE id = 2`)
	if err := st1.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := st2.Commit(); !errors.Is(err, sandb.ErrSerializationFailure) {
		t.Fatalf("SERIALIZABLE write-skew via scalar SQL function MUST fail, got: %v", err)
	}

	// Reset and test via table-valued SQL function (RETURNS TABLE)
	mustExec(t, db, `UPDATE shift_staff SET active = true`)
	tt1, _ := db.BeginTx(context.Background(), sandb.TxOptions{Isolation: sandb.LevelSerializable})
	tt2, _ := db.BeginTx(context.Background(), sandb.TxOptions{Isolation: sandb.LevelSerializable})
	if len(mustTxExec(t, tt1, `SELECT * FROM active_staff_rows()`).Rows) != 2 {
		t.Fatalf("tt1 active_staff_rows != 2")
	}
	if len(mustTxExec(t, tt2, `SELECT * FROM active_staff_rows()`).Rows) != 2 {
		t.Fatalf("tt2 active_staff_rows != 2")
	}
	mustTxExec(t, tt1, `UPDATE shift_staff SET active = false WHERE id = 1`)
	mustTxExec(t, tt2, `UPDATE shift_staff SET active = false WHERE id = 2`)
	if err := tt1.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := tt2.Commit(); !errors.Is(err, sandb.ErrSerializationFailure) {
		t.Fatalf("SERIALIZABLE write-skew via TVF MUST fail, got: %v", err)
	}

	// --- D. Table-valued functions in LEFT/RIGHT/FULL/USING joins, CTEs, derived tables, UNION, INSERT...SELECT ---
	mustExec(t, db, `
		CREATE TABLE regions (id INT PRIMARY KEY, rname TEXT);
		INSERT INTO regions VALUES (1, 'East'), (2, 'West'), (3, 'North');

		CREATE TABLE nodes (id INT PRIMARY KEY, region_id INT, tier INT, label TEXT);
		INSERT INTO nodes VALUES (10, 1, 1, 'e1'), (11, 1, 2, 'e2'), (12, 2, 1, 'w1'), (13, 99, 1, 'orphan');

		CREATE FUNCTION nodes_by_tier(p_tier INT)
		RETURNS TABLE (id INT, region_id INT, label TEXT)
		AS $$ SELECT id, region_id, label FROM nodes WHERE tier = p_tier $$
		LANGUAGE SQL;
	`)

	// LEFT JOIN with TVF
	rLeft := mustExec(t, db, `
		SELECT r.id, n.label
		FROM regions r
		LEFT JOIN nodes_by_tier(1) n ON n.region_id = r.id
		ORDER BY r.id, n.label
	`).Rows
	assertSameOrdered(t, "LEFT JOIN TVF", rLeft, []sandb.Row{
		{types.IntValue(1), types.TextValue("e1")},
		{types.IntValue(2), types.TextValue("w1")},
		{types.IntValue(3), types.NullValue()},
	})

	// FULL OUTER JOIN with TVF
	rFull := mustExec(t, db, `
		SELECT r.id, n.label
		FROM regions r
		FULL OUTER JOIN nodes_by_tier(1) n ON n.region_id = r.id
	`).Rows
	assertSameMultiset(t, "FULL OUTER JOIN TVF", rFull, []sandb.Row{
		{types.IntValue(1), types.TextValue("e1")},
		{types.IntValue(2), types.TextValue("w1")},
		{types.IntValue(3), types.NullValue()},
		{types.NullValue(), types.TextValue("orphan")},
	})

	// RIGHT JOIN & JOIN ... USING with TVF
	rRight := mustExec(t, db, `
		SELECT r.id, n.label
		FROM regions r
		RIGHT JOIN nodes_by_tier(1) n ON n.region_id = r.id
	`).Rows
	assertSameMultiset(t, "RIGHT JOIN TVF", rRight, []sandb.Row{
		{types.IntValue(1), types.TextValue("e1")},
		{types.IntValue(2), types.TextValue("w1")},
		{types.NullValue(), types.TextValue("orphan")},
	})

	// CTE + UNION ALL + TVF + INSERT INTO ... WITH ... SELECT
	mustExec(t, db, `CREATE TABLE tvf_sink (id INT PRIMARY KEY, label TEXT)`)
	mustExec(t, db, `
		INSERT INTO tvf_sink
		WITH all_nodes AS (
			SELECT id, label FROM nodes_by_tier(1)
			UNION ALL
			SELECT id, label FROM nodes_by_tier(2)
		)
		SELECT id, label FROM all_nodes WHERE id <= 12
	`)
	rSink := mustExec(t, db, `SELECT id, label FROM tvf_sink ORDER BY id`).Rows
	if len(rSink) != 3 || rSink[0][0].AsInt() != 10 || rSink[1][0].AsInt() != 11 || rSink[2][0].AsInt() != 12 {
		t.Fatalf("CTE+UNION+TVF INSERT..SELECT mismatch: %v", rSink)
	}

	// --- E. Schema evolution invalidating cached SQL function + PreparedStmt ---
	mustExec(t, db, `
		CREATE TABLE ev_t (id INT PRIMARY KEY, keep_c INT, drop_c INT);
		INSERT INTO ev_t VALUES (1, 10, 99);
		CREATE FUNCTION get_drop_c(p_id INT) RETURNS INT AS $$ SELECT drop_c FROM ev_t WHERE id = p_id $$ LANGUAGE SQL;
	`)
	ps, err := db.Prepare(`SELECT get_drop_c($1)`)
	if err != nil {
		t.Fatal(err)
	}
	if v := mustStmtExec(t, ps, 1).Rows[0][0].AsInt(); v != 99 {
		t.Fatalf("want 99, got %d", v)
	}
	mustExec(t, db, `ALTER TABLE ev_t DROP COLUMN drop_c`)
	if _, err := ps.Query(1); err == nil {
		t.Fatalf("expected error calling function referencing dropped column after DROP COLUMN")
	}
	// Replace function to use keep_c -> PreparedStmt transparently picks up new definition!
	mustExec(t, db, `CREATE OR REPLACE FUNCTION get_drop_c(p_id INT) RETURNS INT AS $$ SELECT keep_c FROM ev_t WHERE id = p_id $$ LANGUAGE SQL`)
	if v := mustStmtExec(t, ps, 1).Rows[0][0].AsInt(); v != 10 {
		t.Fatalf("expected PreparedStmt to see replaced function returning 10, got %d", v)
	}

	// --- F. Runtime error inside custom SQL function mid-transaction preserves prior writes & savepoints! ---
	mustExec(t, db, `CREATE FUNCTION fail_on_zero(x INT) RETURNS INT RETURN 100 / x`)
	txErr, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	mustTxExec(t, txErr, `INSERT INTO tvf_sink VALUES (100, 'before_err')`)
	if err := txErr.Savepoint("safe"); err != nil {
		t.Fatal(err)
	}
	// Failing UPDATE (div by zero inside custom function) MUST roll back only that statement!
	if _, err := txErr.Exec(`UPDATE tvf_sink SET label = 'bad' WHERE id = fail_on_zero(0)`); err == nil {
		t.Fatalf("expected division by zero error inside custom SQL function")
	}
	// Earlier insert MUST still be intact!
	if got := mustTxExec(t, txErr, `SELECT label FROM tvf_sink WHERE id = 100`).Rows[0][0].AsText(); got != "before_err" {
		t.Fatalf("statement error inside function corrupted earlier tx write: got %q", got)
	}
	if err := txErr.Commit(); err != nil {
		t.Fatal(err)
	}
}

// =============================================================================
// 3. MIXED-ISOLATION CONCURRENCY HAMMER (RC + RR + SERIALIZABLE + RO + TVF + VACUUM)
// =============================================================================

func TestStressMixedIsolationConcurrencyHammer(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	const numAccounts = 30
	const initBal = int64(1000)
	const wantTotal = numAccounts * initBal

	mustExec(t, db, `
		CREATE TABLE bank (
			id INT PRIMARY KEY,
			bucket INT NOT NULL,
			bal INT NOT NULL CHECK (bal >= 0)
		);
		CREATE INDEX idx_bank_bucket ON bank (bucket, bal);
		CREATE FUNCTION total_bank_balance() RETURNS INT
		AS $$ SELECT SUM(bal) FROM bank $$
		LANGUAGE SQL;

		CREATE FUNCTION bucket_accounts(p_b INT)
		RETURNS TABLE (id INT, bal INT)
		AS $$ SELECT id, bal FROM bank WHERE bucket = p_b $$
		LANGUAGE SQL;

		CREATE TABLE guard_pair (id INT PRIMARY KEY, on_duty BOOLEAN NOT NULL);
		INSERT INTO guard_pair VALUES (1, true), (2, true);
	`)
	for i := 1; i <= numAccounts; i++ {
		mustExec(t, db, `INSERT INTO bank VALUES ($1, $2, $3)`, i, i%5, initBal)
	}

	stopCh := make(chan struct{})
	var wg sync.WaitGroup
	var errMu sync.Mutex
	var firstErr error
	recordErr := func(e error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = e
		}
		errMu.Unlock()
	}

	var rcCommits, rrCommits, serCommits, audits atomic.Int64

	// 1. Transfer writers across READ COMMITTED, REPEATABLE READ, and SERIALIZABLE (with random savepoints!)
	transferWorker := func(seed int64, iso sandb.IsolationLevel, counter *atomic.Int64) {
		defer wg.Done()
		r := rand.New(rand.NewSource(seed))
		for i := 0; i < 60; i++ {
			from := int64(1 + r.Intn(numAccounts))
			to := int64(1 + r.Intn(numAccounts))
			if from == to {
				to = (to % numAccounts) + 1
			}
			amt := int64(1 + r.Intn(30))

			tx, err := db.BeginTx(context.Background(), sandb.TxOptions{Isolation: iso})
			if err != nil {
				recordErr(err)
				return
			}
			// Occasionally do a speculative savepoint + rollback before the real transfer!
			if r.Intn(3) == 0 {
				if err := tx.Savepoint("spec"); err == nil {
					_, _ = tx.Exec(`UPDATE bank SET bal = bal + 9999 WHERE id = $1`, from)
					if err := tx.RollbackTo("spec"); err != nil {
						_ = tx.Rollback()
						recordErr(err)
						return
					}
				}
			}
			if _, err := tx.Exec(`UPDATE bank SET bal = bal - $1, bucket = $2 WHERE id = $3`, amt, r.Intn(5), from); err != nil {
				_ = tx.Rollback()
				continue
			}
			if _, err := tx.Exec(`UPDATE bank SET bal = bal + $1, bucket = $2 WHERE id = $3`, amt, r.Intn(5), to); err != nil {
				_ = tx.Rollback()
				continue
			}
			if err := tx.Commit(); err != nil {
				continue
			}
			counter.Add(1)
		}
	}

	for w := 0; w < 3; w++ {
		wg.Add(1)
		go transferWorker(int64(100+w), sandb.LevelReadCommitted, &rcCommits)
		wg.Add(1)
		go transferWorker(int64(200+w), sandb.LevelRepeatableRead, &rrCommits)
		wg.Add(1)
		go transferWorker(int64(300+w), sandb.LevelSerializable, &serCommits)
	}

	// 2. SERIALIZABLE write-skew workers on guard_pair (invariant: COUNT(*) WHERE on_duty >= 1!)
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			id := int64((gid % 2) + 1)
			for i := 0; i < 40; i++ {
				tx, err := db.BeginTx(context.Background(), sandb.TxOptions{Isolation: sandb.LevelSerializable})
				if err != nil {
					recordErr(err)
					return
				}
				res, err := tx.Query(`SELECT COUNT(*) FROM guard_pair WHERE on_duty = true`)
				if err != nil {
					_ = tx.Rollback()
					continue
				}
				if res.Rows[0][0].AsInt() >= 2 {
					if _, err := tx.Exec(`UPDATE guard_pair SET on_duty = false WHERE id = $1`, id); err != nil {
						_ = tx.Rollback()
						continue
					}
				} else {
					if _, err := tx.Exec(`UPDATE guard_pair SET on_duty = true WHERE id = $1`, id); err != nil {
						_ = tx.Rollback()
						continue
					}
				}
				_ = tx.Commit()
			}
		}(g)
	}

	// 3. READ ONLY snapshot auditors (checking conservation via direct scan, custom SQL function, TVF, and guard invariant!)
	var auditWG sync.WaitGroup
	for a := 0; a < 2; a++ {
		auditWG.Add(1)
		go func(aid int) {
			defer auditWG.Done()
			iso := sandb.LevelRepeatableRead
			if aid == 1 {
				iso = sandb.LevelSerializable
			}
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				tx, err := db.BeginTx(context.Background(), sandb.TxOptions{Isolation: iso, ReadOnly: true})
				if err != nil {
					recordErr(err)
					return
				}
				r1, err := tx.Query(`SELECT COUNT(*), SUM(bal) FROM bank`)
				if err != nil {
					_ = tx.Rollback()
					recordErr(err)
					return
				}
				rFn, err := tx.Query(`SELECT total_bank_balance()`)
				if err != nil {
					_ = tx.Rollback()
					recordErr(err)
					return
				}
				var tvfSum int64
				var tvfCnt int
				for b := int64(0); b < 5; b++ {
					rt, err := tx.Query(`SELECT id, bal FROM bucket_accounts($1)`, b)
					if err != nil {
						_ = tx.Rollback()
						recordErr(err)
						return
					}
					for _, row := range rt.Rows {
						tvfCnt++
						tvfSum += row[1].AsInt()
					}
				}
				rGuard, err := tx.Query(`SELECT COUNT(*) FROM guard_pair WHERE on_duty = true`)
				if err != nil {
					_ = tx.Rollback()
					recordErr(err)
					return
				}
				if err := tx.Commit(); err != nil {
					recordErr(err)
					return
				}

				if r1.Rows[0][0].AsInt() != numAccounts || r1.Rows[0][1].AsInt() != wantTotal {
					recordErr(fmt.Errorf("direct snapshot violation: cnt=%d sum=%d want=(%d,%d)",
						r1.Rows[0][0].AsInt(), r1.Rows[0][1].AsInt(), numAccounts, wantTotal))
					return
				}
				if rFn.Rows[0][0].AsInt() != wantTotal {
					recordErr(fmt.Errorf("custom function snapshot violation: sum=%d want=%d", rFn.Rows[0][0].AsInt(), wantTotal))
					return
				}
				if tvfCnt != numAccounts || tvfSum != wantTotal {
					recordErr(fmt.Errorf("TVF+index snapshot violation: cnt=%d sum=%d want=(%d,%d)",
						tvfCnt, tvfSum, numAccounts, wantTotal))
					return
				}
				if rGuard.Rows[0][0].AsInt() < 1 {
					recordErr(fmt.Errorf("guard_pair SERIALIZABLE invariant violated: on_duty=%d", rGuard.Rows[0][0].AsInt()))
					return
				}
				audits.Add(1)
			}
		}(a)
	}

	// 4. Concurrent background VACUUM
	auditWG.Add(1)
	go func() {
		defer auditWG.Done()
		for {
			select {
			case <-stopCh:
				return
			default:
				if _, err := db.Vacuum(); err != nil {
					recordErr(err)
					return
				}
			}
		}
	}()

	wg.Wait()
	close(stopCh)
	auditWG.Wait()

	if firstErr != nil {
		t.Fatalf("mixed-isolation hammer failed: %v", firstErr)
	}

	// Final invariant check
	rFin := mustExec(t, db, `SELECT COUNT(*), SUM(bal), total_bank_balance() FROM bank`).Rows[0]
	if rFin[0].AsInt() != numAccounts || rFin[1].AsInt() != wantTotal || rFin[2].AsInt() != wantTotal {
		t.Fatalf("final conservation violation: %v", rFin)
	}
	if onDuty := mustExec(t, db, `SELECT COUNT(*) FROM guard_pair WHERE on_duty = true`).Rows[0][0].AsInt(); onDuty < 1 {
		t.Fatalf("final guard_pair invariant violated: %d", onDuty)
	}
	t.Logf("Verified RC=%d RR=%d SER=%d concurrent commits across %d snapshot+TVF+function audits with zero violations",
		rcCommits.Load(), rrCommits.Load(), serCommits.Load(), audits.Load())
}

// =============================================================================
// 4. SERIALIZABLE PHANTOM PK & FK ORPHAN PREVENTION
// =============================================================================

func TestStressSerializablePhantomAndFKOrphanPrevention(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mustExec(t, db, `
		CREATE TABLE par (id INT PRIMARY KEY, name TEXT);
		CREATE TABLE chd (id INT PRIMARY KEY, pid INT REFERENCES par(id));
		CREATE TABLE log_t (id INT PRIMARY KEY, msg TEXT);
		INSERT INTO par VALUES (100, 'root');
	`)

	// 1. Missing-PK phantom insert detected under SERIALIZABLE!
	s1, _ := db.BeginTx(context.Background(), sandb.TxOptions{Isolation: sandb.LevelSerializable})
	if len(mustTxExec(t, s1, `SELECT * FROM par WHERE id = 999`).Rows) != 0 {
		t.Fatalf("expected 0 rows for missing PK 999")
	}
	// Concurrent tx inserts PK 999
	mustExec(t, db, `INSERT INTO par VALUES (999, 'phantom')`)
	mustTxExec(t, s1, `INSERT INTO log_t VALUES (1, 'assumed_999_missing')`)
	if err := s1.Commit(); !errors.Is(err, sandb.ErrSerializationFailure) {
		t.Fatalf("expected ErrSerializationFailure on missing-PK phantom insert, got: %v", err)
	}

	// 2. Concurrent FK child insert vs parent delete under SERIALIZABLE MUST NOT leave orphan child!
	tIns, _ := db.BeginTx(context.Background(), sandb.TxOptions{Isolation: sandb.LevelSerializable})
	tDel, _ := db.BeginTx(context.Background(), sandb.TxOptions{Isolation: sandb.LevelSerializable})
	mustTxExec(t, tIns, `INSERT INTO chd VALUES (1, 100)`)
	mustTxExec(t, tDel, `DELETE FROM par WHERE id = 100`)
	errIns := tIns.Commit()
	errDel := tDel.Commit()
	if errIns == nil && errDel == nil {
		t.Fatalf("SERIALIZABLE allowed both child INSERT and parent DELETE (orphan FK anomaly)!")
	}
	// Verify zero orphan rows exist!
	orphans := mustExec(t, db, `SELECT COUNT(*) FROM chd c LEFT JOIN par p ON p.id = c.pid WHERE p.id IS NULL`).Rows[0][0].AsInt()
	if orphans != 0 {
		t.Fatalf("found %d orphan child rows!", orphans)
	}

	// 3. SAVEPOINT + FK ON UPDATE CASCADE & ON DELETE CASCADE + nested ROLLBACK TO!
	mustExec(t, db, `
		CREATE TABLE org_sp (id INT PRIMARY KEY, name TEXT);
		CREATE TABLE mem_sp (id INT PRIMARY KEY, org_id INT REFERENCES org_sp(id) ON UPDATE CASCADE ON DELETE CASCADE, label TEXT);
		CREATE INDEX idx_mem_sp_org ON mem_sp (org_id);
		INSERT INTO org_sp VALUES (1, 'Alpha');
		INSERT INTO mem_sp VALUES (10, 1, 'm1'), (11, 1, 'm2');
	`)
	sess := db.NewSession()
	defer sess.Close()
	mustSessExec(t, sess, `BEGIN`)
	mustSessExec(t, sess, `SAVEPOINT s1`)
	mustSessExec(t, sess, `UPDATE org_sp SET id = 100 WHERE id = 1`)
	if cnt := mustSessExec(t, sess, `SELECT COUNT(*) FROM mem_sp WHERE org_id = 100`).Rows[0][0].AsInt(); cnt != 2 {
		t.Fatalf("expected 2 cascaded members at org_id=100, got %d", cnt)
	}
	mustSessExec(t, sess, `SAVEPOINT s2`)
	mustSessExec(t, sess, `DELETE FROM org_sp WHERE id = 100`)
	if cnt := mustSessExec(t, sess, `SELECT COUNT(*) FROM mem_sp`).Rows[0][0].AsInt(); cnt != 0 {
		t.Fatalf("expected 0 members after cascade DELETE, got %d", cnt)
	}
	mustSessExec(t, sess, `ROLLBACK TO s2`)
	if cnt := mustSessExec(t, sess, `SELECT COUNT(*) FROM mem_sp WHERE org_id = 100`).Rows[0][0].AsInt(); cnt != 2 {
		t.Fatalf("ROLLBACK TO s2 should restore cascaded org_id=100 members, got %d", cnt)
	}
	mustSessExec(t, sess, `ROLLBACK TO s1`)
	if cnt := mustSessExec(t, sess, `SELECT COUNT(*) FROM mem_sp WHERE org_id = 1`).Rows[0][0].AsInt(); cnt != 2 {
		t.Fatalf("ROLLBACK TO s1 should restore original org_id=1 members, got %d", cnt)
	}
	mustSessExec(t, sess, `COMMIT`)

	// 4. READ COMMITTED: own uncommitted write + concurrent committed write visible together!
	mustExec(t, db, `CREATE TABLE rc_vis (id INT PRIMARY KEY, v INT); INSERT INTO rc_vis VALUES (1, 10), (2, 20);`)
	rc, _ := db.BeginTx(context.Background(), sandb.TxOptions{Isolation: sandb.LevelReadCommitted})
	mustTxExec(t, rc, `UPDATE rc_vis SET v = 111 WHERE id = 1`)
	mustExec(t, db, `UPDATE rc_vis SET v = 222 WHERE id = 2`)
	rRC := mustTxExec(t, rc, `SELECT id, v FROM rc_vis ORDER BY id`).Rows
	if len(rRC) != 2 || rRC[0][1].AsInt() != 111 || rRC[1][1].AsInt() != 222 {
		t.Fatalf("READ COMMITTED own-write + concurrent-commit visibility mismatch: %v", rRC)
	}
	if err := rc.Commit(); err != nil {
		t.Fatal(err)
	}

	// 5. VOLATILE Go function in UPDATE WHERE on indexed PK column!
	mustExec(t, db, `CREATE TABLE upd_vol (id INT PRIMARY KEY, hit INT); INSERT INTO upd_vol VALUES (1, 0), (2, 0), (3, 0);`)
	var uSeq atomic.Int64
	if err := db.RegisterFunction("next_upd_seq", 0, func(ctx context.Context, args []sandb.Value) (sandb.Value, error) {
		return sandb.IntValue(uSeq.Add(1)), nil
	}); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `UPDATE upd_vol SET hit = 1 WHERE id = next_upd_seq()`)
	if sum := mustExec(t, db, `SELECT SUM(hit) FROM upd_vol`).Rows[0][0].AsInt(); sum != 3 {
		t.Fatalf("VOLATILE function in UPDATE WHERE PK failed: sum=%d want 3", sum)
	}

	// 6. JOIN ... USING with a table-valued function!
	mustExec(t, db, `
		CREATE FUNCTION rc_tvf() RETURNS TABLE (id INT, tag TEXT)
		AS $$ SELECT id, 't' || CAST(id AS TEXT) FROM rc_vis $$
		LANGUAGE SQL;
	`)
	rUsing := mustExec(t, db, `SELECT id, v, tag FROM rc_vis JOIN rc_tvf() USING (id) ORDER BY id`).Rows
	if len(rUsing) != 2 || rUsing[0][0].AsInt() != 1 || rUsing[0][1].AsInt() != 111 || rUsing[0][2].AsText() != "t1" ||
		rUsing[1][0].AsInt() != 2 || rUsing[1][1].AsInt() != 222 || rUsing[1][2].AsText() != "t2" {
		t.Fatalf("JOIN USING with TVF mismatch: %v", rUsing)
	}
}

func mustStmtExec(t *testing.T, ps *sandb.Stmt, args ...any) *sandb.Result {
	t.Helper()
	res, err := ps.Query(args...)
	if err != nil {
		t.Fatalf("prepared stmt failed: %v", err)
	}
	return res
}
