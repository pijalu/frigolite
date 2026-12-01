package exec

import (
	"fmt"

	"github.com/pijalu/frigolite/internal/pager"
)

// dbpagePageSource adapts a single database's pager to vtab.PageSource
// (src/dbpage.c reads whole pages through the pager).
type dbpagePageSource struct {
	p *pager.Pager
	// empty reports that this database holds no committed content, so its
	// lazily allocated page 1 is not a page of the database
	// (sqlite3BtreeLastPage). A database with no pages contributes no
	// sqlite_dbpage rows — the TEMP database is the only schema that can be
	// in this state (PRAGMA temp.page_count = 0 on a clean connection).
	empty func() bool
}

// PageCount reports the number of pages in the file.
func (s dbpagePageSource) PageCount() uint32 {
	if s.empty != nil && s.empty() {
		return 0
	}
	return s.p.NumPages()
}

// PageSize reports the page size in bytes.
func (s dbpagePageSource) PageSize() uint32 { return s.p.PageSize() }

// ReadPage returns a copy of the raw page bytes: ReadPage hands back the
// cached page itself, which callers must not alias.
func (s dbpagePageSource) ReadPage(pgno uint32) ([]byte, error) {
	pg, err := s.p.ReadPage(pgno)
	if err != nil {
		return nil, err
	}
	data := make([]byte, len(pg.Data))
	copy(data, pg.Data)
	return data, nil
}

// WritePage replaces the raw bytes of page pgno.
func (s dbpagePageSource) WritePage(pgno uint32, data []byte) error {
	if int(s.p.PageSize()) == 0 || uint32(len(data)) != s.p.PageSize() {
		return fmt.Errorf("sqlite_dbpage: %d-byte page is not %d bytes", len(data), s.p.PageSize())
	}
	buf := make([]byte, len(data))
	copy(buf, data)
	return s.p.WritePage(&pager.Page{Data: buf, PageNum: pgno})
}

// TruncatePages drops all pages after n (src/dbpage.c INSERT with NULL data).
// TruncatePages drops all pages after n. The deferred-file variant keeps the
// pre-statement page images on disk until COMMIT, so a SAVEPOINT ... ROLLBACK
// TO around the write can restore them (dbpage-720).
func (s dbpagePageSource) TruncatePages(n uint32) error { return s.p.TruncateDeferFile(n) }
