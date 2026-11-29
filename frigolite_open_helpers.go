package frigolite

import (
	"fmt"
	"path/filepath"

	"github.com/pijalu/frigolite/internal/lockreg"
	"github.com/pijalu/frigolite/internal/pager"
)

// openPagerForPath canonicalizes a filesystem path the way SQLite's unix VFS
// does in xFullPathname (lexical ".", ".." and duplicate-slash collapse) and
// opens either a file-backed pager or the in-memory one.
func openPagerForPath(path string) (*pager.Pager, string, error) {
	path = normalizeURIPath(path)
	if path != "" && path != ":memory:" {
		path = filepath.Clean(path)
	}
	if path == "" || path == ":memory:" {
		return pager.OpenInMemory(pager.DefaultPageSize), path, nil
	}
	pg, err := pager.Open(path, pager.DefaultPageSize)
	if err != nil {
		return nil, path, fmt.Errorf("frigolite: open: %w", err)
	}
	return pg, path, nil
}

// finishFileOpenSetup applies the post-open file-backed connection settings:
// shared-cache membership, lazy creation for a file empty at open, and
// external-modification tracking for a second connection to the same file.
func finishFileOpenSetup(db *DB, pg *pager.Pager, path string) {
	if path == "" || path == ":memory:" {
		return
	}
	if lockreg.Global.SharedCacheEnabled() {
		db.engine.SetSharable(true)
	}
	if pg.OpenedEmpty() {
		// pager.c lazy creation: opening (even followed by close) must leave
		// a 0-byte file untouched. The in-memory page stays usable and the
		// first real write flushes it.
		pg.MarkClean()
	} else {
		_ = pg.Flush()
	}
	db.engine.SetTrackExternalModForMain(true)
}
