# Handoff — WITHOUT ROWID PK metadata collation-aware dedupe (COMPLETE, 2026-11-30)

## Status

Complete at unit end. Base HEAD `2ebde470b`; unit commit follows plan
`portplan/PLAN_2026-11-30_WITHOUT_ROWID_PK_METADATA.md`.

## Request and review

User asked: review current Frigolite/SQLite status, review gaps, plan fixes,
and execute using goals.

Fresh review evidence:

- testgen status: 1363 packages, 1033 pass, 40 fail, 290 skipped, 0 not run;
  no flips vs cached baseline (fresh report at `/tmp/frigo-status-current.json`).
- JSON harness gate at base: `current=1015 baseline=1028 NEW=0`; coverage
  67.9%.
- Baseline largest families: normalize 46, e_blobopen 30, rtree1/skipscan5 26,
  wal2 25, json101 24, pragma 23, vtab1 21.
- Triage: `normalize` is already implemented in `internal/normalize`;
  `json101-24.*` is a converter artifact (unresolved Tcl octal escapes).
- Selected real engine gap: `without_rowid7` generated package and four JSON
  leaves (`2.2a/b`, `2.3a/b`).

## Root cause

`internal/exec/pragma_index.go` deduplicated WITHOUT ROWID PK terms by column
ordinal only. C's `isDupColumn` (`../sqlite/src/build.c:2273-2292`) requires
both ordinal and collation to match. Therefore:

```sql
CREATE TABLE t2(a, b, PRIMARY KEY(a COLLATE nocase, a)) WITHOUT ROWID;
```

must report two key terms for column `a`: NOCASE and BINARY. Frigolite reported
one. Payload exclusion still uses ordinal-only `hasColumn`
(`build.c:2487-2497`), so `b` is the only payload column.

Oracle `sqlite3 3.54.0` confirmed expected `index_info` and `index_xinfo`.

## Change

- `internal/exec/pragma_index.go`
  - added `pkTermKey{col, coll}` and `newPKTermKey` (empty collation → BINARY,
    lowercase for case-insensitive collation-name comparison);
  - PK key-term dedupe now uses the collation-aware key;
  - ordinal-only `inPK` set retained solely for payload exclusion;
  - result rendering and both direct/table-valued pragma paths unchanged.
- `frigolite_p5_pragma_test.go`
  - added
    `TestNativePragmaIndexInfoWithoutRowidDifferentCollations` covering
    `PRAGMA index_info`, `PRAGMA index_xinfo`, and
    `SELECT * FROM pragma_index_xinfo('t2')`;
  - existing same-collation dedupe pin retained.

## Verification

- RED focused harness failed all four leaves before edit.
- Native pins + `internal/exec` + generated `testgen/without_rowid7` green.
- Broader `FRIGOLITE_TEST=without_rowid` group: 0 NEW, 4 GONE.
- Full gate: `current=1011 baseline=1028 NEW=0 STOCHASTIC=0 GONE=17`,
  coverage 67.9%.
- `tools/quality_gate.sh` on changed non-test file, `go build ./...`,
  `go vet ./...`, `go test -run TestSOLID_ ./...`, `gofmt -l`,
  `git diff --check`: green.

## Restart point

No in-flight work. Remaining functional backlog stays in
`tools/harness_baseline_leaves.txt` (1011 current leaves). Next review pass
should triage large stale/converter clusters before engine work; confirmed
live clusters include the 40 testgen fail packages listed in
`/tmp/frigo-status-current.json`. Performance gaps remain as recorded in
`TODO.md`; functional-first policy still applies.
