#!/usr/bin/env bash
set -euo pipefail

if [ "$#" -ne 3 ]; then
  echo "Usage: $0 <domain> <selector> <downloaded-private-key.pem>" >&2
  exit 2
fi

domain="$1"
selector="$2"
key_file="$3"
if [[ ! "$domain" =~ ^([a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?\.)+[a-zA-Z]{2,63}$ ]]; then
  echo "Domain must be a DNS hostname." >&2
  exit 2
fi
if [[ ! "$selector" =~ ^[a-zA-Z0-9_-]{1,63}$ ]]; then
  echo "Selector may contain only letters, digits, underscores, and hyphens." >&2
  exit 2
fi
if [ ! -f "$key_file" ]; then
  echo "The downloaded private-key file does not exist." >&2
  exit 1
fi
if ! openssl pkey -in "$key_file" -noout >/dev/null 2>&1; then
  echo "The downloaded file is not a valid PEM private key." >&2
  exit 1
fi

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
dkim_dir="${KUMOMTA_DKIM_DIR:-$repo_root/secrets/kumomta/dkim}"
dkim_config="${KUMOMTA_DKIM_CONFIG_FILE:-$repo_root/secrets/kumomta/dkim_data.toml}"
domain_dir="$dkim_dir/$domain"
domain_block="[domain.\"$domain\"]"

install -d -m 755 "$domain_dir" "$(dirname "$dkim_config")"
if [ -f "$dkim_config" ] && grep -Fq "$domain_block" "$dkim_config"; then
  echo "A KumoMTA DKIM selector is already configured for this domain." >&2
  exit 1
fi

install -m 600 "$key_file" "$domain_dir/$selector.key"
touch "$dkim_config"
chmod 644 "$dkim_config"
printf '\n%s\nselector = "%s"\nheaders = ["From","To","Subject","Date","Message-ID","MIME-Version","Content-Type","List-Unsubscribe","List-Unsubscribe-Post"]\n' \
  "$domain_block" "$selector" >> "$dkim_config"
printf 'Installed DKIM key for %s with selector %s.\n' "$domain" "$selector"
