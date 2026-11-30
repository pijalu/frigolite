# Handoff — Reviewed Fix Backlog (2026-11-30)

## State

- Active goal: `daring.elk`.
- Todo `t7` in progress: WP5 defensive shadow guard (implemented; final
  verification and commit pending).
- HEAD at last commit: `7009bdc72`; WP1–WP4 committed.
- Plan: `portplan/PLAN_2026-11-30_REVIEWED_FIXES.md`.
- WP5 engine changes and native pin are implemented but not yet committed.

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

## WP2/WP2b state (2026-11-30, implemented)

- `PRAGMA <schema>.integrity_check` now carries the statement schema through
  `QuickCheckMode`, resolves one `DatabaseContext`, and qualifies table
  arguments. Structure, freelist, index count, index shape and table walks all
  receive that scoped context list.
- Native pin: `frigolite_schema_scoped_integrity_test.go` reproduces the
  attached-backup arm and fails before the schema-scope fix.
- In-memory backup restart: `Pager.dataVersion` advances on committing writes.
  `Backup` captures it at init; `stepRestartIfSourceChanged` resets `copied`
  when a memory source advances, matching SQLite's `sqlite3BackupRestart`.
  File sources keep the existing header-counter beam and do not restart.
- Native pin: `frigolite_backup_memory_restart_test.go` (backup-10.2.5) failed
  with `SQLITE_DONE` before the fix and passes after.
- Targeted generated `backup` package is green after both fixes.
- Full split gate green: `FRIGOLITE_TEST=__none__ go test ./... -count=1`,
  `go test -run TestSOLID_ ./... -count=1`.
- Quality gate: staticcheck and gocyclo green; gocognit emitted only its known
  unresolved-recursion note. Sharded full harness:
  `current=1008 baseline=1028 NEW=0 STOCHASTIC=0 GONE=20`; run dir
  `/var/folders/gw/p4cdspjx49x5113yh4hy322m0000gn/T//frigolite-shards.XYZXxX`.

## WP3 state (2026-11-30, implemented)

- `execPragmaPageSize` now updates the header and page 1's cached bytes without
  marking page 1 dirty when the schema is empty. `Pager.SetPageSize` also no
  longer marks page 1 dirty, so an empty database stays a zero-byte file until
  its first schema write (verified against sqlite3 3.54).
- Native pin: `frigolite_pagesize_resize_test.go` fails before the fix at
  `8192`; it also asserts the file remains zero bytes.
- Targeted generated `pagesize` package is green. The pre-existing `pragma`
  integrity/temp_store_directory failures remain in the later planner/state
  unit.
- Full split gate green: `FRIGOLITE_TEST=__none__ go test ./... -count=1`,
  `go test -run TestSOLID_ ./... -count=1`.
- Quality gate: staticcheck/gocyclo green; `execPragmaPageSize`'s gocognit 19
  is unchanged from HEAD. Sharded full harness:
  `current=1008 baseline=1028 NEW=0 STOCHASTIC=0 GONE=20`; run dir
  `/var/folders/gw/p4cdspjx49x5113yh4hy322m0000gn/T//frigolite-shards.Z5hNPo`.

## WP4 state (2026-11-30, implemented)

- `execFTSSelect` marks FTS results unordered for any ORDER BY. The generic
  comparator sorter now applies the explicit rowid direction; FTS4
  `order=desc` no longer swaps ASC/DESC.
- `MatchInfoX/Y` gate local hits through `localMatchInfoCounts`. The gate is
  an expression-iterator visit, not logical truth: ordinary unmatched AND
  branches zero every phrase in the branch; a fully deferred operand lets
  the other operand drive the iterator, preserving `fts3defer2 2.2.3`.
- Native pins: `frigolite_fts3_order_matchinfo_test.go` (rowid order and
  oracle-verified `a OR (a AND b)` counters).
- Matchinfo statistics were split into `internal/fts/fts3_matchinfo_stats.go`
  to satisfy the hard 1000-line quality gate; no behavior change.
- Targeted generated `fts3sort`/`fts3matchinfo` green. Regression pins
  `TestFTS3DeferredMatchAfterSegmentCorruption` and
  `TestFTS3DeferredPartialStatsAfterSegmentCorruption` remain green.
- Full split gate green: `FRIGOLITE_TEST=__none__ go test ./... -count=1`,
  `go test -run TestSOLID_ ./... -count=1`.
- Quality gate: staticcheck/gocyclo green; gocognit emitted only its known
  unresolved-recursion note. Sharded harness split into 0..7 and 8..15:
  `current=1008 baseline=1028 NEW=0 STOCHASTIC=0 GONE=20`; combined leaves
  at `/var/folders/gw/p4cdspjx49x5113yh4hy322m0000gn/T//frigolite-wp4-combined.Wv3scO`.

## WP5 state (2026-11-30, implemented)

- `engineVtabDB` wraps module-issued SQL in `vtabCtxDepth`, the adapter form
  of C's `db->pVtabCtx`. `defensiveShadowGuard` returns early inside that
  scope, so FTS5/rtree/spellfix can create and write shadow tables under
  defensive mode while user DDL still reports the reserved-name error.
- Native pin: `frigolite_defensive_shadow_test.go` (oracle-matched FTS5
  creation plus `CREATE TABLE b_data` refusal).
- Targeted generated `fts5misc` green. Full split gate and SOLID green.
- Quality gate: staticcheck/gocyclo green; gocognit emitted only its known
  unresolved-recursion note. Sharded harness split into 0..7 and 8..15:
  `current=1008 baseline=1028 NEW=0 STOCHASTIC=0 GONE=20`; combined leaves
  at `/var/folders/gw/p4cdspjx49x5113yh4hy322m0000gn/T//frigolite-wp5-combined.3HVs6u`.

## WP7 state (2026-11-30, implemented)

- All six converter artifacts fixed in `tools/tcl2go/`; no engine code changed.
- e_dropview/e_droptrigger: inlined `{{db db}}` proc bodies resolve `$db` to
  the preamble `*DB` handle through `isDBHandleVar`; db-eval column binding
  no longer assigns a string to that handle. Rename maps now propagate into
  the callback body transpiler.
- corrupt: nested `[execsql ...]` inside `[expr ...]` resolves to
  `tclExecSQL` via `cmdExprResolveNested`, restricted to execsql/execsql2 so
  unrelated `[permutation]`, `[llength ...]`, `[db eval ...]` forms keep their
  dedicated handlers.
- fts4merge: foreach-execsql SQL renders through `collectBracedSQLExpression`,
  substituting `LIMIT $L` as a SQL literal.
- like: `db function regexp test_regexp` emits a real UDF using the existing
  `tclRegexpMatch` helper (now translating TCL `\y` to RE2 `\b`).
- json501: simple assignment-only `switch` transpiles to a Go switch, so the
  per-character escape map `e` is defined.
- fpconv1/decimal/ieee754: pure-SELECT skipped tests carry
  `(no-side-effects)`; `emitSkippedExec` emits no SQL for them. fpconv1 runs
  in 0.135s instead of timing out.
- Regenerated into `/tmp` and diffed before install; eight packages installed
  (`e_droptrigger`, `e_dropview`, `corrupt`, `like`, `json501`, `fts4merge`,
  `fpconv1`, `decimal`). All eight targeted `go test -tags testgen` green.
- `FRIGOLITE_TEST=__none__ go test ./...` and `go test -run TestSOLID_ ./...`
  green. Quality gate: staticcheck/gocyclo green; gocognit emitted only the
  known unresolved-recursion note. No harness run needed (engine untouched;
  WP5 `NEW=0 GONE=20` still applies).

## WP8 partial state (2026-11-30)

- `schema`/`schema2` fixed as a converter artifact: `tclPrepareOnly` helper
  emitted when DDL runs between prepare and first step. Generated `schema`,
  `schema2`, plus collateral `nockpt`, `analyze3`, `carray02`, `tkt1644`,
  `zeroblob` green.
- `altertab3` fixed in engine: `collectIndexRanges` now walks `Terms`;
  `normalizeRenameRanges` drops empty-IN bare operand ranges and dedupes
  identical spans across AST/token paths. Native pin
  `frigolite_wp8_rename_pin_test.go` plus `altertab`, `altertab2`,
  `altertab3` green.
- `altercorrupt` green: the file-format header byte is cast before
  validation (`72347ba4d`), so a corrupted-header image reports SQLite's
  `database disk image is malformed` instead of `unsupported file format`.
- `journal2`/`jrnlmode` fixed in engine (journal lifecycle):
  `openRollbackJournalLocked` reuses the still-open journal fd for
  TRUNCATE/PERSIST (no second `xOpen`; journal2-1.3) and
  `finalizeRollbackJournalLockedMulti` skips PERSIST re-zeroing when the
  epoch is not live (mirrors C's `journalOff` guard in `zeroJournalHdr`;
  jrnlmode-2.4). `flushEmptyDirtyJournalLocked` also gates on
  `journalEpochLive`. Native pins `TestNativeJournalTruncateReuse` and
  `TestNativeJournalPersistSize` (`frigolite_wp8_journal_pin_test.go`);
  16 rollback-journal/pager testgen families green; full harness
  `NEW=0 STOCHASTIC=0` (resetdb-300 baseline flake observed once in
  5 isolated runs, unrelated WAL leaf).
- Still failing: `altercol` 23.13 (failed `ALTER ... RENAME COLUMN` leaves a
  partial trigger rewrite; ALTER must be atomic).

## Restart point

1. WP8 is in progress; resume with `altercol` atomicity (23.10–23.13 sequence,
   native pin vs oracle).
2. WP9 planner/QPN residue follows WP8.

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
