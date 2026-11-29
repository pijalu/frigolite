# Handover 2026-11-29 — index/scan perf unit, levers 1-3 landed

## State: MID-UNIT (levers 1-3 of 5 landed; levers 4-5 remain)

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
7. **Lever 2 LANDED (1cc36bcd0)**: count walk parses each page fresh into
   a stack-local `storage.BTreePage` (`storage.ParsePageInto` — the same
   parse the memo's miss path runs) instead of consulting `ParsedBTree`,
   whose hit path re-compared the header span (`bytes.Equal` = 31.8% of
   the phase's samples) + canary per page. Same validation/errors/order.
   Phase-isolated A/B: 1.486B → 1.825B rows/s = **1.23×** (median of 2
   alternating rounds); full coverage gate NEW=0 at 67.9%.

## Verification evidence (levers 1-2)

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

8. **Lever 3 LANDED (01feda78b)**: indexed-update probe parses memoized —
   `scanIndexCandidates` installs its comparator through the write path's
   `ikiOrder` stamp-guarded memo (was a full per-statement CREATE INDEX
   parse chain, ~19% of engine CPU); `planUpdateSeek`'s whole-DDL ToUpper
   WITHOUT ROWID gate is now the `wrBroad*` stamp-guarded slot; the dead
   `installIndexOrder` removed. Phase-isolated A/B 182.9k → 199.2k ops/s =
   **1.089×** (two dead-stable rounds); full coverage gate NEW=0 at 67.9%.

## Lever 4 re-scoped (2026-11-29, post-lever-3): indexed-select is diffuse

Re-profiled at levers 1-3 (`ONLYPHASE=indexed-select CPUPROFILE=... go run
. -index -reps 1 -rows 50000 -point-ops 500000` — do NOT set MEMPROFILE
here: rate-1 alloc tracking cost ~50x the phase itself, 31M tracked
allocations): 210k ops/s (levers 1-3 already helped this lane) and the
engine window has NO dominant site — execRealTableSelect 21.8% cum spread
thin over the descent/comparator (~4%), per-statement schema checks
(checkDBFileCtx/parseSchemaName), strings.ToUpper 4.4%, map iterations.
The old "selectIndexSeekPlanFor 22%" premise is stale. A memo slice has
poor ROI; a 3.2x -> parity push needs breadth (many small per-statement
costs) — re-rank after the single-site levers.

9. **Stream-group slice 1 LANDED (50bf0a68b)** — group-by expression key
   terms. The streaming grouped feed ALREADY existed (compileGroupedAggFeed,
   OP_AggStep/OP_AggFinal parity) but only for plain-column keys; the
   perfbench shape (GROUP BY an expression) fell to the generic pass.
   compileKeyTerms now compiles whitelisted expression terms evaluated per
   row via the shared EvalExpr against the scan's StructRow (threaded
   through feed.step). Oracle parity: 15 feed-path shapes byte-identical
   to sqlite3 3.54; native pin TestNativeGroupByExpressionKeyStream;
   phase-isolated group-by A/B **2.14x** (79 -> 170 ops/s, oracle 240);
   full coverage gate NEW=0 at 67.9%. Plan + record:
   portplan/PLAN_2026-11-30_STREAM_GROUPBY.md. The scale probe (b%7 over
   50k rows) caught a missing keyExprs assignment pre-commit — it is a
   required check for every key-term extension.

## Restart point: stream-group slice 2 — record-bytes stepping

Slice 1 still decodes each row (phase-1 decode) before stepping. If the
remaining gap (170 vs 240 ops/s) profiles as decode-dominated, the next
slice feeds the group key + aggregate arguments straight from record bytes
(stepDirect-style, the non-grouped typed lane's machinery, now that
compileTypedAggLane's feed.group refusal is the only blocker left).
Measure first: `ONLYPHASE=group-by CPUPROFILE=... go run . -reps 1
-scan-passes 800` and attribute the phase's remaining engine window.

## Then

- Lever 3 (indexed-update): extend the 11-26 index-def cache to
  `planUpdateSeek`/`indexColumnListText`/`parseIndexKey*`; kill the
  per-statement `strings.ToUpper` + `seekCandidateRowIDs` re-scan (58% of
  engine, `pp3/indexed-update.cpu.prof`).
- Lever 5 (group-by, insert): `evalAggregatesGroupBy` 62% of engine and
  `InsertCell` ~50% need deeper attribution before planning.
- Residual count-star headroom (6.4× vs sqlite after lever 2) needs a
  cursor-walk count (C's parent-stack shape, direct page refs instead of
  per-page map lookups) — bigger btree change, plan it as its own slice
  if pursued.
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
