#!/usr/bin/env bash
set -euo pipefail

usage() {
  printf 'Usage: %s <data-spool-directory> [warning-threshold]\n' "$0" >&2
}

if [[ $# -lt 1 || $# -gt 2 ]]; then
  usage
  exit 2
fi

spool_root="$1"
threshold="${2:-1000000}"
if [[ ! "$threshold" =~ ^[0-9]+$ ]] || (( threshold < 1 )); then
  printf 'warning threshold must be a positive integer\n' >&2
  exit 2
fi
if [[ ! -d "$spool_root" ]]; then
  printf 'data spool directory does not exist\n' >&2
  exit 1
fi

# Three of the 256 two-hex-digit hash shards are sampled; never walk the spool.
sample_total=0
for shard in 00 80 ff; do
  shard_dir="$spool_root/$shard"
  if [[ ! -d "$shard_dir" ]]; then
    printf 'expected spool shard is missing: %s\n' "$shard" >&2
    exit 1
  fi
  count="$(ls -f "$shard_dir" | awk '$0 != "." && $0 != ".." && NF { count++ } END { print count + 0 }')"
  sample_total=$((sample_total + count))
done

estimate=$((sample_total * 256 / 3))
printf 'Estimated queued messages: %s (sampled shards 00, 80, ff; 256 shards total)\n' "$estimate"
if (( estimate > threshold )); then
  printf 'WARNING: estimate exceeds configured threshold (%s)\n' "$threshold"
fi
