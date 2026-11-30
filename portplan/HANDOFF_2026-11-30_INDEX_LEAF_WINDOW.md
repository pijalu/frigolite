# Handover 2026-11-30 — index-leaf split-window buffer diet LANDED

## State: COMPLETE

Plan: **[portplan/PLAN_2026-11-30_INDEXED_INSERT.md](portplan/PLAN_2026-11-30_INDEXED_INSERT.md)**
— attribution, pre-edit checklist, verification record, residual decision.

## What landed

- `indexLeafWindow` now comes from a package `sync.Pool`; `gatherIndexLeafWindow`
  parses gathered leaves first and sizes `all`/`sizes` from the exact
  `sum(CellCount) + boundaries + pending cell` bound. `coff`/`cntOld`/`used`/
  `cntNew`/`staging`/`oldPay`/`oldDiv` are reused across splits.
- `release` returns every staging object, clears pointer-bearing backing
  slots and the divider map, drops page/cell/parent-plan references, then puts
  the window back. Gather/plan/commit ownership is unchanged.
- Split policy, sort, size rebuild, pack inputs, cut keys, parent plan,
  cascade, and page writes are unchanged: this is a buffer-only slice.
- New pins: `TestIndexLeafWindowPoolReset`,
  `TestIndexLeafWindowPooledSplitChurn`.

## Evidence

- Byte-identical file A/B vs HEAD `36ae60633` (5000-row table + 5000-row
  WITHOUT ROWID table, int/text/DESC indexes, 8000 mixed writes, ranged
  delete, `integrity_check=ok`): `cmp` exit 0.
- Phase-isolated `ONLYPHASE=insert -index`, 100k rows, alternating reps:
  base median 221,372 ops/s → candidate median 235,965 ops/s = **1.07×**.
- Paired lanes: indexed-select 1.01×, indexed-update 1.05×, indexed-delete
  1.02×, scan 1.02×; group-by/point lanes at noise; long count-star straddles
  1.0 (no read-path mechanism in this slice).
- Family failure-name sets: NEW=0 except the documented `vacuum-into-500`
  load flake; focused base/candidate reruns produced identical sets.
- Full coverage gate: NEW=0, STOCHASTIC=0, GONE=13, 67.9% vs literal 60%.
- `go build ./...`, `go vet ./...`, gofmt, staticcheck, SOLID, btree package,
  and root perf-journal pins green.

## Decision

Insert gap remains ~3.86× vs the recorded sqlite3 3.54 with-index pace
(912k ops/s). Lever A slice 3 is NOT resumed: two earlier attempts were
reverted for downstream cut-key perturbation and unresolved unsorted-leaf
corruption. S66 index density stays accepted engine variance; its full probe
set and cross-engine file compatibility pin remain authoritative.

## Restart point

No mid-unit work. Remaining paired gaps after this unit: insert ~3.8×,
indexed-update ~3×, indexed-select ~2×, count-star ~2.7×, group-by ~1.48×;
scan ~1.13×; point-select already faster than sqlite. Do not resume Lever A
without the two recorded draft fixes, AV duplicate check, and
`integrity_check` per run.

## Working notes

- A leaf-only index walk undercounts entries: interior index cells are real
  entries, not mere copies. Use the existing `entryPayloads` full walk for
  index-entry set checks.
- Pooled pointer slices must be cleared across their whole backing capacity,
  not just the live length, or the parked window retains stale pages/cells.
- A/B artifacts: `/tmp/leafwin-ab` (ephemeral). Baseline worktree:
  `/tmp/frigo-leafwin-base` at HEAD `36ae60633` (disposable after commit).
