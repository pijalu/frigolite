#!/usr/bin/env bash
#
# Pull-request harness smoke gate.
#
# Runs a curated set of key corpus families (tools/harness_smoke_families.txt)
# instead of the whole 1168-family corpus. The result is judged the same way as
# the full gate: the leaf delta against the checked-in baseline decides, so a
# known-failing leaf does not fail the run and a NEW leaf does.
#
# Usage: tools/run_harness_smoke.sh [FAMILIES_FILE]
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

families_file="${1:-tools/harness_smoke_families.txt}"
[ -f "$families_file" ] || { echo "FAIL: no families file: $families_file" >&2; exit 1; }

work="$(mktemp -d "${TMPDIR:-/tmp}/frigolite-smoke.XXXXXX")"
trap 'rm -rf "$work"' EXIT

run_dir="$work/run"
mkdir -p "$run_dir"
log="$run_dir/shard-0.log"
: >"$log"

echo "== build harness test binary =="
go test -c -o "$work/frigolite.test" ./tests

echo "== run key families =="
ran=0
while IFS= read -r family; do
  case "$family" in ''|'#'*) continue ;; esac
  ran=$((ran + 1))
  echo "-- $family"
  FRIGOLITE_TEST="$family" \
    FRIGOLITE_MEM_LIMIT="${FRIGOLITE_MEM_LIMIT:-1500}" \
    "$work/frigolite.test" -test.run '^TestSQLiteSuite$' \
        -test.timeout "${FRIGOLITE_SMOKE_TIMEOUT:-8m}" -test.v >>"$log" 2>&1 || true
done < <(grep -vE '^[[:space:]]*(#|$)' "$families_file")
[ "$ran" -gt 0 ] || { echo "FAIL: no families in $families_file" >&2; exit 1; }

echo "== check leaf delta =="
tools/check_harness_leaves.sh "$run_dir"
echo "Harness smoke: key families agree with the baseline leaf set"
