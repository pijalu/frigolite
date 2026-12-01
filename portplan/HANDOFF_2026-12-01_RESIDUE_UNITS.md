# Handoff — residue units 2–4 (affinity2-600, rtree1-1100, dbpage), 2026-12-01

## State

- Active goal: `minty.zebra` (the residue slice the reviewed-fix backlog
  deferred). **All four slices are complete** — slice 1 (fts3b, the O(n²) FTS
  VACUUM reload) landed in `97c04d53f`; this session added slices 2–4 as three
  commits on `main`:

  | commit | unit | failing leaf |
  |--------|------|--------------|
  | `240d663e7` | affinity2-600/601 | `testgen/affinity2`, `affinity2_test.go:360` |
  | `45af354e2` | rtree1-1100 | `testgen/rtree1`, `rtree1_test.go:1100` |
  | `33af81062` | dbpage-250 | `testgen/dbpage`, `dbpage_test.go:239` |

- Working tree at the end: clean apart from this documentation commit. Verify
  command green (`go test ./... -count=1 && go test -run TestSOLID_ ./...
  -count=1`).
- Full record, including the per-unit plans and the oracle numbers:
  `portplan/PLAN_2026-12-01_RESIDUE_UNITS.md`.

## Unit 1 — affinity2-600/601 (index-seek bound affinity)

The test's line-360 failure is **601**, not 600: `SELECT 3175546974276630385 <
c0 FROM t0` (600, no WHERE) passes both before and after; `SELECT 1 FROM t0
WHERE 3175546974276630385 < c0` returned 0 rows.

Root cause: `indexSeekAffinityValue` applied the key column's declared affinity
to every seek bound. wherecode.c does not — `codeAllEqualityTerms` (equality
keys) and `updateRangeAffinityStr` (range keys) clear the key's affinity entry
when `sqlite3ExprNeedsNoAffinityChange(pRight, zAff)` (expr.c:3000) says the
conversion cannot change the constant's storage class. Applying REAL affinity
rounded the integer probe to `3.1755469742766305e+18`, so the seek key collapsed
onto the stored key and the exclusive range matched nothing.

Fix (`internal/execquery/select_index_seek.go`): `indexSeekTerm` carries the
bound's source expression (`boundExpr`, plus `boundExpr2` for BETWEEN's high
endpoint); `seekBoundNeedsNoAffinity` mirrors C's classification
(paren/unary wrappers stripped by `stripAffinityWrappers`); `declaresColumn`
keeps a user column named `rowid` off the rowid rule. Not implemented (recorded,
no regression pinned): C's `sqlite3CompareAffinity(...)==BLOB` clearing.

## Unit 2 — rtree1-1100 (join-operand column use)

rtree-9.2: `SELECT count(*) FROM bar b1, bar b2, foo s1 WHERE s1.id = b1.id;`
→ 0 (want 1600). Minimal: `bar b1, bar b2 WHERE b1.minX <= b2.maxX` → 0 (want
3, oracle), and `SELECT b1.id, b2.maxX FROM p b1, bar b2` → `1|NULL` (want
`1|0.0`).

Root cause: `materializeVtabModuleJoin` / `joinVtabScanOptions` built the scan
options with `vtabScanOptions(s)`, whose `RefColumnNames`/`RefAllColumns` are
collected against the statement's FIRST FROM term. For the second operand that
describes the wrong table, so `vtabNeededColumns` reduced the inner rtree
instance to the outer alias's columns and the shortened row was mapped onto the
full column list — every other column read NULL, the comparison failed, and the
join produced nothing.

Fix: per-FROM-term collection (`collectVtabRefColsFor`,
`vtabRefQualifierMatchesName`, `selectStarCoversQualifier`, entry point
`vtabScanOptionsFor`) used by both join paths; the block lives in the new
`internal/execquery/select_vtab_scan_options.go` because `select.go` was at the
1000-line hard cap.

**Diagnosis lesson worth keeping**: the failing assertion *moved* between
rtree-9.2 and rtree-9.3 when extra queries preceded it, and a standalone probe
of the same SQL passed. The variable was not the SQL text but the statement
shape — which columns the projection referenced. Trimming the transpiled test to
the prologue plus the failing block (a throwaway package inside the module, so
`internal/vtab` stays importable) reproduced it in one run.

## Unit 3 — dbpage-250 (write target + empty database)

`UPDATE sqlite_dbpage SET data=zeroblob(4096) WHERE pgno=2 AND schema='aux1'`
must zero the ATTACHed database's page 2, after which
`PRAGMA aux1.integrity_check` is "database disk image is malformed".

Root cause 1: `dbpageVTab.writePage` always wrote `v.sources[0]` (main). C's
`dbpageUpdate` resolves the database from the row's HIDDEN schema column
(`sqlite3FindDbName(argv[4])`), refuses a pgno move ("cannot insert"), requires
exactly one page of data ("bad page value"), and truncates only the named
database. The Go side now mirrors all four (`sourceForRow`, `writePageTo`).

Root cause 2 (found while fixing 1): a database with no committed pages still
produced a `sqlite_dbpage` row, because our TEMP pager lazily holds page 1 at
its own (default) page size. `resetdb-710` writes a 512-byte page 1 over a
512-byte main db, and the unqualified write also targeted the 1024-byte TEMP
page 1 → "bad page value". `sqlite3BtreeLastPage` reports 0 pages for such a
database (`PRAGMA temp.page_count` = 0), so the page source now applies the same
rule the `page_count` pragma does (`internal/exec/vtab_dbpage_source.go`).

## Verification (all units)

- Pure-Go pins, each proven FAILING at the pre-fix tree:
  `frigolite_index_seek_bound_affinity_test.go`,
  `frigolite_vtab_join_column_scope_test.go`,
  `frigolite_dbpage_write_schema_test.go`.
- Targeted testgen green: `affinity2`, `affinity3`, `rtree1`…`rtreeB`,
  `rtreedoc*`, `dbpage`, `dbpagefault`, `dbdata`, `resetdb`.
- `go test ./... -count=1` exit 0; `go test -run TestSOLID_ ./... -count=1`
  exit 0; `go test -tags testgen ./testgen/fts3b/` still green (slice 1).
- 24-shard JSON gate (`tools/run_json_shards.sh` + `tools/check_harness_leaves.sh`)
  after each unit: `current=1002 baseline=1028 NEW=0 STOCHASTIC=0 GONE=26`.
- Quality gate on every touched file: staticcheck OK; the remaining findings
  (`materializeVtabModuleJoin` 24/13, `materializePragmaJoin` 19,
  `buildCombinedRowMap` 18/14, `execSelectFrom` 16/15) are identical at HEAD.
  Note: a *scoped* `gocognit` invocation prints an
  "some calls could not be resolved" note on stderr, which the gate treats as a
  finding; run gocognit over the whole package to tell a real violation from
  that artifact.

## Notes for the next session

- The residue census is now empty. `tools/harness_baseline_leaves.txt` still
  lists the 26 GONE leaves and the five resetdb leaves that fail at HEAD too
  (200/201/320/330/740 — they need `sqlite3_db_config RESET_DB`/restart
  semantics the harness cannot express). `resetdb-300` remains a known flake.
- `internal/exec/vtab_dbpage.go` is 978 lines (soft-cap warning only); the
  page-source adapter now lives in `internal/exec/vtab_dbpage_source.go`.
- `internal/execquery/select_index_seek.go` is 936 lines (soft warning).
- Probe technique that paid off three times: a throwaway module under `/tmp`
  with `replace github.com/pijalu/frigolite => <worktree>` plus the `sqlite3`
  CLI as the oracle; for a package-internal bug, a scratch package *inside* the
  repo (removed afterwards) so `internal/` stays importable.
