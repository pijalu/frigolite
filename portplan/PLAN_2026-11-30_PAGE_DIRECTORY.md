# Plan 2026-11-30 — pager page directory (count-star page-access floor)

## Context / resume state

A partial, UNCOMPILABLE worktree refactor is present: `Pager.pages map[uint32]*Page`
was replaced by `Pager.pageDir []*Page` in 13 `internal/pager` files, but
`pagersnapshot.go:114` has a syntax error (`p.pageDir = nil)`), 17 direct
`p.pages` sites remain, the `pageDirByIndex()` helper it calls was never
defined, and two tests still read `p.pages` directly. No plan document exists
for that edit. This plan completes it as ONE behavior-preserving slice, or
reverts it wholesale if the gates below fail — no incremental salvage after a
failed gate.

## Why

`PLAN_2026-11-30_INDEXED_INSERT.md` §"Count-star cursor walk: ATTEMPTED AND
REVERTED" established that the residual count-star gap (~7x) is the per-page
`ReadPage` + parse floor, not the cursor state machine; the cursor-walk recipe
was measured 15.7x SLOWER and reverted. The count walk's own profile attributed
~16% of per-page cost to the `map[uint32]*Page` hash probe and the rest to the
mutex + parse. C keeps a directly addressable `MemPage` per page number
(pager.c's pcache lookup returns a page pointer); a slice indexed by `pgno-1`
is the equivalent O(1) hit path and removes the hash probe without altering
what a cached page is or when it is evicted.

This is a cache-INDEX change only: page objects, dirty/audit/stmt-journal
state, load/eviction timing, WAL/snapshot semantics and on-disk bytes are
unchanged. It is NOT another count-walk algorithm change.

## Design

- `Pager.pageDir []*Page`: slot `pgno-1` is the cached page, nil = not cached.
  No trailing-nil trimming: a directory keeps its high-water length so that
  bulk-eviction loops can clear entries without reslicing underneath a
  `range`. Pointer cost is 8 bytes per ever-touched page number; page DATA
  stays owned by the non-nil entries only.
- `cachedPage(pgno) *Page` — bounds + zero guard, returns the slot (nil on a
  miss). Replaces `p.pages[pgno]` everywhere, including `ok` forms: no code
  stores a nil `*Page` in the map, so nil is the exact miss signal.
- `setCachedPage(pgno, pg)` — grows the slice with nil slots, installs the
  page. Replaces every map assignment.
- `clearCachedPage(pgno)` — sets the slot to nil (new helper; replaces every
  `delete(p.pages, pgno)`). No trim (see above).
- Bulk eviction loops iterate the slice directly:
  `for i, pg := range p.pageDir { pgno := uint32(i+1); ... }`; a nil entry is
  skipped. This replaces the draft's undefined `pageDirByIndex()` helper and
  the vestigial `_ = pg` lines.
- `Pages()` keeps its legacy `map[uint32]*Page` view via `pageDirAsMap()`
  (root pin tests only; no engine caller). It materializes a fresh map per
  call, so callers must not mutate it — same effective contract as before for
  read-only use.
- `PagerState.pages` (the snapshot map) stays a map; snapshots are rare and
  sparse, and changing it is outside this slice.

## Files and exact edits

Already converted by the draft, re-check only: `external.go`, `freelist.go`,
`journal.go` (hot-journal playback), `journal_audit.go`, `pager.go` (field,
helpers, `Pages`, BumpSchemaCookie), `pagercommit.go` (flush/truncate/grow),
`pagerconfig.go`, `pagerpage.go` (allocate/ReadPage/readPageLocked/cache
invalidate/WritePage), `pagersnapshot.go` (Restore), `pagerstmt.go`
(RollbackStatement/copyPageBytes), `pagerwal.go`, `serialize.go`, `wal.go`
(backfill).

Still to convert (all direct `p.pages` sites):

1. `pager.go`: add `clearCachedPage`; delete the draft's undefined
   `pageDirByIndex()` calls by rewriting the loops below.
2. `pagersnapshot.go`: fix line 114 syntax; `Snapshot` capacity from
   `len(p.pageDir)`, iteration over the directory; `Restore` eviction loop
   over the directory with `clearCachedPage`.
3. `pagerstmt.go`: `RollbackStatement` eviction loop (clearCachedPage);
   `replayStmtEntriesLocked` assignment/eviction cases.
4. `pagercommit.go`: `journalTruncateTailLocked` eviction loop;
   `restoreJournalTruncationLocked`-adjacent trunk lookup (`pages[trunk]`).
5. `journal.go`: `restoreJournalTruncationLocked` eviction loop.
6. `pagerpage.go`: `readPageLocked` hit check; `InvalidateCache`-adjacent
   `delete(p.pages, 1)` site (keep its exact condition).
7. `wal.go`: the two remaining `p.pages[n]` reads.
8. `pagerconfig.go`: the remaining `p.pages[1]` read.
9. Tests: `internal/pager/pager_test.go:137` (nil-aware cachedPage) and
   `internal/pager/pagerstmt_test.go:424-429` (compare snapshots via map
   built from the directory, or iterate both directories). Do NOT change what
   either test asserts.

## Ordered steps

1. Finish the mechanical conversion above; `gofmt` the 13 touched files.
2. `go build ./...` + `go vet ./...` — the current tree fails at
   `pagersnapshot.go:114`; green required before any measurement.
3. Native gates: `go test ./internal/pager/ -count=1`,
   `go test ./internal/btree/ ./internal/storage/ -count=1`, root pin tests
   `go test -run 'TestPerfStmtJournalPage' . -count=1`, SOLID
   (`go test -run TestSOLID_ ./...`), `staticcheck ./internal/pager/`.
4. Behavior A/B: byte-identical file proof vs HEAD using the R14 §8 two-module
   recipe (deterministic 5000-row seed + 30k mixed ops over int/text/DESC
   indexes + auto_vacuum churn; `cmp` exit 0).
5. Phase-isolated perf A/B vs a HEAD worktree: count-star with
   `ONLYPHASE=count-star` (perfbench driver), 2 alternating rounds, median;
   record the actual ratio honestly, including a straddle. Also run
   `ONLYPHASE=indexed-select` and `ONLYPHASE=scan` to catch a regression in
   the other ReadPage-heavy lanes. No change is kept solely on the profile
   attribution if the measured A/B straddles noise.
6. Family leaf-name diffs vs HEAD for `delete`, `pager`, `vacuum`,
   `integrity`, `journalmode`; then the full coverage gate (67.9% vs literal
   60%, harness leaves NEW=0). Compare failure NAME SETS, never counts.
7. Commit only if every gate is green; record the measurement and risk notes
   in `portplan/PLAN_2026-11-30_INDEXED_INSERT.md` and a handover, and update
   `TODO.md`. If a gate fails, `git restore` the whole slice (the worktree
   baseline is HEAD a900bb22b) and document the failed hypothesis instead.

## Risks / mitigations

- **Nil vs absent**: a stored nil `*Page` would change hit semantics. Audit
  shows all assignments store non-nil pages; grep is part of step 1.
- **High sparse page numbers**: the slice grows to the largest touched pgno.
  Page numbers are bounded by the database file size / page size, and every
  touched page already owns a full page buffer; 8 bytes/slot is dominated by
  the page data it indexes. An absurdly large sparse header with no data
  cannot install a cached page (readPageLocked rejects pageNum > numPages
  only after the file read; setCachedPage follows a successful load).
- **Iteration order**: map order was unspecified; slice order is ascending.
  No eviction or flush path depends on the old random order (flush uses
  `flushOrderLocked`); ascending is deterministic and safe.
- **Legacy `Pages()` view**: freshly materialized map per call; root pin
  tests use it read-only. If any future caller mutates the returned map it
  loses the write — documented in the GoDoc comment.
- **Partial refactor**: compile and gate failures are not grounds for
  piecemeal fix-ups; the slice reverts as one unit.

## Verification record (2026-11-30)

- Build/vet/gofmt green; `internal/pager`, `internal/btree`,
  `internal/storage`, root `TestPerfStmtJournalPage*`, all `internal/...`,
  `tools/...`, `frigodb`, SOLID and `staticcheck ./internal/pager/` green.
- Byte-identical A/B: 5000-row `t` (two indexes, one DESC) + 5000-row WITHOUT
  ROWID `u`, 8000 mixed updates/deletes/inserts, a ranged delete, then
  `integrity_check`; base HEAD a900bb22b vs candidate files: `cmp` exit 0.
- Phase-isolated count-star A/B (`ONLYPHASE=count-star`, 200k rows, 400 scan
  passes, 2 alternating rounds): base 1.764–1.816B rows/s vs candidate
  4.253–4.372B rows/s = **~2.4×**. The 16% hash-probe attribution UNDERSTATED
  the win — the entire `ReadPage` hit path got cheaper, not just the map hash.
  The gap vs sqlite 3.54 (11.64B) falls from ~6.5× to ~2.7×.
- Other ReadPage-heavy lanes (alternating pairs): indexed-select base
  246–265k ops/s vs cand 268–269k; scan base 63.4–64.3M rows/s vs cand
  66.1–68.6M — no regression.
- Family leaf-name sets vs a HEAD worktree (delete, pager, vacuum, integrity,
  journalmode): NEW=0 except `vacuum-into-500` in one run; a focused
  `vacuum-into` rerun produced byte-identical failure-name SETS at base and
  candidate (the documented load flake).
- Full coverage gate: NEW=0 STOCHASTIC=0 GONE=13, 67.9% vs literal 60%.
- Residual risk: the flat directory allocates 8 bytes per ever-touched page
  number (no trailing trim). This is dominated by the page buffer for any
  realistic database; a multi-terabyte sparse database that touches only its
  last page would retain a large pointer slice. Mitigation if that workload
  ever matters: a chunked directory, with the same nil-slot semantics.
