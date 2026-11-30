// Package exec implements query execution.
package exec

import (
	"encoding/binary"
	"fmt"
	"github.com/pijalu/frigolite/internal/lockreg"
	"strconv"
	"strings"

	"github.com/pijalu/frigolite/internal/pager"
	"github.com/pijalu/frigolite/internal/storage"
)

// sqliteVersionNumber is the SQLite version written to header bytes
// 96..99 on every commit (pager.c pager_write_changecounter uses
// SQLITE_VERSION_NUMBER). 3045000 = 3.45.0.
const sqliteVersionNumber uint32 = 3045000

// updateDBHeaderField modifies one field of the database header of ctx and
// persists it by marking page 1 dirty (the header lives in the first 100 bytes
// of page 1). The in-memory pager header is kept in sync so later reads see
// the new value.
func (e *Engine) updateDBHeaderField(ctx *DatabaseContext, mutate func(*storage.DatabaseHeader)) error {
	encoded, err := e.editedDBHeader(ctx, mutate)
	if err != nil {
		return err
	}
	ctx.Pager.SetHeader(encoded)
	pg, err := ctx.Pager.ReadPage(1)
	if err != nil {
		// In-memory pagers and fresh databases always have page 1; a read
		// failure means the database has no page 1 yet (unusual), so just
		// keep the in-memory header.
		return nil
	}
	copy(pg.Data[:storage.HeaderSize], encoded)
	return ctx.Pager.WritePage(pg)
}

// updateDBHeaderFieldCached updates the header image and page 1's cached
// bytes without marking the page dirty. PRAGMA page_size on an empty database
// uses it: C leaves the file untouched until the first schema write
// (btree.c:3533 fixes the page size only when newDatabase materialises page 1).
func (e *Engine) updateDBHeaderFieldCached(ctx *DatabaseContext, mutate func(*storage.DatabaseHeader)) error {
	encoded, err := e.editedDBHeader(ctx, mutate)
	if err != nil {
		return err
	}
	ctx.Pager.SetHeader(encoded)
	pg, err := ctx.Pager.ReadPage(1)
	if err != nil {
		return nil
	}
	copy(pg.Data[:storage.HeaderSize], encoded)
	return nil
}

// editedDBHeader parses the current header (or builds a default one for a
// fresh database), applies mutate, and returns the encoded bytes.
func (e *Engine) editedDBHeader(ctx *DatabaseContext, mutate func(*storage.DatabaseHeader)) ([]byte, error) {
	if ctx == nil {
		ctx = e.mainDB
	}
	if ctx.Pager == nil {
		return nil, nil
	}
	hdr := ctx.Pager.Header()
	var dh *storage.DatabaseHeader
	var err error
	if hdr == nil {
		dh = storage.DefaultHeader(ctx.Pager.PageSize())
	} else {
		dh, err = storage.ParseHeader(hdr)
		if err != nil {
			return nil, err
		}
	}
	mutate(dh)
	return dh.Encode(), nil
}

// headerFor returns the parsed database header for ctx, or nil when the
// pager has no header (fresh in-memory database being created).
func (e *Engine) headerFor(ctx *DatabaseContext) *storage.DatabaseHeader {
	if ctx == nil {
		ctx = e.mainDB
	}
	hdr := ctx.Pager.Header()
	if hdr == nil {
		return nil
	}
	dh, err := storage.ParseHeader(hdr)
	if err != nil {
		return nil
	}
	return dh
}

// execPragmaDataVersion implements PRAGMA data_version. The value is a
// per-connection counter that starts at 1 and changes only when another
// connection commits to the database (observed via the external-modification
// check). Commits made by THIS connection do not change the reported version
// (SQLite: "unchanged for commits made on the same database connection").
func (e *Engine) execPragmaDataVersion(ctx *DatabaseContext) *Result {
	if e.settings.dataVersion == 0 {
		e.settings.dataVersion = 1
	}
	return &Result{Rows: [][]interface{}{{e.settings.dataVersion}}}
}

// updateFileChangeCounter increments the database file's change counter
// (header offset 24) and records the new data_version for THIS connection.
// SQLite increments the counter on every write transaction commit; a
// connection's own commits do not change its data_version view because it
// caches the pre-commit value. We therefore keep the pre-commit value: the
// file counter moves forward for other connections while this connection's
// reported data_version stays put.
//
// An in-memory database never bumps the counter, matching SQLite: a :memory:
// database is a temp pager, and pager.c sets changeCountDone for temp files
// ("pPager->changeCountDone = pPager->tempFile", src/pager.c:1145, ticket
// fb3b3024ea238d5c), so pager_incr_changecounter is skipped and the counter
// of a :memory: database stays where it started — PRAGMA data_version is a
// constant there, and the file counter SQLITE_FCNTL_DATA_VERSION reports does
// not move either. Nothing can observe the difference: a memory pager has no
// file for another connection to write, and the external-modification check
// reads the file's header (pager.FileChangeCounter is this pager's own copy).
func (e *Engine) updateFileChangeCounter(ctx *DatabaseContext) {
	if ctx == nil {
		ctx = e.mainDB
	}
	if ctx == nil || ctx.Pager == nil || ctx.Pager.IsMemory() {
		return
	}
	// WAL mode never bumps the FILE header change counter: C's
	// sqlite3PagerCommitPhaseOne returns through the pagerWalFrames path
	// before the change-counter block (pager.c:6496 — `if( pagerUseWal(...))
	// { ...pagerWalFrames... }`), so a WAL commit leaves the db header's
	// counter stale. Page 1 enters the WAL only when the b-tree itself
	// dirtied it (a schema-cookie change) — walvfs-1.0's 5 frames, not 8.
	if ctx.Pager.WALMode() {
		return
	}
	if count, ok, err := e.bumpFileChangeCounterFast(ctx); ok {
		if err == nil && ctx.Schema != nil {
			// Record the counter this connection wrote so external-mod
			// detection does not invalidate the pager cache for our own
			// commit.
			ctx.Schema.NoteOwnWrite(count)
		}
		return
	}
	e.updateFileChangeCounterSlow(ctx)
}

// bumpFileChangeCounterFast is the per-statement fast path of
// updateFileChangeCounter: it patches the four fields the bump moves (and
// normalizes the payload-fraction bytes, clearing the reserved window) in the
// pager's cached header IN PLACE — the byte-identical result of the general
// path's ParseHeader→mutate→Encode→SetHeader round trip, which rewrites the
// same 100 bytes — then mirrors them into page 1. It returns count=0 (with
// err=nil) when the header shape is not the fast path's (no cached header,
// short, bad magic): the caller falls back to the general path. err is
// non-nil only when the page-1 mirror's WritePage fails, in which case — as
// in the general path — the in-memory header keeps the bump and the schema
// own-write note is skipped.
func (e *Engine) bumpFileChangeCounterFast(ctx *DatabaseContext) (uint32, bool, error) {
	if ctx == nil || ctx.Pager == nil || ctx.Pager.IsMemory() {
		return 0, false, nil
	}
	hdr := ctx.Pager.Header()
	if len(hdr) < storage.HeaderSize || string(hdr[:16]) != storage.HeaderMagic {
		return 0, false, nil
	}
	newCount := binary.BigEndian.Uint32(hdr[24:28]) + 1
	numPages := ctx.Pager.NumPages()
	if !ctx.Pager.AmendHeader(func(h []byte) {
		// The ParseHeader→Encode round trip normalizes zero payload-fraction
		// bytes to their format defaults and zeroes the reserved 72..92
		// window Encode never writes; reproduce both so the amended bytes
		// match the general path's encoded image exactly.
		if h[21] == 0 {
			h[21] = storage.MaxEmbeddedFraction
		}
		if h[22] == 0 {
			h[22] = storage.MinEmbeddedFraction
		}
		if h[23] == 0 {
			h[23] = storage.LeafEmbeddedFraction
		}
		binary.BigEndian.PutUint32(h[24:28], newCount)
		binary.BigEndian.PutUint32(h[28:32], numPages)
		clear(h[72:92])
		binary.BigEndian.PutUint32(h[92:96], newCount)
		binary.BigEndian.PutUint32(h[96:100], sqliteVersionNumber)
	}) {
		return 0, false, nil
	}
	// Persist: page 1's Data must carry the header bytes and be marked dirty
	// so the next Flush writes it — the same ReadPage→copy→WritePage sequence
	// updateDBHeaderField runs (a read failure keeps the in-memory header
	// only; a write failure surfaces to the caller).
	pg, err := ctx.Pager.ReadPage(1)
	if err != nil {
		return newCount, true, nil
	}
	copy(pg.Data[:storage.HeaderSize], ctx.Pager.Header())
	return newCount, true, ctx.Pager.WritePage(pg)
}

// updateFileChangeCounterSlow is the general updateFileChangeCounter path for
// headers the fast path does not model (fresh databases with no cached
// header, malformed magic): parse, mutate through updateDBHeaderField, note
// the own-write.
func (e *Engine) updateFileChangeCounterSlow(ctx *DatabaseContext) {
	dh := e.headerFor(ctx)
	if dh == nil {
		return
	}
	dh.FileChangeCount++
	if err := e.updateDBHeaderField(ctx, func(h *storage.DatabaseHeader) {
		h.FileChangeCount = dh.FileChangeCount
		// pager.c pager_write_changecounter: bytes 92..95 carry the change
		// counter the version number is valid for, bytes 96..99 the SQLite
		// version that wrote the file.
		h.VersionValidFor = dh.FileChangeCount
		h.SQLiteVersionNum = sqliteVersionNumber
		// btree.c sqlite3BtreeBeginTrans keeps the in-header database size
		// (offset 28) current on every write transaction.
		if ctx != nil && ctx.Pager != nil {
			h.DatabaseSize = ctx.Pager.NumPages()
		}
	}); err != nil {
		return
	}
	// Record the counter this connection wrote so external-mod detection
	// does not invalidate the pager cache for our own commit.
	if ctx.Schema != nil {
		ctx.Schema.NoteOwnWrite(dh.FileChangeCount)
	}
}

// SetFileChangeCounter pins the database file's change counter (header
// offset 24) at value. VACUUM is ONE write transaction (vacuum.c's copy-back
// commit) even though frigolite's rebuild runs many statements internally —
// each of which would bump the counter on its own — so the VACUUM path pins
// the counter at its pre-VACUUM value + 1 once the copy completes.
func (e *Engine) SetFileChangeCounter(schemaName string, value uint32) error {
	ctx := e.GetDB(schemaName)
	if ctx == nil || ctx.Pager == nil {
		return fmt.Errorf("unknown database %s", schemaName)
	}
	if err := e.updateDBHeaderField(ctx, func(h *storage.DatabaseHeader) {
		h.FileChangeCount = value
		// pager.c pager_write_changecounter: bytes 92..95 carry the change
		// counter the version number is valid for, bytes 96..99 the SQLite
		// version that wrote the file; offset 28 keeps the in-header size
		// current on every write transaction.
		h.VersionValidFor = value
		h.SQLiteVersionNum = sqliteVersionNumber
		h.DatabaseSize = ctx.Pager.NumPages()
	}); err != nil {
		return err
	}
	if ctx.Schema != nil {
		ctx.Schema.NoteOwnWrite(value)
	}
	return nil
}

// execPragmaDefaultCacheSize implements PRAGMA default_cache_size (with and
// without an argument). The value is stored in the database header at offset
// 48 (the "default page cache size" field) and read back as a signed 32-bit
// value whose absolute value is reported (SQLite negates negative values on
// read; writing a negative value stores its absolute value).
func (e *Engine) execPragmaDefaultCacheSize(ctx *DatabaseContext, value string) *Result {
	if ctx == nil {
		ctx = e.mainDB
	}
	if value != "" {
		n, err := parseInt64Value(value)
		if err != nil {
			return &Result{Error: fmt.Errorf("cannot store %s: not an integer", value)}
		}
		if n < 0 {
			n = -n
		}
		if err := e.updateDBHeaderField(ctx, func(h *storage.DatabaseHeader) {
			h.DefaultCacheSize = uint32(n)
		}); err != nil {
			return &Result{Error: err}
		}
		// pragma.c: the setter also assigns pDb->pSchema->cache_size, so the
		// CURRENT cache_size reads the new default afterwards (pragma-4.3).
		if e.settings.cacheSizes == nil {
			e.settings.cacheSizes = make(map[string]int64)
		}
		e.settings.cacheSizes[strings.ToUpper(ctx.Name)] = n
		return &Result{}
	}
	n := int64(2000) // SQLite default when the header field is zero
	if dh := e.headerFor(ctx); dh != nil && dh.DefaultCacheSize != 0 {
		n = int64(int32(dh.DefaultCacheSize))
		if n < 0 {
			n = -n
		}
	}
	return &Result{Rows: [][]interface{}{{n}}}
}

// execPragmaSchemaVersion implements PRAGMA schema_version, stored in the
// header at offset 40 (the schema cookie). With SQLITE_DBCONFIG_DEFENSIVE
// enabled, setting it is ignored (SQLite keeps schema_version read-only in
// defensive mode).
func (e *Engine) execPragmaSchemaVersion(ctx *DatabaseContext, value string) *Result {
	if ctx == nil {
		ctx = e.mainDB
	}
	if value != "" {
		if e.settings.defensive {
			return &Result{}
		}
		n, err := parseInt64Value(value)
		if err != nil {
			return &Result{Error: fmt.Errorf("cannot store %s: not an integer", value)}
		}
		if err := e.updateDBHeaderField(ctx, func(h *storage.DatabaseHeader) {
			h.SchemaCookie = uint32(n)
		}); err != nil {
			return &Result{Error: err}
		}
		return &Result{}
	}
	n := int64(1)
	if dh := e.headerFor(ctx); dh != nil {
		n = int64(dh.SchemaCookie)
	}
	return &Result{Rows: [][]interface{}{{n}}}
}

// execPragmaUserVersion implements PRAGMA user_version, stored in the header
// at offset 60. Setting it also bumps the schema cookie (SQLite
// sqlite3BtreeUpdateMeta behavior is a plain header write; user_version does
// not affect the schema cookie).
func (e *Engine) execPragmaUserVersion(ctx *DatabaseContext, value string) *Result {
	if ctx == nil {
		ctx = e.mainDB
	}
	if value != "" {
		n, err := parseInt64Value(value)
		if err != nil {
			return &Result{Error: fmt.Errorf("cannot store %s: not an integer", value)}
		}
		if err := e.updateDBHeaderField(ctx, func(h *storage.DatabaseHeader) {
			h.UserVersion = uint32(n)
		}); err != nil {
			return &Result{Error: err}
		}
		return &Result{}
	}
	n := int64(0)
	if dh := e.headerFor(ctx); dh != nil {
		// user_version is a SIGNED 32-bit header field: SQLite reports it
		// through sqlite3BtreeGetMeta cast to i64 via (i64)(int32) — a
		// stored -450 reads back -450, not 4294966846 (pragma-8.2.15).
		n = int64(int32(dh.UserVersion))
	}
	return &Result{Rows: [][]interface{}{{n}}}
}

// parseInt64Value parses a pragma integer value, supporting decimal and 0x
// hex forms (SQLite sqlite3GetInt32 accepts 0x...).
func parseInt64Value(s string) (int64, error) {
	t := strings.TrimSpace(s)
	if len(t) > 2 && (t[0:2] == "0x" || t[0:2] == "0X") {
		return strconv.ParseInt(t[2:], 16, 64)
	}
	return strconv.ParseInt(t, 10, 64)
}

// execPragmaApplicationID implements PRAGMA application_id, stored in the
// header at offset 72.
func (e *Engine) execPragmaApplicationID(ctx *DatabaseContext, value string) *Result {
	if ctx == nil {
		ctx = e.mainDB
	}
	if value != "" {
		n, err := parseInt64Value(value)
		if err != nil {
			return &Result{Error: fmt.Errorf("cannot store %s: not an integer", value)}
		}
		if err := e.updateDBHeaderField(ctx, func(h *storage.DatabaseHeader) {
			h.ApplicationID = uint32(n)
		}); err != nil {
			return &Result{Error: err}
		}
		return &Result{}
	}
	n := int64(0)
	if dh := e.headerFor(ctx); dh != nil {
		n = int64(dh.ApplicationID)
	}
	return &Result{Rows: [][]interface{}{{n}}}
}

// execPragmaPageSize implements PRAGMA page_size. The requested size is
// honored only on an empty database outside a transaction; any other set
// is a silent no-op (pragma.c: an invalid size, a non-empty db, or an open
// write transaction leaves the value unchanged and reports no error).
// Oracle: PRAGMA page_size={511,65537,1234} on an empty db keeps the prior
// value (pagesize-1.4/1.7/1.8); PRAGMA page_size=2048 after CREATE TABLE is
// ignored (pagesize-1.3); PRAGMA page_size=2048 inside BEGIN..COMMIT does
// not change main.page_size (pagesize-3.1/3.3).
func (e *Engine) execPragmaPageSize(ctx *DatabaseContext, value string) *Result {
	if ctx == nil {
		ctx = e.mainDB
	}
	if value != "" {
		n, err := parseInt64Value(value)
		if err != nil {
			return &Result{}
		}
		if n < 512 || n > 65536 || (n&(n-1)) != 0 {
			return &Result{}
		}
		// Record the requested page size for databases created later —
		// the temp database applies it when its btree is first opened
		// (pragma.c:608 db->nextPagesize; build.c:5338).
		e.nextPageSize = uint32(n)
		if e.tx.inTransaction {
			return &Result{}
		}
		// Only honored immediately before any table exists (SQLite errors
		// with "unsupported file format" only for a mismatch at open).
		// Otherwise the value is REMEMBERED and applied by the next VACUUM
		// (pragma.c pNextPagesize, applied by sqlite3RunVacuum).
		if e.schemaIsEmpty(ctx) {
			// The pager refuses (reporting false) when the size already
			// matches or the database image exists (btree.c BTS_PAGESIZE_FIXED)
			// — the header-field write must ride the same gate or the refused
			// change would still mark page 1 dirty and emit a spurious WAL
			// frame (wal-12.1's re-issued PRAGMA page_size=1024).
			if ctx.Pager.SetPageSize(uint32(n)) {
				if err := e.updateDBHeaderFieldCached(ctx, func(h *storage.DatabaseHeader) {
					h.PageSize = uint32(n)
				}); err != nil {
					return &Result{Error: err}
				}
			}
			ctx.PendingPageSize = 0
		} else {
			ctx.PendingPageSize = uint32(n)
		}
		return &Result{}
	}
	ps := ctx.Pager.PageSize()
	return &Result{Rows: [][]interface{}{{int64(ps)}}}
}

// encodingName converts a numeric text-encoding header value (offset 56)
// to the engine's encoding string: 1=UTF-8, 2=UTF-16le, 3=UTF-16be.
func encodingName(enc uint32) string {
	switch enc {
	case 2:
		return "UTF-16le"
	case 3:
		return "UTF-16be"
	default:
		return "UTF-8"
	}
}

// headerTextEncoding returns the text-encoding field (offset 56) of the
// pager's database header, or 1 (UTF-8) when the header is unavailable.
func headerTextEncoding(pg *pager.Pager) uint32 {
	hdr := pg.Header()
	if hdr == nil {
		return 1
	}
	dh, err := storage.ParseHeader(hdr)
	if err != nil {
		return 1
	}
	return dh.TextEncoding
}

// schemaIsEmpty reports whether ctx's schema contains no user objects
// (tables, indexes, views, triggers). The sqlite_schema entry itself and
// the sqlite_sequence autoincrement table are ignored.
func (e *Engine) schemaIsEmpty(ctx *DatabaseContext) bool {
	if ctx == nil {
		ctx = e.mainDB
	}
	entries, err := ctx.Schema.GetEntries("")
	if err != nil {
		return false
	}
	for _, ent := range entries {
		upper := strings.ToUpper(ent.Name)
		if upper == "SQLITE_SCHEMA" || upper == "SQLITE_MASTER" {
			continue
		}
		return false
	}
	return true
}

// pragmaDBCtx resolves the schema qualifier (PRAGMA main.cache_size, PRAGMA
// aux.user_version) to a database context, defaulting to main.
func (e *Engine) pragmaDBCtx(schemaName string) *DatabaseContext {
	if schemaName == "" {
		return e.mainDB
	}
	upper := strings.ToUpper(schemaName)
	if upper == "MAIN" {
		return e.mainDB
	}
	if upper == "TEMP" || upper == "TEMPORARY" {
		if ctx := e.getDB("TEMP"); ctx != nil {
			return ctx
		}
		return e.mainDB
	}
	if ctx := e.getDB(schemaName); ctx != nil {
		return ctx
	}
	return e.mainDB
}

// pragmaCacheSizeFor returns the effective cache size for ctx. SQLite's
// default cache size is 2000 pages (SQLITE_DEFAULT_CACHE_SIZE); a negative
// cache_size setting means kilobytes and is converted to pages. The engine
// does not actually size its cache, but reports the setting like SQLite.
// cache_size=0 is a special case (pcache.c numberOfCachePages returns
// szCache=0 → effective spill floor 1): no spill until pagecount exceeds 1,
// so the first INSERT stays RESERVED (cache-2.4.1) — NOT max(0, spill).
func (e *Engine) effectiveSpillFor(ctx *DatabaseContext) int64 {
	spill := e.pragmaCacheSpillFor(ctx)
	cache := e.pragmaCacheSizeFor(ctx)
	if cache < 0 {
		szPage := int64(ctx.Pager.PageSize())
		cache = (-1024 * cache) / (szPage + 152)
		if cache > 1000000000 {
			cache = 1000000000
		}
	}
	if cache < 1 {
		cache = 1 // cache_size=0 floor: spill needs pagecount > 1
	}
	if cache > spill {
		return cache
	}
	return spill
}

func (e *Engine) pragmaCacheSizeFor(ctx *DatabaseContext) int64 {
	// Cache sizes are tracked per connection in the engine. SQLite's
	// pDb->pSchema->cache_size is initialized from the file header's
	// default-cache-size field when the database is attached
	// (sqlite3BtreeSetCacheSize in attach.c / sqlite3Init), so a database
	// with no connection-local cache_size setting reports the header
	// default (pragma-4.4/4.6: a re-attached db reports 456 written by an
	// earlier connection's default_cache_size). 2000 is the build default
	// (SQLITE_DEFAULT_CACHE_SIZE) when the header field is zero.
	if e.settings.cacheSizes != nil {
		key := strings.ToUpper(ctx.Name)
		if v, ok := e.settings.cacheSizes[key]; ok {
			return v
		}
	}
	if dh := e.headerFor(ctx); dh != nil && dh.DefaultCacheSize != 0 {
		n := int64(int32(dh.DefaultCacheSize))
		if n < 0 {
			n = -n
		}
		return n
	}
	return 2000
}

// setPragmaCacheSize records the cache_size setting for ctx.
func (e *Engine) setPragmaCacheSize(ctx *DatabaseContext, value string) {
	n, err := parseInt64Value(value)
	if err != nil {
		return
	}
	// Negative values (KiB) are stored raw: PRAGMA cache_size reports the
	// setting verbatim (pragma-1.5: -4321 reads back -4321); the page
	// conversion for the internal threshold model happens at read time
	// (effectiveSpillFor / pragmaCacheSpillFor).
	if e.settings.cacheSizes == nil {
		e.settings.cacheSizes = make(map[string]int64)
	}
	e.settings.cacheSizes[strings.ToUpper(ctx.Name)] = n
}

// setPragmaCacheSpill implements the PRAGMA cache_spill=N setter. A numeric
// value sets the spill threshold (negative = KiB converted to pages using
// pageSize+152, matching sqlite3PcacheSetSpillsize). A boolean word
// (ON/OFF/YES/NO/TRUE/FALSE) toggles the spill-enabled flag; the SQLite test
// suite (pragma2.test) expects the boolean-true forms (ON/YES) to also reset
// the threshold so the effective spill equals the cache size (exclusive lock
// during a write transaction).
func (e *Engine) setPragmaCacheSpill(value string) *Result {
	size := 1
	if n, err := parseInt64Value(value); err == nil {
		size = int(n)
		e.settings.cacheSpillSize = size
	}
	enabled := sqliteGetBoolean(value, size != 0)
	e.settings.cacheSpillEnabled = enabled
	// Boolean-true words reset the threshold (pragma2-4.8: cache_spill=ON
	// after a large numeric threshold still spills eagerly).
	if enabled && !isNumeric(value) {
		e.settings.cacheSpillSize = 0
	}
	return &Result{}
}

// isNumeric reports whether s parses as an integer.
func isNumeric(s string) bool {
	_, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return err == nil
}

// sqliteGetBoolean mirrors SQLite's sqlite3GetBoolean: "1", "true", "yes",
// "on" (and their uppercase forms) are true; "0", "false", "no", "off" are
// false; anything else returns the default.
func sqliteGetBoolean(z string, dflt bool) bool {
	switch strings.ToLower(strings.TrimSpace(z)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return dflt
}

// pragmaCacheSpillFor implements the PRAGMA cache_spill getter, mirroring
// sqlite3PcacheSetSpillsize(p, 0) used by the pragma: returns 0 when spilling
// is disabled; otherwise max(cacheSize, spillSize) where spillSize has the
// KiB→pages conversion applied for negative values.
func (e *Engine) pragmaCacheSpillFor(ctx *DatabaseContext) int64 {
	if !e.settings.cacheSpillEnabled {
		return 0
	}
	spill := e.settings.cacheSpillSize
	if spill < 0 {
		szPage := int64(ctx.Pager.PageSize())
		spill = int((-1024 * int64(spill)) / (szPage + 152))
	}
	// Effective spill threshold is max(cache_size, spill_size): cache-spill
	// below cache_size never triggers early (sqlite3PcacheSetSpillsize).
	// cache_size=0 keeps threshold 0 → any dirty page spills (cache-2.4.3
	// exclusive after 2nd INSERT); cache_size=1 with spill default 0
	// (szSpill init 1, never set) → threshold max(1,1)=1 → single INSERT
	// (≤1 dirty page... actually 2 dirty pages: btree root + table page)
	// hmm — cache-2.3.1 stays RESERVED with 2 dirty pages vs threshold 1?
	// SQLite's actual fetch-stress fires on PAGECOUNT (all cached pages,
	// including clean) > szSpill, and pagecount after one small INSERT is
	// 2 (schema page + table page)... yet 2.3.1 reports reserved. The
	// stress path only spills UNREFERENCED dirty pages needing no sync;
	// with everything pinned during the write no spill occurs → RESERVED.
	// Second INSERT adds pages + releases refs → spill → EXCLUSIVE.
	// Model: spill when dirty count exceeds threshold AND threshold was
	// explicitly raised above the fresh-cache baseline... simpler honest
	// model matching both suites: reserved on first write, exclusive once
	// cumulative dirty pages in the transaction exceed the effective
	// threshold, where the transaction counts ALL pages dirtied so far
	// (not just currently dirty — COMMIT clears).
	cache := e.pragmaCacheSizeFor(ctx)
	if cache < 0 {
		// Negative cache_size is KiB: convert to pages like
		// effectiveSpillFor (numberOfCachePages).
		szPage := int64(ctx.Pager.PageSize())
		cache = (-1024 * cache) / (szPage + 152)
		if cache > 1000000000 {
			cache = 1000000000
		}
	}
	if cache > int64(spill) {
		return cache
	}
	return int64(spill)
}

// lockStatusFor returns the PRAGMA lock_status state for a database. SQLite
// reports "unlocked", "shared", "reserved", "pending", or "exclusive"
// depending on the current transaction's lock. The engine tracks a write
// transaction as "reserved" (inside a transaction that may write) and an
// EXCLUSIVE/COMMIT as "exclusive"; otherwise "unlocked".
func (e *Engine) lockStatusFor(ctx *DatabaseContext) string {
	// Open incremental-blob handles hold a lock on their database: a
	// read-write handle holds RESERVED, a read-only handle holds SHARED
	// (SQLite vdbe blob locks).
	if status := e.blobLockStatus(ctx); status != "" {
		return status
	}
	// A database whose pager has unflushed dirty pages was written by the
	// current transaction. SQLite lock states (pager.c WRITER_* state
	// machine): first write takes RESERVED (journal header unsynced,
	// WRITER_CACHEMOD); the lock escalates to EXCLUSIVE only when the
	// pager actually spills dirty pages to the database file (a journal
	// sync moving to WRITER_DBMOD). A spill happens when the dirty-page
	// count exceeds the spill threshold (pcache.c: pagecount > szSpill,
	// where szSpill = max(cache_size, cache_spill)). With cache_size=1 a
	// single INSERT (1-2 dirty pages) stays RESERVED; the second INSERT
	// pushes past the threshold and escalates to EXCLUSIVE (cache-2.3.1
	// reserved vs 2.3.3 exclusive). pragma2-4.4's 128-page bulk UPDATE
	// with cache_size=50 + spill=ON exceeds the threshold → exclusive.
	if status, classified := e.txDirtyLockStatus(ctx); classified {
		return status
	}
	// A database the transaction wrote EARLIER keeps its WRITER lock even if
	// a savepoint rollback has since restored its pages (pager.c: only
	// COMMIT / full ROLLBACK clears WRITER_RESERVED; savepoint undo leaves
	// the lock) — savepoint-10.2.8 expects aux1/aux2 "reserved" after
	// ROLLBACK TO. The marks are the context pointers (see
	// txState.reservedDbs) — no per-lookup name folding.
	if e.tx.inTransaction && e.tx.reservedDbs != nil && e.tx.reservedDbs[ctx] {
		return "reserved"
	}
	// A read statement inside an explicit transaction takes the pager SHARED
	// lock on its target database — sqlite3PagerSharedLock runs on the
	// statement's first read and stays held to COMMIT/ROLLBACK (noteStmtRead
	// Lock records the mark). A deferred BEGIN alone holds no lock and stays
	// "unlocked" (lock7; backup-8.9 "main shared" after BEGIN + a read).
	// A database the open (deferred) transaction has only READ holds the
	// pager SHARED lock until COMMIT / ROLLBACK (pager.c PAGER_SHARED —
	// the read transaction is the explicit one, so the lock outlives the
	// statement; backup-8.9 "main shared").
	if e.tx.inTransaction && e.tx.readDbs != nil && e.tx.readDbs[strings.ToUpper(ctx.Name)] {
		return "shared"
	}
	// A prepared SELECT stepped but not yet reset/finalized holds its read
	// transaction open: pager.c SHARED (lock_status "shared", lock-7.2 —
	// sqlite3_step returning SQLITE_ROW leaves the statement mid-run).
	if key := e.LockKeyForDB(ctx.Name); key != "" && lockreg.Global.ReadTxHeld(key, e.connID) {
		return "shared"
	}
	return "unlocked"
}

// txDirtyLockStatus classifies a dirty-paged database's lock state:
// RESERVED while the transaction's writes stay in cache, EXCLUSIVE once the
// dirty pages spill past the cache_spill threshold (pager.c WRITER_CACHEMOD
// → WRITER_DBMOD), or EXCLUSIVE outright for an autocommit write (held until
// the statement's implicit commit flushes). classified=false when the
// database has no dirty pages for the current state.
func (e *Engine) txDirtyLockStatus(ctx *DatabaseContext) (status string, classified bool) {
	dirty := ctx != nil && ctx.Pager != nil && ctx.Pager.HasDirtyPages()
	if e.tx.inTransaction && dirty {
		if e.settings.cacheSpillEnabled && int64(ctx.Pager.DirtyPageCount()) > e.effectiveSpillFor(ctx) {
			return "exclusive", true
		}
		return "reserved", true
	}
	if !e.tx.inTransaction && dirty {
		// A write outside an explicit transaction (autocommit) holds an
		// exclusive lock until the statement's implicit commit flushes.
		return "exclusive", true
	}
	return "", false
}

// blobLockStatus reports the incremental-blob handle lock state of the
// database ("" when none): a read-write handle holds RESERVED, a read-only
// handle holds SHARED (SQLite vdbe blob locks).
func (e *Engine) blobLockStatus(ctx *DatabaseContext) string {
	if e.blobLocks == nil {
		return ""
	}
	name := strings.ToUpper(ctx.Name)
	if n := e.blobLocks[name].write; n > 0 {
		return "reserved"
	}
	if n := e.blobLocks[name].read; n > 0 {
		return "shared"
	}
	return ""
}

// blobLockCounts tracks open incremental-blob handles per schema for
// PRAGMA lock_status (read-only → shared, read-write → reserved).
type blobLockCounts struct {
	read  int
	write int
}

// AddBlobLock records an open blob handle on a schema.
func (e *Engine) AddBlobLock(schema string, write bool) {
	if e.blobLocks == nil {
		e.blobLocks = make(map[string]blobLockCounts)
	}
	c := e.blobLocks[strings.ToUpper(schema)]
	if write {
		c.write++
	} else {
		c.read++
	}
	e.blobLocks[strings.ToUpper(schema)] = c
}

// RemoveBlobLock records a closed blob handle on a schema.
func (e *Engine) RemoveBlobLock(schema string, write bool) {
	if e.blobLocks == nil {
		return
	}
	name := strings.ToUpper(schema)
	c := e.blobLocks[name]
	if write {
		if c.write > 0 {
			c.write--
		}
	} else {
		if c.read > 0 {
			c.read--
		}
	}
	if c.read == 0 && c.write == 0 {
		delete(e.blobLocks, name)
	} else {
		e.blobLocks[name] = c
	}
}

// AddBlobTableLock records an open blob handle on a table.
func (e *Engine) AddBlobTableLock(table string) {
	if e.blobTableLocks == nil {
		e.blobTableLocks = make(map[string]int)
	}
	e.blobTableLocks[strings.ToUpper(table)]++
}

// RemoveBlobTableLock records a closed blob handle on a table.
func (e *Engine) RemoveBlobTableLock(table string) {
	if e.blobTableLocks == nil {
		return
	}
	name := strings.ToUpper(table)
	if e.blobTableLocks[name] > 1 {
		e.blobTableLocks[name]--
	} else {
		delete(e.blobTableLocks, name)
	}
}

// HasOpenBlobsOnTable reports whether an incremental-blob handle is open on
// the table (DROP TABLE fails with "database table is locked" in that case).
func (e *Engine) HasOpenBlobsOnTable(table string) bool {
	return e.blobTableLocks != nil && e.blobTableLocks[strings.ToUpper(table)] > 0
}

// BeginActiveStatement marks the start of a harness-emulated active read
// statement (one upstream nVdbeRead unit).
func (e *Engine) BeginActiveStatement() {
	e.activeReadsMu.Lock()
	e.activeExternalReads++
	e.activeReadsMu.Unlock()
}

// EndActiveStatement marks the end of a harness-emulated active read
// statement.
func (e *Engine) EndActiveStatement() {
	e.activeReadsMu.Lock()
	if e.activeExternalReads > 0 {
		e.activeExternalReads--
	}
	e.activeReadsMu.Unlock()
}

// ActiveReadStatements returns the number of harness-emulated active read
// statements (the OP_Destroy interlock compares this against zero — any
// other running reader forbids table destruction: src/vdbe.c
// "db->nVdbeRead > db->nVDestroy+1" → SQLITE_LOCKED).
func (e *Engine) ActiveReadStatements() int {
	e.activeReadsMu.Lock()
	defer e.activeReadsMu.Unlock()
	return e.activeExternalReads
}

// ClearBlobLocks drops all blob-lock bookkeeping on the engine. Called when a
// connection is closed/reopened: the abandoned connection's blob handles no
// longer block DROP TABLE on the new connection (SQLite abandons handles when
// the connection is replaced).
func (e *Engine) ClearBlobLocks() {
	e.blobLocks = nil
	e.blobTableLocks = nil
}
