// Package execpragma isolates PRAGMA statement dispatch from the query
// execution engine.
//
// The engine implements the EngineState capability interface (the minimal
// surface pragma handlers need) and registers pragma handlers in a Registry
// keyed by pragma name. The dispatch logic — finding the handler, converting
// the statement, returning the result — lives here so adding a pragma means
// adding a map entry, never editing dispatch code (Open/Closed).
package execpragma

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/pijalu/frigolite/internal/sql"
)

// Result is the outcome of a pragma execution: column names, data rows, and
// an optional error. It is a deliberately minimal subset of the engine's
// result type so this package does not depend on internal/exec.
type Result struct {
	Columns []string
	Rows    [][]interface{}
	Error   error
}

// EngineState is the capability interface a PRAGMA statement may exercise.
// It is the minimal surface the pragma handlers need: header-backed pragmas
// (schema-qualified), cache/report pragmas, boolean engine flags, and a few
// scalar settings. Schema qualifiers are passed as strings ("", "main",
// "temp", or an attached database name); the implementing engine resolves
// them to its database contexts internally.
type EngineState interface {
	// Header-backed pragmas (getter when value is "", setter otherwise).
	DataVersion(schema string) *Result
	DefaultCacheSize(schema, value string) *Result
	UserVersion(schema, value string) *Result
	ApplicationID(schema, value string) *Result
	SchemaVersion(schema, value string) *Result
	PageSize(schema, value string) *Result

	// JournalMode implements PRAGMA journal_mode (getter/setter). The setter
	// enables the WAL write path when value is "wal".
	JournalMode(schema, value string) *Result

	// JournalSizeLimit implements PRAGMA journal_size_limit (getter/setter),
	// the per-database cap applied to a PERSIST journal file after commit.
	JournalSizeLimit(schema, value string) *Result

	// LockingMode implements PRAGMA locking_mode (getter/setter). SQLite
	// tracks it per database (connection-level with a schema qualifier) and
	// the setter echoes the new value as a result row.
	LockingMode(schema, value string) *Result

	// SoftHeapLimit implements PRAGMA soft_heap_limit (pragma.c
	// PragTyp_SOFT_HEAP_LIMIT): any parseable value calls
	// sqlite3_soft_heap_limit64(N) (-1 leaves the limit unchanged) and the
	// pragma always returns the current limit.
	SoftHeapLimit(value string) *Result

	// Synchronous implements PRAGMA synchronous (getter/setter) per
	// schema (pragma.c PragTyp_SYNCHRONOUS): the getter reports the
	// stored safety_level-1 (default 2 = FULL); the setter rejects
	// inside a transaction and is a no-op on temp.
	Synchronous(schema, value string) *Result

	// Multiplex pragmas (src/test_multiplex.c's SQLITE_FCNTL_PRAGMA
	// handlers): they resolve through the named database's multiplexor
	// group and report an empty result when that pager has none (the C's
	// unknown-pragma pass-through).
	MultiplexEnabled(schema string) *Result
	MultiplexChunkSize(schema string) *Result
	MultiplexFileCount(schema string) *Result
	MultiplexTruncate(schema string) *Result

	// TempStore implements PRAGMA temp_store (pragma.c
	// sqlite3PragmaTempStore): the getter reports the connection value
	// (0=default); an actual setter change invalidates the temp storage.
	TempStore(value string) *Result

	// TempStoreDirectory implements the deprecated PRAGMA
	// temp_store_directory (pragma.c PragTyp_TEMP_STORE_DIRECTORY): the
	// getter returns the stored directory (NULL when unset); the setter
	// probes the path and invalidates the temp storage when file-backed.
	TempStoreDirectory(hasValue bool, value string) *Result

	// WalCheckpoint implements PRAGMA wal_checkpoint (PASSIVE|FULL|RESTART|
	// TRUNCATE): it folds the WAL into the main database and resets the WAL.
	WalCheckpoint(schema, value string) *Result

	// BusyTimeout implements PRAGMA busy_timeout (pragma.c
	// PragTyp_BUSY_TIMEOUT): the setter routes to sqlite3_busy_timeout
	// (junk parses as 0 — sqlite3Atoi), the getter reports the current
	// timeout; both forms return a single int row.
	BusyTimeout(schema, value string) *Result

	// WalAutoCheckpoint implements PRAGMA wal_autocheckpoint (pragma.c
	// PragTyp_WAL_AUTOCHECKPOINT): the setter stores the page threshold and
	// both forms return a single row with the effective value — the stored
	// threshold while the default hook is installed, 0 once a custom
	// sqlite3_wal_hook replaced it.
	WalAutoCheckpoint(value string) *Result

	// PageCount returns the current number of pages in the named schema's
	// database (PRAGMA page_count).
	PageCount(schema string) int64

	// MaxPageCount returns or sets PRAGMA max_page_count (the cap on the
	// pager's allocate-page count, mirroring pager.c::mxPgno).
	MaxPageCount(schema, value string) *Result

	// FreelistCount returns the current on-disk freelist count (PRAGMA
	// freelist_count: bytes 36-39 of the database header, the number of
	// free pages reachable from the trunk chain).
	FreelistCount(schema string) int64

	// Cache pragmas.
	CacheSize(schema, value string) *Result
	CacheSpill(schema, value string) *Result
	MmapSize(schema, value string) *Result

	// AutoVacuum returns or sets the auto_vacuum mode (pragma.c
	// getAutoVacuum: 0=none, 1=full, 2=incremental) for a schema. The value
	// is tracked in memory; actual incremental vacuuming is not performed.
	AutoVacuum(schema, value string) *Result

	// IncrementalVacuum performs PRAGMA incremental_vacuum on a schema,
	// following btree.c sqlite3BtreeIncrVacuum (corruption guard on the
	// header freelist count, then the vacuum step work). limit is the
	// N-step cap from `PRAGMA incremental_vacuum(N)` (pragma.c
	// PragTyp_INCREMENTAL_VACUUM; an absent or non-positive N means
	// 0x7fffffff — the VDBE loops OP_IncrVacuum until SQLITE_DONE).
	IncrementalVacuum(schema string, limit int64) *Result

	// Report pragmas.
	LockStatus() *Result
	TableList() ([]sql.ColumnDef, [][]interface{}, error)
	Collations() []string
	DatabaseList() *Result
	CompileOptions() []string

	// Foreign key pragmas.
	ForeignKeyCheck(table, schema string) ([][]interface{}, error)
	ForeignKeyList(table string) *Result

	// Index pragmas.
	IndexInfo(name string, xinfo bool) *Result
	IndexList(table string) *Result

	// Table pragmas.
	TableInfo(xinfo bool, schema, table string) ([]sql.ColumnDef, [][]interface{}, error)

	// Integrity pragmas.
	QuickCheck(table string) *Result

	// QuickCheckMode implements PRAGMA quick_check (quick=true) and
	// PRAGMA integrity_check (quick=false) for schemaName (empty = all
	// schemas): both share the structural walk and the index entry-count
	// comparison, but quick_check skips the per-row index-presence pass
	// (pragma.c "Omit the remaining tests for quick_check").
	QuickCheckMode(schema, table string, quick bool) *Result

	// Encoding.
	Encoding(schema, value string) *Result

	// Boolean engine flags.
	LegacyAlterTable() bool
	SetLegacyAlterTable(b bool)
	RecursiveTriggers() bool
	SetRecursiveTriggers(b bool)
	IgnoreCheckConstraints() bool
	SetIgnoreCheckConstraints(b bool)
	ForeignKeys() bool
	SetForeignKeys(b bool)
	DeferForeignKeys() bool
	SetDeferForeignKeys(b bool)
	InTransaction() bool
	WritableSchema() bool
	SetWritableSchema(b bool)
	QueryOnly() bool
	SetQueryOnly(b bool)
	ShortColumnNames() bool
	SetShortColumnNames(b bool)
	FullColumnNames() bool
	SetFullColumnNames(b bool)
	ReverseUnorderedSelects() bool
	SetReverseUnorderedSelects(b bool)
	CountChanges() bool
	SetCountChanges(b bool)
	CaseSensitiveLike() bool
	SetCaseSensitiveLike(b bool)
	TrustedSchema() bool
	SetTrustedSchema(b bool)

	// SkipScanEnabled toggles the skip-scan query optimizer (mirrors SQLite's
	// SQLITE_SkipScan optimization_control bit). Used by skip-scan tests to
	// verify the alternative plan (regular scan / index) when the optimization
	// is disabled (test/skiptest/skipscan1.test 9.3).
	SkipScanEnabled() bool
	SetSkipScanEnabled(b bool)

	// SecureDelete implements PRAGMA [schema.]secure_delete (getter and
	// setter). The schema-qualified setter updates one schema's value; the
	// unqualified setter updates every attached schema AND MAIN. The
	// unqualified getter returns MAIN's value. Mirrors src/pragma.c
	// PragTyp_SECURE_DELETE.
	SecureDelete(schema, value string) *Result

	// Scalar settings.
	RecursiveCTELimit() int
	SetRecursiveCTELimit(n int)
}

// Handler executes one PRAGMA statement against the engine state. Handlers
// are registered in the pragma handlers map keyed by the uppercased pragma
// name; each handler implements both the getter (no value) and setter (value)
// forms.
type Handler func(st EngineState, s *sql.PragmaStmt) *Result

// Registry dispatches PRAGMA statements to registered handlers.
type Registry struct {
	handlers map[string]Handler
}

// New creates a Registry with all supported pragma handlers registered.
func New() *Registry {
	r := &Registry{handlers: make(map[string]Handler, len(pragmaHandlers))}
	for name, h := range pragmaHandlers {
		r.handlers[name] = h
	}
	return r
}

// Register adds or replaces the handler for a pragma name (uppercased).
// It is the Open/Closed seam: adding a pragma means registering a handler,
// never editing Handle.
func (r *Registry) Register(name string, h Handler) {
	r.handlers[strings.ToUpper(name)] = h
}

// Handle dispatches a PRAGMA statement to its registered handler. Unknown
// pragma names return an empty result, matching SQLite's behavior for
// pragmas it does not recognize.
func (r *Registry) Handle(st EngineState, s *sql.PragmaStmt) *Result {
	if h, ok := r.handlers[strings.ToUpper(s.Name)]; ok {
		return h(st, s)
	}
	return &Result{}
}

// pragmaGetOnly wraps a getter-only pragma: a setter form (a value) is a no-op
// returning an empty result, matching the current engine behavior.
func pragmaGetOnly(get func(st EngineState) *Result) Handler {
	return func(st EngineState, s *sql.PragmaStmt) *Result {
		if s.Value != "" {
			return &Result{}
		}
		return get(st)
	}
}

// pragmaBoolHandler builds a boolean engine-flag pragma: the getter reports
// the flag as 0/1 and the setter parses the value with boolPragma.
func pragmaBoolHandler(get func(st EngineState) bool, set func(st EngineState, b bool)) Handler {
	return func(st EngineState, s *sql.PragmaStmt) *Result {
		if s.Value != "" {
			set(st, boolPragma(s.Value))
			return &Result{}
		}
		return &Result{Rows: [][]interface{}{{boolToInt(get(st))}}}
	}
}

// boolPragma reports whether a pragma value string is truthy.
func boolPragma(v string) bool {
	return v == "1" || strings.EqualFold(v, "ON") || strings.EqualFold(v, "TRUE")
}

// boolToInt converts a boolean to an integer (0 or 1).
func boolToInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// pragmaHandlers maps every supported PRAGMA name to its handler. The map is
// the Open/Closed seam: adding a pragma means adding an entry, never editing
// the dispatch logic.
var pragmaHandlers = map[string]Handler{
	// --- Header-backed pragmas (getter + setter) ---
	"DATA_VERSION": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.DataVersion(s.Schema)
	},
	"DEFAULT_CACHE_SIZE": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.DefaultCacheSize(s.Schema, s.Value)
	},
	"USER_VERSION": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.UserVersion(s.Schema, s.Value)
	},
	"APPLICATION_ID": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.ApplicationID(s.Schema, s.Value)
	},
	"SCHEMA_VERSION": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.SchemaVersion(s.Schema, s.Value)
	},
	"PAGE_SIZE": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.PageSize(s.Schema, s.Value)
	},

	// --- Multiplex pragmas (test_multiplex.c file controls) ---
	"MULTIPLEX_ENABLED": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.MultiplexEnabled(s.Schema)
	},
	"MULTIPLEX_CHUNKSIZE": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.MultiplexChunkSize(s.Schema)
	},
	"MULTIPLEX_FILECOUNT": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.MultiplexFileCount(s.Schema)
	},
	"MULTIPLEX_TRUNCATE": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.MultiplexTruncate(s.Schema)
	},

	// --- Cache pragmas ---
	"CACHE_SIZE": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.CacheSize(s.Schema, s.Value)
	},
	"CACHE_SPILL": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.CacheSpill(s.Schema, s.Value)
	},

	// --- Report pragmas ---
	"LOCK_STATUS": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.LockStatus()
	},
	"TABLE_LIST": func(st EngineState, s *sql.PragmaStmt) *Result {
		cols, rows, err := st.TableList()
		if err != nil {
			return &Result{Error: err}
		}
		names := make([]string, len(cols))
		for i, c := range cols {
			names[i] = c.Name
		}
		return &Result{Columns: names, Rows: rows}
	},
	"COLLATION_LIST": func(st EngineState, s *sql.PragmaStmt) *Result {
		var rows [][]interface{}
		seq := int64(0)
		for _, c := range []string{"BINARY", "NOCASE", "RTRIM"} {
			rows = append(rows, []interface{}{seq, c})
			seq++
		}
		for _, c := range st.Collations() {
			rows = append(rows, []interface{}{seq, c})
			seq++
		}
		return &Result{Columns: []string{"seq", "name"}, Rows: rows}
	},

	// --- Foreign key pragmas (value is a table name / arg) ---
	"FOREIGN_KEY_CHECK": func(st EngineState, s *sql.PragmaStmt) *Result {
		rows, err := st.ForeignKeyCheck(s.Value, s.Schema)
		if err != nil {
			return &Result{Error: err}
		}
		return &Result{Columns: []string{"table", "rowid", "parent", "fkid"}, Rows: rows}
	},
	"FOREIGN_KEY_LIST": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.ForeignKeyList(s.Value)
	},

	// --- Index pragmas (value is an index/table name) ---
	"INDEX_INFO": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.IndexInfo(s.Value, false)
	},
	"INDEX_XINFO": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.IndexInfo(s.Value, true)
	},
	"INDEX_LIST": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.IndexList(s.Value)
	},

	// --- Table pragmas (value is a table name) ---
	"TABLE_INFO": func(st EngineState, s *sql.PragmaStmt) *Result {
		cols, rows, err := st.TableInfo(false, s.Schema, s.Value)
		if err != nil {
			return &Result{Error: err}
		}
		names := make([]string, len(cols))
		for i, c := range cols {
			names[i] = c.Name
		}
		return &Result{Columns: names, Rows: rows}
	},
	"TABLE_XINFO": func(st EngineState, s *sql.PragmaStmt) *Result {
		cols, rows, err := st.TableInfo(true, s.Schema, s.Value)
		if err != nil {
			return &Result{Error: err}
		}
		names := make([]string, len(cols))
		for i, c := range cols {
			names[i] = c.Name
		}
		return &Result{Columns: names, Rows: rows}
	},

	// --- Integrity pragmas (value is an optional arg) ---
	"QUICK_CHECK": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.QuickCheckMode(s.Schema, s.Value, true)
	},
	"INTEGRITY_CHECK": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.QuickCheckMode(s.Schema, s.Value, false)
	},

	// --- Boolean engine-flag pragmas ---
	"LEGACY_ALTER_TABLE": pragmaBoolHandler(
		func(st EngineState) bool { return st.LegacyAlterTable() },
		func(st EngineState, b bool) { st.SetLegacyAlterTable(b) },
	),
	"RECURSIVE_TRIGGERS": pragmaBoolHandler(
		func(st EngineState) bool { return st.RecursiveTriggers() },
		func(st EngineState, b bool) { st.SetRecursiveTriggers(b) },
	),
	"IGNORE_CHECK_CONSTRAINTS": func(st EngineState, s *sql.PragmaStmt) *Result {
		if s.Value != "" {
			st.SetIgnoreCheckConstraints(boolPragma(s.Value))
			return &Result{}
		}
		return &Result{}
	},
	"FOREIGN_KEYS": func(st EngineState, s *sql.PragmaStmt) *Result {
		if s.Value != "" {
			// SQLite: enabling/disabling foreign key constraints inside a
			// transaction has NO effect (R-46649-58537). The setter is only
			// honored outside a transaction (autocommit mode).
			if !st.InTransaction() {
				st.SetForeignKeys(boolPragma(s.Value))
			}
			return &Result{}
		}
		return &Result{Rows: [][]interface{}{{boolToInt(st.ForeignKeys())}}}
	},
	"DEFER_FOREIGN_KEYS": func(st EngineState, s *sql.PragmaStmt) *Result {
		if s.Value != "" {
			if st.DeferForeignKeys() && !st.InTransaction() {
				return &Result{Error: fmt.Errorf("defer_foreign_keys only supported inside a transaction")}
			}
			st.SetDeferForeignKeys(boolPragma(s.Value))
			return &Result{}
		}
		return &Result{Rows: [][]interface{}{{boolToInt(st.DeferForeignKeys())}}}
	},
	"WRITABLE_SCHEMA": func(st EngineState, s *sql.PragmaStmt) *Result {
		if s.Value != "" {
			st.SetWritableSchema(boolPragma(s.Value))
			return &Result{}
		}
		return &Result{}
	},
	"QUERY_ONLY": pragmaBoolHandler(
		func(st EngineState) bool { return st.QueryOnly() },
		func(st EngineState, b bool) { st.SetQueryOnly(b) },
	),
	"SHORT_COLUMN_NAMES": pragmaBoolHandler(
		func(st EngineState) bool { return st.ShortColumnNames() },
		func(st EngineState, b bool) { st.SetShortColumnNames(b) },
	),
	"FULL_COLUMN_NAMES": pragmaBoolHandler(
		func(st EngineState) bool { return st.FullColumnNames() },
		func(st EngineState, b bool) { st.SetFullColumnNames(b) },
	),
	"REVERSE_UNORDERED_SELECTS": pragmaBoolHandler(
		func(st EngineState) bool { return st.ReverseUnorderedSelects() },
		func(st EngineState, b bool) { st.SetReverseUnorderedSelects(b) },
	),
	"COUNT_CHANGES": pragmaBoolHandler(
		func(st EngineState) bool { return st.CountChanges() },
		func(st EngineState, b bool) { st.SetCountChanges(b) },
	),
	"CASE_SENSITIVE_LIKE": func(st EngineState, s *sql.PragmaStmt) *Result {
		// PragFlg_NoColumns (pragma.h): the pragma sets the LIKE
		// case-sensitivity flag and NEVER returns a row — the no-argument
		// form is a no-op that produces no result (like.test 1.5.3's batch
		// "PRAGMA case_sensitive_like; SELECT ..." returns only the SELECT
		// rows).
		if s.Value != "" {
			st.SetCaseSensitiveLike(boolPragma(s.Value))
		}
		return &Result{}
	},
	"TRUSTED_SCHEMA": pragmaBoolHandler(
		func(st EngineState) bool { return st.TrustedSchema() },
		func(st EngineState, b bool) { st.SetTrustedSchema(b) },
	),
	"SKIP_SCAN": pragmaBoolHandler(
		func(st EngineState) bool { return st.SkipScanEnabled() },
		func(st EngineState, b bool) { st.SetSkipScanEnabled(b) },
	),
	"SECURE_DELETE": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.SecureDelete(s.Schema, s.Value)
	},

	// --- Encoding / journal mode / limits ---
	"ENCODING": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.Encoding(s.Schema, s.Value)
	},
	"JOURNAL_MODE": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.JournalMode(s.Schema, s.Value)
	},
	"JOURNAL_SIZE_LIMIT": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.JournalSizeLimit(s.Schema, s.Value)
	},
	"WAL_CHECKPOINT": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.WalCheckpoint(s.Schema, s.Value)
	},
	"RECURSIVE_CTE_LIMIT": func(st EngineState, s *sql.PragmaStmt) *Result {
		if s.Value == "" {
			return &Result{}
		}
		if n, err := strconv.Atoi(s.Value); err == nil && n >= 0 {
			st.SetRecursiveCTELimit(n)
		}
		return &Result{Rows: [][]interface{}{{int64(st.RecursiveCTELimit())}}}
	},
	"MMAP_SIZE": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.MmapSize(s.Schema, s.Value)
	},

	// --- Simple getters (setter form is a no-op) ---
	"DATABASE_VERSION": pragmaGetOnly(func(st EngineState) *Result {
		return &Result{Rows: [][]interface{}{{int64(1)}}}
	}),
	"PAGE_COUNT": func(st EngineState, s *sql.PragmaStmt) *Result {
		if s.Value != "" {
			return &Result{}
		}
		// SQLite names the result column "page_count" (pragma.c PragTyp_PAGE_COUNT).
		return &Result{Columns: []string{"page_count"}, Rows: [][]interface{}{{st.PageCount(s.Schema)}}}
	},
	"MAX_PAGE_COUNT": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.MaxPageCount(s.Schema, s.Value)
	},
	"FREELIST_COUNT": func(st EngineState, s *sql.PragmaStmt) *Result {
		// P8.INCRVACUUM.phase7: read the actual on-disk freelist count
		// from the header instead of returning a hard-coded 0. The
		// previous hard-coded 0 hid the mismatch between the in-memory
		// freelist state and the on-disk chain — the integrity check
		// would report "Freelist: size is N but should be M" while
		// PRAGMA freelist_count itself showed 0, masking the bug.
		//
		// The pragma is schema-qualified (PRAGMA aux.freelist_count reads
		// the aux file's header — pragma2-3.1) and read-only: a value-
		// bearing form ignores the value and still returns the count row
		// (pragma2-3.2/3.3: "PRAGMA freelist_count = 500" yields the
		// current count like the bare getter).
		return &Result{Rows: [][]interface{}{{st.FreelistCount(s.Schema)}}}
	},
	"AUTO_VACUUM": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.AutoVacuum(s.Schema, s.Value)
	},
	"INCREMENTAL_VACUUM": func(st EngineState, s *sql.PragmaStmt) *Result {
		// pragma.c PragTyp_INCREMENTAL_VACUUM: an absent, non-integer,
		// or non-positive N means "no limit" (0x7fffffff).
		limit := int64(0x7fffffff)
		if s.Value != "" {
			if n, err := strconv.ParseInt(s.Value, 10, 32); err == nil && n > 0 {
				limit = n
			}
		}
		return st.IncrementalVacuum(s.Schema, limit)
	},
	// PRAGMA synchronous — getter/setter on the addressed schema.
	// Mirrors src/pragma.c PragTyp_SYNCHRONOUS (line 1132): the setter
	// rejects inside a transaction ("Safety level may not be changed
	// inside a transaction"), is a silent no-op on temp, and stores
	// (getSafetyLevel+1)&3; the getter reports safety_level-1.
	"SYNCHRONOUS": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.Synchronous(s.Schema, s.Value)
	},
	// PRAGMA busy_timeout — mirrors src/pragma.c PragTyp_BUSY_TIMEOUT
	// (line 1463): sqlite3_busy_timeout(db, N) for the setter (junk is 0),
	// db->busyTimeout for the getter; both returnSingleInt.
	"BUSY_TIMEOUT": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.BusyTimeout(s.Schema, s.Value)
	},
	// PRAGMA wal_autocheckpoint — mirrors src/pragma.c
	// PragTyp_WAL_AUTOCHECKPOINT (line 2409): the setter stores the
	// threshold (sqlite3Atoi semantics — junk is 0, so =OFF stores 0) and
	// both forms returnSingleInt the effective value (the stored threshold
	// under the default hook, 0 under a custom sqlite3_wal_hook).
	"WAL_AUTOCHECKPOINT": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.WalAutoCheckpoint(s.Value)
	},
	// PRAGMA temp_store — mirrors src/pragma.c PragTyp_TEMP_STORE /
	// sqlite3PragmaTempStore: an actual value change invalidates the temp
	// storage ("temporary storage cannot be changed from within a
	// transaction" when the temp btree is open inside a transaction).
	"TEMP_STORE": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.TempStore(s.Value)
	},
	"LOCKING_MODE": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.LockingMode(s.Schema, s.Value)
	},
	"READ_UNCOMMITTED": pragmaGetOnly(func(st EngineState) *Result {
		return &Result{Rows: [][]interface{}{{int64(0)}}}
	}),
	"SOFT_HEAP_LIMIT": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.SoftHeapLimit(s.Value)
	},
	"THREADS": pragmaGetOnly(func(st EngineState) *Result {
		return &Result{Rows: [][]interface{}{{int64(1)}}}
	}),
	"DATABASE_LIST": pragmaGetOnly(func(st EngineState) *Result {
		return st.DatabaseList()
	}),
	"TABLE_X": pragmaGetOnly(func(st EngineState) *Result {
		return &Result{Columns: []string{"oid", "colX"}, Rows: [][]interface{}{{int64(0), ""}}}
	}),
	"SCHEMA_TABLE": pragmaGetOnly(func(st EngineState) *Result {
		return &Result{Columns: []string{"type", "name", "tbl_name", "rootpage", "sql"}}
	}),
	"COMPILE_OPTIONS": pragmaGetOnly(func(st EngineState) *Result {
		opts := st.CompileOptions()
		rows := make([][]interface{}, 0, len(opts))
		for _, o := range opts {
			rows = append(rows, []interface{}{o})
		}
		return &Result{Columns: []string{"compile_options"}, Rows: rows}
	}),

	// PRAGMA error / error=MSG / error=N — a SQLite test pragma that
	// forces the engine to return an error from the next statement.
	// Mirrors the sqlite3_test_control SQLITE_TESTCTRL_PRAGMA_ERROR
	// path. Maps to the same error codes SQLITE uses:
	//   - bare `PRAGMA error`         → SQLITE_ERROR (1)  "SQL logic error"
	//   - `PRAGMA error='MSG'`        → SQLITE_ERROR (1)  "MSG"
	//   - `PRAGMA error='N MSG'`      → code N            "MSG"
	//   - `PRAGMA error=N`            → code N            standard message
	// Implemented as a setter-only pragma that always returns the
	// requested error (no getter form). The pure-Go engine has no
	// statement-journal so the error is returned immediately rather
	// than on the next statement — matches the harness's
	// `catchsql {PRAGMA error}` pattern.
	"ERROR": func(st EngineState, s *sql.PragmaStmt) *Result {
		// SQLITE error code → standard message. SQLite uses
		// sqlite3ErrStr() (src/main.c) for the standard messages; the
		// most common is SQLITE_NOMEM (7) → "out of memory".
		code := int64(1) // SQLITE_ERROR
		msg := "SQL logic error"
		v := strings.TrimSpace(s.Value)
		if v != "" {
			// Strip optional surrounding single quotes.
			if len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'' {
				v = v[1 : len(v)-1]
			}
			// Try parsing as a bare numeric code (PRAGMA error=7).
			if n, err := strconv.ParseInt(v, 10, 32); err == nil {
				code = n
				v = ""
			} else if sp := strings.IndexByte(v, ' '); sp > 0 {
				// "7 out of memory" → code=7, msg="out of memory".
				if n, err := strconv.ParseInt(v[:sp], 10, 32); err == nil {
					code = n
					v = strings.TrimSpace(v[sp+1:])
				}
			}
			if v != "" {
				msg = v
			} else {
				// Bare numeric code: pick the standard SQLite message.
				switch code {
				case 7:
					msg = "out of memory"
				default:
					msg = "SQL logic error"
				}
			}
		}
		return &Result{Error: fmt.Errorf("%s", msg)}
	},

	// PRAGMA temp_store_directory — a deprecated SQLite pragma that
	// returns/sets the directory used for temporary database files.
	// Mirrors src/pragma.c PragTyp_TEMP_STORE_DIRECTORY: the getter
	// returns the stored directory (NULL when unset); the setter probes
	// the path ("not a writable directory") and invalidates the temp
	// storage when file-backed, so pre-existing temp tables vanish
	// (pragma-9.10).
	"TEMP_STORE_DIRECTORY": func(st EngineState, s *sql.PragmaStmt) *Result {
		return st.TempStoreDirectory(s.HasValue, s.Value)
	},
}
