package executor

import (
	"container/heap"
	"math"
	"sort"

	"sandb/internal/planner"
	"sandb/internal/sql"
	"sandb/internal/types"
)

// --- HashAggOp ---

type aggState struct {
	kind     planner.AggKind
	distinct bool
	seen     map[uint64][]types.Value
	count    int64
	sumInt   int64
	sumFloat float64
	isFloat  bool
	hasVal   bool
	minMax   types.Value
}

func newAggState(spec planner.AggSpec) aggState {
	st := aggState{kind: spec.Kind, distinct: spec.Distinct}
	if spec.Distinct {
		st.seen = make(map[uint64][]types.Value)
	}
	return st
}

func (a *aggState) update(v types.Value, isStar bool) error {
	if isStar {
		a.count++
		return nil
	}
	if v.IsNull() {
		return nil
	}
	if a.kind == planner.AggSum || a.kind == planner.AggAvg {
		var err error
		if v, err = types.ToNumeric(v); err != nil {
			return err
		}
	}
	if a.distinct {
		h := types.HashValue(types.FNVOffset64, v)
		for _, prev := range a.seen[h] {
			if types.Compare(prev, v) == 0 {
				return nil
			}
		}
		a.seen[h] = append(a.seen[h], v)
	}

	switch a.kind {
	case planner.AggCount:
		a.count++
	case planner.AggSum:
		a.hasVal = true
		if v.Type == types.TypeInt && !a.isFloat {
			sum, err := types.AddInt(a.sumInt, v.Int)
			if err != nil {
				return err
			}
			a.sumInt = sum
		} else {
			if !a.isFloat {
				a.sumFloat = float64(a.sumInt)
				a.isFloat = true
			}
			a.sumFloat += v.AsFloat()
		}
	case planner.AggAvg:
		a.count++
		a.sumFloat += v.AsFloat()
	case planner.AggMin:
		if !a.hasVal || types.Compare(v, a.minMax) < 0 {
			a.minMax = v
			a.hasVal = true
		}
	case planner.AggMax:
		if !a.hasVal || types.Compare(v, a.minMax) > 0 {
			a.minMax = v
			a.hasVal = true
		}
	}
	return nil
}

func (a *aggState) result() types.Value {
	switch a.kind {
	case planner.AggCount:
		return types.IntValue(a.count)
	case planner.AggSum:
		if !a.hasVal {
			return types.NullValue()
		}
		if a.isFloat {
			return types.FloatValue(a.sumFloat)
		}
		return types.IntValue(a.sumInt)
	case planner.AggAvg:
		if a.count == 0 {
			return types.NullValue()
		}
		return types.FloatValue(a.sumFloat / float64(a.count))
	case planner.AggMin, planner.AggMax:
		if !a.hasVal {
			return types.NullValue()
		}
		return a.minMax
	default:
		return types.NullValue()
	}
}

type groupBucket struct {
	keys   []types.Value
	states []aggState
}

type HashAggOp struct {
	plan    *planner.HashAggPlan
	child   Operator
	done    bool
	results []types.Row
	pos     int
}

func (o *HashAggOp) NextBatch(ctx *ExecCtx) (*Batch, error) {
	if !o.done {
		o.done = true
		if err := o.compute(ctx); err != nil {
			return nil, err
		}
	}
	if o.pos >= len(o.results) {
		return nil, nil
	}
	end := o.pos + BatchSize
	if end > len(o.results) {
		end = len(o.results)
	}
	b := &Batch{Rows: o.results[o.pos:end]}
	o.pos = end
	return b, nil
}

func (o *HashAggOp) compute(ctx *ExecCtx) error {
	numGroups := len(o.plan.GroupExprs)
	numAggs := len(o.plan.Aggs)

	// Fast path: Global aggregate without GROUP BY!
	if numGroups == 0 {
		states := make([]aggState, numAggs)
		for i, sp := range o.plan.Aggs {
			states[i] = newAggState(sp)
		}
		for {
			if err := ctx.Ctx.Err(); err != nil {
				return err
			}
			b, err := o.child.NextBatch(ctx)
			if err != nil {
				return err
			}
			if b == nil || len(b.Rows) == 0 {
				break
			}
			for _, r := range b.Rows {
				for i, sp := range o.plan.Aggs {
					if sp.Arg == nil {
						if err := states[i].update(types.NullValue(), true); err != nil {
							return err
						}
					} else {
						v, err := Eval(sp.Arg, r, ctx)
						if err != nil {
							return err
						}
						if err := states[i].update(v, false); err != nil {
							return err
						}
					}
				}
			}
		}
		outRow := make(types.Row, numAggs)
		for i := range states {
			outRow[i] = states[i].result()
		}
		if o.plan.Having != nil {
			ok, err := EvalBool(o.plan.Having, outRow, ctx)
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}
		}
		o.results = []types.Row{outRow}
		return nil
	}

	// Grouped Hash Aggregation
	buckets := make(map[uint64][]*groupBucket, 64)
	var ordered []*groupBucket
	gKeys := make([]types.Value, numGroups)

	for {
		if err := ctx.Ctx.Err(); err != nil {
			return err
		}
		b, err := o.child.NextBatch(ctx)
		if err != nil {
			return err
		}
		if b == nil || len(b.Rows) == 0 {
			break
		}
		for _, r := range b.Rows {
			h := types.FNVOffset64
			for i, ge := range o.plan.GroupExprs {
				v, err := Eval(ge, r, ctx)
				if err != nil {
					return err
				}
				gKeys[i] = v
				h = types.HashValue(h, v)
			}

			var target *groupBucket
			for _, cand := range buckets[h] {
				if valuesEqual(gKeys, cand.keys) {
					target = cand
					break
				}
			}
			if target == nil {
				kCopy := make([]types.Value, numGroups)
				copy(kCopy, gKeys)
				states := make([]aggState, numAggs)
				for i, sp := range o.plan.Aggs {
					states[i] = newAggState(sp)
				}
				target = &groupBucket{keys: kCopy, states: states}
				buckets[h] = append(buckets[h], target)
				ordered = append(ordered, target)
			}

			for i, sp := range o.plan.Aggs {
				if sp.Arg == nil {
					if err := target.states[i].update(types.NullValue(), true); err != nil {
						return err
					}
				} else {
					v, err := Eval(sp.Arg, r, ctx)
					if err != nil {
						return err
					}
					if err := target.states[i].update(v, false); err != nil {
						return err
					}
				}
			}
		}
	}

	o.results = make([]types.Row, 0, len(ordered))
	for _, gb := range ordered {
		row := make(types.Row, numGroups+numAggs)
		copy(row[:numGroups], gb.keys)
		for i := range gb.states {
			row[numGroups+i] = gb.states[i].result()
		}
		if o.plan.Having != nil {
			ok, err := EvalBool(o.plan.Having, row, ctx)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
		}
		o.results = append(o.results, row)
	}
	return nil
}

func (o *HashAggOp) Close() error { return o.child.Close() }

// --- SortOp & TopNOp ---

type sortItem struct {
	row  types.Row
	keys []types.Value
}

func compareSortKeys(a, b []types.Value, specs []planner.SortKey) int {
	for i, sk := range specs {
		va, vb := a[i], b[i]
		if va.IsNull() || vb.IsNull() {
			if va.IsNull() && vb.IsNull() {
				continue
			}
			if va.IsNull() {
				if sk.NullsFirst {
					return -1
				}
				return 1
			}
			if sk.NullsFirst {
				return 1
			}
			return -1
		}
		cmp := types.Compare(va, vb)
		if cmp != 0 {
			if sk.Desc {
				return -cmp
			}
			return cmp
		}
	}
	return 0
}

type SortOp struct {
	plan   *planner.SortPlan
	child  Operator
	sorted bool
	rows   []types.Row
	pos    int
}

func (o *SortOp) NextBatch(ctx *ExecCtx) (*Batch, error) {
	if !o.sorted {
		o.sorted = true
		var items []sortItem
		for {
			if err := ctx.Ctx.Err(); err != nil {
				return nil, err
			}
			b, err := o.child.NextBatch(ctx)
			if err != nil {
				return nil, err
			}
			if b == nil || len(b.Rows) == 0 {
				break
			}
			for _, r := range b.Rows {
				cp := make(types.Row, len(r))
				copy(cp, r)
				ks := make([]types.Value, len(o.plan.Keys))
				for i, sk := range o.plan.Keys {
					v, err := Eval(sk.Expr, cp, ctx)
					if err != nil {
						return nil, err
					}
					ks[i] = v
				}
				items = append(items, sortItem{row: cp, keys: ks})
			}
		}
		sort.SliceStable(items, func(i, j int) bool {
			return compareSortKeys(items[i].keys, items[j].keys, o.plan.Keys) < 0
		})
		o.rows = make([]types.Row, len(items))
		for i, it := range items {
			o.rows[i] = it.row
		}
	}

	if o.pos >= len(o.rows) {
		return nil, nil
	}
	end := o.pos + BatchSize
	if end > len(o.rows) {
		end = len(o.rows)
	}
	b := &Batch{Rows: o.rows[o.pos:end]}
	o.pos = end
	return b, nil
}

func (o *SortOp) Close() error { return o.child.Close() }

// topNMaxHeap maintains the K smallest sortItems by keeping the LARGEST of the K at index 0.
type topNMaxHeap struct {
	items []sortItem
	specs []planner.SortKey
}

func (h topNMaxHeap) Len() int { return len(h.items) }
func (h topNMaxHeap) Less(i, j int) bool {
	// Max-heap: largest element at top so we can evict it in O(log K)!
	return compareSortKeys(h.items[i].keys, h.items[j].keys, h.specs) > 0
}
func (h topNMaxHeap) Swap(i, j int) { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *topNMaxHeap) Push(x any)   { h.items = append(h.items, x.(sortItem)) }
func (h *topNMaxHeap) Pop() any {
	n := len(h.items)
	it := h.items[n-1]
	h.items = h.items[:n-1]
	return it
}

// TopNOp computes ORDER BY ... LIMIT K [OFFSET O] in O(N log(K+O)) time and O(K+O) memory.
type TopNOp struct {
	plan  *planner.TopNPlan
	child Operator
	done  bool
	rows  []types.Row
	pos   int
}

func (o *TopNOp) NextBatch(ctx *ExecCtx) (*Batch, error) {
	if !o.done {
		o.done = true
		lim, err := evalIntLimit(o.plan.Limit, ctx, math.MaxInt64)
		if err != nil {
			return nil, err
		}
		off := int64(0)
		if o.plan.Offset != nil {
			off, err = evalIntLimit(o.plan.Offset, ctx, 0)
			if err != nil {
				return nil, err
			}
		}
		if lim <= 0 {
			return nil, nil
		}
		// Guard against int64/int overflow when LIMIT + OFFSET is huge (e.g. LIMIT MaxInt64 OFFSET 1).
		hasCap := lim <= math.MaxInt64-off && lim+off <= int64(math.MaxInt32)
		keep := 0
		initCap := 64
		if hasCap {
			keep = int(lim + off)
			initCap = min(keep, 1024)
		}

		h := &topNMaxHeap{
			items: make([]sortItem, 0, initCap),
			specs: o.plan.Keys,
		}

		for {
			if err := ctx.Ctx.Err(); err != nil {
				return nil, err
			}
			b, err := o.child.NextBatch(ctx)
			if err != nil {
				return nil, err
			}
			if b == nil || len(b.Rows) == 0 {
				break
			}
			for _, r := range b.Rows {
				ks := make([]types.Value, len(o.plan.Keys))
				for i, sk := range o.plan.Keys {
					v, err := Eval(sk.Expr, r, ctx)
					if err != nil {
						return nil, err
					}
					ks[i] = v
				}
				if !hasCap {
					cp := make(types.Row, len(r))
					copy(cp, r)
					h.items = append(h.items, sortItem{row: cp, keys: ks})
				} else if h.Len() < keep {
					cp := make(types.Row, len(r))
					copy(cp, r)
					heap.Push(h, sortItem{row: cp, keys: ks})
				} else if keep > 0 && compareSortKeys(ks, h.items[0].keys, o.plan.Keys) < 0 {
					cp := make(types.Row, len(r))
					copy(cp, r)
					h.items[0] = sortItem{row: cp, keys: ks}
					heap.Fix(h, 0)
				}
			}
		}

		// Sort the surviving items in final ascending order.
		sort.SliceStable(h.items, func(i, j int) bool {
			return compareSortKeys(h.items[i].keys, h.items[j].keys, o.plan.Keys) < 0
		})
		if off < int64(len(h.items)) {
			start := int(off)
			end := len(h.items)
			if int64(end-start) > lim {
				end = start + int(lim)
			}
			o.rows = make([]types.Row, 0, end-start)
			for i := start; i < end; i++ {
				o.rows = append(o.rows, h.items[i].row)
			}
		}
	}

	if o.pos >= len(o.rows) {
		return nil, nil
	}
	end := o.pos + BatchSize
	if end > len(o.rows) {
		end = len(o.rows)
	}
	b := &Batch{Rows: o.rows[o.pos:end]}
	o.pos = end
	return b, nil
}

func (o *TopNOp) Close() error { return o.child.Close() }

// --- DistinctOp ---

type DistinctOp struct {
	child Operator
	seen  map[uint64][]types.Row
	out   Batch
}

func (o *DistinctOp) NextBatch(ctx *ExecCtx) (*Batch, error) {
	if o.seen == nil {
		o.seen = make(map[uint64][]types.Row, 64)
	}
	for {
		b, err := o.child.NextBatch(ctx)
		if err != nil || b == nil {
			return nil, err
		}
		o.out.Rows = o.out.Rows[:0]
		for _, r := range b.Rows {
			h := hashRow(r)
			dup := false
			for _, prev := range o.seen[h] {
				if valuesEqual(prev, r) {
					dup = true
					break
				}
			}
			if !dup {
				cp := make(types.Row, len(r))
				copy(cp, r)
				o.seen[h] = append(o.seen[h], cp)
				o.out.Rows = append(o.out.Rows, cp)
			}
		}
		if len(o.out.Rows) > 0 {
			return &o.out, nil
		}
	}
}

func (o *DistinctOp) Close() error { return o.child.Close() }

// --- LimitOp ---

type LimitOp struct {
	plan    *planner.LimitPlan
	child   Operator
	inited  bool
	limit   int64
	hasLim  bool
	offset  int64
	skipped int64
	emitted int64
}

func (o *LimitOp) NextBatch(ctx *ExecCtx) (*Batch, error) {
	if !o.inited {
		o.inited = true
		if o.plan.Limit != nil {
			l, err := evalIntLimit(o.plan.Limit, ctx, math.MaxInt64)
			if err != nil {
				return nil, err
			}
			o.limit = l
			o.hasLim = true
		}
		if o.plan.Offset != nil {
			off, err := evalIntLimit(o.plan.Offset, ctx, 0)
			if err != nil {
				return nil, err
			}
			o.offset = off
		}
	}
	if o.hasLim && o.emitted >= o.limit {
		return nil, nil
	}

	for {
		b, err := o.child.NextBatch(ctx)
		if err != nil || b == nil || len(b.Rows) == 0 {
			return nil, err
		}
		rows := b.Rows
		if o.skipped < o.offset {
			needSkip := o.offset - o.skipped
			if int64(len(rows)) <= needSkip {
				o.skipped += int64(len(rows))
				continue
			}
			rows = rows[needSkip:]
			o.skipped = o.offset
		}
		if o.hasLim {
			rem := o.limit - o.emitted
			if int64(len(rows)) > rem {
				rows = rows[:rem]
			}
		}
		o.emitted += int64(len(rows))
		return &Batch{Rows: rows}, nil
	}
}

func (o *LimitOp) Close() error { return o.child.Close() }

// --- SetOp (UNION / UNION ALL / INTERSECT / EXCEPT) ---

type SetOp struct {
	plan  *planner.SetOpPlan
	left  Operator
	right Operator
	done  bool
	rows  []types.Row
	pos   int
}

func (o *SetOp) NextBatch(ctx *ExecCtx) (*Batch, error) {
	if !o.done {
		o.done = true
		if err := o.compute(ctx); err != nil {
			return nil, err
		}
	}
	if o.pos >= len(o.rows) {
		return nil, nil
	}
	end := o.pos + BatchSize
	if end > len(o.rows) {
		end = len(o.rows)
	}
	b := &Batch{Rows: o.rows[o.pos:end]}
	o.pos = end
	return b, nil
}

func (o *SetOp) compute(ctx *ExecCtx) error {
	collectAll := func(op Operator) ([]types.Row, error) {
		var out []types.Row
		for {
			b, err := op.NextBatch(ctx)
			if err != nil {
				return nil, err
			}
			if b == nil || len(b.Rows) == 0 {
				break
			}
			for _, r := range b.Rows {
				cp := make(types.Row, len(r))
				copy(cp, r)
				out = append(out, cp)
			}
		}
		return out, nil
	}

	leftRows, err := collectAll(o.left)
	if err != nil {
		return err
	}
	rightRows, err := collectAll(o.right)
	if err != nil {
		return err
	}

	switch o.plan.Op {
	case sql.SetOpUnionAll:
		o.rows = append(leftRows, rightRows...)

	case sql.SetOpUnion:
		seen := make(map[uint64][]types.Row, len(leftRows)+len(rightRows))
		addUnique := func(r types.Row) {
			h := hashRow(r)
			for _, prev := range seen[h] {
				if valuesEqual(prev, r) {
					return
				}
			}
			seen[h] = append(seen[h], r)
			o.rows = append(o.rows, r)
		}
		for _, r := range leftRows {
			addUnique(r)
		}
		for _, r := range rightRows {
			addUnique(r)
		}

	case sql.SetOpIntersect, sql.SetOpExcept:
		rightSet := make(map[uint64][]types.Row, len(rightRows))
		for _, r := range rightRows {
			h := hashRow(r)
			rightSet[h] = append(rightSet[h], r)
		}
		inRight := func(r types.Row) bool {
			h := hashRow(r)
			for _, cand := range rightSet[h] {
				if valuesEqual(cand, r) {
					return true
				}
			}
			return false
		}
		emitted := make(map[uint64][]types.Row)
		for _, r := range leftRows {
			hit := inRight(r)
			if (o.plan.Op == sql.SetOpIntersect && !hit) || (o.plan.Op == sql.SetOpExcept && hit) {
				continue
			}
			h := hashRow(r)
			dup := false
			for _, prev := range emitted[h] {
				if valuesEqual(prev, r) {
					dup = true
					break
				}
			}
			if !dup {
				emitted[h] = append(emitted[h], r)
				o.rows = append(o.rows, r)
			}
		}
	}
	return nil
}

func (o *SetOp) Close() error {
	_ = o.left.Close()
	return o.right.Close()
}

func hashRow(r types.Row) uint64 {
	h := types.FNVOffset64
	for _, v := range r {
		h = types.HashValue(h, v)
	}
	return h
}

// evalIntLimit evaluates a LIMIT or OFFSET expression; NULL yields ifNull.
func evalIntLimit(expr planner.BoundExpr, ctx *ExecCtx, ifNull int64) (int64, error) {
	v, err := Eval(expr, nil, ctx)
	if err != nil {
		return 0, err
	}
	if v.IsNull() {
		return ifNull, nil
	}
	iv, err := types.Cast(v, types.TypeInt)
	if err != nil {
		return 0, err
	}
	if iv.Int < 0 {
		return 0, nil
	}
	return iv.Int, nil
}
