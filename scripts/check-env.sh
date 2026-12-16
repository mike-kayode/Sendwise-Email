#!/usr/bin/env bash
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

python3 "$ROOT/scripts/check-compose-env.sh"

# Validates the effective environment (values are never printed, only names).
#
# Usage:
#   scripts/check-env.sh              # .env plus local overrides from .env.local
#   scripts/check-env.sh --no-local   # .env only (what a server sees)
#
# SENDWISE_ENV_FILE overrides the .env path, matching scripts/deploy.sh.
STRICT=0
case "${1:-}" in
  "") ;;
  --no-local|--production) STRICT=1 ;;
  *) echo "usage: $0 [--no-local]" >&2; exit 2 ;;
esac

ENV_FILE="${SENDWISE_ENV_FILE:-$ROOT/.env}"
[ -f "$ENV_FILE" ] || { echo "missing $ENV_FILE" >&2; exit 1; }

set -a
# shellcheck disable=SC1090
. "$ENV_FILE"
if [ "$STRICT" -eq 0 ] && [ -f "$ROOT/.env.local" ]; then
  # shellcheck disable=SC1090
  . "$ROOT/.env.local"
fi
set +a
CONTACT_NOTIFY_EMAIL="${CONTACT_NOTIFY_EMAIL:-}"
if [ -n "$CONTACT_NOTIFY_EMAIL" ] &&
  [[ ! "$CONTACT_NOTIFY_EMAIL" =~ ^[^[:space:]@]+@[^[:space:]@]+$ ]]; then
  echo "CONTACT_NOTIFY_EMAIL must be a valid email address or empty to disable notifications" >&2
  exit 1
fi

ENV_NAME="${APP_ENV:-development}"
if [ -z "${SMTP_TLS_MODE:-}" ]; then
  case "$ENV_NAME" in
    production|staging) SMTP_TLS_MODE=starttls ;;
    *) SMTP_TLS_MODE=none ;;
  esac
fi

case "$SMTP_TLS_MODE" in
  none|starttls|tls) ;;
  *)
    echo "SMTP_TLS_MODE must be none, starttls, or tls" >&2
    exit 1
    ;;
esac

TRANSACTIONAL_ENABLED="${TRANSACTIONAL_ENABLED:-false}"
TRANSACTIONAL_SMTP_ENABLED="${TRANSACTIONAL_SMTP_ENABLED:-false}"
case "$TRANSACTIONAL_ENABLED" in
  true|false) ;;
  *) echo "TRANSACTIONAL_ENABLED must be true or false" >&2; exit 1 ;;
esac
case "$TRANSACTIONAL_SMTP_ENABLED" in
  true|false) ;;
  *) echo "TRANSACTIONAL_SMTP_ENABLED must be true or false" >&2; exit 1 ;;
esac
if [ "$TRANSACTIONAL_SMTP_ENABLED" = "true" ]; then
  [ "$TRANSACTIONAL_ENABLED" = "true" ] || {
    echo "TRANSACTIONAL_SMTP_ENABLED requires TRANSACTIONAL_ENABLED=true" >&2
    exit 1
  }
  [ -n "${TRANSACTIONAL_SMTP_HOSTNAME:-}" ] || {
    echo "TRANSACTIONAL_SMTP_HOSTNAME is required when transactional SMTP is enabled" >&2
    exit 1
  }
fi

validate_positive_integer() {
  local name="$1"
  local value="${!name:-}"
  [ -z "$value" ] && return 0
  [[ "$value" =~ ^[0-9]+$ ]] && [ "$value" -gt 0 ] || {
    echo "$name must be a positive integer" >&2
    exit 1
  }
}
for name in \
  KUMOMTA_MAX_CONCURRENCY \
  KUMOMTA_GLOBAL_MESSAGES_PER_MINUTE \
  KUMOMTA_DAILY_VOLUME_CAP \
  TRANSACTIONAL_MAX_RETRY_HOURS \
  TRANSACTIONAL_REQUESTS_PER_SECOND \
  TRANSACTIONAL_DAILY_LIMIT \
  TRANSACTIONAL_MONTHLY_LIMIT \
  TRANSACTIONAL_MAX_RECIPIENTS \
  TRANSACTIONAL_MAX_MESSAGE_BYTES \
  TRANSACTIONAL_WORKER_CONCURRENCY \
  TRANSACTIONAL_SMTP_POOL_SIZE \
  TRANSACTIONAL_MINIMUM_SAMPLE_SIZE; do
  validate_positive_integer "$name"
done
case "${KUMOMTA_PREFER_IPV6:-true}" in
  true|false) ;;
  *) echo "KUMOMTA_PREFER_IPV6 must be true or false" >&2; exit 1 ;;
esac
campaign_transport="${CAMPAIGN_TRANSPORT:-stalwart}"
if [ "$campaign_transport" = "kumomta" ]; then
  while IFS= read -r name; do
    [ -n "$name" ] || continue
    if ! grep -Eq "^${name}=" "$ENV_FILE"; then
      echo "$name must be declared in $ENV_FILE when CAMPAIGN_TRANSPORT=kumomta" >&2
      exit 1
    fi
  done < <(grep -E '^KUMOMTA_[A-Z0-9_]*_FILE=' "$ROOT/.env.example" | cut -d= -f1)
fi
case "$campaign_transport" in
  stalwart) ;;
  kumomta)
    [ -n "${KUMOMTA_INJECT_URL:-}" ] || {
      echo "KUMOMTA_INJECT_URL is required when CAMPAIGN_TRANSPORT=kumomta" >&2
      exit 1
    }
    [ -n "${KUMOMTA_INJECT_TOKEN:-}" ] || {
      echo "KUMOMTA_INJECT_TOKEN is required when CAMPAIGN_TRANSPORT=kumomta" >&2
      exit 1
    }
    [ "${#KUMOMTA_INJECT_TOKEN}" -ge 32 ] || {
      echo "KUMOMTA_INJECT_TOKEN must contain at least 32 characters" >&2
      exit 1
    }
    [[ "$KUMOMTA_INJECT_URL" =~ ^https?://[^/@?#]+/api/inject/v1$ ]] || {
      echo "KUMOMTA_INJECT_URL must be an HTTP(S) URL ending in /api/inject/v1" >&2
      exit 1
    }
    if [ "$ENV_NAME" = "production" ] || [ "$ENV_NAME" = "staging" ]; then
      [[ "$KUMOMTA_INJECT_URL" =~ ^https:// ]] || {
        echo "KUMOMTA_INJECT_URL must use HTTPS in staging or production" >&2
        exit 1
      }
    fi
    [[ "${KUMOMTA_EGRESS_IPV4_SOURCE:-}" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] || {
      echo "KUMOMTA_EGRESS_IPV4_SOURCE must be an IPv4 literal" >&2
      exit 1
    }
    if [ -n "${KUMOMTA_EGRESS_IPV6_SOURCE:-}" ]; then
      [[ "${KUMOMTA_EGRESS_IPV6_SOURCE:-}" =~ ^[0-9A-Fa-f:]+$ && "${KUMOMTA_EGRESS_IPV6_SOURCE:-}" == *:* ]] || {
        echo "KUMOMTA_EGRESS_IPV6_SOURCE must be an IPv6 literal when configured" >&2
        exit 1
      }
    fi
    webhook_secret="${KUMOMTA_WEBHOOK_SECRET:-${WEBHOOK_SECRET:-}}"
    [ "${#webhook_secret}" -ge 32 ] || {
      echo "KUMOMTA_WEBHOOK_SECRET or WEBHOOK_SECRET must contain at least 32 characters" >&2
      exit 1
    }
    for path in \
      "${KUMOMTA_INJECT_TOKEN_FILE:-./secrets/kumomta/inject-token}" \
      "${KUMOMTA_WEBHOOK_SECRET_FILE:-./secrets/kumomta/webhook-secret}" \
      "${KUMOMTA_INJECT_CERT_FILE:-./secrets/kumomta/tls/inject-cert.pem}" \
      "${KUMOMTA_INJECT_KEY_FILE:-./secrets/kumomta/tls/inject-key.pem}" \
      "${KUMOMTA_DKIM_CONFIG_FILE:-./secrets/kumomta/dkim_data.toml}"; do
      [ -f "$path" ] || {
        echo "KumoMTA required file does not exist: $path" >&2
        exit 1
      }
    done
    ;;
  *)
    echo "CAMPAIGN_TRANSPORT must be stalwart or kumomta" >&2
    exit 1
    ;;
esac
if [ -n "${KUMOMTA_MAX_CONCURRENCY:-}" ] &&
  { [ "$KUMOMTA_MAX_CONCURRENCY" -lt 1 ] || [ "$KUMOMTA_MAX_CONCURRENCY" -gt 100 ]; }; then
  echo "KUMOMTA_MAX_CONCURRENCY must be between 1 and 100" >&2
  exit 1
fi
if [ -n "${KUMOMTA_GLOBAL_MESSAGES_PER_MINUTE:-}" ] &&
  { [ "$KUMOMTA_GLOBAL_MESSAGES_PER_MINUTE" -lt 1 ] || [ "$KUMOMTA_GLOBAL_MESSAGES_PER_MINUTE" -gt 10000 ]; }; then
  echo "KUMOMTA_GLOBAL_MESSAGES_PER_MINUTE must be between 1 and 10000" >&2
  exit 1
fi
if [ -n "${KUMOMTA_DAILY_VOLUME_CAP:-}" ] &&
  { [ "$KUMOMTA_DAILY_VOLUME_CAP" -lt 1 ] || [ "$KUMOMTA_DAILY_VOLUME_CAP" -gt 10000000 ]; }; then
  echo "KUMOMTA_DAILY_VOLUME_CAP must be between 1 and 10000000" >&2
  exit 1
fi
if [ -n "${TRANSACTIONAL_MAX_RETRY_HOURS:-}" ] &&
  [ "$TRANSACTIONAL_MAX_RETRY_HOURS" -gt 168 ]; then
  echo "TRANSACTIONAL_MAX_RETRY_HOURS must not exceed 168" >&2
  exit 1
fi

# ADMIN_IP_ALLOWLIST is optional. Reject malformed entries before startup;
# Identity still performs canonical IP/CIDR parsing and fails closed at request time.
if [ -n "${ADMIN_IP_ALLOWLIST:-}" ]; then
  IFS=',' read -r -a admin_ips <<< "$ADMIN_IP_ALLOWLIST"
  for admin_ip in "${admin_ips[@]}"; do
    admin_ip="$(printf '%s' "$admin_ip" | tr -d '[:space:]')"
    if [[ ! "$admin_ip" =~ ^[0-9A-Fa-f:.]+(/[0-9]{1,3})?$ ]]; then
      echo "ADMIN_IP_ALLOWLIST must contain comma-separated IP addresses or CIDR ranges" >&2
      exit 1
    fi
  done
fi

# --- Required names (values are never echoed) --------------------------------
# SERVICE_TOKEN      service-to-service auth (gateway, api, identity, workspace)
# DKIM_ENCRYPTION_KEY encrypts each generated DKIM private key at rest
# IDENTITY_URL       session revocation checks in staging/production
# API_BASE_URL       public origin the browser calls
required=(
  APP_ENV
  SERVICE_TOKEN
  WEBHOOK_SECRET
  JWT_SECRET
  POSTGRES_PASSWORD
  DKIM_ENCRYPTION_KEY
  IDENTITY_URL
  API_BASE_URL
  APP_BASE_URL
  SMTP_ADDR
  SMTP_HOST
  SMTP_TLS_MODE
  SMTP_FROM
  SMTP_POOL_SIZE
  BOUNCE_DOMAIN
)
missing=0
for v in "${required[@]}"; do
  if [ -z "${!v:-}" ]; then
    echo "missing required env var: $v" >&2
    missing=1
  fi
done
[ "$missing" -eq 0 ] || exit 1
if [ -n "${KUMOMTA_WEBHOOK_SECRET:-}" ] &&
  [ "${#KUMOMTA_WEBHOOK_SECRET}" -lt 32 ]; then
  echo "KUMOMTA_WEBHOOK_SECRET must contain at least 32 characters when set" >&2
  exit 1
fi
if [ -n "${KUMOMTA_INJECT_HOSTNAME:-}" ] &&
  [[ ! "$KUMOMTA_INJECT_HOSTNAME" =~ ^[A-Za-z0-9.-]+$ ]]; then
  echo "KUMOMTA_INJECT_HOSTNAME must be a DNS hostname" >&2
  exit 1
fi

# --- Optional delivery journey legacy bounce domains -------------------------
if [ -n "${DELIVERY_JOURNEY_LEGACY_BOUNCE_DOMAINS:-}" ]; then
  IFS=',' read -r -a _legacy_bounce_domains <<< "$DELIVERY_JOURNEY_LEGACY_BOUNCE_DOMAINS"
  for _domain in "${_legacy_bounce_domains[@]}"; do
    _domain="$(printf '%s' "$_domain" | tr -d '[:space:]')"
    [ -z "$_domain" ] && continue
    case "$_domain" in
      *.*) ;;
      *)
        echo "DELIVERY_JOURNEY_LEGACY_BOUNCE_DOMAINS entries must be domain names (got '$_domain')" >&2
        exit 1
        ;;
    esac
  done
fi

# --- Optional outbound egress sending gate ----------------------------------
if [ -n "${DELIVERY_EGRESS_GATE_ENABLED:-}" ]; then
  case "$(printf '%s' "$DELIVERY_EGRESS_GATE_ENABLED" | tr '[:upper:]' '[:lower:]' | tr -d '[:space:]')" in
    true|false|1|0|yes|no) ;;
    *)
      echo "DELIVERY_EGRESS_GATE_ENABLED must be true/false (got '$DELIVERY_EGRESS_GATE_ENABLED')" >&2
      exit 1
      ;;
  esac
fi

# --- API_BASE_URL must be a real http(s) origin ------------------------------
case "$API_BASE_URL" in
  http://*|https://*) ;;
  *)
    echo "API_BASE_URL must be an http(s) URL (got a non-URL value)" >&2
    exit 1
    ;;
esac
case "$API_BASE_URL" in
  http://localhost*|http://127.0.0.1*|https://localhost*)
    if [ "$ENV_NAME" = "production" ] || [ "$ENV_NAME" = "staging" ]; then
      echo "API_BASE_URL must be the public URL in APP_ENV=$ENV_NAME, not a localhost address" >&2
      exit 1
    fi
    ;;
esac

# --- Secure environments: no development mail path ---------------------------
if [ "$ENV_NAME" = "production" ] || [ "$ENV_NAME" = "staging" ]; then
  if [ "$SMTP_TLS_MODE" = "none" ]; then
    echo "SMTP_TLS_MODE must be starttls or tls in APP_ENV=$ENV_NAME" >&2
    exit 1
  fi
  case "${MAIL_PROVIDER:-auto}" in
    log)
      echo "MAIL_PROVIDER=log is not allowed in APP_ENV=$ENV_NAME: it prints messages instead of delivering them" >&2
      exit 1
      ;;
    auto|smtp) ;;
    *)
      echo "MAIL_PROVIDER must be auto, smtp, or log" >&2
      exit 1
      ;;
  esac

  # Campaign delivery always uses SMTP/Stalwart, so the relay must be real.
  addr_host="${SMTP_ADDR%%:*}"
  for candidate in "$SMTP_HOST" "$addr_host"; do
    normalized="$(printf '%s' "$candidate" | tr '[:upper:]' '[:lower:]')"
    case "$normalized" in
      mailpit|localhost|127.0.0.1|::1|0.0.0.0)
        echo "SMTP target '$candidate' is a development-only relay; set SMTP_ADDR and SMTP_HOST to a real relay in APP_ENV=$ENV_NAME" >&2
        exit 1
        ;;
    esac
  done
  if [ -z "${SMTP_USERNAME:-}" ] || [ -z "${SMTP_PASSWORD:-}" ]; then
    echo "missing required env var: SMTP_USERNAME/SMTP_PASSWORD (campaign delivery authenticates in $ENV_NAME)" >&2
    exit 1
  fi
fi

echo "env ok (APP_ENV=$ENV_NAME, file=$ENV_FILE, required names: ${#required[@]} declared, secure-mail checks: $([ "$STRICT" -eq 1 ] && echo strict || echo with-local-overrides))"
