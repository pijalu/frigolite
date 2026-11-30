package exec

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/pijalu/frigolite/internal/fts5"
	"github.com/pijalu/frigolite/internal/pager"
	"github.com/pijalu/frigolite/internal/schema"
	"github.com/pijalu/frigolite/internal/sql"
	"github.com/pijalu/frigolite/internal/storage"
)

func (e *Engine) normalizeCorruptionError(res *Result) *Result {
	if res == nil || res.Error == nil {
		return res
	}
	msg := res.Error.Error()
	if msg == "corrupt database" {
		// The WITHOUT ROWID write-path recheck's canonical text (oracle 3.54,
		// where-25.5) is exactly this string — never normalized to the generic
		// SQLITE_CORRUPT message.
		return res
	}
	if strings.Contains(msg, "ORDER BY term out of range") ||
		strings.Contains(msg, "GROUP BY term out of range") {
		// resolve.c's ordinal-range errors are prepare-time misuse errors,
		// not corruption — keep them verbatim (select1-10.x, select3-1.x).
		return res
	}
	if strings.Contains(msg, "zip archive") {
		// zipfile.c reports its own corruption messages ("zip archive is
		// corrupt"); they are module errors, not database corruption —
		// keep them verbatim (zipfile.test 17.x).
		return res
	}
	if strings.Contains(msg, "unknown page type") ||
		strings.Contains(msg, "cell index") ||
		strings.Contains(msg, "out of range") ||
		strings.Contains(msg, "corrupt") {
		// SQLITE_RANGE errors (the fts5 snippet/highlight column-index
		// checks) are argument errors, not corruption (sqlite3_errstr).
		var rangeErr *fts5.ColumnRangeError
		if errors.As(res.Error, &rangeErr) {
			return res
		}
		// fts5's prefix= directive rejects lengths above 999 with its own
		// fixed message (fts5_config.c fts5ConfigParseSpecial) — a config
		// argument error, not corruption.
		if strings.Contains(msg, "prefix length out of range") {
			return res
		}
		res.Error = fmt.Errorf("database disk image is malformed")
	}
	return res
}

// isRollbackStmt reports whether stmt is a ROLLBACK (a top-level ROLLBACK is
// the statement that legitimately rolled back; it must not fail with "abort
// due to ROLLBACK").
func isRollbackStmt(stmt sql.Stmt) bool {
	_, ok := stmt.(*sql.RollbackStmt)
	return ok
}

// isDMLStmt reports whether stmt is an INSERT/UPDATE/DELETE statement.
func (e *Engine) isDMLStmt(stmt sql.Stmt) bool {
	switch stmt.(type) {
	case *sql.InsertStmt, *sql.UpdateStmt, *sql.DeleteStmt:
		return true
	}
	return false
}

// dmlCTEsForPreflight extracts the WITH definitions from a DML statement for
// the preflight scope push. The CTE scope covers the whole single statement
// including its preflight checks.
func dmlCTEsForPreflight(stmt sql.Stmt) []sql.CTEDef {
	switch s := stmt.(type) {
	case *sql.InsertStmt:
		return s.CTEs
	case *sql.UpdateStmt:
		return s.CTEs
	case *sql.DeleteStmt:
		return s.CTEs
	}
	return nil
}

// duplicateCTEName reports the first duplicate CTE name in a WITH clause, or ""
// when all names are unique. Defined here (engine_core.go, the Exec method's
// file) so the preflight scope push can check it without importing engine.go
// symbols. The canonical definition lives in engine.go; this one must stay in
// sync.
func duplicateCTENameExec(ctes []sql.CTEDef) string {
	seen := make(map[string]bool, len(ctes))
	for _, c := range ctes {
		if seen[strings.ToLower(c.Name)] {
			return c.Name
		}
		seen[strings.ToLower(c.Name)] = true
	}
	return ""
}

// execPreflight runs statement-level validations that happen only at the
// outermost statement (trigger bodies skip them). Returns a non-nil Result on
// validation failure. The AST-only checks (execPreflightASTChecks) and the
// schema-dependent DML checks (execPreflightDMLChecks) are memoized on the
// engine's single-entry statement slots (Engine.pfAST* / Engine.pfDML*): both
// slots retain the statement reference — a pointer key can never address a
// recycled AST — and the prepared-statement/template caches hand structurally
// identical statements the same pointer back, so a repeated statement pays
// pointer compares instead of two full expression-tree walks and a table
// resolution. The fingerprint guard rebuilds the DML slot on any schema
// change (the same contract as the engine's other fingerprint memos:
// preAff*, wrEntry*, echoSource*).
func (e *Engine) execPreflight(stmt sql.Stmt) *Result {
	if e.settings.defensive {
		if res := e.defensiveShadowGuard(stmt); res != nil {
			return res
		}
	}
	if e.triggers.Depth() != 0 {
		return nil
	}
	if res := e.execPreflightASTChecks(stmt); res != nil {
		return res
	}
	// Triggers loaded from sqlite_master may reference objects that no
	// longer resolve (reopen with different attachments); SQLite reports
	// "malformed database schema" at schema load. Validate once per
	// statement.
	if err := e.validateLoadedTriggers(); err != nil {
		return &Result{Error: err}
	}
	// sqlite3InitCallback row validation (rootpage within the page count,
	// stored CREATE text parses, no duplicate index rootpage): corrupt
	// schema rows report "malformed database schema (NAME) - detail" — or
	// the generic SQLITE_CORRUPT when writable_schema is ON — at prepare
	// time (corruptL-6.1/7.1, corruptN-3.1).
	if err := e.validateLoadedSchema(stmt); err != nil {
		return &Result{Error: err}
	}
	return e.execPreflightDMLChecks(stmt)
}

// execPreflightASTChecks runs the two AST-only prepare-time checks: the
// FROM-clause term limit and the RAISE()-outside-trigger rejection. Both read
// only the statement AST (RAISE detection is shaped by the function name, the
// FROM count by the clause structure — no literal value participates), so
// they memoize by statement identity.
func (e *Engine) execPreflightASTChecks(stmt sql.Stmt) *Result {
	// The slot only ever holds a template-STABLE statement (see pfASTStable):
	// a COW scratch clone's address recycles across templates, so serving a
	// recycled pointer from the slot would apply another template's verdict.
	// An unstable statement recomputes directly and leaves the slot (and the
	// stable statement it retains) untouched.
	if stmt == e.pfASTStmt && e.pfASTStable {
		return e.pfASTCheckResult()
	}
	if !e.stmtShapeStable {
		// Recompute without memoizing; the slot's retained stable statement
		// stays valid for its next stable revisit.
		return e.pfASTChecksUncached(stmt)
	}
	e.pfASTStmt = stmt
	e.pfASTStable = true
	// SQLite's SrcList grows across the whole statement (including nested
	// subqueries and CTE bodies), so the FROM-clause term limit counts all
	// of them (with1 22.1's five-level nesting hits "too many FROM clause
	// terms, max: 200").
	e.pfASTFromOK = countStatementFromTerms(stmt) < 200
	// RAISE() is only valid inside a trigger program. SQLite rejects it at
	// prepare time; the engine's runtime evaluation would miss it when the
	// containing expression never executes (e.g. GROUP BY/HAVING over an
	// empty table), so validate the whole statement here. SELECT statements
	// are validated inside execSelect AFTER name resolution, because SQLite
	// resolves column names first — SELECT RAISE(abort,a) with an undefined
	// column a reports "no such column: a", not the RAISE error.
	if !shouldDeferRaiseCheck(stmt) {
		e.pfASTRaise = e.validateNoRaiseOutsideTrigger(stmt)
	} else {
		e.pfASTRaise = nil
	}
	return e.pfASTCheckResult()
}

// pfASTChecksUncached runs the two AST-only prepare-time checks without
// touching the memo slot (the unstable-identity form of execPreflightASTChecks).
func (e *Engine) pfASTChecksUncached(stmt sql.Stmt) *Result {
	fromOK := countStatementFromTerms(stmt) < 200
	if !fromOK {
		return &Result{Error: fmt.Errorf("too many FROM clause terms, max: %d", 200)}
	}
	if shouldDeferRaiseCheck(stmt) {
		return nil // SELECT/CTAS statements validate RAISE inside execSelect
	}
	if rerr := e.validateNoRaiseOutsideTrigger(stmt); rerr != nil {
		return &Result{Error: rerr}
	}
	return nil
}

// pfASTCheckResult renders the memoized AST-check state: a non-nil Result
// when a check fails, nil when both passed.
func (e *Engine) pfASTCheckResult() *Result {
	if !e.pfASTFromOK {
		return &Result{Error: fmt.Errorf("too many FROM clause terms, max: %d", 200)}
	}
	if e.pfASTRaise != nil {
		return &Result{Error: e.pfASTRaise}
	}
	return nil
}

// execPreflightDMLChecks runs the schema-dependent DML prepare-time checks:
// the embedded-subquery arity validation and the fk.c FK resolution. Both
// depend only on the statement AST and the schema, so they share the
// fingerprint-guarded DML memo slot; the foreign_keys setting joins the key
// because it gates the FK half (ValidateDMLTableFKs early-outs when PRAGMA
// foreign_keys is OFF).
func (e *Engine) execPreflightDMLChecks(stmt sql.Stmt) *Result {
	if !shouldValidateDMLSubqueries(stmt) {
		return nil
	}
	fp := e.allSchemasFingerprint()
	// The slot only serves template-STABLE statements (pfASTStable's rule):
	// a COW scratch clone's address recycles across templates, and a recycled
	// pointer with a matching fingerprint would apply another statement's
	// FK/subquery verdict. Unstable statements recompute without touching
	// the slot.
	if stmt == e.pfDMLStmt && e.pfDMLStable && fp == e.pfDMLFP && e.pfDMLFKOn == e.settings.foreignKeys {
		if e.pfDMLErr != nil {
			return &Result{Error: e.pfDMLErr}
		}
		return nil
	}
	err := e.validateDMLSubqueries(stmt)
	if err == nil {
		// fk.c sqlite3FkCheck runs at statement compilation: an FK whose
		// parent table or parent key cannot be located fails an
		// INSERT/UPDATE/DELETE regardless of the rows involved
		// (e_fkey-20.x: an UPDATE of an empty child reports "no such
		// table: main.X"; a parent DELETE reports the child's
		// "foreign key mismatch"). Subquery errors keep precedence.
		if res := e.validateDMLFKPrepare(stmt); res != nil {
			err = res.Error
		}
	}
	if e.stmtShapeStable {
		e.pfDMLStmt, e.pfDMLFP, e.pfDMLFKOn, e.pfDMLErr = stmt, fp, e.settings.foreignKeys, err
		e.pfDMLStable = true
	}
	if err != nil {
		return &Result{Error: err}
	}
	return nil
}

// validateDMLFKPrepare resolves the FK relationships of an INSERT/UPDATE/
// DELETE's target table at prepare time (delegating to the constraint
// enforcer). Non-DML statements and unknown tables (which error elsewhere)
// pass through. singleRowInsert marks a VALUES-tuple INSERT (no SELECT/
// VALUES-chain source): fkey.c skips the parent-side key location for those
// because inserting single rows into a parent cannot cause or fix an
// immediate FK violation.
func (e *Engine) validateDMLFKPrepare(stmt sql.Stmt) *Result {
	var table string
	singleRowInsert := false
	switch s := stmt.(type) {
	case *sql.InsertStmt:
		table = s.Table
		// A single-tuple VALUES insert (or DEFAULT VALUES: no tuples and no
		// SELECT) writes one row without a multi-write co-routine;
		// multi-row VALUES and INSERT...SELECT are multi-write
		// (fkey.c pParse->isMultiWrite).
		singleRowInsert = len(s.Values) == 1 || (len(s.Values) == 0 && s.Select == nil)
	case *sql.UpdateStmt:
		table = s.Table
	case *sql.DeleteStmt:
		table = s.Table
	}
	if table == "" {
		return nil
	}
	entry, ctx, err := e.FindTable(table)
	if err != nil {
		return nil
	}
	return e.constraints.ValidateDMLTableFKs(entry, ctx, singleRowInsert)
}

// shouldDeferRaiseCheck reports whether a statement's RAISE() check is deferred
func shouldDeferRaiseCheck(stmt sql.Stmt) bool {
	if _, isSelect := stmt.(*sql.SelectStmt); isSelect {
		return true
	}
	if ct, isCTAS := stmt.(*sql.CreateTableStmt); isCTAS && ct.AsSelect != nil {
		return true
	}
	return false
}

// shouldValidateDMLSubqueries reports whether a statement needs its embedded
// subquery arity validated at prepare time (non-SELECT, non-CTAS statements).
func shouldValidateDMLSubqueries(stmt sql.Stmt) bool {
	if _, isSelect := stmt.(*sql.SelectStmt); isSelect {
		return false
	}
	if ct, isCTAS := stmt.(*sql.CreateTableStmt); isCTAS && ct.AsSelect == nil {
		return false
	}
	return true
}

// execDispatch runs the statement and returns its result.
func (e *Engine) execDispatch(stmt sql.Stmt) *Result {
	switch s := stmt.(type) {
	case *sql.SelectStmt:
		return e.execSelect(s)
	case *sql.InsertStmt:
		e.registerWriteIfInTx()
		return e.execDMLWritable(s.CTEs, func() *Result { return e.dml.Insert(s) })
	case *sql.UpdateStmt:
		e.registerWriteIfInTx()
		return e.execDMLWritable(s.CTEs, func() *Result { return e.dml.Update(s) })
	case *sql.DeleteStmt:
		e.registerWriteIfInTx()
		return e.execDMLWritable(s.CTEs, func() *Result { return e.dml.Delete(s) })
	case *sql.CommitStmt:
		return e.execCommit()
	case *sql.BeginStmt:
		return e.execBegin(s)
	case *sql.RollbackStmt:
		return e.execRollback()
	case *sql.SavepointStmt:
		return e.execSavepoint(s)
	default:
		return e.execOtherDDL(stmt)
	}
}

// registerWriteIfInTx marks the connection's database files as having an
// open write transaction when a write statement runs inside an explicit
// transaction (BEGIN ... COMMIT). SQLite's pager only acquires RESERVED on the
// first write, and a read-only statement (e.g. PRAGMA lock_status, EXPLAIN)
// inside a deferred BEGIN must NOT mark a write transaction — otherwise it would
// wrongly block other connections' writes via the cross-connection registry
// (lock7-1.4). Only actual write statements (DML, CREATE/DROP/ALTER, ...) call
// this.
func (e *Engine) registerWriteIfInTx() {
	if e.tx.inTransaction {
		e.registerWriteTx(true)
	}
}

// registerWriteUnlessReadOnly marks the cross-connection write transaction for
// a write statement, but skips read-only statements. SQLite's pager acquires
// RESERVED only on the first real write; a read-only PRAGMA (e.g. PRAGMA
// lock_status) or EXPLAIN inside a deferred BEGIN must not mark a write
// transaction, or it would wrongly block other connections' writes via the
// cross-connection registry (lock7-1.4).
func (e *Engine) registerWriteUnlessReadOnly(stmt sql.Stmt) {
	switch stmt.(type) {
	case *sql.PragmaStmt, *sql.ExplainStmt:
		return // read-only; do not mark a cross-connection write transaction
	}
	e.registerWriteIfInTx()
}

// mainReadOnly reports whether the main database pager opened read-only
// (permission fallback, os_unix.c unixOpen EACCES). Writes then fail with
// SQLITE_READONLY regardless of journal mode.
func (e *Engine) mainReadOnly() bool {
	return e.mainDB != nil && e.mainDB.Pager != nil && e.mainDB.Pager.ReadOnly()
}

// execDMLWritable runs a DML statement, rejecting writes when queryOnly is set
// and scoping WITH (CTE) definitions to the statement.
func (e *Engine) execDMLWritable(ctes []sql.CTEDef, fn func() *Result) *Result {
	if e.settings.queryOnly {
		return &Result{Error: fmt.Errorf("attempt to write a readonly database")}
	}
	if e.mainReadOnly() {
		return &Result{Error: fmt.Errorf("attempt to write a readonly database")}
	}
	return e.withDMLCTEs(ctes, fn)
}

// dmlTargetTable resolves the table modified by a DML statement (INSERT,
// UPDATE, DELETE) for FK dirty tracking.
func (e *Engine) dmlTargetTable(stmt sql.Stmt) (*schema.Entry, *DatabaseContext, error) {
	var name string
	switch s := stmt.(type) {
	case *sql.InsertStmt:
		name = s.Table
	case *sql.UpdateStmt:
		name = s.Table
	case *sql.DeleteStmt:
		name = s.Table
	default:
		return nil, nil, fmt.Errorf("not DML")
	}
	return e.findTable(name)
}

// execPostFK records the modified table for the deferred FK check and runs the
// deferred check at statement end in autocommit mode.
func (e *Engine) execPostFK(stmt sql.Stmt, res *Result, isDML bool) *Result {
	if res == nil {
		return nil
	}
	// Record the modified table so the deferred FK check at COMMIT (or at the
	// end of this statement in autocommit mode) re-validates only the tables
	// whose FK relationships changed.
	e.execMarkFKDirty(stmt, res, isDML)
	// In autocommit mode every statement is its own transaction, so deferred
	// foreign key constraints (DEFERRABLE INITIALLY DEFERRED, or immediate
	// ones while PRAGMA defer_foreign_keys is ON) are checked at the end of
	// the statement, exactly as if an implicit COMMIT ran. Only the outermost
	// statement checks (trigger bodies execute as nested Exec calls).
	return e.execCheckDeferredFK(res, isDML)
}

// execMarkFKDirty records the table modified by a successful outer DML
// statement for the deferred FK check. UPDATE/DELETE also mark the table's
// children for re-validation (parent keys may disappear); INSERT cannot orphan
// children (alterlegacy-8.2: inserting into a parent must not fail because a
// child has a pre-existing FK mismatch).
func (e *Engine) execMarkFKDirty(stmt sql.Stmt, res *Result, isDML bool) {
	if !isDML || res.Error != nil || !e.settings.foreignKeys || e.triggers.Depth() != 0 {
		return
	}
	if entry, ctx, terr := e.dmlTargetTable(stmt); terr == nil {
		e.constraints.MarkFKDirty(entry, ctx)
		if _, isUpdate := stmt.(*sql.UpdateStmt); isUpdate {
			e.constraints.MarkFKParentDirty(entry, ctx)
		} else if _, isDelete := stmt.(*sql.DeleteStmt); isDelete {
			e.constraints.MarkFKParentDirty(entry, ctx)
		}
	}
}

// execCheckDeferredFK runs the deferred foreign key check at statement end.
// In autocommit mode every statement is its own transaction, so deferred
// foreign key constraints (DEFERRABLE INITIALLY DEFERRED, or immediate ones
// while PRAGMA defer_foreign_keys is ON) are checked at the end of the
// statement, exactly as if an implicit COMMIT ran. Inside an explicit
// transaction, only IMMEDIATE constraints are checked per-statement (SQLite
// checks immediate FKs when each statement completes); constraints deferred to
// COMMIT are skipped here and checked by execCommit.
func (e *Engine) execCheckDeferredFK(res *Result, isDML bool) *Result {
	if !isDML || res.Error != nil || !e.settings.foreignKeys || e.triggers.Depth() != 0 {
		return res
	}
	err := e.constraints.CheckDeferredFK(e.tx.inTransaction)
	// Clear the dirty set whether or not the check passed, matching SQLite's
	// per-statement deferred-FK cycle (a failing check must not leak dirty
	// state into the next statement). Inside an explicit transaction the
	// immediate-only check must NOT clear dirty state: deferred constraints
	// still need re-validation at COMMIT. Only the failing immediate check
	// clears it (the statement is rolled back, so its changes are gone).
	if !e.tx.inTransaction {
		e.constraints.ResetFKDirty()
	} else if err != nil {
		e.constraints.ResetFKDirty()
	}
	if err != nil {
		fkRes := &Result{Error: err}
		fkRes.SetForceRollbackOnError()
		return fkRes
	}
	return res
}

// execRollbackOnError rolls back the whole statement on error, restoring all
// pagers and dropping row-id caches that may reference restored pages. INSERT
// OR FAIL does NOT back out earlier rows of the statement (SQLite ON CONFLICT
// FAIL semantics: only ABORT/ROLLBACK undo prior changes); the failing row
// itself was never written, so earlier rows survive. UPDATE OR FAIL keeps the
// same semantics (the DML executor writes rows incrementally and the error
// aborts with prior rows surviving). UPDATE OR ROLLBACK rolls back the whole
// transaction instead of just the statement. Foreign key violations (flagged
// with SetForceRollbackOnError by the statement-end FK check) ALWAYS roll back
// the whole statement, even under OR FAIL: SQLite treats them as statement-
// level aborts, not row-level ON CONFLICT resolutions.
func (e *Engine) execRollbackOnError(stmt sql.Stmt, res *Result, snaps []pagerSnap, isDML bool) *Result {
	if res == nil {
		return nil
	}
	isOrFail, isOrRollback := stmtConflictClass(stmt, res)
	// SQLite forces a full transaction rollback (sqlite3RollbackAll +
	// autoCommit=1) for the "special" errors SQLITE_INTERRUPT / SQLITE_FULL /
	// SQLITE_IOERR / SQLITE_NOMEM when the statement is not read-only
	// (src/vdbeaux.c:3358-3383). An interrupted write inside an explicit
	// transaction must therefore roll back the whole transaction, so a
	// subsequent bare ROLLBACK fails with "cannot rollback - no transaction is
	// active" (interrupt-3.x). The error message produced by checkProgress()
	// and Exec() is exactly "interrupted".
	isInterrupted := res.Error != nil && strings.EqualFold(res.Error.Error(), "interrupted")
	// SQLITE_FULL is in vdbeaux.c's isSpecialError class (src/vdbeaux.c:3352-
	// 3383): an INSERT/UPDATE/DELETE that fails with "database or disk is
	// full" rolls back the WHOLE transaction, not just the statement —
	// tkt2920: the subsequent COMMIT fails "cannot commit - no transaction
	// is active".
	isDiskFull := res.Error != nil && strings.Contains(res.Error.Error(), "database or disk is full")
	if isDML && res.Error != nil && !res.KeepPriorRowsOnError() &&
		(!isOrFail || res.ForceRollbackOnError()) {
		e.undoFailedDML(res, snaps, isOrRollback, isInterrupted, isDiskFull)
	}
	return res
}

// undoFailedDML backs out a failed DML statement: a full transaction
// rollback for OR ROLLBACK / a per-constraint ON CONFLICT ROLLBACK / a
// special error (SQLITE_INTERRUPT / SQLITE_FULL) inside an explicit
// transaction, else a statement-snapshot restore. Counters reset either way
// (the failed statement wrote nothing observable).
func (e *Engine) undoFailedDML(res *Result, snaps []pagerSnap, isOrRollback, isInterrupted, isDiskFull bool) {
	forceTxRollback := isOrRollback || res.RollbackTxOnError() ||
		((isInterrupted || isDiskFull) && e.tx.inTransaction)
	if forceTxRollback && e.tx.inTransaction {
		// OR ROLLBACK (or a per-constraint ON CONFLICT ROLLBACK, or an
		// interrupted write) aborts the statement AND rolls back the whole
		// transaction (SQLite: "the current transaction is rolled back").
		// execRollback restores the BEGIN snapshots, closes the transaction,
		// and invalidates caches.
		e.execRollback()
	} else if !e.tx.nestedRollback {
		// A NESTED statement (trigger body OR ROLLBACK, eval()) already
		// rolled back the whole transaction: this statement's snapshots
		// predate that rollback, so restoring them would resurrect rows the
		// transaction rollback undid — skip the restore.
		e.restoreAllPagers(snaps)
		e.restoreAllFTS()
	}
	e.caches.nextRowIDCache = make(map[rowidCacheKey]int64)

	e.caches.autoIncSeq = make(map[rowidCacheKey]int64)
	res.Changes = 0
	res.LastInsertRowID = 0
}

// stmtConflictClass classifies a failed DML statement's explicit ON CONFLICT
// clause: orFail (INSERT OR FAIL / UPDATE OR FAIL keeps rows written before
// the conflict) and orRollback (OR ROLLBACK aborts the whole transaction).
//
// FOREIGN KEY violations always halt with OE_Abort regardless of the
// statement's OR ROLLBACK clause: fkey.c hardcodes the conflict action for
// every sqlite3HaltConstraint it emits (src/fkey.c:449, src/fkey.c:775), and
// vdbeaux.c maps OE_Abort to a STATEMENT-scope savepoint rollback
// (src/vdbeaux.c:3441-3444) — the transaction survives. An "INSERT OR
// ROLLBACK INTO cc VALUES(...)" that violates the child FK therefore leaves
// an explicit BEGIN usable: the following COMMIT commits the rows inserted
// earlier in that transaction (fkey2-20.2.3/20.2.4, and the same shape in
// fkey2-17.1.6/17.1.7).
func stmtConflictClass(stmt sql.Stmt, res *Result) (orFail, orRollback bool) {
	isFKError := res != nil && res.Error != nil &&
		strings.Contains(res.Error.Error(), "FOREIGN KEY constraint failed")
	if is, ok := stmt.(*sql.InsertStmt); ok {
		if is.OrFail {
			orFail = true
		}
		if strings.EqualFold(is.OrConflict, "ROLLBACK") && !isFKError {
			orRollback = true
		}
	}
	if u, ok := stmt.(*sql.UpdateStmt); ok {
		if strings.EqualFold(u.OnConflict, "FAIL") {
			orFail = true
		}
		if strings.EqualFold(u.OnConflict, "ROLLBACK") && !isFKError {
			orRollback = true
		}
	}
	return orFail, orRollback
}

// execTrackChanges updates the CHANGES() / TOTAL_CHANGES() / LAST_INSERT_ROWID()
// state. SQLite's sqlite3_changes() reflects the last INSERT/UPDATE/DELETE
// only; SELECT/DDL statements do not reset the counter. sqlite3_total_changes()
// accumulates every row change since the connection opened, INCLUDING changes
// made by trigger bodies and FK actions (each nested Exec accumulates its
// statement's changes here).
func (e *Engine) execTrackChanges(res *Result, isDML bool) {
	if res == nil {
		return
	}
	if isDML {
		e.lastChanges = res.Changes
		if e.tx.internalWrites == 0 {
			e.totalChanges += res.Changes
		}
	}
	// LAST_INSERT_ROWID() reflects the last rowid written by any DML, including
	// negative docids (an FTS or explicit-rowid insert with rowid -22 sets
	// last_insert_rowid() to -22 — SQLite's OP_Insert stores the rowid
	// unconditionally). Only 0 is "unset".
	if res.LastInsertRowID != 0 {
		e.lastRowID = res.LastInsertRowID
	}
}

// InFTSFlush reports whether the engine is currently flushing FTS segments
// (inside execFlushAutocommit or COMMIT). The flush's internal shadow-table
// writes are part of the enclosing statement's rollback scope, so the DML
// executor skips per-write pager snapshots for them (fts4merge4 automerge).
func (e *Engine) InFTSFlush() bool {
	return e.tx.inFTSFlush
}

// SetFTSFlush enters or leaves the FTS-flush scope explicitly (the DDL
// executor's mid-statement pending flushes — the fts3PendingTermsDocid
// docid-restart hook — run under the same flag as the COMMIT-time flush).
func (e *Engine) SetFTSFlush(v bool) {
	e.tx.inFTSFlush = v
}

// SetTriggersSuppressed turns trigger firing on or off for DML executed
// through this engine (see the triggersSuppressed field comment).
func (e *Engine) SetTriggersSuppressed(v bool) {
	e.triggersSuppressed = v
}

// TriggersSuppressed reports whether trigger firing is currently suppressed
// (see SetTriggersSuppressed).
func (e *Engine) TriggersSuppressed() bool {
	return e.triggersSuppressed
}

// SetFTSReloadSuppressed turns the post-write FTS index reload on or off for
// DML executed through this engine (see the ftsReloadSuppressed field
// comment). The caller performs one reload per FTS table when the batch of
// shadow-table writes is complete.
func (e *Engine) SetFTSReloadSuppressed(v bool) {
	e.ftsReloadSuppressed = v
}

// FTSReloadSuppressed reports whether the post-write FTS index reload is
// currently suppressed (see SetFTSReloadSuppressed).
func (e *Engine) FTSReloadSuppressed() bool {
	return e.ftsReloadSuppressed
}

// StmtShapeStable reports whether the statement about to execute carries a
// template-stable AST pointer (setStmtShapeStable). Exposed to the DML
// executor so its per-statement verdict memos can gate on pointer identity
// the way the engine's pfAST slot does.
func (e *Engine) StmtShapeStable() bool {
	return e.stmtShapeStable
}

// execFlushAutocommit applies PRAGMA count_changes and flushes attached
// database pagers after a successful autocommit statement so a later connection
// on the attached file sees the writes immediately. Inside an explicit
// transaction the writes stay dirty until COMMIT, so PRAGMA lock_status can
// report the reserved/exclusive lock held by the transaction. The MAIN pager is
// flushed only for DDL (a schema change another connection may observe);
// per-DML main flushes are skipped to avoid corrupting in-memory btree state.
func (e *Engine) execFlushAutocommit(stmt sql.Stmt, res *Result, isDML bool) *Result {
	if res == nil || res.Error != nil || e.tx.inTransaction {
		return nil
	}
	// Transaction-control statements complete their own commit/rollback
	// path (execCommit / execRollback): the change-counter bump, pager
	// flush, and the auto-vacuum drain have already run exactly once
	// there (btree.c autoVacuumCommit fires once per commit event,
	// sqlite3BtreeCommitPhaseOne). Running the flush again for the
	// COMMIT statement itself would drain a second batch — with a
	// registered sqlite3_autovacuum_pages callback, the callback would
	// fire twice for one commit (autovacuum2-1.3).
	switch stmt.(type) {
	case *sql.CommitStmt, *sql.RollbackStmt:
		return nil
	}
	// Nested Exec calls (trigger bodies, the FTS segment flush's internal
	// shadow-table writes) are part of the enclosing statement, not separate
	// autocommit transactions: their dirty pages are flushed once by the
	// outermost statement. Skipping the per-inner flush removes the
	// dominant per-row FTS build cost (fts3_build_db_2 30040: every
	// %_segdir/%_stat shadow write re-flushed the whole dirty set).
	if e.tx.execDepth > 1 {
		return nil
	}
	// Fire the commit hook before the autocommit flush. The hook observes the
	// statement's uncommitted changes (SQLite runs the hook during the
	// transaction's commit phase); a nonzero return aborts the commit.
	if res := e.autocommitCommitHook(stmt, res, isDML); res != nil {
		return res
	}
	// PRAGMA count_changes: a DML statement returns a single row with the
	// changed-row count (SQLite's legacy behavior when the pragma is on). For
	// INSERT ... ON CONFLICT, count_changes counts only rows actually written
	// as new inserts (upsert DO UPDATE / DO NOTHING rows are excluded).
	e.applyCountChanges(res, isDML)
	// One dirty-scan pass over the attach list feeds BOTH the change-counter
	// bump and the auto-vacuum drain: each previously walked the list and
	// re-took the pager's dirty lock separately — a per-statement cost every
	// read-only statement (the point-op floor) paid for nothing. The bump
	// precedes the drain exactly as before: the drain's freed pages must not
	// inherit the bump (the bump stamps the PRE-drain dirty set).
	dirty := e.dirtyDatabases(e.flushDirtyScratch[:0])
	// Keep the grown backing array: the scratch is reused by the next
	// autocommit statement, so its cache line stays warm and no statement
	// pays a fresh allocation for the attach walk (dirtyDatabases appends
	// at most one entry per database).
	e.flushDirtyScratch = dirty
	if len(dirty) > 0 {
		// Autocommit statement: bump the change counter of every database
		// that was written so other connections observe the change.
		for _, dbCtx := range dirty {
			e.updateFileChangeCounter(dbCtx)
		}
		// Auto-vacuum on commit (P8.INCRVACUUM phase 4, btree.c autoVacuumCommit
		// ~line 4174): for FULL mode, drain the on-disk freelist BEFORE flushing
		// the pager, so the pager flush writes the already-shrunken file. Without
		// this, autocommit statements (which don't go through execCommit) leave
		// the freelist to grow without ever shrinking the file. This block is
		// only enabled for FULL mode (mode==1) and the pager's AutoVacuum()
		// flag; INCREMENTAL mode is opt-in via PRAGMA incremental_vacuum and
		// skips this path.
		//
		// The drain fires only when the statement actually wrote pages:
		// btree.c autoVacuumCommit runs from sqlite3BtreeCommitPhaseOne, which
		// a read-only transaction never enters. The gate re-walks the attach
		// list from POST-BUMP state: the bump itself dirties a header page
		// (updateFileChangeCounter), so a database clean before the bump may
		// still owe the drain (the incr-vacuum oracle sequence pins this).
		// Read-only statements (nothing dirty) skip the walk entirely — the
		// point-op floor's dominant shape.
		if err := e.autovacuumDrainIfDirty(); err != nil {
			return &Result{Error: err}
		}
	}
	// Flush attached database pagers so a later connection on the attached
	// file sees the writes immediately. The MAIN pager is flushed only for
	// DDL (a schema change another connection may observe); per-DML main
	// flushes are skipped to avoid corrupting in-memory btree state.
	e.flushAttachedPagers()
	// Flush pending FTS3 segments for the autocommit statement (a single
	// INSERT without an explicit transaction writes its segment immediately).
	if flushRes := e.flushFTSSegmentsGuarded(); flushRes != nil {
		return flushRes
	}
	// Flush the main pager so the file reflects autocommit writes and
	// lock_status reports "unlocked" after the statement completes (SQLite
	// commits autocommit statements by flushing). Flushing writes dirty pages
	// to disk without touching the in-memory page cache, so btree state is
	// preserved. A flush failure (e.g. a WAL write I/O error under fault
	// injection) is a real commit error and must propagate: the caller rolls
	// the statement's in-memory pages back via the pre-statement snapshot and
	// surfaces SQLITE_IOERR, mirroring SQLite's "commit fails → transaction
	// rolled back" semantics (a swallowed error would leave the statement
	// reporting success while nothing reached durable storage).
	// SQLite's commit upgrades RESERVED to EXCLUSIVE before database pages are
	// touched (pager.c sqlite3PagerExclusiveLock / pager_write_pagelist). The
	// gate arms PENDING for the flush window so a reader cannot join a snapshot
	// the writer is about to overwrite.
	releasePending, pendingResult := e.armAutocommitCommitPending()
	if pendingResult != nil {
		return pendingResult
	}
	defer releasePending()
	if e.pager != nil {
		if err := e.pager.Flush(); err != nil {
			if os.Getenv("QDBG4") != "" {
				fmt.Fprintf(os.Stderr, "QDBG4 main flush err=%v stmt=%T\n", err, stmt)
			}
			return &Result{Error: err}
		}
	}
	return nil
}

// autocommitCommitHook fires the commit hook for a writing autocommit
// statement (the hook observes the statement's uncommitted changes — SQLite
// runs it during the transaction's commit phase). A nonzero return aborts
// the commit with "constraint failed"; a non-writing statement (plain
// SELECT) skips the hook.
func (e *Engine) autocommitCommitHook(stmt sql.Stmt, res *Result, isDML bool) *Result {
	if e.commitHook == nil || !e.statementWrote(stmt, res, isDML) {
		return nil
	}
	if e.runCommitHook() {
		return &Result{Error: fmt.Errorf("constraint failed")}
	}
	return nil
}

// applyCountChanges implements PRAGMA count_changes: a DML statement returns
// a single row with the changed-row count (SQLite's legacy behavior when the
// pragma is on). For INSERT ... ON CONFLICT, count_changes counts only rows
// actually written as new inserts (upsert DO UPDATE / DO NOTHING rows are
// excluded).
func (e *Engine) applyCountChanges(res *Result, isDML bool) {
	if !isDML || !e.settings.countChanges || len(res.Rows) != 0 {
		return
	}
	count := res.Changes
	if res.InsertedChanges > 0 {
		count = res.InsertedChanges
	}
	res.Rows = [][]interface{}{{count}}
}

// autovacuumDrainIfDirty drains one auto-vacuum batch when any database has
// dirty pages (btree.c autoVacuumCommit runs from sqlite3BtreeCommitPhaseOne,
// which a read-only transaction never enters — the dirty gate keeps read-only
// statements from draining another callback-capped batch).
func (e *Engine) autovacuumDrainIfDirty() error {
	for _, dbCtx := range e.dbList {
		if dbCtx != nil && dbCtx.Pager != nil && dbCtx.Pager.HasDirtyPages() {
			return e.runAutoVacuumCommitAll()
		}
	}
	return nil
}

// statementWrote reports whether an autocommit statement wrote to the
// database (so the commit hook fires only for real commits, matching SQLite
// which invokes sqlite3_commit_hook only when a transaction actually
// commits). DML with changed rows and DDL both write; plain SELECT does not.
func (e *Engine) statementWrote(stmt sql.Stmt, res *Result, isDML bool) bool {
	if isDML && res != nil && res.Changes > 0 {
		return true
	}
	if !isDML {
		switch stmt.(type) {
		case *sql.CreateTableStmt, *sql.CreateIndexStmt, *sql.CreateViewStmt,
			*sql.CreateTriggerStmt, *sql.CreateVirtualTableStmt,
			*sql.DropTableStmt, *sql.DropIndexStmt, *sql.DropViewStmt,
			*sql.DropTriggerStmt, *sql.AlterTableStmt, *sql.AttachStmt:
			return true
		}
	}
	return false
}

// dirtyDatabases appends every attached database whose pager has unflushed
// dirty pages to dst (a caller-owned scratch, recycled per engine): one walk
// of the attach list and one dirty-lock acquisition per dirty pager feeds the
// change-counter bump and the auto-vacuum drain.
func (e *Engine) dirtyDatabases(dst []*DatabaseContext) []*DatabaseContext {
	for _, dbCtx := range e.dbList {
		if dbCtx != nil && dbCtx.Pager != nil && dbCtx.Pager.HasDirtyPages() {
			dst = append(dst, dbCtx)
		}
	}
	return dst
}

// flushAttachedPagers flushes the pagers of all attached (non-main, non-temp)
// databases. The attach-order list (dbList) holds the same contexts as the
// databases map (whose TEMP/TEMPORARY aliases the name skips below reject);
// iterating the slice replaces per-statement map iteration, and EqualFold
// over the exact lengths replaces strings.ToUpper, which allocated a new
// string per statement per database on the point-op floor.
func (e *Engine) flushAttachedPagers() {
	if len(e.dbList) <= 1 {
		// No ATTACH: the list's only context is main (temp rides the same
		// list and is skipped below) — nothing this loop flushes.
		return
	}
	for _, ctx := range e.dbList {
		if ctx == nil || ctx.Pager == nil {
			continue
		}
		if ctx.IsTemp || attachedSchemaName(ctx.Name) {
			continue
		}
		_ = ctx.Pager.Flush()
	}
}

// attachedSchemaName reports whether a schema name is one the attached-pager
// flush must skip (main, temp, temporary — case-insensitive, the exact
// spellings the databases map registers under).
func attachedSchemaName(name string) bool {
	switch len(name) {
	case 4:
		return strings.EqualFold(name, "MAIN") || strings.EqualFold(name, "TEMP")
	case 9:
		return strings.EqualFold(name, "TEMPORARY")
	}
	return false
}

// stmtWritesDatabase reports whether a statement writes to the database:
// DML, DDL (create/drop/alter), VACUUM, ANALYZE, and transaction-control
// are rejected on read-only connections (pager.c SQLITE_READONLY). SELECT
// and PRAGMA queries are reads; BEGIN is tolerated (SQLite defers the
// readonly error to the first write inside the transaction).
func (e *Engine) stmtWritesDatabase(stmt sql.Stmt) bool {
	switch stmt.(type) {
	case *sql.InsertStmt, *sql.UpdateStmt, *sql.DeleteStmt:
		return true
	case *sql.CreateTableStmt, *sql.CreateIndexStmt, *sql.CreateViewStmt,
		*sql.CreateTriggerStmt, *sql.CreateVirtualTableStmt:
		return true
	case *sql.DropTableStmt, *sql.DropIndexStmt, *sql.DropViewStmt, *sql.DropTriggerStmt:
		return true
	case *sql.AlterTableStmt:
		return true
	case *sql.VacuumStmt, *sql.AnalyzeStmt, *sql.ReindexStmt:
		return true
	}
	return false
}

// execAfterWrite performs Exec's post-commit work for a successful DML
// statement: reload the in-memory FTS index when the statement wrote an FTS
// table's SHADOW tables directly (outside the FTS flush) — SQLite always
// reads the index from the segments, so a hand-edited segment root must be
// reflected on the next MATCH/SELECT (fts4record 1.x). Corruption errors are
// normalized on the way out.
func (e *Engine) execAfterWrite(stmt sql.Stmt, res *Result, isDML bool) *Result {
	// execDepth is still 1 here for an outermost statement (the deferred
	// execDepthLeave runs after Exec returns) — equivalent to the original
	// post-leave depth==0 check.
	if isDML && res != nil && res.Error == nil && !e.tx.inFTSFlush && e.tx.execDepth == 1 {
		if owner := e.stmtFTSShadowOwner(stmt); owner != "" && !e.ftsReloadSuppressed {
			e.ReloadFTSIndex(owner)
		}
	}
	return e.normalizeCorruptionError(res)
}

// normalizeCorruptionError maps low-level btree/storage corruption errors to
// SQLite's "database disk image is malformed" message. The btree surfaces
// structural damage (an unknown page type, an out-of-range cell offset) as
// internal errors; SQLite reports all of them as SQLITE_CORRUPT (fts3corrupt4
// 27.2: a crash-written page with type 0x00 during a huge recursive INSERT).

// externalSchemaChanged checks one database's schema manager for an external
// file modification and reports whether it was invalidated. The MAIN database
// is included: a second connection to the same file may have committed DDL
// (e.g. ALTER TABLE RENAME COLUMN) that invalidates cached table entries
// (altercol-2.3). TEMP is in-memory and never tracked.
func (e *Engine) externalSchemaChanged(ctx *DatabaseContext) bool {
	if ctx == nil || ctx.Schema == nil || ctx.Pager == nil {
		return false
	}
	// TEMP is in-memory and never tracked. ATTACH rejects the reserved
	// temp/temporary names (attachNameGuard), so the context flag is exact —
	// no per-statement EqualFold over the schema name.
	if ctx.IsTemp {
		return false
	}
	ctx.Schema.CheckExternalMod()
	if !ctx.Schema.ConsumeExternalInvalidation() {
		return false
	}
	// Another connection committed to this database; refresh the
	// per-connection data_version so PRAGMA data_version observes it
	// (own commits do not change data_version).
	if hdr := ctx.Pager.Header(); hdr != nil {
		if dh, err := storage.ParseHeader(hdr); err == nil {
			e.settings.dataVersion = int64(dh.FileChangeCount) + 1
		}
	}
	return true
}

// AttachedPagers returns the pager of every attached database in attach
// order (main first, TEMP last when registered) — the harness's
// ATTACH-fixture routing uses it (C's ATTACH inherits the parent
// connection's VFS, btree.c sqlite3BtreeOpen).
func (e *Engine) AttachedPagers() []*pager.Pager {
	pagers := make([]*pager.Pager, 0, len(e.dbList))
	for _, ctx := range e.dbList {
		if ctx != nil && ctx.Pager != nil {
			pagers = append(pagers, ctx.Pager)
		}
	}
	return pagers
}
