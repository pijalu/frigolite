package execquery

import (
	"fmt"
	"github.com/pijalu/frigolite/internal/btree"
	"github.com/pijalu/frigolite/internal/execexpr"
	"github.com/pijalu/frigolite/internal/fts"
	"github.com/pijalu/frigolite/internal/fts5"
	"github.com/pijalu/frigolite/internal/function"
	"github.com/pijalu/frigolite/internal/pager"
	"github.com/pijalu/frigolite/internal/schema"
	"github.com/pijalu/frigolite/internal/sql"
	"github.com/pijalu/frigolite/internal/storage"
	"github.com/pijalu/frigolite/internal/vtab"
)

// VtabScanOptions carries per-scan context into virtual-table
// materialization: the enclosing WHERE clause (hidden-constraint pushdown)
// and a row cap derived from the query's LIMIT/OFFSET (series.c LIMIT
// pushdown parity — an omitted STOP defaults to 4294967295, so generation
// must stop once the LIMIT is satisfied).
//
// The planning fields (OrderBy..RefAllColumns) feed prepare-time xBestIndex
// planning via BuildVtabIndexInfo (where.c allocateIndexInfo parity).
type VtabScanOptions struct {
	Where         sql.Expr
	JoinOn        sql.Expr
	TableName     string
	OuterRow      RowMap
	JoinPlanAware *bool // materializer reports whether instance implements PlanBestIndexer
	// DistinctCols holds the DISTINCT's select-list expressions (where.c's
	// pDistinct): the WHERE_DISTINCTBY parity offers them as the ordering
	// candidates to xBestIndex for the DISTINCT scans without a statement
	// ORDER BY (select.c:8616's WhereBegin passes pDistinct).
	DistinctCols []sql.Expr
	// GroupByOrderConsumed, when non-nil, is filled by the vtab scan when
	// its ORDER BY was consumed (the WHERE_GROUPBY parity: the offered
	// terms are the GROUP BY's) — the aggregate scan delivers the rows in
	// group order, so the group phase preserves the scan order instead of
	// re-sorting the keys (select.c's streaming aggregate over a consumed
	// ORDER BY).
	GroupByOrderConsumed *bool
	// LeftJoinInner marks the scan as the INNER side of a LEFT JOIN: the
	// WHERE's IS/IS-NULL terms anchored on the scan's own table are the
	// LEFT JOIN's null-row match tests and must NOT be offered to
	// xBestIndex (where.c:1453's TERM_VNULL skip — the term stays in the
	// residual WHERE so the row matching is unchanged; measured against
	// the oracle on bestindex6-1.2/1.3: C's clist holds only the ON
	// constraint, so the proc's %iCons% placeholder indexes line up with
	// the compact xFilter argv).
	LeftJoinInner bool
	MaxRows       int64 // -1 = unlimited
	// Residual, when non-nil, is filled in by the materializer with the
	// WHERE clause that remains after constraints the virtual table consumed
	// are omitted (series.c argvConsumed/omit parity).
	Residual *sql.Expr
	// SyntheticOrigins maps the split row-value constraint terms (the
	// synthetic per-element BinaryOps BuildVtabIndexInfo offers for
	// `(a, b) = (9, 10)`) back to the ORIGINAL conjunct: omitting every
	// split term omits the whole row-value comparison from the residual
	// (wherecode.c omits the original term its splits came from).
	SyntheticOrigins map[sql.Expr]sql.Expr

	// OrderBy is the query's ORDER BY terms; GroupBy the GROUP BY
	// expressions; Having the HAVING expression; Distinct the DISTINCT flag;
	// HasAggregate is true when any aggregate function appears in the select
	// list or HAVING (where.c allocateIndexInfo reads all of these to build
	// sqlite3_index_info's aOrderBy + the sqlite3_vtab_distinct hint).
	OrderBy      []sql.OrderByTerm
	GroupBy      []sql.Expr
	Having       sql.Expr
	Distinct     bool
	HasAggregate bool
	// Limit/Offset are the LIMIT/OFFSET expressions (nil = absent), offered
	// to xBestIndex as auxiliary constraints by sqlite3WhereAddLimit
	// (whereexpr.c:1652).
	Limit  sql.Expr
	Offset sql.Expr
	// ColUsed is a direct bitmask of vtab columns referenced by the
	// statement (bit i = column i of the vtab's declared order, bit 62 =
	// column >=62 or rowid; sqlite3 colUsed semantics). Zero means
	// "not computed" — BuildVtabIndexInfo then derives the mask from
	// RefColumnNames/RefAllColumns.
	ColUsed uint64
	// RefColumnNames lists every column name referenced by the statement for
	// this vtab (unqualified names collected from select list/WHERE/ORDER BY/
	// GROUP BY/HAVING; unresolved names included — the planner intersects
	// them with the declared columns to build colUsed).
	RefColumnNames []string
	// ConsumedOperators, when non-nil, collects the WHERE conjuncts a module
	// reported as consumed (xBestIndex aConstraintUsage[].omit = 1): the vtab
	// scan drops them from the residual WHERE instead of re-checking them.
	ConsumedOperators map[sql.Expr]bool
	// RefAllColumns is true when the statement projects a wildcard for the
	// vtab (SELECT * / SELECT t.*), meaning every declared column is used
	// (sqlite3 colUsed: * expansion marks all bits).
	RefAllColumns bool
}

// SelectContext is the capability interface SELECT execution needs from the
// execution engine. The Engine in internal/exec implements it; the
// SelectEngine depends on this interface rather than on the concrete engine
// type (Dependency Inversion).
type SelectContext interface {
	// MarkStatsUsed records planner dependence on non-unique statistics for a table.
	MarkStatsUsed(table string)
	// RecordFullScanSteps / RecordSortOp feed SQLite's statement-status
	// counters (SQLITE_STMTSTATUS_FULLSCAN_STEP / SQLITE_STMTSTATUS_SORT),
	// which the testfixture reads through `db status step` / `db status sort`.
	RecordFullScanSteps(n int)
	RecordSortOp()
	// IncSearchCount feeds SQLITE_TEST's sqlite3_search_count (vdbe.c: +1
	// per seek and per successful cursor positioning, −1 per sorter open);
	// where8.test's execsql_status2 reads it as a fourth element.
	IncSearchCount(n int64)
	// SetScanRowOffsets records the current scan row's b-tree payload
	// offsets (sqlite_offset's OP_Offset sources; see ExprContext
	// .ScanRowOffsets). Called per row by the scan paths and at scan
	// boundaries with the outer scan's saved values.
	SetScanRowOffsets(table int64, tableOK bool, index int64, indexOK bool, indexCols map[string]bool)
	// ScanRowOffsets / ScanIndexColumns read back the recorded offsets so a
	// table-row fetch inside an index-driven scan can layer the table source
	// under the index source without losing it.
	ScanRowOffsets() (table int64, tableOK bool, index int64, indexOK bool)
	ScanIndexColumns() map[string]bool
	// Engine resources.
	Functions() *function.Registry
	Schema() *schema.Manager
	// InvalidateStat1Memo retires the cached sqlite_stat1 rows (ANALYZE
	// sqlite_master's loadAnalysis reload: re-read the stats without
	// re-computing them).
	InvalidateStat1Memo()
	Pager() *pager.Pager
	MainDB() *DatabaseContext
	VTables() *vtab.Registry
	FullColumnNames() bool
	ShortColumnNames() bool
	FTSTables() map[string]*fts.FTS3Table
	FTS5Tables() map[string]*fts5.Table
	// SetFTS5Aux / ClearFTS5Aux drive the fts5 auxiliary-function context of
	// the current fts5 SELECT (bm25/highlight/snippet evaluation).
	SetFTS5Aux(table string, aq *fts5.AuxQuery)
	ClearFTS5Aux()
	// FTS5Aux returns the active aux context's table name ("" when no fts5
	// scan is in flight) and its query.
	FTS5Aux() (string, *fts5.AuxQuery)
	// EnterAuxAggArg marks one aggregate-argument evaluation as in flight
	// (C's TK_AGG_COLUMN: fts5 aux overloads do not apply there); the
	// returned function restores the previous depth.
	EnterAuxAggArg() func()
	Expr() *execexpr.Evaluator
	// ColumnLimit returns the runtime SQLITE_LIMIT_COLUMN value (used by
	// CREATE TABLE column counts and ORDER BY/GROUP BY term counts).
	ColumnLimit() int

	// CompoundSelectLimit returns the runtime SQLITE_LIMIT_COMPOUND_SELECT
	// value (the maximum number of terms in a compound SELECT chain).
	CompoundSelectLimit() int

	// SkipScanEnabled reports whether the skip-scan query optimization is on.
	// Mirrors SQLite's SQLITE_SkipScan optimization_control bit. Used by the
	// query planner's skip-scan detection.
	SkipScanEnabled() bool

	// Trigger/DML context for SELECT-time trigger validation.
	TriggerOldRow() Row
	TriggerNewRow() Row
	TriggerDepth() int
	CurrentDMLCtx() *DatabaseContext

	// Schema lookup.
	FindTable(name string) (*schema.Entry, *DatabaseContext, error)
	FindView(name string) (*schema.Entry, *DatabaseContext, error)
	ParseColumnDefs(tableName, createSQL string) []sql.ColumnDef
	TableConstraints(tableName, createSQL string) []sql.TableConstraint
	TableHasColumn(tableName, colName string) bool
	UniqueIndexColumns(tableName string) []UniqueIndexDef
	WithoutRowidPKColumns(tableName string, tableEntry *schema.Entry, colDefs []sql.ColumnDef, xinfo bool) []IndexPragmaColumn

	// FKChildScans returns one entry per FOREIGN KEY constraint referencing
	// the given parent table: the child table plus the constrained child
	// columns (used by EXPLAIN QUERY PLAN to plan the FK-check scans SQLite
	// generates for a parent DELETE/UPDATE — fkey.c fkScanChildren).
	FKChildScans(tableName string) []FKChildScan

	// Expression evaluation (delegates to the execexpr Evaluator).
	EvalExpr(expr sql.Expr, row Row) (interface{}, error)
	EvalFuncCall(f *sql.FuncCall, row Row) (interface{}, error)
	EvalBool(expr sql.Expr, row Row) (bool, error)
	EvalSubquery(v *sql.Subquery, row Row) (interface{}, error)
	CompareValuesCollate(a, b interface{}, collation string) int
	CompareValuesWithCollate(left, right interface{}) int
	CheckCollationString(name string) error

	// QPSG reports SQLITE_DBCONFIG_ENABLE_QPSG: with the guarantee active
	// the LIKE optimization must not read bound-parameter patterns.
	QPSG() bool

	// TCLParam resolves a $name / $::name parameter against the TCL
	// variable table (the sqlite3 TCL driver binds TCL variables as SQL
	// parameters); see execexpr.ExprContext.TCLParam.
	TCLParam(name string) (string, bool)

	// Table access.
	TableBTree(tableName string, schemaRoot uint32, isTable bool) *btree.BTree
	TableBTreeForName(tableName string, schemaRoot uint32, isTable bool) *btree.BTree
	TableBTreePg(pg *pager.Pager, tableName string, schemaRoot uint32, isTable bool) *btree.BTree
	VirtualTableRows(entry *schema.Entry, bound int64, input string, hasInput bool) ([][]interface{}, error)
	// MaterializeCorrelatedVTab materializes an input-constrained virtual table
	// per left row: for each left row, the value of leftColName becomes the
	// vtab's input constraint (fts3tokenize in a join — fts3tok1 1.13.2).
	// Returns the column defs, one row map per vtab row, and for each row map
	// the index of the left row that produced it.
	MaterializeCorrelatedVTab(entry *schema.Entry, leftColName string, leftRows []RowMap) ([]sql.ColumnDef, []RowMap, []int, error)
	ExecFTSSelect(s *sql.SelectStmt, tableEntry *schema.Entry, ftsTable *fts.FTS3Table, colDefs []sql.ColumnDef) *Result

	// Materialized table-valued sources (PRAGMA functions, table-valued funcs).
	ExecPragmaTableValued(s *sql.SelectStmt) *Result
	MaterializePragmaTable(ref sql.TableRef) ([]sql.ColumnDef, [][]interface{}, error)
	MaterializeVtabTableFunc(ref sql.TableRef, opts VtabScanOptions) ([]sql.ColumnDef, [][]interface{}, []int64, error)
	// TryMaterializeEponymousVtab resolves a bare FROM reference to an
	// eponymous-only module's implicit table (FROM generate_series WHERE
	// start=...). handled is false when the name is not an eponymous module.
	TryMaterializeEponymousVtab(ref sql.TableRef, opts VtabScanOptions) (colDefs []sql.ColumnDef, rows [][]interface{}, rowids []int64, err error, handled bool)
	// MaterializeCreatedVTab materializes a CREATE VIRTUAL TABLE entry's
	// rows for SELECT (RootPage 0 + stored SQL naming a registered module,
	// e.g. csv). ok is false when the name is not such a table.
	MaterializeCreatedVTab(name string, opts VtabScanOptions) (colDefs []sql.ColumnDef, rows [][]interface{}, rowids []int64, err error, ok bool)
	// MayScanCreatedVTab reports whether name could take the
	// MaterializeCreatedVTab path: it applies exactly that function's
	// eligibility early-outs (schema entry present, RootPage 0, module kind
	// not scan-blocked, stored SQL naming a vtab/echo module) without
	// materializing anything. FROM dispatch probes it before building scan
	// options, so ordinary tables never pay the speculative reference
	// collection.
	MayScanCreatedVTab(name string) bool
	// MaterializeCreatedVTabFunc materializes a FROM <created-vtab>(args...)
	// reference: each argument binds to the next HIDDEN column as an
	// equality constraint (SQLite's vtab table-valued form). ok is false
	// when the name is not a created vtab.
	MaterializeCreatedVTabFunc(ref sql.TableRef, opts VtabScanOptions) (colDefs []sql.ColumnDef, rows [][]interface{}, rowids []int64, err error, ok bool)
	// VtabPlanInstance resolves a created virtual table (CREATE VIRTUAL TABLE
	// schema entry, RootPage 0) to a representative instance plus its declared
	// column names, for prepare-time xBestIndex calls (EQP parity,
	// wherecode.c). ok is false when name is not a created vtab.
	VtabPlanInstance(name string) (vt vtab.VirtualTable, columns []string, ok bool)
	// EchoJoinBestIndexPlan runs the echo module's xBestIndex for a join
	// operand: the join's effective ON terms are the constraints offered
	// (where.c offers ON + WHERE terms per table). A claimed unusable
	// constraint reports "<name>.xBestIndex malfunction". ok is false when
	// name is not an echo vtab.
	EchoJoinBestIndexPlan(name string, on sql.Expr) (err error, ok bool)
	// WithoutRowidVTab reports whether the named created virtual table's
	// stored schema declares WITHOUT ROWID (rowid references are errors).
	WithoutRowidVTab(name string) bool
	// MaterializeVtabTableFuncInRow materializes a table-valued vtab function
	// with its argument expressions evaluated against the given outer row
	// (correlated FROM-TVF inside a subquery, e.g.
	// EXISTS(SELECT 1 FROM json_each(t1.json,'$.items'))).
	MaterializeVtabTableFuncInRow(ref sql.TableRef, row Row) ([]sql.ColumnDef, [][]interface{}, error)
	// MaterializeCorrelatedVTabFunc materializes a table-valued vtab function
	// whose arguments reference left-side columns (e.g. json_each(t.json))
	// once per left row, returning the column defs, the concatenated right
	// rows, and the index of the left row for each right row. The join's
	// WHERE clause is supplied so conjuncts referencing only outer-side
	// columns gate materialization per row (sqlite WHERE pushdown parity:
	// json102-1011 relies on json_valid(user.phone) filtering rows BEFORE
	// json_each runs on them).
	MaterializeCorrelatedVTabFunc(ref sql.TableRef, leftRows []RowMap, where sql.Expr) ([]sql.ColumnDef, []RowMap, []int, error)
	MaterializeCorrelatedPragma(ref sql.TableRef, leftRows []RowMap) ([]sql.ColumnDef, []RowMap, []int, error)

	// View column helpers.
	ViewColumnDefs(viewEntry *schema.Entry) ([]sql.ColumnDef, error)
	ViewColumnDefsFromSelect(sel *sql.SelectStmt) []sql.ColumnDef
	ViewColumnNames(sel *sql.SelectStmt) []string

	// OR-index optimization.
	PlanOrIndexScan(where sql.Expr, tableName string, colDefs []sql.ColumnDef, ctx *DatabaseContext) ([]OrBranchPlan, bool)
	ExecSelectWithOrPlan(s *sql.SelectStmt, tableEntry *schema.Entry, dbCtx *DatabaseContext, colDefs []sql.ColumnDef, branches []OrBranchPlan) *Result
	// ExecSelectWithOrPlanRows runs the OR plan and returns the raw
	// branch-order rows and full row maps without finalizing — the join
	// base loop's row source (the join pipeline owns the statement-level
	// aggregate/finalize handling).
	ExecSelectWithOrPlanRows(s *sql.SelectStmt, tableEntry *schema.Entry, dbCtx *DatabaseContext, colDefs []sql.ColumnDef, branches []OrBranchPlan) ([][]interface{}, []RowMap, error)

	// Validation helpers.
	ValidateIndexedBy(tableEntry *schema.Entry, indexName string, s *sql.SelectStmt) error
	ValidateNoRaiseOutsideTrigger(stmt sql.Stmt) error

	// Progress handler.
	CheckProgress() error

	// Index introspection.
	IndexColumnCount(idxName string) int
	ParseIndexColumns(sqlStr string) []string
	HasWithoutRowidKeyword(upperSQL string) bool
	// TableIsWithoutRowidEntry reports whether the table entry's CREATE SQL
	// declares WITHOUT ROWID (the HasWithoutRowidKeyword check over the
	// entry's SQL), memoized per engine on the entry identity — the SQL of a
	// schema entry is immutable, and DDL replaces the entry object, so the
	// memo cannot go stale. Hot paths call this several times per statement;
	// the direct form re-upper-cases the whole CREATE text each time.
	TableIsWithoutRowidEntry(entry *schema.Entry) bool
	CaseSensitiveLike() bool
	SchemaFunctionSafe(name string) bool

	// Statement settings.
	ReverseUnordered() bool
	ExprDepthLimit() int
	RecursiveCTELimit() int
}

// SelectEngine executes SELECT statements. It composes the SELECT sub-concerns
// (join execution, aggregate evaluation, clause validation, table scanning,
// query planning) and owns the query-state fields that the Engine previously
// carried on itself.
type SelectEngine struct {
	ctx         SelectContext
	rowCallback func([]interface{}) (bool, error)

	// Sub-executors composing this engine (SOLID-03..08). They share this
	// SelectEngine so inter-concern calls resolve through promoted methods.
	joins    JoinExecutor
	aggs     AggregateEvaluator
	validate SelectValidator
	scan     TableScanner
	planner  QueryPlanner

	// Query-state fields extracted from Engine (SOLID-14): correlated
	// subquery resolution, CTE scopes, alias resolution, view expansion.
	outerRow      Row      // outer query row for correlated subquery resolution
	outerRowStack []Row    // stack of enclosing outer rows for multi-level correlation
	outerRows     []RowMap // all outer rows for correlated aggregate evaluation
	// outerRowsSrc, when non-nil, holds a positional outer-row set (a GROUP
	// BY group the aggregate pass is evaluating over). OuterRows()
	// materializes its maps on first read and caches them in
	// outerRowsMaps, so a positional group pays nothing unless a correlated
	// consumer actually reads the set.
	outerRowsSrc  []Row
	outerRowsMaps []RowMap
	aliasStack    []map[string]sql.Expr // output-column alias maps from enclosing SELECTs (innermost last)
	// obCollationResolver resolves a column reference's schema-declared
	// collation while an ORDER BY sort runs (set by sortRowsWithMaps from
	// the SELECT's FROM clause; nil outside sorting).
	obCollationResolver func(sql.ColumnRef) string
	// obSortPlan is the once-per-sort ORDER BY comparator plan (see
	// select_order_plan.go): rebuilt by resolveOrderByOrdinalTerms for the
	// sort that immediately follows, bound to that sort's term/row-map slice
	// identities, and ignored by any other lessRows caller.
	obSortPlan *obSortPlan
	// seekCI* memoizes the rowid-seek path's column-name→slot index
	// (seekColIndexFor in rowid_seek.go): schema-fingerprint + colDefs-slice
	// identity guarded, rebuilt on DDL. The map is read-only after build.
	seekCIFingerprint uint64
	seekCIDefs        *sql.ColumnDef
	seekCILen         int
	seekCICache       map[string]int
	// collMap* memoizes the WHERE-collation name→collation map
	// (collationMapFor in select_expr.go): the same schema-fingerprint +
	// colDefs-slice-identity guard as seekCI*. Read-only after build.
	collMapFingerprint uint64
	collMapDefs        *sql.ColumnDef
	collMapLen         int
	collMapCache       map[string]string
	// colNamesMemo* memoizes the result-column name lists of bare-reference
	// projections (buildColumnNames in select_point_memo.go): schema
	// fingerprint + template-shared slices identity guarded, flushed on DDL
	// and at a small entry cap. A hit returns a fresh copy; only the
	// recomputation disappears.
	colNamesMemoFP uint64
	colNamesMemo   map[colNamesMemoKey][]string
	// seekKI* memoizes indexSeekKeyInfo's KeyInfo for the current schema
	// fingerprint (a pure function of the driving index's CREATE INDEX text
	// and the table's column definitions): the seek path rebuilt it per
	// statement — indexColumnCollation re-parsed the DDL per key column —
	// which was 13-15% of an indexed-select's engine window (the execdml
	// ikiKeyInfo slot's SELECT-side counterpart).
	seekKIFP    uint64
	seekKITable string
	seekKIName  string
	seekKI      *btree.KeyInfo
	// stat1* caches the decoded sqlite_stat1 rows for the current schema
	// fingerprint: forEachStat1Row's callers re-found the table and
	// re-decoded every row per statement (4 probe misses + error
	// allocations per indexed-select when ANALYZE never ran — 16-19% of the
	// engine window). A successful ANALYZE bumps the cookie (analyze.c's
	// OP_SetCookie parity), retiring the rows; InvalidateStat1Memo is the
	// ANALYZE sqlite_master reload (analyze.c's loadAnalysis: re-read the
	// stats WITHOUT re-computing — analyzeC's hand-edited stat rows must
	// become visible).
	stat1FP   uint64
	stat1Rows []*storage.Record
	// colRefMap* memoizes the lowercased column-name set the column-reference
	// validator resolves against (colRefNameMapFor in
	// select_agg_validate_part2.go): the same fingerprint + colDefs-identity
	// guard as collMap*. Read-only after build.
	colRefMapFP    uint64
	colRefMapDefs  *sql.ColumnDef
	colRefMapLen   int
	colRefMapCache map[string]bool
	// prevalidateMemo* memoizes the pre-scan validation verdict of a
	// real-table SELECT (cachedPrevalidateChecks in select_exec.go), keyed by
	// the statement's template-shared AST node and guarded by the schema
	// fingerprint — the seekCI*/colRefMap* pattern. Gated to the
	// runtime-independent execution form (no outer rows, no alias scopes, no
	// compound-member context, no trigger depth), the checks' verdicts depend
	// only on statement structure and schema, so a template clone revisited
	// under the same schema skips the whole-statement column walks. The map
	// RETAINS the keyed statement ASTs (a dead pointer's address must never
	// be served for a different statement), so the entry count is capped and
	// the map recycled wholesale past the cap.
	prevalidateMemoFP uint64
	prevalidateMemo   map[*sql.SelectStmt]prevalidateMemoEntry
	// shapeStable reports whether the statement ABOUT TO EXECUTE carries a
	// template-STABLE AST pointer: the slot-path live clone (one persistent
	// clone per (template, exec depth), literal leaves rewritten in place),
	// the exact-text statement cache, or a fresh parse (retained by the
	// cache). Only stable pointers may key shape-verdict memos
	// (prevalidateMemo* and the R9 shape memo family): the COW scratch clone
	// recycles per-exec-depth structs across TEMPLATES, so a recycled
	// address would alias a stale verdict for a different statement. The
	// exec engine sets it per statement at prepare time (clone_scratch.go
	// owns the identity discipline); every memo consult in this package
	// gates on it.
	shapeStable bool
	// shapeMemo* memoizes the per-template SELECT shape verdicts
	// (select_shape_memo.go): pre-dispatch validation, row-map requirement,
	// aggregate presence, bare-reference projection, and the rowid-seek
	// equality shape. Keyed by the template-stable statement pointer and
	// guarded by the schema fingerprint (the prevalidateMemo pattern);
	// flushed on DDL and at the entry cap.
	shapeMemoFP uint64
	shapeMemo   map[*sql.SelectStmt]*selectShapeEntry
	// collOutMemo* memoizes the output-collation lists of bare-reference
	// single-table projections (outputCollationsBare in
	// select_point_memo.go): fingerprint + template-shared columns-slice
	// guarded, flushed on DDL and at the name memo's entry cap. A hit returns
	// a fresh copy.
	collOutFP   uint64
	collOutMemo map[collOutMemoKey][]string
	// bareRefPlan* memoizes the point fetch's direct slot projection plan
	// (bareRefSlotsFor in rowid_seek.go): per output column, the StructRow
	// slot its bare reference reads. The same schema-fingerprint +
	// template-shared-slice identity guard as colNamesMemo* (a changed
	// projection, a different table, or DDL never collides), flushed at the
	// name memo's entry cap. The resolved slot list is read-only after build
	// and shared across statements — the per-statement output row copies the
	// values out.
	bareRefPlanFP    uint64
	bareRefPlanMemo  map[bareRefPlanKey][]int
	cteScopes        [][]sql.CTEDef           // CTE scopes from enclosing statements (innermost last)
	resolvingCTEs    map[*sql.SelectStmt]bool // CTE bodies currently being resolved (circular reference detection); keyed by the CTE body AST so a same-named inner WITH shadow is a different CTE
	currentScanTable string                   // table name being scanned (for qualified column resolution)
	// forceScanRowMaps makes selectNeedsRowMapsCached answer true: the join
	// base-seek reuses the single-table seek executors on a statement copy
	// whose Joins slice is stripped (their shape gates), but the join
	// pipeline consumes FULL row maps for every base row.
	forceScanRowMaps bool
	// suppressFullScanCounter silences the scan's FULLSCAN_STEP / search
	// counter contributions: a derived-table join operand's materialization
	// scan is C's query-flattening target (SELECT * FROM t2 flattens into a
	// plain t2 loop), so no separate scan exists in C's plan to count.
	suppressFullScanCounter bool
	// joinBaseLoop records the loop the join statement's FROM table actually
	// ran (joinBaseScanRows): C's WhereLoop for the outermost path slot, the
	// input of the join ORDER BY delivery analysis. nil outside a join
	// statement's execution (a plain single-table scan still records
	// loopNone when the delivery claim is computed).
	joinBaseLoop *joinDeliveryLoop
	// joinDelivery carries the join ORDER BY delivery verdict (the
	// wherePathSatisfiesOrderBy port) and the per-operand inner picks the
	// executor must honor for the rows to emerge in the delivered order.
	// Computed once per join statement before the join pipeline runs.
	joinDelivery *joinDeliveryPlan
	// joinInnerPick is the delivery pick of the join operand currently
	// being materialized (consumed by materializeTableJoin to permute the
	// operand's rows into the pick's index order).
	joinInnerPick *joinInnerPick
	// stmtOperandTokens/stmtOperandCols carry the current statement's FROM
	// scope (the operand tokens and the union of their column names): a
	// column reference resolving inside this scope is a join sibling's
	// column — never a correlated bound. nil outside the statements that
	// set it (the correlated-bound check keeps its conservative fallback).
	stmtOperandTokens []string
	stmtOperandCols   map[string]bool
	resolvingViews    map[string]bool  // tracks views currently being resolved (circular reference detection)
	viewRefCounts     map[string]int   // FROM-term references per view within one statement (select.c Table.nTabRef, 0xffff cap)
	viewRefDepth      int              // >0 while a top-level SELECT using view reference counting is executing
	schemaPin         *DatabaseContext // view-body name resolution pin
	expandingTempView bool             // expanding a TEMP-schema view body
	expandingView     bool             // expanding any view body
	// derivedScope is set while executing the body of a parenthesized JOIN
	// group / derived table (parse.y "LP seltablist RP" → SF_NestedFrom).
	// Those subqueries are non-lateral: expressions inside — including TVF
	// arguments — cannot reference the enclosing query's tables
	// (tabfunc01-1420). Correlated EXISTS/scalar subqueries keep normal
	// outer-visibility rules.
	derivedScope bool
	// viewOuterStmt, when non-nil, is the statement expanding a view whose
	// body is about to execute; the freshly parsed body consumes it to
	// apply the omit-unused-subquery-column optimization
	// (disableUnusedSubqueryColumns) and clears it, so a body that itself
	// expands another view does not inherit stale usage.
	viewOuterStmt  *sql.SelectStmt
	viewOuterQuals []string
	// aggRowMaps, when non-nil, holds the map view of the row set an
	// aggregate query is evaluating over. Nested aggregate functions (e.g.
	// round(avg(x),2)) resolve through it instead of evaluating per-row.
	// aggRows is the positional form of the same set: exactly one of the
	// two is non-nil at a time, and AggRowMaps() materializes the maps from
	// aggRows on first read (a positional group's rows only pay for maps
	// when a nested aggregate actually resolves through them).
	aggRowMaps  []RowMap
	aggRows     []Row
	aggCallRows map[*sql.FuncCall][]RowMap
	// aggPendingErr captures an aggregate Step failure (e.g. zipfile's
	// "out of memory") raised while the aggregate was evaluated inside a
	// wrapping scalar expression, whose plumbing may not thread the error.
	// The enclosing SELECT finalization promotes it to the statement error.
	aggPendingErr error
	// aggArgScratch is a depth-indexed pool of reusable aggregate-argument
	// buffers (evalAggCallArgs): one slot per nesting level so a nested
	// aggregate evaluation (subquery / eval() UDF inside an aggregate
	// argument) never clobbers an enclosing level's in-flight args. Buffers
	// carry no state between uses — every slot is rewritten per call.
	aggArgScratch     [][]interface{}
	aggArgScratchNest int
	// groupKeyBufs mirrors aggArgScratch for GROUP BY key computation
	// (computeGroupByKeyValues); partitionByGroupKey clones the values it
	// retains for new groups.
	groupKeyBufs    []groupKeyBufs
	groupKeyBufNest int
	// windowGroupOutputs, when non-nil, holds the GROUP BY output column names
	// during the window pass over group rows. Window arguments that match an
	// output column (e.g. sum(sum(b)) OVER ... where the inner sum(b) is the
	// group aggregate) resolve from the row map value instead of being
	// re-aggregated, and nested-aggregate rejection is skipped.
	windowGroupOutputs []string
	// windowGroupCols mirrors the SELECT columns during the GROUP BY window
	// pass so window args resolve by alias (e.g. max(max(z)) OVER ... where
	// the inner max(z) is aliased m).
	windowGroupCols []sql.SelectColumn
	// inCompoundMember is true while executing a SELECT member of a compound
	// query (UNION/INTERSECT/EXCEPT), used by validation and aggregate checks.
	inCompoundMember bool
	// selectDepth is the current SELECT nesting depth (1 = top-level statement).
	selectDepth int
	// stmtMemoGen is the per-invocation generation for the pure-AST memos
	// below (hasWin*/affScan*): bumped at every execSelect entry, so a memo
	// entry can only be served to the SAME execSelect invocation — no
	// cross-statement or outer/subquery aliasing through recycled clone
	// scratch addresses. The memos answer pure functions of the statement
	// AST (and immutable schema-derived colDefs) that the aggregate/window
	// dispatch re-asks several times per execution.
	stmtMemoGen uint64
	// hasWin* memoizes selectHasWindowFuncs for the current invocation's
	// output-column slice.
	hasWinGen  uint64
	hasWinCols *sql.SelectColumn
	hasWinLen  int
	hasWinVal  bool
	// affScan* memoizes scanTableAffinityCols for the current invocation.
	affGen      uint64
	affStmt     *sql.SelectStmt
	affDefs     *sql.ColumnDef
	affDefsLen  int
	affNeedMaps bool
	affRes      map[string]bool
	// affScratch/seekRefScratch hold one recycled affinityCollector per
	// selectDepth (affCollectorFor): the statement's affinity-reference set
	// and the point fetch's projection-reference set each build a fresh
	// name map per statement; recycling the collector (and its map buckets)
	// per nesting level removes the per-statement bucket churn. Slots make
	// the reuse aliasing-safe: a nested SELECT (subquery / view body /
	// trigger-body statement) executes at a deeper selectDepth, so it can
	// never clear a map an enclosing statement's scan is still reading, and
	// a slot is only reset when its own depth's previous statement has
	// returned (single-goroutine per connection).
	affScratch     []*affinityCollector
	seekRefScratch []*affinityCollector
	// seekRowScratch/seekSRowScratch are the point fetch's per-selectDepth
	// decode buffers (fetchSeekStructRow): the values slice and StructRow a
	// rowid-pinned SELECT fills once per statement. Reset-on-acquire (all
	// slots nil), consumption-before-release (the row's consumers copy the
	// values out — bare-ref output, star append, buildOutputRow, row maps,
	// aggregate steps), and depth slots for nested SELECT re-entry are the
	// same discipline as affScratch; the analysis struct + conjunct slice
	// (seekAnalysisScratch/seekConjScratch) follow it for the seek plan.
	seekRowScratch  [][]interface{}
	seekSRowScratch []*StructRow
	seekIPKScratch  [][]int
	// resultFrames is the SELECT result-struct pool: one slot array per
	// statement frame (the engine's execDepth, tagged per Exec entry via
	// SetResultFrame), each indexed by selectDepth. Two coordinates, because
	// a nested engine.Exec (vtab module shadow SQL, eval() UDFs, trigger
	// statements) restarts selectDepth at 1 while its caller still iterates
	// its OWN pooled result — execdml's insert-select write loop holds the
	// source SELECT's result across the per-row vtab writes (the rtreeE
	// INSERT INTO rt2 SELECT corruption). See pooledSelectResult in
	// select_exec.go. Frame 0 serves entries that bypass the engine's Exec.
	resultFrames        [][]*Result
	resultFrame         int
	seekAnalysisScratch []*rowidSeekAnalysis
	seekConjScratch     [][]sql.Expr
	// resultTooWide flags that a SELECT in the current statement expanded to
	// more result columns than SQLITE_LIMIT_COLUMN (consumed at finalize).
	resultTooWide bool
	// starNoSuchTable records the table qualifier of a t.* star that names no
	// visible FROM/JOIN operand (consumed at execSelect's return paths with
	// "no such table: tX" — select1-6.44a/6.44b).
	starNoSuchTable string
	// nestDepth is the current view/subquery nesting depth.
	nestDepth int
	// usingAutoIndex tracks whether an ephemeral index is being used (for EQP).
	usingAutoIndex bool
	// explainVtabBusy guards vtabExplainPlan against re-entry while a
	// module's BestIndexPlan runs (xBestIndex is a prepare-time contract and
	// must not execute SQL); a nested EQP request during the plan call
	// degrades to the plain SCAN fallback instead of recursing.
	explainVtabBusy bool
	// vtabExplainOrderConsumed: the last explain-path xBestIndex's
	// OrderByConsumed (the vtab node's loop flag reads it right after).
	vtabExplainOrderConsumed bool
	// vtabGroupByOrderConsumed: the statement's vtab scan consumed its
	// ORDER BY (= the GROUP BY's terms, the WHERE_GROUPBY parity), so the
	// aggregate group phase preserves the scan order (the streaming
	// aggregate over a consumed ORDER BY) instead of re-sorting the keys.
	// Set-and-read within one statement's execution.
	vtabGroupByOrderConsumed bool
	// subqSeq is a monotonic counter for synthetic derived-table names (_subqN).
	subqSeq int
}

// AggRowMaps returns aggregate row maps for the current aggregate context.
// Positional rows are materialized and cached on first read.
func (e *SelectEngine) AggRowMaps() []RowMap {
	if e.aggRowMaps != nil || e.aggRows == nil {
		return e.aggRowMaps
	}
	e.aggRowMaps = rowsToRowMaps(e.aggRows)
	return e.aggRowMaps
}

// AggRowMapsForCall returns rows assigned to fn, falling back to current context.
func (e *SelectEngine) AggRowMapsForCall(fn *sql.FuncCall) []RowMap {
	if rows, ok := e.aggCallRows[fn]; ok {
		return rows
	}
	return e.AggRowMaps()
}

func (e *SelectEngine) setAggCallRows(rows map[*sql.FuncCall][]RowMap) {
	e.aggCallRows = rows
}

// setAggRowMaps records a map-backed aggregate row set (clearing any
// positional form).
func (e *SelectEngine) setAggRowMaps(maps []RowMap) {
	e.aggRowMaps = maps
	e.aggRows = nil
}

// setAggRows records a positional aggregate row set (clearing any map form).
func (e *SelectEngine) setAggRows(rows []Row) {
	e.aggRows = rows
	e.aggRowMaps = nil
}

// clearAggRowState drops aggregate row state at statement teardown.
func (e *SelectEngine) clearAggRowState() {
	e.aggRowMaps = nil
	e.aggRows = nil
	e.aggCallRows = nil
}

// OuterRows returns the outer-row set for correlated aggregate evaluation.
// A set parked positionally (setOuterRowsFromRows) materializes its maps on
// this first read.
func (e *SelectEngine) OuterRows() []RowMap {
	if e.outerRows != nil {
		return e.outerRows
	}
	if e.outerRowsSrc == nil {
		return nil
	}
	if e.outerRowsMaps == nil {
		e.outerRowsMaps = rowsToRowMaps(e.outerRowsSrc)
	}
	return e.outerRowsMaps
}

// setOuterRowMaps records a map-backed outer-row set.
func (e *SelectEngine) setOuterRowMaps(maps []RowMap) {
	e.outerRows = maps
	e.outerRowsSrc = nil
	e.outerRowsMaps = nil
}

// setOuterRowsFromRows records a positional outer-row set; OuterRows()
// materializes its maps lazily.
func (e *SelectEngine) setOuterRowsFromRows(rows []Row) {
	e.outerRows = nil
	e.outerRowsSrc = rows
	e.outerRowsMaps = nil
}

// restoreOuterRows restores a previously read OuterRows() value.
func (e *SelectEngine) restoreOuterRows(prev []RowMap) {
	e.setOuterRowMaps(prev)
}

// PushOuterRow pushes a correlated outer row onto the outer-row stack.
func (e *SelectEngine) PushOuterRow(row Row) {
	e.outerRowStack = append(e.outerRowStack, e.outerRow)
	e.outerRow = row
}

// PopOuterRow pops the most recent correlated outer row.
func (e *SelectEngine) PopOuterRow() {
	n := len(e.outerRowStack)
	if n == 0 {
		e.outerRow = nil
		return
	}
	e.outerRow = e.outerRowStack[n-1]
	e.outerRowStack = e.outerRowStack[:n-1]
}

// OuterRowsForResolution returns the stack of enclosing outer rows for
// multi-level correlation resolution (innermost last).
func (e *SelectEngine) OuterRowsForResolution() []Row {
	rows := make([]Row, 0, len(e.outerRowStack)+1)
	if e.outerRow != nil {
		rows = append(rows, e.outerRow)
	}
	for i := len(e.outerRowStack) - 1; i >= 0; i-- {
		rows = append(rows, e.outerRowStack[i])
	}
	return rows
}

// SetCurrentScanTable sets the table name being scanned (for qualified column
// resolution during DML and SELECT execution).
// SelectRowMapsForced reports the forceScanRowMaps flag: the join base-seek
// (seek/OR-plan row sources on a Joins-stripped statement copy) requires
// FULL row maps for every base row — the DML-side needMaps checks must
// honor it (Engine.SelectNeedsRowMaps consults this first).
func (e *SelectEngine) SelectRowMapsForced() bool {
	return e.forceScanRowMaps
}

func (e *SelectEngine) SetCurrentScanTable(name string) {
	e.currentScanTable = name
}

// CurrentScanTable returns the table name being scanned.
func (e *SelectEngine) CurrentScanTable() string {
	return e.currentScanTable
}

// PushCTEScope pushes a CTE scope onto the CTE stack.
func (e *SelectEngine) PushCTEScope(ctes []sql.CTEDef) {
	e.cteScopes = append(e.cteScopes, ctes)
}

// PopCTEScope pops the most recent CTE scope.
func (e *SelectEngine) PopCTEScope() {
	e.cteScopes = e.cteScopes[:len(e.cteScopes)-1]
}

// SetSchemaPin pins unqualified table/view resolution to a single schema
// (view-body name resolution, SQLite sqlite3FixSrcList semantics).
func (e *SelectEngine) SetSchemaPin(pin *DatabaseContext) {
	e.schemaPin = pin
}

// SchemaPin returns the current schema resolution pin (nil when unpinned).
func (e *SelectEngine) SchemaPin() *DatabaseContext {
	return e.schemaPin
}

// NewSelectEngine builds a SELECT engine over the given context.
func NewSelectEngine(ctx SelectContext) *SelectEngine {
	e := &SelectEngine{
		ctx:            ctx,
		resolvingCTEs:  make(map[*sql.SelectStmt]bool),
		resolvingViews: make(map[string]bool),
	}
	e.joins = JoinExecutor{engine: e}
	e.aggs = AggregateEvaluator{engine: e}
	e.validate = SelectValidator{engine: e}
	e.scan = TableScanner{engine: e}
	e.planner = QueryPlanner{engine: e}
	return e
}

// joinExecutor is the join-execution capability (SOLID-03). SelectEngine
// implements it; JoinExecutor is a thin composed facade over it.
type joinExecutor interface {
	execSelectFrom(s *sql.SelectStmt) (*Result, bool)
}

// aggEvaluator is the aggregate-evaluation capability (SOLID-04).
type aggEvaluator interface {
	evalAggregates(s *sql.SelectStmt, rows []Row, colDefs []sql.ColumnDef) *Result
}

// selectValidator is the SELECT-clause validation capability (SOLID-05).
type selectValidator interface {
	validateSelectExprs(s *sql.SelectStmt) error
}

// tableScanner is the table-scanning capability (SOLID-06).
type tableScanner interface {
	execSelectScanPhase(s *sql.SelectStmt, cursor *btree.Cursor, colDefs []sql.ColumnDef, tableEntry *schema.Entry, feed *simpleAggFeed) ([][]interface{}, []RowMap, []Row, error)
}

// queryPlanner is the query-planning capability (SOLID-08).
type queryPlanner interface {
	explainQueryPlanSelect(s *sql.SelectStmt) *Result
}

// Compile-time probes: SelectEngine implements each sub-executor capability,
// and the sub-executor facades expose their concern's public surface (LSP).
var (
	_ joinExecutor    = (*SelectEngine)(nil)
	_ aggEvaluator    = (*SelectEngine)(nil)
	_ selectValidator = (*SelectEngine)(nil)
	_ tableScanner    = (*SelectEngine)(nil)
	_ queryPlanner    = (*SelectEngine)(nil)
)

// ExecSelect executes a SELECT statement and returns its result.
// ResetStatementCorrelatedScope clears the correlated-subquery row scope at
// an engine statement boundary: outerRow/outerRows belong to the ENCLOSING
// select's or DML statement's evaluation, and a stale value carried over from
// a PREVIOUS statement would wrongly enable the correlated modes of FROM-less
// and join-ON validation for this one (insert2-4.1).
func (e *SelectEngine) ResetStatementCorrelatedScope() {
	e.outerRow = nil
	e.outerRows = nil
	e.outerRowsSrc = nil
	e.outerRowsMaps = nil
}

// SetResultFrame tags the statement frame (the engine's execDepth) whose
// selectDepth slot array pooledSelectResult serves. Engine.Exec calls it on
// every entry — root and nested — so a nested execution (vtab module shadow
// SQL, eval() UDFs, trigger statements) lands in its OWN frame while its
// caller's statement keeps its slot for the whole nested execution. Frame 0
// is the default for entries that bypass the engine's Exec.
func (e *SelectEngine) SetResultFrame(frame int) {
	e.resultFrame = frame
}

// SetRowCallback installs a result-row callback for one Engine.ExecEach call.
// The callback is cleared by the caller after statement execution.
func (e *SelectEngine) SetRowCallback(callback func([]interface{}) (bool, error)) {
	e.rowCallback = callback
}

func (e *SelectEngine) ExecSelect(s *sql.SelectStmt) *Result {
	// View reference counting (select.c Table.nTabRef) accumulates across the
	// WHOLE statement expansion — including every UNION branch — and resets
	// when the next top-level statement starts.
	if e.viewRefDepth == 0 {
		e.viewRefCounts = nil
		// Per-statement reset of the deferred qualified-star error flag
		// (same class as resultTooWide): a flag left over by a statement
		// that failed on an earlier error — its replay is skipped by the
		// res.Error == nil guard — must not fail the NEXT statement
		// (misc1-9.1 after misc1-8.2's SELECT t1.*).
		e.starNoSuchTable = ""
		// NOTE: the correlated-subquery row scope (outerRow/outerRows) is
		// NOT reset here — a DML statement sets it for its UPDATE-FROM /
		// SET correlated subqueries before ExecSelect runs, and wiping it
		// would break them (with1-4.3). The statement-boundary reset lives
		// in Engine.Exec (ResetStatementCorrelatedScope).
	}
	e.viewRefDepth++
	defer func() { e.viewRefDepth-- }()
	res := e.execSelect(s)
	if e.rowCallback != nil && e.viewRefDepth == 1 && res.Error == nil {
		callback := e.rowCallback
		e.rowCallback = nil // nested SQL from callback is a separate execution
		for _, row := range res.Rows {
			keepGoing, callbackErr := callback(append([]interface{}(nil), row...))
			if callbackErr != nil {
				return &Result{Error: callbackErr}
			}
			if !keepGoing {
				break
			}
		}
	}
	// The result-width flag (buildColumnNames) must fire on every return
	// path: finalizeSelectResult is bypassed when the FROM clause itself
	// produces the result (ExecFrom over a subquery — sqllimits1-17.0).
	if e.resultTooWide && res.Error == nil {
		e.resultTooWide = false
		return &Result{Error: fmt.Errorf("too many columns in result set")}
	}
	if e.starNoSuchTable != "" && res.Error == nil {
		t := e.starNoSuchTable
		e.starNoSuchTable = ""
		return &Result{Error: fmt.Errorf("no such table: %s", t)}
	}
	return res
}

// ExecSelectView executes a SELECT over a view body and returns its result.
func (e *SelectEngine) ExecSelectView(entry *schema.Entry) *Result {
	return e.execSelectView(entry)
}

// ExecSelectOverMaterialized executes a SELECT over pre-materialized rows.
func (e *SelectEngine) ExecSelectOverMaterialized(s *sql.SelectStmt, colDefs []sql.ColumnDef, rows [][]interface{}) *Result {
	return e.execSelectOverMaterialized(s, colDefs, rows)
}

// ExecExplain executes an EXPLAIN statement.
func (e *SelectEngine) ExecExplain(s *sql.ExplainStmt) *Result {
	return e.execExplain(s)
}

// HandleSelectAggregates runs aggregate processing for a SELECT.
func (e *SelectEngine) HandleSelectAggregates(s *sql.SelectStmt, rowMaps []RowMap, colDefs []sql.ColumnDef) *Result {
	return e.handleSelectAggregates(s, rowMaps, nil, colDefs)
}

// FinalizeSelectResult applies ORDER BY/LIMIT and final column naming.
func (e *SelectEngine) FinalizeSelectResult(result *Result, s *sql.SelectStmt, rowMaps []RowMap) *Result {
	return e.finalizeSelectResult(result, s, rowMaps)
}

// BuildColumnNames builds the result column names for a SELECT.
func (e *SelectEngine) BuildColumnNames(columns []sql.SelectColumn, colDefs []sql.ColumnDef, sel *sql.SelectStmt) []string {
	return e.buildColumnNames(columns, colDefs, sel)
}

// BuildRowMap builds a RowMap from a stored record.
func (e *SelectEngine) BuildRowMap(rec *storage.Record, colDefs []sql.ColumnDef, rowID int64) RowMap {
	return e.buildRowMap(rec, colDefs, rowID)
}

// BuildOutputRow builds one output row from an expression list.
func (e *SelectEngine) BuildOutputRow(columns []sql.SelectColumn, colDefs []sql.ColumnDef, row Row) ([]interface{}, error) {
	return e.buildOutputRow(columns, colDefs, row)
}

// RowPassesWhere evaluates a WHERE predicate against a row.
func (e *SelectEngine) RowPassesWhere(where sql.Expr, row Row, cursor *btree.Cursor) (bool, error) {
	return e.rowPassesWhere(where, row, cursor)
}

// TableColumnNames returns the declared column names of a table.
func (e *SelectEngine) TableColumnNames(tableName string) ([]string, error) {
	return e.tableColumnNames(tableName)
}

// VisibleTableColumnNames returns a table's columns after dropping hidden
// virtual-table columns (FTS's table-name/docid aliases). sqlite3_column_name
// on SELECT * exposes only visible columns.
func (e *SelectEngine) VisibleTableColumnNames(tableName string) ([]string, error) {
	names, err := e.tableColumnNames(tableName)
	return dropHiddenOperandNames(e, tableName, names), err
}

// ValidateRowValueUse validates row-value usage in an expression.
func (e *SelectEngine) ValidateRowValueUse(expr sql.Expr, topLevel bool) error {
	return e.validateRowValueUse(expr, topLevel)
}

// ValidateDMLSubqueries validates subqueries inside DML statements.
func (e *SelectEngine) ValidateDMLSubqueries(stmt sql.Stmt) error {
	return e.validateDMLSubqueries(stmt)
}

// CompareOrderByValues compares two values under an ORDER BY term.
func (e *SelectEngine) CompareOrderByValues(left, right interface{}, ob sql.OrderByTerm) int {
	return e.compareOrderByValues(left, right, ob)
}
