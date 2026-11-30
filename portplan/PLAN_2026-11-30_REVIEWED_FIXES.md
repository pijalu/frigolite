# Plan — Reviewed Fix Backlog (2026-11-30)

## Scope

Execute the fix list produced by the 2026-11-30 full status review. Engine
correctness comes before converter/harness cleanup and planner/QPN polish.
Each coherent unit gets its own native regression pin, targeted testgen gate,
full `go test ./...`, SOLID gate, harness leaf check, and commit.

Authoritative state at start:

- HEAD `07234c7b7`; tree clean.
- Fresh testgen rerun: 32 genuine fails, 7 stale-green packages.
- Root harness: `current=1012 baseline=1028 NEW=0 GONE=16`.
- Prior committed gate: `current=1011 baseline=1028 NEW=0 GONE=17`,
  coverage `67.9%`.
- `tools/harness_baseline_leaves.txt` stays unchanged. GONE leaves are the
  ratchet signal.

## Rules

- Reproduce narrowly before edit. Record exact SQL/error/output.
- Engine first: native `frigolite.Open/Exec/Query` probe must fail before
  changing engine code.
- Converter first only when native engine behavior matches sqlite3 3.54 and
  generated fixture/expectation is wrong.
- Use `../sqlite` source for contract; use `/usr/bin/sqlite3` 3.54 for oracle.
- No simplification, no test weakening, no baseline edits.
- Do not regenerate the whole corpus inside a feature unit.
- Keep one package responsibility; preserve commit granularity.

## Work packages

### WP1 — UPSERT / UPDATE row identity and index maintenance (P0)

Evidence:

- `testgen/upsert4`: Frigolite keeps rowid `1` after `DO UPDATE SET a=4`;
  sqlite3 moves it to rowid `4` when `a` is INTEGER PRIMARY KEY.
- `testgen/upsert1`, `testgen/intpkey`, `testgen/conflict2`,
  `testgen/indexexpr1` share row-identity/index-maintenance symptoms.
- `internal/execdml/insert.go:442-480` (`writeUpdatedRow`) rewrites the table
  row only.
- `internal/execdml/insert.go:589-601` (`applyUpsertAssignments`) updates
  columns but does not move IPK identity or index entries.
- `internal/execdml/update.go:442` (`writeUpdateIndexEntriesFor`) already has
  an UPDATE path that can be reused.
- `conflict2` also reports `WITHOUT ROWID UPDATE deleted 0 old rows, expected 1`.

Plan:

1. Native RED pin for UPSERT IPK move and indexed UPSERT row movement.
2. Trace SQLite `insert.c`/`update.c` contract for ON CONFLICT DO UPDATE:
   update is a real row update; IPK change moves rowid; every index entry
   follows old→new row identity.
3. Reuse the existing UPDATE index-maintenance path for UPSERT instead of a
   special-case table-row rewrite.
4. Fix WITHOUT ROWID old-row identity lookup (old PK values/collation) in the
   same unit if it is the same function path.
5. Verify: targeted packages `upsert1 upsert4 intpkey conflict2 indexexpr1`,
   native pins, `go test ./...`, SOLID, full harness leaf diff.

### WP1b — WITHOUT ROWID UPDATE REPLACE self-exclusion (P0)

Evidence:

- `conflict2-9.24` fails with `WITHOUT ROWID UPDATE deleted 0 old rows,
  expected 1`; `indexexpr1-260` has the same error after
  `ALTER TABLE ADD COLUMN`.
- Native minimal repro: WR table with `c UNIQUE ON CONFLICT REPLACE`;
  rows `(1,1,1,1,1)` and `(2,2,2,2,2)`; `REPLACE` row `(3,3,1,3,3)`;
  `UPDATE t2 SET c=c-1 WHERE c=2` fails. sqlite3 3.54 final row is
  `(2,2,1,2,2)`.
- `internal/execdml/update_conflict_matrix.go:131` calls
  `replaceDeleteConflicts` without excluding the updated row. WR rows all
  have synthetic rowid 0, so the rowid-based exclusion cannot work.

Plan:

1. Add an explicit OLD-row exclusion to REPLACE conflict collection.
2. Keep INSERT REPLACE behavior unchanged (no exclusion).
3. Seed the existing `conflictKeyer.seen` map from the UPDATE's `c.oldValues`
   so every conflict probe — rowid, unique index, unique columns, composite
   groups — skips the row being updated.
4. Native RED pin + targeted `conflict2`/`indexexpr1` + full gate.

### WP1c — WITHOUT ROWID UPDATE after ADD COLUMN (P0)

Evidence:

- `indexexpr1-260` fails with `WITHOUT ROWID UPDATE deleted 0 old rows,
  expected 6` after `ALTER TABLE t1 ADD COLUMN d`. sqlite3 3.54 succeeds.
- Native reproduction: `CREATE TABLE t1(id ANY PRIMARY KEY, a,b,c) WITHOUT
  ROWID`; create expression index; `ALTER TABLE t1 ADD COLUMN d`;
  `UPDATE t1 SET d=length(a)` fails and leaves all `d` NULL.
- `internal/execdml/update_apply_rows.go:44-55` encodes the full OLD row in
  current declared/storage order and deletes an exact payload. SQLite
  ADD COLUMN is metadata-only, so existing WR cells still have the old
  field count; the padded encoded payload never matches.

Plan:

1. Keep the native RED pin and oracle row set from the reproducer.
2. Delete WR UPDATE old rows by their snapshot PRIMARY KEY projection, using
   the existing `WRCellMatchesPKKeys` comparator (PK-first storage remap,
   per-column collation, interior-cell-safe `DeleteIndexEntries`).
3. Keep rowid-table delete-by-rowid unchanged.
4. Verify native pin, `indexexpr1`, `conflict2`, `upsert1/4`, full unit gates,
   harness leaf diff, and commit with WP1b if green.

### WP1d — Mixed plain/expression CREATE INDEX keys (P0)

Evidence:

- `indexexpr1-130` returns no rows and `indexexpr1-400/500/900` report every
  row missing from expression indexes whose key list mixes plain columns and
  expressions, e.g. `CREATE INDEX t1ba ON t1(b,substr(a,2,3),c)`.
- `internal/parse/parser_rules_ddl.go:145-161` appends to
  `CreateIndexStmt.Columns` only for ColumnRef/StringLit/NumericLit terms,
  dropping the expression term from the flattened key list. `indexKeyExprs`
  prefers the flattened list when non-empty, so CREATE INDEX backfill writes
  `[b,rowid]` instead of `[b,substr(a,2,3),c,rowid]`.

Plan:

1. Native RED pin for mixed index results plus `PRAGMA integrity_check`.
2. In `indexKeyExprs`, use the flattened `Columns` only when its length
   matches `Terms`; for a mixed list fall back to canonical `Terms` strings
   for every key, which `indexKeyForCreate` already evaluates.
3. Keep `Terms` as the validation source; keep `RawSQL` as the stored schema
   SQL so no textual schema change leaks.
4. Verify native pin, `indexexpr1`, full gate, harness leaf diff.

### WP1e — Expression index lookup with INTEGER affinity (P0)

Evidence:

- `indexexpr1-1610`: `a INTEGER`, `idx1 ON t1(lower(a))`, rows inserted as
  numeric strings; `SELECT b FROM t1 WHERE lower(a)='1234' ORDER BY +b`
  returns no rows instead of `0 1 2 3`.
- sqlite3 3.54 returns all four rows. Backfill integrity is already green;
  the remaining fault is in the read-side expression-index probe or the
  affinity applied to its key.

Plan:

1. Native RED pin with the exact DML and row set.
2. Compare Frigolite and sqlite3 query plans, then trace the expression-index
   probe key encoding and comparator affinity.
3. Fix the read probe without weakening index use or altering stored keys.
4. Verify native pin, `indexexpr1`, full gate, harness leaf diff.

### WP1f — Reversed comparison index seek memo (P0)

Evidence:

- `intpkey-2.4.1`: `SELECT rowid,* FROM t1 WHERE 'second'>b` returns rowid
  order `4,5`; sqlite3 returns index-key order `5,4`.
- `b<'second'` already returns `5,4`; `EXPLAIN QUERY PLAN` for the reversed
  form says `SEARCH t1 USING INDEX i1 (b>?)`, proving the planner records the
  unflipped operator.
- `internal/execquery/whereref_cache.go:354-390` and `:463-470` record/replay
  `binop.Operator` while `explain_index.go:919-939` flips it via
  `binarySeekOperand`; `seekSet` therefore publishes `b\0>` while the seek
  executor asks for `b\0<`, so the seek is declined.

Plan:

1. Native RED pin for the reversed predicate result order.
2. Store both raw operator (structural replay check) and normalized seek
   operator (`binarySeekOperand`) in `whererefSite`; publish the normalized one
   in `seekSet`.
3. Verify native pin, `intpkey`, `indexexpr1/2`, `upsert1/4`, `conflict2`, full
   gate, harness leaf diff.

### WP2 — Backup exact-arm index count (P0)

Evidence:

- `backup-2.*`: after backup into an ATTACHed database, `PRAGMA bak.integrity_check`
  reports `wrong # of entries in index i1`; sqlite3 3.54 and a direct file
  inspect both report `ok` with five table rows and five index entries.
- Native repro: `db2` opens the source file, ATTACHes the destination as
  `bak`, another connection writes the source schema; unqualified all-database
  checks then see the second connection's stale main pager cache.
- `internal/exec/pragma_integrity_index.go:109-121` and
  `internal/exec/pragma_quickcheck.go:313-340` walk `e.dbList`/`e.databases`
  for the unnamed argument; `internal/execpragma/execpragma.go:411-416` drops
  `PragmaStmt.Schema` before calling `QuickCheckMode`. SQLite scopes
  `PRAGMA bak.integrity_check` to the `bak` schema only.

Plan:

1. Native RED pin for the attached backup arm plus oracle proof.
2. Carry `PragmaStmt.Schema` through `QuickCheckMode`; resolve it to one
   `DatabaseContext` and pass that context list to every integrity_check walk
   (structure, freelist, index counts, index shape, table presence).
3. Qualify a table argument with the pragma's schema when present.
4. Verify native pin, `backup`, integrity_check native pins, full gate.

### WP2b — In-memory backup restart on source write (P0)

Evidence:

- `backup-10.2.5`: source `:memory:`, first `Step(50)=SQLITE_OK`, source
  update, second `Step(50)` must again be `SQLITE_OK`; Frigolite returns
  `SQLITE_DONE`.
- sqlite3 backup.c attaches to the source pager: an in-memory commit calls
  `sqlite3BackupRestart` (`pager.c:6488-6493`), resetting the next page to 1.
- `frigolite_backup_step.go:stepRestartIfSourceChanged` only compares the
  header change counter; `pragma_header.go:updateFileChangeCounter` skips
  in-memory pagers, so no restart signal exists.

Plan:

1. Native RED pin reproducing the 1024-byte, 512-row memory-source backup.
2. Add a pager commit/dirty generation and expose a read accessor.
3. Capture it in `NewBackup`; on each step, restart only memory sources whose
   generation advanced. File sources keep their existing header-counter beam.
4. Verify native pin, generated `backup`, full gate, harness leaf diff.

### WP3 — PRAGMA page_size repeated empty-DB resize (P1)

Evidence:

- Native/generated probe: `page_size=512` then `8192` reports `512`.
- sqlite3 3.54 reports `8192`; pagesize-1.6..1.8 all expect the last valid
  power-of-two value to remain effective.
- `execPragmaPageSize` persists an empty-DB page-size change through
  `updateDBHeaderField`, which marks page 1 dirty; the next statement boundary
  writes a one-page file. `Pager.SetPageSize` then treats `fileSize > 0` as
  `BTS_PAGESIZE_FIXED` and refuses the next valid resize. C does not fix the
  page size until a real schema b-tree is created (`btree.c:3533`).

Plan:

1. Native RED pin for the exact 511/512/8192/65537/1234 sequence.
2. Add an in-memory-only header field update for the empty-DB page-size arm;
   keep page 1's cached bytes in sync without marking it dirty.
3. Remove the dirty-mark from `Pager.SetPageSize`; the existing schema-empty
   gate and `fileSize > 0` refusal then match SQLite: repeated valid sizes are
   allowed until real pages exist.
4. Verify native pin, generated `pagesize`, full gate, harness leaf diff.

### WP4 — FTS3 MATCH ordering and matchinfo (P1)

Evidence:

- `testgen/fts3sort`: `fts4(order=desc)` scans naturally descend. For
  `ORDER BY rowid`, `emitIndexOrderedRows` assumes an ascending plain scan and
  reverses on DESC, so explicit ASC/DESC directions come out swapped.
  sqlite3's FTS xBestIndex consumes a rowid ORDER BY and drives the cursor in
  the requested direction; Frigolite's FTS module does not consume it, so the
  generic comparator sorter must remain responsible.
- `testgen/fts3matchinfo`: for `a OR (a AND b)`, phrases inside the unmatched
  AND branch must report zero local 'y'/'b' hits. Oracle rows 7/10 are
  `y=[2 1 0 0 .../1 3 0 0]`, `b=[3 0 0 .../3 0 0]`. Frigolite reports the
  duplicate `a` phrase's own occurrences because `MatchInfoX/Y` ignore the
  phrase's AND/NEAR gate.

Plan:

1. Native RED pins for `fts4(order=desc)` rowid ordering and oracle-verified
   matchinfo rows 7/10.
2. Mark FTS SELECT results as branch-ordered when an ORDER BY is present, so
   `rowsInRowidOrder` cannot claim a non-existent ascending table-scan order;
   the comparator sorter then applies the explicit direction.
3. Gate local `MatchInfoX`/`MatchInfoY` counts on the phrase's enclosing
   AND/NEAR node matching the current row, mirroring `fts3ExprLHitGather` and
   the unmatched-AND poslist invalidation.
4. Verify native pins, generated `fts3sort`/`fts3matchinfo`, full gate, harness
   leaf diff. Keep stale-green `fts3b` unchanged.

Resolution (2026-11-30):

1. `execFTSSelect` marks rows unordered when an ORDER BY is present; the
   generic comparator sorter now applies the explicit rowid direction.
2. `MatchInfoX/Y` use `localMatchInfoCounts`, which gates local hits on the
   enclosing expression iterator reaching the row. Ordinary unmatched AND
   branches report zero; an entirely deferred operand lets the non-deferred
   sibling drive the gate iterator, and only the deferred phrase's poslist is
   zeroed. This keeps `fts3defer2 2.2.3` green.
3. Matchinfo statistics moved from the oversized `fts3_tail3.go` into
   `fts3_matchinfo_stats.go`; no behavior change, quality gate clean.

### WP5 — Defensive shadow-table guard (P1)

Evidence:

- `testgen/fts5misc` fails creating module shadow `b_data`:
  `object name reserved for internal use: b_data`.
- `internal/exec/engine_tail.go:587-617` blocks all shadow writes.
- `../sqlite/src/build.c:3451-3461` allows writes in module context.

Plan:

1. Native RED pin through FTS5 module DDL.
2. Carry module/shadow creation context into guard; keep user-facing reserved
   name refusal.
3. Verify `fts5misc`, FTS5 native suite, SOLID.

Resolution (2026-11-30):

1. `engineVtabDB` wraps every module-issued SQL batch in a `vtabCtxDepth`
   scope. It is the adapter equivalent of C's `db->pVtabCtx` and is the only
   place shadow DDL/DML re-enters the engine from a module.
2. `defensiveShadowGuard` returns early while that depth is positive, so
   FTS5/rtree/spellfix may create and write their shadow tables under
   `SQLITE_DBCONFIG_DEFENSIVE`; user SQL still gets the reserved-name error.
3. `engine.go` constructor/settings block moved to `engine_constructor.go`
   for the hard 1000-line quality gate; behavior unchanged.

### WP6 — Corrupt-image detection/error text (P1/P2)

Evidence:

- `fts4record`, `corruptL` expect `database disk image is malformed`, got nil.
- `altercorrupt` expects malformed, got `unsupported file format`.

Plan:

1. Reproduce each native: bad record pointer, bad payload, bad ALTER input.
2. Compare sqlite3 3.54 error text and failure timing.
3. Map only genuine corrupt-image paths to SQLite's error; do not mask
   unrelated unsupported-format paths.
4. Verify `fts4record corruptL altercorrupt`.

### WP7 — Converter/harness artifacts (P2)

Evidence:

- `e_droptrigger`, `e_dropview`: generated Go type errors using `*DB` where
  TCL connection name expected.
- `corrupt`: literal `[execsql {PRAGMA schema_version}] + 1` emitted as SQL.
- `fpconv1`: skipped 500k/1M-row extension SQL still executed; 30m timeout.
- `like`: generated `regexp` UDF returns nil; oracle matches `abc abcd`.
- `json501`: dropped Tcl `switch` escape map; generated `want` wrong,
  engine output matches sqlite3 3.54.
- `fts4merge`: `LIMIT $L` left unresolved (`datatype mismatch`); segment
  count assertions also diverge.

Plan:

1. Fix converter/runtime templates, then regenerate only affected testgen
   packages into `/tmp`, diff generated files before installing.
2. Install only verified regenerated files.
3. Verify affected packages; native oracle proof required for each artifact
   classification.

#### WP7 root causes and exact fixes (confirmed 2026-11-30)

All six are converter/template defects. Engine behavior matches the
sqlite3 3.54 oracle for the affected assertions (json501 escape map,
like REGEXP). Fixes are in `tools/tcl2go/`; generated packages are
artifacts only.

1. **e_dropview / e_droptrigger build failure.** Inline proc
   `list_all_views/list_all_triggers {{db db}}` skips binding the
   default (`inlineProcDefaultAssign`, processproc.go:753) to avoid
   clobbering the `*frigolite.DB` handle. The body's `$db eval` then
   emits `tclConnByName(db, ...)` (processcommand.go:81-95) passing the
   handle as a name string; the db-eval column binder also emits
   `case "db": db = tclStr(...)` (processdb_dbeval.go:271-285),
   assigning a string to the handle. Fix: treat such a receiver as the
   preamble handle directly via `isDBHandleVar` (inlined calls are zero-arg,
   so the default is always the main connection), skip DB-handle names in
   the db-eval column binder, and propagate `varRenames`/`runtimeConnVars`/
   `dbConnVars` into the row-callback child transpiler. Files:
   `processcommand.go`, `processdb_dbeval.go`, `transpiler.go`.

2. **corrupt `expr` command substitution.**
   `[expr [execsql {PRAGMA schema_version}] + 1]` reaches `cmdExprEval`
   with the nested command still literal; the fallback emits
   `tclExpr("[execsql ...] + 1")`. Fix: before the arithmetic fallback,
   detect balanced `[cmd ...]` inside the expr, resolve each via
   `tp.cmdExpr`, and build a Go concatenation wrapped in
   `tclExpr(...)`. Files: `cmdexpr.go`, `processset_part2.go` (the
   `set VAR [expr ...]` path has its own expression evaluator).

3. **fts4merge `LIMIT $L`.** `foreach docid [execsql { ... LIMIT $L }]`
   is transpiled via `dbEvalForeachSource` and emits `db.Query(%q)`
   with raw SQL text (processforeach.go:495), so `$L` stays literal.
   Fix: render the SQL via `tp.collectBracedSQLExpression(sql)`, which
   substitutes declared `$var` as SQL literals (`sqlLiteral(L)`). Also
   use the rendered expression in the error-format string.
   File: `processforeach.go`.

4. **like REGEXP UDF.** `db function regexp -argcount 2 test_regexp`
   falls through to the nil stub in `emitDBVarFunc`
   (processdb_part2.go:82-112). Oracle: `x REGEXP '^abc'` returns
   `abc abcd`. Fix: in `emitDBFuncPrologue`, detect a proc body whose
   single command is `[regexp $a $b]` (proc `test_regexp`) and emit a
   real closure: convert TCL `\y` word boundary to Go `\b`, call
   `regexp.MatchString`, return `int64(1|0)`. Add runtime helper
   `tclRegexpMatch` in `helpers_template_part2*.go`. Files:
   `processdb_func.go`, `helpers_template_part2*.go`.

5. **json501 dropped `switch`.** `switch $c {...}` is registered as
   no-op infra comment (tclcommandtable.go:327), so `set e ...` is
   lost and `want` uses an unbound `e`. Oracle output matches the
   TCL escape map. Fix: add `processSwitch` for the braced
   pattern/body form where every body is a simple `set VAR VALUE`
   command; emit a Go `switch` over the tested Go variable, recursing
   into each body via `processCommands` on a child transpiler; keep
   the infra-comment fallback for all other switch shapes. Register in
   `tclcommandtable.go`. Files: new `processswitch.go`,
   `tclcommandtable.go`.

6. **fpconv1 30m timeout.** Skipped decimal/ieee754 stress tests still
   execute their 500k/1m-row SQL: `emitSkippedTestSideEffects`
   (flow.go:461-493) runs side effects unless the reason has
   `(no-side-effects)`. Those tests are pure SELECTs. Fix: in
   `unsupportedSQL` (flow.go:524-533), append `(no-side-effects)` to
   the decimal/ieee754 reason when the SQL has no DDL/DML keywords, and
   honor that marker in `emitSkippedExec`. Files: `flow.go`, `dosql.go`.
   No generated SQL assertions are weakened — the tests are already marked
   N-A for a missing loadable extension.

Verification order:
- Edit converter, `go build ./tools/tcl2go/`.
- Regenerate all into a fresh `/tmp` dir (`go run ./tools/tcl2go/
  -outdir /tmp/gen`), diff the six affected packages, install only
  matching files.
- `go test -tags testgen ./testgen/<pkg>/ -count=1 -timeout 30m` for all
  six; compare failure leaf sets before/after.
- `go test ./... -count=1` and SOLID after converter edits.
- No harness change expected (engine untouched); confirm with split
  shards at final gate.

### WP8 — DDL/state packages (P2)

Packages: `altercol`, `altercorrupt`, `altertab3`, `schema`, `schema2`,
`journal2`, `jrnlmode`.

Baseline (2026-11-30): all seven generated packages have one failing leaf.

Plan:

1. Extract failing leaf names from generated logs.
2. Native RED per distinct behavior; group by root cause.
3. Prepared-statement schema invalidation (`schema*`) likely shares
   `tools/tcl2go/helpers_template_part2_tail.go:433-455` (`tclPrepareStep`).
4. Journal-mode and ALTER failures need separate contract checks.
5. Verify grouped packages after each fix.

#### WP8 root-cause matrix and ordered fixes

| Package / leaf | Observed | Hypothesis | First check |
|---|---|---|---|
| `altertab3` 3.2 / 8.2.2 | `bbb` and `c0` in `IN ()` not renamed | rename range walker misses an expression node shape around the IN operand | native pin; dump AST for `x IN ()` and `LIKELIHOOD(c0,1.0) IN ()` |
| `altercol` 23.13 | `t1 r3` changed where oracle has only `t1` | failed `ALTER ... RENAME COLUMN` (23.11) left a partial trigger rewrite; ALTER must be atomic | native pin: 23.10–23.13 sequence, compare oracle |
| `schema`/`schema2` 1.3+ | DROP TABLE reports `database table is locked` with a stepped, unfinalized statement | same-connection read statement must not block DDL; SQLite invalidates it instead | native pin with `db.Query` held open then `Exec("DROP TABLE ...")`; oracle via python sqlite3 confirmed DROP succeeds |
| `altercorrupt` 1.1 / 2.x | `unsupported file format` vs oracle `database disk image is malformed` | corrupt-image error text (WP6); hook the error normalization used on open/schema load | native pin on a corrupted schema blob; oracle strings |
| `journal2` 1.3 | TCL VFS op log has `xOpen test.db-journal`, oracle `{}` | WAL/truncate journal-mode pager writes a journal where DELETE-mode oracle does not | native pin on `PRAGMA journal_mode=truncate` + INSERT; inspect pager journal creation |
| `jrnlmode` 2.4 | journal file 28 bytes, oracle 0 | same journal-lifecycle root as `journal2` likely; confirm before grouping | native pin with file-size assertion |

Execution rules:

- One row at a time. Native RED must reproduce the exact observed value
  before touching engine code.
- Use the sqlite3 3.54 CLI (or python sqlite3 for C-API lifecycle) as the
  oracle for error text and DDL interleaving.
- Group only rows proven to share a root cause; do not merge by symptom.
- After each fix: native pin green, targeted generated package green,
  `go test ./...` + SOLID, then commit.
- Converter/template artifacts found while doing this unit go through the
  WP7 regeneration-and-diff flow, not in-place edits.

### WP9 — Planner/QPN/function residue (P2)

Packages: `analyze7`, `tpch01`, `rowvalue`, `func3`, `vtabH`, `pragma`,
`upsert1/4` (after WP1), `fts5misc` (after WP5).

Plan:

1. Compare leaf sets against oracle.
2. Separate QPN-only differences from result differences.
3. Fix result-affecting planner/function bugs first; QPN-only last.
4. Verify targeted packages and full gate.

## Unit order

1. Plan/handoff (this unit).
2. WP1 row identity/index maintenance.
3. WP1b WR UPDATE REPLACE self-exclusion.
4. WP1c WR UPDATE after metadata-only ADD COLUMN.
5. WP1d mixed plain/expression CREATE INDEX keys.
6. WP1e expression-index seek affinity.
7. WP1f reversed comparison index seek memo.
8. WP2 backup.
9. WP3 page size.
10. WP4 FTS3.
11. WP5 shadow guard.
12. WP6 corrupt image.
13. WP7 converter artifacts.
14. WP8 DDL/state.
15. WP9 planner/QPN residue.
16. Full verification + restart docs + final handoff.

## Verification template

```sh
go test -run '^TestNative...$' . -count=1
go test -tags testgen ./testgen/<pkg>/ -count=1 -timeout 30m
go test ./... -count=1
go test -run TestSOLID_ ./...
FRIGOLITE_SHARD_QUIET=1 GOMAXPROCS=2 go test . -run '^TestSQLiteSuite$' -count=1 -timeout 120m > /tmp/<unit>-harness.log
tools/check_harness_leaves.sh /tmp/<unit>-harness-run
```

## Completion

Unit complete only when targeted RED is GREEN or artifact is proven with
native+oracle evidence, all gates pass, and commit is clean. Re-run the full
harness leaf diff before final completion.
