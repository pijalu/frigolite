# Handover 2026-11-29 — coverage ratchet closed at 67.9% / literal 60% gate

## State: COMPLETE

The checked-in 48.3% coverage ratchet is gone. `tools/run_coverage_gate.sh`
and `tools/merge_coverage_gate.sh` both enforce a literal `threshold=60.0`.
`tools/coverage_baseline.txt` is deleted. The required verify command
`bash tools/run_coverage_gate.sh` exits 0 and prints:

```
runner status=1 (known baseline leaves are expected)
harness leaves: current=1015 baseline=1028 NEW=0 STOCHASTIC=0 GONE=13
Coverage: 67.9% (threshold 60.0%)
```

Full gate wall time ~171s (was >300s). No engine code was changed.

## What changed and why

1. **Gate test filter** — both gates inherited `-run '^Test[^C]'` from the
   root-package race gate. In `frigodb`/`internal/storage`/`internal/util`
   that silently excluded every fast `TestC*` test (`TestCompareValues`,
   `TestCRC32`, `TestCell*`, `TestCompileRegexp*`); util's entire `compare.go`
   showed 0% while its tests were green. Those packages have no slow `TestC*`
   tests, so both gates now run all their tests (still ~0.4s).

2. **Native tests for uncovered paths** (new files, behavior-asserted):
   - `internal/util/util_extra_test.go`: SQLite REAL/value rendering,
     affinity classes (int/real/text/numeric/zero-blob edges), ASCII fold
     helpers, `LookupUpperASCII` (ASCII/long/non-ASCII), CRC-32 IEEE vector,
     regexp \u escapes / class validation / repeat-count message.
     util 48.1% → 82.6%.
   - `internal/storage/storage_extra_test.go`: `DecodeRecordPrefix`,
     `ParseRecordHeader`, both `DecodeRecordValuesFromTypes` forms,
     all integer serial types + float/zero/one, `EncodeValueSize`, cell-size
     check per page type (valid + malformed + overflow), cell encode/decode
     round-trip. storage 68.1% → 86.7%.
   - `frigodb/driver_extra_test.go`: direct Conn/Tx/Stmt/Result/Rows methods,
     placeholder state machine (?/$N/quotes/comments), escapeSQL, closed-conn
     errors, comment copy helpers. frigodb 55.7% → 93.2%.
   - Combined selected-package profile: 86.4%; root harness profile 54.0%;
     merged total 67.9% (2363/3484 statements).

3. **Gate runtime fix** — `tools/run_json_shards.sh` heartbeat slept 300s;
   `kill`+`wait` on that subshell blocked until the child woke, so the gate
   sat idle after all shards finished. Changed to `sleep 5`. Added opt-in
   `FRIGOLITE_SHARD_QUIET` (go test still emits `--- FAIL:` leaves, which is
   all `check_harness_leaves.sh` reads). Coverage gate runs 16 shards with
   `GOMAXPROCS=2` to split the heavy `vacuummem`/`alterdropcol`/`changes`
   families without oversubscribing the 12-core host. CI's separate 48-way
   shard + merge path is untouched by the local count.

## Verification evidence

- `bash tools/run_coverage_gate.sh` → EXIT=0, real 16-shard coverdata
  merged to 67.9%, leaf NEW=0, 2m51s wall.
- `go build ./...`, `go vet ./frigodb/ ./internal/storage/ ./internal/util/`,
  `staticcheck ./frigodb/ ./internal/storage/ ./internal/util/` (exit 0 —
  the deprecated `driver.Stmt.Exec/Query` calls are made through the concrete
  `*frigoliteStmt` to avoid new SA1019), `go test -run TestSOLID_ ./...`,
  `go test -count=1 ./frigodb/ ./internal/storage/ ./internal/util/` all green.
- Shell syntax: `bash -n` on both gates.

## Decisions / constraints

- No engine code or behavior changed; only tests + gate scripts.
- No blanket staticcheck suppressions; the two SA1019 hits were removed by
  testing the concrete driver type.
- `isHex4` has a 4-byte precondition guarded by its caller; the test respects
  it rather than hardening the function (no unrelated engine change).
- `copyMultiLineComment` leaves the final byte of an unterminated comment
  unconsumed; the test pins current behavior, not a "fix".

## Residual risk / next steps

- Coverage headroom is 7.9 points. A future engine change that adds many
  statements without native tests would narrow it; keep the three measured
  packages' native tests current.
- CI's `tools/merge_coverage_gate.sh` now uses the same literal 60.0 and
  unfiltered native-test invocation, but its 48-shard merge path has not been
  exercised locally (no CI artifacts available). It shares the identical
  tail logic that was verified in the standalone gate.
- The harness leaf baseline still lists 1028 leaves; 13 are GONE (pre-existing
  fixes), none NEW. No baseline was relaxed to make this goal pass.
