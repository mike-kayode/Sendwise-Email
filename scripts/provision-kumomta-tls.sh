#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cert_dir="${KUMOMTA_TLS_DIR:-$repo_root/secrets/kumomta/tls}"
cert_file="$cert_dir/inject-cert.pem"
key_file="$cert_dir/inject-key.pem"
inject_hostname="${KUMOMTA_INJECT_HOSTNAME:-host.docker.internal}"

if [[ ! "$inject_hostname" =~ ^[A-Za-z0-9.-]+$ ]]; then
  echo "KUMOMTA_INJECT_HOSTNAME must be a DNS hostname." >&2
  exit 2
fi

if [ -e "$cert_file" ] || [ -e "$key_file" ]; then
  echo "KumoMTA injection TLS files already exist; refusing to overwrite them." >&2
  exit 1
fi

install -d -m 755 "$cert_dir"
openssl req -x509 -newkey rsa:3072 -sha256 -nodes -days 825 \
  -keyout "$key_file" \
  -out "$cert_file" \
  -subj "/CN=$inject_hostname" \
  -addext "subjectAltName=DNS:$inject_hostname" \
  -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,digitalSignature,keyEncipherment,keyCertSign" \
  -addext "extendedKeyUsage=serverAuth" >/dev/null 2>&1
chmod 600 "$key_file"
chmod 644 "$cert_file"
printf 'Created KumoMTA injection TLS certificate and private key under %s.\n' "$cert_dir"
