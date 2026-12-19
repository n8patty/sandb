package txn

import (
	"errors"
	"sync"
	"time"
)

var (
	ErrWriteConflict = errors.New("write-write conflict: serialization failure, please retry transaction")
	ErrLockTimeout   = errors.New("lock wait timeout exceeded")
)

const (
	lockShardCount = 64
	lockShardMask  = lockShardCount - 1
)

// LockKey identifies a single logical row in a table or a UNIQUE index key.
type LockKey struct {
	TableID uint32
	Key     string
	IsIndex bool
}

type lockEntry struct {
	ownerTx uint64
	waiters []chan struct{}
}

type lockShard struct {
	mu    sync.Mutex
	locks map[LockKey]*lockEntry
}

// LockManager provides sharded row-level exclusive write locks with bounded wait
// to serialize conflicting writers and prevent indefinite deadlocks.
type LockManager struct {
	shards [lockShardCount]lockShard
}

func NewLockManager() *LockManager {
	lm := &LockManager{}
	for i := range lm.shards {
		lm.shards[i].locks = make(map[LockKey]*lockEntry)
	}
	return lm
}

func (lm *LockManager) shardFor(lk LockKey) *lockShard {
	const (
		offset32 = 2166136261
		prime32  = 16777619
	)
	h := uint32(offset32)
	h = (h ^ (lk.TableID & 0xff)) * prime32
	h = (h ^ ((lk.TableID >> 8) & 0xff)) * prime32
	h = (h ^ ((lk.TableID >> 16) & 0xff)) * prime32
	h = (h ^ ((lk.TableID >> 24) & 0xff)) * prime32
	if lk.IsIndex {
		h = (h ^ 1) * prime32
	}
	for i := 0; i < len(lk.Key); i++ {
		h = (h ^ uint32(lk.Key[i])) * prime32
	}
	return &lm.shards[h&lockShardMask]
}

// Acquire acquires an exclusive write lock on (tableID, key) for txID.
// Re-entrant for the same txID. Waits up to timeout if another transaction holds the lock.
func (lm *LockManager) Acquire(txID uint64, tableID uint32, key []byte, timeout time.Duration) (LockKey, bool, error) {
	return lm.AcquireKey(txID, LockKey{TableID: tableID, Key: string(key)}, timeout)
}

// AcquireKey acquires an exclusive write lock on lk for txID.
// Re-entrant for the same txID. Waits up to timeout if another transaction holds the lock.
func (lm *LockManager) AcquireKey(txID uint64, lk LockKey, timeout time.Duration) (LockKey, bool, error) {
	sh := lm.shardFor(lk)

	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}

	for {
		sh.mu.Lock()
		entry, exists := sh.locks[lk]
		if !exists {
			sh.locks[lk] = &lockEntry{ownerTx: txID}
			sh.mu.Unlock()
			return lk, true, nil
		}
		if entry.ownerTx == txID {
			sh.mu.Unlock()
			return lk, false, nil
		}

		// Wait-Die deadlock prevention:
		// Wait edges strictly require waiter.txID < owner.txID, making wait-for cycles
		// mathematically impossible! Younger txns abort immediately with ErrWriteConflict.
		if timeout <= 0 || txID > entry.ownerTx {
			sh.mu.Unlock()
			return LockKey{}, false, ErrWriteConflict
		}

		rem := time.Until(deadline)
		if rem <= 0 {
			sh.mu.Unlock()
			return LockKey{}, false, ErrLockTimeout
		}

		ch := make(chan struct{})
		entry.waiters = append(entry.waiters, ch)
		sh.mu.Unlock()

		timer := time.NewTimer(rem)
		select {
		case <-ch:
			timer.Stop()
			// Retry acquisition in loop.
		case <-timer.C:
			return LockKey{}, false, ErrLockTimeout
		}
	}
}

// ReleaseAll releases all locks held by txID in keys and wakes any waiting transactions.
func (lm *LockManager) ReleaseAll(txID uint64, keys []LockKey) {
	for _, lk := range keys {
		sh := lm.shardFor(lk)
		sh.mu.Lock()
		if entry, ok := sh.locks[lk]; ok && entry.ownerTx == txID {
			delete(sh.locks, lk)
			for _, ch := range entry.waiters {
				close(ch)
			}
		}
		sh.mu.Unlock()
	}
}
