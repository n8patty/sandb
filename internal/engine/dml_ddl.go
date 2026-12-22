package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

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
	CommandTag   string // PostgreSQL completion tag, e.g. "INSERT 0 3"
}

// --- DDL Execution ---

func (e *Engine) execCreateSchema(stmt *sql.CreateSchemaStmt) (*Result, error) {
	defer e.beginDDL()()

	if e.cat.HasSchema(stmt.Name) {
		if stmt.IfNotExists {
			return &Result{Message: "OK"}, nil
		}
		return nil, fmt.Errorf("%w: %s", catalog.ErrSchemaExists, stmt.Name)
	}

	payload, _ := json.Marshal(&ddlWALPayload{Kind: ddlCreateSchema, SchemaName: stmt.Name})
	_, err := e.wal.AppendAndApply(storage.WALRecordDDL, payload, func(lsn uint64) error {
		if err := e.cat.CreateSchema(stmt.Name, stmt.IfNotExists); err != nil {
			return err
		}
		e.txMgr.SetFloorTS(lsn)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &Result{Message: fmt.Sprintf("CREATE SCHEMA %s", stmt.Name)}, nil
}

func (e *Engine) execDropSchema(stmt *sql.DropSchemaStmt) (*Result, error) {
	defer e.beginDDL()()

	existed, err := e.cat.ValidateDropSchema(stmt.Name, stmt.IfExists, stmt.Cascade)
	if err != nil {
		return nil, err
	}
	if !existed {
		return &Result{Message: "OK"}, nil
	}

	payload, _ := json.Marshal(&ddlWALPayload{Kind: ddlDropSchema, SchemaName: stmt.Name, Cascade: stmt.Cascade})
	_, err = e.wal.AppendAndApply(storage.WALRecordDDL, payload, func(lsn uint64) error {
		if err := e.cat.DropSchema(stmt.Name, stmt.IfExists, stmt.Cascade); err != nil {
			return err
		}
		e.txMgr.SetFloorTS(lsn)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &Result{Message: fmt.Sprintf("DROP SCHEMA %s", stmt.Name)}, nil
}

func (e *Engine) execCreateTable(stmt *sql.CreateTableStmt, loc *time.Location) (*Result, error) {
	defer e.beginDDL()()

	schemaName, canonicalName := catalog.NormalizeTableName(stmt.Name)
	if !strings.EqualFold(schemaName, "public") && !e.cat.HasSchema(schemaName) {
		return nil, fmt.Errorf("%w: %s", catalog.ErrSchemaNotFound, schemaName)
	}
	if _, exists := e.cat.GetTable(canonicalName); exists {
		if stmt.IfNotExists {
			return &Result{Message: "OK"}, nil
		}
		return nil, fmt.Errorf("%w: %s", catalog.ErrTableExists, canonicalName)
	}

	td := &catalog.TableDef{
		Name:       canonicalName,
		AutoIncCol: -1,
	}

	colNames := make(map[string]int)
	var pkCols []int
	var uniqueAutoIndexes []*catalog.IndexDef
	var checkConstraints []catalog.CheckConstraint
	type pendingFK struct {
		name string
		spec sql.ForeignKeySpec
	}
	var pendingFKs []pendingFK
	usedConstraintNames := make(map[string]struct{})
	uniqueCheckName := func(base string) string {
		cand := base
		for n := 1; ; n++ {
			lc := strings.ToLower(cand)
			if _, exists := usedConstraintNames[lc]; !exists {
				usedConstraintNames[lc] = struct{}{}
				return cand
			}
			cand = fmt.Sprintf("%s%d", base, n)
		}
	}

	for i, c := range stmt.Columns {
		lc := strings.ToLower(c.Name)
		if _, dup := colNames[lc]; dup {
			return nil, fmt.Errorf("duplicate column name %q", c.Name)
		}
		colNames[lc] = i

		colDef := catalog.ColumnDef{
			Name:            c.Name,
			Type:            c.Type,
			NotNull:         c.NotNull || c.PrimaryKey || c.AutoIncrement,
			PrimaryKey:      c.PrimaryKey,
			AutoIncrement:   c.AutoIncrement,
			GeneratedAlways: c.GeneratedAlways,
			Unique:          c.Unique,
		}
		if c.DefaultExpr != nil {
			if err := applyColumnDefault(&colDef, c.DefaultExpr, loc); err != nil {
				return nil, fmt.Errorf("column %s DEFAULT: %w", c.Name, err)
			}
		}
		if c.PrimaryKey {
			pkCols = append(pkCols, i)
		}
		if c.AutoIncrement {
			if c.Type != types.TypeInt {
				return nil, fmt.Errorf("AUTO_INCREMENT/IDENTITY column %q must be INTEGER", c.Name)
			}
			if td.AutoIncCol >= 0 {
				return nil, fmt.Errorf("table %q can only have one auto-incrementing column", td.Name)
			}
			td.AutoIncCol = i
		}
		td.Columns = append(td.Columns, colDef)

		if c.Unique && !c.PrimaryKey {
			uqName := c.UniqueName
			if uqName == "" {
				uqName = fmt.Sprintf("%s_%s_key", td.Name, c.Name)
			}
			uqName = uniqueCheckName(uqName)
			uniqueAutoIndexes = append(uniqueAutoIndexes, &catalog.IndexDef{
				Name:       uqName,
				TableName:  td.Name,
				Columns:    []string{c.Name},
				ColIndices: []int{i},
				DescFlags:  []bool{false},
				Unique:     true,
			})
		}

		for _, chk := range c.Checks {
			if exprContainsSubquery(chk.Expr) {
				return nil, fmt.Errorf("subqueries are not allowed in CHECK constraints")
			}
			cname := chk.Name
			if cname == "" {
				cname = uniqueCheckName(fmt.Sprintf("%s_%s_check", td.Name, c.Name))
			} else {
				lcName := strings.ToLower(cname)
				if _, dup := usedConstraintNames[lcName]; dup {
					return nil, fmt.Errorf("duplicate constraint name %q", cname)
				}
				usedConstraintNames[lcName] = struct{}{}
			}
			checkConstraints = append(checkConstraints, catalog.CheckConstraint{
				Name:    cname,
				ExprSQL: chk.ExprSQL,
			})
		}

		if c.References != nil {
			fkName := c.References.Name
			if fkName == "" {
				fkName = uniqueCheckName(fmt.Sprintf("%s_%s_fkey", td.Name, c.Name))
			} else {
				lcName := strings.ToLower(fkName)
				if _, dup := usedConstraintNames[lcName]; dup {
					return nil, fmt.Errorf("duplicate constraint name %q", fkName)
				}
				usedConstraintNames[lcName] = struct{}{}
			}
			pendingFKs = append(pendingFKs, pendingFK{name: fkName, spec: *c.References})
		}
	}

	for _, tc := range stmt.Constraints {
		if tc.IsCheck {
			if exprContainsSubquery(tc.Check.Expr) {
				return nil, fmt.Errorf("subqueries are not allowed in CHECK constraints")
			}
			cname := tc.Name
			if cname == "" {
				cname = uniqueCheckName(fmt.Sprintf("%s_check", td.Name))
			} else {
				lcName := strings.ToLower(cname)
				if _, dup := usedConstraintNames[lcName]; dup {
					return nil, fmt.Errorf("duplicate constraint name %q", cname)
				}
				usedConstraintNames[lcName] = struct{}{}
			}
			checkConstraints = append(checkConstraints, catalog.CheckConstraint{
				Name:    cname,
				ExprSQL: tc.Check.ExprSQL,
			})
			continue
		}
		if tc.IsForeignKey {
			fkName := tc.Name
			if fkName == "" {
				fkName = uniqueCheckName(fmt.Sprintf("%s_%s_fkey", td.Name, strings.Join(tc.ForeignKey.Columns, "_")))
			} else {
				lcName := strings.ToLower(fkName)
				if _, dup := usedConstraintNames[lcName]; dup {
					return nil, fmt.Errorf("duplicate constraint name %q", fkName)
				}
				usedConstraintNames[lcName] = struct{}{}
			}
			pendingFKs = append(pendingFKs, pendingFK{name: fkName, spec: tc.ForeignKey})
			continue
		}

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
				return nil, fmt.Errorf("table %q has multiple PRIMARY KEY definitions", td.Name)
			}
			pkCols = idxs
			for _, ci := range pkCols {
				td.Columns[ci].PrimaryKey = true
				td.Columns[ci].NotNull = true
			}
		} else if tc.IsUnique {
			uqName := tc.Name
			if uqName == "" {
				uqName = uniqueCheckName(fmt.Sprintf("%s_%s_key", td.Name, strings.Join(tc.Columns, "_")))
			} else {
				lcName := strings.ToLower(uqName)
				if _, dup := usedConstraintNames[lcName]; dup {
					return nil, fmt.Errorf("duplicate constraint name %q", uqName)
				}
				usedConstraintNames[lcName] = struct{}{}
			}
			uniqueAutoIndexes = append(uniqueAutoIndexes, &catalog.IndexDef{
				Name:       uqName,
				TableName:  td.Name,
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
	}
	td.Indexes = uniqueAutoIndexes
	td.Checks = checkConstraints

	// Initialize runtime colMap so CHECK & self-referencing FOREIGN KEY validation can inspect td.
	if len(td.Checks) > 0 || len(pendingFKs) > 0 {
		td.InitRuntime()
	}

	// Validate all CHECK expressions against table columns before persisting table!
	if len(td.Checks) > 0 {
		pl := planner.New(e.cat)
		for _, chk := range td.Checks {
			astExpr, err := sql.ParseExpr(chk.ExprSQL)
			if err != nil {
				return nil, fmt.Errorf("invalid CHECK constraint %q: %w", chk.Name, err)
			}
			if _, err := pl.BindExprForTable(td, td.Name, astExpr); err != nil {
				return nil, fmt.Errorf("invalid CHECK constraint %q: %w", chk.Name, err)
			}
		}
	}

	// Validate and resolve all FOREIGN KEY constraints (including self-referencing FKs)!
	if len(pendingFKs) > 0 {
		fkDefs := make([]catalog.ForeignKeyDef, 0, len(pendingFKs))
		for _, pfk := range pendingFKs {
			fkDef, err := e.buildAndValidateFK(td, pfk.spec, pfk.name)
			if err != nil {
				return nil, err
			}
			fkDefs = append(fkDefs, fkDef)
		}
		td.ForeignKeys = fkDefs
	}

	// Create in catalog first to obtain deterministic IDs, then WAL-log durably!
	created, err := e.cat.CreateTable(td, 0)
	if err != nil {
		return nil, err
	}

	payload, _ := json.Marshal(&ddlWALPayload{Kind: ddlCreateTable, Table: created})
	if _, err := e.wal.AppendAndApply(storage.WALRecordDDL, payload, func(lsn uint64) error {
		e.txMgr.SetFloorTS(lsn)
		return nil
	}); err != nil {
		_, _ = e.cat.DropTable(created.Name, false)
		return nil, err
	}
	return &Result{Message: fmt.Sprintf("CREATE TABLE %s", created.Name)}, nil
}

func (e *Engine) execDropTable(stmt *sql.DropTableStmt) (*Result, error) {
	defer e.beginDDL()()

	if _, ok := e.cat.GetTable(stmt.Name); !ok {
		if stmt.IfExists {
			return &Result{Message: "OK"}, nil
		}
		return nil, fmt.Errorf("%w: %s", catalog.ErrTableNotFound, stmt.Name)
	}
	if err := e.cat.ValidateDropTable(stmt.Name, stmt.Cascade); err != nil {
		return nil, err
	}

	payload, _ := json.Marshal(&ddlWALPayload{Kind: ddlDropTable, TableName: stmt.Name, Cascade: stmt.Cascade})
	_, err := e.wal.AppendAndApply(storage.WALRecordDDL, payload, func(lsn uint64) error {
		_, err := e.cat.DropTable(stmt.Name, stmt.Cascade)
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
	defer e.beginDDL()()
	return e.execCreateIndexLocked(stmt)
}

func (e *Engine) execCreateIndexLocked(stmt *sql.CreateIndexStmt) (*Result, error) {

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
	colIndices := make([]int, len(stmt.Columns))
	for i, c := range stmt.Columns {
		ci := td.ColIndex(c.Name)
		if ci < 0 {
			return nil, fmt.Errorf("%w: %s on table %s", catalog.ErrColumnNotFound, c.Name, td.Name)
		}
		cols[i] = c.Name
		descs[i] = c.Desc
		colIndices[i] = ci
	}
	idxDef := &catalog.IndexDef{
		Name:       stmt.Name,
		TableName:  td.Name,
		Columns:    cols,
		ColIndices: colIndices,
		DescFlags:  descs,
		Unique:     stmt.Unique,
	}
	if err := e.validateIndexBackfill(td, idxDef); err != nil {
		return nil, err
	}
	idxDef.MarkBuilding()

	created, itree, err := e.cat.CreateIndex(idxDef, 0)
	if err != nil {
		return nil, err
	}

	payload, _ := json.Marshal(&ddlWALPayload{Kind: ddlCreateIndex, Index: created})
	_, err = e.wal.AppendAndApply(storage.WALRecordDDL, payload, func(lsn uint64) error {
		if err := e.backfillIndex(td, created, itree, lsn); err != nil {
			return err
		}
		created.SetValidFrom(lsn)
		e.txMgr.SetFloorTS(lsn)
		return nil
	})
	if err != nil {
		_ = e.cat.DropIndex(created.Name)
		return nil, err
	}
	return &Result{Message: fmt.Sprintf("CREATE INDEX %s", created.Name)}, nil
}

// validateIndexBackfill checks that every existing row can be indexed (key length, uniqueness)
// before CREATE INDEX is logged.
func (e *Engine) validateIndexBackfill(td *catalog.TableDef, idx *catalog.IndexDef) error {
	allCols := make([]int, len(td.Columns))
	for i := range allCols {
		allCols[i] = i
	}
	iter, err := e.ScanTable(nil, td, nil, nil, false, false, allCols, true)
	if err != nil {
		return err
	}
	defer iter.Close()

	seenUniq := make(map[string]struct{})
	var entries []executor.ScanEntry
	var keyBuf []byte
	for {
		entries, err = iter.NextBatch(entries, 256)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			break
		}
		for _, ent := range entries {
			prefix, hasNull := idx.EncodeIndexPrefix(keyBuf[:0], ent.Row)
			if len(prefix)+len(ent.PK) > txn.MaxLogicalKeyLen {
				return fmt.Errorf("cannot create index %s: %w (maximum is %d bytes)", idx.Name, txn.ErrKeyTooLong, txn.MaxLogicalKeyLen)
			}
			if idx.Unique && !hasNull {
				ps := string(prefix)
				if _, dup := seenUniq[ps]; dup {
					return fmt.Errorf("UNIQUE index %s violation during backfill", idx.Name)
				}
				seenUniq[ps] = struct{}{}
			}
		}
	}
	return nil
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
	defer e.beginDDL()()

	if _, ok := e.cat.GetIndex(stmt.Name); !ok {
		if stmt.IfExists {
			return &Result{Message: "OK"}, nil
		}
		return nil, fmt.Errorf("%w: %s", catalog.ErrIndexNotFound, stmt.Name)
	}
	if err := e.cat.ValidateDropIndex(stmt.Name); err != nil {
		return nil, err
	}
	payload, _ := json.Marshal(&ddlWALPayload{Kind: ddlDropIndex, IndexName: stmt.Name})
	_, err := e.wal.AppendAndApply(storage.WALRecordDDL, payload, func(lsn uint64) error {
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

func (e *Engine) execAlterTable(sess *Session, stmt *sql.AlterTableStmt, loc *time.Location) (*Result, error) {
	defer e.beginDDL()()

	switch stmt.Action {
	case sql.AlterAddColumn:
		td, ok := e.cat.GetTable(stmt.TableName)
		if !ok {
			return nil, fmt.Errorf("%w: %s", catalog.ErrTableNotFound, stmt.TableName)
		}
		c := stmt.NewColumn
		if c.AutoIncrement || c.PrimaryKey {
			return nil, fmt.Errorf("ALTER TABLE ADD COLUMN does not support PRIMARY KEY or auto-incrementing columns")
		}
		colDef := catalog.ColumnDef{
			Name:    c.Name,
			Type:    c.Type,
			NotNull: c.NotNull,
		}
		if c.DefaultExpr != nil {
			if err := applyColumnDefault(&colDef, c.DefaultExpr, loc); err != nil {
				return nil, err
			}
		}

		if colDef.DefaultExprSQL != "" {
			missing, err := coerceColVal(evalColumnDefault(colDef, loc), colDef.Type, colDef.NotNull, loc)
			if err != nil {
				return nil, err
			}
			colDef.MissingVal = &missing
		}
		if colDef.NotNull && (!colDef.HasDefault || (colDef.DefaultExprSQL == "" && colDef.DefaultVal.IsNull())) {
			populated, err := e.tableHasRows(td)
			if err != nil {
				return nil, err
			}
			if populated {
				return nil, fmt.Errorf("column %q of table %q contains NULL values: NOT NULL requires a DEFAULT on a non-empty table", c.Name, td.Name)
			}
		}

		// Build probe TableDef with the new column for CHECK & FOREIGN KEY validation
		var probeTD *catalog.TableDef
		if len(c.Checks) > 0 || c.References != nil {
			probeTD = &catalog.TableDef{
				Name:             td.Name,
				Columns:          append(append([]catalog.ColumnDef(nil), td.Columns...), colDef),
				PKCols:           td.PKCols,
				HasImplicitRowID: td.HasImplicitRowID,
				Indexes:          td.Indexes,
			}
			probeTD.InitRuntime()
		}

		// Build & validate any inline CHECK constraints on the added column!
		var newChecks []catalog.CheckConstraint
		if len(c.Checks) > 0 {
			pl := planner.New(e.cat)
			for i, chk := range c.Checks {
				if exprContainsSubquery(chk.Expr) {
					return nil, fmt.Errorf("subqueries are not allowed in CHECK constraints")
				}
				cname := chk.Name
				if cname == "" {
					if i == 0 {
						cname = fmt.Sprintf("%s_%s_check", td.Name, c.Name)
					} else {
						cname = fmt.Sprintf("%s_%s_check%d", td.Name, c.Name, i)
					}
				}
				astExpr, err := sql.ParseExpr(chk.ExprSQL)
				if err != nil {
					return nil, fmt.Errorf("invalid CHECK constraint %q: %w", cname, err)
				}
				bound, err := pl.BindExprForTable(probeTD, probeTD.Name, astExpr)
				if err != nil {
					return nil, fmt.Errorf("invalid CHECK constraint %q: %w", cname, err)
				}
				if err := e.validateCheckAgainstExistingRows(td, probeTD, cname, bound, loc); err != nil {
					return nil, err
				}
				newChecks = append(newChecks, catalog.CheckConstraint{Name: cname, ExprSQL: chk.ExprSQL})
			}
		}

		// Build & validate any inline FOREIGN KEY constraint on the added column!
		var newFKs []catalog.ForeignKeyDef
		if c.References != nil {
			fkName := c.References.Name
			if fkName == "" {
				fkName = fmt.Sprintf("%s_%s_fkey", td.Name, c.Name)
			}
			fkDef, err := e.buildAndValidateFK(probeTD, *c.References, fkName)
			if err != nil {
				return nil, err
			}
			if err := e.validateFKAgainstExistingRows(td, probeTD, fkDef, loc); err != nil {
				return nil, err
			}
			newFKs = append(newFKs, fkDef)
		}

		// Validate catalog preconditions & inline UNIQUE viability BEFORE writing ddlAddColumn to WAL!
		if err := e.cat.ValidateAddColumn(stmt.TableName, colDef, newChecks, newFKs); err != nil {
			return nil, err
		}
		var uqName string
		if c.Unique {
			uqName = c.UniqueName
			if uqName == "" {
				uqName = fmt.Sprintf("%s_%s_key", td.Name, c.Name)
			}
			if _, exists := e.cat.GetIndex(uqName); exists {
				return nil, fmt.Errorf("%w: %s", catalog.ErrIndexExists, uqName)
			}
			if colDef.HasDefault && !colDef.DefaultVal.IsNull() {
				// All existing rows share the same non-NULL default value -> UNIQUE fails if >= 2 rows exist!
				iter, err := e.ScanTable(nil, td, nil, nil, false, false, nil, false)
				if err != nil {
					return nil, err
				}
				rows, err := iter.NextBatch(nil, 2)
				_ = iter.Close()
				if err != nil {
					return nil, err
				}
				if len(rows) >= 2 {
					return nil, fmt.Errorf("UNIQUE index %s violation during backfill", uqName)
				}
			}
		}

		payload, _ := json.Marshal(&ddlWALPayload{
			Kind:        ddlAddColumn,
			TableName:   stmt.TableName,
			Column:      &colDef,
			Checks:      newChecks,
			ForeignKeys: newFKs,
		})
		_, err := e.wal.AppendAndApply(storage.WALRecordDDL, payload, func(lsn uint64) error {
			if err := e.cat.AddColumn(stmt.TableName, colDef, newChecks, newFKs); err != nil {
				return err
			}
			if colDef.NotNull || len(newChecks) > 0 || len(newFKs) > 0 {
				e.invalidatePendingWrites(td.ID, lsn)
			}
			e.txMgr.SetFloorTS(lsn)
			return nil
		})
		if err != nil {
			return nil, err
		}
		if c.Unique {
			if _, err := e.execCreateIndexLocked(&sql.CreateIndexStmt{
				Name:      uqName,
				TableName: td.Name,
				Unique:    true,
				Columns:   []sql.IndexColumnSpec{{Name: c.Name}},
			}); err != nil {
				return nil, err
			}
		}
		return &Result{Message: "ALTER TABLE"}, nil

	case sql.AlterDropColumn:
		td, dropIdx, exists, err := e.cat.ValidateDropColumn(stmt.TableName, stmt.ColumnName, stmt.IfExists, stmt.Cascade)
		if err != nil {
			return nil, err
		}
		if !exists {
			return &Result{Message: "ALTER TABLE"}, nil
		}
		if sess.hasPendingWrites(td.ID) {
			return nil, fmt.Errorf("cannot DROP COLUMN %q on table %q while uncommitted writes exist in current transaction", stmt.ColumnName, td.Name)
		}

		// Collect CHECK constraints on this table that reference the dropped column (PostgreSQL auto-drops them).
		var dropCheckNames []string
		for _, chk := range td.Checks {
			if astExpr, perr := sql.ParseExpr(chk.ExprSQL); perr == nil {
				if exprReferencesColumn(astExpr, td.Columns[dropIdx].Name) {
					dropCheckNames = append(dropCheckNames, chk.Name)
				}
			}
		}

		colName := td.Columns[dropIdx].Name
		payload, _ := json.Marshal(&ddlWALPayload{
			Kind:           ddlDropColumn,
			TableName:      td.Name,
			ColumnName:     colName,
			Cascade:        stmt.Cascade,
			DropCheckNames: dropCheckNames,
		})
		_, err = e.wal.AppendAndApply(storage.WALRecordDDL, payload, func(lsn uint64) error {
			e.invalidatePendingWrites(td.ID, lsn)
			defer e.beginLayoutChange()()
			if err := e.rewriteTableDropColumn(td, dropIdx); err != nil {
				return err
			}
			if _, err := e.cat.DropColumn(td.Name, colName, stmt.IfExists, stmt.Cascade, dropCheckNames); err != nil {
				return err
			}
			e.txMgr.SetFloorTS(lsn)
			return nil
		})
		if err != nil {
			return nil, err
		}
		return &Result{Message: "ALTER TABLE"}, nil

	case sql.AlterAddConstraint:
		td, ok := e.cat.GetTable(stmt.TableName)
		if !ok {
			return nil, fmt.Errorf("%w: %s", catalog.ErrTableNotFound, stmt.TableName)
		}
		tc := stmt.Constraint
		if (tc.IsCheck || tc.IsForeignKey) && sess.hasPendingWrites(td.ID) {
			return nil, fmt.Errorf("cannot ADD CONSTRAINT on table %q while uncommitted writes exist in current transaction", td.Name)
		}
		if tc.IsCheck {
			if exprContainsSubquery(tc.Check.Expr) {
				return nil, fmt.Errorf("subqueries are not allowed in CHECK constraints")
			}
			cname := tc.Name
			if cname == "" {
				cname = fmt.Sprintf("%s_check_%d", td.Name, len(td.Checks)+1)
			}
			astExpr, err := sql.ParseExpr(tc.Check.ExprSQL)
			if err != nil {
				return nil, fmt.Errorf("invalid CHECK constraint %q: %w", cname, err)
			}
			bound, err := planner.New(e.cat).BindExprForTable(td, td.Name, astExpr)
			if err != nil {
				return nil, fmt.Errorf("invalid CHECK constraint %q: %w", cname, err)
			}
			// PostgreSQL semantics: verify all existing rows satisfy the new CHECK constraint!
			if err := e.validateCheckAgainstExistingRows(td, td, cname, bound, loc); err != nil {
				return nil, err
			}
			chk := catalog.CheckConstraint{Name: cname, ExprSQL: tc.Check.ExprSQL}
			if err := e.cat.ValidateAddConstraintName(td.Name, cname); err != nil {
				return nil, err
			}
			payload, _ := json.Marshal(&ddlWALPayload{Kind: ddlAddCheck, TableName: td.Name, Check: &chk})
			_, err = e.wal.AppendAndApply(storage.WALRecordDDL, payload, func(lsn uint64) error {
				if err := e.cat.AddCheckConstraint(td.Name, chk); err != nil {
					return err
				}
				e.invalidatePendingWrites(td.ID, lsn)
				e.txMgr.SetFloorTS(lsn)
				return nil
			})
			if err != nil {
				return nil, err
			}
			return &Result{Message: "ALTER TABLE"}, nil
		}
		if tc.IsForeignKey {
			fkName := tc.Name
			if fkName == "" {
				fkName = fmt.Sprintf("%s_%s_fkey", td.Name, strings.Join(tc.ForeignKey.Columns, "_"))
			}
			fkDef, err := e.buildAndValidateFK(td, tc.ForeignKey, fkName)
			if err != nil {
				return nil, err
			}
			// Verify all existing rows satisfy the new FOREIGN KEY constraint!
			if err := e.validateFKAgainstExistingRows(td, td, fkDef, loc); err != nil {
				return nil, err
			}
			if err := e.cat.ValidateAddConstraintName(td.Name, fkDef.Name); err != nil {
				return nil, err
			}
			payload, _ := json.Marshal(&ddlWALPayload{Kind: ddlAddForeignKey, TableName: td.Name, ForeignKey: &fkDef})
			_, err = e.wal.AppendAndApply(storage.WALRecordDDL, payload, func(lsn uint64) error {
				if err := e.cat.AddForeignKey(td.Name, fkDef); err != nil {
					return err
				}
				e.invalidatePendingWrites(td.ID, lsn)
				e.txMgr.SetFloorTS(lsn)
				return nil
			})
			if err != nil {
				return nil, err
			}
			return &Result{Message: "ALTER TABLE"}, nil
		}
		if tc.IsUnique {
			uqName := tc.Name
			if uqName == "" {
				uqName = fmt.Sprintf("%s_%s_key", td.Name, strings.Join(tc.Columns, "_"))
			}
			cols := make([]sql.IndexColumnSpec, len(tc.Columns))
			for i, cn := range tc.Columns {
				cols[i] = sql.IndexColumnSpec{Name: cn}
			}
			if _, err := e.execCreateIndexLocked(&sql.CreateIndexStmt{
				Name:      uqName,
				TableName: td.Name,
				Unique:    true,
				Columns:   cols,
			}); err != nil {
				return nil, err
			}
			return &Result{Message: "ALTER TABLE"}, nil
		}
		return nil, fmt.Errorf("ALTER TABLE ADD CONSTRAINT supports CHECK, UNIQUE, and FOREIGN KEY")

	case sql.AlterDropConstraint:
		exists, err := e.cat.ValidateDropConstraint(stmt.TableName, stmt.ConstraintName, stmt.IfExists)
		if err != nil {
			return nil, err
		}
		if !exists {
			return &Result{Message: "ALTER TABLE"}, nil
		}
		payload, _ := json.Marshal(&ddlWALPayload{
			Kind:           ddlDropConstraint,
			TableName:      stmt.TableName,
			ConstraintName: stmt.ConstraintName,
			IfExists:       stmt.IfExists,
		})
		_, err = e.wal.AppendAndApply(storage.WALRecordDDL, payload, func(lsn uint64) error {
			if err := e.cat.DropConstraint(stmt.TableName, stmt.ConstraintName, stmt.IfExists); err != nil {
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
		if err := e.cat.ValidateRenameTable(stmt.TableName, stmt.NewName); err != nil {
			return nil, err
		}
		payload, _ := json.Marshal(&ddlWALPayload{Kind: ddlRenameTable, TableName: stmt.TableName, NewName: stmt.NewName})
		_, err := e.wal.AppendAndApply(storage.WALRecordDDL, payload, func(lsn uint64) error {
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

func (e *Engine) execInsert(ctx context.Context, tx *txn.Tx, stmt *sql.InsertStmt, params []types.Value, loc *time.Location) (*Result, error) {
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
	var isDefaultMask [][]bool
	execCtx := executor.NewExecCtx(ctx, tx, e, params)
	execCtx.Location = loc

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
		isDefaultMask = make([][]bool, len(stmt.Values))
		for ri, valExprs := range stmt.Values {
			if len(valExprs) != len(targetCols) {
				return nil, fmt.Errorf("INSERT row %d has %d values, expected %d", ri+1, len(valExprs), len(targetCols))
			}
			vals := make([]types.Value, len(valExprs))
			var defRow []bool
			for ci, ve := range valExprs {
				// Fast path for LiteralExpr, ParamExpr & DefaultValueExpr
				switch x := ve.(type) {
				case *sql.DefaultValueExpr:
					if defRow == nil {
						defRow = make([]bool, len(valExprs))
					}
					defRow[ci] = true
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
			isDefaultMask[ri] = defRow
		}
	}

	// Prepare ON CONFLICT targets & bindings if present
	alias := stmt.Alias
	if alias == "" {
		alias = td.Name
	}
	type boundUpsertAssign struct {
		colIdx    int
		expr      planner.BoundExpr
		isDefault bool
	}
	var ocMatchPK bool
	var ocMatchIndexes []*catalog.IndexDef
	var ocAssigns []boundUpsertAssign
	var ocWhere planner.BoundExpr
	var allCols []int

	if stmt.OnConflict != nil {
		oc := stmt.OnConflict
		allCols = make([]int, len(td.Columns))
		for i := range allCols {
			allCols[i] = i
		}
		if len(oc.TargetColumns) == 0 {
			ocMatchPK = !td.HasImplicitRowID
			for _, idx := range td.Indexes {
				if idx.Unique {
					ocMatchIndexes = append(ocMatchIndexes, idx)
				}
			}
		} else {
			targetSet := make(map[int]struct{}, len(oc.TargetColumns))
			for _, cname := range oc.TargetColumns {
				ci := td.ColIndex(cname)
				if ci < 0 {
					return nil, fmt.Errorf("unknown column %q in ON CONFLICT target of table %s", cname, td.Name)
				}
				targetSet[ci] = struct{}{}
			}
			if !td.HasImplicitRowID && colIndexSetEquals(td.PKCols, targetSet) {
				ocMatchPK = true
			}
			for _, idx := range td.Indexes {
				if idx.Unique && colIndexSetEquals(idx.ColIndices, targetSet) {
					ocMatchIndexes = append(ocMatchIndexes, idx)
				}
			}
			if !ocMatchPK && len(ocMatchIndexes) == 0 {
				return nil, fmt.Errorf("there is no unique or exclusion constraint matching the ON CONFLICT specification")
			}
		}

		if oc.Action == sql.OnConflictDoUpdate {
			pl := planner.New(e.cat)
			ocAssigns = make([]boundUpsertAssign, len(oc.Assignments))
			for i, a := range oc.Assignments {
				ci := td.ColIndex(a.Column)
				if ci < 0 {
					return nil, fmt.Errorf("unknown column %q in table %s", a.Column, td.Name)
				}
				if _, isDef := a.Value.(*sql.DefaultValueExpr); isDef {
					ocAssigns[i] = boundUpsertAssign{colIdx: ci, isDefault: true}
					continue
				}
				if td.Columns[ci].GeneratedAlways {
					return nil, fmt.Errorf("cannot update column %q (GENERATED ALWAYS AS IDENTITY)", td.Columns[ci].Name)
				}
				be, err := pl.BindExprForUpsert(td, alias, a.Value)
				if err != nil {
					return nil, err
				}
				ocAssigns[i] = boundUpsertAssign{colIdx: ci, expr: be}
			}
			if oc.Where != nil {
				var err error
				ocWhere, err = pl.BindExprForUpsert(td, alias, oc.Where)
				if err != nil {
					return nil, err
				}
			}
		}
	}

	// Prepare RETURNING expressions if present
	var retCols []string
	var retExprs []planner.BoundExpr
	if len(stmt.Returning) > 0 {
		var err error
		retCols, retExprs, err = e.bindReturning(td, alias, stmt.Returning)
		if err != nil {
			return nil, err
		}
	}

	res := &Result{Columns: retCols}
	var insertedRows []types.Row
	var upsertFKPairs []fkUpdatePair
	for ri, inVals := range inputRows {
		fullRow := make([]types.Value, len(td.Columns))
		provided := make([]bool, len(td.Columns))
		var defRow []bool
		if ri < len(isDefaultMask) {
			defRow = isDefaultMask[ri]
		}
		for i, colIdx := range targetCols {
			if defRow != nil && defRow[i] {
				continue
			}
			fullRow[colIdx] = inVals[i]
			provided[colIdx] = true
		}

		// Fill defaults, auto-increment/identity, and validate types + NOT NULL
		var lastID int64
		for i, col := range td.Columns {
			if col.GeneratedAlways && provided[i] {
				return nil, fmt.Errorf("cannot insert a non-DEFAULT value into column %q (GENERATED ALWAYS AS IDENTITY)", col.Name)
			}
			if !provided[i] || (col.AutoIncrement && fullRow[i].IsNull()) {
				if col.AutoIncrement {
					id := td.AllocRowID()
					fullRow[i] = types.IntValue(id)
					lastID = id
					continue
				}
				fullRow[i] = evalColumnDefault(col, loc)
			}
			cv, err := coerceColVal(fullRow[i], col.Type, col.NotNull, loc)
			if err != nil {
				return nil, fmt.Errorf("column %s: %w", col.Name, err)
			}
			fullRow[i] = cv
			if col.AutoIncrement && cv.Type == types.TypeInt {
				td.BumpRowID(cv.Int)
				lastID = cv.Int
			}
		}

		// Check ON CONFLICT and apply upsert/insert (with bounded per-row retry on committed races in READ COMMITTED).
		const maxUpsertRowRetries = 32
		for rowAttempt := 0; ; rowAttempt++ {
			if stmt.OnConflict != nil {
				conflictPK, conflictIdx, conflicted, newerThanReadTS, err := e.findConflictRow(tx, td, fullRow, ocMatchPK, ocMatchIndexes, allCols)
				if err != nil {
					return nil, err
				}
				if conflicted {
					if stmt.OnConflict.Action == sql.OnConflictDoNothing {
						break
					}
					// ON CONFLICT DO UPDATE SET ... [WHERE ...]
					// Acquire the row lock BEFORE evaluating expressions and re-verify the latest version!
					if err := tx.AcquireRowLock(td.ID, conflictPK); err != nil {
						return nil, err
					}
					existingRow, live, latestNewer, err := e.getLatestRowByPK(tx, td, conflictPK, allCols)
					if err != nil {
						return nil, err
					}
					stillMatches := live
					if stillMatches && conflictIdx != nil {
						exPrefix, exNull := conflictIdx.EncodeIndexPrefix(nil, existingRow)
						prPrefix, prNull := conflictIdx.EncodeIndexPrefix(nil, fullRow)
						stillMatches = !exNull && !prNull && bytes.Equal(exPrefix, prPrefix)
					}
					if !stillMatches {
						// Row was concurrently deleted or its conflicting UNIQUE key was changed before we locked it.
						if tx.Isolation == txn.IsolationReadCommitted {
							if rowAttempt < maxUpsertRowRetries {
								continue
							}
							return nil, txn.ErrWriteConflict
						}
						return nil, fmt.Errorf("%w: concurrent modification on table %s", txn.ErrSerializationFailure, td.Name)
					}
					if (newerThanReadTS || latestNewer) && tx.Isolation != txn.IsolationReadCommitted {
						return nil, fmt.Errorf("%w: concurrent update on table %s", txn.ErrSerializationFailure, td.Name)
					}

					upsertRow := make(types.Row, 2*len(td.Columns))
					copy(upsertRow, existingRow)
					copy(upsertRow[len(td.Columns):], fullRow)

					if ocWhere != nil {
						ok, err := executor.EvalBool(ocWhere, upsertRow, execCtx)
						if err != nil {
							return nil, err
						}
						if !ok {
							break
						}
					}

					newRow := make(types.Row, len(existingRow))
					copy(newRow, existingRow)
					for _, a := range ocAssigns {
						col := td.Columns[a.colIdx]
						var v types.Value
						if a.isDefault {
							if col.AutoIncrement {
								v = types.IntValue(td.AllocRowID())
							} else {
								v = evalColumnDefault(col, loc)
							}
						} else {
							var err error
							v, err = executor.Eval(a.expr, upsertRow, execCtx)
							if err != nil {
								return nil, err
							}
						}
						cv, err := coerceColVal(v, col.Type, col.NotNull, loc)
						if err != nil {
							return nil, fmt.Errorf("column %s: %w", col.Name, err)
						}
						newRow[a.colIdx] = cv
						if col.AutoIncrement && cv.Type == types.TypeInt {
							td.BumpRowID(cv.Int)
						}
					}

					if len(td.Checks) > 0 {
						if err := e.validateChecks(tx, td, newRow, loc); err != nil {
							return nil, err
						}
					}
					if tx.Isolation != txn.IsolationReadCommitted {
						if err := e.checkWriteConflict(tx, td, conflictPK); err != nil {
							return nil, fmt.Errorf("%w: %v", txn.ErrSerializationFailure, err)
						}
					}

					newPK := conflictPK
					if !td.HasImplicitRowID {
						newPK = td.EncodePK(nil, newRow, 0)
					}
					tb := tx.TableBuf(td.ID)
					if !bytes.Equal(conflictPK, newPK) {
						tb.Delete(conflictPK)
						if err := tx.AcquireRowLock(td.ID, newPK); err != nil {
							return nil, err
						}
						if err := e.checkKeyAvailableForInsert(tx, td, newPK); err != nil {
							return nil, err
						}
					}
					for _, idx := range td.Indexes {
						oldPrefix, oldNull := idx.EncodeIndexPrefix(nil, existingRow)
						oldIdxKey := append(append([]byte(nil), oldPrefix...), conflictPK...)
						newPrefix, newNull := idx.EncodeIndexPrefix(nil, newRow)
						newIdxKey := append(append([]byte(nil), newPrefix...), newPK...)
						if bytes.Equal(oldIdxKey, newIdxKey) {
							continue
						}
						ib := tx.IndexBuf(idx.ID)
						if idx.Unique && !oldNull {
							ib.DeleteUnique(oldIdxKey, oldPrefix)
						} else {
							ib.Delete(oldIdxKey)
						}
						if idx.Unique {
							if !newNull {
								if err := tx.AcquireUniqueLock(idx.ID, newPrefix); err != nil {
									return nil, err
								}
							}
							if err := e.checkUniqueIndex(tx, idx, newRow, conflictPK); err != nil {
								return nil, err
							}
						}
						if idx.Unique && !newNull {
							ib.PutUnique(newIdxKey, newPrefix, newPK)
						} else {
							ib.Put(newIdxKey)
						}
					}
					tb.Put(newPK, types.EncodeTuple(nil, newRow))
					upsertFKPairs = append(upsertFKPairs, fkUpdatePair{oldRow: existingRow, newRow: newRow})
					if len(td.ForeignKeys) > 0 {
						insertedRows = append(insertedRows, newRow)
					}
					res.RowsAffected++
					if len(retExprs) > 0 {
						rr, err := evalReturning(retExprs, newRow, execCtx)
						if err != nil {
							return nil, err
						}
						res.Rows = append(res.Rows, rr)
					}
					break
				}
			}

			// Enforce PostgreSQL-style CHECK constraints (TRUE or NULL passes; FALSE fails)
			if len(td.Checks) > 0 {
				if err := e.validateChecks(tx, td, fullRow, loc); err != nil {
					return nil, err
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
				if errors.Is(err, txn.ErrWriteConflict) || errors.Is(err, txn.ErrLockTimeout) {
					return nil, err
				}
				// If a concurrent transaction committed our ON CONFLICT key between findConflictRow
				// and insertRowIntoTx, handle DO NOTHING or re-probe in READ COMMITTED.
				if stmt.OnConflict != nil {
					_, _, nowConflicted, _, probeErr := e.findConflictRow(tx, td, fullRow, ocMatchPK, ocMatchIndexes, allCols)
					if probeErr == nil && nowConflicted {
						if stmt.OnConflict.Action == sql.OnConflictDoNothing {
							break
						}
						if tx.Isolation == txn.IsolationReadCommitted {
							if rowAttempt < maxUpsertRowRetries {
								continue
							}
							return nil, txn.ErrWriteConflict
						}
						return nil, fmt.Errorf("%w: concurrent insert conflict on table %s", txn.ErrSerializationFailure, td.Name)
					}
					// The conflicting row vanished: another transaction is deleting or renaming it, and
					// its commit reaches the table before the index. Give it time to finish.
					var dup *duplicateKeyError
					if probeErr == nil && tx.Isolation == txn.IsolationReadCommitted && errors.As(err, &dup) {
						isTarget := ocMatchPK
						if dup.index != nil {
							isTarget = slices.Contains(ocMatchIndexes, dup.index)
						}
						if isTarget && rowAttempt < maxUpsertRowRetries {
							time.Sleep(time.Duration(rowAttempt) * 50 * time.Microsecond)
							continue
						}
					}
				}
				return nil, err
			}
			if len(td.ForeignKeys) > 0 {
				insertedRows = append(insertedRows, fullRow)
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
			break
		}
	}

	// Enforce incoming referential actions (ON UPDATE) for any ON CONFLICT DO UPDATE rows
	if len(upsertFKPairs) > 0 {
		if err := e.enforceReferencingFKsOnUpdateBatch(tx, td, upsertFKPairs, loc, 0); err != nil {
			return nil, err
		}
	}
	// Enforce FOREIGN KEY constraints across all rows inserted/updated by this statement
	// (deferred to end of statement so multi-row self-referencing INSERTs work regardless of order).
	for _, fullRow := range insertedRows {
		if err := e.checkForeignKeysOnRow(tx, td, fullRow, loc); err != nil {
			return nil, err
		}
	}
	if len(res.Rows) > 0 {
		stampRowsTimezone(res.Rows, loc)
	}
	return res, nil
}

func colIndexSetEquals(cols []int, target map[int]struct{}) bool {
	if len(cols) != len(target) {
		return false
	}
	for _, c := range cols {
		if _, ok := target[c]; !ok {
			return false
		}
	}
	return true
}

// getLatestRowByPK reads the latest live version of pkLogicalKey (checking tx's own write buffer
// first, then the absolute newest committed version in the B+Tree regardless of ReadTS).
func (e *Engine) getLatestRowByPK(tx *txn.Tx, td *catalog.TableDef, pkLogicalKey []byte, allCols []int) (types.Row, bool, bool, error) {
	if tx != nil && tx.TableWrites != nil {
		if tb, ok := tx.TableWrites[td.ID]; ok {
			if op, found := tb.Get(pkLogicalKey); found {
				if op.IsDelete {
					return nil, false, false, nil
				}
				row, err := decodeRow(op.TupleBytes, td, allCols)
				return row, true, false, err
			}
		}
	}
	tree, ok := e.cat.GetTableTree(td.ID)
	if !ok {
		return nil, false, false, fmt.Errorf("%w: table %s", errRelationDropped, td.Name)
	}
	val, latestTS, exists, err := e.latestCommittedVersion(tree, pkLogicalKey)
	if err != nil || !exists || len(val) == 0 || val[0] == mvccTombstone {
		return nil, false, false, err
	}
	row, err := decodeRow(val[1:], td, allCols)
	if err != nil {
		return nil, false, false, err
	}
	newer := tx != nil && latestTS > tx.ReadTS
	return row, true, newer, nil
}

func (e *Engine) findConflictRow(tx *txn.Tx, td *catalog.TableDef, proposed types.Row, matchPK bool, matchIndexes []*catalog.IndexDef, allCols []int) ([]byte, *catalog.IndexDef, bool, bool, error) {
	if matchPK {
		pkBytes := td.EncodePK(nil, proposed, 0)
		_, live, newer, err := e.getLatestRowByPK(tx, td, pkBytes, allCols)
		if err != nil {
			return nil, nil, false, false, err
		}
		if live {
			return pkBytes, nil, true, newer, nil
		}
	}
	for _, idx := range matchIndexes {
		conflictPK, found, err := e.findUniqueIndexConflictPK(tx, idx, proposed, nil)
		if err != nil {
			return nil, nil, false, false, err
		}
		if !found {
			continue
		}
		_, live, newer, err := e.getLatestRowByPK(tx, td, conflictPK, allCols)
		if err != nil {
			return nil, nil, false, false, err
		}
		if live {
			return conflictPK, idx, true, newer, nil
		}
	}
	return nil, nil, false, false, nil
}

func (e *Engine) execUpdate(ctx context.Context, tx *txn.Tx, stmt *sql.UpdateStmt, params []types.Value, loc *time.Location) (*Result, error) {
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
		colIdx    int
		expr      planner.BoundExpr
		isDefault bool
	}
	assigns := make([]boundAssign, len(stmt.Assignments))
	for i, a := range stmt.Assignments {
		ci := td.ColIndex(a.Column)
		if ci < 0 {
			return nil, fmt.Errorf("unknown column %q in table %s", a.Column, td.Name)
		}
		if _, isDef := a.Value.(*sql.DefaultValueExpr); isDef {
			assigns[i] = boundAssign{colIdx: ci, isDefault: true}
			continue
		}
		if td.Columns[ci].GeneratedAlways {
			return nil, fmt.Errorf("cannot update column %q (GENERATED ALWAYS AS IDENTITY)", td.Columns[ci].Name)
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
	execCtx.Location = loc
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

	type updatedPair struct {
		oldPK  []byte
		newPK  []byte
		oldRow types.Row
		newRow types.Row
	}
	updatedPairs := make([]updatedPair, 0, len(targets))

	// Phase 1: Compute all new rows, validate NOT NULL & CHECKs, acquire row locks & check MVCC conflicts,
	// and release old PKs / old changed secondary index entries first so statement-level PK shifts
	// (e.g. UPDATE t SET id = id + 1) and UNIQUE value swaps succeed atomically!
	for _, tgt := range targets {
		newRow := make(types.Row, len(tgt.row))
		copy(newRow, tgt.row)
		for _, a := range assigns {
			col := td.Columns[a.colIdx]
			var v types.Value
			if a.isDefault {
				if col.AutoIncrement {
					v = types.IntValue(td.AllocRowID())
				} else {
					v = evalColumnDefault(col, loc)
				}
			} else {
				var err error
				v, err = executor.Eval(a.expr, tgt.row, execCtx)
				if err != nil {
					return nil, err
				}
			}
			cv, err := coerceColVal(v, col.Type, col.NotNull, loc)
			if err != nil {
				return nil, fmt.Errorf("column %s: %w", col.Name, err)
			}
			newRow[a.colIdx] = cv
			if col.AutoIncrement && cv.Type == types.TypeInt {
				td.BumpRowID(cv.Int)
			}
		}

		// Enforce PostgreSQL-style CHECK constraints on updated row
		if len(td.Checks) > 0 {
			if err := e.validateChecks(tx, td, newRow, loc); err != nil {
				return nil, err
			}
		}

		if err := tx.AcquireRowLock(td.ID, tgt.pk); err != nil {
			return nil, err
		}
		if err := e.checkWriteConflict(tx, td, tgt.pk); err != nil {
			return nil, err
		}

		newPK := tgt.pk
		if !td.HasImplicitRowID {
			newPK = td.EncodePK(nil, newRow, 0)
		}
		updatedPairs = append(updatedPairs, updatedPair{
			oldPK:  tgt.pk,
			newPK:  newPK,
			oldRow: tgt.row,
			newRow: newRow,
		})
	}

	tb := tx.TableBuf(td.ID)
	for _, pair := range updatedPairs {
		pkChanged := !bytes.Equal(pair.oldPK, pair.newPK)
		if pkChanged {
			tb.Delete(pair.oldPK)
		}
		for _, idx := range td.Indexes {
			oldPrefix, oldNull := idx.EncodeIndexPrefix(nil, pair.oldRow)
			oldIdxKey := append(append([]byte(nil), oldPrefix...), pair.oldPK...)
			newPrefix, _ := idx.EncodeIndexPrefix(nil, pair.newRow)
			newIdxKey := append(append([]byte(nil), newPrefix...), pair.newPK...)
			if bytes.Equal(oldIdxKey, newIdxKey) {
				continue
			}
			ib := tx.IndexBuf(idx.ID)
			if idx.Unique && !oldNull {
				ib.DeleteUnique(oldIdxKey, oldPrefix)
			} else {
				ib.Delete(oldIdxKey)
			}
		}
	}

	// Phase 2: Validate PK availability & UNIQUE constraints and write all new rows + new index entries.
	res := &Result{Columns: retCols}
	for _, pair := range updatedPairs {
		if !bytes.Equal(pair.oldPK, pair.newPK) {
			if err := tx.AcquireRowLock(td.ID, pair.newPK); err != nil {
				return nil, err
			}
			if err := e.checkKeyAvailableForInsert(tx, td, pair.newPK); err != nil {
				return nil, err
			}
		}
		for _, idx := range td.Indexes {
			oldPrefix, _ := idx.EncodeIndexPrefix(nil, pair.oldRow)
			oldIdxKey := append(append([]byte(nil), oldPrefix...), pair.oldPK...)
			newPrefix, newNull := idx.EncodeIndexPrefix(nil, pair.newRow)
			newIdxKey := append(append([]byte(nil), newPrefix...), pair.newPK...)
			if bytes.Equal(oldIdxKey, newIdxKey) {
				continue
			}
			if idx.Unique {
				if !newNull {
					if err := tx.AcquireUniqueLock(idx.ID, newPrefix); err != nil {
						return nil, err
					}
				}
				if err := e.checkUniqueIndex(tx, idx, pair.newRow, nil); err != nil {
					return nil, err
				}
			}
			ib := tx.IndexBuf(idx.ID)
			if idx.Unique && !newNull {
				ib.PutUnique(newIdxKey, newPrefix, pair.newPK)
			} else {
				ib.Put(newIdxKey)
			}
		}
		tb.Put(pair.newPK, types.EncodeTuple(nil, pair.newRow))
		res.RowsAffected++
		if len(retExprs) > 0 {
			rr, err := evalReturning(retExprs, pair.newRow, execCtx)
			if err != nil {
				return nil, err
			}
			res.Rows = append(res.Rows, rr)
		}
	}

	// 1. Enforce incoming referential actions (ON UPDATE) as a single atomic batch across all
	//    updated parent rows so multi-row key shifts (e.g. UPDATE parent SET id = id + 1)
	//    cascade accurately without re-matching already-cascaded children or false UNIQUE collisions!
	if len(updatedPairs) > 0 {
		fkPairs := make([]fkUpdatePair, len(updatedPairs))
		for i, pair := range updatedPairs {
			fkPairs[i] = fkUpdatePair{oldRow: pair.oldRow, newRow: pair.newRow}
		}
		if err := e.enforceReferencingFKsOnUpdateBatch(tx, td, fkPairs, loc, 0); err != nil {
			return nil, err
		}
	}
	// 2. Enforce outgoing FOREIGN KEYs on the latest live version of each updated row.
	if len(td.ForeignKeys) > 0 {
		allCols := make([]int, len(td.Columns))
		for i := range allCols {
			allCols[i] = i
		}
		for _, pair := range updatedPairs {
			curRow, live, err := e.GetRowByPK(tx, td, pair.newPK, allCols)
			if err != nil {
				return nil, err
			}
			if !live {
				continue
			}
			if err := e.checkForeignKeysOnRow(tx, td, curRow, loc); err != nil {
				return nil, err
			}
		}
	}
	if len(res.Rows) > 0 {
		stampRowsTimezone(res.Rows, loc)
	}
	return res, nil
}

func (e *Engine) execDelete(ctx context.Context, tx *txn.Tx, stmt *sql.DeleteStmt, params []types.Value, loc *time.Location) (*Result, error) {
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
	execCtx.Location = loc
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
	// Enforce referential actions (RESTRICT/NO ACTION/CASCADE/SET NULL/SET DEFAULT)
	// after all target rows in this DELETE statement have been removed.
	for _, tgt := range targets {
		if err := e.enforceReferencingFKsOnDelete(tx, td, tgt.row, loc, 0); err != nil {
			return nil, err
		}
	}
	if len(res.Rows) > 0 {
		stampRowsTimezone(res.Rows, loc)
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

	// Lock & check UNIQUE secondary indexes!
	for _, idx := range td.Indexes {
		if idx.Unique {
			prefix, hasNull := idx.EncodeIndexPrefix(nil, row)
			if !hasNull {
				if err := tx.AcquireUniqueLock(idx.ID, prefix); err != nil {
					return err
				}
			}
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
			if !newNull {
				if err := tx.AcquireUniqueLock(idx.ID, newPrefix); err != nil {
					return err
				}
			}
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
		return fmt.Errorf("%w: table %s", errRelationDropped, td.Name)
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

// duplicateKeyError reports a primary key (index == nil) or UNIQUE index violation.
type duplicateKeyError struct {
	index *catalog.IndexDef
	msg   string
}

func (e *duplicateKeyError) Error() string { return e.msg }

func (e *Engine) checkKeyAvailableForInsert(tx *txn.Tx, td *catalog.TableDef, pkKey []byte) error {
	// Check own tx write buffer first
	if tx.TableWrites != nil {
		if tb, ok := tx.TableWrites[td.ID]; ok {
			if op, found := tb.Get(pkKey); found {
				if !op.IsDelete {
					return &duplicateKeyError{msg: "duplicate primary key violation on table " + td.Name}
				}
				// Deleted earlier in same tx -> safe to re-insert (still check concurrent commit conflict below)
			}
		}
	}

	tree, ok := e.cat.GetTableTree(td.ID)
	if !ok {
		return fmt.Errorf("%w: table %s", errRelationDropped, td.Name)
	}
	val, latestTS, exists, err := e.latestCommittedVersion(tree, pkKey)
	if err != nil {
		return err
	}
	if exists {
		if latestTS > tx.ReadTS && tx.Isolation != txn.IsolationReadCommitted {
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
				return &duplicateKeyError{msg: "duplicate primary key violation on table " + td.Name}
			}
		}
	}
	return nil
}

func (e *Engine) checkUniqueIndex(tx *txn.Tx, idx *catalog.IndexDef, row []types.Value, ignorePK []byte) error {
	_, found, err := e.findUniqueIndexConflictPK(tx, idx, row, ignorePK)
	if err != nil {
		return err
	}
	if found {
		return &duplicateKeyError{index: idx, msg: "UNIQUE constraint violation on index " + idx.Name}
	}
	return nil
}

func (e *Engine) findUniqueIndexConflictPK(tx *txn.Tx, idx *catalog.IndexDef, row []types.Value, ignorePK []byte) ([]byte, bool, error) {
	prefix, hasNull := idx.EncodeIndexPrefix(nil, row)
	if hasNull {
		// SQL standard: NULL values do not collide in UNIQUE indexes.
		return nil, false, nil
	}
	end := types.PrefixEnd(prefix)

	// Check both committed latest state and tx's own index buffer!
	itree, ok := e.cat.GetIndexTree(idx.ID)
	if !ok {
		return nil, false, nil
	}

	var ib *txn.IndexWriteBuf
	if tx.IndexWrites != nil {
		ib = tx.IndexWrites[idx.ID]
	}

	// 1. O(1) check of tx's own pending unique entries!
	if ib != nil {
		if existingPK, exists := ib.UniqueLookup(prefix); exists {
			if ignorePK == nil || !bytes.Equal(existingPK, ignorePK) {
				return append([]byte(nil), existingPK...), true, nil
			}
		}
	}

	// 2. Fast-path O(log N) single lookup on committed B+Tree!
	firstKey, firstVal, found, err := itree.GetPrefixFirst(prefix)
	if err != nil {
		return nil, false, err
	}
	if !found {
		return nil, false, nil // 99.9% of inserts exit right here in 1 B+Tree probe!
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
					return append([]byte(nil), pkBytes...), true, nil
				}
			}
		}
	}

	// Fallback full prefix scan ONLY if the first matching committed key was a tombstone, ignorePK, or deleted in self.
	cur := itree.NewCursor(false)
	if err := cur.Seek(prefix); err != nil {
		return nil, false, err
	}
	var batch []btree.KV
	var lastLogical []byte
	for cur.Valid() {
		batch, err = cur.NextBatch(batch, 16, end, false)
		if err != nil {
			return nil, false, err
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
				return nil, false, nil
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
			return append([]byte(nil), pkBytes...), true, nil
		}
	}
	return nil, false, nil
}

// --- Helpers ---

func (e *Engine) bindReturning(td *catalog.TableDef, alias string, items []sql.SelectItem) ([]string, []planner.BoundExpr, error) {
	pl := planner.New(e.cat)
	var cols []string
	var exprs []planner.BoundExpr
	for i, it := range items {
		if it.Star {
			if it.StarTable != "" {
				lStar := strings.ToLower(it.StarTable)
				lAlias := strings.ToLower(alias)
				matched := lStar == lAlias
				if !matched && alias == td.Name {
					lName := strings.ToLower(td.Name)
					if strings.HasPrefix(lStar, "public.") {
						matched = lName == lStar[len("public."):]
					} else if !strings.Contains(lStar, ".") {
						if dot := strings.IndexByte(lName, '.'); dot >= 0 && lName[dot+1:] == lStar {
							matched = true
						}
					}
				}
				if !matched {
					return nil, nil, fmt.Errorf("unknown table alias %q in %s.*", it.StarTable, it.StarTable)
				}
			}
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

func coerceColVal(v types.Value, target types.DataType, notNull bool, loc *time.Location) (types.Value, error) {
	if v.IsNull() {
		if notNull {
			return types.NullValue(), fmt.Errorf("NOT NULL constraint violation")
		}
		return types.NullValue(), nil
	}
	if v.Type == target {
		return v, nil
	}
	return types.CastInZone(v, target, loc)
}

func applyColumnDefault(colDef *catalog.ColumnDef, expr sql.Expr, loc *time.Location) error {
	if call, ok := expr.(*sql.CallExpr); ok && len(call.Args) == 0 && (call.Name == "CURRENT_TIMESTAMP" || call.Name == "NOW") {
		if colDef.Type != types.TypeTimestamp && colDef.Type != types.TypeTimestamptz && colDef.Type != types.TypeText {
			return fmt.Errorf("%s cannot be used as DEFAULT for column of type %s", call.Name, colDef.Type)
		}
		colDef.HasDefault = true
		colDef.DefaultExprSQL = "CURRENT_TIMESTAMP"
		return nil
	}
	val, err := evalStaticExpr(expr, loc)
	if err != nil {
		return err
	}
	val, err = coerceColVal(val, colDef.Type, colDef.NotNull, loc)
	if err != nil {
		return err
	}
	colDef.HasDefault = true
	colDef.DefaultVal = val
	return nil
}

func evalStaticExpr(e sql.Expr, loc *time.Location) (types.Value, error) {
	switch x := e.(type) {
	case *sql.LiteralExpr:
		return x.Val, nil
	case *sql.UnaryExpr:
		v, err := evalStaticExpr(x.Expr, loc)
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
	case *sql.CastExpr:
		v, err := evalStaticExpr(x.Expr, loc)
		if err != nil {
			return types.NullValue(), err
		}
		return types.CastInZone(v, x.Target, loc)
	case *sql.AtTimeZoneExpr:
		v, err := evalStaticExpr(x.Expr, loc)
		if err != nil {
			return types.NullValue(), err
		}
		zv, err := evalStaticExpr(x.Zone, loc)
		if err != nil {
			return types.NullValue(), err
		}
		if v.IsNull() || zv.IsNull() {
			return types.NullValue(), nil
		}
		return types.ApplyAtTimeZone(v, zv.String(), loc)
	default:
		return types.NullValue(), fmt.Errorf("DEFAULT expression must be a constant literal or CURRENT_TIMESTAMP")
	}
}

// --- Compiled PostgreSQL-style CHECK Constraint Evaluation ---

func (e *Engine) getCompiledChecks(td *catalog.TableDef) ([]compiledCheck, error) {
	if len(td.Checks) == 0 {
		return nil, nil
	}
	ver := e.cat.SchemaVersion()
	e.checkCacheMu.RLock()
	cached, ok := e.checkCache[td.ID]
	e.checkCacheMu.RUnlock()
	if ok && cached.schemaVer == ver {
		return cached.checks, nil
	}

	pl := planner.New(e.cat)
	compiled := make([]compiledCheck, len(td.Checks))
	for i, chk := range td.Checks {
		astExpr, err := sql.ParseExpr(chk.ExprSQL)
		if err != nil {
			return nil, fmt.Errorf("compile CHECK %q: %w", chk.Name, err)
		}
		be, err := pl.BindExprForTable(td, td.Name, astExpr)
		if err != nil {
			return nil, fmt.Errorf("bind CHECK %q: %w", chk.Name, err)
		}
		compiled[i] = compiledCheck{name: chk.Name, expr: be}
	}

	e.checkCacheMu.Lock()
	e.checkCache[td.ID] = cachedChecks{schemaVer: ver, checks: compiled}
	e.checkCacheMu.Unlock()
	return compiled, nil
}

// validateChecks enforces PostgreSQL CHECK semantics:
// TRUE or NULL (UNKNOWN) passes; explicit FALSE fails.
// Passing tx ensures CHECK expressions calling query-backed custom SQL functions
// observe the active transaction's MVCC snapshot, uncommitted writes, and SERIALIZABLE read-set.
func (e *Engine) validateChecks(tx *txn.Tx, td *catalog.TableDef, row types.Row, loc *time.Location) error {
	checks, err := e.getCompiledChecks(td)
	if err != nil {
		return err
	}
	if len(checks) == 0 {
		return nil
	}
	evalCtx := executor.NewExecCtx(context.Background(), tx, e, nil)
	evalCtx.Location = loc
	for _, cc := range checks {
		if err := evalSingleCheck(td.Name, cc.name, cc.expr, row, evalCtx); err != nil {
			return err
		}
	}
	return nil
}

func evalSingleCheck(tableName, checkName string, expr planner.BoundExpr, row types.Row, ctx *executor.ExecCtx) error {
	val, err := executor.Eval(expr, row, ctx)
	if err != nil {
		return fmt.Errorf("CHECK constraint %q on table %s failed: %w", checkName, tableName, err)
	}
	if val.IsNull() {
		// PostgreSQL / SQL standard: CHECK passes on UNKNOWN (NULL)
		return nil
	}
	switch val.Type {
	case types.TypeBool:
		if !val.AsBool() {
			return fmt.Errorf("new row for relation %q violates CHECK constraint %q", tableName, checkName)
		}
	case types.TypeInt:
		if val.Int == 0 {
			return fmt.Errorf("new row for relation %q violates CHECK constraint %q", tableName, checkName)
		}
	default:
		return fmt.Errorf("CHECK constraint %q on table %s must evaluate to boolean, got %s", checkName, tableName, val.Type)
	}
	return nil
}

func (e *Engine) validateCheckAgainstExistingRows(scanTD, evalTD *catalog.TableDef, checkName string, bound planner.BoundExpr, loc *time.Location) error {
	allCols := make([]int, len(evalTD.Columns))
	for i := range allCols {
		allCols[i] = i
	}
	// Scan using evalTD (supports newly added column with default value when called from ALTER ADD COLUMN)
	tree, ok := e.cat.GetTableTree(scanTD.ID)
	if !ok {
		return nil
	}
	_ = tree

	tx := e.BeginTx(true)
	defer e.txMgr.Finish(tx, true)

	scanCols := make([]int, len(scanTD.Columns))
	for i := range scanCols {
		scanCols[i] = i
	}
	it, err := e.ScanTable(tx, scanTD, nil, nil, false, false, scanCols, false)
	if err != nil {
		return err
	}
	defer it.Close()

	evalCtx := executor.NewExecCtx(context.Background(), tx, e, nil)
	evalCtx.Location = loc
	var entries []executor.ScanEntry
	for {
		entries, err = it.NextBatch(entries, 256)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			break
		}
		for _, ent := range entries {
			row := ent.Row
			if len(evalTD.Columns) > len(scanTD.Columns) {
				ext := make(types.Row, len(evalTD.Columns))
				copy(ext, row)
				for i := len(scanTD.Columns); i < len(evalTD.Columns); i++ {
					ext[i] = evalColumnDefault(evalTD.Columns[i], loc)
				}
				row = ext
			}
			if err := evalSingleCheck(evalTD.Name, checkName, bound, row, evalCtx); err != nil {
				return fmt.Errorf("existing row violates new CHECK constraint %q: %w", checkName, err)
			}
		}
	}
	return nil
}

func exprContainsSubquery(e sql.Expr) bool {
	if e == nil {
		return false
	}
	switch x := e.(type) {
	case *sql.SubqueryExpr, *sql.ExistsExpr:
		return true
	case *sql.InExpr:
		if x.Subquery != nil || exprContainsSubquery(x.Expr) {
			return true
		}
		for _, item := range x.List {
			if exprContainsSubquery(item) {
				return true
			}
		}
	case *sql.UnaryExpr:
		return exprContainsSubquery(x.Expr)
	case *sql.BinaryExpr:
		return exprContainsSubquery(x.Left) || exprContainsSubquery(x.Right)
	case *sql.IsNullExpr:
		return exprContainsSubquery(x.Expr)
	case *sql.IsDistinctExpr:
		return exprContainsSubquery(x.Left) || exprContainsSubquery(x.Right)
	case *sql.RowExpr:
		for _, el := range x.Elems {
			if exprContainsSubquery(el) {
				return true
			}
		}
	case *sql.BetweenExpr:
		return exprContainsSubquery(x.Expr) || exprContainsSubquery(x.Low) || exprContainsSubquery(x.High)
	case *sql.LikeExpr:
		return exprContainsSubquery(x.Expr) || exprContainsSubquery(x.Pattern)
	case *sql.CastExpr:
		return exprContainsSubquery(x.Expr)
	case *sql.AtTimeZoneExpr:
		return exprContainsSubquery(x.Expr) || exprContainsSubquery(x.Zone)
	case *sql.ExtractExpr:
		return exprContainsSubquery(x.Expr)
	case *sql.CaseExpr:
		if exprContainsSubquery(x.Operand) || exprContainsSubquery(x.Else) {
			return true
		}
		for _, w := range x.Whens {
			if exprContainsSubquery(w.When) || exprContainsSubquery(w.Then) {
				return true
			}
		}
	case *sql.CallExpr:
		for _, a := range x.Args {
			if exprContainsSubquery(a) {
				return true
			}
		}
	}
	return false
}

// rewriteTableDropColumn physically removes column dropIdx from every live MVCC tuple
// stored in td's clustered primary B+Tree, preserving tombstones and MVCC timestamps.
func (e *Engine) rewriteTableDropColumn(td *catalog.TableDef, dropIdx int) error {
	tree, ok := e.cat.GetTableTree(td.ID)
	if !ok {
		return nil
	}
	oldColTypes := td.ColTypes()
	oldDefaults := td.Defaults()
	oldN := len(oldColTypes)
	if dropIdx < 0 || dropIdx >= oldN {
		return nil
	}

	cur := tree.NewCursor(false)
	if err := cur.SeekFirst(); err != nil {
		return err
	}

	type rewriteKV struct {
		key []byte
		val []byte
	}
	var updates []rewriteKV
	var batch []btree.KV
	var decodeBuf []types.Value
	newRow := make([]types.Value, oldN-1)

	for cur.Valid() {
		var err error
		batch, err = cur.NextBatch(batch, 256, nil, false)
		if err != nil {
			return err
		}
		for _, kv := range batch {
			if len(kv.Val) <= 1 || kv.Val[0] != mvccLive {
				continue // Preserve tombstones unchanged
			}
			decodeBuf, err = types.DecodeTuple(kv.Val[1:], oldColTypes, oldDefaults, decodeBuf[:0])
			if err != nil {
				return fmt.Errorf("rewrite table %s dropping column %d: %w", td.Name, dropIdx, err)
			}
			dst := 0
			for i := 0; i < oldN; i++ {
				if i == dropIdx {
					continue
				}
				newRow[dst] = decodeBuf[i]
				dst++
			}
			enc := types.EncodeTuple(nil, newRow)
			updates = append(updates, rewriteKV{
				key: append([]byte(nil), kv.Key...),
				val: encodeLiveVal(enc),
			})
		}
	}

	for _, u := range updates {
		if err := tree.Put(u.key, u.val); err != nil {
			return err
		}
	}
	return nil
}

func exprReferencesColumn(e sql.Expr, colName string) bool {
	if e == nil {
		return false
	}
	switch x := e.(type) {
	case *sql.IdentExpr:
		return strings.EqualFold(x.Name, colName)
	case *sql.UnaryExpr:
		return exprReferencesColumn(x.Expr, colName)
	case *sql.BinaryExpr:
		return exprReferencesColumn(x.Left, colName) || exprReferencesColumn(x.Right, colName)
	case *sql.IsNullExpr:
		return exprReferencesColumn(x.Expr, colName)
	case *sql.IsDistinctExpr:
		return exprReferencesColumn(x.Left, colName) || exprReferencesColumn(x.Right, colName)
	case *sql.RowExpr:
		for _, el := range x.Elems {
			if exprReferencesColumn(el, colName) {
				return true
			}
		}
	case *sql.BetweenExpr:
		return exprReferencesColumn(x.Expr, colName) || exprReferencesColumn(x.Low, colName) || exprReferencesColumn(x.High, colName)
	case *sql.InExpr:
		if exprReferencesColumn(x.Expr, colName) {
			return true
		}
		for _, item := range x.List {
			if exprReferencesColumn(item, colName) {
				return true
			}
		}
	case *sql.LikeExpr:
		return exprReferencesColumn(x.Expr, colName) || exprReferencesColumn(x.Pattern, colName)
	case *sql.CastExpr:
		return exprReferencesColumn(x.Expr, colName)
	case *sql.AtTimeZoneExpr:
		return exprReferencesColumn(x.Expr, colName) || exprReferencesColumn(x.Zone, colName)
	case *sql.ExtractExpr:
		return exprReferencesColumn(x.Expr, colName)
	case *sql.CaseExpr:
		if exprReferencesColumn(x.Operand, colName) || exprReferencesColumn(x.Else, colName) {
			return true
		}
		for _, w := range x.Whens {
			if exprReferencesColumn(w.When, colName) || exprReferencesColumn(w.Then, colName) {
				return true
			}
		}
	case *sql.CallExpr:
		for _, a := range x.Args {
			if exprReferencesColumn(a, colName) {
				return true
			}
		}
	}
	return false
}
