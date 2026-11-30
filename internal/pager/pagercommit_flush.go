// Package pager — commit-phase-one helpers for the legacy direct-flush path.
//
// These helpers split the linear journal/quota/write/finalize sequence in
// flushFilePagesLocked into individually testable phases without changing the
// order of operations or the rollback behaviour. Callers hold p.mu.
package pager

import "github.com/pijalu/frigolite/internal/quota"

// flushEmptyDirtyJournalLocked re-finalises a PERSIST journal when COMMIT has
// no dirty pages. TRUNCATE and DELETE need no work here: TRUNCATE already
// finalised at the previous COMMIT and DELETE unlinked its journal.
func (p *Pager) flushEmptyDirtyJournalLocked(superJournal string) error {
	if p.journalFile != nil && p.journalMode == "persist" && p.journalEpochLive {
		return p.finalizeRollbackJournalLockedMulti(superJournal != "")
	}
	return nil
}

// checkFlushPageGrowthLocked performs the single pre-write file-growth quota
// check for a whole dirty-page flush. A refusal rolls the transaction back so
// no journal fd is left around with a half-written database.
func (p *Pager) checkFlushPageGrowthLocked(order []uint32) error {
	maxEnd := cacheFlushMaxEnd(order, p.pageSize)
	if maxEnd <= p.fileSize {
		return nil
	}
	if err := quota.CheckDBFileGrowth(p.path, maxEnd); err != nil {
		_ = p.rollbackFromJournalLocked()
		return err
	}
	return nil
}

// flushDirtyPageListLocked writes every page in the flush order and reports
// whether page 1 was among them. A failed write rolls the transaction back by
// replaying the journal's before-images.
func (p *Pager) flushDirtyPageListLocked(order []uint32) (bool, error) {
	flushedPage1 := false
	for _, pageNum := range order {
		if pageNum == 1 {
			flushedPage1 = true
		}
		if err := p.flushPage(pageNum); err != nil {
			_ = p.rollbackFromJournalLocked()
			return false, err
		}
	}
	return flushedPage1, nil
}

// finishCommitJournalLocked finalises the rollback journal at the end of a
// COMMIT. Without a super-journal this unlinks/truncates it immediately; with
// one the journal stays alive and gets the trailing pointer block that makes
// its playback conditional on the super-journal's existence.
func (p *Pager) finishCommitJournalLocked(superJournal string) error {
	if superJournal == "" {
		return p.finalizeRollbackJournalLockedMulti(false)
	}
	if p.journalFile != nil {
		return p.AppendSuperJournalPointer(journalPath(p.path), superJournal)
	}
	return nil
}
