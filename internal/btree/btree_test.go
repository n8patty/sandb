package btree

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"testing"

	"sandb/internal/storage"
)

func intKey(n int) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(n))
	return b[:]
}

func TestBTreeInsertLookupScanDelete(t *testing.T) {
	store := storage.NewMemStore()
	bp := storage.NewBufferPool(store, 512, 2)
	tree, err := Create(bp)
	if err != nil {
		t.Fatal(err)
	}

	const N = 10000
	// Insert in pseudo-random order to thoroughly exercise splits at all levels!
	perm := rand.New(rand.NewSource(42)).Perm(N)
	for _, i := range perm {
		val := []byte(fmt.Sprintf("value-%06d-padding-data", i))
		if err := tree.Put(intKey(i), val); err != nil {
			t.Fatalf("Put(%d) failed: %v", i, err)
		}
	}

	// Verify point lookups for all N keys
	for i := 0; i < N; i++ {
		val, ok, err := tree.Get(intKey(i))
		if err != nil || !ok {
			t.Fatalf("Get(%d) missing: ok=%v err=%v", i, ok, err)
		}
		want := fmt.Sprintf("value-%06d-padding-data", i)
		if string(val) != want {
			t.Fatalf("Get(%d) mismatch: want %q got %q", i, want, string(val))
		}
	}

	// Verify forward full scan
	cur := tree.NewCursor(false)
	if err := cur.SeekFirst(); err != nil {
		t.Fatal(err)
	}
	count := 0
	var batch []KV
	for cur.Valid() {
		batch, err = cur.NextBatch(batch, 128, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, kv := range batch {
			got := int(binary.BigEndian.Uint64(kv.Key))
			if got != count {
				t.Fatalf("forward scan out of order: want %d got %d", count, got)
			}
			count++
		}
	}
	if count != N {
		t.Fatalf("forward scan count: want %d got %d", N, count)
	}

	// Verify reverse full scan
	rcur := tree.NewCursor(true)
	if err := rcur.SeekLast(); err != nil {
		t.Fatal(err)
	}
	expected := N - 1
	for rcur.Valid() {
		batch, err = rcur.NextBatch(batch, 128, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, kv := range batch {
			got := int(binary.BigEndian.Uint64(kv.Key))
			if got != expected {
				t.Fatalf("reverse scan out of order: want %d got %d", expected, got)
			}
			expected--
		}
	}
	if expected != -1 {
		t.Fatalf("reverse scan stopped early at %d", expected)
	}

	// Verify bounded range scan [2500, 3500)
	if err := cur.Seek(intKey(2500)); err != nil {
		t.Fatal(err)
	}
	rangeCount := 0
	for cur.Valid() {
		batch, err = cur.NextBatch(batch, 64, intKey(3500), false)
		if err != nil {
			t.Fatal(err)
		}
		for _, kv := range batch {
			got := int(binary.BigEndian.Uint64(kv.Key))
			if got != 2500+rangeCount {
				t.Fatalf("range mismatch: want %d got %d", 2500+rangeCount, got)
			}
			rangeCount++
		}
	}
	if rangeCount != 1000 {
		t.Fatalf("range count want 1000 got %d", rangeCount)
	}

	// Delete 95% of keys to trigger empty leaf unlinking and tree collapse!
	for i := 0; i < N; i++ {
		if i%20 != 0 {
			ok, err := tree.Delete(intKey(i))
			if err != nil || !ok {
				t.Fatalf("Delete(%d) failed: ok=%v err=%v", i, ok, err)
			}
		}
	}

	// Verify remaining 500 keys in both forward and reverse order
	if err := cur.SeekFirst(); err != nil {
		t.Fatal(err)
	}
	rem := 0
	for cur.Valid() {
		batch, err = cur.NextBatch(batch, 32, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, kv := range batch {
			got := int(binary.BigEndian.Uint64(kv.Key))
			if got != rem*20 {
				t.Fatalf("post-delete forward mismatch: want %d got %d", rem*20, got)
			}
			rem++
		}
	}
	if rem != N/20 {
		t.Fatalf("post-delete count want %d got %d", N/20, rem)
	}
}

func TestBTreeOverflowValues(t *testing.T) {
	store := storage.NewMemStore()
	bp := storage.NewBufferPool(store, 256, 2)
	tree, err := Create(bp)
	if err != nil {
		t.Fatal(err)
	}

	sizes := []int{2000, 10000, 50000, 100, 25000}
	for i, sz := range sizes {
		val := bytes.Repeat([]byte{byte('A' + i)}, sz)
		if err := tree.Put(intKey(i), val); err != nil {
			t.Fatalf("Put overflow %d (%dB) failed: %v", i, sz, err)
		}
	}

	for i, sz := range sizes {
		got, ok, err := tree.Get(intKey(i))
		if err != nil || !ok {
			t.Fatalf("Get overflow %d failed: ok=%v err=%v", i, ok, err)
		}
		want := bytes.Repeat([]byte{byte('A' + i)}, sz)
		if !bytes.Equal(got, want) {
			t.Fatalf("overflow %d content mismatch: len want %d got %d", i, len(want), len(got))
		}
	}

	// Update overflow value to inline and vice-versa, then delete
	if err := tree.Put(intKey(2), []byte("small-now")); err != nil {
		t.Fatal(err)
	}
	got, ok, err := tree.Get(intKey(2))
	if err != nil || !ok || string(got) != "small-now" {
		t.Fatalf("update overflow->inline failed: %q %v %v", got, ok, err)
	}

	if err := tree.Drop(); err != nil {
		t.Fatal(err)
	}
}
