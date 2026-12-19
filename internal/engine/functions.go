package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"sandb/internal/catalog"
	"sandb/internal/executor"
	"sandb/internal/planner"
	"sandb/internal/sql"
	"sandb/internal/storage"
	"sandb/internal/types"
)

const maxFuncCallDepth = 64

// GoScalarFunc is a user-defined scalar function implemented in Go and registered on an Engine/DB.
type GoScalarFunc func(ctx context.Context, args []types.Value) (types.Value, error)

type goFuncEntry struct {
	Name    string
	NumArgs int // < 0 means variadic
	Fn      GoScalarFunc
}

type compiledFuncDefault struct {
	hasDefault bool
	staticVal  types.Value
	expr       planner.BoundExpr // non-nil when default must be evaluated dynamically
}

type compiledFunc struct {
	schemaVer uint64
	def       *catalog.FunctionDef
	exprBody  planner.BoundExpr // fast path for scalar expressions & simple SELECT <expr>
	queryBody planner.PlanNode  // full SELECT / WITH query plan
	defaults  []compiledFuncDefault
}

// RegisterScalarFunc registers a Go-implemented custom scalar SQL function on the engine.
// Pass numArgs < 0 for a variadic function accepting any number of arguments.
func (e *Engine) RegisterScalarFunc(name string, numArgs int, fn GoScalarFunc) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("function name cannot be empty")
	}
	if fn == nil {
		return fmt.Errorf("function implementation cannot be nil")
	}
	if executor.IsBuiltinFunction(name) {
		return fmt.Errorf("cannot register function %q: conflicts with built-in SQL function", name)
	}
	e.goFuncsMu.Lock()
	e.goFuncs[strings.ToLower(name)] = goFuncEntry{
		Name:    name,
		NumArgs: numArgs,
		Fn:      fn,
	}
	e.goFuncsMu.Unlock()
	e.cat.BumpSchemaVersion()
	return nil
}

// UnregisterScalarFunc removes a previously registered Go scalar function.
func (e *Engine) UnregisterScalarFunc(name string) {
	e.goFuncsMu.Lock()
	delete(e.goFuncs, strings.ToLower(strings.TrimSpace(name)))
	e.goFuncsMu.Unlock()
	e.cat.BumpSchemaVersion()
}

// --- DDL: CREATE [OR REPLACE] FUNCTION / DROP FUNCTION / SHOW FUNCTIONS ---

func (e *Engine) execCreateFunction(stmt *sql.CreateFunctionStmt, loc *time.Location) (*Result, error) {
	e.ddlMu.Lock()
	defer e.ddlMu.Unlock()

	if executor.IsBuiltinFunction(stmt.Name) {
		return nil, fmt.Errorf("cannot create function %q: conflicts with built-in SQL function", stmt.Name)
	}
	skip, err := e.cat.ValidateCreateFunction(stmt.Name, stmt.OrReplace, stmt.IfNotExists)
	if err != nil {
		return nil, err
	}
	if skip {
		return &Result{Message: "OK"}, nil
	}

	params := make([]catalog.FuncParamDef, len(stmt.Params))
	for i, ps := range stmt.Params {
		pd := catalog.FuncParamDef{
			Name:           ps.Name,
			Type:           ps.Type,
			HasDefault:     ps.HasDefault,
			DefaultExprSQL: ps.DefaultSQL,
		}
		if ps.HasDefault && ps.DefaultExpr != nil {
			if val, isStatic, err := tryEvalStaticDefault(ps.DefaultExpr, ps.Type, loc); err != nil {
				return nil, fmt.Errorf("invalid default for parameter %d (%s): %w", i+1, ps.Name, err)
			} else if isStatic {
				pd.DefaultVal = val
			}
		}
		params[i] = pd
	}

	retCols := make([]catalog.FuncReturnCol, len(stmt.ReturnTable))
	for i, rc := range stmt.ReturnTable {
		retCols[i] = catalog.FuncReturnCol{Name: rc.Name, Type: rc.Type}
	}

	vol := stmt.Volatility
	if vol == "" {
		vol = "VOLATILE"
	}
	lang := stmt.Language
	if lang == "" {
		lang = "sql"
	}

	fnDef := &catalog.FunctionDef{
		Name:        stmt.Name,
		Params:      params,
		ReturnType:  stmt.ReturnType,
		ReturnTable: retCols,
		BodySQL:     strings.TrimSpace(stmt.BodySQL),
		Language:    strings.ToLower(lang),
		Strict:      stmt.Strict,
		Volatility:  vol,
	}

	// Validate & compile the function body BEFORE writing to WAL so invalid functions never poison WAL recovery!
	if _, err := e.compileSQLFunction(fnDef); err != nil {
		return nil, fmt.Errorf("invalid function %q body: %w", fnDef.Name, err)
	}

	payload, _ := json.Marshal(&ddlWALPayload{
		Kind:      ddlCreateFunction,
		Function:  fnDef,
		OrReplace: stmt.OrReplace,
	})
	_, err = e.wal.AppendAndApply(storage.WALRecordDDL, payload, func(lsn uint64) error {
		e.ckptMu.RLock()
		defer e.ckptMu.RUnlock()
		if err := e.cat.CreateFunction(fnDef, stmt.OrReplace); err != nil {
			return err
		}
		e.txMgr.SetFloorTS(lsn)
		return nil
	})
	if err != nil {
		return nil, err
	}

	e.funcCacheMu.Lock()
	delete(e.funcCache, strings.ToLower(fnDef.Name))
	e.funcCacheMu.Unlock()

	return &Result{Message: fmt.Sprintf("CREATE FUNCTION %s", fnDef.Name)}, nil
}

func (e *Engine) execDropFunction(stmt *sql.DropFunctionStmt) (*Result, error) {
	e.ddlMu.Lock()
	defer e.ddlMu.Unlock()

	exists, err := e.cat.ValidateDropFunction(stmt.Name, stmt.IfExists)
	if err != nil {
		return nil, err
	}
	if !exists {
		return &Result{Message: "OK"}, nil
	}

	payload, _ := json.Marshal(&ddlWALPayload{
		Kind:         ddlDropFunction,
		FunctionName: stmt.Name,
		IfExists:     stmt.IfExists,
	})
	_, err = e.wal.AppendAndApply(storage.WALRecordDDL, payload, func(lsn uint64) error {
		e.ckptMu.RLock()
		defer e.ckptMu.RUnlock()
		if err := e.cat.DropFunction(stmt.Name, stmt.IfExists); err != nil {
			return err
		}
		e.txMgr.SetFloorTS(lsn)
		return nil
	})
	if err != nil {
		return nil, err
	}

	e.funcCacheMu.Lock()
	delete(e.funcCache, strings.ToLower(stmt.Name))
	e.funcCacheMu.Unlock()

	return &Result{Message: fmt.Sprintf("DROP FUNCTION %s", stmt.Name)}, nil
}

func (e *Engine) execShowFunctions() *Result {
	type funcRow struct {
		name       string
		args       string
		returns    string
		language   string
		strict     bool
		volatility string
		definition string
	}
	var all []funcRow

	for _, fn := range e.cat.ListFunctions() {
		all = append(all, funcRow{
			name:       fn.Name,
			args:       fn.SignatureString(),
			returns:    fn.ReturnString(),
			language:   fn.Language,
			strict:     fn.Strict,
			volatility: fn.Volatility,
			definition: fn.BodySQL,
		})
	}

	e.goFuncsMu.RLock()
	for _, gf := range e.goFuncs {
		argDesc := "variadic"
		if gf.NumArgs >= 0 {
			argDesc = fmt.Sprintf("%d arg(s)", gf.NumArgs)
		}
		all = append(all, funcRow{
			name:       gf.Name,
			args:       argDesc,
			returns:    "ANY",
			language:   "go",
			strict:     false,
			volatility: "VOLATILE",
			definition: "<go function>",
		})
	}
	e.goFuncsMu.RUnlock()

	sort.Slice(all, func(i, j int) bool {
		li, lj := strings.ToLower(all[i].name), strings.ToLower(all[j].name)
		if li != lj {
			return li < lj
		}
		return all[i].language < all[j].language
	})

	rows := make([]types.Row, len(all))
	for i, f := range all {
		rows[i] = types.Row{
			types.TextValue(f.name),
			types.TextValue(f.args),
			types.TextValue(f.returns),
			types.TextValue(f.language),
			types.BoolValue(f.strict),
			types.TextValue(f.volatility),
			types.TextValue(f.definition),
		}
	}
	return &Result{
		Columns: []string{"function_name", "arguments", "returns", "language", "strict", "volatility", "definition"},
		Rows:    rows,
	}
}

func tryEvalStaticDefault(expr sql.Expr, colType types.DataType, loc *time.Location) (types.Value, bool, error) {
	switch x := expr.(type) {
	case *sql.LiteralExpr:
		if x.Val.IsNull() {
			return types.NullValue(), true, nil
		}
		if colType == types.TypeTimestamptz && x.Val.Type == types.TypeText {
			// Evaluate at call time so session timezone applies cleanly
			return types.NullValue(), false, nil
		}
		cv, err := types.CastInZone(x.Val, colType, loc)
		if err != nil {
			return types.NullValue(), false, err
		}
		return cv, true, nil
	case *sql.UnaryExpr:
		if x.Op == sql.TokMinus || x.Op == sql.TokPlus {
			if lit, ok := x.Expr.(*sql.LiteralExpr); ok {
				v := lit.Val
				if x.Op == sql.TokMinus {
					if v.Type == types.TypeInt {
						v = types.IntValue(-v.Int)
					} else if v.Type == types.TypeFloat {
						v = types.FloatValue(-v.AsFloat())
					} else {
						return types.NullValue(), false, nil
					}
				}
				cv, err := types.CastInZone(v, colType, loc)
				if err != nil {
					return types.NullValue(), false, err
				}
				return cv, true, nil
			}
		}
	}
	return types.NullValue(), false, nil
}

// --- Compilation, Caching & Execution ---

func (e *Engine) compileSQLFunction(fn *catalog.FunctionDef) (compiledFunc, error) {
	body := strings.TrimSpace(fn.BodySQL)
	body = strings.TrimRight(body, "; \t\r\n")
	if body == "" {
		return compiledFunc{}, fmt.Errorf("empty function body")
	}

	pl := planner.New(e.cat)
	cf := compiledFunc{
		schemaVer: e.cat.SchemaVersion(),
		def:       fn,
	}

	// Compile parameter default expressions (for non-static defaults like NOW(), expressions, etc.)
	if len(fn.Params) > 0 {
		cf.defaults = make([]compiledFuncDefault, len(fn.Params))
		emptyFn := &catalog.FunctionDef{Name: fn.Name}
		for i, pm := range fn.Params {
			if !pm.HasDefault {
				continue
			}
			cd := compiledFuncDefault{hasDefault: true, staticVal: pm.DefaultVal}
			if pm.DefaultVal.IsNull() && pm.DefaultExprSQL != "" && !strings.EqualFold(strings.TrimSpace(pm.DefaultExprSQL), "NULL") {
				defAST, err := sql.ParseExpr(pm.DefaultExprSQL)
				if err != nil {
					return compiledFunc{}, fmt.Errorf("parameter %d default expression: %w", i+1, err)
				}
				be, err := pl.BindExprWithFuncParams(defAST, emptyFn)
				if err != nil {
					return compiledFunc{}, fmt.Errorf("parameter %d default expression: %w", i+1, err)
				}
				cd.expr = be
			}
			cf.defaults[i] = cd
		}
	}

	firstTok := sql.NewLexer(body).NextToken()
	if firstTok.Kind == sql.KwSELECT || firstTok.Kind == sql.KwWITH {
		stmt, err := sql.Parse(body)
		if err != nil {
			return compiledFunc{}, err
		}
		sel, ok := stmt.(*sql.SelectStmt)
		if !ok {
			return compiledFunc{}, fmt.Errorf("function body must be a SELECT query or scalar expression")
		}

		// Fast path: scalar function with simple "SELECT <scalar_expr>" (no FROM/WHERE/GROUP/ORDER/LIMIT/CTE/SetOp/Agg).
		if !fn.IsTableFunc() &&
			sel.From == nil && sel.Where == nil && len(sel.CTEs) == 0 &&
			len(sel.GroupBy) == 0 && sel.Having == nil && len(sel.OrderBy) == 0 &&
			sel.Limit == nil && sel.Offset == nil && sel.SetOp == sql.SetOpNone &&
			len(sel.Columns) == 1 && !sel.Columns[0].Star && !exprHasAggregate(sel.Columns[0].Expr) {
			be, err := pl.BindExprWithFuncParams(sel.Columns[0].Expr, fn)
			if err != nil {
				return compiledFunc{}, err
			}
			cf.exprBody = be
			return cf, nil
		}

		plan, err := pl.PlanSelectWithFuncParams(sel, fn)
		if err != nil {
			return compiledFunc{}, err
		}
		if fn.IsTableFunc() {
			if len(plan.OutputSchema()) != len(fn.ReturnTable) {
				return compiledFunc{}, fmt.Errorf("RETURNS TABLE declares %d columns, but query returns %d",
					len(fn.ReturnTable), len(plan.OutputSchema()))
			}
		} else {
			if len(plan.OutputSchema()) != 1 {
				return compiledFunc{}, fmt.Errorf("scalar SQL function must return 1 column, got %d",
					len(plan.OutputSchema()))
			}
		}
		cf.queryBody = plan
		return cf, nil
	}

	if fn.IsTableFunc() {
		return compiledFunc{}, fmt.Errorf("RETURNS TABLE function body must be a SELECT query")
	}

	expr, err := sql.ParseExpr(body)
	if err != nil {
		return compiledFunc{}, err
	}
	be, err := pl.BindExprWithFuncParams(expr, fn)
	if err != nil {
		return compiledFunc{}, err
	}
	cf.exprBody = be
	return cf, nil
}

func exprHasAggregate(e sql.Expr) bool {
	if e == nil {
		return false
	}
	switch x := e.(type) {
	case *sql.CallExpr:
		if _, isAgg := planner.IsAggregateFunc(x.Name); isAgg {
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
	case *sql.InExpr:
		if exprHasAggregate(x.Expr) {
			return true
		}
		for _, it := range x.List {
			if exprHasAggregate(it) {
				return true
			}
		}
	case *sql.BetweenExpr:
		return exprHasAggregate(x.Expr) || exprHasAggregate(x.Low) || exprHasAggregate(x.High)
	case *sql.LikeExpr:
		return exprHasAggregate(x.Expr) || exprHasAggregate(x.Pattern)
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
	}
	return false
}

func (e *Engine) getCompiledFunc(name string) (compiledFunc, bool, error) {
	lname := strings.ToLower(name)
	ver := e.cat.SchemaVersion()

	e.funcCacheMu.RLock()
	if cf, ok := e.funcCache[lname]; ok && cf.schemaVer == ver {
		e.funcCacheMu.RUnlock()
		return cf, true, nil
	}
	e.funcCacheMu.RUnlock()

	fn, ok := e.cat.GetFunction(name)
	if !ok {
		return compiledFunc{}, false, nil
	}
	cf, err := e.compileSQLFunction(fn)
	if err != nil {
		return compiledFunc{}, true, err
	}
	cf.schemaVer = ver

	e.funcCacheMu.Lock()
	e.funcCache[lname] = cf
	e.funcCacheMu.Unlock()
	return cf, true, nil
}

func (e *Engine) prepareFuncArgs(ctx *executor.ExecCtx, cf *compiledFunc, rawArgs []types.Value) ([]types.Value, bool, error) {
	fn := cf.def
	minA, maxA := fn.MinArgs(), fn.MaxArgs()
	if len(rawArgs) < minA || len(rawArgs) > maxA {
		if minA == maxA {
			return nil, false, fmt.Errorf("function %q expects %d arguments, got %d", fn.Name, maxA, len(rawArgs))
		}
		return nil, false, fmt.Errorf("function %q expects %d to %d arguments, got %d", fn.Name, minA, maxA, len(rawArgs))
	}

	loc := ctx.Loc()
	coerced := make([]types.Value, maxA)
	hasNull := false

	for i := 0; i < maxA; i++ {
		var v types.Value
		if i < len(rawArgs) {
			v = rawArgs[i]
		} else {
			cd := cf.defaults[i]
			if cd.expr != nil {
				defCtx := executor.NewExecCtx(ctx.Ctx, ctx.Tx, e, nil)
				defCtx.Location = loc
				defCtx.CallDepth = ctx.CallDepth + 1
				var err error
				v, err = executor.Eval(cd.expr, nil, defCtx)
				if err != nil {
					return nil, false, fmt.Errorf("function %q default for parameter %d: %w", fn.Name, i+1, err)
				}
			} else {
				v = cd.staticVal
			}
		}
		if v.IsNull() {
			coerced[i] = types.NullValue()
			hasNull = true
			continue
		}
		cv, err := types.CastInZone(v, fn.Params[i].Type, loc)
		if err != nil {
			return nil, false, fmt.Errorf("function %q argument %d: %w", fn.Name, i+1, err)
		}
		coerced[i] = cv
	}
	return coerced, hasNull, nil
}

// CallScalarFunc implements executor.StorageBackend for custom Go & SQL scalar functions.
func (e *Engine) CallScalarFunc(ctx *executor.ExecCtx, name string, args []types.Value) (types.Value, error) {
	if ctx != nil && ctx.CallDepth >= maxFuncCallDepth {
		return types.NullValue(), fmt.Errorf("maximum function recursion depth (%d) exceeded calling %q", maxFuncCallDepth, name)
	}

	// 1. Check Go-registered custom scalar functions first.
	lname := strings.ToLower(name)
	e.goFuncsMu.RLock()
	gf, hasGo := e.goFuncs[lname]
	e.goFuncsMu.RUnlock()
	if hasGo {
		if gf.NumArgs >= 0 && len(args) != gf.NumArgs {
			return types.NullValue(), fmt.Errorf("function %q expects %d arguments, got %d", gf.Name, gf.NumArgs, len(args))
		}
		goCtx := context.Background()
		if ctx != nil && ctx.Ctx != nil {
			goCtx = ctx.Ctx
		}
		return gf.Fn(goCtx, args)
	}

	// 2. Check persisted catalog SQL functions.
	cf, found, err := e.getCompiledFunc(name)
	if err != nil {
		return types.NullValue(), err
	}
	if !found {
		return types.NullValue(), fmt.Errorf("unknown function %q", name)
	}
	if cf.def.IsTableFunc() {
		return types.NullValue(), fmt.Errorf("function %q returns a table and must be called in a FROM clause", cf.def.Name)
	}

	coercedArgs, hasNull, err := e.prepareFuncArgs(ctx, &cf, args)
	if err != nil {
		return types.NullValue(), err
	}
	if cf.def.Strict && hasNull {
		return types.NullValue(), nil
	}

	fnCtx := &executor.ExecCtx{
		Ctx:       ctx.Ctx,
		Tx:        ctx.Tx,
		Backend:   e,
		Params:    coercedArgs,
		Location:  ctx.Loc(),
		CallDepth: ctx.CallDepth + 1,
	}

	var res types.Value
	if cf.exprBody != nil {
		res, err = executor.Eval(cf.exprBody, coercedArgs, fnCtx)
		if err != nil {
			return types.NullValue(), err
		}
	} else {
		fnCtx.OuterRows = []types.Row{coercedArgs}
		op, err := executor.BuildOperator(cf.queryBody)
		if err != nil {
			return types.NullValue(), err
		}
		res = types.NullValue()
		for {
			if err := fnCtx.Ctx.Err(); err != nil {
				_ = op.Close()
				return types.NullValue(), err
			}
			b, err := op.NextBatch(fnCtx)
			if err != nil {
				_ = op.Close()
				return types.NullValue(), err
			}
			if b == nil || len(b.Rows) == 0 {
				break
			}
			if len(b.Rows[0]) > 0 {
				res = b.Rows[0][0]
			}
			break // PostgreSQL scalar LANGUAGE SQL returns first row (or NULL if 0 rows)
		}
		_ = op.Close()
	}

	if res.IsNull() {
		return types.NullValue(), nil
	}
	return types.CastInZone(res, cf.def.ReturnType, ctx.Loc())
}

// CallTableFunc implements executor.StorageBackend for custom RETURNS TABLE (...) SQL functions.
func (e *Engine) CallTableFunc(ctx *executor.ExecCtx, name string, args []types.Value) ([]types.Row, error) {
	if ctx != nil && ctx.CallDepth >= maxFuncCallDepth {
		return nil, fmt.Errorf("maximum function recursion depth (%d) exceeded calling %q", maxFuncCallDepth, name)
	}

	cf, found, err := e.getCompiledFunc(name)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%w: %s", catalog.ErrFunctionNotFound, name)
	}
	if !cf.def.IsTableFunc() {
		return nil, fmt.Errorf("function %q does not return a table (missing RETURNS TABLE)", cf.def.Name)
	}

	coercedArgs, hasNull, err := e.prepareFuncArgs(ctx, &cf, args)
	if err != nil {
		return nil, err
	}
	if cf.def.Strict && hasNull {
		return nil, nil
	}

	fnCtx := &executor.ExecCtx{
		Ctx:       ctx.Ctx,
		Tx:        ctx.Tx,
		Backend:   e,
		Params:    coercedArgs,
		Location:  ctx.Loc(),
		OuterRows: []types.Row{coercedArgs},
		CallDepth: ctx.CallDepth + 1,
	}

	_, rows, err := executor.ExecutePlan(fnCtx, cf.queryBody)
	if err != nil {
		return nil, err
	}

	loc := ctx.Loc()
	retCols := cf.def.ReturnTable
	for ri, r := range rows {
		for ci := 0; ci < len(retCols) && ci < len(r); ci++ {
			if r[ci].IsNull() {
				continue
			}
			cv, err := types.CastInZone(r[ci], retCols[ci].Type, loc)
			if err != nil {
				return nil, fmt.Errorf("function %q return column %q (row %d): %w", cf.def.Name, retCols[ci].Name, ri+1, err)
			}
			r[ci] = cv
		}
	}
	return rows, nil
}
