package txn

import (
	"fmt"
	"maps"
	"math/rand"
	"reflect"
	"testing"
)

type txState struct {
	table  map[string]RowWrite
	index  map[string]IndexWrite
	unique map[string][]byte
	over   bool
}

func capture(tx *Tx) txState {
	st := txState{table: map[string]RowWrite{}, index: map[string]IndexWrite{}, unique: map[string][]byte{}}
	if tb := tx.TableWrites[1]; tb != nil {
		maps.Copy(st.table, tb.Ops)
		st.over = tb.oversized
	}
	if ib := tx.IndexWrites[1]; ib != nil {
		maps.Copy(st.index, ib.Ops)
		maps.Copy(st.unique, ib.uniqueLive)
	}
	return st
}

// Restoring a snapshot must give back exactly the state in which it was taken, for any
// nesting of snapshots and any mix of writes.
func TestUndoLogMatchesFullCopies(t *testing.T) {
	for seed := int64(0); seed < 200; seed++ {
		rnd := rand.New(rand.NewSource(seed))
		tx := NewManager(1).Begin(false)
		snaps := []WriteSnapshot{tx.SnapshotWrites()}
		want := []txState{capture(tx)}
		for step := 0; step < 300; step++ {
			key := []byte(fmt.Sprintf("k%d", rnd.Intn(12)))
			switch rnd.Intn(8) {
			case 0:
				snaps, want = append(snaps, tx.SnapshotWrites()), append(want, capture(tx))
			case 1:
				i := rnd.Intn(len(snaps))
				tx.RestoreWrites(snaps[i])
				if got := capture(tx); !reflect.DeepEqual(got, want[i]) {
					t.Fatalf("seed %d step %d: got %v, want %v", seed, step, got, want[i])
				}
				snaps, want = snaps[:i+1], want[:i+1]
			case 2, 3:
				tx.TableBuf(1).Put(key, []byte{byte(step)})
			case 4:
				tx.TableBuf(1).Delete(key)
			case 5:
				tx.IndexBuf(1).PutUnique(key, key[:2], []byte{byte(step)})
			case 6:
				tx.IndexBuf(1).DeleteUnique(key, key[:2])
			case 7:
				if rnd.Intn(10) == 0 {
					tx.TableBuf(1).Put(make([]byte, MaxLogicalKeyLen+1), nil)
				}
			}
			if tb := tx.TableWrites[1]; tb != nil && len(tb.SortedKeys()) != len(tb.Ops) {
				t.Fatalf("seed %d: stale sorted keys", seed)
			}
		}
	}
}
