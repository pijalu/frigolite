# Plan 2026-11-30 — streaming group-by: expression key terms

Consumes the index/scan perf unit's lever 5a restart recipe
(HANDOFF_2026-11-29_INDEX_PERF.md). Measure-first; behavior-preserving;
general mechanisms only (plan/GUIDELINES.md §1j).

## Measurement (2026-11-29/30)

- perfbench group-by shape `SELECT b%7, count(*) FROM t GROUP BY 1`:
  86 ops/s vs sqlite 240 (3.2×). Phase profile (`ONLYPHASE=group-by
  CPUPROFILE=... go run . -reps 1 -scan-passes 800`): ~86% of the window
  is GC/memory-manager coordination (madvise 29%, kevent 25%) — allocation
  churn, not compute; the engine is ~10% of samples.
- Root cause chain: `SELECT b%7 ... GROUP BY 1` → `resolveGroupByOrdinals`
  maps the ordinal to the output expression `b%7` →
  `compileGroupedAggFeed`'s `compileKeyTerms` requires EVERY term to be a
  plain unqualified column ref (`groupByFastRef`) → the shape falls back to
  the generic path (`evalAggregatesGroupBy`), which clones a row map per
  input row, partitions ALL rows under string keys (retained to phase end —
  O(rows) memory), and re-walks each group's rows per output aggregate.

## Seam analysis (the machinery exists; the key-term shape is the gap)

- The streaming grouped feed ALREADY EXISTS and is wired
  (`select_feed_compile.go:33` → `compileGroupedAggFeed`,
  select_agg_groupfeed.go): OP_AggStep/OP_AggFinal parity — per-group
  accumulator state, first-row key values, collated-key merge
  (`resolveGroupKeyMiss`), typed integral buckets, `finishGroupedAggFeed`
  output assembly. It is only reached for PLAIN-COLUMN keys.
- Feed step sites: `rowid_range.go:818` (covered-range scan) and
  `rowid_seek.go:64` (seek path) — both pass `srow.Values` (positional
  decode) + rowID, and explicitly skip row-map materialization in feed
  mode ("The feed reads only phase-1-decoded columns; no refill, no output
  rows or row maps").
- Generic key computation (`computeGroupByKeyValues`,
  select_agg_walk.go:432): per term — plain-ref fast path reads the row
  value; otherwise `e.ctx.EvalExpr(expr, row)` against the Row map;
  `fillGroupKeyTerm` derives the collation tag from the evaluated value's
  CollatedValue wrapper and serializes via `collationGroupKey`.
- Output assembly (`buildGroupByAggRow` semantics): group-term columns
  reuse the key value; `SELECT *`/bare columns read `groupRows[0]` (the
  feed keeps the first row's KEY VALUES only — bare non-term columns are
  rejected by `compileOutputs`); min/max bare-column reordering
  (`reorderRowsForMinMaxSource`) requires rows the feed does not keep —
  statements with those stay generic (existing guard).

## Slice 1 — expression key terms (this unit's implementation)

Extend `compileKeyTerms` to accept non-ref terms as compiled EXPRESSION
keys; the partition evaluates them per row. Everything else (outputs,
finish, ordering, merge) is unchanged feed code.

Design:

1. `groupFeedPartition` gains `keyExprs []sql.Expr` (nil slot = expression
   term) and, when any expression term exists, `keyRowNames []string` +
   `keyRowDefs []sql.ColumnDef` — the synthetic row's name→positional map.
2. Compile guard for an expression term (each false branch names its
   hazard):
   - no aggregate Call nodes (parser rejects already — defensive),
   - no subquery/parameter nodes (outer-row/subquery resolution needs the
     group-phase context the scan lacks),
   - every referenced column resolves to a PLAIN STORED column of this
     table (generated columns, ADD-COLUMN defaults past the record width
     and rowid-alias defaults keep the generic path — the synthetic row's
     values must be exactly the phase-1 decode),
   - otherwise the term compiles to an expr term.
3. Step time (`group.step`): slot terms read `values[slot]` as today;
   expression terms evaluate `p.e.ctx.EvalExpr(expr, synthRow)` where
   `synthRow` is a name→value Row built ONCE PER ROW from `keyRowNames` +
   the positional values (only when expression terms exist — plain-column
   statements keep today's zero-map path). The evaluated value goes through
   the SAME `fillGroupKeyTerm` the generic path uses (collation tag from
   the CollatedValue wrapper, identical serialization), and eval errors
   patch the term exactly like `computeGroupByKeyValues`'s error branch
   ("\x00" key, nil value).
4. Outputs/finish/order/merge: unchanged — `compileOutputs`' term
   projection matches expression terms the same way (the first-seen key
   value), `finishGroupedAggFeed` emits per-group rows.

Behavior contract: key equality, collated merge, storage-class tags, group
ordering, and every aggregate's Step/Final are the EXISTING feed code; the
expression value is produced by the same EvalExpr the generic path runs,
against a row whose stored-column values are the same phase-1 decode.

## Verification

1. Native pins BEFORE the engine change (`frigolite_groupby_stream_test.go`
   or adjacent): expression-key GROUP BY shapes — arithmetic keys (b%7),
   expression + plain mixed multi-term keys, NULL-producing key terms
   (error-branch patch), COLLATE-tagged expression keys, expression keys
   over INTEGER PRIMARY KEY alias, empty-table and single-group edges,
   HAVING/DISTINCT/ORDER BY/window shapes still served by the generic path
   (unchanged results), oracle-checked against /usr/bin/sqlite3 3.54.
2. ONLYPHASE=group-by phase-isolated A/B vs the pre-slice worktree.
3. Full coverage gate (whole-harness leaf diff NEW=0 — the grouped-feed
   families and every GROUP BY-bearing family exercise the change).
4. go build/vet/staticcheck ./internal/execquery/, package tests, SOLID.

## Slice 1 verification record (2026-11-30)

- Oracle parity: 15 order-free (feed-path) shapes byte-identical to
  /usr/bin/sqlite3 3.54 on the 40-row fixture, including arithmetic/
  concat/abs/nullif keys, two-term mixed keys, MIN/MAX + TOTAL/AVG/COUNT
  breadth, WHERE-filtered, and a text-column key. First attempt caught a
  real bug before any commit: `compileExprKeyTerm` never assigned
  `p.keyExprs[i]`, so the term fell back to slot 0 (the rowid alias) and
  every row filed a new group — 50k groups instead of 7 at scale; the
  scale probe (`b%7` over 50k rows) is now a required check.
- Native pin `TestNativeGroupByExpressionKeyStream`: the 15 oracle-exact
  fixtures + empty-table and single-group edges, green.
- Phase-isolated ONLYPHASE=group-by A/B (base d895a072c worktree, 2
  alternating rounds): 79/79 → 169/170 ops/s = **2.14×** (oracle 240).
- Full coverage gate: NEW=0 leaves at 67.9% (the one first-run NEW,
  vacuum6/vacuum6-4.0, is the documented load flake: no GROUP BY in the
  case, passes 3/3 isolated at HEAD, absent from the re-run).
- execquery package tests, go vet, staticcheck, SOLID green.

## Full paired re-measurement (2026-11-30, post slice 1, median-of-3 full runs)

| Phase | frigolite | sqlite 3.54 | gap |
|---|---:|---:|---:|
| group-by | 170 ops/s | 252 | **1.48×** (was 3.2×) |
| count-star | 1.70B rows/s | 11.81B | 6.95× (was 10.6×) |
| indexed-update | 159,431 | 489,846 | 3.07× |
| indexed-select | 164,716 | 632,411 | 3.84× (noisy straddle) |
| indexed-delete | 160,867 | 636,723 | 3.96× (full-run shape is mostly no-ops) |
| insert | 184,840 | 912,388 | 4.94× — biggest remaining single-site lane |
| point-delete | 146,404 | 536,792 | 3.67× |
| point-update | 204,604 | 548,697 | 2.68× |
| scan | 33.96M rows/s | 73.08M | 2.15× |
| point-select | 451,424 | 716,525 | 1.59× |
| file-insert | 10,264 | 5,078 | frigolite 2.0× faster |

## Next unit opening (2026-11-30): insert 4.94× = index maintenance

The insert gap is the SECONDARY-INDEX write path, not the table b-tree:
`ONLYPHASE=insert -rows 50000` WITHOUT `-index` runs 543k ops/s (near the
oracle's 912k with-index pace), while the canonical paired run (with
`CREATE INDEX i1`) measures 184k vs 912k = 4.94×. This reproduces R14 §1's
attribution (index maint = 2.4µs + 185 allocs of a 3.35µs insert). The
unit's profile target: the indexed-insert path's per-row index-cell work —
the S33 [indexed cols..., PK tail] payload build, `RecordPayloadCompare`
seek, and the write-side decode (R14 §6.1's decode-free comparator
prototype validated byte-identical +25-31% inserts). Profile with
`ONLYPHASE=insert CPUPROFILE=... go run . -index -reps 1 -rows 50000`.

First profile (100k rows): `BTree.InsertCell` 16.7% cum, and 70% OF THAT
is `balanceIndexLeafSplit` (the index leaf-split/balance machinery, S66
era) — not the comparator (compareKey 3.3%). Next drill-down: pprof
`-list 'balanceIndexLeafSplit'` on the same profile to attribute page
reads vs cell copies vs the window gather; compare against SQLite's
balance_nonroot cost shape. GC/alloc machinery fills the rest of the
window (growslice/spanSet — the per-row index-cell builds allocate).

## Scan lever landed (2026-11-30): per-row offset capture gating

The scan-lane profile (agent-run) showed the scan triple-decodes: the
batch callback called `LeafBatch.PayloadOffset(i)` (re-decoding the two
cell varints `Cell` just decoded, 12% of samples), `SetScanRowOffsets`
wrote 5 fields per row (2.4%), and the record header parsed all serial
types for a single-slot lane. Landed the GATE form of the lever (the
offset-derivation variant regressed func6's offrec validation in family
mode and was reverted): `statementUsesOffsetFunc` (select_offset_gate.go)
walks the statement's evaluated expressions for a sqlite_offset() call;
`scanState.offsetsNeeded` skips both per-row costs when the statement has
no reader for the captured offsets (they answer NULL either way).
Subqueries count as uses without descending.

Phase-isolated scan A/B: 35.7-36.0M -> 46.1M rows/s = **1.29×** (gap
2.15× -> 1.83×). Full coverage gate NEW=0 at 67.9%.

**Verification lesson (recorded in lessons_learned.md)**: the func6
"regressions" during this slice were a FAMILY-MODE artifact —
`FRIGOLITE_TEST=func6` failures reproduce at pristine HEAD and at every
recent commit (the gate's full-suite shard mode passes func6 NEW=0 at the
same trees). The debug chain (offset-derivation fix -> start/end mixup ->
pool bisect -> double-release guard) chased a harness-filter artifact
until the pristine-HEAD check exposed it. A family-mode-only failure
MUST be reproduced in full-suite/gate mode before any engine change.

## Slice 2 (re-measured 2026-11-30: modest ceiling, queued)

Post-slice-1 profile (`ONLYPHASE=group-by CPUPROFILE=...`, 800 passes):
the engine window is thin — decodeRowDirect 13.4% cum, serializedKey 7.0%,
map lookups ~5%, stepGroup 1.5%; kevent/madvise still dominate the sampled
window (background GC presence). Record-bytes stepping would attack ~20%
of the window → ceiling ~1.25x on the 171-vs-240 residual. Queued behind
single-site levers (insert's InsertCell ~50% of engine); re-rank after
those land.
