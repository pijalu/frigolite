package exec

import (
	"strings"

	"github.com/pijalu/frigolite/internal/lockreg"
	"github.com/pijalu/frigolite/internal/sql"
)

// recordWALFileSharedHolds records the WAL-mode file-SHARED hold
// (pager.c:2158-2162's unlock-skip quirk): every statement a WAL connection
// runs leaves SHARED on the main file held for the connection's life. POSIX
// SHARED is compatible with SHARED, so the hold blocks only another
// connection's EXCLUSIVE-file acquisition (e_wal 3.2.5). It is recorded before
// the participation early-out and consulted only by that acquisition.
func recordWALFileSharedHolds(e *Engine) {
	if e.lockStyle != LockStyleDefault {
		return
	}
	for _, ctx := range e.dbList {
		if ctx == nil || ctx.Pager == nil || !ctx.Pager.WALMode() || ctx.IsMemory || ctx.Pager.IsMemory() {
			continue
		}
		if key := e.dbLockKey(ctx); key != "" {
			lockreg.Global.SetWALFileShared(key, e.connID, true)
		}
	}
}

// crossConnExclusiveMode reports whether the addressed schema's
// locking_mode=EXCLUSIVE establishes a persistent SHARED hold. An empty schema
// resolves to MAIN (aDb[0], the pDb fallback when pId2 is empty).
func crossConnExclusiveMode(e *Engine, schemaName string) bool {
	lockSchema := schemaName
	if lockSchema == "" {
		lockSchema = "MAIN"
	}
	return strings.EqualFold(e.schemaLockingMode(lockSchema), "exclusive")
}

// crossConnForeignMarksEarlyOut skips key resolution and the check loop when
// no OTHER connection holds any lock mark. This connection's own marks cannot
// satisfy a *ByOther check. Exclusive mode and nolock run their own setup or
// early return, so they disable this early-out.
func crossConnForeignMarksEarlyOut(e *Engine, exclusiveMode bool) bool {
	return !exclusiveMode && e.lockStyle != LockStyleNone && !lockreg.Global.ForeignMarks(e.connID)
}

// crossConnKeyWithMode resolves the statement's lock key and, in exclusive
// mode, records the persistent SHARED hold before any nolock early return.
func (e *Engine) crossConnKeyWithMode(stmt sql.Stmt, schemaName string, write, exclusiveMode bool) string {
	key := e.stmtLockKey(stmt, schemaName, write)
	if key == "" {
		return ""
	}
	if exclusiveMode {
		lockreg.Global.SetPersistentShared(key, e.connID, true)
	}
	return key
}
