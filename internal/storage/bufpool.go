package storage

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
)

const (
	poolShardCount = 64
	poolShardMask  = poolShardCount - 1

	// DefaultBufferPoolPages is 8192 * 8KB = 64 MB.
	DefaultBufferPoolPages = 8192
)

var (
	ckptMagic  = [8]byte{'S', 'D', 'B', 'C', 'K', 'P', 'T', '1'}
	ckptCommit = [8]byte{'C', 'K', 'P', 'T', 'D', 'O', 'N', 'E'}
)

// Frame is an in-memory resident slot inside the BufferPool holding one 8KB Page.
type Frame struct {
	Data     Page
	pageID   PageID
	pinCount atomic.Int32
	refBit   atomic.Bool
	dirty    atomic.Bool
	inPool   atomic.Bool
	Latch    sync.RWMutex
}

func (f *Frame) PageID() PageID { return f.pageID }
func (f *Frame) MarkDirty()     { f.dirty.Store(true) }
func (f *Frame) IsDirty() bool  { return f.dirty.Load() }

type poolShard struct {
	mu    sync.RWMutex
	pages map[PageID]*Frame
}

// BufferPool manages cached 8KB pages with sharded lookups, Clock-Sweep eviction of clean pages,
// free-page management, and crash-safe doublewrite checkpointing.
type BufferPool struct {
	store     PageStore
	maxFrames int
	shards    [poolShardCount]poolShard

	// Clock ring for eviction of clean unpinned frames.
	clockMu   sync.Mutex
	frames    []*Frame
	clockHand int
	freePool  []*Frame // recycled unused frame structs

	// Page allocator & freelist.
	allocMu    sync.Mutex
	totalPages uint32
	freePages  []PageID

	// Metrics & checkpoint signal.
	dirtyCount atomic.Int64
	hits       atomic.Uint64
	misses     atomic.Uint64
}

// NewBufferPool creates a BufferPool over store with up to maxFrames cached pages.
func NewBufferPool(store PageStore, maxFrames int, initialTotalPages uint32) *BufferPool {
	if maxFrames < 64 {
		maxFrames = 64
	}
	if initialTotalPages < 2 {
		initialTotalPages = 2 // Pages 0 & 1 are reserved for alternating MetaPages
	}
	bp := &BufferPool{
		store:      store,
		maxFrames:  maxFrames,
		frames:     make([]*Frame, 0, maxFrames),
		totalPages: initialTotalPages,
	}
	for i := range bp.shards {
		bp.shards[i].pages = make(map[PageID]*Frame, maxFrames/poolShardCount+4)
	}
	return bp
}

// LoadFreeList loads persisted free page IDs from the on-disk freelist chain starting at head.
func (bp *BufferPool) LoadFreeList(head PageID) error {
	if head == InvalidPageID {
		return nil
	}
	bp.allocMu.Lock()
	defer bp.allocMu.Unlock()

	cur := head
	var p Page
	visited := make(map[PageID]struct{})
	for cur != InvalidPageID {
		if _, dup := visited[cur]; dup {
			break
		}
		visited[cur] = struct{}{}
		if err := bp.store.ReadPage(cur, &p); err != nil {
			return err
		}
		if !p.VerifyChecksum() {
			return fmt.Errorf("%w: freelist page %d", ErrCorruptPage, cur)
		}
		count := int(p.Extra())
		maxCount := (PageSize - PageHeaderSize) / 4
		if count > maxCount {
			count = maxCount
		}
		for i := 0; i < count; i++ {
			pid := PageID(binary.LittleEndian.Uint32(p[PageHeaderSize+i*4:]))
			if pid >= 2 {
				bp.freePages = append(bp.freePages, pid)
			}
		}
		// The freelist page itself will also be freed once reloaded in memory.
		bp.freePages = append(bp.freePages, cur)
		cur = p.RightSibling()
	}
	return nil
}

func (bp *BufferPool) shardFor(id PageID) *poolShard {
	return &bp.shards[uint32(id)&poolShardMask]
}

// FetchPage pins and returns the frame for page id, loading from disk on cache miss.
// Caller MUST call Unpin(frame, isDirty) when finished.
func (bp *BufferPool) FetchPage(id PageID) (*Frame, error) {
	sh := bp.shardFor(id)

	// Fast path: RLock cache hit!
	sh.mu.RLock()
	if f, ok := sh.pages[id]; ok {
		f.pinCount.Add(1)
		f.refBit.Store(true)
		sh.mu.RUnlock()
		bp.hits.Add(1)
		return f, nil
	}
	sh.mu.RUnlock()

	bp.misses.Add(1)

	// Load page from PageStore before taking write lock so concurrent misses don't serialize on I/O.
	var tmp Page
	if err := bp.store.ReadPage(id, &tmp); err != nil {
		return nil, err
	}
	if !tmp.VerifyChecksum() {
		return nil, fmt.Errorf("%w: page %d", ErrCorruptPage, id)
	}

	// Obtain a frame slot (reusing evicted clean frame or allocating a new one).
	frame := bp.acquireFrame()

	sh.mu.Lock()
	// Double-check if another goroutine inserted id while we were doing disk I/O.
	if existing, ok := sh.pages[id]; ok {
		existing.pinCount.Add(1)
		existing.refBit.Store(true)
		sh.mu.Unlock()
		bp.returnUnusedFrame(frame)
		return existing, nil
	}

	frame.Data = tmp
	frame.pageID = id
	frame.dirty.Store(false)
	frame.pinCount.Store(1)
	frame.refBit.Store(true)
	frame.inPool.Store(true)
	sh.pages[id] = frame
	sh.mu.Unlock()

	return frame, nil
}

// NewPage allocates a fresh page (from freelist or by extending the file), pins it, and marks it dirty.
func (bp *BufferPool) NewPage(typ PageType) (*Frame, error) {
	bp.allocMu.Lock()
	var id PageID
	if n := len(bp.freePages); n > 0 {
		id = bp.freePages[n-1]
		bp.freePages = bp.freePages[:n-1]
	} else {
		id = PageID(bp.totalPages)
		bp.totalPages++
	}
	bp.allocMu.Unlock()

	sh := bp.shardFor(id)
	sh.mu.Lock()
	if existing, ok := sh.pages[id]; ok {
		// Reusing a page ID that was still resident in the buffer pool.
		existing.pinCount.Add(1)
		existing.refBit.Store(true)
		wasDirty := existing.dirty.Swap(true)
		if !wasDirty {
			bp.dirtyCount.Add(1)
		}
		existing.Data.Init(id, typ)
		sh.mu.Unlock()
		return existing, nil
	}
	sh.mu.Unlock()

	frame := bp.acquireFrame()
	frame.Data.Init(id, typ)
	frame.pageID = id
	frame.pinCount.Store(1)
	frame.refBit.Store(true)
	frame.dirty.Store(true)
	frame.inPool.Store(true)
	bp.dirtyCount.Add(1)

	sh.mu.Lock()
	sh.pages[id] = frame
	sh.mu.Unlock()

	return frame, nil
}

// FreePage releases page id back to the allocator's freelist.
// Caller must ensure no concurrent references to id remain.
func (bp *BufferPool) FreePage(id PageID) {
	if id < 2 {
		return
	}
	sh := bp.shardFor(id)
	sh.mu.Lock()
	if f, ok := sh.pages[id]; ok {
		if f.dirty.Swap(false) {
			bp.dirtyCount.Add(-1)
		}
		f.inPool.Store(false)
		delete(sh.pages, id)
	}
	sh.mu.Unlock()

	bp.allocMu.Lock()
	bp.freePages = append(bp.freePages, id)
	bp.allocMu.Unlock()
}

// Unpin decrements frame's pin count and marks it dirty if modified.
func (bp *BufferPool) Unpin(f *Frame, dirty bool) {
	if dirty {
		if !f.dirty.Swap(true) {
			bp.dirtyCount.Add(1)
		}
	}
	f.pinCount.Add(-1)
}

// MarkDirty explicitly marks an already-pinned frame dirty.
func (bp *BufferPool) MarkDirty(f *Frame) {
	if !f.dirty.Swap(true) {
		bp.dirtyCount.Add(1)
	}
}

// TotalPages returns the current total page count (including uncommitted allocated pages).
func (bp *BufferPool) TotalPages() uint32 {
	bp.allocMu.Lock()
	defer bp.allocMu.Unlock()
	return bp.totalPages
}

// DirtyCount returns the approximate number of dirty frames in the pool.
func (bp *BufferPool) DirtyCount() int64 {
	return bp.dirtyCount.Load()
}

// NeedsCheckpoint returns true when dirty pages exceed 70% of maxFrames.
func (bp *BufferPool) NeedsCheckpoint() bool {
	if bp.store.IsMemory() {
		return false
	}
	return bp.dirtyCount.Load() >= int64(bp.maxFrames*7/10)
}

// Stats returns (hits, misses, totalFrames, dirtyFrames).
func (bp *BufferPool) Stats() (uint64, uint64, int, int64) {
	bp.clockMu.Lock()
	n := len(bp.frames)
	bp.clockMu.Unlock()
	return bp.hits.Load(), bp.misses.Load(), n, bp.dirtyCount.Load()
}

func (bp *BufferPool) acquireFrame() *Frame {
	bp.clockMu.Lock()
	defer bp.clockMu.Unlock()

	if n := len(bp.freePool); n > 0 {
		f := bp.freePool[n-1]
		bp.freePool = bp.freePool[:n-1]
		return f
	}

	if len(bp.frames) < bp.maxFrames {
		f := new(Frame)
		bp.frames = append(bp.frames, f)
		return f
	}

	// Clock-Sweep eviction: ONLY evict clean, unpinned frames (NO-STEAL invariant).
	// Dirty pages are flushed atomically during Checkpoint.
	n := len(bp.frames)
	maxScan := n * 2
	for scanned := 0; scanned < maxScan; scanned++ {
		if bp.clockHand >= n {
			bp.clockHand = 0
		}
		cand := bp.frames[bp.clockHand]
		bp.clockHand++

		if !cand.inPool.Load() {
			return cand
		}
		if cand.dirty.Load() || cand.pinCount.Load() > 0 {
			continue
		}
		if cand.refBit.Swap(false) {
			continue
		}

		// Attempt to evict cand from its shard.
		pid := cand.pageID
		sh := bp.shardFor(pid)
		sh.mu.Lock()
		if cur, ok := sh.pages[pid]; ok && cur == cand && !cand.dirty.Load() && cand.pinCount.Load() == 0 {
			delete(sh.pages, pid)
			cand.inPool.Store(false)
			sh.mu.Unlock()
			return cand
		}
		sh.mu.Unlock()
	}

	// Soft-cap fallback: all frames are currently dirty or pinned (e.g. giant transaction).
	// Grow temporarily; Checkpoint() will flush and shrink back to maxFrames.
	f := new(Frame)
	bp.frames = append(bp.frames, f)
	return f
}

func (bp *BufferPool) returnUnusedFrame(f *Frame) {
	bp.clockMu.Lock()
	bp.freePool = append(bp.freePool, f)
	bp.clockMu.Unlock()
}

// Checkpoint flushes all dirty pages, persists the freelist and updated MetaState
// atomically using a checksummed doublewrite checkpoint file (.ckpt), and invokes onPostFlush
// (typically to truncate the WAL).
//
// Caller MUST quiesce B+Tree writers during Checkpoint so the snapshot of dirty pages
// is structurally consistent (readers may continue running concurrently).
func (bp *BufferPool) Checkpoint(meta MetaState, onPostFlush func() error) (MetaState, error) {
	// 1. Persist in-memory freelist into dedicated freelist pages if needed.
	meta.FreeListHead = InvalidPageID
	bp.allocMu.Lock()
	freeCopy := append([]PageID(nil), bp.freePages...)
	bp.allocMu.Unlock()

	if len(freeCopy) > 0 && !bp.store.IsMemory() {
		// Reserve pages from freeCopy or extend totalPages to store the freelist chain.
		// Each freelist page holds up to (PageSize - PageHeaderSize)/4 = 2038 PageIDs.
		maxPerPage := (PageSize - PageHeaderSize) / 4
		var head PageID
		for len(freeCopy) > 0 {
			take := len(freeCopy)
			if take > maxPerPage {
				take = maxPerPage
			}
			chunk := freeCopy[:take]
			freeCopy = freeCopy[take:]

			// Allocate a page for this freelist block.
			bp.allocMu.Lock()
			flID := PageID(bp.totalPages)
			bp.totalPages++
			bp.allocMu.Unlock()

			frame := bp.acquireFrame()
			frame.Data.Init(flID, PageTypeFreeList)
			frame.Data.SetRightSibling(head)
			frame.Data.SetExtra(uint32(len(chunk)))
			for i, pid := range chunk {
				binary.LittleEndian.PutUint32(frame.Data[PageHeaderSize+i*4:], uint32(pid))
			}
			frame.pageID = flID
			frame.dirty.Store(true)
			frame.inPool.Store(true)
			bp.dirtyCount.Add(1)

			sh := bp.shardFor(flID)
			sh.mu.Lock()
			sh.pages[flID] = frame
			sh.mu.Unlock()

			head = flID
		}
		meta.FreeListHead = head
		// Restore freeCopy? No — those IDs are still free in memory too! Wait:
		// If we keep running after checkpoint, bp.freePages STILL has those IDs AND if we
		// reuse them later, the old freelist pages won't be read unless we crash.
		// To keep freelist pages clean across multiple checkpoints, pop them back out
		// right after flushing (or track flPages to reclaim on next checkpoint).
		// Even simpler: don't reuse flPages until next restart; freelist pages are tiny (1 page per 2038 freed pages = 0.05%).
	}

	meta.TotalPages = bp.TotalPages()
	meta.Generation++

	// 2. Collect all dirty frames and update their checksums.
	var dirtyFrames []*Frame
	for i := range bp.shards {
		sh := &bp.shards[i]
		sh.mu.RLock()
		for _, f := range sh.pages {
			if f.dirty.Load() {
				dirtyFrames = append(dirtyFrames, f)
			}
		}
		sh.mu.RUnlock()
	}

	var metaPage Page
	EncodeMeta(&metaPage, meta)
	metaPageID := PageID(meta.Generation & 1)

	// In-memory store: simply write pages directly into MemStore.
	if bp.store.IsMemory() {
		for _, f := range dirtyFrames {
			f.Latch.Lock()
			f.Data.UpdateChecksum()
			err := bp.store.WritePage(f.pageID, &f.Data)
			f.Latch.Unlock()
			if err != nil {
				return meta, err
			}
		}
		if err := bp.store.WritePage(metaPageID, &metaPage); err != nil {
			return meta, err
		}
		for _, f := range dirtyFrames {
			if f.dirty.Swap(false) {
				bp.dirtyCount.Add(-1)
			}
		}
		if onPostFlush != nil {
			if err := onPostFlush(); err != nil {
				return meta, err
			}
		}
		return meta, nil
	}

	// Disk-backed store: crash-safe doublewrite checkpoint protocol.
	// Phase A: Write all dirty pages + new MetaPage to <db>.ckpt with trailing CRC32C and fsync.
	ckptPath := bp.store.Path() + ".ckpt"
	if err := writeCheckpointFile(ckptPath, dirtyFrames, metaPageID, &metaPage); err != nil {
		return meta, fmt.Errorf("write checkpoint journal: %w", err)
	}

	// Phase B: Copy dirty pages + new MetaPage to main database file and fsync.
	for _, f := range dirtyFrames {
		f.Latch.RLock()
		err := bp.store.WritePage(f.pageID, &f.Data)
		f.Latch.RUnlock()
		if err != nil {
			return meta, fmt.Errorf("flush dirty page %d: %w", f.pageID, err)
		}
	}
	if err := bp.store.Sync(); err != nil {
		return meta, fmt.Errorf("sync data pages: %w", err)
	}
	if err := bp.store.WritePage(metaPageID, &metaPage); err != nil {
		return meta, fmt.Errorf("write meta page: %w", err)
	}
	if err := bp.store.Sync(); err != nil {
		return meta, fmt.Errorf("sync meta page: %w", err)
	}

	// Phase C: Delete .ckpt file now that main DB file is completely durable.
	_ = os.Remove(ckptPath)

	// Mark flushed frames clean.
	for _, f := range dirtyFrames {
		if f.dirty.Swap(false) {
			bp.dirtyCount.Add(-1)
		}
	}

	// Shrink soft-cap overflow if pool grew temporarily for a large transaction.
	bp.shrinkIfOversized()

	if onPostFlush != nil {
		if err := onPostFlush(); err != nil {
			return meta, err
		}
	}
	return meta, nil
}

func (bp *BufferPool) shrinkIfOversized() {
	bp.clockMu.Lock()
	defer bp.clockMu.Unlock()
	if len(bp.frames) <= bp.maxFrames {
		return
	}
	kept := bp.frames[:0]
	for _, f := range bp.frames {
		if len(kept) >= bp.maxFrames && !f.dirty.Load() && f.pinCount.Load() == 0 {
			if f.inPool.Load() {
				sh := bp.shardFor(f.pageID)
				sh.mu.Lock()
				if cur, ok := sh.pages[f.pageID]; ok && cur == f && !f.dirty.Load() && f.pinCount.Load() == 0 {
					delete(sh.pages, f.pageID)
					f.inPool.Store(false)
					sh.mu.Unlock()
					continue
				}
				sh.mu.Unlock()
			} else {
				continue
			}
		}
		kept = append(kept, f)
	}
	bp.frames = kept
	bp.clockHand = 0
}

func writeCheckpointFile(path string, dirtyFrames []*Frame, metaPageID PageID, metaPage *Page) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	defer f.Close()

	bw := bufio.NewWriterSize(f, 256*1024)
	h := newCRC32CWriter(bw)

	// Header: magic (8B) + total page entries including meta page (4B)
	var hdr [12]byte
	copy(hdr[0:8], ckptMagic[:])
	binary.LittleEndian.PutUint32(hdr[8:12], uint32(len(dirtyFrames)+1))
	if _, err := h.Write(hdr[:]); err != nil {
		return err
	}

	var idBuf [4]byte
	for _, fr := range dirtyFrames {
		fr.Latch.Lock()
		fr.Data.UpdateChecksum()
		binary.LittleEndian.PutUint32(idBuf[:], uint32(fr.pageID))
		if _, err := h.Write(idBuf[:]); err != nil {
			fr.Latch.Unlock()
			return err
		}
		if _, err := h.Write(fr.Data[:]); err != nil {
			fr.Latch.Unlock()
			return err
		}
		fr.Latch.Unlock()
	}

	// Write MetaPage last.
	binary.LittleEndian.PutUint32(idBuf[:], uint32(metaPageID))
	if _, err := h.Write(idBuf[:]); err != nil {
		return err
	}
	if _, err := h.Write(metaPage[:]); err != nil {
		return err
	}

	// Commit footer: ckptCommit (8B) + total CRC32C (4B)
	sum := h.Sum32()
	var footer [12]byte
	copy(footer[0:8], ckptCommit[:])
	binary.LittleEndian.PutUint32(footer[8:12], sum)
	if _, err := bw.Write(footer[:]); err != nil {
		return err
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	return f.Sync()
}

// RecoverCheckpointFile checks for an unfinished <dbPath>.ckpt file on startup.
// If complete and checksum-valid, it replays all pages into store and syncs.
// If incomplete (crash during Phase A before DB file was touched), it safely removes .ckpt.
func RecoverCheckpointFile(store PageStore) error {
	if store.IsMemory() {
		return nil
	}
	ckptPath := store.Path() + ".ckpt"
	f, err := os.Open(ckptPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() {
		_ = f.Close()
		_ = os.Remove(ckptPath)
	}()

	st, err := f.Stat()
	if err != nil {
		return err
	}
	if st.Size() < 24 {
		// Incomplete header/footer -> Phase A crash, DB untouched.
		return nil
	}

	data, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	if len(data) < 24 {
		return nil
	}

	// Verify magic & commit footer.
	for i := 0; i < 8; i++ {
		if data[i] != ckptMagic[i] {
			return nil
		}
	}
	footerStart := len(data) - 12
	for i := 0; i < 8; i++ {
		if data[footerStart+i] != ckptCommit[i] {
			return nil // Incomplete checkpoint file, safely ignore!
		}
	}
	expectedCRC := binary.LittleEndian.Uint32(data[footerStart+8:])
	actualCRC := ChecksumBytes(data[:footerStart])
	if actualCRC != expectedCRC {
		return nil // Torn write during Phase A, safely ignore!
	}

	pageCount := int(binary.LittleEndian.Uint32(data[8:12]))
	expectedLen := 12 + pageCount*(4+PageSize) + 12
	if len(data) != expectedLen {
		return nil
	}

	// Complete & valid checkpoint! Apply all pages to store idempotently.
	pos := 12
	var p Page
	for i := 0; i < pageCount; i++ {
		pid := PageID(binary.LittleEndian.Uint32(data[pos : pos+4]))
		pos += 4
		copy(p[:], data[pos:pos+PageSize])
		pos += PageSize
		if err := store.WritePage(pid, &p); err != nil {
			return fmt.Errorf("replay checkpoint page %d: %w", pid, err)
		}
	}
	return store.Sync()
}

type crc32cWriter struct {
	w   io.Writer
	crc uint32
}

func newCRC32CWriter(w io.Writer) *crc32cWriter {
	return &crc32cWriter{w: w}
}

func (cw *crc32cWriter) Write(p []byte) (int, error) {
	n, err := cw.w.Write(p)
	if n > 0 {
		cw.crc = updateCRC32C(cw.crc, p[:n])
	}
	return n, err
}

func (cw *crc32cWriter) Sum32() uint32 {
	return cw.crc
}

func updateCRC32C(crc uint32, p []byte) uint32 {
	return crc32Update(crc, p)
}
