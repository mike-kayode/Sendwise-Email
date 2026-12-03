#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=../lib/kumomta-webhook-signature.sh
source "$repo_root/scripts/lib/kumomta-webhook-signature.sh"

tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT

secret="integration-secret"
timestamp="1700000000"
body='[{"type":"SendwiseDeploySmoke"}]'
printf '%s' "$body" > "$tmp_dir/body.json"
printf '%s.%s' "$timestamp" "$body" > "$tmp_dir/expected-payload"

signature="$(kumomta_webhook_sign_file "$secret" "$timestamp" "$tmp_dir/body.json" "$tmp_dir/signed-payload")"
expected_signature="1f611bc4c0e0281501783aee0e79034e09e68c13275ef25e6d97d98265c063b2"

test "$signature" = "$expected_signature"
cmp -s "$tmp_dir/expected-payload" "$tmp_dir/signed-payload"
