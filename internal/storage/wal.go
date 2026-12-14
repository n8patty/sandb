package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"sync"
	"sync/atomic"
)

func crc32Update(crc uint32, p []byte) uint32 {
	return crc32.Update(crc, crc32cTable, p)
}

var walMagic = [8]byte{'S', 'D', 'B', 'W', 'A', 'L', '0', '1'}

// SyncMode controls WAL durability vs throughput tradeoff.
type SyncMode uint8

const (
	// SyncFull fsyncs the WAL on every commit (coalesced via Group Commit). Strict ACID durability.
	SyncFull SyncMode = iota
	// SyncNormal writes to OS page cache per commit and fsyncs on checkpoint. Survives process crash.
	SyncNormal
	// SyncOff disables WAL writes (fastest, for in-memory or ephemeral bulk loading).
	SyncOff
)

// WALRecordType classifies a WAL record.
type WALRecordType uint8

const (
	WALRecordTxnCommit WALRecordType = 1
	WALRecordDDL       WALRecordType = 2
)

// WALRecord is a decoded commit record read during crash recovery.
type WALRecord struct {
	LSN     uint64
	Type    WALRecordType
	Payload []byte
}

type walCommitReq struct {
	recType WALRecordType
	payload []byte
	applyFn func(lsn uint64) error
	lsn     uint64
	err     error
	done    chan struct{}
}

// WAL implements a CRC32C-checksummed Write-Ahead Log with Group Commit.
// Multiple concurrent committing goroutines are automatically batched into a single
// write + fsync syscall, dramatically boosting durable write TPS.
type WAL struct {
	path     string
	syncMode SyncMode
	file     *os.File

	// Group commit coordination
	qMu       sync.Mutex
	pending   []*walCommitReq
	flushing  bool
	nextLSN   uint64
	flushedTo uint64
	bytesOut  atomic.Int64

	// Reusable encode buffer owned exclusively by the active group-commit leader.
	encBuf []byte
	closed bool
}

// OpenWAL opens or creates a WAL file at path, starting LSNs strictly above startLSN.
func OpenWAL(path string, syncMode SyncMode, startLSN uint64) (*WAL, error) {
	if path == "" || syncMode == SyncOff {
		return &WAL{
			syncMode: SyncOff,
			nextLSN:  startLSN + 1,
		}, nil
	}

	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0644)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if st.Size() == 0 {
		if _, err := f.Write(walMagic[:]); err != nil {
			_ = f.Close()
			return nil, err
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			return nil, err
		}
	} else {
		if _, err := f.Seek(0, io.SeekEnd); err != nil {
			_ = f.Close()
			return nil, err
		}
	}

	w := &WAL{
		path:      path,
		syncMode:  syncMode,
		file:      f,
		nextLSN:   startLSN + 1,
		flushedTo: startLSN,
		encBuf:    make([]byte, 0, 64*1024),
	}
	w.bytesOut.Store(st.Size())
	return w, nil
}

// CommitBatchItem represents one transaction submitted to WAL.AppendGroup.
// applyFn is executed by the group-commit leader in strict LSN order right after WAL durability
// is guaranteed (preserving exact LSN == commit == B+Tree apply order).
func (w *WAL) AppendAndApply(recType WALRecordType, payload []byte, applyFn func(lsn uint64) error) (uint64, error) {
	req := &walCommitReq{
		recType: recType,
		payload: payload,
		applyFn: applyFn,
		done:    make(chan struct{}),
	}

	w.qMu.Lock()
	if w.closed {
		w.qMu.Unlock()
		return 0, errors.New("WAL is closed")
	}
	w.pending = append(w.pending, req)
	if w.flushing {
		// Another goroutine is actively flushing; wait for our batch to be processed.
		w.qMu.Unlock()
		<-req.done
		return req.lsn, req.err
	}
	// Become group commit leader!
	w.flushing = true
	w.qMu.Unlock()

	w.runLeaderLoop()
	<-req.done
	return req.lsn, req.err
}

func (w *WAL) runLeaderLoop() {
	for {
		w.qMu.Lock()
		if len(w.pending) == 0 {
			w.flushing = false
			w.qMu.Unlock()
			return
		}
		// Grab entire current queue as one Group Commit batch.
		batch := w.pending
		w.pending = nil
		baseLSN := w.nextLSN
		w.nextLSN += uint64(len(batch))
		w.qMu.Unlock()

		// Step 1: Encode all records in the batch into one contiguous buffer and write + fsync ONCE.
		var ioErr error
		if w.file != nil && w.syncMode != SyncOff {
			w.encBuf = w.encBuf[:0]
			for i, r := range batch {
				r.lsn = baseLSN + uint64(i)
				w.encBuf = appendWALRecord(w.encBuf, r.lsn, r.recType, r.payload)
			}
			if _, err := w.file.Write(w.encBuf); err != nil {
				ioErr = fmt.Errorf("wal write: %w", err)
			} else {
				w.bytesOut.Add(int64(len(w.encBuf)))
				if w.syncMode == SyncFull {
					if err := w.file.Sync(); err != nil {
						ioErr = fmt.Errorf("wal sync: %w", err)
					}
				}
			}
		} else {
			for i, r := range batch {
				r.lsn = baseLSN + uint64(i)
			}
		}

		// Step 2: Execute each commit's applyFn in exact LSN order and notify callers.
		for _, r := range batch {
			if ioErr != nil {
				r.err = ioErr
			} else if r.applyFn != nil {
				r.err = r.applyFn(r.lsn)
			}
			close(r.done)
		}

		if ioErr == nil && len(batch) > 0 {
			w.qMu.Lock()
			w.flushedTo = batch[len(batch)-1].lsn
			w.qMu.Unlock()
		}
	}
}

func appendWALRecord(dst []byte, lsn uint64, recType WALRecordType, payload []byte) []byte {
	// Format: [payloadLen: 4B][lsn: 8B][recType: 1B][payload: N][crc32c: 4B]
	start := len(dst)
	total := 4 + 8 + 1 + len(payload) + 4
	if cap(dst)-start < total {
		grown := make([]byte, start+total, max(start+total, cap(dst)*2))
		copy(grown, dst)
		dst = grown
	} else {
		dst = dst[:start+total]
	}
	b := dst[start:]
	binary.LittleEndian.PutUint32(b[0:4], uint32(len(payload)))
	binary.LittleEndian.PutUint64(b[4:12], lsn)
	b[12] = uint8(recType)
	copy(b[13:13+len(payload)], payload)
	sum := ChecksumBytes(b[:13+len(payload)])
	binary.LittleEndian.PutUint32(b[13+len(payload):], sum)
	return dst
}

// CurrentLSN returns the latest flushed LSN.
func (w *WAL) CurrentLSN() uint64 {
	w.qMu.Lock()
	defer w.qMu.Unlock()
	return w.flushedTo
}

// SizeBytes returns the approximate WAL file size in bytes.
func (w *WAL) SizeBytes() int64 {
	return w.bytesOut.Load()
}

// Truncate resets the WAL file after a durable checkpoint.
// Caller must ensure no concurrent commits are running (quiesced during checkpoint).
func (w *WAL) Truncate() error {
	if w.file == nil || w.syncMode == SyncOff {
		return nil
	}
	if err := w.file.Truncate(0); err != nil {
		return err
	}
	if _, err := w.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if _, err := w.file.Write(walMagic[:]); err != nil {
		return err
	}
	if w.syncMode == SyncFull {
		if err := w.file.Sync(); err != nil {
			return err
		}
	}
	w.bytesOut.Store(int64(len(walMagic)))
	return nil
}

// Close closes the WAL file cleanly.
func (w *WAL) Close() error {
	w.qMu.Lock()
	w.closed = true
	w.qMu.Unlock()
	if w.file != nil {
		_ = w.file.Sync()
		return w.file.Close()
	}
	return nil
}

// ReadWAL reads all valid, CRC32C-verified records with LSN > afterLSN from a WAL file.
// Stops gracefully at EOF or any torn/partial record at the tail of the file (crash safety).
func ReadWAL(path string, afterLSN uint64) ([]WALRecord, uint64, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, afterLSN, nil
		}
		return nil, afterLSN, err
	}
	defer f.Close()

	data, err := io.ReadAll(f)
	if err != nil {
		return nil, afterLSN, err
	}
	if len(data) < len(walMagic) {
		return nil, afterLSN, nil
	}
	for i := 0; i < len(walMagic); i++ {
		if data[i] != walMagic[i] {
			return nil, afterLSN, fmt.Errorf("invalid WAL header magic")
		}
	}

	pos := len(walMagic)
	maxLSN := afterLSN
	var records []WALRecord

	for pos+17 <= len(data) {
		payloadLen := int(binary.LittleEndian.Uint32(data[pos : pos+4]))
		recEnd := pos + 13 + payloadLen + 4
		if payloadLen < 0 || recEnd > len(data) {
			// Torn/partial trailing record from an abrupt crash; truncate replay here.
			break
		}
		expectedCRC := binary.LittleEndian.Uint32(data[recEnd-4 : recEnd])
		actualCRC := ChecksumBytes(data[pos : recEnd-4])
		if actualCRC != expectedCRC {
			// Torn/corrupted trailing record; stop replay cleanly.
			break
		}
		lsn := binary.LittleEndian.Uint64(data[pos+4 : pos+12])
		recType := WALRecordType(data[pos+12])
		if lsn > maxLSN {
			maxLSN = lsn
		}
		if lsn > afterLSN {
			payload := make([]byte, payloadLen)
			copy(payload, data[pos+13:pos+13+payloadLen])
			records = append(records, WALRecord{
				LSN:     lsn,
				Type:    recType,
				Payload: payload,
			})
		}
		pos = recEnd
	}
	return records, maxLSN, nil
}
