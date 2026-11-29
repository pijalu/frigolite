// Per-leaf cell deletion: predicate-based bulk delete, index-entry delete by
// full payload, and the shared page-rewrite/overflow-free completion step.

package btree

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"strings"

	"github.com/pijalu/frigolite/internal/pager"
	"github.com/pijalu/frigolite/internal/storage"
	"github.com/pijalu/frigolite/internal/util"
)

// leafCellType maps a leaf page type to its on-page cell encoding.
func leafCellType(pageType byte) storage.CellType {
	if pageType == storage.PageTypeLeafTable {
		return storage.CellTableLeaf
	}
	return storage.CellIndexLeaf
}

// DeleteIndexEntry removes the index cell whose FULL payload (local bytes
// reassembled with its overflow chain) equals target. Index entries are
// unique per row (the rowid suffix is part of the record), so at most one
// cell matches. Returns true when an entry was removed. This is the
// delete-side counterpart of InsertCell for CellIndexLeaf entries written
// by execdml (maintainIndexesOnInsert), and keeps index btrees consistent
// after DELETE/REPLACE so stale entries cannot pin overflow pages (which
// stalled auto-vacuum truncation and corrupted integrity_check walks).
//
// OP_IdxDelete parity: the entry is removed by a lower-bound cursor descent
// plus dropCell (btree_delete_index_seek.go), so maintenance costs O(log n)
// per target instead of a whole-index walk. The batched walk runs only when
// the tree carries no value comparator (a rebuild/reindex tree, or a tree
// whose stored order is unknown), where a descent's ordering premise does not
// hold.
func (t *BTree) DeleteIndexEntry(target []byte) (bool, error) {
	deleted, handled, err := t.deleteIndexEntryBySeek(target)
	if err != nil || handled {
		return deleted, err
	}
	n, err := t.deleteIndexEntriesWalk([][]byte{target})
	return n > 0, err
}

// DeleteIndexEntryByTail removes the one index entry whose trailing locator
// fields (rowid, or a WITHOUT ROWID PK tail) equal the target's. It is the
// stale-key fallback for an imposter-distorted index: the recomputed key does
// not match the stored key, but the entry still belongs to the deleted row.
// The walk mirrors C's cursor-positioned OP_IdxDelete, where the cursor lands
// on the entry to delete rather than requiring byte equality on a new key.
func (t *BTree) DeleteIndexEntryByTail(target []byte, tailFields int) (bool, error) {
	tail, err := indexTailFromTarget(target, tailFields)
	if err != nil || tail == nil {
		return false, err
	}
	t.saveAllCursors()
	t.invalidateAppendCursor()
	cur, err := t.OpenCursorAtRoot()
	if err != nil {
		return false, err
	}
	defer cur.Close()
	return t.deleteIndexEntryByTailScan(cur, tail, tailFields)
}

// indexTailFromTarget decodes the target record's trailing locator fields.
// nil (with a nil error) means the target carries no usable tail.
func indexTailFromTarget(target []byte, tailFields int) ([]interface{}, error) {
	rec, err := storage.DecodeRecord(target)
	if err != nil || rec == nil || tailFields <= 0 || tailFields > len(rec.Values) {
		return nil, err
	}
	return rec.Values[len(rec.Values)-tailFields:], nil
}

// deleteIndexEntryByTailScan walks the index from the cursor's root position,
// deleting the first entry whose tail matches. A clean end-of-cursor is a
// no-match, not an error.
func (t *BTree) deleteIndexEntryByTailScan(cur *Cursor, tail []interface{}, tailFields int) (bool, error) {
	for {
		matched, done, err := t.indexTailCursorMatches(cur, tail, tailFields)
		if err != nil || done {
			return false, err
		}
		if matched {
			if cur.onInteriorCell {
				return t.deleteInteriorIndexEntry(cur)
			}
			return t.dropIndexLeafCell(cur.pageNum, cur.cellIdx)
		}
		more, err := cur.Next()
		if err != nil || !more {
			return false, err
		}
	}
}

// indexTailCursorMatches decides the cursor's current entry: matched when its
// tail equals the wanted one, done when the cursor reached the end.
func (t *BTree) indexTailCursorMatches(cur *Cursor, tail []interface{}, tailFields int) (matched, done bool, err error) {
	cell, err := cur.ReadCell()
	if err != nil {
		if strings.Contains(err.Error(), "cursor at end") {
			return false, true, nil
		}
		return false, false, err
	}
	if cell == nil {
		return false, true, nil
	}
	full, err := t.indexCursorCellPayload(cur)
	if err != nil {
		return false, false, err
	}
	matched, err = indexRecordTailMatches(full, tail, tailFields)
	return matched, false, err
}

// indexRecordTailMatches decodes one stored index record and compares its
// trailing locator with the target's, using the engine's value comparator so
// integer/real spellings of the same locator agree.
func indexRecordTailMatches(payload []byte, tail []interface{}, tailFields int) (bool, error) {
	rec, err := storage.DecodeRecord(payload)
	if err != nil || rec == nil || len(rec.Values) < tailFields {
		return false, err
	}
	got := rec.Values[len(rec.Values)-tailFields:]
	for i, want := range tail {
		if util.CompareValues(unwrapIndexTailValue(want), unwrapIndexTailValue(got[i])) != 0 {
			return false, nil
		}
	}
	return true, nil
}

func unwrapIndexTailValue(v interface{}) interface{} {
	if cv, ok := v.(*util.ColumnValue); ok {
		return cv.Value
	}
	return v
}

// DeleteIndexEntries removes one index cell per target whose FULL payload
// (local bytes reassembled with its overflow chain) equals the target bytes.
// Index entries are unique per row (the rowid suffix is part of the record),
// so at most one cell matches each target. Returns the number of entries
// removed. This is the delete-side counterpart of InsertCell for
// CellIndexLeaf entries written by execdml, and keeps index btrees consistent
// after DELETE/REPLACE so stale entries cannot pin overflow pages.
//
// Each target is removed by its own OP_IdxDelete-shaped descent, so a
// statement's cost is O(changes x log index) — the indexed-UPDATE bulk
// maintenance path that batches its per-row old keys through here pays
// sqlite's per-row OP_IdxDelete, not a whole-index walk per statement. The
// batched leaf walk below is kept for the trees a descent cannot order (see
// deleteIndexEntriesWalk).
func (t *BTree) DeleteIndexEntries(targets [][]byte) (int, error) {
	if t.keyCompare == nil {
		return t.deleteIndexEntriesWalk(targets)
	}
	deleted := 0
	for _, target := range targets {
		ok, err := t.DeleteIndexEntry(target)
		if err != nil {
			return deleted, err
		}
		if ok {
			deleted++
		}
	}
	return deleted, nil
}

// DeleteIndexEntriesUnpacked is DeleteIndexEntries' unpacked-probe form:
// targets[i] descends against probes[i] (the caller's decoded old-row
// values) through the in-place comparator when they are plain scalars, with
// the packed target still the byte-match target and the packed descent the
// per-target fallback. targets[i] with a nil probes[i] (or a non-scalar
// probe) keeps the packed seek.
func (t *BTree) DeleteIndexEntriesUnpacked(targets [][]byte, probes [][]interface{}) (int, error) {
	if t.keyCompare == nil {
		return t.deleteIndexEntriesWalk(targets)
	}
	deleted := 0
	for i, target := range targets {
		if i < len(probes) && probes[i] != nil && t.keyInfo != nil &&
			len(target) != 0 && unpackedProbeUsable(probes[i]) {
			ok, handled, err := t.deleteIndexEntryBySeekCompare(target, t.indexTargetCompareUnpacked(probes[i], target))
			if err != nil || !handled {
				// Anomalies the unpacked descent could not own: the packed
				// path (with its own fallbacks) owns the target.
				ok2, derr := t.DeleteIndexEntry(target)
				if derr != nil {
					return deleted, derr
				}
				if ok2 {
					deleted++
				}
				continue
			}
			if ok {
				deleted++
			}
			continue
		}
		ok, err := t.DeleteIndexEntry(target)
		if err != nil {
			return deleted, err
		}
		if ok {
			deleted++
		}
	}
	return deleted, nil
}

// deleteIndexEntriesWalk is the batched all-leaf walk: it collects every index
// leaf page once and matches ALL targets per leaf. It is the fallback for trees
// with no installed value comparator (whose stored order a descent cannot
// assume) and the shape a rebuild/reindex bulk pass wants. A statement's cost
// is O(index) instead of O(changes x index) (which thrashed the 10-page cache
// for minutes in temptable2 3.2).
func (t *BTree) deleteIndexEntriesWalk(targets [][]byte) (int, error) {
	t.saveAllCursors() // btree.c saveAllCursors on the dropCell path
	var leaves []uint32
	if err := t.collectLeafPages(t.rootPage, &leaves, nil); err != nil {
		return 0, err
	}
	deleted := 0
	for _, leafNum := range leaves {
		// A leaf freed as a surplus empty sibling during an earlier
		// iteration must be skipped (its type byte is the freelist
		// chain pointer, not a page type).
		if pager.IsPageOnFreelist(t.pager, leafNum) {
			continue
		}
		found, err := t.deleteIndexEntryFromLeafBatch(leafNum, targets)
		if err != nil {
			return deleted, err
		}
		if found > 0 {
			deleted += found
			if os.Getenv("FRIGOLITE_IDX_DEBUG") != "" {
				fmt.Printf("REBAL leaf=%d found=%d\n", leafNum, found)
			}
			if err := t.maybeRebalanceAfterDelete(leafNum); err != nil {
				return deleted, err
			}
		}
	}
	// A fully-emptied index tree can leave its root an interior page with
	// 0 cells and a dead rightmost-child (removeEmptyIndexLeaf zeroed it
	// at the root level); rewrite the root as an empty leaf — the same
	// end state clearEmptyRootRightmost produces for table trees.
	if err := t.clearEmptyRootRightmost(); err != nil {
		return deleted, err
	}
	return deleted, nil
}

// deleteIndexEntryFromLeafBatch removes the cells on one index leaf whose FULL
// payload equals any target. Unlike deleteAllMatchingFromLeaf's predicate
// callback (which deliberately receives LOCAL-only payloads for FTS
// performance), index-entry deletion must compare the complete record: an
// overflowing index cell's local bytes are a prefix of the target and would
// never match without reassembly (readOverflow). Returns the number of cells
// removed.
func (t *BTree) deleteIndexEntryFromLeafBatch(leafNum uint32, targets [][]byte) (int, error) {
	pg, err := t.pager.ReadPage(leafNum)
	if err != nil {
		return 0, err
	}
	coff := contentOffset(pg.PageNum)
	page, err := storage.ParsePage(pg.Data, int(t.pageSize), coff)
	if err != nil {
		return 0, err
	}
	if page.PageType != storage.PageTypeLeafIndex {
		return 0, nil
	}
	encoded, decoded, err := t.decodeIndexLeafCells(pg, coff, page)
	if err != nil {
		return 0, err
	}
	keep, deletedIdx, err := t.classifyIndexMatches(encoded, decoded, targets)
	if err != nil {
		return 0, err
	}
	if len(deletedIdx) == 0 {
		return 0, nil
	}
	if _, err := t.finishLeafDelete(pg, page, encoded, keep, decoded, deletedIdx, int64(len(deletedIdx))); err != nil {
		return 0, err
	}
	return len(deletedIdx), nil
}

// decodeIndexLeafCells decodes and re-encodes every index cell of a leaf,
// preparing the byte-for-byte copies used by the rewrite pass. The encoded
// bytes share one arena buffer (one backing array per leaf instead of one
// allocation per cell); they are consumed by finishLeafDelete within the
// same statement, so the arena's lifetime matches its use.
func (t *BTree) decodeIndexLeafCells(pg *pager.Page, coff int, page *storage.BTreePage) ([][]byte, []storage.Cell, error) {
	n := int(page.CellCount)
	encoded := make([][]byte, 0, n)
	decoded := make([]storage.Cell, n)
	var arena []byte
	for i := 0; i < n; i++ {
		p := storage.CellPointer(pg.Data, coff, i, int(t.pageSize))
		c, derr := storage.DecodeCell(pg.Data, int(p), storage.CellIndexLeaf, int(t.usableSize))
		if derr != nil {
			return nil, nil, derr
		}
		decoded[i] = *c
		start := len(arena)
		arena = storage.AppendEncodedCell(arena, c)
		encoded = append(encoded, arena[start:])
	}
	return encoded, decoded, nil
}

// classifyIndexMatches splits the cells into survivors (keep) and matches
// (deletedIdx). Index entries are unique per row, so each target matches at
// most one cell.
func (t *BTree) classifyIndexMatches(encoded [][]byte, decoded []storage.Cell, targets [][]byte) ([]int, []int, error) {
	var keep []int
	var deletedIdx []int
	for i := 0; i < len(encoded); i++ {
		full, ferr := t.readOverflow(&decoded[i])
		if ferr != nil {
			return nil, nil, ferr
		}
		match := false
		for _, target := range targets {
			if bytes.Equal(full.Payload, target) {
				match = true
				break
			}
		}
		if match {
			deletedIdx = append(deletedIdx, i)
			continue
		}
		keep = append(keep, i)
	}
	return keep, deletedIdx, nil
}

// deleteAllMatchingFromLeaf removes every matching cell on the leaf page at
// leafNum in a single compaction pass (decode all cells once, keep the
// survivors, rebuild the page once). The previous per-cell delete rewrote all
// remaining cells each time — O(k^2) per leaf, which made DELETE FROM
// %_segments (thousands of 4KB blob rows) take ~30-40s (fts4merge4's
// between-scenario DELETE).
func (t *BTree) deleteAllMatchingFromLeaf(leafNum uint32, fn func(cell *storage.Cell) bool, fullPayload bool) (int64, error) {
	pg, err := t.pager.ReadPage(leafNum)
	if err != nil {
		return 0, err
	}
	coff := contentOffset(pg.PageNum)
	page, err := storage.ParsePage(pg.Data, int(t.pageSize), coff)
	if err != nil {
		return 0, err
	}
	if page.PageType != storage.PageTypeLeafTable && page.PageType != storage.PageTypeLeafIndex {
		return 0, fmt.Errorf("btree: delete only supported on leaf pages")
	}
	cellType := leafCellType(page.PageType)
	// Decode every cell once.
	encoded, decoded, failed, err := t.decodeAllLeafCells(pg, coff, page, cellType)
	if err != nil {
		return 0, err
	}
	// Keep the survivors, preserving order. Also collect the deleted cell
	// indices so their overflow-page chains can be freed. The predicate runs
	// on the cells decoded above (a cell that failed to decode never
	// matches — the same rule the per-cell re-decode applied), and sees the
	// Local-only payload keeps bulk deletes efficient for rowid predicates;
	// callers needing payload fields can opt into overflow reconstruction.
	var keep []int
	deleted := int64(0)
	var deletedIdx []int
	for i := 0; i < len(encoded); i++ {
		if failed[i] {
			keep = append(keep, i)
			continue
		}
		candidate := &decoded[i]
		if fullPayload && candidate.Overflow != 0 {
			full, err := t.readOverflow(candidate)
			if err != nil {
				return deleted, err
			}
			candidate = full
		}
		if fn(candidate) {
			deleted++
			deletedIdx = append(deletedIdx, i)
			continue
		}
		keep = append(keep, i)
	}
	if deleted == 0 {
		return 0, nil
	}
	return t.finishLeafDelete(pg, page, encoded, keep, decoded, deletedIdx, deleted)
}

// decodeAllLeafCells decodes and re-encodes every cell of a leaf, preparing
// the byte-for-byte copies used by the rewrite pass. A cell that fails to
// decode (corrupt cell pointer, garbage at the cell's offset, overlapping
// cells) is kept in the page as a raw byte slice. SQLite's btree.c
// clearDatabasePage treats such cells as "drop without decoding" — the bytes
// are preserved so the page stays valid for subsequent reads. We mirror that
// by encoding the raw bytes (re-validated on read).
//
// The returned failed[i] flags mark cells whose decode failed: their decoded
// entry is zeroed and their encoded bytes are the raw page bytes, so
// consumers must not match on them. Cells are decoded in place into
// decoded[i] (no per-cell Cell allocation) and the encoded bytes share one
// arena buffer; both are consumed by finishLeafDelete within the same
// statement.
func (t *BTree) decodeAllLeafCells(pg *pager.Page, coff int, page *storage.BTreePage, cellType storage.CellType) ([][]byte, []storage.Cell, []bool, error) {
	n := int(page.CellCount)
	encoded := make([][]byte, 0, n)
	decoded := make([]storage.Cell, n)
	failed := make([]bool, n)
	var arena []byte
	for i := 0; i < n; i++ {
		p := storage.CellPointer(pg.Data, coff, i, int(t.pageSize))
		if derr := storage.DecodeCellInto(pg.Data, int(p), cellType, int(t.usableSize), &decoded[i]); derr != nil {
			failed[i] = true
			raw := pg.Data[int(p):]
			// Bound the raw slice so we don't read past the page.
			end := len(raw)
			if end > int(t.usableSize)-int(p) {
				end = int(t.usableSize) - int(p)
			}
			start := len(arena)
			arena = append(arena, raw[:end]...)
			encoded = append(encoded, arena[start:])
			continue
		}
		start := len(arena)
		arena = storage.AppendEncodedCell(arena, &decoded[i])
		encoded = append(encoded, arena[start:])
	}
	return encoded, decoded, failed, nil
}

// finishLeafDelete completes a leaf-cell deletion: it frees the deleted
// cells' overflow-page chains, rewrites the surviving cells contiguously
// from the end of the usable area, and persists the page. Shared by
// deleteAllMatchingFromLeaf (predicate deletes) and
// deleteIndexEntryFromLeafBatch (full-payload index-entry deletes).
// `encoded` holds each cell's encoded bytes, `keep` the survivor indices,
// `decoded`/`deletedIdx` the decoded cells whose overflow chains must be
// freed, and `deleted` the running deletion count.
func (t *BTree) finishLeafDelete(pg *pager.Page, page *storage.BTreePage, encoded [][]byte, keep []int, decoded []storage.Cell, deletedIdx []int, deleted int64) (int64, error) {
	coff := contentOffset(pg.PageNum)
	// Free the overflow pages of the cells that were deleted. Each
	// leaf cell may carry a chain of overflow pages (4KB blobs
	// need several pages); when the cell is deleted the chain becomes
	// orphaned and must be returned to the freelist so the header count
	// tracks the freed space (corrupt2-14.2/14.3/14.5 depend on this).
	for _, di := range deletedIdx {
		dcell := &decoded[di]
		if dcell.Overflow != 0 {
			if err := t.freeOverflowChain(dcell.Overflow); err != nil {
				return deleted, err
			}
		}
	}
	// Rewrite the surviving cells contiguously from the end of the usable
	// area (cells grow downward; the first cell occupies the highest
	// addresses, ending at usableSize — btree.c defragmentPage packs from
	// cbrk=usableSize, src/btree.c:2205; no bytes are reserved at the page
	// end, so the flushed image leaves no untracked tail).
	// Write-intent barrier: capture the page's statement-journal before-image
	// before the rewrite moves the first byte.
	t.pager.PrepareWrite(pg)
	start := int(t.usableSize)
	newPtrs := make([]uint16, len(keep))
	for pos, ci := range keep {
		start -= len(encoded[ci])
		copy(pg.Data[start:start+len(encoded[ci])], encoded[ci])
		newPtrs[pos] = uint16(start)
	}
	// The wholesale rewrite folds any freeblock chain into the packed
	// content area — the chain head must clear or it would point into the
	// rewritten cell bytes.
	pg.Data[coff+1] = 0
	pg.Data[coff+2] = 0
	page.FirstFree = 0
	page.FragFree = 0
	ptrBase := coff + storage.CellPointerOffset
	for i := 0; i < len(newPtrs); i++ {
		binary.BigEndian.PutUint16(pg.Data[ptrBase+i*2:ptrBase+i*2+2], newPtrs[i])
	}
	// Zero the remaining pointer slots.
	for i := len(newPtrs); i < int(page.CellCount); i++ {
		pg.Data[ptrBase+i*2] = 0
		pg.Data[ptrBase+i*2+1] = 0
	}
	page.CellCount = uint16(len(newPtrs))
	binary.BigEndian.PutUint16(pg.Data[coff+3:coff+5], page.CellCount)
	if len(newPtrs) == 0 {
		// The page became empty: SQLite sets the cell content pointer to the
		// page's usable end for empty leaves (zeroPage: put2byte(&data[hdr+5],
		// pBt->usableSize)).
		page.CellContent = int(t.usableSize)
		binary.BigEndian.PutUint16(pg.Data[coff+5:coff+7], uint16(t.usableSize))
		pg.Data[coff+7] = 0
	} else {
		page.CellContent = start
		binary.BigEndian.PutUint16(pg.Data[coff+5:coff+7], uint16(start))
		pg.Data[coff+7] = 0
	}
	// Re-arm the parse memo from the synced header before persisting
	// (live-MemPage discipline): the rewrite touched every memo-fingerprinted
	// byte, so the next statement's access would otherwise re-parse.
	pg.RefreshParsedBTree(int(t.pageSize), coff, page)
	if err := t.pager.WritePage(pg); err != nil {
		return deleted, err
	}
	return deleted, nil
}

// deleteCellOnPage removes the cell at cellIdx from the given leaf page,
// shifting the pointer array down and updating the cell count. The cell's
// overflow-page chain is returned to the freelist first — btree.c
// dropCell → sqlite3BtreeClearCell → clearCell → freePageChain
// (src/btree.c:7237/6893): an overwritten or deleted cell's chain is
// exclusively owned by that cell, so leaking it permanently orphans the
// pages ("Page N is never used") and breaks freelist/vacuum accounting.
func (t *BTree) deleteCellOnPage(pg *pager.Page, page *storage.BTreePage, cellIdx int) error {
	coff := contentOffset(pg.PageNum)
	if cellIdx < 0 || cellIdx >= int(page.CellCount) {
		return fmt.Errorf("btree: cell index %d out of range (count %d)", cellIdx, page.CellCount)
	}
	// Free the removed cell's overflow chain (clearCell parity). Decode
	// before any pointer shift so the cell's bytes are still in place.
	cellType := leafCellType(page.PageType)
	ptrBase := coff + storage.CellPointerOffset
	delOff := int(storage.CellPointer(pg.Data, coff, cellIdx, int(t.pageSize)))
	var delCell storage.Cell
	if derr := storage.DecodeCellInto(pg.Data, delOff, cellType, int(t.usableSize), &delCell); derr == nil && delCell.Overflow != 0 {
		if err := t.freeOverflowChain(delCell.Overflow); err != nil {
			return err
		}
	}
	// Write-intent barrier: capture the page's statement-journal before-image
	// before the pointer shift moves the first byte.
	t.pager.PrepareWrite(pg)
	for i := cellIdx; i < int(page.CellCount)-1; i++ {
		src := ptrBase + (i+1)*2
		dst := ptrBase + i*2
		pg.Data[dst] = pg.Data[src]
		pg.Data[dst+1] = pg.Data[src+1]
	}
	lastPtr := ptrBase + (int(page.CellCount)-1)*2
	pg.Data[lastPtr] = 0
	pg.Data[lastPtr+1] = 0
	page.CellCount--
	binary.BigEndian.PutUint16(pg.Data[coff+3:coff+5], page.CellCount)
	if page.CellCount == 0 {
		// The page became empty: SQLite sets the cell content pointer to the
		// page's usable end for empty leaves (so the free-space accounting is
		// consistent; an empty page whose content pointer is 0 looks like a
		// crash-written page — "free space corruption"). Reset it to the
		// usable size so the next insert treats it as fresh.
		page.CellContent = int(t.usableSize)
		binary.BigEndian.PutUint16(pg.Data[coff+5:coff+7], uint16(t.usableSize))
		pg.Data[coff+7] = 0 // fragmented free bytes
		// Re-arm the parse memo from the synced header (live-MemPage
		// discipline) before persisting.
		pg.RefreshParsedBTree(int(t.pageSize), coff, page)
		return t.pager.WritePage(pg)
	}
	// Compact the remaining cells down so the deleted cell's bytes are
	// reclaimed, then persist the mutation so a fresh cursor / pager read
	// sees the deletion (the pager cache returns the same buffer, but the
	// page must be marked dirty to be written back on flush and to keep
	// reads consistent).
	if err := t.compactLeafAfterDelete(pg, page, coff); err != nil {
		return err
	}
	pg.RefreshParsedBTree(int(t.pageSize), coff, page)
	return t.pager.WritePage(pg)
}

// compactLeafAfterDelete rebuilds a leaf's surviving cells contiguously from
// the end of the usable area after a cell removal. Without this, repeated
// create/drop on the schema btree fragments the content area and eventually
// corrupts cells (stale dropped-table ghosts, overlapping new cells). Cells
// grow downward — defragmentPage packs from cbrk=usableSize, no page-end
// reservation; CellContent is updated to the new lowest start and there is
// no fragmented free space after compaction.
func (t *BTree) compactLeafAfterDelete(pg *pager.Page, page *storage.BTreePage, coff int) error {
	cellType := leafCellType(page.PageType)
	// Decode each cell and append its byte-for-byte encoding to one arena
	// buffer (one backing array per compaction instead of one allocation per
	// cell). Encoding into the arena goes through the shared wire writer, so
	// the bytes match EncodeCell exactly.
	var arena []byte
	cells := make([][]byte, int(page.CellCount))
	var sc storage.Cell
	for i := 0; i < int(page.CellCount); i++ {
		p := int(storage.CellPointer(pg.Data, coff, i, int(t.pageSize)))
		// Read the cell's encoded length: for table cells the payload
		// length varint precedes the rowid; the encoded length is the
		// number of bytes the cell occupies on the page.
		if err := storage.DecodeCellInto(pg.Data, p, cellType, int(t.usableSize), &sc); err != nil {
			return err
		}
		start := len(arena)
		arena = storage.AppendEncodedCell(arena, &sc)
		cells[i] = arena[start:]
	}
	// Rewrite cells contiguously: the first cell (index 0) ends at
	// usableSize (cells grow downward — defragmentPage packs from
	// cbrk=usableSize, no page-end reservation). Compute each cell's
	// start.
	ptrBase := coff + storage.CellPointerOffset
	start := int(t.usableSize)
	for i := 0; i < len(cells); i++ {
		start -= len(cells[i])
		copy(pg.Data[start:start+len(cells[i])], cells[i])
		binary.BigEndian.PutUint16(pg.Data[ptrBase+i*2:ptrBase+i*2+2], uint16(start))
	}

	page.CellContent = start
	binary.BigEndian.PutUint16(pg.Data[coff+5:coff+7], uint16(start))
	// After compaction there is no fragmented free space, and the packed
	// rewrite folds any freeblock chain (its head must clear with it).
	pg.Data[coff+1] = 0
	pg.Data[coff+2] = 0
	pg.Data[coff+7] = 0
	page.FirstFree = 0
	page.FragFree = 0
	return nil
}
