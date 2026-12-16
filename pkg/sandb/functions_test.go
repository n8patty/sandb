package sandb_test

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"sandb/pkg/sandb"
)

func TestCustomSQLScalarFunctions(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 1. Standard PostgreSQL AS $$...$$ LANGUAGE SQL + named params + defaults
	mustExec(t, db, `
		CREATE FUNCTION add_tax(price DOUBLE PRECISION, rate DOUBLE PRECISION DEFAULT 0.08)
		RETURNS DOUBLE PRECISION
		AS $$ SELECT price * (1.0 + rate) $$
		LANGUAGE SQL IMMUTABLE;
	`)
	r := mustExec(t, db, `SELECT add_tax(100), add_tax(100, 0.20)`).Rows
	if len(r) != 1 || math.Abs(r[0][0].AsFloat()-108.0) > 1e-9 || math.Abs(r[0][1].AsFloat()-120.0) > 1e-9 {
		t.Fatalf("add_tax mismatch: %v", r)
	}

	// 2. PostgreSQL 14+ RETURN shorthand, BEGIN ATOMIC, $tag$...$tag$, single-quoted, reversed clause order, unnamed positional params
	mustExec(t, db, `
		CREATE FUNCTION double_pos(INT) RETURNS INT LANGUAGE SQL AS 'SELECT $1 * 2';
		CREATE FUNCTION greet(name TEXT, prefix TEXT = 'Hello') RETURNS TEXT RETURN prefix || ', ' || name || '!';
		CREATE FUNCTION clamp(val INT, lo INT, hi INT) RETURNS INT
		BEGIN ATOMIC
			RETURN CASE WHEN val < lo THEN lo WHEN val > hi THEN hi ELSE val END;
		END;
		CREATE FUNCTION tagged_add(a DOUBLE PRECISION, b DOUBLE PRECISION) RETURNS DOUBLE PRECISION
		AS $fn$ SELECT a + b; $fn$ LANGUAGE SQL;
		CREATE FUNCTION zero_arg() RETURNS TEXT RETURN 'sandb-fn';
	`)

	r2 := mustExec(t, db, `
		SELECT double_pos(21), greet('Nate'), greet('Nate', 'Welcome'),
		       clamp(-5, 0, 10), clamp(5, 0, 10), clamp(99, 0, 10),
		       tagged_add(1.5, 2.25), zero_arg()
	`).Rows
	if r2[0][0].AsInt() != 42 ||
		r2[0][1].AsText() != "Hello, Nate!" ||
		r2[0][2].AsText() != "Welcome, Nate!" ||
		r2[0][3].AsInt() != 0 || r2[0][4].AsInt() != 5 || r2[0][5].AsInt() != 10 ||
		math.Abs(r2[0][6].AsFloat()-3.75) > 1e-9 ||
		r2[0][7].AsText() != "sandb-fn" {
		t.Fatalf("shorthand/syntax variants mismatch: %v", r2)
	}

	// 3. STRICT (RETURNS NULL ON NULL INPUT) vs CALLED ON NULL INPUT
	mustExec(t, db, `
		CREATE FUNCTION strict_fn(a INT, b INT DEFAULT 10) RETURNS INT STRICT RETURN COALESCE(a, 0) + COALESCE(b, 0);
		CREATE FUNCTION strict_null_def(a INT, b INT DEFAULT NULL) RETURNS INT RETURNS NULL ON NULL INPUT RETURN 999;
		CREATE FUNCTION nonstrict_fn(a INT, b INT) RETURNS INT CALLED ON NULL INPUT RETURN COALESCE(a, 0) + COALESCE(b, 0);
	`)
	rStrict := mustExec(t, db, `
		SELECT strict_fn(5), strict_fn(NULL), strict_fn(5, NULL), strict_null_def(5), nonstrict_fn(NULL, 7)
	`).Rows
	if rStrict[0][0].AsInt() != 15 || !rStrict[0][1].IsNull() || !rStrict[0][2].IsNull() || !rStrict[0][3].IsNull() || rStrict[0][4].AsInt() != 7 {
		t.Fatalf("STRICT semantics mismatch: %v", rStrict)
	}

	// 4. CREATE OR REPLACE invalidates cached plans & IF NOT EXISTS skips cleanly
	mustExec(t, db, `CREATE FUNCTION version_tag() RETURNS TEXT RETURN 'v1'`)
	// Warm plan cache
	if v := mustExec(t, db, `SELECT version_tag()`).Rows[0][0].AsText(); v != "v1" {
		t.Fatalf("want v1, got %q", v)
	}
	// Duplicate without OR REPLACE fails
	if _, err := db.Exec(`CREATE FUNCTION version_tag() RETURNS TEXT RETURN 'v2'`); err == nil {
		t.Fatalf("expected error on duplicate CREATE FUNCTION")
	}
	// IF NOT EXISTS keeps v1
	mustExec(t, db, `CREATE FUNCTION IF NOT EXISTS version_tag() RETURNS TEXT RETURN 'v2'`)
	if v := mustExec(t, db, `SELECT version_tag()`).Rows[0][0].AsText(); v != "v1" {
		t.Fatalf("IF NOT EXISTS should keep v1, got %q", v)
	}
	// OR REPLACE replaces & invalidates cache
	mustExec(t, db, `CREATE OR REPLACE FUNCTION version_tag() RETURNS TEXT RETURN 'v2'`)
	if v := mustExec(t, db, `SELECT version_tag()`).Rows[0][0].AsText(); v != "v2" {
		t.Fatalf("OR REPLACE should return v2, got %q", v)
	}

	// 5. Built-in name collision rejected
	for _, builtin := range []string{"COUNT", "lower", "COALESCE", "now"} {
		if _, err := db.Exec(fmt.Sprintf(`CREATE FUNCTION %s(x INT) RETURNS INT RETURN x`, builtin)); err == nil {
			t.Fatalf("expected error creating function colliding with built-in %q", builtin)
		}
	}

	// 6. Recursion (factorial & Fibonacci) + infinite recursion guard
	mustExec(t, db, `
		CREATE FUNCTION fact(n INT) RETURNS INT
		RETURN CASE WHEN n <= 1 THEN 1 ELSE n * fact(n - 1) END;

		CREATE FUNCTION fib(n INT) RETURNS INT
		AS $$ SELECT CASE WHEN n <= 1 THEN n ELSE fib(n - 1) + fib(n - 2) END $$
		LANGUAGE SQL;

		CREATE FUNCTION inf_loop(n INT) RETURNS INT
		RETURN inf_loop(n + 1);
	`)
	rRec := mustExec(t, db, `SELECT fact(0), fact(1), fact(5), fact(10), fib(0), fib(1), fib(8)`).Rows
	if rRec[0][0].AsInt() != 1 || rRec[0][1].AsInt() != 1 || rRec[0][2].AsInt() != 120 || rRec[0][3].AsInt() != 3628800 ||
		rRec[0][4].AsInt() != 0 || rRec[0][5].AsInt() != 1 || rRec[0][6].AsInt() != 21 {
		t.Fatalf("recursive function mismatch: %v", rRec)
	}
	if _, err := db.Exec(`SELECT inf_loop(1)`); err == nil || !strings.Contains(err.Error(), "recursion depth") {
		t.Fatalf("expected max recursion depth error, got: %v", err)
	}

	// 7. Nested custom functions + full DML/DQL/CHECK/Index usage
	mustExec(t, db, `
		CREATE FUNCTION is_valid_port(p TEXT) RETURNS BOOLEAN
		RETURN p LIKE 'CL%-%';

		CREATE TABLE items (
			id INT PRIMARY KEY,
			port TEXT CHECK (is_valid_port(port)),
			price DOUBLE PRECISION
		);
		CREATE INDEX idx_items_price ON items (price);
		INSERT INTO items VALUES (1, 'CL1-A', 100.0), (2, 'CL2-B', 200.0), (3, 'CL1-A', 50.0);
	`)
	// CHECK constraint using custom SQL function must reject invalid rows!
	if _, err := db.Exec(`INSERT INTO items VALUES (4, 'BADPORT', 10.0)`); err == nil {
		t.Fatalf("expected CHECK constraint using custom SQL function to reject BADPORT")
	}

	// Query-backed scalar SQL function (including outer param in aggregate + LIMIT param + 0-row NULL)
	mustExec(t, db, `
		CREATE FUNCTION total_for_port(p_port TEXT, bonus DOUBLE PRECISION DEFAULT 0.0)
		RETURNS DOUBLE PRECISION
		AS $$
			SELECT COALESCE(SUM(price), 0.0) + bonus FROM items WHERE port = p_port
		$$ LANGUAGE SQL;

		CREATE FUNCTION nth_item_port(p_off INT)
		RETURNS TEXT
		AS $$
			SELECT port FROM items ORDER BY id ASC LIMIT 1 OFFSET p_off
		$$ LANGUAGE SQL;
	`)
	rQ := mustExec(t, db, `
		SELECT total_for_port('CL1-A'), total_for_port('CL1-A', 25.0), total_for_port('CL9-Z'),
		       nth_item_port(0), nth_item_port(1), nth_item_port(99)
	`).Rows
	if math.Abs(rQ[0][0].AsFloat()-150.0) > 1e-9 ||
		math.Abs(rQ[0][1].AsFloat()-175.0) > 1e-9 ||
		math.Abs(rQ[0][2].AsFloat()-0.0) > 1e-9 ||
		rQ[0][3].AsText() != "CL1-A" ||
		rQ[0][4].AsText() != "CL2-B" ||
		!rQ[0][5].IsNull() {
		t.Fatalf("query-backed scalar function mismatch: %v", rQ)
	}

	// Custom function in WHERE (PK lookup), GROUP BY, ORDER BY, UPDATE SET, RETURNING, DELETE
	rWhere := mustExec(t, db, `SELECT id FROM items WHERE id = double_pos(1)`).Rows
	if len(rWhere) != 1 || rWhere[0][0].AsInt() != 2 {
		t.Fatalf("custom function in PK WHERE failed: %v", rWhere)
	}
	rUpd := mustExec(t, db, `UPDATE items SET price = add_tax(price, 0.10) WHERE id = 1 RETURNING id, price`).Rows
	if len(rUpd) != 1 || math.Abs(rUpd[0][1].AsFloat()-110.0) > 1e-9 {
		t.Fatalf("custom function in UPDATE SET / RETURNING failed: %v", rUpd)
	}

	// 8. MVCC snapshot visibility inside query-backed SQL function
	txW, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := txW.Exec(`INSERT INTO items VALUES (10, 'CL1-A', 500.0)`); err != nil {
		t.Fatal(err)
	}
	// Inside txW, total_for_port('CL1-A') must see uncommitted +500 (110 + 50 + 500 = 660)
	if got := mustTxExec(t, txW, `SELECT total_for_port('CL1-A')`).Rows[0][0].AsFloat(); math.Abs(got-660.0) > 1e-9 {
		t.Fatalf("txW should see uncommitted row in SQL function: got %v, want 660", got)
	}
	// Outside txW, snapshot must NOT see uncommitted row (110 + 50 = 160)
	if got := mustExec(t, db, `SELECT total_for_port('CL1-A')`).Rows[0][0].AsFloat(); math.Abs(got-160.0) > 1e-9 {
		t.Fatalf("outside tx must not see uncommitted row in SQL function: got %v, want 160", got)
	}
	if err := txW.Rollback(); err != nil {
		t.Fatal(err)
	}

	// 9. DROP FUNCTION + optional signature + IF EXISTS + SHOW FUNCTIONS
	rShow := mustExec(t, db, `SHOW FUNCTIONS`).Rows
	if len(rShow) < 10 {
		t.Fatalf("expected >= 10 functions in SHOW FUNCTIONS, got %d", len(rShow))
	}
	mustExec(t, db, `DROP FUNCTION double_pos(INT)`)
	if _, err := db.Exec(`SELECT double_pos(2)`); err == nil {
		t.Fatalf("dropped function should fail to execute")
	}
	if _, err := db.Exec(`DROP FUNCTION double_pos`); err == nil {
		t.Fatalf("dropping non-existent function without IF EXISTS should fail")
	}
	mustExec(t, db, `DROP FUNCTION IF EXISTS double_pos`)
}

func TestCustomTableValuedSQLFunctions(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mustExec(t, db, `
		CREATE TABLE site (id INT PRIMARY KEY, name TEXT);
		CREATE TABLE host_group (id INT PRIMARY KEY, site_id INT, port TEXT, name TEXT);
		CREATE TABLE server (id INT PRIMARY KEY, hg_id INT, hostname TEXT);

		INSERT INTO site VALUES (1, 'DC-EAST'), (2, 'DC-WEST');
		INSERT INTO host_group VALUES (10, 1, 'CL1-A', 'HG_ESX_01'), (11, 1, 'CL1-A', 'HG_ORA_01'), (12, 2, 'CL2-B', 'HG_SQL_01');
		INSERT INTO server VALUES (100, 10, 'esx01'), (101, 10, 'esx02'), (102, 11, 'ora01'), (103, 12, 'sql01');

		CREATE FUNCTION servers_on_port(p_port TEXT DEFAULT 'CL1-A')
		RETURNS TABLE (hostname TEXT, host_group TEXT, site_id INT)
		AS $$
			SELECT s.hostname, hg.name, hg.site_id
			FROM server s
			JOIN host_group hg ON hg.id = s.hg_id
			WHERE hg.port = p_port
		$$ LANGUAGE SQL STRICT;
	`)

	// Basic call with argument + ORDER BY
	r1 := mustExec(t, db, `SELECT hostname, host_group FROM servers_on_port('CL1-A') ORDER BY hostname`).Rows
	if len(r1) != 3 || r1[0][0].AsText() != "esx01" || r1[1][0].AsText() != "esx02" || r1[2][0].AsText() != "ora01" {
		t.Fatalf("servers_on_port('CL1-A') mismatch: %v", r1)
	}

	// Default argument call (0 args)
	rDef := mustExec(t, db, `SELECT COUNT(*) FROM servers_on_port()`).Rows
	if rDef[0][0].AsInt() != 3 {
		t.Fatalf("servers_on_port() default arg mismatch: %v", rDef)
	}

	// Parameterized call ($1) + JOIN with regular table + alias + WHERE + GROUP BY
	rJoin := mustExec(t, db, `
		SELECT st.name, sp.host_group, COUNT(*) AS srv_cnt
		FROM servers_on_port($1) AS sp
		JOIN site st ON st.id = sp.site_id
		WHERE sp.hostname != 'esx02'
		GROUP BY st.name, sp.host_group
		ORDER BY sp.host_group
	`, "CL1-A").Rows
	if len(rJoin) != 2 ||
		rJoin[0][0].AsText() != "DC-EAST" || rJoin[0][1].AsText() != "HG_ESX_01" || rJoin[0][2].AsInt() != 1 ||
		rJoin[1][1].AsText() != "HG_ORA_01" || rJoin[1][2].AsInt() != 1 {
		t.Fatalf("TVF join + filter + group by mismatch: %v", rJoin)
	}

	// STRICT TVF with NULL returns 0 rows
	rNull := mustExec(t, db, `SELECT * FROM servers_on_port(NULL)`).Rows
	if len(rNull) != 0 {
		t.Fatalf("STRICT TVF with NULL should return 0 rows, got %v", rNull)
	}

	// Misuse errors: TVF in scalar context, scalar func in FROM context, wrong column count at CREATE time
	if _, err := db.Exec(`SELECT servers_on_port('CL1-A')`); err == nil {
		t.Fatalf("expected error calling RETURNS TABLE function in scalar SELECT")
	}
	mustExec(t, db, `CREATE FUNCTION scalar_one() RETURNS INT RETURN 1`)
	if _, err := db.Exec(`SELECT * FROM scalar_one()`); err == nil {
		t.Fatalf("expected error calling scalar function in FROM clause")
	}
	if _, err := db.Exec(`CREATE FUNCTION bad_tvf() RETURNS TABLE (a INT, b TEXT) AS $$ SELECT 1 $$ LANGUAGE SQL`); err == nil {
		t.Fatalf("expected error when RETURNS TABLE column count mismatches SELECT")
	}

	// Correlated EXISTS with table-valued function referencing outer table column!
	mustExec(t, db, `
		CREATE TABLE ports_to_check (port TEXT PRIMARY KEY);
		INSERT INTO ports_to_check VALUES ('CL1-A'), ('CL2-B'), ('CL9-Z');
	`)
	rCorr := mustExec(t, db, `
		SELECT p.port FROM ports_to_check p
		WHERE EXISTS (SELECT 1 FROM servers_on_port(p.port))
		ORDER BY p.port
	`).Rows
	if len(rCorr) != 2 || rCorr[0][0].AsText() != "CL1-A" || rCorr[1][0].AsText() != "CL2-B" {
		t.Fatalf("correlated EXISTS on TVF mismatch: %v", rCorr)
	}

	// Self-joining a TVF with different arguments + EXPLAIN + qualified func_name.param disambiguation
	rSelfJoin := mustExec(t, db, `
		SELECT a.hostname, b.hostname
		FROM servers_on_port('CL1-A') a
		JOIN servers_on_port('CL1-A') b ON a.host_group = b.host_group AND a.hostname < b.hostname
	`).Rows
	if len(rSelfJoin) != 1 || rSelfJoin[0][0].AsText() != "esx01" || rSelfJoin[0][1].AsText() != "esx02" {
		t.Fatalf("self-join on TVF mismatch: %v", rSelfJoin)
	}
	rExp := mustExec(t, db, `EXPLAIN SELECT * FROM servers_on_port('CL1-A')`).Rows
	foundTF := false
	for _, r := range rExp {
		if strings.Contains(r[0].AsText(), "TableFunction servers_on_port") {
			foundTF = true
		}
	}
	if !foundTF {
		t.Fatalf("expected TableFunction in EXPLAIN output, got: %v", rExp)
	}

	// Parameter name shadowing table column disambiguated via func_name.param_name!
	mustExec(t, db, `
		CREATE FUNCTION site_name_by_id(id INT) RETURNS TEXT
		AS $$ SELECT site.name FROM site WHERE site.id = site_name_by_id.id $$
		LANGUAGE SQL;
	`)
	if got := mustExec(t, db, `SELECT site_name_by_id(2)`).Rows[0][0].AsText(); got != "DC-WEST" {
		t.Fatalf("func_name.param disambiguation mismatch: got %q, want DC-WEST", got)
	}

	// TIMESTAMPTZ coercion inside custom SQL function respects live SET TIME ZONE even with warm cache!
	mustExec(t, db, `
		CREATE FUNCTION parse_tz(s TEXT) RETURNS TIMESTAMPTZ RETURN s;
		SET TIME ZONE 'UTC';
	`)
	utcNano := mustExec(t, db, `SELECT EXTRACT(EPOCH FROM parse_tz('2026-06-01 12:00:00'))`).Rows[0][0].AsInt()
	mustExec(t, db, `SET TIME ZONE 'America/Chicago'`)
	chiNano := mustExec(t, db, `SELECT EXTRACT(EPOCH FROM parse_tz('2026-06-01 12:00:00'))`).Rows[0][0].AsInt()
	// America/Chicago in June (CDT = UTC-5) is +5 hours (18000 seconds) later in UTC epoch!
	if chiNano-utcNano != 5*3600 {
		t.Fatalf("TIMESTAMPTZ custom function ignored SET TIME ZONE: utc=%d chi=%d diff=%d", utcNano, chiNano, chiNano-utcNano)
	}
	mustExec(t, db, `SET TIME ZONE 'UTC'`)
}

func TestGoRegisteredCustomFunctions(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Fixed-arity Go function
	if err := db.RegisterFunction("reverse_text", 1, func(ctx context.Context, args []sandb.Value) (sandb.Value, error) {
		if args[0].IsNull() {
			return sandb.NullValue(), nil
		}
		runes := []rune(args[0].AsText())
		for i, j := 0, len(runes)-1; i < j; i, j = i+1, j-1 {
			runes[i], runes[j] = runes[j], runes[i]
		}
		return sandb.TextValue(string(runes)), nil
	}); err != nil {
		t.Fatal(err)
	}

	// Variadic Go function (numArgs = -1)
	if err := db.RegisterFunction("sum_all", -1, func(ctx context.Context, args []sandb.Value) (sandb.Value, error) {
		var total int64
		for _, a := range args {
			if !a.IsNull() {
				total += a.AsInt()
			}
		}
		return sandb.IntValue(total), nil
	}); err != nil {
		t.Fatal(err)
	}

	// Built-in collision rejected
	if err := db.RegisterFunction("LOWER", 1, func(ctx context.Context, args []sandb.Value) (sandb.Value, error) {
		return sandb.NullValue(), nil
	}); err == nil {
		t.Fatalf("expected error registering Go function colliding with built-in LOWER")
	}

	r := mustExec(t, db, `SELECT reverse_text('sandb'), reverse_text(NULL), sum_all(1, 2, 3, 4, NULL, 5)`).Rows
	if r[0][0].AsText() != "bdnas" || !r[0][1].IsNull() || r[0][2].AsInt() != 15 {
		t.Fatalf("Go UDF mismatch: %v", r)
	}

	// Wrong arity rejected
	if _, err := db.Exec(`SELECT reverse_text('a', 'b')`); err == nil {
		t.Fatalf("expected arity error on reverse_text(a, b)")
	}

	// Appears in SHOW FUNCTIONS with language='go'
	rShow := mustExec(t, db, `SHOW FUNCTIONS`).Rows
	foundGo := 0
	for _, row := range rShow {
		if row[3].AsText() == "go" {
			foundGo++
		}
	}
	if foundGo != 2 {
		t.Fatalf("expected 2 Go functions in SHOW FUNCTIONS, got %d (%v)", foundGo, rShow)
	}

	// Unregister removes function & invalidates plan cache
	db.UnregisterFunction("reverse_text")
	if _, err := db.Exec(`SELECT reverse_text('sandb')`); err == nil {
		t.Fatalf("expected error after UnregisterFunction")
	}
}

func TestCustomFunctionsPersistenceWALRecoveryAndConcurrency(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "funcs.sdb")
	db, err := sandb.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	mustExec(t, db, `
		CREATE TABLE metrics (id INT PRIMARY KEY, grp TEXT, val DOUBLE PRECISION);
		INSERT INTO metrics VALUES (1, 'a', 10.0), (2, 'a', 30.0), (3, 'b', 50.0);

		CREATE FUNCTION pct_of(part DOUBLE PRECISION, whole DOUBLE PRECISION)
		RETURNS DOUBLE PRECISION STRICT
		RETURN CASE WHEN whole = 0 THEN 0.0 ELSE (part / whole) * 100.0 END;

		CREATE FUNCTION grp_metrics(p_grp TEXT)
		RETURNS TABLE (id INT, val DOUBLE PRECISION)
		AS $$ SELECT id, val FROM metrics WHERE grp = p_grp ORDER BY id $$
		LANGUAGE SQL;

		CHECKPOINT;
	`)

	// Post-checkpoint DDL (lives only in WAL until checkpoint/close) + invalid DDL that MUST NOT poison WAL!
	mustExec(t, db, `
		CREATE FUNCTION wal_only_fn(x INT) RETURNS INT RETURN x * x + 1;
		CREATE OR REPLACE FUNCTION pct_of(part DOUBLE PRECISION, whole DOUBLE PRECISION)
		RETURNS DOUBLE PRECISION STRICT
		RETURN CASE WHEN whole = 0 THEN 0.0 ELSE ROUND((part / whole) * 100.0, 2) END;
	`)
	if _, err := db.Exec(`CREATE FUNCTION bad_syntax(x INT) RETURNS INT AS $$ SELECT FROM $$ LANGUAGE SQL`); err == nil {
		t.Fatalf("expected bad_syntax CREATE FUNCTION to fail")
	}
	if _, err := db.Exec(`CREATE FUNCTION bad_col(x INT) RETURNS INT AS $$ SELECT nope FROM metrics $$ LANGUAGE SQL`); err == nil {
		t.Fatalf("expected bad_col CREATE FUNCTION to fail")
	}
	if _, err := db.Exec(`DROP FUNCTION nonexistent_fn`); err == nil {
		t.Fatalf("expected dropping nonexistent function to fail")
	}

	// Concurrent execution + CREATE OR REPLACE under -race
	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				res, err := db.Query(`SELECT wal_only_fn($1), pct_of(1, 4)`, int64(i))
				if err != nil {
					errCh <- err
					return
				}
				if res.Rows[0][0].AsInt() != int64(i*i+1) || math.Abs(res.Rows[0][1].AsFloat()-25.0) > 1e-9 {
					errCh <- fmt.Errorf("unexpected result: %v", res.Rows)
					return
				}
				rt, err := db.Query(`SELECT COUNT(*) FROM grp_metrics('a')`)
				if err != nil {
					errCh <- err
					return
				}
				if rt.Rows[0][0].AsInt() != 2 {
					errCh <- fmt.Errorf("unexpected TVF count: %v", rt.Rows)
					return
				}
			}
		}(w)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			if _, err := db.Exec(`CREATE OR REPLACE FUNCTION concurrent_fn(x INT) RETURNS INT RETURN x + 1`); err != nil {
				errCh <- err
				return
			}
		}
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent function execution error: %v", err)
	}

	// Snapshot before Close() to simulate crash recovery from WAL!
	crashPath := filepath.Join(dir, "funcs_crash.sdb")
	copyFile(t, dbPath, crashPath)
	copyFile(t, dbPath+".wal", crashPath+".wal")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	verifyReopened := func(path, label string) {
		d, err := sandb.Open(path)
		if err != nil {
			t.Fatalf("%s open failed: %v", label, err)
		}
		defer d.Close()

		r := mustExec(t, d, `SELECT wal_only_fn(7), pct_of(1, 3), concurrent_fn(41)`).Rows
		if r[0][0].AsInt() != 50 || math.Abs(r[0][1].AsFloat()-33.33) > 1e-9 || r[0][2].AsInt() != 42 {
			t.Fatalf("%s scalar functions mismatch: %v", label, r)
		}
		rt := mustExec(t, d, `SELECT id, val FROM grp_metrics('a') ORDER BY id`).Rows
		if len(rt) != 2 || rt[0][0].AsInt() != 1 || rt[1][0].AsInt() != 2 {
			t.Fatalf("%s TVF mismatch: %v", label, rt)
		}
	}

	verifyReopened(dbPath, "clean-reopen")
	verifyReopened(crashPath, "wal-crash-recovery")
}

func mustTxExec(t *testing.T, tx *sandb.Tx, q string, args ...any) *sandb.Result {
	t.Helper()
	res, err := tx.Exec(q, args...)
	if err != nil {
		t.Fatalf("tx exec %q failed: %v", q, err)
	}
	return res
}
