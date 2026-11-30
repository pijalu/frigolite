// Schema-load row validation, mirroring SQLite's sqlite3InitCallback
// (src/prepare.c:95) plus build.c's init.busy duplicate-rootpage check
// (src/build.c:4383-4393). SQLite validates every sqlite_schema row while
// loading the schema: the rootpage must be within the database page count,
// the stored CREATE text must parse, and an index must not share its root
// page with a sibling index of the same table. Failures report
// "malformed database schema (NAME) - <detail>" — or, when PRAGMA
// writable_schema is ON, a generic SQLITE_CORRUPT ("database disk image is
// malformed") without the object name (corruptSchema's SQLITE_WriteSchema
// branch, src/prepare.c:44-45).
package exec

import (
	"encoding/binary"
	"fmt"
	"strings"

	"github.com/pijalu/frigolite/internal/parse"
	"github.com/pijalu/frigolite/internal/schema"
	"github.com/pijalu/frigolite/internal/sql"
)

// validateLoadedSchema runs the sqlite3InitCallback row checks over every
// attached database's schema. Called from statement preflight, mirroring
// SQLite validating the schema at prepare time.
func (e *Engine) validateLoadedSchema(stmt sql.Stmt) error {
	// PRAGMA statements do not read the schema at prepare in SQLite
	// (sqlite3_prepare of "PRAGMA writable_schema=ON" never runs
	// sqlite3Init): the flag takes effect before the following statement's
	// prepare, so a corrupt schema reports the WriteSchema generic there
	// (corruptN-3.1), and PRAGMA batches never abort on the PRAGMA itself.
	if _, isPragma := stmt.(*sql.PragmaStmt); isPragma {
		return nil
	}
	// Inside an open transaction the in-memory schema is authoritative:
	// SQLite never reloads (and never re-parses stored rows) while a
	// transaction is active — the file schema cookie is compared only on
	// prepares AFTER COMMIT/ROLLBACK restores or settles the header.
	// (misc1-23.1: a writable_schema edit of sqlite_master followed by
	// BEGIN/CREATE/ROLLBACK must not fail — the ROLLBACK statement's
	// preflight must not re-parse the edited row from the in-flight
	// header state.)
	if e.tx.inTransaction {
		return nil
	}
	e.schemaParseMu.Lock()
	defer e.schemaParseMu.Unlock()
	for _, ctx := range e.dbList {
		if ctx == nil || ctx.Pager == nil || ctx.Schema == nil {
			continue
		}
		// SQLite validates rows once per schema LOAD, not per statement:
		// writable_schema edits do not change the schema cookie and C does
		// not reload the schema for them (misc4-7.1 corrupts a stored row
		// mid-connection and later statements keep working off the stale
		// in-memory schema). Gate on the (schema cookie, page count) state
		// so an unchanged schema skips re-validation on this connection.
		stamp := e.schemaStateStamp(ctx)
		if e.settings.writableSchema && e.schemaValidated[ctx] != 0 {
			// writable_schema edits do not reload the current connection's parsed
			// schema (SQLite init.c schema-cookie contract); keep prior validation
			// until a fresh connection loads the edited rows.
			continue
		}
		if e.schemaValidated == nil {
			e.schemaValidated = map[*DatabaseContext]uint64{}
		}
		if e.schemaValidated[ctx] == stamp {
			continue
		}
		if err := e.validateLoadedSchemaCtx(ctx); err != nil {
			return err
		}
		// Cache only success: a connection whose schema fails to load keeps
		// reporting on every statement (SQLite aborts each prepare that
		// needs the schema until the schema becomes readable again).
		e.schemaValidated[ctx] = stamp
	}
	return nil
}

// ValidateAttachedSchema implements execddl.DDLContext: it runs the
// sqlite3InitCallback row checks (validateLoadedSchemaCtx) and the trigger
// load validation over a newly opened attached schema BEFORE the database is
// registered. attach.c attachFunc runs sqlite3Init synchronously, so a
// malformed attached schema aborts the ATTACH itself (and the attachment is
// rolled back) instead of surfacing on the next statement. On success the
// context is marked schema-validated so the next statement's preflight does
// not repeat the walk.
func (e *Engine) ValidateAttachedSchema(ctx *DatabaseContext) *Result {
	if ctx == nil {
		return nil
	}
	e.schemaParseMu.Lock()
	defer e.schemaParseMu.Unlock()
	if err := e.validateLoadedSchemaCtx(ctx); err != nil {
		return &Result{Error: err}
	}
	if err := e.dml.ValidateAttachedSchemaTriggers(ctx); err != nil {
		return &Result{Error: err}
	}
	if e.schemaValidated == nil {
		e.schemaValidated = map[*DatabaseContext]uint64{}
	}
	e.schemaValidated[ctx] = e.schemaStateStamp(ctx)
	return nil
}

// schemaStateStamp fingerprints the persisted schema state that
// validateLoadedSchema examines: the header schema cookie (bumped by DDL
// and PRAGMA schema_version) combined with the page count. A matching
// stamp means the rows were validated on this connection already.
func (e *Engine) schemaStateStamp(ctx *DatabaseContext) uint64 {
	hdr := ctx.Pager.Header()
	cookie := uint64(0)
	if len(hdr) >= 44 {
		cookie = uint64(binary.BigEndian.Uint32(hdr[40:44]))
	}
	return cookie<<32 | uint64(ctx.Pager.NumPages())
}

// validateLoadedSchemaCtx validates one database context's schema rows.
func (e *Engine) validateLoadedSchemaCtx(ctx *DatabaseContext) error {
	// sqlite3InitOne (SQLite src/prepare.c) maps header file-format 0 to 1,
	// then rejects versions above SQLITE_MAX_FILE_FORMAT (4) before reading
	// sqlite_schema rows.
	hdr := ctx.Pager.Header()
	if len(hdr) >= 48 {
		// prepare.c casts meta[BTREE_FILE_FORMAT-1] to u8 before the
		// range check. A corrupted high-order byte (altercorrupt's
		// 0x10000004) therefore still denotes format 4, not an
		// unsupported format.
		format := uint32(hdr[47])
		if format == 0 {
			format = 1
		}
		if format > 4 {
			return fmt.Errorf("unsupported file format")
		}
	}
	entries, err := ctx.Schema.GetEntries("")
	if err != nil {
		// The schema btree itself is unreadable: GetEntries already
		// reports "database disk image is malformed" for structural
		// damage (fts3corrupt4 14.2 precedent).
		return err
	}
	mxPage := ctx.Pager.NumPages()
	// Pass 1: register every index rootpage (explicit + autoindex rows).
	idxRoots := schemaIndexRoots(entries)
	// Pass 2: validate each row (sqlite3InitCallback).
	for _, ent := range entries {
		if err := e.validateSchemaEntryRow(ent, mxPage, idxRoots); err != nil {
			return err
		}
	}
	return nil
}

// schemaIndexRoots registers every index's rootpage per table (pass 1),
// for the duplicate check (sqlite3IndexHasDuplicateRootPage is scoped to
// sibling indexes of one table; different tables may legally share nothing,
// but the C check would still be table-scoped — mirror that).
func schemaIndexRoots(entries []*schema.Entry) map[string]map[uint32]string {
	idxRoots := map[string]map[uint32]string{}
	for _, ent := range entries {
		if ent.Type != schema.TypeIndex || ent.RootPage == 0 {
			continue
		}
		m, ok := idxRoots[ent.TblName]
		if !ok {
			m = map[uint32]string{}
			idxRoots[ent.TblName] = m
		}
		if _, dup := m[ent.RootPage]; !dup {
			m[ent.RootPage] = ent.Name
		}
	}
	return idxRoots
}

// duplicateSchemaIndexRoot reports whether root is already registered to a
// DIFFERENT index of the same table.
func duplicateSchemaIndexRoot(idxRoots map[string]map[uint32]string, tblName string, root uint32, name string) bool {
	other, ok := idxRoots[tblName][root]
	return ok && other != name
}

// validateSchemaEntryRow validates one schema row (sqlite3InitCallback).
func (e *Engine) validateSchemaEntryRow(ent *schema.Entry, mxPage uint32, idxRoots map[string]map[uint32]string) error {
	// Triggers and views carry rootpage 0 legitimately (argv[3]==0
	// with SQL text is the trigger/view shape). The argv[3]==0
	// generic-corrupt branch applies only to rows that should have
	// a rootpage; frigolite represents vtab entries with rootpage 0
	// too, so a zero rootpage is never by itself an error here.
	if ent.RootPage == 0 {
		return nil
	}
	if err := e.checkSchemaRootPageRange(ent, mxPage); err != nil {
		return err
	}
	if ent.SQL != "" && (ent.Type == schema.TypeTable || ent.Type == schema.TypeIndex) {
		return e.validateCreateSchemaText(ent, idxRoots)
	}
	if ent.SQL == "" && ent.Type == schema.TypeIndex {
		return e.checkAutoindexSchemaRow(ent, idxRoots)
	}
	return nil
}

// checkSchemaRootPageRange applies the prepare.c rootpage range check,
// relaxed under writable_schema for parseable CREATE rows.
func (e *Engine) checkSchemaRootPageRange(ent *schema.Entry, mxPage uint32) error {
	// With PRAGMA writable_schema ON the oracle tolerates an out-of-range
	// rootpage on a parseable CREATE row: the object stays registered and
	// later DDL heals the file (fkey6-6.2). With it OFF the named
	// "invalid rootpage" error fires ("malformed database schema (t1) - ...").
	if mxPage > 0 && ent.RootPage > mxPage && !e.settings.writableSchema {
		return e.schemaCorrupt(ent.Name, "invalid rootpage")
	}
	return nil
}

// validateCreateSchemaText handles a schema row carrying CREATE SQL.
func (e *Engine) validateCreateSchemaText(ent *schema.Entry, idxRoots map[string]map[uint32]string) error {
	// sqlite3InitCallback (prepare.c:114-165) only prepares when stored SQL
	// begins with CREATE; otherwise non-empty SQL is corrupt without parser
	// detail. This engine retains leading SQL comments in valid CREATE text,
	// so parse those too.
	trimmed := strings.TrimSpace(ent.SQL)
	if strings.HasPrefix(strings.ToLower(trimmed), "cr") || strings.HasPrefix(trimmed, "--") || strings.HasPrefix(trimmed, "/*") {
		return e.validateCreateSchemaRow(ent, idxRoots)
	}
	return e.schemaCorrupt(ent.Name, "")
}

// checkAutoindexSchemaRow handles a SQL-less index row (prepare.c:177-184).
func (e *Engine) checkAutoindexSchemaRow(ent *schema.Entry, idxRoots map[string]map[uint32]string) error {
	if ent.RootPage < 2 || duplicateSchemaIndexRoot(idxRoots, ent.TblName, ent.RootPage, ent.Name) {
		return e.schemaCorrupt(ent.Name, "invalid rootpage")
	}
	return nil
}

// validateCreateSchemaRow parses the stored CREATE text (memoized) and
// checks explicit index rows for duplicate sibling rootpages.
func (e *Engine) validateCreateSchemaRow(ent *schema.Entry, idxRoots map[string]map[uint32]string) error {
	if _, ok := e.schemaParseOK[ent.SQL]; !ok {
		_, perr := parse.ParseSQLSchema(ent.SQL)
		if e.schemaParseOK == nil {
			e.schemaParseOK = map[string]error{}
		}
		e.schemaParseOK[ent.SQL] = perr
	}
	if perr := e.schemaParseOK[ent.SQL]; perr != nil {
		return e.schemaCorrupt(ent.Name, perr.Error())
	}
	if ent.Type == schema.TypeIndex && duplicateSchemaIndexRoot(idxRoots, ent.TblName, ent.RootPage, ent.Name) {
		// build.c:4388-4392: a CREATE INDEX row whose tnum equals
		// a sibling index of the same table is "invalid rootpage".
		return e.schemaCorrupt(ent.Name, "invalid rootpage")
	}
	return nil
}

// schemaCorrupt builds the schema-load corruption error. With PRAGMA
// writable_schema ON, corruptSchema (src/prepare.c:44-45) reports a bare
// SQLITE_CORRUPT — "database disk image is malformed" — instead of the
// named message.
func (e *Engine) schemaCorrupt(name, detail string) error {
	if e.settings.writableSchema {
		return fmt.Errorf("database disk image is malformed")
	}
	if detail == "" {
		return fmt.Errorf("malformed database schema (%s)", name)
	}
	return fmt.Errorf("malformed database schema (%s) - %s", name, detail)
}
