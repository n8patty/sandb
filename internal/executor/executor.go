package executor

import (
	"context"
	"fmt"
	"time"

	"sandb/internal/catalog"
	"sandb/internal/planner"
	"sandb/internal/txn"
	"sandb/internal/types"
)

const BatchSize = 256

// Batch holds up to BatchSize rows transferred between operators to amortize dispatch overhead.
type Batch struct {
	Rows []types.Row
	PKs  [][]byte // populated only when scan NeedPK == true (for UPDATE / DELETE)
}

// ScanEntry is one visible row yielded by StorageBackend scan iterators.
type ScanEntry struct {
	PK  []byte // logical PK bytes (populated when needPK == true)
	Row types.Row
}

// RowIter is a batched storage scan cursor returned by StorageBackend.
type RowIter interface {
	NextBatch(dst []ScanEntry, limit int) ([]ScanEntry, error)
	Close() error
}

// StorageBackend abstracts MVCC storage reads and custom function dispatch so executor stays decoupled from engine internals.
type StorageBackend interface {
	GetRowByPK(tx *txn.Tx, td *catalog.TableDef, pkLogicalKey []byte, projCols []int) (types.Row, bool, error)
	ScanTable(tx *txn.Tx, td *catalog.TableDef, startKey, endKey []byte, endInclusive, reverse bool, projCols []int, needPK bool) (RowIter, error)
	ScanIndex(tx *txn.Tx, td *catalog.TableDef, idx *catalog.IndexDef, startKey, endKey []byte, endInclusive, reverse, covering bool, projCols []int, needPK bool) (RowIter, error)
	CallScalarFunc(ctx *ExecCtx, name string, args []types.Value) (types.Value, error)
	CallTableFunc(ctx *ExecCtx, name string, args []types.Value) ([]types.Row, error)
}

// ExecCtx holds per-execution state (parameters, MVCC transaction, timezone, subquery caches, outer rows).
type ExecCtx struct {
	Ctx       context.Context
	Tx        *txn.Tx
	Backend   StorageBackend
	Params    []types.Value
	Location  *time.Location // active session timezone (defaults to time.UTC)
	OuterRows []types.Row    // index 0 = innermost outer row (OuterDepth=1), etc.
	CallDepth int            // nested/recursive custom SQL function depth

	// Per-query caches for uncorrelated subqueries (keyed by Bound*.SubID)
	scalarCache map[int]types.Value
	existsCache map[int]bool
	inCache     map[int]*inSubquerySet
}

// Loc returns the active session timezone, defaulting to UTC.
func (ec *ExecCtx) Loc() *time.Location {
	if ec != nil && ec.Location != nil {
		return ec.Location
	}
	return time.UTC
}

type inSubquerySet struct {
	hasNull bool
	buckets map[uint64][]types.Value
}

func (s *inSubquerySet) add(v types.Value) {
	if v.IsNull() {
		s.hasNull = true
		return
	}
	h := types.HashValue(types.FNVOffset64, v)
	s.buckets[h] = append(s.buckets[h], v)
}

// contains returns (matched, isNull) according to SQL IN semantics.
func (s *inSubquerySet) contains(v types.Value) (bool, bool) {
	// SQL standard: x IN (empty set) is FALSE and x NOT IN (empty set) is TRUE even when x IS NULL!
	if len(s.buckets) == 0 && !s.hasNull {
		return false, false
	}
	if v.IsNull() {
		return false, true
	}
	h := types.HashValue(types.FNVOffset64, v)
	for _, cand := range s.buckets[h] {
		if types.Compare(v, cand) == 0 {
			return true, false
		}
	}
	if s.hasNull {
		return false, true
	}
	return false, false
}

func NewExecCtx(ctx context.Context, tx *txn.Tx, backend StorageBackend, params []types.Value) *ExecCtx {
	if ctx == nil {
		ctx = context.Background()
	}
	return &ExecCtx{
		Ctx:      ctx,
		Tx:       tx,
		Backend:  backend,
		Params:   params,
		Location: time.UTC,
	}
}

func (ec *ExecCtx) withOuterRow(row types.Row) *ExecCtx {
	outer := make([]types.Row, len(ec.OuterRows)+1)
	outer[0] = row
	copy(outer[1:], ec.OuterRows)
	return &ExecCtx{
		Ctx:         ec.Ctx,
		Tx:          ec.Tx,
		Backend:     ec.Backend,
		Params:      ec.Params,
		Location:    ec.Loc(),
		OuterRows:   outer,
		CallDepth:   ec.CallDepth,
		scalarCache: ec.scalarCache,
		existsCache: ec.existsCache,
		inCache:     ec.inCache,
	}
}

// Operator is a pull-based batch execution operator.
type Operator interface {
	NextBatch(ctx *ExecCtx) (*Batch, error)
	Close() error
}

// BuildOperator instantiates an Operator tree from an immutable PlanNode tree.
func BuildOperator(plan planner.PlanNode) (Operator, error) {
	switch p := plan.(type) {
	case *planner.EmptyPlan:
		return &EmptyOp{}, nil
	case *planner.ValuesPlan:
		return &ValuesOp{}, nil
	case *planner.TableScanPlan:
		return &TableScanOp{plan: p}, nil
	case *planner.PKLookupPlan:
		return &PKLookupOp{plan: p}, nil
	case *planner.PKRangePlan:
		return &PKRangeOp{plan: p}, nil
	case *planner.IndexScanPlan:
		return &IndexScanOp{plan: p}, nil
	case *planner.FilterPlan:
		child, err := BuildOperator(p.Child)
		if err != nil {
			return nil, err
		}
		return &FilterOp{child: child, pred: p.Pred}, nil
	case *planner.ProjectPlan:
		child, err := BuildOperator(p.Child)
		if err != nil {
			return nil, err
		}
		return &ProjectOp{child: child, exprs: p.Exprs}, nil
	case *planner.HashJoinPlan:
		left, err := BuildOperator(p.Left)
		if err != nil {
			return nil, err
		}
		right, err := BuildOperator(p.Right)
		if err != nil {
			_ = left.Close()
			return nil, err
		}
		return &HashJoinOp{plan: p, left: left, right: right}, nil
	case *planner.IndexNestedLoopJoinPlan:
		left, err := BuildOperator(p.Left)
		if err != nil {
			return nil, err
		}
		return &IndexNestedLoopJoinOp{plan: p, left: left}, nil
	case *planner.NestedLoopJoinPlan:
		left, err := BuildOperator(p.Left)
		if err != nil {
			return nil, err
		}
		right, err := BuildOperator(p.Right)
		if err != nil {
			_ = left.Close()
			return nil, err
		}
		return &NestedLoopJoinOp{plan: p, left: left, right: right}, nil
	case *planner.HashAggPlan:
		child, err := BuildOperator(p.Child)
		if err != nil {
			return nil, err
		}
		return &HashAggOp{plan: p, child: child}, nil
	case *planner.SortPlan:
		child, err := BuildOperator(p.Child)
		if err != nil {
			return nil, err
		}
		return &SortOp{plan: p, child: child}, nil
	case *planner.TopNPlan:
		child, err := BuildOperator(p.Child)
		if err != nil {
			return nil, err
		}
		return &TopNOp{plan: p, child: child}, nil
	case *planner.DistinctPlan:
		child, err := BuildOperator(p.Child)
		if err != nil {
			return nil, err
		}
		return &DistinctOp{child: child}, nil
	case *planner.LimitPlan:
		child, err := BuildOperator(p.Child)
		if err != nil {
			return nil, err
		}
		return &LimitOp{plan: p, child: child}, nil
	case *planner.SetOpPlan:
		left, err := BuildOperator(p.Left)
		if err != nil {
			return nil, err
		}
		right, err := BuildOperator(p.Right)
		if err != nil {
			_ = left.Close()
			return nil, err
		}
		return &SetOp{plan: p, left: left, right: right}, nil
	case *planner.TableFuncPlan:
		return &TableFuncOp{plan: p}, nil
	default:
		return nil, fmt.Errorf("unsupported plan node %T", plan)
	}
}

// ExecutePlan runs plan to completion and returns column names and result rows.
func ExecutePlan(ctx *ExecCtx, plan planner.PlanNode) ([]string, []types.Row, error) {
	op, err := BuildOperator(plan)
	if err != nil {
		return nil, nil, err
	}
	defer op.Close()

	schema := plan.OutputSchema()
	cols := make([]string, len(schema))
	for i, c := range schema {
		cols[i] = c.Name
	}

	var rows []types.Row
	for {
		if err := ctx.Ctx.Err(); err != nil {
			return nil, nil, err
		}
		b, err := op.NextBatch(ctx)
		if err != nil {
			return nil, nil, err
		}
		if b == nil || len(b.Rows) == 0 {
			break
		}
		for _, r := range b.Rows {
			cp := make(types.Row, len(r))
			copy(cp, r)
			rows = append(rows, cp)
		}
	}
	return cols, rows, nil
}
