// WITHOUT ROWID secondary-index record tails: the C payload format (S33).
// C stores a WR table's index record as [indexed cols..., PRIMARY KEY
// cols...] — build.c's "Append the table key" (sqlite3CreateIndex,
// build.c:4269) appends pPk's key columns after the index's own key
// columns, skipping any PK column the key already carries (isDupColumn),
// with the PK column's collation and sort order on every appended field.
// The tail is the row locator every consumer resolves: the write-path
// recheck seeks the WR table btree by it (where-25.5's OP_NotExists), and
// the delete side removes the entry by the same bytes.

package execdml

import (
	"strings"

	"github.com/pijalu/frigolite/internal/btree"
	"github.com/pijalu/frigolite/internal/execquery"
	"github.com/pijalu/frigolite/internal/schema"
	"github.com/pijalu/frigolite/internal/sql"
	"github.com/pijalu/frigolite/internal/storage"
	"github.com/pijalu/frigolite/internal/util"
)

// wrTailPlan describes the PRIMARY KEY tail of one WITHOUT ROWID table's
// index records: the tail columns in PK key order minus the PK columns the
// index's own key already carries (C's isDupColumn elision), with each
// column's collation and DESC flag (the tail orders under the PK
// definition's collations and sort directions — oracle wr5.db: a
// PRIMARY KEY(b DESC) tail sorts 'z' before 'x').
type wrTailPlan struct {
	resolved bool     // WR PK layout resolved; tail may legitimately be empty
	cols     []int    // declared column index of each tail column (PK key order, elided)
	colls    []string // per tail column: the column's collation ("" = BINARY)
	flags    []byte   // per tail column: KeyInfoOrderDesc when the PK column is DESC
}

// isResolved reports whether a WITHOUT ROWID PRIMARY KEY layout was found.
// A resolved plan can still have zero tail columns when the index key already
// contains every PK column; SQLite then writes no locator at all.
func (p wrTailPlan) isResolved() bool { return p.resolved }

// valid reports whether the resolved plan carries PK tail columns. An empty
// but resolved plan is valid for payload construction, but adds no KeyInfo
// fields and no PK tail.
func (p wrTailPlan) valid() bool { return len(p.cols) > 0 }

// wrIndexTailPlan resolves one index's WR tail layout. indexCols are the
// index's key columns as written (a plain column name or an expression);
// colIndex resolves plain names to declared indices (lowercased keys, -1
// for pseudo-columns — buildColumnIndex's map). An expression key never
// matches a PK column (C's isDupColumn compares resolved column indices),
// so expressions never elide a tail column.
func wrIndexTailPlan(createSQL string, colDefs []sql.ColumnDef, indexCols []string, colIndex map[string]int) wrTailPlan {
	pkIdx := WRPKIndices(createSQL, colDefs)
	if len(pkIdx) == 0 {
		return wrTailPlan{}
	}
	present := make(map[int]bool, len(indexCols))
	for _, cn := range indexCols {
		if ci, ok := colIndex[strings.ToLower(cn)]; ok && ci >= 0 && ci < len(colDefs) {
			present[ci] = true
		}
	}
	desc := wrPKDescFlags(createSQL, colDefs, pkIdx)
	plan := wrTailPlan{resolved: true}
	for k, ci := range pkIdx {
		if present[ci] {
			continue // C isDupColumn: the key already carries this PK column
		}
		coll := ""
		if ci < len(colDefs) {
			coll = strings.ToUpper(colDefs[ci].Collate)
		}
		var flag byte
		if k < len(desc) && desc[k] {
			flag = btree.KeyInfoOrderDesc
		}
		plan.cols = append(plan.cols, ci)
		plan.colls = append(plan.colls, coll)
		plan.flags = append(plan.flags, flag)
	}
	return plan
}

// wrPKDescFlags reports, per PK column in key order, whether that column's
// PRIMARY KEY declaration carries DESC (a table-level PRIMARY KEY(col DESC)
// list first — the promoted column flags carry only the column-level
// spelling).
func wrPKDescFlags(createSQL string, colDefs []sql.ColumnDef, pkIdx []int) []bool {
	out := make([]bool, len(pkIdx))
	terms := wrTableLevelPKTerms(createSQL)
	if len(terms) > 0 {
		byName := make(map[string]bool, len(terms))
		for _, t := range terms {
			byName[strings.ToLower(t.name)] = t.desc
		}
		for k, ci := range pkIdx {
			if ci < len(colDefs) {
				out[k] = byName[strings.ToLower(colDefs[ci].Name)]
			}
		}
		return out
	}
	for k, ci := range pkIdx {
		if ci < len(colDefs) {
			out[k] = colDefs[ci].PKDesc
		}
	}
	return out
}

// wrPKTerm is one table-level PRIMARY KEY element: its column name and
// whether the element declares DESC.
type wrPKTerm struct {
	name string
	desc bool
}

// wrTableLevelPKTerms parses a table-level PRIMARY KEY(...) column list with
// each element's sort direction (tableLevelPKColumns' parse plus the DESC
// flag the name extraction strips).
func wrTableLevelPKTerms(createSQL string) []wrPKTerm {
	up := strings.ToUpper(createSQL)
	i := strings.Index(up, "PRIMARY KEY(")
	if i < 0 {
		i = strings.Index(up, "PRIMARY KEY (")
		if i < 0 {
			return nil
		}
	}
	open := strings.Index(up[i:], "(") + i
	depth, end := 0, -1
	for j := open; j < len(createSQL); j++ {
		switch createSQL[j] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				end = j
			}
		}
		if end >= 0 {
			break
		}
	}
	if end < 0 {
		return nil
	}
	var terms []wrPKTerm
	for _, f := range strings.Split(createSQL[open+1:end], ",") {
		fields := strings.Fields(strings.TrimSpace(f))
		if len(fields) == 0 {
			continue
		}
		t := wrPKTerm{name: strings.Trim(fields[0], `"'[]`)}
		if len(fields) > 1 && strings.EqualFold(fields[1], "DESC") {
			t.desc = true
		}
		terms = append(terms, t)
	}
	return terms
}

// wrIndexTailValues returns the tail values one row contributes to its
// WITHOUT ROWID index records: the row's PRIMARY KEY column values (raw;
// the write path's indexStorageValues unwraps wrappers). values is the
// row's declared-order value slice.
func wrIndexTailValues(plan wrTailPlan, values []interface{}) []interface{} {
	tail := make([]interface{}, len(plan.cols))
	for k, ci := range plan.cols {
		if ci < len(values) {
			tail[k] = values[ci]
		}
	}
	return tail
}

// wrTailPlanForIndexSQL resolves one index's WR tail layout from the index's
// stored SQL (the plain-column key list parse — the same source the
// maintenance defs use). ok=false for a rowid table, an unparseable key list
// or an undecodable WR layout (the caller keeps its non-tailed behavior).
func wrTailPlanForIndexSQL(createSQL, indexSQL string, colDefs []sql.ColumnDef) (wrTailPlan, bool) {
	if !tableIsWithoutRowid(createSQL) {
		return wrTailPlan{}, false
	}
	cols := parseIndexKeyCols(indexColumnListText(indexSQL))
	if len(cols) == 0 {
		return wrTailPlan{}, false
	}
	plan := wrIndexTailPlan(createSQL, colDefs, cols, buildColumnIndex(colDefs))
	if !plan.isResolved() {
		return wrTailPlan{}, false
	}
	return plan, true
}

// WRExtendedIndexKeyInfo is the reader-side WR index KeyInfo: IndexKeyInfo's
// collations and sort flags extended with the PK tail's (C's index KeyInfo
// covers every record field for a WITHOUT ROWID table). nil when the table
// is not tail-carrying WR or the base KeyInfo cannot be built (the caller
// keeps the plain comparator).
func WRExtendedIndexKeyInfo(createSQL, indexSQL string, colDefs []sql.ColumnDef, lookup func(string) func(a, b string) int) *btree.KeyInfo {
	plan, ok := wrTailPlanForIndexSQL(createSQL, indexSQL, colDefs)
	if !ok {
		return nil
	}
	ki := IndexKeyInfo(indexSQL, colDefs, lookup)
	if ki == nil {
		return nil
	}
	return extendIndexKeyInfoForWR(ki, plan)
}

// WRIndexTailValues computes one declared-order row's WR index tail for the
// index indexSQL (the exported form for the integrity presence probe). nil
// when the table is not tail-carrying WR or the layout cannot be resolved.
func WRIndexTailValues(createSQL, indexSQL string, colDefs []sql.ColumnDef, values []interface{}) []interface{} {
	plan, ok := wrTailPlanForIndexSQL(createSQL, indexSQL, colDefs)
	if !ok {
		return nil
	}
	return wrIndexTailValues(plan, values)
}

// WRIndexTailValuesForKeys computes the WR index tail for one row given as a
// name-keyed map (the DDL backfill path's RowMap — the same map
// indexKeyForCreate reads). ok=false when the table is not tail-carrying WR
// or the layout cannot be resolved (the caller keeps the rowid locator).
func WRIndexTailValuesForKeys(createSQL string, colDefs []sql.ColumnDef, keyCols []string, row execquery.RowMap) ([]interface{}, bool) {
	if !tableIsWithoutRowid(createSQL) {
		return nil, false
	}
	plan := wrIndexTailPlan(createSQL, colDefs, keyCols, buildColumnIndex(colDefs))
	if !plan.isResolved() {
		return nil, false
	}
	out := make([]interface{}, len(plan.cols))
	for k, ci := range plan.cols {
		if ci < len(colDefs) {
			out[k] = row[colDefs[ci].Name]
		}
	}
	return out, true
}

// wrIndexTargetKey renders one row's index entry as the update-side delete
// map's per-row target key. A PK tail is unique per row; when the index key
// already covers the whole PK, the full key values are the unique identity.
func wrIndexTargetKey(plan wrTailPlan, rowValues, indexValues []interface{}) string {
	if len(plan.cols) > 0 {
		return wrTailTargetKey(plan, rowValues)
	}
	var b strings.Builder
	for _, v := range indexValues {
		b.WriteString(util.SQLiteValueString(util.UnwrapColumnValue(v)))
		b.WriteByte(0)
	}
	return b.String()
}

// wrTailTargetKey renders one row's PK tail as the update-side delete map's
// per-row target key: WR index cells all share the synthetic RowID 0, so a
// rowid key would collide every change into one target (only the last
// change's delete payload survived per index). The PK is unique per row, so
// the tail's value string is too.
func wrTailTargetKey(plan wrTailPlan, values []interface{}) string {
	var b strings.Builder
	for _, ci := range plan.cols {
		var v interface{}
		if ci < len(values) {
			v = values[ci]
		}
		b.WriteString(util.SQLiteValueString(util.UnwrapColumnValue(v)))
		b.WriteByte(0)
	}
	return b.String()
}

// wrTailPlanMemo is wrIndexTailPlan through the write path's schema-keyed
// memo slot (the ikiStamp pattern): the tail layout is a pure function of
// the schema, so one resolution per index serves every index-cell write.
// withoutRowid=false short-circuits to the empty plan (the caller keeps the
// rowid locator).
func (e *DMLExecutor) wrTailPlanMemo(tableEntry *schema.Entry, colDefs []sql.ColumnDef, colIndex map[string]int, def indexDef) wrTailPlan {
	if !tableIsWithoutRowid(tableEntry.SQL) {
		return wrTailPlan{}
	}
	stamp := e.databasesSchemaStamp()
	if e.wrPlanDone && e.wrPlanStamp == stamp && e.wrPlanCtx == def.Ctx &&
		e.wrPlanTable == tableEntry.Name && e.wrPlanIndex == def.Name {
		return e.wrPlanVal
	}
	plan := wrIndexTailPlan(tableEntry.SQL, colDefs, def.Cols, colIndex)
	e.wrPlanStamp, e.wrPlanCtx, e.wrPlanTable, e.wrPlanIndex = stamp, def.Ctx, tableEntry.Name, def.Name
	e.wrPlanDone, e.wrPlanVal = true, plan
	return plan
}

// extendIndexKeyInfoForWR copies a base index KeyInfo with the tail's
// collations and sort flags appended (C's index KeyInfo covers every record
// field — nKeyField == nColumn for WR — so the packed-vs-packed comparator
// that orders the tree and drives the delete descent compares the tail
// under the PK collations). The base KeyInfo is never mutated: it is the
// write path's memoized instance.
func extendIndexKeyInfoForWR(ki *btree.KeyInfo, plan wrTailPlan) *btree.KeyInfo {
	if ki == nil || !plan.valid() {
		return ki
	}
	n := ki.NKeyField + len(plan.cols)
	colls := make([]string, 0, n)
	colls = append(colls, ki.Collations...)
	colls = append(colls, plan.colls...)
	flags := make([]byte, 0, n)
	flags = append(flags, ki.SortFlags...)
	flags = append(flags, plan.flags...)
	return btree.NewKeyInfo(n, colls, flags)
}

// wrEntryFullPK rebuilds a found index entry's row's full PRIMARY KEY from
// the entry's decoded record ([key fields..., tail...]): the elided PK
// columns' values ride the record's key fields (at the key position where
// the PK column appears among the index's key columns), the rest ride the
// tail in elided order. This is the 25.5 recheck's seek key — the tail
// alone is a PARTIAL PK when the index key covers part of it (oracle
// wr4.db: i1 on (c,a) with PK(a,b) stores tail [b] only; the row's a rides
// the key). The ENTRY's stored values are used (C's OP_NotExists re-seeks
// from the index cursor's content), not the probe's — a collation-equal
// prefix (NOCASE) can differ textually.
func wrEntryFullPK(tableSQL string, colDefs []sql.ColumnDef, indexCols []string, colIndex map[string]int, plan wrTailPlan, recValues []interface{}) ([]interface{}, bool) {
	pkIdx := WRPKIndices(tableSQL, colDefs)
	if len(pkIdx) == 0 || !plan.valid() {
		return nil, false
	}
	nKey := len(indexCols)
	if nKey > len(recValues) {
		return nil, false
	}
	tail := recValues[nKey:]
	// Where each elided PK column sits among the index's key columns.
	keyPos := make(map[int]int, nKey)
	for i, cn := range indexCols {
		if ci, ok := colIndex[strings.ToLower(cn)]; ok && ci >= 0 && ci < len(colDefs) {
			if _, dup := keyPos[ci]; !dup {
				keyPos[ci] = i
			}
		}
	}
	pk := make([]interface{}, 0, len(pkIdx))
	ti := 0
	for _, ci := range pkIdx {
		if p, elided := keyPos[ci]; elided {
			pk = append(pk, recValues[p])
			continue
		}
		var v interface{}
		if ti < len(tail) {
			v = tail[ti]
		}
		pk = append(pk, v)
		ti++
	}
	if ti != len(plan.cols) {
		return nil, false // tail layout disagrees with the plan
	}
	return pk, true
}

// wrSeekRowByPK seeks a WITHOUT ROWID table's PK-keyed btree for the row
// with the given full PRIMARY KEY (PK key order — the storage record's
// leading slots). exists=false is definitive for a decodable layout and a
// BINARY-collated PK (wrPKSeekApplies' binary-window rule: a
// collation-equal row can sort outside the seek's landing window, and a
// false corrupt verdict on a healthy database is worse than no recheck, so
// seekable=false sends the caller back to its scan-based verdict).
func (e *DMLExecutor) wrSeekRowByPK(tableName, createSQL string, rootPage uint32, colDefs []sql.ColumnDef, pkKey []interface{}) (exists, seekable bool) {
	order := WithoutRowidStorageOrder(createSQL, colDefs)
	pkIdx := WRPKIndices(createSQL, colDefs)
	if len(order) != len(colDefs) || len(pkIdx) != len(pkKey) {
		return false, false
	}
	// The seek's lower-bound landing is conclusive only when every PK column
	// compares under BINARY (wrPKSeekApplies): a collated-equal row can sort
	// outside the binary landing window, and reporting it absent would raise
	// a false "corrupt database" on a healthy database.
	if !wrPKSeekApplies(createSQL, colDefs) {
		return false, false
	}
	probe, usable := wrSeekProbeValues(pkKey)
	if !usable {
		// PK columns are implicitly NOT NULL: a NULL locator names no row
		// (the entry is stale — C's OP_NotExists would miss too).
		return false, true
	}
	payload, err := storage.EncodeRecord(probe)
	if err != nil {
		return false, false
	}
	tree := e.uniqueScanTreeFresh(tableName, rootPage)
	defer tree.Close() // probe tree is function-local
	tree.SetKeyCompare(WRRecordComparator(len(pkIdx), colDefs, order))
	rec, definitive, ok := e.wrSeekRowRecord(tree, payload, createSQL, colDefs)
	if !ok {
		return false, definitive
	}
	return wrSeekPKMatches(rec, pkKey, pkIdx, colDefs), true
}

// wrSeekProbeValues unwraps the PK locator values. A NULL locator cannot name
// a row, which is a definitive absent (seekable) outcome.
func wrSeekProbeValues(pkKey []interface{}) ([]interface{}, bool) {
	probe := make([]interface{}, len(pkKey))
	for s, v := range pkKey {
		unwrapped := util.UnwrapColumnValue(v)
		if unwrapped == nil {
			return nil, false
		}
		probe[s] = unwrapped
	}
	return probe, true
}

// wrSeekRowRecord seeks the PK-keyed tree and decodes the landing record.
// The definitive result reports a conclusive "no entry at the lower bound"
// (a missing row); ok=false means the seek or decode could not be completed.
func (e *DMLExecutor) wrSeekRowRecord(tree *btree.BTree, payload []byte, createSQL string, colDefs []sql.ColumnDef) (*storage.Record, bool, bool) {
	cursor, err := tree.OpenCursor()
	if err != nil {
		return nil, false, false
	}
	if _, err := cursor.SeekToKey(payload); err != nil {
		return nil, false, false
	}
	cell, err := cursor.ReadCell()
	if err != nil || cell == nil {
		return nil, true, false
	}
	rec, err := storage.DecodeRecord(cell.Payload)
	if err != nil || rec == nil {
		return nil, false, false
	}
	e.ctx.RemapWRRecordToDeclared(rec, createSQL, colDefs)
	return rec, false, true
}

// wrSeekPKMatches compares the decoded row's PK slots with the locator (both
// in PK key order). A mismatch is a conclusive absent, so the caller can
// report corruption rather than falling back to a scan.
func wrSeekPKMatches(rec *storage.Record, pkKey []interface{}, pkIdx []int, colDefs []sql.ColumnDef) bool {
	for k, ci := range pkIdx {
		var have, want interface{}
		if ci < len(rec.Values) {
			have = rec.Values[ci]
		}
		if k < len(pkKey) {
			want = pkKey[k]
		}
		if !wrValuesEqual(have, want, colDefs[ci]) {
			return false
		}
	}
	return true
}

// wrIndexEntryRowExists is the 25.5 write-path recheck for one found WR
// index entry (C's OP_NotExists: the conflicting index entry's row must
// exist in the table btree): it rebuilds the entry's full PRIMARY KEY from
// the entry's stored record ([key..., PK tail...]) and seeks the WR table
// btree for it. ok=false means the recheck could not run (undecodable
// layout/seek failure — a collated PK keeps the scan verdict) and the
// caller keeps its scan-based verdict; ok=true with exists=false is a
// definitive missing row (corruption).
func (e *DMLExecutor) wrIndexEntryRowExists(tableEntry *schema.Entry, colDefs []sql.ColumnDef, indexCols []string, colIndex map[string]int, recValues []interface{}) (exists, ok bool) {
	if len(recValues) <= len(indexCols) {
		return false, false
	}
	plan := wrIndexTailPlan(tableEntry.SQL, colDefs, indexCols, colIndex)
	if !plan.valid() {
		return false, false
	}
	pk, valid := wrEntryFullPK(tableEntry.SQL, colDefs, indexCols, colIndex, plan, recValues)
	if !valid {
		return false, false
	}
	exists, seekable := e.wrSeekRowByPK(tableEntry.Name, tableEntry.SQL, tableEntry.RootPage, colDefs, pk)
	if !seekable {
		return false, false
	}
	return exists, true
}
