package storage

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestSlottedPageOperations(t *testing.T) {
	var p Page
	p.Init(2, PageTypeBTreeLeaf)

	// Insert 100 cells in order
	for i := 0; i < 100; i++ {
		cell := []byte(fmt.Sprintf("cell-payload-%04d", i))
		if !p.InsertSlotAt(i, cell) {
			t.Fatalf("failed to insert slot %d", i)
		}
	}
	if p.SlotCount() != 100 {
		t.Fatalf("want 100 slots, got %d", p.SlotCount())
	}

	// Update some slots larger and smaller
	if !p.UpdateSlot(50, []byte("short")) {
		t.Fatalf("update smaller failed")
	}
	if !p.UpdateSlot(50, []byte("much-longer-updated-cell-payload-50-extra-bytes")) {
		t.Fatalf("update larger failed")
	}

	// Delete even slots to create fragmentation, then insert large cells to trigger Compact
	for i := 98; i >= 0; i -= 2 {
		p.DeleteSlot(i)
	}
	if p.SlotCount() != 50 {
		t.Fatalf("want 50 slots, got %d", p.SlotCount())
	}

	bigCell := bytes.Repeat([]byte("X"), 500)
	inserted := 0
	for p.InsertSlotAt(0, bigCell) {
		inserted++
	}
	if inserted < 10 {
		t.Fatalf("expected compaction to reclaim space for >=10 big cells, got %d", inserted)
	}

	p.UpdateChecksum()
	if !p.VerifyChecksum() {
		t.Fatalf("checksum failed")
	}
	p[100] ^= 0x01
	if p.VerifyChecksum() {
		t.Fatalf("corrupted page passed checksum")
	}
}

func TestBufferPoolCheckpointAndCrashRecovery(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.sdb")

	fs, err := OpenFileStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	bp := NewBufferPool(fs, 128, 2)

	// Allocate and write 20 pages
	var ids []PageID
	for i := 0; i < 20; i++ {
		f, err := bp.NewPage(PageTypeBTreeLeaf)
		if err != nil {
			t.Fatal(err)
		}
		f.Data.InsertSlotAt(0, []byte(fmt.Sprintf("page-data-%d", i)))
		ids = append(ids, f.PageID())
		bp.Unpin(f, true)
	}

	meta := MetaState{CatalogRoot: ids[0], NextTxID: 42, CheckpointLSN: 99}
	meta, err = bp.Checkpoint(meta, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen and verify alternating MetaPage and data pages
	fs2, err := OpenFileStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer fs2.Close()

	var p0, p1 Page
	_ = fs2.ReadPage(0, &p0)
	_ = fs2.ReadPage(1, &p1)
	m1, err := DecodeMeta(&p1) // Generation 1 -> page 1
	if err != nil {
		t.Fatalf("decode meta page 1 failed: %v", err)
	}
	if m1.CatalogRoot != ids[0] || m1.NextTxID != 42 || m1.CheckpointLSN != 99 {
		t.Fatalf("meta mismatch: %+v", m1)
	}

	bp2 := NewBufferPool(fs2, 64, m1.TotalPages)
	for i, id := range ids {
		f, err := bp2.FetchPage(id)
		if err != nil {
			t.Fatalf("fetch page %d failed: %v", id, err)
		}
		got := string(f.Data.Cell(0))
		want := fmt.Sprintf("page-data-%d", i)
		if got != want {
			t.Fatalf("page %d mismatch: want %q got %q", id, want, got)
		}
		bp2.Unpin(f, false)
	}
}

func TestWALGroupCommitAndTornTailRecovery(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "test.wal")

	w, err := OpenWAL(walPath, SyncNormal, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Launch 32 concurrent goroutines committing through Group Commit
	const workers = 32
	var wg sync.WaitGroup
	var appliedMu sync.Mutex
	var appliedLSNs []uint64

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			payload := []byte(fmt.Sprintf("tx-payload-%d", id))
			_, err := w.AppendAndApply(WALRecordTxnCommit, payload, func(lsn uint64) error {
				appliedMu.Lock()
				appliedLSNs = append(appliedLSNs, lsn)
				appliedMu.Unlock()
				return nil
			})
			if err != nil {
				t.Errorf("worker %d failed: %v", id, err)
			}
		}(i)
	}
	wg.Wait()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	// Verify applyFn ran in strictly increasing LSN order!
	if len(appliedLSNs) != workers {
		t.Fatalf("want %d applied, got %d", workers, len(appliedLSNs))
	}
	for i := 0; i < workers; i++ {
		if appliedLSNs[i] != uint64(i+1) {
			t.Fatalf("LSN out of order at %d: got %d", i, appliedLSNs[i])
		}
	}

	// Append torn/garbage bytes to simulate mid-write power loss
	f, err := os.OpenFile(walPath, os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte{0xFF, 0x00, 0x12, 0x34, 0x56, 0x78, 0x99})
	_ = f.Close()

	// Recovery should cleanly read all 32 valid records and ignore torn tail
	recs, maxLSN, err := ReadWAL(walPath, 0)
	if err != nil {
		t.Fatalf("ReadWAL failed: %v", err)
	}
	if len(recs) != workers || maxLSN != workers {
		t.Fatalf("want %d records maxLSN=%d, got %d maxLSN=%d", workers, workers, len(recs), maxLSN)
	}
}
