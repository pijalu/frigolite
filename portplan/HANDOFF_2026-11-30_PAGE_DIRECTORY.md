# Handover 2026-11-30 — pager page directory LANDED

## State: COMPLETE

Plan: **[portplan/PLAN_2026-11-30_PAGE_DIRECTORY.md](portplan/PLAN_2026-11-30_PAGE_DIRECTORY.md)**
— resume premise, design, gates, verification record, residual risk.

## What landed

- `Pager.pages map[uint32]*Page` → `Pager.pageDir []*Page` (slot `pgno-1`, nil
  = miss) across all pager cache access/eviction paths. Helpers: `cachedPage`,
  `setCachedPage`, `clearCachedPage`, `pageDirAsMap` (the legacy read-only
  `Pages()` view). Snapshot maps, dirty marks, statement journals, WAL frame
  backfill and load/eviction timing are unchanged.
- The in-flight draft was UNCOMPILABLE (syntax error, undefined
  `pageDirByIndex`, 17 direct map sites, two struct literals, two tests). It is
  now a single complete, behavior-preserving slice; no partial-fix detours.
- No new native test: the change is an internal cache index and the existing
  pager/snapshot/statement-journal/root byte-exactness pins cover the contract.

## Evidence

- Byte-identical file A/B vs HEAD a900bb22b (5000-row indexed + WITHOUT ROWID
  tables, 8k mixed writes, ranged delete, integrity_check): `cmp` exit 0.
- Phase-isolated count-star A/B (200k rows × 400 passes, 2 alternating rounds):
  base 1.764–1.816B rows/s → candidate 4.253–4.372B rows/s = **~2.4×**.
  sqlite 3.54 is 11.64B rows/s (plan table), so the gap narrows ~6.5× → ~2.7×.
- No regression in paired indexed-select (246–265k → 268–269k ops/s) or scan
  (63.4–64.3M → 66.1–68.6M rows/s).
- Family leaf sets (delete, pager, vacuum, integrity, journalmode) NEW=0; the
  one `vacuum-into-500` NEW was the documented load flake — a focused rerun
  produced IDENTICAL failure sets at base and candidate.
- Full coverage gate: NEW=0, STOCHASTIC=0, GONE=13, 67.9% vs literal 60%.
- `go build ./...`, `go vet ./...`, all `internal/...` + tools + frigodb native
  tests, SOLID, `staticcheck ./internal/pager/` green.

## Restart point

Perf unit continues in `portplan/PLAN_2026-11-30_INDEXED_INSERT.md`: the next
unlanded slice is Lever B, index-leaf split-window buffer diet (measure-first,
byte-identical A/B required). Remaining paired gaps after this unit: insert
~4.4×, indexed-update ~3×, group-by ~1.48×, indexed-select ~2×, count-star
~2.7×; scan ~1.13× and point-select already faster than sqlite. S66 leaf
density remains the accepted engine variance — do not resume density slice 3
without the full probe set and the two recorded draft fixes.

## Working notes

- A 16% CPU attribution for the hash probe was NOT a ceiling: removing it also
  simplified the whole `ReadPage` hit path. Profile shares rank levers; they
  do not bound the measured win — always run the target-window A/B.
- The flat directory's 8-bytes-per-ever-touched-page-number cost is acceptable
  for realistic databases; a hypothetical multi-terabyte sparse workload would
  need a chunked directory (same nil-slot semantics), not a map fallback.
- A/B binaries and op script live under `/tmp/pagedir-ab` (ephemeral); rebuild
  from this handoff if needed. Baseline worktree `/tmp/frigo-pagedir-base` at
  a900bb22b can be pruned after the commit.
