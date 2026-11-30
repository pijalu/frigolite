package btree

import (
	"math/rand"
	"testing"

	"github.com/pijalu/frigolite/internal/storage"
)

// TestIndexLeafWindowPoolReset pins the buffer-only contract: a pooled window
// comes back with zero-length buffers, no retained page/cell/parent references,
// and no stale pointer slots in its reused backing arrays.
func TestIndexLeafWindowPoolReset(t *testing.T) {
	w := acquireIndexLeafWindow(3, 8, 2)
	cell := &storage.Cell{Type: storage.CellIndexLeaf}
	st := acquireSplitStaging()
	w.coff[0], w.cntOld[0], w.used[0] = 11, 13, 17
	w.all = append(w.all, splitEntry{cell: cell, key: []byte("stale")})
	w.sizes = append(w.sizes, 19)
	w.cntNew = append(w.cntNew, 23)
	w.oldDiv[cell] = true
	w.oldPay = append(w.oldPay, []byte("payload"))
	w.staging = append(w.staging, st)
	w.parent = &storage.BTreePage{}
	w.parentPlan = &indexBalanceParentPlan{}
	w.gather = &indexBalanceGather{}
	w.parentCo, w.ptrBase = 7, 9
	w.bulk, w.needsExtra = true, true
	w.release()

	w2 := acquireIndexLeafWindow(2, 4, 1)
	if len(w2.coff) != 2 || len(w2.cntOld) != 2 || len(w2.used) != 2 {
		t.Fatalf("int buffers not resized: coff=%d cntOld=%d used=%d", len(w2.coff), len(w2.cntOld), len(w2.used))
	}
	if len(w2.all) != 0 || len(w2.sizes) != 0 || len(w2.cntNew) != 0 {
		t.Fatalf("entry buffers not truncated: all=%d sizes=%d cntNew=%d", len(w2.all), len(w2.sizes), len(w2.cntNew))
	}
	if cap(w2.all) < 4 || cap(w2.sizes) < 4 || cap(w2.staging) < 2 {
		t.Fatalf("buffers not pre-sized: all=%d sizes=%d staging=%d", cap(w2.all), cap(w2.sizes), cap(w2.staging))
	}
	if len(w2.oldDiv) != 0 || len(w2.oldPay) != 0 || len(w2.staging) != 0 {
		t.Fatalf("pointer buffers retained: oldDiv=%d oldPay=%d staging=%d", len(w2.oldDiv), len(w2.oldPay), len(w2.staging))
	}
	if w2.parent != nil || w2.parentPlan != nil || w2.gather != nil || w2.parentPg != nil {
		t.Fatal("pooled window retained page/parent/gather references")
	}
	if w2.bulk || w2.needsExtra || w2.parentCo != 0 || w2.ptrBase != 0 {
		t.Fatalf("flags not reset: bulk=%v extra=%v parentCo=%d ptrBase=%d", w2.bulk, w2.needsExtra, w2.parentCo, w2.ptrBase)
	}
	if w2 == w {
		allSlots := w2.all[:cap(w2.all)]
		for i := range allSlots {
			if allSlots[i].cell != nil || allSlots[i].cellData != nil || allSlots[i].key != nil {
				t.Fatalf("stale splitEntry at slot %d", i)
			}
		}
		paySlots := w2.oldPay[:cap(w2.oldPay)]
		for i := range paySlots {
			if paySlots[i] != nil {
				t.Fatalf("stale payload at slot %d", i)
			}
		}
	}
	w2.release()
}

// TestIndexLeafWindowPooledSplitChurn exercises the pooled leaf window through
// randomized multi-level index inserts, then checks the full index-entry walk
// (leaf cells plus interior divider entries) returns exactly the inserted set.
func TestIndexLeafWindowPooledSplitChurn(t *testing.T) {
	bt := newIndexTree(t)
	defer bt.Close()
	bt.SetIndexKeyInfo(singleKeyInfo(), nil)

	const n = 2500
	rng := rand.New(rand.NewSource(31))
	keys := rng.Perm(n)
	want := make(map[string]bool, n)
	for i, key := range keys {
		vals := []interface{}{int64(key), int64(i + 1)}
		insertIndexRecord(t, bt, vals)
		want[string(indexPayload(t, vals))] = true
	}
	if leaves := leafPageCount(t, bt); leaves < 2 {
		t.Fatalf("tree is single-leaf (%d); split window was not exercised", leaves)
	}

	got := entryPayloads(t, bt)
	if len(got) != n {
		t.Fatalf("walk returned %d entries, want %d", len(got), n)
	}
	seen := make(map[string]bool, n)
	for _, payload := range got {
		key := string(payload)
		if seen[key] {
			t.Fatalf("duplicate entry in full walk: %x", payload)
		}
		seen[key] = true
	}
	for payload := range want {
		if !seen[payload] {
			t.Fatalf("entry %x missing from full walk", []byte(payload))
		}
	}
}
