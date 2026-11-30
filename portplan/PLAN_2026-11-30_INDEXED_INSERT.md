# Plan 2026-11-30 — indexed-insert cost (buffer diet first, density parked)

Consumes the insert 4.94× gap (the biggest remaining single-site lane,
PLAN_2026-11-30_STREAM_GROUPBY.md's paired table). Measure-first;
behavior-preserving; general mechanisms only.

## Attribution (2026-11-30 profiles)

- The gap is the SECONDARY-INDEX write path: `ONLYPHASE=insert -rows 50000`
  WITHOUT `-index` runs 543k ops/s (near the oracle's 912k with-index
  pace); with `CREATE INDEX i1` it is 179-185k vs 912k = 4.94×.
- CPU (100k rows, phase-isolated): `BTree.InsertCell` 16.7% cum, and 70%
  of that is `balanceIndexLeafSplit` → `planIndexLeafSplit` →
  `gatherPreparedIndexLeafWindow` → `gatherIndexLeafWindow` (the S66-era
  split/balance window machinery). `compareKey` only 3.3% — the comparator
  is NOT the hot site (R14 §6.1's decode-free comparator, validated but
  never landed, targets a now-minor site).
- Allocations: `growslice` callers are `gatherIndexLeafWindow` (67%) and
  `readCellsForSplit` (33%); the window allocates per split —
  `coff/cntOld/used` slices, `staging` appends, `w.all`/`w.sizes` appends
  per cell, one `storage.ParsePage` per gathered page. The rest of the
  phase window is GC machinery (spanSet.push, mallocgc).

Baseline allocation profile (2026-11-30, 100k-row phase-isolated insert,
`MEMPROFILE=1`): `gatherIndexLeafWindow` is 212.47MB flat / 260.62MB cum of
592.28MB total alloc_space. Line attribution inside it: `w.all` append
185.14MB, `w.sizes` append 23.21MB, the `indexLeafWindow` struct 2MB, and
`w.staging` append 140kB. `storage.DecodeCell` is the next independent site
(148MB) and belongs to divider decode, not this buffer diet.

## Lever B — split-window buffer diet (this unit)

Extend the existing `acquireSplitStaging` pooling pattern to the whole
`indexLeafWindow`: pool the window struct itself, pre-size `all`/`sizes`/
`coff`/`cntOld`/`used`/`staging` from `len(g.pages)` and the gathered
cells' known bounds, and reuse across splits. Buffer-only change: every
split decision (sort, pack, cut keys, page writes) is unchanged, so the
b-tree layout must stay byte-identical.

### Pre-edit implementation checklist (2026-11-30)

Scope: `internal/btree/btree_index_balance_leaf.go` only for engine code.
No change to `packIndexBalance`, `newIndexBalanceParentPlan`, the cascade,
`readCellsForSplit`, or page-write order. Focused pool-hygiene pins, if any,
belong in the existing btree test package.

1. Parse the gathered leaf pages into small local arrays before acquiring a
   window; keep the current page order and bail order. A parse or page-type
   bail happens before window ownership exists.
2. Acquire `indexLeafWindow` from a package-level `sync.Pool`. Reset every
   pointer field, truncate int slices to `len(g.pages)`, pre-size `all` and
   `sizes` to `sum(lpPage.CellCount) + len(g.boundaries) + 1`, pre-size
   `staging` to `len(g.pages)`, and reuse the `oldDiv` map and `oldPay` buffer.
3. Keep the existing cell reads, divider decode, append order, sort, size
   rebuild, `cntOld`/`used`, pack inputs, parent probe, cascade, and page
   writes byte-for-byte identical. This slice changes buffers, not policy.
4. `release` returns every staging object, clears pointer-bearing slice
   backing arrays and the `oldDiv` map before `Put`, and drops page/cell/
   parent-plan references. Ownership stays: gather bail releases, plan bail
   releases, `balanceIndexLeafSplit` defers release once after commit.
5. Rollback: keep the pre-edit diff under `/tmp`; if any byte A/B, family
   diff, coverage gate, or integrity check fails, restore the pre-edit
   allocation path as one unit. No partial salvage.

Verification: byte-identical file A/B over int/text/DESC indexes and mixed
writes; phase-isolated `ONLYPHASE=insert -index` A/B with alternating rounds;
family failure-name diffs for insert/dml/index/vacuum/integrity; full coverage
gate; btree, pager, build, vet, staticcheck, and SOLID checks.

Verification:
1. Byte-identical A/B (the R14 §8 method): identical op script over
   int/text/DESC indexes → `cmp` the files — strongest proof the pack
   decisions did not move.
2. Phase-isolated `ONLYPHASE=insert -index` A/B vs a pre-slice worktree.
3. Family failure-name diff (insert, dml, vacuum, index families) +
   full coverage gate.
4. btree package tests (the S66-era probes: densprobe, integrity per run).

Expected: ~5-10% on indexed inserts (the GC share of the window); a
modest lever — this is the LOW-RISK slice before anything structural.

### Lever B LANDED — verification record (2026-11-30)

- Landed: pooled `indexLeafWindow` with exact-capacity `all`/`sizes` from
  gathered cell counts plus boundary/pending cells; reused `coff`/`cntOld`/
  `used`/`cntNew`/`staging`/`oldPay`/`oldDiv`; full pointer-slot clearing before
  `sync.Pool.Put`. Split policy, pack inputs, cut keys, page writes, staging
  decode, and cascade behavior are unchanged.
- Byte identity: 5000-row `t` + 5000-row WITHOUT ROWID `u`, int/text/DESC
  indexes, 8000 mixed writes, ranged delete, `integrity_check=ok` on both
  sides; `cmp` exit 0 between base and candidate files.
- Phase-isolated `ONLYPHASE=insert -index`, 100k rows, alternating reps:
  base 214,393 / 221,372 / 222,141 ops/s (median 221,372) → candidate
  220,194 / 238,327 / 235,965 ops/s (median 235,965) = **1.07×**.
- Paired lanes at 50k rows: indexed-select 1.01×, indexed-update 1.05×,
  indexed-delete 1.02×, scan 1.02×, group-by/point lanes at noise.
  Long-window count-star (200k rows × 2000 passes) straddles 1.0; no
  mechanism in this slice touches the read path.
- Gate: btree package green including new pool-reset and pooled-split churn
  pins; build/vet/gofmt/staticcheck/SOLID/root perf pins green; family
  failure-name sets NEW=0 (one `vacuum-into-500` load flake reproduced with
  identical focused base/candidate sets); full coverage gate `NEW=0`,
  `STOCHASTIC=0`, 67.9% vs literal 60%.
- Residual: candidate insert median 235,965 vs the recorded sqlite3 3.54
  with-index pace 912k = **3.86×**, still above the plan's 3× decision line.
  Lever A slice 3 stays NOT resumed: it was attempted twice and reverted for
  downstream cut-key perturbation and an unresolved unsorted-leaf corruption.
  Accept the S66 density variance; its full probe set and cross-engine file
  compatibility pin remain authoritative, and no buffer-only lever should be
  traded for that risk.

## Packed-vs-unpacked comparator LANDED (2026-11-30)

The point-lane profile's top lever: the delete maintenance's descent
compared the packed cell against a packed probe through
RecordPayloadCompare, decoding+boxing BOTH payloads per comparison (~33
objects/op). `indexUnpackedCompare` (btree_keyinfo_unpacked.go) walks the
cell's serial types in place against the caller's decoded old-row values
— the byte-match gate after the descent keeps every imperfect positioning
on the exact walk, so the comparator's precision only affects speed.
`DeleteIndexEntryUnpacked` (btree) + `deleteIndexCell` (execdml) use it
when the probe is plain scalars; reserved serial types, wide records and
non-scalar probes fall back per cell to the packed comparator.

Equivalence: a randomized matrix (35-value corpus × 7 collation/flag
cases × 2 lookups × field counts 1-3) orders identically to
RecordPayloadCompare; a test-corpus bug (untyped `math.MaxInt64 - 1`
defaulting to `int`, which EncodeRecord writes as TEXT) initially showed
a real divergence between encoded-class and value-class probes — the
byte-match gate makes that divergence speed-only, and the corpus is now
explicitly int64.

Evidence: point-delete A/B 267k → 320k ops/s = **1.20×**; indexed-delete
1.10× (169k → 188k); byte-identical file A/B (cmp exit 0); full coverage
gate NEW=0 at 67.9%; btree tests green.

## Batch unpacked delete LANDED (2026-11-30)

`DeleteIndexEntriesUnpacked` (btree_delete_leaf.go) extends the unpacked
comparator to the multi-row maintenance path: per target, a non-nil probe
descends through `indexTargetCompareUnpacked` (with the packed target as
the byte-match gate and the packed descent owning anomalies the unpacked
form declines); nil/non-scalar probes keep the packed seek.
`deleteIndexCellsBatch` (execdml) now threads the normalized old-row
values alongside the encoded payloads.

Measured honestly: the batch's own shape (a 2000-row ranged DELETE x 10,
50k-row indexed table) gains ~1.03x (68.0k -> 69.8k rows/s) — the batch
path's cost is dominated by row collection and balance, not the descent
comparator; the perfbench indexed-update shape straddles 1.0 (it uses the
single-row path). Byte-identical file A/B; btree + execdml tests green;
full coverage gate NEW=0 at 67.9%. Kept: it generalizes the comparator
and the per-target fallback is the packed path's own code.

## Scan lane fusion LANDED (2026-11-30)

The scan-lane agent's fusion lever, landed as a fused single-slot walk
(`stepTypedFused`, select_scan_row.go): a single-call typed lane parses
the record header ONLY to its call's slot — one serial-type read for the
common first-slot aggregate, skipping every later type's varint and the
whole span-table build — with the resolve + feed frames inlined into one
per-row function. Every branch mirrors stepCall (corrupt/truncated ->
slot NULL, short record -> the ADD COLUMN default, stored NULL on the IPK
alias -> the rowid, malformed header -> the decoded path's verdict); the
>2GB payload guard keeps the fused walker 32-bit-clean. Multi-call lanes
keep the span-table parse (fusedSlot = -2).

Measured far beyond the recipe's 13-17% estimate — the win was skipping
the span-table build and later serial types, not just the call frames:
phase-isolated scan A/B 35.1-35.3M -> 64.5-65.0M rows/s = **1.85×**;
the scan gap is now ~1.13× vs the oracle. Pins (TestScanAggTypedFeed)
+ package tests green; full coverage gate NEW=0 at 67.9%.

## Insert probe descent LANDED (2026-11-30)

The insert phase's #1 engine site was the same comparator class as the
delete's: the index-insert descent (findInsertPositionIndex /
findChildIndexForInsert) compared the packed new-cell payload against
stored cells through RecordPayloadCompare (10.5% of a 500k-row indexed
insert's samples, decode+boxing under it). Landed: writeIndexCell arms
`SetInsertProbe(payload, values)` on its function-local index tree, and
the two insert-position searches gain unpacked variants
(`findInsertPositionIndexUnpacked` / `findChildIndexForInsertUnpacked`)
comparing stored cells in place via `compareKeyInsert` — whose anomaly
fallback is the PACKED comparator against the pending payload. The probe
is consulted ONLY by the insert-position searches: compareKey itself also
serves stored-vs-stored sorts (split redistribution), where a probe
comparison would be meaningless — that distinction is the first draft's
bug (a global compareKey route), and the second draft's lesson: the
fallback's packed operand must be SET (the first draft compared against a
nil pendingPayload, corrupting >16-field index inserts — existsexpr-5.5.2
in gate mode, 33-column records over the packed form's 16-field refusal).
Reinit clears the probe state (pool hygiene).

Evidence: insert A/B 188.4k median → 207.6k = **1.10×** (gap 4.94× →
~4.4×); byte-identical file A/B; btree + execdml tests green; two gate
runs bracketed the fallback bug (NEW=1 before the fix, **NEW=0 after**).

## Operand-scope shape memo LANDED (2026-11-30)

statementOperandScope — the FROM scope the correlated-bound check reads —
built a fresh column-name map + walked the schema per statement (14% of a
point-select's engine window, ~5.6% of indexed-select's). The scope is a
pure function of the statement structure and the schema, so it joins the
shape memo: `selectShapeEntry.operandDone/operandTokens/operandCols`
(fingerprint + census guarded exactly like the other shape verdicts);
memo-ineligible statements keep the walk. All consumers treat the shared
map read-only (membership lookups + iteration).

Evidence: point-select A/B 633.6k -> 755.7k ops/s median = **1.19×**
(gap 1.59× -> ~1.36×); indexed-select 206.1k -> 264.7k = **1.28×** (gap
2.56× -> ~2.0×); execquery tests green; full coverage gate NEW=0 at
67.9%.

## Lockreg skip for private memory dbs LANDED (2026-11-30)

The point-select profile's statement bundle included lockreg
TrySetSharedTx (2 allocations/op) + the unlock closure per autocommit
SELECT. A PRIVATE :memory: database's per-connection lock key can never
contend (each Open(":memory:") is its own store; shared memdb stores keep
their file:-prefixed identity key — memdb2's COMMIT-upgrade refusal needs
it), so `autocommitReadLockKey` now skips the statement-lifetime read mark
for private memory databases (stmtTargetDB resolves the statement's
DatabaseContext; the explicit-transaction marks and PRAGMA lock_status
parity keep their behavior).

Evidence: point-select A/B 629k -> 861k ops/s = **1.37×** — the point-
select gap FLIPPED: frigolite (861k) now runs faster than the oracle
(567k), the template cache's parse amortization exceeding SQLite's own
prepare cost. Native lock-affected tests (TestNativeThread*/TestWalMVCC/
TestNativeConcurrent) green; exec + lockreg packages green; full coverage
gate NEW=0 at 67.9%.

## Page-parse fingerprint shrink LANDED (2026-11-30)

The page-parse memo's fingerprint compared the header PLUS the cell
pointer array per hit (~200 bytes on a full page). Semantically exact
shrink: storage.ParsePage reads ONLY the 8-12-byte header
(PageType/FirstFree/CellCount/FragFree/CellContent/RightmostPtr — the
canary's snapshot re-derivation reads the same header fields), so the
fingerprint covers exactly the header: a pointer-array or body change
leaves the parse identical (consumers read pointer arrays from pg.Data
live), and a header change fails it. The memoized snapshot shrinks
12 bytes vs ~200 per page.

Measured honestly: point-select and point-delete straddle noise
(~1.01×) — the profile's ~8% attribution does not reproduce on these
lanes (the count walk bypasses the memo entirely, so count-star is
untouched by design). Kept: correct-by-construction (the fingerprint now
covers exactly the bytes the parse reads), smaller per-page memo memory;
the per-page-visit cost's remaining headroom is the ReadPage map+mutex
and the canary, whose version-counter alternative was INVESTIGATED AND
PARKED: the mutation sites are not a single choke point (48 dirty-mark
sites vs ~227 potential Data mutations), so a missed bump would serve a
stale parse — the exact corruption the fingerprint's completeness
prevents. btree + pager tests green; full coverage gate NEW=0 at 67.9%.

## Count-star cursor walk: ATTEMPTED AND REVERTED (2026-11-30)

The recorded recipe — "a cursor-walk count through ScanTableLeaves (the
scan's measured-cheap page walker) replaces countPageEntries" — was
implemented (hybrid: batch walk when it provably reaches the tree's end,
else the recursion's error contract) and measured: **121M rows/s vs the
recursion's 1.90B = 15.7× SLOWER**. REVERTED.

The premise was wrong: the scan agent's "cursor navigation ~2.4% of the
scan window" measured the walker's cost RELATIVE to 300M rows of per-cell
decode; for the count's ~120-page window the walker's per-page cost (the
cursor state machine, saveAllCursors, LeafBatch construction,
navigateToNextChild) IS the whole work — ~16× a bare ReadPage+parse. The
count's residual (~7× vs sqlite) is the per-page ReadPage+parse floor:
further headroom needs a cheaper page-access path in the pager itself
(map+mutex → direct page refs), a deeper structural change queued behind
its own measure-first plan.

Lessons: a lever measured as cheap in one workload's context does not
transfer to another window shape — re-profile in the TARGET window before
implementing a transferred recipe.

## Indexed-select memo pair LANDED (2026-11-30, 29bf7fabd)

The indexed-select engine window was NOT diffuse once subtree-attributed:
plan/seek decision 45% + statement fixed overheads 29%, dominated by two
schema-derived recomputations per statement. Landed:
- stat1 rows memo (fingerprint-guarded, shared read-only records): kills
  the per-statement FindTable misses (4/statement with error allocations)
  + cursor walks.
- The ANALYZE contract that keeps it correct: every successful ANALYZE
  bumps the schema cookie (analyze.c's OP_SetCookie parity — added to the
  four ANALYZE arms via statsCookieBumped), and ANALYZE sqlite_master
  calls SelectContext.InvalidateStat1Memo (analyze.c's loadAnalysis
  reload — hand-edited stat rows become visible).
- seekKI* slot: indexSeekKeyInfo's fingerprint-guarded form (the
  execdml ikiKeyInfo slot's SELECT-side counterpart).
The first gate run caught the stale-memo contract (10 analyzeC/skipscan1
leaves — the hand-edit + reload shape); fixed by the loadAnalysis reload;
second gate NEW=0 at 67.9%. Phase-isolated indexed-select A/B:
209.2k -> 247.3k ops/s = **1.19×** (gap 3.84× → 2.56×).

## Lever A — index-leaf density (parked, documented risk)

Our index leaves are sparser than SQLite's (87.6% vs 91.6% fill; densprobe
308 vs 299 pages; walckptnoop mxFrame 337 vs 298) — sparser pages mean
more splits and deeper trees per insert, i.e. part of THIS gap is the
density variance. Slices 1-2 (leaf spill + interior spill) landed
identity-clean; slice 3 (the 3-old-sibling window) was attempted twice and
REVERTED (PLAN_density_walckptnoop.md HANDOVER 2026-11-22 (2)): the
redistribution's cut keys perturb every downstream split's medians, and
the leaf attempt left an unresolved unsorted-leaf corruption. Resume only
with the full probe set (AV dup check + integrity_check per run) and the
two known draft-bug fixes; do not evaluate on the target metric alone.

## Order

1. Lever B (buffer diet) — small, verifiable, banked.
2. Re-measure; if the gap remains >3×, evaluate Lever A's resume against
   the recorded risk, or accept the residual as the S66-accepted variance
   with the paired-table note updated.
