package executor

import (
	"sandb/internal/planner"
	"sandb/internal/sql"
	"sandb/internal/types"
)

// --- HashJoinOp ---

type hashJoinEntry struct {
	keys    []types.Value
	row     types.Row
	matched bool
}

type HashJoinOp struct {
	plan  *planner.HashJoinPlan
	left  Operator
	right Operator

	built      bool
	buckets    map[uint64][]*hashJoinEntry
	buildRows  []*hashJoinEntry // for RIGHT / FULL unmatched emit
	probeOp    Operator
	probeKeys  []planner.BoundExpr
	probeLeft  bool // true if probing with Left (default when BuildRight=true)
	leftWidth  int
	rightWidth int

	// Streaming probe state
	curProbe   *Batch
	probeIdx   int
	curMatches []*hashJoinEntry
	matchIdx   int
	probeHit   bool
	probeDone  bool
	unmatchedI int
	out        Batch
}

func (o *HashJoinOp) buildHashTable(ctx *ExecCtx) error {
	o.built = true
	o.leftWidth = len(o.plan.Left.OutputSchema())
	o.rightWidth = len(o.plan.Right.OutputSchema())
	o.buckets = make(map[uint64][]*hashJoinEntry, 256)

	var buildOp Operator
	var buildKeyExprs []planner.BoundExpr

	if o.plan.BuildRight {
		buildOp = o.right
		buildKeyExprs = o.plan.RightKeys
		o.probeOp = o.left
		o.probeKeys = o.plan.LeftKeys
		o.probeLeft = true
	} else {
		buildOp = o.left
		buildKeyExprs = o.plan.LeftKeys
		o.probeOp = o.right
		o.probeKeys = o.plan.RightKeys
		o.probeLeft = false
	}

	trackAll := (o.plan.BuildRight && (o.plan.JoinType == sql.JoinRight || o.plan.JoinType == sql.JoinFull)) ||
		(!o.plan.BuildRight && (o.plan.JoinType == sql.JoinLeft || o.plan.JoinType == sql.JoinFull))

	for {
		b, err := buildOp.NextBatch(ctx)
		if err != nil {
			return err
		}
		if b == nil || len(b.Rows) == 0 {
			break
		}
		for _, r := range b.Rows {
			rowCopy := make(types.Row, len(r))
			copy(rowCopy, r)

			kVals := make([]types.Value, len(buildKeyExprs))
			hasNull := false
			h := types.FNVOffset64
			for i, ke := range buildKeyExprs {
				v, err := Eval(ke, rowCopy, ctx)
				if err != nil {
					return err
				}
				if v.IsNull() {
					hasNull = true
					break
				}
				kVals[i] = v
				h = types.HashValue(h, v)
			}
			entry := &hashJoinEntry{keys: kVals, row: rowCopy}
			if trackAll {
				o.buildRows = append(o.buildRows, entry)
			}
			if !hasNull {
				o.buckets[h] = append(o.buckets[h], entry)
			}
		}
	}
	return nil
}

func (o *HashJoinOp) NextBatch(ctx *ExecCtx) (*Batch, error) {
	if !o.built {
		if err := o.buildHashTable(ctx); err != nil {
			return nil, err
		}
	}

	o.out.Rows = o.out.Rows[:0]
	wantUnmatchedProbe := (o.probeLeft && (o.plan.JoinType == sql.JoinLeft || o.plan.JoinType == sql.JoinFull)) ||
		(!o.probeLeft && (o.plan.JoinType == sql.JoinRight || o.plan.JoinType == sql.JoinFull))
	wantUnmatchedBuild := (o.probeLeft && (o.plan.JoinType == sql.JoinRight || o.plan.JoinType == sql.JoinFull)) ||
		(!o.probeLeft && (o.plan.JoinType == sql.JoinLeft || o.plan.JoinType == sql.JoinFull))

	for len(o.out.Rows) < BatchSize {
		if o.probeDone {
			if !wantUnmatchedBuild || o.unmatchedI >= len(o.buildRows) {
				break
			}
			for o.unmatchedI < len(o.buildRows) && len(o.out.Rows) < BatchSize {
				ent := o.buildRows[o.unmatchedI]
				o.unmatchedI++
				if ent.matched {
					continue
				}
				if o.probeLeft {
					// build side is Right -> NULLs on Left, ent.row on Right
					o.out.Rows = append(o.out.Rows, combineRows(nil, o.leftWidth, ent.row, o.rightWidth))
				} else {
					// build side is Left -> ent.row on Left, NULLs on Right
					o.out.Rows = append(o.out.Rows, combineRows(ent.row, o.leftWidth, nil, o.rightWidth))
				}
			}
			break
		}

		// Pull next probe batch if needed
		if o.curProbe == nil || o.probeIdx >= len(o.curProbe.Rows) {
			b, err := o.probeOp.NextBatch(ctx)
			if err != nil {
				return nil, err
			}
			if b == nil || len(b.Rows) == 0 {
				o.probeDone = true
				continue
			}
			o.curProbe = b
			o.probeIdx = 0
			o.curMatches = nil
			o.matchIdx = 0
		}

		probeRow := o.curProbe.Rows[o.probeIdx]

		// First time visiting this probeRow -> look up bucket
		if o.curMatches == nil {
			h := types.FNVOffset64
			hasNull := false
			pKeys := make([]types.Value, len(o.probeKeys))
			for i, ke := range o.probeKeys {
				v, err := Eval(ke, probeRow, ctx)
				if err != nil {
					return nil, err
				}
				if v.IsNull() {
					hasNull = true
					break
				}
				pKeys[i] = v
				h = types.HashValue(h, v)
			}
			o.probeHit = false
			o.matchIdx = 0
			if hasNull {
				o.curMatches = emptyHashEntries
			} else {
				cands := o.buckets[h]
				if len(cands) == 0 {
					o.curMatches = emptyHashEntries
				} else {
					var exact []*hashJoinEntry
					for _, cand := range cands {
						if valuesEqual(pKeys, cand.keys) {
							exact = append(exact, cand)
						}
					}
					if len(exact) == 0 {
						o.curMatches = emptyHashEntries
					} else {
						o.curMatches = exact
					}
				}
			}
		}

		// Drain matches for current probeRow
		for o.matchIdx < len(o.curMatches) && len(o.out.Rows) < BatchSize {
			cand := o.curMatches[o.matchIdx]
			o.matchIdx++
			var combined types.Row
			if o.probeLeft {
				combined = combineRows(probeRow, o.leftWidth, cand.row, o.rightWidth)
			} else {
				combined = combineRows(cand.row, o.leftWidth, probeRow, o.rightWidth)
			}
			if o.plan.ResidualOn != nil {
				ok, err := EvalBool(o.plan.ResidualOn, combined, ctx)
				if err != nil {
					return nil, err
				}
				if !ok {
					continue
				}
			}
			o.probeHit = true
			cand.matched = true
			o.out.Rows = append(o.out.Rows, combined)
		}

		// Finished all matches for this probeRow
		if o.matchIdx >= len(o.curMatches) {
			if !o.probeHit && wantUnmatchedProbe {
				if o.probeLeft {
					o.out.Rows = append(o.out.Rows, combineRows(probeRow, o.leftWidth, nil, o.rightWidth))
				} else {
					o.out.Rows = append(o.out.Rows, combineRows(nil, o.leftWidth, probeRow, o.rightWidth))
				}
			}
			o.probeIdx++
			o.curMatches = nil
			o.matchIdx = 0
		}
	}

	if len(o.out.Rows) == 0 {
		return nil, nil
	}
	return &o.out, nil
}

var emptyHashEntries = []*hashJoinEntry{}

func (o *HashJoinOp) Close() error {
	_ = o.left.Close()
	return o.right.Close()
}

// --- IndexNestedLoopJoinOp ---

type IndexNestedLoopJoinOp struct {
	plan       *planner.IndexNestedLoopJoinPlan
	left       Operator
	leftWidth  int
	rightWidth int
	curLeft    *Batch
	leftIdx    int
	out        Batch
	done       bool
}

func (o *IndexNestedLoopJoinOp) NextBatch(ctx *ExecCtx) (*Batch, error) {
	if o.done {
		return nil, nil
	}
	if o.leftWidth == 0 && o.rightWidth == 0 {
		o.leftWidth = len(o.plan.Left.OutputSchema())
		o.rightWidth = len(o.plan.RightProj)
	}
	o.out.Rows = o.out.Rows[:0]

	td := o.plan.RightTable
	idx := o.plan.RightIndex
	var keyBuf []byte
	var scanEntries []ScanEntry

	for len(o.out.Rows) < BatchSize {
		if o.curLeft == nil || o.leftIdx >= len(o.curLeft.Rows) {
			b, err := o.left.NextBatch(ctx)
			if err != nil {
				return nil, err
			}
			if b == nil || len(b.Rows) == 0 {
				o.done = true
				break
			}
			o.curLeft = b
			o.leftIdx = 0
		}

		lRow := o.curLeft.Rows[o.leftIdx]
		o.leftIdx++

		// Evaluate lookup key(s) from outer row
		keyBuf = keyBuf[:0]
		valid := true
		for i, le := range o.plan.LookupExprs {
			v, err := Eval(le, lRow, ctx)
			if err != nil {
				return nil, err
			}
			if v.IsNull() {
				valid = false
				break
			}
			var targetCol int
			var desc bool
			if idx == nil {
				targetCol = td.PKCols[i]
			} else {
				targetCol = idx.ColIndices[i]
				desc = i < len(idx.DescFlags) && idx.DescFlags[i]
			}
			cv, ok := coerceExactKeyValue(v, td.Columns[targetCol].Type, ctx.Loc())
			if !ok {
				valid = false
				break
			}
			keyBuf = types.AppendKeyValue(keyBuf, cv, desc)
		}

		matched := false
		if valid {
			if idx == nil {
				// Direct O(log N) Primary Key point lookup!
				rRow, found, err := ctx.Backend.GetRowByPK(ctx.Tx, td, keyBuf, o.plan.RightProj)
				if err != nil {
					return nil, err
				}
				if found {
					ok := true
					if o.plan.RightFilter != nil {
						ok, err = EvalBool(o.plan.RightFilter, rRow, ctx)
						if err != nil {
							return nil, err
						}
					}
					if ok {
						comb := combineRows(lRow, o.leftWidth, rRow, o.rightWidth)
						if o.plan.ResidualOn != nil {
							ok, err = EvalBool(o.plan.ResidualOn, comb, ctx)
							if err != nil {
								return nil, err
							}
						}
						if ok {
							matched = true
							o.out.Rows = append(o.out.Rows, comb)
						}
					}
				}
			} else {
				// Secondary index prefix lookup!
				end := types.PrefixEnd(keyBuf)
				it, err := ctx.Backend.ScanIndex(ctx.Tx, td, idx, keyBuf, end, false, false, false, o.plan.RightProj, false)
				if err != nil {
					return nil, err
				}
				for {
					scanEntries, err = it.NextBatch(scanEntries, 64)
					if err != nil {
						_ = it.Close()
						return nil, err
					}
					if len(scanEntries) == 0 {
						break
					}
					for _, ent := range scanEntries {
						ok := true
						if o.plan.RightFilter != nil {
							ok, err = EvalBool(o.plan.RightFilter, ent.Row, ctx)
							if err != nil {
								_ = it.Close()
								return nil, err
							}
						}
						if !ok {
							continue
						}
						comb := combineRows(lRow, o.leftWidth, ent.Row, o.rightWidth)
						if o.plan.ResidualOn != nil {
							ok, err = EvalBool(o.plan.ResidualOn, comb, ctx)
							if err != nil {
								_ = it.Close()
								return nil, err
							}
						}
						if ok {
							matched = true
							o.out.Rows = append(o.out.Rows, comb)
						}
					}
				}
				_ = it.Close()
			}
		}

		if !matched && o.plan.JoinType == sql.JoinLeft {
			o.out.Rows = append(o.out.Rows, combineRows(lRow, o.leftWidth, nil, o.rightWidth))
		}
	}

	if len(o.out.Rows) == 0 {
		return nil, nil
	}
	return &o.out, nil
}

func (o *IndexNestedLoopJoinOp) Close() error { return o.left.Close() }

// --- NestedLoopJoinOp ---

type NestedLoopJoinOp struct {
	plan       *planner.NestedLoopJoinPlan
	left       Operator
	right      Operator
	loaded     bool
	rightRows  []types.Row
	rightHit   []bool
	leftWidth  int
	rightWidth int
	curLeft    *Batch
	leftIdx    int
	rightIdx   int
	leftHit    bool
	leftDone   bool
	unmatchedR int
	out        Batch
}

func (o *NestedLoopJoinOp) NextBatch(ctx *ExecCtx) (*Batch, error) {
	if !o.loaded {
		o.loaded = true
		o.leftWidth = len(o.plan.Left.OutputSchema())
		o.rightWidth = len(o.plan.Right.OutputSchema())
		for {
			b, err := o.right.NextBatch(ctx)
			if err != nil {
				return nil, err
			}
			if b == nil || len(b.Rows) == 0 {
				break
			}
			for _, r := range b.Rows {
				cp := make(types.Row, len(r))
				copy(cp, r)
				o.rightRows = append(o.rightRows, cp)
			}
		}
		if o.plan.JoinType == sql.JoinRight || o.plan.JoinType == sql.JoinFull {
			o.rightHit = make([]bool, len(o.rightRows))
		}
	}

	o.out.Rows = o.out.Rows[:0]
	for len(o.out.Rows) < BatchSize {
		if o.leftDone {
			if (o.plan.JoinType == sql.JoinRight || o.plan.JoinType == sql.JoinFull) && o.unmatchedR < len(o.rightRows) {
				for o.unmatchedR < len(o.rightRows) && len(o.out.Rows) < BatchSize {
					i := o.unmatchedR
					o.unmatchedR++
					if !o.rightHit[i] {
						o.out.Rows = append(o.out.Rows, combineRows(nil, o.leftWidth, o.rightRows[i], o.rightWidth))
					}
				}
			}
			break
		}

		if o.curLeft == nil || o.leftIdx >= len(o.curLeft.Rows) {
			b, err := o.left.NextBatch(ctx)
			if err != nil {
				return nil, err
			}
			if b == nil || len(b.Rows) == 0 {
				o.leftDone = true
				continue
			}
			o.curLeft = b
			o.leftIdx = 0
			o.rightIdx = 0
			o.leftHit = false
		}

		lRow := o.curLeft.Rows[o.leftIdx]
		for o.rightIdx < len(o.rightRows) && len(o.out.Rows) < BatchSize {
			rIdx := o.rightIdx
			o.rightIdx++
			comb := combineRows(lRow, o.leftWidth, o.rightRows[rIdx], o.rightWidth)
			if o.plan.On != nil {
				ok, err := EvalBool(o.plan.On, comb, ctx)
				if err != nil {
					return nil, err
				}
				if !ok {
					continue
				}
			}
			o.leftHit = true
			if o.rightHit != nil {
				o.rightHit[rIdx] = true
			}
			o.out.Rows = append(o.out.Rows, comb)
		}

		if o.rightIdx >= len(o.rightRows) {
			if !o.leftHit && (o.plan.JoinType == sql.JoinLeft || o.plan.JoinType == sql.JoinFull) {
				o.out.Rows = append(o.out.Rows, combineRows(lRow, o.leftWidth, nil, o.rightWidth))
			}
			o.leftIdx++
			o.rightIdx = 0
			o.leftHit = false
		}
	}

	if len(o.out.Rows) == 0 {
		return nil, nil
	}
	return &o.out, nil
}

func (o *NestedLoopJoinOp) Close() error {
	_ = o.left.Close()
	return o.right.Close()
}

// --- Join Helpers ---

func combineRows(left types.Row, leftW int, right types.Row, rightW int) types.Row {
	out := make(types.Row, leftW+rightW)
	if left != nil {
		copy(out[:leftW], left)
	}
	if right != nil {
		copy(out[leftW:], right)
	}
	return out
}

func valuesEqual(a, b []types.Value) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if types.Compare(a[i], b[i]) != 0 {
			return false
		}
	}
	return true
}
