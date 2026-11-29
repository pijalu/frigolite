package execdml

import (
	"github.com/pijalu/frigolite/internal/pager"
	"github.com/pijalu/frigolite/internal/schema"
	"github.com/pijalu/frigolite/internal/sql"
)

// Row-write entry points: the hot VALUES chain's insertRowSh (statement
// shape threaded) and its nil-shape wrapper insertRow (cold callers: the
// DDL/PRAGMA write paths, upsert, REPLACE).
// fireInsertRowBeforeTriggers fires BEFORE INSERT triggers for a row about to
// be written, re-allocating the rowid when the triggers consumed the
// pre-computed one. Returns a non-nil Result on trigger failure (errRowSkipped
// for RAISE(IGNORE)).
// fireInsertRowBeforeTriggers fires BEFORE INSERT triggers for a row about to
// be written, re-allocating the rowid when the triggers consumed the
// pre-computed one. Returns a non-nil Result on trigger failure (errRowSkipped
// for RAISE(IGNORE)).
// insertRow inserts one row (the nil-shape entry point: DDL/PRAGMA write
// paths, upsert and REPLACE resolve the shape inside).
func (e *DMLExecutor) insertRow(pg *pager.Pager, tableEntry *schema.Entry, colDefs []sql.ColumnDef, values []interface{}, fixedRowID *int64, orConflict string) *Result {
	return e.insertRowSh(pg, tableEntry, colDefs, values, fixedRowID, orConflict, nil)
}

// insertRowSh writes one row; sh is the statement's pre-resolved table shape
// (nil resolves it here — the cold paths). The hot VALUES chain threads the
// shape resolved once per statement so the row loop pays no memo
// revalidation per row.
func (e *DMLExecutor) insertRowSh(pg *pager.Pager, tableEntry *schema.Entry, colDefs []sql.ColumnDef, values []interface{}, fixedRowID *int64, orConflict string, sh *insertTableShape) *Result {
	sh = e.resolveInsertShapeSh(tableEntry, colDefs, sh)
	if !sh.noFTS {
		if res := e.insertFTSRow(tableEntry, values, fixedRowID, orConflict); res != nil {
			return res
		}
	}

	// Open a statement journal so a statement-end FOREIGN KEY failure
	// (checked after AFTER triggers, SQLite checks immediate FKs at statement
	// end) can roll back the row, index entries, and any trigger side
	// effects. The journal captures before-images lazily at first page write,
	// so a row that fails before writing anything costs O(1) — the whole-pager
	// snapshot this used to take was O(pages) per row. Skip the journal for
	// the FTS flush's internal shadow-table writes: they are part of the
	// enclosing statement's rollback scope, and the per-block scope churn was
	// measurable across the automerge's many flushes (fts4merge4 2.2.x).
	//
	// P8.PRAGMA (tkt2686): also skip when FK enforcement is OFF — the
	// rollback call site is gated on ForeignKeys(), so the scope would be
	// dead weight for plain inserts in the test's max_page_count loop. Cap
	// enforcement happens at the pager itself (AllocatePage returns nil once
	// numPages exceeds maxPageCount), so transaction-level consistency is
	// preserved by the BEGIN/ROLLBACK pairing without a per-row scope.
	stmt := e.beginInsertStmtJournal(pg)
	if stmt != nil {
		defer pg.EndStatement(stmt)
	}

	nextRowID, res := e.prepareInsertRowValuesSh(tableEntry, colDefs, values, fixedRowID, orConflict, sh)
	if res != nil {
		return res
	}

	// Unwrap collation wrappers (a trigger body may pass a column value
	// wrapped with its collation) so only raw values are stored.
	unwrapCollationWrappers(values)
	if res := e.finishInsertRowSh(pg, stmt, tableEntry, colDefs, values, nextRowID, sh); res != nil {
		return res
	}
	return e.insertSuccessResult(nextRowID)
}

// resolveInsertShapeSh returns the pre-resolved statement shape, resolving a
// minimal non-memoized one for cold internal writes (e.g. ANALYZE's
// sqlite_stat1 rows) that pass no column defs. FTS routing still applies to
// those writes; the remaining flags mirror the pre-threading cold path.
func (e *DMLExecutor) resolveInsertShapeSh(tableEntry *schema.Entry, colDefs []sql.ColumnDef, sh *insertTableShape) *insertTableShape {
	if sh != nil {
		return sh
	}
	if memo := e.insertShapeFor(tableEntry, colDefs); memo != nil {
		return memo
	}
	sh = &insertTableShape{
		autoinc:     tableEntry != nil && e.ctx.TableHasAutoIncrement(tableEntry.Name),
		hasTriggers: tableEntry != nil && e.hasTriggersForTable(tableEntry.Name),
	}
	sh.noFTS = tableEntry == nil || !e.isFTSBackedInsert(tableEntry.Name)
	return sh
}

// beginInsertStmtJournal opens a statement journal for a normal INSERT so a
// statement-end FK failure can roll back the row plus its trigger side
// effects. FTS flush shadow writes and FK-OFF inserts skip it.
func (e *DMLExecutor) beginInsertStmtJournal(pg *pager.Pager) *pager.StmtJournal {
	if e.ctx.InFTSFlush() || !e.ctx.ForeignKeys() {
		return nil
	}
	return pg.BeginStatement()
}

// finishInsertRowSh writes the table row and maintains its indexes, fires the
// preupdate hook and AFTER INSERT triggers, then enforces statement-end FKs.
// A failure returns the non-nil Result; the caller's statement journal is
// rolled back only for the FK case, matching SQLite's check ordering.
func (e *DMLExecutor) finishInsertRowSh(pg *pager.Pager, stmt *pager.StmtJournal, tableEntry *schema.Entry, colDefs []sql.ColumnDef, values []interface{}, nextRowID int64, sh *insertTableShape) *Result {
	_, res := e.writeTableRowSh(pg, tableEntry, colDefs, values, nextRowID, sh)
	if res != nil {
		return res
	}
	if res := e.fireInsertRowPreupdate(pg, tableEntry, nextRowID, values); res != nil {
		return res
	}
	if err := e.maintainIndexesOnInsert(tableEntry, colDefs, values, nextRowID); err != nil {
		e.rollbackInsertedRow(pg, tableEntry, nextRowID)
		return &Result{Error: err}
	}
	if res := e.fireAfterInsertRowTriggers(tableEntry, colDefs, values, nextRowID); res != nil {
		return res
	}
	if e.ctx.ForeignKeys() {
		if res := e.ctx.CheckForeignKeyViolations(tableEntry, colDefs, values, 0); res.Error != nil {
			e.ctx.RollbackPagerStatement(pg, stmt)
			e.ctx.InvalidateRowIDCache(pg, tableEntry.RootPage)
			return res
		}
	}
	return nil
}

// insertSuccessResult returns the reusable per-row success Result (executor
// scratch below INSERT nesting depth 2, fresh Result for nested rows).
func (e *DMLExecutor) insertSuccessResult(nextRowID int64) *Result {
	res := &e.insRowRes
	if e.insDepth > 1 {
		res = &Result{}
	}
	*res = Result{Changes: 1, LastInsertRowID: nextRowID}
	return res
}
