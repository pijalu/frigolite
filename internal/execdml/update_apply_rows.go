package execdml

import (
	"fmt"

	"github.com/pijalu/frigolite/internal/btree"
	"github.com/pijalu/frigolite/internal/schema"
	"github.com/pijalu/frigolite/internal/sql"
	"github.com/pijalu/frigolite/internal/storage"
)

// wrOldKeysValid reports whether every snapshot PRIMARY KEY projection has a
// value in every slot. A null PK cannot address a WITHOUT ROWID cell.
func wrOldKeysValid(keys [][]interface{}) bool {
	for _, key := range keys {
		for _, value := range key {
			if value == nil {
				return false
			}
		}
	}
	return true
}

// wrOldRowTargets finds the current index cells holding the snapshot OLD
// PRIMARY KEYs of a WITHOUT ROWID UPDATE. Exact encoded records cannot be
// reused: ALTER TABLE ADD COLUMN is metadata-only, so a row written before the
// ALTER has fewer fields than the current schema. Matching by PK projection
// follows SQLite's index-btree delete path and stays correct for such rows.
func wrOldRowTargets(tree *btree.BTree, keys [][]interface{}, order []int, pkIdx []int, colDefs []sql.ColumnDef) ([][]byte, error) {
	if !wrOldKeysValid(keys) {
		return nil, fmt.Errorf("WITHOUT ROWID UPDATE has a null PRIMARY KEY")
	}
	cursor, err := tree.OpenCursor()
	if err != nil {
		return nil, err
	}
	defer cursor.Close()
	var targets [][]byte
	for {
		cell, readErr := cursor.ReadCell()
		if readErr != nil || cell == nil {
			break
		}
		if WRCellMatchesPKKeys(cell, keys, order, pkIdx, colDefs) {
			targets = append(targets, append([]byte(nil), cell.Payload...))
		}
		ok, nextErr := cursor.Next()
		if nextErr != nil || !ok {
			break
		}
	}
	return targets, nil
}

// rowidsToUpdate builds the set of rowids the changes rewrite.
func rowidsToUpdate(changes []updateChange) map[int64]bool {
	toUpdate := make(map[int64]bool, len(changes))
	for _, c := range changes {
		toUpdate[c.rowID] = true
	}
	return toUpdate
}

// deleteUpdatedTableRows removes the rows applyUpdateChanges Step 0 could not
// rewrite in place. rowid-addressed rows go through a positioned
// DeleteCellByRowID per row — btree.c's single-row delete path: one
// root-to-leaf seek, one single-cell repack, one hinted rebalance — which is
// O(rows x log n) instead of DeleteCellsWhere's O(rows x pages). The
// O(rows x log n) form matters most here because Step 2 re-inserts every
// deleted row immediately after, so an UPDATE that changes a cell's size
// still costs one seek and one page ripple per row rather than a full-table
// rewrite (measured on a 50k-row indexed table: 3,583 us/op -> ~1.8 us/op).
//
// WITHOUT ROWID tables are not rowid-addressable (every row's cell.RowID is a
// synthetic 0), so they match the OLD PRIMARY KEY cells instead.
//
// A physical duplicate rowid (corrupt or legacy file) may span more than one
// leaf, so the positioned deletes can miss a copy. When what they removed
// disagrees with the number of rows the changes named, finish with the same
// generic sweep — anomalous files only, so the fast path stays sweep-free.
func (e *DMLExecutor) deleteUpdatedTableRows(tree *btree.BTree, toUpdate, inPlace map[int64]bool, changes []updateChange, wrEntry *schema.Entry, wrOldKeys [][]interface{}) *Result {
	if wrEntry != nil {
		return e.deleteUpdatedWRTableRows(tree, wrEntry, changes, wrOldKeys)
	}
	return e.deleteUpdatedRowidRows(tree, toUpdate, inPlace, changes)
}

// deleteUpdatedWRTableRows deletes one WITHOUT ROWID row per snapshot OLD PK,
// using the current PK-first cell payloads as DeleteIndexEntries targets.
func (e *DMLExecutor) deleteUpdatedWRTableRows(tree *btree.BTree, wrEntry *schema.Entry, changes []updateChange, keys [][]interface{}) *Result {
	colDefs := e.ctx.ParseColumnDefs(wrEntry.Name, wrEntry.SQL)
	order := WithoutRowidStorageOrder(wrEntry.SQL, colDefs)
	pkIdx := WRPKIndices(wrEntry.SQL, colDefs)
	if len(order) != len(colDefs) || len(pkIdx) == 0 {
		return &Result{Error: fmt.Errorf("without rowid layout undecodable for %s", wrEntry.Name)}
	}
	targets, err := wrOldRowTargets(tree, keys, order, pkIdx, colDefs)
	if err != nil {
		return &Result{Error: err}
	}
	deleted, err := tree.DeleteIndexEntries(targets)
	if err != nil {
		return &Result{Error: err}
	}
	if deleted != len(targets) {
		return &Result{Error: fmt.Errorf("exec: WITHOUT ROWID UPDATE deleted %d old rows, expected %d", deleted, len(changes))}
	}
	return nil
}

// deleteUpdatedRowidRows deletes rowid-table rows by positioned seek, with a
// generic sweep fallback for physical duplicate rowids.
func (e *DMLExecutor) deleteUpdatedRowidRows(tree *btree.BTree, toUpdate, inPlace map[int64]bool, changes []updateChange) *Result {
	var deleted int64
	for i := range changes {
		rowID := changes[i].rowID
		if inPlace[rowID] {
			continue
		}
		n, err := tree.DeleteCellByRowID(rowID)
		if err != nil {
			return &Result{Error: err}
		}
		deleted += n
	}
	if want := int64(len(toUpdate) - len(inPlace)); deleted != want {
		if _, err := tree.DeleteCellsWhere(func(cell *storage.Cell) bool {
			return toUpdate[cell.RowID] && !inPlace[cell.RowID]
		}); err != nil {
			return &Result{Error: err}
		}
	}
	return nil
}
