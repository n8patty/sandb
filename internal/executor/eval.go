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
			if v.Type == types.TypeInt {
				return types.IntValue(-v.Int), nil
			}
			if v.Type == types.TypeFloat {
				return types.FloatValue(-v.AsFloat()), nil
			}
			return types.NullValue(), fmt.Errorf("cannot negate %s", v.Type)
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

	case *planner.BoundInList:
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
			if types.Compare(lv, rv) == 0 {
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
		if v.IsNull() || lo.IsNull() || hi.IsNull() {
			return types.NullValue(), nil
		}
		inRange := types.Compare(v, lo) >= 0 && types.Compare(v, hi) <= 0
		if x.Not {
			return types.BoolValue(!inRange), nil
		}
		return types.BoolValue(inRange), nil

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
				match = !operand.IsNull() && !wv.IsNull() && types.Compare(operand, wv) == 0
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
		return types.Cast(v, x.Target)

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

func evalBinary(x *planner.BoundBinary, row types.Row, ctx *ExecCtx) (types.Value, error) {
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
		return types.BoolValue(types.Compare(lv, rv) == 0), nil
	case sql.TokNeq:
		return types.BoolValue(types.Compare(lv, rv) != 0), nil
	case sql.TokLt:
		return types.BoolValue(types.Compare(lv, rv) < 0), nil
	case sql.TokLte:
		return types.BoolValue(types.Compare(lv, rv) <= 0), nil
	case sql.TokGt:
		return types.BoolValue(types.Compare(lv, rv) > 0), nil
	case sql.TokGte:
		return types.BoolValue(types.Compare(lv, rv) >= 0), nil
	case sql.TokConcat:
		return types.TextValue(lv.String() + rv.String()), nil
	case sql.TokPlus:
		if lv.Type == types.TypeInt && rv.Type == types.TypeInt {
			return types.IntValue(lv.Int + rv.Int), nil
		}
		return types.FloatValue(lv.AsFloat() + rv.AsFloat()), nil
	case sql.TokMinus:
		if lv.Type == types.TypeInt && rv.Type == types.TypeInt {
			return types.IntValue(lv.Int - rv.Int), nil
		}
		return types.FloatValue(lv.AsFloat() - rv.AsFloat()), nil
	case sql.TokStar:
		if lv.Type == types.TypeInt && rv.Type == types.TypeInt {
			return types.IntValue(lv.Int * rv.Int), nil
		}
		return types.FloatValue(lv.AsFloat() * rv.AsFloat()), nil
	case sql.TokSlash:
		if lv.Type == types.TypeInt && rv.Type == types.TypeInt {
			if rv.Int == 0 {
				return types.NullValue(), fmt.Errorf("division by zero")
			}
			return types.IntValue(lv.Int / rv.Int), nil
		}
		rf := rv.AsFloat()
		if rf == 0 {
			return types.NullValue(), fmt.Errorf("division by zero")
		}
		return types.FloatValue(lv.AsFloat() / rf), nil
	case sql.TokPercent:
		if lv.Type == types.TypeInt && rv.Type == types.TypeInt {
			if rv.Int == 0 {
				return types.NullValue(), fmt.Errorf("modulo by zero")
			}
			return types.IntValue(lv.Int % rv.Int), nil
		}
		rf := rv.AsFloat()
		if rf == 0 {
			return types.NullValue(), fmt.Errorf("modulo by zero")
		}
		return types.FloatValue(math.Mod(lv.AsFloat(), rf)), nil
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
		if !args[0].IsNull() && !args[1].IsNull() && types.Compare(args[0], args[1]) == 0 {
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
				return types.IntValue(-args[0].Int), nil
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
		return types.FloatValue(math.Round(f*pow) / pow), nil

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
		runes := []rune(args[0].String())
		start := int(args[1].AsInt()) - 1 // SQL 1-based indexing
		if start < 0 {
			start = 0
		}
		if start >= len(runes) {
			return types.TextValue(""), nil
		}
		end := len(runes)
		if len(args) == 3 {
			if args[2].IsNull() {
				return types.NullValue(), nil
			}
			l := int(args[2].AsInt())
			if l < 0 {
				l = 0
			}
			if start+l < end {
				end = start + l
			}
		}
		return types.TextValue(string(runes[start:end])), nil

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
		n := int(args[1].AsInt())
		if n < 0 {
			n = 0
		}
		if n > len(runes) {
			n = len(runes)
		}
		return types.TextValue(string(runes[:n])), nil

	case "RIGHT":
		if len(args) != 2 {
			return types.NullValue(), fmt.Errorf("RIGHT expects 2 arguments")
		}
		if args[0].IsNull() || args[1].IsNull() {
			return types.NullValue(), nil
		}
		runes := []rune(args[0].String())
		n := int(args[1].AsInt())
		if n < 0 {
			n = 0
		}
		if n > len(runes) {
			n = len(runes)
		}
		return types.TextValue(string(runes[len(runes)-n:])), nil

	case "TYPEOF":
		if len(args) != 1 {
			return types.NullValue(), fmt.Errorf("TYPEOF expects 1 argument")
		}
		return types.TextValue(args[0].Type.String()), nil

	case "NOW":
		return types.TimestampValue(time.Now().UTC()), nil

	default:
		return types.NullValue(), fmt.Errorf("unknown function %q", call.Name)
	}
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
		if pi < len(p) && (p[pi] == '_' || p[pi] == s[si]) {
			si++
			pi++
		} else if pi < len(p) && p[pi] == '%' {
			starIdx = pi
			matchIdx = si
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
