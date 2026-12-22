package engine

import (
	"bytes"
	"errors"
	"sort"

	"sandb/internal/btree"
	"sandb/internal/catalog"
	"sandb/internal/executor"
	"sandb/internal/txn"
	"sandb/internal/types"
)

// This file coordinates DDL with concurrent queries, open transactions and checkpoints.
//
//   - DDL excludes commits and checkpoints for its whole duration (beginDDL).
//   - Queries take no lock. They run against an immutable TableDef and are retried if a table
//     layout changed, or a tree was dropped, while they were running (stableSchema).
//   - Writes buffered before a DDL statement are reconciled with it at commit (reconcileSchema).

// errRelationDropped reports that a table or index disappeared while a statement was using it.
var errRelationDropped = errors.New("relation was dropped by a concurrent session")

const maxSchemaRetries = 100

// beginDDL serializes DDL statements and excludes commits and checkpoints until the returned
// function is called. Lock order: ddlMu, commitOrderMu, ckptMu.
func (e *Engine) beginDDL() func() {
	e.ddlMu.Lock()
	e.commitOrderMu.Lock()
	e.ckptMu.RLock()
	return func() {
		e.ckptMu.RUnlock()
		e.commitOrderMu.Unlock()
		e.ddlMu.Unlock()
	}
}

// beginLayoutChange marks stored tuples as being rewritten: layoutSeq is odd meanwhile.
func (e *Engine) beginLayoutChange() func() {
	e.layoutMu.Lock()
	e.layoutSeq.Add(1)
	return func() {
		e.layoutSeq.Add(1)
		e.layoutMu.Unlock()
	}
}

// stableLayoutSeq waits for any rewrite in progress and returns the current layout version.
func (e *Engine) stableLayoutSeq() uint64 {
	for {
		seq := e.layoutSeq.Load()
		if seq%2 == 0 {
			return seq
		}
		e.layoutMu.RLock()
		//lint:ignore SA2001 only waiting for the writer to finish
		e.layoutMu.RUnlock()
	}
}

// stableSchema runs fn and repeats it if concurrent DDL may have invalidated its result.
// fn must have no effects that survive a repeat. startSeq is the layout version that any plan
// already held by fn was built under.
func (e *Engine) stableSchema(startSeq uint64, fn func(attempt int) (*Result, error)) (*Result, error) {
	seq := startSeq
	for attempt := 0; ; attempt++ {
		res, err := fn(attempt)
		stale := e.layoutSeq.Load() != seq ||
			errors.Is(err, errRelationDropped) || errors.Is(err, btree.ErrTreeDropped)
		if !stale || attempt >= maxSchemaRetries {
			return res, err
		}
		seq = e.stableLayoutSeq()
	}
}

// invalidatePendingWrites makes transactions that wrote to tableID before ts fail at commit.
// Callers hold the DDL locks.
func (e *Engine) invalidatePendingWrites(tableID uint32, ts uint64) {
	e.alteredTS[tableID] = ts
}

func (s *Session) hasPendingWrites(tableID uint32) bool {
	if !s.InTx() {
		return false
	}
	tb, ok := s.tx.TableWrites[tableID]
	return ok && len(tb.Ops) > 0
}

// reconcileSchema adapts tx's buffered writes to DDL that ran after tx began. The caller holds
// commitOrderMu (shared or exclusive), so the schema cannot change until tx is applied.
func (e *Engine) reconcileSchema(tx *txn.Tx) error {
	for tid, tb := range tx.TableWrites {
		if len(tb.Ops) == 0 {
			continue
		}
		td, ok := e.cat.GetTableByID(tid)
		if !ok || e.alteredTS[tid] > tx.BeginTS {
			return txn.ErrSchemaChanged
		}
		for _, idx := range td.Indexes {
			if !idx.ValidFor(tx.BeginTS) {
				if err := e.rebuildIndexWrites(tx, td, idx, tb); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// rebuildIndexWrites derives tx's entries for an index created after tx began from its table writes.
func (e *Engine) rebuildIndexWrites(tx *txn.Tx, td *catalog.TableDef, idx *catalog.IndexDef, tb *txn.TableWriteBuf) error {
	tree, ok := e.cat.GetTableTree(td.ID)
	if !ok {
		return txn.ErrSchemaChanged
	}
	allCols := allColumnIndices(td)
	delete(tx.IndexWrites, idx.ID)
	ib := tx.IndexBuf(idx.ID)

	for _, k := range tb.SortedKeys() {
		pk := tb.Ops[k].LogicalKey
		val, _, exists, err := e.latestCommittedVersion(tree, pk)
		if err != nil {
			return err
		}
		if !exists || len(val) == 0 || val[0] != mvccLive {
			continue
		}
		old, err := decodeRow(val[1:], td, allCols)
		if err != nil {
			return err
		}
		key, _ := idx.EncodeIndexKey(nil, old, pk)
		ib.Delete(key)
	}
	for _, k := range tb.SortedKeys() {
		op := tb.Ops[k]
		if op.IsDelete {
			continue
		}
		row, err := decodeRow(op.TupleBytes, td, allCols)
		if err != nil {
			return err
		}
		key, hasNull := idx.EncodeIndexKey(nil, row, op.LogicalKey)
		if !idx.Unique || hasNull {
			ib.Put(key)
			continue
		}
		prefix, _ := idx.EncodeIndexPrefix(nil, row)
		if err := tx.AcquireUniqueLock(idx.ID, prefix); err != nil {
			return err
		}
		if err := e.checkUniqueIndex(tx, idx, row, nil); err != nil {
			return err
		}
		ib.PutUnique(key, prefix, op.LogicalKey)
	}
	return nil
}

func allColumnIndices(td *catalog.TableDef) []int {
	cols := make([]int, len(td.Columns))
	for i := range cols {
		cols[i] = i
	}
	return cols
}

func (e *Engine) tableHasRows(td *catalog.TableDef) (bool, error) {
	it, err := e.ScanTable(nil, td, nil, nil, false, false, nil, false)
	if err != nil {
		return false, err
	}
	defer it.Close()
	rows, err := it.NextBatch(nil, 1)
	return len(rows) > 0, err
}

// scanIndexFromTable answers an index scan from the table itself, in index order. It serves
// transactions older than the index, for which the index has no entries.
func (e *Engine) scanIndexFromTable(
	tx *txn.Tx,
	td *catalog.TableDef,
	idx *catalog.IndexDef,
	startKey, endKey []byte,
	endInclusive, reverse bool,
	projCols []int,
	needPK bool,
) (executor.RowIter, error) {
	src, err := e.ScanTable(tx, td, nil, nil, false, false, allColumnIndices(td), true)
	if err != nil {
		return nil, err
	}
	defer src.Close()

	type keyed struct {
		key   []byte
		entry executor.ScanEntry
	}
	var hits []keyed
	var batch []executor.ScanEntry
	for {
		batch, err = src.NextBatch(batch, 256)
		if err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		for _, ent := range batch {
			key, _ := idx.EncodeIndexKey(nil, ent.Row, ent.PK)
			if startKey != nil && bytes.Compare(key, startKey) < 0 {
				continue
			}
			if endKey != nil {
				if cmp := bytes.Compare(key, endKey); cmp > 0 || (cmp == 0 && !endInclusive) {
					continue
				}
			}
			row := make(types.Row, len(projCols))
			for i, ci := range projCols {
				row[i] = ent.Row[ci]
			}
			hit := executor.ScanEntry{Row: row}
			if needPK {
				hit.PK = append([]byte(nil), ent.PK...)
			}
			hits = append(hits, keyed{key: key, entry: hit})
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if reverse {
			i, j = j, i
		}
		return bytes.Compare(hits[i].key, hits[j].key) < 0
	})
	it := &sliceIter{entries: make([]executor.ScanEntry, len(hits))}
	for i, h := range hits {
		it.entries[i] = h.entry
	}
	return it, nil
}

type sliceIter struct{ entries []executor.ScanEntry }

func (it *sliceIter) NextBatch(dst []executor.ScanEntry, limit int) ([]executor.ScanEntry, error) {
	n := min(limit, len(it.entries))
	dst = append(dst[:0], it.entries[:n]...)
	it.entries = it.entries[n:]
	return dst, nil
}

func (it *sliceIter) Close() error { return nil }

// writeSafely runs one DML statement body, retrying it if concurrent DDL invalidated it.
// reset discards whatever the failed attempt buffered.
func (e *Engine) writeSafely(tx *txn.Tx, reset func(), fn func(*txn.Tx) (*Result, error)) (*Result, error) {
	return e.stableSchema(e.stableLayoutSeq(), func(attempt int) (*Result, error) {
		if attempt > 0 {
			reset()
		}
		res, err := fn(tx)
		if err == nil {
			err = tx.CheckKeySizes()
		}
		if err != nil {
			return nil, err
		}
		return res, nil
	})
}

func isSchemaRace(err error) bool {
	return errors.Is(err, txn.ErrSchemaChanged) || errors.Is(err, errRelationDropped)
}
