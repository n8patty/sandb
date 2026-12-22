package btree

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"

	"sandb/internal/storage"
)

const (
	// MaxInlineCellPayload limits inline leaf cell size so >= 4 entries always fit per 8KB page.
	MaxInlineCellPayload = 1900

	// MaxKeyLen limits B+Tree key size so internal pages always have high fanout (>= 4 keys/page).
	MaxKeyLen = 1800

	leafFlagInline   uint8 = 0
	leafFlagOverflow uint8 = 1
)

var (
	ErrKeyTooLarge = errors.New("btree key exceeds maximum length")
	ErrKeyNotFound = errors.New("key not found")
	// ErrTreeDropped is returned to readers whose tree was dropped by concurrent DDL.
	ErrTreeDropped = errors.New("btree was dropped")
)

// BTree is a disk-backed B+Tree operating on arbitrary comparable []byte keys and []byte values.
// It supports overflow chains for arbitrarily large values, doubly-linked leaves for forward
// and reverse range scans, and optimistic-versioned concurrent reads.
type BTree struct {
	mu       sync.RWMutex
	bp       *storage.BufferPool
	rootID   storage.PageID
	writeGen uint64
}

// Create allocates a new empty B+Tree with a fresh leaf root page.
func Create(bp *storage.BufferPool) (*BTree, error) {
	f, err := bp.NewPage(storage.PageTypeBTreeLeaf)
	if err != nil {
		return nil, err
	}
	rootID := f.PageID()
	bp.Unpin(f, true)
	return &BTree{
		bp:     bp,
		rootID: rootID,
	}, nil
}

// Open attaches to an existing B+Tree rooted at rootID.
func Open(bp *storage.BufferPool, rootID storage.PageID) *BTree {
	return &BTree{
		bp:     bp,
		rootID: rootID,
	}
}

// RootPageID returns the current root page ID (which may change when the root splits or collapses).
func (t *BTree) RootPageID() storage.PageID {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.rootID
}

// Get retrieves a copy of the value for key, or (nil, false, nil) if not found.
func (t *BTree) Get(key []byte) ([]byte, bool, error) {
	t.mu.RLock()
	defer t.mu.RUnlock()

	leafID, err := t.findLeafLocked(key)
	if err != nil {
		return nil, false, err
	}
	f, err := t.bp.FetchPage(leafID)
	if err != nil {
		return nil, false, err
	}
	defer t.bp.Unpin(f, false)

	idx, found := searchLeaf(&f.Data, key)
	if !found {
		return nil, false, nil
	}
	val, err := t.readLeafValueLocked(f.Data.Cell(idx))
	if err != nil {
		return nil, false, err
	}
	return val, true, nil
}

// GetAtOrAfter finds the smallest key >= seekKey (within the same logicalPrefix if non-nil)
// in a single RLock + single tree traversal! Used by MVCC GetRowByPK for O(log N) lookups.
func (t *BTree) GetAtOrAfter(seekKey, logicalPrefix []byte) ([]byte, []byte, bool, error) {
	t.mu.RLock()
	defer t.mu.RUnlock()

	leafID, err := t.findLeafLocked(seekKey)
	if err != nil {
		return nil, nil, false, err
	}
	for leafID != storage.InvalidPageID {
		f, err := t.bp.FetchPage(leafID)
		if err != nil {
			return nil, nil, false, err
		}
		idx, _ := searchLeaf(&f.Data, seekKey)
		if idx < f.Data.SlotCount() {
			cell := f.Data.Cell(idx)
			k := leafCellKey(cell)
			if logicalPrefix != nil && !bytes.HasPrefix(k, logicalPrefix) {
				t.bp.Unpin(f, false)
				return nil, nil, false, nil
			}
			kCopy := append([]byte(nil), k...)
			val, err := t.readLeafValueLocked(cell)
			t.bp.Unpin(f, false)
			if err != nil {
				return nil, nil, false, err
			}
			return kCopy, val, true, nil
		}
		next := f.Data.RightSibling()
		t.bp.Unpin(f, false)
		leafID = next
	}
	return nil, nil, false, nil
}

// PutVersioned inserts versioned key -> val and checks in-place on the pinned leaf whether
// older superseded versions of logicalPrefix exist at or below gcWatermark (avoiding any
// extra B+Tree traversal on fresh inserts!).
func (t *BTree) PutVersioned(physKey, val, logicalPrefix []byte, gcWatermark uint64) error {
	if len(physKey) > MaxKeyLen {
		return fmt.Errorf("%w: %d > %d", ErrKeyTooLarge, len(physKey), MaxKeyLen)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.writeGen++

	cell, err := t.encodeLeafCellLocked(physKey, val)
	if err != nil {
		return err
	}

	var path []pathEntry
	leafID, err := t.findLeafWithPathLocked(physKey, &path)
	if err != nil {
		return err
	}

	f, err := t.bp.FetchPage(leafID)
	if err != nil {
		return err
	}

	idx, found := searchLeaf(&f.Data, physKey)
	if found {
		oldOverflow := leafCellOverflowPage(f.Data.Cell(idx))
		if f.Data.UpdateSlot(idx, cell) {
			t.bp.Unpin(f, true)
			if oldOverflow != storage.InvalidPageID {
				t.freeOverflowChainLocked(oldOverflow)
			}
			return nil
		}
		f.Data.DeleteSlot(idx)
		if oldOverflow != storage.InvalidPageID {
			t.freeOverflowChainLocked(oldOverflow)
		}
	}

	// Fast in-page eager GC check BEFORE/AFTER inserting when slot fits:
	// If gcWatermark > 0 and there are >= 2 existing older versions on this same leaf sharing logicalPrefix,
	// prune the strictly older dead versions right here with ZERO extra page fetches!
	if f.Data.InsertSlotAt(idx, cell) {
		if gcWatermark > 0 && len(logicalPrefix) > 0 {
			seenAtOrBelow := false
			// Scan slots immediately following idx on the same pinned leaf.
			for j := idx + 1; j < f.Data.SlotCount(); {
				c := f.Data.Cell(j)
				k := leafCellKey(c)
				if len(k) != len(logicalPrefix)+8 || !bytes.HasPrefix(k, logicalPrefix) {
					break
				}
				ts := ^binary.BigEndian.Uint64(k[len(logicalPrefix):])
				if ts <= gcWatermark {
					if seenAtOrBelow {
						// Strictly superseded by an already-visible version <= gcWatermark -> delete in place!
						ov := leafCellOverflowPage(c)
						f.Data.DeleteSlot(j)
						if ov != storage.InvalidPageID {
							t.freeOverflowChainLocked(ov)
						}
						continue
					}
					seenAtOrBelow = true
				}
				j++
			}
		}
		t.bp.Unpin(f, true)
		return nil
	}

	// Leaf full: split leaf and propagate separator upward.
	sepKey, rightID, err := t.splitLeafLocked(f, idx, cell)
	t.bp.Unpin(f, true)
	if err != nil {
		return err
	}
	return t.insertIntoParentLocked(path, leafID, sepKey, rightID)
}

// GetPrefixFirst seeks to the first key >= prefix that starts with prefix,
// returning copies of (key, value, true, nil), or (nil, nil, false, nil) if none matches.
func (t *BTree) GetPrefixFirst(prefix []byte) ([]byte, []byte, bool, error) {
	t.mu.RLock()
	defer t.mu.RUnlock()

	leafID, err := t.findLeafLocked(prefix)
	if err != nil {
		return nil, nil, false, err
	}
	for leafID != storage.InvalidPageID {
		f, err := t.bp.FetchPage(leafID)
		if err != nil {
			return nil, nil, false, err
		}
		idx, _ := searchLeaf(&f.Data, prefix)
		if idx < f.Data.SlotCount() {
			cell := f.Data.Cell(idx)
			k := leafCellKey(cell)
			if !bytes.HasPrefix(k, prefix) {
				t.bp.Unpin(f, false)
				return nil, nil, false, nil
			}
			kCopy := append([]byte(nil), k...)
			val, err := t.readLeafValueLocked(cell)
			t.bp.Unpin(f, false)
			if err != nil {
				return nil, nil, false, err
			}
			return kCopy, val, true, nil
		}
		next := f.Data.RightSibling()
		t.bp.Unpin(f, false)
		leafID = next
	}
	return nil, nil, false, nil
}

// Put inserts or updates key -> val.
func (t *BTree) Put(key, val []byte) error {
	if len(key) > MaxKeyLen {
		return fmt.Errorf("%w: %d > %d", ErrKeyTooLarge, len(key), MaxKeyLen)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.writeGen++

	cell, err := t.encodeLeafCellLocked(key, val)
	if err != nil {
		return err
	}

	var path []pathEntry
	leafID, err := t.findLeafWithPathLocked(key, &path)
	if err != nil {
		return err
	}

	f, err := t.bp.FetchPage(leafID)
	if err != nil {
		return err
	}

	idx, found := searchLeaf(&f.Data, key)
	if found {
		// Free any previous overflow chain before replacing!
		oldCell := f.Data.Cell(idx)
		oldOverflow := leafCellOverflowPage(oldCell)

		if f.Data.UpdateSlot(idx, cell) {
			t.bp.Unpin(f, true)
			if oldOverflow != storage.InvalidPageID {
				t.freeOverflowChainLocked(oldOverflow)
			}
			return nil
		}
		// Could not update in place -> delete old slot, insert new cell via split.
		f.Data.DeleteSlot(idx)
		if oldOverflow != storage.InvalidPageID {
			t.freeOverflowChainLocked(oldOverflow)
		}
	}

	if f.Data.InsertSlotAt(idx, cell) {
		t.bp.Unpin(f, true)
		return nil
	}

	// Leaf is full: split leaf and propagate separator upward.
	sepKey, rightID, err := t.splitLeafLocked(f, idx, cell)
	t.bp.Unpin(f, true)
	if err != nil {
		return err
	}

	return t.insertIntoParentLocked(path, leafID, sepKey, rightID)
}

// Delete removes key from the B+Tree. Returns true if the key existed.
func (t *BTree) Delete(key []byte) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	var path []pathEntry
	leafID, err := t.findLeafWithPathLocked(key, &path)
	if err != nil {
		return false, err
	}

	f, err := t.bp.FetchPage(leafID)
	if err != nil {
		return false, err
	}

	idx, found := searchLeaf(&f.Data, key)
	if !found {
		t.bp.Unpin(f, false)
		return false, nil
	}

	t.writeGen++
	oldOverflow := leafCellOverflowPage(f.Data.Cell(idx))
	f.Data.DeleteSlot(idx)
	if oldOverflow != storage.InvalidPageID {
		t.freeOverflowChainLocked(oldOverflow)
	}

	empty := f.Data.SlotCount() == 0
	leftSib := f.Data.LeftSibling()
	rightSib := f.Data.RightSibling()
	t.bp.Unpin(f, true)

	if empty && len(path) > 0 {
		if err := t.unlinkAndRemoveEmptyLeafLocked(path, leafID, leftSib, rightSib); err != nil {
			return true, err
		}
	}
	return true, nil
}

// Drop frees every page (internal, leaf, overflow) belonging to this B+Tree.
func (t *BTree) Drop() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.writeGen++
	if t.rootID == storage.InvalidPageID {
		return nil
	}
	err := t.dropSubtreeLocked(t.rootID)
	t.rootID = storage.InvalidPageID
	return err
}

func (t *BTree) dropSubtreeLocked(pid storage.PageID) error {
	f, err := t.bp.FetchPage(pid)
	if err != nil {
		return err
	}
	typ := f.Data.Type()
	sc := f.Data.SlotCount()

	var children []storage.PageID
	var overflows []storage.PageID
	if typ == storage.PageTypeBTreeInternal {
		children = make([]storage.PageID, 0, sc+1)
		for i := 0; i < sc; i++ {
			children = append(children, internalCellLeftChild(f.Data.Cell(i)))
		}
		if r := f.Data.RightSibling(); r != storage.InvalidPageID {
			children = append(children, r)
		}
	} else if typ == storage.PageTypeBTreeLeaf {
		for i := 0; i < sc; i++ {
			if ov := leafCellOverflowPage(f.Data.Cell(i)); ov != storage.InvalidPageID {
				overflows = append(overflows, ov)
			}
		}
	}
	t.bp.Unpin(f, false)

	for _, c := range children {
		if err := t.dropSubtreeLocked(c); err != nil {
			return err
		}
	}
	for _, ov := range overflows {
		t.freeOverflowChainLocked(ov)
	}
	t.bp.FreePage(pid)
	return nil
}

type pathEntry struct {
	pageID   storage.PageID
	childIdx int // slot index in parent, or SlotCount if RightSibling
}

func (t *BTree) findLeafLocked(key []byte) (storage.PageID, error) {
	cur := t.rootID
	if cur == storage.InvalidPageID {
		return storage.InvalidPageID, ErrTreeDropped
	}
	for {
		f, err := t.bp.FetchPage(cur)
		if err != nil {
			return storage.InvalidPageID, err
		}
		if f.Data.Type() == storage.PageTypeBTreeLeaf {
			t.bp.Unpin(f, false)
			return cur, nil
		}
		childIdx := searchInternal(&f.Data, key)
		next := internalChildAt(&f.Data, childIdx)
		t.bp.Unpin(f, false)
		cur = next
	}
}

func (t *BTree) findLeafWithPathLocked(key []byte, path *[]pathEntry) (storage.PageID, error) {
	cur := t.rootID
	if cur == storage.InvalidPageID {
		return storage.InvalidPageID, ErrTreeDropped
	}
	for {
		f, err := t.bp.FetchPage(cur)
		if err != nil {
			return storage.InvalidPageID, err
		}
		if f.Data.Type() == storage.PageTypeBTreeLeaf {
			t.bp.Unpin(f, false)
			return cur, nil
		}
		childIdx := searchInternal(&f.Data, key)
		next := internalChildAt(&f.Data, childIdx)
		t.bp.Unpin(f, false)
		*path = append(*path, pathEntry{pageID: cur, childIdx: childIdx})
		cur = next
	}
}

func (t *BTree) findLeftmostLeafLocked() (storage.PageID, error) {
	cur := t.rootID
	if cur == storage.InvalidPageID {
		return storage.InvalidPageID, ErrTreeDropped
	}
	for {
		f, err := t.bp.FetchPage(cur)
		if err != nil {
			return storage.InvalidPageID, err
		}
		if f.Data.Type() == storage.PageTypeBTreeLeaf {
			t.bp.Unpin(f, false)
			return cur, nil
		}
		next := internalChildAt(&f.Data, 0)
		t.bp.Unpin(f, false)
		cur = next
	}
}

func (t *BTree) findRightmostLeafLocked() (storage.PageID, error) {
	cur := t.rootID
	if cur == storage.InvalidPageID {
		return storage.InvalidPageID, ErrTreeDropped
	}
	for {
		f, err := t.bp.FetchPage(cur)
		if err != nil {
			return storage.InvalidPageID, err
		}
		if f.Data.Type() == storage.PageTypeBTreeLeaf {
			t.bp.Unpin(f, false)
			return cur, nil
		}
		next := f.Data.RightSibling()
		t.bp.Unpin(f, false)
		cur = next
	}
}

// splitLeafLocked splits full leaf frame leftFrame while inserting newCell at insertIdx.
// Returns (promotedSepKey, rightPageID, error).
func (t *BTree) splitLeafLocked(leftFrame *storage.Frame, insertIdx int, newCell []byte) ([]byte, storage.PageID, error) {
	sc := leftFrame.Data.SlotCount()
	total := sc + 1

	// Gather all cells in sorted order (copying out before mutating leftFrame).
	allCells := make([][]byte, total)
	for i := 0; i < insertIdx; i++ {
		c := leftFrame.Data.Cell(i)
		cp := make([]byte, len(c))
		copy(cp, c)
		allCells[i] = cp
	}
	allCells[insertIdx] = newCell
	for i := insertIdx; i < sc; i++ {
		c := leftFrame.Data.Cell(i)
		cp := make([]byte, len(c))
		copy(cp, c)
		allCells[i+1] = cp
	}

	// Pick byte-balanced split point (keep both halves non-empty).
	totalBytes := 0
	for _, c := range allCells {
		totalBytes += len(c) + storage.SlotSize
	}
	halfBytes := totalBytes / 2
	splitAt := 1
	acc := len(allCells[0]) + storage.SlotSize
	for splitAt < total-1 && acc < halfBytes {
		acc += len(allCells[splitAt]) + storage.SlotSize
		splitAt++
	}

	rightFrame, err := t.bp.NewPage(storage.PageTypeBTreeLeaf)
	if err != nil {
		return nil, storage.InvalidPageID, err
	}
	rightID := rightFrame.PageID()
	oldRight := leftFrame.Data.RightSibling()

	// Link doubly-linked leaf chain: left <-> right <-> oldRight.
	rightFrame.Data.SetLeftSibling(leftFrame.PageID())
	rightFrame.Data.SetRightSibling(oldRight)
	leftFrame.Data.SetRightSibling(rightID)

	if oldRight != storage.InvalidPageID {
		oldRightFrame, err := t.bp.FetchPage(oldRight)
		if err != nil {
			t.bp.Unpin(rightFrame, true)
			return nil, storage.InvalidPageID, err
		}
		oldRightFrame.Data.SetLeftSibling(rightID)
		t.bp.Unpin(oldRightFrame, true)
	}

	// Rebuild left and right leaves.
	leftFrame.Data.ResetSlots()
	for i := 0; i < splitAt; i++ {
		if !leftFrame.Data.InsertSlotAt(i, allCells[i]) {
			t.bp.Unpin(rightFrame, true)
			return nil, storage.InvalidPageID, errors.New("btree split: left leaf overflow")
		}
	}
	for i := splitAt; i < total; i++ {
		if !rightFrame.Data.InsertSlotAt(i-splitAt, allCells[i]) {
			t.bp.Unpin(rightFrame, true)
			return nil, storage.InvalidPageID, errors.New("btree split: right leaf overflow")
		}
	}

	sepKey := append([]byte(nil), leafCellKey(allCells[splitAt])...)
	t.bp.Unpin(rightFrame, true)
	return sepKey, rightID, nil
}

func (t *BTree) insertIntoParentLocked(path []pathEntry, leftID storage.PageID, sepKey []byte, rightID storage.PageID) error {
	if len(path) == 0 {
		// Split the root -> allocate new internal root page!
		newRoot, err := t.bp.NewPage(storage.PageTypeBTreeInternal)
		if err != nil {
			return err
		}
		cell := encodeInternalCell(leftID, sepKey)
		newRoot.Data.InsertSlotAt(0, cell)
		newRoot.Data.SetRightSibling(rightID)
		t.rootID = newRoot.PageID()
		t.bp.Unpin(newRoot, true)
		return nil
	}

	parentEntry := path[len(path)-1]
	parentPath := path[:len(path)-1]

	pf, err := t.bp.FetchPage(parentEntry.pageID)
	if err != nil {
		return err
	}

	sc := pf.Data.SlotCount()
	insertIdx := parentEntry.childIdx
	newCell := encodeInternalCell(leftID, sepKey)

	// Point the slot previously referencing leftID to rightID, and insert (leftID, sepKey) before it.
	if insertIdx < sc {
		// Replace leftChild pointer in slot[insertIdx] with rightID.
		setInternalCellLeftChild(pf.Data.Cell(insertIdx), rightID)
	} else {
		pf.Data.SetRightSibling(rightID)
	}

	if pf.Data.InsertSlotAt(insertIdx, newCell) {
		t.bp.Unpin(pf, true)
		return nil
	}

	// Internal node is full: split internal node and propagate upward!
	promotedKey, newRightID, err := t.splitInternalLocked(pf, insertIdx, newCell)
	t.bp.Unpin(pf, true)
	if err != nil {
		return err
	}
	return t.insertIntoParentLocked(parentPath, parentEntry.pageID, promotedKey, newRightID)
}

func (t *BTree) splitInternalLocked(leftFrame *storage.Frame, insertIdx int, newCell []byte) ([]byte, storage.PageID, error) {
	sc := leftFrame.Data.SlotCount()
	total := sc + 1
	oldRightChild := leftFrame.Data.RightSibling()

	allCells := make([][]byte, total)
	for i := 0; i < insertIdx; i++ {
		c := leftFrame.Data.Cell(i)
		cp := make([]byte, len(c))
		copy(cp, c)
		allCells[i] = cp
	}
	allCells[insertIdx] = newCell
	for i := insertIdx; i < sc; i++ {
		c := leftFrame.Data.Cell(i)
		cp := make([]byte, len(c))
		copy(cp, c)
		allCells[i+1] = cp
	}

	// Split by bytes, not by cell count: keys vary from a few bytes to MaxKeyLen, and an
	// even count can leave one half larger than a page.
	totalBytes := 0
	for _, c := range allCells {
		totalBytes += len(c) + storage.SlotSize
	}
	mid, leftBytes := 0, 0
	for mid < total-2 && (mid == 0 || leftBytes+len(allCells[mid])/2 < totalBytes/2) {
		leftBytes += len(allCells[mid]) + storage.SlotSize
		mid++
	}
	promotedKey := append([]byte(nil), internalCellKey(allCells[mid])...)
	leftRightChild := internalCellLeftChild(allCells[mid])

	rightFrame, err := t.bp.NewPage(storage.PageTypeBTreeInternal)
	if err != nil {
		return nil, storage.InvalidPageID, err
	}
	rightID := rightFrame.PageID()

	leftFrame.Data.ResetSlots()
	leftFrame.Data.SetRightSibling(leftRightChild)
	for i := 0; i < mid; i++ {
		if !leftFrame.Data.InsertSlotAt(i, allCells[i]) {
			t.bp.Unpin(rightFrame, true)
			return nil, storage.InvalidPageID, errors.New("btree split: left internal overflow")
		}
	}

	rightFrame.Data.SetRightSibling(oldRightChild)
	for i := mid + 1; i < total; i++ {
		if !rightFrame.Data.InsertSlotAt(i-(mid+1), allCells[i]) {
			t.bp.Unpin(rightFrame, true)
			return nil, storage.InvalidPageID, errors.New("btree split: right internal overflow")
		}
	}

	t.bp.Unpin(rightFrame, true)
	return promotedKey, rightID, nil
}

func (t *BTree) unlinkAndRemoveEmptyLeafLocked(path []pathEntry, leafID, leftSib, rightSib storage.PageID) error {
	// Unlink leaf from sibling chain.
	if leftSib != storage.InvalidPageID {
		lf, err := t.bp.FetchPage(leftSib)
		if err != nil {
			return err
		}
		lf.Data.SetRightSibling(rightSib)
		t.bp.Unpin(lf, true)
	}
	if rightSib != storage.InvalidPageID {
		rf, err := t.bp.FetchPage(rightSib)
		if err != nil {
			return err
		}
		rf.Data.SetLeftSibling(leftSib)
		t.bp.Unpin(rf, true)
	}
	t.bp.FreePage(leafID)

	return t.removeChildFromParentLocked(path)
}

func (t *BTree) removeChildFromParentLocked(path []pathEntry) error {
	if len(path) == 0 {
		return nil
	}
	entry := path[len(path)-1]
	parentPath := path[:len(path)-1]

	pf, err := t.bp.FetchPage(entry.pageID)
	if err != nil {
		return err
	}

	sc := pf.Data.SlotCount()
	if entry.childIdx < sc {
		pf.Data.DeleteSlot(entry.childIdx)
	} else {
		// Removed RightSibling: promote last slot's leftChild to RightSibling and delete last slot.
		if sc > 0 {
			lastChild := internalCellLeftChild(pf.Data.Cell(sc - 1))
			pf.Data.SetRightSibling(lastChild)
			pf.Data.DeleteSlot(sc - 1)
		} else {
			pf.Data.SetRightSibling(storage.InvalidPageID)
		}
	}

	remainingSlots := pf.Data.SlotCount()
	onlyChild := pf.Data.RightSibling()
	t.bp.Unpin(pf, true)

	// If internal page now has 0 separator keys, collapse it into its single remaining child!
	if remainingSlots == 0 {
		if len(parentPath) == 0 {
			// Parent is root: promote onlyChild to new root and free old root.
			if onlyChild != storage.InvalidPageID {
				t.rootID = onlyChild
				t.bp.FreePage(entry.pageID)
			}
			return nil
		}
		// Replace pointer to entry.pageID in grandparent with onlyChild, then free entry.pageID.
		gpEntry := parentPath[len(parentPath)-1]
		gpf, err := t.bp.FetchPage(gpEntry.pageID)
		if err != nil {
			return err
		}
		if onlyChild != storage.InvalidPageID {
			if gpEntry.childIdx < gpf.Data.SlotCount() {
				setInternalCellLeftChild(gpf.Data.Cell(gpEntry.childIdx), onlyChild)
			} else {
				gpf.Data.SetRightSibling(onlyChild)
			}
			t.bp.Unpin(gpf, true)
			t.bp.FreePage(entry.pageID)
			return nil
		}
		t.bp.Unpin(gpf, false)
		t.bp.FreePage(entry.pageID)
		return t.removeChildFromParentLocked(parentPath)
	}
	return nil
}

// --- Cell Encoding / Decoding & Overflow Helpers ---

func (t *BTree) encodeLeafCellLocked(key, val []byte) ([]byte, error) {
	if 3+len(key)+len(val) <= MaxInlineCellPayload {
		cell := make([]byte, 3+len(key)+len(val))
		binary.LittleEndian.PutUint16(cell[0:2], uint16(len(key)))
		cell[2] = leafFlagInline
		copy(cell[3:3+len(key)], key)
		copy(cell[3+len(key):], val)
		return cell, nil
	}

	// Spill value to overflow page chain.
	firstOv, err := t.writeOverflowChainLocked(val)
	if err != nil {
		return nil, err
	}
	cell := make([]byte, 3+len(key)+8)
	binary.LittleEndian.PutUint16(cell[0:2], uint16(len(key)))
	cell[2] = leafFlagOverflow
	copy(cell[3:3+len(key)], key)
	binary.LittleEndian.PutUint32(cell[3+len(key):], uint32(firstOv))
	binary.LittleEndian.PutUint32(cell[3+len(key)+4:], uint32(len(val)))
	return cell, nil
}

func leafCellKey(cell []byte) []byte {
	kLen := int(binary.LittleEndian.Uint16(cell[0:2]))
	return cell[3 : 3+kLen]
}

func leafCellOverflowPage(cell []byte) storage.PageID {
	if cell[2] != leafFlagOverflow {
		return storage.InvalidPageID
	}
	kLen := int(binary.LittleEndian.Uint16(cell[0:2]))
	return storage.PageID(binary.LittleEndian.Uint32(cell[3+kLen:]))
}

func (t *BTree) readLeafValueLocked(cell []byte) ([]byte, error) {
	kLen := int(binary.LittleEndian.Uint16(cell[0:2]))
	if cell[2] == leafFlagInline {
		raw := cell[3+kLen:]
		out := make([]byte, len(raw))
		copy(out, raw)
		return out, nil
	}
	firstOv := storage.PageID(binary.LittleEndian.Uint32(cell[3+kLen:]))
	totalLen := int(binary.LittleEndian.Uint32(cell[3+kLen+4:]))
	return t.readOverflowChainLocked(firstOv, totalLen)
}

func (t *BTree) writeOverflowChainLocked(val []byte) (storage.PageID, error) {
	var firstID storage.PageID
	var prevFrame *storage.Frame
	rem := val

	for len(rem) > 0 {
		f, err := t.bp.NewPage(storage.PageTypeOverflow)
		if err != nil {
			if prevFrame != nil {
				t.bp.Unpin(prevFrame, true)
			}
			if firstID != storage.InvalidPageID {
				t.freeOverflowChainLocked(firstID)
			}
			return storage.InvalidPageID, err
		}
		chunk := len(rem)
		if chunk > storage.OverflowPayloadCap {
			chunk = storage.OverflowPayloadCap
		}
		copy(f.Data[storage.PageHeaderSize:storage.PageHeaderSize+chunk], rem[:chunk])
		f.Data.SetExtra(uint32(chunk))
		f.Data.SetRightSibling(storage.InvalidPageID)

		if prevFrame != nil {
			prevFrame.Data.SetRightSibling(f.PageID())
			t.bp.Unpin(prevFrame, true)
		} else {
			firstID = f.PageID()
		}
		prevFrame = f
		rem = rem[chunk:]
	}
	if prevFrame != nil {
		t.bp.Unpin(prevFrame, true)
	}
	return firstID, nil
}

func (t *BTree) readOverflowChainLocked(firstID storage.PageID, totalLen int) ([]byte, error) {
	out := make([]byte, 0, totalLen)
	cur := firstID
	for cur != storage.InvalidPageID && len(out) < totalLen {
		f, err := t.bp.FetchPage(cur)
		if err != nil {
			return nil, err
		}
		n := int(f.Data.Extra())
		if n > storage.OverflowPayloadCap {
			n = storage.OverflowPayloadCap
		}
		out = append(out, f.Data[storage.PageHeaderSize:storage.PageHeaderSize+n]...)
		next := f.Data.RightSibling()
		t.bp.Unpin(f, false)
		cur = next
	}
	return out, nil
}

func (t *BTree) freeOverflowChainLocked(firstID storage.PageID) {
	cur := firstID
	for cur != storage.InvalidPageID {
		f, err := t.bp.FetchPage(cur)
		if err != nil {
			return
		}
		next := f.Data.RightSibling()
		t.bp.Unpin(f, false)
		t.bp.FreePage(cur)
		cur = next
	}
}

func encodeInternalCell(leftChild storage.PageID, sepKey []byte) []byte {
	cell := make([]byte, 4+len(sepKey))
	binary.LittleEndian.PutUint32(cell[0:4], uint32(leftChild))
	copy(cell[4:], sepKey)
	return cell
}

func internalCellLeftChild(cell []byte) storage.PageID {
	return storage.PageID(binary.LittleEndian.Uint32(cell[0:4]))
}

func setInternalCellLeftChild(cell []byte, child storage.PageID) {
	binary.LittleEndian.PutUint32(cell[0:4], uint32(child))
}

func internalCellKey(cell []byte) []byte {
	return cell[4:]
}

func internalChildAt(p *storage.Page, idx int) storage.PageID {
	if idx < p.SlotCount() {
		return internalCellLeftChild(p.Cell(idx))
	}
	return p.RightSibling()
}

// searchLeaf performs binary search on leaf slots.
// Returns (idx, true) if exact match found, or (insertIdx, false) for first key > target.
func searchLeaf(p *storage.Page, key []byte) (int, bool) {
	lo, hi := 0, p.SlotCount()
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		cmp := bytes.Compare(leafCellKey(p.Cell(mid)), key)
		if cmp < 0 {
			lo = mid + 1
		} else if cmp > 0 {
			hi = mid
		} else {
			return mid, true
		}
	}
	return lo, false
}

// searchInternal finds the child index for key: smallest i where key < sepKey[i], or SlotCount.
func searchInternal(p *storage.Page, key []byte) int {
	lo, hi := 0, p.SlotCount()
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if bytes.Compare(key, internalCellKey(p.Cell(mid))) < 0 {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo
}
