package executor

import (
	"bytes"
	"math"
	"time"

	"sandb/internal/catalog"
	"sandb/internal/planner"
	"sandb/internal/types"
)

// --- EmptyOp & ValuesOp ---

type EmptyOp struct{}

func (*EmptyOp) NextBatch(*ExecCtx) (*Batch, error) { return nil, nil }
func (*EmptyOp) Close() error                       { return nil }

type ValuesOp struct {
	done bool
}

func (o *ValuesOp) NextBatch(*ExecCtx) (*Batch, error) {
	if o.done {
		return nil, nil
	}
	o.done = true
	return &Batch{Rows: []types.Row{{}}}, nil
}
func (*ValuesOp) Close() error { return nil }

// --- TableFuncOp ---

type TableFuncOp struct {
	plan *planner.TableFuncPlan
	done bool
	rows []types.Row
	pos  int
}

func (o *TableFuncOp) NextBatch(ctx *ExecCtx) (*Batch, error) {
	if !o.done {
		o.done = true
		if ctx == nil || ctx.Backend == nil {
			return nil, nil
		}
		args := make([]types.Value, len(o.plan.Args))
		for i, a := range o.plan.Args {
			v, err := Eval(a, nil, ctx)
			if err != nil {
				return nil, err
			}
			args[i] = v
		}
		rows, err := ctx.Backend.CallTableFunc(ctx, o.plan.FuncName, args)
		if err != nil {
			return nil, err
		}
		o.rows = rows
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

func (*TableFuncOp) Close() error { return nil }

// --- TableScanOp ---

type TableScanOp struct {
	plan    *planner.TableScanPlan
	iter    RowIter
	entries []ScanEntry
	batch   Batch
	done    bool
}

func (o *TableScanOp) NextBatch(ctx *ExecCtx) (*Batch, error) {
	if o.done {
		return nil, nil
	}
	if o.iter == nil {
		it, err := ctx.Backend.ScanTable(ctx.Tx, o.plan.Table, nil, nil, false, o.plan.Reverse, o.plan.ProjCols, o.plan.NeedPK)
		if err != nil {
			return nil, err
		}
		o.iter = it
	}

	for {
		var err error
		o.entries, err = o.iter.NextBatch(o.entries, BatchSize)
		if err != nil {
			return nil, err
		}
		if len(o.entries) == 0 {
			o.done = true
			return nil, nil
		}

		o.batch.Rows = o.batch.Rows[:0]
		if o.plan.NeedPK {
			o.batch.PKs = o.batch.PKs[:0]
		}
		for _, ent := range o.entries {
			if o.plan.Filter != nil {
				ok, err := EvalBool(o.plan.Filter, ent.Row, ctx)
				if err != nil {
					return nil, err
				}
				if !ok {
					continue
				}
			}
			o.batch.Rows = append(o.batch.Rows, ent.Row)
			if o.plan.NeedPK {
				o.batch.PKs = append(o.batch.PKs, ent.PK)
			}
		}
		if len(o.batch.Rows) > 0 {
			return &o.batch, nil
		}
	}
}

func (o *TableScanOp) Close() error {
	if o.iter != nil {
		return o.iter.Close()
	}
	return nil
}

// --- PKLookupOp ---

type PKLookupOp struct {
	plan *planner.PKLookupPlan
	done bool
}

func (o *PKLookupOp) NextBatch(ctx *ExecCtx) (*Batch, error) {
	if o.done {
		return nil, nil
	}
	o.done = true

	td := o.plan.Table
	b := &Batch{
		Rows: make([]types.Row, 0, len(o.plan.KeySets)),
	}
	if o.plan.NeedPK {
		b.PKs = make([][]byte, 0, len(o.plan.KeySets))
	}

	seen := make(map[string]struct{}, len(o.plan.KeySets))
	var keyBuf []byte
	for _, ks := range o.plan.KeySets {
		keyBuf = keyBuf[:0]
		valid := true
		for i, expr := range ks {
			v, err := Eval(expr, nil, ctx)
			if err != nil {
				return nil, err
			}
			if v.IsNull() {
				valid = false
				break
			}
			// Coerce lookup value to the PK column's exact DataType so key bytes match!
			targetType := td.Columns[td.PKCols[i]].Type
			cv, ok := coerceExactKeyValue(v, targetType, ctx.Loc())
			if !ok {
				valid = false
				break
			}
			keyBuf = types.AppendKeyValue(keyBuf, cv, false)
		}
		if !valid {
			continue
		}
		kStr := string(keyBuf)
		if _, dup := seen[kStr]; dup {
			continue
		}
		seen[kStr] = struct{}{}

		row, found, err := ctx.Backend.GetRowByPK(ctx.Tx, td, keyBuf, o.plan.ProjCols)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		if o.plan.Filter != nil {
			ok, err := EvalBool(o.plan.Filter, row, ctx)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		}
		b.Rows = append(b.Rows, row)
		if o.plan.NeedPK {
			b.PKs = append(b.PKs, append([]byte(nil), keyBuf...))
		}
	}
	if len(b.Rows) == 0 {
		return nil, nil
	}
	return b, nil
}

func (*PKLookupOp) Close() error { return nil }

// --- PKRangeOp ---

type PKRangeOp struct {
	plan    *planner.PKRangePlan
	iter    RowIter
	entries []ScanEntry
	batch   Batch
	done    bool
}

func (o *PKRangeOp) NextBatch(ctx *ExecCtx) (*Batch, error) {
	if o.done {
		return nil, nil
	}
	if o.iter == nil {
		startKey, endKey, endInc, empty, err := evalKeyBounds(
			o.plan.Table, o.plan.Table.PKCols, nil, o.plan.Low, o.plan.High, ctx,
		)
		if err != nil {
			return nil, err
		}
		if empty {
			o.done = true
			return nil, nil
		}
		it, err := ctx.Backend.ScanTable(ctx.Tx, o.plan.Table, startKey, endKey, endInc, o.plan.Reverse, o.plan.ProjCols, o.plan.NeedPK)
		if err != nil {
			return nil, err
		}
		o.iter = it
	}

	for {
		var err error
		o.entries, err = o.iter.NextBatch(o.entries, BatchSize)
		if err != nil {
			return nil, err
		}
		if len(o.entries) == 0 {
			o.done = true
			return nil, nil
		}

		o.batch.Rows = o.batch.Rows[:0]
		if o.plan.NeedPK {
			o.batch.PKs = o.batch.PKs[:0]
		}
		for _, ent := range o.entries {
			if o.plan.Filter != nil {
				ok, err := EvalBool(o.plan.Filter, ent.Row, ctx)
				if err != nil {
					return nil, err
				}
				if !ok {
					continue
				}
			}
			o.batch.Rows = append(o.batch.Rows, ent.Row)
			if o.plan.NeedPK {
				o.batch.PKs = append(o.batch.PKs, ent.PK)
			}
		}
		if len(o.batch.Rows) > 0 {
			return &o.batch, nil
		}
	}
}

func (o *PKRangeOp) Close() error {
	if o.iter != nil {
		return o.iter.Close()
	}
	return nil
}

// --- IndexScanOp ---

type IndexScanOp struct {
	plan    *planner.IndexScanPlan
	iter    RowIter
	entries []ScanEntry
	batch   Batch
	keyIdx  int
	done    bool
	seenPKs map[string]struct{} // deduplicate IN-list multi-key probes
}

func (o *IndexScanOp) NextBatch(ctx *ExecCtx) (*Batch, error) {
	if o.done {
		return nil, nil
	}

	// IN-list multi-key index lookup path
	if len(o.plan.KeySets) > 0 {
		return o.nextKeySetsBatch(ctx)
	}

	// Single range / equality / ordered index scan path
	if o.iter == nil {
		startKey, endKey, endInc, empty, err := evalKeyBounds(
			o.plan.Table, o.plan.Index.ColIndices, o.plan.Index.DescFlags, o.plan.Low, o.plan.High, ctx,
		)
		if err != nil {
			return nil, err
		}
		if empty {
			o.done = true
			return nil, nil
		}
		it, err := ctx.Backend.ScanIndex(
			ctx.Tx, o.plan.Table, o.plan.Index,
			startKey, endKey, endInc, o.plan.Reverse,
			o.plan.Covering, o.plan.ProjCols, o.plan.NeedPK,
		)
		if err != nil {
			return nil, err
		}
		o.iter = it
	}

	for {
		var err error
		o.entries, err = o.iter.NextBatch(o.entries, BatchSize)
		if err != nil {
			return nil, err
		}
		if len(o.entries) == 0 {
			o.done = true
			return nil, nil
		}
		o.batch.Rows = o.batch.Rows[:0]
		if o.plan.NeedPK {
			o.batch.PKs = o.batch.PKs[:0]
		}
		for _, ent := range o.entries {
			if o.plan.Filter != nil {
				ok, err := EvalBool(o.plan.Filter, ent.Row, ctx)
				if err != nil {
					return nil, err
				}
				if !ok {
					continue
				}
			}
			o.batch.Rows = append(o.batch.Rows, ent.Row)
			if o.plan.NeedPK {
				o.batch.PKs = append(o.batch.PKs, ent.PK)
			}
		}
		if len(o.batch.Rows) > 0 {
			return &o.batch, nil
		}
	}
}

func (o *IndexScanOp) nextKeySetsBatch(ctx *ExecCtx) (*Batch, error) {
	if o.seenPKs == nil && len(o.plan.KeySets) > 1 {
		o.seenPKs = make(map[string]struct{})
	}
	o.batch.Rows = o.batch.Rows[:0]
	if o.plan.NeedPK {
		o.batch.PKs = o.batch.PKs[:0]
	}

	for len(o.batch.Rows) < BatchSize {
		if o.iter == nil {
			if o.keyIdx >= len(o.plan.KeySets) {
				o.done = true
				break
			}
			ks := o.plan.KeySets[o.keyIdx]
			o.keyIdx++

			var prefix []byte
			valid := true
			for i, expr := range ks {
				v, err := Eval(expr, nil, ctx)
				if err != nil {
					return nil, err
				}
				if v.IsNull() {
					valid = false
					break
				}
				ci := o.plan.Index.ColIndices[i]
				cv, ok := coerceExactKeyValue(v, o.plan.Table.Columns[ci].Type, ctx.Loc())
				if !ok {
					valid = false
					break
				}
				desc := i < len(o.plan.Index.DescFlags) && o.plan.Index.DescFlags[i]
				prefix = types.AppendKeyValue(prefix, cv, desc)
			}
			if !valid {
				continue
			}
			end := types.PrefixEnd(prefix)
			needPK := o.plan.NeedPK || o.seenPKs != nil
			it, err := ctx.Backend.ScanIndex(
				ctx.Tx, o.plan.Table, o.plan.Index,
				prefix, end, false, o.plan.Reverse,
				o.plan.Covering && !needPK, o.plan.ProjCols, needPK,
			)
			if err != nil {
				return nil, err
			}
			o.iter = it
		}

		var err error
		o.entries, err = o.iter.NextBatch(o.entries, BatchSize-len(o.batch.Rows))
		if err != nil {
			return nil, err
		}
		if len(o.entries) == 0 {
			_ = o.iter.Close()
			o.iter = nil
			continue
		}
		for _, ent := range o.entries {
			if o.seenPKs != nil {
				k := string(ent.PK)
				if _, dup := o.seenPKs[k]; dup {
					continue
				}
				o.seenPKs[k] = struct{}{}
			}
			if o.plan.Filter != nil {
				ok, err := EvalBool(o.plan.Filter, ent.Row, ctx)
				if err != nil {
					return nil, err
				}
				if !ok {
					continue
				}
			}
			o.batch.Rows = append(o.batch.Rows, ent.Row)
			if o.plan.NeedPK {
				o.batch.PKs = append(o.batch.PKs, ent.PK)
			}
		}
	}

	if len(o.batch.Rows) == 0 {
		return nil, nil
	}
	return &o.batch, nil
}

func (o *IndexScanOp) Close() error {
	if o.iter != nil {
		return o.iter.Close()
	}
	return nil
}

// --- FilterOp & ProjectOp ---

type FilterOp struct {
	child Operator
	pred  planner.BoundExpr
}

func (o *FilterOp) NextBatch(ctx *ExecCtx) (*Batch, error) {
	for {
		b, err := o.child.NextBatch(ctx)
		if err != nil || b == nil {
			return nil, err
		}
		// Compact matching rows in-place with zero extra slice allocation!
		w := 0
		for i, row := range b.Rows {
			ok, err := EvalBool(o.pred, row, ctx)
			if err != nil {
				return nil, err
			}
			if ok {
				b.Rows[w] = row
				if len(b.PKs) > i {
					b.PKs[w] = b.PKs[i]
				}
				w++
			}
		}
		b.Rows = b.Rows[:w]
		if len(b.PKs) > 0 {
			b.PKs = b.PKs[:w]
		}
		if w > 0 {
			return b, nil
		}
	}
}

func (o *FilterOp) Close() error { return o.child.Close() }

type ProjectOp struct {
	child Operator
	exprs []planner.BoundExpr
	out   Batch
}

func (o *ProjectOp) NextBatch(ctx *ExecCtx) (*Batch, error) {
	b, err := o.child.NextBatch(ctx)
	if err != nil || b == nil {
		return nil, err
	}
	n := len(b.Rows)
	m := len(o.exprs)
	if cap(o.out.Rows) < n {
		o.out.Rows = make([]types.Row, n)
	} else {
		o.out.Rows = o.out.Rows[:n]
	}

	for i, inRow := range b.Rows {
		outRow := o.out.Rows[i]
		if cap(outRow) < m {
			outRow = make(types.Row, m)
		} else {
			outRow = outRow[:m]
		}
		for j, expr := range o.exprs {
			v, err := Eval(expr, inRow, ctx)
			if err != nil {
				return nil, err
			}
			outRow[j] = v
		}
		o.out.Rows[i] = outRow
	}
	o.out.PKs = b.PKs
	return &o.out, nil
}

func (o *ProjectOp) Close() error { return o.child.Close() }

// --- Shared Key Bound Encoding ---

func evalKeyBounds(
	td *catalog.TableDef,
	keyCols []int,
	descFlags []bool,
	low, high *planner.KeyBound,
	ctx *ExecCtx,
) (startKey, endKey []byte, endInc, empty bool, err error) {
	if low != nil {
		var buf []byte
		effInc := low.Inclusive
		unboundedLow := false
		for i, expr := range low.Exprs {
			v, e := Eval(expr, nil, ctx)
			if e != nil {
				return nil, nil, false, false, e
			}
			if v.IsNull() {
				// SQL comparisons with NULL never match!
				return nil, nil, false, true, nil
			}
			desc := i < len(descFlags) && descFlags[i]
			targetType := td.Columns[keyCols[i]].Type
			if i+1 < len(low.Exprs) {
				// Leading equality prefix column must match exactly
				cv, ok := coerceExactKeyValue(v, targetType, ctx.Loc())
				if !ok {
					return nil, nil, false, true, nil
				}
				buf = types.AppendKeyValue(buf, cv, desc)
			} else {
				// Final column in lower bound: compute exact/safe integer rounding for float bounds
				cv, inc, status := coerceRangeBoundValue(v, targetType, false, desc, effInc, ctx.Loc())
				switch status {
				case boundEmpty:
					return nil, nil, false, true, nil
				case boundUnbounded:
					// Bound is satisfied by all values of this column; keep prefix (if any) as inclusive lower bound
					effInc = true
					if i == 0 {
						unboundedLow = true
					}
				case boundValid:
					effInc = inc
					buf = types.AppendKeyValue(buf, cv, desc)
				}
			}
		}
		if !unboundedLow {
			if effInc {
				startKey = buf
			} else {
				// Exclusive lower bound on prefix -> skip all keys sharing prefix!
				startKey = types.PrefixEnd(buf)
				if startKey == nil {
					return nil, nil, false, true, nil
				}
			}
		}
	}

	if high != nil {
		var buf []byte
		effInc := high.Inclusive
		unboundedHigh := false
		for i, expr := range high.Exprs {
			v, e := Eval(expr, nil, ctx)
			if e != nil {
				return nil, nil, false, false, e
			}
			if v.IsNull() {
				return nil, nil, false, true, nil
			}
			desc := i < len(descFlags) && descFlags[i]
			targetType := td.Columns[keyCols[i]].Type
			if i+1 < len(high.Exprs) {
				cv, ok := coerceExactKeyValue(v, targetType, ctx.Loc())
				if !ok {
					return nil, nil, false, true, nil
				}
				buf = types.AppendKeyValue(buf, cv, desc)
			} else {
				cv, inc, status := coerceRangeBoundValue(v, targetType, true, desc, effInc, ctx.Loc())
				switch status {
				case boundEmpty:
					return nil, nil, false, true, nil
				case boundUnbounded:
					effInc = true
					if i == 0 {
						unboundedHigh = true
					}
				case boundValid:
					effInc = inc
					buf = types.AppendKeyValue(buf, cv, desc)
				}
			}
		}
		if !unboundedHigh {
			if effInc {
				// Include every key starting with prefix -> exclusive upper bound is PrefixEnd(buf)!
				endKey = types.PrefixEnd(buf)
				endInc = false
			} else {
				// Strictly less than prefix -> exclusive upper bound is buf!
				endKey = buf
				endInc = false
			}
		}
	}

	if startKey != nil && endKey != nil && bytes.Compare(startKey, endKey) >= 0 {
		return nil, nil, false, true, nil
	}
	return startKey, endKey, endInc, false, nil
}

type boundCoerceStatus uint8

const (
	boundValid boundCoerceStatus = iota
	boundEmpty
	boundUnbounded
)

// coerceExactKeyValue coerces v to target for EXACT equality index lookups.
// Returns (val, false) when no stored value of target type can compare equal to v.
func coerceExactKeyValue(v types.Value, target types.DataType, loc *time.Location) (types.Value, bool) {
	if v.Type == target {
		return v, true
	}
	if v.Type == types.TypeFloat && target == types.TypeInt {
		f := v.AsFloat()
		if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
			return types.NullValue(), false
		}
		if f < float64(math.MinInt64) || f >= 9223372036854775808.0 {
			return types.NullValue(), false
		}
		iv := types.IntValue(int64(f))
		if types.Compare(v, iv) != 0 {
			return types.NullValue(), false
		}
		return iv, true
	}
	if v.Type == types.TypeInt && target == types.TypeFloat {
		return types.FloatValue(float64(v.Int)), true
	}
	if (v.Type == types.TypeTimestamp || v.Type == types.TypeTimestamptz) && (target == types.TypeTimestamp || target == types.TypeTimestamptz) {
		if target == types.TypeTimestamp {
			return types.TimestampNanosValue(v.Int), true
		}
		return types.TimestamptzNanosValue(v.Int, ""), true
	}
	if v.Type == types.TypeText && (target == types.TypeTimestamp || target == types.TypeTimestamptz) {
		cv, err := types.CastInZone(v, target, loc)
		if err != nil {
			return types.NullValue(), false
		}
		return cv, true
	}
	if (v.Type == types.TypeText && target == types.TypeBlob) || (v.Type == types.TypeBlob && target == types.TypeText) {
		cv, err := types.CastInZone(v, target, loc)
		if err != nil {
			return types.NullValue(), false
		}
		return cv, true
	}
	// Other cross-type comparisons (e.g. Text vs Int): types.Compare never considers them equal!
	return types.NullValue(), false
}

// coerceRangeBoundValue converts a range bound value v into target column's key space without
// EVER dropping matching rows (residual fullFilter always re-checks exact SQL comparison).
// isUpper indicates whether this is the byte-order upper bound (high) or lower bound (low).
func coerceRangeBoundValue(v types.Value, target types.DataType, isUpper, desc, inclusive bool, loc *time.Location) (types.Value, bool, boundCoerceStatus) {
	if v.Type == target {
		return v, inclusive, boundValid
	}
	if v.Type == types.TypeFloat && target == types.TypeInt {
		f := v.AsFloat()
		if math.IsNaN(f) {
			return types.NullValue(), false, boundUnbounded
		}
		// Determine whether byte-order bound represents logical lower (int >= f) or logical upper (int <= f).
		// ASC low  (isUpper=false, desc=false) => logical lower (int >= f)
		// DESC high (isUpper=true,  desc=true) => logical lower (int >= f)
		// ASC high (isUpper=true,  desc=false) => logical upper (int <= f)
		// DESC low (isUpper=false, desc=true)  => logical upper (int <= f)
		isLogicalLower := (isUpper == desc)
		const maxInt64AsFloat = 9223372036854775808.0 // 2^63
		if isLogicalLower {
			if f >= maxInt64AsFloat {
				return types.NullValue(), false, boundEmpty
			}
			if f < float64(math.MinInt64) {
				return types.NullValue(), false, boundUnbounded
			}
			if f == math.Trunc(f) {
				return types.IntValue(int64(f)), inclusive, boundValid
			}
			// Fractional f: smallest int > f is ceil(f) (inclusive!)
			c := math.Ceil(f)
			if c >= maxInt64AsFloat {
				return types.NullValue(), false, boundEmpty
			}
			return types.IntValue(int64(c)), true, boundValid
		}
		// Logical upper (int <= f or int < f)
		if f < float64(math.MinInt64) {
			return types.NullValue(), false, boundEmpty
		}
		if f >= maxInt64AsFloat {
			return types.NullValue(), false, boundUnbounded
		}
		if f == math.Trunc(f) {
			return types.IntValue(int64(f)), inclusive, boundValid
		}
		// Fractional f: largest int < f is floor(f) (inclusive!)
		fl := math.Floor(f)
		if fl < float64(math.MinInt64) {
			return types.NullValue(), false, boundEmpty
		}
		return types.IntValue(int64(fl)), true, boundValid
	}
	if v.Type == types.TypeInt && target == types.TypeFloat {
		return types.FloatValue(float64(v.Int)), inclusive, boundValid
	}
	if (v.Type == types.TypeTimestamp || v.Type == types.TypeTimestamptz) && (target == types.TypeTimestamp || target == types.TypeTimestamptz) {
		if target == types.TypeTimestamp {
			return types.TimestampNanosValue(v.Int), inclusive, boundValid
		}
		return types.TimestamptzNanosValue(v.Int, ""), inclusive, boundValid
	}
	if v.Type == types.TypeText && (target == types.TypeTimestamp || target == types.TypeTimestamptz) {
		if cv, err := types.CastInZone(v, target, loc); err == nil {
			return cv, inclusive, boundValid
		}
	}
	if (v.Type == types.TypeText && target == types.TypeBlob) || (v.Type == types.TypeBlob && target == types.TypeText) {
		if cv, err := types.CastInZone(v, target, loc); err == nil {
			return cv, inclusive, boundValid
		}
	}
	// Fallback: leave bound unbounded so residual filter enforces exact SQL cross-type semantics!
	return types.NullValue(), false, boundUnbounded
}
