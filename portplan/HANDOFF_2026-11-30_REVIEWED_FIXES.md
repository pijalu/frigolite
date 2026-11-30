# Handoff — Reviewed Fix Backlog (2026-11-30)

## State

- Active goal: `daring.elk`.
- Todo `t1` in progress: write plan/handoff.
- HEAD at plan creation: `07234c7b7`; clean before plan files.
- Plan: `portplan/PLAN_2026-11-30_REVIEWED_FIXES.md`.
- No engine code changed yet.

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

## Restart point

1. Finish `t1`: commit plan/handoff only if desired; otherwise keep as
   uncommitted planning files.
2. Start `t2`: reproduce UPSERT/IPK and WITHOUT ROWID UPDATE identity natively.
3. Read `internal/execdml/insert.go`, `internal/execdml/update.go`, SQLite
   `insert.c`/`update.c`; write native RED pin before engine edits.
4. Commit WP1 as one unit after targeted + full verification.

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
