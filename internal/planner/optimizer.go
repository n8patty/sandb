package planner

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"sandb/internal/catalog"
	"sandb/internal/sql"
	"sandb/internal/types"
)

// Planner converts parsed SQL statements into optimized, immutable physical PlanNodes.
type Planner struct {
	cat         *catalog.Catalog
	nextSubID   int
	ctes        map[string]*sql.SelectStmt
	pendingFunc *catalog.FunctionDef // optional function currently being validated (for self-recursion)
}

// New creates a Planner bound to catalog cat.
func New(cat *catalog.Catalog) *Planner {
	return &Planner{
		cat:  cat,
		ctes: make(map[string]*sql.SelectStmt),
	}
}

type scope struct {
	cols  []OutCol
	outer *scope

	// ungrouped is set on the scope of an aggregate's output: the aggregate's input, whose
	// remaining columns exist but may not be referenced.
	ungrouped *scope
}

// tableQualifierMatches reports whether a column's table qualifier colTable matches a SQL
// reference qualifier queryTable (both already lowercased).
func tableQualifierMatches(colTable, queryTable string) bool {
	if colTable == queryTable {
		return true
	}
	if strings.HasPrefix(queryTable, "public.") {
		// "public.tbl" matches an un-prefixed public table "tbl", never "vsp.tbl".
		return colTable == queryTable[len("public."):]
	}
	if !strings.Contains(queryTable, ".") {
		// Unqualified "tbl" also matches schema-qualified "vsp.tbl".
		if dot := strings.IndexByte(colTable, '.'); dot >= 0 && colTable[dot+1:] == queryTable {
			return true
		}
	}
	return false
}

func (s *scope) resolve(table, name string) (*BoundColRef, error) {
	lName := strings.ToLower(name)
	lTbl := strings.ToLower(table)

	depth := 0
	for cur := s; cur != nil; cur = cur.outer {
		foundIdx := -1
		matches := 0
		for i, c := range cur.cols {
			if strings.ToLower(c.Name) != lName {
				continue
			}
			if lTbl != "" {
				if !tableQualifierMatches(strings.ToLower(c.Table), lTbl) {
					continue
				}
			} else if c.HiddenFromUnqualified {
				continue
			}
			foundIdx = i
			matches++
		}
		if matches == 1 {
			c := cur.cols[foundIdx]
			disp := c.Name
			if c.Table != "" {
				disp = c.Table + "." + c.Name
			}
			return &BoundColRef{
				Idx:        foundIdx,
				OuterDepth: depth,
				Name:       disp,
				Type:       c.Type,
			}, nil
		}
		if matches > 1 {
			return nil, fmt.Errorf("ambiguous column reference %q", name)
		}
		if cur.ungrouped != nil {
			if c, err := cur.ungrouped.resolve(table, name); err == nil && c.OuterDepth == 0 {
				return nil, fmt.Errorf("column %q must appear in GROUP BY or be used in an aggregate function", name)
			}
		}
		depth++
	}
	if table != "" {
		return nil, fmt.Errorf("unknown column %s.%s", table, name)
	}
	return nil, fmt.Errorf("unknown column %q", name)
}

// PlanSelect compiles a SelectStmt into an optimized physical PlanNode.
func (p *Planner) PlanSelect(stmt *sql.SelectStmt) (PlanNode, error) {
	return p.planSelectWithOuter(stmt, nil)
}

// PlanTableTarget builds an optimized scan plan (with PK/Index lookup if WHERE allows)
// for UPDATE or DELETE on a single base table, yielding all table columns + logical PK key.
func (p *Planner) PlanTableTarget(tableName, alias string, where sql.Expr) (PlanNode, *catalog.TableDef, error) {
	td, ok := p.cat.GetTable(tableName)
	if !ok {
		return nil, nil, fmt.Errorf("%w: %s", catalog.ErrTableNotFound, tableName)
	}
	if alias == "" {
		alias = td.Name
	}
	allCols := make([]int, len(td.Columns))
	for i := range allCols {
		allCols[i] = i
	}
	var conjuncts []sql.Expr
	if where != nil {
		conjuncts = splitAnd(where)
	}
	plan, err := p.planBaseTableScan(td, alias, allCols, conjuncts, nil, true, nil)
	if err != nil {
		return nil, nil, err
	}
	return plan, td, nil
}

// BindExprForTable binds an expression against all columns of a single table (for UPDATE SET / RETURNING).
func (p *Planner) BindExprForTable(td *catalog.TableDef, alias string, expr sql.Expr) (BoundExpr, error) {
	if alias == "" {
		alias = td.Name
	}
	cols := make([]OutCol, len(td.Columns))
	for i, c := range td.Columns {
		cols[i] = OutCol{Table: alias, Name: c.Name, Type: c.Type}
	}
	sc := &scope{cols: cols}
	be, err := p.bindExpr(expr, sc)
	if err != nil {
		return nil, err
	}
	return foldConstants(be), nil
}

// BindExprForUpsert binds an ON CONFLICT DO UPDATE SET / WHERE expression against a combined row:
//   - indices [0 .. N-1]: existing table row (qualified by alias or table name, and unqualified)
//   - indices [N .. 2N-1]: EXCLUDED proposed row (qualified strictly as EXCLUDED.<col>)
func (p *Planner) BindExprForUpsert(td *catalog.TableDef, alias string, expr sql.Expr) (BoundExpr, error) {
	if alias == "" {
		alias = td.Name
	}
	n := len(td.Columns)
	cols := make([]OutCol, 2*n)
	for i, c := range td.Columns {
		cols[i] = OutCol{Table: alias, Name: c.Name, Type: c.Type}
		cols[n+i] = OutCol{Table: "excluded", Name: c.Name, Type: c.Type, HiddenFromUnqualified: true}
	}
	sc := &scope{cols: cols}
	be, err := p.bindExpr(expr, sc)
	if err != nil {
		return nil, err
	}
	return foldConstants(be), nil
}

// BindExprWithFuncParams binds a standalone SQL function expression body against fn's parameters.
// Named parameters resolve at OuterDepth=0 (evaluated against row=argVals).
func (p *Planner) BindExprWithFuncParams(expr sql.Expr, fn *catalog.FunctionDef) (BoundExpr, error) {
	prev := p.pendingFunc
	p.pendingFunc = fn
	defer func() { p.pendingFunc = prev }()

	sc := buildFuncParamScope(fn)
	be, err := p.bindExpr(expr, sc)
	if err != nil {
		return nil, err
	}
	return foldConstants(be), nil
}

// PlanSelectWithFuncParams compiles a SQL function's SELECT body with fn's parameters in outer scope.
// Named parameters resolve at OuterDepth=1 (evaluated against OuterRows[0]=argVals), while table columns take precedence at OuterDepth=0.
func (p *Planner) PlanSelectWithFuncParams(stmt *sql.SelectStmt, fn *catalog.FunctionDef) (PlanNode, error) {
	prev := p.pendingFunc
	p.pendingFunc = fn
	defer func() { p.pendingFunc = prev }()

	sc := buildFuncParamScope(fn)
	return p.planSelectWithOuter(stmt, sc)
}

func buildFuncParamScope(fn *catalog.FunctionDef) *scope {
	cols := make([]OutCol, len(fn.Params))
	for i, pm := range fn.Params {
		cols[i] = OutCol{
			Table: fn.Name,
			Name:  pm.Name,
			Type:  pm.Type,
		}
	}
	return &scope{cols: cols}
}

func (p *Planner) planSelectWithOuter(stmt *sql.SelectStmt, outer *scope) (PlanNode, error) {
	// Save & register CTEs for this query scope.
	prevCTEs := p.ctes
	if len(stmt.CTEs) > 0 {
		nextCTEs := make(map[string]*sql.SelectStmt, len(prevCTEs)+len(stmt.CTEs))
		for k, v := range prevCTEs {
			nextCTEs[k] = v
		}
		for _, cte := range stmt.CTEs {
			nextCTEs[strings.ToLower(cte.Name)] = cte.Query
		}
		p.ctes = nextCTEs
		defer func() { p.ctes = prevCTEs }()
	}

	// If this is a set operation chain (UNION / INTERSECT / EXCEPT), plan each branch first.
	if stmt.SetOp != sql.SetOpNone && stmt.SetRight != nil {
		leftCore := *stmt
		leftCore.SetOp = sql.SetOpNone
		leftCore.SetRight = nil
		leftCore.OrderBy = nil
		leftCore.Limit = nil
		leftCore.Offset = nil

		leftPlan, err := p.planSelectCore(&leftCore, outer, nil)
		if err != nil {
			return nil, err
		}

		cur := leftPlan
		op := stmt.SetOp
		rightStmt := stmt.SetRight
		for rightStmt != nil {
			branch := *rightStmt
			nextOp := branch.SetOp
			nextRight := branch.SetRight
			branch.SetOp = sql.SetOpNone
			branch.SetRight = nil

			rightPlan, err := p.planSelectCore(&branch, outer, nil)
			if err != nil {
				return nil, err
			}
			if len(cur.OutputSchema()) != len(rightPlan.OutputSchema()) {
				return nil, fmt.Errorf("set operation column count mismatch: %d vs %d",
					len(cur.OutputSchema()), len(rightPlan.OutputSchema()))
			}
			cur = &SetOpPlan{
				Op:     op,
				Left:   cur,
				Right:  rightPlan,
				Schema: cur.OutputSchema(),
			}
			op = nextOp
			rightStmt = nextRight
		}

		setScope := &scope{cols: cur.OutputSchema(), outer: outer}
		return p.applyOrderAndLimit(cur, stmt.OrderBy, stmt.Limit, stmt.Offset, setScope, false)
	}

	return p.planSelectCore(stmt, outer, stmt.OrderBy)
}

func (p *Planner) planSelectCore(stmt *sql.SelectStmt, outer *scope, topOrderBy []sql.OrderByItem) (PlanNode, error) {
	// 1. Collect referenced column names per table for projection pushdown (if safe & simple).
	needAllCols := hasStarItem(stmt.Columns)
	refColNames := collectReferencedCols(stmt)

	// 2. Split WHERE predicates for pushdown into base scans & joins!
	var whereConjuncts []sql.Expr
	if stmt.Where != nil {
		whereConjuncts = splitAnd(stmt.Where)
	}

	// Detect if query has aggregates or GROUP BY.
	hasAgg := len(stmt.GroupBy) > 0 || stmt.Having != nil || selectHasAggregates(stmt.Columns)

	// Only push desired ORDER BY down to a base table scan when there is no GROUP BY,
	// no DISTINCT, FROM is a single base table, and ORDER BY does not reference an explicit SELECT alias
	// (which could shadow an indexed base column with a different expression!).
	var scanOrderHint []sql.OrderByItem
	if !hasAgg && !stmt.Distinct && len(topOrderBy) > 0 {
		if _, isSingleTable := stmt.From.(*sql.TableNameRef); isSingleTable {
			if !orderByUsesExplicitAlias(topOrderBy, stmt.Columns) {
				scanOrderHint = topOrderBy
			}
		}
	}

	// 3. Plan FROM clause (base scans, subqueries, CTEs, joins) with predicate pushdown.
	var node PlanNode
	var remainingWhere []sql.Expr
	var scanSatisfiedOrder bool
	var err error

	if stmt.From == nil {
		node = &ValuesPlan{Schema: nil}
		remainingWhere = whereConjuncts
	} else {
		node, remainingWhere, scanSatisfiedOrder, err = p.planFrom(stmt.From, whereConjuncts, needAllCols, refColNames, scanOrderHint, outer)
		if err != nil {
			return nil, err
		}
	}

	baseScope := &scope{cols: node.OutputSchema(), outer: outer}

	// 4. Apply any residual WHERE predicates that couldn't be pushed into scans/joins.
	if len(remainingWhere) > 0 {
		var boundPred BoundExpr
		for _, c := range remainingWhere {
			be, err := p.bindExpr(c, baseScope)
			if err != nil {
				return nil, err
			}
			be = foldConstants(be)
			// Check for constant FALSE -> EmptyPlan!
			if lit, ok := be.(*BoundLiteral); ok {
				if lit.Val.IsNull() || (lit.Val.Type == types.TypeBool && !lit.Val.AsBool()) {
					// Short-circuit empty result with expected output schema!
					node = &EmptyPlan{Schema: node.OutputSchema()}
					boundPred = nil
					break
				}
				if lit.Val.Type == types.TypeBool && lit.Val.AsBool() {
					continue
				}
			}
			if boundPred == nil {
				boundPred = be
			} else {
				boundPred = &BoundBinary{Op: sql.KwAND, Left: boundPred, Right: be}
			}
		}
		if boundPred != nil {
			node = &FilterPlan{
				Child:  node,
				Pred:   boundPred,
				Schema: node.OutputSchema(),
				Est:    max(1, node.EstRows()*0.3),
			}
		}
	}

	// 5. Handle Aggregation (GROUP BY / HAVING / Aggregate functions) + Projection.
	var orderScope *scope
	var projectOutSchema []OutCol

	if hasAgg {
		plan, err := p.planAggAndProject(node, stmt, topOrderBy, baseScope, outer)
		if err != nil {
			return nil, err
		}
		return plan, nil
	} else {
		// Expand * / table.* and bind SELECT projections.
		projExprs, outCols, err := p.bindSelectItems(stmt.Columns, baseScope)
		if err != nil {
			return nil, err
		}
		projectOutSchema = outCols

		// Check if ORDER BY references SELECT aliases (including aliases that shadow base columns)
		// or positional ordinals, vs baseScope columns not in SELECT list.
		orderAfterProj := orderByUsesSelectAliases(topOrderBy, stmt.Columns, outCols, baseScope)
		if orderAfterProj {
			scanSatisfiedOrder = false
		}

		if !orderAfterProj && len(topOrderBy) > 0 && !scanSatisfiedOrder && !stmt.Distinct {
			// Apply ORDER BY (or TopN if LIMIT present and no DISTINCT) on baseScope before projection!
			if stmt.Limit != nil {
				node, err = p.applyOrderAndLimit(node, topOrderBy, stmt.Limit, stmt.Offset, baseScope, false)
				if err != nil {
					return nil, err
				}
				return &ProjectPlan{Child: node, Exprs: projExprs, Schema: outCols}, nil
			}
			node, err = p.applyOrderAndLimit(node, topOrderBy, nil, nil, baseScope, false)
			if err != nil {
				return nil, err
			}
			node = &ProjectPlan{Child: node, Exprs: projExprs, Schema: outCols}
			if stmt.Limit != nil || stmt.Offset != nil {
				node, err = p.applyOrderAndLimit(node, nil, stmt.Limit, stmt.Offset, &scope{outer: outer}, true)
				if err != nil {
					return nil, err
				}
			}
			return node, nil
		}

		// Standard order: Project -> Distinct -> OrderBy / TopN / Limit
		node = &ProjectPlan{Child: node, Exprs: projExprs, Schema: outCols}
		orderScope = &scope{cols: outCols, outer: outer}
	}

	if stmt.Distinct {
		node = &DistinctPlan{Child: node, Schema: projectOutSchema}
		scanSatisfiedOrder = false
	}

	return p.applyOrderAndLimit(node, topOrderBy, stmt.Limit, stmt.Offset, orderScope, scanSatisfiedOrder)
}

func (p *Planner) applyOrderAndLimit(node PlanNode, orderBy []sql.OrderByItem, limitExpr, offsetExpr sql.Expr, sc *scope, alreadyOrdered bool) (PlanNode, error) {
	var boundLim, boundOff BoundExpr
	var err error
	if limitExpr != nil {
		boundLim, err = p.bindExpr(limitExpr, sc)
		if err != nil {
			return nil, err
		}
		boundLim = foldConstants(boundLim)
	}
	if offsetExpr != nil {
		boundOff, err = p.bindExpr(offsetExpr, sc)
		if err != nil {
			return nil, err
		}
		boundOff = foldConstants(boundOff)
	}

	if len(orderBy) > 0 && !alreadyOrdered {
		sortKeys := make([]SortKey, len(orderBy))
		for i, ob := range orderBy {
			var be BoundExpr
			// Support positional ORDER BY 1, 2, ...
			if lit, ok := ob.Expr.(*sql.LiteralExpr); ok && lit.Val.Type == types.TypeInt {
				pos := int(lit.Val.Int)
				if pos < 1 || pos > len(node.OutputSchema()) {
					return nil, fmt.Errorf("ORDER BY position %d out of range (1..%d)", pos, len(node.OutputSchema()))
				}
				c := node.OutputSchema()[pos-1]
				be = &BoundColRef{Idx: pos - 1, Name: c.Name, Type: c.Type}
			} else {
				be, err = p.bindExpr(ob.Expr, sc)
				if err != nil {
					return nil, err
				}
				be = foldConstants(be)
			}
			nf := !ob.Desc // default: ASC -> NULLS FIRST, DESC -> NULLS LAST
			if ob.NullsFirst != nil {
				nf = *ob.NullsFirst
			}
			sortKeys[i] = SortKey{Expr: be, Desc: ob.Desc, NullsFirst: nf}
		}

		// Top-N Heap Sort optimization when LIMIT is present!
		if boundLim != nil {
			return &TopNPlan{
				Child:  node,
				Keys:   sortKeys,
				Limit:  boundLim,
				Offset: boundOff,
				Schema: node.OutputSchema(),
			}, nil
		}
		node = &SortPlan{
			Child:  node,
			Keys:   sortKeys,
			Schema: node.OutputSchema(),
		}
	}

	if boundLim != nil || boundOff != nil {
		node = &LimitPlan{
			Child:  node,
			Limit:  boundLim,
			Offset: boundOff,
			Schema: node.OutputSchema(),
		}
	}
	return node, nil
}

// --- FROM / JOIN Planning & Predicate Pushdown ---

func (p *Planner) planFrom(
	ref sql.TableRef,
	whereConjuncts []sql.Expr,
	needAllCols bool,
	refColNames map[string]struct{},
	orderHint []sql.OrderByItem,
	outer *scope,
) (PlanNode, []sql.Expr, bool, error) {
	switch r := ref.(type) {
	case *sql.TableNameRef:
		alias := r.Alias
		if alias == "" {
			alias = r.Name
		}
		// Check CTEs first!
		if cteStmt, ok := p.ctes[strings.ToLower(r.Name)]; ok {
			subPlan, err := p.planSelectWithOuter(cteStmt, outer)
			if err != nil {
				return nil, nil, false, err
			}
			realiased := reAliasSchema(subPlan.OutputSchema(), alias)
			return &ProjectPlan{
				Child:  subPlan,
				Exprs:  identityExprs(subPlan.OutputSchema()),
				Schema: realiased,
			}, whereConjuncts, false, nil
		}

		td, ok := p.cat.GetTable(r.Name)
		if !ok {
			return nil, nil, false, fmt.Errorf("%w: %s", catalog.ErrTableNotFound, r.Name)
		}
		if r.Alias == "" {
			alias = td.Name
		}

		// Determine projected columns (column pruning pushdown!).
		projCols := computeProjectedCols(td, needAllCols, refColNames)
		// Filter conjuncts belonging exclusively to this table (no outer-table refs from siblings).
		tableAliases := map[string]struct{}{strings.ToLower(alias): {}}
		if r.Alias == "" {
			lName := strings.ToLower(td.Name)
			tableAliases[lName] = struct{}{}
			if dot := strings.IndexByte(lName, '.'); dot >= 0 {
				tableAliases[lName[dot+1:]] = struct{}{}
			} else {
				tableAliases["public."+lName] = struct{}{}
			}
		}
		var pushed, leftover []sql.Expr
		for _, c := range whereConjuncts {
			if exprBelongsToTable(c, td, tableAliases) {
				pushed = append(pushed, c)
			} else {
				leftover = append(leftover, c)
			}
		}

		plan, satisfiedOrder, err := p.planBaseTableScanWithOrder(td, alias, projCols, pushed, orderHint, false, outer)
		if err != nil {
			return nil, nil, false, err
		}
		return plan, leftover, satisfiedOrder, nil

	case *sql.SubqueryTableRef:
		subPlan, err := p.planSelectWithOuter(r.Query, outer)
		if err != nil {
			return nil, nil, false, err
		}
		alias := r.Alias
		if alias == "" {
			alias = "_sub"
		}
		realiased := reAliasSchema(subPlan.OutputSchema(), alias)
		return &ProjectPlan{
			Child:  subPlan,
			Exprs:  identityExprs(subPlan.OutputSchema()),
			Schema: realiased,
		}, whereConjuncts, false, nil

	case *sql.FuncTableRef:
		fn, ok := p.cat.GetFunction(r.Name)
		if !ok && p.pendingFunc != nil && strings.EqualFold(p.pendingFunc.Name, r.Name) {
			fn = p.pendingFunc
			ok = true
		}
		if !ok {
			return nil, nil, false, fmt.Errorf("%w: %s", catalog.ErrFunctionNotFound, r.Name)
		}
		if !fn.IsTableFunc() {
			return nil, nil, false, fmt.Errorf("function %q does not return a table (missing RETURNS TABLE)", fn.Name)
		}
		if len(r.Args) < fn.MinArgs() || len(r.Args) > fn.MaxArgs() {
			if fn.MinArgs() == fn.MaxArgs() {
				return nil, nil, false, fmt.Errorf("function %q expects %d arguments, got %d", fn.Name, fn.MaxArgs(), len(r.Args))
			}
			return nil, nil, false, fmt.Errorf("function %q expects %d to %d arguments, got %d", fn.Name, fn.MinArgs(), fn.MaxArgs(), len(r.Args))
		}
		// Wrap outer at depth=1 because TableFuncOp evaluates Args with row=nil (OuterRows[0] = outer row).
		argScope := &scope{outer: outer}
		boundArgs := make([]BoundExpr, len(r.Args))
		for i, a := range r.Args {
			be, err := p.bindExpr(a, argScope)
			if err != nil {
				return nil, nil, false, err
			}
			boundArgs[i] = foldConstants(be)
		}
		alias := r.Alias
		if alias == "" {
			alias = fn.Name
		}
		schema := make([]OutCol, len(fn.ReturnTable))
		for i, rc := range fn.ReturnTable {
			schema[i] = OutCol{Table: alias, Name: rc.Name, Type: rc.Type}
		}
		return &TableFuncPlan{
			FuncName: fn.Name,
			Args:     boundArgs,
			Schema:   schema,
			Est:      10,
		}, whereConjuncts, false, nil

	case *sql.JoinTableRef:
		return p.planJoin(r, whereConjuncts, needAllCols, refColNames, outer)

	default:
		return nil, nil, false, fmt.Errorf("unsupported FROM node %T", ref)
	}
}

func (p *Planner) planJoin(
	j *sql.JoinTableRef,
	whereConjuncts []sql.Expr,
	needAllCols bool,
	refColNames map[string]struct{},
	outer *scope,
) (PlanNode, []sql.Expr, bool, error) {
	// Partition WHERE conjuncts: for INNER/CROSS joins we can push predicates to either side
	// AND pull equi-join predicates into the join condition!
	// For LEFT joins we can safely push predicates referencing ONLY left into Left!
	leftTables := collectTableAliases(j.Left)
	rightTables := collectTableAliases(j.Right)

	allJoinTables := make(map[string]struct{}, len(leftTables)+len(rightTables))
	for k := range leftTables {
		allJoinTables[k] = struct{}{}
	}
	for k := range rightTables {
		allJoinTables[k] = struct{}{}
	}

	var leftWhere, rightWhere, joinWhere, leftover []sql.Expr

	for _, c := range whereConjuncts {
		hasSub := exprHasSubquery(c)
		tables := exprReferencedTables(c)
		unqual := exprUnqualifiedCols(c)

		inLeft := false
		inRight := false
		if !hasSub {
			allTablesLeft := subsetOf(tables, leftTables)
			allTablesRight := subsetOf(tables, rightTables)
			unqualLeftOnly := true
			unqualRightOnly := true
			if len(unqual) > 0 {
				lHas := p.refHasAllCols(j.Left, unqual)
				rHas := p.refHasAllCols(j.Right, unqual)
				unqualLeftOnly = lHas && !rHas
				unqualRightOnly = rHas && !lHas
			}
			if (len(tables) > 0 || len(unqual) > 0) && allTablesLeft && unqualLeftOnly {
				inLeft = true
			}
			if (len(tables) > 0 || len(unqual) > 0) && allTablesRight && unqualRightOnly {
				inRight = true
			}
		}

		if inLeft && !inRight {
			if j.JoinType == sql.JoinInner || j.JoinType == sql.JoinCross || j.JoinType == sql.JoinLeft {
				leftWhere = append(leftWhere, c)
				continue
			}
		} else if inRight && !inLeft {
			if j.JoinType == sql.JoinInner || j.JoinType == sql.JoinCross || j.JoinType == sql.JoinRight {
				rightWhere = append(rightWhere, c)
				continue
			}
		} else if !hasSub && (j.JoinType == sql.JoinInner || j.JoinType == sql.JoinCross) && isJoinEquiCandidate(c) && subsetOf(tables, allJoinTables) {
			joinWhere = append(joinWhere, c)
			continue
		}
		leftover = append(leftover, c)
	}

	// Build combined ON conjuncts (explicit ON + USING + pushed WHERE join predicates for INNER/CROSS).
	var onConjuncts []sql.Expr
	if j.On != nil {
		onConjuncts = append(onConjuncts, splitAnd(j.On)...)
	}
	onConjuncts = append(onConjuncts, joinWhere...)

	// Plan Left side first.
	leftPlan, leftRem, _, err := p.planFrom(j.Left, leftWhere, needAllCols, refColNames, nil, outer)
	if err != nil {
		return nil, nil, false, err
	}
	leftover = append(leftover, leftRem...)

	// Plan Right side.
	rightPlan, rightRem, _, err := p.planFrom(j.Right, rightWhere, needAllCols, refColNames, nil, outer)
	if err != nil {
		return nil, nil, false, err
	}
	leftover = append(leftover, rightRem...)

	leftSchema := leftPlan.OutputSchema()
	rightSchema := rightPlan.OutputSchema()
	combinedSchema := make([]OutCol, 0, len(leftSchema)+len(rightSchema))
	combinedSchema = append(combinedSchema, leftSchema...)
	combinedSchema = append(combinedSchema, rightSchema...)

	leftScope := &scope{cols: leftSchema, outer: outer}
	rightScope := &scope{cols: rightSchema, outer: outer}
	combinedScope := &scope{cols: combinedSchema, outer: outer}

	// Extract equi-join key pairs from USING and ON conjuncts!
	var leftKeys, rightKeys []BoundExpr
	var residualParts []BoundExpr
	type usingPair struct {
		name     string
		leftIdx  int
		rightIdx int
		typ      types.DataType
	}
	var usingPairs []usingPair

	for _, colName := range j.Using {
		lk, err := leftScope.resolve("", colName)
		if err != nil {
			return nil, nil, false, err
		}
		rk, err := rightScope.resolve("", colName)
		if err != nil {
			return nil, nil, false, err
		}
		leftKeys = append(leftKeys, lk)
		rightKeys = append(rightKeys, rk)
		usingPairs = append(usingPairs, usingPair{
			name:     colName,
			leftIdx:  lk.Idx,
			rightIdx: len(leftSchema) + rk.Idx,
			typ:      lk.Type,
		})
	}

	// SQL standard USING column deduplication: hide the duplicate side from unqualified resolution & SELECT *
	if len(usingPairs) > 0 {
		for _, up := range usingPairs {
			switch j.JoinType {
			case sql.JoinRight:
				combinedSchema[up.leftIdx].HiddenFromUnqualified = true
			case sql.JoinFull:
				// FULL OUTER JOIN USING projects a coalesced unqualified column below; hide both raw cols from unqualified/star.
				combinedSchema[up.leftIdx].HiddenFromUnqualified = true
				combinedSchema[up.rightIdx].HiddenFromUnqualified = true
			default:
				combinedSchema[up.rightIdx].HiddenFromUnqualified = true
			}
		}
	}

	for _, c := range onConjuncts {
		if bin, ok := c.(*sql.BinaryExpr); ok && bin.Op == sql.TokEq && !isRowExpr(bin.Left) && !isRowExpr(bin.Right) {
			// Try binding bin.Left on Left & bin.Right on Right (or reversed).
			// Skip volatile expressions (e.g., VOLATILE custom functions) so they are never evaluated
			// on the wrong side or double-evaluated in HashJoin/IndexNLJ!
			if lk, errL := p.bindExpr(bin.Left, leftScope); errL == nil && !containsOuterRef(lk) && !p.exprIsVolatile(lk) {
				if rk, errR := p.bindExpr(bin.Right, rightScope); errR == nil && !containsOuterRef(rk) && !p.exprIsVolatile(rk) {
					leftKeys = append(leftKeys, foldConstants(lk))
					rightKeys = append(rightKeys, foldConstants(rk))
					continue
				}
			}
			if rk, errR := p.bindExpr(bin.Left, rightScope); errR == nil && !containsOuterRef(rk) && !p.exprIsVolatile(rk) {
				if lk, errL := p.bindExpr(bin.Right, leftScope); errL == nil && !containsOuterRef(lk) && !p.exprIsVolatile(lk) {
					leftKeys = append(leftKeys, foldConstants(lk))
					rightKeys = append(rightKeys, foldConstants(rk))
					continue
				}
			}
		}
		be, err := p.bindExpr(c, combinedScope)
		if err != nil {
			return nil, nil, false, err
		}
		residualParts = append(residualParts, foldConstants(be))
	}

	var residualOn BoundExpr
	for _, rp := range residualParts {
		if residualOn == nil {
			residualOn = rp
		} else {
			residualOn = &BoundBinary{Op: sql.KwAND, Left: residualOn, Right: rp}
		}
	}

	joinType := j.JoinType
	if joinType == sql.JoinCross && (len(leftKeys) > 0 || residualOn != nil) {
		joinType = sql.JoinInner
	}

	wrapFullUsing := func(joinNode PlanNode) PlanNode {
		if j.JoinType != sql.JoinFull || len(usingPairs) == 0 {
			return joinNode
		}
		// Prepend merged COALESCE(left.k, right.k) columns for unqualified SELECT / SELECT *,
		// while preserving qualified left.k & right.k (marked HiddenFromUnqualified).
		projExprs := make([]BoundExpr, 0, len(usingPairs)+len(combinedSchema))
		projCols := make([]OutCol, 0, len(usingPairs)+len(combinedSchema))
		for _, up := range usingPairs {
			projExprs = append(projExprs, &BoundCall{
				Name: "COALESCE",
				Args: []BoundExpr{
					&BoundColRef{Idx: up.leftIdx, Name: up.name, Type: up.typ},
					&BoundColRef{Idx: up.rightIdx, Name: up.name, Type: up.typ},
				},
			})
			projCols = append(projCols, OutCol{Name: up.name, Type: up.typ})
		}
		for i, c := range combinedSchema {
			projExprs = append(projExprs, &BoundColRef{Idx: i, Name: c.Name, Type: c.Type})
			projCols = append(projCols, c)
		}
		return &ProjectPlan{Child: joinNode, Exprs: projExprs, Schema: projCols}
	}

	// Choose optimal Join algorithm!
	if len(leftKeys) > 0 {
		// 1. Check Index Nested Loop Join when Left is small and Right is a base TableScan with matching PK/Index!
		if (joinType == sql.JoinInner || joinType == sql.JoinLeft) && leftPlan.EstRows() <= 200 {
			if rScan, ok := rightPlan.(*TableScanPlan); ok && rScan.Est > leftPlan.EstRows()*10 {
				if inlj := p.tryBuildIndexNLJ(leftPlan, rScan, joinType, leftKeys, rightKeys, residualOn, combinedSchema); inlj != nil {
					return wrapFullUsing(inlj), leftover, false, nil
				}
			}
		}

		// 2. Hash Join! Automatically choose smaller side as build table for INNER joins.
		buildRight := true
		if joinType == sql.JoinInner && leftPlan.EstRows() < rightPlan.EstRows() {
			buildRight = false
		}
		est := max(1, min(leftPlan.EstRows(), rightPlan.EstRows()))
		if joinType == sql.JoinLeft {
			est = max(est, leftPlan.EstRows())
		} else if joinType == sql.JoinRight {
			est = max(est, rightPlan.EstRows())
		} else if joinType == sql.JoinFull {
			est = leftPlan.EstRows() + rightPlan.EstRows()
		}
		return wrapFullUsing(&HashJoinPlan{
			Left:       leftPlan,
			Right:      rightPlan,
			JoinType:   joinType,
			LeftKeys:   leftKeys,
			RightKeys:  rightKeys,
			ResidualOn: residualOn,
			BuildRight: buildRight,
			Schema:     combinedSchema,
			Est:        est,
		}), leftover, false, nil
	}

	// Fallback: Nested Loop Join (for CROSS joins or non-equi conditions).
	est := leftPlan.EstRows() * rightPlan.EstRows()
	if residualOn != nil {
		est = max(1, est*0.1)
	}
	return wrapFullUsing(&NestedLoopJoinPlan{
		Left:     leftPlan,
		Right:    rightPlan,
		JoinType: joinType,
		On:       residualOn,
		Schema:   combinedSchema,
		Est:      est,
	}), leftover, false, nil
}

func (p *Planner) tryBuildIndexNLJ(
	leftPlan PlanNode,
	rScan *TableScanPlan,
	joinType sql.JoinType,
	leftKeys, rightKeys []BoundExpr,
	residualOn BoundExpr,
	combinedSchema []OutCol,
) *IndexNestedLoopJoinPlan {
	// Map right table column index -> corresponding left lookup expr.
	// If the same right column appears in multiple equi-join keys (e.g. a.id = r.id AND a.x = r.id),
	// keep ALL extra equi-join predicates in extraResidual so none are ever dropped!
	leftWidth := len(leftPlan.OutputSchema())
	rightColToLeft := make(map[int]BoundExpr)
	var extraResidual []BoundExpr
	for i, rk := range rightKeys {
		colRef, ok := rk.(*BoundColRef)
		if !ok || colRef.OuterDepth != 0 {
			return nil
		}
		tblColIdx := rScan.ProjCols[colRef.Idx]
		if _, dup := rightColToLeft[tblColIdx]; dup {
			// Preserve duplicate right-column equality as a residual ON predicate on combined row!
			shiftedRight := &BoundColRef{
				Idx:  leftWidth + colRef.Idx,
				Name: colRef.Name,
				Type: colRef.Type,
			}
			extraResidual = append(extraResidual, &BoundBinary{
				Op:    sql.TokEq,
				Left:  leftKeys[i],
				Right: shiftedRight,
			})
			continue
		}
		rightColToLeft[tblColIdx] = leftKeys[i]
	}
	combinedResidual := residualOn
	for _, er := range extraResidual {
		if combinedResidual == nil {
			combinedResidual = er
		} else {
			combinedResidual = &BoundBinary{Op: sql.KwAND, Left: combinedResidual, Right: er}
		}
	}

	// Check Primary Key full match first!
	td := rScan.Table
	if !td.HasImplicitRowID && len(td.PKCols) > 0 && len(rightColToLeft) == len(td.PKCols) {
		lookup := make([]BoundExpr, len(td.PKCols))
		allMatch := true
		for i, pkc := range td.PKCols {
			le, ok := rightColToLeft[pkc]
			if !ok {
				allMatch = false
				break
			}
			lookup[i] = le
		}
		if allMatch {
			return &IndexNestedLoopJoinPlan{
				Left:        leftPlan,
				RightTable:  td,
				RightIndex:  nil,
				RightProj:   rScan.ProjCols,
				RightFilter: rScan.Filter,
				JoinType:    joinType,
				LookupExprs: lookup,
				ResidualOn:  combinedResidual,
				Schema:      combinedSchema,
				Est:         leftPlan.EstRows(),
			}
		}
	}

	// Check Secondary Indexes prefix match.
	for _, idx := range td.Indexes {
		var lookup []BoundExpr
		for _, ci := range idx.ColIndices {
			if le, ok := rightColToLeft[ci]; ok {
				lookup = append(lookup, le)
			} else {
				break
			}
		}
		if len(lookup) == len(rightColToLeft) && len(lookup) > 0 {
			return &IndexNestedLoopJoinPlan{
				Left:        leftPlan,
				RightTable:  td,
				RightIndex:  idx,
				RightProj:   rScan.ProjCols,
				RightFilter: rScan.Filter,
				JoinType:    joinType,
				LookupExprs: lookup,
				ResidualOn:  combinedResidual,
				Schema:      combinedSchema,
				Est:         leftPlan.EstRows() * 2,
			}
		}
	}
	return nil
}

// --- Cost-Based Access Path Selection for Base Tables ---

type colConstraint struct {
	eq      BoundExpr
	inList  []BoundExpr
	low     BoundExpr
	lowInc  bool
	high    BoundExpr
	highInc bool
}

func (p *Planner) planBaseTableScan(
	td *catalog.TableDef,
	alias string,
	projCols []int,
	conjuncts []sql.Expr,
	orderHint []sql.OrderByItem,
	needPK bool,
	outer *scope,
) (PlanNode, error) {
	node, _, err := p.planBaseTableScanWithOrder(td, alias, projCols, conjuncts, orderHint, needPK, outer)
	return node, err
}

func (p *Planner) planBaseTableScanWithOrder(
	td *catalog.TableDef,
	alias string,
	projCols []int,
	conjuncts []sql.Expr,
	orderHint []sql.OrderByItem,
	needPK bool,
	outer *scope,
) (PlanNode, bool, error) {
	// Ensure projCols includes all columns referenced by conjuncts AND orderHint!
	projSet := make(map[int]struct{}, len(projCols))
	for _, ci := range projCols {
		projSet[ci] = struct{}{}
	}
	for _, c := range conjuncts {
		for _, ci := range findTableColIndices(c, td) {
			projSet[ci] = struct{}{}
		}
	}
	for _, ob := range orderHint {
		for _, ci := range findTableColIndices(ob.Expr, td) {
			projSet[ci] = struct{}{}
		}
	}
	if len(projSet) == 0 && len(td.Columns) > 0 {
		// e.g. SELECT COUNT(*) FROM t -> decode 0 columns (fastest possible scan)!
		projCols = nil
	} else {
		projCols = make([]int, 0, len(projSet))
		for ci := range projSet {
			projCols = append(projCols, ci)
		}
		sort.Ints(projCols)
	}

	schema := make([]OutCol, len(projCols))
	for i, ci := range projCols {
		schema[i] = OutCol{Table: alias, Name: td.Columns[ci].Name, Type: td.Columns[ci].Type}
	}
	scanScope := &scope{cols: schema, outer: outer}

	// Bind all conjuncts against scanScope and constant-fold.
	boundConjuncts := make([]BoundExpr, 0, len(conjuncts))
	for _, c := range conjuncts {
		be, err := p.bindExpr(c, scanScope)
		if err != nil {
			return nil, false, err
		}
		be = foldConstants(be)
		if lit, ok := be.(*BoundLiteral); ok {
			if lit.Val.IsNull() || (lit.Val.Type == types.TypeBool && !lit.Val.AsBool()) {
				return &EmptyPlan{Schema: schema}, true, nil
			}
			if lit.Val.Type == types.TypeBool && lit.Val.AsBool() {
				continue
			}
		}
		boundConjuncts = append(boundConjuncts, be)
	}

	// Extract column-level equality/IN/range constraints from boundConjuncts.
	constraints := make(map[int]*colConstraint) // tableColIdx -> constraint
	getCons := func(tblCol int) *colConstraint {
		c, ok := constraints[tblCol]
		if !ok {
			c = &colConstraint{}
			constraints[tblCol] = c
		}
		return c
	}

	for _, bc := range boundConjuncts {
		p.extractConstraint(bc, projCols, getCons)
	}

	// Build combined residual filter (keeping full conjuncts guarantees exact SQL semantics
	// for cross-type values, NULLs, and non-indexed predicates).
	var fullFilter BoundExpr
	for _, bc := range boundConjuncts {
		if fullFilter == nil {
			fullFilter = bc
		} else {
			fullFilter = &BoundBinary{Op: sql.KwAND, Left: fullFilter, Right: bc}
		}
	}

	tableRows := float64(td.EstimatedRows())
	if tableRows <= 0 {
		tableRows = 1000
	}

	// Check desired ORDER BY direction against PK and Secondary Indexes!
	pkOrderDir := matchOrderByCols(orderHint, td, td.PKCols, nil, constraints) // 0=no, +1=ASC, -1=DESC

	// --- Candidate 1: Full Table Scan ---
	bestCost := tableRows * 1.0
	if len(orderHint) > 0 && pkOrderDir == 0 {
		bestCost += tableRows * math.Log2(max(2, tableRows)) * 0.25 // sort penalty
	}
	bestPlan := PlanNode(&TableScanPlan{
		Table:    td,
		Alias:    alias,
		ProjCols: projCols,
		Schema:   schema,
		Filter:   fullFilter,
		Reverse:  pkOrderDir == -1,
		NeedPK:   needPK,
		Est:      estimateFilteredRows(tableRows, len(boundConjuncts)),
	})
	bestSatisfiesOrder := pkOrderDir != 0

	// --- Candidate 2: Primary Key Point Lookup or Range Scan ---
	if !td.HasImplicitRowID && len(td.PKCols) > 0 {
		// 2a. Exact PK Point Lookup (all PK cols have '=' or single PK col has IN)
		if keySets := extractExactKeySets(td.PKCols, constraints); len(keySets) > 0 {
			cost := float64(len(keySets)) * 1.2
			if cost < bestCost {
				bestCost = cost
				bestPlan = &PKLookupPlan{
					Table:    td,
					Alias:    alias,
					KeySets:  keySets,
					ProjCols: projCols,
					Schema:   schema,
					Filter:   fullFilter,
					NeedPK:   needPK,
					Est:      float64(len(keySets)),
				}
				bestSatisfiesOrder = len(keySets) <= 1
			}
		}

		// 2b. PK Prefix Range Scan
		if low, high, selectivity := extractRangeBounds(td.PKCols, nil, constraints); low != nil || high != nil {
			estRows := max(1, tableRows*selectivity)
			cost := estRows*0.6 + 2.0
			if len(orderHint) > 0 && pkOrderDir == 0 {
				cost += estRows * math.Log2(max(2, estRows)) * 0.25
			}
			if cost < bestCost {
				bestCost = cost
				bestPlan = &PKRangePlan{
					Table:    td,
					Alias:    alias,
					Low:      low,
					High:     high,
					ProjCols: projCols,
					Schema:   schema,
					Filter:   fullFilter,
					Reverse:  pkOrderDir == -1,
					NeedPK:   needPK,
					Est:      estRows,
				}
				bestSatisfiesOrder = pkOrderDir != 0
			}
		}
	}

	// --- Candidate 3: Secondary Indexes (Point Lookup, Range, Covering, and Index-Ordered Scan) ---
	for _, idx := range td.Indexes {
		idxOrderDir := matchOrderByCols(orderHint, td, idx.ColIndices, idx.DescFlags, constraints)
		covering := !needPK && isCoveringIndex(td, idx, projCols)
		rowCostFactor := 1.8
		if covering {
			rowCostFactor = 0.45 // Covering index avoids primary B+Tree lookup completely!
		}

		// 3a. Secondary Index Exact / IN-list lookup
		if keySets := extractExactKeySets(idx.ColIndices, constraints); len(keySets) > 0 {
			estPerKey := 1.0
			if !idx.Unique {
				estPerKey = estimateIndexEqRows(td, idx, tableRows)
			}
			estRows := max(1, float64(len(keySets))*estPerKey)
			cost := estRows*rowCostFactor + 2.0
			if len(orderHint) > 0 && idxOrderDir == 0 {
				cost += estRows * math.Log2(max(2, estRows)) * 0.25
			}
			if cost < bestCost {
				bestCost = cost
				bestPlan = &IndexScanPlan{
					Table:    td,
					Alias:    alias,
					Index:    idx,
					KeySets:  keySets,
					Covering: covering,
					ProjCols: projCols,
					Schema:   schema,
					Filter:   fullFilter,
					Reverse:  idxOrderDir == -1,
					NeedPK:   needPK,
					Est:      estRows,
				}
				bestSatisfiesOrder = idxOrderDir != 0 && len(keySets) <= 1
			}
		}

		// 3b. Secondary Index Prefix Equality / Range Scan
		if low, high, selectivity := extractRangeBounds(idx.ColIndices, idx.DescFlags, constraints); low != nil || high != nil {
			estRows := max(1, tableRows*selectivity)
			cost := estRows*rowCostFactor + 2.5
			if len(orderHint) > 0 && idxOrderDir == 0 {
				cost += estRows * math.Log2(max(2, estRows)) * 0.25
			}
			if cost < bestCost {
				bestCost = cost
				bestPlan = &IndexScanPlan{
					Table:    td,
					Alias:    alias,
					Index:    idx,
					Low:      low,
					High:     high,
					Covering: covering,
					ProjCols: projCols,
					Schema:   schema,
					Filter:   fullFilter,
					Reverse:  idxOrderDir == -1,
					NeedPK:   needPK,
					Est:      estRows,
				}
				bestSatisfiesOrder = idxOrderDir != 0
			}
		} else if idxOrderDir != 0 && len(orderHint) > 0 {
			// 3c. Full Secondary Index Ordered Scan to avoid Sort!
			cost := tableRows * rowCostFactor
			if cost < bestCost {
				bestCost = cost
				bestPlan = &IndexScanPlan{
					Table:    td,
					Alias:    alias,
					Index:    idx,
					Covering: covering,
					ProjCols: projCols,
					Schema:   schema,
					Filter:   fullFilter,
					Reverse:  idxOrderDir == -1,
					NeedPK:   needPK,
					Est:      estimateFilteredRows(tableRows, len(boundConjuncts)),
				}
				bestSatisfiesOrder = true
			}
		}
	}

	return bestPlan, bestSatisfiesOrder, nil
}

func isCoveringIndex(td *catalog.TableDef, idx *catalog.IndexDef, projCols []int) bool {
	if td.HasImplicitRowID && len(projCols) > 0 {
		// Implicit rowid isn't a user column, so check only idx.ColIndices.
		avail := make(map[int]struct{}, len(idx.ColIndices))
		for _, ci := range idx.ColIndices {
			avail[ci] = struct{}{}
		}
		for _, ci := range projCols {
			if _, ok := avail[ci]; !ok {
				return false
			}
		}
		return true
	}
	avail := make(map[int]struct{}, len(idx.ColIndices)+len(td.PKCols))
	for _, ci := range idx.ColIndices {
		avail[ci] = struct{}{}
	}
	for _, ci := range td.PKCols {
		avail[ci] = struct{}{}
	}
	for _, ci := range projCols {
		if _, ok := avail[ci]; !ok {
			return false
		}
	}
	return true
}

func estimateIndexEqRows(td *catalog.TableDef, idx *catalog.IndexDef, tableRows float64) float64 {
	if st := td.LoadStats(); st != nil && len(st.ColStats) > idx.ColIndices[0] && st.ColStats[idx.ColIndices[0]].NDV > 0 {
		return max(1, tableRows/float64(st.ColStats[idx.ColIndices[0]].NDV))
	}
	return max(1, tableRows*0.02)
}

func estimateFilteredRows(base float64, numPreds int) float64 {
	est := base
	for i := 0; i < numPreds; i++ {
		est *= 0.35
	}
	return max(1, est)
}

func matchOrderByCols(orderBy []sql.OrderByItem, td *catalog.TableDef, keyCols []int, descFlags []bool, constraints map[int]*colConstraint) int {
	if len(orderBy) == 0 {
		return 0
	}
	// Skip leading key columns fixed to a single equality value (WHERE col = const):
	// the remaining suffix of the index is strictly ordered by those trailing columns!
	start := 0
	for start < len(keyCols) {
		c, ok := constraints[keyCols[start]]
		if !ok || c.eq == nil {
			break
		}
		// If the query ALSO explicitly lists this constant column in ORDER BY, don't skip it.
		if id, ok := orderBy[0].Expr.(*sql.IdentExpr); ok && td.ColIndex(id.Name) == keyCols[start] {
			break
		}
		start++
	}
	if start+len(orderBy) > len(keyCols) {
		return 0
	}
	dir := 0 // +1 forward, -1 reverse
	for i, ob := range orderBy {
		ident, ok := ob.Expr.(*sql.IdentExpr)
		if !ok {
			return 0
		}
		ci := td.ColIndex(ident.Name)
		keyPos := start + i
		if ci != keyCols[keyPos] {
			return 0
		}
		idxDesc := false
		if keyPos < len(descFlags) {
			idxDesc = descFlags[keyPos]
		}
		// B+Tree key codec places NULL first for ASC (0x00) and last for DESC (0xFF).
		// Therefore forward/reverse index scans always yield NULLS FIRST for ASC and NULLS LAST for DESC.
		// If the query explicitly requests the opposite NULL placement on a nullable column, we MUST sort!
		wantNullsFirst := !ob.Desc
		if ob.NullsFirst != nil {
			wantNullsFirst = *ob.NullsFirst
		}
		if wantNullsFirst != !ob.Desc && !td.Columns[ci].NotNull && !td.Columns[ci].PrimaryKey {
			return 0
		}
		wantDir := 1
		if ob.Desc != idxDesc {
			wantDir = -1
		}
		if dir == 0 {
			dir = wantDir
		} else if dir != wantDir {
			return 0
		}
	}
	return dir
}

func (p *Planner) extractConstraint(be BoundExpr, projCols []int, getCons func(int) *colConstraint) {
	switch e := be.(type) {
	case *BoundBinary:
		if isColRefLocal(e.Left) && !hasLocalColRef(e.Right) && !p.exprIsVolatile(e.Right) {
			tblCol := projCols[e.Left.(*BoundColRef).Idx]
			applyBinaryConstraint(getCons(tblCol), e.Op, e.Right)
		} else if isColRefLocal(e.Right) && !hasLocalColRef(e.Left) && !p.exprIsVolatile(e.Left) {
			tblCol := projCols[e.Right.(*BoundColRef).Idx]
			applyBinaryConstraint(getCons(tblCol), flipComparisonOp(e.Op), e.Left)
		}
	case *BoundBetween:
		if !e.Not && isColRefLocal(e.Expr) && !hasLocalColRef(e.Low) && !hasLocalColRef(e.High) &&
			!p.exprIsVolatile(e.Low) && !p.exprIsVolatile(e.High) {
			tblCol := projCols[e.Expr.(*BoundColRef).Idx]
			c := getCons(tblCol)
			c.low = e.Low
			c.lowInc = true
			c.high = e.High
			c.highInc = true
		}
	case *BoundInList:
		if !e.Not && isColRefLocal(e.Expr) && len(e.List) > 0 && len(e.List) <= 64 {
			allConst := true
			for _, item := range e.List {
				if hasLocalColRef(item) || p.exprIsVolatile(item) {
					allConst = false
					break
				}
			}
			if allConst {
				tblCol := projCols[e.Expr.(*BoundColRef).Idx]
				c := getCons(tblCol)
				if len(e.List) == 1 {
					c.eq = e.List[0]
				} else {
					c.inList = e.List
				}
			}
		}
	}
}

// exprIsVolatile reports whether e contains a VOLATILE custom SQL or Go function call.
// Volatile expressions must NOT be pushed into index lookup bounds or HashJoin keys where
// they would be double-evaluated (key lookup + residual filter) or evaluated a different number of times.
func (p *Planner) exprIsVolatile(e BoundExpr) bool {
	if e == nil {
		return false
	}
	switch x := e.(type) {
	case *BoundUnary:
		return p.exprIsVolatile(x.Expr)
	case *BoundBinary:
		return p.exprIsVolatile(x.Left) || p.exprIsVolatile(x.Right)
	case *BoundIsNull:
		return p.exprIsVolatile(x.Expr)
	case *BoundIsDistinct:
		return p.exprIsVolatile(x.Left) || p.exprIsVolatile(x.Right)
	case *BoundRow:
		for _, el := range x.Elems {
			if p.exprIsVolatile(el) {
				return true
			}
		}
	case *BoundInList:
		if p.exprIsVolatile(x.Expr) {
			return true
		}
		for _, it := range x.List {
			if p.exprIsVolatile(it) {
				return true
			}
		}
	case *BoundBetween:
		return p.exprIsVolatile(x.Expr) || p.exprIsVolatile(x.Low) || p.exprIsVolatile(x.High)
	case *BoundLike:
		return p.exprIsVolatile(x.Expr) || p.exprIsVolatile(x.Pattern)
	case *BoundCase:
		if p.exprIsVolatile(x.Operand) || p.exprIsVolatile(x.Else) {
			return true
		}
		for _, w := range x.Whens {
			if p.exprIsVolatile(w.When) || p.exprIsVolatile(w.Then) {
				return true
			}
		}
	case *BoundCast:
		return p.exprIsVolatile(x.Expr)
	case *BoundAtTimeZone:
		return p.exprIsVolatile(x.Expr) || p.exprIsVolatile(x.Zone)
	case *BoundExtract:
		return p.exprIsVolatile(x.Expr)
	case *BoundCall:
		for _, a := range x.Args {
			if p.exprIsVolatile(a) {
				return true
			}
		}
		if isPureOrStableBuiltin(x.Name) {
			return false
		}
		if p.cat != nil {
			if fn, ok := p.cat.GetFunction(x.Name); ok {
				return fn.Volatility != "IMMUTABLE" && fn.Volatility != "STABLE"
			}
		}
		// Unknown or Go-registered custom functions default to VOLATILE for safety.
		return true
	}
	return false
}

func isPureOrStableBuiltin(name string) bool {
	switch strings.ToUpper(name) {
	case "COALESCE", "IFNULL", "NULLIF",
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

func applyBinaryConstraint(c *colConstraint, op sql.TokenKind, val BoundExpr) {
	switch op {
	case sql.TokEq:
		c.eq = val
	case sql.TokGt:
		c.low = val
		c.lowInc = false
	case sql.TokGte:
		c.low = val
		c.lowInc = true
	case sql.TokLt:
		c.high = val
		c.highInc = false
	case sql.TokLte:
		c.high = val
		c.highInc = true
	}
}

func flipComparisonOp(op sql.TokenKind) sql.TokenKind {
	switch op {
	case sql.TokEq:
		return sql.TokEq
	case sql.TokLt:
		return sql.TokGt
	case sql.TokLte:
		return sql.TokGte
	case sql.TokGt:
		return sql.TokLt
	case sql.TokGte:
		return sql.TokLte
	default:
		return sql.TokIllegal
	}
}

func extractExactKeySets(keyCols []int, constraints map[int]*colConstraint) [][]BoundExpr {
	if len(keyCols) == 0 {
		return nil
	}
	if len(keyCols) == 1 {
		c, ok := constraints[keyCols[0]]
		if !ok {
			return nil
		}
		if c.eq != nil {
			return [][]BoundExpr{{c.eq}}
		}
		if len(c.inList) > 0 {
			out := make([][]BoundExpr, len(c.inList))
			for i, item := range c.inList {
				out[i] = []BoundExpr{item}
			}
			return out
		}
		return nil
	}
	// Multi-column exact key match
	tuple := make([]BoundExpr, len(keyCols))
	for i, ci := range keyCols {
		c, ok := constraints[ci]
		if !ok || c.eq == nil {
			return nil
		}
		tuple[i] = c.eq
	}
	return [][]BoundExpr{tuple}
}

func extractRangeBounds(keyCols []int, descFlags []bool, constraints map[int]*colConstraint) (*KeyBound, *KeyBound, float64) {
	var eqPrefix []BoundExpr
	var lowBound, highBound *KeyBound
	sel := 1.0

	for i, ci := range keyCols {
		c, ok := constraints[ci]
		if !ok {
			break
		}
		if c.eq != nil {
			eqPrefix = append(eqPrefix, c.eq)
			sel *= 0.03
			continue
		}
		// Range on the first non-equality column in the prefix!
		desc := i < len(descFlags) && descFlags[i]
		loExpr, loInc := c.low, c.lowInc
		hiExpr, hiInc := c.high, c.highInc
		if desc {
			// In a DESC-encoded column, logical low becomes byte high and vice versa!
			loExpr, loInc, hiExpr, hiInc = hiExpr, hiInc, loExpr, loInc
		}
		if loExpr != nil {
			exprs := append(append([]BoundExpr(nil), eqPrefix...), loExpr)
			lowBound = &KeyBound{Exprs: exprs, Inclusive: loInc}
			sel *= 0.25
		}
		if hiExpr != nil {
			exprs := append(append([]BoundExpr(nil), eqPrefix...), hiExpr)
			highBound = &KeyBound{Exprs: exprs, Inclusive: hiInc}
			sel *= 0.25
		}
		break
	}

	// Equality prefix only (e.g., index on (a, b) with WHERE a = 5):
	if len(eqPrefix) > 0 && lowBound == nil && highBound == nil {
		lowBound = &KeyBound{Exprs: eqPrefix, Inclusive: true}
		highBound = &KeyBound{Exprs: eqPrefix, Inclusive: true}
	}

	if lowBound == nil && highBound == nil {
		return nil, nil, 1.0
	}
	// If equality prefix exists and only one side of range was given, cap the other side at eqPrefix!
	if len(eqPrefix) > 0 {
		if lowBound == nil {
			lowBound = &KeyBound{Exprs: eqPrefix, Inclusive: true}
		}
		if highBound == nil {
			highBound = &KeyBound{Exprs: eqPrefix, Inclusive: true}
		}
	}
	return lowBound, highBound, sel
}

// --- Aggregation Planning ---

func (p *Planner) planAggAndProject(child PlanNode, stmt *sql.SelectStmt, topOrderBy []sql.OrderByItem, baseScope, outer *scope) (PlanNode, error) {
	// Bind GROUP BY expressions against baseScope.
	groupExprs := make([]BoundExpr, len(stmt.GroupBy))
	groupASTKeys := make([]string, len(stmt.GroupBy))
	for i, ge := range stmt.GroupBy {
		be, err := p.bindExpr(ge, baseScope)
		if err != nil {
			return nil, err
		}
		be = foldConstants(be)
		groupExprs[i] = be
		groupASTKeys[i] = exprKey(be)
	}

	// Subqueries in the SELECT list, HAVING or ORDER BY run once per group: their enclosing row
	// is the aggregate's output row, in which only grouped columns have a name.
	aggScope := &scope{cols: make([]OutCol, len(groupExprs)), outer: outer, ungrouped: baseScope}
	namedCols := make(map[int]bool, len(groupExprs))
	for i, ge := range groupExprs {
		aggScope.cols[i] = OutCol{Name: "?group?", HiddenFromUnqualified: true}
		if c, ok := ge.(*BoundColRef); ok && c.OuterDepth == 0 && !namedCols[c.Idx] {
			namedCols[c.Idx] = true
			aggScope.cols[i] = baseScope.cols[c.Idx]
		}
	}

	// Collect all Aggregate Calls from SELECT list and HAVING, rewriting expressions
	// to reference output slots of HashAggPlan: [group0..G-1, agg0..A-1].
	var aggs []AggSpec
	aggIndexByKey := make(map[string]int)

	var rewriteForAgg func(e sql.Expr) (BoundExpr, error)
	rewriteForAgg = func(e sql.Expr) (BoundExpr, error) {
		if e == nil {
			return nil, nil
		}
		// Check if e is an aggregate call.
		if call, ok := e.(*sql.CallExpr); ok {
			if kind, isAgg := IsAggregateFunc(call.Name); isAgg {
				var boundArg BoundExpr
				if !call.Star {
					if len(call.Args) != 1 {
						return nil, fmt.Errorf("aggregate %s expects 1 argument, got %d", call.Name, len(call.Args))
					}
					var err error
					boundArg, err = p.bindExpr(call.Args[0], baseScope)
					if err != nil {
						return nil, err
					}
					boundArg = foldConstants(boundArg)
				}
				key := fmt.Sprintf("%d:%v:%v:%s", kind, call.Star, call.Distinct, exprKey(boundArg))
				aggIdx, exists := aggIndexByKey[key]
				if !exists {
					aggIdx = len(aggs)
					aggIndexByKey[key] = aggIdx
					aggs = append(aggs, AggSpec{
						Kind:     kind,
						Arg:      boundArg,
						Distinct: call.Distinct,
						Name:     call.Name,
					})
				}
				slotIdx := len(groupExprs) + aggIdx
				retType := types.TypeFloat
				if kind == AggCount {
					retType = types.TypeInt
				}
				return &BoundColRef{Idx: slotIdx, Name: call.Name, Type: retType}, nil
			}
		}

		// Check if expression matches one of the GROUP BY expressions!
		if len(groupExprs) == 0 {
			// Nothing to match; binding every sub-expression again would be quadratic.
		} else if boundDirect, err := p.bindExpr(e, baseScope); err == nil {
			folded := foldConstants(boundDirect)
			s := exprKey(folded)
			for gi, gk := range groupASTKeys {
				if s == gk {
					return &BoundColRef{Idx: gi, Name: folded.String(), Type: p.inferExprType(folded)}, nil
				}
			}
		}

		// Recursively rewrite compound expressions (e.g., SUM(a) / COUNT(*), COALESCE(SUM(x), 0), CASE ...).
		switch x := e.(type) {
		case *sql.LiteralExpr:
			return &BoundLiteral{Val: x.Val}, nil
		case *sql.ParamExpr:
			return &BoundParam{Index: x.Index}, nil
		case *sql.IdentExpr:
			// Check if matches any GROUP BY col reference by short name, or is an outer correlated reference!
			be, err := baseScope.resolve(x.Table, x.Name)
			if err != nil {
				return nil, err
			}
			if be.OuterDepth > 0 {
				return be, nil
			}
			for gi, ge := range groupExprs {
				if gcol, ok := ge.(*BoundColRef); ok && gcol.Idx == be.Idx && gcol.OuterDepth == be.OuterDepth {
					return &BoundColRef{Idx: gi, Name: be.Name, Type: be.Type}, nil
				}
			}
			return nil, fmt.Errorf("column %q must appear in GROUP BY or be used in an aggregate function", x.Name)
		case *sql.UnaryExpr:
			inner, err := rewriteForAgg(x.Expr)
			if err != nil {
				return nil, err
			}
			return &BoundUnary{Op: x.Op, Expr: inner}, nil
		case *sql.BinaryExpr:
			l, err := rewriteForAgg(x.Left)
			if err != nil {
				return nil, err
			}
			r, err := rewriteForAgg(x.Right)
			if err != nil {
				return nil, err
			}
			return &BoundBinary{Op: x.Op, Left: l, Right: r}, nil
		case *sql.IsNullExpr:
			inner, err := rewriteForAgg(x.Expr)
			if err != nil {
				return nil, err
			}
			return &BoundIsNull{Expr: inner, Not: x.Not}, nil
		case *sql.IsDistinctExpr:
			l, err := rewriteForAgg(x.Left)
			if err != nil {
				return nil, err
			}
			r, err := rewriteForAgg(x.Right)
			if err != nil {
				return nil, err
			}
			return &BoundIsDistinct{Left: l, Right: r, Not: x.Not}, nil
		case *sql.RowExpr:
			elems := make([]BoundExpr, len(x.Elems))
			for i, el := range x.Elems {
				be, err := rewriteForAgg(el)
				if err != nil {
					return nil, err
				}
				elems[i] = be
			}
			return &BoundRow{Elems: elems}, nil
		case *sql.InExpr:
			if x.Subquery != nil {
				sub, err := p.planSelectWithOuter(x.Subquery, aggScope)
				if err != nil {
					return nil, err
				}
				inner, err := rewriteForAgg(x.Expr)
				if err != nil {
					return nil, err
				}
				p.nextSubID++
				return &BoundInSubquery{Expr: inner, Not: x.Not, SubPlan: sub, Correlated: planContainsOuterRef(sub), SubID: p.nextSubID}, nil
			}
			inner, err := rewriteForAgg(x.Expr)
			if err != nil {
				return nil, err
			}
			list := make([]BoundExpr, len(x.List))
			for i, item := range x.List {
				list[i], err = rewriteForAgg(item)
				if err != nil {
					return nil, err
				}
			}
			return &BoundInList{Expr: inner, Not: x.Not, List: list}, nil
		case *sql.BetweenExpr:
			ex, err := rewriteForAgg(x.Expr)
			if err != nil {
				return nil, err
			}
			lo, err := rewriteForAgg(x.Low)
			if err != nil {
				return nil, err
			}
			hi, err := rewriteForAgg(x.High)
			if err != nil {
				return nil, err
			}
			return &BoundBetween{Expr: ex, Not: x.Not, Low: lo, High: hi}, nil
		case *sql.LikeExpr:
			ex, err := rewriteForAgg(x.Expr)
			if err != nil {
				return nil, err
			}
			pat, err := rewriteForAgg(x.Pattern)
			if err != nil {
				return nil, err
			}
			return &BoundLike{Expr: ex, Pattern: pat, Not: x.Not, CaseInsensitive: x.CaseInsensitive}, nil
		case *sql.CastExpr:
			inner, err := rewriteForAgg(x.Expr)
			if err != nil {
				return nil, err
			}
			return &BoundCast{Expr: inner, Target: x.Target}, nil
		case *sql.AtTimeZoneExpr:
			ex, err := rewriteForAgg(x.Expr)
			if err != nil {
				return nil, err
			}
			zn, err := rewriteForAgg(x.Zone)
			if err != nil {
				return nil, err
			}
			return &BoundAtTimeZone{Expr: ex, Zone: zn}, nil
		case *sql.ExtractExpr:
			inner, err := rewriteForAgg(x.Expr)
			if err != nil {
				return nil, err
			}
			return &BoundExtract{Field: x.Field, Expr: inner}, nil
		case *sql.CaseExpr:
			var op BoundExpr
			var err error
			if x.Operand != nil {
				op, err = rewriteForAgg(x.Operand)
				if err != nil {
					return nil, err
				}
			}
			whens := make([]BoundCaseWhen, len(x.Whens))
			for i, w := range x.Whens {
				we, err := rewriteForAgg(w.When)
				if err != nil {
					return nil, err
				}
				te, err := rewriteForAgg(w.Then)
				if err != nil {
					return nil, err
				}
				whens[i] = BoundCaseWhen{When: we, Then: te}
			}
			var el BoundExpr
			if x.Else != nil {
				el, err = rewriteForAgg(x.Else)
				if err != nil {
					return nil, err
				}
			}
			return &BoundCase{Operand: op, Whens: whens, Else: el}, nil
		case *sql.CallExpr:
			args := make([]BoundExpr, len(x.Args))
			for i, a := range x.Args {
				var err error
				args[i], err = rewriteForAgg(a)
				if err != nil {
					return nil, err
				}
			}
			return &BoundCall{Name: x.Name, Args: args, Star: x.Star, Distinct: x.Distinct}, nil
		case *sql.SubqueryExpr, *sql.ExistsExpr:
			return p.bindExpr(e, aggScope)
		default:
			return nil, fmt.Errorf("unsupported expression %T in aggregate query", e)
		}
	}

	projExprs := make([]BoundExpr, 0, len(stmt.Columns))
	outCols := make([]OutCol, 0, len(stmt.Columns))
	aliasExprMap := make(map[string]BoundExpr, len(stmt.Columns))
	for i, item := range stmt.Columns {
		if item.Star {
			return nil, fmt.Errorf("SELECT * not supported with GROUP BY / aggregates")
		}
		be, err := rewriteForAgg(item.Expr)
		if err != nil {
			return nil, err
		}
		be = foldConstants(be)
		projExprs = append(projExprs, be)
		colName := deriveSelectColName(item, i)
		outCols = append(outCols, OutCol{
			Name: colName,
			Type: p.inferExprType(be),
		})
		if item.Alias != "" {
			aliasExprMap[strings.ToLower(item.Alias)] = be
		}
	}

	var boundHaving BoundExpr
	if stmt.Having != nil {
		var err error
		boundHaving, err = rewriteForAgg(stmt.Having)
		if err != nil {
			return nil, err
		}
		boundHaving = foldConstants(boundHaving)
	}

	// Bind ORDER BY expressions (supporting SELECT aliases, positional ordinals, AND aggregate expressions like ORDER BY AVG(salary) DESC!)
	var sortKeys []SortKey
	if len(topOrderBy) > 0 {
		sortKeys = make([]SortKey, len(topOrderBy))
		for i, ob := range topOrderBy {
			var be BoundExpr
			var err error
			if lit, ok := ob.Expr.(*sql.LiteralExpr); ok && lit.Val.Type == types.TypeInt {
				pos := int(lit.Val.Int)
				if pos < 1 || pos > len(projExprs) {
					return nil, fmt.Errorf("ORDER BY position %d out of range (1..%d)", pos, len(projExprs))
				}
				be = projExprs[pos-1]
			} else if id, ok := ob.Expr.(*sql.IdentExpr); ok && id.Table == "" {
				if aliasExpr, found := aliasExprMap[strings.ToLower(id.Name)]; found {
					be = aliasExpr
				} else {
					be, err = rewriteForAgg(ob.Expr)
				}
			} else {
				be, err = rewriteForAgg(ob.Expr)
			}
			if err != nil {
				return nil, err
			}
			be = foldConstants(be)
			nf := !ob.Desc
			if ob.NullsFirst != nil {
				nf = *ob.NullsFirst
			}
			sortKeys[i] = SortKey{Expr: be, Desc: ob.Desc, NullsFirst: nf}
		}
	}

	aggSchema := make([]OutCol, 0, len(groupExprs)+len(aggs))
	for i, ge := range groupExprs {
		aggSchema = append(aggSchema, OutCol{Name: fmt.Sprintf("g%d", i), Type: p.inferExprType(ge)})
	}
	for i, a := range aggs {
		aggSchema = append(aggSchema, OutCol{Name: fmt.Sprintf("a%d_%s", i, a.Name), Type: types.TypeFloat})
	}

	est := 1.0
	if len(groupExprs) > 0 {
		est = max(1, child.EstRows()*0.2)
	}
	var node PlanNode = &HashAggPlan{
		Child:      child,
		GroupExprs: groupExprs,
		Aggs:       aggs,
		Having:     boundHaving,
		Schema:     aggSchema,
		Est:        est,
	}

	var boundLim, boundOff BoundExpr
	var err error
	limScope := &scope{outer: outer}
	if stmt.Limit != nil {
		boundLim, err = p.bindExpr(stmt.Limit, limScope)
		if err != nil {
			return nil, err
		}
		boundLim = foldConstants(boundLim)
	}
	if stmt.Offset != nil {
		boundOff, err = p.bindExpr(stmt.Offset, limScope)
		if err != nil {
			return nil, err
		}
		boundOff = foldConstants(boundOff)
	}

	// Sort/TopN directly over HashAggPlan before projecting when no DISTINCT is present!
	if !stmt.Distinct && len(sortKeys) > 0 {
		if boundLim != nil {
			node = &TopNPlan{Child: node, Keys: sortKeys, Limit: boundLim, Offset: boundOff, Schema: aggSchema}
			return &ProjectPlan{Child: node, Exprs: projExprs, Schema: outCols}, nil
		}
		node = &SortPlan{Child: node, Keys: sortKeys, Schema: aggSchema}
		node = &ProjectPlan{Child: node, Exprs: projExprs, Schema: outCols}
		if boundOff != nil {
			node = &LimitPlan{Child: node, Offset: boundOff, Schema: outCols}
		}
		return node, nil
	}

	node = &ProjectPlan{Child: node, Exprs: projExprs, Schema: outCols}
	if stmt.Distinct {
		node = &DistinctPlan{Child: node, Schema: outCols}
	}
	if len(sortKeys) > 0 {
		// Re-bind sort keys on outCols when DISTINCT forced sorting after projection
		outScope := &scope{cols: outCols, outer: outer}
		return p.applyOrderAndLimit(node, topOrderBy, stmt.Limit, stmt.Offset, outScope, false)
	}
	if boundLim != nil || boundOff != nil {
		node = &LimitPlan{Child: node, Limit: boundLim, Offset: boundOff, Schema: outCols}
	}
	return node, nil
}

// --- Expression Binding & Constant Folding ---

func (p *Planner) bindSelectItems(items []sql.SelectItem, sc *scope) ([]BoundExpr, []OutCol, error) {
	var exprs []BoundExpr
	var outCols []OutCol
	for i, item := range items {
		if item.Star {
			matched := false
			lTbl := strings.ToLower(item.StarTable)
			for ci, c := range sc.cols {
				if lTbl != "" {
					if !tableQualifierMatches(strings.ToLower(c.Table), lTbl) {
						continue
					}
				} else if c.HiddenFromUnqualified {
					continue
				}
				matched = true
				exprs = append(exprs, &BoundColRef{Idx: ci, Name: c.Name, Type: c.Type})
				outCols = append(outCols, c)
			}
			if !matched && item.StarTable != "" {
				return nil, nil, fmt.Errorf("unknown table alias %q in %s.*", item.StarTable, item.StarTable)
			}
			continue
		}
		be, err := p.bindExpr(item.Expr, sc)
		if err != nil {
			return nil, nil, err
		}
		be = foldConstants(be)
		exprs = append(exprs, be)
		colTable := ""
		if cr, ok := be.(*BoundColRef); ok && cr.OuterDepth == 0 && cr.Idx < len(sc.cols) && item.Alias == "" {
			colTable = sc.cols[cr.Idx].Table
		}
		outCols = append(outCols, OutCol{
			Table: colTable,
			Name:  deriveSelectColName(item, i),
			Type:  p.inferExprType(be),
		})
	}
	return exprs, outCols, nil
}

func (p *Planner) bindExpr(e sql.Expr, sc *scope) (BoundExpr, error) {
	if e == nil {
		return nil, nil
	}
	switch x := e.(type) {
	case *sql.LiteralExpr:
		return &BoundLiteral{Val: x.Val}, nil
	case *sql.ParamExpr:
		return &BoundParam{Index: x.Index}, nil
	case *sql.IdentExpr:
		return sc.resolve(x.Table, x.Name)
	case *sql.UnaryExpr:
		inner, err := p.bindExpr(x.Expr, sc)
		if err != nil {
			return nil, err
		}
		return &BoundUnary{Op: x.Op, Expr: inner}, nil
	case *sql.BinaryExpr:
		l, err := p.bindExpr(x.Left, sc)
		if err != nil {
			return nil, err
		}
		r, err := p.bindExpr(x.Right, sc)
		if err != nil {
			return nil, err
		}
		return &BoundBinary{Op: x.Op, Left: l, Right: r}, nil
	case *sql.IsNullExpr:
		inner, err := p.bindExpr(x.Expr, sc)
		if err != nil {
			return nil, err
		}
		return &BoundIsNull{Expr: inner, Not: x.Not}, nil
	case *sql.IsDistinctExpr:
		l, err := p.bindExpr(x.Left, sc)
		if err != nil {
			return nil, err
		}
		r, err := p.bindExpr(x.Right, sc)
		if err != nil {
			return nil, err
		}
		return &BoundIsDistinct{Left: l, Right: r, Not: x.Not}, nil
	case *sql.RowExpr:
		elems := make([]BoundExpr, len(x.Elems))
		for i, el := range x.Elems {
			be, err := p.bindExpr(el, sc)
			if err != nil {
				return nil, err
			}
			elems[i] = be
		}
		return &BoundRow{Elems: elems}, nil
	case *sql.InExpr:
		left, err := p.bindExpr(x.Expr, sc)
		if err != nil {
			return nil, err
		}
		if x.Subquery != nil {
			subPlan, err := p.planSelectWithOuter(x.Subquery, sc)
			if err != nil {
				return nil, err
			}
			p.nextSubID++
			return &BoundInSubquery{
				Expr:       left,
				Not:        x.Not,
				SubPlan:    subPlan,
				Correlated: planContainsOuterRef(subPlan),
				SubID:      p.nextSubID,
			}, nil
		}
		list := make([]BoundExpr, len(x.List))
		for i, item := range x.List {
			list[i], err = p.bindExpr(item, sc)
			if err != nil {
				return nil, err
			}
		}
		return &BoundInList{Expr: left, Not: x.Not, List: list}, nil
	case *sql.BetweenExpr:
		ex, err := p.bindExpr(x.Expr, sc)
		if err != nil {
			return nil, err
		}
		lo, err := p.bindExpr(x.Low, sc)
		if err != nil {
			return nil, err
		}
		hi, err := p.bindExpr(x.High, sc)
		if err != nil {
			return nil, err
		}
		return &BoundBetween{Expr: ex, Not: x.Not, Low: lo, High: hi}, nil
	case *sql.LikeExpr:
		ex, err := p.bindExpr(x.Expr, sc)
		if err != nil {
			return nil, err
		}
		pat, err := p.bindExpr(x.Pattern, sc)
		if err != nil {
			return nil, err
		}
		return &BoundLike{Expr: ex, Pattern: pat, Not: x.Not, CaseInsensitive: x.CaseInsensitive}, nil
	case *sql.CaseExpr:
		var op BoundExpr
		var err error
		if x.Operand != nil {
			op, err = p.bindExpr(x.Operand, sc)
			if err != nil {
				return nil, err
			}
		}
		whens := make([]BoundCaseWhen, len(x.Whens))
		for i, w := range x.Whens {
			we, err := p.bindExpr(w.When, sc)
			if err != nil {
				return nil, err
			}
			te, err := p.bindExpr(w.Then, sc)
			if err != nil {
				return nil, err
			}
			whens[i] = BoundCaseWhen{When: we, Then: te}
		}
		var el BoundExpr
		if x.Else != nil {
			el, err = p.bindExpr(x.Else, sc)
			if err != nil {
				return nil, err
			}
		}
		return &BoundCase{Operand: op, Whens: whens, Else: el}, nil
	case *sql.CastExpr:
		inner, err := p.bindExpr(x.Expr, sc)
		if err != nil {
			return nil, err
		}
		return &BoundCast{Expr: inner, Target: x.Target}, nil
	case *sql.AtTimeZoneExpr:
		ex, err := p.bindExpr(x.Expr, sc)
		if err != nil {
			return nil, err
		}
		zn, err := p.bindExpr(x.Zone, sc)
		if err != nil {
			return nil, err
		}
		return &BoundAtTimeZone{Expr: ex, Zone: zn}, nil
	case *sql.ExtractExpr:
		inner, err := p.bindExpr(x.Expr, sc)
		if err != nil {
			return nil, err
		}
		return &BoundExtract{Field: x.Field, Expr: inner}, nil
	case *sql.CallExpr:
		args := make([]BoundExpr, len(x.Args))
		for i, a := range x.Args {
			var err error
			args[i], err = p.bindExpr(a, sc)
			if err != nil {
				return nil, err
			}
		}
		return &BoundCall{Name: x.Name, Args: args, Star: x.Star, Distinct: x.Distinct}, nil
	case *sql.SubqueryExpr:
		subPlan, err := p.planSelectWithOuter(x.Query, sc)
		if err != nil {
			return nil, err
		}
		p.nextSubID++
		return &BoundSubquery{
			SubPlan:    subPlan,
			Correlated: planContainsOuterRef(subPlan),
			SubID:      p.nextSubID,
		}, nil
	case *sql.ExistsExpr:
		subPlan, err := p.planSelectWithOuter(x.Query, sc)
		if err != nil {
			return nil, err
		}
		p.nextSubID++
		return &BoundExists{
			SubPlan:    subPlan,
			Not:        x.Not,
			Correlated: planContainsOuterRef(subPlan),
			SubID:      p.nextSubID,
		}, nil
	default:
		return nil, fmt.Errorf("unsupported expression node %T", e)
	}
}

// foldConstants simplifies pure-literal sub-expressions at plan time.
func foldConstants(e BoundExpr) BoundExpr {
	switch x := e.(type) {
	case *BoundUnary:
		inner := foldConstants(x.Expr)
		if lit, ok := inner.(*BoundLiteral); ok {
			switch x.Op {
			case sql.TokMinus:
				if lit.Val.Type == types.TypeInt {
					if n, err := types.NegInt(lit.Val.Int); err == nil {
						return &BoundLiteral{Val: types.IntValue(n)}
					}
				}
				if lit.Val.Type == types.TypeFloat {
					return &BoundLiteral{Val: types.FloatValue(-lit.Val.AsFloat())}
				}
			case sql.KwNOT:
				if lit.Val.Type == types.TypeBool {
					return &BoundLiteral{Val: types.BoolValue(!lit.Val.AsBool())}
				}
			}
		}
		return &BoundUnary{Op: x.Op, Expr: inner}

	case *BoundBinary:
		l := foldConstants(x.Left)
		r := foldConstants(x.Right)
		ll, lok := l.(*BoundLiteral)
		rl, rok := r.(*BoundLiteral)
		if lok && rok {
			if folded, ok := tryFoldBinary(x.Op, ll.Val, rl.Val); ok {
				return &BoundLiteral{Val: folded}
			}
		}
		return &BoundBinary{Op: x.Op, Left: l, Right: r}

	case *BoundCast:
		inner := foldConstants(x.Expr)
		if lit, ok := inner.(*BoundLiteral); ok {
			// Skip plan-time folding for TIMESTAMPTZ casts so cached plans respect live SET TIME ZONE.
			if x.Target != types.TypeTimestamptz && lit.Val.Type != types.TypeTimestamptz {
				if cv, err := types.Cast(lit.Val, x.Target); err == nil {
					return &BoundLiteral{Val: cv}
				}
			}
		}
		return &BoundCast{Expr: inner, Target: x.Target}
	case *BoundAtTimeZone:
		return &BoundAtTimeZone{Expr: foldConstants(x.Expr), Zone: foldConstants(x.Zone)}
	case *BoundExtract:
		return &BoundExtract{Field: x.Field, Expr: foldConstants(x.Expr)}
	}
	return e
}

func tryFoldBinary(op sql.TokenKind, a, b types.Value) (types.Value, bool) {
	if a.IsNull() || b.IsNull() {
		if op == sql.KwAND {
			if (!a.IsNull() && a.Type == types.TypeBool && !a.AsBool()) ||
				(!b.IsNull() && b.Type == types.TypeBool && !b.AsBool()) {
				return types.BoolValue(false), true
			}
		}
		if op == sql.KwOR {
			if (!a.IsNull() && a.Type == types.TypeBool && a.AsBool()) ||
				(!b.IsNull() && b.Type == types.TypeBool && b.AsBool()) {
				return types.BoolValue(true), true
			}
		}
		return types.NullValue(), true
	}
	switch op {
	case sql.TokPlus, sql.TokMinus, sql.TokStar:
		// Leave overflow and type errors to execution: the expression may never be evaluated.
		arithOp := map[sql.TokenKind]types.ArithOp{sql.TokPlus: types.OpAdd, sql.TokMinus: types.OpSub, sql.TokStar: types.OpMul}[op]
		v, err := types.Arith(arithOp, a, b)
		return v, err == nil
	case sql.TokConcat:
		return types.TextValue(a.String() + b.String()), true
	case sql.TokEq:
		return types.BoolValue(types.Compare(a, b) == 0), true
	case sql.TokNeq:
		return types.BoolValue(types.Compare(a, b) != 0), true
	case sql.TokLt:
		return types.BoolValue(types.Compare(a, b) < 0), true
	case sql.TokLte:
		return types.BoolValue(types.Compare(a, b) <= 0), true
	case sql.TokGt:
		return types.BoolValue(types.Compare(a, b) > 0), true
	case sql.TokGte:
		return types.BoolValue(types.Compare(a, b) >= 0), true
	case sql.KwAND:
		if a.Type == types.TypeBool && b.Type == types.TypeBool {
			return types.BoolValue(a.AsBool() && b.AsBool()), true
		}
	case sql.KwOR:
		if a.Type == types.TypeBool && b.Type == types.TypeBool {
			return types.BoolValue(a.AsBool() || b.AsBool()), true
		}
	}
	return types.NullValue(), false
}

// --- Helper utilities ---

func splitAnd(e sql.Expr) []sql.Expr {
	// (a, b) = (c, d) filters exactly like a = c AND b = d, which index lookups and hash
	// joins can use.
	if b, ok := e.(*sql.BinaryExpr); ok && b.Op == sql.TokEq {
		l, lok := b.Left.(*sql.RowExpr)
		r, rok := b.Right.(*sql.RowExpr)
		if lok && rok && len(l.Elems) == len(r.Elems) && len(l.Elems) > 0 {
			var parts []sql.Expr
			for i := range l.Elems {
				parts = append(parts, splitAnd(&sql.BinaryExpr{Op: sql.TokEq, Left: l.Elems[i], Right: r.Elems[i]})...)
			}
			return parts
		}
	}
	if bin, ok := e.(*sql.BinaryExpr); ok && bin.Op == sql.KwAND {
		return append(splitAnd(bin.Left), splitAnd(bin.Right)...)
	}
	return []sql.Expr{e}
}

func isColRefLocal(e BoundExpr) bool {
	cr, ok := e.(*BoundColRef)
	return ok && cr.OuterDepth == 0
}

func hasLocalColRef(e BoundExpr) bool {
	if e == nil {
		return false
	}
	switch x := e.(type) {
	case *BoundColRef:
		return x.OuterDepth == 0
	case *BoundUnary:
		return hasLocalColRef(x.Expr)
	case *BoundBinary:
		return hasLocalColRef(x.Left) || hasLocalColRef(x.Right)
	case *BoundIsNull:
		return hasLocalColRef(x.Expr)
	case *BoundIsDistinct:
		return hasLocalColRef(x.Left) || hasLocalColRef(x.Right)
	case *BoundRow:
		for _, el := range x.Elems {
			if hasLocalColRef(el) {
				return true
			}
		}
	case *BoundCast:
		return hasLocalColRef(x.Expr)
	case *BoundAtTimeZone:
		return hasLocalColRef(x.Expr) || hasLocalColRef(x.Zone)
	case *BoundExtract:
		return hasLocalColRef(x.Expr)
	case *BoundCall:
		for _, a := range x.Args {
			if hasLocalColRef(a) {
				return true
			}
		}
	case *BoundInList:
		if hasLocalColRef(x.Expr) {
			return true
		}
		for _, item := range x.List {
			if hasLocalColRef(item) {
				return true
			}
		}
	case *BoundBetween:
		return hasLocalColRef(x.Expr) || hasLocalColRef(x.Low) || hasLocalColRef(x.High)
	case *BoundLike:
		return hasLocalColRef(x.Expr) || hasLocalColRef(x.Pattern)
	case *BoundCase:
		if hasLocalColRef(x.Operand) || hasLocalColRef(x.Else) {
			return true
		}
		for _, w := range x.Whens {
			if hasLocalColRef(w.When) || hasLocalColRef(w.Then) {
				return true
			}
		}
	case *BoundLiteral, *BoundParam:
		return false
	default:
		// Subqueries, and any node type not analyzed above: assume it depends on the row.
		return true
	}
	return false
}

func planContainsOuterRef(n PlanNode) bool {
	if n == nil {
		return false
	}
	switch x := n.(type) {
	case *TableScanPlan:
		return containsOuterRef(x.Filter)
	case *PKLookupPlan:
		if containsOuterRef(x.Filter) {
			return true
		}
		for _, ks := range x.KeySets {
			for _, e := range ks {
				if containsOuterRef(e) {
					return true
				}
			}
		}
	case *PKRangePlan:
		return containsOuterRef(x.Filter) || keyBoundOuter(x.Low) || keyBoundOuter(x.High)
	case *IndexScanPlan:
		if containsOuterRef(x.Filter) || keyBoundOuter(x.Low) || keyBoundOuter(x.High) {
			return true
		}
		for _, ks := range x.KeySets {
			for _, e := range ks {
				if containsOuterRef(e) {
					return true
				}
			}
		}
	case *FilterPlan:
		return containsOuterRef(x.Pred) || planContainsOuterRef(x.Child)
	case *ProjectPlan:
		for _, e := range x.Exprs {
			if containsOuterRef(e) {
				return true
			}
		}
		return planContainsOuterRef(x.Child)
	case *HashJoinPlan:
		for _, k := range x.LeftKeys {
			if containsOuterRef(k) {
				return true
			}
		}
		for _, k := range x.RightKeys {
			if containsOuterRef(k) {
				return true
			}
		}
		return containsOuterRef(x.ResidualOn) || planContainsOuterRef(x.Left) || planContainsOuterRef(x.Right)
	case *NestedLoopJoinPlan:
		return containsOuterRef(x.On) || planContainsOuterRef(x.Left) || planContainsOuterRef(x.Right)
	case *IndexNestedLoopJoinPlan:
		for _, le := range x.LookupExprs {
			if containsOuterRef(le) {
				return true
			}
		}
		return containsOuterRef(x.ResidualOn) || containsOuterRef(x.RightFilter) || planContainsOuterRef(x.Left)
	case *HashAggPlan:
		if containsOuterRef(x.Having) || planContainsOuterRef(x.Child) {
			return true
		}
		for _, g := range x.GroupExprs {
			if containsOuterRef(g) {
				return true
			}
		}
		for _, a := range x.Aggs {
			if containsOuterRef(a.Arg) {
				return true
			}
		}
	case *SortPlan:
		for _, sk := range x.Keys {
			if containsOuterRef(sk.Expr) {
				return true
			}
		}
		return planContainsOuterRef(x.Child)
	case *TopNPlan:
		if containsOuterRef(x.Limit) || containsOuterRef(x.Offset) {
			return true
		}
		for _, sk := range x.Keys {
			if containsOuterRef(sk.Expr) {
				return true
			}
		}
		return planContainsOuterRef(x.Child)
	case *DistinctPlan:
		return planContainsOuterRef(x.Child)
	case *LimitPlan:
		return containsOuterRef(x.Limit) || containsOuterRef(x.Offset) || planContainsOuterRef(x.Child)
	case *SetOpPlan:
		return planContainsOuterRef(x.Left) || planContainsOuterRef(x.Right)
	case *TableFuncPlan:
		for _, a := range x.Args {
			if containsOuterRef(a) {
				return true
			}
		}
	}
	return false
}

func keyBoundOuter(kb *KeyBound) bool {
	if kb == nil {
		return false
	}
	for _, e := range kb.Exprs {
		if containsOuterRef(e) {
			return true
		}
	}
	return false
}

func hasStarItem(items []sql.SelectItem) bool {
	for _, it := range items {
		if it.Star {
			return true
		}
	}
	return false
}

func selectHasAggregates(items []sql.SelectItem) bool {
	for _, it := range items {
		if exprHasAggregate(it.Expr) {
			return true
		}
	}
	return false
}

func exprHasAggregate(e sql.Expr) bool {
	if e == nil {
		return false
	}
	switch x := e.(type) {
	case *sql.CallExpr:
		if _, ok := IsAggregateFunc(x.Name); ok {
			return true
		}
		for _, a := range x.Args {
			if exprHasAggregate(a) {
				return true
			}
		}
	case *sql.UnaryExpr:
		return exprHasAggregate(x.Expr)
	case *sql.BinaryExpr:
		return exprHasAggregate(x.Left) || exprHasAggregate(x.Right)
	case *sql.IsNullExpr:
		return exprHasAggregate(x.Expr)
	case *sql.IsDistinctExpr:
		return exprHasAggregate(x.Left) || exprHasAggregate(x.Right)
	case *sql.RowExpr:
		for _, el := range x.Elems {
			if exprHasAggregate(el) {
				return true
			}
		}
	case *sql.CastExpr:
		return exprHasAggregate(x.Expr)
	case *sql.AtTimeZoneExpr:
		return exprHasAggregate(x.Expr) || exprHasAggregate(x.Zone)
	case *sql.ExtractExpr:
		return exprHasAggregate(x.Expr)
	case *sql.CaseExpr:
		if exprHasAggregate(x.Operand) || exprHasAggregate(x.Else) {
			return true
		}
		for _, w := range x.Whens {
			if exprHasAggregate(w.When) || exprHasAggregate(w.Then) {
				return true
			}
		}
	case *sql.InExpr:
		if exprHasAggregate(x.Expr) {
			return true
		}
		for _, it := range x.List {
			if exprHasAggregate(it) {
				return true
			}
		}
	case *sql.LikeExpr:
		return exprHasAggregate(x.Expr) || exprHasAggregate(x.Pattern)
	case *sql.BetweenExpr:
		return exprHasAggregate(x.Expr) || exprHasAggregate(x.Low) || exprHasAggregate(x.High)
	}
	return false
}

func collectReferencedCols(stmt *sql.SelectStmt) map[string]struct{} {
	refs := make(map[string]struct{})
	var walkExpr func(e sql.Expr)
	walkExpr = func(e sql.Expr) {
		if e == nil {
			return
		}
		switch x := e.(type) {
		case *sql.IdentExpr:
			refs[strings.ToLower(x.Name)] = struct{}{}
		case *sql.UnaryExpr:
			walkExpr(x.Expr)
		case *sql.BinaryExpr:
			walkExpr(x.Left)
			walkExpr(x.Right)
		case *sql.IsNullExpr:
			walkExpr(x.Expr)
		case *sql.IsDistinctExpr:
			walkExpr(x.Left)
			walkExpr(x.Right)
		case *sql.RowExpr:
			for _, el := range x.Elems {
				walkExpr(el)
			}
		case *sql.InExpr:
			walkExpr(x.Expr)
			for _, it := range x.List {
				walkExpr(it)
			}
			if x.Subquery != nil {
				for k := range collectReferencedCols(x.Subquery) {
					refs[k] = struct{}{}
				}
			}
		case *sql.BetweenExpr:
			walkExpr(x.Expr)
			walkExpr(x.Low)
			walkExpr(x.High)
		case *sql.LikeExpr:
			walkExpr(x.Expr)
			walkExpr(x.Pattern)
		case *sql.CastExpr:
			walkExpr(x.Expr)
		case *sql.AtTimeZoneExpr:
			walkExpr(x.Expr)
			walkExpr(x.Zone)
		case *sql.ExtractExpr:
			walkExpr(x.Expr)
		case *sql.CaseExpr:
			walkExpr(x.Operand)
			walkExpr(x.Else)
			for _, w := range x.Whens {
				walkExpr(w.When)
				walkExpr(w.Then)
			}
		case *sql.CallExpr:
			for _, a := range x.Args {
				walkExpr(a)
			}
		case *sql.SubqueryExpr:
			for k := range collectReferencedCols(x.Query) {
				refs[k] = struct{}{}
			}
		case *sql.ExistsExpr:
			for k := range collectReferencedCols(x.Query) {
				refs[k] = struct{}{}
			}
		}
	}
	var walkFrom func(ref sql.TableRef)
	walkFrom = func(ref sql.TableRef) {
		switch r := ref.(type) {
		case *sql.JoinTableRef:
			walkFrom(r.Left)
			walkFrom(r.Right)
			walkExpr(r.On)
			for _, u := range r.Using {
				refs[strings.ToLower(u)] = struct{}{}
			}
		case *sql.SubqueryTableRef:
			if r.Query != nil {
				for k := range collectReferencedCols(r.Query) {
					refs[k] = struct{}{}
				}
			}
		case *sql.FuncTableRef:
			for _, a := range r.Args {
				walkExpr(a)
			}
		}
	}
	for cur := stmt; cur != nil; cur = cur.SetRight {
		for _, it := range cur.Columns {
			walkExpr(it.Expr)
		}
		walkFrom(cur.From)
		walkExpr(cur.Where)
		for _, g := range cur.GroupBy {
			walkExpr(g)
		}
		walkExpr(cur.Having)
		for _, ob := range cur.OrderBy {
			walkExpr(ob.Expr)
		}
		walkExpr(cur.Limit)
		walkExpr(cur.Offset)
	}
	return refs
}

func computeProjectedCols(td *catalog.TableDef, needAll bool, refNames map[string]struct{}) []int {
	if needAll {
		all := make([]int, len(td.Columns))
		for i := range all {
			all[i] = i
		}
		return all
	}
	var cols []int
	for i, c := range td.Columns {
		if _, ok := refNames[strings.ToLower(c.Name)]; ok {
			cols = append(cols, i)
		}
	}
	return cols
}

func findTableColIndices(e sql.Expr, td *catalog.TableDef) []int {
	var out []int
	var walk func(sql.Expr)
	walk = func(cur sql.Expr) {
		if cur == nil {
			return
		}
		switch x := cur.(type) {
		case *sql.IdentExpr:
			if ci := td.ColIndex(x.Name); ci >= 0 {
				out = append(out, ci)
			}
		case *sql.UnaryExpr:
			walk(x.Expr)
		case *sql.BinaryExpr:
			walk(x.Left)
			walk(x.Right)
		case *sql.IsNullExpr:
			walk(x.Expr)
		case *sql.IsDistinctExpr:
			walk(x.Left)
			walk(x.Right)
		case *sql.RowExpr:
			for _, el := range x.Elems {
				walk(el)
			}
		case *sql.InExpr:
			walk(x.Expr)
			for _, it := range x.List {
				walk(it)
			}
		case *sql.BetweenExpr:
			walk(x.Expr)
			walk(x.Low)
			walk(x.High)
		case *sql.LikeExpr:
			walk(x.Expr)
			walk(x.Pattern)
		case *sql.CastExpr:
			walk(x.Expr)
		case *sql.AtTimeZoneExpr:
			walk(x.Expr)
			walk(x.Zone)
		case *sql.ExtractExpr:
			walk(x.Expr)
		case *sql.CaseExpr:
			walk(x.Operand)
			walk(x.Else)
			for _, w := range x.Whens {
				walk(w.When)
				walk(w.Then)
			}
		case *sql.CallExpr:
			for _, a := range x.Args {
				walk(a)
			}
		}
	}
	walk(e)
	return out
}

func exprBelongsToTable(e sql.Expr, td *catalog.TableDef, aliases map[string]struct{}) bool {
	if exprHasSubquery(e) {
		return false
	}
	ok := true
	var walk func(sql.Expr)
	walk = func(cur sql.Expr) {
		if cur == nil || !ok {
			return
		}
		switch x := cur.(type) {
		case *sql.IdentExpr:
			if x.Table != "" {
				if _, match := aliases[strings.ToLower(x.Table)]; !match {
					ok = false
					return
				}
			}
			if td.ColIndex(x.Name) < 0 {
				ok = false
				return
			}
		case *sql.UnaryExpr:
			walk(x.Expr)
		case *sql.BinaryExpr:
			walk(x.Left)
			walk(x.Right)
		case *sql.IsNullExpr:
			walk(x.Expr)
		case *sql.IsDistinctExpr:
			walk(x.Left)
			walk(x.Right)
		case *sql.RowExpr:
			for _, el := range x.Elems {
				walk(el)
			}
		case *sql.InExpr:
			walk(x.Expr)
			for _, it := range x.List {
				walk(it)
			}
		case *sql.BetweenExpr:
			walk(x.Expr)
			walk(x.Low)
			walk(x.High)
		case *sql.LikeExpr:
			walk(x.Expr)
			walk(x.Pattern)
		case *sql.CastExpr:
			walk(x.Expr)
		case *sql.AtTimeZoneExpr:
			walk(x.Expr)
			walk(x.Zone)
		case *sql.ExtractExpr:
			walk(x.Expr)
		case *sql.CaseExpr:
			walk(x.Operand)
			walk(x.Else)
			for _, w := range x.Whens {
				walk(w.When)
				walk(w.Then)
			}
		case *sql.CallExpr:
			for _, a := range x.Args {
				walk(a)
			}
		}
	}
	walk(e)
	return ok
}

func exprHasSubquery(e sql.Expr) bool {
	if e == nil {
		return false
	}
	switch x := e.(type) {
	case *sql.SubqueryExpr, *sql.ExistsExpr:
		return true
	case *sql.InExpr:
		return x.Subquery != nil || exprHasSubquery(x.Expr)
	case *sql.UnaryExpr:
		return exprHasSubquery(x.Expr)
	case *sql.BinaryExpr:
		return exprHasSubquery(x.Left) || exprHasSubquery(x.Right)
	case *sql.IsNullExpr:
		return exprHasSubquery(x.Expr)
	case *sql.IsDistinctExpr:
		return exprHasSubquery(x.Left) || exprHasSubquery(x.Right)
	case *sql.RowExpr:
		for _, el := range x.Elems {
			if exprHasSubquery(el) {
				return true
			}
		}
	case *sql.CastExpr:
		return exprHasSubquery(x.Expr)
	case *sql.AtTimeZoneExpr:
		return exprHasSubquery(x.Expr) || exprHasSubquery(x.Zone)
	case *sql.ExtractExpr:
		return exprHasSubquery(x.Expr)
	case *sql.CaseExpr:
		if exprHasSubquery(x.Operand) || exprHasSubquery(x.Else) {
			return true
		}
		for _, w := range x.Whens {
			if exprHasSubquery(w.When) || exprHasSubquery(w.Then) {
				return true
			}
		}
	case *sql.CallExpr:
		for _, a := range x.Args {
			if exprHasSubquery(a) {
				return true
			}
		}
	}
	return false
}

func collectTableAliases(ref sql.TableRef) map[string]struct{} {
	out := make(map[string]struct{})
	var walk func(sql.TableRef)
	walk = func(r sql.TableRef) {
		switch x := r.(type) {
		case *sql.TableNameRef:
			if x.Alias != "" {
				out[strings.ToLower(x.Alias)] = struct{}{}
			} else {
				out[strings.ToLower(x.Name)] = struct{}{}
			}
		case *sql.SubqueryTableRef:
			if x.Alias != "" {
				out[strings.ToLower(x.Alias)] = struct{}{}
			}
		case *sql.FuncTableRef:
			if x.Alias != "" {
				out[strings.ToLower(x.Alias)] = struct{}{}
			} else {
				out[strings.ToLower(x.Name)] = struct{}{}
			}
		case *sql.JoinTableRef:
			walk(x.Left)
			walk(x.Right)
		}
	}
	walk(ref)
	return out
}

func exprReferencedTables(e sql.Expr) map[string]struct{} {
	out := make(map[string]struct{})
	var walk func(sql.Expr)
	walk = func(cur sql.Expr) {
		if cur == nil {
			return
		}
		switch x := cur.(type) {
		case *sql.IdentExpr:
			if x.Table != "" {
				out[strings.ToLower(x.Table)] = struct{}{}
			}
		case *sql.UnaryExpr:
			walk(x.Expr)
		case *sql.BinaryExpr:
			walk(x.Left)
			walk(x.Right)
		case *sql.IsNullExpr:
			walk(x.Expr)
		case *sql.IsDistinctExpr:
			walk(x.Left)
			walk(x.Right)
		case *sql.RowExpr:
			for _, el := range x.Elems {
				walk(el)
			}
		case *sql.InExpr:
			walk(x.Expr)
			for _, it := range x.List {
				walk(it)
			}
		case *sql.BetweenExpr:
			walk(x.Expr)
			walk(x.Low)
			walk(x.High)
		case *sql.LikeExpr:
			walk(x.Expr)
			walk(x.Pattern)
		case *sql.CastExpr:
			walk(x.Expr)
		case *sql.AtTimeZoneExpr:
			walk(x.Expr)
			walk(x.Zone)
		case *sql.ExtractExpr:
			walk(x.Expr)
		case *sql.CaseExpr:
			walk(x.Operand)
			walk(x.Else)
			for _, w := range x.Whens {
				walk(w.When)
				walk(w.Then)
			}
		case *sql.CallExpr:
			for _, a := range x.Args {
				walk(a)
			}
		}
	}
	walk(e)
	return out
}

func exprUnqualifiedCols(e sql.Expr) []string {
	var out []string
	var walk func(sql.Expr)
	walk = func(cur sql.Expr) {
		if cur == nil {
			return
		}
		switch x := cur.(type) {
		case *sql.IdentExpr:
			if x.Table == "" {
				out = append(out, x.Name)
			}
		case *sql.UnaryExpr:
			walk(x.Expr)
		case *sql.BinaryExpr:
			walk(x.Left)
			walk(x.Right)
		case *sql.IsNullExpr:
			walk(x.Expr)
		case *sql.IsDistinctExpr:
			walk(x.Left)
			walk(x.Right)
		case *sql.RowExpr:
			for _, el := range x.Elems {
				walk(el)
			}
		case *sql.InExpr:
			walk(x.Expr)
			for _, it := range x.List {
				walk(it)
			}
		case *sql.BetweenExpr:
			walk(x.Expr)
			walk(x.Low)
			walk(x.High)
		case *sql.LikeExpr:
			walk(x.Expr)
			walk(x.Pattern)
		case *sql.CastExpr:
			walk(x.Expr)
		case *sql.AtTimeZoneExpr:
			walk(x.Expr)
			walk(x.Zone)
		case *sql.ExtractExpr:
			walk(x.Expr)
		case *sql.CaseExpr:
			walk(x.Operand)
			walk(x.Else)
			for _, w := range x.Whens {
				walk(w.When)
				walk(w.Then)
			}
		case *sql.CallExpr:
			for _, a := range x.Args {
				walk(a)
			}
		}
	}
	walk(e)
	return out
}

func (p *Planner) refHasAllCols(ref sql.TableRef, cols []string) bool {
	switch x := ref.(type) {
	case *sql.TableNameRef:
		td, ok := p.cat.GetTable(x.Name)
		if !ok {
			return false
		}
		for _, c := range cols {
			if td.ColIndex(c) < 0 {
				return false
			}
		}
		return true
	case *sql.FuncTableRef:
		fn, ok := p.cat.GetFunction(x.Name)
		if !ok && p.pendingFunc != nil && strings.EqualFold(p.pendingFunc.Name, x.Name) {
			fn = p.pendingFunc
			ok = true
		}
		if !ok || !fn.IsTableFunc() {
			return false
		}
		for _, c := range cols {
			found := false
			for _, rc := range fn.ReturnTable {
				if strings.EqualFold(rc.Name, c) {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
		return true
	case *sql.JoinTableRef:
		for _, c := range cols {
			if !p.refHasAllCols(x.Left, []string{c}) && !p.refHasAllCols(x.Right, []string{c}) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func subsetOf(a, b map[string]struct{}) bool {
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

func isJoinEquiCandidate(e sql.Expr) bool {
	bin, ok := e.(*sql.BinaryExpr)
	return ok && bin.Op == sql.TokEq
}

func reAliasSchema(cols []OutCol, alias string) []OutCol {
	out := make([]OutCol, len(cols))
	for i, c := range cols {
		out[i] = OutCol{Table: alias, Name: c.Name, Type: c.Type}
	}
	return out
}

func identityExprs(cols []OutCol) []BoundExpr {
	out := make([]BoundExpr, len(cols))
	for i, c := range cols {
		out[i] = &BoundColRef{Idx: i, Name: c.Name, Type: c.Type}
	}
	return out
}

func deriveSelectColName(item sql.SelectItem, idx int) string {
	if item.Alias != "" {
		return item.Alias
	}
	switch x := item.Expr.(type) {
	case *sql.IdentExpr:
		return x.Name
	case *sql.CallExpr:
		return strings.ToLower(x.Name)
	case *sql.AtTimeZoneExpr:
		return "timezone"
	case *sql.ExtractExpr:
		return "extract"
	default:
		return fmt.Sprintf("col%d", idx+1)
	}
}

func (p *Planner) inferExprType(e BoundExpr) types.DataType {
	switch x := e.(type) {
	case *BoundLiteral:
		return x.Val.Type
	case *BoundColRef:
		return x.Type
	case *BoundCast:
		return x.Target
	case *BoundAtTimeZone:
		if p.inferExprType(x.Expr) == types.TypeTimestamptz {
			return types.TypeTimestamp
		}
		return types.TypeTimestamptz
	case *BoundExtract:
		return types.TypeFloat
	case *BoundIsNull, *BoundIsDistinct, *BoundInList, *BoundInSubquery, *BoundBetween, *BoundLike, *BoundExists:
		return types.TypeBool
	case *BoundCall:
		switch strings.ToUpper(x.Name) {
		case "UPPER", "LOWER", "TRIM", "LTRIM", "RTRIM", "SUBSTR", "SUBSTRING", "REPLACE", "CONCAT", "LEFT", "RIGHT", "TYPEOF", "CURRENT_SETTING":
			return types.TypeText
		case "LENGTH", "CHAR_LENGTH":
			return types.TypeInt
		case "ROUND", "FLOOR", "CEIL", "CEILING":
			return types.TypeFloat
		case "NOW", "CURRENT_TIMESTAMP", "TO_TIMESTAMP":
			return types.TypeTimestamptz
		default:
			if p.cat != nil {
				if fn, ok := p.cat.GetFunction(x.Name); ok && !fn.IsTableFunc() {
					return fn.ReturnType
				}
			}
			if p.pendingFunc != nil && strings.EqualFold(p.pendingFunc.Name, x.Name) && !p.pendingFunc.IsTableFunc() {
				return p.pendingFunc.ReturnType
			}
		}
		return types.TypeNull
	case *BoundBinary:
		switch x.Op {
		case sql.TokEq, sql.TokNeq, sql.TokLt, sql.TokLte, sql.TokGt, sql.TokGte, sql.KwAND, sql.KwOR:
			return types.TypeBool
		case sql.TokConcat:
			return types.TypeText
		default:
			lt := p.inferExprType(x.Left)
			rt := p.inferExprType(x.Right)
			if lt == types.TypeFloat || rt == types.TypeFloat {
				return types.TypeFloat
			}
			if lt != types.TypeNull {
				return lt
			}
			return rt
		}
	default:
		return types.TypeNull
	}
}

func orderByUsesExplicitAlias(orderBy []sql.OrderByItem, selectItems []sql.SelectItem) bool {
	if len(orderBy) == 0 {
		return false
	}
	explicitAliases := make(map[string]struct{}, len(selectItems))
	for _, it := range selectItems {
		if it.Alias != "" {
			explicitAliases[strings.ToLower(it.Alias)] = struct{}{}
		}
	}
	for _, ob := range orderBy {
		if lit, ok := ob.Expr.(*sql.LiteralExpr); ok && lit.Val.Type == types.TypeInt {
			return true
		}
		if id, ok := ob.Expr.(*sql.IdentExpr); ok && id.Table == "" {
			if _, isAlias := explicitAliases[strings.ToLower(id.Name)]; isAlias {
				return true
			}
		}
	}
	return false
}

func orderByUsesSelectAliases(orderBy []sql.OrderByItem, selectItems []sql.SelectItem, outCols []OutCol, baseScope *scope) bool {
	if len(orderBy) == 0 {
		return false
	}
	explicitAliases := make(map[string]struct{}, len(selectItems))
	for _, it := range selectItems {
		if it.Alias != "" {
			explicitAliases[strings.ToLower(it.Alias)] = struct{}{}
		}
	}
	outNames := make(map[string]struct{}, len(outCols))
	for _, c := range outCols {
		outNames[strings.ToLower(c.Name)] = struct{}{}
	}
	for _, ob := range orderBy {
		if lit, ok := ob.Expr.(*sql.LiteralExpr); ok && lit.Val.Type == types.TypeInt {
			return true
		}
		if id, ok := ob.Expr.(*sql.IdentExpr); ok && id.Table == "" {
			lname := strings.ToLower(id.Name)
			if _, isAlias := explicitAliases[lname]; isAlias {
				return true
			}
			if _, inOut := outNames[lname]; inOut {
				if _, err := baseScope.resolve("", id.Name); err != nil {
					return true
				}
			}
		}
	}
	return false
}

func isRowExpr(e sql.Expr) bool {
	_, ok := e.(*sql.RowExpr)
	return ok
}
