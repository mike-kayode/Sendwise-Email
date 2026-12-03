#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT

openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:1024 -out "$tmp_dir/key.pem" >/dev/null 2>&1
KUMOMTA_DKIM_DIR="$tmp_dir/dkim" \
KUMOMTA_DKIM_CONFIG_FILE="$tmp_dir/dkim_data.toml" \
  "$repo_root/scripts/kumomta-import-dkim-key.sh" example.test mail "$tmp_dir/key.pem"

test -s "$tmp_dir/dkim/example.test/mail.key"
test "$(stat -f '%Lp' "$tmp_dir/dkim/example.test/mail.key")" = "600"
test "$(stat -f '%Lp' "$tmp_dir/dkim_data.toml")" = "644"
test "$(stat -f '%Lp' "$tmp_dir/dkim")" = "755"
test "$(stat -f '%Lp' "$tmp_dir/dkim/example.test")" = "755"
grep -Fq '[domain."example.test"]' "$tmp_dir/dkim_data.toml"
grep -Fq 'selector = "mail"' "$tmp_dir/dkim_data.toml"
grep -Fq 'headers = ["From","To","Subject","Date","Message-ID","MIME-Version","Content-Type","List-Unsubscribe","List-Unsubscribe-Post"]' \
  "$tmp_dir/dkim_data.toml"

if KUMOMTA_DKIM_DIR="$tmp_dir/dkim" \
  KUMOMTA_DKIM_CONFIG_FILE="$tmp_dir/dkim_data.toml" \
  "$repo_root/scripts/kumomta-import-dkim-key.sh" example.test newer "$tmp_dir/key.pem"; then
  echo "duplicate domain import unexpectedly succeeded" >&2
  exit 1
fi

KUMOMTA_TLS_DIR="$tmp_dir/tls" \
KUMOMTA_INJECT_HOSTNAME=inject.example.test \
  "$repo_root/scripts/provision-kumomta-tls.sh"
openssl x509 -in "$tmp_dir/tls/inject-cert.pem" -noout -text |
  grep -Fq "DNS:inject.example.test"
test "$(stat -f '%Lp' "$tmp_dir/tls/inject-key.pem")" = "600"
test "$(stat -f '%Lp' "$tmp_dir/tls")" = "755"
