// Package pager — commit path: truncate, flush and journal finalization.
//
// Truncate (pager.c pager_truncate_image parity), FlushWithContext (the
// sqlite3PagerCommitPhaseOne port: journal open, page-list write in
// flushOrderLocked order, journal finalize) and flushPage, the per-page
// writer with quota and header-growth bookkeeping.
package pager

import (
	"encoding/binary"
	"fmt"
	"os"

	"github.com/pijalu/frigolite/internal/quota"
)

// Truncate drops all pages after n, shrinking the in-memory cache and the
// database file to n pages (src/dbpage.c INSERT with NULL data truncates via
// sqlite3PagerTruncateImage).
func (p *Pager) Truncate(n uint32) error {
	return p.truncatePages(n, true, false)
}

// TruncateDeferFile is Truncate for the savepoint-restorable page-write path
// (sqlite_dbpage writes inside a SAVEPOINT): the in-memory image is cut
// immediately but the database FILE is shrunk at COMMIT (pager_truncate_image
// parity), so a savepoint-snapshot restore can re-read the pre-statement page
// images from disk (dbpage-720).
func (p *Pager) TruncateDeferFile(n uint32) error {
	return p.truncatePages(n, true, true)
}

// TruncateNoFreelistAdjust is Truncate for the auto-vacuum/incremental
// vacuum paths (btree.c incrVacuumStep): the freelist count is owned
// exclusively by explicit chain operations — the BTALLOC_EXACT pop
// (TakePageFromFreelist) for a bCommit==0 trailing FREE page, and the
// full-drain zeroing (ZeroFreelistChain) at commit end — never by the
// truncation itself. A bCommit==1 trailing FREE page is truncated away
// WITHOUT being popped: its chain entry becomes intentional garbage
// ("it doesn't matter if it still contains some garbage entries",
// btree.c:4026-4028), so the header count must stay in lockstep with
// the chain length.
func (p *Pager) TruncateNoFreelistAdjust(n uint32) error {
	return p.truncatePages(n, false, false)
}

func (p *Pager) truncatePages(n uint32, adjustFreelistCount, deferFileShrink bool) error {
	if p.readOnly {
		return fmt.Errorf("pager: read-only")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.deferFileShrink = deferFileShrink
	// C-parity (P8.INCRVACUUM phase16): the freelist chain on disk is the
	// only bookkeeping. For the plain Truncate path, chain entries above
	// the truncation point are removed (and the count kept in lockstep) by
	// freelistPagesAboveLocked BEFORE numPages/file shrink — the splice
	// needs to read trunks above n for their next pointers. The
	// auto-vacuum drain path (TruncateNoFreelistAdjust) leaves the chain
	// untouched: bCommit=1 tolerates trailing "garbage entries"
	// (btree.c:4022-4028) and the count stays in lockstep with the chain.
	if adjustFreelistCount {
		p.freelistPagesAboveLocked(n)
	}
	p.journalTruncateTailLocked(n)
	p.truncateCachePagesLocked(n)
	if n < p.numPages {
		p.numPages = n
	}
	if p.file != nil {
		if p.deferFileShrink {
			// Savepoint-restorable page writes (sqlite_dbpage inside a
			// SAVEPOINT): defer the physical shrink to COMMIT —
			// pager_truncate_image parity. The eager shrink destroyed the
			// pre-statement page images above the truncation point, so a
			// savepoint-snapshot restore (SAVEPOINT / dbpage INSERT NULL /
			// ROLLBACK TO) re-read zeroed pages from disk and
			// integrity_check reported "database disk image is malformed"
			// (dbpage-720).
			p.pendingFileTruncate = true
		} else {
			// Eager shrink for the auto-vacuum drain path
			// (TruncateNoFreelistAdjust, P8.INCRVACUUM phase16 design):
			// its commit machinery depends on the on-disk image following
			// the truncation immediately.
			if err := p.shrinkDatabaseFileLocked(n); err != nil {
				return err
			}
		}
	}
	// Adjust the on-disk freelist count for the truncated free pages.
	// Skipped for the auto-vacuum drain (adjustFreelistCount=false): the
	// chain still lists the truncated pages by design (bCommit=1 garbage
	// entries), so the count must stay in lockstep with the chain.
	// P8.INCRVACUUM.phase16 (C-parity): the freelist-count adjustment for
	// truncated chain entries lives entirely in freelistPagesAboveLocked
	// (called above, plain-Truncate path only). SQLite's pager truncate
	// does no freelist-chain surgery of its own (pager.c
	// pager_truncate_image only shrinks the file); the btree layer
	// maintains the chain exclusively via allocateBtreePage (pop) and
	// freePage2 (push) — src/btree.c:4022-4032 leaves a trailing FREE
	// page untouched at commit ("the free-list will be truncated to zero
	// after this function returns, so it doesn't matter if it still
	// contains some garbage entries"), and autoVacuumCommit zeroes
	// header.trunk/header.count when the drain completes
	// (src/btree.c:4249-4252, mirrored by ZeroFreelistChain).
	// Update the in-header database size (offset 28) so the next
	// HeaderBeyondFile check (src/btree.c lockBtree) reports the new
	// file page count instead of the pre-truncate size. SQLite sets
	// this every time the file shrinks, otherwise the in-header count
	// would exceed the file's actual page count and every subsequent
	// statement would fail with "database disk image is malformed".
	p.truncateHeaderCountsLocked(n)
	if p.file != nil {
		if err := p.flushTruncateHeaderLocked(n); err != nil {
			return err
		}
	}
	// P8.INCRVACUUM.T5: the pruneFreelistChain walk is GONE. SQLite's
	// truncate does no freelist-chain surgery (pager.c
	// pager_truncate_image only shrinks the file); the engine's prune
	// followed the chain into pages it could not verify as trunks and
	// zeroed their content (see the T5 note above). Chain consistency
	// below the truncation point is maintained by the pops
	// (TakePageFromFreelist / AllocatePageLE); above-the-truncation
	// garbage is removed by the autovacuum commit zeroing.
	return nil
}

// journalTruncateTailLocked captures the before-image of every truncated
// tail page while a rollback journal is open, so a ROLLBACK can restore both
// the pages' content and the file length (pager.c syncJournal's nTrunc field
// + pager_rollback playback). The on-disk image is still the before-image
// here — dirty pages flush only at COMMIT — and the journal must be appended
// BEFORE the file shrinks. Caller holds p.mu.
func (p *Pager) journalTruncateTailLocked(n uint32) {
	if p.journalFile == nil || n >= p.numPages {
		return
	}
	for pgno := n + 1; pgno <= p.numPages; pgno++ {
		p.journalPageBeforeLocked(pgno)
	}
}

// truncateCachePagesLocked evicts every cached page above the new page count
// (the cache half of pager.c pager_truncate_image). Caller holds p.mu.
func (p *Pager) truncateCachePagesLocked(n uint32) {
	for pgno := range p.pages {
		if pgno > n {
			delete(p.pages, pgno)
			delete(p.dirty, pgno)
		}
	}
}

// shrinkDatabaseFileLocked truncates the database file to n pages and mirrors
// the new size in the cache so FilePageCount() reflects the post-truncate
// size (P8.INCRVACUUM phase 4: integrity_check otherwise sees the
// pre-truncate size and reports "Page N: never used" for pages that no
// longer exist on disk). Caller holds p.mu.
func (p *Pager) shrinkDatabaseFileLocked(n uint32) error {
	newSize := int64(n) * int64(p.pageSize)
	// The VFS's xTruncate result gates the shrink like C's sqlite3OsTruncate
	// (a fixture lockout proc vetoes it, pager1-11.2's filter set).
	if err := p.vfsWriteGate("xTruncate", int(newSize)); err != nil {
		return err
	}
	if err := p.file.Truncate(newSize); err != nil {
		return fmt.Errorf("pager: truncate to %d pages: %w", n, err)
	}
	p.fileSize = newSize
	return nil
}

// truncateHeaderCountsLocked updates the truncate-sensitive header fields:
// the in-header database size (offset 28) and the largest-root meta[3] slot
// (offset 52), then mirrors the header into the cached page 1 so the next
// flush writes the new header bytes (FreePage/Truncate only update p.header;
// the page cache holds a separate copy of pg.Data).
//
// The meta[3] cap: the largest root btree page number is also the
// autovacuum-mode flag (a non-zero value at Open time enables autovacuum).
// An autovacuum truncate may leave the field stale (largest > n if the new
// file size is below the previous largest rootpage); ValidateHeader then
// reports "database disk image is malformed" on the next Open (autovacuum-
// 2.4.7 → 2.5.1, autovacuum-9.x after the DELETE-t4 + autovacuum step). Cap
// to `n` (not 0): capping to n means "the autovacuum-mode flag is still set,
// but the recorded largest rootpage is the current file size". The next Open
// reads autovacuum=on; the actual rootpage map is re-derived from the schema
// btree. (The previous implementation cleared largest=0 here, which silently
// disabled autovacuum for the rest of the connection's life and produced the
// autovacuum-9.x failure pattern where the file stayed at full size after
// DROP TABLE.)
//
// Caller holds p.mu.
func (p *Pager) truncateHeaderCountsLocked(n uint32) {
	if len(p.header) >= 32 {
		binary.BigEndian.PutUint32(p.header[28:32], n)
		p.markDirtyLocked(1)
	}
	if len(p.header) >= 56 {
		largest := binary.BigEndian.Uint32(p.header[52:56])
		if largest > n {
			binary.BigEndian.PutUint32(p.header[52:56], n)
			p.markDirtyLocked(1)
		}
	}
	if p.header != nil {
		if pg, ok := p.pages[1]; ok && pg != nil {
			copy(pg.Data[:HeaderSize], p.header)
		}
	}
}

// flushTruncateHeaderLocked writes the updated header directly to offset 0
// so the on-disk header matches the truncated file size before the next read
// (P8.INCRVACUUM phase 5 fix): the file was just truncated but the on-disk
// header still has the pre-truncate size at offset 28. The next statement's
// execDBFileChecks calls HeaderBeyondFile, which reads the on-disk header
// and compares its nPage against the file's page count. Without this write,
// the file is now N pages but the header says N+1 (or more), and every
// subsequent statement fails with "database disk image is malformed". The
// trunk page's chain pointer (if updated above) is also flushed so the
// freelist walker (checkFreelistCount / isFreelistPage) sees a consistent
// chain; only a trunk that still exists below the truncation point is
// written — a stale header.trunk above n is chain garbage that the
// autovacuum commit zeroing (ZeroFreelistChain) removes, and writing it here
// would persist a reference to a truncated page. The known file stamp is
// refreshed so CheckExternalFile does not mistake our own writes for
// external changes. Caller holds p.mu.
func (p *Pager) flushTruncateHeaderLocked(n uint32) error {
	if len(p.header) < HeaderSize {
		return nil
	}
	if _, err := p.file.WriteAt(p.header[:HeaderSize], 0); err != nil {
		return fmt.Errorf("pager: truncate: write header: %w", err)
	}
	trunk := binary.BigEndian.Uint32(p.header[32:36])
	if trunk > 0 && trunk <= n {
		if pg, ok := p.pages[trunk]; ok && pg != nil {
			off := int64(trunk-1) * int64(p.pageSize)
			if _, err := p.file.WriteAt(pg.Data, off); err != nil {
				return fmt.Errorf("pager: truncate: write trunk page %d: %w", trunk, err)
			}
		}
	}
	vers, size, _ := p.readFileStamp()
	p.knownFileVers = vers
	p.knownFileSize = size
	return nil
}

// CacheFlush writes dirty cached pages without ending the write transaction or clearing dirty accounting.
// Call only at a synchronous Engine/API statement boundary: Engine.Exec releases statement-owned B-tree
// cursors before returning, and cursor traversal retains page numbers rather than pinned Page pointers.
// Rollback-journal before-images were captured by WritePage, so rollback remains possible after writes.
// In WAL mode it appends non-commit frames without publishing the shared header.
func (p *Pager) CacheFlush() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.dirty) == 0 || p.file == nil {
		return nil
	}
	if p.wal != nil {
		return p.cacheFlushWAL()
	}
	if err := p.openRollbackJournalLocked(); err != nil {
		return err
	}
	order := p.flushOrderLocked()
	maxEnd := cacheFlushMaxEnd(order, p.pageSize)
	if maxEnd > p.fileSize {
		if err := quota.CheckDBFileGrowth(p.path, maxEnd); err != nil {
			return err
		}
	}
	flushedPage1, err := p.cacheFlushWritePages(order)
	if err != nil {
		return err
	}
	if maxEnd > p.fileSize {
		p.fileSize = maxEnd
	}
	p.refreshKnownFileStampAfterFlush(flushedPage1)
	p.cacheFlushSyncTail()
	return nil
}

// cacheFlushWAL spills dirty pages as WAL frames under the write lock. The
// write lock may already be held by the enclosing write transaction.
func (p *Pager) cacheFlushWAL() error {
	if !p.wal.writeLock {
		if _, err := p.walBeginWriteLocked(false); err != nil {
			return err
		}
	}
	order := p.flushOrderLocked()
	pages := make([]*Page, 0, len(order))
	for _, pageNum := range order {
		if pg := p.pages[pageNum]; pg != nil {
			pages = append(pages, pg)
		}
	}
	return p.wal.spill(pages)
}

// cacheFlushMaxEnd returns the highest byte offset touched by the flush
// order, used for the pre-write file-growth quota check.
func cacheFlushMaxEnd(order []uint32, pageSize uint32) int64 {
	var maxEnd int64
	for _, pageNum := range order {
		if end := int64(pageNum) * int64(pageSize); end > maxEnd {
			maxEnd = end
		}
	}
	return maxEnd
}

// cacheFlushWritePages writes each dirty page, patches page 1's header from
// the pager header when both carry one, and reports whether page 1 was
// flushed (the stamp refresh keys off that).
func (p *Pager) cacheFlushWritePages(order []uint32) (flushedPage1 bool, err error) {
	for _, pageNum := range order {
		pg := p.pages[pageNum]
		if pg == nil {
			continue
		}
		if pageNum == 1 && len(pg.Data) >= HeaderSize && len(p.header) >= HeaderSize {
			copy(pg.Data[:HeaderSize], p.header)
		}
		off := int64(pageNum-1) * int64(p.pageSize)
		if _, err := p.file.WriteAt(pg.Data, off); err != nil {
			return flushedPage1, fmt.Errorf("pager: cache flush page %d: %w", pageNum, err)
		}
		if pageNum == 1 {
			flushedPage1 = true
		}
	}
	return flushedPage1, nil
}

// cacheFlushSyncTail performs the CommitPhaseOne database sync after dirty
// pages reach the file, unless the synchronous level is OFF. The WALTRACE
// events stay on the same side of the sync as before the extraction.
func (p *Pager) cacheFlushSyncTail() {
	if os.Getenv("FRIGOLITE_WALTRACE") != "" {
		fmt.Fprintf(os.Stderr, "FAULTDBG flush tail jm=%s flags=%d dirty=%d\n", p.journalMode, p.walSyncFlags, len(p.dirty))
	}
	if p.journalMode != "wal" && p.walSyncFlags != walSyncOff {
		fmt.Fprintf(os.Stderr, "FAULTDBG dbsync event on %s\n", p.path)
		p.vfsSync(p.path, 1)
	}
}

// Flush is the public flush entry point. See flushAll for the actual work.
func (p *Pager) Flush() error {
	return p.FlushWithContext("")
}

// FlushWithContext flushes the pager. superJournal is the multi-database
// COMMIT's super-journal name (vdbeaux.c sqlite3VdbeCommit's zSuper): non-empty
// routes this flush through the super-journal path — the journal gains the
// trailing super-journal pointer (pager.c writeSuperJournal) and the journal
// FINALIZE is deferred to CommitPhaseTwo (the commit point is the
// super-journal's deletion, after which the journals are stale and only then
// finalized). An empty superJournal is the single-database commit.
func (p *Pager) FlushWithContext(superJournal string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.flushAllCtx(superJournal)
}

// flushAll is the legacy single-DB flush entry point. New callers should
// use FlushWithContext to pass the multi-DB flag.
func (p *Pager) flushAll() error {
	return p.flushAllCtx("")
}

// flushAllCtx is called under p.mu. superJournal is non-empty when this
// flush is part of a multi-database COMMIT (the "super-journal" path in
// pager.c, which forces PERSIST-mode journals to truncate to 0 instead of
// honouring journal_size_limit).
func (p *Pager) flushAllCtx(superJournal string) error {
	if os.Getenv("FRIGOLITE_WALTRACE") != "" {
		fmt.Fprintf(os.Stderr, "FAULTDBG flushAllCtx path=%s jm=%s wal=%v dirty=%d\n", p.path, p.journalMode, p.wal != nil, len(p.dirty))
	}
	// WAL mode: route the commit through the WAL writer (frames go to the
	// "-wal" file; the main database is updated only by Checkpoint). The
	// legacy direct-flush path below is used for every other journal mode.
	if p.wal != nil {
		_, err := p.wal.commit()
		if err != nil {
			return err
		}
		p.clearDirtySetLocked()
		return nil
	}
	if p.file != nil {
		if err := p.flushFilePagesLocked(superJournal); err != nil {
			return err
		}
	}
	// COMMIT is where a deferred pager_truncate_image shrink reaches the
	// file: cut it to the committed page count (pager.c
	// sqlite3PagerCommitPhaseOne truncates the file to nPage).
	if p.pendingFileTruncate && p.file != nil {
		if err := p.shrinkDatabaseFileLocked(p.numPages); err != nil {
			p.pendingFileTruncate = false
			return err
		}
		p.pendingFileTruncate = false
	}
	// Clear the dirty set in all cases (an in-memory pager has no file to
	// write, but COMMIT/autocommit must still release the "exclusive" lock
	// state that lock_status reports from HasDirtyPages).
	p.clearDirtySetLocked()
	return nil
}

// flushFilePagesLocked is the legacy direct-flush commit phase for a
// file-backed pager (the non-WAL tail of sqlite3PagerCommitPhaseOne): open
// the rollback journal, write every dirty page in flushOrderLocked order,
// finalise the journal, and re-baseline the external-change stamp. When the
// commit has no dirty pages only a PERSIST journal re-finalisation runs (to
// honour journal_size_limit). Caller holds p.mu.
func (p *Pager) flushFilePagesLocked(superJournal string) error {
	if len(p.dirty) == 0 {
		// No dirty pages — nothing to write to the main database, and
		// nothing to record in the journal. The journal file may still
		// be open from a previous flush cycle (PERSIST/TRUNCATE keep
		// the file open across COMMITs). Only PERSIST needs
		// re-finalisation here to honour journal_size_limit; TRUNCATE
		// and DELETE already finalised at COMMIT (DELETE closed +
		// unlinked, TRUNCATE left an open zero-length file that does
		// not need re-truncation).
		if p.journalFile != nil && p.journalMode == "persist" {
			if err := p.finalizeRollbackJournalLockedMulti(superJournal != ""); err != nil {
				return err
			}
		}
		return nil
	}
	// Open the rollback journal (test.db-journal) for this COMMIT. For
	// modes that don't use a file (memory/off/wal) the helper is a
	// no-op. The journal captures the BEFORE image of every dirty
	// page written below, so a ROLLBACK can restore them. (P7.WAL-E
	// rollback journal machinery — see journal.go.)
	if err := p.openRollbackJournalLocked(); err != nil {
		return err
	}
	// Flush page 1 LAST (see flushOrderLocked for the sqlite3PagerCommit
	// PhaseOne ordering rationale). The page writes below extend the file
	// implicitly (pager_write_pagelist parity: C grows the database with
	// the pwrites themselves — no per-page ftruncate), so the quota layer
	// is consulted ONCE for the WHOLE flush up front (sqlite3PagerCommit
	// PhaseOne's single SIZE_HINT before the page-list write; the quota
	// callback must see the total growth, and a refusal must land before
	// any page moved — same rollback-on-failure shape as a mid-loop
	// refusal, minus the partial writes).
	order := p.flushOrderLocked()
	var maxEnd int64
	for _, pageNum := range order {
		if e := int64(pageNum) * int64(p.pageSize); e > maxEnd {
			maxEnd = e
		}
	}
	if maxEnd > p.fileSize {
		if err := quota.CheckDBFileGrowth(p.path, maxEnd); err != nil {
			_ = p.rollbackFromJournalLocked()
			return err
		}
	}
	flushedPage1 := false
	for _, pageNum := range order {
		if pageNum == 1 {
			flushedPage1 = true
		}
		if err := p.flushPage(pageNum); err != nil {
			// pager.c: a failed commit phase-one rolls the
			// transaction back — journal playback restores the
			// before-images of the pages already written and
			// unlinks the journal. Without this, the journal fd
			// lingers open with a half-written main database.
			_ = p.rollbackFromJournalLocked()
			return err
		}
	}
	// C's CommitPhaseOne tail: the database file sync (xSync) after the
	// dirty pages reach the file, when the synchronous level is not OFF
	// (pager.c:6595's sqlite3OsSync(db, syncFlags)) — and BEFORE the journal
	// is finalised: pager_end_transaction deletes the journal after the db
	// sync, so a faultsim snapshot taken at the db-file xSync captures both
	// the committed database and its sidecar (pager1-4.3.1's xSyncCallback
	// save; the fixture VFS's xSync callback observes the sync).
	if p.journalMode != "wal" && p.walSyncFlags != walSyncOff {
		p.vfsSync(p.path, 1)
	}
	// Own writes just hit the file: refresh the external-change baseline
	// (pager.c readDbPage restores Pager.dbFileVers from page 1) so the
	// next per-statement check does not mistake them for external changes.
	// When page 1 was among the flushed pages the stamp is derived from
	// the bytes just written (the header mirror in flushPage guarantees
	// pg1.Data carries the final header) — no Stat+ReadAt pair.
	p.refreshKnownFileStampAfterFlush(flushedPage1)
	// The super-journal path defers the journal FINALIZE to CommitPhaseTwo
	// (exec's commitFlushAllPagers finalizes after the super-journal's
	// deletion — vdbeaux.c: the commit point is the super-journal xDelete,
	// and the per-database journals must still carry their pointers and
	// exist when the fixture's save fires there).
	if superJournal == "" {
		// Finalise the journal after every dirty page is on disk: DELETE
		// unlinks, TRUNCATE zeroes, PERSIST truncates to journal_size_limit,
		// MEMORY/OFF are no-ops (no file was created). This mirrors pager.c
		// pager_end_transaction / sqlite3PagerCommitPhaseOne.
		if err := p.finalizeRollbackJournalLockedMulti(false); err != nil {
			return err
		}
	} else if p.journalFile != nil {
		// pager.c writeSuperJournal: the trailing pointer block makes this
		// journal's playback conditional on the super-journal's existence.
		if err := p.AppendSuperJournalPointer(journalPath(p.path), superJournal); err != nil {
			return err
		}
	}
	return nil
}

// FinalizeJournal is CommitPhaseTwo's journal tail (pager_end_transaction):
// DELETE unlinks, TRUNCATE zeroes, PERSIST truncates. The multi-file commit
// calls it for every participating pager AFTER the super-journal's deletion.
// Caller must NOT hold p.mu.
func (p *Pager) FinalizeJournal() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.finalizeRollbackJournalLockedMulti(true)
}

// growHeaderSizeLocked records a file growth in the in-header database size
// (offset 28), monotonically. flushAll iterates the dirty map in random
// order, so a non-monotonic write lets a lower-numbered page flushed late
// overwrite the size an earlier flush of a higher page already recorded
// (e.g. page 22 after page 24 → header says 22 while the file holds 24
// pages). A stale-SMALL header is legal for lockBtree (only
// nPage > nPageFile is corrupt, btree.c:3401) but it defeats the
// incrcorrupt-2.2 parity check after an external truncate and misleads
// HeaderPageCount readers. Only the commit paths (updateFileChangeCounter /
// Truncate) lower the value.
func (p *Pager) growHeaderSizeLocked(pageNum uint32) {
	if len(p.header) < 32 {
		return
	}
	if cur := binary.BigEndian.Uint32(p.header[28:32]); pageNum <= cur {
		return
	}
	binary.BigEndian.PutUint32(p.header[28:32], pageNum)
	// Mark page 1 dirty BEFORE mirroring the header into its buffer: the
	// statement journal captures the page's before-image at the dirty mark,
	// so the capture must precede the in-place mirror write (a statement
	// rollback of a failed commit must be able to undo this stamp).
	p.markDirtyLocked(1)
	// Mirror the updated header into the cached page 1 so the
	// subsequent flushAll() writes the new header bytes; the page
	// cache holds a separate copy of pg.Data[0:100] from the
	// original Open() read (pager.c pager_write_changecounter
	// likewise mutates page 1's buffer in place at COMMIT).
	if pg1, ok := p.pages[1]; ok && pg1 != nil {
		copy(pg1.Data[:HeaderSize], p.header)
	}
}

// flushPage writes one dirty page to the file, truncating the file first when
// the page extends past the current end (a newly allocated page). The file
// size is cached (p.fileSize) so a page write does not need an Fstat syscall
// per page; the cache is updated whenever the file grows or is truncated.
func (p *Pager) flushPage(pageNum uint32) error {
	pg, ok := p.pages[pageNum]
	if !ok {
		return nil
	}
	off := int64(pageNum-1) * int64(p.pageSize)
	fileEnd := int64(pageNum) * int64(p.pageSize)
	// Page 1 carries the 100-byte database header. p.header is the
	// authoritative in-memory copy (updated by Truncate, FreePage,
	// SetHeader, ...), but several of those writers only touch the cache
	// and mark page 1 dirty without copying the bytes into the cached
	// page buffer (ZeroFreelistChain and updateDBHeaderField do; the
	// Truncate freelist-count/size adjustments did not). Stamping the
	// live header here — right before the write — guarantees the flushed
	// page 1 never carries a stale freelist count or file size
	// (integrity_check parses page 1 from the page cache and compares it
	// against the chain walk; a stale count reports "Freelist: size is 9
	// but should be 5" after an auto-vacuum drain).
	if pageNum == 1 && len(pg.Data) >= HeaderSize && len(p.header) >= HeaderSize {
		copy(pg.Data[:HeaderSize], p.header)
	}
	if os.Getenv("QDBG3") != "" {
		fmt.Fprintf(os.Stderr, "QDBG3 flushPage page=%d fileSize=%d fileEnd=%d numPages=%d\n", pageNum, p.fileSize, fileEnd, p.numPages)
	}
	if p.fileSize < fileEnd {
		// Growth is implicit in the WriteAt below (pager_write_pagelist
		// parity: C extends the database file with the page write itself —
		// pages are written in ascending order, so no gap can precede a
		// page). The quota gate for the WHOLE flush ran once in
		// flushFilePagesLocked (SIZE_HINT parity); here only the size
		// cache and the in-header database size track the growth — the
		// previous per-page file.Truncate was a syscall per newly
		// allocated page at every commit.
		p.fileSize = fileEnd
		// Mirror the new file size in the in-header database size (offset
		// 28). Without this, the on-disk header keeps the pre-extension
		// size even after the file grew, so the next statement's
		// HeaderBeyondFile check (src/btree.c lockBtree) compares a stale
		// header against the new file size and either fails with
		// "database disk image is malformed" (when the version-valid-for
		// check at offset 92 trusts the header) or lets autovacuum walk a
		// freelist chain that no longer matches the file (corrupt2 /
		// autovacuum-2.4.5, -2.5.1, -9.x, -10.1).
		p.growHeaderSizeLocked(pageNum)
	}
	// Record the BEFORE image of this page in the rollback journal — once
	// per transaction (journalBeforeImageLocked's pInJournal parity); the
	// WritePage path already journalled every pre-existing page it dirtied,
	// so this is a no-op unless the page was dirtied without WritePage.
	// The pg.Data we have here is the AFTER image (the in-memory dirty
	// copy); the BEFORE image lives in the on-disk page. We must read it
	// from the file BEFORE we overwrite it. (pager.c pager_write_pagelist:
	// the BEFORE image is whatever is on disk; for a newly-allocated page
	// the BEFORE is zeros, which is also what an OpenFile of a
	// non-existent page would return.)
	if err := p.journalBeforeImageLocked(pageNum); err != nil {
		return err
	}

	// C's sqlite3OsWrite goes through the VFS: a fixture's xWrite result
	// code (testvfs -noshm-free lockout procs, pager1-11.2's
	// `proc lockout {method args} { return SQLITE_IOERR }`) vetoes the write.
	// The hook fires BEFORE the write; a non-OK return is the method result
	// and the page stays unwritten (the commit fails "disk I/O error").
	if err := p.vfsWriteGate("xWrite", len(pg.Data)); err != nil {
		return err
	}
	if _, err := p.file.WriteAt(pg.Data, off); err != nil {
		return fmt.Errorf("pager: write page %d: %w", pageNum, err)
	}
	return nil
}
