// Package pager manages reading and writing of database pages.
//
// File layout (SQLite compatible):
//
//	Page 1: bytes 0-99 = database header, bytes 100-(pageSize-1) = b-tree content (pageSize total)
//	Pages N>1: bytes 0-(pageSize-1) = b-tree content (pageSize total)
//
// The b-tree layer always sees Data of exactly pageSize bytes.
// For page 1, the first HeaderSize bytes are the database header (unused by b-tree).
// The pager handles the header transparently.
package pager

import (
	"encoding/binary"
	"io/fs"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pijalu/frigolite/internal/multiplex"
	"github.com/pijalu/frigolite/internal/quota"
	"github.com/pijalu/frigolite/internal/storage"
)

const (
	// DefaultPageSize matches the SQLite test-build default used by the
	// transcribed TCL suite. Tests explicitly set page_size when needed.
	DefaultPageSize  = 1024
	DefaultCacheSize = 1000
	HeaderSize       = 100
)

// pagerFile is the database file abstraction the pager reads and writes
// through: a plain *os.File, or a multiplex.Group when the database is a
// multiplexed main-database file (src/test_multiplex.c's multiplexGroup —
// every main-db file is attached to a group; with the default 2 GiB-64 KiB
// chunk size the group is a byte-for-byte pass-through to chunk 0).
type pagerFile interface {
	ReadAt(p []byte, off int64) (int, error)
	WriteAt(p []byte, off int64) (int, error)
	Truncate(size int64) error
	Stat() (fs.FileInfo, error)
	Sync() error
	Close() error
}

type Pager struct {
	mu       sync.RWMutex
	pageSize uint32
	reserved uint32 // bytes reserved at page end per header byte 20
	// requestedReserve holds a SQLITE_FCNTL_RESERVE_BYTES request that has
	// not been materialized in the file yet (applied by the next VACUUM).
	requestedReserve uint32
	file             pagerFile
	// mux is the multiplexor group over file (nil for in-memory pagers and
	// for tests that set file directly); the multiplex_control function and
	// the multiplex_* pragmas operate through it.
	mux      *multiplex.Group
	pageDir  []*Page // cached open pages indexed by pgno-1 (nil = not cached)
	dirty    map[uint32]bool
	readOnly bool
	numPages uint32
	// pendingFileTruncate records a pager_truncate_image shrink that must
	// reach the database FILE at COMMIT: mid-transaction the file keeps the
	// pre-truncate images (the savepoint-snapshot restore re-reads evicted
	// pages from disk), so the physical shrink is deferred to the commit
	// path (src/pager.c pager_truncate_image is in-memory only; the file
	// is cut to nPage during commit).
	pendingFileTruncate bool
	// deferFileShrink is set for the duration of a TruncateDeferFile call
	// (the savepoint-restorable dbpage path); truncatePages consults it to
	// decide between the deferred and the immediate file shrink.
	deferFileShrink bool
	header          []byte
	// cookieCache caches SchemaCookie's answer for lock-free reads
	// (cookie+1; 0 = unknown): the schema manager folds the cookie into
	// cache keys several times per statement (fingerprint memos), and each
	// read paid the pager RLock. Writers maintain it: BumpSchemaCookie
	// stores the new value, and every path that replaces or re-copies the
	// header image (SetHeader, external reload, snapshot/journal restore,
	// page-1 (re)materialization, serialize, AmendHeader) invalidates
	// through invalidateCookieCacheLocked. Only cookie bytes [40:44] move
	// through those paths — no other in-place header write touches them.
	cookieCache atomic.Uint32
	// fileSize caches the database file's size in bytes so flushPage can
	// decide whether a page write needs a Truncate without an Fstat syscall
	// per page (the dominant cost of per-commit flushes: 8000 FTS inserts
	// issue thousands of page writes, each previously Stat-ing the file).
	// Updated on Open, SetPageSize (truncate to 0), flushPage (grow), and
	// InvalidateCache (external modification). Only meaningful when file !=
	// nil.
	fileSize int64
	// autoVacuum enables pointer-map page reservation (btree.c
	// sqlite3BtreeSetAutoVacuum): page numbers at PTRMAP_PAGENO positions are
	// reserved as zeroed pointer-map pages, and callers of AllocatePage
	// receive the following page (btree.c allocateBtreePage's auto-vacuum
	// branch). Auto-vacuum and incremental-vacuum databases both carry the
	// pointer map.
	autoVacuum bool
	// knownFileVers/knownFileSize are the file stamp this connection last
	// observed (see external.go). openedEmpty records that the database was
	// 0 bytes when opened (pager.c lazy creation): opening it must not
	// materialize the file.
	openedEmpty bool
	// headerCorrupt records that Open was given a file whose 100-byte header
	// did not parse (bad magic, short header, etc.). SQLite defers header
	// errors to the first statement; frigolite mirrors that so tests like
	// corrupt2-1.2 can run their expected error-producing query against the
	// open connection rather than seeing Open itself fail. The flag is
	// read by the schema-init path which produces "file is not a database"
	// on the first SELECT * FROM sqlite_master.
	headerCorrupt bool
	// path is the canonical database file path (filepath.Clean'd), used to
	// derive the "-wal"/"-shm" companion files in WAL mode.
	path string
	// journalMode is the active journal mode ("" or "delete" = legacy
	// rollback-journal path; "wal" = WAL write path). Only "wal" routes
	// commits through the WAL writer; the default path is untouched.
	journalMode string
	// cacheStat holds the page-cache hit/miss counters (pager.c
	// pPager->aStat[PAGER_STAT_HIT/MISS]): sqlite3PagerAcquire increments
	// MISS when a content-wanted acquire finds no cached page and reads the
	// page image from the database file, HIT when the pcache already holds
	// an initialized page. Atomic because the hit path runs under the read
	// lock. Read through CacheStat (sqlite3_db_status CACHE_HIT/MISS,
	// pager.c sqlite3PagerCacheStat).
	cacheStatHitN  atomic.Uint64
	cacheStatMissN atomic.Uint64
	// walExclusiveLatched is the pager-side pPager->exclusiveMode mirror the
	// PRAGMA locking_mode request writes; openWal latches it into the
	// walWriter's heapMemory flag at WAL-open time (a WAL opened while
	// exclusive runs a heap-memory wal-index, wal.c bNoShm).
	walExclusiveLatched bool
	// walDataTouched records that a statement-level WAL transaction has run
	// — C's evidence that sqlite3PagerOpenWal executed (btree.c:3337
	// lockBtree, at the first schema-needing statement's parse), after which
	// locking-mode changes follow the shm choreography (pager.c:5928's
	// exclusive-mode flip). Only a WAL attached before any statement could
	// run (the version-2/2-header rule at open) can still convert to the
	// heap-memory index at an EXCLUSIVE latch (our adaptation of bNoShm's
	// timing: the attach ran before any locking_mode pragma could) — e_wal
	// 2.1.2's {0 1} converts, 3.2.x's and wal2-6.6.1's mid-life latches do
	// not (their NORMAL must work). Statement-level entries mark it: the
	// per-statement gate's WAL refresh and WALBeginWrite. The connection
	// open's own schema load and the harness reopen prime run with
	// accessSuppress > 0 (SuppressAccessMark): they are C's lazy
	// sqlite3_open machinery, not accesses.
	walDataTouched bool
	// accessSuppress counts SuppressAccessMark(true) holders — open-adjacent
	// work (the schema load inside newDBOverPager, the harness reopen
	// prime's sqlite_master SELECT) that must not mark walDataTouched.
	accessSuppress int
	// journalSizeLimit is the per-database cap (bytes) applied to a PERSIST
	// journal file after a successful commit (PRAGMA journal_size_limit). A
	// negative value means unlimited (the journal keeps its full content); 0
	// truncates the journal to zero; a positive value truncates it down to that
	// many bytes. SQLite's default is 32768.
	journalSizeLimit int64
	// pendingJournalMode holds a journal-mode change requested while a
	// transaction was open; pager.c defers the switch until the transaction
	// ends (sqlite3BtreeSetJournalMode / btreeEndTransaction). Empty means no
	// pending change.
	pendingJournalMode string
	// shmUnavailable models a VFS without xShm methods (testvfs -noshm /
	// -iversion 1): a WAL-mode database opened through it refuses the WAL
	// attach (pager.c pagerOpenWal's SQLITE_CANTOPEN) at the first use.
	shmUnavailable bool
	// walOpenRefused records that attachWalAtOpen declined the WAL attach
	// because shmUnavailable was set: every later page read fails
	// SQLITE_CANTOPEN until the connection closes (pager1-21.1/21.2).
	walOpenRefused bool
	// pendingByteOverride stores a non-default PENDING_BYTE offset installed
	// by the SQLite test harness via sqlite3_test_control_pending_byte
	// (src/test2.c::testPendingByte). 0 means production default.
	pendingByteOverride uint32
	// maxPageCount is the PRAGMA max_page_count cap (pager.c::mxPgno). When
	// numPages would exceed this value, AllocatePage returns nil and the
	// caller surfaces "database or disk is full" (SQLite behavior mirrored
	// from pager.c::getPageNo / sqlite3BtreeSetMaxPageCount). 0 means
	// unlimited (the production default: SQLITE_MAX_PAGE_COUNT = 0x7fffffff).
	maxPageCount uint32
	// P8.INCRVACUUM.phase7: set by the exec engine at BEGIN, cleared at
	// COMMIT/ROLLBACK. While true, AllocatePage skips chain consumption
	// (the chain pages are not popped; the file is extended instead) so a
	// ROLLBACK does not produce "Page N: never used" orphans.
	inTransaction bool
	// Rollback-journal file machinery (P7.WAL-E — see journal.go).
	// journalFile is the open "test.db-journal" sidecar for the current
	// in-flight non-WAL transaction. Nil when no transaction is open or
	// when the mode is memory/off/wal.
	journalFile *os.File
	// journalSectorSize is the sector size used to size the journal header
	// (the header always occupies exactly one sector; 512 on most
	// platforms).
	journalSectorSize uint32
	// journalCksum1/2 are the random seeds the running-checksum chain
	// (over the journal records) starts from; written into the journal
	// header at open time.
	journalCksum1 uint32
	journalCksum2 uint32
	// journalDBOrigSize is the database's page count at journal-open
	// time; written into the journal header for recovery to detect a
	// stale journal (a different dbOrigSize means the journal belongs to
	// a different database file).
	journalDBOrigSize uint32
	// journalPagesDone tracks the pages whose BEFORE image has already
	// been recorded (or found absent — pages beyond the on-disk file)
	// in the open rollback journal for the current transaction.
	// pager.c parity: sqlite3PagerWrite journals each page once per
	// transaction (pInJournal bitvec) and skips pages above dbOrigSize
	// entirely — a page that did not exist when the transaction began
	// has no before-image to protect (rollback truncates back to
	// journalDBOrigSize). Reset whenever the journal epoch ends
	// (open / finalize / rollback / close).
	journalPagesDone map[uint32]bool
	// journalRecC1/C2 are the running checksum state of the records
	// appended so far; initialised from journalCksum1/2 after the
	// header is written, advanced by journalChecksumUpdate on every
	// appended record.
	journalRecC1 uint32
	journalRecC2 uint32
	// journalAppendOff is the tracked append cursor for rollback-journal
	// records: record appends go through WriteAt at this offset instead of
	// relying on the fd position (the previous Write-based appends needed a
	// Seek syscall after every header write/truncate to reposition it).
	// Advanced by appendRollbackRecordLocked, reset to one sector (past the
	// header) whenever a fresh epoch starts or the file is truncated.
	journalAppendOff int64
	// journalEpochLive tracks whether the open journal sidecar has a CURRENT
	// epoch (header + checksum seeds + append cursor written for the
	// in-flight transaction). PERSIST/TRUNCATE keep the file open across
	// COMMITs; a stale epoch (post-finalize) must be re-initialized by the
	// next transaction's first flush — writeJournalHdr reseeds cksumInit
	// and dbOrigSize per epoch (pager.c writeJournalHdr at the first
	// sqlite3PagerWrite).
	journalEpochLive bool
	// dbFilePerm caches the database file's permission bits at Open time
	// (journal3 parity: the rollback journal mirrors the main file's mode).
	// initJournalEpochLocked chmods the freshly created journal only when
	// the cached perm differs from what OpenFile already produced, so a
	// default-perm database skips the per-transaction Stat+Chmod pair. 0
	// means unknown (the legacy per-epoch Stat path runs).
	dbFilePerm os.FileMode
	// dbFileInfo caches the database file's os.FileInfo from Open time;
	// databaseFileMoved compares the path's stat against THIS identity
	// (pager.c databaseIsUnmoved caches st_dev/st_ino at open and stats
	// only the path per journal open — it never re-fstats the fd).
	dbFileInfo os.FileInfo
	// flushOrderScratch reuses the dirty-page commit-order slice across
	// flushes (the previous make+sort.Slice per flush allocated twice per
	// commit). Only used under p.mu inside flushFilePagesLocked.
	flushOrderScratch []uint32
	// Statement journal (pager.c sub-journal — see pagerstmt.go).
	// stmtTop is the innermost open statement scope; scopes chain via their
	// parent field. Guarded by mu (read under RLock in the ReadPage fast
	// path).
	stmtTop *StmtJournal
	// stmtFree recycles closed statement scopes (see pagerstmt.go): a scope
	// is pushed here when EndStatement/RollbackStatement closes it and is
	// popped by the next BeginStatement. Guarded by mu.
	stmtFree []*StmtJournal
	// imageFree recycles statement-journal before-image page buffers (see
	// pagerstmt.go stmtImageBuf/putStmtImageBuf). Guarded by mu.
	imageFree [][]byte
	// dirtyStamp is a monotonic counter advanced on every clean→dirty
	// transition; dirtyMark records, per page, the stamp at which the page
	// became dirty. A statement scope's beginDirtyStamp splits its first
	// modifications (disk image still valid) from pages that were already
	// dirty when the statement began (must restore from memory).
	dirtyStamp uint64
	dirtyMark  map[uint32]uint64
	// dataVersion advances on each commit that wrote dirty pages. It is the
	// in-memory pager's analogue of the file header change counter: memory
	// databases have no on-disk counter, but sqlite3PagerCommitPhaseOne still
	// calls sqlite3BackupRestart for them (pager.c:6488-6493). Online backups
	// use it to restart a partial copy after the source was modified.
	dataVersion uint64
	// wal is non-nil while the pager is in WAL mode.
	wal *walWriter
	// walCallbackEntry is wal.c's pWal->iCallback: the TOTAL frame count of
	// the log after the last commit (R-18913-19355), handed to the
	// sqlite3_wal_hook callback at the statement's completion
	// (TakeWALCallbackEntry — read-and-clear, wal.c:4415).
	walCallbackEntry uint32
	// testvfs hook layer (vfshooks.go): the fixture VFS's observable I/O
	// events, the devchar override, and the WAL sync-flag level.
	vfsHook func(op, path string, details []string) error
	// interruptProbe reports the owning connection's interrupt flag
	// (sqlite3_interrupt): wal.c's checkpoint copyback consults it between
	// page writes (wal.c:2289-2292). Installed once at engine binding; nil
	// on a raw pager (never interrupted).
	interruptProbe        func() bool
	shmID                 uint64 // the connection's shm id (test_vfs.c pShmId)
	vfsShmMapPending      bool
	deviceCharacteristics int
	walSyncFlags          uint8
	// sectorSize is the VFS sector size C's setSectorSize derives
	// (pager.c:2727-2735): 512 whenever POWERSAFE_OVERWRITE is in the
	// device mask (the default), SQLITE_DEFAULT_SECTOR_SIZE otherwise — the
	// input to sqlite3PagerWrite's large-sector dispatch (pager.c:6106).
	sectorSize uint32
	// walFault injects I/O faults into WAL writes when non-nil (mirrors
	// SQLite's test_syscall faultsim). The writer calls it before each write;
	// a non-nil return aborts the write with that error. Nil in production.
	walFault func(op string) error
	// journalFileOpHook fires for xOpen/xClose/xDelete events on the
	// "test.db-journal" sidecar (testvfs equivalent). Used by the journal2
	// TCL test suite, which asserts on the OS-level sequence of file
	// operations on the journal sidecar; frigolite does not have a full
	// VFS plugin system, so this hook is the narrow path through which
	// those events are observable. Nil in production (no overhead).
	journalFileOpHook func(op, path string)
	// layoutHook fires after an in-place page-layout change (SetPageSize,
	// ResetToEmpty, ApplyReservedBytes — see SetLayoutHook). The engine
	// installs it at open/ATTACH to drop statement-scoped caches that
	// snapshot the page geometry. Nil when unused.
	layoutHook func()
	// knownFileVers/knownFileSize are the file stamp this connection last
	// observed (pager.c Pager.dbFileVers plus the file size). Refreshed at
	// open and after every own flush; CheckExternalFile compares against it
	// per statement.
	knownFileVers [16]byte
	knownFileSize int64
	// freeSet memoizes the on-disk freelist chain's membership (trunk +
	// leaf pages) for bulk "is this page on the freelist?" queries
	// (btree_tail's leaf sweeps, findParentInBtree's BFS). Walking the
	// chain per query is O(pages × chain) and stalls mass UPDATE/DELETE on
	// long chains. nil means stale — rebuilt from the chain on next use by
	// freelistSetLocked; every chain mutator nils it.
	freeSet map[uint32]struct{}
}

type Page struct {
	Data    []byte
	PageNum uint32
	// parseMemo memoizes the storage.ParsePage result of the current byte
	// generation (see pagerparse.go). The memo re-validates the page bytes on
	// every access, so writes/dirties/restores need no explicit invalidation;
	// atomic so concurrent cursor touches of one page cannot race the memo
	// metadata.
	parseMemo atomic.Pointer[pageParseMemo]
}

// PagerState is a deep snapshot of a pager's in-memory state, used for
// statement-level rollback (e.g. a failed REPLACE that fired triggers).
type PagerState struct {
	pages    map[uint32]*Page
	dirty    map[uint32]bool
	numPages uint32
	header   []byte
	fileSize int64
}

// deriveCksumInit produces a non-zero random-ish uint32 used as the
// rollback-journal header's cksumInit seed (pager.c uses
// sqlite3_randomness for this). It is not a security boundary; it only
// needs to be (a) different across connections to the same file, and
// (b) non-zero so a torn/zero-padded journal is detectable on recovery.
//
// We derive it from the journal file's current time + the file's path
// (so concurrent pagers with different db files get different seeds).
// The exact algorithm is not part of the SQLite wire format — the
// header only carries the seed verbatim; the journal-recovery code
// re-reads the seed and re-checksums the records.
func (p *Pager) deriveCksumInit() uint32 {
	var s uint32
	// Mix in the path bytes (different per database file).
	for i := 0; i < len(p.path); i++ {
		s = s*16777619 + uint32(p.path[i])
	}
	// Mix in the current file size (different per write).
	s ^= uint32(p.fileSize)
	// Mix in a high-resolution timestamp (different per call).
	now := time.Now().UnixNano()
	s ^= uint32(now)
	s ^= uint32(now >> 32)
	// Force non-zero: a zero seed is the canonical "no journal" marker.
	if s == 0 {
		s = 0xa5a5a5a5
	}
	return s
}

func (p *Pager) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	// pagerUnlockAndRollback parity (sqlite3PagerClose → pager.c
	// pagerUnlockAndRollback; sqlite3_close on a connection with an open
	// transaction rolls it back — vdbeaux.c sqlite3VdbeRollback): dirty
	// pages at close belong to an open explicit transaction (autocommit
	// statements flush at statement end). In WAL mode those pages exist
	// only in the cache — frames append at COMMIT (walFrames' isCommit) —
	// so the rollback is a cache drop plus the WRITER-lock release.
	// Committing them here (the flushAll below) would turn `db close`
	// mid-transaction into an implicit COMMIT (e_walckpt's `db2 close`
	// after `BEGIN; INSERT` expects the insert discarded).
	if p.wal != nil && p.wal.writeLock && len(p.dirty) > 0 {
		p.walEndWriteLocked()
		p.clearDirtySetLocked()
	}
	flushErr := p.flushAll()
	// Release the WAL writer: close the "-wal" fd and drop this connection's
	// shared wal-index reference (the last detach closes the shm fd and
	// removes the registry entry — the next attach re-runs the DMS truncate
	// + recovery from the "-wal").
	if p.wal != nil {
		// End this connection's WAL read transaction BEFORE the close
		// checkpoint (pager.c order: sqlite3PagerClose runs
		// pagerUnlockAndRollback — releasing the shared read-mark locks —
		// before sqlite3WalClose's finalization). The backfill below needs
		// the EXCLUSIVE READ_LOCK(0), which the connection's own pinned
		// read mark blocks in the wal-index lock shadow; a blocked backfill
		// reports nCkpt=0 (success) and the log reset below would destroy
		// un-backfilled frames.
		p.wal.walEndReadTxn()
		// sqlite3WalClose (wal.c L2487) port: when this connection is the
		// last one attached to the database (C proves that with an EXCLUSIVE
		// rollback-journal lock on the db file; the in-process wal-index
		// registry refcount is the single-process equivalent), checkpoint
		// the whole log into the main database file (PASSIVE — the exclusive
		// lock guarantees no readers), then reset the "-wal" to ZERO bytes.
		// That is the target-oracle (sqlite3 3.54) clean-close behavior,
		// verified against /usr/bin/sqlite3: after a clean close the "-wal"
		// exists at 0 bytes and the "-shm" is retained, so a later reopen
		// re-enters WAL mode (pagerOpenWalIfPresent: wal file present →
		// sqlite3PagerOpenWal) and PRAGMA journal_mode still reports "wal".
		// (The wal.c 3.51 source deletes both when the PERSIST_WAL file
		// control is unset; the 3.54 oracle keeps a reset log instead.)
		// A failed or contended checkpoint leaves the log untouched.
		p.walCloseCheckpoint()
		walErr := p.wal.Close()
		p.wal = nil
		if walErr != nil && flushErr == nil {
			flushErr = walErr
		}
	}
	if p.journalFile != nil {
		// Close the open rollback-journal sidecar (PERSIST/TRUNCATE
		// modes keep it open across commits; Close is the only path
		// that releases the FD). Fire xClose via the hook so the
		// journal2 test sees a balanced sequence when the connection
		// ends.
		jpath := p.journalFile.Name()
		_ = p.journalFile.Close()
		p.journalFile = nil
		if h := p.journalFileOpHookFn(); h != nil {
			h("xClose", jpath)
		}
	}
	// Quota layer (quotaClose): release the file's group reference even
	// when the final flush failed — a leaked reference would keep the
	// quota group alive forever (quota.test 4.1.x group removal).
	quota.UnregisterDBFile(p.path)
	if p.file != nil {
		err := p.file.Close()
		if flushErr != nil {
			return flushErr
		}
		return err
	}
	return flushErr
}

func (p *Pager) PageSize() uint32 { return p.pageSize }

// walCloseCheckpoint ports sqlite3WalClose's finalization (wal.c L2508): when
// this connection is the last one attached to the database (C proves that
// with an EXCLUSIVE rollback-journal lock on the db file; the in-process
// wal-index registry refcount is the single-process equivalent), checkpoint
// the whole log into the main database file (PASSIVE — the exclusive lock
// guarantees no readers), then reset the "-wal" to ZERO bytes. That is the
// target-oracle (sqlite3 3.54) clean-close behavior, verified against
// /usr/bin/sqlite3: after a clean close the "-wal" exists at 0 bytes and the
// "-shm" is retained, so a later reopen re-enters WAL mode
// (pagerOpenWalIfPresent: wal file present → sqlite3PagerOpenWal) and
// PRAGMA journal_mode still reports "wal". (The wal.c 3.51 source deletes
// both files when the PERSIST_WAL file control is unset; the 3.54 oracle
// keeps a reset log instead.) A failed or contended checkpoint leaves the
// log untouched. Caller holds p.mu.
func (p *Pager) walCloseCheckpoint() {
	w := p.wal
	if w == nil || w.wi == nil || w.wi.RefCount() != 1 {
		return
	}
	busy, _, _, err := w.checkpoint(WalCkptPassive)
	if err != nil || busy != 0 {
		return
	}
	// PIECE 2 (BISECTION): wal.c's isDelete — the checkpoint completed and
	// PERSIST_WAL is unset — unlink both sidecars. The version bytes stay
	// 2/2; the reopen re-creates the log from the header (btree.c:3337,
	// piece 3). A frames-bearing "-wal" can survive a contended close (the
	// RefCount gate skips this whole body while another connection is
	// attached) — the OPEN-time garbage rule below (attachWalAtOpen) keeps
	// such a log from being adopted beside an empty database.
	// w.path IS the "-wal" path: the log unlinks as w.path; the wal-index
	// lives beside the DATABASE ("t.db-shm" = TrimSuffix(w.path, "-wal") +
	// "-shm") — the first attempt removed "t.db-wal-wal"/"t.db-wal-shm",
	// a silent no-op that left every sidecar in place.
	_ = os.Remove(w.path)
	_ = os.Remove(strings.TrimSuffix(w.path, "-wal") + "-shm")
}

// UsableSize returns the number of usable bytes per page (page size minus
// the reserved-space count from header byte 20). SQLite's payload
// distribution formulas are defined over this value, not the raw page size.
func (p *Pager) UsableSize() uint32 { return p.pageSize - p.reserved }

// MarkClean drops all dirty flags and re-baselines the external-change
// stamp WITHOUT writing anything. Used after opening an empty database:
// schema.Init allocates page 1 in memory (so the connection is usable), but
// pager.c lazy creation means opening — even followed by close — must leave
// a 0-byte file untouched until the first real write.
func (p *Pager) MarkClean() {
	p.mu.Lock()
	p.dirty = make(map[uint32]bool)
	p.mu.Unlock()
	p.refreshKnownFileStamp()
}

// OpenedEmpty reports whether the database file was 0 bytes when opened.
func (p *Pager) OpenedEmpty() bool { return p.openedEmpty }

func (p *Pager) NumPages() uint32        { p.mu.RLock(); defer p.mu.RUnlock(); return p.numPages }
func (p *Pager) Pages() map[uint32]*Page { p.mu.RLock(); defer p.mu.RUnlock(); return p.pageDirAsMap() }

// cachedPage returns the cached open page for pgno (nil when absent), the
// page directory's hit check: a direct index replaces the page map's hash
// probe (16% of a count-star walk's per-page cost).
func (p *Pager) cachedPage(pgno uint32) *Page {
	if pgno == 0 || uint64(pgno) > uint64(len(p.pageDir)) {
		return nil
	}
	return p.pageDir[pgno-1]
}

// setCachedPage installs a cached page, growing the directory to pgno.
func (p *Pager) setCachedPage(pgno uint32, pg *Page) {
	for uint64(pgno) > uint64(len(p.pageDir)) {
		p.pageDir = append(p.pageDir, nil)
	}
	p.pageDir[pgno-1] = pg
}

// clearCachedPage evicts pgno from the directory. The slot is cleared in
// place instead of reslicing so bulk eviction loops can range the directory
// without changing its length underneath the iteration.
func (p *Pager) clearCachedPage(pgno uint32) {
	if pgno == 0 || uint64(pgno) > uint64(len(p.pageDir)) {
		return
	}
	p.pageDir[pgno-1] = nil
}

// pageDirAsMap materializes the directory as a pgno→page map (the legacy
// read-only Pages() view; no internal callers). Mutating the returned map
// does not affect the pager.
func (p *Pager) pageDirAsMap() map[uint32]*Page {
	out := make(map[uint32]*Page, len(p.pageDir))
	for i, pg := range p.pageDir {
		if pg != nil {
			out[uint32(i+1)] = pg
		}
	}
	return out
}
func (p *Pager) Header() []byte { p.mu.RLock(); defer p.mu.RUnlock(); return p.header }

// IsHeaderCorrupt reports whether Open observed a 100-byte header that did
// not parse (bad magic, short header, etc.). The schema-init path reads
// this to surface "file is not a database" on the first SELECT * FROM
// sqlite_master rather than failing at Open time.
func (p *Pager) IsHeaderCorrupt() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.headerCorrupt
}

// ReadOnly reports whether the pager opened its file read-only (the
// read-write open failed with a permission error, os_unix.c unixOpen
// EACCES fallback). Writes against a read-only pager fail with
// SQLITE_READONLY, "attempt to write a readonly database".
func (p *Pager) ReadOnly() bool {
	return p.readOnly
}

// CacheStat returns the page-cache hit/miss counters, zeroing them when
// reset is set (pager.c sqlite3PagerCacheStat: *pnVal += pPager->aStat[eStat];
// if reset, aStat[eStat] = 0 — sqlite3_db_status's CACHE_HIT/CACHE_MISS
// read-and-clear contract).
func (p *Pager) CacheStat(reset bool) (hit, miss uint64) {
	hit = p.cacheStatHitN.Load()
	miss = p.cacheStatMissN.Load()
	if reset {
		p.cacheStatHitN.Store(0)
		p.cacheStatMissN.Store(0)
	}
	return hit, miss
}

// databaseFileMoved reports whether the file at p.path is no longer the file
// p.file was opened on (pager.c databaseIsUnmoved, surfaced through the
// SQLITE_FCNTL_HAS_MOVED file control): the path has been deleted, or its
// device/inode identity now differs (renamed and recreated). Memory pagers
// and temp files (no path) are never "moved".
func (p *Pager) databaseFileMoved() bool {
	if p.file == nil || p.path == "" {
		return false
	}
	pi, err := os.Stat(p.path)
	if err != nil {
		return true
	}
	if p.dbFileInfo == nil {
		// Defensive: openPager always seeds the cache, so this only runs if
		// a Pager was constructed outside openPager. Refresh from the fd
		// (one fstat) and remember it — the identity of an open fd never
		// changes.
		fi, ferr := p.file.Stat()
		if ferr != nil {
			return false
		}
		p.dbFileInfo = fi
	}
	return !os.SameFile(pi, p.dbFileInfo)
}

// SetNumPagesForTesting clamps the in-memory page count to n when n is
// smaller. Used by the btree autovacuum pipeline to resync from the
// on-disk file when a memory/file divergence is observed.
func (p *Pager) SetNumPagesForTesting(n uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if n < p.numPages {
		p.numPages = n
	}
}
func (p *Pager) SetHeader(h []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.header = append([]byte(nil), h...)
	p.invalidateCookieCacheLocked()
	p.invalidateFreelistSetLocked()
}

// AmendHeader applies amend to the pager's cached database-header bytes in
// place and reports whether it ran: false means no header of at least
// HeaderSize bytes is cached or the cached bytes lack the SQLite magic (the
// caller should fall back to its parse-mutate-encode path). The in-place
// mutation follows the truncateHeaderCountsLocked model: the caller mirrors
// the amended bytes into page 1 (ReadPage + copy + WritePage) so the next
// flush persists them, and every other header holder (statement journals,
// Snapshot/Restore) keeps its own copy, so none observes the mutation
// unshielded. The amend may move the cookie (PRAGMA schema_version=N), so
// the atomic fast-path cache is dropped unconditionally.
func (p *Pager) AmendHeader(amend func([]byte)) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.header) < storage.HeaderSize {
		return false
	}
	if string(p.header[:16]) != storage.HeaderMagic {
		return false
	}
	amend(p.header)
	p.invalidateCookieCacheLocked()
	return true
}
func (p *Pager) Sync() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.file != nil {
		return p.file.Sync()
	}
	return nil
}

// HasDirtyPages reports whether the pager has unflushed dirty pages. The
// engine uses it at COMMIT to decide whether the transaction wrote data (and
// therefore whether the file change counter should be bumped).
func (p *Pager) HasDirtyPages() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.dirty) > 0
}

// DirtyPageCount reports the number of unflushed dirty pages. The engine
// uses it for PRAGMA lock_status: SQLite escalates the transaction lock
// from RESERVED to EXCLUSIVE when the pager spills dirty pages to the
// database file (pager.c WRITER_CACHEMOD→WRITER_DBMOD), which happens
// when the dirty count exceeds the spill threshold (pcache.c szSpill).
func (p *Pager) DirtyPageCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.dirty)
}

// DataVersion reports the number of committing write transactions seen by
// this pager. Unlike FileChangeCounter, it is available for in-memory pagers,
// where online backups need a modification signal (pager.c's in-memory
// CommitPhaseOne restart path).
func (p *Pager) DataVersion() uint64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.dataVersion
}

// FileChangeCounter reads the database file's change counter (header offset
// 24) directly from the file, bypassing the page cache (so commits by other
// connections are observed even before a cache invalidation). It reports
// whether a counter is available (false for in-memory pagers).
// SchemaCookie returns the database header's schema cookie (offset 40):
// SQLite's schema-version counter, incremented whenever the schema changes
// (btree.c OP_SetCookie semantics). The in-memory image participates in
// Snapshot/Restore, so the cookie reverts when a DDL transaction rolls back —
// cookie-keyed caches stay consistent across restores. Reads take the atomic
// cookieCache fast path and only lock when a header-mutation path has not
// primed the cache yet.
func (p *Pager) SchemaCookie() uint32 {
	if v := p.cookieCache.Load(); v != 0 {
		return v - 1
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if len(p.header) < 44 {
		return 0
	}
	c := binary.BigEndian.Uint32(p.header[40:44])
	p.cookieCache.Store(c + 1)
	return c
}

// invalidateCookieCacheLocked drops the atomic SchemaCookie fast-path cache.
// Every path that replaces or re-copies the header image calls this (the
// copy may carry a different cookie); the next SchemaCookie re-reads the
// image under the lock and re-primes. Caller holds p.mu (single-writer
// discipline — the store itself is atomic).
func (p *Pager) invalidateCookieCacheLocked() {
	p.cookieCache.Store(0)
}

// BumpSchemaCookie increments the schema cookie and marks page 1 dirty so the
// new value reaches the file (flushPage stamps p.header into the page-1
// buffer right before the write). Schema mutations call this so cookie-keyed
// caches see DDL.
func (p *Pager) BumpSchemaCookie() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.header) < 44 {
		return
	}
	c := binary.BigEndian.Uint32(p.header[40:44]) + 1
	binary.BigEndian.PutUint32(p.header[40:44], c)
	p.cookieCache.Store(c + 1)
	// Mark page 1 dirty BEFORE mirroring the header into its buffer: the
	// statement journal captures the page's before-image at the dirty mark,
	// so the capture must precede the in-place mirror write (a statement
	// rollback must be able to undo the cookie bump).
	p.markDirtyLocked(1)
	if pg := p.cachedPage(1); pg != nil && len(pg.Data) >= HeaderSize {
		copy(pg.Data[:HeaderSize], p.header)
	}
}

func (p *Pager) FileChangeCounter() (uint32, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.file == nil {
		// In-memory pager: fall back to the cached header.
		if len(p.header) < 28 {
			return 0, false
		}
		return binary.BigEndian.Uint32(p.header[24:28]), true
	}
	var buf [4]byte
	if _, err := p.file.ReadAt(buf[:], 24); err != nil {
		return 0, false
	}
	return binary.BigEndian.Uint32(buf[:]), true
}
