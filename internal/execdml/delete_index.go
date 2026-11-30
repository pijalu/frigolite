package execdml

import (
	"github.com/pijalu/frigolite/internal/btree"
	"github.com/pijalu/frigolite/internal/schema"
	"github.com/pijalu/frigolite/internal/sql"
	"github.com/pijalu/frigolite/internal/storage"
	"github.com/pijalu/frigolite/internal/util"
)

// maintainIndexesOnDelete removes every deleted row's entries from all
// indexes on the table — the delete-side mirror of maintainIndexesOnInsert.
// Without this, stale index entries (and their overflow-page chains) survive
// DELETE/REPLACE: scans still LOOK correct because index hits are rowid-joined
// against the table, but auto-vacuum cannot reclaim the pinned overflow
// pages and integrity_check flags the freed-page references. Partial-index
// predicates and expression keys are evaluated in a pure context, matching
// the insert-side semantics (OP_PureFunc).
func (e *DMLExecutor) maintainIndexesOnDelete(tableEntry *schema.Entry, colDefs []sql.ColumnDef, deletedRows []*dmlRow) error {
	defs := e.allTableIndexes(tableEntry.Name)
	if len(defs) == 0 {
		return nil
	}
	colIndex := e.columnIndexFor(colDefs)
	for _, row := range deletedRows {
		// The deleted row's stored values (decoded from the table cell)
		// reproduce the exact index payload that maintainIndexesOnInsert
		// wrote for this rowid. The name-keyed map is materialized lazily —
		// only indexed tables pay for it — for the partial-index predicate
		// and expression-key consumers.
		rowMap := row.rowMap(e)
		if err := e.deleteRowFromIndexes(defs, colDefs, colIndex, rowMap, row.values, row.rowID, tableEntry.SQL); err != nil {
			return err
		}
	}
	return nil
}

// maintainIndexesOnDeleteRowMaps is maintainIndexesOnDelete for callers that
// already hold name-keyed row maps (the REPLACE conflict path, whose
// conflict row was built from its recorded values).
func (e *DMLExecutor) maintainIndexesOnDeleteRowMaps(tableEntry *schema.Entry, colDefs []sql.ColumnDef, deletedRows []RowMap) error {
	defs := e.allTableIndexes(tableEntry.Name)
	if len(defs) == 0 {
		return nil
	}
	colIndex := e.columnIndexFor(colDefs)
	for _, row := range deletedRows {
		rowID, _ := util.UnwrapColumnValue(row["rowid"]).(int64)
		values := e.rowMapColumnValues(row, colDefs)
		if err := e.deleteRowFromIndexes(defs, colDefs, colIndex, row, values, rowID, tableEntry.SQL); err != nil {
			return err
		}
	}
	return nil
}

// deleteRowFromIndexes removes one deleted row's entries from every index it
// participates in (partial-index membership evaluated per index). The
// removed payload is the one the insert side wrote: [key..., rowid] for a
// rowid table, [key..., PK tail...] for a WITHOUT ROWID table (S33 — the
// C payload format; the old row's declared values supply the tail).
func (e *DMLExecutor) deleteRowFromIndexes(defs []indexDef, colDefs []sql.ColumnDef, colIndex map[string]int, row RowMap, values []interface{}, rowID int64, tableSQL string) error {
	withoutRowid := tableIsWithoutRowid(tableSQL)
	for _, def := range defs {
		inIndex, werr := e.indexRowIncluded(def, row)
		if werr != nil {
			return werr
		}
		if !inIndex {
			continue
		}
		indexValues, kerr := e.indexKeyValuesForRow(def, colDefs, colIndex, values, row)
		if kerr != nil {
			return kerr
		}
		if withoutRowid {
			if plan := wrIndexTailPlan(tableSQL, colDefs, def.Cols, colIndex); plan.isResolved() {
				indexValues = append(indexValues, wrIndexTailValues(plan, values)...)
				if err := e.deleteIndexCell(def, colDefs, tableSQL, plan, indexValues); err != nil {
					return err
				}
				continue
			}
		}
		indexValues = append(indexValues, rowID)
		if err := e.deleteIndexCell(def, colDefs, tableSQL, wrTailPlan{}, indexValues); err != nil {
			return err
		}
	}
	return nil
}

// deleteIndexCellsBatch removes the index entries keyed by target identity in
// targets (each value is the full [key..., rowid] or [key..., PK tail...]
// record) with ONE index descent per target — the batch form of
// deleteIndexCell for statements touching many rows (the per-statement
// batched leaf walk survives in DeleteIndexEntries as the fallback for trees
// with no installed comparator). A missing entry is tolerated (no error): the
// index may predate this engine's index maintenance.
func (e *DMLExecutor) deleteIndexCellsBatch(def indexDef, colDefs []sql.ColumnDef, tableSQL string, plan wrTailPlan, targets map[string][]interface{}) error {
	if len(targets) == 0 {
		return nil
	}
	encoded := make([][]byte, 0, len(targets))
	probes := make([][]interface{}, 0, len(targets))
	for _, indexValues := range targets {
		// Mirror deleteIndexCell's storage normalization: the delete payload
		// must byte-match the entry the insert side wrote. The normalized
		// values ride along as the descent's unpacked probe.
		indexStorageValues(indexValues)
		payload, err := storage.EncodeRecord(indexValues)
		if err != nil {
			return err
		}
		encoded = append(encoded, payload)
		probes = append(probes, indexValues)
	}
	idxTree := btree.NewBTree(def.Ctx.Pager, def.RootPage, false)
	defer idxTree.Close() // tree and its cursor are function-local
	// Every target is removed by a VALUE-ordered descent (OP_IdxDelete's
	// sqlite3BtreeMovetoUnpacked), so the tree carries the same
	// collation-aware comparator the insert side ordered it with — extended
	// over the WR PK tail for WITHOUT ROWID tables.
	e.installIndexWriteOrder(idxTree, def, colDefs, tableSQL, plan)
	deleted, err := idxTree.DeleteIndexEntriesUnpacked(encoded, probes)
	if err != nil {
		return err
	}
	if indexRootIsImposter(def) && deleted < len(encoded) {
		tailFields := 1
		if plan.valid() {
			tailFields = len(plan.cols)
		}
		for _, target := range encoded {
			if ok, err := idxTree.DeleteIndexEntryByTail(target, tailFields); err != nil {
				return err
			} else if ok {
				deleted++
			}
		}
	}
	return nil
}

// indexRootIsImposter reports whether the index b-tree is also the root of
// a table — the SQLITE_TESTCTRL_IMPOSTER footprint. Only those deliberately
// distorted trees need the locator-tail delete fallback; ordinary missing
// index entries stay tolerated without touching any other row's entry.
func indexRootIsImposter(def indexDef) bool {
	if def.Ctx == nil || def.Ctx.Schema == nil || def.RootPage == 0 {
		return false
	}
	entries, err := def.Ctx.Schema.GetEntries(schema.TypeTable)
	if err != nil {
		return false
	}
	for _, te := range entries {
		if te.RootPage == def.RootPage {
			return true
		}
	}
	return false
}

// deleteIndexCell removes one index entry (the record of indexValues),
// the delete-side mirror of writeIndexCell. The root page cannot move on
// delete (clearEmptyRootRightmost rewrites the root in place), so no root
// tracking is needed. A missing entry is tolerated (no error): the index
// may predate this engine's index maintenance.
func (e *DMLExecutor) deleteIndexCell(def indexDef, colDefs []sql.ColumnDef, tableSQL string, plan wrTailPlan, indexValues []interface{}) error {
	// Mirror writeIndexCell's storage normalization: the delete payload must
	// byte-match the entry the insert side wrote.
	indexStorageValues(indexValues)
	payload, err := storage.EncodeRecord(indexValues)
	if err != nil {
		return err
	}
	idxTree := btree.NewBTree(def.Ctx.Pager, def.RootPage, false)
	defer idxTree.Close() // tree and its cursor are function-local
	// The delete descends the index by VALUE order (OP_IdxDelete's
	// sqlite3BtreeMovetoUnpacked): install the same collation-aware
	// comparator the insert side ordered the tree with — extended over the
	// WR PK tail for WITHOUT ROWID tables.
	e.installIndexWriteOrder(idxTree, def, colDefs, tableSQL, plan)
	// The descent compares cells against the decoded old-row values in
	// place (OP_IdxDelete's unpacked probe); the packed payload stays the
	// byte-match target. Trees without a usable probe keep the packed seek.
	deleted, err := idxTree.DeleteIndexEntryUnpacked(payload, indexValues)
	if err != nil {
		return err
	}
	if indexRootIsImposter(def) && !deleted {
		tailFields := 1
		if plan.valid() {
			tailFields = len(plan.cols)
		}
		if _, err := idxTree.DeleteIndexEntryByTail(payload, tailFields); err != nil {
			return err
		}
	}
	return nil
}
