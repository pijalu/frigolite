// Package btree implements a B+Tree on top of the pager.
// It provides cursor-based access for both table and index b-trees.
package btree

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"

	"github.com/pijalu/frigolite/internal/pager"
	"github.com/pijalu/frigolite/internal/storage"
	"github.com/pijalu/frigolite/internal/util"
)

// errCursorOwnerClosed reports a cursor use whose owning wrapper was closed
// and recycled (an upstream ownership bug: a statement must never outlive
// its wrapper). Reads report it instead of dereferencing the reset wrapper.
var errCursorOwnerClosed = errors.New("btree: cursor's owning tree is closed")

// contentOffset returns the b-tree page header offset for a page number.
// Page 1 has a 100-byte database header before the b-tree content.
func contentOffset(pageNum uint32) int {
	if pageNum == 1 {
		return pager.HeaderSize
	}
	return 0
}

// Cursor provides sequential access to b-tree entries.
type Cursor struct {
	tx             *BTree // the BTree wrapper that opened this cursor (its owner)
	pageNum        uint32 // current page (a leaf, or an interior page when onInteriorCell)
	cellIdx        int
	onInteriorCell bool // current position is an interior INDEX page's cell (a real entry)
	endOfBTree     bool

	// pendingCorruptErr carries a page-fetch corruption verdict out of the
	// void navigation helpers (descendToFirstLeafFromCurrent): the page-batch
	// walk turns it into a scan error instead of a clean end-of-tree (C's
	// OP_Column aborts the statement on a corrupt page fetch, pager.c:5579).
	// Only ErrCorruptPage sets it; the walk reads and clears it.
	pendingCorruptErr error

	// Path stack for multi-level tree traversal. Each entry records an
	// interior page and the child index within it that we descended through.
	// The stack grows as we descend and shrinks as we ascend.
	path []cursorPathEntry

	// Cache for current page to avoid repeated ParsePage calls
	currentPg   *pager.Page
	currentPage *storage.BTreePage

	// Cross-statement invalidation state (btree.c saveAllCursors): a nested
	// statement's write saves this cursor's position as a key and the next
	// use re-seeks to it (btree_cursor_save.go).
	state      cursorState
	savedRowID int64
	savedKey   []byte
	skipNext   int8

	// pageScratch is the reusable parsed-header buffer cacheLandingLeaf and
	// cachePage decode into (btree_pool.go): one allocation per cursor
	// lifetime instead of one per page visit. currentPage points at it while
	// a page is cached.
	pageScratch *storage.BTreePage

	// released is set when the owning BTree wrapper is closed (statement
	// teardown). Use of a released cursor is an ownership bug upstream: its
	// pages may already belong to other rows — reads report an error instead
	// of silently returning stale data.
	released bool

	// regKey is the cross-statement invalidation registry key this cursor is
	// registered under (set by registerTreeCursor; read by the static
	// finalizer).
	regKey cursorTreeKey

	// batchScratch is ScanTableLeaves' reusable per-page LeafBatch view
	// (btree_scan.go): one zero-value-assignable struct per cursor lifetime
	// instead of one heap escape per visited leaf page. The walker hands the
	// consumer a pointer into it; the consumer must not retain the batch
	// beyond its fn call (both in-tree consumers decode cells synchronously).
	batchScratch LeafBatch
}

// cursorPathEntry records one level of the traversal path.
type cursorPathEntry struct {
	pageNum  uint32 // interior page number
	childIdx int    // which child we are currently visiting
}

// cachePage caches the parsed page for the current pageNum.
// If the pageNum has changed since last call, re-reads and re-parses.
// The parse goes through the pager's memo (Page.ParsedBTree): a page already
// parsed by an earlier cursor/statement of the same byte generation is served
// without re-parsing; any page modified in between re-parses (the memo
// re-validates the header bytes on every access).
func (c *Cursor) cachePage() error {
	if c.released || c.tx == nil || c.tx.pager == nil {
		// The wrapper was closed and recycled while this cursor was still in
		// use — an ownership bug upstream (a statement must never outlive its
		// wrapper). Report an error instead of dereferencing the reset
		// wrapper or serving its stale page cache (SQLite's BtCursor is
		// unusable after BtreeCloseCursor too).
		return errCursorOwnerClosed
	}
	if c.currentPg != nil && c.currentPg.PageNum == c.pageNum {
		return nil // cache hit
	}
	pg, err := c.tx.pager.ReadPage(c.pageNum)
	if err != nil {
		return err
	}
	page, err := pg.ParsedBTree(int(c.tx.pageSize), contentOffset(pg.PageNum))
	if err != nil {
		return err
	}
	c.currentPg = pg
	c.currentPage = page
	return nil
}

// clearPageCache invalidates the page cache. Used when pageNum changes.
func (c *Cursor) clearPageCache() {
	c.currentPg = nil
	c.currentPage = nil
}

// BTree represents a single b-tree (table or index).
type BTree struct {
	pager      *pager.Pager
	rootPage   uint32
	pageSize   uint32
	usableSize uint32 // pageSize - reserved bytes (payload math, SQLite usable-size formulas)
	isTable    bool   // true for table b-trees, false for index b-trees
	// keyCompare orders index-leaf payloads (raw record bytes). The
	// default is a raw byte comparison; WITHOUT ROWID table trees set a
	// PK-aware record comparator (raw memcmp does not match PK ordering
	// once serial-type bytes differ, e.g. [2,3,1] vs [5,6,4]). Mirrors
	// btree.c's unpacked-record comparison (sqlite3VdbeRecordCompare).
	keyCompare func(a, b []byte) int
	// keyInfo/keyLookup retain SetIndexKeyInfo's arguments so an unpacked
	// probe (the delete maintenance's decoded old-row values) can descend
	// with the same field/collation semantics the packed comparator uses.
	keyInfo   *KeyInfo
	keyLookup CollationLookup
	// insertProbe is the unpacked form of an index insert's pending cell:
	// writeIndexCell sets it before InsertCell so the descent's compareKey
	// walks stored cells in place against the decoded new-row values
	// (no probe re-decode, no cell-side boxing). compareKey routes to it
	// only while a keyInfo comparator is installed and the probe is plain
	// scalars — the equivalence-matrix contract.
	insertProbe     []interface{}
	pendingPayload  []byte
	isSchema   bool // true for the sqlite_schema btree (sqlite_schema's allocations bypass the freelist so the schema btree's pages don't take slots from the user-rootpage range; SQLite btree.c::btreeCreateTable uses meta[3] to track the highest rootpage and allocates rootpages at meta[3]+1)

	// Statement-scoped cursor ownership. Cursors opened from this wrapper
	// are tracked here so a single Close (statement teardown) unregisters
	// them all from the cross-statement invalidation registry; without it
	// the registry only ever shrank via the runtime finalizer, which made
	// saveAllCursors O(total cursors ever opened) per mutation. The inline
	// array backs the slice for the common (few cursors per statement) case;
	// initFrom aliases cursors onto it, and a statement opening more than
	// len(cursorsArr) cursors just grows the slice as before.
	cursorsArr [2]*Cursor
	cursors    []*Cursor
	closed     bool

	// cellScratch recycles the encoded bytes of the cell currently being
	// inserted (btree_insert.go). A BTree is built per statement over the
	// shared (pager, rootPage) and used single-threaded, so the buffer needs
	// no synchronization; the split path drops it whenever its bytes must
	// stay stable across page rewrites.
	cellScratch []byte

	// insScratch backs the insert walk's depth-indexed page-header parses
	// (btree_insert.go parseInsertScratch): one slot per tree level, claimed
	// by the insertPage frame that parsed into it, acquired from
	// insertScratchPool for the duration of one InsertCell (the recursion
	// never re-enters InsertCell on the same wrapper). A handler's parsed
	// page is never used after its frame recurses, so a nested insertPage
	// reusing the NEXT slot is observably identical to a fresh ParsePage per
	// level — without two heap headers per INSERT.
	insScratch *[4]storage.BTreePage
	insDepth   int

	// quickPageScratch backs verifyQuickLeaf's parsed leaf header
	// (btree_append_cursor.go): the append-cursor fast path never recurses
	// and the parsed header is not used after writeLeafCell returns, so one
	// struct slot on the wrapper (same single-goroutine ownership contract
	// as cellScratch/insScratch) avoids a per-insert heap escape.
	quickPageScratch storage.BTreePage

	// gen is the wrapper's arm generation, bumped by every Reinit
	// (btree_pool.go): the ownership token a stale TreeLease release
	// compares against so its Close no-ops on a live successor.
	gen uint64
}

// insertScratchPool recycles the insert walk's parse-slot arrays. Buffers
// only: every slot is overwritten by ParsePageInto before use, so a Get
// always yields a functionally fresh scratch.
var insertScratchPool = sync.Pool{New: func() interface{} { return new([4]storage.BTreePage) }}

// NewBTree creates a new BTree instance. Statement paths that create
// wrappers per statement draw recycled ones from their owner's
// TreeFreeList (btree_pool.go): Get + Reinit. NewBTree stays for
// free-list misses and for owners that keep no free list.
func NewBTree(pg *pager.Pager, rootPage uint32, isTable bool) *BTree {
	return new(BTree).initFrom(pg, rootPage, isTable, false)
}

// SetKeyCompare installs a custom index-payload comparator (used for
// WITHOUT ROWID table trees whose records need PK-aware ordering).
func (t *BTree) SetKeyCompare(fn func(a, b []byte) int) {
	t.keyCompare = fn
}

// SetInsertProbe arms the unpacked-probe descent for the next index insert:
// payload is the pending cell's encoded bytes (the anomaly fallback's packed
// operand) and values its decoded fields in KeyInfo order (plain scalars
// only — the same contract indexUnpackedCompare guards). Only the
// insert-position searches (compareKeyInsert) consult them; stored-vs-stored
// comparisons (split redistribution) keep the packed comparator.
func (t *BTree) SetInsertProbe(payload []byte, values []interface{}) {
	t.pendingPayload = payload
	t.insertProbe = values
}

// compareKeyInsert orders a stored index cell against the ARMED insert
// probe — the insert-position searches' in-place comparison. Falls back to
// the packed comparator against the pending payload per comparison on any
// anomaly the in-place path does not cover (identical semantics for plain
// scalars: encodeInt64Size always picks an int serial for a real int64, so
// encoded classes and value classes agree).
func (t *BTree) compareKeyInsert(stored []byte) int {
	if rc, ok := indexUnpackedCompare(stored, t.insertProbe, t.keyInfo, t.keyLookup); ok {
		return rc
	}
	return t.keyCompare(stored, t.pendingPayload)
}

// compareKey orders two index-leaf payloads using the installed comparator
// or the default raw-byte comparison. NOTE: an armed insert probe does NOT
// route here — compareKey also serves stored-vs-stored sorts (split
// redistribution) where a probe comparison would be meaningless; only the
// insert-position searches consult the probe (compareKeyInsert).
func (t *BTree) compareKey(a, b []byte) int {
	if t.keyCompare != nil {
		return t.keyCompare(a, b)
	}
	return util.CompareValues(a, b)
}

// NewSchemaBTree creates a BTree for the sqlite_schema btree. Schema
// btree allocations bypass the freelist so the schema btree's pages
// don't take slots from the user-rootpage range (P8.INCRVACUUM.phase9).
// Schema trees are short-lived per schema operation and draw no free list
// (schema traffic is rare; the wrapper goes to GC at Close).
func NewSchemaBTree(pg *pager.Pager) *BTree {
	return new(BTree).initFrom(pg, 1, true, true)
}

// allocPage allocates a page for the btree, bypassing the freelist if
// the btree is the schema btree (sqlite_schema's pages must not take
// slots from the user-rootpage range; P8.INCRVACUUM.phase9).
//
// P8.PRAGMA: when the pager's max_page_count cap would be exceeded,
// AllocatePage returns nil; we surface a "database or disk is full"
// error so callers (which all check err) bail with the canonical SQLite
// text. Previously allocPage returned a nil *Page and the dereference at
// pg.PageNum panicked, sending tkt2686 into an infinite INSERT loop.
func (t *BTree) allocPage() (*pager.Page, error) {
	// P8.INCRVACUUM.phase9: the schema btree's allocations extend the
	// file (no freelist pop), so the schema btree's pages live
	// beyond the user rootpage range. User btree allocations go
	// through the normal AllocatePage path which pops from the
	// freelist in chain order.
	var pg *pager.Page
	// P8.INCRVACUUM.phase9: in AUTOVACUUM databases the schema btree's
	// allocations extend the file (no freelist pop) so schema pages stay
	// beyond the user rootpage range. In plain databases SQLite allocates
	// schema pages from the freelist like any other (allocateBtreePage
	// BTALLOC_ANY) — skipping it there left CREATE VIEW/TABLE failing with
	// SQLITE_FULL while 1690 freelist pages were available
	// (sqllimits1-8.8 at the max_page_count cap).
	if t.isSchema && t.pager.AutoVacuum() {
		pg = t.pager.AllocatePageSkipFreelist()
		if pg == nil {
			return nil, fmt.Errorf("database or disk is full")
		}
		return pg, nil
	}
	// AllocatePageForTree carries the live root for btreeGetUnusedPage's
	// "page already in use" corruption check: a freelist pop returning this
	// tree's own root means the image has duplicated freelist entries
	// (corrupt9) and must fail with SQLITE_CORRUPT, not reuse the root.
	return t.pager.AllocatePageForTree(t.rootPage)
}

// OpenCursor creates a new cursor positioned at the beginning.
func (t *BTree) OpenCursor() (*Cursor, error) {
	if t.closed {
		return nil, fmt.Errorf("btree: cursor opened on closed tree")
	}
	// C's sqlite3BtreeCursor (btree.c:4693): a cursor over the schema root
	// (iTable<=1) on a ZERO-PAGE database becomes an empty cursor (iTable=0)
	// — reading the schema of an empty file yields no rows, never a
	// corruption error (a readonly connection cannot bootstrap page 1 the
	// way a writable open does). Without this the descent hits the pager's
	// numPages guard ("malformed") instead of C's empty scan.
	if t.rootPage <= 1 && t.pager.NumPages() == 0 {
		c := t.acquireCursor()
		c.endOfBTree = true
		t.cursors = append(t.cursors, c)
		registerTreeCursor(cursorTreeKey{pg: t.pager, root: t.rootPage}, c)
		return c, nil
	}
	c := t.acquireCursor()
	// Descend from root to the leftmost leaf, building the path stack
	if err := c.descendToFirstLeaf(); err != nil {
		// The cursor was never registered (that happens below on success);
		// recycle it instead of leaking it to the collector.
		c.resetFor(t)
		cursorPool.Put(c)
		return nil, err
	}
	// Register for cross-statement invalidation: a nested statement's write
	// on this tree saves the cursor's position (btree.c saveAllCursors). The
	// owner back-pointer lets BTree.Close unregister deterministically at
	// statement teardown.
	t.cursors = append(t.cursors, c)
	registerTreeCursor(cursorTreeKey{pg: t.pager, root: t.rootPage}, c)
	return c, nil
}

// OpenCursorAtRoot creates a cursor parked at the tree's root, for callers
// that position it with an explicit seek (SeekToRowID/SeekToKey re-descend
// from the root and reset the path stack). OpenCursor's leftmost-leaf
// descent is pure overhead for that shape — one interior level per descent
// on every point statement — so the point UPDATE/DELETE paths open through
// this. Everything else (registration for cross-statement invalidation,
// pooling, save/restore state) is identical to OpenCursor.
func (t *BTree) OpenCursorAtRoot() (*Cursor, error) {
	if t.closed {
		return nil, fmt.Errorf("btree: cursor opened on closed tree")
	}
	// The empty-root rule (see OpenCursor): seeks over the schema root on a
	// zero-page database are empty too — sqlite3BtreeCursor applies the
	// iTable=0 fold before any descend.
	if t.rootPage <= 1 && t.pager.NumPages() == 0 {
		c := t.acquireCursor()
		c.endOfBTree = true
		t.cursors = append(t.cursors, c)
		registerTreeCursor(cursorTreeKey{pg: t.pager, root: t.rootPage}, c)
		return c, nil
	}
	c := t.acquireCursor() // resetFor parks it at the root with an empty path
	t.cursors = append(t.cursors, c)
	registerTreeCursor(cursorTreeKey{pg: t.pager, root: t.rootPage}, c)
	return c, nil
}

// descendToFirstLeaf navigates from the current page to the leftmost leaf,
// pushing interior pages onto the path stack. Used during OpenCursor.
// Interior headers parse into a stack scratch (no per-level allocation) and
// the landing leaf's parsed header is cached on the cursor — the first
// cachePage after the descent would otherwise re-read and re-parse the very
// page the descent just walked (the save/restore paths clear the cache when
// the position is invalidated, so a cached leaf cannot go stale).
func (c *Cursor) descendToFirstLeaf() error {
	var sp storage.BTreePage
	for {
		if c.released || c.tx == nil || c.tx.pager == nil {
			return errCursorOwnerClosed
		}
		pg, err := c.tx.pager.ReadPage(c.pageNum)
		if err != nil {
			c.endOfBTree = true
			return err
		}
		page, err := storage.ParsePageInto(pg.Data, int(c.tx.pageSize), contentOffset(pg.PageNum), &sp)
		if err != nil {
			c.endOfBTree = true
			return err
		}
		if !pageIsInterior(page.PageType) {
			// Leaf page — done; keep the parsed header so the caller's
			// first read skips the re-read+re-parse.
			c.cellIdx = 0
			c.onInteriorCell = false
			c.endOfBTree = false
			c.cacheLandingLeaf(pg, page)
			return nil
		}
		child, ok := c.stepDownLeftmost(pg, page)
		if !ok {
			// Empty interior page with no children: EOF.
			c.endOfBTree = true
			return nil
		}
		c.path = append(c.path, cursorPathEntry{pageNum: pg.PageNum, childIdx: 0})
		c.pageNum = child
	}
}

// pageIsInterior reports whether a page type is an interior (index or table)
// page.
func pageIsInterior(t byte) bool {
	return t == storage.PageTypeInteriorTable || t == storage.PageTypeInteriorIndex
}

// cacheLandingLeaf keeps a descent's landing leaf parsed on the cursor so
// the first cachePage after the descent skips the re-read+re-parse (the
// save/restore paths clear the cache when the position is invalidated, so a
// cached leaf cannot go stale).
func (c *Cursor) cacheLandingLeaf(pg *pager.Page, page *storage.BTreePage) {
	if c.currentPg != nil && c.currentPg.PageNum == pg.PageNum {
		return
	}
	scratch := c.landingScratch()
	*scratch = *page
	c.currentPage = scratch
	c.currentPg = pg
}

// stepDownLeftmost returns an interior page's first child (child index 0),
// reporting false for an empty interior page with no children. An empty
// interior page with RightmostPtr == 0 is a fully empty btree (root collapse
// after DELETE all freed every leaf); the cursor should report EOF rather
// than try to read page 0, which pager.ReadPage rejects with
// "database disk image is malformed" (see clearEmptyRootRightmost +
// DELETE-all reproducer in internal/exec/btree_vacuum_corruption_test.go).
func (c *Cursor) stepDownLeftmost(pg *pager.Page, page *storage.BTreePage) (uint32, bool) {
	if page.CellCount > 0 {
		// CellPointer adds 8 to the offset parameter. For interior pages
		// (cellPtrOffset=12), pass coff+4 to get coff+12.
		coff := contentOffset(pg.PageNum)
		cellOff := int(storage.CellPointer(pg.Data, coff+cellPtrOffset(page.PageType)-8, 0, int(c.tx.pageSize)))
		// A crafted cell pointer aimed at the page tail must not slice past
		// the buffer (Go panics where SQLite's masked in-page addressing
		// stays in-bounds); report no-child and let the walk surface the
		// corruption downstream.
		if cellOff < 0 || cellOff+4 > len(pg.Data) {
			return 0, false
		}
		return binary.BigEndian.Uint32(pg.Data[cellOff : cellOff+4]), true
	}
	if page.RightmostPtr != 0 {
		return page.RightmostPtr, true
	}
	return 0, false
}

// descendToFirstLeafFromCurrent descends from the current page to the leftmost
// leaf, pushing interior pages onto the path stack. The current page may be
// a leaf or interior. Like descendToFirstLeaf, interior headers parse into a
// stack scratch and the landing leaf's parsed header is cached (clearPageCache
// ran just before this walk; the cache it leaves behind is fresh).
func (c *Cursor) descendToFirstLeafFromCurrent() {
	var sp storage.BTreePage
	for {
		pg, err := c.tx.pager.ReadPage(c.pageNum)
		if err != nil {
			c.endOfBTree = true
			// The lock-byte page's corruption verdict must reach the walk
			// driver (C's OP_Column aborts on a corrupt page fetch, pager.c
			// :5579); the void signature keeps other callers' end-of-tree
			// semantics, so the verdict rides on the cursor until the page
			// -batch walk reads it (pager1-42.1).
			if errors.Is(err, pager.ErrCorruptPage) {
				c.pendingCorruptErr = err
			}
			return
		}
		page, err := storage.ParsePageInto(pg.Data, int(c.tx.pageSize), contentOffset(pg.PageNum), &sp)
		if err != nil {
			c.endOfBTree = true
			return
		}
		if !pageIsInterior(page.PageType) {
			// Leaf — cache the parsed header for the next read.
			c.onInteriorCell = false
			c.cacheLandingLeaf(pg, page)
			return
		}
		// Interior — descend to first child
		child, ok := c.stepDownLeftmost(pg, page)
		if !ok {
			// Empty interior page with no children: EOF.
			c.endOfBTree = true
			return
		}
		c.path = append(c.path, cursorPathEntry{pageNum: pg.PageNum, childIdx: 0})
		c.pageNum = child
	}
}

// RootPage returns the current root page number (may change after splits).
func (t *BTree) RootPage() uint32 {
	return t.rootPage
}

// schema's rootpage stays valid and the tree is structurally clean — a
// per-row DELETE leaves stale interior boundary keys that make SeekToRowID
// miss rows after the table is repopulated (fts4merge4's between-scenario
// DELETE FROM %_segments: 72 of 187 blocks became unfindable).
func (t *BTree) Clear() error {
	t.saveAllCursors()         // btree.c saveAllCursors on the clearTable path
	t.invalidateAppendCursor() // a cleared tree has no rightmost leaf
	pg, err := t.pager.ReadPage(t.rootPage)
	if err != nil {
		return err
	}
	coff := contentOffset(pg.PageNum)
	// Write-intent barrier: capture the root's before-image before the
	// empty-leaf reinitialization.
	t.pager.PrepareWrite(pg)
	data := pg.Data
	pageType := storage.PageTypeLeafTable
	if !t.isTable {
		pageType = storage.PageTypeLeafIndex
	}
	data[coff] = pageType
	data[coff+1] = 0 // first freeblock
	data[coff+2] = 0
	data[coff+3] = 0 // cell count
	data[coff+4] = 0
	usable := int(t.pageSize) - coff
	data[coff+5] = byte(usable >> 8) // cell content offset = usable size
	data[coff+6] = byte(usable)
	data[coff+7] = 0 // fragmented free bytes
	// Zero the cell pointer area.
	for i := coff + 8; i < coff+8+2*4096 && i < usable; i += 2 {
		data[i] = 0
		data[i+1] = 0
	}
	return t.pager.WritePage(pg)
}

// navigateToNextChild advances the cursor to the next leaf in sequence.
// This handles multi-level trees by walking up the path stack to find the
// next sibling, then descending to its leftmost leaf.

// RootPageType returns the b-tree page type byte of the root page
// (storage.PageTypeLeafTable / PageTypeLeafIndex / interior variants).
// Callers use it to distinguish legacy table-leaf WITHOUT ROWID roots
// (0x0D, declared-order records) from index-leaf roots (0x0A, PK-first).
func (c *Cursor) RootPageType() byte {
	return c.tx.RootPageType()
}

func (t *BTree) RootPageType() byte {
	pg, err := t.pager.ReadPage(t.rootPage)
	if err != nil || len(pg.Data) == 0 {
		return 0
	}
	off := 0
	if t.rootPage == 1 {
		off = 100
	}
	if off >= len(pg.Data) {
		return 0
	}
	return pg.Data[off]
}

// Clear empties the b-tree, resetting the root page to a single empty leaf
// (SQLite's sqlite3BtreeClearTable / the btree root becoming an empty leaf).
// The old interior nodes and leaf pages are left allocated (their content is
// overwritten by future inserts); only the root page is rewritten, so the

// checkOpen reports an error when the cursor's owning wrapper has been
// closed (statement teardown released it). A released cursor's pages may
// already hold other rows, so every use must fail loudly.
func (c *Cursor) checkOpen() error {
	if c.released {
		return fmt.Errorf("btree: cursor used after close")
	}
	return nil
}

// SeekToRowID positions the cursor at the entry with the given rowid (table
// b-trees only). Returns true if found. The descent maintains the cursor
// path stack (btree.c sqlite3BtreeTableMoveto keeps the cursor valid), so
// Next()/Prev() continue from the sought position instead of the stale
// leftmost-descent path — without it, iteration after a seek into a
// non-leftmost leaf replays rows from earlier leaves.
func (c *Cursor) SeekToRowID(rowID int64) (bool, error) {
	if err := c.checkOpen(); err != nil {
		return false, err
	}
	c.clearSavedSeek()
	c.path = c.path[:0]
	return c.seekTableLeafWithPath(c.tx.rootPage, rowID)
}

// clearSavedSeek drops any pending saved-position state. An explicit seek
// supersedes a cross-write position save (saveAllCursors →
// cursorRequireSeek): without this reset, a re-seek to a NEW key followed
// by a read restored the STALE saved key (restoreCursorPosition jumped back
// to savedKey/savedRowID, skipNext biased the next step). The seek itself
// establishes a fresh position from the root, so the pending save is void.
func (c *Cursor) clearSavedSeek() {
	c.savedRowID = 0
	c.savedKey = nil
	c.skipNext = 0
	if c.state == cursorRequireSeek {
		c.state = cursorValid
	}
}

// AtEnd reports whether the cursor has run off the end of the b-tree (a
// seek to a rowid beyond every key, or a Next that passed the last entry).
// Callers use it to distinguish a clean EOF from an I/O error after a
// failed read.
func (c *Cursor) AtEnd() bool {
	return c.endOfBTree
}

func (c *Cursor) seekInLeafTable(pg *pager.Page, page *storage.BTreePage, rowID int64) (bool, error) {
	// Binary search on row IDs; leaf table cells store rowID after payload
	// length. The probe loop addresses the cell pointer array directly
	// (storage.CellPointer re-derived the content offset per probe) and
	// takes a 1-byte fast path for the payload-length varint. Corruption
	// reports are unchanged.
	lo, hi := 0, int(page.CellCount)-1
	base := contentOffset(pg.PageNum) + 8
	mask := uint16(c.tx.pageSize - 1)
	data := pg.Data
	for lo <= hi {
		mid := (lo + hi) / 2
		p := base + mid*2
		if p > len(data) {
			return false, fmt.Errorf("database disk image is malformed")
		}
		cellOff := int(binary.BigEndian.Uint16(data[p:p+2]) & mask)
		if cellOff < 0 || cellOff >= len(data) {
			return false, fmt.Errorf("database disk image is malformed")
		}
		// Skip payload length varint
		if data[cellOff] < 0x80 {
			cellOff++
		} else {
			_, n := util.GetVarint(data[cellOff:])
			cellOff += n
			if cellOff >= len(data) {
				// A crafted cell whose payload-length varint runs off the
				// page tail must error, not slice past the buffer.
				return false, fmt.Errorf("database disk image is malformed")
			}
		}
		// Read rowID
		midRowID, _ := util.GetVarint(data[cellOff:])
		switch {
		case int64(midRowID) < rowID:
			lo = mid + 1
		case int64(midRowID) > rowID:
			hi = mid - 1
		default:
			c.pageNum = pg.PageNum
			c.cellIdx = mid
			c.onInteriorCell = false
			c.endOfBTree = false
			return true, nil
		}
	}

	// Not found, position at insertion point
	c.pageNum = pg.PageNum
	c.cellIdx = lo
	c.onInteriorCell = false
	c.endOfBTree = lo > int(page.CellCount)-1
	return false, nil
}

// SeekToKey positions the cursor at the entry with the given key (index
// b-trees only). Returns true if found.
func (c *Cursor) SeekToKey(key []byte) (bool, error) {
	if err := c.checkOpen(); err != nil {
		return false, err
	}
	c.clearSavedSeek()
	return c.seekKeyInPage(c.tx.rootPage, key)
}

func (c *Cursor) seekKeyInPage(pageNum uint32, key []byte) (bool, error) {
	pg, err := c.tx.pager.ReadPage(pageNum)
	if err != nil {
		return false, err
	}
	page, err := pg.ParsedBTree(int(c.tx.pageSize), contentOffset(pg.PageNum))
	if err != nil {
		return false, err
	}

	switch page.PageType {
	case storage.PageTypeLeafIndex:
		return c.seekInLeafIndex(pg, page, key)
	case storage.PageTypeInteriorIndex:
		return c.seekInInteriorIndex(pg, page, key)
	default:
		return false, fmt.Errorf("btree: unexpected page type 0x%02x for index seek", page.PageType)
	}
}

func (c *Cursor) seekInLeafIndex(pg *pager.Page, page *storage.BTreePage, key []byte) (bool, error) {
	lo, hi := 0, int(page.CellCount)-1
	var sc storage.Cell
	for lo <= hi {
		mid := (lo + hi) / 2
		if err := storage.DecodeCellInto(pg.Data, int(storage.CellPointer(pg.Data, contentOffset(pg.PageNum), mid, int(c.tx.pageSize))), storage.CellIndexLeaf, int(c.tx.usableSize), &sc); err != nil {
			return false, err
		}
		cmp := c.tx.compareKey(sc.Payload, key)
		switch {
		case cmp < 0:
			lo = mid + 1
		case cmp > 0:
			hi = mid - 1
		default:
			c.pageNum = pg.PageNum
			c.cellIdx = mid
			c.onInteriorCell = false
			c.endOfBTree = false
			return true, nil
		}
	}
	c.pageNum = pg.PageNum
	c.cellIdx = lo
	c.onInteriorCell = false
	c.endOfBTree = lo > int(page.CellCount)-1
	return false, nil
}

// seekInInteriorIndex routes a key probe through an interior index page.
// Divider convention (sqlite's balance_nonroot, plan/R13_L7_INDEX_INTERIOR.md
// §0.1): the left subtree of divider D holds keys < D, D's right subtree holds
// keys > D, and D ITSELF is an entry — the split MOVED the right sibling's
// first cell up into the parent instead of copying it, so a key equal to a
// divider is found here, on the interior page, not in a leaf.
func (c *Cursor) seekInInteriorIndex(pg *pager.Page, page *storage.BTreePage, key []byte) (bool, error) {
	lo, hi := 0, int(page.CellCount)-1
	childPage := page.RightmostPtr

	var sc storage.Cell
	for lo <= hi {
		mid := (lo + hi) / 2
		cellOff := int(storage.CellPointer(pg.Data, contentOffset(pg.PageNum)+cellPtrOffset(page.PageType)-8, mid, int(c.tx.pageSize)))
		if err := storage.DecodeCellInto(pg.Data, cellOff, storage.CellIndexInterior, int(c.tx.usableSize), &sc); err != nil {
			return false, err
		}
		// Reassemble spilled dividers before comparing.
		full, oerr := c.tx.readOverflow(&sc)
		if oerr != nil {
			return false, oerr
		}
		switch cmp := c.tx.compareKey(full.Payload, key); {
		case cmp < 0:
			lo = mid + 1
		case cmp > 0:
			childPage = sc.LeftPtr
			hi = mid - 1
		default:
			// The divider IS the entry: park the cursor on the interior
			// cell (ReadCell decodes CellIndexInterior and reassembles the
			// payload chain, and Next() continues in-order from here).
			c.pageNum = pg.PageNum
			c.cellIdx = mid
			c.onInteriorCell = true
			c.endOfBTree = false
			c.clearPageCache()
			return true, nil
		}
	}
	return c.seekKeyInPage(childPage, key)
}

// Next moves the cursor to the next entry. Returns false at end.
func (c *Cursor) Next() (bool, error) {
	// A nested statement's write saved the position: re-seek first
	// (btree.c btreeNext's restoreCursorPosition / CURSOR_SKIPNEXT path).
	if err := c.restoreIfNeeded(); err != nil {
		return false, err
	}
	if c.endOfBTree {
		return false, nil
	}
	if c.skipNext > 0 {
		// The saved row is gone; the cursor already sits on the next-larger
		// entry and THAT entry is the Next result — do not step past it.
		c.skipNext = 0
		return true, nil
	}

	// An interior index cell is a real entry: in-order, the entries that
	// follow it live in the next child's subtree (sqlite's btreeNext leaves
	// the cell and moves into apPage[iPage]->apCell[ix+1]'s left child).
	if c.onInteriorCell {
		return c.stepIntoChildAfterInterior()
	}

	if err := c.cachePage(); err != nil {
		return false, err
	}
	page := c.currentPage

	c.cellIdx++
	if c.cellIdx < int(page.CellCount) {
		return true, nil
	}

	// Reached end of current leaf — move to next child of interior root.
	c.clearPageCache()
	c.navigateToNextChild()
	return !c.endOfBTree, nil
}

// Prev moves the cursor to the previous entry.
func (c *Cursor) Prev() (bool, error) {
	if err := c.restoreIfNeeded(); err != nil {
		return false, err
	}
	if c.skipNext < 0 {
		c.skipNext = 0
		return c.cellIdx >= 0, nil
	}
	if c.cellIdx > 0 {
		c.cellIdx--
		return true, nil
	}
	return false, nil
}

// ReadCell reads the cell at the current cursor position.
func (c *Cursor) ReadCell() (*storage.Cell, error) {
	if err := c.restoreIfNeeded(); err != nil {
		return nil, err
	}
	if c.endOfBTree {
		return nil, fmt.Errorf("btree: cursor at end")
	}

	if err := c.cachePage(); err != nil {
		return nil, err
	}

	// A leaf page may be empty (all its cells deleted). Skip forward past
	// empty leaves so a scan does not stop early.
	if err := c.skipEmptyLeaves(); err != nil {
		return nil, err
	}
	pg := c.currentPg
	page := c.currentPage

	if c.cellIdx < 0 || c.cellIdx >= int(page.CellCount) {
		return nil, fmt.Errorf("btree: cell index %d out of range (count %d)", c.cellIdx, page.CellCount)
	}

	cellType, terr := btreeCellType(page.PageType)
	if terr != nil {
		return nil, terr
	}

	// The cell-pointer array sits after the 8-byte leaf header; an interior
	// page prefixes it with its 4-byte rightmost-child pointer (CellPointer
	// adds 8 to its base argument, so interior pages pass coff+4).
	ptrBase := contentOffset(pg.PageNum)
	if pageIsInterior(page.PageType) {
		ptrBase += 4
	}
	cellOff := int(storage.CellPointer(pg.Data, ptrBase, c.cellIdx, int(c.tx.pageSize)))

	cell, err := storage.DecodeCell(pg.Data, cellOff, cellType, int(c.tx.usableSize))
	if err != nil {
		return nil, err
	}
	return c.tx.readOverflow(cell)
}

// ReadCellData reads the current cell's payload data and rowID for table leaf
// cells without allocating a Cell struct. This is the fast path for table scans.
// For non-table-leaf pages, it falls back to ReadCell.
func (c *Cursor) ReadCellData() (payload []byte, rowID int64, err error) {
	// Re-seek past a nested statement's saved position (restoreCursorPosition
	// precedes every cursor use in btree.c).
	if err := c.restoreIfNeeded(); err != nil {
		return nil, 0, err
	}
	if c.endOfBTree {
		return nil, 0, fmt.Errorf("btree: cursor at end")
	}

	if err := c.cachePage(); err != nil {
		return nil, 0, err
	}

	// Skip forward past empty leaf pages.
	if err := c.skipEmptyLeaves(); err != nil {
		return nil, 0, err
	}
	page := c.currentPage

	if c.cellIdx < 0 || c.cellIdx >= int(page.CellCount) {
		return nil, 0, fmt.Errorf("btree: cell index %d out of range (count %d)", c.cellIdx, page.CellCount)
	}

	if page.PageType != storage.PageTypeLeafTable {
		// Fall back to full cell decode for other page types
		return c.readCellFallback()
	}
	return c.readTableLeafCellData()
}

// readCellDataOverflow follows a table-leaf cell's overflow chain and
// returns the reassembled payload.
func (c *Cursor) readCellDataOverflow(pg *pager.Page, pos, plen int, rowID int64, payload []byte) ([]byte, error) {
	if pos+4 > len(pg.Data) {
		return nil, fmt.Errorf("database disk image is malformed")
	}
	cell := &storage.Cell{
		Type:       storage.CellTableLeaf,
		RowID:      rowID,
		Payload:    payload,
		PayloadLen: plen,
		Overflow:   binary.BigEndian.Uint32(pg.Data[pos : pos+4]),
	}
	full, err := c.tx.readOverflow(cell)
	if err != nil {
		return nil, err
	}
	return full.Payload, nil
}

// readCellFallback decodes the current cell through the full ReadCell path
// (ReadCellData's fallback for non-table-leaf pages).
func (c *Cursor) readCellFallback() ([]byte, int64, error) {
	cell, err := c.ReadCell()
	if err != nil {
		return nil, 0, err
	}
	return cell.Payload, cell.RowID, nil
}

// btreeCellType maps a b-tree page type byte to the cell kind its cells use.
func btreeCellType(pageType byte) (storage.CellType, error) {
	switch pageType {
	case storage.PageTypeLeafTable:
		return storage.CellTableLeaf, nil
	case storage.PageTypeLeafIndex:
		return storage.CellIndexLeaf, nil
	case storage.PageTypeInteriorTable:
		return storage.CellTableInterior, nil
	case storage.PageTypeInteriorIndex:
		return storage.CellIndexInterior, nil
	default:
		return 0, fmt.Errorf("btree: unknown page type 0x%02x", pageType)
	}
}

// leafHasRoom reports whether a leaf page can plausibly hold the given cell
// data: either the gap between the cell-pointer array and the content area
// fits cell+pointer directly, or the page carries freeblocks/fragments whose
// fold-in (allocateSpaceOnPage's freeblock search then defragment) might
// make room. Only writeLeafCell's definitive allocateSpaceOnPage answer
// counts; a false here skips straight to the split path.
func leafHasRoom(pg *pager.Page, page *storage.BTreePage, cellData []byte, coff int, usableSize uint32) bool {
	gap := coff + storage.CellPointerOffset + 2*int(page.CellCount)
	top := int(page.CellContent)
	if top == 0 {
		// Fresh page: the first cell ends at the usable end (matches
		// writeLeafCell; btree.c packs cells from usableSize).
		top = int(usableSize)
	}
	if gap+2+len(cellData) <= top {
		return true
	}
	return page.FirstFree != 0 || page.FragFree != 0
}

// DeleteCell removes a cell from the b-tree by its index position. The cell
// must live on the root page (this entry point predates the cursor-based
// delete paths); deletion goes through deleteCellOnPage so the removed
// cell's overflow chain is freed (btree.c dropCell → clearCell) and the
// surviving cells are compacted with exact free-space accounting
// (defragmentPage parity).
func (t *BTree) DeleteCell(cellIdx int) error {
	t.saveAllCursors()         // btree.c saveAllCursors on the dropCell path
	t.invalidateAppendCursor() // a delete may remove the maximum key
	pg, err := t.pager.ReadPage(t.rootPage)
	if err != nil {
		return err
	}
	coff := contentOffset(pg.PageNum)
	page, err := storage.ParsePage(pg.Data, int(t.pageSize), coff)
	if err != nil {
		return err
	}

	if page.PageType != storage.PageTypeLeafTable && page.PageType != storage.PageTypeLeafIndex {
		return fmt.Errorf("btree: delete only supported on leaf pages")
	}

	return t.deleteCellOnPage(pg, page, cellIdx)
}

// DeleteCellsWhere deletes all cells matching a predicate.
// fn returns true for cells that should be deleted.
