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

cover_shards=()
cover_dirs=()
cover_attempts=()

# Identify the shard a coverdata file belongs to, from the path itself.
#
# CI downloads each artifact into its own directory named after it
# (`coverage-coverdata-<shard>-<run_id>-<attempt>`), and because the upload
# path is a glob over `<...>/coverdata/*` the files land directly in that
# directory. Local runs instead produce `artifacts/coverage-shard-<n>/coverdata`.
# Walking the path components backwards keeps both layouts working without
# encoding either one in the caller. On success prints "<shard> <attempt>".
shard_of_path() {
  local file=$1 label shard attempt i
  local -a parts=()
  IFS=/ read -r -a parts <<<"$file"
  i=$((${#parts[@]} - 1))
  while ((i >= 0)); do
    label=${parts[$i]}
    shard=$(printf '%s' "$label" | sed -n 's/^coverage-coverdata-\([0-9]\{1,\}\)-.*/\1/p')
    if [ -n "$shard" ]; then
      attempt=$(printf '%s' "$label" | sed -n 's/^coverage-coverdata-[0-9]\{1,\}-[0-9]\{1,\}-\([0-9]\{1,\}\)$/\1/p')
      printf '%s %s\n' "$shard" "${attempt:-1}"
      return 0
    fi
    shard=$(printf '%s' "$label" | sed -n 's/^coverage-shard-\([0-9]\{1,\}\)$/\1/p')
    if [ -n "$shard" ]; then
      printf '%s %s\n' "$shard" 1
      return 0
    fi
    i=$((i - 1))
  done
  return 1
}

while IFS= read -r -d '' file; do
  dir="$(dirname "$file")"
  # `rerun-failed-jobs` re-uploads a shard under a higher attempt, so several
  # directories can describe the same shard. Keep the highest attempt.
  parsed=$(shard_of_path "$file") || continue
  shard=${parsed%% *}
  attempt=${parsed##* }
  slot=-1
  i=0
  while ((i < ${#cover_dirs[@]})); do
    if [ "${cover_shards[$i]}" = "$shard" ]; then slot=$i; break; fi
    i=$((i + 1))
  done
  if ((slot >= 0)); then
    ((attempt > cover_attempts[slot])) || continue
    cover_dirs[slot]="$dir"
    cover_attempts[slot]=$attempt
  else
    cover_shards+=("$shard")
    cover_dirs+=("$dir")
    cover_attempts+=("$attempt")
  fi
done < <(find "$artifact_root" -type f \( -name 'covmeta.*' -o -name '*.covmeta' \) -print0)
if ((${#cover_dirs[@]} != 48)); then
  echo "FAIL: expected coverdata for 48 shards, got ${#cover_dirs[@]} under $artifact_root" >&2
  if ((${#cover_dirs[@]} == 0)); then
    echo "hint: an instrumented package with no statements uploads no coverdata —" >&2
    echo "      check that the shards build with -coverpkg (see tools/run_coverage_shard.sh)" >&2
  fi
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
