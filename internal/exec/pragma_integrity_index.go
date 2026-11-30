// Index-btree verification for PRAGMA integrity_check / quick_check — the
// e_reindex-1.3 contract. Mirrors pragma.c integrityCheck's index phases:
//
//  1. Entry-count comparison (both pragmas): every explicit index's b-tree
//     entry count must equal its table's row count; otherwise
//     "wrong # of entries in index %s". Partial indexes are exempt
//     (pragma.c: `if( pIdx->pPartIdxWhere==0 )`). The counts follow
//     btree.c checkTreePage's rule (`pPage->leaf || pPage->intKey==0` adds
//     nCell): every page's cell count except interior TABLE pages, which is
//     exactly btree.CountEntries. Tables and indexes are walked in schema
//     order, each table's indexes in REVERSE creation order — SQLite's
//     Table.pIndex list is prepend-ordered newest-first, which is why
//     e_reindex-1.3 reports i2 before i1.
//  2. Per-row presence (integrity_check only — pragma.c: "Omit the
//     remaining tests for quick_check"): for each table row in rowid order,
//     an index entry equal to the row's key must exist in the index b-tree;
//     otherwise "row %lld missing from index %s". The row number is the
//     1-based scan ordinal (pragma.c reg[7], reset per table), NOT the
//     rowid — the oracle shows rows at rowids 1,3,4,5 reporting "row 3" and
//     "row 4" (the 3rd/4th scanned rows).
package exec

import (
	"fmt"
	"math"
	"strings"

	"github.com/pijalu/frigolite/internal/btree"
	"github.com/pijalu/frigolite/internal/execdml"
	"github.com/pijalu/frigolite/internal/execexpr"
	"github.com/pijalu/frigolite/internal/execpragma"
	"github.com/pijalu/frigolite/internal/parse"
	"github.com/pijalu/frigolite/internal/schema"
	"github.com/pijalu/frigolite/internal/sql"
	"github.com/pijalu/frigolite/internal/storage"
	"github.com/pijalu/frigolite/internal/util"
)

// QuickCheckMode implements PRAGMA quick_check (quick=true) and
// PRAGMA integrity_check (quick=false). The pragma mapping needs the mode:
// both pragmas share the structural walk and the index entry-count
// comparison, but quick_check skips the per-row index-presence pass
// (pragma.c gates it behind !isQuick).
func (e *Engine) QuickCheckMode(schema, table string, quick bool) *execpragma.Result {
	return pragmaResult(e.execQuickCheckMode(schema, table, quick))
}

// integrityIndexTarget is one explicit index prepared for the integrity
// walk: its stored name/root, parsed key terms, partial predicate, and —
// for the per-row presence pass — the collation-aware KeyInfo with an open
// cursor over its b-tree.
type integrityIndexTarget struct {
	name   string
	root   uint32
	sqlStr string            // the index's stored CREATE INDEX text
	terms  []sql.OrderByTerm // index key terms in stored order
	where  sql.Expr          // partial-index predicate (nil for full indexes)
	ki     *btree.KeyInfo    // per-key collations + sort flags (WR: + PK tail)
	tree   *btree.BTree
	cur    *btree.Cursor
}

// execQuickCheckMode is execQuickCheck with the quick/integrity mode.
func (e *Engine) execQuickCheckMode(schemaName, tableName string, quick bool) *Result {
	limit, arg := quickCheckParseArg(tableName)
	contexts, filterName := e.quickCheckScope(schemaName, arg)

	var rows [][]interface{}
	colName := "integrity_check"
	if early := e.quickCheckPreempt(colName); early != nil {
		return early
	}
	if unknown := e.unknownIndexCollation(arg, contexts); unknown != "" {
		return &Result{Error: fmt.Errorf("no such collation sequence: %s", unknown)}
	}
	emit := func(msg string) {
		if limit > 0 && len(rows) >= limit {
			return
		}
		rows = append(rows, []interface{}{msg})
	}
	if e.quickCheckFTSResult(filterName, emit) {
		return &Result{Columns: []string{colName}, Rows: rows}
	}
	ok := e.btreeStructureOK(contexts)
	if !ok {
		return &Result{Error: fmt.Errorf("database disk image is malformed")}
	}
	if arg == "" {
		e.checkTreePage(contexts, emit)
	}
	if msg := e.checkFreelistCount(contexts, emit); msg != "" {
		emit(msg)
	}
	if err := e.checkIndexKeyShape(contexts); err != nil {
		return &Result{Error: err}
	}
	// Index entry counts vs table row counts (both pragmas; pragma.c
	// "Check that the indexes all have the right number of rows").
	e.checkIndexEntryCounts(contexts, filterName, emit)
	e.quickCheckTables(contexts, filterName, emit, quick)

	if len(rows) == 0 {
		rows = append(rows, []interface{}{"ok"})
	}
	return &Result{Columns: []string{colName}, Rows: rows}
}

// quickCheckScope resolves the pragma schema and qualifies a table argument
// with it. An unqualified pragma keeps the table name as supplied.
func (e *Engine) quickCheckScope(schemaName, arg string) ([]*DatabaseContext, string) {
	contexts := e.quickCheckContexts(schemaName)
	if schemaName == "" || arg == "" {
		return contexts, arg
	}
	return contexts, schemaName + "." + arg
}

// checkIndexEntryCounts runs the entry-count comparison (pragma.c
// integrityCheck phase 2) over every database (arg=="") or the one named
// table, emitting "wrong # of entries in index %s" per mismatched index.
func (e *Engine) checkIndexEntryCounts(contexts []*DatabaseContext, arg string, emit func(string)) {
	if arg != "" {
		te, ctx, err := e.findTable(arg)
		if err != nil || te == nil || te.RootPage == 0 {
			return
		}
		e.checkTableIndexEntryCounts(ctx, te, emit)
		return
	}
	for _, ctx := range contexts {
		e.checkDatabaseIndexEntryCounts(ctx, emit)
	}
}

// checkDatabaseIndexEntryCounts compares every ordinary table of one
// database against its explicit indexes.
func (e *Engine) checkDatabaseIndexEntryCounts(ctx *DatabaseContext, emit func(string)) {
	if ctx == nil || ctx.Pager == nil || ctx.Schema == nil {
		return
	}
	entries, err := ctx.Schema.GetEntries(schema.TypeTable)
	if err != nil {
		return
	}
	for _, te := range entries {
		if isSchemaTable(te.Name) || te.RootPage == 0 {
			continue // schema walker / virtual or FTS table
		}
		if schemaRootIsImposter(ctx, te) {
			continue // imposter table shares an index b-tree (pragma.c tableSkipIntegrityCheck)
		}
		e.checkTableIndexEntryCounts(ctx, te, emit)
	}
}

// schemaRootIsImposter reports whether a table's rootpage is also an index's
// root — the footprint left by SQLITE_TESTCTRL_IMPOSTER when the fixture
// plants a WITHOUT ROWID table over an index b-tree. C marks those tables
// TF_Imposter and skips them in integrity_check (pragma.c
// tableSkipIntegrityCheck); the shared rootpage is the engine-visible mark.
func schemaRootIsImposter(ctx *DatabaseContext, te *schema.Entry) bool {
	if ctx == nil || ctx.Schema == nil || te == nil || te.RootPage == 0 {
		return false
	}
	return schemaIndexRootIsImposter(ctx, te.RootPage, te.Name)
}

// schemaIndexRootIsImposter reports whether a rootpage is shared with a
// DIFFERENT table — the same imposter mark as schemaRootIsImposter, from the
// index side. exceptName is the owning table, whose own root is not a match.
func schemaIndexRootIsImposter(ctx *DatabaseContext, root uint32, exceptName string) bool {
	if ctx == nil || ctx.Schema == nil || root == 0 {
		return false
	}
	entries, err := ctx.Schema.GetEntries(schema.TypeTable)
	if err != nil {
		return false
	}
	for _, te := range entries {
		if te.RootPage == root && !strings.EqualFold(te.Name, exceptName) {
			return true
		}
	}
	return false
}

// checkTableIndexEntryCounts compares one table's row count against each of
// its explicit full indexes' entry counts. Every index write path now agrees
// on the WITHOUT ROWID record format (S33: [key..., PK tail...] on every
// write site), so WR secondary indexes participate like rowid-table indexes
// do — a count mismatch there is a real maintenance desync, exactly what
// SQLite's integrity_check reports (delete4-4.11, without_rowid1-6.x).
func (e *Engine) checkTableIndexEntryCounts(ctx *DatabaseContext, te *schema.Entry, emit func(string)) {
	withoutRowid := execdml.TableIsWithoutRowid(te.SQL)
	tree := btree.NewBTree(ctx.Pager, te.RootPage, !withoutRowid)
	tableCount, err := tree.CountEntries()
	tree.Close() // count-only: no cursor is kept across the walk
	if err != nil {
		return // unreadable pages are the structural pass's report
	}
	for _, ent := range explicitIndexesOf(ctx, te.Name) {
		tgt, ok := parseIntegrityIndex(ent)
		if !ok || tgt.where != nil {
			continue // partial indexes are exempt (pragma.c's pPartIdxWhere rule)
		}
		if schemaRootIsImposter(ctx, te) {
			continue // imposter table shares an index b-tree (pragma.c tableSkipIntegrityCheck)
		}
		idxTree := btree.NewBTree(ctx.Pager, tgt.root, false)
		idxCount, err := idxTree.CountEntries()
		idxTree.Close()
		if err != nil {
			continue
		}
		if idxCount != tableCount {
			emit(fmt.Sprintf("wrong # of entries in index %s", tgt.name))
		}
	}
}

// explicitIndexesOf returns a table's explicit indexes (stored CREATE INDEX
// entries with their own b-trees) in REVERSE creation order — SQLite's
// Table.pIndex list is prepend-ordered newest-first, and both the count
// phase and the presence pass report in that order. Autoindex entries (no
// SQL of their own) are skipped: their keys derive from table constraints
// and have no parseable CREATE INDEX to probe with.
func explicitIndexesOf(ctx *DatabaseContext, tblName string) []*schema.Entry {
	entries, err := ctx.Schema.GetEntries(schema.TypeIndex)
	if err != nil {
		return nil
	}
	var out []*schema.Entry
	for _, ent := range entries {
		if ent.SQL == "" || ent.RootPage <= 1 || !strings.EqualFold(ent.TblName, tblName) {
			continue
		}
		out = append(out, ent)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// parseIntegrityIndex parses one index's stored SQL into the integrity
// target's key terms and partial predicate. ok=false when the definition
// cannot be used (unparseable SQL, not a CREATE INDEX, no usable terms) —
// the walk then skips the index rather than mis-probing it.
func parseIntegrityIndex(ent *schema.Entry) (*integrityIndexTarget, bool) {
	stmts, err := parse.ParseSQL(ent.SQL)
	if err != nil || len(stmts) == 0 {
		return nil, false
	}
	ci, ok := stmts[0].(*sql.CreateIndexStmt)
	if !ok || len(ci.Terms) == 0 {
		return nil, false
	}
	return &integrityIndexTarget{name: ent.Name, root: ent.RootPage, sqlStr: ent.SQL, terms: ci.Terms, where: ci.Where}, true
}

// indexTermsReferenceGenerated reports whether any key term is (or
// resolves to) a generated column: the scan's stored record does not carry
// generated values the write path evaluated when it built the index entry,
// so the probe cannot reproduce the stored key.
func indexTermsReferenceGenerated(terms []sql.OrderByTerm, colDefs []sql.ColumnDef) bool {
	idx := buildColumnIndex(colDefs)
	for _, term := range terms {
		cr, ok := term.Expr.(*sql.ColumnRef)
		if !ok {
			continue
		}
		if i, found := idx[cr.Name]; found && i < len(colDefs) && colDefs[i].Generated != nil {
			return true
		}
	}
	return false
}

// integrityIndexTargetsFor prepares the per-row presence walkers for one
// table scan: one open cursor per explicit index, reverse creation order.
// quick_check passes no targets (pragma.c omits the per-row index tests).
// WITHOUT ROWID tables participate too (S33): their secondary-index records
// carry the PK tail, which the scan's declared-order row re-derives
// (integrityIndexProbe), so presence is probed over key + tail under the
// tail's collations. Indexes with generated-column keys pass none: the
// scan's stored record does not carry the generated value the write path
// evaluated (gencol1-2.7.130).
func (e *Engine) integrityIndexTargetsFor(ctx *DatabaseContext, te *schema.Entry, colDefs []sql.ColumnDef, quick bool) []*integrityIndexTarget {
	if quick {
		return nil
	}
	var out []*integrityIndexTarget
	for _, ent := range explicitIndexesOf(ctx, te.Name) {
		tgt, ok := parseIntegrityIndex(ent)
		if !ok || indexTermsReferenceGenerated(tgt.terms, colDefs) {
			continue
		}
		tgt.ki = execdml.IndexKeyInfo(ent.SQL, colDefs, e.LookupCollation)
		// A WITHOUT ROWID table's index records carry the PK tail (S33): the
		// presence cursor's KeyInfo covers every record field — key columns
		// AND tail — like C's index KeyInfo.
		if wki := execdml.WRExtendedIndexKeyInfo(te.SQL, ent.SQL, colDefs, e.LookupCollation); wki != nil {
			tgt.ki = wki
		}
		if tgt.ki == nil {
			continue // key collations unresolvable: cannot probe safely
		}
		tgt.tree = btree.NewBTree(ctx.Pager, ent.RootPage, false)
		// Install the comparator so the presence probe is a value-ordered
		// lower-bound descent (O(log n) per row) — a tree with no installed
		// KeyInfo forces SeekIndexKey onto the exhaustive stored-order walk,
		// which is O(entries) per probe and O(n²) per table scan.
		tgt.tree.SetIndexKeyInfo(tgt.ki, engineCollationLookup(e))
		cur, err := tgt.tree.OpenCursorAtRoot()
		if err != nil {
			tgt.tree.Close()
			continue
		}
		tgt.cur = cur
		out = append(out, tgt)
	}
	return out
}

// closeIntegrityIndexTargets releases one table scan's presence walkers.
func (e *Engine) closeIntegrityIndexTargets(targets []*integrityIndexTarget) {
	for _, t := range targets {
		if t.cur != nil {
			t.cur.Close()
		}
		if t.tree != nil {
			t.tree.Close()
		}
	}
}

// quickCheckIndexPresence runs integrity_check's per-row index validation
// for one table row: for every index (reverse creation order; partial
// indexes only for rows satisfying their WHERE) an entry equal to the row's
// key must exist in the index b-tree, else
// "row %lld missing from index %s" with the 1-based scan ordinal.
//
// Rowid tables probe the full stored key (index columns + rowid): index
// maintenance appends the rowid to every entry (maintainIndexesOnInsert),
// and the table scan's cell carries that rowid, so tail equality is exact.
// WITHOUT ROWID tables probe key + PK tail (S33): the scan's declared-order
// row re-derives the tail (the same values the write paths append), so tail
// equality is exact under the tail's collations too.
func (e *Engine) quickCheckIndexPresence(targets []*integrityIndexTarget, colDefs []sql.ColumnDef, values []interface{}, row RowMap, rowID int64, withoutRowid bool, tableSQL string, ordinal int64, emit func(string)) {
	for _, t := range targets {
		if t.where != nil {
			wv, err := e.evalExpr(t.where, row)
			if err != nil || wv == nil || !execexpr.ToBool(wv) {
				continue // row is not in this partial index
			}
		}
		probe, ok := e.integrityIndexProbe(t, colDefs, values, row, rowID, withoutRowid, tableSQL)
		if !ok {
			continue
		}
		found, err := t.cur.SeekIndexKey(btree.NewUnpackedIndexKey(t.ki, probe))
		if err != nil || found {
			continue
		}
		if e.indexKeyIsImprecise(t, probe) {
			emit(fmt.Sprintf("index %s stores an imprecise floating-point value for row %d", t.name, ordinal))
			continue
		}
		emit(fmt.Sprintf("row %d missing from index %s", ordinal, t.name))
	}
}

// indexKeyIsImprecise inspects the entries on either side of a failed
// presence probe. A stale expression index can hold a float a few ULPs away
// from the value recomputed against the table row; SQLite reports that as a
// distinct integrity_check diagnostic instead of "row missing" (expridx1
// 4.3/4.6). One or two ULPs are imprecise, three are a missing row.
func (e *Engine) indexKeyIsImprecise(t *integrityIndexTarget, probe []interface{}) bool {
	if t == nil || t.tree == nil || len(probe) <= len(t.terms) {
		return false
	}
	// A failed SeekIndexKey leaves the presence cursor at EOF, so inspect the
	// neighbours through fresh lower-bound cursors instead.
	if e.scanImpreciseNeighbours(t, probe, true) {
		return true
	}
	return e.scanImpreciseNeighbours(t, probe, false)
}

// scanImpreciseNeighbours walks a bounded window from the miss position in
// one direction. A distorted locator can sit several imprecise entries away
// from the recomputed key when a group of rows share a nearly equal value;
// the two-ULP comparison still rejects every key but the requested row's.
func (e *Engine) scanImpreciseNeighbours(t *integrityIndexTarget, probe []interface{}, forward bool) bool {
	cur, err := t.tree.OpenCursorAtRoot()
	if err != nil {
		return false
	}
	defer cur.Close()
	seekProbe := probe
	if !forward {
		seekProbe = impreciseSeekProbe(probe, len(t.terms))
	}
	if found, err := cur.SeekIndexLowerBound(btree.NewUnpackedIndexKey(t.ki, seekProbe), false); err != nil || !found {
		return false
	}
	for step := 0; step < impreciseNeighbourWindow; step++ {
		cell, err := cur.ReadCell()
		if err == nil && cell != nil && e.indexCellIsImprecise(t, probe, cell) {
			return true
		}
		moved, merr := cur.Next()
		if merr != nil || !moved {
			return false
		}
	}
	return false
}

// impreciseSeekProbe shifts numeric key fields a few ULPs below the expected
// value so a forward walk starts before a below-expected distorted key.
func impreciseSeekProbe(probe []interface{}, keyFields int) []interface{} {
	out := make([]interface{}, len(probe))
	copy(out, probe)
	for i := 0; i < keyFields && i < len(out); i++ {
		f, ok := indexProbeFloat(out[i])
		if !ok {
			continue
		}
		for j := 0; j < 3; j++ {
			f = math.Nextafter(f, math.Inf(-1))
		}
		out[i] = f
	}
	return out
}

const impreciseNeighbourWindow = 16

// indexCellIsImprecise compares one nearby index entry with the expected
// key+locator probe. The locator (rowid, or the WITHOUT ROWID PK tail) must
// match exactly; among the key fields exactly one numeric float may differ
// by no more than two ULPs.
func (e *Engine) indexCellIsImprecise(t *integrityIndexTarget, probe []interface{}, cell *storage.Cell) bool {
	rec, err := storage.DecodeRecord(cell.Payload)
	if err != nil || rec == nil || len(rec.Values) < len(probe) {
		return false
	}
	for i := len(t.terms); i < len(probe); i++ {
		if util.CompareValues(unwrapIndexProbeValue(rec.Values[i]), unwrapIndexProbeValue(probe[i])) != 0 {
			return false
		}
	}
	imprecise := false
	for i := 0; i < len(t.terms) && i < len(rec.Values); i++ {
		want, got := unwrapIndexProbeValue(probe[i]), unwrapIndexProbeValue(rec.Values[i])
		if util.CompareValues(want, got) == 0 {
			continue
		}
		if !floatsWithinTwoULPs(want, got) || imprecise {
			return false
		}
		imprecise = true
	}
	return imprecise
}

// floatsWithinTwoULPs reports whether the two values are distinct float64s
// no more than two representable steps apart at their own magnitude.
func floatsWithinTwoULPs(a, b interface{}) bool {
	af, aok := indexProbeFloat(a)
	bf, bok := indexProbeFloat(b)
	if !aok || !bok || af == bf {
		return false
	}
	// SQLite counts ULPs in the direction of the drift: just below a
	// power of two the representable step is half the step above it.
	var ulp float64
	if bf > af {
		ulp = math.Nextafter(af, math.Inf(1)) - af
	} else {
		ulp = af - math.Nextafter(af, math.Inf(-1))
	}
	return math.Abs(af-bf) <= 2*ulp
}

// indexProbeFloat unwraps storage/affinity/collation wrappers and accepts only
// float64 keys: the imprecise-value diagnostic is a floating-point rule.
func indexProbeFloat(v interface{}) (float64, bool) {
	v = unwrapIndexProbeValue(v)
	f, ok := v.(float64)
	return f, ok
}

// integrityIndexProbe builds one row's seek probe for one index: the key
// terms' values plus the record's trailing locator — the rowid for a rowid
// table, the PK tail (re-derived from the row's declared values) for a
// WITHOUT ROWID table (S33). ok=false when a key term's value cannot be
// computed (the row+index pair is then skipped); an undecodable WR tail
// layout probes the key prefix only.
func (e *Engine) integrityIndexProbe(t *integrityIndexTarget, colDefs []sql.ColumnDef, values []interface{}, row RowMap, rowID int64, withoutRowid bool, tableSQL string) ([]interface{}, bool) {
	probe := make([]interface{}, 0, len(t.terms)+1)
	for _, term := range t.terms {
		v, ok := e.indexProbeTermValue(term, colDefs, values, row)
		if !ok {
			return nil, false
		}
		probe = append(probe, v)
	}
	if !withoutRowid {
		probe = append(probe, rowID)
	} else if tail := execdml.WRIndexTailValues(tableSQL, t.sqlStr, colDefs, values); tail != nil {
		probe = append(probe, tail...)
	}
	return probe, true
}

// indexProbeTermValue computes one index-key term's value for a table row.
// A plain column reference reads the stored value (exact parity with what
// index maintenance stored — for a rowid-alias column the row map carries
// the rowid, mirroring the stored key); any other term is evaluated against
// the row map. ok=false when the value cannot be computed: the row+index
// pair is skipped rather than mis-probed.
func (e *Engine) indexProbeTermValue(term sql.OrderByTerm, colDefs []sql.ColumnDef, values []interface{}, row RowMap) (interface{}, bool) {
	if cr, ok := term.Expr.(*sql.ColumnRef); ok {
		if i, found := buildColumnIndex(colDefs)[cr.Name]; found && i < len(values) {
			return values[i], true
		}
	}
	v, err := e.evalExpr(term.Expr, row)
	if err != nil {
		return nil, false
	}
	return unwrapIndexProbeValue(v), true
}

// unwrapIndexProbeValue peels collation/affinity wrappers off an evaluated
// index-key value so the probe compares raw storage values (the mirror of
// writeIndexCell's indexStorageValues normalization).
func unwrapIndexProbeValue(v interface{}) interface{} {
	for j := 0; j < 8; j++ {
		switch t := v.(type) {
		case *util.ColumnValue:
			v = t.Value
		case *execexpr.CollatedValue:
			v = t.Value
		default:
			return v
		}
	}
	return v
}

// engineCollationLookup adapts the engine's collation registry to the
// btree.CollationLookup signature the record comparator uses (the mirror of
// execdml.indexOrderLookup).
func engineCollationLookup(e *Engine) btree.CollationLookup {
	return func(name string) (util.CollationFunc, bool) {
		if fn := e.LookupCollation(name); fn != nil {
			return util.CollationFunc(fn), true
		}
		return nil, false
	}
}
