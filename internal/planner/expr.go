package planner

import (
	"fmt"
	"strings"

	"sandb/internal/sql"
	"sandb/internal/types"
)

// BoundExpr is a resolved, immutable expression node where every column reference
// has been resolved to an integer slot index for O(1) evaluation.
type BoundExpr interface {
	boundExprNode()
	String() string
}

type BoundLiteral struct {
	Val types.Value
}

func (*BoundLiteral) boundExprNode() {}
func (e *BoundLiteral) String() string {
	if e.Val.Type == types.TypeText {
		return fmt.Sprintf("'%s'", e.Val.Str)
	}
	return e.Val.String()
}

type BoundParam struct {
	Index int // 1-based ($1, $2, ...)
}

func (*BoundParam) boundExprNode() {}
func (e *BoundParam) String() string {
	return fmt.Sprintf("$%d", e.Index)
}

type BoundColRef struct {
	Idx        int    // 0-based index into row slice
	OuterDepth int    // 0 = current row, 1 = immediate outer subquery row, etc.
	Name       string // display/debug name
	Type       types.DataType
}

func (*BoundColRef) boundExprNode() {}
func (e *BoundColRef) String() string {
	if e.Name != "" {
		return e.Name
	}
	return fmt.Sprintf("#%d", e.Idx)
}

type BoundUnary struct {
	Op   sql.TokenKind
	Expr BoundExpr
}

func (*BoundUnary) boundExprNode() {}
func (e *BoundUnary) String() string {
	switch e.Op {
	case sql.KwNOT:
		return fmt.Sprintf("(NOT %s)", e.Expr)
	case sql.TokMinus:
		return fmt.Sprintf("(-%s)", e.Expr)
	default:
		return fmt.Sprintf("(+%s)", e.Expr)
	}
}

type BoundBinary struct {
	Op    sql.TokenKind
	Left  BoundExpr
	Right BoundExpr
}

func (*BoundBinary) boundExprNode() {}
func (e *BoundBinary) String() string {
	return fmt.Sprintf("(%s %s %s)", e.Left, opString(e.Op), e.Right)
}

type BoundIsNull struct {
	Expr BoundExpr
	Not  bool
}

func (*BoundIsNull) boundExprNode() {}
func (e *BoundIsNull) String() string {
	if e.Not {
		return fmt.Sprintf("(%s IS NOT NULL)", e.Expr)
	}
	return fmt.Sprintf("(%s IS NULL)", e.Expr)
}

type BoundIsDistinct struct {
	Left  BoundExpr
	Right BoundExpr
	Not   bool
}

func (*BoundIsDistinct) boundExprNode() {}
func (e *BoundIsDistinct) String() string {
	if e.Not {
		return fmt.Sprintf("(%s IS NOT DISTINCT FROM %s)", e.Left, e.Right)
	}
	return fmt.Sprintf("(%s IS DISTINCT FROM %s)", e.Left, e.Right)
}

type BoundRow struct {
	Elems []BoundExpr
}

func (*BoundRow) boundExprNode() {}
func (e *BoundRow) String() string {
	parts := make([]string, len(e.Elems))
	for i, el := range e.Elems {
		parts[i] = el.String()
	}
	return "ROW(" + strings.Join(parts, ", ") + ")"
}

type BoundInList struct {
	Expr BoundExpr
	Not  bool
	List []BoundExpr
}

func (*BoundInList) boundExprNode() {}
func (e *BoundInList) String() string {
	parts := make([]string, len(e.List))
	for i, x := range e.List {
		parts[i] = x.String()
	}
	op := "IN"
	if e.Not {
		op = "NOT IN"
	}
	return fmt.Sprintf("(%s %s (%s))", e.Expr, op, strings.Join(parts, ", "))
}

type BoundInSubquery struct {
	Expr       BoundExpr
	Not        bool
	SubPlan    PlanNode
	Correlated bool
	SubID      int // unique ID per query for caching uncorrelated results
}

func (*BoundInSubquery) boundExprNode() {}
func (e *BoundInSubquery) String() string {
	if e.Not {
		return fmt.Sprintf("(%s NOT IN <subquery>)", e.Expr)
	}
	return fmt.Sprintf("(%s IN <subquery>)", e.Expr)
}

type BoundBetween struct {
	Expr BoundExpr
	Not  bool
	Low  BoundExpr
	High BoundExpr
}

func (*BoundBetween) boundExprNode() {}
func (e *BoundBetween) String() string {
	op := "BETWEEN"
	if e.Not {
		op = "NOT BETWEEN"
	}
	return fmt.Sprintf("(%s %s %s AND %s)", e.Expr, op, e.Low, e.High)
}

type BoundLike struct {
	Expr            BoundExpr
	Pattern         BoundExpr
	Not             bool
	CaseInsensitive bool
}

func (*BoundLike) boundExprNode() {}
func (e *BoundLike) String() string {
	op := "LIKE"
	if e.CaseInsensitive {
		op = "ILIKE"
	}
	if e.Not {
		op = "NOT " + op
	}
	return fmt.Sprintf("(%s %s %s)", e.Expr, op, e.Pattern)
}

type BoundCaseWhen struct {
	When BoundExpr
	Then BoundExpr
}

type BoundCase struct {
	Operand BoundExpr
	Whens   []BoundCaseWhen
	Else    BoundExpr
}

func (*BoundCase) boundExprNode() {}
func (e *BoundCase) String() string {
	var sb strings.Builder
	sb.WriteString("CASE")
	if e.Operand != nil {
		sb.WriteString(" " + e.Operand.String())
	}
	for _, w := range e.Whens {
		fmt.Fprintf(&sb, " WHEN %s THEN %s", w.When, w.Then)
	}
	if e.Else != nil {
		sb.WriteString(" ELSE " + e.Else.String())
	}
	return sb.String() + " END"
}

type BoundCast struct {
	Expr   BoundExpr
	Target types.DataType
}

func (*BoundCast) boundExprNode() {}
func (e *BoundCast) String() string {
	return fmt.Sprintf("CAST(%s AS %s)", e.Expr, e.Target)
}

type BoundAtTimeZone struct {
	Expr BoundExpr
	Zone BoundExpr
}

func (*BoundAtTimeZone) boundExprNode() {}
func (e *BoundAtTimeZone) String() string {
	return fmt.Sprintf("(%s AT TIME ZONE %s)", e.Expr, e.Zone)
}

type BoundExtract struct {
	Field string
	Expr  BoundExpr
}

func (*BoundExtract) boundExprNode() {}
func (e *BoundExtract) String() string {
	return fmt.Sprintf("EXTRACT(%s FROM %s)", e.Field, e.Expr)
}

type BoundCall struct {
	Name     string
	Args     []BoundExpr
	Star     bool
	Distinct bool
}

func (*BoundCall) boundExprNode() {}
func (e *BoundCall) String() string {
	if e.Star {
		return fmt.Sprintf("%s(*)", e.Name)
	}
	parts := make([]string, len(e.Args))
	for i, a := range e.Args {
		parts[i] = a.String()
	}
	prefix := ""
	if e.Distinct {
		prefix = "DISTINCT "
	}
	return fmt.Sprintf("%s(%s%s)", e.Name, prefix, strings.Join(parts, ", "))
}

type BoundSubquery struct {
	SubPlan    PlanNode
	Correlated bool
	SubID      int
}

func (*BoundSubquery) boundExprNode()   {}
func (e *BoundSubquery) String() string { return "(<subquery>)" }

type BoundExists struct {
	SubPlan    PlanNode
	Not        bool
	Correlated bool
	SubID      int
}

func (*BoundExists) boundExprNode() {}
func (e *BoundExists) String() string {
	if e.Not {
		return "NOT EXISTS (<subquery>)"
	}
	return "EXISTS (<subquery>)"
}

// AggKind identifies supported SQL aggregate functions.
type AggKind uint8

const (
	AggCount AggKind = iota + 1
	AggSum
	AggAvg
	AggMin
	AggMax
)

func IsAggregateFunc(upperName string) (AggKind, bool) {
	switch upperName {
	case "COUNT":
		return AggCount, true
	case "SUM":
		return AggSum, true
	case "AVG":
		return AggAvg, true
	case "MIN":
		return AggMin, true
	case "MAX":
		return AggMax, true
	default:
		return 0, false
	}
}

func opString(op sql.TokenKind) string {
	switch op {
	case sql.TokPlus:
		return "+"
	case sql.TokMinus:
		return "-"
	case sql.TokStar:
		return "*"
	case sql.TokSlash:
		return "/"
	case sql.TokPercent:
		return "%"
	case sql.TokConcat:
		return "||"
	case sql.TokEq:
		return "="
	case sql.TokNeq:
		return "!="
	case sql.TokLt:
		return "<"
	case sql.TokLte:
		return "<="
	case sql.TokGt:
		return ">"
	case sql.TokGte:
		return ">="
	case sql.KwAND:
		return "AND"
	case sql.KwOR:
		return "OR"
	default:
		return "?"
	}
}

// containsOuterRef checks if a BoundExpr references any outer-query column.
func containsOuterRef(e BoundExpr) bool {
	if e == nil {
		return false
	}
	switch x := e.(type) {
	case *BoundColRef:
		return x.OuterDepth > 0
	case *BoundUnary:
		return containsOuterRef(x.Expr)
	case *BoundBinary:
		return containsOuterRef(x.Left) || containsOuterRef(x.Right)
	case *BoundIsNull:
		return containsOuterRef(x.Expr)
	case *BoundIsDistinct:
		return containsOuterRef(x.Left) || containsOuterRef(x.Right)
	case *BoundRow:
		for _, el := range x.Elems {
			if containsOuterRef(el) {
				return true
			}
		}
	case *BoundInList:
		if containsOuterRef(x.Expr) {
			return true
		}
		for _, item := range x.List {
			if containsOuterRef(item) {
				return true
			}
		}
	case *BoundInSubquery:
		return containsOuterRef(x.Expr) || x.Correlated
	case *BoundBetween:
		return containsOuterRef(x.Expr) || containsOuterRef(x.Low) || containsOuterRef(x.High)
	case *BoundLike:
		return containsOuterRef(x.Expr) || containsOuterRef(x.Pattern)
	case *BoundCase:
		if containsOuterRef(x.Operand) || containsOuterRef(x.Else) {
			return true
		}
		for _, w := range x.Whens {
			if containsOuterRef(w.When) || containsOuterRef(w.Then) {
				return true
			}
		}
	case *BoundCast:
		return containsOuterRef(x.Expr)
	case *BoundAtTimeZone:
		return containsOuterRef(x.Expr) || containsOuterRef(x.Zone)
	case *BoundExtract:
		return containsOuterRef(x.Expr)
	case *BoundCall:
		for _, a := range x.Args {
			if containsOuterRef(a) {
				return true
			}
		}
	case *BoundSubquery:
		return x.Correlated
	case *BoundExists:
		return x.Correlated
	}
	return false
}
