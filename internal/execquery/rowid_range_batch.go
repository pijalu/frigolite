package execquery

import (
	"errors"

	"github.com/pijalu/frigolite/internal/btree"
)

// rangeBatchState carries the cross-page state of the range seek's batch
// walk: the first page starts at the seeked cell and any declined cell stops
// the walk before the scan fallback takes over.
type rangeBatchState struct {
	firstPage bool
	decline   bool
}

// startCell returns the first cell to visit on b. Only the seeked cursor's
// first page carries a mid-page start; later pages begin at cell zero.
func (s *rangeBatchState) startCell(b *btree.LeafBatch) int {
	if !s.firstPage {
		return 0
	}
	s.firstPage = false
	return b.StartCell()
}

// batchPage walks one leaf batch. The typed lane owns the whole row step for
// covered aggregate plans; other plans go through the boxed batchCell path.
func (it *rangeSeekRow) batchPage(a *rowidSeekAnalysis, b *btree.LeafBatch, state *rangeBatchState) (bool, error) {
	start := state.startCell(b)
	if it.typed != nil {
		return it.typedBatchPage(a, b, start, state)
	}
	return it.regularBatchPage(a, b, start, state)
}

// typedBatchPage runs the typed lane's tight per-page loop: a covered plan has
// no decode and no WHERE, so processRowTyped is the whole row step.
func (it *rangeSeekRow) typedBatchPage(a *rowidSeekAnalysis, b *btree.LeafBatch, start int, state *rangeBatchState) (bool, error) {
	n := b.CellCount()
	for i := start; i < n; i++ {
		payload, rowID, cellErr := b.Cell(i)
		stop, decline := it.typedBatchCell(a, payload, rowID, cellErr)
		if decline {
			state.decline = true
		}
		if stop {
			return true, nil
		}
	}
	return false, nil
}

// typedBatchCell folds one typed-lane cell's outcome the same way batchCell
// folds the boxed path: resume on a saved cursor, decline on an extraction or
// row-processing anomaly, and stop cleanly at the upper bound.
func (it *rangeSeekRow) typedBatchCell(a *rowidSeekAnalysis, payload []byte, rowID int64, cellErr error) (stop, decline bool) {
	if cellErr != nil {
		if errors.Is(cellErr, btree.ErrScanSaved) {
			return true, false
		}
		return true, true
	}
	if a.hiSet && rowID > a.hi {
		return true, false
	}
	if !it.processRowTyped(payload, rowID) {
		return true, true
	}
	return false, false
}

// regularBatchPage walks the boxed decode path, threading the decline flag
// through batchCell so a failed row stops the batch immediately.
func (it *rangeSeekRow) regularBatchPage(a *rowidSeekAnalysis, b *btree.LeafBatch, start int, state *rangeBatchState) (bool, error) {
	for i := start; i < b.CellCount(); i++ {
		payload, rowID, cellErr := b.Cell(i)
		stop, decline := it.batchCell(a, payload, rowID, cellErr, state.decline)
		state.decline = decline
		if stop {
			return true, nil
		}
	}
	return false, nil
}
