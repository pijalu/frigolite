// Corruption tree-check helpers for PRAGMA integrity_check. Split out
// from pragma_quickcheck.go to keep the main file under the per-file
// line cap. Mirrors btree.c::checkTree / checkTreePage.
package exec

import (
	"encoding/binary"
	"fmt"

	"github.com/pijalu/frigolite/internal/pager"
	"github.com/pijalu/frigolite/internal/schema"
	"github.com/pijalu/frigolite/internal/storage"
)

// checkTreePage runs the per-page b-tree integrity check that mirrors
// btree.c::checkTree. For each b-tree (table or index) it walks every
// reachable page, tracks which pages are referenced, and emits one
// diagnostic per finding:
//
//	"Tree <rootPgno> page <pgno> cell <iCell>: 2nd reference to page <child>"
//	"Page <pgno>: never used"
//
// The duplicate-reference detection is ACROSS all b-trees: the first
// reference of each page is recorded globally (in `referenced`), and
// the second reference (in any tree) is reported naming the FIRST
// reference location. SQLite's checkTree / checkTreePage uses the same
// first-reference semantics: the diagnostic names the original
// pointer, not the duplicate (corrupt2-5.1 reports "Tree 2 page 2
// cell 0" — the t1 reference, not the corrupted t2 reference).
func (e *Engine) checkTreePage(contexts []*DatabaseContext, emit func(string)) {
	for _, ctx := range contexts {
		if ctx == nil || ctx.Pager == nil {
			continue
		}
		findings, orphans := e.collectTreeFindings(ctx)
		if len(findings) == 0 && len(orphans) == 0 {
			continue
		}
		emit("*** in database main ***")
		emitAll(emit, findings)
		emitAll(emit, orphans)
	}
}

// collectTreeFindings runs the full tree-walk + orphan detection for one
// database context, returning the consolidated findings (cross-tree /
// within-tree duplicates) and the per-page orphan diagnostics.
func (e *Engine) collectTreeFindings(ctx *DatabaseContext) (findings, orphans []string) {
	referenced := make(map[uint32]firstRef)
	for _, te := range e.allRoots(ctx) {
		if te == nil || te.RootPage <= 1 {
			continue
		}
		findings = append(findings, e.checkOneTree(te.RootPage, ctx.Pager, referenced)...)
	}
	// The schema btree is rooted at page 1 itself, which the per-entry walk
	// above skips. When it grows into an interior root (enough CREATE
	// statements split it), its child pages must be accounted for —
	// otherwise they are reported as "Page N: never used" (without_rowid1
	// 6.1's t48 after a VACUUM rebuild).
	findings = append(findings, e.checkOneTree(1, ctx.Pager, referenced)...)
	return findings, e.findOrphans(ctx, referenced)
}

// emitAll fans a list of strings through the emit callback.
func emitAll(emit func(string), lines []string) {
	for _, s := range lines {
		emit(s)
	}
}

// allRoots returns the combined list of table + index b-tree roots for a
// database context, used by checkTreePage to walk every b-tree once.
func (e *Engine) allRoots(ctx *DatabaseContext) []*schema.Entry {
	entries, _ := ctx.Schema.GetEntries(schema.TypeTable)
	idxEntries, _ := ctx.Schema.GetEntries(schema.TypeIndex)
	return append(append([]*schema.Entry{}, entries...), idxEntries...)
}

// findOrphans returns the "Page N: never used" diagnostics for every
// page in 2..nPages that is neither referenced by any b-tree nor owned
// by the freelist. The caller decides whether to emit the per-database
// banner based on whether this slice is empty.
func (e *Engine) findOrphans(ctx *DatabaseContext, referenced map[uint32]firstRef) []string {
	// C scans i=2..mxPage where mxPage is pBt->nPage — the header's page
	// count (lockBtree), clamped by the real file size. Preferring the file
	// size alone explodes on images whose file was extended sparsely by
	// hexio-style corruption steps (millions of "never used" appends).
	nPages := ctx.Pager.HeaderPageCount()
	if fp := ctx.Pager.FilePageCount(); fp < nPages {
		nPages = fp
	}
	pageSize := ctx.Pager.PageSize()
	autoVacuum := ctx.Pager.AutoVacuum()
	// One chain walk for ALL candidate pages: isFreelistOwnedSet preserves
	// isFreelistPage's per-page verdicts exactly, but re-walking the whole
	// chain per orphan page is O(orphans × chain) and stalls integrity_check
	// on images with long free lists (corrupt-3.x ran minutes per call
	// site).
	owned := isFreelistOwnedSet(ctx.Pager)
	var out []string
	for p := uint32(2); p <= nPages; p++ {
		if _, ok := referenced[p]; ok {
			continue
		}
		if owned[p] {
			continue
		}
		// Auto-vacuum databases reserve pointer-map pages at fixed
		// intervals (page 2 and every usableSize/5+1 pages thereafter,
		// pending-byte skip); they are owned by the pointer-map machinery,
		// not by any b-tree, so they are not orphans. Without this skip a
		// pristine auto-vacuum database (one table, no deletes) reports
		// "Page 2: never used" for its reserved ptrmap page (autovacuum2-1.5,
		// incrvacuum3-1.x integrity_check).
		if autoVacuum && pager.IsPtrmapPageNo(p, pageSize) {
			continue
		}
		// PENDING_BYTE page is reserved for the lock byte (btree.c
		// PENDING_BYTE_PAGE); the test harness may lower it via
		// sqlite3_test_control_pending_byte (here surfaced as
		// Pager.SetPendingByte) so autovacuum-9.3 / 9.5 / 10.1 can
		// observe small expected file sizes. The page is never
		// referenced by any b-tree and is never on the freelist,
		// so it would otherwise be reported as "Page N: never used".
		if p == ctx.Pager.PendingBytePage() {
			continue
		}
		out = append(out, fmt.Sprintf("Page %d: never used", p))
		// SQLITE_INTEGRITY_CHECK_ERROR_MAX (pragma.c:100): the check stops
		// collecting after 100 findings. Sparse hexio-crafted images (a
		// write far past EOF extends the file, so FilePageCount reaches
		// millions of nominal pages) would otherwise Sprintf millions of
		// orphan rows per integrity_check call (corrupt-6.x ran minutes).
		if len(out) >= 100 {
			break
		}
	}
	return out
}

// checkOneTree walks a single b-tree depth-first, populating the
// cross-tree `referenced` map with the first reference site of each
// child page. Two duplicate-detection paths:
//
//   - Within-tree duplicate (cell points to a page already in the
//     per-tree `seen` set): reported with the CURRENT tree's
//     (rootPgno, pgno, cell) location, matching SQLite's
//     checkTreePage behaviour for self-references.
//   - Cross-tree duplicate (cell points to a page already referenced
//     in `referenced` by an earlier b-tree): reported with the
//     FIRST-reference location (the earlier tree's pointer), matching
//     SQLite's corrupt2-5.1 output format ("Tree 2 page 2 cell 0" names
//     the t1 reference, not the t2 reference that was overwritten).
func (e *Engine) checkOneTree(rootPgno uint32, pg *pager.Pager, referenced map[uint32]firstRef) []string {
	seen := map[uint32]bool{rootPgno: true}
	referenced[rootPgno] = firstRef{tree: rootPgno, page: rootPgno, cell: -1}
	pageSize := int(pg.PageSize())
	usableSize := int(pg.UsableSize())
	walked := e.walkChildren(rootPgno, pg, referenced, seen, pageSize, usableSize)
	e.markLeafOverflow(walked, pg, referenced, rootPgno, pageSize, usableSize)
	return walked.finds
}

// treeWalk is the accumulated state of a single tree-walk: the set of
// pages visited (for the second-pass overflow walk) and any duplicate-
// reference diagnostics found.
type treeWalk struct {
	seen  map[uint32]bool
	finds []string
}

// walkChildren performs the depth-first interior-page walk for
// checkOneTree, returning the set of pages visited and any duplicate
// references discovered.
func (e *Engine) walkChildren(rootPgno uint32, pg *pager.Pager, referenced map[uint32]firstRef, seen map[uint32]bool, pageSize, usableSize int) treeWalk {
	var finds []string
	pages := []uint32{rootPgno}
	for len(pages) > 0 {
		pgno := pages[0]
		pages = pages[1:]
		next, more := e.processInteriorPage(rootPgno, pgno, pg, referenced, seen, pageSize, usableSize)
		finds = append(finds, next...)
		pages = append(pages, more...)
	}
	return treeWalk{seen: seen, finds: finds}
}

// processInteriorPage handles one interior page: walks each cell's left
// pointer plus the rightmost pointer, returning (findings, new pages
// to descend into).
func (e *Engine) processInteriorPage(rootPgno, pgno uint32, pg *pager.Pager, referenced map[uint32]firstRef, seen map[uint32]bool, pageSize, usableSize int) ([]string, []uint32) {
	page, ok := e.readInteriorPage(pg, pgno, pageSize, usableSize)
	if !ok {
		return nil, nil
	}
	var finds []string
	var next []uint32
	for i, ci := range page.cells {
		if ci.leftPtr == 0 {
			continue
		}
		if f, desc := e.recordReference(rootPgno, pgno, i, ci.leftPtr, referenced, seen); desc {
			finds = append(finds, f)
		} else {
			next = append(next, ci.leftPtr)
		}
	}
	if page.rightmost == 0 {
		return finds, next
	}
	cellIdx := len(page.cells)
	if f, desc := e.recordReference(rootPgno, pgno, cellIdx, page.rightmost, referenced, seen); desc {
		finds = append(finds, f)
	} else {
		next = append(next, page.rightmost)
	}
	return finds, next
}

// recordReference handles the duplicate-detection + first-reference
// recording for one child pointer. Returns (finding, duplicate):
// when duplicate is true the caller must NOT descend into the child
// (it is already known); when false the child is new and the caller
// should add it to the worklist.
func (e *Engine) recordReference(rootPgno, pgno uint32, cellIdx int, child uint32, referenced map[uint32]firstRef, seen map[uint32]bool) (string, bool) {
	if first, dup := referenced[child]; dup && first.tree != rootPgno {
		return fmt.Sprintf("Tree %d page %d cell %d: 2nd reference to page %d",
			first.tree, first.page, first.cell, child), true
	}
	if seen[child] {
		return fmt.Sprintf("Tree %d page %d cell %d: 2nd reference to page %d",
			rootPgno, pgno, cellIdx, child), true
	}
	seen[child] = true
	referenced[child] = firstRef{tree: rootPgno, page: pgno, cell: cellIdx}
	return "", false
}

// interiorCell holds the child-page pointer extracted from one interior-
// table/index cell pointer slot.
type interiorCell struct {
	leftPtr uint32
}

// interiorPageResult bundles one interior page's child pointers + the
// rightmost child pointer, read in a single page fetch.
type interiorPageResult struct {
	cells     []interiorCell
	rightmost uint32
}

// readInteriorPage reads the cell-pointer array AND the rightmost-child
// pointer of an interior page in a single page fetch. The boolean is
// false when the page cannot be read, has the wrong type, or is too
// small to contain a valid header.
func (e *Engine) readInteriorPage(pg *pager.Pager, pgno uint32, pageSize, usableSize int) (interiorPageResult, bool) {
	page, err := pg.ReadPage(pgno)
	if err != nil {
		return interiorPageResult{}, false
	}
	coff := 0
	if pgno == 1 {
		coff = 100
	}
	if coff+8 > len(page.Data) {
		return interiorPageResult{}, false
	}
	ptype := page.Data[coff]
	cellType := storage.CellTableInterior
	switch ptype {
	case storage.PageTypeInteriorTable:
		// already set
	case storage.PageTypeInteriorIndex:
		cellType = storage.CellIndexInterior
	default:
		return interiorPageResult{}, false
	}
	bp, err := storage.ParsePage(page.Data, pageSize, coff)
	if err != nil {
		return interiorPageResult{}, false
	}
	cells := make([]interiorCell, 0, int(bp.CellCount))
	for i := 0; i < int(bp.CellCount); i++ {
		ptrOff := coff + 12 + i*2
		if ptrOff+2 > len(page.Data) {
			break
		}
		off := int(binary.BigEndian.Uint16(page.Data[ptrOff : ptrOff+2]))
		cell, derr := storage.DecodeCell(page.Data, off, cellType, usableSize)
		if derr != nil || cell == nil {
			cells = append(cells, interiorCell{leftPtr: 0})
			continue
		}
		cells = append(cells, interiorCell{leftPtr: cell.LeftPtr})
	}
	return interiorPageResult{cells: cells, rightmost: bp.RightmostPtr}, true
}

// markLeafOverflow walks every page in `walked.seen` and marks each
// leaf-cell overflow chain into `referenced`. The first walk only
// followed interior child pointers; leaf payloads may also spill to
// overflow pages. Mirrors btree.c::checkTreePage / btreeIntegrityCheckpoint.
func (e *Engine) markLeafOverflow(walked treeWalk, pg *pager.Pager, referenced map[uint32]firstRef, rootPgno uint32, pageSize, usableSize int) {
	for pgno := range walked.seen {
		overflows, ok := e.leafOverflows(pg, pgno, pageSize, usableSize)
		if !ok {
			continue
		}
		for _, o := range overflows {
			if o != 0 {
				markOverflowChain(o, pg, referenced, rootPgno, pgno)
			}
		}
	}
}

// leafOverflows reads the cell-pointer array of a leaf page and returns
// the overflow page number for each cell (0 if the cell has no overflow).
// A nil/zero-length result with ok=false means the page is not a leaf.
func (e *Engine) leafOverflows(pg *pager.Pager, pgno uint32, pageSize, usableSize int) ([]uint32, bool) {
	page, err := pg.ReadPage(pgno)
	if err != nil {
		return nil, false
	}
	coff := 0
	if pgno == 1 {
		coff = 100
	}
	if coff+8 > len(page.Data) {
		return nil, false
	}
	ptype := page.Data[coff]
	// Each page kind decodes with its TRUE cell type (chainCellTypeOf): an
	// interior index cell starts with a 4-byte child pointer, so reading it
	// as an index-leaf cell (payload-length varint first) yields plen 0 and
	// swallows the divider's overflow chain — the chain pages then count as
	// "Page N: never used". Interior TABLE cells carry no payload at all, so
	// a table-interior page owns no chains (checkTreePage counts overflow
	// only for cells that can carry one).
	cellType, ok := chainCellTypeOf(ptype)
	if !ok {
		// Not a b-tree page kind (or an interior table page, whose cells
		// carry no payload and therefore own no chains): nothing to mark.
		return []uint32{}, true
	}
	bp, err := storage.ParsePage(page.Data, pageSize, coff)
	if err != nil {
		return nil, false
	}
	// The cell-pointer array sits at coff+8 on leaf pages and coff+12 on
	// interior pages (the rightmost-child pointer occupies bytes 8-11);
	// reading an interior page's array at the leaf base interprets the
	// rightmost pointer and divider payloads as cell pointers and reports
	// garbage overflow heads.
	arrayBase := coff + 8
	if cellType == storage.CellIndexInterior {
		arrayBase = coff + 12
	}
	return overflowHeads(page.Data, bp, arrayBase, cellType, usableSize), true
}

// chainCellTypeOf maps a page type to the cell type its cells decode as for
// overflow-chain accounting: a leaf cell type when the page's cells can own
// chains, the index-interior cell type (cell-pointer array at coff+12) when
// its dividers can. ok=false covers interior TABLE pages (their cells carry
// no payload, so they own no chains) and non-b-tree page kinds alike — the
// caller just marks nothing.
func chainCellTypeOf(ptype byte) (storage.CellType, bool) {
	switch ptype {
	case storage.PageTypeLeafTable:
		return storage.CellTableLeaf, true
	case storage.PageTypeLeafIndex:
		return storage.CellIndexLeaf, true
	case storage.PageTypeInteriorIndex:
		return storage.CellIndexInterior, true
	default:
		return 0, false
	}
}

// overflowHeads decodes each cell at the given array base and returns its
// overflow-chain head (0 when the cell has none or cannot be decoded).
func overflowHeads(data []byte, bp *storage.BTreePage, arrayBase int, cellType storage.CellType, usableSize int) []uint32 {
	out := make([]uint32, 0, int(bp.CellCount))
	for i := 0; i < int(bp.CellCount); i++ {
		ptrOff := arrayBase + i*2
		if ptrOff+2 > len(data) {
			break
		}
		off := int(binary.BigEndian.Uint16(data[ptrOff : ptrOff+2]))
		cell, err := storage.DecodeCell(data, off, cellType, usableSize)
		if err != nil || cell == nil {
			out = append(out, 0)
			continue
		}
		out = append(out, cell.Overflow)
	}
	return out
}

// markOverflowChain follows an overflow chain starting at `head`,
// marking each page in `out` as referenced. Each overflow page stores
// the next-overflow page number in its first 4 bytes (big-endian), or
// 0 if it is the last. Cycles are guarded by `out` membership; a cycle
// returns silently.
func markOverflowChain(head uint32, pg *pager.Pager, out map[uint32]firstRef, rootPgno, srcPage uint32) {
	const maxIter = 100000
	for cur := head; cur != 0; {
		if _, ok := out[cur]; ok {
			return
		}
		out[cur] = firstRef{tree: rootPgno, page: srcPage, cell: -1}
		page, err := pg.ReadPage(cur)
		if err != nil {
			return
		}
		if len(page.Data) < 4 {
			return
		}
		next := binary.BigEndian.Uint32(page.Data[:4])
		if next == cur {
			return
		}
		cur = next
		_ = maxIter
	}
}

// isFreelistOwnedSet answers "is pgno owned by the freelist chain?" for
// every page in ONE chain walk, preserving isFreelistPage's exact per-page
// verdicts: pages appearing before the first duplicate/invalid entry are
// owned; a duplicated leaf (or an unreadable page) aborts the walk, and
// pages the walk never reached are NOT owned — so corrupt-image output
// (the "2nd reference" vs "never used" split) is byte-identical to the
// per-page walk.
func isFreelistOwnedSet(pg *pager.Pager) map[uint32]bool {
	out := map[uint32]bool{}
	hdr := pg.Header()
	if len(hdr) < 40 {
		return out
	}
	trunk := binary.BigEndian.Uint32(hdr[32:36])
	if trunk == 0 {
		return out
	}
	seen := map[uint32]bool{}
	const maxIter = 100000
	for iter := 0; trunk != 0 && iter < maxIter; iter++ {
		nextTrunk, ok := collectFreelistTrunkPages(pg, trunk, seen, out)
		if !ok {
			return out
		}
		trunk = nextTrunk
	}
	return out
}

// collectFreelistTrunkPages marks one trunk page and its leaves as
// freelist-owned (adding them to both `seen` and `out`). ok is false when
// the walk must abort (duplicate trunk, unreadable page, truncated header
// area, or a duplicated leaf), leaving the verdicts collected so far in
// place — isFreelistPage's per-page semantics. nextTrunk is the chain's
// next trunk page number.
func collectFreelistTrunkPages(pg *pager.Pager, trunk uint32, seen, out map[uint32]bool) (nextTrunk uint32, ok bool) {
	if seen[trunk] {
		return 0, false
	}
	seen[trunk] = true
	out[trunk] = true
	page, err := pg.ReadPage(trunk)
	if err != nil {
		return 0, false
	}
	coff := 0
	if trunk == 1 {
		coff = 100
	}
	data := page.Data
	if coff+4 > len(data) {
		return 0, false
	}
	nextTrunk = binary.BigEndian.Uint32(data[coff : coff+4])
	// SQLite freelist trunk format: offset 4-7 = leaf count (4 bytes),
	// offset 8+ = leaf page numbers (4 bytes each). The leaf array
	// can have zero-valued slots when leaves have been popped
	// (popFromFreePagesChainLocked moves the last leaf into the
	// freed slot and zeros the last slot; if subsequent ops also
	// pop and shift, the array can end up with holes). Skip zero
	// slots rather than breaking so trailing leaves are still
	// recognized as freelist pages.
	leafCount := binary.BigEndian.Uint32(data[coff+4 : coff+8])
	for i := uint32(0); i < leafCount; i++ {
		off := coff + 8 + int(i)*4
		if off+4 > len(data) {
			break // leaf array truncated; the chain walk continues
		}
		leaf := binary.BigEndian.Uint32(data[off : off+4])
		if leaf == 0 {
			continue
		}
		if seen[leaf] {
			return 0, false
		}
		seen[leaf] = true
		out[leaf] = true
	}
	return nextTrunk, true
}
