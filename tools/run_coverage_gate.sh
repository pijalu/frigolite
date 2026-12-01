#!/usr/bin/env bash
#
# Coverage gate for the root JSON harness. The harness is sharded so a single
# go test process does not hit the 10m timeout; per-shard binary coverage data
# is merged back into one text profile before the absolute 60% coverage
# threshold is applied.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

work="$(mktemp -d "${TMPDIR:-/tmp}/frigolite-coverage.XXXXXX")"
trap 'rm -rf "$work"' EXIT

echo "== build sharded root coverage binary =="
# `tests/` holds only _test.go files, so a bare `-cover` would instrument zero
# statements ("coverage: [no statements]") and upload no coverdata. Instrument
# the engine package explicitly, which is what the pre-move root gate measured.
go test -c -covermode=set -cover -coverpkg=github.com/pijalu/frigolite \
  -o "$work/frigolite.test" ./tests

echo "== run sharded JSON harness with coverage =="
set +e
# Many single-threaded shard processes each spin up 12 Go GC workers; cap the
# per-process parallelism so the coverage gate stays under CI time budgets.
GOMAXPROCS=2 FRIGOLITE_COVERDATA=1 FRIGOLITE_SHARD_QUIET=1 \
  FRIGOLITE_SHARD_TIMEOUT="${FRIGOLITE_SHARD_TIMEOUT:-30m}" \
  bash tools/run_json_shards.sh "$work/frigolite.test" 16 2>&1 | tee "$work/runner.log"
runner_status=${PIPESTATUS[0]}
set -e
echo "runner status=$runner_status (known baseline leaves are expected)"
run_dir="$(sed -n 's/^run_dir=//p' "$work/runner.log" | tail -n 1)"
tools/check_harness_leaves.sh "$run_dir"

echo "== merge shard coverage =="
cover_dirs=$(printf '%s,' "$run_dir"/shard-*/coverdata)
cover_dirs=${cover_dirs%,}
mkdir -p "$work/merged"
go tool covdata merge -i="$cover_dirs" -o="$work/merged"
go tool covdata textfmt -i="$work/merged" -o="$work/root.out"

echo "== coverage for selected packages =="
# These packages have no slow TestC* tests (the ^Test[^C] filter exists for
# the root package's long-running tests), so include every native test here.
go test -timeout 30m -covermode=set -coverprofile="$work/other.out" \
  ./frigodb/ ./internal/storage/ ./internal/util/

awk 'FNR == 1 && NR != 1 { next } { print }' \
  "$work/root.out" "$work/other.out" >"$work/coverage.out"

go tool cover -func="$work/coverage.out"
cov="$(go tool cover -func="$work/coverage.out" | awk '$1 == "total:" { gsub(/%/, "", $3); print $3 }')"
if [ -z "$cov" ]; then
    echo "FAIL: no coverage data" >&2
    exit 1
fi
threshold=60.0
if awk "BEGIN {exit !($cov < $threshold)}"; then
    echo "FAIL: coverage $cov% < threshold $threshold%" >&2
    exit 1
fi
echo "Coverage: $cov% (threshold $threshold%)"
