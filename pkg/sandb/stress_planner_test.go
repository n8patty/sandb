package sandb

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"sandb/internal/engine"
)

// Queries for which the planner or executor returned wrong rows. The expected results were
// checked against PostgreSQL.
func TestRobustPlannerResults(t *testing.T) {
	db := mustOpen(t, ":memory:")
	mustExec(t, db, `
		CREATE TABLE a (id INTEGER PRIMARY KEY, x INTEGER, y INTEGER);
		CREATE TABLE o (id INTEGER PRIMARY KEY, lim INTEGER);
		INSERT INTO a VALUES (1,1,10),(2,1,20),(3,2,35),(4,3,40);
		INSERT INTO o VALUES (1,1),(2,2),(3,99);`)

	for _, tc := range []struct{ name, query, want string }{
		{"different CASE aggregates are not shared",
			"SELECT COUNT(CASE WHEN x=1 THEN 1 END), COUNT(CASE WHEN x>1 THEN 1 END), COUNT(CASE WHEN x>5 THEN 1 END) FROM a", "2,2,0"},
		{"different subquery aggregates are not shared",
			"SELECT SUM((SELECT lim FROM o WHERE o.id=1)), SUM((SELECT lim FROM o WHERE o.id=2)) FROM a", "4,8"},
		{"identical expressions still match GROUP BY",
			"SELECT CASE WHEN x=1 THEN 1 ELSE 0 END, COUNT(*) FROM a GROUP BY CASE WHEN x=1 THEN 1 ELSE 0 END ORDER BY 1", "0,2;1,2"},
		{"row-dependent CASE is not an index bound",
			"SELECT id FROM a WHERE id = CASE WHEN x=1 THEN id ELSE 99 END ORDER BY id", "1;2"},
		{"aggregate inside IN", "SELECT SUM(x) IN (7,8) FROM a", "true"},
		{"aggregate inside LIKE", "SELECT CAST(COUNT(*) AS TEXT) LIKE '4%' FROM a", "true"},
		{"correlated subquery in HAVING",
			"SELECT o.id FROM o WHERE EXISTS (SELECT 1 FROM a GROUP BY a.x HAVING COUNT(*) IN (SELECT 2 FROM a a2 WHERE a2.x = o.lim)) ORDER BY o.id", "1;2"},
		{"scalar subquery on a grouped column",
			"SELECT a.x, SUM(a.y), (SELECT lim FROM o WHERE o.id = a.x) FROM a GROUP BY a.x ORDER BY a.x", "1,30,1;2,35,2;3,40,99"},
		{"row equality in ON",
			"SELECT a.id, o.id FROM a JOIN o ON (a.x, a.y) = (o.id, 35)", "3,2"},
		{"row inequality in outer join ON",
			"SELECT o.id, a.id FROM o LEFT JOIN a ON a.id = o.id AND (a.x, a.y) <> (1, 10) ORDER BY o.id", "1,NULL;2,2;3,3"},
		{"LIMIT NULL means no limit", "SELECT id FROM o ORDER BY id LIMIT NULL", "1;2;3"},
	} {
		r, err := db.Query(tc.query)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		var rows []string
		for _, row := range r.Rows {
			var vals []string
			for _, v := range row {
				vals = append(vals, v.String())
			}
			rows = append(rows, strings.Join(vals, ","))
		}
		if got := strings.Join(rows, ";"); !strings.EqualFold(got, tc.want) {
			t.Errorf("%s: got %s, want %s", tc.name, got, tc.want)
		}
	}

	if _, err := db.Query("SELECT x, (SELECT lim FROM o WHERE o.id = a.y) FROM a GROUP BY x"); err == nil {
		t.Error("subquery may not reference an ungrouped column")
	}
}

// An upsert must not report a UNIQUE violation for a row that a concurrent session is
// deleting or renaming.
func TestRobustUpsertVersusDelete(t *testing.T) {
	db := mustOpen(t, ":memory:")
	mustExec(t, db, "CREATE TABLE c (id INTEGER GENERATED ALWAYS AS IDENTITY PRIMARY KEY, k TEXT UNIQUE NOT NULL, v INTEGER)")
	stop := make(chan struct{})
	var churn, wg sync.WaitGroup
	churn.Add(1)
	go func() {
		defer churn.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if i%2 == 0 {
				_, _ = db.Exec("DELETE FROM c WHERE k = 'hot'")
			} else {
				_, _ = db.Exec("UPDATE c SET k = $1 WHERE k = 'hot'", fmt.Sprintf("old%d", i))
			}
		}
	}()
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				if _, err := db.Exec("INSERT INTO c (k, v) VALUES ('hot', 1) ON CONFLICT (k) DO UPDATE SET v = c.v + 1"); err != nil {
					if strings.Contains(err.Error(), "UNIQUE") {
						t.Errorf("upsert %d: %v", i, err)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	close(stop)
	churn.Wait()
}

// Drivers parse completion tags to report affected rows, and psql to track savepoints.
func TestRobustCommandTags(t *testing.T) {
	db := mustOpen(t, ":memory:")
	sess := engine.NewSession()
	defer sess.Close(db.eng)
	for _, tc := range []struct{ query, tag string }{
		{"CREATE TABLE t (id INTEGER PRIMARY KEY)", "CREATE TABLE"},
		{"BEGIN", "BEGIN"},
		{"INSERT INTO t VALUES (1), (2), (3)", "INSERT 0 3"},
		{"SAVEPOINT s", "SAVEPOINT"},
		{"DELETE FROM t WHERE id > 1 RETURNING id", "DELETE 2"},
		{"ROLLBACK TO SAVEPOINT s", "ROLLBACK"},
		{"RELEASE SAVEPOINT s", "RELEASE"},
		{"COMMIT", "COMMIT"},
		{"UPDATE t SET id = id + 10", "UPDATE 3"},
		{"SELECT * FROM t", "SELECT 3"},
	} {
		r, err := db.eng.Exec(context.Background(), sess, tc.query, nil)
		if err != nil {
			t.Fatalf("%s: %v", tc.query, err)
		}
		if r.CommandTag != tc.tag {
			t.Errorf("%s: tag %q, want %q", tc.query, r.CommandTag, tc.tag)
		}
	}
}
