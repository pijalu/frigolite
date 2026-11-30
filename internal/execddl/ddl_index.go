package execddl

import (
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"

	"github.com/pijalu/frigolite/internal/auth"
	"github.com/pijalu/frigolite/internal/btree"
	"github.com/pijalu/frigolite/internal/execdml"
	"github.com/pijalu/frigolite/internal/execexpr"
	"github.com/pijalu/frigolite/internal/execquery"
	"github.com/pijalu/frigolite/internal/function"
	"github.com/pijalu/frigolite/internal/pager"
	"github.com/pijalu/frigolite/internal/parse"
	"github.com/pijalu/frigolite/internal/schema"
	"github.com/pijalu/frigolite/internal/sql"
	"github.com/pijalu/frigolite/internal/storage"
	"github.com/pijalu/frigolite/internal/util"
)

// --- CREATE INDEX ---

// dqsAllowedDDL reports whether double-quoted strings are permitted in DDL
// statements. SQLite allows them when the DQS DDL setting is enabled, or when
// writable_schema is on and the DQS DML setting is enabled (the legacy schema
// load bypass — resolve.c areDoubleQuotedStringsEnabled + db->init.busy).
func (e *DDLExecutor) dqsAllowedDDL() bool {
	return e.ctx.DQSAllowDDL() || (e.ctx.WritableSchema() && e.ctx.DQSAllowDML())
}

// validateDQSExpr returns an error when a double-quoted identifier in expr
// does not resolve to a column of the given table. SQLite's DQS
// (double-quoted string) fallback converts such identifiers to string
// literals only when DQS is enabled; when disabled for DDL they are errors
// ("no such column: \"X\" - should this be a string literal in single-quotes?").
func (e *DDLExecutor) validateDQSExpr(expr sql.Expr, colDefs []sql.ColumnDef) error {
	var quoted []*sql.ColumnRef
	execquery.WalkExprFull(expr, func(n sql.Expr) {
		if cr, ok := n.(*sql.ColumnRef); ok && cr.Quoted {
			quoted = append(quoted, cr)
		}
	})
	for _, cr := range quoted {
		if execdml.CdIndex(colDefs, cr.Name) < 0 {
			return fmt.Errorf("no such column: \"%s\" - should this be a string literal in single-quotes?", cr.Name)
		}
	}
	return nil
}

func (e *DDLExecutor) execCreateIndex(s *sql.CreateIndexStmt) *Result {
	e.ctx.InvalidateTableCaches()
	if err := e.ctx.Authorize(auth.ActionCreateIndex, s.Name, s.Table, "", ""); err != nil {
		return &Result{Error: err}
	}
	// Resolve schema prefix from index name (e.g. "aux.i1" -> schema "aux", name "i1")
	ctx, indexName := e.resolveIndexSchema(s.Name)
	if ctx == nil {
		return &Result{Error: fmt.Errorf("unknown database %s", schemaPrefixOf(s.Name))}
	}

	// build.c sqlite3CheckObjectName: the "sqlite_" prefix is reserved for
	// internal objects in every namespace, including indexes
	// ("object name reserved for internal use: sqlite_i1", index.test 7.x).
	if res := e.validateReservedName(indexName); res != nil {
		return res
	}

	tableEntry, tableCtx, colDefs, res := e.resolveIndexTarget(ctx, s)
	if res != nil {
		return res
	}

	if res := e.indexNameConflicts(ctx, indexName, s); res != nil {
		return res
	}

	if res := e.validateIndexExpressions(s, colDefs); res != nil {
		return res
	}

	if res := e.validateIndexSchemaSafety(s, tableCtx); res != nil {
		return res
	}

	// Collation validation must run before the index entry is written to the
	// schema: a failed collation check must not leak a partial index entry.
	// This covers both the index columns' declared collations (from the table
	// definition) and explicit COLLATE operators in the key expressions and
	// the partial-index WHERE clause (SQLite resolves these at CREATE INDEX
	// compile time).
	if res := e.validateIndexCollations(s, colDefs); res != nil {
		return res
	}

	// Allocate root page for index
	pg, res := newIndexRootPage(tableCtx)
	if res != nil {
		return res
	}
	sqlStr := e.indexEntrySQL(s, indexName)
	entry := &schema.Entry{
		Type:     schema.TypeIndex,
		Name:     indexName,
		TblName:  s.Table,
		RootPage: pg.PageNum,
		SQL:      sqlStr,
	}

	if err := tableCtx.Schema.AddEntry(entry); err != nil {
		return &Result{Error: err}
	}

	// The backfill scan walks the WR table's PK-first btree, whose INTERIOR
	// divider cells are real rows (index-shaped tree, R13): isTable must
	// follow the table shape or the walk skips every divider row (the
	// without_rowid1-6.x count drift).
	tree := e.ctx.TableBTreePg(tableCtx.Pager, tableEntry.Name, e.ctx.RootPagePg(tableCtx.Pager, tableEntry.Name, tableEntry.RootPage), !execdml.TableIsWithoutRowid(tableEntry.SQL))

	if res := e.populateIndexFromRows(tableCtx, tableEntry, indexName, s, colDefs, pg, tree); res != nil {
		return res
	}

	return &Result{Changes: 0}
}

// resolveIndexTarget finds the index target table and applies SQLite's
// table-target guards in order: a TEMP-schema index cannot index a table in
// another schema, sqlite_-prefixed tables may not be indexed, and virtual
// tables have no btree to index. It also parses the table's column
// definitions up front: DQS validation and collation checks both need them,
// and both must run before the index entry is written to the schema (an
// error must not leak a partial index).
func (e *DDLExecutor) resolveIndexTarget(ctx *DatabaseContext, s *sql.CreateIndexStmt) (*schema.Entry, *DatabaseContext, []sql.ColumnDef, *Result) {
	tableEntry, tableCtx, err := e.resolveIndexTable(ctx, s)
	if err != nil {
		return nil, nil, nil, &Result{Error: err}
	}

	// build.c sqlite3CreateIndex: a TEMP-schema index cannot index a table
	// that lives in another schema ("cannot create a TEMP index on non-TEMP
	// table \"t6\"", index.test 12.x). It must fire before any schema
	// entry is written: the failed CREATE must not register the index.
	// The engine's FindTable resolves unqualified names temp-first with a
	// main fallback, so the resolved tableCtx is not evidence that the table
	// lives in temp: query the temp schema STRICTLY (build.c compares the
	// table's own schema with the index's iDb==1).
	if ctx.IsTemp {
		inTemp := false
		if tc := e.ctx.GetDB("temp"); tc != nil {
			if _, terr := tc.Schema.FindTable(s.Table); terr == nil {
				inTemp = true
			}
		}
		if !inTemp {
			return nil, nil, nil, &Result{Error: fmt.Errorf("cannot create a TEMP index on non-TEMP table %q", tableEntry.Name)}
		}
	}

	// SQLite refuses to index tables whose names begin with "sqlite_"
	// (src/build.c:4034-4038), except during schema init. Error:
	// "table %s may not be indexed".
	if strings.HasPrefix(strings.ToLower(tableEntry.Name), "sqlite_") {
		return nil, nil, nil, &Result{Error: fmt.Errorf("table %s may not be indexed", tableEntry.Name)}
	}
	// build.c sqlite3CreateIndex: virtual tables have no btree to index —
	// "virtual tables may not be indexed" (vtab5-1.5; CREATE INDEX on a
	// vtab previously scanned the shadow storage as a btree).
	if e.ctx.IsStoragelessVirtualTable(tableEntry) || tableEntry.RootPage == 0 {
		return nil, nil, nil, &Result{Error: fmt.Errorf("virtual tables may not be indexed")}
	}

	return tableEntry, tableCtx, e.ctx.ParseColumnDefs(tableEntry.Name, tableEntry.SQL), nil
}

// indexNameConflicts applies the index-name preflight checks: CREATE INDEX IF
// NOT EXISTS silently ignores an existing index of the same name in the
// target schema (SQLite checks the schema by name; a table with the name
// still errors), a duplicate index name in the TARGET schema is an error
// unless IF NOT EXISTS ("index i1 already exists"), and an index name must
// not collide with a table name in the same schema ("there is already a
// table named test1", index.test 6.2).
func (e *DDLExecutor) indexNameConflicts(ctx *DatabaseContext, indexName string, s *sql.CreateIndexStmt) *Result {
	if s.IfNotExists {
		if _, _, findErr := e.ctx.FindIndex(indexName); findErr == nil {
			return &Result{}
		}
	}
	if !s.IfNotExists {
		if existing, _ := ctx.Schema.FindIndex(indexName); existing != nil {
			return &Result{Error: fmt.Errorf("index %s already exists", indexName)}
		}
	}
	if _, terr := ctx.Schema.FindTable(indexName); terr == nil {
		return &Result{Error: fmt.Errorf("there is already a table named %s", indexName)}
	}
	return nil
}

// newIndexRootPage allocates a fresh index root page, initializes its leaf
// index layout, and writes it back.
func newIndexRootPage(tableCtx *DatabaseContext) (*pager.Page, *Result) {
	pg, perr := allocateRootPage(tableCtx.Pager)
	if perr != nil {
		return nil, &Result{Error: perr}
	}
	initIndexRootPage(pg, tableCtx.Pager.UsableSize())
	if err := tableCtx.Pager.WritePage(pg); err != nil {
		return nil, &Result{Error: err}
	}
	return pg, nil
}

// initIndexRootPage initializes a freshly allocated index root page: zero the
// data, set the leaf-index page type, and write a valid header (freeblock=0,
// cellCount=0, contentOffset=usableSize) so a reused page (from a dropped
// table/index) does not retain stale cells and ParsePage accepts the page.
// The empty-page content pointer is the usable end (zeroPage:
// put2byte(&data[hdr+5], pBt->usableSize)); a pageSize anchor would push the
// first inserted cell into the reserved tail on databases with a non-zero
// per-page reserve (reservebytes: VACUUM materializes the requested reserve,
// then CREATE INDEX's root inserts cross the usable boundary and
// btreeCellSizeCheck rejects the page on its next init — "database disk
// image is malformed"). Without a valid content offset a fresh page's zeroed
// content offset fails ParsePage's free-space consistency check.
func initIndexRootPage(pg *pager.Page, usableSize uint32) {
	for i := range pg.Data {
		pg.Data[i] = 0
	}
	pg.Data[0] = storage.PageTypeLeafIndex
	coff := 0
	if pg.PageNum == 1 {
		coff = 100
	}
	// Header: type(1) freeblock(2) cellCount(2)=0 contentOffset(2)=pageSize
	binary.BigEndian.PutUint16(pg.Data[coff+3:coff+5], 0)
	binary.BigEndian.PutUint16(pg.Data[coff+5:coff+7], uint16(int(usableSize)))
}

// validateIndexCollations resolves each index column's collation from the
// table definition and rejects unknown collation sequences (SQLite does this
// at CREATE INDEX compile time). Index columns may be named or 1-based
// integer positions. It also validates explicit COLLATE operators in the
// index key expressions and the partial-index WHERE clause — SQLite resolves
// those collation names when the index is created, so an unknown collation
// must abort CREATE INDEX before any schema entry is written.
func (e *DDLExecutor) validateIndexCollations(s *sql.CreateIndexStmt, colDefs []sql.ColumnDef) *Result {
	for _, ic := range s.Columns {
		coll := resolveIndexColumnCollation(ic.Name, colDefs)
		if err := e.ctx.CheckCollationString(coll); err != nil {
			return &Result{Error: err}
		}
	}
	// Explicit COLLATE operators in the key expressions and the WHERE clause
	// (e.g. "WHERE b IS 'abc' COLLATE g") are compiled to a collation lookup
	// at CREATE INDEX time. Validate each named collation before allocating
	// the index root page.
	exprs := make([]sql.Expr, 0, len(s.Terms)+1)
	for _, term := range s.Terms {
		exprs = append(exprs, term.Expr)
	}
	if s.Where != nil {
		exprs = append(exprs, s.Where)
	}
	if err := e.validateCollateExprs(exprs); err != nil {
		return &Result{Error: err}
	}
	return nil
}

// validateCollateExprs walks each expression for COLLATE operators and
// rejects unknown collation sequences.
func (e *DDLExecutor) validateCollateExprs(exprs []sql.Expr) error {
	for _, expr := range exprs {
		if err := e.validateCollateExpr(expr); err != nil {
			return err
		}
	}
	return nil
}

// validateCollateExpr walks one expression for COLLATE operators and rejects
// unknown collation sequences.
func (e *DDLExecutor) validateCollateExpr(expr sql.Expr) error {
	var checkErr error
	execquery.WalkExprFull(expr, func(n sql.Expr) {
		if checkErr != nil {
			return
		}
		bo, ok := n.(*sql.BinaryOp)
		if !ok || bo.Operator != "COLLATE" {
			return
		}
		if sl, ok := bo.Right.(*sql.StringLit); ok {
			if err := e.ctx.CheckCollationString(sl.Value); err != nil {
				checkErr = err
			}
		}
	})
	return checkErr
}

// resolveIndexColumnCollation finds a column's collation by name or 1-based
// position.
func resolveIndexColumnCollation(name string, colDefs []sql.ColumnDef) string {
	if n, err := strconv.Atoi(name); err == nil && n >= 1 && n <= len(colDefs) {
		return colDefs[n-1].Collate
	}
	for _, cd := range colDefs {
		if strings.EqualFold(cd.Name, name) {
			return cd.Collate
		}
	}
	return ""
}

// populateIndexFromRows scans the table, evaluates index keys per row, and
// builds + inserts the index b-tree, enforcing UNIQUE against existing rows.
func (e *DDLExecutor) populateIndexFromRows(tableCtx *DatabaseContext, tableEntry *schema.Entry, indexName string, s *sql.CreateIndexStmt, colDefs []sql.ColumnDef, pg *pager.Page, tree *btree.BTree) *Result {
	cursor, err := tree.OpenCursor()
	if err != nil {
		return &Result{Error: err}
	}
	idxTree := btree.NewBTree(tableCtx.Pager, pg.PageNum, false)
	defer idxTree.Close() // tree and its insert cursors are function-local
	// SQLite builds the backfilled index b-tree in the keys' collation order
	// (build.c sqlite3KeyInfoFromIndex drives every OP_IdxInsert of the
	// CREATE INDEX program): install the collation-aware comparator. The
	// schema entry (with the stored CREATE INDEX text) was added before the
	// row scan.
	if idxEnt, err := tableCtx.Schema.FindIndex(indexName); err == nil && idxEnt != nil {
		ki := execdml.IndexKeyInfo(idxEnt.SQL, colDefs, e.ctx.LookupCollation)
		// A WITHOUT ROWID table's backfilled entries carry the PK tail (S33):
		// the tree's comparator must cover every record field — key columns
		// AND tail — like C's index KeyInfo does.
		if wki := execdml.WRExtendedIndexKeyInfo(tableEntry.SQL, idxEnt.SQL, colDefs, e.ctx.LookupCollation); wki != nil {
			ki = wki
		}
		if ki != nil {
			lookup := e.ctx.LookupCollation
			idxTree.SetIndexKeyInfo(ki, func(name string) (util.CollationFunc, bool) {
				if fn := lookup(name); fn != nil {
					return util.CollationFunc(fn), true
				}
				return nil, false
			})
		}
	}

	// Track index keys to enforce UNIQUE against the existing rows: CREATE
	// UNIQUE INDEX fails when the table already contains duplicate keys
	// (SQLite errors "UNIQUE constraint failed: tbl.col" for column keys
	// and "UNIQUE constraint failed: index 'name'" for expression keys).
	// NULL keys never conflict (SQL UNIQUE allows multiple NULLs).
	seenKeys := make(map[string]bool)
	keyExprs := e.indexKeyExprs(s)
	allColumnKeys := e.allKeysAreColumns(keyExprs)

	for {
		done, err := e.indexRowStep(tableCtx, tableEntry, indexName, s, colDefs, keyExprs, seenKeys, allColumnKeys, idxTree, cursor)
		if err != nil {
			return err
		}
		if done {
			break
		}
	}

	return nil
}

// indexRowStep reads the next table cell, decides whether the row joins a
// partial index, and inserts its key. It returns (true, nil) at end of scan
// (or a decode error), and an error result on evaluation/insert failure.
func (e *DDLExecutor) indexRowStep(tableCtx *DatabaseContext, tableEntry *schema.Entry, indexName string, s *sql.CreateIndexStmt, colDefs []sql.ColumnDef, keyExprs []string, seenKeys map[string]bool, allColumnKeys bool, idxTree *btree.BTree, cursor *btree.Cursor) (bool, *Result) {
	cell, err := cursor.ReadCell()
	if err != nil {
		return true, nil
	}
	rec, err := storage.DecodeRecord(cell.Payload)
	if err != nil {
		return true, nil
	}
	// A WITHOUT ROWID table's stored record is PK-first (storage order);
	// permute it back to declared order before the row map is built, or a
	// non-identity WR layout reads storage slot 0 as declared column 0 and
	// the backfill stores wrong key values.
	e.ctx.RemapWRRecordToDeclared(rec, tableEntry.SQL, colDefs)
	row := e.ctx.BuildRowMap(rec, colDefs, cell.RowID)
	action, res := e.indexRowAction(s, row)
	if res != nil {
		// The schema entry was added before the row scan; a failed
		// partial-index WHERE evaluation (e.g. non-deterministic use of
		// date()) must not leak a partial index (SQLite rolls the whole
		// CREATE INDEX statement back).
		_ = tableCtx.Schema.RemoveEntry(indexName)
		return false, res
	}
	if action == indexActionInsert {
		if res := e.insertIndexKeyRow(tableCtx, tableEntry, indexName, s, row, colDefs, keyExprs, cell.RowID, seenKeys, allColumnKeys, idxTree); res != nil {
			return false, res
		}
	}
	ok, err := cursor.Next()
	if err != nil || !ok {
		return true, nil
	}
	return false, nil
}

// insertIndexKeyRow computes a row's index key values, enforces UNIQUE, and
// encodes + inserts the key into the index b-tree.
func (e *DDLExecutor) insertIndexKeyRow(tableCtx *DatabaseContext, tableEntry *schema.Entry, indexName string, s *sql.CreateIndexStmt, row RowMap, colDefs []sql.ColumnDef, keyExprs []string, rowID int64, seenKeys map[string]bool, allColumnKeys bool, idxTree *btree.BTree) *Result {
	indexValues, res := e.buildIndexValues(row, colDefs, keyExprs, rowID)
	if res != nil {
		// SQLite rolls back the CREATE INDEX on an evaluation error
		// (e.g. integer overflow); remove the schema entry first.
		_ = tableCtx.Schema.RemoveEntry(indexName)
		return res
	}
	// A WITHOUT ROWID table's backfilled entry carries C's PK tail (S33 —
	// index record = [key..., PK...]) instead of the synthetic rowid: the
	// same format maintainIndexesOnInsert writes, so every write path agrees
	// and the write-path recheck can resolve the tail.
	if tail, ok := execdml.WRIndexTailValuesForKeys(tableEntry.SQL, colDefs, keyExprs, row); ok {
		indexValues = append(indexValues[:len(indexValues)-1], tail...)
	}
	if res := e.enforceIndexUnique(s, tableCtx, tableEntry, indexName, indexValues, keyExprs, seenKeys, allColumnKeys); res != nil {
		return res
	}
	// Encode and insert into index b-tree. Row-map key values carry
	// *util.ColumnValue (affinity) / *execexpr.CollatedValue markers; SQLite
	// stores raw values in index keys, and encoding a wrapper would stringify
	// the Go struct (e.g. "&{3 73}") as the stored key — corrupting every
	// backfilled (CREATE INDEX) entry.
	for i, v := range indexValues {
		indexValues[i] = unwrapDDLIndexKeyValue(v)
	}
	payload, err := storage.EncodeRecord(indexValues)
	if err != nil {
		return &Result{Error: err}
	}
	idxCell := &storage.Cell{
		Type:    storage.CellIndexLeaf,
		Payload: payload,
	}
	if err := idxTree.InsertCell(idxCell); err != nil {
		return &Result{Error: err}
	}
	return nil
}

// indexKeyExprs returns the index key expressions: plain column names or
// 1-based positions from s.Columns for plain-column indexes, and canonical
// expression strings from s.Terms otherwise. The parser flattens only simple
// ColumnRef/StringLit/NumericLit terms into s.Columns, so a mixed key list
// (b, substr(a,2,3), c) must use all Terms; using the shorter Columns list
// would backfill only the plain keys and leave the index corrupt.
func (e *DDLExecutor) indexKeyExprs(s *sql.CreateIndexStmt) []string {
	if len(s.Columns) != len(s.Terms) || len(s.Terms) == 0 {
		keyExprs := make([]string, 0, len(s.Terms))
		for _, term := range s.Terms {
			keyExprs = append(keyExprs, sql.ExprString(term.Expr))
		}
		return keyExprs
	}
	keyExprs := make([]string, 0, len(s.Columns))
	for _, ic := range s.Columns {
		keyExprs = append(keyExprs, ic.Name)
	}
	return keyExprs
}

// indexEntrySQL builds the SQL string stored in the schema for an index:
// the original statement verbatim when available, falling back to the AST
// rendering. IF NOT EXISTS is stripped, matching SQLite's stored-SQL behavior.
func (e *DDLExecutor) indexEntrySQL(s *sql.CreateIndexStmt, indexName string) string {
	sqlStr := strings.TrimSpace(s.RawSQL)
	if s.IfNotExists {
		sqlStr = stripIfNotExists(sqlStr)
	}
	if sqlStr == "" {
		sqlStr = execquery.BuildIndexSQL(indexName, s.Table, s.Columns, s.Unique, s.Where)
	}
	// A schema-qualified index name (CREATE INDEX temp.t2i1 ...) must be
	// stored UNQUALIFIED in sqlite_master (SQLite strips the schema prefix:
	// the schema is implicit in which sqlite_master the row lives in).
	sqlStr = stripSchemaPrefixFromDDL(sqlStr, indexName)
	return sqlStr
}

// stripSchemaPrefixFromDDL rewrites "CREATE INDEX temp.t2i1 ON ..." to
// "CREATE INDEX t2i1 ON ..." (drop the schema qualifier before the object
// name). It leaves the SQL unchanged when the name is already unqualified.
func stripSchemaPrefixFromDDL(sqlStr, bareName string) string {
	upper := strings.ToUpper(sqlStr)
	idx := strings.Index(upper, strings.ToUpper(bareName))
	if idx < 0 {
		return sqlStr
	}
	// Check the character before the bare name is a '.' (schema qualifier).
	if idx == 0 || sqlStr[idx-1] != '.' {
		return sqlStr
	}
	// Find the start of the schema qualifier (the token before the dot).
	start := idx - 1
	for start > 0 && isIdentChar(sqlStr[start-1]) {
		start--
	}
	return sqlStr[:start] + sqlStr[idx:]
}

// isIdentChar reports whether c can appear in a SQL identifier.
func isIdentChar(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// allKeysAreColumns reports whether every index key is a plain column name or
// 1-based position (as opposed to an expression).
func (e *DDLExecutor) allKeysAreColumns(keyExprs []string) bool {
	for _, ke := range keyExprs {
		if !isPlainColumnKey(ke) {
			return false
		}
	}
	return true
}

// indexActionSkip indicates a row is excluded from a partial index;
// indexActionInsert indicates the row should be inserted into the index.
type indexAction int

const (
	indexActionInsert indexAction = iota
	indexActionSkip
)

// indexRowAction decides whether a row participates in a partial index by
// evaluating the WHERE predicate. Non-partial indexes include every row. An
// evaluation error returns a result.
func (e *DDLExecutor) indexRowAction(s *sql.CreateIndexStmt, row RowMap) (indexAction, *Result) {
	if s.Where == nil {
		return indexActionInsert, nil
	}
	var inIndex bool
	var whereErr error
	function.WithPureContext("index", func() error {
		inIndex, whereErr = e.ctx.EvalBool(s.Where, row)
		return whereErr
	})
	if whereErr != nil {
		return indexActionSkip, &Result{Error: whereErr}
	}
	if inIndex {
		return indexActionInsert, nil
	}
	return indexActionSkip, nil
}

// buildIndexValues computes the index key values for a row:
// [indexed_col1, ..., indexed_colN, rowid].
func (e *DDLExecutor) buildIndexValues(row RowMap, colDefs []sql.ColumnDef, keyExprs []string, rowID int64) ([]interface{}, *Result) {
	indexValues := make([]interface{}, 0, len(keyExprs)+1)
	for _, ke := range keyExprs {
		kv, kerr := e.indexKeyForCreate(row, colDefs, ke)
		if kerr != nil {
			return nil, &Result{Error: kerr}
		}
		indexValues = append(indexValues, kv)
	}
	indexValues = append(indexValues, rowID)
	return indexValues, nil
}

// enforceIndexUnique detects duplicate keys against existing rows for a
// UNIQUE index and records newly-seen keys. NULL keys never conflict.
func (e *DDLExecutor) enforceIndexUnique(s *sql.CreateIndexStmt, tableCtx *DatabaseContext, tableEntry *schema.Entry, indexName string, indexValues []interface{}, keyExprs []string, seenKeys map[string]bool, allColumnKeys bool) *Result {
	if !s.Unique {
		return nil
	}
	hasNull := false
	var keyParts []string
	// The KEY prefix is len(keyExprs) values: a rowid table's payload is
	// [key..., rowid] and a WITHOUT ROWID table's is [key..., PK tail...]
	// (S33) — slicing len-1 would walk into the WR tail and mis-key the
	// seenKeys set.
	nKey := len(keyExprs)
	if nKey > len(indexValues) {
		nKey = len(indexValues)
	}
	for _, kv := range indexValues[:nKey] {
		// The row-map value may be a ColumnValue wrapper; unwrap so a stored
		// NULL is detected (multiple NULLs are allowed in a UNIQUE index —
		// SQLite treats NULLs as distinct).
		if util.UnwrapColumnValue(kv) == nil {
			hasNull = true
			break
		}
		keyParts = append(keyParts, util.SQLiteValueString(util.UnwrapColumnValue(kv)))
	}
	if hasNull {
		return nil
	}
	key := strings.Join(keyParts, "\x00")
	if seenKeys[key] {
		// The schema entry was added before the key scan; remove it so a
		// failed CREATE UNIQUE INDEX does not leak a partial index (SQLite
		// rolls the whole statement back).
		_ = tableCtx.Schema.RemoveEntry(indexName)
		if allColumnKeys {
			var cols []string
			for _, ke := range keyExprs {
				cols = append(cols, tableEntry.Name+"."+ke)
			}
			return &Result{Error: fmt.Errorf("UNIQUE constraint failed: %s", strings.Join(cols, ", "))}
		}
		return &Result{Error: fmt.Errorf("UNIQUE constraint failed: index '%s'", indexName)}
	}
	seenKeys[key] = true
	return nil
}

// resolveIndexSchema resolves the schema prefix from an index name
// (e.g. "aux.i1" -> schema "aux", name "i1"). It returns nil context for an
// unknown non-main/non-temp schema; MAIN/TEMP prefixes resolve to mainDB.
func (e *DDLExecutor) resolveIndexSchema(rawName string) (*DatabaseContext, string) {
	ctx := e.ctx.MainDB()
	indexName := rawName
	if dotIdx := strings.Index(rawName, "."); dotIdx >= 0 {
		prefix := rawName[:dotIdx]
		schemaUpper := strings.ToUpper(prefix)
		if schemaUpper == "TEMP" || schemaUpper == "TEMPORARY" {
			// A temp-qualified index name targets the temp schema (CREATE
			// INDEX temp.t2i1 ...). Resolve it so the duplicate-name check and
			// the schema entry land in temp, not main.
			if db := e.ctx.GetDB("temp"); db != nil {
				ctx = db
			}
		} else if schemaUpper != "MAIN" {
			if db := e.ctx.GetDB(prefix); db != nil {
				ctx = db
			} else {
				return nil, rawName
			}
		}
		indexName = rawName[dotIdx+1:]
	}
	return ctx, indexName
}

// schemaPrefixOf returns the schema prefix portion of a possibly-qualified
// name (everything before the first dot, or the whole name if unqualified).
func schemaPrefixOf(name string) string {
	if dotIdx := strings.Index(name, "."); dotIdx >= 0 {
		return name[:dotIdx]
	}
	return name
}

// resolveIndexTable finds the target table for a CREATE INDEX and, when the
// index names an explicit schema, re-resolves the table within that schema.
func (e *DDLExecutor) resolveIndexTable(ctx *DatabaseContext, s *sql.CreateIndexStmt) (*schema.Entry, *DatabaseContext, error) {
	tableEntry, tableCtx, err := e.ctx.FindTable(s.Table)
	if err != nil {
		// build.c sqlite3CreateIndex locates VIEWS too (sqlite3LocateTable
		// finds any schema object) and then rejects them with "views may not
		// be indexed" — the lookup must not report "no such table" first
		// (view.test i1v1).
		if _, _, vErr := e.ctx.FindView(s.Table); vErr == nil {
			return nil, nil, fmt.Errorf("views may not be indexed")
		}
		// build.c sqlite3LocateTableItem reports the schema-qualified name
		// ("no such table: main.test1", index.test 2.1).
		if !strings.Contains(s.Table, ".") && ctx != nil && ctx.Name != "" {
			return nil, nil, fmt.Errorf("no such table: %s.%s", ctx.Name, s.Table)
		}
		return nil, nil, err
	}
	// If the index has an explicit schema prefix, the table must be resolved
	// in that same schema (matching SQLite behaviour: CREATE INDEX aux.i4 ON t4
	// resolves t4 within the aux database). Otherwise tableEntry.RootPage would
	// belong to a different database than tableCtx.Pager, causing "page out of
	// range" errors.
	if ctx != e.ctx.MainDB() && ctx != tableCtx {
		_, objName := execdml.ParseSchemaName(s.Table)
		if entry, findErr := ctx.Schema.FindTable(objName); findErr == nil {
			tableEntry = entry
		}
		tableCtx = ctx
	}
	return tableEntry, tableCtx, nil
}

// validateIndexExpressions runs DQS validation and index-key-expression
// validation for a CREATE INDEX before any schema write.
func (e *DDLExecutor) validateIndexExpressions(s *sql.CreateIndexStmt, colDefs []sql.ColumnDef) *Result {
	// resolve.c areDoubleQuotedStringsEnabled (NC_IsDDL branch): with the DQS
	// DDL setting enabled — or writable_schema + DQS DML (the legacy schema
	// load bypass) — an unresolvable double-quoted identifier becomes a
	// string literal (TK_STRING) instead of an error.
	allowDQS := e.dqsAllowedDDL()
	if res := e.validateIndexDQS(s, colDefs, allowDQS); res != nil {
		return res
	}
	// Validate index key expressions: SQLite rejects non-deterministic
	// functions (random(), julianday('now',...)), subqueries, window
	// functions, and other prohibited constructs in index expressions
	// (build.c sqlite3CreateIndex / sqlite3ExprIsConstantOrFunction).
	if res := validateIndexKeyTerms(s, colDefs, allowDQS); res != nil {
		return res
	}
	return validateIndexWhereClause(s, colDefs, allowDQS)
}

// validateIndexDQS runs DDL double-quoted-string (DQS) validation over the
// index key terms and WHERE clause: with DQS disabled for DDL, a
// double-quoted identifier in an index key or WHERE clause that does not
// resolve to a table column is an error. writable_schema + DQS DML allows
// the DDL (legacy schema load bypass).
func (e *DDLExecutor) validateIndexDQS(s *sql.CreateIndexStmt, colDefs []sql.ColumnDef, allowDQS bool) *Result {
	if allowDQS {
		return nil
	}
	for _, term := range s.Terms {
		if err := e.validateDQSExpr(term.Expr, colDefs); err != nil {
			return &Result{Error: err}
		}
	}
	if s.Where != nil {
		if err := e.validateDQSExpr(s.Where, colDefs); err != nil {
			return &Result{Error: err}
		}
	}
	return nil
}

// validateIndexKeyTerms resolves and validates each index key term against
// the table's columns and SQLite's prohibited-construct rules.
func validateIndexKeyTerms(s *sql.CreateIndexStmt, colDefs []sql.ColumnDef, allowDQS bool) *Result {
	for _, term := range s.Terms {
		if err := validateIndexColumnRefs(term.Expr, colDefs, allowDQS); err != nil {
			return &Result{Error: err}
		}
		if err := validateIndexKeyExpr(term.Expr); err != nil {
			return &Result{Error: err}
		}
	}
	return nil
}

// validateIndexWhereClause resolves the partial-index WHERE clause's column
// references and rejects prohibited constructs in its context.
func validateIndexWhereClause(s *sql.CreateIndexStmt, colDefs []sql.ColumnDef, allowDQS bool) *Result {
	if s.Where == nil {
		return nil
	}
	if err := validateIndexColumnRefs(s.Where, colDefs, allowDQS); err != nil {
		return &Result{Error: err}
	}
	if err := validateIndexExprContext(s.Where, true); err != nil {
		return &Result{Error: err}
	}
	return nil
}

// validateIndexSchemaSafety rejects CREATE INDEX statements whose key
// expressions or partial-index WHERE clause use functions unsafe under the
// current trusted_schema setting (trustschema1-1.410/1.420): a
// SQLITE_DIRECTONLY function is never allowed; a non-innocuous user function
// is allowed only while trusted_schema=ON.
func (e *DDLExecutor) validateIndexSchemaSafety(s *sql.CreateIndexStmt, tableCtx *DatabaseContext) *Result {
	// TEMP-schema objects are always trusted (trustschema1-1.440: a temp
	// index may use the directonly f3 even with trusted_schema=OFF).
	if tableCtx != nil && tableCtx.IsTemp {
		return nil
	}
	check := func(expr sql.Expr) *Result {
		if name := e.schemaUnsafeExpr(expr); name != "" {
			return &Result{Error: fmt.Errorf("unsafe use of %s()", name)}
		}
		return nil
	}
	for _, term := range s.Terms {
		if res := check(term.Expr); res != nil {
			return res
		}
	}
	if res := check(s.Where); res != nil {
		return res
	}
	return nil
}

// validateCheckExpr rejects constructs SQLite prohibits in CHECK constraints
// (resolve.c sqlite3ResolveSelfReference): subqueries. Non-deterministic
// functions are allowed in CHECK (they are evaluated per row at DML time).
func validateCheckExpr(expr sql.Expr) error {
	var err error
	execquery.WalkExprFull(expr, func(n sql.Expr) {
		if err != nil {
			return
		}
		if _, ok := n.(*sql.Subquery); ok {
			err = fmt.Errorf("subqueries prohibited in CHECK constraints")
		}
	})
	return err
}

// validateGeneratedExpr rejects constructs SQLite prohibits in generated
// columns (resolve.c notValidImpl with NC_GenCol): subqueries. The message
// matches SQLite's "%s prohibited in generated columns".
func validateGeneratedExpr(expr sql.Expr) error {
	var err error
	execquery.WalkExprFull(expr, func(n sql.Expr) {
		if err != nil {
			return
		}
		switch n.(type) {
		case *sql.Subquery, *sql.ExistsExpr:
			err = fmt.Errorf("subqueries prohibited in generated columns")
		}
	})
	return err
}

// validateIndexKeyExpr rejects constructs SQLite prohibits in index key
// expressions (build.c sqlite3CreateIndex / sqlite3ExprIsConstantOrFunction):
// non-deterministic functions, julianday()/randomblob()/zeroblob() with
// certain arguments, and subqueries.
// isPlainColumnKey reports whether an index key is a plain column name (not
// an expression). Numeric literal keys are 1-based column positions.
func isPlainColumnKey(name string) bool {
	if name == "" {
		return false
	}
	if n, err := strconv.Atoi(name); err == nil && n >= 1 {
		return true
	}
	return !containsIndexKeyOperator(name)
}

// containsIndexKeyOperator reports whether name contains a character that
// marks it as an expression rather than a plain column name (parentheses,
// arithmetic operators, whitespace, commas, comparisons, bitwise operators).
func containsIndexKeyOperator(name string) bool {
	return strings.ContainsAny(name, "()+-*/ ,=<>|&")
}

// indexKeyForCreate computes an index key value for a row during CREATE
// INDEX. Plain column names (and 1-based positions) resolve to the column;
// anything else is treated as an expression evaluated against the row. An
// evaluation error (e.g. integer overflow in ABS) is returned so CREATE
// INDEX can fail like SQLite.
func (e *DDLExecutor) indexKeyForCreate(row RowMap, colDefs []sql.ColumnDef, key string) (interface{}, error) {
	// 1-based column position.
	if n, err := strconv.Atoi(key); err == nil && n >= 1 && n <= len(colDefs) {
		return row[colDefs[n-1].Name], nil
	}
	// Plain column name.
	for _, cd := range colDefs {
		if strings.EqualFold(cd.Name, key) {
			return row[cd.Name], nil
		}
	}
	// Expression key: evaluate SELECT <expr> against the row. The evaluation
	// runs in a pure context so non-deterministic date functions raise
	// SQLite's "non-deterministic use of %s() in an index" error.
	stmts, perr := parse.ParseSQL("SELECT " + key)
	if perr != nil || len(stmts) == 0 {
		return nil, nil
	}
	if sel, ok := stmts[0].(*sql.SelectStmt); ok && len(sel.Columns) > 0 {
		var v interface{}
		var kerr error
		function.WithPureContext("index", func() error {
			v, kerr = e.ctx.EvalExpr(sel.Columns[0].Expr, row)
			return kerr
		})
		return v, kerr
	}
	return nil, nil
}

// validateIndexColumnRefs resolves every column reference in an index key
// term or partial-index WHERE clause against the table's column definitions
// (build.c: "no such column: x"; index7-1.5 — an unresolved column must fail
// the CREATE INDEX, not leak the index entry). allowDQS mirrors resolve.c's
// areDoubleQuotedStringsEnabled: with DQS enabled, an unresolved
// double-quoted identifier becomes a string literal (TK_STRING), not an
// error (quote-2.2/3.5: z||"abc" / "a"||"x"; alterqf/altermalloc3:
// one+"two"+"four").
func validateIndexColumnRefs(expr sql.Expr, colDefs []sql.ColumnDef, allowDQS bool) error {
	if len(colDefs) == 0 || expr == nil {
		return nil
	}
	var err error
	execquery.WalkExprFull(expr, func(n sql.Expr) {
		if err != nil {
			return
		}
		ref, ok := n.(*sql.ColumnRef)
		if !ok {
			return
		}
		if !indexRefResolves(ref, colDefs, allowDQS) {
			err = fmt.Errorf("no such column: %s", ref.Name)
		}
	})
	return err
}

// indexRefResolves reports whether a column reference in an index key term or
// partial-index WHERE clause resolves against the table's column definitions.
// Unquoted TRUE/FALSE keywords are boolean literals, not column references
// (SQLite 3.23+; a column named "true" must be quoted). The LALR parser keeps
// them as ColumnRefs so the IS TRUE/FALSE predicates stay recognizable — index
// expressions resolve them to 1/0 here. With DQS enabled, a double-quoted
// identifier is exempt: an unresolvable one evaluates as a string literal
// (the evaluator's Quoted fallback), not a resolution failure.
func indexRefResolves(ref *sql.ColumnRef, colDefs []sql.ColumnDef, allowDQS bool) bool {
	if !ref.Quoted {
		if strings.EqualFold(ref.Name, "TRUE") || strings.EqualFold(ref.Name, "FALSE") {
			return true
		}
	} else if allowDQS {
		// DQS fallback: an unresolvable double-quoted identifier in the
		// index expression evaluates as a string literal.
		return true
	}
	for _, cd := range colDefs {
		if strings.EqualFold(cd.Name, ref.Name) {
			return true
		}
	}
	// DQS: an unmatched double-quoted identifier evaluates as a string
	// literal (the evaluator's Quoted fallback), so it does not fail
	// resolution.
	return ref.Quoted && allowDQS
}

// unwrapDDLIndexKeyValue peels value wrappers (*util.ColumnValue affinity
// markers, *execexpr.CollatedValue collation markers) until a raw storage
// value remains.
func unwrapDDLIndexKeyValue(v interface{}) interface{} {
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
