package exec

import (
	"errors"
	"fmt"

	"github.com/pijalu/frigolite/internal/lockreg"
	"github.com/pijalu/frigolite/internal/schema"
	"github.com/pijalu/frigolite/internal/sql"
)

// Shared-cache statement gates: the btree.c table-lock subsystem applied at
// statement scope. C acquires per-table locks through OP_TableLock as the
// VDBE runs; our statements execute atomically, so the equivalent is one
// acquisition phase at the outermost statement's entry (reads → READ locks,
// writes → the shared b-tree's write transaction plus WRITE locks) and a
// release at the transaction end (an autocommit statement IS its
// transaction). The sharedCacheGateState tracks the acquired locks for the
// release path.

// sharedTableRef is one table the statement touches, resolved through the
// schema (the lock key needs the b-tree's root page).
type sharedTableRef struct {
	name  string
	entry *schema.Entry
	ctx   *DatabaseContext
}

// SetSharable marks this connection as a shared-cache member (C sets
// db->sharable at open when the global shared-cache flag was on). Groups are
// joined lazily per file (execSharedCacheGate / attachSharedCacheGroup): the
// main file at the first locked statement, an attached file when a statement
// first touches it.
func (e *Engine) SetSharable(on bool) {
	if on {
		e.sharable = true
	}
}

// ensureSharedFile joins the file's shared-cache group on first use (the
// C BtShared comes into being when the first sharable connection opens the
// file and dissolves at the last member's close).
func (e *Engine) ensureSharedFile(key string) {
	if key == "" {
		return
	}
	if e.sharedFiles == nil {
		e.sharedFiles = make(map[string]bool)
	}
	if !e.sharedFiles[key] {
		lockreg.Global.JoinSharedCache(key, e.connID)
		e.sharedFiles[key] = true
	}
}

// sharableConn reports whether this connection participates in a
// shared-cache group (the gate is inert otherwise — the default).
func (e *Engine) sharableConn() bool {
	return e.sharable
}

// sharedTableRefs collects the tables an outermost statement reads or
// writes (S1 surface: the DML target and the SELECT FROM terms — the
// tables C's program opens cursors on; trigger bodies and subqueries run
// as nested frames or extend this walk in later slices).
func (e *Engine) sharedTableRefs(stmt sql.Stmt) (reads []sharedTableRef, writes []sharedTableRef) {
	addRef := func(name string, list *[]sharedTableRef) {
		if name == "" {
			return
		}
		entry, ctx, err := e.findTable(name)
		if err != nil || entry == nil || ctx == nil {
			return
		}
		*list = append(*list, sharedTableRef{name: name, entry: entry, ctx: ctx})
	}
	switch s := stmt.(type) {
	case *sql.InsertStmt:
		addRef(s.Table, &writes)
	case *sql.UpdateStmt:
		addRef(s.Table, &writes)
	case *sql.DeleteStmt:
		addRef(s.Table, &writes)
	case *sql.SelectStmt:
		addRef(s.From.Name, &reads)
		for _, j := range s.Joins {
			addRef(j.Table.Name, &reads)
		}
	}
	return reads, writes
}

// execSharedCacheGate acquires the statement's shared-cache locks at the
// outermost statement's entry. A write statement first registers the shared
// b-tree's write transaction (btree.c begin_transaction — another member's
// open write transaction fails with the BARE "database table is locked",
// notify1-1.2), then takes WRITE locks on the written tables; a read
// statement takes READ locks. Each lock keys on the TABLE'S OWN FILE (the
// BtShared is per file; attached databases have groups of their own).
// Table-lock conflicts fail with the table name in the message
// ("database table is locked: t1", vdbe.c OP_TableLock) and mark this
// connection blocked on the owner (sqlite3ConnectionBlocked).
// sharedCacheGateLock is one table lock acquired for the statement.
type sharedCacheGateLock struct {
	key  lockreg.TableLockKey
	name string
}

// sharedCacheGateState carries the statement's provisional lock acquisitions.
type sharedCacheGateState struct {
	e         *Engine
	held      []sharedCacheGateLock
	beginKeys map[string]bool
	readMarks map[string]bool
}

// newSharedCacheGateState starts an empty gate state.
func newSharedCacheGateState(e *Engine) *sharedCacheGateState {
	return &sharedCacheGateState{
		e:         e,
		beginKeys: make(map[string]bool),
		readMarks: make(map[string]bool),
	}
}

// key resolves one table reference to the shared-cache file key.
func (g *sharedCacheGateState) key(ref sharedTableRef) string {
	if ref.ctx == nil {
		return ""
	}
	return g.e.dbLockKey(ref.ctx)
}

// undo releases only this statement's acquisitions after a gate failure.
func (g *sharedCacheGateState) undo(err error) *Result {
	for _, l := range g.held {
		lockreg.Global.ReleaseTableLock(l.key, g.e.connID)
	}
	if !g.e.tx.inTransaction {
		for key := range g.beginKeys {
			lockreg.Global.SharedWriteTxEnd(key, g.e.connID)
		}
		for key := range g.readMarks {
			lockreg.Global.SharedReadTxEnd(key, g.e.connID)
		}
		// Everything this statement registered is undone: nothing is
		// left for the statement-end release to do.
		g.e.tx.sharedCacheLocked = false
	}
	return &Result{Error: err}
}

// checkExclusive rejects every reference to a file in BTS_EXCLUSIVE by another member.
func (g *sharedCacheGateState) checkExclusive(refs []sharedTableRef) *Result {
	for _, ref := range refs {
		key := g.key(ref)
		if key == "" || !lockreg.Global.SharedExclusiveByOther(key, g.e.connID) {
			continue
		}
		name := "main"
		if ref.ctx.Name != "" {
			name = ref.ctx.Name
		}
		return &Result{Error: fmt.Errorf("database schema is locked: %s", name)}
	}
	return nil
}

// beginTransactions opens the write transaction, or a read transaction per file.
func (g *sharedCacheGateState) beginTransactions(writes, reads []sharedTableRef) *Result {
	if len(writes) > 0 {
		key := g.key(writes[0])
		if key == "" {
			return nil
		}
		if err := lockreg.Global.SharedWriteTxBegin(key, g.e.connID); err != nil {
			// The begin-transaction path carries no table name.
			return g.undo(err)
		}
		g.beginKeys[key] = true
		g.e.tx.sharedCacheLocked = true
		return nil
	}
	for _, ref := range reads {
		key := g.key(ref)
		if key == "" || g.beginKeys[key] {
			continue
		}
		if err := lockreg.Global.SharedReadTxBegin(key, g.e.connID); err != nil {
			return g.undo(err)
		}
		g.readMarks[key] = true
		g.e.tx.sharedCacheLocked = true
	}
	return nil
}

// acquireLocks takes one table lock per reference and records it for undo.
func (g *sharedCacheGateState) acquireLocks(refs []sharedTableRef, write bool) *Result {
	for _, ref := range refs {
		key := g.key(ref)
		if key == "" {
			continue
		}
		lk := lockreg.TableLockKey{File: key, Root: ref.entry.RootPage}
		if err := lockreg.Global.AcquireTableLock(lk, g.e.connID, write); err != nil {
			return g.undo(fmt.Errorf("%w: %s", err, ref.name))
		}
		g.held = append(g.held, sharedCacheGateLock{key: lk, name: ref.name})
	}
	return nil
}

func (e *Engine) execSharedCacheGate(stmt sql.Stmt) *Result {
	if !e.sharableConn() {
		return nil
	}
	reads, writes := e.sharedTableRefs(stmt)
	g := newSharedCacheGateState(e)
	refs := append(append([]sharedTableRef{}, writes...), reads...)
	for _, ref := range refs {
		e.ensureSharedFile(g.key(ref))
	}
	if res := g.checkExclusive(refs); res != nil {
		return res
	}
	if res := g.beginTransactions(writes, reads); res != nil {
		return res
	}
	if res := g.acquireLocks(writes, true); res != nil {
		return res
	}
	if res := g.acquireLocks(reads, false); res != nil {
		return res
	}
	if len(g.held) > 0 || len(g.beginKeys) > 0 {
		e.tx.sharedCacheLocked = true
	}
	return nil
}

// sharedCacheStatementEnd runs at the outermost statement's exit: an
// autocommit statement's implicit transaction ends here, releasing its
// table locks and firing the unlock-notify callbacks of connections blocked
// on this one. Locks taken inside an explicit transaction survive until
// COMMIT/ROLLBACK (releaseTransactionLocks).
func (e *Engine) sharedCacheStatementEnd() {
	// Only the outermost frame's epilogue ends the statement (nested trigger
	// bodies run inside the outer statement's transaction scope; their Exec
	// frames register this defer too, at depth > 1).
	if e.tx.execDepth != 1 {
		return
	}
	if !e.sharableConn() || !e.tx.sharedCacheLocked {
		return
	}
	if e.tx.inTransaction {
		return
	}
	e.tx.sharedCacheLocked = false
	e.releaseSharedCacheLocks()
}

// releaseSharedCacheLocks drops this connection's shared-cache locks and
// writer registrations on every joined file and fires the blocked
// connections' callbacks (the transaction-end path: autocommit statement
// end, COMMIT, ROLLBACK).
func (e *Engine) releaseSharedCacheLocks() {
	for key := range e.sharedFiles {
		lockreg.Global.ReleaseSharedTxLocks(key, e.connID)
		lockreg.Global.SharedWriteTxEnd(key, e.connID)
	}
	lockreg.Global.ConnectionUnlocked(e.connID)
}

// LeaveSharedCache removes the connection from its shared-cache groups at
// Close (btree.c sqlite3BtreeClose drops the connection's BtLock entries;
// notify.c removes the connection from the blocked list).
func (e *Engine) LeaveSharedCache() {
	if !e.sharable {
		return
	}
	e.sharable = false
	e.tx.sharedCacheLocked = false
	lockreg.Global.ClearUnlockNotify(e.connID)
	for key := range e.sharedFiles {
		lockreg.Global.LeaveSharedCache(key, e.connID)
	}
	e.sharedFiles = nil
}

// SharedCacheUnlockNotify registers the connection's one unlock-notify
// callback (sqlite3_unlock_notify): it fires immediately when the connection
// is not blocked, reports the deadlock error for a cyclic wait graph, and
// otherwise fires when the blocking connection's transaction ends.
func (e *Engine) SharedCacheUnlockNotify(cb func()) error {
	err := lockreg.Global.SetUnlockNotify(e.connID, cb)
	if errors.Is(err, lockreg.ErrDeadlocked) {
		return errors.New("database is deadlocked")
	}
	return err
}

// SharableBlocked reports the connection this one is blocked on (0 = none) —
// the native-pin probe for the notify graph.
func (e *Engine) SharableBlocked() int64 {
	return lockreg.Global.BlockedBy(e.connID)
}
