package engine

import (
	"bytes"
	"fmt"

	"sandb/internal/btree"
	"sandb/internal/catalog"
	"sandb/internal/executor"
	"sandb/internal/txn"
	"sandb/internal/types"
)

const (
	mvccTombstone byte = 0
	mvccLive      byte = 1
)

func encodeLiveVal(tupleBytes []byte) []byte {
	out := make([]byte, 1+len(tupleBytes))
	out[0] = mvccLive
	copy(out[1:], tupleBytes)
	return out
}

var tombstoneVal = []byte{mvccTombstone}
var liveIndexVal = []byte{mvccLive}

// GetRowByPK fetches a single visible row by logical PK key, checking tx's write-buffer first
// and then doing an O(log N) MVCC seek in the clustered primary B+Tree.
func (e *Engine) GetRowByPK(tx *txn.Tx, td *catalog.TableDef, pkLogicalKey []byte, projCols []int) (types.Row, bool, error) {
	if tx != nil {
		tx.RecordPKRead(td.ID, pkLogicalKey)
	}
	// 1. Check transaction's own write-buffer (read-your-own-writes).
	if tx != nil && tx.TableWrites != nil {
		if tb, ok := tx.TableWrites[td.ID]; ok {
			if op, found := tb.Get(pkLogicalKey); found {
				if op.IsDelete {
					return nil, false, nil
				}
				row, err := decodeRow(op.TupleBytes, td, projCols)
				return row, true, err
			}
		}
	}

	// 2. O(log N) MVCC lookup in primary B+Tree: single-lock GetAtOrAfter((pkLogicalKey, ^readTS))!
	tree, ok := e.cat.GetTableTree(td.ID)
	if !ok {
		return nil, false, fmt.Errorf("%w: table %s", errRelationDropped, td.Name)
	}
	readTS := e.effectiveReadTS(tx)
	var seekBuf [64]byte
	seekKey := types.AppendVersionedKey(seekBuf[:0], pkLogicalKey, readTS)

	gotKey, val, found, err := tree.GetAtOrAfter(seekKey, pkLogicalKey)
	if err != nil || !found || len(gotKey) != len(pkLogicalKey)+8 {
		return nil, false, err
	}
	if len(val) == 0 || val[0] == mvccTombstone {
		return nil, false, nil
	}
	row, err := decodeRow(val[1:], td, projCols)
	return row, true, err
}

// latestCommittedVersion inspects the absolute newest committed version (ignoring readTS)
// for write-write conflict detection and PK/UNIQUE enforcement.
func (e *Engine) latestCommittedVersion(tree *btree.BTree, logicalKey []byte) (val []byte, ts uint64, exists bool, err error) {
	k, v, found, err := tree.GetPrefixFirst(logicalKey)
	if err != nil || !found {
		return nil, 0, false, err
	}
	if len(k) < 8 {
		return nil, 0, false, nil
	}
	gotLogical, gotTS := types.SplitVersionedKey(k)
	if !bytes.Equal(gotLogical, logicalKey) {
		return nil, 0, false, nil
	}
	return v, gotTS, true, nil
}

// --- Table MVCC Scanner ---

type mvccTableIter struct {
	td           *catalog.TableDef
	projCols     []int
	needPK       bool
	readTS       uint64
	reverse      bool
	startKey     []byte
	endKey       []byte
	endInclusive bool

	// Committed B+Tree versioned stream state
	treeCur     *btree.Cursor
	rawBatch    []btree.KV
	rawIdx      int
	treeExhaust bool
	hasTreePeek bool
	treePeekKey []byte
	treePeekVal []byte // raw tuple bytes (live only)
	// For reverse grouping across batch boundaries
	revActive  bool
	revKey     []byte
	revBestVal []byte
	revHasVis  bool
	// For forward skipping older versions of same key across batch boundaries
	fwdSkipKey []byte

	// Uncommitted tx write-buffer overlay stream
	overlay    []txn.RowWrite
	overlayIdx int
}

func (e *Engine) ScanTable(
	tx *txn.Tx,
	td *catalog.TableDef,
	startKey, endKey []byte,
	endInclusive, reverse bool,
	projCols []int,
	needPK bool,
) (executor.RowIter, error) {
	tree, ok := e.cat.GetTableTree(td.ID)
	if !ok {
		return nil, fmt.Errorf("%w: table %s", errRelationDropped, td.Name)
	}
	if tx != nil {
		tx.RecordTableScan(td.ID)
	}

	readTS := e.effectiveReadTS(tx)
	it := &mvccTableIter{
		td:           td,
		projCols:     projCols,
		needPK:       needPK,
		readTS:       readTS,
		reverse:      reverse,
		startKey:     startKey,
		endKey:       endKey,
		endInclusive: endInclusive,
		treeCur:      tree.NewCursor(reverse),
	}

	if tx != nil && tx.TableWrites != nil {
		if tb, ok := tx.TableWrites[td.ID]; ok && len(tb.Ops) > 0 {
			it.overlay = tb.RangeOps(startKey, endKey, endInclusive, reverse)
		}
	}

	if err := initMVCCCursor(it.treeCur, startKey, endKey, endInclusive, reverse); err != nil {
		return nil, err
	}
	return it, nil
}

func initMVCCCursor(cur *btree.Cursor, startKey, endKey []byte, endInclusive, reverse bool) error {
	if !reverse {
		if startKey != nil {
			return cur.Seek(startKey)
		}
		return cur.SeekFirst()
	}
	// Reverse scan: start at upper bound
	if endKey == nil {
		return cur.SeekLast()
	}
	if endInclusive {
		pe := types.PrefixEnd(endKey)
		if pe == nil {
			return cur.SeekLast()
		}
		return cur.SeekForPrev(pe, true)
	}
	return cur.SeekForPrev(endKey, true)
}

func (it *mvccTableIter) nextCommittedKV() ([]byte, []byte, bool, error) {
	if !it.reverse {
		return it.nextCommittedForward()
	}
	return it.nextCommittedReverse()
}

func (it *mvccTableIter) pullRaw() (btree.KV, bool, error) {
	if it.treeExhaust {
		return btree.KV{}, false, nil
	}
	for it.rawIdx >= len(it.rawBatch) {
		if !it.treeCur.Valid() {
			it.treeExhaust = true
			return btree.KV{}, false, nil
		}
		var bound []byte
		if !it.reverse {
			if it.endKey != nil {
				if it.endInclusive {
					bound = types.PrefixEnd(it.endKey)
				} else {
					bound = it.endKey
				}
			}
		} else {
			bound = it.startKey
		}
		var err error
		it.rawBatch, err = it.treeCur.NextBatch(it.rawBatch, 256, bound, it.reverse)
		if err != nil {
			return btree.KV{}, false, err
		}
		it.rawIdx = 0
		if len(it.rawBatch) == 0 {
			it.treeExhaust = true
			return btree.KV{}, false, nil
		}
	}
	kv := it.rawBatch[it.rawIdx]
	it.rawIdx++
	return kv, true, nil
}

func (it *mvccTableIter) nextCommittedForward() ([]byte, []byte, bool, error) {
	for {
		kv, ok, err := it.pullRaw()
		if err != nil || !ok {
			return nil, nil, false, err
		}
		if len(kv.Key) < 8 {
			continue
		}
		logical, ts := types.SplitVersionedKey(kv.Key)
		if it.endKey != nil {
			cmp := bytes.Compare(logical, it.endKey)
			if cmp > 0 || (cmp == 0 && !it.endInclusive) {
				it.treeExhaust = true
				return nil, nil, false, nil
			}
		}
		if it.fwdSkipKey != nil && bytes.Equal(logical, it.fwdSkipKey) {
			continue
		}
		if ts > it.readTS {
			// Newer than our snapshot: keep looking at older versions of this key.
			continue
		}
		// First version <= readTS is the exact visible version for logical!
		it.fwdSkipKey = append(it.fwdSkipKey[:0], logical...)
		if len(kv.Val) == 0 || kv.Val[0] == mvccTombstone {
			continue
		}
		return append([]byte(nil), logical...), kv.Val[1:], true, nil
	}
}

func (it *mvccTableIter) nextCommittedReverse() ([]byte, []byte, bool, error) {
	for {
		kv, ok, err := it.pullRaw()
		if err != nil {
			return nil, nil, false, err
		}
		if !ok {
			if it.revActive {
				it.revActive = false
				if it.revHasVis && len(it.revBestVal) > 0 && it.revBestVal[0] == mvccLive {
					return it.revKey, it.revBestVal[1:], true, nil
				}
			}
			return nil, nil, false, nil
		}
		if len(kv.Key) < 8 {
			continue
		}
		logical, ts := types.SplitVersionedKey(kv.Key)
		if it.startKey != nil && bytes.Compare(logical, it.startKey) < 0 {
			it.treeExhaust = true
			if it.revActive {
				it.revActive = false
				if it.revHasVis && len(it.revBestVal) > 0 && it.revBestVal[0] == mvccLive {
					return it.revKey, it.revBestVal[1:], true, nil
				}
			}
			return nil, nil, false, nil
		}

		if it.revActive && !bytes.Equal(logical, it.revKey) {
			// Finished previous logicalKey group; emit if visible & live, and start new group!
			emitKey := it.revKey
			emitVal := it.revBestVal
			emitVis := it.revHasVis

			it.revKey = append([]byte(nil), logical...)
			if ts <= it.readTS {
				it.revBestVal = kv.Val
				it.revHasVis = true
			} else {
				it.revBestVal = nil
				it.revHasVis = false
			}

			if emitVis && len(emitVal) > 0 && emitVal[0] == mvccLive {
				return emitKey, emitVal[1:], true, nil
			}
			continue
		}

		if !it.revActive {
			it.revActive = true
			it.revKey = append([]byte(nil), logical...)
			it.revHasVis = false
			it.revBestVal = nil
		}
		// In reverse order, timestamps increase toward the newest visible version!
		if ts <= it.readTS {
			it.revBestVal = kv.Val
			it.revHasVis = true
		}
	}
}

func (it *mvccTableIter) ensureTreePeek() error {
	if it.hasTreePeek {
		return nil
	}
	k, v, ok, err := it.nextCommittedKV()
	if err != nil {
		return err
	}
	if ok {
		it.hasTreePeek = true
		it.treePeekKey = k
		it.treePeekVal = v
	}
	return nil
}

func (it *mvccTableIter) NextBatch(dst []executor.ScanEntry, limit int) ([]executor.ScanEntry, error) {
	dst = dst[:0]
	for len(dst) < limit {
		if err := it.ensureTreePeek(); err != nil {
			return nil, err
		}
		hasOv := it.overlayIdx < len(it.overlay)
		if !it.hasTreePeek && !hasOv {
			break
		}

		var useKey, useTuple []byte
		if it.hasTreePeek && !hasOv {
			useKey, useTuple = it.treePeekKey, it.treePeekVal
			it.hasTreePeek = false
		} else if !it.hasTreePeek && hasOv {
			op := it.overlay[it.overlayIdx]
			it.overlayIdx++
			if op.IsDelete {
				continue
			}
			useKey, useTuple = op.LogicalKey, op.TupleBytes
		} else {
			op := it.overlay[it.overlayIdx]
			cmp := bytes.Compare(it.treePeekKey, op.LogicalKey)
			if it.reverse {
				cmp = -cmp
			}
			if cmp < 0 {
				useKey, useTuple = it.treePeekKey, it.treePeekVal
				it.hasTreePeek = false
			} else if cmp > 0 {
				it.overlayIdx++
				if op.IsDelete {
					continue
				}
				useKey, useTuple = op.LogicalKey, op.TupleBytes
			} else {
				// Same key: tx overlay overrides committed version!
				it.hasTreePeek = false
				it.overlayIdx++
				if op.IsDelete {
					continue
				}
				useKey, useTuple = op.LogicalKey, op.TupleBytes
			}
		}

		row, err := decodeRow(useTuple, it.td, it.projCols)
		if err != nil {
			return nil, err
		}
		var pk []byte
		if it.needPK {
			pk = useKey
		}
		dst = append(dst, executor.ScanEntry{PK: pk, Row: row})
	}
	return dst, nil
}

func (it *mvccTableIter) Close() error { return nil }

// --- Secondary Index MVCC Scanner (with Covering Index fast path!) ---

type mvccIndexIter struct {
	eng          *Engine
	tx           *txn.Tx
	td           *catalog.TableDef
	idx          *catalog.IndexDef
	covering     bool
	projCols     []int
	needPK       bool
	readTS       uint64
	reverse      bool
	startKey     []byte
	endKey       []byte
	endInclusive bool

	// Committed secondary index B+Tree stream
	treeCur     *btree.Cursor
	rawBatch    []btree.KV
	rawIdx      int
	treeExhaust bool
	hasTreePeek bool
	treePeekKey []byte
	revActive   bool
	revKey      []byte
	revBestVal  []byte
	revHasVis   bool
	fwdSkipKey  []byte

	// Uncommitted tx index overlay
	overlay    []txn.IndexWrite
	overlayIdx int

	// Precomputed covering projection map: for each projCols[i], where to read it from decoded (idxVals || pkVals)
	coverSrcIsPK []bool
	coverSrcIdx  []int
}

func (e *Engine) ScanIndex(
	tx *txn.Tx,
	td *catalog.TableDef,
	idx *catalog.IndexDef,
	startKey, endKey []byte,
	endInclusive, reverse, covering bool,
	projCols []int,
	needPK bool,
) (executor.RowIter, error) {
	if tx != nil && !idx.ValidFor(tx.BeginTS) {
		return e.scanIndexFromTable(tx, td, idx, startKey, endKey, endInclusive, reverse, projCols, needPK)
	}
	itree, ok := e.cat.GetIndexTree(idx.ID)
	if !ok {
		return nil, fmt.Errorf("%w: index %s", errRelationDropped, idx.Name)
	}
	if tx != nil {
		tx.RecordTableScan(td.ID)
	}

	it := &mvccIndexIter{
		eng:          e,
		tx:           tx,
		td:           td,
		idx:          idx,
		covering:     covering,
		projCols:     projCols,
		needPK:       needPK,
		readTS:       e.effectiveReadTS(tx),
		reverse:      reverse,
		startKey:     startKey,
		endKey:       endKey,
		endInclusive: endInclusive,
		treeCur:      itree.NewCursor(reverse),
	}

	if covering {
		it.coverSrcIsPK = make([]bool, len(projCols))
		it.coverSrcIdx = make([]int, len(projCols))
		for outI, colIdx := range projCols {
			found := false
			for ii, idxCol := range idx.ColIndices {
				if idxCol == colIdx {
					it.coverSrcIsPK[outI] = false
					it.coverSrcIdx[outI] = ii
					found = true
					break
				}
			}
			if !found {
				for pi, pkCol := range td.PKCols {
					if pkCol == colIdx {
						it.coverSrcIsPK[outI] = true
						it.coverSrcIdx[outI] = pi
						found = true
						break
					}
				}
			}
			if !found {
				it.covering = false
				break
			}
		}
	}

	if tx != nil && tx.IndexWrites != nil {
		if ib, ok := tx.IndexWrites[idx.ID]; ok && len(ib.Ops) > 0 {
			it.overlay = ib.RangeOps(startKey, endKey, endInclusive, reverse)
		}
	}

	if err := initMVCCCursor(it.treeCur, startKey, endKey, endInclusive, reverse); err != nil {
		return nil, err
	}
	return it, nil
}

func (it *mvccIndexIter) pullRaw() (btree.KV, bool, error) {
	if it.treeExhaust {
		return btree.KV{}, false, nil
	}
	for it.rawIdx >= len(it.rawBatch) {
		if !it.treeCur.Valid() {
			it.treeExhaust = true
			return btree.KV{}, false, nil
		}
		var bound []byte
		if !it.reverse {
			if it.endKey != nil {
				if it.endInclusive {
					bound = types.PrefixEnd(it.endKey)
				} else {
					bound = it.endKey
				}
			}
		} else {
			bound = it.startKey
		}
		var err error
		it.rawBatch, err = it.treeCur.NextBatch(it.rawBatch, 256, bound, it.reverse)
		if err != nil {
			return btree.KV{}, false, err
		}
		it.rawIdx = 0
		if len(it.rawBatch) == 0 {
			it.treeExhaust = true
			return btree.KV{}, false, nil
		}
	}
	kv := it.rawBatch[it.rawIdx]
	it.rawIdx++
	return kv, true, nil
}

func (it *mvccIndexIter) nextCommittedKey() ([]byte, bool, error) {
	if !it.reverse {
		for {
			kv, ok, err := it.pullRaw()
			if err != nil || !ok {
				return nil, false, err
			}
			if len(kv.Key) < 8 {
				continue
			}
			logical, ts := types.SplitVersionedKey(kv.Key)
			if it.endKey != nil {
				cmp := bytes.Compare(logical, it.endKey)
				if cmp > 0 || (cmp == 0 && !it.endInclusive) {
					it.treeExhaust = true
					return nil, false, nil
				}
			}
			if it.fwdSkipKey != nil && bytes.Equal(logical, it.fwdSkipKey) {
				continue
			}
			if ts > it.readTS {
				continue
			}
			it.fwdSkipKey = append(it.fwdSkipKey[:0], logical...)
			if len(kv.Val) == 0 || kv.Val[0] == mvccTombstone {
				continue
			}
			return append([]byte(nil), logical...), true, nil
		}
	}

	// Reverse index scan
	for {
		kv, ok, err := it.pullRaw()
		if err != nil {
			return nil, false, err
		}
		if !ok {
			if it.revActive {
				it.revActive = false
				if it.revHasVis && len(it.revBestVal) > 0 && it.revBestVal[0] == mvccLive {
					return it.revKey, true, nil
				}
			}
			return nil, false, nil
		}
		if len(kv.Key) < 8 {
			continue
		}
		logical, ts := types.SplitVersionedKey(kv.Key)
		if it.startKey != nil && bytes.Compare(logical, it.startKey) < 0 {
			it.treeExhaust = true
			if it.revActive {
				it.revActive = false
				if it.revHasVis && len(it.revBestVal) > 0 && it.revBestVal[0] == mvccLive {
					return it.revKey, true, nil
				}
			}
			return nil, false, nil
		}
		if it.revActive && !bytes.Equal(logical, it.revKey) {
			emitKey := it.revKey
			emitVal := it.revBestVal
			emitVis := it.revHasVis
			it.revKey = append([]byte(nil), logical...)
			if ts <= it.readTS {
				it.revBestVal = kv.Val
				it.revHasVis = true
			} else {
				it.revBestVal = nil
				it.revHasVis = false
			}
			if emitVis && len(emitVal) > 0 && emitVal[0] == mvccLive {
				return emitKey, true, nil
			}
			continue
		}
		if !it.revActive {
			it.revActive = true
			it.revKey = append([]byte(nil), logical...)
			it.revHasVis = false
			it.revBestVal = nil
		}
		if ts <= it.readTS {
			it.revBestVal = kv.Val
			it.revHasVis = true
		}
	}
}

func (it *mvccIndexIter) ensureTreePeek() error {
	if it.hasTreePeek {
		return nil
	}
	k, ok, err := it.nextCommittedKey()
	if err != nil {
		return err
	}
	if ok {
		it.hasTreePeek = true
		it.treePeekKey = k
	}
	return nil
}

func (it *mvccIndexIter) NextBatch(dst []executor.ScanEntry, limit int) ([]executor.ScanEntry, error) {
	dst = dst[:0]
	for len(dst) < limit {
		if err := it.ensureTreePeek(); err != nil {
			return nil, err
		}
		hasOv := it.overlayIdx < len(it.overlay)
		if !it.hasTreePeek && !hasOv {
			break
		}

		var idxKey []byte
		if it.hasTreePeek && !hasOv {
			idxKey = it.treePeekKey
			it.hasTreePeek = false
		} else if !it.hasTreePeek && hasOv {
			op := it.overlay[it.overlayIdx]
			it.overlayIdx++
			if op.IsDelete {
				continue
			}
			idxKey = op.LogicalKey
		} else {
			op := it.overlay[it.overlayIdx]
			cmp := bytes.Compare(it.treePeekKey, op.LogicalKey)
			if it.reverse {
				cmp = -cmp
			}
			if cmp < 0 {
				idxKey = it.treePeekKey
				it.hasTreePeek = false
			} else if cmp > 0 {
				it.overlayIdx++
				if op.IsDelete {
					continue
				}
				idxKey = op.LogicalKey
			} else {
				it.hasTreePeek = false
				it.overlayIdx++
				if op.IsDelete {
					continue
				}
				idxKey = op.LogicalKey
			}
		}

		// Decode indexed columns + remaining pkLogicalKey!
		idxVals, pkLogicalKey, err := types.DecodeKey(idxKey, len(it.idx.ColIndices), it.idx.DescFlags)
		if err != nil {
			return nil, err
		}

		if it.covering {
			var pkVals []types.Value
			if !it.td.HasImplicitRowID && len(it.td.PKCols) > 0 {
				pkVals, _, err = types.DecodeKey(pkLogicalKey, len(it.td.PKCols), nil)
				if err != nil {
					return nil, err
				}
			}
			row := make(types.Row, len(it.projCols))
			for i := range it.projCols {
				if it.coverSrcIsPK[i] {
					row[i] = pkVals[it.coverSrcIdx[i]]
				} else {
					row[i] = idxVals[it.coverSrcIdx[i]]
				}
			}
			var pk []byte
			if it.needPK {
				pk = append([]byte(nil), pkLogicalKey...)
			}
			dst = append(dst, executor.ScanEntry{PK: pk, Row: row})
			continue
		}

		// Non-covering: fetch full/projected row from primary table B+Tree at tx's MVCC snapshot!
		row, found, err := it.eng.GetRowByPK(it.tx, it.td, pkLogicalKey, it.projCols)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		var pk []byte
		if it.needPK {
			pk = append([]byte(nil), pkLogicalKey...)
		}
		dst = append(dst, executor.ScanEntry{PK: pk, Row: row})
	}
	return dst, nil
}

func (it *mvccIndexIter) Close() error { return nil }

func decodeRow(raw []byte, td *catalog.TableDef, projCols []int) (types.Row, error) {
	if len(projCols) == 0 {
		return types.Row{}, nil
	}
	if len(projCols) == len(td.Columns) {
		allSequential := true
		for i, ci := range projCols {
			if i != ci {
				allSequential = false
				break
			}
		}
		if allSequential {
			return types.DecodeTuple(raw, td.ColTypes(), td.Defaults(), nil)
		}
	}
	return types.DecodeTupleProjected(raw, td.ColTypes(), td.Defaults(), projCols, nil)
}
