package sandb_test

import (
	"fmt"
	"math"
	"math/rand"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"sandb/internal/types"
	"sandb/pkg/sandb"
)

// canonicalRowStr formats a result row deterministically for multiset comparison.
func canonicalRowStr(r sandb.Row) string {
	parts := make([]string, len(r))
	for i, v := range r {
		if v.IsNull() {
			parts[i] = "<NULL>"
		} else if v.Type == types.TypeFloat {
			f := v.AsFloat()
			if f == 0 {
				f = 0
			}
			parts[i] = fmt.Sprintf("F:%.9g", f)
		} else {
			parts[i] = fmt.Sprintf("%s:%s", v.Type.String(), v.String())
		}
	}
	return strings.Join(parts, "|")
}

func sortedCanonicalRows(rows []sandb.Row) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = canonicalRowStr(r)
	}
	sort.Strings(out)
	return out
}

func orderedCanonicalRows(rows []sandb.Row) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = canonicalRowStr(r)
	}
	return out
}

func assertSameMultiset(t *testing.T, label string, got, want []sandb.Row) {
	t.Helper()
	g := sortedCanonicalRows(got)
	w := sortedCanonicalRows(want)
	if !reflect.DeepEqual(g, w) {
		t.Fatalf("%s multiset mismatch:\n got (%d rows): %v\nwant (%d rows): %v", label, len(g), g[:min(len(g), 15)], len(w), w[:min(len(w), 15)])
	}
}

func assertSameOrdered(t *testing.T, label string, got, want []sandb.Row) {
	t.Helper()
	g := orderedCanonicalRows(got)
	w := orderedCanonicalRows(want)
	if !reflect.DeepEqual(g, w) {
		t.Fatalf("%s ordered mismatch:\n got (%d rows): %v\nwant (%d rows): %v", label, len(g), g[:min(len(g), 15)], len(w), w[:min(len(w), 15)])
	}
}

// =============================================================================
// 1. DIFFERENTIAL JOIN ORACLE (INNER, LEFT, RIGHT, FULL, CROSS, 3-WAY, SELF,
//    HashJoin, IndexNLJ, NestedLoopJoin, NULL keys, duplicates, cross-type keys)
// =============================================================================

func TestStressJoinAccuracyAgainstOracle(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Create small left table, medium right table, and large indexed table to trigger
	// ALL three join algorithms: HashJoin (both build directions), IndexNLJ (PK & secondary), and NestedLoopJoin!
	mustExec(t, db, `
		CREATE TABLE a (id INT PRIMARY KEY, k INT, fk DOUBLE PRECISION, tag TEXT, x INT);
		CREATE TABLE b (id INT PRIMARY KEY, k INT, fk DOUBLE PRECISION, tag TEXT, y INT);
		CREATE TABLE big_r (id INT PRIMARY KEY, k INT, tag TEXT, y INT);
		CREATE INDEX idx_big_r_k ON big_r (k);
		CREATE TABLE c (id INT PRIMARY KEY, k INT, z INT);
	`)

	type rowA struct {
		id  int64
		k   *int64
		fk  *float64
		tag *string
		x   int64
	}
	type rowB struct {
		id  int64
		k   *int64
		fk  *float64
		tag *string
		y   int64
	}
	type rowC struct {
		id int64
		k  *int64
		z  int64
	}

	rng := rand.New(rand.NewSource(42))
	intPtr := func(v int64) *int64 { return &v }
	fltPtr := func(v float64) *float64 { return &v }
	strPtr := func(v string) *string { return &v }

	var aRows []rowA
	var bRows []rowB
	var bigRows []rowB
	var cRows []rowC

	tags := []string{"red", "blue", "green", ""}
	// Populate a (25 rows, including duplicate keys, NULL keys, fractional floats 1.5, 2.0, -1.5)
	for i := 1; i <= 25; i++ {
		var k *int64
		var fk *float64
		var tg *string
		switch i % 6 {
		case 0:
			// NULL k and NULL fk
		case 1:
			k = intPtr(int64(i % 7))
			fk = fltPtr(float64(i%7) + 0.5) // fractional! Must NOT join integer k!
		default:
			kv := int64(rng.Intn(10) - 2) // includes negatives & duplicates
			k = intPtr(kv)
			fk = fltPtr(float64(kv))
		}
		if i%5 != 0 {
			tg = strPtr(tags[rng.Intn(len(tags))])
		}
		ra := rowA{id: int64(i), k: k, fk: fk, tag: tg, x: int64(rng.Intn(20))}
		aRows = append(aRows, ra)
		_, err := db.Exec(`INSERT INTO a VALUES ($1, $2, $3, $4, $5)`,
			ra.id, nullableInt(ra.k), nullableFloat(ra.fk), nullableStr(ra.tag), ra.x)
		if err != nil {
			t.Fatal(err)
		}
	}

	// Populate b (35 rows, overlapping + non-overlapping keys, NULLs, duplicates)
	for i := 1; i <= 35; i++ {
		var k *int64
		var fk *float64
		var tg *string
		if i%5 != 0 {
			kv := int64(rng.Intn(12) - 2)
			k = intPtr(kv)
			fk = fltPtr(float64(kv))
		}
		if i%4 != 0 {
			tg = strPtr(tags[rng.Intn(len(tags))])
		}
		rb := rowB{id: int64(i), k: k, fk: fk, tag: tg, y: int64(rng.Intn(20))}
		bRows = append(bRows, rb)
		_, err := db.Exec(`INSERT INTO b VALUES ($1, $2, $3, $4, $5)`,
			rb.id, nullableInt(rb.k), nullableFloat(rb.fk), nullableStr(rb.tag), rb.y)
		if err != nil {
			t.Fatal(err)
		}
	}

	// Populate big_r (400 rows so optimizer picks IndexNestedLoopJoin when joining small a -> big_r!)
	for i := 1; i <= 400; i++ {
		var k *int64
		var tg *string
		if i%10 != 0 {
			kv := int64(i % 15)
			k = intPtr(kv)
		}
		if i%3 != 0 {
			tg = strPtr(tags[i%len(tags)])
		}
		rb := rowB{id: int64(i), k: k, tag: tg, y: int64(i % 25)}
		bigRows = append(bigRows, rb)
		_, err := db.Exec(`INSERT INTO big_r VALUES ($1, $2, $3, $4)`,
			rb.id, nullableInt(rb.k), nullableStr(rb.tag), rb.y)
		if err != nil {
			t.Fatal(err)
		}
	}

	// Populate c (20 rows)
	for i := 1; i <= 20; i++ {
		var k *int64
		if i%4 != 0 {
			kv := int64(rng.Intn(8))
			k = intPtr(kv)
		}
		rc := rowC{id: int64(i), k: k, z: int64(rng.Intn(10))}
		cRows = append(cRows, rc)
		_, err := db.Exec(`INSERT INTO c VALUES ($1, $2, $3)`, rc.id, nullableInt(rc.k), rc.z)
		if err != nil {
			t.Fatal(err)
		}
	}
	mustExec(t, db, `ANALYZE`)

	// Oracle helper for 2-way join between aRows and any right slice
	runJoinOracle := func(
		right []rowB,
		joinType string,
		matchFn func(ra rowA, rb rowB) bool,
		whereFn func(ra *rowA, rb *rowB) bool,
	) []sandb.Row {
		var out []sandb.Row
		rHit := make([]bool, len(right))
		for i := range aRows {
			ra := aRows[i]
			lHit := false
			for j := range right {
				rb := right[j]
				if matchFn(ra, rb) {
					lHit = true
					rHit[j] = true
					if whereFn == nil || whereFn(&ra, &rb) {
						out = append(out, sandb.Row{types.IntValue(ra.id), types.IntValue(rb.id)})
					}
				}
			}
			if !lHit && (joinType == "LEFT" || joinType == "FULL") {
				if whereFn == nil || whereFn(&ra, nil) {
					out = append(out, sandb.Row{types.IntValue(ra.id), types.NullValue()})
				}
			}
		}
		if joinType == "RIGHT" || joinType == "FULL" {
			for j := range right {
				if !rHit[j] {
					rb := right[j]
					if whereFn == nil || whereFn(nil, &rb) {
						out = append(out, sandb.Row{types.NullValue(), types.IntValue(rb.id)})
					}
				}
			}
		}
		return out
	}

	// Test all 4 join types on equi-key with NULLs & duplicates
	for _, jt := range []string{"INNER", "LEFT", "RIGHT", "FULL"} {
		sqlJT := jt + " JOIN"
		if jt == "FULL" {
			sqlJT = "FULL OUTER JOIN"
		}
		q := fmt.Sprintf("SELECT a.id, b.id FROM a %s b ON a.k = b.k", sqlJT)
		got := mustExec(t, db, q).Rows
		want := runJoinOracle(bRows, jt, func(ra rowA, rb rowB) bool {
			return ra.k != nil && rb.k != nil && *ra.k == *rb.k
		}, nil)
		assertSameMultiset(t, q, got, want)

		// Equi-key + non-equi residual ON condition (tests matched flag tracking!)
		qRes := fmt.Sprintf("SELECT a.id, b.id FROM a %s b ON a.k = b.k AND a.x < b.y", sqlJT)
		gotRes := mustExec(t, db, qRes).Rows
		wantRes := runJoinOracle(bRows, jt, func(ra rowA, rb rowB) bool {
			return ra.k != nil && rb.k != nil && *ra.k == *rb.k && ra.x < rb.y
		}, nil)
		assertSameMultiset(t, qRes, gotRes, wantRes)

		// Pure non-equi join (triggers NestedLoopJoin!)
		qNL := fmt.Sprintf("SELECT a.id, b.id FROM a %s b ON a.x = b.y + 1 AND a.id <= 10 AND b.id <= 12", sqlJT)
		gotNL := mustExec(t, db, qNL).Rows
		wantNL := runJoinOracle(bRows, jt, func(ra rowA, rb rowB) bool {
			return ra.x == rb.y+1 && ra.id <= 10 && rb.id <= 12
		}, nil)
		assertSameMultiset(t, qNL, gotNL, wantNL)

		// Composite join keys (k + tag) with NULLs in either column
		qComp := fmt.Sprintf("SELECT a.id, b.id FROM a %s b ON a.k = b.k AND a.tag = b.tag", sqlJT)
		gotComp := mustExec(t, db, qComp).Rows
		wantComp := runJoinOracle(bRows, jt, func(ra rowA, rb rowB) bool {
			return ra.k != nil && rb.k != nil && *ra.k == *rb.k && ra.tag != nil && rb.tag != nil && *ra.tag == *rb.tag
		}, nil)
		assertSameMultiset(t, qComp, gotComp, wantComp)
	}

	// Test IndexNestedLoopJoin paths (small a joined to 400-row indexed big_r)!
	// 1. Float key joining INT PK (fractional 1.5 MUST NOT match integer 1!)
	qFltPK := `SELECT a.id, r.id FROM a INNER JOIN big_r r ON a.fk = r.id`
	gotFltPK := mustExec(t, db, qFltPK).Rows
	wantFltPK := runJoinOracle(bigRows, "INNER", func(ra rowA, rb rowB) bool {
		return ra.fk != nil && *ra.fk == float64(rb.id)
	}, nil)
	assertSameMultiset(t, "IndexNLJ float=int PK", gotFltPK, wantFltPK)

	// 2. Float key LEFT JOIN INT secondary index
	qFltIdx := `SELECT a.id, r.id FROM a LEFT JOIN big_r r ON a.fk = r.k`
	gotFltIdx := mustExec(t, db, qFltIdx).Rows
	wantFltIdx := runJoinOracle(bigRows, "LEFT", func(ra rowA, rb rowB) bool {
		return ra.fk != nil && rb.k != nil && *ra.fk == float64(*rb.k)
	}, nil)
	assertSameMultiset(t, "IndexNLJ float=int secondary idx LEFT", gotFltIdx, wantFltIdx)

	// 3. Duplicate equi-join predicate on SAME right PK column: a.id = r.id AND a.x = r.id!
	qDupKey := `SELECT a.id, r.id FROM a INNER JOIN big_r r ON a.id = r.id AND a.x = r.id`
	gotDupKey := mustExec(t, db, qDupKey).Rows
	wantDupKey := runJoinOracle(bigRows, "INNER", func(ra rowA, rb rowB) bool {
		return ra.id == rb.id && ra.x == rb.id
	}, nil)
	assertSameMultiset(t, "IndexNLJ duplicate right PK col", gotDupKey, wantDupKey)

	// 4. Duplicate equi-join predicate on SAME right secondary index column!
	qDupIdx := `SELECT a.id, r.id FROM a LEFT JOIN big_r r ON a.k = r.k AND a.x = r.k`
	gotDupIdx := mustExec(t, db, qDupIdx).Rows
	wantDupIdx := runJoinOracle(bigRows, "LEFT", func(ra rowA, rb rowB) bool {
		return ra.k != nil && rb.k != nil && *ra.k == *rb.k && ra.x == *rb.k
	}, nil)
	assertSameMultiset(t, "IndexNLJ duplicate right idx col LEFT", gotDupIdx, wantDupIdx)

	// 5. LEFT JOIN with right-side predicate in ON vs WHERE (classic SQL trap!)
	qLeftOn := `SELECT a.id, b.id FROM a LEFT JOIN b ON a.k = b.k AND b.tag = 'red'`
	gotLeftOn := mustExec(t, db, qLeftOn).Rows
	wantLeftOn := runJoinOracle(bRows, "LEFT", func(ra rowA, rb rowB) bool {
		return ra.k != nil && rb.k != nil && *ra.k == *rb.k && rb.tag != nil && *rb.tag == "red"
	}, nil)
	assertSameMultiset(t, "LEFT JOIN filter in ON", gotLeftOn, wantLeftOn)

	qLeftWhere := `SELECT a.id, b.id FROM a LEFT JOIN b ON a.k = b.k WHERE b.id IS NULL`
	gotLeftWhere := mustExec(t, db, qLeftWhere).Rows
	wantLeftWhere := runJoinOracle(bRows, "LEFT", func(ra rowA, rb rowB) bool {
		return ra.k != nil && rb.k != nil && *ra.k == *rb.k
	}, func(ra *rowA, rb *rowB) bool {
		return rb == nil
	})
	assertSameMultiset(t, "LEFT JOIN anti-join WHERE b.id IS NULL", gotLeftWhere, wantLeftWhere)

	// 6. Mixed qualified + unqualified predicate in WHERE with OR (tests predicate pushdown bug!)
	qMixedOr := `SELECT a.id, b.id FROM a INNER JOIN b ON a.k = b.k WHERE a.x > 15 OR y > 15`
	gotMixedOr := mustExec(t, db, qMixedOr).Rows
	wantMixedOr := runJoinOracle(bRows, "INNER", func(ra rowA, rb rowB) bool {
		return ra.k != nil && rb.k != nil && *ra.k == *rb.k
	}, func(ra *rowA, rb *rowB) bool {
		return ra.x > 15 || rb.y > 15
	})
	assertSameMultiset(t, "INNER JOIN WHERE qualified OR unqualified", gotMixedOr, wantMixedOr)

	// 7. 3-way mixed join: a LEFT JOIN b INNER JOIN c with WHERE across a and c!
	q3Way := `SELECT a.id, b.id, c.id FROM a LEFT JOIN b ON a.k = b.k INNER JOIN c ON a.k = c.k WHERE a.x > 5 AND c.z < 7`
	got3Way := mustExec(t, db, q3Way).Rows
	var want3Way []sandb.Row
	for _, ra := range aRows {
		// Step 1: a LEFT JOIN b
		var ab []struct {
			a rowA
			b *rowB
		}
		hit := false
		for j := range bRows {
			rb := bRows[j]
			if ra.k != nil && rb.k != nil && *ra.k == *rb.k {
				hit = true
				cp := rb
				ab = append(ab, struct {
					a rowA
					b *rowB
				}{ra, &cp})
			}
		}
		if !hit {
			ab = append(ab, struct {
				a rowA
				b *rowB
			}{ra, nil})
		}
		// Step 2: INNER JOIN c + WHERE
		for _, pair := range ab {
			for _, rc := range cRows {
				if pair.a.k != nil && rc.k != nil && *pair.a.k == *rc.k {
					if pair.a.x > 5 && rc.z < 7 {
						bv := types.NullValue()
						if pair.b != nil {
							bv = types.IntValue(pair.b.id)
						}
						want3Way = append(want3Way, sandb.Row{types.IntValue(pair.a.id), bv, types.IntValue(rc.id)})
					}
				}
			}
		}
	}
	assertSameMultiset(t, "3-way LEFT+INNER join", got3Way, want3Way)

	// 8. Self-join with aliases
	qSelf := `SELECT a1.id, a2.id FROM a a1 INNER JOIN a a2 ON a1.k = a2.k AND a1.id < a2.id`
	gotSelf := mustExec(t, db, qSelf).Rows
	var wantSelf []sandb.Row
	for _, r1 := range aRows {
		for _, r2 := range aRows {
			if r1.k != nil && r2.k != nil && *r1.k == *r2.k && r1.id < r2.id {
				wantSelf = append(wantSelf, sandb.Row{types.IntValue(r1.id), types.IntValue(r2.id)})
			}
		}
	}
	assertSameMultiset(t, "Self-join", gotSelf, wantSelf)

	// 9. JOIN ... USING (k) must allow unqualified SELECT k without ambiguity!
	qUsing := `SELECT k, a.id, b.id FROM a INNER JOIN b USING (k) WHERE a.id <= 10`
	gotUsing := mustExec(t, db, qUsing).Rows
	var wantUsing []sandb.Row
	for _, ra := range aRows {
		if ra.id > 10 {
			continue
		}
		for _, rb := range bRows {
			if ra.k != nil && rb.k != nil && *ra.k == *rb.k {
				wantUsing = append(wantUsing, sandb.Row{types.IntValue(*ra.k), types.IntValue(ra.id), types.IntValue(rb.id)})
			}
		}
	}
	assertSameMultiset(t, "JOIN USING(k) unqualified select", gotUsing, wantUsing)
}

// =============================================================================
// 2. INDEX SCAN vs FULL TABLE SCAN DIFFERENTIAL EQUIVALENCE
//    (PK, ASC index, DESC index, Composite (ASC, DESC), Covering, Float bounds,
//     NULLs, NULLS FIRST/LAST, IN lists, BETWEEN, negative numbers)
// =============================================================================

func TestStressIndexVsFullScanEquivalence(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Two tables with IDENTICAL data:
	// - plain: NO explicit PK, NO secondary indexes (always full table scan + SortOp!)
	// - indexed: explicit PK + ASC + DESC + composite (ASC, DESC) + UNIQUE indexes!
	mustExec(t, db, `
		CREATE TABLE plain   (id INT, a INT, b INT, f DOUBLE PRECISION, s TEXT);
		CREATE TABLE indexed (id INT PRIMARY KEY, a INT, b INT, f DOUBLE PRECISION, s TEXT);
		CREATE INDEX idx_a_asc  ON indexed (a ASC);
		CREATE INDEX idx_b_desc ON indexed (b DESC);
		CREATE INDEX idx_ab     ON indexed (a ASC, b DESC);
		CREATE INDEX idx_f      ON indexed (f ASC);
		CREATE INDEX idx_s      ON indexed (s ASC);
	`)

	rng := rand.New(rand.NewSource(99))
	strs := []string{"", "a", "aa", "ab", "b", "z", "0", "hello", "HELLO", "café"}
	for id := -20; id <= 180; id++ {
		var a, b any
		var f, s any
		if rng.Intn(7) != 0 {
			a = int64(rng.Intn(15) - 5)
		}
		if rng.Intn(7) != 0 {
			b = int64(rng.Intn(20) - 8)
		}
		if rng.Intn(8) != 0 {
			f = float64(rng.Intn(40)-20) / 2.0 // halves: -10.0, -9.5, ..., +9.5
		}
		if rng.Intn(8) != 0 {
			s = strs[rng.Intn(len(strs))]
		}
		if _, err := db.Exec(`INSERT INTO plain VALUES ($1, $2, $3, $4, $5)`, id, a, b, f, s); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO indexed VALUES ($1, $2, $3, $4, $5)`, id, a, b, f, s); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(t, db, `ANALYZE`)

	// Targeted adversarial queries hitting every index/bound/null/sort edge case
	unorderedQueries := []string{
		// Float literals against INT PK / ASC index / DESC index!
		`SELECT id, a, b FROM %s WHERE id < 1.5`,
		`SELECT id, a, b FROM %s WHERE id <= 1.5`,
		`SELECT id, a, b FROM %s WHERE id > 1.5`,
		`SELECT id, a, b FROM %s WHERE id >= 1.5`,
		`SELECT id, a, b FROM %s WHERE id = 1.5`,
		`SELECT id, a, b FROM %s WHERE id = 1.0`,
		`SELECT id, a, b FROM %s WHERE id > -1.5`,
		`SELECT id, a, b FROM %s WHERE id >= -1.5`,
		`SELECT id, a, b FROM %s WHERE id < -1.5`,
		`SELECT id, a, b FROM %s WHERE id <= -1.5`,
		`SELECT id, a, b FROM %s WHERE a < 1.5`,
		`SELECT id, a, b FROM %s WHERE a > -1.5`,
		`SELECT id, a, b FROM %s WHERE b < 1.5`,
		`SELECT id, a, b FROM %s WHERE b > -1.5`,
		`SELECT id, a, b FROM %s WHERE b <= -1.5`,
		`SELECT id, a, b FROM %s WHERE b >= 1.5`,
		`SELECT id, a, b FROM %s WHERE a = 1.5`,
		`SELECT id, a, b FROM %s WHERE b = 2.5`,
		// Covering index scans (only indexed + PK cols) with NULLs
		`SELECT id, a FROM %s WHERE a < 3`,
		`SELECT id, a FROM %s WHERE a <= 3`,
		`SELECT id, a FROM %s WHERE a > -2`,
		`SELECT id, a FROM %s WHERE a >= -2`,
		`SELECT id, b FROM %s WHERE b < 3`,
		`SELECT id, b FROM %s WHERE b <= 3`,
		`SELECT id, b FROM %s WHERE b > -2`,
		`SELECT id, b FROM %s WHERE b >= -2`,
		// Composite (a ASC, b DESC) scans
		`SELECT id, a, b FROM %s WHERE a = 2 AND b > 0`,
		`SELECT id, a, b FROM %s WHERE a = 2 AND b >= 0`,
		`SELECT id, a, b FROM %s WHERE a = 2 AND b < 0`,
		`SELECT id, a, b FROM %s WHERE a = 2 AND b <= 0`,
		`SELECT id, a, b FROM %s WHERE a = 2 AND b BETWEEN -3 AND 5`,
		`SELECT id, a, b FROM %s WHERE a = 2 AND b BETWEEN -3.5 AND 5.5`,
		// Multiple conflicting/redundant bounds on same column
		`SELECT id, a FROM %s WHERE a > -3 AND a > 2 AND a < 8 AND a < 5`,
		`SELECT id, b FROM %s WHERE b > -3 AND b > 2 AND b < 8 AND b < 5`,
		`SELECT id FROM %s WHERE id = 5 AND id = 6`,
		`SELECT id FROM %s WHERE id IN (1, 2, 2, 5, NULL, 999)`,
		`SELECT id, a FROM %s WHERE a IN (-2, 0, 0, 3, NULL)`,
		`SELECT id, b FROM %s WHERE b IN (-2, 0, 3, NULL)`,
		`SELECT id, s FROM %s WHERE s = ''`,
		`SELECT id, s FROM %s WHERE s >= '' AND s <= 'b'`,
		`SELECT id, f FROM %s WHERE f = -0.0`,
		`SELECT id, f FROM %s WHERE f BETWEEN -2.5 AND 2.5`,
		`SELECT id, a FROM %s WHERE a IS NULL`,
		`SELECT id, a FROM %s WHERE a IS NOT NULL AND a != 0`,
		`SELECT id, a FROM %s WHERE NOT (a = 2)`,
		`SELECT id, a FROM %s WHERE a > NULL`,
	}

	for _, tmpl := range unorderedQueries {
		qPlain := fmt.Sprintf(tmpl, "plain")
		qIdx := fmt.Sprintf(tmpl, "indexed")
		want := mustExec(t, db, qPlain).Rows
		got := mustExec(t, db, qIdx).Rows
		assertSameMultiset(t, tmpl, got, want)
	}

	// Ordered queries testing ORDER BY + index sort elimination + NULLS FIRST / NULLS LAST!
	orderedQueries := []string{
		`SELECT id, a FROM %s ORDER BY a ASC NULLS FIRST, id ASC`,
		`SELECT id, a FROM %s ORDER BY a ASC NULLS LAST, id ASC`,
		`SELECT id, a FROM %s ORDER BY a DESC NULLS FIRST, id ASC`,
		`SELECT id, a FROM %s ORDER BY a DESC NULLS LAST, id ASC`,
		`SELECT id, b FROM %s ORDER BY b ASC NULLS FIRST, id ASC`,
		`SELECT id, b FROM %s ORDER BY b ASC NULLS LAST, id ASC`,
		`SELECT id, b FROM %s ORDER BY b DESC NULLS FIRST, id ASC`,
		`SELECT id, b FROM %s ORDER BY b DESC NULLS LAST, id ASC`,
		`SELECT id FROM %s ORDER BY id ASC LIMIT 15 OFFSET 5`,
		`SELECT id FROM %s ORDER BY id DESC LIMIT 15 OFFSET 5`,
		`SELECT id, a, b FROM %s WHERE a = 2 ORDER BY b DESC NULLS LAST, id ASC`,
		`SELECT id, a, b FROM %s WHERE a = 2 ORDER BY b ASC NULLS FIRST, id ASC`,
		`SELECT id, a, b FROM %s WHERE a = 2 ORDER BY b ASC NULLS LAST, id ASC`,
		`SELECT id, a, b FROM %s WHERE a = 2 ORDER BY b DESC NULLS FIRST, id ASC`,
		// Single-column ORDER BY on nullable indexed col (tests pure index order elimination!)
		`SELECT a FROM %s ORDER BY a ASC NULLS LAST LIMIT 25`,
		`SELECT a FROM %s ORDER BY a DESC NULLS FIRST LIMIT 25`,
		`SELECT b FROM %s ORDER BY b ASC NULLS LAST LIMIT 25`,
		`SELECT b FROM %s ORDER BY b DESC NULLS FIRST LIMIT 25`,
	}

	for _, tmpl := range orderedQueries {
		qPlain := fmt.Sprintf(tmpl, "plain")
		qIdx := fmt.Sprintf(tmpl, "indexed")
		want := mustExec(t, db, qPlain).Rows
		got := mustExec(t, db, qIdx).Rows
		assertSameOrdered(t, tmpl, got, want)
	}

	// 250 randomized predicate combinations comparing plain vs indexed!
	ops := []string{"=", "!=", "<", "<=", ">", ">="}
	for i := 0; i < 250; i++ {
		var conds []string
		nCond := 1 + rng.Intn(3)
		for j := 0; j < nCond; j++ {
			colChoice := rng.Intn(5)
			op := ops[rng.Intn(len(ops))]
			switch colChoice {
			case 0:
				conds = append(conds, fmt.Sprintf("id %s %d", op, rng.Intn(220)-25))
			case 1:
				if rng.Intn(4) == 0 {
					conds = append(conds, fmt.Sprintf("a %s %.1f", op, float64(rng.Intn(20)-10)/2.0))
				} else {
					conds = append(conds, fmt.Sprintf("a %s %d", op, rng.Intn(16)-6))
				}
			case 2:
				if rng.Intn(4) == 0 {
					conds = append(conds, fmt.Sprintf("b %s %.1f", op, float64(rng.Intn(20)-10)/2.0))
				} else {
					conds = append(conds, fmt.Sprintf("b %s %d", op, rng.Intn(22)-10))
				}
			case 3:
				conds = append(conds, fmt.Sprintf("f %s %.1f", op, float64(rng.Intn(40)-20)/2.0))
			case 4:
				conds = append(conds, fmt.Sprintf("s %s '%s'", op, strs[rng.Intn(len(strs))]))
			}
		}
		joiner := " AND "
		if rng.Intn(5) == 0 {
			joiner = " OR "
		}
		where := strings.Join(conds, joiner)
		tmpl := "SELECT id, a, b, f, s FROM %s WHERE " + where
		want := mustExec(t, db, fmt.Sprintf(tmpl, "plain")).Rows
		got := mustExec(t, db, fmt.Sprintf(tmpl, "indexed")).Rows
		assertSameMultiset(t, tmpl, got, want)
	}
}

// =============================================================================
// 3. STATE-MACHINE DML ORACLE: INSERT / UPDATE / DELETE / TX OVERLAY /
//    ROLLBACK / PK UPDATES / UNIQUE SWAPS / SECONDARY INDEX SYNC / CRASH RECOVERY
// =============================================================================

func TestStressDMLStateMachineOracle(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "dml_oracle.sdb")

	db, err := sandb.Open(dbPath, sandb.WithSyncMode(sandb.SyncNormal))
	if err != nil {
		t.Fatal(err)
	}

	mustExec(t, db, `
		CREATE TABLE items (
			id INTEGER PRIMARY KEY,
			code TEXT UNIQUE,
			grp INTEGER,
			val INTEGER NOT NULL CHECK (val >= -1000),
			note TEXT
		);
		CREATE INDEX idx_items_grp ON items (grp ASC);
		CREATE INDEX idx_items_val_desc ON items (val DESC);
		CREATE INDEX idx_items_grp_val ON items (grp ASC, val DESC);
	`)

	type modelRow struct {
		id   int64
		code *string
		grp  *int64
		val  int64
		note *string
	}
	cloneModel := func(m map[int64]modelRow) map[int64]modelRow {
		cp := make(map[int64]modelRow, len(m))
		for k, v := range m {
			cp[k] = v
		}
		return cp
	}
	modelToRows := func(m map[int64]modelRow) []sandb.Row {
		out := make([]sandb.Row, 0, len(m))
		for _, r := range m {
			cv := types.NullValue()
			if r.code != nil {
				cv = types.TextValue(*r.code)
			}
			gv := types.NullValue()
			if r.grp != nil {
				gv = types.IntValue(*r.grp)
			}
			nv := types.NullValue()
			if r.note != nil {
				nv = types.TextValue(*r.note)
			}
			out = append(out, sandb.Row{types.IntValue(r.id), cv, gv, types.IntValue(r.val), nv})
		}
		return out
	}

	// Verify DB agrees with Go model across ALL access paths: full scan, PK lookup, ASC index, DESC index, covering index!
	verifyConsistent := func(sess *sandb.Session, label string, m map[int64]modelRow) {
		t.Helper()
		query := func(q string, args ...any) []sandb.Row {
			var res *sandb.Result
			var qerr error
			if sess != nil {
				res, qerr = sess.Query(q, args...)
			} else {
				res, qerr = db.Query(q, args...)
			}
			if qerr != nil {
				t.Fatalf("%s query %q failed: %v", label, q, qerr)
			}
			return res.Rows
		}

		wantAll := modelToRows(m)
		// 1. Full table scan (ASC and DESC!)
		gotAsc := query(`SELECT id, code, grp, val, note FROM items ORDER BY id ASC`)
		gotDesc := query(`SELECT id, code, grp, val, note FROM items ORDER BY id DESC`)
		assertSameMultiset(t, label+" full-asc", gotAsc, wantAll)
		assertSameMultiset(t, label+" full-desc", gotDesc, wantAll)

		// 2. Spot-check PK point lookup & index lookups
		for g := int64(-2); g <= 6; g++ {
			var wantGrp []sandb.Row
			for _, r := range m {
				if r.grp != nil && *r.grp == g {
					wantGrp = append(wantGrp, sandb.Row{types.IntValue(r.id), types.IntValue(r.val)})
				}
			}
			// Covering composite index scan!
			gotGrp := query(`SELECT id, val FROM items WHERE grp = $1`, g)
			assertSameMultiset(t, fmt.Sprintf("%s covering grp=%d", label, g), gotGrp, wantGrp)
			// Reverse covering scan!
			gotGrpRev := query(`SELECT id, val FROM items WHERE grp = $1 ORDER BY val ASC`, g)
			assertSameMultiset(t, fmt.Sprintf("%s covering-rev grp=%d", label, g), gotGrpRev, wantGrp)
		}

		// 3. DESC index range scan
		var wantHigh []sandb.Row
		for _, r := range m {
			if r.val >= 50 {
				wantHigh = append(wantHigh, sandb.Row{types.IntValue(r.id), types.IntValue(r.val)})
			}
		}
		gotHigh := query(`SELECT id, val FROM items WHERE val >= 50`)
		assertSameMultiset(t, label+" desc-idx val>=50", gotHigh, wantHigh)
	}

	model := make(map[int64]modelRow)
	rng := rand.New(rand.NewSource(1337))
	codeSeq := 0
	nextCode := func() *string {
		if rng.Intn(5) == 0 {
			return nil // NULLs allowed in UNIQUE
		}
		codeSeq++
		s := fmt.Sprintf("C-%05d", codeSeq)
		return &s
	}

	// Part A: Explicit multi-row PK shift & UNIQUE value swap & column swap UPDATEs!
	mustExec(t, db, `INSERT INTO items VALUES (1, 'A', 1, 10, 'one'), (2, 'B', 1, 20, 'two'), (3, 'C', 2, 30, 'three')`)
	// Column-to-column swap (grp <-> val)
	mustExec(t, db, `UPDATE items SET grp = val, val = grp WHERE id = 1`)
	rSwap := mustExec(t, db, `SELECT grp, val FROM items WHERE id = 1`).Rows
	if rSwap[0][0].AsInt() != 10 || rSwap[0][1].AsInt() != 1 {
		t.Fatalf("column swap failed: got %v", rSwap)
	}
	// Multi-row PK shift: id = id + 1 (1->2, 2->3, 3->4)!
	mustExec(t, db, `UPDATE items SET id = id + 1`)
	rShift := mustExec(t, db, `SELECT id, code FROM items ORDER BY id`).Rows
	if len(rShift) != 3 || rShift[0][0].AsInt() != 2 || rShift[1][0].AsInt() != 3 || rShift[2][0].AsInt() != 4 {
		t.Fatalf("PK shift UPDATE failed: got %v", rShift)
	}
	// Multi-row UNIQUE value swap: code 'A' <-> 'B' between id=2 and id=3!
	mustExec(t, db, `UPDATE items SET code = CASE WHEN id = 2 THEN 'B' ELSE 'A' END WHERE id IN (2, 3)`)
	rUSwap := mustExec(t, db, `SELECT id, code FROM items WHERE code IN ('A', 'B') ORDER BY id`).Rows
	if len(rUSwap) != 2 || rUSwap[0][1].AsText() != "B" || rUSwap[1][1].AsText() != "A" {
		t.Fatalf("UNIQUE swap UPDATE failed: got %v", rUSwap)
	}
	// Genuine duplicate PK on UPDATE MUST still fail and roll back cleanly!
	if _, err := db.Exec(`UPDATE items SET id = 99`); err == nil {
		t.Fatalf("expected duplicate PK error when collapsing 3 rows into id=99")
	}
	rAfterFail := mustExec(t, db, `SELECT COUNT(*) FROM items`).Rows[0][0].AsInt()
	if rAfterFail != 3 {
		t.Fatalf("expected 3 intact rows after failed UPDATE, got %d", rAfterFail)
	}
	// Clear table for randomized state machine
	mustExec(t, db, `DELETE FROM items`)

	// Part B: 400 randomized transactions (including multi-op BEGIN..COMMIT, ROLLBACK,
	// in-tx read-your-own-writes delete+reinsert of same PK, overflow notes > 2KB, etc.)
	for step := 0; step < 400; step++ {
		useTx := rng.Intn(3) != 0
		willRollback := useTx && rng.Intn(4) == 0

		var sess *sandb.Session
		working := model
		if useTx {
			sess = db.NewSession()
			if _, err := sess.Exec(`BEGIN`); err != nil {
				t.Fatal(err)
			}
			working = cloneModel(model)
		}

		execFn := func(q string, args ...any) (*sandb.Result, error) {
			if sess != nil {
				return sess.Exec(q, args...)
			}
			return db.Exec(q, args...)
		}

		opsInStep := 1
		if useTx {
			opsInStep = 1 + rng.Intn(5)
		}
		for op := 0; op < opsInStep; op++ {
			action := rng.Intn(10)
			id := int64(rng.Intn(60) + 1)

			switch {
			case action < 4: // INSERT
				code := nextCode()
				var grp *int64
				if rng.Intn(5) != 0 {
					gv := int64(rng.Intn(9) - 2)
					grp = &gv
				}
				val := int64(rng.Intn(120) - 10)
				var note *string
				if rng.Intn(15) == 0 {
					// Overflow payload > 2KB to stress B+Tree overflow chains!
					big := strings.Repeat(fmt.Sprintf("ov-%d-", id), 350)
					note = &big
				} else if rng.Intn(3) != 0 {
					s := fmt.Sprintf("n-%d-%d", step, op)
					note = &s
				}
				_, exists := working[id]
				_, err := execFn(`INSERT INTO items VALUES ($1, $2, $3, $4, $5)`,
					id, nullableStr(code), nullableInt(grp), val, nullableStr(note))
				if exists {
					if err == nil {
						t.Fatalf("step %d: expected duplicate PK error for id=%d", step, id)
					}
				} else {
					if err != nil {
						t.Fatalf("step %d: unexpected INSERT error for id=%d: %v", step, id, err)
					}
					working[id] = modelRow{id: id, code: code, grp: grp, val: val, note: note}
				}

			case action < 7: // UPDATE by PK or by grp
				if rng.Intn(2) == 0 {
					// Point UPDATE changing indexed cols (including NULL <-> non-NULL!)
					var newGrp *int64
					if rng.Intn(4) != 0 {
						gv := int64(rng.Intn(9) - 2)
						newGrp = &gv
					}
					newVal := int64(rng.Intn(120) - 10)
					res, err := execFn(`UPDATE items SET grp = $1, val = $2 WHERE id = $3`, nullableInt(newGrp), newVal, id)
					if err != nil {
						t.Fatalf("step %d: unexpected UPDATE error: %v", step, err)
					}
					if r, ok := working[id]; ok {
						if res.RowsAffected != 1 {
							t.Fatalf("step %d: expected RowsAffected=1 for id=%d, got %d", step, id, res.RowsAffected)
						}
						r.grp = newGrp
						r.val = newVal
						working[id] = r
					} else if res.RowsAffected != 0 {
						t.Fatalf("step %d: expected RowsAffected=0 for absent id=%d, got %d", step, id, res.RowsAffected)
					}
				} else {
					// Range UPDATE (Halloween-safe check!)
					thresh := int64(rng.Intn(100))
					res, err := execFn(`UPDATE items SET val = val + 3 WHERE val >= $1`, thresh)
					if err != nil {
						t.Fatalf("step %d: range UPDATE error: %v", step, err)
					}
					var expected int64
					for k, r := range working {
						if r.val >= thresh {
							r.val += 3
							working[k] = r
							expected++
						}
					}
					if res.RowsAffected != expected {
						t.Fatalf("step %d: range UPDATE RowsAffected=%d want %d", step, res.RowsAffected, expected)
					}
				}

			default: // DELETE by PK or by grp (secondary index!)
				if rng.Intn(2) == 0 {
					res, err := execFn(`DELETE FROM items WHERE id = $1`, id)
					if err != nil {
						t.Fatalf("step %d: DELETE by PK error: %v", step, err)
					}
					if _, ok := working[id]; ok {
						if res.RowsAffected != 1 {
							t.Fatalf("step %d: DELETE PK=%d RowsAffected=%d want 1", step, id, res.RowsAffected)
						}
						delete(working, id)
					} else if res.RowsAffected != 0 {
						t.Fatalf("step %d: DELETE absent PK=%d RowsAffected=%d want 0", step, id, res.RowsAffected)
					}
				} else {
					targetGrp := int64(rng.Intn(9) - 2)
					res, err := execFn(`DELETE FROM items WHERE grp = $1`, targetGrp)
					if err != nil {
						t.Fatalf("step %d: DELETE by grp error: %v", step, err)
					}
					var expected int64
					for k, r := range working {
						if r.grp != nil && *r.grp == targetGrp {
							delete(working, k)
							expected++
						}
					}
					if res.RowsAffected != expected {
						t.Fatalf("step %d: DELETE grp=%d RowsAffected=%d want %d", step, targetGrp, res.RowsAffected, expected)
					}
				}
			}
		}

		if useTx {
			// Verify read-your-own-writes inside tx BEFORE commit/rollback!
			if step%10 == 0 {
				verifyConsistent(sess, fmt.Sprintf("in-tx step %d", step), working)
			}
			if willRollback {
				if _, err := sess.Exec(`ROLLBACK`); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := sess.Exec(`COMMIT`); err != nil {
					t.Fatal(err)
				}
				model = working
			}
			sess.Close()
		}

		if step%25 == 0 {
			verifyConsistent(nil, fmt.Sprintf("post-step %d", step), model)
		}
		if step == 150 {
			mustExec(t, db, `VACUUM`)
		}
		if step == 250 {
			mustExec(t, db, `CHECKPOINT`)
		}
	}

	verifyConsistent(nil, "final before reopen", model)

	// Verify simulated crash recovery (WAL replay without final checkpoint)!
	crashPath := filepath.Join(dir, "dml_crash.sdb")
	copyFile(t, dbPath, crashPath)
	copyFile(t, dbPath+".wal", crashPath+".wal")

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// 1. Verify clean reopen
	reopened, err := sandb.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	db = reopened
	verifyConsistent(nil, "after clean reopen", model)
	_ = reopened.Close()

	// 2. Verify crash-recovered copy
	recovered, err := sandb.Open(crashPath)
	if err != nil {
		t.Fatalf("crash recovery failed: %v", err)
	}
	defer recovered.Close()
	db = recovered
	verifyConsistent(nil, "after crash recovery", model)
}

// =============================================================================
// 4. SQL 3-VALUED LOGIC, NULLs, AGGREGATES, SUBQUERIES, SET OPS & ALIASES
// =============================================================================

func TestStressSQLSemanticsAndEdgeCases(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mustExec(t, db, `
		CREATE TABLE empty_t (id INT PRIMARY KEY, x INT);
		CREATE TABLE nums (id INT PRIMARY KEY, grp TEXT, x INT);
		INSERT INTO nums VALUES
			(1, 'A', 10),
			(2, 'A', 10),
			(3, 'A', NULL),
			(4, 'B', 20),
			(5, NULL, 30),
			(6, NULL, NULL);
	`)

	// 1. NULL NOT IN (empty subquery) MUST return ALL rows including NULLs!
	rNotInEmpty := mustExec(t, db, `SELECT id FROM nums WHERE x NOT IN (SELECT id FROM empty_t) ORDER BY id`).Rows
	if len(rNotInEmpty) != 6 {
		t.Fatalf("WHERE x NOT IN (empty subquery) must return all 6 rows (including NULL x), got %d: %v", len(rNotInEmpty), rNotInEmpty)
	}
	rInEmpty := mustExec(t, db, `SELECT id FROM nums WHERE x IN (SELECT id FROM empty_t)`).Rows
	if len(rInEmpty) != 0 {
		t.Fatalf("WHERE x IN (empty subquery) must return 0 rows, got %d", len(rInEmpty))
	}
	rNullNotInEmpty := mustExec(t, db, `SELECT NULL NOT IN (SELECT id FROM empty_t), NULL IN (SELECT id FROM empty_t)`).Rows
	if rNullNotInEmpty[0][0].IsNull() || !rNullNotInEmpty[0][0].AsBool() || rNullNotInEmpty[0][1].IsNull() || rNullNotInEmpty[0][1].AsBool() {
		t.Fatalf("expected (TRUE, FALSE) for NULL NOT IN / IN empty subquery, got %v", rNullNotInEmpty[0])
	}

	// 2. NOT IN with NULL in subquery MUST return 0 rows!
	rNotInNull := mustExec(t, db, `SELECT id FROM nums WHERE x NOT IN (SELECT x FROM nums)`).Rows
	if len(rNotInNull) != 0 {
		t.Fatalf("WHERE x NOT IN (set containing NULL) must return 0 rows, got %v", rNotInNull)
	}

	// 3. 3-valued BETWEEN with NULL bounds!
	// 5 BETWEEN 10 AND NULL => (5 >= 10) AND (5 <= NULL) => FALSE AND NULL => FALSE!
	// 5 NOT BETWEEN 10 AND NULL => TRUE!
	// 15 BETWEEN NULL AND 10 => (15 >= NULL) AND (15 <= 10) => NULL AND FALSE => FALSE!
	// 15 NOT BETWEEN NULL AND 10 => TRUE!
	// 5 BETWEEN 1 AND NULL => TRUE AND NULL => NULL!
	rBet := mustExec(t, db, `
		SELECT
			5 BETWEEN 10 AND NULL,
			5 NOT BETWEEN 10 AND NULL,
			15 BETWEEN NULL AND 10,
			15 NOT BETWEEN NULL AND 10,
			5 BETWEEN 1 AND NULL,
			5 NOT BETWEEN 1 AND NULL
	`).Rows[0]
	if rBet[0].IsNull() || rBet[0].AsBool() {
		t.Fatalf("5 BETWEEN 10 AND NULL must be FALSE, got %v", rBet[0])
	}
	if rBet[1].IsNull() || !rBet[1].AsBool() {
		t.Fatalf("5 NOT BETWEEN 10 AND NULL must be TRUE, got %v", rBet[1])
	}
	if rBet[2].IsNull() || rBet[2].AsBool() {
		t.Fatalf("15 BETWEEN NULL AND 10 must be FALSE, got %v", rBet[2])
	}
	if rBet[3].IsNull() || !rBet[3].AsBool() {
		t.Fatalf("15 NOT BETWEEN NULL AND 10 must be TRUE, got %v", rBet[3])
	}
	if !rBet[4].IsNull() || !rBet[5].IsNull() {
		t.Fatalf("5 [NOT] BETWEEN 1 AND NULL must be NULL, got %v, %v", rBet[4], rBet[5])
	}

	// 4. Global aggregate on empty table vs GROUP BY on empty table
	rGlobEmpty := mustExec(t, db, `SELECT COUNT(*), COUNT(x), SUM(x), AVG(x), MIN(x), MAX(x) FROM empty_t`).Rows
	if len(rGlobEmpty) != 1 || rGlobEmpty[0][0].AsInt() != 0 || rGlobEmpty[0][1].AsInt() != 0 ||
		!rGlobEmpty[0][2].IsNull() || !rGlobEmpty[0][3].IsNull() || !rGlobEmpty[0][4].IsNull() || !rGlobEmpty[0][5].IsNull() {
		t.Fatalf("global aggregate on empty table mismatch: %v", rGlobEmpty)
	}
	rGrpEmpty := mustExec(t, db, `SELECT id, COUNT(*) FROM empty_t GROUP BY id`).Rows
	if len(rGrpEmpty) != 0 {
		t.Fatalf("GROUP BY on empty table must return 0 rows, got %v", rGrpEmpty)
	}

	// 5. GROUP BY NULL grouping + COUNT(*) vs COUNT(x) vs COUNT(DISTINCT x) + SUM(DISTINCT x)
	rGrp := mustExec(t, db, `
		SELECT grp, COUNT(*), COUNT(x), COUNT(DISTINCT x), SUM(x), SUM(DISTINCT x)
		FROM nums
		GROUP BY grp
		ORDER BY grp ASC NULLS LAST
	`).Rows
	if len(rGrp) != 3 {
		t.Fatalf("expected 3 groups (A, B, NULL), got %d: %v", len(rGrp), rGrp)
	}
	// Group A: rows (10, 10, NULL) -> count*=3, count(x)=2, count(dist)=1, sum=20, sum(dist)=10
	if rGrp[0][0].AsText() != "A" || rGrp[0][1].AsInt() != 3 || rGrp[0][2].AsInt() != 2 ||
		rGrp[0][3].AsInt() != 1 || rGrp[0][4].AsInt() != 20 || rGrp[0][5].AsInt() != 10 {
		t.Fatalf("Group A aggregate mismatch: %v", rGrp[0])
	}
	// Group NULL: rows (30, NULL) -> count*=2, count(x)=1, sum=30
	if !rGrp[2][0].IsNull() || rGrp[2][1].AsInt() != 2 || rGrp[2][2].AsInt() != 1 || rGrp[2][4].AsInt() != 30 {
		t.Fatalf("Group NULL aggregate mismatch: %v", rGrp[2])
	}

	// 6. Set operations (UNION, UNION ALL, INTERSECT, EXCEPT) with NULLs & duplicates
	rUnion := mustExec(t, db, `SELECT x FROM nums UNION SELECT x FROM nums ORDER BY x ASC NULLS LAST`).Rows
	if len(rUnion) != 4 { // 10, 20, 30, NULL
		t.Fatalf("UNION dedup with NULL mismatch: got %v", rUnion)
	}
	rUnionAll := mustExec(t, db, `SELECT x FROM nums UNION ALL SELECT x FROM nums`).Rows
	if len(rUnionAll) != 12 {
		t.Fatalf("UNION ALL count mismatch: got %d", len(rUnionAll))
	}
	rExcept := mustExec(t, db, `SELECT x FROM nums EXCEPT SELECT 10 UNION ALL SELECT 999`).Rows
	_ = rExcept
	rEx2 := mustExec(t, db, `SELECT x FROM nums EXCEPT SELECT x FROM nums WHERE grp = 'A' ORDER BY x ASC NULLS LAST`).Rows
	// nums.x = {10, 20, 30, NULL}, grp='A' x = {10, NULL} => EXCEPT = {20, 30}
	if len(rEx2) != 2 || rEx2[0][0].AsInt() != 20 || rEx2[1][0].AsInt() != 30 {
		t.Fatalf("EXCEPT with NULL mismatch: got %v", rEx2)
	}
	rInter := mustExec(t, db, `SELECT x FROM nums WHERE grp = 'A' INTERSECT SELECT x FROM nums WHERE grp IS NULL`).Rows
	// {10, NULL} INTERSECT {30, NULL} => {NULL}
	if len(rInter) != 1 || !rInter[0][0].IsNull() {
		t.Fatalf("INTERSECT with NULL mismatch: got %v", rInter)
	}

	// 7. ORDER BY output alias shadowing a base column name!
	rAlias := mustExec(t, db, `SELECT id AS x, x AS id FROM nums WHERE x IS NOT NULL ORDER BY x DESC LIMIT 2`).Rows
	// x alias is original id (5, 4, 2, 1) => DESC top 2 are id=5 (orig x=30) and id=4 (orig x=20)
	if len(rAlias) != 2 || rAlias[0][0].AsInt() != 5 || rAlias[1][0].AsInt() != 4 {
		t.Fatalf("ORDER BY shadowing alias failed: expected [5, 4], got %v", rAlias)
	}

	// 8. Correlated subquery referencing outer table inside UPDATE and DELETE!
	mustExec(t, db, `
		CREATE TABLE dept (did INT PRIMARY KEY, active BOOLEAN);
		CREATE TABLE emp (eid INT PRIMARY KEY, did INT, salary INT);
		INSERT INTO dept VALUES (1, TRUE), (2, FALSE);
		INSERT INTO emp VALUES (10, 1, 100), (11, 1, 200), (12, 2, 300);
	`)
	mustExec(t, db, `UPDATE emp SET salary = salary + 50 WHERE EXISTS (SELECT 1 FROM dept d WHERE d.did = emp.did AND d.active = TRUE)`)
	mustExec(t, db, `DELETE FROM emp WHERE NOT EXISTS (SELECT 1 FROM dept d WHERE d.did = emp.did AND d.active = TRUE)`)
	rEmp := mustExec(t, db, `SELECT eid, salary FROM emp ORDER BY eid`).Rows
	if len(rEmp) != 2 || rEmp[0][0].AsInt() != 10 || rEmp[0][1].AsInt() != 150 || rEmp[1][0].AsInt() != 11 || rEmp[1][1].AsInt() != 250 {
		t.Fatalf("correlated UPDATE/DELETE mismatch: %v", rEmp)
	}

	// 9. Float/Int/NaN/Negative-Zero arithmetic & comparisons
	rMath := mustExec(t, db, `SELECT 5 = 5.0, 5 < 5.5, 5 > 4.5, -0.0 = 0.0, 10 / 4, 10.0 / 4`).Rows[0]
	if !rMath[0].AsBool() || !rMath[1].AsBool() || !rMath[2].AsBool() || !rMath[3].AsBool() ||
		rMath[4].AsInt() != 2 || math.Abs(rMath[5].AsFloat()-2.5) > 1e-9 {
		t.Fatalf("numeric semantics mismatch: %v", rMath)
	}
}

// =============================================================================
// 5. CONCURRENT MVCC WRITERS + READERS + INDEX CONSISTENCY + VACUUM STRESS
// =============================================================================

func TestStressConcurrentMVCCIndexAndDataAccuracy(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "concurrent_mvcc.sdb")

	db, err := sandb.Open(dbPath, sandb.WithSyncMode(sandb.SyncNormal))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mustExec(t, db, `
		CREATE TABLE ledger (
			id INTEGER PRIMARY KEY,
			bucket INTEGER NOT NULL,
			balance INTEGER NOT NULL
		);
		CREATE INDEX idx_ledger_bucket ON ledger (bucket ASC, balance DESC);
	`)

	const numAccounts = 40
	const initBal = 1000
	for i := 1; i <= numAccounts; i++ {
		if _, err := db.Exec(`INSERT INTO ledger VALUES ($1, $2, $3)`, i, i%5, initBal); err != nil {
			t.Fatal(err)
		}
	}

	var stop atomic.Bool
	var committed atomic.Int64
	var audits atomic.Int64
	errCh := make(chan error, 32)
	var writersWG, bgWG sync.WaitGroup

	// 6 concurrent transfer writers modifying BOTH balance AND indexed bucket!
	for w := 0; w < 6; w++ {
		writersWG.Add(1)
		go func(seed int64) {
			defer writersWG.Done()
			r := rand.New(rand.NewSource(seed))
			for i := 0; i < 120; i++ {
				from := r.Intn(numAccounts) + 1
				to := r.Intn(numAccounts) + 1
				if from == to {
					continue
				}
				amt := r.Intn(50) + 1
				newBucket := r.Intn(5)

				tx, err := db.Begin()
				if err != nil {
					errCh <- err
					return
				}
				r1, err := tx.Query(`SELECT balance FROM ledger WHERE id = $1`, from)
				if err != nil {
					_ = tx.Rollback()
					continue
				}
				if len(r1.Rows) != 1 {
					_ = tx.Rollback()
					errCh <- fmt.Errorf("missing account %d", from)
					return
				}
				if _, err := tx.Exec(`UPDATE ledger SET balance = balance - $1, bucket = $2 WHERE id = $3`, amt, newBucket, from); err != nil {
					_ = tx.Rollback()
					continue
				}
				if _, err := tx.Exec(`UPDATE ledger SET balance = balance + $1 WHERE id = $2`, amt, to); err != nil {
					_ = tx.Rollback()
					continue
				}
				if err := tx.Commit(); err == nil {
					committed.Add(1)
				}
			}
		}(int64(100 + w))
	}

	// 3 concurrent snapshot auditors verifying:
	//  (a) Total balance across ALL accounts ALWAYS == numAccounts * initBal (Snapshot Isolation!)
	//  (b) Sum via secondary index scan across all buckets == Sum via full table scan!
	for a := 0; a < 3; a++ {
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			for !stop.Load() {
				tx, err := db.Begin()
				if err != nil {
					errCh <- err
					return
				}
				rFull, err := tx.Query(`SELECT COUNT(*), SUM(balance) FROM ledger`)
				if err != nil {
					_ = tx.Rollback()
					errCh <- err
					return
				}
				if rFull.Rows[0][0].AsInt() != numAccounts || rFull.Rows[0][1].AsInt() != numAccounts*initBal {
					_ = tx.Rollback()
					errCh <- fmt.Errorf("MVCC invariant broken (full scan): count=%v sum=%v", rFull.Rows[0][0], rFull.Rows[0][1])
					return
				}
				// Sum via secondary index (bucket = 0..4) inside the SAME MVCC snapshot!
				var idxCount, idxSum int64
				for b := 0; b < 5; b++ {
					rb, err := tx.Query(`SELECT id, balance FROM ledger WHERE bucket = $1`, b)
					if err != nil {
						_ = tx.Rollback()
						errCh <- err
						return
					}
					for _, row := range rb.Rows {
						idxCount++
						idxSum += row[1].AsInt()
					}
				}
				_ = tx.Rollback()
				if idxCount != numAccounts || idxSum != numAccounts*initBal {
					errCh <- fmt.Errorf("MVCC secondary index divergence: idxCount=%d idxSum=%d (want %d, %d)",
						idxCount, idxSum, numAccounts, numAccounts*initBal)
					return
				}
				audits.Add(1)
			}
		}()
	}

	// Background VACUUMer running concurrently with active transactions!
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		for !stop.Load() {
			_, _ = db.Exec(`VACUUM`)
		}
	}()

	writersWG.Wait()
	stop.Store(true)
	bgWG.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatal(e)
	}

	// Final invariant check after full convergence
	rFinal := mustExec(t, db, `SELECT COUNT(*), SUM(balance) FROM ledger`).Rows[0]
	if rFinal[0].AsInt() != numAccounts || rFinal[1].AsInt() != numAccounts*initBal {
		t.Fatalf("final invariant mismatch: count=%v sum=%v", rFinal[0], rFinal[1])
	}
	var idxCnt, idxTot int64
	for b := 0; b < 5; b++ {
		rb := mustExec(t, db, `SELECT id, balance FROM ledger WHERE bucket = $1`, b).Rows
		for _, row := range rb {
			idxCnt++
			idxTot += row[1].AsInt()
		}
	}
	if idxCnt != numAccounts || idxTot != numAccounts*initBal {
		t.Fatalf("final secondary index mismatch: count=%d sum=%d", idxCnt, idxTot)
	}
	t.Logf("Verified %d concurrent transfers across %d MVCC+index snapshot audits with zero divergence", committed.Load(), audits.Load())
}

func nullableInt(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullableFloat(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullableStr(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

// =============================================================================
// 6. LARGE MULTI-BATCH JOINS (>256 rows/batch), EMPTY SIDES, FULL USING,
//    AND CORRELATED AGGREGATE SUBQUERIES
// =============================================================================

func TestStressLargeMultiBatchJoinsAndCorrelatedAggs(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mustExec(t, db, `
		CREATE TABLE l_big (id INT PRIMARY KEY, k INT, x INT);
		CREATE TABLE r_big (id INT PRIMARY KEY, k INT, y INT);
		CREATE TABLE empty_l (id INT PRIMARY KEY, k INT);
		CREATE TABLE empty_r (id INT PRIMARY KEY, k INT);
	`)

	// Populate 350 rows on left and 350 rows on right:
	// - key 1 appears 20 times on left and 20 times on right => 400 matches for one key (> BatchSize 256!)
	// - keys 100..420 only on left (321 unmatched left rows > BatchSize 256!)
	// - keys 500..820 only on right (321 unmatched right rows > BatchSize 256!)
	// - 9 NULL keys on each side (must NEVER match!)
	type kvRow struct {
		id int64
		k  *int64
		v  int64
	}
	var lRows, rRows []kvRow
	tx, _ := db.Begin()
	for i := 1; i <= 350; i++ {
		var k *int64
		if i <= 20 {
			kv := int64(1)
			k = &kv
		} else if i <= 29 {
			// NULL
		} else {
			kv := int64(100 + i)
			k = &kv
		}
		lRows = append(lRows, kvRow{id: int64(i), k: k, v: int64(i * 3)})
		if _, err := tx.Exec(`INSERT INTO l_big VALUES ($1, $2, $3)`, i, nullableInt(k), i*3); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 350; i++ {
		var k *int64
		if i <= 20 {
			kv := int64(1)
			k = &kv
		} else if i <= 29 {
			// NULL
		} else {
			kv := int64(500 + i)
			k = &kv
		}
		rRows = append(rRows, kvRow{id: int64(i), k: k, v: int64(i * 5)})
		if _, err := tx.Exec(`INSERT INTO r_big VALUES ($1, $2, $3)`, i, nullableInt(k), i*5); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `ANALYZE`)

	// Expected counts:
	// INNER: 20*20 = 400
	// LEFT:  400 + 330 unmatched left = 730
	// RIGHT: 400 + 330 unmatched right = 730
	// FULL:  400 + 330 + 330 = 1060
	for _, tc := range []struct {
		q    string
		want int
	}{
		{`SELECT l.id, r.id FROM l_big l INNER JOIN r_big r ON l.k = r.k`, 400},
		{`SELECT l.id, r.id FROM l_big l LEFT JOIN r_big r ON l.k = r.k`, 730},
		{`SELECT l.id, r.id FROM l_big l RIGHT JOIN r_big r ON l.k = r.k`, 730},
		{`SELECT l.id, r.id FROM l_big l FULL OUTER JOIN r_big r ON l.k = r.k`, 1060},
		// Empty side edge cases
		{`SELECT l.id, r.id FROM l_big l LEFT JOIN empty_r r ON l.k = r.k`, 350},
		{`SELECT l.id, r.id FROM empty_l l RIGHT JOIN r_big r ON l.k = r.k`, 350},
		{`SELECT l.id, r.id FROM l_big l FULL OUTER JOIN empty_r r ON l.k = r.k`, 350},
		{`SELECT l.id, r.id FROM empty_l l FULL OUTER JOIN r_big r ON l.k = r.k`, 350},
		{`SELECT l.id, r.id FROM empty_l l INNER JOIN r_big r ON l.k = r.k`, 0},
	} {
		got := mustExec(t, db, tc.q).Rows
		if len(got) != tc.want {
			t.Fatalf("%s: got %d rows, want %d", tc.q, len(got), tc.want)
		}
	}

	// FULL OUTER JOIN ... USING (k) must coalesce k for unmatched left AND right rows!
	mustExec(t, db, `
		CREATE TABLE u1 (k INT PRIMARY KEY, v1 TEXT);
		CREATE TABLE u2 (k INT PRIMARY KEY, v2 TEXT);
		INSERT INTO u1 VALUES (1, 'a'), (2, 'b');
		INSERT INTO u2 VALUES (2, 'B'), (3, 'C');
	`)
	rFU := mustExec(t, db, `SELECT k, v1, v2 FROM u1 FULL OUTER JOIN u2 USING (k) ORDER BY k`).Rows
	if len(rFU) != 3 ||
		rFU[0][0].AsInt() != 1 || rFU[0][1].AsText() != "a" || !rFU[0][2].IsNull() ||
		rFU[1][0].AsInt() != 2 || rFU[1][1].AsText() != "b" || rFU[1][2].AsText() != "B" ||
		rFU[2][0].AsInt() != 3 || !rFU[2][1].IsNull() || rFU[2][2].AsText() != "C" {
		t.Fatalf("FULL OUTER JOIN USING(k) mismatch: %v", rFU)
	}
	rFUStar := mustExec(t, db, `SELECT * FROM u1 FULL OUTER JOIN u2 USING (k) ORDER BY k`).Rows
	if len(rFUStar) != 3 || len(rFUStar[0]) != 3 || rFUStar[2][0].AsInt() != 3 {
		t.Fatalf("SELECT * FULL OUTER JOIN USING(k) mismatch: %v", rFUStar)
	}

	// Correlated aggregate subquery referencing outer column inside SUM(...)!
	// Tests planContainsOuterRef checking HashAggPlan.Aggs[i].Arg (must NOT cache outer row 1's result!).
	rCorrAgg := mustExec(t, db, `
		SELECT u1.k, (SELECT SUM(u1.k + u2.k) FROM u2) AS s
		FROM u1
		ORDER BY u1.k
	`).Rows
	// u2.k = {2, 3}:
	// u1.k = 1 => (1+2) + (1+3) = 7
	// u1.k = 2 => (2+2) + (2+3) = 9
	if len(rCorrAgg) != 2 || rCorrAgg[0][1].AsInt() != 7 || rCorrAgg[1][1].AsInt() != 9 {
		t.Fatalf("correlated SUM(outer.k + inner.k) mismatch: want [7, 9], got %v", rCorrAgg)
	}
}

// =============================================================================
// 7. MULTI-ROW FK CASCADE ACCURACY (PK SHIFT + UNIQUE CHILD + 3-LEVEL TREE)
// =============================================================================

func TestStressFKMultiRowCascadeAccuracy(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mustExec(t, db, `
		CREATE TABLE org (id INT PRIMARY KEY, name TEXT NOT NULL);
		CREATE TABLE team (
			tid INT PRIMARY KEY,
			org_id INT NOT NULL UNIQUE REFERENCES org(id) ON UPDATE CASCADE ON DELETE CASCADE,
			label TEXT NOT NULL
		);
		CREATE TABLE member (
			mid INT PRIMARY KEY,
			team_org_id INT NOT NULL REFERENCES team(org_id) ON UPDATE CASCADE ON DELETE CASCADE,
			mname TEXT NOT NULL
		);
		INSERT INTO org VALUES (1, 'Alpha'), (2, 'Beta'), (3, 'Gamma');
		INSERT INTO team VALUES (10, 1, 'T-Alpha'), (20, 2, 'T-Beta'), (30, 3, 'T-Gamma');
		INSERT INTO member VALUES (100, 1, 'Alice'), (200, 2, 'Bob'), (300, 3, 'Carol');
	`)

	// Shift ALL parent PKs up by +1 in one atomic UPDATE (1->2, 2->3, 3->4)!
	// Every team AND grandchild member MUST stay paired with its EXACT original org!
	mustExec(t, db, `UPDATE org SET id = id + 1`)

	rCheck := mustExec(t, db, `
		SELECT o.id, o.name, t.label, m.mname
		FROM org o
		JOIN team t ON t.org_id = o.id
		JOIN member m ON m.team_org_id = t.org_id
		ORDER BY o.id
	`).Rows
	if len(rCheck) != 3 ||
		rCheck[0][0].AsInt() != 2 || rCheck[0][1].AsText() != "Alpha" || rCheck[0][2].AsText() != "T-Alpha" || rCheck[0][3].AsText() != "Alice" ||
		rCheck[1][0].AsInt() != 3 || rCheck[1][1].AsText() != "Beta" || rCheck[1][2].AsText() != "T-Beta" || rCheck[1][3].AsText() != "Bob" ||
		rCheck[2][0].AsInt() != 4 || rCheck[2][1].AsText() != "Gamma" || rCheck[2][2].AsText() != "T-Gamma" || rCheck[2][3].AsText() != "Carol" {
		t.Fatalf("multi-row FK ON UPDATE CASCADE corrupted parent-child mapping: %v", rCheck)
	}

	// Delete middle org (3=Beta) -> cascades to team 20 & member 200, leaving Alpha & Gamma intact!
	mustExec(t, db, `DELETE FROM org WHERE id = 3`)
	rSurv := mustExec(t, db, `SELECT COUNT(*) FROM org UNION ALL SELECT COUNT(*) FROM team UNION ALL SELECT COUNT(*) FROM member`).Rows
	if rSurv[0][0].AsInt() != 2 || rSurv[1][0].AsInt() != 2 || rSurv[2][0].AsInt() != 2 {
		t.Fatalf("3-level ON DELETE CASCADE mismatch: %v", rSurv)
	}
}

// =============================================================================
// 8. LARGE B+TREE SPLITS/DELETES/OVERFLOW/IMPLICIT-ROWID/DDL+CRASH RECOVERY
// =============================================================================

func TestStressLargeBTreeSplitsDeletesImplicitRowIDAndDDL(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "btree_stress.sdb")

	db, err := sandb.Open(dbPath, sandb.WithSyncMode(sandb.SyncNormal))
	if err != nil {
		t.Fatal(err)
	}

	// Part A: Large B+Tree 2500 inserts -> 2100 random deletes (heavy leaf unlinking + root collapse) -> 800 re-inserts
	mustExec(t, db, `
		CREATE TABLE kv (k INT PRIMARY KEY, grp INT, payload TEXT);
		CREATE INDEX idx_kv_grp ON kv (grp ASC);
	`)

	rng := rand.New(rand.NewSource(2026))
	oracle := make(map[int64]struct {
		grp     int64
		payload string
	})

	keys := rng.Perm(2500)
	tx, _ := db.Begin()
	for _, raw := range keys {
		k := int64(raw + 1)
		g := int64(raw % 17)
		p := fmt.Sprintf("val-%d", k)
		if raw%40 == 0 {
			p = strings.Repeat(p+"#", 260) // > 2KB overflow value!
		}
		if _, err := tx.Exec(`INSERT INTO kv VALUES ($1, $2, $3)`, k, g, p); err != nil {
			t.Fatal(err)
		}
		oracle[k] = struct {
			grp     int64
			payload string
		}{g, p}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Delete 2100 keys in random order across multiple batches + VACUUM to force leaf unlinking & internal collapse!
	delOrder := rng.Perm(2500)[:2100]
	for start := 0; start < len(delOrder); start += 300 {
		end := min(len(delOrder), start+300)
		tx, _ = db.Begin()
		for _, raw := range delOrder[start:end] {
			k := int64(raw + 1)
			if _, err := tx.Exec(`DELETE FROM kv WHERE k = $1`, k); err != nil {
				t.Fatal(err)
			}
			delete(oracle, k)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, `VACUUM`)
	}

	// Re-insert 800 previously deleted keys with new payloads
	tx, _ = db.Begin()
	for _, raw := range delOrder[:800] {
		k := int64(raw + 1)
		g := int64((raw + 5) % 17)
		p := fmt.Sprintf("reins-%d", k)
		if _, err := tx.Exec(`INSERT INTO kv VALUES ($1, $2, $3)`, k, g, p); err != nil {
			t.Fatal(err)
		}
		oracle[k] = struct {
			grp     int64
			payload string
		}{g, p}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	verifyKV := func(d *sandb.DB, tag string) {
		t.Helper()
		fwd := mustExec(t, d, `SELECT k, grp, payload FROM kv ORDER BY k ASC`).Rows
		rev := mustExec(t, d, `SELECT k, grp, payload FROM kv ORDER BY k DESC`).Rows
		if len(fwd) != len(oracle) || len(rev) != len(oracle) {
			t.Fatalf("%s count mismatch: fwd=%d rev=%d oracle=%d", tag, len(fwd), len(rev), len(oracle))
		}
		for i, r := range fwd {
			k := r[0].AsInt()
			exp, ok := oracle[k]
			if !ok || r[1].AsInt() != exp.grp || r[2].AsText() != exp.payload {
				t.Fatalf("%s fwd row %d mismatch for k=%d", tag, i, k)
			}
			// Reverse scan must be exact mirror!
			rr := rev[len(rev)-1-i]
			if rr[0].AsInt() != k || rr[1].AsInt() != exp.grp || rr[2].AsText() != exp.payload {
				t.Fatalf("%s rev mirror mismatch at i=%d: fwd=%v rev=%v", tag, i, r[0], rr[0])
			}
		}
		// Secondary index sum check
		var idxCnt int
		for g := int64(0); g < 17; g++ {
			rg := mustExec(t, d, `SELECT k FROM kv WHERE grp = $1`, g).Rows
			idxCnt += len(rg)
			for _, r := range rg {
				if exp, ok := oracle[r[0].AsInt()]; !ok || exp.grp != g {
					t.Fatalf("%s secondary index stale/wrong entry k=%d in grp=%d", tag, r[0].AsInt(), g)
				}
			}
		}
		if idxCnt != len(oracle) {
			t.Fatalf("%s secondary index total count=%d want %d", tag, idxCnt, len(oracle))
		}
	}
	verifyKV(db, "after-splits-deletes-reinserts")

	// Part B: Implicit-rowid table (NO PK) + composite UNIQUE with partial NULLs + self-insert!
	mustExec(t, db, `
		CREATE TABLE nopk (a INT, b INT, label TEXT, CONSTRAINT uq_ab UNIQUE (a, b));
		CREATE INDEX idx_nopk_a ON nopk (a);
		INSERT INTO nopk VALUES (1, NULL, 'first-null'), (1, NULL, 'second-null'), (1, 10, 'ten'), (2, 20, 'twenty');
	`)
	// Duplicate non-NULL composite (1, 10) MUST be rejected!
	if _, err := db.Exec(`INSERT INTO nopk VALUES (1, 10, 'dup')`); err == nil {
		t.Fatalf("expected composite UNIQUE violation for (1, 10)")
	}
	// Self-insert Halloween check: INSERT INTO nopk SELECT a + 10, b, label FROM nopk
	mustExec(t, db, `INSERT INTO nopk SELECT a + 10, b, label FROM nopk`)
	if cnt := mustExec(t, db, `SELECT COUNT(*) FROM nopk`).Rows[0][0].AsInt(); cnt != 8 {
		t.Fatalf("expected 8 rows after self-insert, got %d", cnt)
	}
	mustExec(t, db, `UPDATE nopk SET label = 'updated' WHERE a = 1 AND b IS NULL`)
	mustExec(t, db, `DELETE FROM nopk WHERE a = 12`)
	if cnt := mustExec(t, db, `SELECT COUNT(*) FROM nopk`).Rows[0][0].AsInt(); cnt != 7 {
		t.Fatalf("expected 7 rows after nopk DELETE, got %d", cnt)
	}

	// Part C: ADD COLUMN DEFAULT -> CREATE INDEX on added col -> DROP earlier col -> WAL crash recovery!
	mustExec(t, db, `CHECKPOINT`)
	mustExec(t, db, `
		CREATE TABLE evol (drop_me TEXT, id INT PRIMARY KEY, keep_v INT);
		INSERT INTO evol VALUES ('x', 1, 10), ('y', 2, 20);
		CHECKPOINT;
		ALTER TABLE evol ADD COLUMN added_def INT DEFAULT 42;
		CREATE INDEX idx_evol_added ON evol (added_def);
		ALTER TABLE evol DROP COLUMN drop_me;
		INSERT INTO evol VALUES (3, 30, 99);
	`)
	rDefIdx := mustExec(t, db, `SELECT id, keep_v, added_def FROM evol WHERE added_def = 42 ORDER BY id`).Rows
	if len(rDefIdx) != 2 || rDefIdx[0][0].AsInt() != 1 || rDefIdx[1][0].AsInt() != 2 {
		t.Fatalf("index on ADD COLUMN DEFAULT after DROP COLUMN mismatch: %v", rDefIdx)
	}

	// Snapshot before close for crash recovery test!
	crashPath := filepath.Join(dir, "btree_crash.sdb")
	copyFile(t, dbPath, crashPath)
	copyFile(t, dbPath+".wal", crashPath+".wal")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := sandb.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	verifyKV(reopened, "after-reopen")
	_ = reopened.Close()

	recovered, err := sandb.Open(crashPath)
	if err != nil {
		t.Fatalf("crash recovery failed: %v", err)
	}
	defer recovered.Close()
	verifyKV(recovered, "after-crash-recovery")
	rEvolRec := mustExec(t, recovered, `SELECT id, keep_v, added_def FROM evol ORDER BY id`).Rows
	if len(rEvolRec) != 3 || rEvolRec[0][2].AsInt() != 42 || rEvolRec[2][2].AsInt() != 99 {
		t.Fatalf("recovered evol table mismatch: %v", rEvolRec)
	}
}

// ============================================================================
// 9. Wave 3: Alias-Shadowed Index Order, Exact Int64/Float64 Parity,
//    Correlated Agg + Union Subqueries, TopN/Limit Overflow, Timezone Index
//    Cache Parity, Multi-Batch Self-Insert, Self-FK Cascade, Failed DDL WAL!
// ============================================================================

func TestStressWave3EdgeCasesAndFailedDDLCrashRecovery(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "wave3.sdb")
	db, err := sandb.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Alias-shadowing an indexed PK column in ORDER BY must NOT falsely reuse PK scan order!
	mustExec(t, db, `
		CREATE TABLE alias_ord (id INT PRIMARY KEY, x INT);
		INSERT INTO alias_ord VALUES (1, 300), (2, 100), (3, 200);
	`)
	rAlias := mustExec(t, db, `SELECT x AS id FROM alias_ord ORDER BY id DESC`).Rows
	if len(rAlias) != 3 || rAlias[0][0].AsInt() != 300 || rAlias[1][0].AsInt() != 200 || rAlias[2][0].AsInt() != 100 {
		t.Fatalf("ORDER BY alias shadowing PK column failed: got %v, want [300, 200, 100]", rAlias)
	}
	rAlias2 := mustExec(t, db, `SELECT id AS x, x AS id FROM alias_ord ORDER BY id ASC`).Rows
	if len(rAlias2) != 3 || rAlias2[0][1].AsInt() != 100 || rAlias2[1][1].AsInt() != 200 || rAlias2[2][1].AsInt() != 300 {
		t.Fatalf("ORDER BY swapped alias shadowing PK failed: got %v, want x=[100, 200, 300]", rAlias2)
	}

	// 2. Exact int64 vs float64 precision beyond 2^53 (full scan == index scan == exact math)!
	mustExec(t, db, `
		CREATE TABLE big_plain (id INT PRIMARY KEY, v INT);
		CREATE TABLE big_idx   (id INT PRIMARY KEY, v INT);
		CREATE INDEX idx_big_v ON big_idx (v);
		INSERT INTO big_plain VALUES (1, 9007199254740992), (2, 9007199254740993), (3, 9007199254740994);
		INSERT INTO big_idx   VALUES (1, 9007199254740992), (2, 9007199254740993), (3, 9007199254740994);
	`)
	for _, pred := range []string{
		`v = 9007199254740992.0`,
		`v > 9007199254740992.0`,
		`v >= 9007199254740992.0`,
		`v < 9007199254740992.0`,
		`v <= 9007199254740992.0`,
	} {
		rp := mustExec(t, db, `SELECT id, v FROM big_plain WHERE `+pred+` ORDER BY id`).Rows
		ri := mustExec(t, db, `SELECT id, v FROM big_idx WHERE `+pred+` ORDER BY id`).Rows
		assertSameOrdered(t, "int64/float64 precision "+pred, ri, rp)
	}
	if got := mustExec(t, db, `SELECT id FROM big_plain WHERE v = 9007199254740992.0`).Rows; len(got) != 1 || got[0][0].AsInt() != 1 {
		t.Fatalf("2^53+1 must NOT equal 2^53.0: got %v", got)
	}
	if got := mustExec(t, db, `SELECT id FROM big_plain WHERE v > 9007199254740992.0 ORDER BY id`).Rows; len(got) != 2 || got[0][0].AsInt() != 2 || got[1][0].AsInt() != 3 {
		t.Fatalf("2^53+1 must be > 2^53.0: got %v", got)
	}

	// 3. Correlated outer column outside aggregate + correlated UNION/derived subquery projection pushdown!
	mustExec(t, db, `
		CREATE TABLE co_a (id INT PRIMARY KEY, val INT, secret INT);
		CREATE TABLE co_b (id INT PRIMARY KEY, aid INT, tag INT);
		INSERT INTO co_a VALUES (1, 10, 100), (2, 20, 200), (3, 30, 300);
		INSERT INTO co_b VALUES (1, 1, 100), (2, 1, 999), (3, 2, 200);
	`)
	rCoAgg := mustExec(t, db, `SELECT a.id, (SELECT a.val + COUNT(*) FROM co_b b WHERE b.aid = a.id) FROM co_a a ORDER BY a.id`).Rows
	if len(rCoAgg) != 3 || rCoAgg[0][1].AsInt() != 12 || rCoAgg[1][1].AsInt() != 21 || rCoAgg[2][1].AsInt() != 30 {
		t.Fatalf("correlated outer col + COUNT(*) failed: got %v, want [12, 21, 30]", rCoAgg)
	}
	// secret is ONLY referenced in the UNION right branch of the correlated EXISTS subquery!
	rCoUnion := mustExec(t, db, `
		SELECT a.id FROM co_a a
		WHERE EXISTS (
			SELECT 1 FROM co_b b WHERE b.tag = -1
			UNION
			SELECT 1 FROM co_b b WHERE b.tag = a.secret
		)
		ORDER BY a.id
	`).Rows
	if len(rCoUnion) != 2 || rCoUnion[0][0].AsInt() != 1 || rCoUnion[1][0].AsInt() != 2 {
		t.Fatalf("correlated EXISTS with UNION right-branch outer ref failed: got %v, want [1, 2]", rCoUnion)
	}

	// 4. TopN with huge LIMIT + OFFSET must NOT overflow or panic!
	rBigLim := mustExec(t, db, `SELECT id FROM alias_ord ORDER BY x DESC LIMIT 9223372036854775807 OFFSET 1`).Rows
	if len(rBigLim) != 2 || rBigLim[0][0].AsInt() != 3 || rBigLim[1][0].AsInt() != 2 {
		t.Fatalf("TopN huge LIMIT+OFFSET failed: got %v, want [3, 2]", rBigLim)
	}
	rZeroLim := mustExec(t, db, `SELECT id FROM alias_ord ORDER BY x DESC LIMIT 0`).Rows
	if len(rZeroLim) != 0 {
		t.Fatalf("TopN LIMIT 0 failed: got %v", rZeroLim)
	}
	rOffPast := mustExec(t, db, `SELECT id FROM alias_ord ORDER BY x DESC LIMIT 5 OFFSET 100`).Rows
	if len(rOffPast) != 0 {
		t.Fatalf("TopN OFFSET > rows failed: got %v", rOffPast)
	}

	// 5. TIMESTAMPTZ index vs full scan + NULLIF across SET TIME ZONE changes with warm plan cache!
	mustExec(t, db, `
		CREATE TABLE tz_plain (id INT PRIMARY KEY, ts TIMESTAMPTZ);
		CREATE TABLE tz_idx   (id INT PRIMARY KEY, ts TIMESTAMPTZ);
		CREATE INDEX idx_tz_ts ON tz_idx (ts);
		SET TIME ZONE 'UTC';
		INSERT INTO tz_plain VALUES (1, '2026-06-01 12:00:00Z'), (2, '2026-06-01 17:00:00Z'), (3, '2026-06-01 22:00:00Z');
		INSERT INTO tz_idx   VALUES (1, '2026-06-01 12:00:00Z'), (2, '2026-06-01 17:00:00Z'), (3, '2026-06-01 22:00:00Z');
	`)
	for _, tz := range []string{"UTC", "America/Chicago", "Asia/Tokyo", "UTC"} {
		mustExec(t, db, `SET TIME ZONE '`+tz+`'`)
		for _, pred := range []string{
			`ts = '2026-06-01 12:00:00'`,
			`ts >= '2026-06-01 12:00:00'`,
			`ts < '2026-06-01 17:00:00'`,
		} {
			rp := mustExec(t, db, `SELECT id FROM tz_plain WHERE `+pred+` ORDER BY id`).Rows
			ri := mustExec(t, db, `SELECT id FROM tz_idx WHERE `+pred+` ORDER BY id`).Rows
			assertSameOrdered(t, "TIMESTAMPTZ "+tz+" "+pred, ri, rp)
		}
	}
	mustExec(t, db, `SET TIME ZONE 'America/Chicago'`)
	// 2026-06-01 12:00:00 in America/Chicago (CDT = UTC-5) == 2026-06-01 17:00:00Z (id=2)!
	rNullIf := mustExec(t, db, `SELECT id, NULLIF(ts, '2026-06-01 12:00:00') FROM tz_plain WHERE id = 2`).Rows
	if len(rNullIf) != 1 || !rNullIf[0][1].IsNull() {
		t.Fatalf("NULLIF(timestamptz, zoneless_text) ignored session timezone: got %v, want NULL", rNullIf)
	}
	mustExec(t, db, `SET TIME ZONE 'UTC'`)

	// 6. Multi-batch (>300 rows) INSERT INTO t SELECT ... FROM t Halloween check + RETURNING!
	mustExec(t, db, `CREATE TABLE halloween (id INT PRIMARY KEY, v INT)`)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 350; i++ {
		if _, err := tx.Exec(`INSERT INTO halloween VALUES ($1, $2)`, i, i*10); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO halloween SELECT id + 1000, v + 1 FROM halloween`)
	if cnt := mustExec(t, db, `SELECT COUNT(*) FROM halloween`).Rows[0][0].AsInt(); cnt != 700 {
		t.Fatalf("multi-batch self-insert expected 700 rows, got %d", cnt)
	}
	rRetUpd := mustExec(t, db, `UPDATE halloween SET id = id + 5000 WHERE id <= 3 RETURNING id, v`).Rows
	if len(rRetUpd) != 3 || rRetUpd[0][0].AsInt() != 5001 || rRetUpd[2][0].AsInt() != 5003 {
		t.Fatalf("UPDATE PK-shift RETURNING mismatch: got %v", rRetUpd)
	}
	rRetDel := mustExec(t, db, `DELETE FROM halloween WHERE id >= 5001 RETURNING id`).Rows
	if len(rRetDel) != 3 {
		t.Fatalf("DELETE RETURNING mismatch: got %v", rRetDel)
	}

	// 7. Self-referencing FK ON UPDATE CASCADE with multi-row shift!
	mustExec(t, db, `
		CREATE TABLE emp (
			id INT PRIMARY KEY,
			mgr_id INT REFERENCES emp(id) ON UPDATE CASCADE ON DELETE CASCADE,
			name TEXT
		);
		INSERT INTO emp VALUES (1, NULL, 'ceo'), (2, 1, 'vp'), (3, 2, 'eng');
		UPDATE emp SET id = id + 10;
	`)
	rEmp := mustExec(t, db, `SELECT id, mgr_id, name FROM emp ORDER BY id`).Rows
	if len(rEmp) != 3 ||
		rEmp[0][0].AsInt() != 11 || !rEmp[0][1].IsNull() ||
		rEmp[1][0].AsInt() != 12 || rEmp[1][1].AsInt() != 11 ||
		rEmp[2][0].AsInt() != 13 || rEmp[2][1].AsInt() != 12 {
		t.Fatalf("self-referencing ON UPDATE CASCADE shift mismatch: %v", rEmp)
	}

	// 8. Failed DDL statements MUST NOT poison the WAL and break crash recovery!
	mustExec(t, db, `CHECKPOINT`)
	mustExec(t, db, `
		CREATE TABLE dup_tbl (id INT PRIMARY KEY, k INT);
		INSERT INTO dup_tbl VALUES (1, 10), (2, 10);
		CREATE TABLE fk_parent (id INT PRIMARY KEY);
		CREATE TABLE fk_child  (id INT PRIMARY KEY, pid INT REFERENCES fk_parent(id));
		INSERT INTO fk_parent VALUES (1);
		INSERT INTO fk_child VALUES (1, 1);
	`)
	// Every one of these DDL commands MUST FAIL and MUST NOT leave broken WAL entries!
	if _, err := db.Exec(`CREATE UNIQUE INDEX uq_dup_k ON dup_tbl (k)`); err == nil {
		t.Fatalf("expected CREATE UNIQUE INDEX on duplicate values to fail")
	}
	if _, err := db.Exec(`DROP TABLE fk_parent`); err == nil {
		t.Fatalf("expected DROP TABLE fk_parent blocked by FK to fail")
	}
	if _, err := db.Exec(`ALTER TABLE dup_tbl ADD COLUMN k INT`); err == nil {
		t.Fatalf("expected duplicate ADD COLUMN to fail")
	}
	if _, err := db.Exec(`ALTER TABLE dup_tbl ADD COLUMN uq_bad INT UNIQUE DEFAULT 7`); err == nil {
		t.Fatalf("expected ADD COLUMN UNIQUE with constant default on 2-row table to fail")
	}
	if _, err := db.Exec(`ALTER TABLE dup_tbl RENAME TO fk_parent`); err == nil {
		t.Fatalf("expected RENAME TO existing table to fail")
	}
	if _, err := db.Exec(`ALTER TABLE dup_tbl DROP CONSTRAINT nonexistent_chk`); err == nil {
		t.Fatalf("expected DROP CONSTRAINT nonexistent to fail")
	}
	// Verify failed ADD COLUMN UNIQUE didn't leave a half-added column behind!
	if _, err := db.Exec(`SELECT uq_bad FROM dup_tbl`); err == nil {
		t.Fatalf("failed ADD COLUMN UNIQUE left partial column uq_bad behind!")
	}

	// Simulate crash BEFORE checkpoint so WAL replay must replay everything cleanly!
	crashPath := filepath.Join(dir, "wave3_crash.sdb")
	copyFile(t, dbPath, crashPath)
	copyFile(t, dbPath+".wal", crashPath+".wal")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	recovered, err := sandb.Open(crashPath)
	if err != nil {
		t.Fatalf("WAL crash recovery failed after rejected DDL commands: %v", err)
	}
	defer recovered.Close()

	rDup := mustExec(t, recovered, `SELECT id, k FROM dup_tbl ORDER BY id`).Rows
	if len(rDup) != 2 || rDup[0][1].AsInt() != 10 || rDup[1][1].AsInt() != 10 {
		t.Fatalf("recovered dup_tbl mismatch: %v", rDup)
	}
	rPar := mustExec(t, recovered, `SELECT id FROM fk_parent`).Rows
	if len(rPar) != 1 || rPar[0][0].AsInt() != 1 {
		t.Fatalf("recovered fk_parent mismatch: %v", rPar)
	}
}
