package execdml

import (
	"github.com/pijalu/frigolite/internal/schema"
	"github.com/pijalu/frigolite/internal/sql"
)

// publishInsertConflictPolicy inherits the firing statement's ON CONFLICT
// policy for trigger-body steps without an explicit OR clause. Only the
// outermost firing statement publishes; the returned closure restores the
// previous policy and must be deferred by the caller at the same point.
func (e *DMLExecutor) publishInsertConflictPolicy(s *sql.InsertStmt) func() {
	outerPrev := e.ctx.OuterOrConflict()
	if !e.shouldPublishOuterConflict(outerPrev) {
		return func() {}
	}
	e.publishOuterInsertConflict(s)
	return func() { e.ctx.SetOuterOrConflict(outerPrev) }
}

// tagFTS5InsertEntry parks the resolved FTS5 target on the hooks so the
// statement-end flush can persist the index blob once (view targets never
// reach this point).
func (e *DMLExecutor) tagFTS5InsertEntry(h *insertEndHooks, tableEntry *schema.Entry) {
	if h == nil {
		return
	}
	if _, isFTS5 := e.ctx.FTS5Tables()[tableEntry.Name]; isFTS5 {
		h.fts5Entry = tableEntry
	}
}

// setupAutoIncInsertHooks parks the AUTOINCREMENT sequence writeback on the
// hooks struct (the hook-free path cannot reach this state).
func (e *DMLExecutor) setupAutoIncInsertHooks(dbCtx *DatabaseContext, tableEntry *schema.Entry, h *insertEndHooks) *Result {
	needSeq, seqPg, seqRoot, seqTable, res := e.autoIncStatementSetup(dbCtx, tableEntry)
	if res != nil {
		return res
	}
	if needSeq && h != nil {
		h.kind |= hookAutoInc
		h.seqPg, h.seqRoot, h.seqTable = seqPg, seqRoot, seqTable
	}
	return nil
}

// setupInsertReplaceJournal opens the statement journal when REPLACE may
// delete rows and fire triggers, parking the rollback on the hooks struct.
func (e *DMLExecutor) setupInsertReplaceJournal(dbCtx *DatabaseContext, s *sql.InsertStmt, h *insertEndHooks) {
	if h == nil {
		return
	}
	if stmt := e.insertReplaceJournal(dbCtx, s); stmt != nil {
		h.kind |= hookReplace
		h.replaceCtx, h.replaceStmt = dbCtx, stmt
	}
}
