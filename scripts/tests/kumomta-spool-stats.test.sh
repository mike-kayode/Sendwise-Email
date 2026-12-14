#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT

for shard in 00 80 ff; do
  mkdir -p "$tmp_dir/data/$shard"
done
for index in 1 2; do : > "$tmp_dir/data/00/message-$index"; done
: > "$tmp_dir/data/80/message-1"
for index in 1 2 3; do : > "$tmp_dir/data/ff/message-$index"; done

output="$("$repo_root/scripts/kumomta-spool-stats.sh" "$tmp_dir/data" 500)"
grep -Fq 'Estimated queued messages: 512' <<<"$output"
grep -Fq 'WARNING: estimate exceeds configured threshold (500)' <<<"$output"

output="$("$repo_root/scripts/kumomta-spool-stats.sh" "$tmp_dir/data" 600)"
grep -Fq 'Estimated queued messages: 512' <<<"$output"
if grep -Fq 'WARNING:' <<<"$output"; then
  echo "unexpected warning below threshold" >&2
  exit 1
fi

if "$repo_root/scripts/kumomta-spool-stats.sh" "$tmp_dir/data" 0 >/dev/null 2>&1; then
  echo "accepted a zero warning threshold" >&2
  exit 1
fi
