package planner

import (
	"fmt"
	"strings"

	"sandb/internal/catalog"
	"sandb/internal/sql"
	"sandb/internal/types"
)

// OutCol describes one output column of a PlanNode.
type OutCol struct {
	Table                 string // source table alias (for resolving qualified refs)
	Name                  string // column name or alias
	Type                  types.DataType
	HiddenFromUnqualified bool // true for duplicate right/left USING join columns
}

// PlanNode is an immutable physical query plan node.
type PlanNode interface {
	planNode()
	OutputSchema() []OutCol
	EstRows() float64
	ExplainLines(indent int, out *[]string)
}

// Explain returns a formatted tree representation of a physical query plan.
func Explain(root PlanNode) string {
	var lines []string
	root.ExplainLines(0, &lines)
	return strings.Join(lines, "\n")
}

func pad(indent int) string {
	if indent <= 0 {
		return ""
	}
	return strings.Repeat("  ", indent) + "-> "
}

// KeyBound represents an index/PK range boundary whose expressions are evaluated at runtime
// (supporting both literals and prepared statement parameters $1, $2!).
type KeyBound struct {
	Exprs     []BoundExpr // prefix of key columns
	Inclusive bool
}

// --- Scan Plans ---

// EmptyPlan yields zero rows (e.g., WHERE 1 = 0).
type EmptyPlan struct {
	Schema []OutCol
}

func (*EmptyPlan) planNode()                {}
func (p *EmptyPlan) OutputSchema() []OutCol { return p.Schema }
func (p *EmptyPlan) EstRows() float64       { return 0 }
func (p *EmptyPlan) ExplainLines(indent int, out *[]string) {
	*out = append(*out, fmt.Sprintf("%sEmptyScan (est_rows=0)", pad(indent)))
}

// ValuesPlan yields a single dummy row (for SELECT without FROM, e.g., SELECT 1+1).
type ValuesPlan struct {
	Schema []OutCol
}

func (*ValuesPlan) planNode()                {}
func (p *ValuesPlan) OutputSchema() []OutCol { return p.Schema }
func (p *ValuesPlan) EstRows() float64       { return 1 }
func (p *ValuesPlan) ExplainLines(indent int, out *[]string) {
	*out = append(*out, fmt.Sprintf("%sSingleRow (est_rows=1)", pad(indent)))
}

// TableScanPlan performs a sequential B+Tree scan (forward or reverse) with optional
// column projection pushdown and pushed residual predicate.
type TableScanPlan struct {
	Table    *catalog.TableDef
	Alias    string
	ProjCols []int     // table column indices decoded into output row
	Schema   []OutCol  // matches ProjCols 1-to-1
	Filter   BoundExpr // evaluated against projected output row
	Reverse  bool      // true for PK DESC scan
	NeedPK   bool      // include logical PK key in scan output (for UPDATE/DELETE)
	Est      float64
}

func (*TableScanPlan) planNode()                {}
func (p *TableScanPlan) OutputSchema() []OutCol { return p.Schema }
func (p *TableScanPlan) EstRows() float64       { return p.Est }
func (p *TableScanPlan) ExplainLines(indent int, out *[]string) {
	dir := "ASC"
	if p.Reverse {
		dir = "DESC"
	}
	s := fmt.Sprintf("%sTableScan on %s (%s, cols=%d/%d, est_rows=%.0f)",
		pad(indent), p.Table.Name, dir, len(p.ProjCols), len(p.Table.Columns), p.Est)
	if p.Filter != nil {
		s += fmt.Sprintf(" [filter: %s]", p.Filter)
	}
	*out = append(*out, s)
}

// PKLookupPlan performs an O(log N) Primary Key point lookup (single key or IN-list of keys).
type PKLookupPlan struct {
	Table    *catalog.TableDef
	Alias    string
	KeySets  [][]BoundExpr // 1 entry for PK = x; K entries for PK IN (x1, x2, ...)
	ProjCols []int
	Schema   []OutCol
	Filter   BoundExpr
	NeedPK   bool
	Est      float64
}

func (*PKLookupPlan) planNode()                {}
func (p *PKLookupPlan) OutputSchema() []OutCol { return p.Schema }
func (p *PKLookupPlan) EstRows() float64       { return p.Est }
func (p *PKLookupPlan) ExplainLines(indent int, out *[]string) {
	s := fmt.Sprintf("%sPKLookup on %s (keys=%d, est_rows=%.0f)", pad(indent), p.Table.Name, len(p.KeySets), p.Est)
	if p.Filter != nil {
		s += fmt.Sprintf(" [filter: %s]", p.Filter)
	}
	*out = append(*out, s)
}

// PKRangePlan performs a bounded range scan on the clustered Primary Key B+Tree.
type PKRangePlan struct {
	Table    *catalog.TableDef
	Alias    string
	Low      *KeyBound // nil = unbounded low
	High     *KeyBound // nil = unbounded high
	ProjCols []int
	Schema   []OutCol
	Filter   BoundExpr
	Reverse  bool
	NeedPK   bool
	Est      float64
}

func (*PKRangePlan) planNode()                {}
func (p *PKRangePlan) OutputSchema() []OutCol { return p.Schema }
func (p *PKRangePlan) EstRows() float64       { return p.Est }
func (p *PKRangePlan) ExplainLines(indent int, out *[]string) {
	dir := "ASC"
	if p.Reverse {
		dir = "DESC"
	}
	s := fmt.Sprintf("%sPKRangeScan on %s (%s, est_rows=%.0f)", pad(indent), p.Table.Name, dir, p.Est)
	if p.Filter != nil {
		s += fmt.Sprintf(" [filter: %s]", p.Filter)
	}
	*out = append(*out, s)
}

// IndexScanPlan scans a secondary B+Tree index (point lookup, IN-list, or range),
// supporting Covering Index scans (skipping primary table lookups when all requested columns
// are contained in the secondary index key + PK!).
type IndexScanPlan struct {
	Table    *catalog.TableDef
	Alias    string
	Index    *catalog.IndexDef
	Low      *KeyBound
	High     *KeyBound
	KeySets  [][]BoundExpr // non-nil for IN-list index lookups
	Covering bool          // true when all ProjCols can be decoded directly from index key!
	ProjCols []int
	Schema   []OutCol
	Filter   BoundExpr
	Reverse  bool
	NeedPK   bool
	Est      float64
}

func (*IndexScanPlan) planNode()                {}
func (p *IndexScanPlan) OutputSchema() []OutCol { return p.Schema }
func (p *IndexScanPlan) EstRows() float64       { return p.Est }
func (p *IndexScanPlan) ExplainLines(indent int, out *[]string) {
	mode := "IndexScan"
	if p.Covering {
		mode = "CoveringIndexScan"
	}
	dir := "ASC"
	if p.Reverse {
		dir = "DESC"
	}
	s := fmt.Sprintf("%s%s on %s using %s (%s, est_rows=%.0f)",
		pad(indent), mode, p.Table.Name, p.Index.Name, dir, p.Est)
	if p.Filter != nil {
		s += fmt.Sprintf(" [filter: %s]", p.Filter)
	}
	*out = append(*out, s)
}

// --- Relational Operator Plans ---

type FilterPlan struct {
	Child  PlanNode
	Pred   BoundExpr
	Schema []OutCol
	Est    float64
}

func (*FilterPlan) planNode()                {}
func (p *FilterPlan) OutputSchema() []OutCol { return p.Schema }
func (p *FilterPlan) EstRows() float64       { return p.Est }
func (p *FilterPlan) ExplainLines(indent int, out *[]string) {
	*out = append(*out, fmt.Sprintf("%sFilter [%s] (est_rows=%.0f)", pad(indent), p.Pred, p.Est))
	p.Child.ExplainLines(indent+1, out)
}

type ProjectPlan struct {
	Child  PlanNode
	Exprs  []BoundExpr
	Schema []OutCol
}

func (*ProjectPlan) planNode()                {}
func (p *ProjectPlan) OutputSchema() []OutCol { return p.Schema }
func (p *ProjectPlan) EstRows() float64       { return p.Child.EstRows() }
func (p *ProjectPlan) ExplainLines(indent int, out *[]string) {
	cols := make([]string, len(p.Schema))
	for i, c := range p.Schema {
		cols[i] = c.Name
	}
	*out = append(*out, fmt.Sprintf("%sProject [%s] (est_rows=%.0f)", pad(indent), strings.Join(cols, ", "), p.EstRows()))
	p.Child.ExplainLines(indent+1, out)
}

// HashJoinPlan builds a hash table on BuildSide (Right or Left) and probes with ProbeSide.
type HashJoinPlan struct {
	Left       PlanNode
	Right      PlanNode
	JoinType   sql.JoinType
	LeftKeys   []BoundExpr // evaluated on Left row
	RightKeys  []BoundExpr // evaluated on Right row
	ResidualOn BoundExpr   // evaluated on combined (Left || Right) row
	BuildRight bool        // true = hash Right (default), false = hash Left (when Left is smaller & INNER/RIGHT)
	Schema     []OutCol
	Est        float64
}

func (*HashJoinPlan) planNode()                {}
func (p *HashJoinPlan) OutputSchema() []OutCol { return p.Schema }
func (p *HashJoinPlan) EstRows() float64       { return p.Est }
func (p *HashJoinPlan) ExplainLines(indent int, out *[]string) {
	side := "right"
	if !p.BuildRight {
		side = "left"
	}
	s := fmt.Sprintf("%sHashJoin (%s, build=%s, est_rows=%.0f)", pad(indent), p.JoinType, side, p.Est)
	if p.ResidualOn != nil {
		s += fmt.Sprintf(" [cond: %s]", p.ResidualOn)
	}
	*out = append(*out, s)
	p.Left.ExplainLines(indent+1, out)
	p.Right.ExplainLines(indent+1, out)
}

// IndexNestedLoopJoinPlan iterates Left and performs O(log N) PK or Secondary Index lookups into Right.
type IndexNestedLoopJoinPlan struct {
	Left        PlanNode
	RightTable  *catalog.TableDef
	RightIndex  *catalog.IndexDef // nil means Right Primary Key lookup!
	RightProj   []int
	RightFilter BoundExpr // evaluated on Right projected row
	JoinType    sql.JoinType
	LookupExprs []BoundExpr // evaluated on Left row to produce lookup key(s) for Right PK/Index
	ResidualOn  BoundExpr   // evaluated on combined (Left || Right) row
	Schema      []OutCol
	Est         float64
}

func (*IndexNestedLoopJoinPlan) planNode()                {}
func (p *IndexNestedLoopJoinPlan) OutputSchema() []OutCol { return p.Schema }
func (p *IndexNestedLoopJoinPlan) EstRows() float64       { return p.Est }
func (p *IndexNestedLoopJoinPlan) ExplainLines(indent int, out *[]string) {
	idxName := "PRIMARY KEY"
	if p.RightIndex != nil {
		idxName = p.RightIndex.Name
	}
	*out = append(*out, fmt.Sprintf("%sIndexNestedLoopJoin (%s, inner=%s.%s, est_rows=%.0f)",
		pad(indent), p.JoinType, p.RightTable.Name, idxName, p.Est))
	p.Left.ExplainLines(indent+1, out)
}

type NestedLoopJoinPlan struct {
	Left     PlanNode
	Right    PlanNode
	JoinType sql.JoinType
	On       BoundExpr // evaluated on combined (Left || Right) row
	Schema   []OutCol
	Est      float64
}

func (*NestedLoopJoinPlan) planNode()                {}
func (p *NestedLoopJoinPlan) OutputSchema() []OutCol { return p.Schema }
func (p *NestedLoopJoinPlan) EstRows() float64       { return p.Est }
func (p *NestedLoopJoinPlan) ExplainLines(indent int, out *[]string) {
	s := fmt.Sprintf("%sNestedLoopJoin (%s, est_rows=%.0f)", pad(indent), p.JoinType, p.Est)
	if p.On != nil {
		s += fmt.Sprintf(" [on: %s]", p.On)
	}
	*out = append(*out, s)
	p.Left.ExplainLines(indent+1, out)
	p.Right.ExplainLines(indent+1, out)
}

type AggSpec struct {
	Kind     AggKind
	Arg      BoundExpr // nil for COUNT(*)
	Distinct bool
	Name     string
}

type HashAggPlan struct {
	Child      PlanNode
	GroupExprs []BoundExpr
	Aggs       []AggSpec
	Having     BoundExpr // evaluated against [group0..groupG-1, agg0..aggA-1]
	Schema     []OutCol  // [group cols..., agg cols...]
	Est        float64
}

func (*HashAggPlan) planNode()                {}
func (p *HashAggPlan) OutputSchema() []OutCol { return p.Schema }
func (p *HashAggPlan) EstRows() float64       { return p.Est }
func (p *HashAggPlan) ExplainLines(indent int, out *[]string) {
	*out = append(*out, fmt.Sprintf("%sHashAggregate (groups=%d, aggs=%d, est_rows=%.0f)",
		pad(indent), len(p.GroupExprs), len(p.Aggs), p.Est))
	p.Child.ExplainLines(indent+1, out)
}

type SortKey struct {
	Expr       BoundExpr
	Desc       bool
	NullsFirst bool
}

type SortPlan struct {
	Child  PlanNode
	Keys   []SortKey
	Schema []OutCol
}

func (*SortPlan) planNode()                {}
func (p *SortPlan) OutputSchema() []OutCol { return p.Schema }
func (p *SortPlan) EstRows() float64       { return p.Child.EstRows() }
func (p *SortPlan) ExplainLines(indent int, out *[]string) {
	*out = append(*out, fmt.Sprintf("%sSort (keys=%d, est_rows=%.0f)", pad(indent), len(p.Keys), p.EstRows()))
	p.Child.ExplainLines(indent+1, out)
}

// TopNPlan uses a bounded binary heap of size (Limit + Offset) -> O(N log K) instead of O(N log N)!
type TopNPlan struct {
	Child  PlanNode
	Keys   []SortKey
	Limit  BoundExpr
	Offset BoundExpr
	Schema []OutCol
}

func (*TopNPlan) planNode()                {}
func (p *TopNPlan) OutputSchema() []OutCol { return p.Schema }
func (p *TopNPlan) EstRows() float64       { return min(p.Child.EstRows(), 100) }
func (p *TopNPlan) ExplainLines(indent int, out *[]string) {
	*out = append(*out, fmt.Sprintf("%sTopNHeapSort (keys=%d, limit=%s)", pad(indent), len(p.Keys), p.Limit))
	p.Child.ExplainLines(indent+1, out)
}

type DistinctPlan struct {
	Child  PlanNode
	Schema []OutCol
}

func (*DistinctPlan) planNode()                {}
func (p *DistinctPlan) OutputSchema() []OutCol { return p.Schema }
func (p *DistinctPlan) EstRows() float64       { return p.Child.EstRows() * 0.7 }
func (p *DistinctPlan) ExplainLines(indent int, out *[]string) {
	*out = append(*out, fmt.Sprintf("%sHashDistinct (est_rows=%.0f)", pad(indent), p.EstRows()))
	p.Child.ExplainLines(indent+1, out)
}

type LimitPlan struct {
	Child  PlanNode
	Limit  BoundExpr
	Offset BoundExpr
	Schema []OutCol
}

func (*LimitPlan) planNode()                {}
func (p *LimitPlan) OutputSchema() []OutCol { return p.Schema }
func (p *LimitPlan) EstRows() float64       { return min(p.Child.EstRows(), 100) }
func (p *LimitPlan) ExplainLines(indent int, out *[]string) {
	*out = append(*out, fmt.Sprintf("%sLimit (limit=%v, offset=%v)", pad(indent), p.Limit, p.Offset))
	p.Child.ExplainLines(indent+1, out)
}

type SetOpPlan struct {
	Op     sql.SetOpType
	Left   PlanNode
	Right  PlanNode
	Schema []OutCol
}

func (*SetOpPlan) planNode()                {}
func (p *SetOpPlan) OutputSchema() []OutCol { return p.Schema }
func (p *SetOpPlan) EstRows() float64       { return p.Left.EstRows() + p.Right.EstRows() }
func (p *SetOpPlan) ExplainLines(indent int, out *[]string) {
	opName := "UNION"
	switch p.Op {
	case sql.SetOpUnionAll:
		opName = "UNION ALL"
	case sql.SetOpIntersect:
		opName = "INTERSECT"
	case sql.SetOpExcept:
		opName = "EXCEPT"
	}
	*out = append(*out, fmt.Sprintf("%sSetOp (%s)", pad(indent), opName))
	p.Left.ExplainLines(indent+1, out)
	p.Right.ExplainLines(indent+1, out)
}

// TableFuncPlan executes a table-valued custom SQL function (RETURNS TABLE (...)) in FROM.
type TableFuncPlan struct {
	FuncName string
	Args     []BoundExpr
	Schema   []OutCol
	Est      float64
}

func (*TableFuncPlan) planNode()                {}
func (p *TableFuncPlan) OutputSchema() []OutCol { return p.Schema }
func (p *TableFuncPlan) EstRows() float64       { return p.Est }
func (p *TableFuncPlan) ExplainLines(indent int, out *[]string) {
	*out = append(*out, fmt.Sprintf("%sTableFunction %s (args=%d, est_rows=%.0f)",
		pad(indent), p.FuncName, len(p.Args), p.Est))
}
