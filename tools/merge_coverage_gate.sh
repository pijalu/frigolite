#!/usr/bin/env bash
#
# Merge per-shard coverdata uploaded by tools/run_coverage_shard.sh, then
# apply the same absolute 60% coverage threshold as the standalone gate.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

artifact_root="${1:?usage: merge_coverage_gate.sh ARTIFACT_ROOT}"
[ -d "$artifact_root" ] || { echo "FAIL: no artifact root: $artifact_root" >&2; exit 1; }

work="$(mktemp -d "${TMPDIR:-/tmp}/frigolite-cov-merge.XXXXXX")"
trap 'rm -rf "$work"' EXIT

cover_dirs=()
while IFS= read -r -d '' file; do
  dir="$(dirname "$file")"
  seen=0
  for existing in ${cover_dirs[@]+"${cover_dirs[@]}"}; do
    if [ "$existing" = "$dir" ]; then seen=1; break; fi
  done
  if ((seen == 0)); then cover_dirs+=("$dir"); fi
done < <(find "$artifact_root" -type f \( -name 'covmeta.*' -o -name '*.covmeta' \) -print0)
if ((${#cover_dirs[@]} != 48)); then
  echo "FAIL: expected 48 coverdata directories, got ${#cover_dirs[@]} under $artifact_root" >&2
  exit 1
fi

echo "== merge shard coverage =="
mkdir -p "$work/merged"
joined=$(IFS=,; printf '%s' "${cover_dirs[*]}")
go tool covdata merge -i="$joined" -o="$work/merged"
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
