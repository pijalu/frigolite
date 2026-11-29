// C-parity freelist machinery (P8.INCRVACUUM phase16).
//
// The on-disk freelist chain is the single source of truth, exactly as in
// btree.c: header[32:36] = first trunk page, header[36:40] = number of free
// pages (trunks + leaves), and each trunk page stores [0:4] = next trunk,
// [4:8] = leaf count, [8:8+4k] = leaf page numbers. There is deliberately
// NO in-memory shadow of the chain (no freePages set, no trunk/leaf maps):
// every membership query reads the chain or the pointer-map, mirroring
// allocateBtreePage / freePage2 / incrVacuumStep.
package pager

import (
	"encoding/binary"
	"fmt"
	"github.com/pijalu/frigolite/internal/storage"
)

// maxTrunkLeaves returns the btree.c back-compat leaf cap: a trunk takes
// another leaf only while its leaf count is below usableSize/4 - 8
// (freePage2: "newer versions of SQLite still avoid using the last six
// entries in the freelist trunk page array"; src/btree.c:6871). The cap is
// computed from usableSize — pageSize minus the header's reserved bytes —
// not from pageSize, so databases with reserved space do not overfill
// trunks past the limit readers accept.
func (p *Pager) maxTrunkLeaves() uint32 {
	return p.UsableSize()/4 - 8
}

// journalPageBeforeLocked appends the page's on-disk (pre-transaction)
// image to the rollback journal, mirroring sqlite3PagerWrite's
// before-image capture. Pages are flushed only at COMMIT, so the file
// image of a dirty page is still its transaction-start state — the image
// ROLLBACK must restore. Caller holds p.mu.
func (p *Pager) journalPageBeforeLocked(pgno uint32) {
	if p.journalFile == nil {
		return
	}
	off := int64(pgno-1) * int64(p.pageSize)
	before := make([]byte, p.pageSize)
	if _, err := p.file.ReadAt(before, off); err == nil {
		_ = p.appendRollbackRecordLocked(pgno, before)
	}
}

// mirrorHeaderToPage1Locked copies the header bytes into the cached page 1
// so the next flush writes them (page 1's Data and p.header are separate
// buffers). Caller holds p.mu.
func (p *Pager) mirrorHeaderToPage1Locked() {
	p.markDirtyLocked(1)
	if pg, ok := p.pages[1]; ok && pg != nil {
		copy(pg.Data[:HeaderSize], p.header)
	}
}

// grabPageLocked returns the page for pgno, allocating a fresh zeroed
// buffer when it is not cached. A freelist pop hands the page out for
// immediate reuse (btreeGetUnusedPage + PAGER_GET_NOCONTENT semantics:
// free-page content is garbage and is not journaled). Caller holds p.mu.
func (p *Pager) grabPageLocked(pgno uint32) *Page {
	if pg, ok := p.pages[pgno]; ok && pg != nil {
		p.markDirtyLocked(pgno)
		return pg
	}
	pg := &Page{Data: make([]byte, p.pageSize), PageNum: pgno}
	p.pages[pgno] = pg
	p.markDirtyLocked(pgno)
	return pg
}

// freelistTrunk is one trunk page read from the chain.
type freelistTrunk struct {
	pgno   uint32
	next   uint32
	leaves []uint32
}

// readFreelistTrunkLocked reads trunk page pgno. Returns ok=false when the
// page is unreadable or not trunk-shaped (too small). Caller holds p.mu.
func (p *Pager) readFreelistTrunkLocked(pgno uint32) (freelistTrunk, bool) {
	if pgno < 2 || pgno > p.numPages {
		return freelistTrunk{}, false
	}
	pg, err := p.readPageLocked(pgno)
	if err != nil || len(pg.Data) < 8 {
		return freelistTrunk{}, false
	}
	t := freelistTrunk{pgno: pgno, next: binary.BigEndian.Uint32(pg.Data[0:4])}
	k := binary.BigEndian.Uint32(pg.Data[4:8])
	if k > p.maxTrunkLeaves()+2 {
		// Leaf count above the hard ceiling (usableSize/4 - 2) is
		// corruption in btree.c (allocateBtreePage) — treat the trunk
		// as unreadable rather than walking into the array.
		return freelistTrunk{}, false
	}
	for i := uint32(0); i < k; i++ {
		off := 8 + i*4
		if int(off)+4 > len(pg.Data) {
			break
		}
		t.leaves = append(t.leaves, binary.BigEndian.Uint32(pg.Data[off:off+4]))
	}
	return t, true
}

// writeFreelistTrunkLocked writes the trunk's next/leaves fields back to
// its page (journal first). Caller holds p.mu.
//
// The writer itself applies NO freelist-set delta: membership changes only
// when a page enters or leaves the chain, and the callers that move one
// (FreePage, the allocation pops) apply their own exact delta via
// freelistSetAddLocked/freelistSetRemoveLocked. A caller that mutates the
// chain without a delta corrupts IsPageOnFreelist's answer.
func (p *Pager) writeFreelistTrunkLocked(t freelistTrunk) {
	p.journalPageBeforeLocked(t.pgno)
	pg, err := p.readPageLocked(t.pgno)
	if err != nil {
		return
	}
	// Write-intent barrier: capture the trunk's statement-scope before-image
	// BEFORE the field rewrite below (readPageLocked no longer captures on
	// read — the read grants no mutation rights).
	p.prepareWriteLocked(pg)
	binary.BigEndian.PutUint32(pg.Data[0:4], t.next)
	binary.BigEndian.PutUint32(pg.Data[4:8], uint32(len(t.leaves)))
	for i, leaf := range t.leaves {
		off := 8 + i*4
		if int(off)+4 > len(pg.Data) {
			break
		}
		binary.BigEndian.PutUint32(pg.Data[off:off+4], leaf)
	}
	// Zero out any remaining leaf slots so a popped leaf's number
	// is not left in the page buffer (btree.c freePage2 line 6850
	// zeros the slot explicitly when a leaf is consumed). The chain
	// walker only reads the first leafCount slots, but a stale
	// non-zero slot in the buffer can confuse integrity_check
	// (incrvacuum testgen test 5.2.5 "Tree 4 page N cell 0: invalid
	// page number 808464432" was traced to a stale leaf slot
	// surviving a pop).
	maxLeaves := (len(pg.Data) - 8) / 4
	for j := len(t.leaves); j < maxLeaves; j++ {
		off := 8 + j*4
		if int(off)+4 > len(pg.Data) {
			break
		}
		binary.BigEndian.PutUint32(pg.Data[off:off+4], 0)
	}
	p.markDirtyLocked(t.pgno)
}

// unlinkTrunkLocked splices trunk pgno out of the chain: the previous
// link (header[32] when prev==0, else prev trunk's next) is pointed at
// t.next. Caller holds p.mu.
func (p *Pager) unlinkTrunkLocked(prev uint32, t freelistTrunk) {
	if prev == 0 {
		p.journalPageBeforeLocked(1)
		binary.BigEndian.PutUint32(p.header[32:36], t.next)
		p.mirrorHeaderToPage1Locked()
		return
	}
	pt, ok := p.readFreelistTrunkLocked(prev)
	if !ok {
		return
	}
	pt.next = t.next
	p.writeFreelistTrunkLocked(pt)
}

// writePtrmapLocked is WritePtrmap for callers already holding p.mu.
// It writes the parent type and parent page for pgno in its containing
// pointer-map page and marks the ptrmap page dirty. Used by FreePage to
// mark a freshly-freed page's pointer-map entry as PtrmapFreelist
// (btree.c freePage2's ptrmapPut block, src/btree.c:6885-6895).
func (p *Pager) writePtrmapLocked(pgno uint32, parentType byte, parentPgno uint32) {
	if pgno < 2 {
		return
	}
	ptrmapPg := storage.PtrmapPageNo(pgno, p.pageSize)
	if ptrmapPg == pgno {
		return
	}
	pg, err := p.readPageLocked(ptrmapPg)
	if err != nil {
		return
	}
	// Write-intent barrier: capture the ptrmap page's statement-scope
	// before-image BEFORE the entry rewrite below.
	p.prepareWriteLocked(pg)
	if _, err := storage.WritePtrmapEntry(pg.Data, pgno, p.pageSize, parentType, parentPgno); err != nil {
		return
	}
	p.markDirtyLocked(ptrmapPg)
}

// freelistCountLocked returns the on-disk chain head (header[32:36]) and
// free-page count (header[36:40]). ok=false when no header is loaded.
// Caller holds p.mu.
func (p *Pager) freelistCountLocked() (head, n uint32, ok bool) {
	if len(p.header) < 40 {
		return 0, 0, false
	}
	return binary.BigEndian.Uint32(p.header[32:36]), binary.BigEndian.Uint32(p.header[36:40]), true
}

// trunkMatches reports whether a trunk page satisfies the
// allocateBtreePage searchList target predicate: the trunk itself (exact,
// or at-or-below nearby under BTALLOC_LE).
func trunkMatches(cur, nearby uint32, le bool) bool {
	return cur == nearby || (le && cur < nearby)
}

// allocateFreelistLocked implements btree.c allocateBtreePage's freelist
// branch for the default allocation (closest = 0, no list search):
// decrement the count, then take the head trunk itself when it has no
// leaves, else take its FIRST leaf, copying the last leaf into the freed
// slot. Returns 0 when the chain is empty or unusable (caller extends the
// file instead). Caller holds p.mu.
func (p *Pager) allocateFreelistLocked() uint32 {
	head, n, ok := p.freelistCountLocked()
	if !ok || n == 0 {
		return 0
	}
	t, ok := p.readFreelistTrunkLocked(head)
	if !ok {
		return 0
	}
	// Count is decremented as soon as the pop is known to succeed
	// (allocateBtreePage: put4byte(&pPage1->aData[36], n-1)).
	p.journalPageBeforeLocked(1)
	binary.BigEndian.PutUint32(p.header[36:40], n-1)
	p.mirrorHeaderToPage1Locked()
	if len(t.leaves) == 0 {
		// k == 0 && !searchList: extract the trunk page itself.
		p.journalPageBeforeLocked(t.pgno)
		binary.BigEndian.PutUint32(p.header[32:36], t.next)
		p.mirrorHeaderToPage1Locked()
		p.freelistSetRemoveLocked(t.pgno)
		return t.pgno
	}
	// k > 0: extract leaf[closest=0]; the LAST leaf moves into slot 0
	// (allocateBtreePage: memcpy(&aData[8], &aData[4+k*4], 4)).
	popped := t.leaves[0]
	if len(t.leaves) > 1 {
		t.leaves[0] = t.leaves[len(t.leaves)-1]
	}
	t.leaves = t.leaves[:len(t.leaves)-1]
	p.writeFreelistTrunkLocked(t)
	p.freelistSetRemoveLocked(popped)
	// A crafted or stale leaf entry may point past the current database
	// size. Handing the page out grows the database: the page becomes part
	// of the transaction's image and the file extends when it is flushed
	// (pager.c grows Pager.dbSize when a page beyond the end is first
	// written; corruptF-1.6 pops leaf "6" from a 4-page image and the new
	// table's rootpage 6 must then pass the schema rootpage <= page-count
	// check). Snapshot restore rolls the growth back on ROLLBACK.
	if popped > p.numPages {
		p.numPages = popped
	}
	return popped
}

// allocateFreelistNearLocked implements the searchList branch of
// allocateBtreePage (BTALLOC_EXACT / BTALLOC_LE): walk the chain looking
// for nearby itself or the first leaf satisfying the mode, allocating the
// matching trunk (with first-leaf promotion when it has leaves) or leaf.
// le selects BTALLOC_LE semantics (leaf <= nearby); otherwise only an
// exact leaf/trunk match is taken. Returns 0 when nothing matches.
// Caller holds p.mu.
func (p *Pager) allocateFreelistNearLocked(nearby uint32, le bool) uint32 {
	// The count is decremented for ANY successful allocation from the
	// list; C does it before the walk (put4byte(n-1)) and restores via
	// corruption aborts only. Mirror the pre-decrement.
	head, n, ok := p.freelistCountLocked()
	if !ok || n == 0 {
		return 0
	}
	var prev uint32
	cur := head
	for cur != 0 {
		t, ok := p.readFreelistTrunkLocked(cur)
		if !ok {
			return 0
		}
		if trunkMatches(cur, nearby, le) {
			return p.allocTrunkTargetLocked(cur, prev, t, n)
		}
		if matched, leaf := p.allocLeafMatchLocked(t, nearby, n, le); matched {
			return leaf
		}
		prev = cur
		cur = t.next
	}
	return 0
}

// allocTrunkTargetLocked allocates the matched trunk page itself. Source:
// btree.c allocateBtreePage src/btree.c:6430-6490 (k==0 path unlinks the
// trunk; k>0 path promotes leaf[0] to a new trunk). Mirrors the C behavior
// exactly: the unlink for k==0 advances the chain to the next trunk; the
// k>0 path REPLACES the chain head with the new trunk, not with t.next
// (which would orphan the new trunk when the old one was the only trunk —
// P8.INCRVACUUM.S6 regression: the chain header was set to t.next=0 instead
// of the promoted leaf, leaving 16 free pages reachable only by a
// dead-on-disk trunk). Caller holds p.mu.
func (p *Pager) allocTrunkTargetLocked(cur, prev uint32, t freelistTrunk, n uint32) uint32 {
	p.journalPageBeforeLocked(1)
	binary.BigEndian.PutUint32(p.header[36:40], n-1)
	p.mirrorHeaderToPage1Locked()
	if len(t.leaves) == 0 {
		// k==0: the trunk page is the allocation target. Splice
		// the chain at prev: prev.next (or header[32] when no prev)
		// becomes t.next. The popped trunk page is now reused.
		p.unlinkTrunkLocked(prev, t)
		p.freelistSetRemoveLocked(cur)
	} else {
		// k>0: promote leaf[0] to a new trunk carrying the
		// remaining k-1 leaves. Then update the chain head
		// (header[32] when !prev, or prev.next) to point at the
		// NEW trunk, not at t.next.
		first := t.leaves[0]
		rest := t.leaves[1:]
		if first < 2 || first > p.numPages {
			// C-parity: rollback the count decrement (the
			// pre-decrement is undone on a corruption abort —
			// see btree.c allocateBtreePage's `goto end_allocate_page`
			// branch with a *pPgno=0 result).
			p.journalPageBeforeLocked(1)
			binary.BigEndian.PutUint32(p.header[36:40], n)
			p.mirrorHeaderToPage1Locked()
			return 0
		}
		p.journalPageBeforeLocked(first)
		nt := freelistTrunk{pgno: first, next: t.next, leaves: rest}
		p.writeFreelistTrunkLocked(nt)
		// Update the chain link (header[32] or prev.next) to
		// the new trunk. The old trunk is the alloc target.
		if prev == 0 {
			p.journalPageBeforeLocked(1)
			binary.BigEndian.PutUint32(p.header[32:36], first)
			p.mirrorHeaderToPage1Locked()
		} else {
			pt, pok := p.readFreelistTrunkLocked(prev)
			if !pok {
				return 0
			}
			pt.next = first
			p.writeFreelistTrunkLocked(pt)
		}
	}
	// The old trunk page leaves the chain in both branches (k==0 spliced
	// out, k>0 replaced by the promoted first leaf as the new head);
	// leaf[0] stays on the freelist as the new trunk.
	p.freelistSetRemoveLocked(cur)
	return cur
}

// allocLeafMatchLocked pops the first leaf of t satisfying the
// allocateBtreePage searchList leaf predicate (exact, or at-or-below nearby
// under BTALLOC_LE): the count is decremented and the LAST leaf moves into
// the freed slot (memcpy(&aData[8+closest*4], &aData[4+k*4], 4)). matched
// is false when no leaf qualifies (no chain mutation). Caller holds p.mu.
func (p *Pager) allocLeafMatchLocked(t freelistTrunk, nearby, n uint32, le bool) (matched bool, pgno uint32) {
	for i, leaf := range t.leaves {
		if leaf != nearby && !(le && leaf <= nearby) {
			continue
		}
		p.journalPageBeforeLocked(1)
		binary.BigEndian.PutUint32(p.header[36:40], n-1)
		p.mirrorHeaderToPage1Locked()
		t.leaves[i] = t.leaves[len(t.leaves)-1]
		t.leaves = t.leaves[:len(t.leaves)-1]
		p.writeFreelistTrunkLocked(t)
		p.freelistSetRemoveLocked(leaf)
		return true, leaf
	}
	return false, 0
}

// TakePageFromFreelist pops a specific page off the freelist without
// handing its content to a caller — btree.c incrVacuumStep's
// allocateBtreePage(pBt, &pFreePg, &iFreePg, iLastPg, BTALLOC_EXACT)
// (src/btree.c:4025-4032): the whole chain is searched for iLastPg
// (ptrmapGet confirms it is a free page) and it is removed from wherever
// it sits.
func (p *Pager) TakePageFromFreelist(pgno uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.header) < 40 || pgno < 2 {
		return
	}
	if p.autoVacuum {
		// BTALLOC_EXACT consults the pointer-map first: a page that is
		// not marked PTRMAP_FREEPAGE is not on the freelist.
		if eType, _, err := p.ReadPtrmapLocked(pgno); err != nil || eType != storage.PtrmapFreelist {
			return
		}
	}
	p.allocateFreelistNearLocked(pgno, false)
}

// FreePage returns a page to the freelist — btree.c freePage2 (lines
// 6797-6930): the count is incremented first, then the page is added as
// a leaf of the head trunk while the trunk has room (leaf count below
// usableSize/4 - 8); otherwise the page becomes the NEW head trunk whose
// next pointer is the previous head trunk. The freed page's content is
// left as-is (free pages hold garbage). Before-images of page 1, the
// head trunk, and the freed page are journaled for ROLLBACK.
//
// In auto-vacuum mode (btree.c freePage2's ptrmapPut block), the
// freed page's pointer-map entry is updated to PtrmapFreelist so the
// auto-vacuum drain's IsPageOnFreelist(lastPg) check (ptrmapGet) finds
// the page. Without this, the chain has the page but the ptrmap says
// it's a live btree page, and the drain's allocateFreelistNearLocked
// pops a chain entry that the engine then treats as a corrupt (or
// out-of-range) target. P8.INCRVACUUM.S6: this is the missing piece
// that made every "iFreePg N > dbSize M (corrupt freelist)" error fire
// on the first auto-vacuum commit (autovacuum-1.1, autovacuum-2.x,
// incrvacuum-6).
func (p *Pager) FreePage(pageNum uint32) error {
	if pageNum <= 1 {
		return fmt.Errorf("pager: cannot free page %d", pageNum)
	}
	if p.readOnly {
		return fmt.Errorf("pager: read-only")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if pageNum > p.numPages {
		return nil
	}
	if len(p.header) < 40 {
		p.header = make([]byte, HeaderSize)
		copy(p.header, storage.DefaultHeader(p.pageSize).Encode())
		p.invalidateCookieCacheLocked()
		p.invalidateFreelistSetLocked()
	}
	if err := p.openRollbackJournalLocked(); err != nil {
		return err
	}
	// freePage2: nFree read, then put4byte(nFree+1) on page 1 — journal
	// page 1 and the freed page before touching them (sqlite3PagerWrite).
	p.journalPageBeforeLocked(1)
	p.journalPageBeforeLocked(pageNum)
	nFree := binary.BigEndian.Uint32(p.header[36:40])
	binary.BigEndian.PutUint32(p.header[36:40], nFree+1)
	p.freelistSetAddLocked(pageNum)
	if p.freeLeafAddLocked(pageNum, nFree) {
		return nil
	}
	p.freeNewHeadTrunkLocked(pageNum)
	return nil
}

// freeLeafAddLocked adds the freed page as a leaf of the existing head trunk
// while it has room (freePage2's leaf-add branch: a head trunk exists, is
// readable, is not the page being freed, and its leaf count is below
// usableSize/4 - 8). Reports whether the page was placed there. Caller holds
// p.mu.
func (p *Pager) freeLeafAddLocked(pageNum, nFree uint32) bool {
	if nFree == 0 {
		return false
	}
	head := binary.BigEndian.Uint32(p.header[32:36])
	t, ok := p.readFreelistTrunkLocked(head)
	if !ok || head == pageNum || uint32(len(t.leaves)) >= p.maxTrunkLeaves() {
		return false
	}
	t.leaves = append(t.leaves, pageNum)
	p.writeFreelistTrunkLocked(t)
	p.mirrorHeaderToPage1Locked()
	if p.autoVacuum {
		// Inline WritePtrmap(pageNum, PtrmapFreelist, 0):
		// the caller already holds p.mu.
		p.writePtrmapLocked(pageNum, storage.PtrmapFreelist, 0)
	}
	return true
}

// freeNewHeadTrunkLocked turns the freed page into the new head trunk:
// [0:4] = previous head, [4:8] = 0 leaves, header[32] = the freed page
// (freePage2's tail block). Caller holds p.mu.
func (p *Pager) freeNewHeadTrunkLocked(pageNum uint32) {
	pg := p.grabPageLocked(pageNum)
	binary.BigEndian.PutUint32(pg.Data[0:4], binary.BigEndian.Uint32(p.header[32:36]))
	binary.BigEndian.PutUint32(pg.Data[4:8], 0)
	p.journalPageBeforeLocked(1)
	binary.BigEndian.PutUint32(p.header[32:36], pageNum)
	p.mirrorHeaderToPage1Locked()
	if p.autoVacuum {
		p.writePtrmapLocked(pageNum, storage.PtrmapFreelist, 0)
	}
}

// AllocatePageLE is the page-swap target allocator — btree.c
// allocateBtreePage(BTALLOC_LE, nearby=nFin) used by incrVacuumStep
// (src/btree.c:4051-4055): the freelist chain is searched for the first
// page at or below nearby (a trunk at or below nearby is taken whole,
// promoting its first leaf to trunk when it has leaves). Returns
// SQLITE_FULL ("database or disk full") when nothing qualifies.
func (p *Pager) AllocatePageLE(nearby uint32) (*Page, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if pgno := p.allocateFreelistNearLocked(nearby, true); pgno != 0 {
		return p.grabPageLocked(pgno), nil
	}
	return nil, fmt.Errorf("database or disk full")
}

// AllocatePageANY is the do-while branch of incrVacuumStep
// (btree.c:4072-4085): pop the FIRST free page on the chain regardless of
// where it lives in the file. The bCommit=1 (full auto-vacuum drain) loop
// uses this and discards any pop that lands above nFin (those pages will
// be truncated away at the commit end). Returns SQLITE_FULL when the
// chain is empty (the drain is finished).
func (p *Pager) AllocatePageANY() (*Page, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if pgno := p.allocateFreelistLocked(); pgno != 0 {
		return p.grabPageLocked(pgno), nil
	}
	return nil, fmt.Errorf("database or disk full")
}

// IsPageOnFreelist reports whether pgno is on the freelist. C answers this
// from the pointer-map (incrVacuumStep: ptrmapGet(iLastPg) ==
// PTRMAP_FREEPAGE); non-autovacuum databases fall back to the memoized
// chain set (freelistSetLocked) — one chain walk amortized across queries,
// invalidated by every chain mutator.
func IsPageOnFreelist(p *Pager, pgno uint32) bool {
	if p == nil || pgno < 2 {
		return false
	}
	if p.autoVacuum {
		p.mu.RLock()
		defer p.mu.RUnlock()
		eType, _, err := p.ReadPtrmapLocked(pgno)
		return err == nil && eType == storage.PtrmapFreelist
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.freelistSetLocked()[pgno]
	return ok
}

// freelistSetLocked returns the memoized freelist membership set, rebuilt
// from the on-disk chain when stale. Semantically identical to per-page
// chainContainsLocked walks (trunk + leaf pages, unreadable trunk ends the
// walk); cycle- and count-bounded so a corrupt chain cannot spin the
// rebuild. Caller holds p.mu (write lock).
//
// Invariant: a non-nil freeSet exactly names the pages reachable from the
// current on-disk chain. Every chain mutation either applies its exact
// delta (freelistSetAddLocked/freelistSetRemoveLocked — the bulk-delete
// path queries membership per freed page, and a rebuild per mutation makes
// that O(freelist²) page reads) or nils the set (invalidateFreelistSetLocked).
// Header restores (ROLLBACK, snapshot, deserialize, external change) always
// invalidate: the restored chain is not the one the set describes.
func (p *Pager) freelistSetLocked() map[uint32]struct{} {
	if p.freeSet != nil {
		return p.freeSet
	}
	out := make(map[uint32]struct{})
	if _, n, ok := p.freelistCountLocked(); ok {
		cur := binary.BigEndian.Uint32(p.header[32:36])
		out = p.buildFreelistSetLocked(cur, n)
	}
	p.freeSet = out
	return out
}

// freelistSetAddLocked adds pgno to the memoized freelist set after a chain
// mutation names a new free page (FreePage). A nil set means the membership
// is unknown and the next membership query rebuilds from the chain, so the
// add is a no-op. Caller holds p.mu (write lock).
func (p *Pager) freelistSetAddLocked(pgno uint32) {
	if p.freeSet != nil {
		p.freeSet[pgno] = struct{}{}
	}
}

// freelistSetRemoveLocked drops pgno from the memoized freelist set after a
// chain mutation pops it (an allocation). A nil set means the membership is
// unknown and the next membership query rebuilds from the chain, so the
// remove is a no-op. Caller holds p.mu (write lock).
func (p *Pager) freelistSetRemoveLocked(pgno uint32) {
	if p.freeSet != nil {
		delete(p.freeSet, pgno)
	}
}

// buildFreelistSetLocked walks the on-disk chain from cur, collecting trunk
// and leaf pages into the membership set. Cycle- and count-bounded so a
// corrupt chain cannot spin the rebuild. Caller holds p.mu.
func (p *Pager) buildFreelistSetLocked(cur, n uint32) map[uint32]struct{} {
	out := make(map[uint32]struct{})
	for visited := uint32(0); cur != 0 && visited <= n; visited++ {
		if _, dup := out[cur]; dup {
			break // chain cycle
		}
		t, ok := p.readFreelistTrunkLocked(cur)
		if !ok {
			break
		}
		out[cur] = struct{}{}
		for _, leaf := range t.leaves {
			out[leaf] = struct{}{}
		}
		if uint32(len(out)) > n {
			// The chain cannot name more pages than the declared
			// freelist count; more means duplication (corrupt).
			break
		}
		cur = t.next
	}
	return out
}

// invalidateFreelistSetLocked drops the memoized freelist set after a chain
// mutation (FreePage, pops, unlink, truncation). Caller holds p.mu (write
// lock).
func (p *Pager) invalidateFreelistSetLocked() {
	p.freeSet = nil
}

// ReadPtrmapLocked is ReadPtrmap for callers already holding p.mu (RLock).
func (p *Pager) ReadPtrmapLocked(pgno uint32) (byte, uint32, error) {
	ptrmapPg := storage.PtrmapPageNo(pgno, p.pageSize)
	if ptrmapPg == pgno {
		return 0, 0, fmt.Errorf("pager: pgno %d is a pointer-map page", pgno)
	}
	pg, err := p.readPageLocked(ptrmapPg)
	if err != nil {
		return 0, 0, err
	}
	return storage.PtrmapEntry(pg.Data, pgno, p.pageSize)
}

// freelistPagesAboveLocked counts chain entries (trunks and leaves) whose
// page number is above n and removes them from the chain, keeping the
// count in lockstep. Used by truncatePages: pages above the truncation
// point no longer exist, so chain entries referencing them must be
// dropped, exactly like the pre-phase16 in-memory bookkeeping did.
// Caller holds p.mu.
func (p *Pager) freelistPagesAboveLocked(n uint32) uint32 {
	_, total, ok := p.freelistCountLocked()
	if !ok {
		return 0
	}
	removed := uint32(0)
	var prev uint32
	cur := binary.BigEndian.Uint32(p.header[32:36])
	for cur != 0 {
		t, ok := p.readFreelistTrunkLocked(cur)
		if !ok {
			break
		}
		kept, removedLeaves := partitionLeavesAbove(t.leaves, n)
		removed += removedLeaves
		if cur > n {
			// The trunk page itself is truncated: splice the chain at
			// prev; the kept leaves above n are gone with the file.
			removed += uint32(len(kept)) + 1
			p.spliceTrunkAboveLocked(prev, t)
			cur = t.next
			continue
		}
		if uint32(len(kept)) != uint32(len(t.leaves)) {
			t.leaves = kept
			p.writeFreelistTrunkLocked(t)
		}
		prev = cur
		cur = t.next
	}
	if removed > total {
		removed = total
	}
	if removed > 0 {
		p.journalPageBeforeLocked(1)
		binary.BigEndian.PutUint32(p.header[36:40], total-removed)
		p.mirrorHeaderToPage1Locked()
		p.invalidateFreelistSetLocked()
	}
	return removed
}

// partitionLeavesAbove splits a trunk's leaf list at the truncation point:
// leaves above n are dropped and counted; leaves at or below n are kept in
// order (in-place filter, as the caller writes the compacted list back).
func partitionLeavesAbove(leaves []uint32, n uint32) (kept []uint32, removed uint32) {
	kept = leaves[:0]
	for _, leaf := range leaves {
		if leaf > n {
			removed++
		} else {
			kept = append(kept, leaf)
		}
	}
	return kept, removed
}

// spliceTrunkAboveLocked unlinks the truncated trunk t from the chain: the
// previous link (header[32] when prev==0, else prev trunk's next) is pointed
// at t.next. Caller holds p.mu.
func (p *Pager) spliceTrunkAboveLocked(prev uint32, t freelistTrunk) {
	if prev == 0 {
		p.journalPageBeforeLocked(1)
		binary.BigEndian.PutUint32(p.header[32:36], t.next)
		p.mirrorHeaderToPage1Locked()
		return
	}
	pt, pok := p.readFreelistTrunkLocked(prev)
	if !pok {
		return
	}
	pt.next = t.next
	p.writeFreelistTrunkLocked(pt)
}
