// Open-page cache: the pgno→page table the pager hands pages out of.
//
// SQLite's equivalent is pcache1 (src/pcache1.c): a hash table of cached
// pages, an LRU list, and a recycler that drops unpinned pages once the cache
// exceeds PRAGMA cache_size. Frigolite keeps the hash table but NOT the
// recycler, because the two preconditions pcache1 relies on are absent:
//
//   - pcache1 pages carry a refcount (sqlite3PagerGet/Release), so the
//     recycler can prove no b-tree cursor still holds a page. Here the b-tree
//     layer receives a *Page and mutates it in place, with no release call —
//     a page can be held across an arbitrary number of pager calls.
//   - pcache1 spills a dirty page to the journal before recycling it. This
//     pager has no spill path: a modified page's only copy is the cached
//     image, and clearDirtySetLocked deliberately empties the dirty set while
//     leaving those images resident (the commit flush is their only writer),
//     so "clean" does not imply "matches the file".
//
// Dropping a page under either condition loses committed or in-flight data.
// Attempts to recycle anyway regressed TestP8IncrVacuum3OracleSequence (the
// freelist drain stopped short), the b-tree rebalance churn tests and the
// native divider oracle — all of them because a resident image the code had
// stopped tracking as dirty was re-read from a file that did not have it yet.
//
// What the hash table does fix is the footprint's growth law: a pgno-indexed
// slice (the previous pageDir) sized itself by the LARGEST page number ever
// seen, so a multiplexed database whose chunk layout reports a 204 GB virtual
// size claimed 199,223,363 directory slots — 8.9 GB of live heap for a
// handful of real pages. A map sizes itself by the pages actually cached.
package pager

// cachedPage returns the cached open page for pgno (nil when absent).
func (p *Pager) cachedPage(pgno uint32) *Page {
	return p.pages[pgno]
}

// setCachedPage installs a cached page under pgno.
func (p *Pager) setCachedPage(pgno uint32, pg *Page) {
	if p.pages == nil {
		p.pages = make(map[uint32]*Page, 64)
	}
	p.pages[pgno] = pg
}

// clearCachedPage evicts pgno from the cache.
func (p *Pager) clearCachedPage(pgno uint32) {
	delete(p.pages, pgno)
}

// dropPagesLocked empties the cache (pager.c pager_reset / pager_resetOne's
// full-cache drop). Caller holds p.mu.
func (p *Pager) dropPagesLocked() {
	p.pages = nil
}

// CacheLen reports how many pages the cache currently holds.
func (p *Pager) CacheLen() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.pages)
}

// pageDirAsMap materializes the cache as a pgno→page map (the legacy
// read-only Pages() view; no internal callers). Mutating the returned map
// does not affect the pager.
func (p *Pager) pageDirAsMap() map[uint32]*Page {
	out := make(map[uint32]*Page, len(p.pages))
	for pgno, pg := range p.pages {
		out[pgno] = pg
	}
	return out
}
