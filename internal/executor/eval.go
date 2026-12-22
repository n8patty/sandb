package executor

import (
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"sandb/internal/planner"
	"sandb/internal/sql"
	"sandb/internal/types"
)

// Eval evaluates a BoundExpr against row and ctx.
func Eval(e planner.BoundExpr, row types.Row, ctx *ExecCtx) (types.Value, error) {
	switch x := e.(type) {
	case *planner.BoundLiteral:
		return x.Val, nil

	case *planner.BoundParam:
		if x.Index < 1 || x.Index > len(ctx.Params) {
			return types.NullValue(), fmt.Errorf("missing parameter $%d (have %d)", x.Index, len(ctx.Params))
		}
		return ctx.Params[x.Index-1], nil

	case *planner.BoundColRef:
		if x.OuterDepth == 0 {
			if x.Idx < 0 || x.Idx >= len(row) {
				return types.NullValue(), nil
			}
			return row[x.Idx], nil
		}
		oi := x.OuterDepth - 1
		if oi < len(ctx.OuterRows) && x.Idx < len(ctx.OuterRows[oi]) {
			return ctx.OuterRows[oi][x.Idx], nil
		}
		return types.NullValue(), nil

	case *planner.BoundUnary:
		v, err := Eval(x.Expr, row, ctx)
		if err != nil {
			return types.NullValue(), err
		}
		if v.IsNull() {
			return types.NullValue(), nil
		}
		switch x.Op {
		case sql.TokPlus:
			return v, nil
		case sql.TokMinus:
			return types.Arith(types.OpSub, types.IntValue(0), v)
		case sql.KwNOT:
			b, err := toBool(v)
			if err != nil {
				return types.NullValue(), err
			}
			return types.BoolValue(!b), nil
		}
		return types.NullValue(), fmt.Errorf("unsupported unary op")

	case *planner.BoundBinary:
		return evalBinary(x, row, ctx)

	case *planner.BoundIsNull:
		v, err := Eval(x.Expr, row, ctx)
		if err != nil {
			return types.NullValue(), err
		}
		isNull := v.IsNull()
		if x.Not {
			return types.BoolValue(!isNull), nil
		}
		return types.BoolValue(isNull), nil

	case *planner.BoundIsDistinct:
		return evalIsDistinct(x, row, ctx)

	case *planner.BoundInList:
		if len(x.List) == 0 {
			return types.BoolValue(x.Not), nil
		}
		lv, err := Eval(x.Expr, row, ctx)
		if err != nil {
			return types.NullValue(), err
		}
		if lv.IsNull() {
			return types.NullValue(), nil
		}
		hasNull := false
		for _, item := range x.List {
			rv, err := Eval(item, row, ctx)
			if err != nil {
				return types.NullValue(), err
			}
			if rv.IsNull() {
				hasNull = true
				continue
			}
			if compareValues(lv, rv, ctx) == 0 {
				return types.BoolValue(!x.Not), nil
			}
		}
		if hasNull {
			return types.NullValue(), nil
		}
		return types.BoolValue(x.Not), nil

	case *planner.BoundInSubquery:
		lv, err := Eval(x.Expr, row, ctx)
		if err != nil {
			return types.NullValue(), err
		}
		var set *inSubquerySet
		if !x.Correlated && ctx.inCache != nil {
			set = ctx.inCache[x.SubID]
		}
		if set == nil {
			subCtx := ctx
			if x.Correlated {
				subCtx = ctx.withOuterRow(row)
			}
			set = &inSubquerySet{buckets: make(map[uint64][]types.Value)}
			op, err := BuildOperator(x.SubPlan)
			if err != nil {
				return types.NullValue(), err
			}
			for {
				b, err := op.NextBatch(subCtx)
				if err != nil {
					_ = op.Close()
					return types.NullValue(), err
				}
				if b == nil || len(b.Rows) == 0 {
					break
				}
				for _, r := range b.Rows {
					if len(r) > 0 {
						set.add(r[0])
					}
				}
			}
			_ = op.Close()
			if !x.Correlated {
				if ctx.inCache == nil {
					ctx.inCache = make(map[int]*inSubquerySet)
				}
				ctx.inCache[x.SubID] = set
			}
		}
		matched, isNull := set.contains(lv)
		if isNull {
			return types.NullValue(), nil
		}
		if x.Not {
			return types.BoolValue(!matched), nil
		}
		return types.BoolValue(matched), nil

	case *planner.BoundBetween:
		v, err := Eval(x.Expr, row, ctx)
		if err != nil {
			return types.NullValue(), err
		}
		lo, err := Eval(x.Low, row, ctx)
		if err != nil {
			return types.NullValue(), err
		}
		hi, err := Eval(x.High, row, ctx)
		if err != nil {
			return types.NullValue(), err
		}
		if v.IsNull() {
			return types.NullValue(), nil
		}
		// SQL standard 3-valued logic: (v >= lo) AND (v <= hi)
		geFalse := !lo.IsNull() && compareValues(v, lo, ctx) < 0
		leFalse := !hi.IsNull() && compareValues(v, hi, ctx) > 0
		if geFalse || leFalse {
			// Definitely FALSE even if the other bound is NULL!
			return types.BoolValue(x.Not), nil
		}
		if lo.IsNull() || hi.IsNull() {
			return types.NullValue(), nil
		}
		return types.BoolValue(!x.Not), nil

	case *planner.BoundLike:
		v, err := Eval(x.Expr, row, ctx)
		if err != nil {
			return types.NullValue(), err
		}
		p, err := Eval(x.Pattern, row, ctx)
		if err != nil {
			return types.NullValue(), err
		}
		if v.IsNull() || p.IsNull() {
			return types.NullValue(), nil
		}
		matched := matchLike(v.String(), p.String(), x.CaseInsensitive)
		if x.Not {
			return types.BoolValue(!matched), nil
		}
		return types.BoolValue(matched), nil

	case *planner.BoundCase:
		var operand types.Value
		hasOp := x.Operand != nil
		if hasOp {
			var err error
			operand, err = Eval(x.Operand, row, ctx)
			if err != nil {
				return types.NullValue(), err
			}
		}
		for _, w := range x.Whens {
			wv, err := Eval(w.When, row, ctx)
			if err != nil {
				return types.NullValue(), err
			}
			var match bool
			if hasOp {
				match = !operand.IsNull() && !wv.IsNull() && compareValues(operand, wv, ctx) == 0
			} else {
				match = !wv.IsNull() && wv.AsBool()
			}
			if match {
				return Eval(w.Then, row, ctx)
			}
		}
		if x.Else != nil {
			return Eval(x.Else, row, ctx)
		}
		return types.NullValue(), nil

	case *planner.BoundCast:
		v, err := Eval(x.Expr, row, ctx)
		if err != nil {
			return types.NullValue(), err
		}
		return types.CastInZone(v, x.Target, ctx.Loc())

	case *planner.BoundAtTimeZone:
		v, err := Eval(x.Expr, row, ctx)
		if err != nil {
			return types.NullValue(), err
		}
		zv, err := Eval(x.Zone, row, ctx)
		if err != nil {
			return types.NullValue(), err
		}
		if v.IsNull() || zv.IsNull() {
			return types.NullValue(), nil
		}
		return types.ApplyAtTimeZone(v, zv.String(), ctx.Loc())

	case *planner.BoundExtract:
		return evalExtract(x, row, ctx)

	case *planner.BoundCall:
		return evalScalarCall(x, row, ctx)

	case *planner.BoundSubquery:
		if !x.Correlated && ctx.scalarCache != nil {
			if cached, ok := ctx.scalarCache[x.SubID]; ok {
				return cached, nil
			}
		}
		subCtx := ctx
		if x.Correlated {
			subCtx = ctx.withOuterRow(row)
		}
		op, err := BuildOperator(x.SubPlan)
		if err != nil {
			return types.NullValue(), err
		}
		val := types.NullValue()
		count := 0
		for {
			b, err := op.NextBatch(subCtx)
			if err != nil {
				_ = op.Close()
				return types.NullValue(), err
			}
			if b == nil || len(b.Rows) == 0 {
				break
			}
			for _, r := range b.Rows {
				count++
				if count > 1 {
					_ = op.Close()
					return types.NullValue(), fmt.Errorf("scalar subquery returned more than one row")
				}
				if len(r) > 0 {
					val = r[0]
				}
			}
		}
		_ = op.Close()
		if !x.Correlated {
			if ctx.scalarCache == nil {
				ctx.scalarCache = make(map[int]types.Value)
			}
			ctx.scalarCache[x.SubID] = val
		}
		return val, nil

	case *planner.BoundExists:
		if !x.Correlated && ctx.existsCache != nil {
			if cached, ok := ctx.existsCache[x.SubID]; ok {
				if x.Not {
					return types.BoolValue(!cached), nil
				}
				return types.BoolValue(cached), nil
			}
		}
		subCtx := ctx
		if x.Correlated {
			subCtx = ctx.withOuterRow(row)
		}
		op, err := BuildOperator(x.SubPlan)
		if err != nil {
			return types.NullValue(), err
		}
		found := false
		for {
			b, err := op.NextBatch(subCtx)
			if err != nil {
				_ = op.Close()
				return types.NullValue(), err
			}
			if b == nil || len(b.Rows) == 0 {
				break
			}
			found = true
			break // Short-circuit on first matching row!
		}
		_ = op.Close()
		if !x.Correlated {
			if ctx.existsCache == nil {
				ctx.existsCache = make(map[int]bool)
			}
			ctx.existsCache[x.SubID] = found
		}
		if x.Not {
			return types.BoolValue(!found), nil
		}
		return types.BoolValue(found), nil

	default:
		return types.NullValue(), fmt.Errorf("unsupported bound expr %T", e)
	}
}

// EvalBool evaluates a predicate expression and returns true iff the result is SQL TRUE.
func EvalBool(e planner.BoundExpr, row types.Row, ctx *ExecCtx) (bool, error) {
	v, err := Eval(e, row, ctx)
	if err != nil {
		return false, err
	}
	if v.IsNull() {
		return false, nil
	}
	return toBool(v)
}

func toBool(v types.Value) (bool, error) {
	switch v.Type {
	case types.TypeBool:
		return v.Int != 0, nil
	case types.TypeInt:
		return v.Int != 0, nil
	case types.TypeFloat:
		return v.AsFloat() != 0, nil
	default:
		return false, fmt.Errorf("cannot use %s as boolean", v.Type)
	}
}

func evalIsDistinct(x *planner.BoundIsDistinct, row types.Row, ctx *ExecCtx) (types.Value, error) {
	distinct, err := exprsAreDistinct(x.Left, x.Right, row, ctx)
	if err != nil {
		return types.NullValue(), err
	}
	if x.Not {
		return types.BoolValue(!distinct), nil
	}
	return types.BoolValue(distinct), nil
}

// exprsAreDistinct recursively evaluates PostgreSQL IS DISTINCT FROM on scalars and (nested) ROW tuples.
func exprsAreDistinct(left, right planner.BoundExpr, row types.Row, ctx *ExecCtx) (bool, error) {
	lRow, lIsRow := left.(*planner.BoundRow)
	rRow, rIsRow := right.(*planner.BoundRow)
	if lIsRow || rIsRow {
		if !lIsRow || !rIsRow {
			return false, fmt.Errorf("cannot compare row value with scalar value")
		}
		if len(lRow.Elems) != len(rRow.Elems) {
			return false, fmt.Errorf("cannot compare rows of different lengths (%d vs %d)", len(lRow.Elems), len(rRow.Elems))
		}
		for i := range lRow.Elems {
			d, err := exprsAreDistinct(lRow.Elems[i], rRow.Elems[i], row, ctx)
			if err != nil {
				return false, err
			}
			if d {
				return true, nil
			}
		}
		return false, nil
	}

	lv, err := Eval(left, row, ctx)
	if err != nil {
		return false, err
	}
	rv, err := Eval(right, row, ctx)
	if err != nil {
		return false, err
	}
	if lv.IsNull() && rv.IsNull() {
		return false, nil
	}
	if lv.IsNull() != rv.IsNull() {
		return true, nil
	}
	return compareValues(lv, rv, ctx) != 0, nil
}

// evalRowComparison evaluates SQL standard 3-valued tuple comparisons (=, !=, <, <=, >, >=),
// including nested ROW(...) constructors.
func evalRowComparison(op sql.TokenKind, left, right planner.BoundExpr, row types.Row, ctx *ExecCtx) (types.Value, error) {
	lRow, okL := left.(*planner.BoundRow)
	rRow, okR := right.(*planner.BoundRow)
	if !okL || !okR {
		return types.NullValue(), fmt.Errorf("cannot compare row value with scalar value")
	}
	if len(lRow.Elems) != len(rRow.Elems) {
		return types.NullValue(), fmt.Errorf("cannot compare rows of different lengths (%d vs %d)", len(lRow.Elems), len(rRow.Elems))
	}
	switch op {
	case sql.TokEq, sql.TokNeq:
		hasNull := false
		for i := range lRow.Elems {
			if _, subL := lRow.Elems[i].(*planner.BoundRow); subL {
				subRes, err := evalRowComparison(sql.TokEq, lRow.Elems[i], rRow.Elems[i], row, ctx)
				if err != nil {
					return types.NullValue(), err
				}
				if subRes.IsNull() {
					hasNull = true
					continue
				}
				if !subRes.AsBool() {
					return types.BoolValue(op == sql.TokNeq), nil
				}
				continue
			}
			if _, subR := rRow.Elems[i].(*planner.BoundRow); subR {
				return types.NullValue(), fmt.Errorf("cannot compare row value with scalar value")
			}
			lv, err := Eval(lRow.Elems[i], row, ctx)
			if err != nil {
				return types.NullValue(), err
			}
			rv, err := Eval(rRow.Elems[i], row, ctx)
			if err != nil {
				return types.NullValue(), err
			}
			if lv.IsNull() || rv.IsNull() {
				hasNull = true
				continue
			}
			if compareValues(lv, rv, ctx) != 0 {
				return types.BoolValue(op == sql.TokNeq), nil
			}
		}
		if hasNull {
			return types.NullValue(), nil
		}
		return types.BoolValue(op == sql.TokEq), nil

	case sql.TokLt, sql.TokLte, sql.TokGt, sql.TokGte:
		for i := range lRow.Elems {
			_, subL := lRow.Elems[i].(*planner.BoundRow)
			_, subR := rRow.Elems[i].(*planner.BoundRow)
			if subL || subR {
				eqRes, err := evalRowComparison(sql.TokEq, lRow.Elems[i], rRow.Elems[i], row, ctx)
				if err != nil {
					return types.NullValue(), err
				}
				if eqRes.IsNull() {
					return types.NullValue(), nil
				}
				if eqRes.AsBool() {
					continue
				}
				return evalRowComparison(op, lRow.Elems[i], rRow.Elems[i], row, ctx)
			}
			lv, err := Eval(lRow.Elems[i], row, ctx)
			if err != nil {
				return types.NullValue(), err
			}
			rv, err := Eval(rRow.Elems[i], row, ctx)
			if err != nil {
				return types.NullValue(), err
			}
			if lv.IsNull() || rv.IsNull() {
				return types.NullValue(), nil
			}
			cmp := compareValues(lv, rv, ctx)
			if cmp != 0 {
				switch op {
				case sql.TokLt, sql.TokLte:
					return types.BoolValue(cmp < 0), nil
				case sql.TokGt, sql.TokGte:
					return types.BoolValue(cmp > 0), nil
				}
			}
		}
		return types.BoolValue(op == sql.TokLte || op == sql.TokGte), nil

	default:
		return types.NullValue(), fmt.Errorf("unsupported row comparison operator")
	}
}

func evalBinary(x *planner.BoundBinary, row types.Row, ctx *ExecCtx) (types.Value, error) {
	// Support tuple comparisons: ROW(a, b) = / != / < / <= / > / >= ROW(c, d)
	_, okL := x.Left.(*planner.BoundRow)
	_, okR := x.Right.(*planner.BoundRow)
	if okL || okR {
		return evalRowComparison(x.Op, x.Left, x.Right, row, ctx)
	}

	// Short-circuit 3-valued boolean AND / OR!
	if x.Op == sql.KwAND {
		lv, err := Eval(x.Left, row, ctx)
		if err != nil {
			return types.NullValue(), err
		}
		if !lv.IsNull() {
			lb, err := toBool(lv)
			if err != nil {
				return types.NullValue(), err
			}
			if !lb {
				return types.BoolValue(false), nil
			}
		}
		rv, err := Eval(x.Right, row, ctx)
		if err != nil {
			return types.NullValue(), err
		}
		if !rv.IsNull() {
			rb, err := toBool(rv)
			if err != nil {
				return types.NullValue(), err
			}
			if !rb {
				return types.BoolValue(false), nil
			}
		}
		if lv.IsNull() || rv.IsNull() {
			return types.NullValue(), nil
		}
		return types.BoolValue(true), nil
	}

	if x.Op == sql.KwOR {
		lv, err := Eval(x.Left, row, ctx)
		if err != nil {
			return types.NullValue(), err
		}
		if !lv.IsNull() {
			lb, err := toBool(lv)
			if err != nil {
				return types.NullValue(), err
			}
			if lb {
				return types.BoolValue(true), nil
			}
		}
		rv, err := Eval(x.Right, row, ctx)
		if err != nil {
			return types.NullValue(), err
		}
		if !rv.IsNull() {
			rb, err := toBool(rv)
			if err != nil {
				return types.NullValue(), err
			}
			if rb {
				return types.BoolValue(true), nil
			}
		}
		if lv.IsNull() || rv.IsNull() {
			return types.NullValue(), nil
		}
		return types.BoolValue(false), nil
	}

	lv, err := Eval(x.Left, row, ctx)
	if err != nil {
		return types.NullValue(), err
	}
	rv, err := Eval(x.Right, row, ctx)
	if err != nil {
		return types.NullValue(), err
	}
	if lv.IsNull() || rv.IsNull() {
		return types.NullValue(), nil
	}

	switch x.Op {
	case sql.TokEq:
		return types.BoolValue(compareValues(lv, rv, ctx) == 0), nil
	case sql.TokNeq:
		return types.BoolValue(compareValues(lv, rv, ctx) != 0), nil
	case sql.TokLt:
		return types.BoolValue(compareValues(lv, rv, ctx) < 0), nil
	case sql.TokLte:
		return types.BoolValue(compareValues(lv, rv, ctx) <= 0), nil
	case sql.TokGt:
		return types.BoolValue(compareValues(lv, rv, ctx) > 0), nil
	case sql.TokGte:
		return types.BoolValue(compareValues(lv, rv, ctx) >= 0), nil
	case sql.TokConcat:
		return types.TextValue(lv.String() + rv.String()), nil
	case sql.TokPlus:
		return types.Arith(types.OpAdd, lv, rv)
	case sql.TokMinus:
		return types.Arith(types.OpSub, lv, rv)
	case sql.TokStar:
		return types.Arith(types.OpMul, lv, rv)
	case sql.TokSlash:
		return types.Arith(types.OpDiv, lv, rv)
	case sql.TokPercent:
		return types.Arith(types.OpMod, lv, rv)
	default:
		return types.NullValue(), fmt.Errorf("unsupported binary operator")
	}
}

func evalScalarCall(call *planner.BoundCall, row types.Row, ctx *ExecCtx) (types.Value, error) {
	args := make([]types.Value, len(call.Args))
	for i, a := range call.Args {
		v, err := Eval(a, row, ctx)
		if err != nil {
			return types.NullValue(), err
		}
		args[i] = v
	}

	// Numeric arguments may arrive as FLOAT or TEXT; convert them before use.
	first, second := -1, -1
	target := types.TypeNull
	switch call.Name {
	case "ABS", "FLOOR", "CEIL", "CEILING", "TO_TIMESTAMP":
		first = 0
	case "ROUND":
		first, second, target = 0, 1, types.TypeInt
	case "SUBSTR", "SUBSTRING":
		first, second, target = 2, 1, types.TypeInt
	case "LEFT", "RIGHT":
		second, target = 1, types.TypeInt
	}
	if first >= 0 && first < len(args) {
		var err error
		if first == 0 {
			args[first], err = types.ToNumeric(args[first])
		} else {
			args[first], err = types.Cast(args[first], target)
		}
		if err != nil {
			return types.NullValue(), fmt.Errorf("%s: %w", call.Name, err)
		}
	}
	if second >= 0 && second < len(args) {
		var err error
		if args[second], err = types.Cast(args[second], target); err != nil {
			return types.NullValue(), fmt.Errorf("%s: %w", call.Name, err)
		}
	}

	switch call.Name {
	case "COALESCE":
		for _, a := range args {
			if !a.IsNull() {
				return a, nil
			}
		}
		return types.NullValue(), nil

	case "IFNULL":
		if len(args) != 2 {
			return types.NullValue(), fmt.Errorf("IFNULL expects 2 arguments")
		}
		if !args[0].IsNull() {
			return args[0], nil
		}
		return args[1], nil

	case "NULLIF":
		if len(args) != 2 {
			return types.NullValue(), fmt.Errorf("NULLIF expects 2 arguments")
		}
		if !args[0].IsNull() && !args[1].IsNull() && compareValues(args[0], args[1], ctx) == 0 {
			return types.NullValue(), nil
		}
		return args[0], nil

	case "ABS":
		if len(args) != 1 {
			return types.NullValue(), fmt.Errorf("ABS expects 1 argument")
		}
		if args[0].IsNull() {
			return types.NullValue(), nil
		}
		if args[0].Type == types.TypeInt {
			if args[0].Int < 0 {
				n, err := types.NegInt(args[0].Int)
				if err != nil {
					return types.NullValue(), err
				}
				return types.IntValue(n), nil
			}
			return args[0], nil
		}
		return types.FloatValue(math.Abs(args[0].AsFloat())), nil

	case "ROUND":
		if len(args) < 1 || len(args) > 2 {
			return types.NullValue(), fmt.Errorf("ROUND expects 1 or 2 arguments")
		}
		if args[0].IsNull() {
			return types.NullValue(), nil
		}
		f := args[0].AsFloat()
		prec := int64(0)
		if len(args) == 2 && !args[1].IsNull() {
			prec = args[1].AsInt()
		}
		pow := math.Pow(10, float64(prec))
		scaled := f * pow
		if pow == 0 {
			return types.FloatValue(0), nil
		}
		if math.IsInf(scaled, 0) || math.IsNaN(scaled) {
			return args[0], nil // more digits requested than f has
		}
		return types.FloatValue(math.Round(scaled) / pow), nil

	case "FLOOR":
		if len(args) != 1 {
			return types.NullValue(), fmt.Errorf("FLOOR expects 1 argument")
		}
		if args[0].IsNull() {
			return types.NullValue(), nil
		}
		return types.FloatValue(math.Floor(args[0].AsFloat())), nil

	case "CEIL", "CEILING":
		if len(args) != 1 {
			return types.NullValue(), fmt.Errorf("CEIL expects 1 argument")
		}
		if args[0].IsNull() {
			return types.NullValue(), nil
		}
		return types.FloatValue(math.Ceil(args[0].AsFloat())), nil

	case "UPPER":
		if len(args) != 1 {
			return types.NullValue(), fmt.Errorf("UPPER expects 1 argument")
		}
		if args[0].IsNull() {
			return types.NullValue(), nil
		}
		return types.TextValue(strings.ToUpper(args[0].String())), nil

	case "LOWER":
		if len(args) != 1 {
			return types.NullValue(), fmt.Errorf("LOWER expects 1 argument")
		}
		if args[0].IsNull() {
			return types.NullValue(), nil
		}
		return types.TextValue(strings.ToLower(args[0].String())), nil

	case "LENGTH", "CHAR_LENGTH":
		if len(args) != 1 {
			return types.NullValue(), fmt.Errorf("LENGTH expects 1 argument")
		}
		if args[0].IsNull() {
			return types.NullValue(), nil
		}
		if args[0].Type == types.TypeBlob {
			return types.IntValue(int64(len(args[0].Str))), nil
		}
		return types.IntValue(int64(utf8.RuneCountInString(args[0].String()))), nil

	case "SUBSTR", "SUBSTRING":
		if len(args) < 2 || len(args) > 3 {
			return types.NullValue(), fmt.Errorf("SUBSTR expects 2 or 3 arguments")
		}
		if args[0].IsNull() || args[1].IsNull() {
			return types.NullValue(), nil
		}
		if len(args) == 3 && args[2].IsNull() {
			return types.NullValue(), nil
		}
		// Positions are 1-based and may lie before the string: the length then counts from
		// there, so SUBSTR('hello', 0, 2) is 'h'.
		runes := []rune(args[0].String())
		start, end := args[1].AsInt(), int64(len(runes))+1
		if len(args) == 3 {
			l := max(args[2].AsInt(), 0)
			if stop, err := types.AddInt(start, l); err == nil && stop < end {
				end = stop
			}
		}
		start = max(start, 1)
		if start >= end {
			return types.TextValue(""), nil
		}
		return types.TextValue(string(runes[start-1 : end-1])), nil

	case "TRIM":
		if len(args) < 1 || len(args) > 2 {
			return types.NullValue(), fmt.Errorf("TRIM expects 1 or 2 arguments")
		}
		if args[0].IsNull() {
			return types.NullValue(), nil
		}
		if len(args) == 2 && !args[1].IsNull() {
			return types.TextValue(strings.Trim(args[0].String(), args[1].String())), nil
		}
		return types.TextValue(strings.TrimSpace(args[0].String())), nil

	case "LTRIM":
		if len(args) < 1 {
			return types.NullValue(), fmt.Errorf("LTRIM expects 1 or 2 arguments")
		}
		if args[0].IsNull() {
			return types.NullValue(), nil
		}
		cut := " \t\n\r"
		if len(args) == 2 && !args[1].IsNull() {
			cut = args[1].String()
		}
		return types.TextValue(strings.TrimLeft(args[0].String(), cut)), nil

	case "RTRIM":
		if len(args) < 1 {
			return types.NullValue(), fmt.Errorf("RTRIM expects 1 or 2 arguments")
		}
		if args[0].IsNull() {
			return types.NullValue(), nil
		}
		cut := " \t\n\r"
		if len(args) == 2 && !args[1].IsNull() {
			cut = args[1].String()
		}
		return types.TextValue(strings.TrimRight(args[0].String(), cut)), nil

	case "REPLACE":
		if len(args) != 3 {
			return types.NullValue(), fmt.Errorf("REPLACE expects 3 arguments")
		}
		if args[0].IsNull() || args[1].IsNull() || args[2].IsNull() {
			return types.NullValue(), nil
		}
		return types.TextValue(strings.ReplaceAll(args[0].String(), args[1].String(), args[2].String())), nil

	case "CONCAT":
		var sb strings.Builder
		for _, a := range args {
			if !a.IsNull() {
				sb.WriteString(a.String())
			}
		}
		return types.TextValue(sb.String()), nil

	case "LEFT":
		if len(args) != 2 {
			return types.NullValue(), fmt.Errorf("LEFT expects 2 arguments")
		}
		if args[0].IsNull() || args[1].IsNull() {
			return types.NullValue(), nil
		}
		runes := []rune(args[0].String())
		n := sideLength(args[1].AsInt(), len(runes))
		return types.TextValue(string(runes[:n])), nil

	case "RIGHT":
		if len(args) != 2 {
			return types.NullValue(), fmt.Errorf("RIGHT expects 2 arguments")
		}
		if args[0].IsNull() || args[1].IsNull() {
			return types.NullValue(), nil
		}
		runes := []rune(args[0].String())
		n := sideLength(args[1].AsInt(), len(runes))
		return types.TextValue(string(runes[len(runes)-n:])), nil

	case "TYPEOF":
		if len(args) != 1 {
			return types.NullValue(), fmt.Errorf("TYPEOF expects 1 argument")
		}
		return types.TextValue(args[0].Type.String()), nil

	case "NOW", "CURRENT_TIMESTAMP":
		loc := ctx.Loc()
		dispTZ := ""
		if loc != nil && loc != time.UTC {
			dispTZ = loc.String()
		}
		return types.TimestamptzValue(time.Now().UTC(), dispTZ), nil

	case "TIMEZONE":
		if len(args) != 2 {
			return types.NullValue(), fmt.Errorf("TIMEZONE expects 2 arguments (zone, timestamp)")
		}
		if args[0].IsNull() || args[1].IsNull() {
			return types.NullValue(), nil
		}
		return types.ApplyAtTimeZone(args[1], args[0].String(), ctx.Loc())

	case "DATE_TRUNC":
		return evalDateTrunc(args, ctx)

	case "TO_TIMESTAMP":
		if len(args) != 1 {
			return types.NullValue(), fmt.Errorf("TO_TIMESTAMP expects 1 argument (unix seconds)")
		}
		if args[0].IsNull() {
			return types.NullValue(), nil
		}
		var sec, nsec int64
		if args[0].Type == types.TypeInt {
			sec = args[0].Int
		} else {
			f := args[0].AsFloat()
			if math.IsNaN(f) || math.Abs(f) > 1e10 {
				return types.NullValue(), types.ErrTimestampOutOfRange
			}
			sec = int64(math.Floor(f))
			nsec = int64(math.Round((f - float64(sec)) * 1e9))
		}
		loc := ctx.Loc()
		dispTZ := ""
		if loc != nil && loc != time.UTC {
			dispTZ = loc.String()
		}
		return types.TimestampFromUnix(sec, nsec, dispTZ)

	case "CURRENT_SETTING":
		if len(args) != 1 {
			return types.NullValue(), fmt.Errorf("CURRENT_SETTING expects 1 argument")
		}
		if args[0].IsNull() {
			return types.NullValue(), nil
		}
		switch strings.ToLower(strings.TrimSpace(args[0].String())) {
		case "timezone", "time_zone", "time zone":
			return types.TextValue(ctx.Loc().String()), nil
		case "transaction_isolation":
			if ctx != nil && ctx.Tx != nil {
				return types.TextValue(ctx.Tx.Isolation.String()), nil
			}
			return types.TextValue("repeatable read"), nil
		case "transaction_read_only":
			if ctx != nil && ctx.Tx != nil && ctx.Tx.ReadOnly {
				return types.TextValue("on"), nil
			}
			return types.TextValue("off"), nil
		default:
			return types.NullValue(), fmt.Errorf("unrecognized configuration parameter %q", args[0].String())
		}

	default:
		if ctx != nil && ctx.Backend != nil {
			return ctx.Backend.CallScalarFunc(ctx, call.Name, args)
		}
		return types.NullValue(), fmt.Errorf("unknown function %q", call.Name)
	}
}

// sideLength resolves the count argument of LEFT and RIGHT: a negative count means all but that many.
func sideLength(n int64, total int) int {
	if n < 0 {
		return int(max(int64(total)+max(n, -int64(total)), 0))
	}
	return int(min(n, int64(total)))
}

// IsBuiltinFunction reports whether name collides with any built-in aggregate or scalar SQL function.
func IsBuiltinFunction(name string) bool {
	switch strings.ToUpper(name) {
	case "COUNT", "SUM", "AVG", "MIN", "MAX",
		"COALESCE", "IFNULL", "NULLIF",
		"ABS", "ROUND", "FLOOR", "CEIL", "CEILING",
		"UPPER", "LOWER", "LENGTH", "CHAR_LENGTH", "SUBSTR", "SUBSTRING",
		"TRIM", "LTRIM", "RTRIM", "REPLACE", "CONCAT", "LEFT", "RIGHT",
		"TYPEOF", "NOW", "CURRENT_TIMESTAMP", "TIMEZONE", "DATE_TRUNC",
		"TO_TIMESTAMP", "CURRENT_SETTING":
		return true
	default:
		return false
	}
}

func compareValues(a, b types.Value, ctx *ExecCtx) int {
	if a.Type == types.TypeTimestamptz && b.Type == types.TypeText {
		if t, err := types.ParseTimestampInZone(b.Str, ctx.Loc()); err == nil {
			ns := t.UTC().UnixNano()
			if a.Int < ns {
				return -1
			}
			if a.Int > ns {
				return 1
			}
			return 0
		}
	}
	if a.Type == types.TypeText && b.Type == types.TypeTimestamptz {
		if t, err := types.ParseTimestampInZone(a.Str, ctx.Loc()); err == nil {
			ns := t.UTC().UnixNano()
			if ns < b.Int {
				return -1
			}
			if ns > b.Int {
				return 1
			}
			return 0
		}
	}
	return types.Compare(a, b)
}

func evalExtract(x *planner.BoundExtract, row types.Row, ctx *ExecCtx) (types.Value, error) {
	v, err := Eval(x.Expr, row, ctx)
	if err != nil {
		return types.NullValue(), err
	}
	if v.IsNull() {
		return types.NullValue(), nil
	}
	var t time.Time
	switch v.Type {
	case types.TypeTimestamptz:
		t = v.AsTimeInLoc(ctx.Loc())
	case types.TypeTimestamp:
		t = time.Unix(0, v.Int).UTC()
	case types.TypeText:
		parsed, err := types.ParseTimestampInZone(v.Str, ctx.Loc())
		if err != nil {
			return types.NullValue(), err
		}
		t = parsed.In(ctx.Loc())
	default:
		return types.NullValue(), fmt.Errorf("EXTRACT requires TIMESTAMP or TIMESTAMPTZ, got %s", v.Type)
	}

	switch x.Field {
	case "YEAR":
		return types.IntValue(int64(t.Year())), nil
	case "MONTH":
		return types.IntValue(int64(t.Month())), nil
	case "DAY":
		return types.IntValue(int64(t.Day())), nil
	case "HOUR":
		return types.IntValue(int64(t.Hour())), nil
	case "MINUTE":
		return types.IntValue(int64(t.Minute())), nil
	case "SECOND":
		if t.Nanosecond() == 0 {
			return types.IntValue(int64(t.Second())), nil
		}
		return types.FloatValue(float64(t.Second()) + float64(t.Nanosecond())/1e9), nil
	case "MILLISECONDS":
		return types.FloatValue(float64(t.Second()*1000) + float64(t.Nanosecond())/1e6), nil
	case "MICROSECONDS":
		return types.FloatValue(float64(t.Second()*1e6) + float64(t.Nanosecond())/1e3), nil
	case "DOW":
		return types.IntValue(int64(t.Weekday())), nil
	case "ISODOW":
		d := int64(t.Weekday())
		if d == 0 {
			d = 7
		}
		return types.IntValue(d), nil
	case "DOY":
		return types.IntValue(int64(t.YearDay())), nil
	case "WEEK":
		_, w := t.ISOWeek()
		return types.IntValue(int64(w)), nil
	case "QUARTER":
		return types.IntValue(int64((int(t.Month())-1)/3 + 1)), nil
	case "EPOCH":
		if t.Nanosecond() == 0 {
			return types.IntValue(t.Unix()), nil
		}
		return types.FloatValue(float64(t.Unix()) + float64(t.Nanosecond())/1e9), nil
	case "TIMEZONE":
		_, off := t.Zone()
		return types.IntValue(int64(off)), nil
	case "TIMEZONE_HOUR":
		_, off := t.Zone()
		return types.IntValue(int64(off / 3600)), nil
	case "TIMEZONE_MINUTE":
		_, off := t.Zone()
		return types.IntValue(int64((off % 3600) / 60)), nil
	default:
		return types.NullValue(), fmt.Errorf("unsupported EXTRACT field %q", x.Field)
	}
}

func evalDateTrunc(args []types.Value, ctx *ExecCtx) (types.Value, error) {
	if len(args) < 2 || len(args) > 3 {
		return types.NullValue(), fmt.Errorf("DATE_TRUNC expects 2 or 3 arguments (unit, timestamp [, timezone])")
	}
	if args[0].IsNull() || args[1].IsNull() {
		return types.NullValue(), nil
	}
	unit := strings.ToLower(strings.TrimSpace(args[0].String()))
	loc := ctx.Loc()
	hasExplicitTZArg := false
	if len(args) == 3 {
		if args[2].IsNull() {
			return types.NullValue(), nil
		}
		var err error
		loc, err = types.LoadTimezone(args[2].String())
		if err != nil {
			return types.NullValue(), err
		}
		hasExplicitTZArg = true
	}

	v := args[1]
	isTZ := v.Type == types.TypeTimestamptz || hasExplicitTZArg
	var t time.Time
	switch v.Type {
	case types.TypeTimestamptz:
		if hasExplicitTZArg {
			t = time.Unix(0, v.Int).In(loc)
		} else {
			t = v.AsTimeInLoc(loc)
		}
	case types.TypeTimestamp:
		t = time.Unix(0, v.Int).UTC()
		if hasExplicitTZArg {
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), loc)
		} else {
			loc = time.UTC
		}
	case types.TypeText:
		parsed, err := types.ParseTimestampInZone(v.Str, loc)
		if err != nil {
			return types.NullValue(), err
		}
		t = parsed.In(loc)
		isTZ = true
	default:
		return types.NullValue(), fmt.Errorf("DATE_TRUNC requires TIMESTAMP or TIMESTAMPTZ, got %s", v.Type)
	}

	var trunc time.Time
	switch unit {
	case "year":
		trunc = time.Date(t.Year(), time.January, 1, 0, 0, 0, 0, t.Location())
	case "quarter":
		qMonth := time.Month(((int(t.Month())-1)/3)*3 + 1)
		trunc = time.Date(t.Year(), qMonth, 1, 0, 0, 0, 0, t.Location())
	case "month":
		trunc = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, t.Location())
	case "week":
		// ISO week starts on Monday
		offset := (int(t.Weekday()) + 6) % 7
		monday := t.AddDate(0, 0, -offset)
		trunc = time.Date(monday.Year(), monday.Month(), monday.Day(), 0, 0, 0, 0, t.Location())
	case "day":
		trunc = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
	case "hour":
		trunc = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), 0, 0, 0, t.Location())
	case "minute":
		trunc = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, t.Location())
	case "second":
		trunc = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, t.Location())
	default:
		return types.NullValue(), fmt.Errorf("unsupported DATE_TRUNC unit %q", args[0].String())
	}

	if isTZ {
		dispTZ := ""
		sessLoc := ctx.Loc()
		if sessLoc != nil && sessLoc != time.UTC {
			dispTZ = sessLoc.String()
		}
		return types.TimestamptzValue(trunc.UTC(), dispTZ), nil
	}
	return types.TimestampValue(trunc.UTC()), nil
}

// matchLike implements SQL LIKE / ILIKE matching (% = 0+ chars, _ = 1 char) in O(N*M) worst case
// and O(N) typical case with zero regex allocations.
func matchLike(text, pattern string, caseInsensitive bool) bool {
	if caseInsensitive {
		text = strings.ToLower(text)
		pattern = strings.ToLower(pattern)
	}
	s := []rune(text)
	p := []rune(pattern)

	si, pi := 0, 0
	starIdx, matchIdx := -1, 0

	for si < len(s) {
		// The wildcard is tested first so that a literal '%' in the text cannot consume it.
		if pi < len(p) && p[pi] == '%' {
			starIdx = pi
			matchIdx = si
			pi++
		} else if pi+1 < len(p) && p[pi] == '\\' && p[pi+1] == s[si] {
			// Backslash makes the next pattern character literal.
			si++
			pi += 2
		} else if pi < len(p) && p[pi] != '\\' && (p[pi] == '_' || p[pi] == s[si]) {
			si++
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
		} else {
			return false
		}
	}
	for pi < len(p) && p[pi] == '%' {
		pi++
	}
	return pi == len(p)
}
