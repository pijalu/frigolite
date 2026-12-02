#!/usr/bin/env bash
#
# Native race tests in bounded shards. One go test invocation over all packages
# exceeds the 30m go-test timeout on CI runners; each shard stays below it.
#
# Usage:
#   run_native_race_shards.sh              run every shard sequentially (local)
#   run_native_race_shards.sh --list       print the shard patterns, one per line
#   run_native_race_shards.sh --shard N    run shard N only (CI matrix mode)
#
# CI runs one shard per job (--shard N via a matrix) so the tier's wall time is
# the slowest pattern instead of their sum: the serial run was the Long gate's
# critical path at ~28 min.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

shards=(
  '^TestA'
  '^TestB[a-su-z]'
  '^TestB[Tt]'
  '^TestC'
  '^Test[D-F]'
  '^Test[G-M]'
  '^Test[N-O]'
  '^TestP'
  '^Test[Q-T]'
  '^Test[U-Z]'
)

run_shard() {
  local pattern="$1"
  echo "== race shard $pattern =="
  FRIGOLITE_TEST=__none__ go test -timeout 30m -race -count=1 -run "$pattern" ./...
}

case "${1:-}" in
  --list)
    printf '%s\n' "${shards[@]}"
    exit 0
    ;;
  --shard)
    index="${2:?usage: $0 --shard N}"
    if [ "$index" -lt 0 ] || [ "$index" -ge "${#shards[@]}" ]; then
      echo "shard index out of range: $index (0..$((${#shards[@]} - 1)))" >&2
      exit 2
    fi
    run_shard "${shards[$index]}"
    exit $?
    ;;
  "")
    for pattern in "${shards[@]}"; do
      run_shard "$pattern"
    done
    ;;
  *)
    echo "unknown argument: $1" >&2
    exit 2
    ;;
esac
