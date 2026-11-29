# Handover 2026-11-29 — index/scan perf unit opened, freelist lever landed

## State: MID-UNIT (lever 1 of 5 landed; levers 2–5 remain)

Plan: **[portplan/PLAN_2026-11-29_INDEX_PERF.md](portplan/PLAN_2026-11-29_INDEX_PERF.md)**
— the fresh paired measurements, per-phase profile evidence, and the ranked
lever list. Everything below references it.

## What this session did

1. **Coverage unit verified closed** — re-ran the full coverage gate at the
   new HEAD: 67.9% vs literal 60%, `harness leaves: NEW=0 STOCHASTIC=0
   GONE=13`, EXIT=0.
2. **Fixed the last CI lint blocker** of the unpushed campaign: the SA4006
   dead store in `fts3ExprBalanceBranch` (the extraction moved it; the
   stale lessons note calling it pre-existing at line 662 is corrected).
   `staticcheck ./...` is green at HEAD. Commit f5d44f592.
3. **Quality-debt truth refreshed** in TODO.md: strict gate residue is 128
   gocognit>15 / 85 gocyclo>12 / 18 files>1000 lines; the CI ratchet is
   closed (empty baseline at gocyclo 15 / gocognit 30). Commit 18b7fafe2.
4. **Fresh paired measurements** (perfbench vs sqlite 3.54, median of 3):
   insert 4.9×, indexed-delete 4.0×, indexed-update 3.3×, indexed-select
   3.2×, group-by 3.2×, point-delete 2.6×, scan 2.2×, point-update 1.9×,
   point-select 1.4×, count-star 10.6×, file-insert 1.8× FASTER.
5. **Phase-isolated per-phase CPU profiles** (the method now lives in the
   committed harness: `ONLYPHASE`/`CPUPROFILE`/`MEMPROFILE` env vars,
   commit dc3e21578). Root causes in the plan §Profile evidence. Headline:
   **31.6% of a real indexed-delete phase is freelist-set rebuilds**
   (deleteInteriorIndexEntry → freeEmptySubtree → IsPageOnFreelist →
   buildFreelistSetLocked, quadratic in the freelist length).
6. **Lever 1 LANDED (cda8c13a0)**: incremental freelist membership set.
   Chain mutators apply exact deltas (FreePage adds; each pop removes);
   header restores (ROLLBACK journal, snapshot, statement rollback,
   deserialize, external change, SetHeader, page-1 reload) invalidate;
   truncation + ZeroFreelistChain keep full invalidation;
   `writeFreelistTrunkLocked` documents the caller-owns-the-delta contract.
   Unit pins: `TestFreelistSetTracksMutations`,
   `TestFreelistSetSnapshotRestoreInvalidates`,
   `TestFreelistSetZeroChainInvalidates`.

## Verification evidence (lever 1)

- Byte-identical A/B: deterministic 5000-row seed + 30k mixed ops over
  int/text/DESC-real indexes + an auto_vacuum table with t4 drain/refill
  churn → `cmp` of the two databases: **BYTE_IDENTICAL**.
- Family failure-name diff vs a HEAD-worktree baseline (delete, vacuum,
  pager, integrity, journalmode): the only diff is
  `vacuum-into/vacuum-into-500`, which fails in isolated runs at BOTH
  trees (the documented load flake) — effectively NEW=0.
- Phase-isolated indexed-delete A/B (500k real deletes): 81.3k → 148.8k
  ops/s = **1.83×**.
- Full perfbench A/B (2 alternating rounds): no regression (worst
  point-select 0.971, GC-noise straddle); point-delete 1.060×,
  point-update 1.077×, count-star 1.057×.
- `go build ./...`, vet, staticcheck (internal/pager), package tests
  (pager/btree/storage), SOLID all green.

## Restart point: lever 2 — count-star's per-page visit cost

`BTree.CountEntries` (the sqlite3BtreeCount port) is 83% of count-star,
but each page costs ~380ns (ReadPage mutex+map → ParsedBTree memo hit with
bytes.Equal over the header span + the parsedMatchesSnapshot canary
re-derive → per-child CellPointer) vs SQLite's ~36ns cached-MemPage walk.
The 10.6× count-star gap is this per-page cost, not the algorithm. Options
(rank: measure first): keep a cursor across pages like C's
sqlite3BtreeCount; or a cheaper memo-hit path for header-only reads.
Before editing: re-profile with the committed harness
(`ONLYPHASE=count-star CPUPROFILE=... MEMPROFILE=... go run . -index
-scan-passes 100000 -reps 1`) and pin the per-page breakdown.

## Then

- Lever 3 (indexed-update): extend the 11-26 index-def cache to
  `planUpdateSeek`/`indexColumnListText`/`parseIndexKey*`; kill the
  per-statement `strings.ToUpper` + `seekCandidateRowIDs` re-scan (58% of
  engine, `pp3/indexed-update.cpu.prof`).
- Lever 4 (indexed-select): memoize the remaining `selectIndexSeekPlanFor`
  work (22% of engine; allocation-lean already at 62 allocs/stmt).
- Lever 5 (group-by, insert): `evalAggregatesGroupBy` 62% of engine and
  `InsertCell` ~50% need deeper attribution before planning.

## Working notes

- perfbench's full-run indexed-delete is mostly NO-OPS (rows already
  deleted by point-delete — the README's own caveat): any delete-lever A/B
  must use `ONLYPHASE=indexed-delete` with `-point-ops` ≥ rows (real
  deletes), or it will understate the effect ~40×.
- Local `main` is now ~124 commits ahead of origin (the coverage gate +
  complexity campaign + this unit). The next push re-runs CI/CD Fast +
  Long against all of it; staticcheck is verified green.
- The byte-identical A/B program lives in /tmp/byteab (ephemeral); the
  method is recorded in R14 §8 and the plan. Rebuild from the handoff
  recipe if needed: two modules with `replace` → base/candidate trees,
  same `main.go`, `cmp` the outputs.
