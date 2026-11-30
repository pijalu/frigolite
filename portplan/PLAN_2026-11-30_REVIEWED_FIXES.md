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

### WP2 — Backup exact-arm index count (P0)

Evidence:

- `testgen/backup` fails with `wrong # of entries in index i1`.
- Simple file→file and attached-memory native arms passed; exact
  `backup-2.*` matrix arm not yet isolated.

Plan:

1. Enumerate failing leaf names from generated log; reproduce exact arm in a
   native Go test using the same page size, journal mode, and source/dest
   shapes.
2. Compare post-backup btree/index page counts against sqlite3 fixture.
3. If backup copies stale pages, fix cache/page-1 state synchronization.
   If source index is malformed before backup, fix the originating DML path
   and re-run WP1.
4. Verify targeted backup package plus cross-engine file matrix.

### WP3 — PRAGMA page_size repeated empty-DB resize (P1)

Evidence:

- Native probe: `page_size=512` then `8192` stays `512`.
- sqlite3 3.54 reports `8192`.
- `internal/exec/pragma_header.go:390-433`;
  `internal/pager/pagerconfig.go:27-36` refuses repeated resize.

Plan:

1. Native RED pin with header/page-count assertions.
2. Match C `pragma.c` / `pager.c`: empty DB resize allowed while no pages
   besides page 1 exist; later resize updates header and cached page size.
3. Verify `pagesize` plus `pragma` targeted leaves.

### WP4 — FTS3 MATCH ordering and matchinfo (P1)

Evidence:

- `testgen/fts3sort`: generated `ORDER BY rowid ASC` returns descending
  docids; sqlite3 returns ascending.
- `testgen/fts3matchinfo`: phrase/occurrence counters wrong.

Plan:

1. Separate engine failures from generated query construction by native pins.
2. Inspect FTS3 MATCH scan and `matchinfo('y'/'b')` counter derivation.
3. Preserve explicit ORDER BY on MATCH scans; correct phrase/occurrence
   counters per SQLite `fts3.c` semantics.
4. Verify `fts3matchinfo`, `fts3sort`; keep stale-green `fts3b` unchanged.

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

### WP8 — DDL/state packages (P2)

Packages: `altercol`, `altertab3`, `schema`, `schema2`, `journal2`, `jrnlmode`.

Plan:

1. Extract failing leaf names from generated logs.
2. Native RED per distinct behavior; group by root cause.
3. Prepared-statement schema invalidation (`schema*`) likely shares
   `tools/tcl2go/helpers_template_part2_tail.go:433-455` (`tclPrepareStep`).
4. Journal-mode and ALTER failures need separate contract checks.
5. Verify grouped packages after each fix.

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
3. WP2 backup.
4. WP3 page size.
5. WP4 FTS3.
6. WP5 shadow guard.
7. WP6 corrupt image.
8. WP7 converter artifacts.
9. WP8 DDL/state.
10. WP9 planner/QPN residue.
11. Full verification + restart docs + final handoff.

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
