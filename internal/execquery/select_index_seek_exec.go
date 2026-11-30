// Package exec implements query execution.
//
// This file holds the execution half of the index-driven single-table scan:
// opening the driving index's b-tree under the KeyInfo its keys were written
// with, positioning the cursor on the loop's seek range, iterating the
// matching entries in stored key order, and joining each entry's trailing
// rowid back to its table row. The planning half lives in
// select_index_seek.go.

package execquery

import (
	"strings"

	"github.com/pijalu/frigolite/internal/btree"
	"github.com/pijalu/frigolite/internal/schema"
	"github.com/pijalu/frigolite/internal/sql"
	"github.com/pijalu/frigolite/internal/storage"
	"github.com/pijalu/frigolite/internal/util"
)

// indexSeekRun is one resolved index seek: the b-tree comparator the index's
// keys were ordered under, the probes derived from the plan, and the
// stored-order start/stop the iteration walks between.
type indexSeekRun struct {
	plan *indexSeekPlan
	ki   *btree.KeyInfo
	// desc is the range column's stored sort order: a DESC key reverses the
	// value-space bounds' meaning in stored order, so the plan's lower bound
	// becomes the stop and its upper bound the start.
	desc        bool
	cols        []string                // the index's key columns (declaration order)
	eqProbe     *btree.UnpackedIndexKey // equality prefix (nil when nEq == 0)
	startProbe  *btree.UnpackedIndexKey // nil = start at the prefix's first entry
	startStrict bool
	stopProbe   *btree.UnpackedIndexKey // nil = no stored-order stop
	stopStrict  bool
	// uniqueScan marks a unique index fully bound by equality: C's plan
	// shape for it has NO Next loop — the single entry is read and the
	// loop exits (whereD-3.4.1's contract: the search count is exactly
	// seek + the row fetch, the terminating Next never runs).
	uniqueScan bool
}

func (e *SelectEngine) selectIndexSeekRows(s *sql.SelectStmt, tableEntry *schema.Entry, dbCtx *DatabaseContext, colDefs []sql.ColumnDef, tree *btree.BTree, feed *simpleAggFeed) (allRows [][]interface{}, allRowMaps []RowMap, handled bool, err error) {
	plan, err := e.selectIndexSeekPlanFor(s, tableEntry, colDefs, dbCtx)
	if err != nil {
		return nil, nil, false, err
	}
	if plan == nil {
		return nil, nil, false, nil
	}
	if plan.empty {
		return [][]interface{}{}, nil, true, nil
	}
	e.markIndexSeekStatsUsed(plan, tableEntry.Name)
	needMaps := e.selectNeedsRowMapsCached(s, tableEntry.Name)
	if !e.indexSeekRunAllowed(s, tableEntry, colDefs, needMaps, plan.index) {
		return nil, nil, false, nil
	}
	run, idxTree, ok := e.openIndexSeekRun(plan, tableEntry, dbCtx, colDefs)
	if !ok {
		return nil, nil, false, nil
	}
	defer idxTree.Close()
	run.uniqueScan = e.indexIsUnique(plan.index) && len(plan.eq) >= len(e.indexColumns(plan.index))
	// The per-row offset sources are scan-local: a nested scan (a correlated
	// subquery inside this row's evaluation) must not leave its rows'
	// offsets behind for the enclosing scan's remaining expressions.
	prevTable, prevTableOK, prevIndex, prevIndexOK := e.ctx.ScanRowOffsets()
	prevIndexCols := e.ctx.ScanIndexColumns()
	defer e.ctx.SetScanRowOffsets(prevTable, prevTableOK, prevIndex, prevIndexOK, prevIndexCols)
	// SQLITE_TEST's sqlite3_search_count: +1 per OP_SeekLT/LE/GE/GT
	// execution (vdbe.c:4973) — unconditional, the seek counts even when it
	// finds nothing. A plan with neither a range start nor an equality
	// prefix starts at the index's first entry (OP_Rewind), which the
	// counter does not track.
	e.countIndexSeekProbe(run)
	cursor, ok, err := run.position(idxTree)
	if err != nil {
		return nil, nil, true, err
	}
	if !ok {
		return [][]interface{}{}, nil, true, nil
	}
	if e.indexSeekCoversQuery(s, colDefs, run.cols, needMaps) {
		rows, maps, done := e.indexSeekCoveredRows(s, tableEntry, colDefs, run, cursor, needMaps, feed)
		return rows, maps, done, nil
	}
	if e.indexSeekReversed(s) {
		rows, maps, done := e.indexSeekReverseRows(s, tableEntry, colDefs, tree, run, cursor, needMaps, feed)
		return rows, maps, done, nil
	}
	rows, maps, done := e.indexSeekForwardRows(s, tableEntry, colDefs, tree, run, cursor, needMaps, feed)
	return rows, maps, done, nil
}

// markIndexSeekStatsUsed mirrors C's sqlite3Stats2 loop-selection side effect:
// a fully-bound unique seek is the one shape that does not poll the stats.
func (e *SelectEngine) markIndexSeekStatsUsed(plan *indexSeekPlan, tableName string) {
	if !e.indexIsUnique(plan.index) || len(plan.eq) < len(e.indexColumns(plan.index)) {
		e.ctx.MarkStatsUsed(tableName)
	}
}

// countIndexSeekProbe counts the sqlite3_search_count increment for a seek
// whose start position is an OP_Seek* (a rewind is not counted).
func (e *SelectEngine) countIndexSeekProbe(run *indexSeekRun) {
	if run.startProbe != nil || run.eqProbe != nil {
		e.ctx.IncSearchCount(1)
	}
}

// indexSeekRunAllowed gates the WITHOUT ROWID seek: a secondary index has no
// rowid tail to join back to the table, so only a covering loop can rebuild
// the row. The rowid-join path owns every other table shape.
func (e *SelectEngine) indexSeekRunAllowed(s *sql.SelectStmt, tableEntry *schema.Entry, colDefs []sql.ColumnDef, needMaps bool, index string) bool {
	if !e.ctx.TableIsWithoutRowidEntry(tableEntry) {
		return true
	}
	seekCols := e.indexSeekColumns(tableEntry, indexSchemaName(index))
	return e.indexSeekCoversQuery(s, colDefs, seekCols, needMaps)
}

// indexSeekReversed reports whether the loop runs backwards: PRAGMA
// reverse_unordered_selects reverses the scan direction of a top-level
// SELECT without ORDER BY (the same condition the table scan's shouldReverse
// applies).
func (e *SelectEngine) indexSeekReversed(s *sql.SelectStmt) bool {
	return e.ctx.ReverseUnordered() && len(s.OrderBy) == 0 && e.selectDepth == 1 && len(s.Joins) == 0
}

// openIndexSeekRun opens the driving index's b-tree at its schema root page
// (an index walk must use the index's own root, not the table's tracked
// root) and precomputes the probes.
func (e *SelectEngine) openIndexSeekRun(plan *indexSeekPlan, tableEntry *schema.Entry, dbCtx *DatabaseContext, colDefs []sql.ColumnDef) (*indexSeekRun, *btree.BTree, bool) {
	if dbCtx == nil || dbCtx.Pager == nil {
		return nil, nil, false
	}
	entry := e.schemaIndexEntry(indexSchemaName(plan.index))
	if entry == nil || entry.RootPage == 0 {
		return nil, nil, false
	}
	ki := e.indexSeekKeyInfoCached(tableEntry.Name, plan.index)
	if ki == nil {
		return nil, nil, false
	}
	tree := btree.NewBTree(dbCtx.Pager, entry.RootPage, false)
	switch tree.RootPageType() {
	case storage.PageTypeLeafIndex, storage.PageTypeInteriorIndex:
	default:
		// Not an index b-tree (a shadow table's nominal root, a stale schema
		// entry): the regular scan owns the statement.
		tree.Close()
		return nil, nil, false
	}
	tree.SetIndexKeyInfo(ki, e.indexSeekCollationLookup())
	run := &indexSeekRun{plan: plan, ki: ki, cols: e.indexSeekColumns(tableEntry, indexSchemaName(plan.index)), desc: e.indexSeekRangeDesc(tableEntry.Name, plan)}
	if len(plan.eq) > 0 {
		run.eqProbe = btree.NewUnpackedIndexKey(ki, plan.eq)
	}
	run.resolveBounds()
	return run, tree, true
}

// indexSeekKeyInfoCached is indexSeekKeyInfo's fingerprint-guarded form:
// the KeyInfo is a pure function of the schema (the index's stored CREATE
// INDEX text and the table's column definitions), so the stamp-guarded
// single slot serves every statement of the same shape (the execdml
// ikiKeyInfo slot's SELECT-side counterpart).
func (e *SelectEngine) indexSeekKeyInfoCached(tableName, token string) *btree.KeyInfo {
	fp := e.schemaFingerprint()
	if e.seekKIFP == fp && e.seekKITable == tableName && e.seekKIName == token {
		return e.seekKI
	}
	ki := e.indexSeekKeyInfo(tableName, token, nil)
	e.seekKIFP, e.seekKITable, e.seekKIName, e.seekKI = fp, tableName, token, ki
	return ki
}

// indexSeekKeyInfo builds the KeyInfo of the driving index: one collation and
// sort flag per key column, exactly what the insert side ordered the tree
// with, so the seek's probes compare in the tree's stored order.
func (e *SelectEngine) indexSeekKeyInfo(tableName, token string, colDefs []sql.ColumnDef) *btree.KeyInfo {
	cols := e.indexColumns(token)
	if len(cols) == 0 {
		return nil
	}
	descs, known := e.indexColumnDescFlags(tableName, token)
	if !known || len(descs) < len(cols) {
		return nil
	}
	colls := make([]string, len(cols))
	flags := make([]byte, len(cols))
	for i, col := range cols {
		colls[i] = strings.ToUpper(e.indexColumnCollation(tableName, token, col))
		if descs[i] {
			flags[i] = btree.KeyInfoOrderDesc
		}
	}
	return btree.NewKeyInfo(len(cols), colls, flags)
}

// indexSeekColumns returns the values an index entry carries for a seek:
// its key columns plus, for a WITHOUT ROWID secondary index, the PK tail.
// C's index B-tree records carry those PK columns so a covering loop can
// read the full row without a table lookup.
func (e *SelectEngine) indexSeekColumns(tableEntry *schema.Entry, idx string) []string {
	cols := e.indexColumns(idx)
	if tableEntry == nil || !e.ctx.TableIsWithoutRowidEntry(tableEntry) || idx == "PRIMARY KEY" {
		return cols
	}
	entry, _, err := e.ctx.FindTable(tableEntry.Name)
	if err != nil || entry == nil {
		return cols
	}
	colDefs := e.ctx.ParseColumnDefs(entry.Name, entry.SQL)
	for _, pk := range e.ctx.WithoutRowidPKColumns(entry.Name, entry, colDefs, false) {
		if pk.Name == "" || anyCoveredIndexColumn(cols, pk.Name) {
			continue // a PK column already in the key is elided from the tail
		}
		cols = append(cols, pk.Name)
	}
	return cols
}

// coveredIndexColumn reports whether an index key supplies colName. Besides a
// bare column, an explicit unary `+col` key stores the same value (C's
// covering-index check follows the expression through that no-op operator).
func coveredIndexColumn(key, colName string) bool {
	if strings.EqualFold(key, colName) {
		return true
	}
	return len(key) > 1 && key[0] == '+' && strings.EqualFold(strings.TrimSpace(key[1:]), colName)
}

// indexSeekCollationLookup resolves a key collation name for the b-tree
// comparator through the engine's collation registry (built-ins and custom
// sequences alike), so a probe orders exactly like the stored keys.
func (e *SelectEngine) indexSeekCollationLookup() btree.CollationLookup {
	return func(name string) (util.CollationFunc, bool) {
		if name == "" {
			return nil, false
		}
		return func(a, b string) int { return e.ctx.CompareValuesCollate(a, b, name) }, true
	}
}

// indexSeekRangeDesc reports the stored sort order of the plan's range column
// (the first key column without an equality bound). Equality-only plans have
// no range column: false (the flag is then unused).
func (e *SelectEngine) indexSeekRangeDesc(tableName string, plan *indexSeekPlan) bool {
	if plan.lo == nil && plan.hi == nil {
		return false
	}
	descs, known := e.indexColumnDescFlags(tableName, plan.index)
	if !known || len(descs) <= len(plan.eq) {
		return false
	}
	return descs[len(plan.eq)]
}

// resolveBounds derives the stored-order start and stop from the plan's
// value-space bounds and the range column's sort order. A DESC key reverses
// the two: the plan's lower bound becomes the stored-order stop and its upper
// bound the start.
func (r *indexSeekRun) resolveBounds() {
	startBound, stopBound := r.plan.lo, r.plan.hi
	if r.desc {
		startBound, stopBound = r.plan.hi, r.plan.lo
	}
	if startBound != nil {
		r.startProbe = r.boundProbe(startBound.val)
		r.startStrict = startBound.op == ">" || startBound.op == "<"
	}
	if stopBound != nil {
		r.stopProbe = r.boundProbe(stopBound.val)
		r.stopStrict = stopBound.op == "<=" || stopBound.op == ">="
	}
}

// boundProbe builds the equality prefix extended by one range bound value.
func (r *indexSeekRun) boundProbe(val interface{}) *btree.UnpackedIndexKey {
	vals := make([]interface{}, 0, len(r.plan.eq)+1)
	vals = append(vals, r.plan.eq...)
	vals = append(vals, val)
	return btree.NewUnpackedIndexKey(r.ki, vals)
}

// position opens a cursor on the seek's first candidate entry. ok=false with
// a nil error means the tree holds no candidate at all (an empty result, not
// a fallback); a non-nil error is a corrupt-image read that must reach the
// statement as SQLITE_CORRUPT (a seek into a damaged index page is not an
// empty result).
func (r *indexSeekRun) position(tree *btree.BTree) (*btree.Cursor, bool, error) {
	if r.startProbe != nil {
		return r.seekLowerBound(tree, r.startProbe, r.startStrict)
	}
	if r.eqProbe != nil {
		cursor, err := tree.OpenCursorAtRoot()
		if err != nil {
			return nil, false, nil
		}
		found, err := cursor.SeekIndexKey(r.eqProbe)
		if err != nil {
			return nil, false, err
		}
		if !found {
			return nil, false, nil
		}
		return cursor, true, nil
	}
	// No bound at all: the range starts at the index's first entry (a
	// prefix-less upper-bounded range, e.g. "b < ?").
	cursor, err := tree.OpenCursor()
	if err != nil {
		return nil, false, nil
	}
	return cursor, true, nil
}

// seekLowerBound positions a fresh cursor at the first entry whose probed
// key fields are >= the probe (or > it when strict).
func (r *indexSeekRun) seekLowerBound(tree *btree.BTree, probe *btree.UnpackedIndexKey, strict bool) (*btree.Cursor, bool, error) {
	cursor, err := tree.OpenCursorAtRoot()
	if err != nil {
		return nil, false, nil
	}
	found, err := cursor.SeekIndexLowerBound(probe, strict)
	if err != nil {
		return nil, false, err
	}
	if !found {
		return nil, false, nil
	}
	return cursor, true, nil
}

// entryInRange reports whether the entry at the cursor's position still lies
// inside the seek's range: the equality prefix must still match, and the
// stored-order stop bound (if any) must not have been passed. Values that
// sort before a bound but fail the predicate (NULL against a range bound) are
// left to the statement's own WHERE re-evaluation — they never END the scan,
// because the entries after them can still match.
func (r *indexSeekRun) entryInRange(payload []byte) (bool, error) {
	if r.eqProbe != nil {
		cmp, err := btree.IndexRecordCompare(payload, r.eqProbe)
		if err != nil {
			return false, err
		}
		if cmp != 0 {
			return false, nil
		}
	}
	if r.stopProbe == nil {
		return true, nil
	}
	cmp, err := btree.IndexRecordCompare(payload, r.stopProbe)
	if err != nil {
		return false, err
	}
	if r.stopStrict {
		return cmp <= 0, nil
	}
	return cmp < 0, nil
}

// indexSeekForwardRows emits the seek's candidates in the index's stored key
// order (SQLite's index loop order).
func (e *SelectEngine) indexSeekForwardRows(s *sql.SelectStmt, tableEntry *schema.Entry, colDefs []sql.ColumnDef, tree *btree.BTree, run *indexSeekRun, cursor *btree.Cursor, needMaps bool, feed *simpleAggFeed) ([][]interface{}, []RowMap, bool) {
	var allRows [][]interface{}
	var allRowMaps []RowMap
	for {
		rowid, inRange, ok := indexSeekCurrentRowid(run, cursor)
		if !ok {
			return nil, nil, false
		}
		if !inRange {
			break
		}
		// sqlite_offset's index source: this entry's cell in the driving index
		// b-tree (its key carries the indexed columns and the rowid).
		off, offOK := cursor.PayloadOffset()
		e.ctx.SetScanRowOffsets(0, false, off, offOK, indexOffsetCols(e.indexColumns(run.plan.index), true))
		rows, maps, ok := e.indexSeekRowOutput(s, tree, colDefs, rowid, needMaps, feed)
		if !ok {
			return nil, nil, false
		}
		allRows = append(allRows, rows...)
		allRowMaps = append(allRowMaps, maps...)
		more, err := cursor.Next()
		if err != nil {
			return nil, nil, false
		}
		if !more {
			break
		}
		// SQLITE_TEST's sqlite3_search_count: +1 per successful OP_Next
		// positioning (vdbe.c next_tail); the final step onto EOF fails and
		// is not counted. A unique fully-bound equality scan has NO Next in
		// C's plan — the single entry is read and the loop exits.
		if !run.uniqueScan {
			e.ctx.IncSearchCount(1)
		}
	}
	return allRows, allRowMaps, true
}

// indexSeekReverseRows materializes the seek's candidates and emits them in
// reverse stored order: PRAGMA reverse_unordered_selects reverses the loop's
// scan direction, so the whole range is walked backwards.
func (e *SelectEngine) indexSeekReverseRows(s *sql.SelectStmt, tableEntry *schema.Entry, colDefs []sql.ColumnDef, tree *btree.BTree, run *indexSeekRun, cursor *btree.Cursor, needMaps bool, feed *simpleAggFeed) ([][]interface{}, []RowMap, bool) {
	var rowids []int64
	var rowidOffsets []int64
	for {
		rowid, inRange, ok := indexSeekCurrentRowid(run, cursor)
		if !ok {
			return nil, nil, false
		}
		if !inRange {
			break
		}
		rowids = append(rowids, rowid)
		off, offOK := cursor.PayloadOffset()
		rowidOffsets = append(rowidOffsets, off)
		_ = offOK
		more, err := cursor.Next()
		if err != nil {
			return nil, nil, false
		}
		if !more {
			break
		}
		// +1 per successful OP_Next/OP_Prev positioning (next_tail).
		if !run.uniqueScan {
			e.ctx.IncSearchCount(1)
		}
	}
	var allRows [][]interface{}
	var allRowMaps []RowMap
	for i := len(rowids) - 1; i >= 0; i-- {
		e.ctx.SetScanRowOffsets(0, false, rowidOffsets[i], true, indexOffsetCols(e.indexColumns(run.plan.index), true))
		rows, maps, ok := e.indexSeekRowOutput(s, tree, colDefs, rowids[i], needMaps, feed)
		if !ok {
			return nil, nil, false
		}
		allRows = append(allRows, rows...)
		allRowMaps = append(allRowMaps, maps...)
	}
	return allRows, allRowMaps, true
}

// indexOffsetCols builds the driving index's provided-column set for
// sqlite_offset: the key columns plus the rowid (every rowid-table index
// key ends with the rowid).
func indexOffsetCols(indexCols []string, withRowid bool) map[string]bool {
	set := make(map[string]bool, len(indexCols)+1)
	for _, c := range indexCols {
		set[strings.ToLower(c)] = true
	}
	if withRowid {
		set["rowid"] = true
	}
	return set
}

// indexSeekCurrentRowid reads the cursor's current entry: the trailing rowid,
// whether the entry is still inside the seek's range (false ends the walk),
// and whether the read succeeded at all (false answers with the regular
// scan). The caller owns advancing the cursor.
func indexSeekCurrentRowid(run *indexSeekRun, cursor *btree.Cursor) (rowid int64, inRange, ok bool) {
	cell, err := cursor.ReadCell()
	if err != nil || cell == nil {
		return 0, false, false
	}
	inRange, err = run.entryInRange(cell.Payload)
	if err != nil {
		return 0, false, false
	}
	if !inRange {
		return 0, false, true
	}
	rowid, ok = indexEntryRowid(cell)
	if !ok {
		return 0, false, false
	}
	return rowid, true, true
}

// indexSeekRowOutput joins one index entry's rowid back to its table row (a
// b-tree seek), evaluates the statement's full WHERE clause on it, and builds
// the row's output (or steps the statement's aggregate feed).
func (e *SelectEngine) indexSeekRowOutput(s *sql.SelectStmt, tree *btree.BTree, colDefs []sql.ColumnDef, rowid int64, needMaps bool, feed *simpleAggFeed) ([][]interface{}, []RowMap, bool) {
	// SQLITE_TEST's sqlite3_search_count: +1 per deferred table-row moveto
	// (vdbeaux.c:3809 sqlite3VdbeFinishMoveto — the index-driven row fetch).
	// The fetch happens per candidate entry BEFORE the residual WHERE runs,
	// so every candidate counts, the rows the filter drops included.
	e.ctx.IncSearchCount(1)
	cursor, srow, found, ok := e.fetchSeekStructRow(s, tree, rowid, colDefs, needMaps, false, feed != nil)
	if !ok {
		return nil, nil, false
	}
	// The row fetch positioned the table b-tree cursor: its cell payload
	// offset is sqlite_offset's table source for this row.
	if cursor != nil {
		tOff, tOK := cursor.PayloadOffset()
		_, _, iOff, iOK := e.ctx.ScanRowOffsets()
		e.ctx.SetScanRowOffsets(tOff, tOK, iOff, iOK, e.ctx.ScanIndexColumns())
	}
	if !found {
		// The index entry names a row the table b-tree no longer holds: the
		// regular scan's table walk would not see it either.
		return nil, nil, true
	}
	pass, err := e.RowPassesWhere(s.Where, srow, cursor)
	if err != nil {
		return nil, nil, false
	}
	if !pass {
		return nil, nil, true
	}
	if feed != nil {
		if err := feed.step(srow.Values, srow.RowID, srow); err != nil {
			return nil, nil, false
		}
		return nil, nil, true
	}
	rows, maps, ok := e.seekRowOutput(s, colDefs, srow, true, needMaps)
	return rows, maps, ok
}

// indexOffsetAllCols marks every declared column (plus the rowid aliases a
// WITHOUT ROWID table lacks) as provided by the driving index b-tree.
func indexOffsetAllCols(colDefs []sql.ColumnDef) map[string]bool {
	set := make(map[string]bool, len(colDefs)+1)
	for i := range colDefs {
		set[strings.ToLower(colDefs[i].Name)] = true
	}
	return set
}
