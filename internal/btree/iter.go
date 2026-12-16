package btree

import (
	"bytes"

	"sandb/internal/storage"
)

// KV represents one key/value pair yielded by a B+Tree cursor.
type KV struct {
	Key []byte
	Val []byte
}

type cursorSeekMode uint8

const (
	seekNone cursorSeekMode = iota
	seekFirst
	seekLast
	seekForward
	seekReverse
)

// Cursor iterates forward or backward across a B+Tree in bounded batches.
// It uses optimistic write-generation tracking so tree read locks are NEVER held
// across caller processing, avoiding writer starvation while maintaining leaf-scan speed.
type Cursor struct {
	tree    *BTree
	reverse bool

	leafID        storage.PageID
	slotIdx       int
	writeGen      uint64
	lastKey       []byte
	seekMode      cursorSeekMode
	seekTarget    []byte
	seekExclusive bool
	valid         bool
	started       bool
}

// NewCursor creates a forward (reverse=false) or backward (reverse=true) cursor on tree.
func (t *BTree) NewCursor(reverse bool) *Cursor {
	return &Cursor{
		tree:    t,
		reverse: reverse,
	}
}

// SeekFirst positions the cursor at the smallest key in the tree.
func (c *Cursor) SeekFirst() error {
	c.tree.mu.RLock()
	defer c.tree.mu.RUnlock()
	c.seekMode = seekFirst
	c.seekTarget = nil
	c.seekExclusive = false
	c.lastKey = nil
	c.reverse = false
	return c.seekFirstLocked()
}

func (c *Cursor) seekFirstLocked() error {
	leafID, err := c.tree.findLeftmostLeafLocked()
	if err != nil {
		return err
	}
	c.writeGen = c.tree.writeGen
	c.started = true

	// Advance past any empty leaf if needed.
	for leafID != storage.InvalidPageID {
		f, err := c.tree.bp.FetchPage(leafID)
		if err != nil {
			return err
		}
		if f.Data.SlotCount() > 0 {
			c.leafID = leafID
			c.slotIdx = 0
			c.valid = true
			c.tree.bp.Unpin(f, false)
			return nil
		}
		next := f.Data.RightSibling()
		c.tree.bp.Unpin(f, false)
		leafID = next
	}
	c.valid = false
	return nil
}

// SeekLast positions the cursor at the largest key in the tree (for reverse scans).
func (c *Cursor) SeekLast() error {
	c.tree.mu.RLock()
	defer c.tree.mu.RUnlock()
	c.seekMode = seekLast
	c.seekTarget = nil
	c.seekExclusive = false
	c.lastKey = nil
	c.reverse = true
	return c.seekLastLocked()
}

func (c *Cursor) seekLastLocked() error {
	leafID, err := c.tree.findRightmostLeafLocked()
	if err != nil {
		return err
	}
	c.writeGen = c.tree.writeGen
	c.started = true

	for leafID != storage.InvalidPageID {
		f, err := c.tree.bp.FetchPage(leafID)
		if err != nil {
			return err
		}
		if sc := f.Data.SlotCount(); sc > 0 {
			c.leafID = leafID
			c.slotIdx = sc - 1
			c.valid = true
			c.tree.bp.Unpin(f, false)
			return nil
		}
		prev := f.Data.LeftSibling()
		c.tree.bp.Unpin(f, false)
		leafID = prev
	}
	c.valid = false
	return nil
}

// Seek positions a forward cursor at the smallest key >= target.
func (c *Cursor) Seek(target []byte) error {
	c.tree.mu.RLock()
	defer c.tree.mu.RUnlock()
	c.reverse = false
	c.lastKey = nil
	c.seekMode = seekForward
	c.seekTarget = append([]byte(nil), target...)
	c.seekExclusive = false
	return c.seekForwardLocked(target)
}

func (c *Cursor) seekForwardLocked(target []byte) error {
	leafID, err := c.tree.findLeafLocked(target)
	if err != nil {
		return err
	}
	c.writeGen = c.tree.writeGen
	c.started = true

	for leafID != storage.InvalidPageID {
		f, err := c.tree.bp.FetchPage(leafID)
		if err != nil {
			return err
		}
		idx, _ := searchLeaf(&f.Data, target)
		if idx < f.Data.SlotCount() {
			c.leafID = leafID
			c.slotIdx = idx
			c.valid = true
			c.tree.bp.Unpin(f, false)
			return nil
		}
		next := f.Data.RightSibling()
		c.tree.bp.Unpin(f, false)
		leafID = next
	}
	c.valid = false
	return nil
}

// SeekForPrev positions a reverse cursor at the largest key <= target (or < target if exclusive).
func (c *Cursor) SeekForPrev(target []byte, exclusive bool) error {
	c.tree.mu.RLock()
	defer c.tree.mu.RUnlock()
	c.reverse = true
	c.lastKey = nil
	c.seekMode = seekReverse
	c.seekTarget = append([]byte(nil), target...)
	c.seekExclusive = exclusive
	return c.seekReverseLocked(target, exclusive)
}

func (c *Cursor) seekReverseLocked(target []byte, exclusive bool) error {
	leafID, err := c.tree.findLeafLocked(target)
	if err != nil {
		return err
	}
	c.writeGen = c.tree.writeGen
	c.started = true

	for leafID != storage.InvalidPageID {
		f, err := c.tree.bp.FetchPage(leafID)
		if err != nil {
			return err
		}
		idx, found := searchLeaf(&f.Data, target)
		if found && !exclusive {
			c.leafID = leafID
			c.slotIdx = idx
			c.valid = true
			c.tree.bp.Unpin(f, false)
			return nil
		}
		if idx > 0 {
			c.leafID = leafID
			c.slotIdx = idx - 1
			c.valid = true
			c.tree.bp.Unpin(f, false)
			return nil
		}
		prev := f.Data.LeftSibling()
		c.tree.bp.Unpin(f, false)
		if prev == storage.InvalidPageID {
			c.valid = false
			return nil
		}
		// Move to last slot of previous leaf.
		pf, err := c.tree.bp.FetchPage(prev)
		if err != nil {
			return err
		}
		for pf.Data.SlotCount() == 0 {
			prev2 := pf.Data.LeftSibling()
			c.tree.bp.Unpin(pf, false)
			if prev2 == storage.InvalidPageID {
				c.valid = false
				return nil
			}
			prev = prev2
			pf, err = c.tree.bp.FetchPage(prev)
			if err != nil {
				return err
			}
		}
		c.leafID = prev
		c.slotIdx = pf.Data.SlotCount() - 1
		c.valid = true
		c.tree.bp.Unpin(pf, false)
		return nil
	}
	c.valid = false
	return nil
}

// NextBatch reads up to limit KV entries into dst (reusing dst slice) while holding RLock
// only for the duration of the batch copy.
// If endBound is non-nil:
//   - forward cursor stops when key >= endBound (or key > endBound if endInclusive)
//   - reverse cursor stops when key < endBound (or key <= endBound if !endInclusive)
func (c *Cursor) NextBatch(dst []KV, limit int, endBound []byte, endInclusive bool) ([]KV, error) {
	dst = dst[:0]
	if !c.valid || limit <= 0 {
		return dst, nil
	}

	c.tree.mu.RLock()
	defer c.tree.mu.RUnlock()

	// If a concurrent write occurred since Seek or our last batch, seamlessly re-seek!
	if c.writeGen != c.tree.writeGen {
		if c.lastKey != nil {
			if !c.reverse {
				if err := c.seekForwardLocked(c.lastKey); err != nil {
					return nil, err
				}
				// Advance past lastKey itself if still present.
				if c.valid {
					f, err := c.tree.bp.FetchPage(c.leafID)
					if err != nil {
						return nil, err
					}
					if bytes.Equal(leafCellKey(f.Data.Cell(c.slotIdx)), c.lastKey) {
						c.slotIdx++
						if c.slotIdx >= f.Data.SlotCount() {
							next := f.Data.RightSibling()
							c.tree.bp.Unpin(f, false)
							if err := c.advanceToNextLeafLocked(next); err != nil {
								return nil, err
							}
						} else {
							c.tree.bp.Unpin(f, false)
						}
					} else {
						c.tree.bp.Unpin(f, false)
					}
				}
			} else {
				if err := c.seekReverseLocked(c.lastKey, true); err != nil {
					return nil, err
				}
			}
		} else {
			// A concurrent write happened between initial Seek* and the first NextBatch!
			var err error
			switch c.seekMode {
			case seekFirst:
				err = c.seekFirstLocked()
			case seekLast:
				err = c.seekLastLocked()
			case seekForward:
				err = c.seekForwardLocked(c.seekTarget)
			case seekReverse:
				err = c.seekReverseLocked(c.seekTarget, c.seekExclusive)
			}
			if err != nil {
				return nil, err
			}
		}
		if !c.valid {
			return dst, nil
		}
	}

	for len(dst) < limit && c.valid {
		f, err := c.tree.bp.FetchPage(c.leafID)
		if err != nil {
			return nil, err
		}
		sc := f.Data.SlotCount()

		if !c.reverse {
			for c.slotIdx < sc && len(dst) < limit {
				cell := f.Data.Cell(c.slotIdx)
				k := leafCellKey(cell)
				if endBound != nil {
					cmp := bytes.Compare(k, endBound)
					if cmp > 0 || (cmp == 0 && !endInclusive) {
						c.valid = false
						c.tree.bp.Unpin(f, false)
						return dst, nil
					}
				}
				kCopy := append([]byte(nil), k...)
				vCopy, err := c.tree.readLeafValueLocked(cell)
				if err != nil {
					c.tree.bp.Unpin(f, false)
					return nil, err
				}
				dst = append(dst, KV{Key: kCopy, Val: vCopy})
				c.lastKey = kCopy
				c.slotIdx++
			}
			if c.slotIdx >= sc {
				next := f.Data.RightSibling()
				c.tree.bp.Unpin(f, false)
				if err := c.advanceToNextLeafLocked(next); err != nil {
					return nil, err
				}
			} else {
				c.tree.bp.Unpin(f, false)
			}
		} else {
			for c.slotIdx >= 0 && len(dst) < limit {
				cell := f.Data.Cell(c.slotIdx)
				k := leafCellKey(cell)
				if endBound != nil {
					cmp := bytes.Compare(k, endBound)
					if cmp < 0 || (cmp == 0 && !endInclusive) {
						c.valid = false
						c.tree.bp.Unpin(f, false)
						return dst, nil
					}
				}
				kCopy := append([]byte(nil), k...)
				vCopy, err := c.tree.readLeafValueLocked(cell)
				if err != nil {
					c.tree.bp.Unpin(f, false)
					return nil, err
				}
				dst = append(dst, KV{Key: kCopy, Val: vCopy})
				c.lastKey = kCopy
				c.slotIdx--
			}
			if c.slotIdx < 0 {
				prev := f.Data.LeftSibling()
				c.tree.bp.Unpin(f, false)
				if err := c.advanceToPrevLeafLocked(prev); err != nil {
					return nil, err
				}
			} else {
				c.tree.bp.Unpin(f, false)
			}
		}
	}

	c.writeGen = c.tree.writeGen
	return dst, nil
}

func (c *Cursor) advanceToNextLeafLocked(next storage.PageID) error {
	for next != storage.InvalidPageID {
		f, err := c.tree.bp.FetchPage(next)
		if err != nil {
			return err
		}
		if f.Data.SlotCount() > 0 {
			c.leafID = next
			c.slotIdx = 0
			c.tree.bp.Unpin(f, false)
			return nil
		}
		next2 := f.Data.RightSibling()
		c.tree.bp.Unpin(f, false)
		next = next2
	}
	c.valid = false
	return nil
}

func (c *Cursor) advanceToPrevLeafLocked(prev storage.PageID) error {
	for prev != storage.InvalidPageID {
		f, err := c.tree.bp.FetchPage(prev)
		if err != nil {
			return err
		}
		if sc := f.Data.SlotCount(); sc > 0 {
			c.leafID = prev
			c.slotIdx = sc - 1
			c.tree.bp.Unpin(f, false)
			return nil
		}
		prev2 := f.Data.LeftSibling()
		c.tree.bp.Unpin(f, false)
		prev = prev2
	}
	c.valid = false
	return nil
}

// Valid reports whether the cursor still has entries to yield.
func (c *Cursor) Valid() bool {
	return c.valid
}
