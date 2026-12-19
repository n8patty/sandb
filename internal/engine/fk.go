package engine

import (
	"bytes"
	"fmt"
	"strings"
	"time"

	"sandb/internal/catalog"
	"sandb/internal/executor"
	"sandb/internal/sql"
	"sandb/internal/txn"
	"sandb/internal/types"
)

const maxFKCascadeDepth = 32

func sqlFKActionToCatalog(a sql.FKAction) catalog.FKAction {
	switch a {
	case sql.FKActionNoAction:
		return catalog.FKNoAction
	case sql.FKActionRestrict:
		return catalog.FKRestrict
	case sql.FKActionCascade:
		return catalog.FKCascade
	case sql.FKActionSetNull:
		return catalog.FKSetNull
	case sql.FKActionSetDefault:
		return catalog.FKSetDefault
	default:
		return catalog.FKNoAction
	}
}

func typesCompatibleForFK(a, b types.DataType) bool {
	if a == b {
		return true
	}
	if (a == types.TypeInt && b == types.TypeFloat) || (a == types.TypeFloat && b == types.TypeInt) {
		return true
	}
	if (a == types.TypeTimestamp && b == types.TypeTimestamptz) || (a == types.TypeTimestamptz && b == types.TypeTimestamp) {
		return true
	}
	return false
}

func sameColSet(a, b []int) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	for _, x := range a {
		found := false
		for _, y := range b {
			if x == y {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func tableHasUniqueKey(td *catalog.TableDef, refColIndices []int) bool {
	if !td.HasImplicitRowID && sameColSet(td.PKCols, refColIndices) {
		return true
	}
	for _, idx := range td.Indexes {
		if idx.Unique && sameColSet(idx.ColIndices, refColIndices) {
			return true
		}
	}
	return false
}

// buildAndValidateFK resolves column indices, verifies referenced table & unique key exist,
// checks type compatibility, and produces a catalog.ForeignKeyDef ready for persistence.
func (e *Engine) buildAndValidateFK(childTD *catalog.TableDef, spec sql.ForeignKeySpec, name string) (catalog.ForeignKeyDef, error) {
	if len(spec.Columns) == 0 {
		return catalog.ForeignKeyDef{}, fmt.Errorf("FOREIGN KEY must specify at least one column")
	}

	childCols := make([]string, len(spec.Columns))
	childIdxs := make([]int, len(spec.Columns))
	seenChild := make(map[int]struct{}, len(spec.Columns))
	for i, cn := range spec.Columns {
		ci := childTD.ColIndex(cn)
		if ci < 0 {
			return catalog.ForeignKeyDef{}, fmt.Errorf("FOREIGN KEY references unknown column %q in table %q", cn, childTD.Name)
		}
		if _, dup := seenChild[ci]; dup {
			return catalog.ForeignKeyDef{}, fmt.Errorf("duplicate column %q in FOREIGN KEY constraint", cn)
		}
		seenChild[ci] = struct{}{}
		childCols[i] = childTD.Columns[ci].Name
		childIdxs[i] = ci
	}

	var refTD *catalog.TableDef
	if catalog.TableKey(spec.RefTable) == catalog.TableKey(childTD.Name) {
		refTD = childTD
	} else {
		var ok bool
		refTD, ok = e.cat.GetTable(spec.RefTable)
		if !ok {
			return catalog.ForeignKeyDef{}, fmt.Errorf("FOREIGN KEY references unknown table %q", spec.RefTable)
		}
	}

	var refCols []string
	var refIdxs []int
	if len(spec.RefColumns) == 0 {
		if refTD.HasImplicitRowID || len(refTD.PKCols) == 0 {
			return catalog.ForeignKeyDef{}, fmt.Errorf("referenced table %q has no PRIMARY KEY for FOREIGN KEY without column list", refTD.Name)
		}
		refIdxs = append([]int(nil), refTD.PKCols...)
		refCols = make([]string, len(refIdxs))
		for i, ci := range refIdxs {
			refCols[i] = refTD.Columns[ci].Name
		}
	} else {
		refCols = make([]string, len(spec.RefColumns))
		refIdxs = make([]int, len(spec.RefColumns))
		seenRef := make(map[int]struct{}, len(spec.RefColumns))
		for i, rn := range spec.RefColumns {
			ci := refTD.ColIndex(rn)
			if ci < 0 {
				return catalog.ForeignKeyDef{}, fmt.Errorf("FOREIGN KEY references unknown column %q in table %q", rn, refTD.Name)
			}
			if _, dup := seenRef[ci]; dup {
				return catalog.ForeignKeyDef{}, fmt.Errorf("duplicate referenced column %q in FOREIGN KEY constraint", rn)
			}
			seenRef[ci] = struct{}{}
			refCols[i] = refTD.Columns[ci].Name
			refIdxs[i] = ci
		}
	}

	if len(childIdxs) != len(refIdxs) {
		return catalog.ForeignKeyDef{}, fmt.Errorf("FOREIGN KEY column count (%d) does not match referenced column count (%d)", len(childIdxs), len(refIdxs))
	}

	if !tableHasUniqueKey(refTD, refIdxs) {
		return catalog.ForeignKeyDef{}, fmt.Errorf("there is no unique constraint matching given keys for referenced table %q", refTD.Name)
	}

	for i := range childIdxs {
		ct := childTD.Columns[childIdxs[i]].Type
		rt := refTD.Columns[refIdxs[i]].Type
		if !typesCompatibleForFK(ct, rt) {
			return catalog.ForeignKeyDef{}, fmt.Errorf("FOREIGN KEY columns %s.%s (%s) and %s.%s (%s) have incompatible types",
				childTD.Name, childCols[i], ct, refTD.Name, refCols[i], rt)
		}
	}

	return catalog.ForeignKeyDef{
		Name:          name,
		Columns:       childCols,
		ColIndices:    childIdxs,
		RefTable:      refTD.Name,
		RefColumns:    refCols,
		RefColIndices: refIdxs,
		OnDelete:      sqlFKActionToCatalog(spec.OnDelete),
		OnUpdate:      sqlFKActionToCatalog(spec.OnUpdate),
	}, nil
}

// checkForeignKeysOnRow validates all outgoing FOREIGN KEY constraints on td for row.
func (e *Engine) checkForeignKeysOnRow(tx *txn.Tx, td *catalog.TableDef, row types.Row, loc *time.Location) error {
	for _, fk := range td.ForeignKeys {
		if err := e.checkSingleForeignKey(tx, td, fk, row, loc); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) checkSingleForeignKey(tx *txn.Tx, childTD *catalog.TableDef, fk catalog.ForeignKeyDef, row types.Row, loc *time.Location) error {
	fkVals := make([]types.Value, len(fk.ColIndices))
	for i, ci := range fk.ColIndices {
		if ci >= len(row) || row[ci].IsNull() {
			// SQL MATCH SIMPLE: if any FK column is NULL, constraint is satisfied.
			return nil
		}
		fkVals[i] = row[ci]
	}

	// Self-referencing row referencing its own key satisfies the constraint!
	if strings.EqualFold(fk.RefTable, childTD.Name) {
		selfMatch := true
		for i, rci := range fk.RefColIndices {
			if rci >= len(row) || row[rci].IsNull() || types.Compare(fkVals[i], row[rci]) != 0 {
				selfMatch = false
				break
			}
		}
		if selfMatch {
			return nil
		}
	}

	refTD, ok := e.cat.GetTable(fk.RefTable)
	if !ok {
		return fmt.Errorf("FOREIGN KEY constraint %q references missing table %q", fk.Name, fk.RefTable)
	}

	exists, err := e.parentRowExists(tx, refTD, fk.RefColIndices, fkVals, loc)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("insert or update on table %q violates foreign key constraint %q: key (%s)=(%s) is not present in table %q",
			childTD.Name, fk.Name, strings.Join(fk.Columns, ", "), formatTupleVals(fkVals), refTD.Name)
	}
	return nil
}

// parentRowExists checks whether any visible row in refTD (including uncommitted writes in tx)
// matches fkVals on refColIndices. Uses O(log N) PK or secondary index probes whenever available.
func (e *Engine) parentRowExists(tx *txn.Tx, refTD *catalog.TableDef, refColIndices []int, fkVals []types.Value, loc *time.Location) (bool, error) {
	coerced := make([]types.Value, len(refColIndices))
	for i, rci := range refColIndices {
		cv, err := types.CastInZone(fkVals[i], refTD.Columns[rci].Type, loc)
		if err != nil {
			return false, nil
		}
		coerced[i] = cv
	}

	// Fast Path 1: O(log N) Primary Key lookup!
	if !refTD.HasImplicitRowID && sameColSet(refTD.PKCols, refColIndices) {
		var pkBuf []byte
		for _, pkCol := range refTD.PKCols {
			for j, rci := range refColIndices {
				if rci == pkCol {
					pkBuf = types.AppendKeyValue(pkBuf, coerced[j], false)
					break
				}
			}
		}
		_, found, err := e.GetRowByPK(tx, refTD, pkBuf, nil)
		return found, err
	}

	// Fast Path 2: O(log N) Secondary Index lookup!
	for _, idx := range refTD.Indexes {
		if len(idx.ColIndices) >= len(refColIndices) && sameColSet(idx.ColIndices[:len(refColIndices)], refColIndices) {
			var prefix []byte
			for pos := 0; pos < len(refColIndices); pos++ {
				targetCol := idx.ColIndices[pos]
				desc := pos < len(idx.DescFlags) && idx.DescFlags[pos]
				for j, rci := range refColIndices {
					if rci == targetCol {
						prefix = types.AppendKeyValue(prefix, coerced[j], desc)
						break
					}
				}
			}
			end := types.PrefixEnd(prefix)
			it, err := e.ScanIndex(tx, refTD, idx, prefix, end, false, false, true, nil, false)
			if err != nil {
				return false, err
			}
			entries, err := it.NextBatch(nil, 1)
			_ = it.Close()
			if err != nil {
				return false, err
			}
			return len(entries) > 0, nil
		}
	}

	// Fallback: Table scan
	it, err := e.ScanTable(tx, refTD, nil, nil, false, false, refColIndices, false)
	if err != nil {
		return false, err
	}
	defer it.Close()
	var entries []executor.ScanEntry
	for {
		entries, err = it.NextBatch(entries, 128)
		if err != nil {
			return false, err
		}
		if len(entries) == 0 {
			return false, nil
		}
		for _, ent := range entries {
			match := true
			for i := range coerced {
				if ent.Row[i].IsNull() || types.Compare(ent.Row[i], coerced[i]) != 0 {
					match = false
					break
				}
			}
			if match {
				return true, nil
			}
		}
	}
}

type childRowMatch struct {
	pk  []byte
	row types.Row
}

// findMatchingChildRows returns visible rows in childTD whose fk.ColIndices equal parentVals.
func (e *Engine) findMatchingChildRows(tx *txn.Tx, childTD *catalog.TableDef, fk catalog.ForeignKeyDef, parentVals []types.Value, loc *time.Location, limitOne bool) ([]childRowMatch, error) {
	coerced := make([]types.Value, len(fk.ColIndices))
	for i, cci := range fk.ColIndices {
		cv, err := types.CastInZone(parentVals[i], childTD.Columns[cci].Type, loc)
		if err != nil {
			return nil, nil
		}
		coerced[i] = cv
	}

	allCols := make([]int, len(childTD.Columns))
	for i := range allCols {
		allCols[i] = i
	}

	// Fast Path 1: Child PK starts with fk.ColIndices
	if !childTD.HasImplicitRowID && len(childTD.PKCols) >= len(fk.ColIndices) && sameColSet(childTD.PKCols[:len(fk.ColIndices)], fk.ColIndices) {
		var prefix []byte
		for pos := 0; pos < len(fk.ColIndices); pos++ {
			targetCol := childTD.PKCols[pos]
			for j, cci := range fk.ColIndices {
				if cci == targetCol {
					prefix = types.AppendKeyValue(prefix, coerced[j], false)
					break
				}
			}
		}
		end := types.PrefixEnd(prefix)
		it, err := e.ScanTable(tx, childTD, prefix, end, false, false, allCols, true)
		if err != nil {
			return nil, err
		}
		defer it.Close()
		return collectMatchingChildren(it, fk.ColIndices, coerced, limitOne)
	}

	// Fast Path 2: Secondary index on childTD starts with fk.ColIndices
	for _, idx := range childTD.Indexes {
		if len(idx.ColIndices) >= len(fk.ColIndices) && sameColSet(idx.ColIndices[:len(fk.ColIndices)], fk.ColIndices) {
			var prefix []byte
			for pos := 0; pos < len(fk.ColIndices); pos++ {
				targetCol := idx.ColIndices[pos]
				desc := pos < len(idx.DescFlags) && idx.DescFlags[pos]
				for j, cci := range fk.ColIndices {
					if cci == targetCol {
						prefix = types.AppendKeyValue(prefix, coerced[j], desc)
						break
					}
				}
			}
			end := types.PrefixEnd(prefix)
			it, err := e.ScanIndex(tx, childTD, idx, prefix, end, false, false, false, allCols, true)
			if err != nil {
				return nil, err
			}
			defer it.Close()
			return collectMatchingChildren(it, fk.ColIndices, coerced, limitOne)
		}
	}

	// Fallback: full table scan on childTD
	it, err := e.ScanTable(tx, childTD, nil, nil, false, false, allCols, true)
	if err != nil {
		return nil, err
	}
	defer it.Close()
	return collectMatchingChildren(it, fk.ColIndices, coerced, limitOne)
}

func collectMatchingChildren(it executor.RowIter, childColIndices []int, targetVals []types.Value, limitOne bool) ([]childRowMatch, error) {
	var out []childRowMatch
	var entries []executor.ScanEntry
	batchLimit := 256
	if limitOne {
		batchLimit = 64
	}
	for {
		var err error
		entries, err = it.NextBatch(entries, batchLimit)
		if err != nil {
			return nil, err
		}
		if len(entries) == 0 {
			return out, nil
		}
		for _, ent := range entries {
			match := true
			for i, cci := range childColIndices {
				if cci >= len(ent.Row) || ent.Row[cci].IsNull() || types.Compare(ent.Row[cci], targetVals[i]) != 0 {
					match = false
					break
				}
			}
			if !match {
				continue
			}
			rowCopy := make(types.Row, len(ent.Row))
			copy(rowCopy, ent.Row)
			pkCopy := append([]byte(nil), ent.PK...)
			out = append(out, childRowMatch{pk: pkCopy, row: rowCopy})
			if limitOne {
				return out, nil
			}
		}
	}
}

// validateFKAgainstExistingRows verifies every existing row in scanTD satisfies fk (for ALTER TABLE ADD CONSTRAINT/COLUMN).
func (e *Engine) validateFKAgainstExistingRows(scanTD, evalTD *catalog.TableDef, fk catalog.ForeignKeyDef, loc *time.Location) error {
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

	var entries []executor.ScanEntry
	for {
		entries, err = it.NextBatch(entries, 256)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			return nil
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
			if err := e.checkSingleForeignKey(tx, evalTD, fk, row, loc); err != nil {
				return fmt.Errorf("existing row violates new FOREIGN KEY constraint %q: %w", fk.Name, err)
			}
		}
	}
}

// enforceReferencingFKsOnDelete executes referential actions (RESTRICT/NO ACTION/CASCADE/SET NULL/SET DEFAULT)
// for all foreign keys referencing parentTD after oldRow has been deleted in tx.
func (e *Engine) enforceReferencingFKsOnDelete(tx *txn.Tx, parentTD *catalog.TableDef, oldRow types.Row, loc *time.Location, depth int) error {
	if depth > maxFKCascadeDepth {
		return fmt.Errorf("foreign key cascade depth limit (%d) exceeded on table %q", maxFKCascadeDepth, parentTD.Name)
	}
	refs := e.cat.ReferencingForeignKeys(parentTD.Name)
	if len(refs) == 0 {
		return nil
	}

	type modifiedChild struct {
		td *catalog.TableDef
		pk []byte
	}
	var modified []modifiedChild

	for _, ref := range refs {
		parentVals := make([]types.Value, len(ref.FK.RefColIndices))
		hasNull := false
		for i, rci := range ref.FK.RefColIndices {
			if rci >= len(oldRow) || oldRow[rci].IsNull() {
				hasNull = true
				break
			}
			parentVals[i] = oldRow[rci]
		}
		if hasNull {
			continue
		}

		// If another live row in parentTD still has parentVals, no child is orphaned.
		exists, err := e.parentRowExists(tx, parentTD, ref.FK.RefColIndices, parentVals, loc)
		if err != nil {
			return err
		}
		if exists {
			continue
		}

		childTD := ref.ChildTable
		switch ref.FK.OnDelete {
		case catalog.FKNoAction, catalog.FKRestrict:
			matches, err := e.findMatchingChildRows(tx, childTD, ref.FK, parentVals, loc, true)
			if err != nil {
				return err
			}
			if len(matches) > 0 {
				return fmt.Errorf("update or delete on table %q violates foreign key constraint %q on table %q: key (%s)=(%s) is still referenced",
					parentTD.Name, ref.FK.Name, childTD.Name, strings.Join(ref.FK.RefColumns, ", "), formatTupleVals(parentVals))
			}

		case catalog.FKCascade:
			matches, err := e.findMatchingChildRows(tx, childTD, ref.FK, parentVals, loc, false)
			if err != nil {
				return err
			}
			allCols := make([]int, len(childTD.Columns))
			for i := range allCols {
				allCols[i] = i
			}
			for _, m := range matches {
				// Re-check liveness in tx in case a prior sibling cascade already removed this row!
				curRow, live, err := e.GetRowByPK(tx, childTD, m.pk, allCols)
				if err != nil {
					return err
				}
				if !live {
					continue
				}
				if err := e.deleteRowInTx(tx, childTD, m.pk, curRow); err != nil {
					return err
				}
				if err := e.enforceReferencingFKsOnDelete(tx, childTD, curRow, loc, depth+1); err != nil {
					return err
				}
			}

		case catalog.FKSetNull, catalog.FKSetDefault:
			matches, err := e.findMatchingChildRows(tx, childTD, ref.FK, parentVals, loc, false)
			if err != nil {
				return err
			}
			allCols := make([]int, len(childTD.Columns))
			for i := range allCols {
				allCols[i] = i
			}
			for _, m := range matches {
				curRow, live, err := e.GetRowByPK(tx, childTD, m.pk, allCols)
				if err != nil {
					return err
				}
				if !live {
					continue
				}
				newChild := make(types.Row, len(curRow))
				copy(newChild, curRow)
				for _, cci := range ref.FK.ColIndices {
					col := childTD.Columns[cci]
					var raw types.Value
					if ref.FK.OnDelete == catalog.FKSetNull {
						raw = types.NullValue()
					} else {
						raw = evalColumnDefault(col, loc)
					}
					cv, err := coerceColVal(raw, col.Type, col.NotNull, loc)
					if err != nil {
						return fmt.Errorf("foreign key %q ON DELETE %s failed on %s.%s: %w",
							ref.FK.Name, ref.FK.OnDelete.String(), childTD.Name, col.Name, err)
					}
					newChild[cci] = cv
				}
				if err := e.updateRowInTx(tx, childTD, m.pk, curRow, newChild); err != nil {
					return err
				}
				newPK := m.pk
				if !childTD.HasImplicitRowID {
					newPK = childTD.EncodePK(nil, newChild, 0)
				}
				modified = append(modified, modifiedChild{td: childTD, pk: newPK})
				if err := e.enforceReferencingFKsOnUpdate(tx, childTD, curRow, newChild, loc, depth+1); err != nil {
					return err
				}
			}
		}
	}

	// Validate CHECK and outgoing FOREIGN KEY constraints on all modified child rows
	// AFTER every referencing FK on parentTD has applied (supports multiple FKs from the same child table!).
	for _, mc := range modified {
		allCols := make([]int, len(mc.td.Columns))
		for i := range allCols {
			allCols[i] = i
		}
		curRow, live, err := e.GetRowByPK(tx, mc.td, mc.pk, allCols)
		if err != nil {
			return err
		}
		if !live {
			continue
		}
		if len(mc.td.Checks) > 0 {
			if err := e.validateChecks(tx, mc.td, curRow, loc); err != nil {
				return err
			}
		}
		if err := e.checkForeignKeysOnRow(tx, mc.td, curRow, loc); err != nil {
			return err
		}
	}
	return nil
}

type fkUpdatePair struct {
	oldRow types.Row
	newRow types.Row
}

// enforceReferencingFKsOnUpdateBatch executes referential actions for all foreign keys referencing
// parentTD across a batch of updated parent rows atomically, preventing cascading updates from
// colliding on UNIQUE child keys or re-matching rows already cascaded by an earlier row in the same statement.
func (e *Engine) enforceReferencingFKsOnUpdateBatch(tx *txn.Tx, parentTD *catalog.TableDef, pairs []fkUpdatePair, loc *time.Location, depth int) error {
	if len(pairs) == 0 {
		return nil
	}
	if depth > maxFKCascadeDepth {
		return fmt.Errorf("foreign key cascade depth limit (%d) exceeded on table %q", maxFKCascadeDepth, parentTD.Name)
	}
	refs := e.cat.ReferencingForeignKeys(parentTD.Name)
	if len(refs) == 0 {
		return nil
	}

	type modifiedChild struct {
		td *catalog.TableDef
		pk []byte
	}
	var modified []modifiedChild

	for _, ref := range refs {
		type changedParent struct {
			oldVals []types.Value
			newVals []types.Value
		}
		var changedList []changedParent
		for _, pair := range pairs {
			oldVals := make([]types.Value, len(ref.FK.RefColIndices))
			newVals := make([]types.Value, len(ref.FK.RefColIndices))
			oldHasNull := false
			changed := false
			for i, rci := range ref.FK.RefColIndices {
				var ov, nv types.Value
				if rci < len(pair.oldRow) {
					ov = pair.oldRow[rci]
				}
				if rci < len(pair.newRow) {
					nv = pair.newRow[rci]
				}
				if ov.IsNull() {
					oldHasNull = true
				}
				if ov.IsNull() != nv.IsNull() || (!ov.IsNull() && types.Compare(ov, nv) != 0) {
					changed = true
				}
				oldVals[i] = ov
				newVals[i] = nv
			}
			if changed && !oldHasNull {
				changedList = append(changedList, changedParent{oldVals: oldVals, newVals: newVals})
			}
		}
		if len(changedList) == 0 {
			continue
		}

		childTD := ref.ChildTable
		switch ref.FK.OnUpdate {
		case catalog.FKNoAction, catalog.FKRestrict:
			for _, cp := range changedList {
				// If another live row in parentTD holds oldVals, child rows referencing oldVals remain valid.
				exists, err := e.parentRowExists(tx, parentTD, ref.FK.RefColIndices, cp.oldVals, loc)
				if err != nil {
					return err
				}
				if exists {
					continue
				}
				matches, err := e.findMatchingChildRows(tx, childTD, ref.FK, cp.oldVals, loc, true)
				if err != nil {
					return err
				}
				if len(matches) > 0 {
					return fmt.Errorf("update or delete on table %q violates foreign key constraint %q on table %q: key (%s)=(%s) is still referenced",
						parentTD.Name, ref.FK.Name, childTD.Name, strings.Join(ref.FK.RefColumns, ", "), formatTupleVals(cp.oldVals))
				}
			}

		case catalog.FKCascade, catalog.FKSetNull, catalog.FKSetDefault:
			allCols := make([]int, len(childTD.Columns))
			for i := range allCols {
				allCols[i] = i
			}

			type childUpdate struct {
				oldPK  []byte
				newPK  []byte
				oldRow types.Row
				newRow types.Row
			}
			var childUpdates []childUpdate
			seenChild := make(map[string]struct{})

			// Phase 1a: Gather ALL matching child rows across all changed parent keys BEFORE mutating any child row!
			for _, cp := range changedList {
				matches, err := e.findMatchingChildRows(tx, childTD, ref.FK, cp.oldVals, loc, false)
				if err != nil {
					return err
				}
				for _, m := range matches {
					pkStr := string(m.pk)
					if _, dup := seenChild[pkStr]; dup {
						continue
					}
					seenChild[pkStr] = struct{}{}

					curRow, live, err := e.GetRowByPK(tx, childTD, m.pk, allCols)
					if err != nil {
						return err
					}
					if !live {
						continue
					}
					newChild := make(types.Row, len(curRow))
					copy(newChild, curRow)
					for k, cci := range ref.FK.ColIndices {
						col := childTD.Columns[cci]
						var raw types.Value
						switch ref.FK.OnUpdate {
						case catalog.FKCascade:
							raw = cp.newVals[k]
						case catalog.FKSetNull:
							raw = types.NullValue()
						case catalog.FKSetDefault:
							raw = evalColumnDefault(col, loc)
						}
						cv, err := coerceColVal(raw, col.Type, col.NotNull, loc)
						if err != nil {
							return fmt.Errorf("foreign key %q ON UPDATE %s failed on %s.%s: %w",
								ref.FK.Name, ref.FK.OnUpdate.String(), childTD.Name, col.Name, err)
						}
						newChild[cci] = cv
					}

					if err := tx.AcquireRowLock(childTD.ID, m.pk); err != nil {
						return err
					}
					if err := e.checkWriteConflict(tx, childTD, m.pk); err != nil {
						return err
					}
					newPK := m.pk
					if !childTD.HasImplicitRowID {
						newPK = childTD.EncodePK(nil, newChild, 0)
					}
					childUpdates = append(childUpdates, childUpdate{
						oldPK:  m.pk,
						newPK:  newPK,
						oldRow: curRow,
						newRow: newChild,
					})
				}
			}

			if len(childUpdates) == 0 {
				continue
			}

			// Phase 1b: Remove old child PKs & changed secondary index keys first (enables atomic PK/UNIQUE shifts).
			childTB := tx.TableBuf(childTD.ID)
			for _, cu := range childUpdates {
				if !bytes.Equal(cu.oldPK, cu.newPK) {
					childTB.Delete(cu.oldPK)
				}
				for _, idx := range childTD.Indexes {
					oldPrefix, oldNull := idx.EncodeIndexPrefix(nil, cu.oldRow)
					oldIdxKey := append(append([]byte(nil), oldPrefix...), cu.oldPK...)
					newPrefix, _ := idx.EncodeIndexPrefix(nil, cu.newRow)
					newIdxKey := append(append([]byte(nil), newPrefix...), cu.newPK...)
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

			// Phase 2: Validate availability and write all new child rows + new index keys.
			nextPairs := make([]fkUpdatePair, 0, len(childUpdates))
			for _, cu := range childUpdates {
				if !bytes.Equal(cu.oldPK, cu.newPK) {
					if err := tx.AcquireRowLock(childTD.ID, cu.newPK); err != nil {
						return err
					}
					if err := e.checkKeyAvailableForInsert(tx, childTD, cu.newPK); err != nil {
						return err
					}
				}
				for _, idx := range childTD.Indexes {
					oldPrefix, _ := idx.EncodeIndexPrefix(nil, cu.oldRow)
					oldIdxKey := append(append([]byte(nil), oldPrefix...), cu.oldPK...)
					newPrefix, newNull := idx.EncodeIndexPrefix(nil, cu.newRow)
					newIdxKey := append(append([]byte(nil), newPrefix...), cu.newPK...)
					if bytes.Equal(oldIdxKey, newIdxKey) {
						continue
					}
					if idx.Unique {
						if err := e.checkUniqueIndex(tx, idx, cu.newRow, nil); err != nil {
							return err
						}
					}
					ib := tx.IndexBuf(idx.ID)
					if idx.Unique && !newNull {
						ib.PutUnique(newIdxKey, newPrefix, cu.newPK)
					} else {
						ib.Put(newIdxKey)
					}
				}
				childTB.Put(cu.newPK, types.EncodeTuple(nil, cu.newRow))
				modified = append(modified, modifiedChild{td: childTD, pk: cu.newPK})
				nextPairs = append(nextPairs, fkUpdatePair{oldRow: cu.oldRow, newRow: cu.newRow})
			}

			if err := e.enforceReferencingFKsOnUpdateBatch(tx, childTD, nextPairs, loc, depth+1); err != nil {
				return err
			}
		}
	}

	for _, mc := range modified {
		allCols := make([]int, len(mc.td.Columns))
		for i := range allCols {
			allCols[i] = i
		}
		curRow, live, err := e.GetRowByPK(tx, mc.td, mc.pk, allCols)
		if err != nil {
			return err
		}
		if !live {
			continue
		}
		if len(mc.td.Checks) > 0 {
			if err := e.validateChecks(tx, mc.td, curRow, loc); err != nil {
				return err
			}
		}
		if err := e.checkForeignKeysOnRow(tx, mc.td, curRow, loc); err != nil {
			return err
		}
	}
	return nil
}

// enforceReferencingFKsOnUpdate executes referential actions for a single updated parent row.
func (e *Engine) enforceReferencingFKsOnUpdate(tx *txn.Tx, parentTD *catalog.TableDef, oldRow, newRow types.Row, loc *time.Location, depth int) error {
	return e.enforceReferencingFKsOnUpdateBatch(tx, parentTD, []fkUpdatePair{{oldRow: oldRow, newRow: newRow}}, loc, depth)
}

func formatTupleVals(vals []types.Value) string {
	parts := make([]string, len(vals))
	for i, v := range vals {
		parts[i] = v.String()
	}
	return strings.Join(parts, ", ")
}

func evalColumnDefault(col catalog.ColumnDef, loc *time.Location) types.Value {
	if col.DefaultExprSQL != "" {
		switch strings.ToUpper(col.DefaultExprSQL) {
		case "CURRENT_TIMESTAMP", "NOW":
			return types.TimestamptzValue(time.Now().UTC(), "")
		}
	}
	if col.HasDefault {
		return col.DefaultVal
	}
	return types.NullValue()
}
