# Plan — WITHOUT ROWID PK metadata collation-aware dedupe (2026-11-30)

## Review snapshot

Current HEAD: `2ebde470b`. Tree clean at goal creation.

Status sources:

- JSON harness gate at HEAD: `current=1015 baseline=1028 NEW=0 STOCHASTIC=0 GONE=13`;
  coverage `67.9%`. Largest baseline families: normalize 46, e_blobopen 30,
  rtree1/skipscan5 26, wal2 25, json101 24, pragma 23, vtab1 21.
- `tools/status/last_run.json` is stale (`2026-10-25`) and its ledger check is
  also stale; a fresh `go run ./tools/status --format json` run is in progress.
- Triage eliminates several apparent large gaps: `normalize` is implemented in
  `internal/normalize`; `json101-24.*` expectations are converter artifacts
  (unresolved Tcl octal escapes `\\173`, `\\042`, `\\133`, `\\175`).

Selected real engine gap: `without_rowid7-2.2a/b` and `2.3a/b`.

Observed from the current coverage-gate log:

```text
PRAGMA index_info(t2);     got [0 0 a]                              want [0 0 a 1 0 a]
PRAGMA index_xinfo(t2);    got [0 0 a 0 nocase 1 1 1 b 0 BINARY 0]
                           want [0 0 a 0 nocase 1 1 0 a 0 BINARY 1 2 1 b 0 BINARY 0]
```

for:

```sql
CREATE TABLE t2(a, b, PRIMARY KEY(a COLLATE nocase, a)) WITHOUT ROWID;
```

Oracle `sqlite3 3.54.0` confirms the expected rows.

## Root cause

`internal/exec/pragma_index.go`:

- `withoutRowidPKColumns` builds the implicit PK index metadata.
- `pkTableLevelColumns` suppresses a repeated PK column whenever the ordinal
  was already seen (`inPK[idx]`).
- SQLite suppresses redundant PK terms only when BOTH the column ordinal and
  the collation match (`build.c:2419-2431` + `isDupColumn` at
  `build.c:2273-2292`). `PRIMARY KEY(a COLLATE nocase, a)` is two distinct
  key terms because the second uses the column's default `BINARY` collation.
- The existing payload-column set must still dedupe by ordinal only
  (`hasColumn` in `build.c:2487-2497`): repeated PK terms of the same column
  still exclude that column from payload.

## Fix

1. Add a collation-aware key-seen set for PK key terms:
   - canonical key = `(column ordinal, lowercased collation, with "" treated
     as BINARY)`.
   - use it in `pkColumnLevelColumns` and `pkTableLevelColumns`.
   - keep the existing ordinal-only `inPK` set for payload exclusion.
2. Keep all result rendering, seqno numbering, collation defaulting, and
   table-valued `pragma_index_*` paths unchanged. Both paths already call
   `execPragmaIndexInfo`, so one fix covers all four failing leaves.
3. Add native regression `TestNativePragmaIndexInfoWithoutRowidDifferentCollations`
   in `frigolite_p5_pragma_test.go`:
   - assert `PRAGMA index_info(t2)` rows exactly.
   - assert `PRAGMA index_xinfo(t2)` rows exactly.
   - assert `pragma_index_xinfo('t2')` table-valued form matches.
   - preserve `TestNativePragmaIndexXInfoDeduplicatesWithoutRowidPrimaryKey`
     for same-collation duplicates.
4. Run focused harness `without_rowid7` and `without_rowid6`; run the prior
   dedupe pin; run internal exec package; full harness leaf delta; SOLID;
   build/vet/gofmt; quality gate on changed non-test file.
5. Record result in this plan, write a handoff, update `TODO.md`, record the
   corrected `isDupColumn` rule in `.agents/lessons_learned.md`, then commit.

## Verification record

Fresh status review (2026-11-30): `1363` testgen packages, `1033` pass,
`40` fail, `290` skipped; no flips vs checked-in cached baseline. Selected gap:
`without_rowid7` generated package + four JSON leaves. Triage rejected the
larger `normalize` and `json101-24.*` counts as already-implemented/converter
artifacts.

RED: focused harness `FRIGOLITE_TEST=without_rowid7` failed all four leaves
with the got/want rows above (`/tmp/wr7-red-harness.log`).

GREEN after fix:

- native pins: new
  `TestNativePragmaIndexInfoWithoutRowidDifferentCollations` and existing
  `TestNativePragmaIndexXInfoDeduplicatesWithoutRowidPrimaryKey` both pass.
- `FRIGOLITE_TEST=without_rowid7` focused harness: PASS.
- `go test -tags testgen ./testgen/without_rowid7/ -count=1`: PASS.
- `go test ./internal/exec/ -count=1`: PASS.
- broader `FRIGOLITE_TEST=without_rowid` group: 0 NEW leaves, 4 GONE
  (exactly the fixed `without_rowid7-2.2a/b`, `2.3a/b`).
- `bash tools/run_coverage_gate.sh`: `harness leaves: current=1011
  baseline=1028 NEW=0 STOCHASTIC=0 GONE=17`; coverage `67.9%`.
- `bash tools/quality_gate.sh internal/exec/pragma_index.go`: staticcheck,
  gocognit, gocyclo, file size all OK.
- `go build ./...`, `go vet ./...`, `go test -run TestSOLID_ ./...`,
  `gofmt -l`, `git diff --check`: clean.

Decision: keep `tools/harness_baseline_leaves.txt` unchanged; GONE leaves are
the expected ratchet signal, matching prior units.
