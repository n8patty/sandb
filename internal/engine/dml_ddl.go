package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"sandb/internal/btree"
	"sandb/internal/catalog"
	"sandb/internal/executor"
	"sandb/internal/planner"
	"sandb/internal/sql"
	"sandb/internal/storage"
	"sandb/internal/txn"
	"sandb/internal/types"
)

// Result represents the output of executing a SQL statement.
type Result struct {
	Columns      []string
	Rows         []types.Row
	RowsAffected int64
	LastInsertID int64
	Message      string
}

// --- DDL Execution ---

func (e *Engine) execCreateTable(stmt *sql.CreateTableStmt) (*Result, error) {
	e.ddlMu.Lock()
	defer e.ddlMu.Unlock()

	if _, exists := e.cat.GetTable(stmt.Name); exists {
		if stmt.IfNotExists {
			return &Result{Message: "OK"}, nil
		}
		return nil, fmt.Errorf("%w: %s", catalog.ErrTableExists, stmt.Name)
	}

	td := &catalog.TableDef{
		Name:       stmt.Name,
		AutoIncCol: -1,
	}

	colNames := make(map[string]int)
	var pkCols []int
	var uniqueAutoIndexes []*catalog.IndexDef

	for i, c := range stmt.Columns {
		lc := strings.ToLower(c.Name)
		if _, dup := colNames[lc]; dup {
			return nil, fmt.Errorf("duplicate column name %q", c.Name)
		}
		colNames[lc] = i

		colDef := catalog.ColumnDef{
			Name:          c.Name,
			Type:          c.Type,
			NotNull:       c.NotNull || c.PrimaryKey,
			PrimaryKey:    c.PrimaryKey,
			AutoIncrement: c.AutoIncrement,
			Unique:        c.Unique,
		}
		if c.DefaultExpr != nil {
			val, err := evalStaticExpr(c.DefaultExpr)
			if err != nil {
				return nil, fmt.Errorf("column %s DEFAULT: %w", c.Name, err)
			}
			val, err = coerceColVal(val, c.Type, colDef.NotNull)
			if err != nil {
				return nil, fmt.Errorf("column %s DEFAULT: %w", c.Name, err)
			}
			colDef.HasDefault = true
			colDef.DefaultVal = val
		}
		if c.PrimaryKey {
			pkCols = append(pkCols, i)
		}
		if c.AutoIncrement {
			if c.Type != types.TypeInt {
				return nil, fmt.Errorf("AUTO_INCREMENT column %q must be INTEGER", c.Name)
			}
			td.AutoIncCol = i
		}
		td.Columns = append(td.Columns, colDef)

		if c.Unique && !c.PrimaryKey {
			uniqueAutoIndexes = append(uniqueAutoIndexes, &catalog.IndexDef{
				Name:       fmt.Sprintf("__uniq_%s_%s", stmt.Name, c.Name),
				TableName:  stmt.Name,
				Columns:    []string{c.Name},
				ColIndices: []int{i},
				DescFlags:  []bool{false},
				Unique:     true,
			})
		}
	}

	for ti, tc := range stmt.Constraints {
		idxs := make([]int, len(tc.Columns))
		for j, cname := range tc.Columns {
			ci, ok := colNames[strings.ToLower(cname)]
			if !ok {
				return nil, fmt.Errorf("constraint references unknown column %q", cname)
			}
			idxs[j] = ci
		}
		if tc.IsPrimaryKey {
			if len(pkCols) > 0 {
				return nil, fmt.Errorf("table %q has multiple PRIMARY KEY definitions", stmt.Name)
			}
			pkCols = idxs
			for _, ci := range pkCols {
				td.Columns[ci].PrimaryKey = true
				td.Columns[ci].NotNull = true
			}
		} else if tc.IsUnique {
			uniqueAutoIndexes = append(uniqueAutoIndexes, &catalog.IndexDef{
				Name:       fmt.Sprintf("__uniq_%s_%d", stmt.Name, ti),
				TableName:  stmt.Name,
				Columns:    tc.Columns,
				ColIndices: idxs,
				DescFlags:  make([]bool, len(idxs)),
				Unique:     true,
			})
		}
	}

	if len(pkCols) == 0 {
		td.HasImplicitRowID = true
	} else {
		td.PKCols = pkCols
		// SQLite/MySQL convenience: single INTEGER PRIMARY KEY auto-generates if omitted/NULL
		if len(pkCols) == 1 && td.AutoIncCol < 0 && td.Columns[pkCols[0]].Type == types.TypeInt {
			// Keep explicit AutoIncCol only if requested or integer PK omitted? Let's allow NULL->autoinc only when AUTO_INCREMENT set,
			// OR if column is omitted in INSERT! Wait: let's set AutoIncCol if AUTO_INCREMENT was explicitly specified.
		}
	}
	td.Indexes = uniqueAutoIndexes

	// Create in catalog first to obtain deterministic IDs, then WAL-log durably!
	e.ckptMu.RLock()
	created, err := e.cat.CreateTable(td, 0)
	e.ckptMu.RUnlock()
	if err != nil {
		return nil, err
	}

	payload, _ := json.Marshal(&ddlWALPayload{Kind: ddlCreateTable, Table: created})
	if _, err := e.wal.AppendAndApply(storage.WALRecordDDL, payload, func(lsn uint64) error {
		e.txMgr.SetFloorTS(lsn)
		return nil
	}); err != nil {
		return nil, err
	}
	return &Result{Message: fmt.Sprintf("CREATE TABLE %s", created.Name)}, nil
}

func (e *Engine) execDropTable(stmt *sql.DropTableStmt) (*Result, error) {
	e.ddlMu.Lock()
	defer e.ddlMu.Unlock()

	if _, ok := e.cat.GetTable(stmt.Name); !ok {
		if stmt.IfExists {
			return &Result{Message: "OK"}, nil
		}
		return nil, fmt.Errorf("%w: %s", catalog.ErrTableNotFound, stmt.Name)
	}

	payload, _ := json.Marshal(&ddlWALPayload{Kind: ddlDropTable, TableName: stmt.Name})
	_, err := e.wal.AppendAndApply(storage.WALRecordDDL, payload, func(lsn uint64) error {
		e.ckptMu.RLock()
		defer e.ckptMu.RUnlock()
		_, err := e.cat.DropTable(stmt.Name)
		if err == nil {
			e.txMgr.SetFloorTS(lsn)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return &Result{Message: fmt.Sprintf("DROP TABLE %s", stmt.Name)}, nil
}

func (e *Engine) execCreateIndex(stmt *sql.CreateIndexStmt) (*Result, error) {
	e.ddlMu.Lock()
	defer e.ddlMu.Unlock()

	if _, exists := e.cat.GetIndex(stmt.Name); exists {
		if stmt.IfNotExists {
			return &Result{Message: "OK"}, nil
		}
		return nil, fmt.Errorf("%w: %s", catalog.ErrIndexExists, stmt.Name)
	}
	td, ok := e.cat.GetTable(stmt.TableName)
	if !ok {
		return nil, fmt.Errorf("%w: %s", catalog.ErrTableNotFound, stmt.TableName)
	}

	cols := make([]string, len(stmt.Columns))
	descs := make([]bool, len(stmt.Columns))
	for i, c := range stmt.Columns {
		cols[i] = c.Name
		descs[i] = c.Desc
	}
	idxDef := &catalog.IndexDef{
		Name:      stmt.Name,
		TableName: td.Name,
		Columns:   cols,
		DescFlags: descs,
		Unique:    stmt.Unique,
	}

	e.ckptMu.RLock()
	created, itree, err := e.cat.CreateIndex(idxDef, 0)
	e.ckptMu.RUnlock()
	if err != nil {
		return nil, err
	}

	payload, _ := json.Marshal(&ddlWALPayload{Kind: ddlCreateIndex, Index: created})
	_, err = e.wal.AppendAndApply(storage.WALRecordDDL, payload, func(lsn uint64) error {
		e.ckptMu.RLock()
		defer e.ckptMu.RUnlock()
		if err := e.backfillIndex(td, created, itree, lsn); err != nil {
			_ = e.cat.DropIndex(created.Name)
			return err
		}
		e.txMgr.SetFloorTS(lsn)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &Result{Message: fmt.Sprintf("CREATE INDEX %s", created.Name)}, nil
}

func (e *Engine) backfillIndex(td *catalog.TableDef, idx *catalog.IndexDef, itree *btree.BTree, ts uint64) error {
	allCols := make([]int, len(td.Columns))
	for i := range allCols {
		allCols[i] = i
	}
	iter, err := e.ScanTable(nil, td, nil, nil, false, false, allCols, true)
	if err != nil {
		return err
	}
	defer iter.Close()

	var entries []executor.ScanEntry
	var seenUniq map[string]struct{}
	if idx.Unique {
		seenUniq = make(map[string]struct{})
	}
	var keyBuf, physBuf []byte

	for {
		entries, err = iter.NextBatch(entries, 256)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			break
		}
		for _, ent := range entries {
			if idx.Unique {
				prefix, hasNull := idx.EncodeIndexPrefix(keyBuf[:0], ent.Row)
				if !hasNull {
					ps := string(prefix)
					if _, dup := seenUniq[ps]; dup {
						return fmt.Errorf("UNIQUE index %s violation during backfill", idx.Name)
					}
					seenUniq[ps] = struct{}{}
				}
			}
			logicalIdx, _ := idx.EncodeIndexKey(keyBuf[:0], ent.Row, ent.PK)
			physBuf = types.AppendVersionedKey(physBuf[:0], logicalIdx, ts)
			if err := itree.Put(physBuf, liveIndexVal); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *Engine) execDropIndex(stmt *sql.DropIndexStmt) (*Result, error) {
	e.ddlMu.Lock()
	defer e.ddlMu.Unlock()

	if _, ok := e.cat.GetIndex(stmt.Name); !ok {
		if stmt.IfExists {
			return &Result{Message: "OK"}, nil
		}
		return nil, fmt.Errorf("%w: %s", catalog.ErrIndexNotFound, stmt.Name)
	}
	payload, _ := json.Marshal(&ddlWALPayload{Kind: ddlDropIndex, IndexName: stmt.Name})
	_, err := e.wal.AppendAndApply(storage.WALRecordDDL, payload, func(lsn uint64) error {
		e.ckptMu.RLock()
		defer e.ckptMu.RUnlock()
		if err := e.cat.DropIndex(stmt.Name); err != nil {
			return err
		}
		e.txMgr.SetFloorTS(lsn)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &Result{Message: fmt.Sprintf("DROP INDEX %s", stmt.Name)}, nil
}

func (e *Engine) execAlterTable(stmt *sql.AlterTableStmt) (*Result, error) {
	e.ddlMu.Lock()
	defer e.ddlMu.Unlock()

	switch stmt.Action {
	case sql.AlterAddColumn:
		c := stmt.NewColumn
		colDef := catalog.ColumnDef{
			Name:    c.Name,
			Type:    c.Type,
			NotNull: c.NotNull,
		}
		if c.DefaultExpr != nil {
			v, err := evalStaticExpr(c.DefaultExpr)
			if err != nil {
				return nil, err
			}
			v, err = coerceColVal(v, c.Type, c.NotNull)
			if err != nil {
				return nil, err
			}
			colDef.HasDefault = true
			colDef.DefaultVal = v
		}
		payload, _ := json.Marshal(&ddlWALPayload{Kind: ddlAddColumn, TableName: stmt.TableName, Column: &colDef})
		_, err := e.wal.AppendAndApply(storage.WALRecordDDL, payload, func(lsn uint64) error {
			e.ckptMu.RLock()
			defer e.ckptMu.RUnlock()
			if err := e.cat.AddColumn(stmt.TableName, colDef); err != nil {
				return err
			}
			e.txMgr.SetFloorTS(lsn)
			return nil
		})
		if err != nil {
			return nil, err
		}
		return &Result{Message: "ALTER TABLE"}, nil

	case sql.AlterRenameTable:
		payload, _ := json.Marshal(&ddlWALPayload{Kind: ddlRenameTable, TableName: stmt.TableName, NewName: stmt.NewName})
		_, err := e.wal.AppendAndApply(storage.WALRecordDDL, payload, func(lsn uint64) error {
			e.ckptMu.RLock()
			defer e.ckptMu.RUnlock()
			if err := e.cat.RenameTable(stmt.TableName, stmt.NewName); err != nil {
				return err
			}
			e.txMgr.SetFloorTS(lsn)
			return nil
		})
		if err != nil {
			return nil, err
		}
		return &Result{Message: "ALTER TABLE"}, nil
	}
	return nil, fmt.Errorf("unsupported ALTER TABLE action")
}

// --- DML Execution (INSERT / UPDATE / DELETE) ---

func (e *Engine) execInsert(ctx context.Context, tx *txn.Tx, stmt *sql.InsertStmt, params []types.Value) (*Result, error) {
	td, ok := e.cat.GetTable(stmt.TableName)
	if !ok {
		return nil, fmt.Errorf("%w: %s", catalog.ErrTableNotFound, stmt.TableName)
	}

	// Resolve target column mapping
	var targetCols []int
	if len(stmt.Columns) == 0 {
		targetCols = make([]int, len(td.Columns))
		for i := range td.Columns {
			targetCols[i] = i
		}
	} else {
		targetCols = make([]int, len(stmt.Columns))
		for i, name := range stmt.Columns {
			ci := td.ColIndex(name)
			if ci < 0 {
				return nil, fmt.Errorf("unknown column %q in table %s", name, td.Name)
			}
			targetCols[i] = ci
		}
	}

	// Gather raw input rows (from VALUES or INSERT ... SELECT)
	var inputRows [][]types.Value
	execCtx := executor.NewExecCtx(ctx, tx, e, params)

	if stmt.Select != nil {
		pl := planner.New(e.cat)
		plan, err := pl.PlanSelect(stmt.Select)
		if err != nil {
			return nil, err
		}
		_, rows, err := executor.ExecutePlan(execCtx, plan)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if len(r) != len(targetCols) {
				return nil, fmt.Errorf("INSERT column count mismatch: expected %d, got %d", len(targetCols), len(r))
			}
			inputRows = append(inputRows, r)
		}
	} else {
		var pl *planner.Planner
		inputRows = make([][]types.Value, len(stmt.Values))
		for ri, valExprs := range stmt.Values {
			if len(valExprs) != len(targetCols) {
				return nil, fmt.Errorf("INSERT row %d has %d values, expected %d", ri+1, len(valExprs), len(targetCols))
			}
			vals := make([]types.Value, len(valExprs))
			for ci, ve := range valExprs {
				// Fast path for LiteralExpr & ParamExpr (avoids Planner/scope allocation on every INSERT!)
				switch x := ve.(type) {
				case *sql.LiteralExpr:
					vals[ci] = x.Val
				case *sql.ParamExpr:
					if x.Index < 1 || x.Index > len(params) {
						return nil, fmt.Errorf("missing parameter $%d (have %d)", x.Index, len(params))
					}
					vals[ci] = params[x.Index-1]
				default:
					if pl == nil {
						pl = planner.New(e.cat)
					}
					be, err := pl.BindExprForTable(td, td.Name, ve)
					if err != nil {
						return nil, err
					}
					v, err := executor.Eval(be, nil, execCtx)
					if err != nil {
						return nil, err
					}
					vals[ci] = v
				}
			}
			inputRows[ri] = vals
		}
	}

	// Prepare RETURNING expressions if present
	var retCols []string
	var retExprs []planner.BoundExpr
	if len(stmt.Returning) > 0 {
		var err error
		retCols, retExprs, err = e.bindReturning(td, td.Name, stmt.Returning)
		if err != nil {
			return nil, err
		}
	}

	res := &Result{Columns: retCols}
	for _, inVals := range inputRows {
		fullRow := make([]types.Value, len(td.Columns))
		provided := make([]bool, len(td.Columns))
		for i, colIdx := range targetCols {
			fullRow[colIdx] = inVals[i]
			provided[colIdx] = true
		}

		// Fill defaults, auto-increment, and validate types + NOT NULL
		var lastID int64
		for i, col := range td.Columns {
			if !provided[i] || (col.AutoIncrement && fullRow[i].IsNull()) {
				if col.AutoIncrement {
					id := td.AllocRowID()
					fullRow[i] = types.IntValue(id)
					lastID = id
					continue
				}
				if col.HasDefault {
					fullRow[i] = col.DefaultVal
				} else {
					fullRow[i] = types.NullValue()
				}
			}
			cv, err := coerceColVal(fullRow[i], col.Type, col.NotNull)
			if err != nil {
				return nil, fmt.Errorf("column %s: %w", col.Name, err)
			}
			fullRow[i] = cv
			if col.AutoIncrement && cv.Type == types.TypeInt {
				td.BumpRowID(cv.Int)
				lastID = cv.Int
			}
		}

		var implicitRowID int64
		if td.HasImplicitRowID {
			implicitRowID = td.AllocRowID()
			lastID = implicitRowID
		} else if len(td.PKCols) == 1 && td.Columns[td.PKCols[0]].Type == types.TypeInt {
			lastID = fullRow[td.PKCols[0]].Int
		}

		if err := e.insertRowIntoTx(tx, td, fullRow, implicitRowID); err != nil {
			return nil, err
		}
		res.RowsAffected++
		res.LastInsertID = lastID

		if len(retExprs) > 0 {
			rr, err := evalReturning(retExprs, fullRow, execCtx)
			if err != nil {
				return nil, err
			}
			res.Rows = append(res.Rows, rr)
		}
	}
	return res, nil
}

func (e *Engine) execUpdate(ctx context.Context, tx *txn.Tx, stmt *sql.UpdateStmt, params []types.Value) (*Result, error) {
	pl := planner.New(e.cat)
	scanPlan, td, err := pl.PlanTableTarget(stmt.TableName, stmt.Alias, stmt.Where)
	if err != nil {
		return nil, err
	}
	alias := stmt.Alias
	if alias == "" {
		alias = td.Name
	}

	type boundAssign struct {
		colIdx int
		expr   planner.BoundExpr
	}
	assigns := make([]boundAssign, len(stmt.Assignments))
	for i, a := range stmt.Assignments {
		ci := td.ColIndex(a.Column)
		if ci < 0 {
			return nil, fmt.Errorf("unknown column %q in table %s", a.Column, td.Name)
		}
		be, err := pl.BindExprForTable(td, alias, a.Value)
		if err != nil {
			return nil, err
		}
		assigns[i] = boundAssign{colIdx: ci, expr: be}
	}

	var retCols []string
	var retExprs []planner.BoundExpr
	if len(stmt.Returning) > 0 {
		retCols, retExprs, err = e.bindReturning(td, alias, stmt.Returning)
		if err != nil {
			return nil, err
		}
	}

	execCtx := executor.NewExecCtx(ctx, tx, e, params)
	op, err := executor.BuildOperator(scanPlan)
	if err != nil {
		return nil, err
	}
	defer op.Close()

	// Materialize target (PK, oldRow) pairs first to avoid Halloween problem (mutating while scanning!).
	type targetRow struct {
		pk  []byte
		row types.Row
	}
	var targets []targetRow
	for {
		b, err := op.NextBatch(execCtx)
		if err != nil {
			return nil, err
		}
		if b == nil || len(b.Rows) == 0 {
			break
		}
		for i, r := range b.Rows {
			cp := make(types.Row, len(r))
			copy(cp, r)
			pk := append([]byte(nil), b.PKs[i]...)
			targets = append(targets, targetRow{pk: pk, row: cp})
		}
	}

	res := &Result{Columns: retCols}
	for _, tgt := range targets {
		newRow := make(types.Row, len(tgt.row))
		copy(newRow, tgt.row)
		for _, a := range assigns {
			v, err := executor.Eval(a.expr, tgt.row, execCtx)
			if err != nil {
				return nil, err
			}
			col := td.Columns[a.colIdx]
			cv, err := coerceColVal(v, col.Type, col.NotNull)
			if err != nil {
				return nil, fmt.Errorf("column %s: %w", col.Name, err)
			}
			newRow[a.colIdx] = cv
			if col.AutoIncrement && cv.Type == types.TypeInt {
				td.BumpRowID(cv.Int)
			}
		}

		if err := e.updateRowInTx(tx, td, tgt.pk, tgt.row, newRow); err != nil {
			return nil, err
		}
		res.RowsAffected++
		if len(retExprs) > 0 {
			rr, err := evalReturning(retExprs, newRow, execCtx)
			if err != nil {
				return nil, err
			}
			res.Rows = append(res.Rows, rr)
		}
	}
	return res, nil
}

func (e *Engine) execDelete(ctx context.Context, tx *txn.Tx, stmt *sql.DeleteStmt, params []types.Value) (*Result, error) {
	pl := planner.New(e.cat)
	scanPlan, td, err := pl.PlanTableTarget(stmt.TableName, stmt.Alias, stmt.Where)
	if err != nil {
		return nil, err
	}
	alias := stmt.Alias
	if alias == "" {
		alias = td.Name
	}

	var retCols []string
	var retExprs []planner.BoundExpr
	if len(stmt.Returning) > 0 {
		retCols, retExprs, err = e.bindReturning(td, alias, stmt.Returning)
		if err != nil {
			return nil, err
		}
	}

	execCtx := executor.NewExecCtx(ctx, tx, e, params)
	op, err := executor.BuildOperator(scanPlan)
	if err != nil {
		return nil, err
	}
	defer op.Close()

	type targetRow struct {
		pk  []byte
		row types.Row
	}
	var targets []targetRow
	for {
		b, err := op.NextBatch(execCtx)
		if err != nil {
			return nil, err
		}
		if b == nil || len(b.Rows) == 0 {
			break
		}
		for i, r := range b.Rows {
			cp := make(types.Row, len(r))
			copy(cp, r)
			pk := append([]byte(nil), b.PKs[i]...)
			targets = append(targets, targetRow{pk: pk, row: cp})
		}
	}

	res := &Result{Columns: retCols}
	for _, tgt := range targets {
		if err := e.deleteRowInTx(tx, td, tgt.pk, tgt.row); err != nil {
			return nil, err
		}
		res.RowsAffected++
		if len(retExprs) > 0 {
			rr, err := evalReturning(retExprs, tgt.row, execCtx)
			if err != nil {
				return nil, err
			}
			res.Rows = append(res.Rows, rr)
		}
	}
	return res, nil
}

// --- Core MVCC Row Mutation Primitives ---

func (e *Engine) insertRowIntoTx(tx *txn.Tx, td *catalog.TableDef, row []types.Value, implicitRowID int64) error {
	pkKey := td.EncodePK(nil, row, implicitRowID)
	if err := tx.AcquireRowLock(td.ID, pkKey); err != nil {
		return err
	}

	// Check PK uniqueness & Snapshot Isolation conflict!
	if err := e.checkKeyAvailableForInsert(tx, td, pkKey); err != nil {
		return err
	}

	// Check UNIQUE secondary indexes!
	for _, idx := range td.Indexes {
		if idx.Unique {
			if err := e.checkUniqueIndex(tx, idx, row, nil); err != nil {
				return err
			}
		}
	}

	tupleBytes := types.EncodeTuple(nil, row)
	tx.TableBuf(td.ID).Put(pkKey, tupleBytes)

	for _, idx := range td.Indexes {
		prefix, hasNull := idx.EncodeIndexPrefix(nil, row)
		idxKey := append(append([]byte(nil), prefix...), pkKey...)
		if idx.Unique && !hasNull {
			tx.IndexBuf(idx.ID).PutUnique(idxKey, prefix, pkKey)
		} else {
			tx.IndexBuf(idx.ID).Put(idxKey)
		}
	}
	return nil
}

func (e *Engine) updateRowInTx(tx *txn.Tx, td *catalog.TableDef, oldPKKey []byte, oldRow, newRow []types.Value) error {
	if err := tx.AcquireRowLock(td.ID, oldPKKey); err != nil {
		return err
	}

	// First-Committer-Wins Snapshot Isolation conflict check on oldPKKey!
	if err := e.checkWriteConflict(tx, td, oldPKKey); err != nil {
		return err
	}

	var newPKKey []byte
	if td.HasImplicitRowID {
		newPKKey = oldPKKey
	} else {
		newPKKey = td.EncodePK(nil, newRow, 0)
	}

	pkChanged := !bytes.Equal(oldPKKey, newPKKey)
	if pkChanged {
		if err := tx.AcquireRowLock(td.ID, newPKKey); err != nil {
			return err
		}
		if err := e.checkKeyAvailableForInsert(tx, td, newPKKey); err != nil {
			return err
		}
	}

	// Update secondary indexes & check UNIQUE constraints!
	for _, idx := range td.Indexes {
		oldPrefix, oldNull := idx.EncodeIndexPrefix(nil, oldRow)
		oldIdxKey := append(append([]byte(nil), oldPrefix...), oldPKKey...)
		newPrefix, newNull := idx.EncodeIndexPrefix(nil, newRow)
		newIdxKey := append(append([]byte(nil), newPrefix...), newPKKey...)
		if bytes.Equal(oldIdxKey, newIdxKey) {
			continue
		}
		if idx.Unique {
			if err := e.checkUniqueIndex(tx, idx, newRow, oldPKKey); err != nil {
				return err
			}
		}
		ib := tx.IndexBuf(idx.ID)
		if idx.Unique && !oldNull {
			ib.DeleteUnique(oldIdxKey, oldPrefix)
		} else {
			ib.Delete(oldIdxKey)
		}
		if idx.Unique && !newNull {
			ib.PutUnique(newIdxKey, newPrefix, newPKKey)
		} else {
			ib.Put(newIdxKey)
		}
	}

	tb := tx.TableBuf(td.ID)
	if pkChanged {
		tb.Delete(oldPKKey)
	}
	tb.Put(newPKKey, types.EncodeTuple(nil, newRow))
	return nil
}

func (e *Engine) deleteRowInTx(tx *txn.Tx, td *catalog.TableDef, oldPKKey []byte, oldRow []types.Value) error {
	if err := tx.AcquireRowLock(td.ID, oldPKKey); err != nil {
		return err
	}
	if err := e.checkWriteConflict(tx, td, oldPKKey); err != nil {
		return err
	}

	tx.TableBuf(td.ID).Delete(oldPKKey)
	for _, idx := range td.Indexes {
		oldPrefix, oldNull := idx.EncodeIndexPrefix(nil, oldRow)
		oldIdxKey := append(append([]byte(nil), oldPrefix...), oldPKKey...)
		if idx.Unique && !oldNull {
			tx.IndexBuf(idx.ID).DeleteUnique(oldIdxKey, oldPrefix)
		} else {
			tx.IndexBuf(idx.ID).Delete(oldIdxKey)
		}
	}
	return nil
}

func (e *Engine) checkWriteConflict(tx *txn.Tx, td *catalog.TableDef, pkKey []byte) error {
	tree, ok := e.cat.GetTableTree(td.ID)
	if !ok {
		return fmt.Errorf("table tree missing for %s", td.Name)
	}
	_, latestTS, exists, err := e.latestCommittedVersion(tree, pkKey)
	if err != nil {
		return err
	}
	if exists && latestTS > tx.ReadTS {
		return txn.ErrWriteConflict
	}
	return nil
}

func (e *Engine) checkKeyAvailableForInsert(tx *txn.Tx, td *catalog.TableDef, pkKey []byte) error {
	// Check own tx write buffer first
	if tx.TableWrites != nil {
		if tb, ok := tx.TableWrites[td.ID]; ok {
			if op, found := tb.Get(pkKey); found {
				if !op.IsDelete {
					return fmt.Errorf("duplicate primary key violation on table %s", td.Name)
				}
				// Deleted earlier in same tx -> safe to re-insert (still check concurrent commit conflict below)
			}
		}
	}

	tree, ok := e.cat.GetTableTree(td.ID)
	if !ok {
		return fmt.Errorf("table tree missing for %s", td.Name)
	}
	val, latestTS, exists, err := e.latestCommittedVersion(tree, pkKey)
	if err != nil {
		return err
	}
	if exists {
		if latestTS > tx.ReadTS {
			return txn.ErrWriteConflict
		}
		// Only a duplicate if live AND not deleted earlier in our own tx!
		if len(val) > 0 && val[0] == mvccLive {
			deletedInSelf := false
			if tx.TableWrites != nil {
				if tb, ok := tx.TableWrites[td.ID]; ok {
					if op, found := tb.Get(pkKey); found && op.IsDelete {
						deletedInSelf = true
					}
				}
			}
			if !deletedInSelf {
				return fmt.Errorf("duplicate primary key violation on table %s", td.Name)
			}
		}
	}
	return nil
}

func (e *Engine) checkUniqueIndex(tx *txn.Tx, idx *catalog.IndexDef, row []types.Value, ignorePK []byte) error {
	prefix, hasNull := idx.EncodeIndexPrefix(nil, row)
	if hasNull {
		// SQL standard: NULL values do not collide in UNIQUE indexes.
		return nil
	}
	end := types.PrefixEnd(prefix)

	// Check both committed latest state and tx's own index buffer!
	// Scan committed index entries in [prefix, end) at latest visible TS.
	itree, ok := e.cat.GetIndexTree(idx.ID)
	if !ok {
		return nil
	}

	var ib *txn.IndexWriteBuf
	if tx.IndexWrites != nil {
		ib = tx.IndexWrites[idx.ID]
	}

	// 1. O(1) check of tx's own pending unique entries!
	if ib != nil {
		if existingPK, exists := ib.UniqueLookup(prefix); exists {
			if ignorePK == nil || !bytes.Equal(existingPK, ignorePK) {
				return fmt.Errorf("UNIQUE constraint violation on index %s", idx.Name)
			}
		}
	}

	// 2. Fast-path O(log N) single lookup on committed B+Tree!
	firstKey, firstVal, found, err := itree.GetPrefixFirst(prefix)
	if err != nil {
		return err
	}
	if !found {
		return nil // 99.9% of inserts exit right here in 1 B+Tree probe!
	}
	if len(firstKey) >= 8 {
		logical, _ := types.SplitVersionedKey(firstKey)
		if len(firstVal) > 0 && firstVal[0] == mvccLive {
			deletedInSelf := false
			if ib != nil {
				if op, ok := ib.Get(logical); ok && op.IsDelete {
					deletedInSelf = true
				}
			}
			if !deletedInSelf {
				_, pkBytes, err := types.DecodeKey(logical, len(idx.ColIndices), idx.DescFlags)
				if err != nil || ignorePK == nil || !bytes.Equal(pkBytes, ignorePK) {
					return fmt.Errorf("UNIQUE constraint violation on index %s", idx.Name)
				}
			}
		}
	}

	// Fallback full prefix scan ONLY if the first matching committed key was a tombstone, ignorePK, or deleted in self.
	cur := itree.NewCursor(false)
	if err := cur.Seek(prefix); err != nil {
		return err
	}
	var batch []btree.KV
	var lastLogical []byte
	for cur.Valid() {
		batch, err = cur.NextBatch(batch, 16, end, false)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			break
		}
		for _, kv := range batch {
			if len(kv.Key) < 8 {
				continue
			}
			logical, _ := types.SplitVersionedKey(kv.Key)
			if !bytes.HasPrefix(logical, prefix) {
				return nil
			}
			if lastLogical != nil && bytes.Equal(logical, lastLogical) {
				continue
			}
			lastLogical = append(lastLogical[:0], logical...)
			if len(kv.Val) == 0 || kv.Val[0] == mvccTombstone {
				continue
			}
			if ib != nil {
				if op, found := ib.Get(logical); found && op.IsDelete {
					continue
				}
			}
			_, pkBytes, err := types.DecodeKey(logical, len(idx.ColIndices), idx.DescFlags)
			if err == nil && ignorePK != nil && bytes.Equal(pkBytes, ignorePK) {
				continue
			}
			return fmt.Errorf("UNIQUE constraint violation on index %s", idx.Name)
		}
	}
	return nil
}

// --- Helpers ---

func (e *Engine) bindReturning(td *catalog.TableDef, alias string, items []sql.SelectItem) ([]string, []planner.BoundExpr, error) {
	pl := planner.New(e.cat)
	var cols []string
	var exprs []planner.BoundExpr
	for i, it := range items {
		if it.Star {
			for ci, c := range td.Columns {
				cols = append(cols, c.Name)
				exprs = append(exprs, &planner.BoundColRef{Idx: ci, Name: c.Name, Type: c.Type})
			}
			continue
		}
		be, err := pl.BindExprForTable(td, alias, it.Expr)
		if err != nil {
			return nil, nil, err
		}
		exprs = append(exprs, be)
		name := it.Alias
		if name == "" {
			if id, ok := it.Expr.(*sql.IdentExpr); ok {
				name = id.Name
			} else {
				name = fmt.Sprintf("col%d", i+1)
			}
		}
		cols = append(cols, name)
	}
	return cols, exprs, nil
}

func evalReturning(exprs []planner.BoundExpr, row types.Row, ctx *executor.ExecCtx) (types.Row, error) {
	out := make(types.Row, len(exprs))
	for i, e := range exprs {
		v, err := executor.Eval(e, row, ctx)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

func coerceColVal(v types.Value, target types.DataType, notNull bool) (types.Value, error) {
	if v.IsNull() {
		if notNull {
			return types.NullValue(), fmt.Errorf("NOT NULL constraint violation")
		}
		return types.NullValue(), nil
	}
	if v.Type == target {
		return v, nil
	}
	return types.Cast(v, target)
}

func evalStaticExpr(e sql.Expr) (types.Value, error) {
	switch x := e.(type) {
	case *sql.LiteralExpr:
		return x.Val, nil
	case *sql.UnaryExpr:
		v, err := evalStaticExpr(x.Expr)
		if err != nil {
			return types.NullValue(), err
		}
		if x.Op == sql.TokMinus {
			if v.Type == types.TypeInt {
				return types.IntValue(-v.Int), nil
			}
			if v.Type == types.TypeFloat {
				return types.FloatValue(-v.AsFloat()), nil
			}
		}
		return v, nil
	default:
		return types.NullValue(), fmt.Errorf("DEFAULT expression must be a constant literal")
	}
}
