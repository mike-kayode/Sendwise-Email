#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT

for name in inject-token webhook-secret inject-cert inject-key dkim-config; do
  : > "$tmp_dir/$name"
done

for transport in stalwart kumomta; do
  env_file="$tmp_dir/$transport.env"
  cp "$root/.env.example" "$env_file"
  cat >> "$env_file" <<EOF
CAMPAIGN_TRANSPORT=$transport
APP_ENV=development
SERVICE_TOKEN=ci-test-service-token
JWT_SECRET=ci-test-jwt-secret
POSTGRES_PASSWORD=ci-test-postgres-password
DKIM_ENCRYPTION_KEY=ci-test-dkim-encryption-key
IDENTITY_URL=http://identity:8080
API_BASE_URL=http://localhost:8080
APP_BASE_URL=http://localhost
SMTP_ADDR=mailpit:1025
SMTP_HOST=mailpit
SMTP_TLS_MODE=none
SMTP_FROM=hello@example.test
SMTP_POOL_SIZE=10
BOUNCE_DOMAIN=bounces.example.test
STALWART_HOSTNAME=mail.example.test
WEBHOOK_SECRET=ci-test-webhook-secret-123456789012345
KUMOMTA_INJECT_TOKEN=ci-test-injection-token-123456789012345
KUMOMTA_EGRESS_IPV4_SOURCE=192.0.2.10
KUMOMTA_INJECT_URL=https://host.docker.internal:8000/api/inject/v1
KUMOMTA_INJECT_TOKEN_FILE=$tmp_dir/inject-token
KUMOMTA_WEBHOOK_SECRET_FILE=$tmp_dir/webhook-secret
KUMOMTA_INJECT_CERT_FILE=$tmp_dir/inject-cert
KUMOMTA_INJECT_KEY_FILE=$tmp_dir/inject-key
KUMOMTA_DKIM_CONFIG_FILE=$tmp_dir/dkim-config
EOF
  echo "check-env ($transport):"
  SENDWISE_ENV_FILE="$env_file" "$root/scripts/check-env.sh" --no-local
done
