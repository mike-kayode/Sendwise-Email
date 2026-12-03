#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

if [ "${CAMPAIGN_TRANSPORT:-stalwart}" != "kumomta" ]; then
  exit 0
fi
if [ "$EUID" -ne 0 ]; then
  echo "Run KumoMTA permission provisioning as root (for example: sudo -E $0)." >&2
  exit 1
fi

resolve_path() {
  case "$1" in
    /*) printf '%s\n' "$1" ;;
    *) printf '%s/%s\n' "$repo_root" "$1" ;;
  esac
}

token_file="$(resolve_path "${KUMOMTA_INJECT_TOKEN_FILE:-./secrets/kumomta/inject-token}")"
webhook_file="$(resolve_path "${KUMOMTA_WEBHOOK_SECRET_FILE:-./secrets/kumomta/webhook-secret}")"
cert_file="$(resolve_path "${KUMOMTA_INJECT_CERT_FILE:-./secrets/kumomta/tls/inject-cert.pem}")"
key_file="$(resolve_path "${KUMOMTA_INJECT_KEY_FILE:-./secrets/kumomta/tls/inject-key.pem}")"
dkim_config="$(resolve_path "${KUMOMTA_DKIM_CONFIG_FILE:-./secrets/kumomta/dkim_data.toml}")"
dkim_dir="$(resolve_path "${KUMOMTA_DKIM_DIR:-./secrets/kumomta/dkim}")"

for path in "$token_file" "$webhook_file" "$cert_file" "$key_file" "$dkim_config"; do
  [ -f "$path" ] || {
    echo "KumoMTA permission provisioning requires file: $path" >&2
    exit 1
  }
done
[ -d "$dkim_dir" ] || {
  echo "KumoMTA DKIM directory does not exist: $dkim_dir" >&2
  exit 1
}

for path in "$token_file" "$webhook_file" "$key_file"; do
  chown 999:999 "$path"
  chmod 600 "$path"
done
chown 999:999 "$cert_file"
chmod 644 "$cert_file"
chown 999:999 "$dkim_config"
chmod 644 "$dkim_config"

chown 999:999 "$dkim_dir"
find "$dkim_dir" -type d -exec chown 999:999 {} +
find "$dkim_dir" -type d -exec chmod 755 {} +
find "$dkim_dir" -type f -exec chown 999:999 {} +
find "$dkim_dir" -type f -exec chmod 600 {} +

printf 'KumoMTA secret ownership and DKIM permissions configured for uid:gid 999:999.\n'
