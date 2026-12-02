// Page-cache footprint tests (pagercache.go).
//
// The cache used to be a pgno-indexed slice, so its footprint tracked the
// LARGEST page number ever cached rather than the number of cached pages. A
// multiplexed database reports a virtual size derived from its chunk layout
// (204 GB in the multiplex-3.1.4 state), which made a handful of real pages
// claim 199,223,363 directory slots — 8.9 GB of live heap and an OOM kill
// under -race. These tests pin the growth law of the replacement hash table:
// memory follows the pages actually held, never the page number's magnitude.
package pager

import (
	"runtime"
	"testing"
)

// TestPagerCacheHugePageNumberStaysSmall caches a page whose number is three
// orders of magnitude beyond any page count the test suite builds and checks
// that the cache's footprint stays proportional to the entry count, not to
// the page number.
func TestPagerCacheHugePageNumberStaysSmall(t *testing.T) {
	p := OpenInMemory(DefaultPageSize)
	if p == nil {
		t.Fatal("OpenInMemory returned nil")
	}
	const huge = uint32(199223364) // the multiplex-3.1.4 page number
	before := heapInUse()
	p.mu.Lock()
	p.setCachedPage(huge, &Page{PageNum: huge, Data: make([]byte, p.pageSize)})
	p.mu.Unlock()
	after := heapInUse()
	if got := p.CacheLen(); got != 1 {
		t.Fatalf("CacheLen = %d, want 1", got)
	}
	// A pgno-indexed slice needed huge*8 bytes (1.6 GB) for this one page.
	// Allow generous slack for the map's bucket array and GC noise. The delta
	// is signed because a collection between the two reads can shrink the
	// heap below the first sample.
	if grew := int64(after) - int64(before); grew > 8<<20 {
		t.Fatalf("caching one page at pgno %d grew the heap by %d bytes; want < 8 MiB", huge, grew)
	}
	if pg := p.cachedPage(huge); pg == nil || pg.PageNum != huge {
		t.Fatalf("cachedPage(%d) = %v, want the installed page", huge, pg)
	}
	p.clearCachedPage(huge)
	if pg := p.cachedPage(huge); pg != nil {
		t.Fatalf("cachedPage(%d) = %v after clear, want nil", huge, pg)
	}
}

// TestPagerCacheDropClearsEverything pins dropPagesLocked's contract: the
// pager_reset call sites rely on it emptying the cache so the next read
// re-materializes every page.
func TestPagerCacheDropClearsEverything(t *testing.T) {
	p := OpenInMemory(DefaultPageSize)
	if p == nil {
		t.Fatal("OpenInMemory returned nil")
	}
	p.mu.Lock()
	for pgno := uint32(1); pgno <= 5; pgno++ {
		p.setCachedPage(pgno, &Page{PageNum: pgno, Data: make([]byte, p.pageSize)})
	}
	p.mu.Unlock()
	if got := p.CacheLen(); got != 5 {
		t.Fatalf("CacheLen = %d, want 5", got)
	}
	p.mu.Lock()
	p.dropPagesLocked()
	p.mu.Unlock()
	if got := p.CacheLen(); got != 0 {
		t.Fatalf("CacheLen after drop = %d, want 0", got)
	}
	if pages := p.Pages(); len(pages) != 0 {
		t.Fatalf("Pages() after drop = %d entries, want 0", len(pages))
	}
	// A later insert must work on the dropped cache (the map is recreated).
	p.mu.Lock()
	p.setCachedPage(7, &Page{PageNum: 7, Data: make([]byte, p.pageSize)})
	p.mu.Unlock()
	if got := p.CacheLen(); got != 1 {
		t.Fatalf("CacheLen after re-insert = %d, want 1", got)
	}
}

// heapInUse reports the live heap in bytes after forcing a collection, so a
// footprint assertion is not measuring floating garbage.
func heapInUse() uint64 {
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}
