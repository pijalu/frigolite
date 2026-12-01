package frigolite

// Test-support surface for the external test package in ./tests.
//
// The engine's behavioural suite lives in the `tests` package so the module
// root stays free of test files. That package can only reach exported
// identifiers, but a number of pins must observe engine internals directly
// (the pager, the VDBE engine, the closed flag, a backup's last error, the
// statement's SQL text) or call the internal split/normalization helpers.
//
// Everything below is a read-only shim over an unexported symbol. Nothing here
// is part of the supported public API: it exists for the tests package only and
// carries no compatibility promise.

import (
	"github.com/pijalu/frigolite/internal/exec"
	"github.com/pijalu/frigolite/internal/pager"
)

// TestEngine returns the connection's VDBE engine (exec.Engine), exposing the
// engine state pins need (last changes, VFS hooks, interrupt, read locks).
func (db *DB) TestEngine() *exec.Engine { return db.engine }

// TestPager returns the connection's page cache.
func (db *DB) TestPager() *pager.Pager { return db.pager }

// TestClosedFlag reports whether Close completed on this connection. Query on a
// closed handle still works, so the flag is the only closed/open signal.
func (db *DB) TestClosedFlag() bool { return db.closedFlag }

// TestLastErr returns the backup's last error message (sqlite3_errmsg text for
// the step that failed).
func (b *Backup) TestLastErr() string { return b.lastErr }

// TestSQL returns the SQL text the statement was prepared from.
func (s *Stmt) TestSQL() string { return s.sql }

// TestSharedMemURI reports whether the connection string names a shared-memory
// database, and if so returns its canonical cache key.
func TestSharedMemURI(path string) (string, bool) { return sharedMemURI(path) }

// TestNormalizeURIPath normalizes a URI filename the way Open does.
func TestNormalizeURIPath(path string) string { return normalizeURIPath(path) }

// TestSplitScriptStatements runs the script splitter (the fast path used before
// the parser for multi-statement input).
func TestSplitScriptStatements(sqlStr string) (texts []string, trigger, ok bool) {
	return splitScriptStatements(sqlStr)
}

// TestSplitTokenizerScript runs the tokenizer-based script splitter.
func TestSplitTokenizerScript(sqlStr string) (texts []string, trigger, ok bool) {
	return splitTokenizerScript(sqlStr)
}

// TestPlainScriptScan reports whether a script is plain (no quoted or
// commented semicolons) and whether it mentions TRIGGER.
func TestPlainScriptScan(s string) (plain, trigger bool) { return plainScriptScan(s) }

// TestSplitPlainScript cuts a plain script on its semicolons.
func TestSplitPlainScript(s string) []string { return splitPlainScript(s) }
