package txn

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultLockTimeout prevents deadlocks on contended row locks.
const DefaultLockTimeout = 2 * time.Second

// Sentinel transaction errors.
var (
	ErrReadOnlyTx           = errors.New("cannot execute write statement in a read-only transaction")
	ErrSerializationFailure = errors.New("could not serialize access due to read/write dependencies among transactions")
	ErrSavepointNotFound    = errors.New("savepoint does not exist")
)

// IsolationLevel controls MVCC visibility and conflict detection semantics for a Tx.
type IsolationLevel uint8

const (
	// IsolationRepeatableRead is the default MVCC Snapshot Isolation level (fixed ReadTS + first-committer-wins).
	IsolationRepeatableRead IsolationLevel = iota
	// IsolationReadCommitted refreshes ReadTS at the start of every statement inside the transaction.
	IsolationReadCommitted
	// IsolationSerializable enforces Snapshot Isolation plus commit-time read-write conflict (write-skew) detection.
	IsolationSerializable
)

func (l IsolationLevel) String() string {
	switch l {
	case IsolationReadCommitted:
		return "read committed"
	case IsolationSerializable:
		return "serializable"
	default:
		return "repeatable read"
	}
}

// Savepoint captures a named rollback point within an active transaction.
type Savepoint struct {
	Name string
	Snap WriteSnapshot
}

// TxState indicates the lifecycle state of a transaction.
type TxState uint8

const (
	TxActive TxState = iota
	TxCommitted
	TxAborted
)

// Tx represents an active MVCC transaction.
type Tx struct {
	ID              uint64
	ReadTS          uint64
	CommitTS        uint64
	ReadOnly        bool
	Isolation       IsolationLevel
	HasExecutedStmt bool
	State           TxState

	// Buffered mutations (never touch shared B+Trees until Commit!)
	TableWrites map[uint32]*TableWriteBuf
	IndexWrites map[uint32]*IndexWriteBuf

	// Nested savepoint stack for SAVEPOINT / ROLLBACK TO / RELEASE
	Savepoints []Savepoint

	// Read-set tracking (populated ONLY when Isolation == IsolationSerializable)
	ReadPKs        map[uint32]map[string]struct{}
	ReadTableScans map[uint32]struct{}

	// Held row-level exclusive write locks
	HeldLocks []LockKey
	lockSet   map[LockKey]struct{}

	mgr *Manager
}

// AcquireRowLock acquires an exclusive write lock on (tableID, logicalKey) for this transaction.
func (tx *Tx) AcquireRowLock(tableID uint32, logicalKey []byte) error {
	return tx.acquireLockKey(LockKey{TableID: tableID, Key: string(logicalKey)})
}

// AcquireUniqueLock acquires an exclusive write lock on a UNIQUE index key (indexID, uniquePrefix)
// so concurrent transactions with distinct PKs cannot race to violate UNIQUE constraints or upserts.
func (tx *Tx) AcquireUniqueLock(indexID uint32, uniquePrefix []byte) error {
	return tx.acquireLockKey(LockKey{TableID: indexID, Key: string(uniquePrefix), IsIndex: true})
}

func (tx *Tx) acquireLockKey(lk LockKey) error {
	if tx.lockSet != nil {
		if _, held := tx.lockSet[lk]; held {
			return nil
		}
	}
	acquiredKey, isNew, err := tx.mgr.locks.AcquireKey(tx.ID, lk, tx.mgr.lockTimeout)
	if err != nil {
		return err
	}
	if isNew {
		if tx.lockSet == nil {
			tx.lockSet = make(map[LockKey]struct{})
		}
		tx.lockSet[acquiredKey] = struct{}{}
		tx.HeldLocks = append(tx.HeldLocks, acquiredKey)
	}
	return nil
}

// TableBuf returns (creating if needed) the write buffer for tableID.
func (tx *Tx) TableBuf(tableID uint32) *TableWriteBuf {
	if tx.TableWrites == nil {
		tx.TableWrites = make(map[uint32]*TableWriteBuf)
	}
	b, ok := tx.TableWrites[tableID]
	if !ok {
		b = NewTableWriteBuf(tableID)
		tx.TableWrites[tableID] = b
	}
	return b
}

// IndexBuf returns (creating if needed) the write buffer for indexID.
func (tx *Tx) IndexBuf(indexID uint32) *IndexWriteBuf {
	if tx.IndexWrites == nil {
		tx.IndexWrites = make(map[uint32]*IndexWriteBuf)
	}
	b, ok := tx.IndexWrites[indexID]
	if !ok {
		b = NewIndexWriteBuf(indexID)
		tx.IndexWrites[indexID] = b
	}
	return b
}

// HasWrites reports whether this transaction has buffered any mutations.
func (tx *Tx) HasWrites() bool {
	for _, tb := range tx.TableWrites {
		if len(tb.Ops) > 0 {
			return true
		}
	}
	for _, ib := range tx.IndexWrites {
		if len(ib.Ops) > 0 {
			return true
		}
	}
	return false
}

// WriteSnapshot captures a transaction's write buffers for statement-level rollback.
type WriteSnapshot struct {
	tableWrites map[uint32]*TableWriteBuf
	indexWrites map[uint32]*IndexWriteBuf
}

// SnapshotWrites saves a copy of the transaction's current write buffers.
func (tx *Tx) SnapshotWrites() WriteSnapshot {
	var snap WriteSnapshot
	if len(tx.TableWrites) > 0 {
		snap.tableWrites = make(map[uint32]*TableWriteBuf, len(tx.TableWrites))
		for id, tb := range tx.TableWrites {
			snap.tableWrites[id] = tb.Clone()
		}
	}
	if len(tx.IndexWrites) > 0 {
		snap.indexWrites = make(map[uint32]*IndexWriteBuf, len(tx.IndexWrites))
		for id, ib := range tx.IndexWrites {
			snap.indexWrites[id] = ib.Clone()
		}
	}
	return snap
}

// Clone creates an independent copy of snap so repeated ROLLBACK TO SAVEPOINT calls
// always restore the exact original state without mutating the saved snapshot.
func (s WriteSnapshot) Clone() WriteSnapshot {
	var cp WriteSnapshot
	if len(s.tableWrites) > 0 {
		cp.tableWrites = make(map[uint32]*TableWriteBuf, len(s.tableWrites))
		for id, tb := range s.tableWrites {
			cp.tableWrites[id] = tb.Clone()
		}
	}
	if len(s.indexWrites) > 0 {
		cp.indexWrites = make(map[uint32]*IndexWriteBuf, len(s.indexWrites))
		for id, ib := range s.indexWrites {
			cp.indexWrites[id] = ib.Clone()
		}
	}
	return cp
}

// RestoreWrites rolls back a transaction's write buffers to a previously captured snapshot.
func (tx *Tx) RestoreWrites(snap WriteSnapshot) {
	tx.TableWrites = snap.tableWrites
	tx.IndexWrites = snap.indexWrites
}

// Savepoint pushes a named savepoint onto tx's savepoint stack.
func (tx *Tx) Savepoint(name string) {
	tx.Savepoints = append(tx.Savepoints, Savepoint{
		Name: name,
		Snap: tx.SnapshotWrites(),
	})
}

// RollbackToSavepoint restores write buffers to the most recent savepoint matching name,
// keeps that savepoint active (PostgreSQL/SQL standard), and discards any newer savepoints.
func (tx *Tx) RollbackToSavepoint(name string) error {
	for i := len(tx.Savepoints) - 1; i >= 0; i-- {
		if strings.EqualFold(tx.Savepoints[i].Name, name) {
			tx.RestoreWrites(tx.Savepoints[i].Snap.Clone())
			tx.Savepoints = tx.Savepoints[:i+1]
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrSavepointNotFound, name)
}

// ReleaseSavepoint destroys the most recent savepoint matching name (and any nested savepoints
// created after it) while preserving all buffered writes.
func (tx *Tx) ReleaseSavepoint(name string) error {
	for i := len(tx.Savepoints) - 1; i >= 0; i-- {
		if strings.EqualFold(tx.Savepoints[i].Name, name) {
			tx.Savepoints = tx.Savepoints[:i]
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrSavepointNotFound, name)
}

// RecordPKRead records a point PK lookup for SERIALIZABLE read-write conflict detection.
func (tx *Tx) RecordPKRead(tableID uint32, pk []byte) {
	if tx == nil || tx.Isolation != IsolationSerializable {
		return
	}
	if tx.ReadPKs == nil {
		tx.ReadPKs = make(map[uint32]map[string]struct{})
	}
	m := tx.ReadPKs[tableID]
	if m == nil {
		m = make(map[string]struct{})
		tx.ReadPKs[tableID] = m
	}
	m[string(pk)] = struct{}{}
}

// RecordTableScan records a table/index range scan for SERIALIZABLE write-skew detection.
func (tx *Tx) RecordTableScan(tableID uint32) {
	if tx == nil || tx.Isolation != IsolationSerializable {
		return
	}
	if tx.ReadTableScans == nil {
		tx.ReadTableScans = make(map[uint32]struct{})
	}
	tx.ReadTableScans[tableID] = struct{}{}
}

// Manager coordinates MVCC timestamps, active read snapshots, GC watermarks, and row locks.
type Manager struct {
	nextTxID    atomic.Uint64
	visibleTS   atomic.Uint64
	locks       *LockManager
	lockTimeout time.Duration

	activeMu    sync.Mutex
	activeReads map[uint64]uint64 // txID -> readTS
}

// NewManager initializes a Transaction Manager starting from initialTS (e.g., recovered MetaState.NextTxID).
func NewManager(initialTS uint64) *Manager {
	m := &Manager{
		locks:       NewLockManager(),
		lockTimeout: DefaultLockTimeout,
		activeReads: make(map[uint64]uint64),
	}
	m.nextTxID.Store(initialTS)
	m.visibleTS.Store(initialTS)
	return m
}

// Begin starts a new MVCC transaction with default REPEATABLE READ (Snapshot Isolation).
func (m *Manager) Begin(readOnly bool) *Tx {
	return m.BeginWithOptions(readOnly, IsolationRepeatableRead)
}

// BeginWithOptions starts a new MVCC transaction with explicit readOnly and isolation level.
func (m *Manager) BeginWithOptions(readOnly bool, isolation IsolationLevel) *Tx {
	id := m.nextTxID.Add(1)
	m.activeMu.Lock()
	readTS := m.visibleTS.Load()
	m.activeReads[id] = readTS
	m.activeMu.Unlock()

	return &Tx{
		ID:        id,
		ReadTS:    readTS,
		ReadOnly:  readOnly,
		Isolation: isolation,
		State:     TxActive,
		mgr:       m,
	}
}

// RefreshReadTS advances a READ COMMITTED transaction's snapshot to the latest committed visibleTS.
func (m *Manager) RefreshReadTS(tx *Tx) {
	if tx == nil || tx.State != TxActive {
		return
	}
	m.activeMu.Lock()
	readTS := m.visibleTS.Load()
	tx.ReadTS = readTS
	m.activeReads[tx.ID] = readTS
	m.activeMu.Unlock()
}

// AllocCommitTS allocates the next strictly increasing commit timestamp.
func (m *Manager) AllocCommitTS() uint64 {
	return m.nextTxID.Add(1)
}

// AdvanceVisibleTS publishes commitTS so subsequent transactions see it.
func (m *Manager) AdvanceVisibleTS(ts uint64) {
	for {
		cur := m.visibleTS.Load()
		if ts <= cur {
			return
		}
		if m.visibleTS.CompareAndSwap(cur, ts) {
			return
		}
	}
}

// VisibleTS returns the latest committed visible timestamp.
func (m *Manager) VisibleTS() uint64 {
	return m.visibleTS.Load()
}

// NextTxID returns the highest allocated transaction ID (for MetaPage persistence).
func (m *Manager) NextTxID() uint64 {
	return m.nextTxID.Load()
}

// SetFloorTS advances internal counters to at least ts (used during WAL crash recovery).
func (m *Manager) SetFloorTS(ts uint64) {
	for {
		cur := m.nextTxID.Load()
		if ts <= cur || m.nextTxID.CompareAndSwap(cur, ts) {
			break
		}
	}
	m.AdvanceVisibleTS(ts)
}

// Finish deregisters tx's snapshot and releases all row write locks.
func (m *Manager) Finish(tx *Tx, committed bool) {
	if tx.State != TxActive {
		return
	}
	if committed {
		tx.State = TxCommitted
	} else {
		tx.State = TxAborted
	}
	if len(tx.HeldLocks) > 0 {
		m.locks.ReleaseAll(tx.ID, tx.HeldLocks)
		tx.HeldLocks = nil
		tx.lockSet = nil
	}
	m.activeMu.Lock()
	delete(m.activeReads, tx.ID)
	m.activeMu.Unlock()
}

// MinActiveReadTS returns the safe MVCC Garbage Collection watermark.
// Any version strictly older than a committed version with ts <= MinActiveReadTS()
// can never be observed by any current or future transaction and may be pruned.
func (m *Manager) MinActiveReadTS() uint64 {
	m.activeMu.Lock()
	minTS := m.visibleTS.Load()
	for _, rts := range m.activeReads {
		if rts < minTS {
			minTS = rts
		}
	}
	m.activeMu.Unlock()
	return minTS
}
