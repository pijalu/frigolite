// Index leaf balance: the balance_nonroot gather/pack path for a full index
// leaf. The old two-page left spill is replaced by one window operation that
// accepts 2 or 3 adjacent leaves, folds every parent divider into the cell
// array and uses cntNew packing before any page write. A bail (no room in the
// gathered pages or in the parent) leaves the tree untouched and lets
// splitLeafMulti do its normal new-page split.

package btree

import (
	"sync"

	"github.com/pijalu/frigolite/internal/pager"
	"github.com/pijalu/frigolite/internal/storage"
	"github.com/pijalu/frigolite/internal/util"
)

// balanceIndexLeafSplit redistributes an overflowing index leaf across its
// parent-child window. It returns placed=true when the pending cell was
// absorbed. A parent-boundary rebuild covers any output page the window adds,
// so no sibling split result is handed up to the caller.
func (t *BTree) balanceIndexLeafSplit(pg *pager.Page, page *storage.BTreePage, parentPgno uint32, newCell *storage.Cell, newCellData []byte, bulk bool) (bool, []leafSplitResult, error) {
	w, levels, ok, err := t.planIndexLeafSplit(pg, page, parentPgno, newCell, newCellData, bulk)
	if err != nil || !ok {
		return false, nil, err
	}
	defer w.release()
	return t.commitIndexLeafSplit(w, levels)
}

// planIndexLeafSplit gathers and fully prepares a leaf window. It releases the
// window on every bail; a successful return hands ownership to the caller.
func (t *BTree) planIndexLeafSplit(pg *pager.Page, page *storage.BTreePage, parentPgno uint32, newCell *storage.Cell, newCellData []byte, bulk bool) (w *indexLeafWindow, levels []*indexBalanceCascadeLevel, ok bool, err error) {
	w, ok, err = t.gatherPreparedIndexLeafWindow(pg, page, parentPgno, newCell, newCellData, bulk)
	if !ok || err != nil {
		return nil, nil, false, err
	}
	window := w
	defer func() {
		if !ok {
			window.release()
		}
	}()
	levels, ok, err = t.prepareIndexLeafSplitWindow(w)
	if !ok || err != nil {
		return nil, nil, false, err
	}
	return w, levels, true, nil
}

// gatherPreparedIndexLeafWindow reads the parent, gathers the balance window,
// and builds the leaf window with its bulk flag set.
func (t *BTree) gatherPreparedIndexLeafWindow(pg *pager.Page, page *storage.BTreePage, parentPgno uint32, newCell *storage.Cell, newCellData []byte, bulk bool) (*indexLeafWindow, bool, error) {
	if t.isTable || parentPgno == 0 {
		return nil, false, nil
	}
	parentPg, err := t.pager.ReadPage(parentPgno)
	if err != nil {
		return nil, false, err
	}
	parentCo := contentOffset(parentPg.PageNum)
	parent, err := storage.ParsePage(parentPg.Data, int(t.pageSize), parentCo)
	if err != nil {
		return nil, false, err
	}
	ptrBase := parentCo + cellPtrOffset(parent.PageType)
	g, ok, err := t.gatherIndexBalancePages(parentPg, parent, parentCo, ptrBase, pg.PageNum, bulk)
	if !ok || err != nil {
		return nil, false, err
	}
	w, ok, err := t.gatherIndexLeafWindow(parentPg, parent, ptrBase, g, pg, page, newCell, newCellData)
	if !ok || err != nil {
		return nil, false, err
	}
	w.bulk = bulk
	return w, true, nil
}

// prepareIndexLeafSplitWindow completes the room checks and page allocation
// for an already gathered leaf window. A bail leaves w.parentPlan nil or the
// window otherwise unreleased by the caller.
func (t *BTree) prepareIndexLeafSplitWindow(w *indexLeafWindow) ([]*indexBalanceCascadeLevel, bool, error) {
	t.planIndexLeafWindow(w)
	if w.parentPlan == nil {
		return nil, false, nil
	}
	levels, fits, err := t.planIndexBalanceCascade(w.parentPlan)
	if err != nil || !fits {
		return nil, false, err
	}
	// Planning copied every boundary payload. Release the consumed cells'
	// overflow chains BEFORE replacement dividers are encoded so their
	// allocation reclaims those pages (btree.c insertCell inherits the chain
	// in place; free-then-realloc has the same net effect).
	if err := t.freeConsumedLeafDividerChains(w); err != nil {
		return nil, false, err
	}
	// All room checks passed. Allocate and encode only now so an atomic bail
	// can never strand a page or an overflow chain.
	if err := prepareLeafWindowPages(t, w); err != nil {
		return nil, false, err
	}
	if err := t.prepareCascadeLevels(levels, w.outPages[:len(w.cntNew)]); err != nil {
		return nil, false, err
	}
	top := cascadeTopPlan(w.parentPlan, levels)
	if err := t.prepareIndexBalanceParent(top); err != nil {
		return nil, false, err
	}
	return levels, true, nil
}

// commitIndexLeafSplit encodes the prepared parent, interior cascade, and
// leaf pages. Caller owns the window and releases it after this returns.
func (t *BTree) commitIndexLeafSplit(w *indexLeafWindow, levels []*indexBalanceCascadeLevel) (bool, []leafSplitResult, error) {
	top := cascadeTopPlan(w.parentPlan, levels)
	if err := t.commitIndexBalanceParent(top); err != nil {
		return false, nil, err
	}
	for _, cw := range cascadeWindows(levels) {
		if err := t.writeIndexInteriorPages(cw); err != nil {
			return false, nil, err
		}
	}
	if err := t.writeIndexLeafPages(w); err != nil {
		return false, nil, err
	}
	return true, nil, nil
}

// indexLeafWindowPool recycles the whole leaf-balance scratch window. The
// window has no identity outside one split: gather rebuilds every field from
// page bytes, and release clears all pointer-bearing storage before Put.
var indexLeafWindowPool = sync.Pool{New: func() interface{} { return &indexLeafWindow{} }}

// acquireIndexLeafWindow returns a reset window sized for one split gather.
func acquireIndexLeafWindow(pageN, cellN, boundaryN int) *indexLeafWindow {
	w := indexLeafWindowPool.Get().(*indexLeafWindow)
	w.reset(pageN, cellN, boundaryN)
	return w
}

// indexLeafWindow is the index leaf counterpart of the shared gather: sorted
// entries, their encoded sizes, the old parent dividers (identified by their
// cell struct pointer), and the pack result.
type indexLeafWindow struct {
	parentPg   *pager.Page
	parent     *storage.BTreePage
	parentCo   int
	ptrBase    int
	pages      []*pager.Page
	outPages   []*pager.Page
	coff       []int
	outCo      []int
	gather     *indexBalanceGather
	all        []splitEntry
	sizes      []int
	cntOld     []int
	used       []int
	cntNew     []int
	oldDiv     map[*storage.Cell]bool
	oldPay     [][]byte
	staging    []*splitStaging
	parentPlan *indexBalanceParentPlan
	bulk       bool
	needsExtra bool
}

// prepareIndexLeafGather parses the gathered leaves before any pooled window
// is acquired. A page-type mismatch bails without owning window buffers.
func (t *BTree) prepareIndexLeafGather(g *indexBalanceGather) ([]*storage.BTreePage, []int, int, bool, error) {
	var parsedBuf [3]*storage.BTreePage
	var coffBuf [3]int
	var parsed []*storage.BTreePage
	var cos []int
	if len(g.pages) <= len(parsedBuf) {
		parsed = parsedBuf[:len(g.pages)]
		cos = coffBuf[:len(g.pages)]
	} else {
		parsed = make([]*storage.BTreePage, len(g.pages))
		cos = make([]int, len(g.pages))
	}
	cellCap := 1 + len(g.boundaries)
	for i, lp := range g.pages {
		lpCo := contentOffset(lp.PageNum)
		lpPage, err := storage.ParsePage(lp.Data, int(t.pageSize), lpCo)
		if err != nil {
			return nil, nil, 0, false, err
		}
		if lpPage.PageType != storage.PageTypeLeafIndex {
			return nil, nil, 0, false, nil
		}
		parsed[i] = lpPage
		cos[i] = lpCo
		cellCap += int(lpPage.CellCount)
	}
	return parsed, cos, cellCap, true, nil
}

// readIndexLeafSplitCells reads the anchor page with the pending cell and
// sibling pages without it.
func (t *BTree) readIndexLeafSplitCells(st *splitStaging, lp *pager.Page, lpPage *storage.BTreePage, lpCo int, pg *pager.Page, page *storage.BTreePage, newCell *storage.Cell, newCellData []byte) ([]splitEntry, error) {
	if lp.PageNum == pg.PageNum {
		return t.readCellsForSplit(st, lp, page, lpCo, storage.CellIndexLeaf, newCell, newCellData)
	}
	return t.readCellsForSplit(st, lp, lpPage, lpCo, storage.CellIndexLeaf, nil, nil)
}

// gatherIndexLeafWindow reads every gathered leaf's cells plus the pending
// cell, appends each parent divider after its left page and sorts the result.
func (t *BTree) gatherIndexLeafWindow(parentPg *pager.Page, parent *storage.BTreePage, ptrBase int, g *indexBalanceGather, pg *pager.Page, page *storage.BTreePage, newCell *storage.Cell, newCellData []byte) (*indexLeafWindow, bool, error) {
	parsed, cos, cellCap, ok, err := t.prepareIndexLeafGather(g)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, nil
	}
	w := acquireIndexLeafWindow(len(g.pages), cellCap, len(g.boundaries))
	w.parentPg = parentPg
	w.parent = parent
	w.parentCo = contentOffset(parentPg.PageNum)
	w.ptrBase = ptrBase
	w.pages = g.pages
	w.outPages = g.pages
	w.gather = g
	copy(w.coff, cos)
	w.outCo = w.coff
	for i, lp := range g.pages {
		lpCo := w.coff[i]
		lpPage := parsed[i]
		st := acquireSplitStaging()
		w.staging = append(w.staging, st)
		cells, err := t.readIndexLeafSplitCells(st, lp, lpPage, lpCo, pg, page, newCell, newCellData)
		if err != nil {
			w.release()
			return nil, false, err
		}
		start := len(w.all)
		for _, e := range cells {
			w.all = append(w.all, e)
			w.sizes = append(w.sizes, t.leafEntryLen(e))
		}
		if i < len(g.boundaries) {
			payload, perr := t.indexBalancePayload(parentPg, ptrBase, g.boundaries[i])
			if perr != nil {
				w.release()
				return nil, false, perr
			}
			leafCell := &storage.Cell{Type: storage.CellIndexLeaf, PayloadLen: len(payload), Payload: payload}
			entry := splitEntry{leafCell, storage.AppendEncodedCell(nil, leafCell), payload}
			w.all = append(w.all, entry)
			w.sizes = append(w.sizes, t.leafPayloadLen(len(payload)))
			w.oldDiv[leafCell] = true
			w.oldPay = append(w.oldPay, payload)
		}
		w.cntOld[i] = len(w.all)
		w.used[i] = indexBalanceUsed(w.sizes, start, len(w.all))
	}
	sortSplitCells(w.all, false, t.compareKey)
	// sizes is a parallel array of the encoded entry lengths. The sort
	// permutes w.all, so rebuild sizes to keep each length with its entry;
	// otherwise the pack can undercount a page by a byte and write an
	// overfull leaf ("split failed: leaf half full").
	for i := range w.all {
		w.sizes[i] = t.leafEntryLen(w.all[i])
	}
	return w, true, nil
}

// leafEntryLen reports an existing leaf cell's encoded length. Cells carrying
// an overflow chain already have it; parent dividers are measured by
// leafPayloadLen so the pack sees the chain pointer they will need if they
// land on a page.
func (t *BTree) leafEntryLen(e splitEntry) int {
	if e.cell.Overflow != 0 {
		return len(e.cellData)
	}
	return t.leafPayloadLen(len(e.key))
}

// leafPayloadLen is an index leaf cell's encoded size for a payload of plen
// bytes (including the 4-byte overflow pointer when the payload spills).
func (t *BTree) leafPayloadLen(plen int) int {
	local := storage.LocalPayloadSize(plen, int(t.usableSize), storage.CellIndexLeaf)
	n := util.VarintLen(uint64(plen)) + local
	if local < plen {
		n += 4
	}
	return n
}

// fitIndexWindowLen returns an int buffer of length n, retaining capacity.
func fitIndexWindowLen(buf []int, n int) []int {
	if cap(buf) < n {
		return make([]int, n)
	}
	return buf[:n]
}

// fitIndexWindowCap returns a zero-length buffer with capacity at least n.
func fitIndexWindowCap[T any](buf []T, n int) []T {
	if cap(buf) < n {
		return make([]T, 0, n)
	}
	return buf[:0]
}

// reset prepares a pooled window for one gather. Pointer-bearing storage is
// cleared on release; the integer buffers only need their lengths restored.
func (w *indexLeafWindow) reset(pageN, cellN, boundaryN int) {
	w.parentPg, w.parent, w.gather, w.parentPlan = nil, nil, nil, nil
	w.parentCo, w.ptrBase = 0, 0
	w.pages, w.outPages, w.outCo = nil, nil, nil
	w.coff = fitIndexWindowLen(w.coff, pageN)
	w.cntOld = fitIndexWindowLen(w.cntOld, pageN)
	w.used = fitIndexWindowLen(w.used, pageN)
	w.cntNew = fitIndexWindowCap(w.cntNew, pageN+1)
	w.all = fitIndexWindowCap(w.all, cellN)
	w.sizes = fitIndexWindowCap(w.sizes, cellN)
	w.oldPay = fitIndexWindowCap(w.oldPay, boundaryN)
	w.staging = fitIndexWindowCap(w.staging, pageN)
	if w.oldDiv == nil {
		w.oldDiv = make(map[*storage.Cell]bool, boundaryN)
	} else {
		clear(w.oldDiv)
	}
	w.bulk, w.needsExtra = false, false
}

// release returns staging buffers and the window itself to their pools. All
// pointer-bearing slots are cleared so a parked window retains no page, cell,
// payload, or cascade reference.
func (w *indexLeafWindow) release() {
	for _, st := range w.staging {
		if st != nil {
			releaseSplitStaging(st)
		}
	}
	clear(w.staging[:cap(w.staging)])
	w.staging = w.staging[:0]
	clear(w.all[:cap(w.all)])
	w.all = w.all[:0]
	w.sizes = w.sizes[:0]
	w.coff = w.coff[:0]
	w.cntOld = w.cntOld[:0]
	w.used = w.used[:0]
	w.cntNew = w.cntNew[:0]
	clear(w.oldPay[:cap(w.oldPay)])
	w.oldPay = w.oldPay[:0]
	clear(w.oldDiv)
	clear(w.pages[:cap(w.pages)])
	w.pages = nil
	clear(w.outPages[:cap(w.outPages)])
	w.outPages = nil
	w.outCo = nil
	w.parentPg, w.parent, w.gather, w.parentPlan = nil, nil, nil, nil
	w.parentCo, w.ptrBase = 0, 0
	w.bulk, w.needsExtra = false, false
	indexLeafWindowPool.Put(w)
}

// planIndexLeafWindow computes cntNew and the room-checked parent probe
// without allocating a page or encoding a divider. A bail leaves
// w.parentPlan nil and every page untouched.
func (t *BTree) planIndexLeafWindow(w *indexLeafWindow) {
	oldN := len(w.pages)
	cntNew, ok := packIndexBalance(w.sizes, w.cntOld, w.used, int(t.usableSize)-8, oldN+1, false)
	if !ok || len(cntNew) < oldN {
		return
	}
	k := len(cntNew)
	n := len(w.all)
	for p := 0; p < k; p++ {
		if _, _, boundary, valid := indexBalanceRun(cntNew, p, n); !valid || (p < k-1 && boundary < 0) {
			return
		}
	}
	anchor := w.gather.anchorIdx
	if anchor < 0 || anchor >= oldN {
		return
	}
	boundaries := make([]indexBalanceParentBoundary, k-1)
	for i := range boundaries {
		boundaries[i].payload = w.all[cntNew[i]].key
	}
	probe := t.newIndexBalanceParentPlan(w.parentPg, w.parent, w.parentCo, w.ptrBase, w.gather, boundaries, 0)
	if probe == nil {
		return
	}
	// Do not bail on a full parent here: the cascade planner owns the room
	// check and rebalances this parent one level up when it does not fit.
	w.parentPlan = probe
	w.cntNew = cntNew
	w.needsExtra = k > oldN
}

// prepareLeafWindowPages allocates the extra output page (when needed) and
// resolves every new boundary's left child and the trailing rightmost. Runs
// only after the whole cascade passed its room checks.
func prepareLeafWindowPages(t *BTree, w *indexLeafWindow) error {
	if w.needsExtra {
		anchor := w.gather.anchorIdx
		pages := append([]*pager.Page(nil), w.pages...)
		cos := append([]int(nil), w.coff...)
		for e := 0; e < len(w.cntNew)-len(w.pages); e++ {
			np, err := t.allocBtreeNode(w.parentPg.PageNum)
			if err != nil {
				return err
			}
			npCo := contentOffset(np.PageNum)
			np.Data[npCo] = w.pages[anchor].Data[w.coff[anchor]]
			at := anchor + 1 + e
			pages = append(pages[:at], append([]*pager.Page{np}, pages[at:]...)...)
			cos = append(cos[:at], append([]int{npCo}, cos[at:]...)...)
		}
		w.outPages, w.outCo = pages, cos
	}
	for i := range w.parentPlan.boundaries {
		w.parentPlan.boundaries[i].leftChild = w.outPages[i].PageNum
	}
	w.parentPlan.rightmost = w.outPages[len(w.cntNew)-1].PageNum
	return nil
}

// freeConsumedLeafDividerChains releases the overflow pages of cells that
// become parent boundaries, after planning copied their payloads and before
// the replacement dividers allocate new chains. The freed pages are then
// reclaimed by those allocations, matching SQLite's in-place chain inheritance
// without leaving a residue on the freelist.
func (t *BTree) freeConsumedLeafDividerChains(w *indexLeafWindow) error {
	for p := 0; p < len(w.cntNew)-1; p++ {
		e := &w.all[w.cntNew[p]]
		if e.cell.Overflow == 0 {
			continue
		}
		if err := t.freeOverflowChain(e.cell.Overflow); err != nil {
			return err
		}
		e.cell.Overflow = 0
	}
	return nil
}

// writeIndexLeafPages writes every output leaf page with its cntNew run. The
// consumed dividers' chains were already released before the parent was
// rebuilt. It does not touch the parent — the caller commits the topmost
// parent plan.
func (t *BTree) writeIndexLeafPages(w *indexLeafWindow) error {
	if err := t.prepareLeafDividerChains(w); err != nil {
		return err
	}
	for p, lp := range w.outPages {
		start, end, _, _ := indexBalanceRun(w.cntNew, p, len(w.all))
		if err := t.writeSpillLeafHalf(lp, w.outCo[p], w.all[start:end]); err != nil {
			return err
		}
	}
	return nil
}

// prepareLeafDividerChains writes the overflow chain (when needed) for every
// old parent divider that remains a regular cell after the redistribution.
func (t *BTree) prepareLeafDividerChains(w *indexLeafWindow) error {
	consumed := make(map[int]bool, len(w.cntNew))
	for p := 0; p < len(w.cntNew)-1; p++ {
		consumed[w.cntNew[p]] = true
	}
	for idx := range w.all {
		e := &w.all[idx]
		if !w.oldDiv[e.cell] || consumed[idx] {
			continue
		}
		target := -1
		for p := range w.outPages {
			start, end, _, _ := indexBalanceRun(w.cntNew, p, len(w.all))
			if idx >= start && idx < end {
				target = p
				break
			}
		}
		if target < 0 {
			continue
		}
		if err := t.prepareCell(e.cell, w.outPages[target].PageNum); err != nil {
			return err
		}
		e.cellData = storage.AppendEncodedCell(nil, e.cell)
	}
	return nil
}
