package txn

import (
	"bytes"
	"sort"
)

// MaxLogicalKeyLen is the longest key accepted before the 8-byte version suffix is added.
// It matches btree.MaxKeyLen.
const MaxLogicalKeyLen = 1800 - 8

// RowWrite represents a buffered INSERT, UPDATE, or DELETE on a table's primary B+Tree.
type RowWrite struct {
	LogicalKey []byte
	TupleBytes []byte // nil when IsDelete == true
	IsDelete   bool
}

// IndexWrite represents a buffered insertion or deletion in a secondary index B+Tree.
type IndexWrite struct {
	LogicalKey []byte // encoded(indexCols...) || encoded(pkCols...)
	IsDelete   bool
}

// TableWriteBuf buffers uncommitted row mutations for one table inside an active Tx.
type TableWriteBuf struct {
	TableID uint32
	Ops     map[string]RowWrite
	sorted  []string
	dirty   bool
	// oversized is set once any buffered key exceeds MaxLogicalKeyLen.
	oversized bool
	undo      *undoLog
}

// set stores op under k and records how to revert it.
func (b *TableWriteBuf) set(k string, op RowWrite) {
	prev, existed := b.Ops[k]
	if b.undo != nil && b.undo.enabled {
		oversized := b.oversized
		b.undo.add(func() {
			b.oversized = oversized
			if existed {
				b.Ops[k] = prev
			} else {
				delete(b.Ops, k)
				b.dirty = true
			}
		})
	}
	if !existed {
		b.dirty = true
	}
	if !op.IsDelete && len(k) > MaxLogicalKeyLen {
		b.oversized = true
	}
	b.Ops[k] = op
}

func NewTableWriteBuf(tableID uint32) *TableWriteBuf {
	return &TableWriteBuf{
		TableID: tableID,
		Ops:     make(map[string]RowWrite),
	}
}

func (b *TableWriteBuf) Put(logicalKey, tupleBytes []byte) {
	b.set(string(logicalKey), RowWrite{
		LogicalKey: append([]byte(nil), logicalKey...),
		TupleBytes: append([]byte(nil), tupleBytes...),
		IsDelete:   false,
	})
}

func (b *TableWriteBuf) Delete(logicalKey []byte) {
	b.set(string(logicalKey), RowWrite{
		LogicalKey: append([]byte(nil), logicalKey...),
		IsDelete:   true,
	})
}

func (b *TableWriteBuf) Get(logicalKey []byte) (RowWrite, bool) {
	op, ok := b.Ops[string(logicalKey)]
	return op, ok
}

// SortedKeys returns all modified logical keys in ascending byte order.
func (b *TableWriteBuf) SortedKeys() []string {
	if !b.dirty && len(b.sorted) == len(b.Ops) {
		return b.sorted
	}
	b.sorted = b.sorted[:0]
	for k := range b.Ops {
		b.sorted = append(b.sorted, k)
	}
	sort.Strings(b.sorted)
	b.dirty = false
	return b.sorted
}

// RangeKeys returns modified keys falling in [start, end) (if reverse=false)
// or descending order (if reverse=true).
func (b *TableWriteBuf) RangeOps(start, end []byte, endInclusive, reverse bool) []RowWrite {
	keys := b.SortedKeys()
	if len(keys) == 0 {
		return nil
	}
	lo := 0
	if start != nil {
		lo = sort.Search(len(keys), func(i int) bool {
			return bytes.Compare([]byte(keys[i]), start) >= 0
		})
	}
	hi := len(keys)
	if end != nil {
		hi = sort.Search(len(keys), func(i int) bool {
			cmp := bytes.Compare([]byte(keys[i]), end)
			if endInclusive {
				return cmp > 0
			}
			return cmp >= 0
		})
	}
	if lo >= hi {
		return nil
	}
	out := make([]RowWrite, 0, hi-lo)
	if !reverse {
		for i := lo; i < hi; i++ {
			out = append(out, b.Ops[keys[i]])
		}
	} else {
		for i := hi - 1; i >= lo; i-- {
			out = append(out, b.Ops[keys[i]])
		}
	}
	return out
}

// IndexWriteBuf buffers uncommitted secondary index mutations for one index inside an active Tx.
type IndexWriteBuf struct {
	IndexID    uint32
	Ops        map[string]IndexWrite
	uniqueLive map[string][]byte // O(1) lookup for UNIQUE prefix -> active pkBytes in this tx
	sorted     []string
	dirty      bool
	oversized  bool
	undo       *undoLog
}

// set stores op under k and records how to revert it.
func (b *IndexWriteBuf) set(k string, op IndexWrite) {
	prev, existed := b.Ops[k]
	if b.undo != nil && b.undo.enabled {
		oversized := b.oversized
		b.undo.add(func() {
			b.oversized = oversized
			if existed {
				b.Ops[k] = prev
			} else {
				delete(b.Ops, k)
				b.dirty = true
			}
		})
	}
	if !existed {
		b.dirty = true
	}
	if !op.IsDelete && len(k) > MaxLogicalKeyLen {
		b.oversized = true
	}
	b.Ops[k] = op
}

func NewIndexWriteBuf(indexID uint32) *IndexWriteBuf {
	return &IndexWriteBuf{
		IndexID: indexID,
		Ops:     make(map[string]IndexWrite),
	}
}

func (b *IndexWriteBuf) Put(logicalKey []byte) {
	b.set(string(logicalKey), IndexWrite{
		LogicalKey: append([]byte(nil), logicalKey...),
		IsDelete:   false,
	})
}

func (b *IndexWriteBuf) PutUnique(logicalKey, prefix, pkBytes []byte) {
	b.Put(logicalKey)
	if len(prefix) > 0 {
		if b.uniqueLive == nil {
			b.uniqueLive = make(map[string][]byte)
		}
		b.saveUnique(string(prefix))
		b.uniqueLive[string(prefix)] = append([]byte(nil), pkBytes...)
	}
}

func (b *IndexWriteBuf) Delete(logicalKey []byte) {
	b.set(string(logicalKey), IndexWrite{
		LogicalKey: append([]byte(nil), logicalKey...),
		IsDelete:   true,
	})
}

func (b *IndexWriteBuf) DeleteUnique(logicalKey, prefix []byte) {
	b.Delete(logicalKey)
	if b.uniqueLive != nil && len(prefix) > 0 {
		b.saveUnique(string(prefix))
		delete(b.uniqueLive, string(prefix))
	}
}

func (b *IndexWriteBuf) saveUnique(prefix string) {
	if b.undo == nil || !b.undo.enabled {
		return
	}
	prev, existed := b.uniqueLive[prefix]
	b.undo.add(func() {
		if existed {
			b.uniqueLive[prefix] = prev
		} else {
			delete(b.uniqueLive, prefix)
		}
	})
}

// UniqueLookup returns (pkBytes, true) in O(1) if this tx has a live pending entry for prefix.
func (b *IndexWriteBuf) UniqueLookup(prefix []byte) ([]byte, bool) {
	if b.uniqueLive == nil {
		return nil, false
	}
	pk, ok := b.uniqueLive[string(prefix)]
	return pk, ok
}

func (b *IndexWriteBuf) Get(logicalKey []byte) (IndexWrite, bool) {
	op, ok := b.Ops[string(logicalKey)]
	return op, ok
}

func (b *IndexWriteBuf) SortedKeys() []string {
	if !b.dirty && len(b.sorted) == len(b.Ops) {
		return b.sorted
	}
	b.sorted = b.sorted[:0]
	for k := range b.Ops {
		b.sorted = append(b.sorted, k)
	}
	sort.Strings(b.sorted)
	b.dirty = false
	return b.sorted
}

func (b *IndexWriteBuf) RangeOps(start, end []byte, endInclusive, reverse bool) []IndexWrite {
	keys := b.SortedKeys()
	if len(keys) == 0 {
		return nil
	}
	lo := 0
	if start != nil {
		lo = sort.Search(len(keys), func(i int) bool {
			return bytes.Compare([]byte(keys[i]), start) >= 0
		})
	}
	hi := len(keys)
	if end != nil {
		hi = sort.Search(len(keys), func(i int) bool {
			cmp := bytes.Compare([]byte(keys[i]), end)
			if endInclusive {
				return cmp > 0
			}
			return cmp >= 0
		})
	}
	if lo >= hi {
		return nil
	}
	out := make([]IndexWrite, 0, hi-lo)
	if !reverse {
		for i := lo; i < hi; i++ {
			out = append(out, b.Ops[keys[i]])
		}
	} else {
		for i := hi - 1; i >= lo; i-- {
			out = append(out, b.Ops[keys[i]])
		}
	}
	return out
}
