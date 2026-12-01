# Residue slice: affinity2-600, rtree1-1100, dbpage — plan and record (2026-12-01)

Goal: close the three residue leaves the reviewed-fix backlog deferred
(`portplan/RESIDUE_CENSUS_2026-11-04.md`), after slice 1 (fts3b, the O(n²) FTS
reload) landed in `97c04d53f`. Each unit below follows the same protocol: read
the SQLite C behaviour at `../sqlite/`, reproduce minimally with a throwaway
probe module, orac the expected values with the `sqlite3` 3.54.0 CLI, fix to
the C structure, pin with a pure-Go test that FAILS at the pre-fix tree, then
re-run the targeted testgen package and the sharded leaf gate.

## Unit 1 — affinity2-600/601 (index-seek bound affinity)

Failure (base `260463990`): `testgen/affinity2` → `affinity2_test.go:360
result mismatch, got [{}], want [1]`. Minimal:

```sql
CREATE TABLE t0(c0 REAL UNIQUE);
INSERT INTO t0(c0) VALUES (3175546974276630385);
SELECT 1 FROM t0 WHERE 3175546974276630385 < c0;   -- pre-fix 0 rows, oracle 1
```

C structure: wherecode.c `codeAllEqualityTerms` (equality keys) and
`updateRangeAffinityStr` (range keys) clear the key's affinity-string entry when
`sqlite3CompareAffinity(...)==SQLITE_AFF_BLOB` or
`sqlite3ExprNeedsNoAffinityChange(pRight, zAff)` (expr.c:3000). The latter:
`aff==BLOB` → true; INTEGER/FLOAT → `aff>=NUMERIC`; STRING → `aff==TEXT &&
!unaryMinus`; BLOB literal → `!unaryMinus`; TK_COLUMN → `aff>=NUMERIC &&
iColumn<0` (rowid).

Plan: carry the bound's source expression on each seek term (`boundExpr`, plus
`boundExpr2` for BETWEEN's high endpoint), decide per key, keep the conversion
otherwise. Files: `internal/execquery/select_index_seek.go`
(`indexSeekAffinityValue`, `seekBoundNeedsNoAffinity`, `stripAffinityWrappers`,
`declaresColumn`).

Oracle evidence (3.54.0): `<`,`<=`,`>`,`>=`, `=`, BETWEEN, TEXT-key numeric
probe, untyped/REAL bound column joins, and a declared column named `rowid`.
Pin: `frigolite_index_seek_bound_affinity_test.go` — pre-fix `got 0, want 1`.

Out of scope (recorded, no regression): the `sqlite3CompareAffinity == BLOB`
clearing rule for BLOB-affine operands.

## Unit 2 — rtree1-1100 (join-operand column use)

Failure: `testgen/rtree1` → `rtree1_test.go:1100 result mismatch, got [0], want
[1600]` (rtree-9.2). Minimal:

```sql
CREATE VIRTUAL TABLE bar USING rtree (id, minX, maxX, minY, maxY);
INSERT INTO bar VALUES(NULL,0,0,0,0),(NULL,1,2,3,4);
CREATE TABLE p(id, minX, maxX, minY, maxY);
INSERT INTO p VALUES(1,0,0,0,0),(2,1,2,3,4);
SELECT count(*) FROM p b1, bar b2 WHERE b1.minX <= b2.maxX;  -- pre-fix 0, oracle 3
SELECT b1.id, b2.maxX FROM p b1, bar b2;                     -- pre-fix 1|NULL, oracle 1|0.0
```

Diagnosis path (recorded because it took several wrong turns): the failure
moved between rtree-9.2 and rtree-9.3 when extra queries preceded it, and an
isolated probe of the same SQL passed — the trigger was not the query text but
the *statement*: a projection mixing an outer-table column with an inner rtree
coordinate column returned NULL. Trimming the transpiled test to the prologue +
rtree-9.1 reproduced it, which pinned the vtab materialization rather than the
jsons.

Root cause: `materializeVtabModuleJoin`/`joinVtabScanOptions` built the scan
options with `vtabScanOptions(s)`, whose `RefColumnNames`/`RefAllColumns` are
collected against the statement's FIRST FROM term, so
`vtabNeededColumns` (exec/vtab_materialize.go) reduced the inner instance to the
wrong columns and the shortened row mapped onto the full column list — the
columns the outer alias did not name became NULL.

C structure: `sqlite3_index_info.colUsed` is per `SrcItem`, from resolve.c's
per-table column markers, not from the statement.

Plan: collect the reference list per FROM term
(`collectVtabRefColsFor`, `selectStarCoversQualifier`,
`vtabRefQualifierMatchesName`, entry point `vtabScanOptionsFor`) and use the
operand's own name/alias in both join paths. Single-table callers keep the old
semantics through `vtabScanOptions(s)`. The block moved to
`internal/execquery/select_vtab_scan_options.go` (select.go was at the
1000-line hard cap).

Oracle evidence: four counts (3/3/2/2) plus the projection rows
`1|0.0|0.0 1|2.0|4.0 2|0.0|0.0 2|2.0|4.0`. Pin:
`frigolite_vtab_join_column_scope_test.go` — pre-fix all four counts 0 and the
projection NULLs.

## Unit 3 — dbpage (write target + integrity detection)

Failure: `testgen/dbpage` → `dbpage_test.go:239` expected `database disk image
is malformed`, got nil (dbpage-250).

Root cause: `dbpageVTab.writePage` always wrote `v.sources[0]` (main), ignoring
the row's HIDDEN `schema` column. `UPDATE sqlite_dbpage SET
data=zeroblob(4096) WHERE pgno=2 AND schema='aux1'` therefore either failed with
`no such page` (main smaller) or corrupted main; aux1's page 2 stayed intact,
so `PRAGMA aux1.integrity_check` correctly said ok.

C structure (src/dbpage.c `dbpageUpdate`): the database comes from
`sqlite3FindDbName(argv[4])` (NULL → main, unknown → "no such schema"); argv[0]
(the old pgno) vs argv[2] mismatch is "cannot insert"; the data must be exactly
one page ("bad page value"); NULL data truncates only the named database, down
to pgno-1 pages.

Plan: `sourceForRow` resolves the schema, `writePageTo` validates pgno/data
against that source, `InsertRow`'s truncate path targets the row's source, and
the UPDATE path rejects a pgno move. File: `internal/vtab/dbpage.go`.

Oracle evidence: the zeroing succeeds, page 2 reads back as 4096 zero bytes,
`PRAGMA aux1.integrity_check` fails with "database disk image is malformed"
("Tree 2 page 2: btreeInitPage() returns error code 11"), main stays ok, and
`INSERT INTO sqlite_dbpage(...) VALUES(...,'nosuch')` → "no such schema" while
an UPDATE whose WHERE selects no row is a silent 0-row no-op. Pin:
`frigolite_dbpage_write_schema_test.go` — pre-fix the UPDATE errors with
`sqlite_dbpage: 4096-byte page is not 1024 bytes` (it wrote main).

## Verification (all three units)

- Targeted testgen: `affinity2`, `affinity3`, `rtree1`…`rtreeB`, `rtreedoc*`,
  `dbpage`, `dbpagefault`, `dbdata` green.
- `go test ./... -count=1` exit 0; `go test -run TestSOLID_ ./... -count=1`
  exit 0.
- 24-shard JSON gate `tools/check_harness_leaves.sh <run_dir>` after each unit:
  `current=1002 baseline=1028 NEW=0 STOCHASTIC=0 GONE=26`.
- Quality gate on every touched file: staticcheck OK; the remaining complexity
  findings (`materializeVtabModuleJoin` 24/13, `materializePragmaJoin` 19,
  `buildCombinedRowMap` 18/14, `execSelectFrom` 16/15, and
  select_join.go's 1231 lines) are identical at HEAD.
