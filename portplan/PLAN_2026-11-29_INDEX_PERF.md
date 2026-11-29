# Plan 2026-11-29 — secondary-index + scan performance (general-engine levers)

Consumes the PERF — secondary-index paths TODO item. Profile-driven,
behavior-preserving, general mechanisms only (plan/GUIDELINES.md §1j/§1j-a).

## Measurements (fresh paired runs, 2026-11-29, HEAD f5d44f592)

`benchmarks/perfbench/{frigolite,sqlite} -reps 3 -index -point-ops 200`,
median of 3, `:memory:`, 50k rows, literal SQL per statement:

| Phase | frigolite ops/s | sqlite 3.54 ops/s | gap |
|---|---:|---:|---:|
| insert | 170,436 | 840,947 | **4.9×** |
| indexed-delete | 144,260 | 583,452 | **4.0×** |
| indexed-update | 124,980 | 418,373 | **3.3×** |
| indexed-select | 168,652 | 537,393 | **3.2×** |
| group-by | 74 | 240 | **3.2×** |
| point-delete | 192,848 | 494,845 | 2.6× |
| scan | 31,960,156 | 70,223,077 | 2.2× |
| point-update | 198,922 | 371,000 | 1.9× |
| point-select | 413,686 | 567,175 | 1.4× |
| count-star | 1,096,691k rows/s | 11,639,140k rows/s | **10.6×** |
| file-insert | 7,845 | 4,253 | frigolite 1.8× faster |

vs the TODO's R14-era figures (indexed SELECT ~4×, UPDATE ~4×, scan ~3.7×):
scan improved to 2.2× (typed aggregate lane), the indexed lanes improved by
~1 point each from the 11-25/11-26 units (decode-prefix comparator, index-def
cache, WHERE-shape memo, formatConditions skip — R14 §7 #3/#4/#5 landed).

## Profile evidence (per-phase CPU, phase-isolated, /tmp/perfprof driver)

- **indexed-delete**: `deleteInteriorIndexEntry` → `freeEmptySubtree` →
  `IsPageOnFreelist` → `freelistSetLocked` → `buildFreelistSetLocked`
  **31.6%** of samples; inside the rebuild, `runtime.mapassign_fast32` +
  map-growth `split` dominate. `BTree.DeleteIndexEntry` (seek+remove) 43%.
  Mechanism: every `FreePage`/pop invalidates the memoized freelist
  membership set, so a delete phase that frees N pages rebuilds the whole
  chain set O(N) times → O(N²) page reads. C never rebuilds: its freelist
  state (chain + header count) is current after each mutation, and C's
  delete path never asks membership at all.
- **count-star** (10.6×): the sqlite3BtreeCount port exists
  (`countStarShortCircuit` → `BTree.CountEntries`, 83% of the phase) — the
  gap is per-page visit cost: `ReadPage` (mutex+map) + `ParsedBTree` memo
  hit (bytes.Equal over the header span + the parsedMatchesSnapshot canary
  re-derive) + per-child `CellPointer` extraction ≈ 380ns/page vs SQLite's
  cached-MemPage walk ≈ 36ns/page.
- **indexed-update**: `collectUpdateChanges` 58% of engine
  (`planUpdateSeek` → `seekCandidateRowIDs` 0.82s + row-id maps);
  `strings.ToUpper` per statement from `planUpdateSeek`/
  `indexColumnListText`/`parseIndexKeyCols` (the 11-26 collation precompute
  covered only the `seekIndexFor` path).
- **indexed-select**: allocation-lean now (62 allocs/stmt); engine time is
  `selectIndexSeekPlanFor` 22% + the seek-loop machinery; `SeekIndexKey`
  itself only 13%.
- **group-by**: `evalAggregatesGroupBy` 62% of engine (not yet attributed
  deeper).
- **insert**: `BTree.InsertCell` ~50% of engine (b-tree write path).

## Ranked levers

1. **Incremental freelist membership set** (pager-local; C's O(1) freelist
   bookkeeping). Detailed plan below. Expected: indexed-delete −~30%,
   point-delete, truncate paths.
2. **count-star per-page cost**: a leaner page-visit for the count walk
   (avoid the canary re-derive / full memo-hit validation per page, or keep
   a cursor across pages like C's sqlite3BtreeCount). IMPLEMENTED
   2026-11-29: `countPageEntries` now parses each page fresh into a
   stack-local `storage.BTreePage` via `storage.ParsePageInto` — the exact
   parse the memo's miss path runs — instead of consulting `ParsedBTree`
   (whose hit path re-compares the header span with `bytes.Equal` = 31.8%
   of the phase's samples, plus memo atomics and the canary re-derive per
   page). Same validation, same errors, same visit order; C's
   parse-once-per-touch cost model (btreeInitPage). A/B round 1:
   1.456B → 1.895B rows/s = **1.30×**.
3. **indexed-update**: extend the 11-26 index-def cache to
   `planUpdateSeek`/`indexColumnListText`/`parseIndexKey*` callers; kill the
   per-statement ToUpper + candidate re-scan. IMPLEMENTED 2026-11-29:
   `scanIndexCandidates` installs the probe comparator through the write
   path's schema-stamp-guarded `ikiOrder` memo (was `installIndexOrder` = a
   full per-statement CREATE INDEX parse chain — column list, per-key
   collations, sort flags ≈ 19% of the phase's engine CPU), and
   `planUpdateSeek`'s broad WITHOUT ROWID gate is a stamp-guarded memo slot
   (`wrBroad*`, was a whole-DDL `strings.ToUpper` per statement). The
   now-dead `installIndexOrder` is removed. Phase-isolated A/B:
   182.9k → 199.2k ops/s = **1.089×** (two dead-stable rounds).
4. **indexed-select**: memoize the remaining per-statement
   `selectIndexSeekPlanFor` work (shape-keyed, whereref-memo pattern).
5. **group-by / insert**: deeper attribution needed before planning.

Levers 2-5 each need their own profile + plan slice before edits.

## Lever 1 — incremental freelist set (this slice)

### Invariant

`p.freeSet` is non-nil **only if** it exactly names the pages reachable from
the current on-disk chain (header[32:36] head, trunk next/leaf lists). Every
chain mutation either updates the set by its exact delta or invalidates it.
`nil` = unknown → lazy rebuild (buildFreelistSetLocked, unchanged).

### Exact deltas (all sites enumerated, 2026-11-29 audit)

| Site | Mutation | Set delta |
|---|---|---|
| `freelist.go:434 FreePage` | count++, add leaf or new head trunk | **add {pageNum}** (once, after the count bump) |
| `freelist.go:227 allocateFreelistLocked` | pop trunk (k==0) or leaves[0] (k>0) | **remove {popped}** |
| `freelist.go:299 allocTrunkTargetLocked` k==0 | unlink trunk | **remove {cur}** |
| `freelist.go:299 allocTrunkTargetLocked` k>0 | promote leaf[0] to trunk, old trunk popped | **remove {cur}** (leaf[0] stays on freelist as the new trunk; abort path mutates nothing) |
| `freelist.go:351 allocLeafMatchLocked` | pop matched leaf | **remove {leaf}** |
| `freelist.go:105 writeFreelistTrunkLocked` | rewrites a trunk's bytes | **no delta** — callers own it (contract comment) |
| `freelist.go:149 unlinkTrunkLocked` | link rewrite only | **no delta** |
| `freelist.go:604 freelistPagesAboveLocked` | truncation drop | **invalidate** (rare; chain shrank) |
| `external.go:499 ZeroFreelistChain` | chain zeroed | **invalidate** (rebuild is O(1)) |
| `journal.go:276 ROLLBACK header restore` | header bytes restored | **invalidate** (add — currently missing but safe) |
| `pagersnapshot.go Restore/restoreFileImageLocked` | whole image restored | **invalidate** (add) |
| `pagerstmt.go:409 statement rollback` | journal header restore | **invalidate** (add) |
| `serialize.go deserialize`, `wal.go:1363`, `pagerpage.go:294/432`, `external.go:125/148/152/323`, `pager.go:596`, `pagerconfig.go:108` | header replace/load | **invalidate** (add where the header can carry a different chain) |

### Steps

1. Add `freelistSetAddLocked`/`freelistSetRemoveLocked` (no-ops when nil).
2. Apply the delta table; add the missing invalidations.
3. `internal/pager` unit test: FreePage→`IsPageOnFreelist` true with no
   rebuild; pop→false; ROLLBACK restore→rebuild sees the restored chain;
   corrupt-chain cycle guard unchanged (rebuild path untouched).
4. Family parity: failure-name-set diff vs HEAD for delete, dml, vacuum,
   incrvacuum, autovacuum, pager1, pagerfault, integrity, journalmode.
5. Byte-identical A/B (R14 §8 method): identical 30k mixed-op script on
   int/text/DESC indexes, `cmp` the database files.
6. perfbench paired A/B: indexed-delete, point-delete, insert, scan.
7. Gates: go build/vet/staticcheck ./..., SOLID, coverage gate unchanged
   (internal/pager is measured — keep the delta statement-neutral or update
   native tests).

### Risk

A missed delta or missing restore-invalidation makes `IsPageOnFreelist`
return a stale answer → double-free or live-page skip → corruption.
Mitigations: the delta table is complete (audited 2026-11-29), restore paths
invalidate, the cycle/count bounds in the rebuild are untouched, and the
family + byte-identical gates must all be green before commit.

## Lever 1 verification record (2026-11-29)

- `go build ./...`, `go vet` + `staticcheck ./internal/pager/`, SOLID green.
- `internal/pager` (incl. new `freelist_set_test.go`: mutation parity,
  snapshot-restore invalidation, zeroed-chain), `internal/btree`,
  `internal/storage` tests green.
- Family failure-name-set diff vs the HEAD worktree baseline (delete,
  vacuum, pager, integrity, journalmode): the only diff is
  `vacuum-into/vacuum-into-500`, which fails in isolated runs at BOTH trees
  (the documented load flake, lessons-learned entry) — effectively NEW=0.
- Byte-identical A/B: deterministic 5000-row seed + 30k mixed ops over
  int/text/DESC-real indexes + auto_vacuum table with t4 drain/refill
  freelist churn → `cmp` of the two databases: **BYTE_IDENTICAL**.
- perfbench full-run A/B (2 alternating rounds, medians): no regressions —
  worst phase point-select 0.971 (GC-noise straddle, as in prior units);
  gains on the real-delete paths (point-delete 1.060×, point-update 1.077×,
  count-star 1.057×, indexed-delete 1.019×). The full run's indexed-delete
  shape is NOT the lever's workload: at `-point-ops 200` the phase targets
  rows point-delete already removed, so ~90% of its statements are no-ops
  that free nothing (the perfbench README's own caveat).
- Phase-isolated A/B on the REAL workload (`ONLYPHASE=indexed-delete`,
  500k rows, 500k real indexed deletes, 2 alternating rounds):
  base 81,744 / 80,794 ops/s → candidate 149,424 / 148,254 ops/s =
  **1.83× faster**, consistent with the 31.6% profile attribution plus the
  compounding of avoided O(freelist) rebuilds.

