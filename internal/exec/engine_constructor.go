package exec

import (
	"strings"

	"github.com/pijalu/frigolite/internal/execconstraint"
	"github.com/pijalu/frigolite/internal/execddl"
	"github.com/pijalu/frigolite/internal/execdml"
	"github.com/pijalu/frigolite/internal/execexpr"
	"github.com/pijalu/frigolite/internal/execpragma"
	"github.com/pijalu/frigolite/internal/execquery"
	"github.com/pijalu/frigolite/internal/exectrigger"
	"github.com/pijalu/frigolite/internal/fts"
	"github.com/pijalu/frigolite/internal/fts5"
	"github.com/pijalu/frigolite/internal/function"
	"github.com/pijalu/frigolite/internal/lockreg"
	"github.com/pijalu/frigolite/internal/pager"
	"github.com/pijalu/frigolite/internal/sql"
	"github.com/pijalu/frigolite/internal/vtab"
)

// NewEngine creates a new execution engine.
func NewEngine(pg *pager.Pager) *Engine {
	mainCtx, tempCtx := newEngineContexts(pg)
	e := &Engine{
		databases: map[string]*DatabaseContext{
			"MAIN": mainCtx,
		},
		connID:             lockreg.NewConnID(),
		dbList:             []*DatabaseContext{mainCtx},
		mainDB:             mainCtx,
		pager:              mainCtx.Pager,
		schema:             mainCtx.Schema,
		funcs:              function.NewRegistry(),
		vtabs:              vtab.NewRegistry(),
		collations:         make(map[string]func(a, b string) int),
		encoding:           encodingName(headerTextEncoding(pg)),
		ftsTables:          make(map[string]*fts.FTS3Table),
		fts5Tables:         make(map[string]*fts5.Table),
		ftsDeleteDepth:     make(map[string]int),
		unionFileDBs:       make(map[unionFileKey]*unionFileDBHandle),
		unionVtabInstances: make(map[string]vtab.VirtualTable),
		settings:           newEngineSettings(),
		caches: tableCaches{
			colCache:       make(map[string][]sql.ColumnDef),
			stmtCache:      make(map[string][]sql.Stmt),
			tableRootPages: make(map[tableRootKey]uint32),
			tableCache:     make(map[string]*cachedTableEntry),
			nextRowIDCache: make(map[rowidCacheKey]int64),
			autoIncSeq:     make(map[rowidCacheKey]int64),
			viewDefCache:   make(map[string][]sql.ColumnDef),
		},
		pragmas: execpragma.New(),
	}
	e.bindInterruptProbe(mainCtx.Pager)
	e.expr = execexpr.New(e)
	e.selectEngine = execquery.NewSelectEngine(e)
	// Function implementations that render BLOB values as text must decode
	// those bytes per the database encoding (OP_Column tags disk blobs with
	// the header encoding; windowC-2.x).
	e.funcs.SetEncoding(e.encoding)
	e.dml = execdml.NewDMLExecutor(e)
	e.setPagerLayoutHook(mainCtx.Pager)
	e.ddl = execddl.NewDDLExecutor(e)
	e.constraints = execconstraint.New(e)
	e.triggers = exectrigger.New()
	if tempCtx != nil {
		e.databases["TEMP"] = tempCtx
		e.databases["TEMPORARY"] = tempCtx
		e.dbList = append(e.dbList, tempCtx)
		e.setPagerLayoutHook(tempCtx.Pager)
	}
	e.registerVTabModules()
	e.registerEngineFuncs()
	// P8.INCRVACUUM.phase9 follow-up: restore the auto_vacuum mode from
	// the on-disk header so re-opened databases behave like the SQLite
	// engine (which bakes the mode into header[52:56]/[64:68]). Without
	// this, a re-opened database silently runs in NONE mode even though
	// the file was created with PRAGMA auto_vacuum=1, and pages freed
	// by subsequent DELETEs/DROPs stay on the freelist forever.
	if mode := pg.ReadAutoVacuumFromHeader(); mode != 0 {
		if e.settings.autoVacuumModes == nil {
			e.settings.autoVacuumModes = make(map[string]int64)
		}
		e.settings.autoVacuumModes["main"] = int64(mode)
		pg.SetAutoVacuum(mode > 0)
	}
	return e
}

// setPagerLayoutHook wires pg's page-layout change hook to the DML executor's
// write-tree invalidation: the insert path caches one b-tree wrapper per
// (pager, root, kind) and the wrapper snapshots the page geometry at build
// time, so an in-place layout replacement — VACUUM's ResetToEmpty at a
// pending page size, a backup's full-image replace, a materialized reserve
// change — must drop it (see execdml.DMLExecutor.InvalidateWriteTree).
// The engine's recycled-wrapper free list is purged by the same hook: its
// cargo is closed wrappers with snapshot geometry, and dropping it is
// cheaper than proving which pagers the layout change touched (the next
// acquire rebuilds fresh via NewBTree). Installed for every database pager:
// main/temp at connection open, each ATTACH'd database at AppendDBList.
func (e *Engine) setPagerLayoutHook(pg *pager.Pager) {
	if pg != nil {
		pg.SetLayoutHook(func() {
			e.treeFree.Purge()
			e.dml.InvalidateWriteTree()
		})
	}
}

// newEngineSettings returns the connection defaults (src/main.c openDatabase
// defaults: SQLITE_LIMIT_EXPR_DEPTH, SQLITE_MAX_COLUMN, SQLITE_MAX_LENGTH,
// DQS on, short_column_names on, trusted_schema on, cache_spill on).
func newEngineSettings() engineSettings {
	return engineSettings{
		recursiveCTELimit:   1000000,
		exprDepthLimit:      1000,       // SQLite default SQLITE_LIMIT_EXPR_DEPTH
		columnLimit:         2000,       // SQLite default SQLITE_MAX_COLUMN
		lengthLimit:         1000000000, // SQLite default SQLITE_MAX_LENGTH
		sqlLengthLimit:      1000000000, // SQLITE_LIMIT_SQL_LENGTH
		compoundSelectLimit: 500,        // SQLITE_LIMIT_COMPOUND_SELECT
		vdbeOpLimit:         250000000,  // SQLITE_LIMIT_VDBE_OP
		functionArgLimit:    127,        // SQLITE_LIMIT_FUNCTION_ARG
		likePatternLimit:    50000,      // SQLITE_LIMIT_LIKE_PATTERN_LENGTH
		variableNumberLimit: 32766,      // SQLITE_LIMIT_VARIABLE_NUMBER
		workerThreadsLimit:  8,          // SQLITE_LIMIT_WORKER_THREADS
		schemaLimit:         0,          // SQLITE_LIMIT_SCHEMA (0 = unlimited)
		dqsDDL:              true,       // SQLite default: double-quoted strings allowed in DDL
		dqsDML:              true,       // SQLite default: double-quoted strings allowed in DML
		shortColumnNames:    true,       // SQLite default: short_column_names=ON
		fullColumnNames:     false,      // SQLite default: full_column_names=OFF
		trustedSchema:       true,       // SQLite default: trusted_schema=ON
		cacheSpillEnabled:   true,
		skipScanEnabled:     true, // SQLite default: skip-scan optimization ON
		secureDeletes:       make(map[string]int64),
		mainSecureDelete:    2, // SQLITE_FAST_SECURE_DELETE equivalent (test/securedel.test DEFAULT_SECDEL=2)
		defaultSecureDelete: 2, // Mirrors SQLite's SQLITE_FAST_SECURE_DELETE build option
		synchronousLevels:   make(map[string]int64),
		walAutoCheckpoint:   1000, // SQLITE_DEFAULT_WAL_AUTOCHECKPOINT (wal.c)
		lockingModes:        make(map[string]string),
	}
}

// getDB returns the database context for a given schema name.
// Returns nil if the schema is not found.

// UnregisterVTabModulesExcept drops every virtual table module EXCEPT the
// named ones (SQLite's sqlite3_drop_modules test command keeps the named
// modules and removes all others; fts3dropmod.test).
func (e *Engine) UnregisterVTabModulesExcept(keep []string) {
	keepSet := make(map[string]bool, len(keep))
	for _, k := range keep {
		keepSet[strings.ToLower(k)] = true
	}
	for _, name := range e.vtabs.List() {
		if !keepSet[name] {
			e.vtabs.Unregister(name)
		}
	}
}

// PagerReadOnly reports whether the main pager was opened read-only
// (SQLITE_OPEN_READONLY).
func (e *Engine) PagerReadOnly() bool { return e.pager.ReadOnly() }
