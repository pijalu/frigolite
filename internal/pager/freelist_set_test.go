// Freelist membership-set tracking: the memoized freeSet must answer
// IsPageOnFreelist identically to a fresh chain walk after every chain
// mutation (the incremental-delta contract in freelist.go), and header
// restores (snapshot, zeroed chain) must invalidate it.

package pager

import (
	"encoding/binary"
	"testing"
)

// chainMembership walks the on-disk freelist chain and returns the pages it
// names (trunks + leaves) — the truth the memoized set must match.
func chainMembership(t *testing.T, p *Pager) map[uint32]struct{} {
	t.Helper()
	out := map[uint32]struct{}{}
	cur := binary.BigEndian.Uint32(p.header[32:36])
	n := binary.BigEndian.Uint32(p.header[36:40])
	for visited := uint32(0); cur != 0 && visited <= n; visited++ {
		if _, dup := out[cur]; dup {
			t.Fatalf("freelist chain cycle at trunk %d", cur)
		}
		tr, ok := p.readFreelistTrunkLocked(cur)
		if !ok {
			t.Fatalf("unreadable freelist trunk %d", cur)
		}
		out[cur] = struct{}{}
		for _, leaf := range tr.leaves {
			out[leaf] = struct{}{}
		}
		cur = tr.next
	}
	return out
}

// isFreeSnapshot answers IsPageOnFreelist for every page in the file.
func isFreeSnapshot(p *Pager) map[uint32]bool {
	out := map[uint32]bool{}
	for pgno := uint32(2); pgno <= p.numPages; pgno++ {
		out[pgno] = IsPageOnFreelist(p, pgno)
	}
	return out
}

// requireChainParity fails when the memoized set's answers differ from a
// forced chain rebuild's answers.
func requireChainParity(t *testing.T, p *Pager) {
	t.Helper()
	live := isFreeSnapshot(p)
	p.freeSet = nil // force the next query to rebuild from the chain
	rebuilt := isFreeSnapshot(p)
	for pgno, free := range live {
		if rebuilt[pgno] != free {
			t.Errorf("page %d: incremental set says free=%v, chain rebuild says %v",
				pgno, free, rebuilt[pgno])
		}
	}
	want := chainMembership(t, p)
	for pgno := range live {
		_, onChain := want[pgno]
		if live[pgno] != onChain {
			t.Errorf("page %d: set says free=%v, chain membership=%v",
				pgno, live[pgno], onChain)
		}
	}
}

// TestFreelistSetTracksMutations frees pages (leaf add + new head trunk),
// pops them through both allocation modes (the default first-leaf pop and
// the BTALLOC_LE search-list pop), and requires the memoized set to match a
// fresh chain walk at every step.
func TestFreelistSetTracksMutations(t *testing.T) {
	p := OpenInMemory(1024)
	defer p.Close()

	allocPagesLocked(p, 8)
	if err := p.FreePage(7); err != nil {
		t.Fatalf("FreePage(7): %v", err)
	}
	if err := p.FreePage(5); err != nil {
		t.Fatalf("FreePage(5): %v", err)
	}
	if err := p.FreePage(3); err != nil {
		t.Fatalf("FreePage(3): %v", err)
	}
	// Materialize the set, then keep mutating through every mutator.
	if !IsPageOnFreelist(p, 3) {
		t.Fatal("page 3 freed but not on the freelist")
	}
	requireChainParity(t, p)

	if err := p.FreePage(4); err != nil { // leaf add on the head trunk
		t.Fatalf("FreePage(4): %v", err)
	}
	if !IsPageOnFreelist(p, 4) {
		t.Fatal("page 4 freed but not on the freelist")
	}

	// Default pop (allocateFreelistLocked): head trunk or first leaf.
	if _, err := p.AllocatePageANY(); err != nil {
		t.Fatalf("AllocatePageANY: %v", err)
	}
	requireChainParity(t, p)

	// Search-list pop (allocateFreelistNearLocked via AllocatePageLE).
	if _, err := p.AllocatePageLE(6); err != nil {
		t.Fatalf("AllocatePageLE(6): %v", err)
	}
	if err := p.FreePage(6); err != nil { // new head trunk path
		t.Fatalf("FreePage(6): %v", err)
	}
	requireChainParity(t, p)
}

// TestFreelistSetSnapshotRestoreInvalidates frees a page, snapshots, frees
// another, then restores: the restored chain is the pre-statement truth, so
// the second page must report not-free again and the first must stay free.
func TestFreelistSetSnapshotRestoreInvalidates(t *testing.T) {
	p := OpenInMemory(1024)
	defer p.Close()

	allocPagesLocked(p, 6)
	if err := p.FreePage(3); err != nil {
		t.Fatalf("FreePage(3): %v", err)
	}
	if !IsPageOnFreelist(p, 3) {
		t.Fatal("page 3 freed but not on the freelist")
	}
	snap := p.Snapshot()
	if err := p.FreePage(4); err != nil {
		t.Fatalf("FreePage(4): %v", err)
	}
	if !IsPageOnFreelist(p, 4) {
		t.Fatal("page 4 freed but not on the freelist")
	}

	p.Restore(snap)
	if IsPageOnFreelist(p, 4) {
		t.Error("page 4 is free after restoring the pre-freedom snapshot")
	}
	if !IsPageOnFreelist(p, 3) {
		t.Error("page 3 should still be free after the restore")
	}
	requireChainParity(t, p)
}

// TestFreelistSetZeroChainInvalidates zeroes the chain (the full
// autovacuum drain's post-state) and requires empty membership.
func TestFreelistSetZeroChainInvalidates(t *testing.T) {
	p := OpenInMemory(1024)
	defer p.Close()

	allocPagesLocked(p, 6)
	if err := p.FreePage(3); err != nil {
		t.Fatalf("FreePage(3): %v", err)
	}
	if !IsPageOnFreelist(p, 3) {
		t.Fatal("page 3 freed but not on the freelist")
	}
	p.ZeroFreelistChain()
	if IsPageOnFreelist(p, 3) {
		t.Error("page 3 reports free after the chain was zeroed")
	}
	requireChainParity(t, p)
}
