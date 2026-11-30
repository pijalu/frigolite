# Handoff — FTS VACUUM reload (residue slice 1), 2026-11-30

## State

- Active goal: `minty.zebra` (residue slice the reviewed-fix backlog deferred).
- Slice 1 (`fts3b`) **complete**; slices 2+ (affinity2-600, rtree1-1100,
  dbpage) not started.
- Working tree: this slice's changes staged for one commit; verify command
  green (`go test ./... -count=1 && go test -run TestSOLID_ ./... -count=1`).

## The bug

`testgen/fts3b` is a transpiled `fts3b.test`: build an FTS3 table, insert
10,000 documents (~1400 chars, 109 distinct terms each), `VACUUM`, then
`MATCH`. The package could not finish inside a 150s tool window — the first
timeout dump landed in `Backup.stepAdvance` under `VACUUM`, which was the
symptom, not the site.

Measured with a scratch probe (`/tmp/f3probe`, throwaway module replacing
`github.com/pijalu/frigolite` to the work tree), timing each phase:

| docs | insert | MATCH | VACUUM (before) |
|------|--------|-------|-----------------|
| 250  | 18ms   | 1ms   | 1.43s |
| 500  | 24ms   | 1ms   | 4.39s |
| 1000 | 45ms   | 3ms   | 17.5s |
| 2000 | 92ms   | 9ms   | 71.3s |

Doubling the rows quadrupled VACUUM → O(n²). Extrapolated to the test's 10,000
docs: ~30 minutes.

## Root cause 1 — per-row full-content reload during the logical copy

`Backup.copyLocked` is a *logical* rebuild (drop objects, recreate from the
source schema, copy rows), unlike vacuum.c's `sqlite3BtreeCopyFile` page copy.
Copying an FTS3 vtab means copying its SHADOW tables (`%_content`,
`%_segdir`, `%_segments`) row by row through the destination engine. Every one
of those INSERTs is a DML statement writing an FTS shadow table, so
`Engine.execAfterWrite` ran `ReloadFTSIndex(owner)` → `ftsTable.Clear()` +
`loadFTSSegments` + `rebuildFTSFromContentMode(textOnly=true)`, i.e. a full
rescan of `%_content`, per row.

CPU profile at 1000 docs: `ReloadFTSIndex` cum 6.98s of a 17.3s VACUUM, all of
it under `rebuildFTSFromContentMode` → `scanContentDocsForRebuild` →
`RestoreDocRow`.

Fix (mirrors the existing `triggersSuppressed` pattern):

- `internal/exec/engine.go`: new `ftsReloadSuppressed` field.
- `internal/exec/engine_core_tail.go`: `SetFTSReloadSuppressed` /
  `FTSReloadSuppressed`; `execAfterWrite` skips the reload while set.
- `frigolite_backup.go`: `copyLocked` sets the flag for the whole copy (with a
  deferred restore next to the trigger suppression) and calls the new
  `reloadFTSAfterCopy()` after `copyStatTables` — one `ReloadFTSIndex` per
  destination FTS table, sorted by name.

Final state is identical (the last per-row reload and the single trailing
reload see the same persisted rows); the cost becomes O(docs) per table.

After fix 1: 500 docs 181ms, 2000 docs 1.75s, 10000 docs 37.3s.

## Root cause 2 — quadratic `addPosting` inside the reload

The remaining 37.3s was the single reload itself. Profile: `LoadSegmentsPerLanguage`
→ `mergeLanguageGroup` → `MergeFrom`/`LoadSegment` → `addPosting` **31.9s flat**.

`InvertedIndex.addPosting` deduped by scanning the term's entire posting list
for an exact `(docid, column, position)` triple. fts3b's 10k documents share
the same 109 terms, so each term's list grows to ~10k entries and every append
costs O(list) — quadratic twice over (once per segment load, once per merge).

Fix — use the order SQLite already guarantees:

- `postingCompare` orders by `(DocID, Column, Position)`, matching
  `sortPostings` and fts3_write.c's doclist order (delete markers carry
  `Column -1`, so they sort first for their docid).
- `addPosting` keeps every list ordered: O(1) append in the common ascending
  case, `sort.Search` + insert for an out-of-order posting, and the binary
  search doubles as the duplicate test (an equal triple is skipped). Document
  registration moved to `notePostingDoc` (shared with the merge path).
- `MergeFrom` walks each term's two ordered lists once (`mergePostings`)
  instead of re-adding posting by posting; exact-triple duplicates are skipped
  by the walk. An incoming list that is not ordered — never produced by the
  writers, but tolerated — falls back to the scanning path so dedupe stays
  exact.

After fixes 1+2 (same probe, same machine): 500 docs 181ms → **VACUUM 181ms**,
2000 docs **359ms**, 10000 docs **1.665s**. `testgen/fts3b` **3.48s** green.

## Verification

- `testgen/fts3b` 3.48s PASS (was >150s timeout).
- Whole FTS3/4 surface: every `testgen/fts3*`, `testgen/fts4*`,
  `testgen/e_fts3`, `testgen/fts_9fd058691` package green (two batches,
  74s + 276s). fts5 is untouched (its own package/index).
- New pins:
  - `internal/fts/reader_load_order_test.go` —
    `TestIndexPostingsStayOrdered` (order + exact-triple dedupe + doc
    registration) and `TestMergeFromDedupesExactPostings` (additive union).
    **Proven to fail at the pre-fix tree** (`posting[0] = {5 0 3}`, insertion
    order preserved, no dedupe).
  - `frigolite_vacuum_fts_reload_test.go` — `TestVacuumFTSIndexReloadOnce`:
    4000-doc FTS3 VACUUM under a 20s tripwire, plus post-VACUUM MATCH count,
    row count, stored text, and an FTS4 `content=` sibling (external content
    survives the one-shot reload). **Pre-fix: 37.5s → FAIL; post-fix: 1.4s**.
- `go test ./... -count=1` exit 0; `go test -run TestSOLID_ ./... -count=1`
  exit 0.
- 24-shard JSON gate (4 slices × 6 shards, name-set diff):
  `current=1002 baseline=1028 NEW=0 STOCHASTIC=0 GONE=26`.
- Quality gate on touched files: staticcheck OK; the two complexity findings
  (`execFlushAutocommit` 18/15, `normalizeCorruptionError` 13) are **identical
  at HEAD** — pre-existing, not introduced here.

## Notes for the next slice

- The probe technique is reusable: a throwaway module with
  `replace github.com/pijalu/frigolite => <worktree>` plus `runtime/pprof`
  finds the real hotspot in one run instead of guessing at the timeout stack.
- Remaining residue (all reproduced at base `260463990`):
  - `affinity2` — `affinity2_test.go:360 result mismatch` (affinity2-600:
    function result affinity in comparison probing).
  - `rtree1` — `rtree1_test.go:1100 result mismatch` (rtree1-1100).
  - `dbpage` — `dbpage_test.go:239` expects "database disk image is malformed",
    got nil.
- Keep the harness gate honest: diff failure NAME SETS against
  `tools/harness_baseline_leaves.txt`; `resetdb-300` is a known flake (GONE
  wobbles 25/26).
