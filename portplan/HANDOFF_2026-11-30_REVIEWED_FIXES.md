# Handoff — Reviewed Fix Backlog (2026-11-30)

## State

- Active goal: `daring.elk`.
- Todo `t3` in progress: WR UPDATE identity and linked index/planner gaps.
- HEAD at plan creation: `07234c7b7`; WP1 committed as `40944260b`.
- Plan: `portplan/PLAN_2026-11-30_REVIEWED_FIXES.md`.
- Engine changes for WP1b–WP1f are implemented but not yet committed.

## Evidence carried from review

- Genuine testgen fails (32):
  `altercol altercorrupt altertab3 analyze7 backup conflict2 corrupt corruptL
  e_droptrigger e_dropview fpconv1 fts3matchinfo fts3sort fts4merge fts4record
  fts5misc func3 indexexpr1 intpkey journal2 jrnlmode json501 like pagesize
  pragma rowvalue schema schema2 tpch01 upsert1 upsert4 vtabH`.
- Stale-green packages (7): `fts3b fts4check fts4merge4 fts5bigpl
  fts5optimize2 fts5optimize3 rtreeH`.
- Root harness: `current=1012 baseline=1028 NEW=0 GONE=16`.
- Prior gate: `current=1011 baseline=1028 NEW=0 GONE=17`; coverage `67.9%`.
- Review logs: `/tmp/frigo-fail-review/*.log`, `/tmp/frigo-fail-review/pkgs.txt`,
  `/tmp/frigo-fail-review/harness.log`.

## WP1 state (2026-11-30, complete)

- `internal/execdml/insert.go`: UPSERT DO UPDATE now uses UPDATE-equivalent
  row identity: IPK alias moves the rowid, index entries are deleted/written
  through the UPDATE helpers, triggers see the new rowid.
- `internal/execdml/wr_index_tail.go` + insert/update/delete/reindex callers:
  `wrTailPlan` distinguishes resolved-but-empty WR PK tails from unresolved
  layouts. When the index key duplicates the whole PK, index records carry no
  synthetic rowid/PK tail; CREATE INDEX backfill, INSERT, UPDATE, DELETE,
  REPLACE and REINDEX now agree.
- Native pins: `frigolite_upsert_row_identity_test.go`,
  `frigolite_wr_index_delete_test.go`.
- Targeted testgen: upsert1..5 green; conflict2/indexexpr1 retain the separate
  WR UPDATE REPLACE self-exclusion bug (next todo).
- First full harness after initial WP1: `NEW=1 conflict2-14.2` caused by CREATE
  INDEX backfill still emitting a rowid tail; fixed via
  `WRIndexTailValuesForKeys`'s resolved-plan check. Final full gate:
  `current=1011 baseline=1028 NEW=0 STOCHASTIC=0 GONE=17`.
- `FRIGOLITE_TEST=__none__ go test ./...` and SOLID gate green.

## WP1b–WP1f state (2026-11-30, implemented)

- WP1b: UPDATE conflict REPLACE excludes the row being updated through OLD
  declared values; WR cells all use synthetic rowid 0.
- WP1c: WR UPDATE deletes old cells by snapshot PRIMARY KEY projection, so rows
  written before a metadata-only `ALTER TABLE ADD COLUMN` still match.
- WP1d: `indexKeyExprs` falls back to all canonical `Terms` when the parser's
  flattened `Columns` list is shorter; mixed plain/expression indexes backfill
  with every key.
- WP1e: regular function calls carry no result affinity. Removed first-arg
  affinity propagation so `lower(INTEGER_COLUMN)` probes text index keys.
- WP1f: memoized WHERE refs store a normalized seek operator separately from
  the raw operator; `constant > column` drives the index as `column < constant`.
- Native pins: `frigolite_wr_update_replace_test.go`,
  `frigolite_wr_update_add_column_test.go`,
  `frigolite_mixed_expression_index_test.go`,
  `frigolite_reversed_comparison_index_test.go`.
- Targeted testgen green: `conflict2 indexexpr1 indexexpr2 intpkey upsert1
  upsert4`.
- Final Go gates green: non-root packages, root native tests, SOLID.
- Quality gate: staticcheck green; no NEW gocognit/gocyclo findings versus
  HEAD (remaining findings are pre-existing).
- Sharded full harness: `current=1008 baseline=1028 NEW=0 STOCHASTIC=0
  GONE=20`; run dir `/var/folders/gw/.../frigolite-shards.FnyL5N`.

## Restart point

1. Commit WP1b–WP1f as one DML/planner unit after final harness leaf check.
2. Start `t4`: isolate the exact backup arm with a native pin; the generated
   `backup` package still reports `wrong # of entries in index i1`.
3. Then `t5` page size, `t6` FTS3, `t7` shadow guard, and the remaining
   converter/DDL/planner packages in the plan order.

## Decisions

- Engine correctness first. Converter/harness work only after native+oracle
  proof.
- `tools/harness_baseline_leaves.txt` unchanged. GONE leaves are expected.
- No full-corpus regeneration inside a feature unit.
- Preserve SQLite row-update semantics for UPSERT; no special-case shortcut.

## Risks

- WP1 and WITHOUT ROWID identity may be one root cause; do not split until
  native probes show distinct paths.
- `fpconv1` timeout is 30m; fix converter without running huge skipped SQL.
- `schema`/`schema2` may be prepared-statement lifecycle, not engine schema.
- Backup failure may be downstream of WP1; re-run after WP1 before deep pager
  changes.
- QPN-only gaps are lower value than result-affecting gaps.

## Durable lessons already in `.agents/lessons_learned.md`

- Failure-name-set diffs, not counts.
- Family-level FAIL lines hide leaf failures.
- Generated failure may be engine or converter; native proof first.
- Never weaken tests or baseline to get green.
