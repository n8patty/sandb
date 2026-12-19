package sandb_test

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sandb/pkg/sandb"
)

func TestInsertOnConflictExactVspLdevUpsertQuery(t *testing.T) {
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
			deleted_at     TIMESTAMPTZ,
			updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
			PRIMARY KEY (array_id, ldev_id)
		);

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
		t.Fatalf("schema setup failed: %v", err)
	}

	upsertSQL := `
INSERT INTO vsp.ldev AS existing (
    array_id,
    ldev_id,
    label,
    status,
    capacity_bytes,
    pool_id
)
SELECT
    array_id,
    ldev_id,
    label,
    status,
    capacity_bytes,
    pool_id
FROM staging_ldev

ON CONFLICT (array_id, ldev_id)
DO UPDATE SET
    label = EXCLUDED.label,
    status = EXCLUDED.status,
    capacity_bytes = EXCLUDED.capacity_bytes,
    pool_id = EXCLUDED.pool_id,
    is_active = true,
    deleted_at = NULL,
    updated_at = now()

WHERE ROW(
    existing.label,
    existing.status,
    existing.capacity_bytes,
    existing.pool_id,
    existing.is_active
)
IS DISTINCT FROM ROW(
    EXCLUDED.label,
    EXCLUDED.status,
    EXCLUDED.capacity_bytes,
    EXCLUDED.pool_id,
    true
);`

	// Batch 1: Initial load of 3 LDEVs (including NULL label & NULL pool_id)
	_, err = db.Exec(`
		INSERT INTO staging_ldev VALUES
			(101, '00:01:00', 'ORA_DATA_01', 'NORMAL', 1099511627776, 0),
			(101, '00:01:01', NULL,          'NORMAL', 2199023255552, NULL),
			(101, '00:01:02', 'VMW_DS_01',   'NORMAL', 4398046511104, 1);
	`)
	if err != nil {
		t.Fatal(err)
	}
	res1, err := db.Exec(upsertSQL)
	if err != nil {
		t.Fatalf("initial upsert failed: %v", err)
	}
	if res1.RowsAffected != 3 {
		t.Fatalf("initial upsert: want 3 rows affected, got %d", res1.RowsAffected)
	}

	// Capture initial updated_at for unchanged row 00:01:01
	origTSRes, err := db.Query(`SELECT updated_at FROM vsp.ldev WHERE array_id = 101 AND ldev_id = '00:01:01';`)
	if err != nil || len(origTSRes.Rows) != 1 {
		t.Fatalf("failed to read initial updated_at: %v", err)
	}
	origTS := origTSRes.Rows[0][0].Int

	// Soft-delete 00:01:02 so we can verify reactivation even when other columns match
	_, err = db.Exec(`UPDATE vsp.ldev SET is_active = false, deleted_at = now() WHERE array_id = 101 AND ldev_id = '00:01:02';`)
	if err != nil {
		t.Fatal(err)
	}

	time.Sleep(5 * time.Millisecond)

	// Batch 2:
	//  - 00:01:00: label & capacity_bytes CHANGED -> MUST UPDATE
	//  - 00:01:01: ALL fields identical (including NULL label & NULL pool_id!) -> MUST SKIP (IS DISTINCT FROM is FALSE)
	//  - 00:01:02: soft-deleted (is_active = false vs true) -> MUST REACTIVATE (is_active = true, deleted_at = NULL)
	//  - 00:01:03: brand new row -> MUST INSERT
	_, err = db.Exec(`
		DELETE FROM staging_ldev;
		INSERT INTO staging_ldev VALUES
			(101, '00:01:00', 'ORA_DATA_01_EXPANDED', 'NORMAL', 2199023255552, 0),
			(101, '00:01:01', NULL,                   'NORMAL', 2199023255552, NULL),
			(101, '00:01:02', 'VMW_DS_01',            'NORMAL', 4398046511104, 1),
			(101, '00:01:03', 'NEW_VOL',              'NORMAL',  549755813888, 2);
	`)
	if err != nil {
		t.Fatal(err)
	}

	res2, err := db.Exec(upsertSQL)
	if err != nil {
		t.Fatalf("second upsert failed: %v", err)
	}
	// Exactly 3 rows affected: 00:01:00 (updated), 00:01:02 (reactivated), 00:01:03 (inserted).
	// Row 00:01:01 MUST NOT be touched!
	if res2.RowsAffected != 3 {
		t.Fatalf("second upsert: want 3 rows affected (skipping unchanged 00:01:01), got %d", res2.RowsAffected)
	}

	rows, err := db.Query(`
		SELECT ldev_id, label, capacity_bytes, is_active, deleted_at, updated_at
		FROM vsp.ldev
		ORDER BY ldev_id;
	`)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows.Rows) != 4 {
		t.Fatalf("want 4 rows in vsp.ldev, got %d", len(rows.Rows))
	}

	// Row 0: 00:01:00 updated
	if rows.Rows[0][1].AsText() != "ORA_DATA_01_EXPANDED" || rows.Rows[0][2].AsInt() != 2199023255552 {
		t.Fatalf("row 00:01:00 not updated properly: %v", rows.Rows[0])
	}
	// Row 1: 00:01:01 untouched (updated_at unchanged!)
	if !rows.Rows[1][1].IsNull() || rows.Rows[1][5].Int != origTS {
		t.Fatalf("row 00:01:01 should have been skipped (origTS=%d, got=%d)", origTS, rows.Rows[1][5].Int)
	}
	// Row 2: 00:01:02 reactivated (is_active=true, deleted_at=NULL)
	if !rows.Rows[2][3].AsBool() || !rows.Rows[2][4].IsNull() {
		t.Fatalf("row 00:01:02 not reactivated: is_active=%v deleted_at=%v", rows.Rows[2][3], rows.Rows[2][4])
	}
	// Row 3: 00:01:03 inserted
	if rows.Rows[3][1].AsText() != "NEW_VOL" || !rows.Rows[3][3].AsBool() {
		t.Fatalf("row 00:01:03 not inserted properly: %v", rows.Rows[3])
	}

	// Batch 3: Running the exact same upsert again must affect 0 rows!
	res3, err := db.Exec(upsertSQL)
	if err != nil {
		t.Fatalf("idempotent third upsert failed: %v", err)
	}
	if res3.RowsAffected != 0 {
		t.Fatalf("idempotent third upsert: want 0 rows affected, got %d", res3.RowsAffected)
	}
}

func TestRowConstructorsAndIsDistinctFrom(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	cases := []struct {
		sql  string
		want bool
	}{
		{"SELECT NULL IS DISTINCT FROM NULL", false},
		{"SELECT NULL IS NOT DISTINCT FROM NULL", true},
		{"SELECT 1 IS DISTINCT FROM NULL", true},
		{"SELECT NULL IS DISTINCT FROM 1", true},
		{"SELECT 1 IS NOT DISTINCT FROM NULL", false},
		{"SELECT 1 IS DISTINCT FROM 1", false},
		{"SELECT 1 IS DISTINCT FROM 2", true},
		{"SELECT 1 IS NOT DISTINCT FROM 1", true},
		{"SELECT ROW(1, NULL, 'a') IS DISTINCT FROM ROW(1, NULL, 'a')", false},
		{"SELECT ROW(1, NULL, 'a') IS NOT DISTINCT FROM ROW(1, NULL, 'a')", true},
		{"SELECT ROW(1, NULL, 'a') IS DISTINCT FROM ROW(1, 'x', 'a')", true},
		{"SELECT ROW(1, 2, true) IS DISTINCT FROM ROW(1, 2, false)", true},
		{"SELECT (1, NULL) IS NOT DISTINCT FROM (1, NULL)", true},
		{"SELECT (1, 2) IS DISTINCT FROM (1, 3)", true},
		{"SELECT ROW(1, 2) = ROW(1, 2)", true},
		{"SELECT ROW(1, 2) = ROW(1, 3)", false},
		{"SELECT ROW(1, 2) != ROW(1, 3)", true},
	}
	for _, tc := range cases {
		res, err := db.Query(tc.sql)
		if err != nil {
			t.Fatalf("%s failed: %v", tc.sql, err)
		}
		if len(res.Rows) != 1 || res.Rows[0][0].IsNull() || res.Rows[0][0].AsBool() != tc.want {
			t.Fatalf("%s: got %v, want %v", tc.sql, res.Rows, tc.want)
		}
	}

	// Row arity mismatch must return an error
	if _, err := db.Query("SELECT ROW(1, 2) IS DISTINCT FROM ROW(1)"); err == nil {
		t.Fatalf("expected error comparing rows of different lengths")
	}
}

func TestOnConflictDoNothingAndUniqueConstraints(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE kv (
			id   INTEGER PRIMARY KEY,
			code TEXT NOT NULL UNIQUE,
			val  INTEGER NOT NULL CHECK (val >= 0)
		);
		INSERT INTO kv VALUES (1, 'a', 10), (2, 'b', 20);
	`)
	if err != nil {
		t.Fatal(err)
	}

	// 1. ON CONFLICT DO NOTHING (no target) skips both PK and UNIQUE conflicts, RETURNING only inserted rows
	res, err := db.Query(`
		INSERT INTO kv VALUES (1, 'x', 100), (3, 'b', 200), (4, 'd', 40)
		ON CONFLICT DO NOTHING
		RETURNING id, code, val;
	`)
	if err != nil {
		t.Fatalf("DO NOTHING failed: %v", err)
	}
	if res.RowsAffected != 1 || len(res.Rows) != 1 || res.Rows[0][0].AsInt() != 4 {
		t.Fatalf("DO NOTHING mismatch: affected=%d rows=%v", res.RowsAffected, res.Rows)
	}

	// 2. ON CONFLICT (code) DO UPDATE updates secondary unique index target & returns updated row
	res2, err := db.Query(`
		INSERT INTO kv AS t (id, code, val) VALUES (99, 'a', 55)
		ON CONFLICT (code) DO UPDATE SET val = t.val + EXCLUDED.val
		RETURNING t.id, t.code, t.val;
	`)
	if err != nil {
		t.Fatalf("ON CONFLICT (code) DO UPDATE failed: %v", err)
	}
	if res2.RowsAffected != 1 || len(res2.Rows) != 1 || res2.Rows[0][0].AsInt() != 1 || res2.Rows[0][2].AsInt() != 65 {
		t.Fatalf("ON CONFLICT (code) DO UPDATE mismatch: %+v", res2)
	}

	// 3. CHECK constraint failure on DO UPDATE must fail cleanly
	if _, err := db.Exec(`
		INSERT INTO kv VALUES (1, 'a', -5)
		ON CONFLICT (id) DO UPDATE SET val = EXCLUDED.val;
	`); err == nil {
		t.Fatalf("expected CHECK violation on DO UPDATE")
	}

	// 4. Non-unique conflict target must fail with PostgreSQL-style error
	if _, err := db.Exec(`
		INSERT INTO kv VALUES (10, 'z', 1)
		ON CONFLICT (val) DO UPDATE SET code = EXCLUDED.code;
	`); err == nil || !strings.Contains(err.Error(), "no unique") {
		t.Fatalf("expected missing unique constraint error, got: %v", err)
	}

	// 5. Intra-statement duplicate keys in multi-row INSERT ... VALUES
	res5, err := db.Exec(`
		INSERT INTO kv VALUES (10, 'k10', 1), (10, 'k10', 5)
		ON CONFLICT (id) DO UPDATE SET val = kv.val + EXCLUDED.val;
	`)
	if err != nil {
		t.Fatalf("intra-statement upsert failed: %v", err)
	}
	if res5.RowsAffected != 2 {
		t.Fatalf("intra-statement upsert: want 2 affected, got %d", res5.RowsAffected)
	}
	check5, err := db.Query(`SELECT val FROM kv WHERE id = 10;`)
	if err != nil || check5.Rows[0][0].AsInt() != 6 {
		t.Fatalf("intra-statement upsert value: want 6, got %v (%v)", check5.Rows, err)
	}
}

func TestSchemasAndQualifiedTablesPersistence(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "schemas.db")
	db, err := sandb.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	// Creating table in nonexistent schema must fail
	if _, err := db.Exec(`CREATE TABLE missing_schema.t1 (id INTEGER PRIMARY KEY);`); err == nil {
		t.Fatalf("expected error creating table in nonexistent schema")
	}

	_, err = db.Exec(`
		CREATE SCHEMA vsp;
		CREATE SCHEMA IF NOT EXISTS vsp;
		CREATE TABLE vsp.ldev (id INTEGER PRIMARY KEY, name TEXT NOT NULL);
		CREATE TABLE public.local_tbl (id INTEGER PRIMARY KEY, note TEXT);
		INSERT INTO vsp.ldev VALUES (1, 'vol1');
		INSERT INTO local_tbl VALUES (1, 'in-public');
	`)
	if err != nil {
		t.Fatalf("schema DDL/DML failed: %v", err)
	}

	// Verify SHOW SCHEMAS
	scRes, err := db.Query(`SHOW SCHEMAS;`)
	if err != nil || len(scRes.Rows) != 2 {
		t.Fatalf("SHOW SCHEMAS mismatch: err=%v rows=%v", err, scRes.Rows)
	}

	// Verify 3-part schema.table.col and short table.col resolution
	q1, err := db.Query(`SELECT vsp.ldev.id, ldev.name FROM vsp.ldev WHERE vsp.ldev.id = 1;`)
	if err != nil {
		t.Fatalf("qualified select failed: %v", err)
	}
	if len(q1.Rows) != 1 || q1.Rows[0][1].AsText() != "vol1" {
		t.Fatalf("qualified select rows mismatch: %v", q1.Rows)
	}

	// Verify public.local_tbl == local_tbl
	q2, err := db.Query(`SELECT note FROM public.local_tbl WHERE id = 1;`)
	if err != nil || len(q2.Rows) != 1 || q2.Rows[0][0].AsText() != "in-public" {
		t.Fatalf("public.local_tbl query failed: err=%v rows=%v", err, q2.Rows)
	}

	// DROP SCHEMA without CASCADE fails when table exists
	if _, err := db.Exec(`DROP SCHEMA vsp;`); err == nil {
		t.Fatalf("expected DROP SCHEMA vsp without CASCADE to fail")
	}
	// DROP SCHEMA public always fails
	if _, err := db.Exec(`DROP SCHEMA public CASCADE;`); err == nil {
		t.Fatalf("expected DROP SCHEMA public to fail")
	}

	// Close & reopen to verify WAL + catalog persistence of schemas & qualified tables!
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db2, err := sandb.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer db2.Close()

	q3, err := db2.Query(`SELECT name FROM vsp.ldev WHERE id = 1;`)
	if err != nil || len(q3.Rows) != 1 || q3.Rows[0][0].AsText() != "vol1" {
		t.Fatalf("post-reopen vsp.ldev query failed: err=%v rows=%v", err, q3.Rows)
	}

	// DROP SCHEMA vsp CASCADE drops schema and its tables cleanly
	if _, err := db2.Exec(`DROP SCHEMA vsp CASCADE;`); err != nil {
		t.Fatalf("DROP SCHEMA vsp CASCADE failed: %v", err)
	}
	if _, err := db2.Query(`SELECT * FROM vsp.ldev;`); err == nil {
		t.Fatalf("expected vsp.ldev to be gone after DROP SCHEMA vsp CASCADE")
	}
}
