package engine

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"

	"sandb/internal/btree"
	"sandb/internal/catalog"
	"sandb/internal/storage"
	"sandb/internal/txn"
	"sandb/internal/types"
)

// --- Binary WAL Codec for Transaction Commits & DDL ---

type walTableOp struct {
	TableID    uint32
	IsDelete   bool
	LogicalKey []byte
	TupleBytes []byte
}

type walIndexOp struct {
	IndexID    uint32
	IsDelete   bool
	LogicalKey []byte
}

func encodeTxnWAL(tx *txn.Tx) ([]byte, []walTableOp, []walIndexOp) {
	// Estimate capacity
	var tblOps []walTableOp
	for _, tb := range tx.TableWrites {
		for _, k := range tb.SortedKeys() {
			op := tb.Ops[k]
			tblOps = append(tblOps, walTableOp{
				TableID:    tb.TableID,
				IsDelete:   op.IsDelete,
				LogicalKey: op.LogicalKey,
				TupleBytes: op.TupleBytes,
			})
		}
	}
	var idxOps []walIndexOp
	for _, ib := range tx.IndexWrites {
		for _, k := range ib.SortedKeys() {
			op := ib.Ops[k]
			idxOps = append(idxOps, walIndexOp{
				IndexID:    ib.IndexID,
				IsDelete:   op.IsDelete,
				LogicalKey: op.LogicalKey,
			})
		}
	}

	buf := make([]byte, 0, 8+len(tblOps)*64+len(idxOps)*32)
	var u4 [4]byte
	binary.LittleEndian.PutUint32(u4[:], uint32(len(tblOps)))
	buf = append(buf, u4[:]...)
	for _, op := range tblOps {
		binary.LittleEndian.PutUint32(u4[:], op.TableID)
		buf = append(buf, u4[:]...)
		if op.IsDelete {
			buf = append(buf, 1)
		} else {
			buf = append(buf, 0)
		}
		binary.LittleEndian.PutUint32(u4[:], uint32(len(op.LogicalKey)))
		buf = append(buf, u4[:]...)
		buf = append(buf, op.LogicalKey...)
		binary.LittleEndian.PutUint32(u4[:], uint32(len(op.TupleBytes)))
		buf = append(buf, u4[:]...)
		buf = append(buf, op.TupleBytes...)
	}

	binary.LittleEndian.PutUint32(u4[:], uint32(len(idxOps)))
	buf = append(buf, u4[:]...)
	for _, op := range idxOps {
		binary.LittleEndian.PutUint32(u4[:], op.IndexID)
		buf = append(buf, u4[:]...)
		if op.IsDelete {
			buf = append(buf, 1)
		} else {
			buf = append(buf, 0)
		}
		binary.LittleEndian.PutUint32(u4[:], uint32(len(op.LogicalKey)))
		buf = append(buf, u4[:]...)
		buf = append(buf, op.LogicalKey...)
	}
	return buf, tblOps, idxOps
}

func decodeTxnWAL(data []byte) ([]walTableOp, []walIndexOp, error) {
	pos := 0
	readU32 := func() (uint32, error) {
		if pos+4 > len(data) {
			return 0, fmt.Errorf("corrupt WAL txn payload")
		}
		v := binary.LittleEndian.Uint32(data[pos : pos+4])
		pos += 4
		return v, nil
	}
	readBytes := func() ([]byte, error) {
		n, err := readU32()
		if err != nil {
			return nil, err
		}
		if pos+int(n) > len(data) {
			return nil, fmt.Errorf("corrupt WAL bytes field")
		}
		b := data[pos : pos+int(n)]
		pos += int(n)
		return b, nil
	}

	numTbl, err := readU32()
	if err != nil {
		return nil, nil, err
	}
	tblOps := make([]walTableOp, numTbl)
	for i := uint32(0); i < numTbl; i++ {
		tid, err := readU32()
		if err != nil {
			return nil, nil, err
		}
		if pos >= len(data) {
			return nil, nil, fmt.Errorf("corrupt WAL table op flag")
		}
		isDel := data[pos] != 0
		pos++
		lk, err := readBytes()
		if err != nil {
			return nil, nil, err
		}
		tb, err := readBytes()
		if err != nil {
			return nil, nil, err
		}
		tblOps[i] = walTableOp{TableID: tid, IsDelete: isDel, LogicalKey: lk, TupleBytes: tb}
	}

	numIdx, err := readU32()
	if err != nil {
		return nil, nil, err
	}
	idxOps := make([]walIndexOp, numIdx)
	for i := uint32(0); i < numIdx; i++ {
		iid, err := readU32()
		if err != nil {
			return nil, nil, err
		}
		if pos >= len(data) {
			return nil, nil, fmt.Errorf("corrupt WAL index op flag")
		}
		isDel := data[pos] != 0
		pos++
		lk, err := readBytes()
		if err != nil {
			return nil, nil, err
		}
		idxOps[i] = walIndexOp{IndexID: iid, IsDelete: isDel, LogicalKey: lk}
	}
	return tblOps, idxOps, nil
}

type ddlWALKind string

const (
	ddlCreateTable    ddlWALKind = "create_table"
	ddlDropTable      ddlWALKind = "drop_table"
	ddlCreateIndex    ddlWALKind = "create_index"
	ddlDropIndex      ddlWALKind = "drop_index"
	ddlAddColumn      ddlWALKind = "add_column"
	ddlDropColumn     ddlWALKind = "drop_column"
	ddlRenameTable    ddlWALKind = "rename_table"
	ddlAddCheck       ddlWALKind = "add_check"
	ddlAddForeignKey  ddlWALKind = "add_foreign_key"
	ddlDropConstraint ddlWALKind = "drop_constraint"
	ddlCreateFunction ddlWALKind = "create_function"
	ddlDropFunction   ddlWALKind = "drop_function"
	ddlCreateSchema   ddlWALKind = "create_schema"
	ddlDropSchema     ddlWALKind = "drop_schema"
)

type ddlWALPayload struct {
	Kind           ddlWALKind                `json:"kind"`
	Table          *catalog.TableDef         `json:"table,omitempty"`
	Index          *catalog.IndexDef         `json:"index,omitempty"`
	Function       *catalog.FunctionDef      `json:"function,omitempty"`
	TableName      string                    `json:"table_name,omitempty"`
	IndexName      string                    `json:"index_name,omitempty"`
	FunctionName   string                    `json:"function_name,omitempty"`
	SchemaName     string                    `json:"schema_name,omitempty"`
	NewName        string                    `json:"new_name,omitempty"`
	Column         *catalog.ColumnDef        `json:"column,omitempty"`
	ColumnName     string                    `json:"column_name,omitempty"`
	DropCheckNames []string                  `json:"drop_check_names,omitempty"`
	Checks         []catalog.CheckConstraint `json:"checks,omitempty"`
	Check          *catalog.CheckConstraint  `json:"check,omitempty"`
	ForeignKeys    []catalog.ForeignKeyDef   `json:"foreign_keys,omitempty"`
	ForeignKey     *catalog.ForeignKeyDef    `json:"foreign_key,omitempty"`
	ConstraintName string                    `json:"constraint_name,omitempty"`
	IfExists       bool                      `json:"if_exists,omitempty"`
	OrReplace      bool                      `json:"or_replace,omitempty"`
	Cascade        bool                      `json:"cascade,omitempty"`
}

func (e *Engine) recoverFromWAL(walPath string, checkpointLSN uint64) (uint64, error) {
	recs, maxLSN, err := storage.ReadWAL(walPath, checkpointLSN)
	if err != nil {
		return checkpointLSN, err
	}
	for _, rec := range recs {
		switch rec.Type {
		case storage.WALRecordTxnCommit:
			tblOps, idxOps, err := decodeTxnWAL(rec.Payload)
			if err != nil {
				return maxLSN, err
			}
			if hasOversizedKey(tblOps, idxOps) {
				// Older versions logged such commits before rejecting them. The client was told
				// that the commit failed, so it must not be replayed.
				continue
			}
			if err := e.applyOpsAtTS(tblOps, idxOps, rec.LSN, false); err != nil {
				return maxLSN, err
			}
		case storage.WALRecordDDL:
			var p ddlWALPayload
			if err := json.Unmarshal(rec.Payload, &p); err != nil {
				return maxLSN, err
			}
			if err := e.replayDDL(&p, rec.LSN); err != nil {
				return maxLSN, err
			}
		}
		e.txMgr.SetFloorTS(rec.LSN)
	}
	return maxLSN, nil
}

func hasOversizedKey(tblOps []walTableOp, idxOps []walIndexOp) bool {
	for _, op := range tblOps {
		if len(op.LogicalKey) > txn.MaxLogicalKeyLen {
			return true
		}
	}
	for _, op := range idxOps {
		if len(op.LogicalKey) > txn.MaxLogicalKeyLen {
			return true
		}
	}
	return false
}

func (e *Engine) replayDDL(p *ddlWALPayload, lsn uint64) error {
	switch p.Kind {
	case ddlCreateTable:
		if p.Table != nil {
			_, err := e.cat.CreateTable(p.Table, p.Table.ID)
			return err
		}
	case ddlDropTable:
		_, err := e.cat.DropTable(p.TableName, p.Cascade)
		if err != nil && err != catalog.ErrTableNotFound {
			// Ignore idempotent drop of already-dropped table
			return nil
		}
	case ddlCreateIndex:
		if p.Index != nil {
			idx, itree, err := e.cat.CreateIndex(p.Index, p.Index.ID)
			if err != nil {
				return err
			}
			td, ok := e.cat.GetTableByID(idx.TableID)
			if ok {
				err := e.backfillIndex(td, idx, itree, lsn)
				if errors.Is(err, btree.ErrKeyTooLarge) {
					// Logged by an older version that then reported failure.
					return e.cat.DropIndex(idx.Name)
				}
				return err
			}
		}
	case ddlDropIndex:
		_ = e.cat.DropIndex(p.IndexName)
	case ddlAddColumn:
		if p.Column != nil {
			_ = e.cat.AddColumn(p.TableName, *p.Column, p.Checks, p.ForeignKeys)
		}
	case ddlDropColumn:
		if td, ok := e.cat.GetTable(p.TableName); ok {
			if dropIdx := td.ColIndex(p.ColumnName); dropIdx >= 0 {
				if err := e.rewriteTableDropColumn(td, dropIdx); err != nil {
					return err
				}
				if _, err := e.cat.DropColumn(p.TableName, p.ColumnName, true, p.Cascade, p.DropCheckNames); err != nil {
					return err
				}
			}
		}
	case ddlRenameTable:
		_ = e.cat.RenameTable(p.TableName, p.NewName)
	case ddlAddCheck:
		if p.Check != nil {
			_ = e.cat.AddCheckConstraint(p.TableName, *p.Check)
		}
	case ddlAddForeignKey:
		if p.ForeignKey != nil {
			_ = e.cat.AddForeignKey(p.TableName, *p.ForeignKey)
		}
	case ddlDropConstraint:
		_ = e.cat.DropConstraint(p.TableName, p.ConstraintName, true)
	case ddlCreateFunction:
		if p.Function != nil {
			_ = e.cat.CreateFunction(p.Function, true)
		}
	case ddlDropFunction:
		_ = e.cat.DropFunction(p.FunctionName, true)
	case ddlCreateSchema:
		_ = e.cat.CreateSchema(p.SchemaName, true)
	case ddlDropSchema:
		_ = e.cat.DropSchema(p.SchemaName, true, p.Cascade)
	}
	return nil
}

// applyOpsAtTS writes committed table & index mutations into B+Trees stamped with commitTS,
// performing safe Eager MVCC Garbage Collection of dead versions superseded below gcWatermark.
func (e *Engine) applyOpsAtTS(tblOps []walTableOp, idxOps []walIndexOp, commitTS uint64, doGC bool) error {
	var gcWatermark uint64
	if doGC {
		gcWatermark = e.txMgr.MinActiveReadTS()
	}

	var keyBuf []byte
	for _, op := range tblOps {
		tree, ok := e.cat.GetTableTree(op.TableID)
		if !ok {
			continue // Table was dropped by a later DDL
		}
		keyBuf = types.AppendVersionedKey(keyBuf[:0], op.LogicalKey, commitTS)
		var val []byte
		if op.IsDelete {
			val = tombstoneVal
		} else {
			val = encodeLiveVal(op.TupleBytes)
		}
		if err := tree.PutVersioned(keyBuf, val, op.LogicalKey, gcWatermark); err != nil {
			return err
		}

		// Update approximate table row count statistics & recover auto-increment sequences during WAL replay.
		if td, ok := e.cat.GetTableByID(op.TableID); ok {
			if op.IsDelete {
				td.AddRowCount(-1)
			} else {
				td.AddRowCount(1)
				if !doGC {
					if td.HasImplicitRowID {
						if v, _, err := types.DecodeKeyValue(op.LogicalKey, false); err == nil && v.Type == types.TypeInt {
							td.BumpRowID(v.Int)
						}
					} else if td.AutoIncCol >= 0 {
						if vals, err := types.DecodeTupleProjected(op.TupleBytes, td.ColTypes(), td.Defaults(), []int{td.AutoIncCol}, nil); err == nil && len(vals) == 1 && vals[0].Type == types.TypeInt {
							td.BumpRowID(vals[0].Int)
						}
					}
				}
			}
		}
	}

	for _, op := range idxOps {
		itree, ok := e.cat.GetIndexTree(op.IndexID)
		if !ok {
			continue
		}
		keyBuf = types.AppendVersionedKey(keyBuf[:0], op.LogicalKey, commitTS)
		val := liveIndexVal
		if op.IsDelete {
			val = tombstoneVal
		}
		if err := itree.PutVersioned(keyBuf, val, op.LogicalKey, gcWatermark); err != nil {
			return err
		}
	}
	return nil
}
