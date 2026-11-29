package execdml

import (
	"fmt"

	"github.com/pijalu/frigolite/internal/btree"
	"github.com/pijalu/frigolite/internal/sql"
	"github.com/pijalu/frigolite/internal/storage"
)

// dmlCorruptError is the write-path corruption verdict (where-25.x):
// a UNIQUE index entry whose table row is missing reports SQLITE_CORRUPT —
// "database disk image is malformed" for a rowid table, "corrupt database"
// for a WITHOUT ROWID table (oracle 3.54, where-25.1/25.2 vs 25.5; the two
// texts come from C's distinct raise paths).
func dmlCorruptError(withoutRowid bool) error {
	if withoutRowid {
		return fmt.Errorf("corrupt database")
	}
	return fmt.Errorf("database disk image is malformed")
}

// indexConflictEntry probes a UNIQUE index's own b-tree for the key
// (sqlite3BtreeIndexMoveto under the index's KeyInfo — the same comparator
// the insert side ordered the tree with) and, on an equal entry, returns the
// entry's row locator. For a rowid table that locator is the record's
// trailing rowid (writeIndexCell's [key..., rowid] format); for a WITHOUT
// ROWID table the record's trailing fields are C's PRIMARY KEY tail (S33 —
// [key..., PK...], no int64 check: that is the rowid tail's rule) and
// recValues carries the entry's full stored record for the tail recheck. C
// resolves the conflict AT the index cursor (OP_Found); the table fetch that
// follows is the recheck whose missing row raises SQLITE_CORRUPT (vdbe
// FinishSeek / OP_NotExists p2==0).
//
// A key with any nil component never conflicts (SQL UNIQUE: NULL compares
// unequal to everything, so OP_Found cannot match one).
//
// ok=false with errFallback=false is a definitive "no equal entry" (the
// previous fast-negative verdict); errFallback=true means the probe was
// unavailable and the caller keeps its scan-based verdict.
func (e *DMLExecutor) indexConflictEntry(tableName, indexName string, colDefs []sql.ColumnDef, key []interface{}, withoutRowid bool) (entryRowID int64, recValues []interface{}, ok bool, errFallback bool) {
	if len(key) == 0 {
		return 0, nil, false, true
	}
	for _, v := range key {
		if v == nil {
			return 0, nil, false, false
		}
	}
	def := e.tableIndexDef(tableName, indexName)
	if def == nil || def.RootPage == 0 {
		return 0, nil, false, true
	}
	values, found, errFallback := e.seekIndexConflictValues(def, colDefs, key)
	if !found {
		return 0, nil, false, errFallback
	}
	return indexConflictValues(values, len(key), withoutRowid)
}

// tableIndexDef finds an index by name among the table's indexes. The
// returned def is a copy, matching the caller's original local snapshot.
func (e *DMLExecutor) tableIndexDef(tableName, indexName string) *indexDef {
	for _, cand := range e.allTableIndexes(tableName) {
		if cand.Name == indexName {
			c := cand
			return &c
		}
	}
	return nil
}

// seekIndexConflictValues seeks the index key and returns the matching
// record's values. found reports an equal entry; errFallback marks an
// unresolvable index or decode anomaly.
func (e *DMLExecutor) seekIndexConflictValues(def *indexDef, colDefs []sql.ColumnDef, key []interface{}) ([]interface{}, bool, bool) {
	ki := e.ikiKeyInfo(*def, colDefs, e.collationLookup())
	if ki == nil {
		return nil, false, true
	}
	tree := btree.NewBTree(def.Ctx.Pager, def.RootPage, false)
	defer tree.Close()
	e.ikiOrder(tree, *def, colDefs, e.collationLookup())
	cursor, err := tree.OpenCursorAtRoot()
	if err != nil {
		return nil, false, true
	}
	found, err := cursor.SeekIndexKey(btree.NewUnpackedIndexKey(ki, key))
	if err != nil {
		return nil, false, true
	}
	if !found {
		return nil, false, false
	}
	cell, err := cursor.ReadCell()
	if err != nil || cell == nil {
		return nil, false, true
	}
	rec, err := storage.DecodeRecord(cell.Payload)
	if err != nil || rec == nil || len(rec.Values) == 0 {
		return nil, false, true
	}
	return rec.Values, true, false
}

// indexConflictValues extracts the rowid or WITHOUT ROWID tail from an index
// entry. A too-short tail or a non-integer rowid is an unresolvable entry.
func indexConflictValues(values []interface{}, keyLen int, withoutRowid bool) (int64, []interface{}, bool, bool) {
	if withoutRowid {
		// The tail must hold at least one field beyond the key (a record no
		// longer than the key cannot be a [key..., PK...] entry of this
		// index — an unresolvable entry keeps the scan verdict).
		if len(values) <= keyLen {
			return 0, nil, false, true
		}
		return 0, values, true, false
	}
	rid, isInt := values[len(values)-1].(int64)
	if !isInt {
		return 0, nil, false, true
	}
	return rid, nil, true, false
}
