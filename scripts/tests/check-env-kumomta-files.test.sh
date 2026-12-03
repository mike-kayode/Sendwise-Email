#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT

printf 'CAMPAIGN_TRANSPORT=kumomta\n' > "$tmp_dir/.env"
if SENDWISE_ENV_FILE="$tmp_dir/.env" "$repo_root/scripts/check-env.sh" --no-local \
  >"$tmp_dir/output" 2>&1; then
  echo "check-env unexpectedly accepted KumoMTA without declared FILE variables" >&2
  exit 1
fi
grep -Fq 'KUMOMTA_INJECT_TOKEN_FILE must be declared' "$tmp_dir/output"
echo "check-env rejects missing KumoMTA FILE variable declarations."
