#!/usr/bin/env bash
set -euo pipefail

# Sendwise deploy script for the canonical combined stack
# (docker-compose.yml + docker-compose.microservices.yml as one project).
#
# Usage:
#   ./scripts/deploy.sh                  # full deploy (backup, build, migrate, up, smoke)
#   ./scripts/deploy.sh deploy           # same as above
#   ./scripts/deploy.sh smoke            # run smoke tests only
#   ./scripts/deploy.sh backup           # take a DB backup only
#   ./scripts/deploy.sh rollback --yes   # DESTRUCTIVE: restore the latest DB backup
#   ./scripts/deploy.sh production       # deploy with production env validation
#   DEPLOY_BACKFILL=1 ./scripts/deploy.sh  # additionally run the identity/workspace
#                                        #   -> legacy backfill after migrations
#
# Deploy order: environment validation -> both Compose-file checks -> image
# snapshot -> database backup -> build -> migrations -> up --no-deps -> smoke.
# A failed deploy restores the previous application images automatically.

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
# shellcheck source=scripts/lib/kumomta-webhook-signature.sh
source "$ROOT/scripts/lib/kumomta-webhook-signature.sh"

ROLLBACK_SERVICES=(api worker identity workspace gateway web egress-probe)
ROLLBACK_IMAGE_REFS=()
ROLLBACK_IMAGE_IDS=()
ROLLBACK_TAGS=()
ROLLBACK_STAMP=""
DEPLOY_IN_PROGRESS=0
SMOKE_TEMP_DIR=""

COMMAND="${1:-deploy}"
case "$COMMAND" in
  deploy|smoke|rollback|backup|validate) ;;
  development|production)
    ENVIRONMENT_ARG="$COMMAND"
    COMMAND="deploy"
    ;;
  *)
    echo "Unknown command: $COMMAND (use deploy|smoke|backup|rollback|validate)" >&2
    exit 2
    ;;
esac

log()  { echo "[$(date '+%Y-%m-%d %H:%M:%S')] $*"; }
fail() { echo "[$(date '+%Y-%m-%d %H:%M:%S')] ERROR: $*" >&2; exit 1; }

require_tools() {
  local missing=()
  local tool
  for tool in jq curl docker gzip openssl; do
    if ! command -v "$tool" >/dev/null 2>&1; then
      missing+=("$tool")
    fi
  done
  if [ "${#missing[@]}" -gt 0 ]; then
    printf '%s\n' "Missing required tools: ${missing[*]}" >&2
    printf '%s\n' "Install hints:" >&2
    printf '%s\n' "  macOS: brew install jq curl docker gzip" >&2
    printf '%s\n' "  Ubuntu/Debian: sudo apt-get install -y jq curl docker.io gzip" >&2
    exit 1
  fi
}
require_tools

ENV_FILE="${SENDWISE_ENV_FILE:-$ROOT/.env}"
[ -f "$ENV_FILE" ] || fail ".env not found at $ENV_FILE. Copy .env.example and fill in required secrets."

# Later --env-file wins on duplicate keys; .env.local is a local override.
COMPOSE=(docker compose --env-file "$ENV_FILE")
USE_ENV_LOCAL=1
if [ -n "${SENDWISE_ENV_FILE:-}" ]; then
  USE_ENV_LOCAL=0
fi
if [ "$USE_ENV_LOCAL" -eq 1 ] && [ -f "$ROOT/.env.local" ]; then
  COMPOSE+=(--env-file "$ROOT/.env.local")
fi
COMPOSE+=(-f "$ROOT/docker-compose.yml" -f "$ROOT/docker-compose.microservices.yml")

[ -f "$ROOT/.env.example" ] || fail ".env.example not found at $ROOT/.env.example"

command -v curl >/dev/null 2>&1 || fail "curl is required for smoke tests"
command -v docker >/dev/null 2>&1 || fail "docker is required"

# Load env files for validation only (values are never echoed). All names in
# .env.example must be declared in .env; .env.local may only override values.
set -a
# shellcheck disable=SC1090
. "$ENV_FILE"
if [ "$USE_ENV_LOCAL" -eq 1 ] && [ -f "$ROOT/.env.local" ]; then
  # shellcheck disable=SC1090
  . "$ROOT/.env.local"
fi
set +a

HOST_NETWORK_ENABLED=0
case "${STALWART_HOST_NETWORK:-false}" in
  true|1|yes)
    HOST_NETWORK_ENABLED=1
    COMPOSE+=(-f "$ROOT/docker-compose.host-network.yml")
    ROLLBACK_SERVICES+=(stalwart-admin-proxy)
    ;;
esac

KUMOMTA_ENABLED=0
if [ "${CAMPAIGN_TRANSPORT:-stalwart}" = "kumomta" ]; then
KUMOMTA_ENABLED=1
COMPOSE+=(-f "$ROOT/infrastructure/kumomta/docker-compose.yml")
ROLLBACK_SERVICES+=(kumomta kumomta-log-pruner)
fi

APP_ENV_VALUE="${APP_ENV:-development}"
ENVIRONMENT="${ENVIRONMENT_ARG:-$APP_ENV_VALUE}"

validate_env_keys() {
  log "Comparing .env.example variable names against .env..."
  local missing
  missing="$(
    comm -23 \
      <(grep -E '^[A-Za-z_][A-Za-z0-9_]*=' "$ROOT/.env.example" | cut -d= -f1 | grep -v '^TRANSACTIONAL_' | sort -u) \
      <(grep -E '^[A-Za-z_][A-Za-z0-9_]*=' "$ENV_FILE" | cut -d= -f1 | sort -u)
  )"
  if [ -n "$missing" ]; then
    printf '%s\n' "$missing" | sed 's/^/  missing from .env: /' >&2
    fail "declare every variable above in .env (copy .env.example)"
  fi
  log "  every required .env.example variable name is declared in .env; transactional settings use safe Compose defaults"
}

validate_config() {
  log "Validating configuration (environment: $ENVIRONMENT)..."
  local var
  for var in JWT_SECRET SERVICE_TOKEN POSTGRES_USER POSTGRES_PASSWORD POSTGRES_DB \
            IDENTITY_DB_USER IDENTITY_DB_PASSWORD WORKSPACE_DB_USER WORKSPACE_DB_PASSWORD \
            WEBHOOK_SECRET DKIM_ENCRYPTION_KEY; do
    [ -n "${!var:-}" ] || fail "required variable $var is not set in .env"
  done
  if [ "$ENVIRONMENT" = "production" ]; then
    for var in IDENTITY_URL WORKSPACE_URL LEGACY_API_URL \
               SMTP_HOST SMTP_ADDR SMTP_FROM; do
      [ -n "${!var:-}" ] || fail "production requires $var in .env"
    done
    [ "${APP_ENV_VALUE}" = "production" ] || fail "APP_ENV must be 'production' when deploying production (got '$APP_ENV_VALUE')"
    # Mirror the gateway fail-fast rules so deploy fails before containers do.
    [ -n "${IDENTITY_URL:-}" ] && [ -n "${WORKSPACE_URL:-}" ] && [ -n "${LEGACY_API_URL:-}" ] \
      || fail "gateway upstream URLs must all be set in production"
  fi
  log "Configuration validation passed"
}

# Same gate as `scripts/check-env.sh`, run automatically so a deploy cannot
# skip it. --no-local matches SENDWISE_ENV_FILE runs (server semantics).
run_check_env() {
  log "Running scripts/check-env.sh..."
  if [ "$USE_ENV_LOCAL" -eq 1 ]; then
    "$ROOT/scripts/check-env.sh"
  else
    "$ROOT/scripts/check-env.sh" --no-local
  fi
  log "  check-env.sh passed"
}

validate_smoke_credentials() {
  [ -n "${DEPLOY_SMOKE_EMAIL:-}" ] || fail "DEPLOY_SMOKE_EMAIL is required for authenticated smoke tests"
  [ -n "${DEPLOY_SMOKE_PASSWORD:-}" ] || fail "DEPLOY_SMOKE_PASSWORD is required for authenticated smoke tests"
}

# Catches interpolation errors (e.g. ${WEBHOOK_SECRET:?...} with an empty
# value) before any container is built or started. The microservices file is an
# override and intentionally not validated on its own; only the base and combined
# Compose configurations are checked.
check_compose_config() {
  local base=(docker compose --env-file "$ENV_FILE")
  if [ "$USE_ENV_LOCAL" -eq 1 ] && [ -f "$ROOT/.env.local" ]; then
    base+=(--env-file "$ROOT/.env.local")
  fi
  log "Validating docker-compose.yml..."
  "${base[@]}" -f "$ROOT/docker-compose.yml" config -q || fail "docker-compose.yml is invalid"
  log "Validating the combined Compose configuration..."
  "${COMPOSE[@]}" config -q || fail "docker compose config is invalid"
  log "  all Compose configurations are valid"
}

check_root_disk_space() {
  local available_kb used_percent free_percent inode_used_percent free_inode_percent
  read -r available_kb used_percent < <(
    df -Pk / | awk 'NR == 2 { gsub(/%/, "", $5); print $4, $5 }'
  )
  [[ "${available_kb:-}" =~ ^[0-9]+$ && "${used_percent:-}" =~ ^[0-9]+$ ]] \
    || fail "cannot determine free space on /; refusing deploy"
  free_percent=$((100 - used_percent))
  if (( available_kb < 10485760 || free_percent < 15 )); then
    fail "refusing deploy: / has ${available_kb} KB free (${free_percent}%); requires at least 10 GB and 15% free"
  fi
  inode_used_percent="$(
    df -Pi / | awk '
      NR == 1 {
        for (i = 1; i <= NF; i++) {
          header = tolower($i)
          if (header == "iuse%" || header == "%iused") column = i
        }
      }
      NR == 2 && column {
        gsub(/%/, "", $column)
        print $column
      }
    '
  )"
  [[ "${inode_used_percent:-}" =~ ^[0-9]+$ ]] \
    || fail "cannot determine free inodes on /; refusing deploy"
  free_inode_percent=$((100 - inode_used_percent))
  if (( free_inode_percent < 25 )); then
    fail "refusing deploy: / has ${free_inode_percent}% free inodes; requires at least 25% free inodes"
  fi
}

take_backup() {
  local stamp dir
  stamp="$(date +%Y%m%d%H%M%S)"
  dir="$ROOT/backups/$stamp"
  mkdir -p "$dir"
  log "Backing up databases to backups/$stamp ..."
  "${COMPOSE[@]}" up -d --no-deps postgres >/dev/null
  local i
  for i in 1 2 3 4 5 6 7 8 9 10; do
    "${COMPOSE[@]}" exec -T postgres pg_isready -U "${POSTGRES_USER:-email}" >/dev/null 2>&1 && break
    sleep 2
  done
  local db
  for db in "${POSTGRES_DB:-email}" identity workspace; do
    "${COMPOSE[@]}" exec -T postgres pg_dump -U "${POSTGRES_USER:-email}" -d "$db" > "$dir/$db.sql"
    [ -s "$dir/$db.sql" ] || fail "backup for $db is empty: $dir/$db.sql"
    gzip "$dir/$db.sql"
    log "  dumped $db"
  done
  echo "$dir" > "$ROOT/backups/latest"
  log "Backup complete: $dir"
}

build_images() {
  local targets=(migrate identity-db-migrate workspace-db-migrate api worker identity workspace gateway web egress-probe)
  if [ "$HOST_NETWORK_ENABLED" -eq 1 ]; then
    targets+=(stalwart-admin-proxy)
  fi
  if [ "${DEPLOY_BACKFILL:-0}" = "1" ]; then
    targets+=(backfill)
  fi
  log "Building images (${targets[*]})..."
  "${COMPOSE[@]}" build "${targets[@]}"
}

capture_previous_images() {
  local service container image_ref image_id tag
  ROLLBACK_STAMP="$(date +%Y%m%d%H%M%S)"
  for service in "${ROLLBACK_SERVICES[@]}"; do
    container="$("${COMPOSE[@]}" ps -q "$service" 2>/dev/null || true)"
    if [ -z "$container" ]; then
      # First deploy: nothing is running yet, so there is no image to roll back to.
      log "  $service: no running container; nothing to preserve (first deploy)"
      ROLLBACK_IMAGE_REFS+=("")
      ROLLBACK_IMAGE_IDS+=("")
      ROLLBACK_TAGS+=("")
      continue
    fi
    image_ref="$(docker inspect --format '{{.Config.Image}}' "$container")"
    image_id="$(docker inspect --format '{{.Image}}' "$container")"
    if [ -z "$image_ref" ] || [ -z "$image_id" ]; then
      fail "cannot identify the previous image for $service"
    fi
    tag="sendwise-rollback:${ROLLBACK_STAMP}-${service}"
    if docker image tag "$image_id" "$tag" 2>/dev/null; then
      :
    elif docker commit --pause=false "$container" "$tag" >/dev/null 2>&1; then
      # The image layer was pruned while the container kept running: snapshot
      # the container itself so rollback still has a restore point.
      log "  $service: image $image_id missing locally; snapshotted running container instead"
    else
      log "  WARNING: could not preserve the previous image for $service; rollback will skip it"
      ROLLBACK_IMAGE_REFS+=("")
      ROLLBACK_IMAGE_IDS+=("")
      ROLLBACK_TAGS+=("")
      continue
    fi
    ROLLBACK_IMAGE_REFS+=("$image_ref")
    ROLLBACK_IMAGE_IDS+=("$image_id")
    ROLLBACK_TAGS+=("$tag")
  done
  log "Previous application images preserved for rollback"
}

cleanup_rollback_tags() {
  local tag
  for tag in "${ROLLBACK_TAGS[@]}"; do
    [ -n "$tag" ] || continue
    docker image rm "$tag" >/dev/null 2>&1 || log "WARNING: could not remove temporary rollback tag $tag"
  done
}

rollback_images() {
  local i failed=0
  local restore_services=()
  log "Restoring previous application images..."
  for ((i = 0; i < ${#ROLLBACK_SERVICES[@]}; i++)); do
    if [ -z "${ROLLBACK_TAGS[$i]}" ]; then
      log "  ${ROLLBACK_SERVICES[$i]}: no preserved image (first deploy); skipping"
      continue
    fi
    if ! docker image tag "${ROLLBACK_TAGS[$i]}" "${ROLLBACK_IMAGE_REFS[$i]}"; then
      log "ERROR: could not restore image for ${ROLLBACK_SERVICES[$i]}"
      failed=1
      continue
    fi
    restore_services+=("${ROLLBACK_SERVICES[$i]}")
  done
  if [ "${#restore_services[@]}" -eq 0 ]; then
    log "No previous images were preserved; nothing to restore"
    cleanup_rollback_tags
    return 0
  fi
  if [ "$failed" -eq 0 ]; then
    if ! "${COMPOSE[@]}" up -d --no-deps --force-recreate --no-build "${restore_services[@]}"; then
      log "ERROR: previous images were restored, but the application containers could not be restarted"
      failed=1
    fi
  fi
  cleanup_rollback_tags
  if [ "$failed" -eq 0 ]; then
    log "Previous application images restored"
    return 0
  fi
  return 1
}

on_exit() {
  local status="$1"
  trap - EXIT
  if [ "$DEPLOY_IN_PROGRESS" -eq 1 ] && [ "$status" -ne 0 ]; then
    log "Deployment failed; attempting automatic image rollback"
    rollback_images || log "ERROR: automatic image rollback was incomplete"
  fi
  if [ -n "$SMOKE_TEMP_DIR" ]; then
    rm -rf -- "$SMOKE_TEMP_DIR" || log "WARNING: could not remove temporary smoke files"
  fi
  exit "$status"
}

run_migrations() {
  log "Running database migrations..."
  "${COMPOSE[@]}" run --rm migrate
  "${COMPOSE[@]}" run --rm identity-db-migrate
  "${COMPOSE[@]}" run --rm workspace-db-migrate
  log "Migrations applied"
}

# Optional (blocker 7): project Identity/Workspace into the legacy database
# after migrations. Opt-in because it writes to the legacy schema: set
# DEPLOY_BACKFILL=1 to run it, or run it standalone with
# `docker compose run --rm backfill`. Safe to re-run — it upserts by ID.
run_backfill() {
  [ "${DEPLOY_BACKFILL:-0}" = "1" ] || return 0
  log "DEPLOY_BACKFILL=1 — projecting identity/workspace into the legacy database..."
  "${COMPOSE[@]}" run --rm backfill
  log "Backfill applied"
}

run_domain_duplicate_check() {
  log "Checking duplicate sending-domain ownership before migrations..."
  if [ "$USE_ENV_LOCAL" -eq 1 ]; then
    "$ROOT/scripts/check-domain-duplicates.sh"
  else
    SENDWISE_ENV_FILE="$ENV_FILE" "$ROOT/scripts/check-domain-duplicates.sh"
  fi
}

start_stack() {
  if [ "$HOST_NETWORK_ENABLED" -eq 1 ]; then
    log "Host-network mode enabled; stopping the legacy API binding on 127.0.0.1:8080..."
    "${COMPOSE[@]}" stop api >/dev/null
  fi
  log "Starting infrastructure (postgres, redis, nats, stalwart)..."
  "${COMPOSE[@]}" up -d --no-deps postgres redis nats stalwart
  if [ "$HOST_NETWORK_ENABLED" -eq 1 ]; then
    log "Starting the host-gateway-only Stalwart admin proxy..."
    "${COMPOSE[@]}" up -d --no-deps stalwart-admin-proxy
  fi
  if [ "$KUMOMTA_ENABLED" -eq 1 ]; then
    log "Provisioning KumoMTA secret permissions and data volume..."
    "$ROOT/scripts/provision-kumomta-permissions.sh" || fail "KumoMTA permission provisioning failed"
    "${COMPOSE[@]}" run --rm --no-deps kumomta-data-init >/dev/null
  fi
  log "Starting application services (--no-deps)..."
  local services=(api worker identity workspace gateway web caddy)
  if [ "$KUMOMTA_ENABLED" -eq 1 ]; then
    "${COMPOSE[@]}" up -d --no-deps "${services[@]}"
    "${COMPOSE[@]}" up -d --no-deps --force-recreate kumomta
    "${COMPOSE[@]}" up -d --no-deps --force-recreate egress-probe
  else
    services+=(egress-probe)
    "${COMPOSE[@]}" up -d --no-deps "${services[@]}"
  fi
  log "Stack started"
}

# http_check <name> <url> <expected_substring|-> [retries]
http_check() {
  local name="$1" url="$2" expect="$3" retries="${4:-15}" body status i
  for ((i = 1; i <= retries; i++)); do
    body="$(curl -fsS -m 3 "$url" 2>/dev/null || true)"
    status="$(curl -s -o /dev/null -w '%{http_code}' -m 3 "$url" 2>/dev/null || echo 000)"
    if [ "$status" = "200" ]; then
      if [ "$expect" = "-" ] || printf '%s' "$body" | grep -qF "$expect"; then
        log "  ok  $name"
        return 0
      fi
    fi
    sleep 2
  done
  fail "smoke check failed: $name (status=$status url=$url body=${body:0:200})"
}

outbound_smtp_check() {
  local host="${OUTBOUND_SMTP_CHECK_HOST:-gmail-smtp-in.l.google.com}"
  local result
  if [ "${SKIP_OUTBOUND_SMTP_CHECK:-false}" = "true" ]; then
    log "  skip outbound-smtp-port-25 (SKIP_OUTBOUND_SMTP_CHECK=true)"
    return 0
  fi
  [ -n "$host" ] || fail "OUTBOUND_SMTP_CHECK_HOST must not be empty"
  log "Checking Stalwart outbound SMTP on port 25 ($host)..."
  if result="$("${COMPOSE[@]}" exec -T stalwart sh -c \
    'timeout 15s openssl s_client -4 -connect "$1:25" -starttls smtp -brief </dev/null 2>&1' \
    sh "$host" 2>&1)" &&
    printf '%s\n' "$result" | grep -Fq "Ciphersuite:"; then
    log "  ok  stalwart-outbound-smtp-port-25"
    return 0
  fi
  fail "smoke check failed: Stalwart could not establish outbound SMTP on $host:25"
}

kumomta_log_hook_smoke_check() {
  local api_host_port="$1"
  local queue_config webhook_secret_file webhook_secret timestamp signature status webhook_url
  local body_file="${SMOKE_TEMP_DIR}/kumomta-webhook-smoke.json"
  local signed_payload_file="${SMOKE_TEMP_DIR}/kumomta-webhook-signature-input.txt"
  local response_file="${SMOKE_TEMP_DIR}/kumomta-webhook-response.json"

  queue_config="$("${COMPOSE[@]}" exec -T kumomta \
    /opt/kumomta/sbin/resolve-queue-config sendwise_kumo_events.log_hook 2>/dev/null)" ||
    fail "KumoMTA could not resolve the log-hook queue configuration"
  if ! grep -q 'custom_lua' <<<"$queue_config" ||
     ! grep -q 'make.sendwise_kumo_events.log_hook' <<<"$queue_config"; then
    fail "KumoMTA log-hook queue is missing its custom_lua constructor"
  fi
  log "  ok  kumomta-log-hook-queue"

  webhook_secret_file="${KUMOMTA_WEBHOOK_SECRET_FILE:-./secrets/kumomta/webhook-secret}"
  if [[ "$webhook_secret_file" != /* ]]; then
    webhook_secret_file="$ROOT/$webhook_secret_file"
  fi
  [ -r "$webhook_secret_file" ] || fail "KumoMTA webhook secret file is not readable for smoke test"
  webhook_secret="$(sed 's/[[:space:]]*$//' "$webhook_secret_file")"
  [ -n "$webhook_secret" ] || fail "KumoMTA webhook secret file is empty"
  webhook_url="${KUMOMTA_WEBHOOK_URL:-http://127.0.0.1:${api_host_port}/api/v1/webhooks/kumomta-events}"

  # This unknown event is intentionally ignored by the API, avoiding DB writes
  # or mail injection while still exercising signature validation and batching.
  printf '[{"type":"SendwiseDeploySmoke"}]' > "$body_file"
  timestamp="$(date +%s)"
  signature="$(kumomta_webhook_sign_file "$webhook_secret" "$timestamp" "$body_file" "$signed_payload_file")" ||
    fail "could not sign KumoMTA webhook smoke batch"
  unset webhook_secret
  [[ "$signature" =~ ^[[:xdigit:]]{64}$ ]] || fail "KumoMTA webhook smoke signature was not generated"
  status="$(curl -sS -m 10 -o "$response_file" -w '%{http_code}' \
    -H 'Content-Type: application/json' \
    -H "X-Webhook-Signature: t=${timestamp}, v1=${signature}" \
    --data-binary @"$body_file" \
    "$webhook_url" 2>/dev/null || true)"
  [ "$status" = "204" ] || fail "KumoMTA signed webhook smoke batch expected 204, got ${status:-none}"
  log "  ok  kumomta-signed-webhook-batch (204)"
}

delivery_journey_webhook_check() {
  local api_port=8080
  if [ "$HOST_NETWORK_ENABLED" -eq 1 ]; then
    api_port=18080
  fi
  local endpoint="http://127.0.0.1:$api_port/api/v1/webhooks/stalwart-events"
  local payload='{"events":[]}'
  local unsigned_status signature signed_status
  unsigned_status="$(curl -sS -m 5 -o /dev/null -w '%{http_code}' \
    -H 'Content-Type: application/json' --data "$payload" "$endpoint" 2>/dev/null || true)"
  [ "$unsigned_status" = "401" ] || fail "delivery telemetry webhook accepted unsigned payload (status=$unsigned_status)"
  [ -n "${WEBHOOK_SECRET:-}" ] || fail "WEBHOOK_SECRET is required for delivery telemetry smoke test"
  signature="$(printf '%s' "$payload" | openssl dgst -sha256 -hmac "$WEBHOOK_SECRET" -binary | openssl base64 -A)"
  signed_status="$(curl -sS -m 5 -o /dev/null -w '%{http_code}' \
    -H 'Content-Type: application/json' -H "X-Signature: $signature" \
    --data "$payload" "$endpoint" 2>/dev/null || true)"
  [ "$signed_status" = "204" ] || fail "delivery telemetry webhook rejected signed test event (status=$signed_status)"
  log "  ok  delivery-journey-webhook-signature"
}

host_network_admin_bind_check() {
  [ "$HOST_NETWORK_ENABLED" -eq 1 ] || return 0
  command -v ss >/dev/null 2>&1 || fail "ss is required to verify loopback-only Stalwart admin binding in host-network mode"
  local addresses address count=0
  addresses="$(ss -H -ltn 'sport = :8080' | awk '{print $4}')"
  [ -n "$addresses" ] || fail "Stalwart admin port 8080 is not listening; run scripts/provision-stalwart.sh with STALWART_HOST_NETWORK=true"
  while IFS= read -r address; do
    [ -n "$address" ] || continue
    count=$((count + 1))
    if [ "$address" != "127.0.0.1:8080" ]; then
      fail "unsafe Stalwart admin binding on $address; host-network mode requires exactly 127.0.0.1:8080"
    fi
  done <<<"$addresses"
  [ "$count" -gt 0 ] || fail "could not verify Stalwart admin binding on 127.0.0.1:8080"
  log "  ok  stalwart-admin-loopback-only"
}

host_network_admin_proxy_check() {
  [ "$HOST_NETWORK_ENABLED" -eq 1 ] || return 0
  local gateway="${DOCKER_HOST_GATEWAY_IP:-172.17.0.1}" status
  status="$(curl -sS -o /dev/null -w '%{http_code}' -m 5 \
    "http://$gateway:18081/jmap/session" 2>/dev/null || true)"
  case "$status" in
    2*|401|403) log "  ok  stalwart-admin-proxy" ;;
    *) fail "host-network Stalwart admin proxy is unreachable or unhealthy (status=$status, host-gateway=$gateway:18081)" ;;
  esac
}

parse_duration_seconds() {
  local v="${1:-5m}"
  case "$v" in
    ''|*[!0-9smh]*) echo 300 ;;
    *s) echo "${v%s}" ;;
    *m) echo $(( ${v%m} * 60 )) ;;
    *h) echo $(( ${v%h} * 3600 )) ;;
    *) echo "$v" ;;
  esac
}

egress_probe_smoke_check() {
  local gate_enabled="${DELIVERY_EGRESS_GATE_ENABLED:-true}"
  local interval_raw="${DELIVERY_EGRESS_CHECK_INTERVAL:-15m}"
  local interval_seconds max_wait initial checked_at deadline now
  if [ "${SKIP_OUTBOUND_SMTP_CHECK:-false}" = "true" ]; then
    log "  skip egress-probe-health (SKIP_OUTBOUND_SMTP_CHECK=true)"
    return 0
  fi
  interval_seconds="$(parse_duration_seconds "$interval_raw")"
  if [ "$interval_seconds" -lt 1 ] 2>/dev/null; then
    interval_seconds=900
  fi
  max_wait=$((interval_seconds * 2))
  if [ "$max_wait" -gt 600 ]; then
    max_wait=600
  fi
  log "Checking egress-probe health advances within ${max_wait}s..."
  initial="$("${COMPOSE[@]}" exec -T postgres psql -U "${POSTGRES_USER:-email}" -d "${POSTGRES_DB:-email}" -Atc \
    "SELECT COALESCE(to_char(checked_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"'), '') FROM delivery_egress_health WHERE id = 1::smallint" \
    2>/dev/null || true)"
  deadline=$(( $(date +%s) + max_wait ))
  while [ "$(date +%s)" -le "$deadline" ]; do
    checked_at="$("${COMPOSE[@]}" exec -T postgres psql -U "${POSTGRES_USER:-email}" -d "${POSTGRES_DB:-email}" -Atc \
      "SELECT COALESCE(to_char(checked_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"'), '') FROM delivery_egress_health WHERE id = 1::smallint" \
      2>/dev/null || true)"
    if [ -n "$checked_at" ] && [ "$checked_at" != "$initial" ]; then
      log "  ok  egress-probe-health (checked_at=$checked_at)"
      return 0
    fi
    sleep 5
  done
  if [ "$gate_enabled" = "false" ]; then
    log "  warn egress-probe-health did not advance within ${max_wait}s (DELIVERY_EGRESS_GATE_ENABLED=false; not failing)"
    return 0
  fi
  fail "smoke check failed: delivery_egress_health.checked_at did not advance within ${max_wait}s (initial=${initial:-none} last=${checked_at:-none})"
}

smoke_tests() {
  log "Running smoke tests against the combined stack..."
  local api_host_port=8080
  if [ "$HOST_NETWORK_ENABLED" -eq 1 ] || [ "$KUMOMTA_ENABLED" -eq 1 ]; then
    api_host_port=18080
  fi
  host_network_admin_bind_check
  host_network_admin_proxy_check
  if [ "$KUMOMTA_ENABLED" -eq 1 ]; then
    local kumomta_container kumomta_running kumomta_restarts kumomta_listener
    kumomta_container="$("${COMPOSE[@]}" ps -q kumomta)"
    [ -n "$kumomta_container" ] || fail "KumoMTA container is missing after deployment"
    kumomta_running="$(docker inspect -f '{{.State.Running}}' "$kumomta_container" 2>/dev/null || true)"
    [ "$kumomta_running" = "true" ] || fail "KumoMTA container is not running; inspect its logs before enabling campaign traffic"
    kumomta_restarts="$(docker inspect -f '{{.RestartCount}}' "$kumomta_container" 2>/dev/null || true)"
    [ "$kumomta_restarts" = "0" ] || fail "KumoMTA has restarted $kumomta_restarts times since deployment"
    log "  ok  kumomta-running-no-restarts"
    local probe_container probe_running probe_restarts
    probe_container="$("${COMPOSE[@]}" ps -q egress-probe)"
    [ -n "$probe_container" ] || fail "egress-probe container is missing after deployment"
    probe_running="$(docker inspect -f '{{.State.Running}}' "$probe_container" 2>/dev/null || true)"
    [ "$probe_running" = "true" ] || fail "egress-probe is not running; inspect its logs"
    probe_restarts="$(docker inspect -f '{{.RestartCount}}' "$probe_container" 2>/dev/null || true)"
    [ "$probe_restarts" = "0" ] || fail "egress-probe has restarted $probe_restarts times since deployment"
    log "  ok  egress-probe-running-no-restarts"
    kumomta_listener="${KUMOMTA_INJECT_LISTEN:-${DOCKER_HOST_GATEWAY_IP:-172.17.0.1}:8000}"
    local listener_status
    listener_status="$(curl -k -sS -o /dev/null -w '%{http_code}' -m 5 \
      "https://${kumomta_listener}/metrics" 2>/dev/null || true)"
    [ "$listener_status" = "401" ] || fail "KumoMTA listener did not require authentication (expected 401, got ${listener_status:-none})"
    log "  ok  kumomta-listener-auth (401)"
  fi
  http_check "legacy-api-ready"  "http://127.0.0.1:$api_host_port/readyz" "-"
  if [ "$KUMOMTA_ENABLED" -eq 1 ]; then
    if [ -z "$SMOKE_TEMP_DIR" ]; then
      SMOKE_TEMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/sendwise-smoke.XXXXXX")"
      chmod 700 "$SMOKE_TEMP_DIR"
    fi
    kumomta_log_hook_smoke_check "$api_host_port"
  fi
  http_check "identity-ready"    "http://127.0.0.1:8082/readyz" "-"
  http_check "workspace-ready"   "http://127.0.0.1:8083/readyz" "-"
  # Gateway readiness must prove every upstream, including legacy, is reachable.
  http_check "gateway-ready"     "http://127.0.0.1:8084/readyz" '"legacy":"up"'
  http_check "worker-health"     "http://127.0.0.1:9091/healthz" "-"
  http_check "web"               "http://127.0.0.1:3000" "-"
  outbound_smtp_check
  egress_probe_smoke_check
  delivery_journey_webhook_check
  local caddy_status
  caddy_status="$(curl -s -o /dev/null -w '%{http_code}' -m 5 http://127.0.0.1:80/ || echo 000)"
  case "$caddy_status" in
    2*|3*) log "  ok  caddy-edge (status $caddy_status)" ;;
    *) fail "smoke check failed: caddy-edge (status $caddy_status)" ;;
  esac
  validate_smoke_credentials
  command -v jq >/dev/null 2>&1 || fail "jq is required for authenticated smoke tests"
  if [ -z "$SMOKE_TEMP_DIR" ]; then
    SMOKE_TEMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/sendwise-smoke.XXXXXX")"
    chmod 700 "$SMOKE_TEMP_DIR"
  fi
  jq -n '{email: env.DEPLOY_SMOKE_EMAIL, password: env.DEPLOY_SMOKE_PASSWORD}' > "$SMOKE_TEMP_DIR/login.json"
  local auth_status access_token endpoint status
  auth_status="$(curl -sS -m 10 -o "$SMOKE_TEMP_DIR/login-response.json" -w '%{http_code}' \
    -H 'Content-Type: application/json' --data-binary @"$SMOKE_TEMP_DIR/login.json" \
    http://127.0.0.1:8084/api/v1/auth/login 2>/dev/null || true)"
  [ "$auth_status" = "200" ] || fail "gateway login smoke test expected 200, got $auth_status"
  log "  ok  gateway-login (200)"
  access_token="$(jq -er '.access_token | select(type == "string" and length > 0)' "$SMOKE_TEMP_DIR/login-response.json" 2>/dev/null)" \
    || fail "gateway login smoke test returned no access token"
  printf 'header = "Authorization: Bearer %s"\n' "$access_token" > "$SMOKE_TEMP_DIR/auth.curl"
  chmod 600 "$SMOKE_TEMP_DIR/auth.curl"
  for endpoint in lists contacts campaigns domains tags segments; do
    status="$(curl -sS -m 10 -o /dev/null -w '%{http_code}' --config "$SMOKE_TEMP_DIR/auth.curl" \
      "http://127.0.0.1:8084/api/v1/$endpoint" 2>/dev/null || true)"
    [ "$status" = "200" ] || fail "gateway $endpoint smoke test expected 200, got $status"
    log "  ok  gateway-$endpoint (200)"
  done
  if [ -n "${DEPLOY_SMOKE_MAIL_TO:-}" ]; then
    log "Running optional verification-email smoke test..."
    IDENTITY_SMOKE_URL="${IDENTITY_SMOKE_URL:-http://127.0.0.1:8082}" \
      "$ROOT/scripts/smoke-mail.sh" "$DEPLOY_SMOKE_MAIL_TO"
  fi
  log "All smoke tests passed"
}

do_rollback() {
  local yes="" arg
  for arg in "$@"; do
    if [ "$arg" = "--yes" ]; then yes=1; fi
  done
  if [ -z "$yes" ]; then
    fail "rollback restores database backups and is DESTRUCTIVE. Re-run with: ./scripts/deploy.sh rollback --yes"
  fi
  local latest
  latest="$(cat "$ROOT/backups/latest" 2>/dev/null || true)"
  [ -n "$latest" ] && [ -d "$latest" ] || fail "no backup found (backups/latest missing)"
  log "Rolling back databases from $latest ..."
  local db
  for db in "${POSTGRES_DB:-email}" identity workspace; do
    [ -f "$latest/$db.sql.gz" ] || fail "backup file missing: $latest/$db.sql.gz"
    log "  restoring $db ..."
    gunzip -c "$latest/$db.sql.gz" | "${COMPOSE[@]}" exec -T postgres psql -U "${POSTGRES_USER:-email}" -d "$db" -v ON_ERROR_STOP=1 -c "DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public;" >/dev/null
    gunzip -c "$latest/$db.sql.gz" | "${COMPOSE[@]}" exec -T postgres psql -U "${POSTGRES_USER:-email}" -d "$db" -v ON_ERROR_STOP=1 >/dev/null
  done
  start_stack
  smoke_tests
  log "Rollback complete (data restored from $latest; images unchanged — redeploy a previous git tag to roll back code)"
}

case "$COMMAND" in
  validate)
    validate_env_keys
    validate_config
    run_check_env
    check_compose_config
    log "Deploy validation checks passed"
    ;;
  backup)
    validate_env_keys
    validate_config
    run_check_env
    take_backup
    ;;
  smoke)
    validate_smoke_credentials
    smoke_tests
    ;;
  rollback)
    do_rollback "$@"
    ;;
  deploy)
    validate_env_keys
    validate_config
    run_check_env
    validate_smoke_credentials
    check_compose_config
    check_root_disk_space
    capture_previous_images
    DEPLOY_IN_PROGRESS=1
    trap 'on_exit $?' EXIT
    take_backup
    run_domain_duplicate_check
    build_images
    run_migrations
    run_backfill
    start_stack
    smoke_tests
    DEPLOY_IN_PROGRESS=0
    cleanup_rollback_tags
    log "Deploy completed successfully"
    log "Previous application images are restored automatically if deployment smoke tests fail"
    ;;
esac
