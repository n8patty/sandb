package sandb_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"sandb/pkg/sandb"
)

// TestStressConcurrentUpsertsPKAndUnique hammers auto-commit ON CONFLICT upserts
// from 8 concurrent goroutines against shared PKs and shared UNIQUE keys.
func TestStressConcurrentUpsertsPKAndUnique(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE pk_counters (
			id   INTEGER PRIMARY KEY,
			hits INTEGER NOT NULL DEFAULT 0
		);
		CREATE TABLE uq_counters (
			id   INTEGER PRIMARY KEY GENERATED ALWAYS AS IDENTITY,
			code TEXT NOT NULL UNIQUE,
			hits INTEGER NOT NULL DEFAULT 0
		);
		CREATE TABLE dedup_keys (
			id   INTEGER PRIMARY KEY,
			note TEXT NOT NULL
		);
	`)
	if err != nil {
		t.Fatal(err)
	}

	const workers = 8
	const iters = 40
	const numKeys = 5

	// 1. Concurrent PK upserts: 8 workers x 40 iters = 320 total hits across 5 keys
	var wg sync.WaitGroup
	errCh := make(chan error, workers*iters*3)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				key := (wid + i) % numKeys
				_, err := db.Exec(`
					INSERT INTO pk_counters AS c (id, hits) VALUES ($1, 1)
					ON CONFLICT (id) DO UPDATE SET hits = c.hits + EXCLUDED.hits;
				`, key)
				if err != nil {
					errCh <- fmt.Errorf("pk worker %d iter %d: %w", wid, i, err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	select {
	case err := <-errCh:
		t.Fatalf("concurrent PK upsert failed: %v", err)
	default:
	}

	res, err := db.Query(`SELECT COUNT(*), SUM(hits) FROM pk_counters;`)
	if err != nil {
		t.Fatal(err)
	}
	if res.Rows[0][0].AsInt() != numKeys || res.Rows[0][1].AsInt() != workers*iters {
		t.Fatalf("pk_counters mismatch: count=%d sum=%d, want count=%d sum=%d",
			res.Rows[0][0].AsInt(), res.Rows[0][1].AsInt(), numKeys, workers*iters)
	}

	// 2. Concurrent UNIQUE index upserts with GENERATED ALWAYS AS IDENTITY PK
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				code := fmt.Sprintf("key_%d", (wid+i)%numKeys)
				_, err := db.Exec(`
					INSERT INTO uq_counters AS c (code, hits) VALUES ($1, 1)
					ON CONFLICT (code) DO UPDATE SET hits = c.hits + EXCLUDED.hits;
				`, code)
				if err != nil {
					errCh <- fmt.Errorf("uq worker %d iter %d: %w", wid, i, err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	select {
	case err := <-errCh:
		t.Fatalf("concurrent UNIQUE upsert failed: %v", err)
	default:
	}

	res2, err := db.Query(`SELECT COUNT(*), SUM(hits) FROM uq_counters;`)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Rows[0][0].AsInt() != numKeys || res2.Rows[0][1].AsInt() != workers*iters {
		t.Fatalf("uq_counters mismatch: count=%d sum=%d, want count=%d sum=%d",
			res2.Rows[0][0].AsInt(), res2.Rows[0][1].AsInt(), numKeys, workers*iters)
	}

	// 3. Concurrent ON CONFLICT DO NOTHING: exact RowsAffected sum == numKeys
	var totalInserted atomic.Int64
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				key := (wid + i) % numKeys
				r, err := db.Exec(`
					INSERT INTO dedup_keys (id, note) VALUES ($1, $2)
					ON CONFLICT DO NOTHING;
				`, key, fmt.Sprintf("w%d", wid))
				if err != nil {
					errCh <- fmt.Errorf("do-nothing worker %d iter %d: %w", wid, i, err)
					return
				}
				totalInserted.Add(r.RowsAffected)
			}
		}(w)
	}
	wg.Wait()
	select {
	case err := <-errCh:
		t.Fatalf("concurrent DO NOTHING failed: %v", err)
	default:
	}
	if totalInserted.Load() != numKeys {
		t.Fatalf("concurrent DO NOTHING total RowsAffected=%d, want %d", totalInserted.Load(), numKeys)
	}
}

// TestStressUpsertSnapshotIsolationAndSavepoints verifies ON CONFLICT behavior
// under explicit transactions, concurrent snapshot conflicts, savepoints, statement
// atomicity on errors, and READ ONLY transactions.
func TestStressUpsertSnapshotIsolationAndSavepoints(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE inv (
			id   INTEGER PRIMARY KEY,
			code TEXT NOT NULL UNIQUE,
			qty  INTEGER NOT NULL CHECK (qty >= 0)
		);
		INSERT INTO inv VALUES (1, 'A', 10);
	`)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Concurrent insert into REPEATABLE READ snapshot:
	//    Tx1 starts before key 2 exists; Tx2 commits key 2;
	//    Tx1 runs ON CONFLICT DO NOTHING (must skip cleanly, NOT fail with PK violation!)
	tx1, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO inv VALUES (2, 'B', 20);`); err != nil {
		t.Fatal(err)
	}
	rDN, err := tx1.Exec(`INSERT INTO inv VALUES (2, 'B2', 99) ON CONFLICT (id) DO NOTHING;`)
	if err != nil {
		t.Fatalf("REPEATABLE READ ON CONFLICT DO NOTHING on concurrent insert failed: %v", err)
	}
	if rDN.RowsAffected != 0 {
		t.Fatalf("expected 0 rows affected for DO NOTHING on concurrently inserted PK, got %d", rDN.RowsAffected)
	}
	// Tx1 runs ON CONFLICT DO UPDATE on concurrently inserted key 2 -> must return ErrSerializationFailure!
	_, err = tx1.Exec(`INSERT INTO inv VALUES (2, 'B2', 99) ON CONFLICT (id) DO UPDATE SET qty = EXCLUDED.qty;`)
	if !errors.Is(err, sandb.ErrSerializationFailure) {
		t.Fatalf("expected ErrSerializationFailure for REPEATABLE READ DO UPDATE on concurrently inserted row, got: %v", err)
	}
	_ = tx1.Rollback()

	// 2. Savepoint rollback undoes ON CONFLICT DO UPDATE & secondary UNIQUE index changes cleanly
	tx2, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := tx2.Savepoint("sp1"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx2.Exec(`
		INSERT INTO inv VALUES (1, 'A_NEW', 50), (3, 'C', 30)
		ON CONFLICT (id) DO UPDATE SET code = EXCLUDED.code, qty = EXCLUDED.qty;
	`); err != nil {
		t.Fatalf("tx2 upsert failed: %v", err)
	}
	if err := tx2.RollbackTo("sp1"); err != nil {
		t.Fatal(err)
	}
	// After rollback to sp1, row 1 must be back to ('A', 10), and 'A_NEW' / 'C' must be free!
	if _, err := tx2.Exec(`INSERT INTO inv VALUES (4, 'A_NEW', 40), (5, 'C', 50);`); err != nil {
		t.Fatalf("post-savepoint insert failed (stale index?): %v", err)
	}
	if err := tx2.Commit(); err != nil {
		t.Fatal(err)
	}
	q1, err := db.Query(`SELECT code, qty FROM inv WHERE id = 1;`)
	if err != nil || q1.Rows[0][0].AsText() != "A" || q1.Rows[0][1].AsInt() != 10 {
		t.Fatalf("row 1 corrupted after savepoint rollback: %v (%v)", q1.Rows, err)
	}

	// 3. Multi-row ON CONFLICT statement atomicity inside explicit tx when row 2 fails CHECK
	tx3, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx3.Exec(`
		INSERT INTO inv VALUES (1, 'A', 999), (2, 'B', -5)
		ON CONFLICT (id) DO UPDATE SET qty = EXCLUDED.qty;
	`)
	if err == nil {
		t.Fatalf("expected CHECK failure on row 2")
	}
	q3, err := tx3.Query(`SELECT qty FROM inv WHERE id = 1;`)
	if err != nil || q3.Rows[0][0].AsInt() != 10 {
		t.Fatalf("row 1 leaked partial update after failed multi-row upsert in tx: %v (%v)", q3.Rows, err)
	}
	_ = tx3.Rollback()

	// 4. READ ONLY transaction rejects ON CONFLICT, CREATE SCHEMA, and DROP SCHEMA
	roTx, err := db.BeginReadOnly()
	if err != nil {
		t.Fatal(err)
	}
	defer roTx.Rollback()
	for _, q := range []string{
		`INSERT INTO inv VALUES (1, 'A', 1) ON CONFLICT DO NOTHING;`,
		`CREATE SCHEMA ro_test;`,
		`DROP SCHEMA IF EXISTS ro_test;`,
	} {
		if _, err := roTx.Exec(q); !errors.Is(err, sandb.ErrReadOnlyTx) {
			t.Fatalf("READ ONLY tx should reject %q with ErrReadOnlyTx, got: %v", q, err)
		}
	}
}

// TestStressUpsertDifferentialOracle runs 200 randomized upsert/update/delete/soft-delete
// batches against both sandb (vsp.ldev) and an in-memory Go reference model, checking
// RowsAffected, RETURNING, NULL/non-NULL ROW IS DISTINCT FROM semantics, and full state.
func TestStressUpsertDifferentialOracle(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, err = db.Exec(`
		CREATE SCHEMA vsp;
		CREATE TABLE vsp.ldev (
			array_id       INTEGER NOT NULL,
			ldev_id        TEXT NOT NULL,
			label          TEXT,
			status         TEXT NOT NULL,
			capacity_bytes INTEGER NOT NULL,
			pool_id        INTEGER,
			is_active      BOOLEAN NOT NULL DEFAULT true,
			deleted_at     INTEGER,
			rev            INTEGER NOT NULL DEFAULT 1,
			PRIMARY KEY (array_id, ldev_id)
		);
		CREATE INDEX idx_vsp_ldev_status ON vsp.ldev (status);
		CREATE TABLE staging_ldev (
			array_id       INTEGER NOT NULL,
			ldev_id        TEXT NOT NULL,
			label          TEXT,
			status         TEXT NOT NULL,
			capacity_bytes INTEGER NOT NULL,
			pool_id        INTEGER
		);
	`)
	if err != nil {
		t.Fatal(err)
	}

	type ldevKey struct {
		arr int64
		id  string
	}
	type ldevRec struct {
		label     *string
		status    string
		capBytes  int64
		poolID    *int64
		isActive  bool
		deletedAt *int64
		rev       int64
	}
	oracle := make(map[ldevKey]ldevRec)

	optStrEq := func(a, b *string) bool {
		if a == nil && b == nil {
			return true
		}
		if a == nil || b == nil {
			return false
		}
		return *a == *b
	}
	optIntEq := func(a, b *int64) bool {
		if a == nil && b == nil {
			return true
		}
		if a == nil || b == nil {
			return false
		}
		return *a == *b
	}

	rng := rand.New(rand.NewSource(777))
	labels := []*string{nil, strPtr("ORA_01"), strPtr("VMW_02"), strPtr("HNAS_03"), strPtr("")}
	statuses := []string{"NORMAL", "BLOCKED", "FORMATTING"}
	pools := []*int64{nil, intPtr(0), intPtr(1), intPtr(2)}

	upsertSQL := `
		INSERT INTO vsp.ldev AS existing (
			array_id, ldev_id, label, status, capacity_bytes, pool_id
		)
		SELECT array_id, ldev_id, label, status, capacity_bytes, pool_id
		FROM staging_ldev
		ON CONFLICT (array_id, ldev_id)
		DO UPDATE SET
			label = EXCLUDED.label,
			status = EXCLUDED.status,
			capacity_bytes = EXCLUDED.capacity_bytes,
			pool_id = EXCLUDED.pool_id,
			is_active = true,
			deleted_at = NULL,
			rev = existing.rev + 1
		WHERE ROW(existing.label, existing.status, existing.capacity_bytes, existing.pool_id, existing.is_active)
		IS DISTINCT FROM ROW(EXCLUDED.label, EXCLUDED.status, EXCLUDED.capacity_bytes, EXCLUDED.pool_id, true)
		RETURNING existing.array_id, existing.ldev_id, existing.rev;
	`

	for step := 0; step < 120; step++ {
		op := rng.Intn(10)
		switch {
		case op < 6:
			// Batch upsert via staging_ldev (1..6 rows, possibly with duplicate keys in same batch!)
			if _, err := db.Exec(`DELETE FROM staging_ldev;`); err != nil {
				t.Fatal(err)
			}
			batchN := 1 + rng.Intn(6)
			wantAffected := 0
			for b := 0; b < batchN; b++ {
				arr := int64(101 + rng.Intn(2))
				lid := fmt.Sprintf("00:00:%02X", rng.Intn(10))
				lbl := labels[rng.Intn(len(labels))]
				st := statuses[rng.Intn(len(statuses))]
				capB := int64(1024 * (1 + rng.Intn(4)))
				pid := pools[rng.Intn(len(pools))]

				var lblArg any
				if lbl != nil {
					lblArg = *lbl
				}
				var pidArg any
				if pid != nil {
					pidArg = *pid
				}
				if _, err := db.Exec(`INSERT INTO staging_ldev VALUES ($1, $2, $3, $4, $5, $6);`,
					arr, lid, lblArg, st, capB, pidArg); err != nil {
					t.Fatal(err)
				}

				k := ldevKey{arr: arr, id: lid}
				if cur, exists := oracle[k]; !exists {
					oracle[k] = ldevRec{label: lbl, status: st, capBytes: capB, poolID: pid, isActive: true, deletedAt: nil, rev: 1}
					wantAffected++
				} else {
					distinct := !optStrEq(cur.label, lbl) || cur.status != st || cur.capBytes != capB || !optIntEq(cur.poolID, pid) || !cur.isActive
					if distinct {
						oracle[k] = ldevRec{label: lbl, status: st, capBytes: capB, poolID: pid, isActive: true, deletedAt: nil, rev: cur.rev + 1}
						wantAffected++
					}
				}
			}

			res, err := db.Query(upsertSQL)
			if err != nil {
				t.Fatalf("step %d upsert failed: %v", step, err)
			}
			if int(res.RowsAffected) != wantAffected || len(res.Rows) != wantAffected {
				t.Fatalf("step %d upsert affected=%d returning=%d, want %d", step, res.RowsAffected, len(res.Rows), wantAffected)
			}

		case op < 8:
			// Soft-delete a random key
			arr := int64(101 + rng.Intn(2))
			lid := fmt.Sprintf("00:00:%02X", rng.Intn(10))
			ts := int64(1000 + step)
			if _, err := db.Exec(`UPDATE vsp.ldev SET is_active = false, deleted_at = $1 WHERE array_id = $2 AND ldev_id = $3;`, ts, arr, lid); err != nil {
				t.Fatal(err)
			}
			k := ldevKey{arr: arr, id: lid}
			if cur, exists := oracle[k]; exists {
				cur.isActive = false
				cur.deletedAt = intPtr(ts)
				oracle[k] = cur
			}

		case op == 8:
			// ON CONFLICT DO NOTHING single row
			arr := int64(101 + rng.Intn(2))
			lid := fmt.Sprintf("00:00:%02X", rng.Intn(10))
			r, err := db.Exec(`
				INSERT INTO vsp.ldev (array_id, ldev_id, label, status, capacity_bytes, pool_id)
				VALUES ($1, $2, 'DN', 'NORMAL', 4096, 0)
				ON CONFLICT (array_id, ldev_id) DO NOTHING;
			`, arr, lid)
			if err != nil {
				t.Fatal(err)
			}
			k := ldevKey{arr: arr, id: lid}
			if _, exists := oracle[k]; exists {
				if r.RowsAffected != 0 {
					t.Fatalf("step %d DO NOTHING affected %d on existing key", step, r.RowsAffected)
				}
			} else {
				if r.RowsAffected != 1 {
					t.Fatalf("step %d DO NOTHING affected %d on new key", step, r.RowsAffected)
				}
				oracle[k] = ldevRec{label: strPtr("DN"), status: "NORMAL", capBytes: 4096, poolID: intPtr(0), isActive: true, rev: 1}
			}

		default:
			// Hard delete a random key
			arr := int64(101 + rng.Intn(2))
			lid := fmt.Sprintf("00:00:%02X", rng.Intn(10))
			if _, err := db.Exec(`DELETE FROM vsp.ldev WHERE array_id = $1 AND ldev_id = $2;`, arr, lid); err != nil {
				t.Fatal(err)
			}
			delete(oracle, ldevKey{arr: arr, id: lid})
		}

		// Periodically verify EVERY row against the Go oracle AND secondary index consistency!
		if step%15 == 14 {
			got, err := db.Query(`SELECT array_id, ldev_id, label, status, capacity_bytes, pool_id, is_active, deleted_at, rev FROM vsp.ldev;`)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Rows) != len(oracle) {
				t.Fatalf("step %d row count mismatch: db=%d oracle=%d", step, len(got.Rows), len(oracle))
			}
			for _, row := range got.Rows {
				k := ldevKey{arr: row[0].AsInt(), id: row[1].AsText()}
				want, ok := oracle[k]
				if !ok {
					t.Fatalf("step %d unexpected row in db: %+v", step, k)
				}
				var gotLbl *string
				if !row[2].IsNull() {
					s := row[2].AsText()
					gotLbl = &s
				}
				var gotPid *int64
				if !row[5].IsNull() {
					v := row[5].AsInt()
					gotPid = &v
				}
				var gotDel *int64
				if !row[7].IsNull() {
					v := row[7].AsInt()
					gotDel = &v
				}
				if !optStrEq(gotLbl, want.label) || row[3].AsText() != want.status || row[4].AsInt() != want.capBytes ||
					!optIntEq(gotPid, want.poolID) || row[6].AsBool() != want.isActive || !optIntEq(gotDel, want.deletedAt) || row[8].AsInt() != want.rev {
					t.Fatalf("step %d row %+v mismatch:\n  got:  lbl=%v st=%s cap=%d pid=%v act=%v del=%v rev=%d\n  want: lbl=%v st=%s cap=%d pid=%v act=%v del=%v rev=%d",
						step, k, gotLbl, row[3].AsText(), row[4].AsInt(), gotPid, row[6].AsBool(), gotDel, row[8].AsInt(),
						want.label, want.status, want.capBytes, want.poolID, want.isActive, want.deletedAt, want.rev)
				}
			}
			// Verify secondary index scan on status matches oracle count!
			for _, st := range statuses {
				wantCnt := 0
				for _, rec := range oracle {
					if rec.status == st {
						wantCnt++
					}
				}
				idxRes, err := db.Query(`SELECT COUNT(*) FROM vsp.ldev WHERE status = $1;`, st)
				if err != nil {
					t.Fatal(err)
				}
				if int(idxRes.Rows[0][0].AsInt()) != wantCnt {
					t.Fatalf("step %d secondary index count for status=%s: got %d, want %d", step, st, idxRes.Rows[0][0].AsInt(), wantCnt)
				}
			}
		}
	}
}

// TestStressUpsertForeignKeysSwapsDefaultsAndReturning tests FK ON UPDATE CASCADE,
// outgoing FK validation, column swaps, DEFAULT in DO UPDATE SET, and RETURNING validation.
func TestStressUpsertForeignKeysSwapsDefaultsAndReturning(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE parent (
			id   INTEGER PRIMARY KEY,
			code TEXT NOT NULL UNIQUE,
			tag  TEXT NOT NULL DEFAULT 'default_tag',
			a    INTEGER NOT NULL DEFAULT 1,
			b    INTEGER NOT NULL DEFAULT 2
		);
		CREATE TABLE child (
			cid INTEGER PRIMARY KEY,
			pid INTEGER NOT NULL REFERENCES parent(id) ON UPDATE CASCADE
		);
		INSERT INTO parent VALUES (1, 'P1', 'custom', 10, 20);
		INSERT INTO child VALUES (100, 1);
	`)
	if err != nil {
		t.Fatal(err)
	}

	// 1. ON CONFLICT (code) DO UPDATE changes parent PK 1 -> 99, triggers ON UPDATE CASCADE on child,
	//    sets tag = DEFAULT, and swaps a <-> b atomically!
	res, err := db.Query(`
		INSERT INTO parent AS p (id, code, tag, a, b) VALUES (99, 'P1', 'ignored', 0, 0)
		ON CONFLICT (code) DO UPDATE SET
			id  = EXCLUDED.id,
			tag = DEFAULT,
			a   = p.b,
			b   = p.a
		RETURNING p.*;
	`)
	if err != nil {
		t.Fatalf("upsert with PK cascade + swap + DEFAULT + RETURNING p.* failed: %v", err)
	}
	if len(res.Rows) != 1 || res.Rows[0][0].AsInt() != 99 || res.Rows[0][2].AsText() != "default_tag" ||
		res.Rows[0][3].AsInt() != 20 || res.Rows[0][4].AsInt() != 10 {
		t.Fatalf("unexpected RETURNING p.* row: %v", res.Rows)
	}
	ch, err := db.Query(`SELECT pid FROM child WHERE cid = 100;`)
	if err != nil || ch.Rows[0][0].AsInt() != 99 {
		t.Fatalf("child FK did not cascade on ON CONFLICT DO UPDATE PK change: %v (%v)", ch.Rows, err)
	}

	// 2. Outgoing FK violation on child ON CONFLICT DO UPDATE must be rejected
	if _, err := db.Exec(`
		INSERT INTO child (cid, pid) VALUES (100, 999)
		ON CONFLICT (cid) DO UPDATE SET pid = EXCLUDED.pid;
	`); err == nil {
		t.Fatalf("expected FK violation when DO UPDATE sets invalid parent id")
	}

	// 3. RETURNING with wrong alias qualifier must error (not silently succeed!)
	if _, err := db.Query(`
		INSERT INTO parent AS p (id, code) VALUES (2, 'P2')
		RETURNING wrong_alias.*;
	`); err == nil {
		t.Fatalf("expected error for RETURNING wrong_alias.*")
	}
}

// TestStressRowAndIsDistinctFromComprehensive tests nested ROWs, scalar-vs-row errors,
// tuple lexicographic comparisons, 3-valued NULL logic, and usage inside JOIN/HAVING/CHECK/UDF.
func TestStressRowAndIsDistinctFromComprehensive(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Nested ROW IS [NOT] DISTINCT FROM and tuple comparisons
	boolCases := []struct {
		sql  string
		want bool
	}{
		{"SELECT ROW(ROW(1, NULL), 'a') IS NOT DISTINCT FROM ROW(ROW(1, NULL), 'a')", true},
		{"SELECT ROW(ROW(1, NULL), 'a') IS DISTINCT FROM ROW(ROW(1, 2), 'a')", true},
		{"SELECT (1, 2) < (1, 3)", true},
		{"SELECT (1, 3) < (1, 2)", false},
		{"SELECT (2, 0) > (1, 99)", true},
		{"SELECT (1, 2) <= (1, 2)", true},
		{"SELECT (1, 2) >= (1, 2)", true},
		{"SELECT (1, NULL) = (2, 2)", false},
		{"SELECT (1, NULL) != (2, 2)", true},
	}
	for _, tc := range boolCases {
		res, err := db.Query(tc.sql)
		if err != nil {
			t.Fatalf("%s failed: %v", tc.sql, err)
		}
		if len(res.Rows) != 1 || res.Rows[0][0].IsNull() || res.Rows[0][0].AsBool() != tc.want {
			t.Fatalf("%s: got %v, want %v", tc.sql, res.Rows, tc.want)
		}
	}

	// 3-valued NULL result: (1, NULL) = (1, 2) MUST be NULL!
	nullRes, err := db.Query(`SELECT (1, NULL) = (1, 2), (1, NULL) != (1, 2);`)
	if err != nil {
		t.Fatal(err)
	}
	if !nullRes.Rows[0][0].IsNull() || !nullRes.Rows[0][1].IsNull() {
		t.Fatalf("expected NULL for (1, NULL) =/!= (1, 2), got %v", nullRes.Rows[0])
	}

	// Scalar vs ROW errors in both directions
	for _, bad := range []string{
		`SELECT 1 = ROW(1, 2)`,
		`SELECT ROW(1, 2) = 1`,
		`SELECT 1 IS DISTINCT FROM ROW(1, 2)`,
		`SELECT ROW(1, 2) IS DISTINCT FROM 1`,
		`SELECT ROW(1, 2) = ROW(1)`,
	} {
		if _, err := db.Query(bad); err == nil {
			t.Fatalf("expected error for %q", bad)
		}
	}

	// Usage inside CHECK constraint, JOIN ON, HAVING, and custom SQL function!
	_, err = db.Exec(`
		CREATE TABLE pairs (
			id INTEGER PRIMARY KEY,
			a  TEXT,
			b  TEXT,
			CHECK (a IS DISTINCT FROM b)
		);
		INSERT INTO pairs VALUES (1, NULL, 'x'), (2, 'x', 'y');
		CREATE FUNCTION changed(x TEXT, y TEXT) RETURNS BOOLEAN LANGUAGE sql AS $$
			SELECT x IS DISTINCT FROM y
		$$;
	`)
	if err != nil {
		t.Fatalf("setup pairs + UDF failed: %v", err)
	}
	// CHECK must reject (NULL, NULL) and ('x', 'x')!
	if _, err := db.Exec(`INSERT INTO pairs VALUES (3, NULL, NULL);`); err == nil {
		t.Fatalf("expected CHECK (a IS DISTINCT FROM b) to reject (NULL, NULL)")
	}
	if _, err := db.Exec(`INSERT INTO pairs VALUES (3, 'x', 'x');`); err == nil {
		t.Fatalf("expected CHECK (a IS DISTINCT FROM b) to reject ('x', 'x')")
	}
	// UDF + JOIN ON with IS NOT DISTINCT FROM
	jRes, err := db.Query(`
		SELECT p1.id, p2.id, changed(p1.a, p2.a)
		FROM pairs p1
		JOIN pairs p2 ON p1.a IS NOT DISTINCT FROM p2.a
		ORDER BY p1.id, p2.id;
	`)
	if err != nil || len(jRes.Rows) != 2 || jRes.Rows[0][2].AsBool() {
		t.Fatalf("JOIN ON IS NOT DISTINCT FROM + UDF failed: err=%v rows=%v", err, jRes.Rows)
	}
}

// TestStressSchemasMultiNamespaceAndDDL exercises multiple schemas with identical table names,
// cross-schema JOINs/FKs, star expansion, SHOW/DESCRIBE/COPY/ALTER RENAME, prepared statements,
// and WAL + checkpoint recovery!
func TestStressSchemasMultiNamespaceAndDDL(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "multi_schema.db")
	db, err := sandb.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	_, err = db.Exec(`
		CREATE SCHEMA vsp;
		CREATE SCHEMA dr;

		CREATE TABLE public.ldev (id INTEGER PRIMARY KEY, label TEXT UNIQUE);
		CREATE TABLE vsp.ldev (id INTEGER PRIMARY KEY, label TEXT UNIQUE);
		CREATE TABLE dr.ldev (id INTEGER PRIMARY KEY, label TEXT UNIQUE);

		-- Self-referencing FK on public.tree & vsp.tree
		CREATE TABLE public.tree (id INTEGER PRIMARY KEY, pid INTEGER REFERENCES tree(id));
		CREATE TABLE vsp.tree (id INTEGER PRIMARY KEY, pid INTEGER REFERENCES vsp.tree(id));

		-- Cross-schema FK (public.child -> vsp.ldev)
		CREATE TABLE child_ref (cid INTEGER PRIMARY KEY, lid INTEGER REFERENCES vsp.ldev(id));

		INSERT INTO public.ldev VALUES (1, 'pub_1');
		INSERT INTO vsp.ldev VALUES (1, 'vsp_1'), (2, 'vsp_2');
		INSERT INTO dr.ldev VALUES (1, 'dr_1'), (2, 'dr_2');
		INSERT INTO child_ref VALUES (10, 1);
	`)
	if err != nil {
		t.Fatalf("multi-schema setup failed: %v", err)
	}

	// 1. Cross-schema JOIN with vsp.ldev.* and dr.ldev.label
	jRes, err := db.Query(`
		SELECT vsp.ldev.*, dr.ldev.label
		FROM vsp.ldev
		JOIN dr.ldev ON vsp.ldev.id = dr.ldev.id
		WHERE vsp.ldev.id = 2;
	`)
	if err != nil || len(jRes.Rows) != 1 || jRes.Rows[0][1].AsText() != "vsp_2" || jRes.Rows[0][2].AsText() != "dr_2" {
		t.Fatalf("cross-schema join failed: err=%v rows=%v", err, jRes.Rows)
	}

	// 2. Short table name star expansion & WHERE pushdown: SELECT ldev.* FROM vsp.ldev WHERE ldev.id = 1
	sRes, err := db.Query(`SELECT ldev.* FROM vsp.ldev WHERE ldev.id = 1;`)
	if err != nil || len(sRes.Rows) != 1 || sRes.Rows[0][1].AsText() != "vsp_1" {
		t.Fatalf("short star expansion on vsp.ldev failed: err=%v rows=%v", err, sRes.Rows)
	}

	// 3. Ambiguous short name across vsp.ldev JOIN dr.ldev must error!
	if _, err := db.Query(`SELECT ldev.id FROM vsp.ldev JOIN dr.ldev ON vsp.ldev.id = dr.ldev.id;`); err == nil {
		t.Fatalf("expected ambiguous column error for unqualified ldev.id across vsp.ldev JOIN dr.ldev")
	}

	// 4. SHOW INDEXES / SHOW CONSTRAINTS on public.ldev & vsp.ldev + COPY vsp.ldev TO STDOUT
	for _, q := range []string{
		`SHOW INDEXES FROM public.ldev;`,
		`SHOW CONSTRAINTS FROM public.ldev;`,
		`SHOW INDEXES FROM vsp.ldev;`,
		`SHOW CONSTRAINTS FROM vsp.ldev;`,
		`DESCRIBE vsp.ldev;`,
		`ANALYZE vsp.ldev;`,
	} {
		r, err := db.Query(q)
		if err != nil || (strings.HasPrefix(q, "SHOW") && len(r.Rows) == 0) {
			t.Fatalf("%q failed or returned 0 rows: err=%v rows=%v", q, err, r)
		}
	}
	copyRes, err := db.Query(`COPY vsp.ldev TO STDOUT WITH (FORMAT csv, HEADER true);`)
	if err != nil || !strings.Contains(copyRes.Rows[0][0].AsText(), "vsp_1") {
		t.Fatalf("COPY vsp.ldev TO STDOUT failed: err=%v res=%v", err, copyRes)
	}

	// 5. Prepared statement with schema-qualified ON CONFLICT upsert
	ps, err := db.Prepare(`
		INSERT INTO vsp.ldev AS existing (id, label) VALUES ($1, $2)
		ON CONFLICT (id) DO UPDATE SET label = EXCLUDED.label
		WHERE existing.label IS DISTINCT FROM EXCLUDED.label;
	`)
	if err != nil {
		t.Fatalf("Prepare upsert failed: %v", err)
	}
	pr1, err := ps.ExecContext(context.Background(), 1, "vsp_1") // unchanged
	if err != nil || pr1.RowsAffected != 0 {
		t.Fatalf("prepared unchanged upsert: affected=%d err=%v", pr1.RowsAffected, err)
	}
	pr2, err := ps.ExecContext(context.Background(), 1, "vsp_1_upd") // changed
	if err != nil || pr2.RowsAffected != 1 {
		t.Fatalf("prepared changed upsert: affected=%d err=%v", pr2.RowsAffected, err)
	}

	// 6. ALTER TABLE vsp.tree RENAME TO tree_v2 must STAY in schema vsp (vsp.tree_v2)!
	if _, err := db.Exec(`ALTER TABLE vsp.tree RENAME TO tree_v2;`); err != nil {
		t.Fatalf("ALTER TABLE vsp.tree RENAME TO tree_v2 failed: %v", err)
	}
	if _, err := db.Query(`SELECT * FROM vsp.tree_v2;`); err != nil {
		t.Fatalf("expected renamed table to stay in schema vsp as vsp.tree_v2: %v", err)
	}
	if _, err := db.Query(`SELECT * FROM public.tree_v2;`); err == nil {
		t.Fatalf("renamed vsp.tree leaked into public schema as public.tree_v2!")
	}
	// Renaming into nonexistent schema must fail
	if _, err := db.Exec(`ALTER TABLE vsp.tree_v2 RENAME TO no_such_schema.tree_v3;`); err == nil {
		t.Fatalf("expected error renaming into nonexistent schema")
	}

	// 7. Reopen DB (WAL replay + checkpoint) and verify all schemas & tables persist!
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db2, err := sandb.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer db2.Close()

	scRes, err := db2.Query(`SHOW SCHEMAS;`)
	if err != nil {
		t.Fatal(err)
	}
	var gotSchemas []string
	for _, r := range scRes.Rows {
		gotSchemas = append(gotSchemas, r[0].AsText())
	}
	sort.Strings(gotSchemas)
	if strings.Join(gotSchemas, ",") != "dr,public,vsp" {
		t.Fatalf("post-reopen SHOW SCHEMAS=%v, want [dr public vsp]", gotSchemas)
	}
	checkUpd, err := db2.Query(`SELECT label FROM vsp.ldev WHERE id = 1;`)
	if err != nil || checkUpd.Rows[0][0].AsText() != "vsp_1_upd" {
		t.Fatalf("post-reopen vsp.ldev label=%v (%v), want vsp_1_upd", checkUpd.Rows, err)
	}

	// 8. DROP TABLE vsp.ldev without CASCADE fails due to cross-schema FK from child_ref
	if _, err := db2.Exec(`DROP TABLE vsp.ldev;`); err == nil {
		t.Fatalf("expected DROP TABLE vsp.ldev without CASCADE to fail due to child_ref FK")
	}
	// DROP SCHEMA vsp CASCADE cleanly drops vsp.ldev, vsp.tree_v2, and removes dependent FK on child_ref
	if _, err := db2.Exec(`DROP SCHEMA vsp CASCADE;`); err != nil {
		t.Fatalf("DROP SCHEMA vsp CASCADE failed: %v", err)
	}
	if _, err := db2.Query(`SELECT * FROM child_ref;`); err != nil {
		t.Fatalf("child_ref should still exist after DROP SCHEMA vsp CASCADE: %v", err)
	}
}

// TestStressUpsertEdgeCasesAndMultiRowIntraStmt hammers the nastiest concurrency and SQL edge cases:
// - brand-new UNIQUE key insertion race from empty table (AcquireUniqueLock)
// - concurrent DELETE + UNIQUE-key-renaming UPDATE while ON CONFLICT (k) upserters run
// - explicit BEGIN ISOLATION LEVEL READ COMMITTED concurrent upserts
// - multi-row intra-statement duplicate PK/UNIQUE & mid-statement UNIQUE key reuse
// - implicit-RowID table (no explicit PK) with UNIQUE ON CONFLICT
// - composite UNIQUE with NULL (SQL standard: NULLs do not conflict)
// - public.tbl vs vsp.tbl 3-part qualification in SELECT/JOIN/UPSERT/RETURNING
func TestStressUpsertEdgeCasesAndMultiRowIntraStmt(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 1. Brand-new UNIQUE key race from empty table (8 goroutines all racing to create 'brand_new_0..3')
	_, err = db.Exec(`
		CREATE TABLE fresh_uniq (
			id  INTEGER GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			k   TEXT UNIQUE NOT NULL,
			cnt INTEGER NOT NULL DEFAULT 0
		);
	`)
	if err != nil {
		t.Fatal(err)
	}
	const workers = 8
	const iters = 30
	var wg sync.WaitGroup
	errCh := make(chan error, workers*iters)
	startCh := make(chan struct{})
	for g := 0; g < workers; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh
			for i := 0; i < iters; i++ {
				key := fmt.Sprintf("fresh_%d", i%4)
				if _, err := db.Exec(`
					INSERT INTO fresh_uniq (k, cnt) VALUES ($1, 1)
					ON CONFLICT (k) DO UPDATE SET cnt = fresh_uniq.cnt + EXCLUDED.cnt;
				`, key); err != nil {
					errCh <- fmt.Errorf("fresh_uniq upsert: %w", err)
					return
				}
			}
		}()
	}
	close(startCh)
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("concurrent fresh UNIQUE upsert failed: %v", e)
	}
	res, err := db.Query(`SELECT COUNT(*), SUM(cnt) FROM fresh_uniq;`)
	if err != nil {
		t.Fatal(err)
	}
	if res.Rows[0][0].Int != 4 || res.Rows[0][1].Int != workers*iters {
		t.Fatalf("fresh_uniq invariant violated: rows=%d (want 4), sum=%d (want %d)",
			res.Rows[0][0].Int, res.Rows[0][1].Int, workers*iters)
	}

	// 2. Concurrent DELETE + UNIQUE-key UPDATE churn while ON CONFLICT (k) upserters hammer 'hot'
	_, err = db.Exec(`
		CREATE TABLE churn_uniq (
			id  INTEGER GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			k   TEXT UNIQUE NOT NULL,
			val INTEGER NOT NULL DEFAULT 0
		);
		INSERT INTO churn_uniq (k, val) VALUES ('hot', 0);
	`)
	if err != nil {
		t.Fatal(err)
	}
	errCh2 := make(chan error, 64)
	var wg2 sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg2.Add(1)
		go func(gid int) {
			defer wg2.Done()
			for i := 0; i < 40; i++ {
				if _, err := db.Exec(`
					INSERT INTO churn_uniq (k, val) VALUES ('hot', 1)
					ON CONFLICT (k) DO UPDATE SET val = churn_uniq.val + 1;
				`); err != nil {
					errCh2 <- fmt.Errorf("upserter %d iter %d: %w", gid, i, err)
					return
				}
			}
		}(g)
	}
	// Churner renames 'hot' -> 'archived_N' or deletes 'hot'
	wg2.Add(1)
	go func() {
		defer wg2.Done()
		for i := 0; i < 30; i++ {
			if i%2 == 0 {
				_, _ = db.Exec(`UPDATE churn_uniq SET k = $1 WHERE k = 'hot';`, fmt.Sprintf("archived_%d", i))
			} else {
				_, _ = db.Exec(`DELETE FROM churn_uniq WHERE k = 'hot';`)
			}
		}
	}()
	wg2.Wait()
	close(errCh2)
	for e := range errCh2 {
		t.Fatalf("churn_uniq upsert error: %v", e)
	}
	// Verify every key in churn_uniq is strictly unique (no duplicate 'hot' rows!)
	dupCheck, err := db.Query(`SELECT k, COUNT(*) FROM churn_uniq GROUP BY k HAVING COUNT(*) > 1;`)
	if err != nil || len(dupCheck.Rows) != 0 {
		t.Fatalf("churn_uniq duplicate UNIQUE keys detected: err=%v rows=%v", err, dupCheck.Rows)
	}

	// 3. Explicit BEGIN ISOLATION LEVEL READ COMMITTED concurrent upserts
	_, err = db.Exec(`CREATE TABLE rc_upsert (id INTEGER PRIMARY KEY, cnt INTEGER NOT NULL);`)
	if err != nil {
		t.Fatal(err)
	}
	var rcSuccess int64
	var mu sync.Mutex
	var wg3 sync.WaitGroup
	errCh3 := make(chan error, 64)
	for g := 0; g < 6; g++ {
		wg3.Add(1)
		go func(gid int) {
			defer wg3.Done()
			for i := 0; i < 20; i++ {
				tx, err := db.BeginTx(context.Background(), sandb.TxOptions{Isolation: sandb.LevelReadCommitted})
				if err != nil {
					errCh3 <- err
					return
				}
				_, uerr := tx.Exec(`
					INSERT INTO rc_upsert (id, cnt) VALUES (1, 1)
					ON CONFLICT (id) DO UPDATE SET cnt = rc_upsert.cnt + 1;
				`)
				if uerr != nil {
					_ = tx.Rollback()
					// Must never leak an internal non-conflict error!
					if !strings.Contains(uerr.Error(), "write-write conflict") && !strings.Contains(uerr.Error(), "serialize") {
						errCh3 <- fmt.Errorf("unexpected explicit RC upsert error: %w", uerr)
						return
					}
					continue
				}
				if cerr := tx.Commit(); cerr != nil {
					errCh3 <- fmt.Errorf("RC commit failed: %w", cerr)
					return
				}
				mu.Lock()
				rcSuccess++
				mu.Unlock()
			}
		}(g)
	}
	wg3.Wait()
	close(errCh3)
	for e := range errCh3 {
		t.Fatal(e)
	}
	rcRes, err := db.Query(`SELECT cnt FROM rc_upsert WHERE id = 1;`)
	if err != nil || len(rcRes.Rows) != 1 || rcRes.Rows[0][0].Int != rcSuccess {
		t.Fatalf("explicit RC upsert accounting mismatch: got %v, want %d (err=%v)", rcRes.Rows, rcSuccess, err)
	}

	// 4. Multi-row intra-statement duplicate PK/UNIQUE & mid-statement UNIQUE key reuse
	_, err = db.Exec(`
		CREATE TABLE intra (id INTEGER PRIMARY KEY, k TEXT UNIQUE, v INTEGER NOT NULL);
		INSERT INTO intra (id, k, v) VALUES
			(1, 'k1', 10),
			(1, 'k1', 20),
			(1, 'k1', 30)
		ON CONFLICT (id) DO UPDATE SET v = intra.v + EXCLUDED.v;
	`)
	if err != nil {
		t.Fatalf("intra-statement PK upsert failed: %v", err)
	}
	rIntra, err := db.Query(`SELECT id, k, v FROM intra WHERE id = 1;`)
	if err != nil || rIntra.Rows[0][2].Int != 60 {
		t.Fatalf("intra PK sum want 60, got %v (err=%v)", rIntra.Rows, err)
	}
	// Mid-statement UNIQUE key rename frees 'k1' so a third row in the same statement inserts 'k1'!
	_, err = db.Exec(`
		INSERT INTO intra (id, k, v) VALUES
			(2, 'k1', 5),
			(3, 'k1', 7)
		ON CONFLICT (k) DO UPDATE SET k = 'k1_old', v = intra.v + EXCLUDED.v;
	`)
	if err != nil {
		t.Fatalf("intra-statement UNIQUE key reuse failed: %v", err)
	}
	rIntra2, err := db.Query(`SELECT id, k, v FROM intra ORDER BY id;`)
	if err != nil || len(rIntra2.Rows) != 2 ||
		rIntra2.Rows[0][1].AsText() != "k1_old" || rIntra2.Rows[0][2].Int != 65 ||
		rIntra2.Rows[1][0].Int != 3 || rIntra2.Rows[1][1].AsText() != "k1" || rIntra2.Rows[1][2].Int != 7 {
		t.Fatalf("intra UNIQUE reuse state wrong: err=%v rows=%v", err, rIntra2.Rows)
	}

	// 5. Implicit RowID table (no explicit PK) + composite UNIQUE with NULLs
	_, err = db.Exec(`
		CREATE TABLE implicit_pk (k TEXT UNIQUE, v INTEGER);
		INSERT INTO implicit_pk VALUES ('a', 1), ('a', 2)
		ON CONFLICT (k) DO UPDATE SET v = implicit_pk.v + EXCLUDED.v;
		INSERT INTO implicit_pk VALUES ('a', 99), ('b', 10) ON CONFLICT DO NOTHING;

		CREATE TABLE null_uniq (id INTEGER PRIMARY KEY, a TEXT, b TEXT, UNIQUE (a, b));
		INSERT INTO null_uniq VALUES (1, 'x', NULL), (2, 'x', NULL) ON CONFLICT (a, b) DO NOTHING;
	`)
	if err != nil {
		t.Fatalf("implicit_pk / null_uniq failed: %v", err)
	}
	rImp, _ := db.Query(`SELECT k, v FROM implicit_pk ORDER BY k;`)
	if len(rImp.Rows) != 2 || rImp.Rows[0][1].Int != 3 || rImp.Rows[1][1].Int != 10 {
		t.Fatalf("implicit_pk got %v, want [(a,3),(b,10)]", rImp.Rows)
	}
	rNullU, _ := db.Query(`SELECT COUNT(*) FROM null_uniq;`)
	if rNullU.Rows[0][0].Int != 2 {
		t.Fatalf("NULLs in composite UNIQUE must NOT conflict: got %d rows, want 2", rNullU.Rows[0][0].Int)
	}

	// 6. public.tbl vs vsp.tbl 3-part qualification in SELECT/JOIN/UPSERT/RETURNING
	_, err = db.Exec(`
		CREATE SCHEMA vsp;
		CREATE TABLE public.item (id INTEGER PRIMARY KEY, name TEXT);
		CREATE TABLE vsp.item (id INTEGER PRIMARY KEY, name TEXT);
		INSERT INTO public.item VALUES (1, 'pub_orig');
		INSERT INTO vsp.item VALUES (1, 'vsp_orig');
	`)
	if err != nil {
		t.Fatal(err)
	}
	// Upsert with unaliased public.item.name in WHERE + RETURNING public.item.*
	pubRet, err := db.Query(`
		INSERT INTO public.item (id, name) VALUES (1, 'pub_new')
		ON CONFLICT (id) DO UPDATE SET name = EXCLUDED.name
		WHERE public.item.name IS DISTINCT FROM EXCLUDED.name
		RETURNING public.item.*;
	`)
	if err != nil || len(pubRet.Rows) != 1 || pubRet.Rows[0][1].AsText() != "pub_new" {
		t.Fatalf("public.item upsert+returning failed: err=%v rows=%v", err, pubRet.Rows)
	}
	// Disambiguated JOIN between ldev (public) and vsp.item using public.item.name and vsp.item.name
	disJoin, err := db.Query(`
		SELECT public.item.name, vsp.item.name
		FROM item
		JOIN vsp.item ON public.item.id = vsp.item.id
		WHERE public.item.id = 1;
	`)
	if err != nil || len(disJoin.Rows) != 1 || disJoin.Rows[0][0].AsText() != "pub_new" || disJoin.Rows[0][1].AsText() != "vsp_orig" {
		t.Fatalf("public.item JOIN vsp.item failed: err=%v rows=%v", err, disJoin.Rows)
	}
	// Wrong schema qualifier MUST fail: public.item.name against FROM vsp.item
	if _, err := db.Query(`SELECT public.item.name FROM vsp.item;`); err == nil {
		t.Fatalf("expected error referencing public.item.name against FROM vsp.item")
	}
}

func strPtr(s string) *string { return &s }
func intPtr(v int64) *int64   { return &v }
