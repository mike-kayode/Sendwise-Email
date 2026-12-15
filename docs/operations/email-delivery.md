# Email Delivery Operations

> **Status note (2026-11-17):** This page describes source-verified behavior. Worker and campaign integration tests use isolated PostgreSQL schemas; API integration tests require a dedicated test database. Stalwart production configuration and live SMTP delivery still require separate verification. No production system was changed for the deferred-job recovery work.

## Transport architecture
The platform owns campaign orchestration and delivery scheduling. Campaign delivery uses the Go
`delivery.Transport` interface and defaults to Stalwart SMTP. `CAMPAIGN_TRANSPORT=kumomta`
selects KumoMTA's HTTP injection API without changing the platform's separate transactional path:

```go
type Transport interface {
    Send(ctx context.Context, message Message) (*Result, error)
}
```

The Stalwart adapter submits messages over authenticated SMTP (STARTTLS), with DKIM signing
delegated to Stalwart. KumoMTA receives the complete RFC822 message through `POST
/api/inject/v1`; the worker supplies the per-recipient VERP envelope sender, unsubscribe headers,
and per-recipient `campaign_id`, `recipient_id`, and `delivery_job_id` metadata. KumoMTA signs
DKIM. The worker keeps warm-up, quotas, per-domain rate/concurrency limits, and the delivery gate
in front of either selected transport.

Configure KumoMTA only after its listener is deployed:

```dotenv
CAMPAIGN_TRANSPORT=kumomta
KUMOMTA_INJECT_URL=https://host.docker.internal:8000/api/inject/v1
KUMOMTA_INJECT_TOKEN=
KUMOMTA_MAX_CONCURRENCY=10
KUMOMTA_INJECT_RATE=3
```

In staging and production the URL must use HTTPS. The token is sent as HTTP Basic credentials and
is not included in application logs. Set the token in the deployment secret store, not source
control; it must contain at least 32 characters (for example, generate one with
`openssl rand -hex 32`).
The KumoMTA API takes one envelope sender per injection request. Since Sendwise creates a distinct
signed VERP return path and personalized MIME body per recipient, the worker injects one recipient
per request and bounds concurrent requests with `KUMOMTA_MAX_CONCURRENCY`; it does not combine
different recipients into one KumoMTA request. `KUMOMTA_INJECT_RATE` independently caps HTTP
injections at three messages per second by default; this is intentionally below the global worker
rate so injection cannot outpace the configured provider shaping queues and accumulate delayed
messages on KumoMTA.

The worker persists a submission reservation before making the HTTP request. Only a valid 2xx
response with one successful recipient and zero failures is confirmed; the ledger acceptance and
job `submitted` transition commit atomically. HTTP failures, timeouts, response-read/parse failures,
and per-recipient failures set the ledger to `retryable` and defer the job with backoff. Because
KumoMTA's documented injection API does not expose a server idempotency key, an ambiguous request
can still have been accepted upstream; the worker's in-flight reaper waits for
`KUMOMTA_IN_FLIGHT_TIMEOUT` (30 minutes by default) and will not requeue jobs with KumoMTA webhook
events, acceptance/delivery/engagement evidence, or suppressed/unsubscribed contacts.

For exceptional recovery of legacy `submitted` jobs whose ledger is still `in_flight`, run a
count-only dry run first. This command requires the same database configuration as the application,
and refuses execution unless `CAMPAIGN_TRANSPORT=kumomta`:

```sh
go run ./cmd/kumomta-requeue --campaign "$CAMPAIGN_ID" --limit 1000 --per-day 1000
go run ./cmd/kumomta-requeue --campaign "$CAMPAIGN_ID" --limit 1000 --per-day 1000 --execute
```

`--execute` is mandatory to change rows. The command prints counts only, limits the selection to
the configured in-flight timeout, excludes accepted/provider-event evidence and suppressed or
unsubscribed contacts, and spreads due dates into 24-hour buckets. A fresh blocked KumoMTA egress
gate refuses execution; actual delivery still passes through the worker's existing egress and
warm-up daily-cap checks. Review the dry-run count before executing and use a conservative
`--per-day` appropriate to the sender's active warm-up cap.

On a campaign report, workspace owners and admins can retry eligible failed recipients after fixing
a definite KumoMTA injection rejection. The action only selects failed jobs with a rejected
KumoMTA submission-ledger row and no evidence of acceptance, bounce, complaint, or unsubscribe.
Currently unsubscribed or suppressed contacts are excluded. The job and ledger reset atomically;
the ledger permits one new injection reservation, and the worker still performs its normal
suppression, unsubscribe, quota, and warm-up checks. Ambiguous or accepted submissions, hard
bounces, and other transport paths cannot be retried through this action.

KumoMTA jobs are dead-lettered after 24 attempts or 72 hours from the first failure
(`KUMOMTA_RETRY_MAX_AGE` controls the age limit). The job retains a clear failure reason and its
ledger becomes retryable; the campaign's **Retry failed** action can safely requeue it after an
operator reviews the cause.

## Campaign delivery deadlines and health

Campaigns default to a 12-hour delivery deadline. Set `CAMPAIGN_DELIVERY_DEADLINE` to change the
default; an individual campaign can set a deadline from 1 hour to 30 days. At expiry, the worker
cancels remaining queued jobs and asks KumoMTA to remove matching campaign mail from its queue.
The campaign report separates recipient-server delivery, bounces, and deadline cancellations.

Before launch, the preview estimates eligible recipients by provider, active warm-up capacity, and
configured transport/shaping rates. If the estimate exceeds the deadline, launch is blocked until
the sender chooses to spread the campaign across warm-up days; that choice extends the deadline to
cover the estimate. The report's **Re-send undelivered** action creates a new campaign from only
eligible recipients. It excludes delivered/accepted, bounced, engaged, suppressed, unsubscribed,
and still-active recipients.

The report's Campaign health panel refreshes every 30 seconds. It shows injected messages, the
unresolved KumoMTA queue estimate, delivered, bounced, deferred, webhook backlog, and oldest
undelivered age. It raises an alert when undelivered jobs remain and there has been no recipient-
server delivery for 15 minutes. The webhook backlog value is workspace-wide because batches are
persisted before their campaign identifiers are processed.

KumoMTA payload fields follow the official [HTTP injection API](https://docs.kumomta.com/reference/http/kumod/api_inject_v1_post/)
and [Recipient schema](https://docs.kumomta.com/reference/http/kumod/schemas/Recipient/). HTTP
Basic auth is validated by the policy's `http_server_validate_auth_basic` hook
([official reference](https://docs.kumomta.com/reference/events/http_server_validate_auth_basic/)).

### KumoMTA delivery events

The API accepts signed KumoMTA events at `POST /api/v1/webhooks/kumomta-events`. Use
`KUMOMTA_WEBHOOK_SECRET` as a separate secret (minimum 32 characters); if it is empty, the API
falls back to `WEBHOOK_SECRET`. The `X-Webhook-Signature` header uses the existing timestamped
format `t=<unix-seconds>, v1=<hex-HMAC-SHA256>` over `<timestamp>.<raw-request-body>`. Sign each
delivery attempt with a fresh timestamp. Requests older/newer than five minutes are rejected;
duplicate records within the window are harmless because event hashes are idempotent.

The webhook accepts a single documented KumoMTA log record, an array of records (for a batched log
hook), or an `events` array. The policy must include the recipient's `extra` metadata in the log
record so that `campaign_id`, `recipient_id`, and `delivery_job_id` correlate exactly. Event mapping:
`Reception` -> submitted, `Delivery` -> accepted by the recipient server,
`Bounce`/`AdminBounce`/`OOB` -> bounced, `Expiration` -> expired, and `Feedback` -> complained.
`TransientFailure` and `Delayed` are deliberately not emitted or forwarded: repeated retry
deferrals are noisy, non-terminal outcomes and can overwhelm both the durable hook spool and the
webhook database. Records queued by an older configuration are filtered and acknowledged locally
without a webhook request. Event times, recipient MX name, SMTP code, enhanced code, response text,
attempt count, and the complete forwarded log record are retained in the append-only journey timeline. The
documented KumoMTA [Log Record schema](https://docs.kumomta.com/reference/log_record/) does not
include a next-retry timestamp; `next_retry_at` is therefore unset for these records rather than
being estimated. KumoMTA-sourced jobs are excluded from the Stalwart queue reconciler so their
status is not inferred from absence in Stalwart's queue.

KumoMTA event field names and record types follow the official [Log Record schema](https://docs.kumomta.com/reference/log_record/),
[durable webhook guide](https://docs.kumomta.com/userguide/operation/webhooks/), and
[`configure_log_hook`](https://docs.kumomta.com/reference/kumo/configure_log_hook/) reference
for the pinned `2026.09.29-b90d8bc1` image. The hook batches up to 100 records with a two-second
latency target, retries from one minute up to 20 minutes, and expires queued hook records after
three days. KumoMTA discards expired hook messages and emits their `Expiration` records; that
terminal outcome is forwarded if the hook is available. The worker also logs a root-filesystem
warning if free space falls below 12% or free inodes fall below 20%. Deploy refuses a root
filesystem with less than 10 GB or 15% free space, or less than 25% free inodes.

To estimate the data-spool message count without walking the full spool, run the sampler against
the KumoMTA Docker volume mountpoint. It uses `ls -f` on only three of the 256 hash shards:

```sh
spool_volume="$(docker volume inspect --format '{{.Mountpoint}}' email-platform_kumomta-data)"
scripts/kumomta-spool-stats.sh "$spool_volume/data"
```

The estimate is approximate and emits a warning above one million messages by default; an
optional second argument overrides that warning threshold.

## KumoMTA host-network operations

The KumoMTA bundle is pinned to `ghcr.io/kumocorp/kumomta:2026.09.29-b90d8bc1` and runs with
host networking on the application host. It binds only an authenticated HTTPS injection/metrics
listener to the Docker host-gateway address (default `172.17.0.1:8000`); it does not listen for
SMTP on port 25. Stalwart retains inbound SMTP on 25/465/587. The KumoMTA Compose overlay publishes
the signed event webhook to the API's loopback-only host port 18080 and moves the egress probe to
host networking, including when Stalwart itself remains on the Docker bridge.
Kumo's separate [ESMTP listener and AUTH guide](https://docs.kumomta.com/userguide/configuration/smtplisteners/)
is intentionally not enabled; injection uses the HTTPS API instead. Its authenticated `/metrics`
endpoint exposes Prometheus text format per the
[metrics reference](https://docs.kumomta.com/reference/http/kumod/metrics_get/).

### Configure the outbound addresses

Configure the dedicated IPv4 source on `eth0` and set `KUMOMTA_EGRESS_IPV4_SOURCE` to that
address. IPv4 is the primary path and is required when KumoMTA is enabled. IPv6 is optional: leave
`KUMOMTA_EGRESS_IPV6_SOURCE` empty to run IPv4-only. If configured, KumoMTA uses IPv4 for MX
hosts with IPv4 addresses and IPv6 only when the recipient MX has no IPv4 address. Configure any
IPv6 address persistently with the host's network manager; do not assume a transient
`ip addr add` survives reboot. The repository cannot verify provider allocation, prefix, route, or
reverse-DNS controls. These behaviors use Kumo's
[`lookup_mx`](https://docs.kumomta.com/reference/kumo.dns/lookup_mx/),
[`lookup_addr`](https://docs.kumomta.com/reference/kumo.dns/lookup_addr/), and
[`ip_lookup_strategy`](https://docs.kumomta.com/reference/kumo/make_egress_path/ip_lookup_strategy/)
APIs.

Hostinger's measured limit is about five new outbound port-25 connections per minute total on
this IP; one IPv4 SMTP connection carried 20 Gmail messages in six seconds without issue. The Kumo
shaping defaults keep per-provider connection counts at one or two, reuse connections for up to
100 deliveries, and start Gmail, Yahoo, Outlook, and other-provider message rates at one message
per second. The `max_message_rate` values in `infrastructure/kumomta/shaping.toml` are the warm-up
knob; increase them gradually only after reviewing delivery, deferral, bounce, and complaint
results. Sendwise's warm-up, daily quota, recipient-domain limits, and concurrency controls remain
in force.

The policy applies a shared maximum of two simultaneous outbound connections across destination
sites using [`additional_connection_limits`](https://docs.kumomta.com/reference/kumo/make_egress_path/additional_connection_limits/).
Kumo's documented [`max_connection_rate`](https://docs.kumomta.com/reference/kumo/make_egress_path/max_connection_rate/)
is scoped to a source/destination-site pair, so the
default of three per minute is **not** a hard aggregate cap across all distinct MX sites. The
current documented Kumo policy API does not provide a global connection-creation rate limiter.
Do not treat this per-site rate as proof of a global three-per-minute ceiling; a strict aggregate
cap would need a separate host-level enforcement design.

KumoMTA's shaping policy caps connection establishment at one per minute for Yahoo and Outlook
and times out SMTP connects after eight seconds, preventing hung provider connects from monopolizing
the shared connection slots. Its egress probe checks Gmail, Yahoo, Outlook, and a generic SMTP host
independently every 15 minutes. Two consecutive failures block only the matching recipient provider;
one success recovers it. Stalwart continues to alternate IPv4/IPv6 family probes and uses its
existing aggregate gate. Readings older than three intervals are unknown and fail-open.

The probe writes directly to the application's PostgreSQL database and is deployed on this same
host. The separate-send-node procedure below is not currently supported by the egress gate: a probe
running remotely cannot update the application's status. Do not move KumoMTA to another node and
resume campaign traffic until authenticated remote health reporting has been implemented and
verified.

### DNS, DKIM, and cutover

For each sending/envelope domain, publish:

- An AAAA record for the send hostname (for example `send1.<your-domain>`) pointing to the
  provider-assigned IPv6 source. Publish an A record only if the host has a stable IPv4 source.
- A matching PTR for the IPv4 source and optional IPv6 source, arranged with the
  hosting provider. Forward and reverse names should be consistent.
- SPF authorizing the actual KumoMTA source addresses: include `ip4:<assigned-address>` and
  `ip6:<assigned-address>` only when IPv6 is configured. Merge these mechanisms into the existing SPF
  record; do not publish multiple SPF records.
- The DKIM TXT record shown in Sendwise's Domains page for the domain's selector and public key.
  Securely download the corresponding private key as an owner/admin and import it on the host with
  `scripts/kumomta-import-dkim-key.sh`. The importer writes both the selector and KumoMTA's required
  signed-header list to that domain's `dkim_data.toml` table. Worker startup rejects any domain
  table missing either field. The private key remains outside version control.
- A DMARC record at `_dmarc.<domain>`. Start with a monitored policy appropriate to the domain's
  current DMARC posture, review aggregate reports, then tighten policy deliberately.

KumoMTA's DKIM setup follows the official
[DKIM guide](https://docs.kumomta.com/userguide/configuration/dkim/). Its shaping file uses the
community [traffic-shaping helper format](https://docs.kumomta.com/userguide/trafficshaping/shapingfiles/):
default and Google, Yahoo, and Outlook delivery are capped at one message/second, alongside low
connection limits and up to 100 deliveries per connection. Treat `max_message_rate` as the
provider warm-up knob and increase gradually after reviewing delivery, deferral, bounce, and
complaint results. Sendwise's existing warm-up, daily quota, recipient-domain rates, and concurrency
controls remain authoritative; do not raise them just because KumoMTA is available.

To cut over, configure the addresses, DNS, secrets, TLS certificate, and DKIM keys first. Confirm
that the KumoMTA container is running, its authenticated metrics target is healthy, and the IPv4
egress reading is fresh. Send a low-volume canary from a verified domain and inspect the
append-only recipient journey for Reception and Delivery events before increasing volume. The
injection endpoint's `envelope_sender`, `content`, `recipients`, `metadata`, and `template_dialect`
fields follow the official [HTTP injection API](https://docs.kumomta.com/reference/http/kumod/api_inject_v1_post/)
and [Recipient schema](https://docs.kumomta.com/reference/http/kumod/schemas/Recipient/); Basic
authentication follows
[`http_server_validate_auth_basic`](https://docs.kumomta.com/reference/events/http_server_validate_auth_basic/).

`scripts/deploy.sh` adds the pinned KumoMTA Compose overlay automatically when
`CAMPAIGN_TRANSPORT=kumomta`. The transport selector is global, not per-campaign. For an
operational per-campaign fallback, pause all campaigns except the affected campaign, switch the
global selector to `stalwart`, deploy, and resume only that campaign after confirming it has no
ambiguous KumoMTA submission in flight. Kumo's injection API does not expose a server idempotency
key, so do not replay a KumoMTA-accepted or ambiguous submission through Stalwart. Other campaigns
must remain paused during this global transport change; this is staged fallback, not simultaneous
per-campaign transport routing.

### IPv6 outage / separate send-node fallback

If the provider disables or destabilizes optional IPv6, KumoMTA continues on its primary IPv4 path.
If the IPv4 path is constrained, keep campaign sending paused and provision a separate send node
with verified outbound port 25 and a dedicated IPv4 address (plus IPv6 if available), then configure
its persistent interface, PTR, A/AAAA,
SPF, firewall, and WireGuard path to the application host. Bind KumoMTA's HTTP listener only to its
WireGuard address, set `KUMOMTA_INJECT_HOSTNAME` to the TLS certificate name and point
`KUMOMTA_INJECT_URL` at that private address. Set `KUMOMTA_WEBHOOK_URL` to the application's
reachable webhook address over the private tunnel, preserving timestamped HMAC signing. Provision
the same DKIM keys securely on the send node; never copy them through logs or commit them. Do not
resume campaign traffic until remote egress-health reporting has been implemented and verified. Do
not expose the injection listener or webhook to the public Internet.

**Current limitation:** the existing egress probe persists directly to local PostgreSQL, so it
cannot feed the application gate from a separate node. The steps above describe the required
network and mail configuration, not a ready-to-enable remote deployment. Keep campaigns paused
until remote probe reporting is implemented and the dashboard confirms fresh per-family readings.

### Inbound bounce collector follow-up

Stalwart remains the inbound receiver for `bounces.<domain>`, but this repository does not yet
include a mailbox/SMTP delivery rule that parses those inbound DSNs, extracts the VERP recipient,
and forwards the result to Sendwise. The existing bounce webhook can process a parsed notification;
the Stalwart-to-webhook collector is still a follow-up. Until it is deployed and tested end to end,
monitor the bounce mailbox and do not assume KumoMTA bounces are automatically reflected in
recipient journeys or contact suppressions.

## Current implementation status
The delivery worker and PostgreSQL-backed recovery path are covered by repository tests. Live SMTP delivery and production Stalwart configuration are not verified by those tests.
- The worker records successful Stalwart submission as `submitted`; it does not claim inbox delivery.
- Production SMTP now requires STARTTLS and configured SMTP credentials. Development may explicitly allow an insecure local transport.
- Temporary SMTP errors are deferred with exponential backoff; exhausted or permanent SMTP errors become `failed`.
- **Hard-bounce classification → automatic contact suppression:** Permanent (5xx) SMTP failures are classified as hard bounces. The contact is added to the `suppressions` table (reason `hard_bounce`), marked `suppressed` on the `contacts` record, and the delivery job is marked `bounced` so it is never retried.
- **Inbound DSN / FBL processing:** `POST /api/v1/webhooks/bounce` and `POST /api/v1/webhooks/complaint` endpoints accept inbound bounce/DSN and feedback-loop notifications from Stalwart (or another SMTP relay). The affected contact is suppressed immediately (reason `complaint` or `hard_bounce`) and any in-flight delivery jobs are marked bounced.
- **Dead-letter queue and manual replay:** Exhausted or aged-out jobs are moved to the `dead_letter_queue` table. `GET /api/v1/delivery/dead-letter` lists unreplayed dead-lettered jobs; `POST /api/v1/delivery/dead-letter/{id}/replay` re-queues a job for retry.
- **Per-domain concurrency limits:** The worker limits simultaneous outbound SMTP connections per recipient domain (default 10, configurable via `DOMAIN_CONCURRENCY_LIMIT`).
- **Tenant quotas and abuse pause:** `organization_settings` stores `max_daily_emails`, `max_bounce_rate`, `max_complaint_rate`, and `paused_until`. The worker checks daily email usage against the quota and refuses sends for paused organizations.
- **Maximum message age:** Jobs older than `MAX_MESSAGE_AGE` (default 48h) are dead-lettered rather than retried.
- Inbound DSN/feedback-loop processing, guaranteed remote-MX acceptance, per-domain concurrency, tenant quotas, and maximum message age were previously not implemented; they are now implemented but still require end-to-end integration testing against a live Stalwart/SMTP relay.
- A permanent SMTP rejection now fails the job and automatically suppresses the contact (hard bounce) or dead-letters it (max attempts exceeded).
- The current unsubscribe footer has a link and RFC 8058 headers; a configurable physical mailing address is not yet included.

The remaining sections describe the intended operating policy and required production work, not a claim that every control is implemented.

## Delivery semantics (do not confuse these)
- `queued` — job accepted into the platform, awaiting a worker.
- `submitted` — Stalwart (SMTP) accepted the message for relay. This is **not** inbox delivery.
- `accepted` — receiving MX confirmed acceptance (when a positive SMTP final response is observed).
- `deferred` — temporary rejection (4xx); retried with exponential backoff.
- `bounced` — permanent rejection (5xx hard bounce); contact suppressed.
- `complained` — spam complaint; contact suppressed immediately.
- `unsubscribed` — recipient opted out; suppressed immediately.
- `failed` — delivery could not be completed after max attempts.

SMTP acceptance alone never equals successful inbox delivery. Bounce/complaint events are
processed as separate events and update `message_events` and `suppressions`.

## Stalwart configuration (development starting point)
`docker-compose.yml` runs the pinned Stalwart image on hostname `mail.localhost`
with SMTP ports 25/465/587 and its management listener on 8080. Development
uses the default bridge-network Compose setup. On Linux hosts where Docker NAT
blocks outbound SMTP, use the separate `docker-compose.host-network.yml`
override described in the deployment runbook.

- A static public IP.
- Confirmed outbound port 25 access (verify with the hosting provider).
- PTR / reverse DNS matching the sending hostname.
- Valid forward DNS (A/AAAA) for the sending hostname.
- TLS certificates for SMTP.
- SPF, DKIM, DMARC DNS records for each sending domain.
- Firewall restricting SMTP submission/admin ports.
- DKIM private keys stored securely (secret manager / encrypted at rest), never logged.

## Stalwart outbound port 25
If campaign jobs stay **submitted forever, nothing delivered**, the worker may have successfully
handed messages to Stalwart while Stalwart's outbound connections to recipient MX servers are being
dropped. Check outbound TCP/25 from the host:

```sh
sudo tcpdump -ni eth0 'tcp dst port 25 and (tcp[tcpflags] & tcp-syn != 0)'
```

Compare the same TLS/SMTP connection from the bridge-network Stalwart container and a temporary
host-network container using the same image:

```sh
docker compose exec -T stalwart sh -c \
  'timeout 15s openssl s_client -4 -connect gmail-smtp-in.l.google.com:25 -starttls smtp -brief </dev/null'

docker run --rm --network host --entrypoint sh \
  stalwartlabs/stalwart@sha256:73c684a84c24f5b4206ec266a8deb8986fe44a9f623997e07f084388d943c8bd \
  -c 'timeout 15s openssl s_client -4 -connect gmail-smtp-in.l.google.com:25 -starttls smtp -brief </dev/null'
```

If `tcpdump` shows bridge-container SYNs leaving `eth0` without SYN-ACKs while a
host-network connection succeeds, compare packet TTL before changing container
sysctls. On this host, containers at the default TTL 64 reached external port 25
in 9 of 9 tests while TTL 65 failed in 3 of 9, and Stalwart with TTL 65 stayed
blocked for over an hour. The `net.ipv4.ip_default_ttl=65` workaround is harmful
on this host and must not be set. Enable the host-network Compose override
instead of changing TTL or other sysctls.

The outbound smoke-test host defaults to `gmail-smtp-in.l.google.com` and can be overridden with
`OUTBOUND_SMTP_CHECK_HOST`. Set `SKIP_OUTBOUND_SMTP_CHECK=true` only in environments that
intentionally have no internet access.

## Domain verification
Each sending domain must be verified before campaigns can send from it (enforced when
`REQUIRE_VERIFIED_DOMAIN=true`). Verification performs actual DNS lookups:

- SPF: `TXT` record at the domain apex starting with `v=spf1`.
- SPF must authorize the actual Stalwart sending host. Set `SPF_INCLUDE` to the
  platform SPF domain that authorizes it; the `mx` fallback only works when
  the sending domain's MX points to Stalwart.
- DKIM: `TXT` record at `<selector>._domainkey.<domain>` containing `v=DKIM1` and `p=`.
- DMARC: `TXT` record at `_dmarc.<domain>` starting with `v=DMARC1`.

Statuses: `pending` → `verified` (all required records present) → `misconfigured` (records missing
or invalid). Verification does not pretend to pass; missing DNS blocks sending.
Deleting a sending domain removes its Sendwise domain and sender-identity records;
it does not remove DNS entries from the external DNS provider.

## Target bounce classification
| Type | SMTP signal | Action | Status |
|------|-----------|--------|--------|
| Hard bounce | 5xx permanent rejection | Suppress address, mark job bounced | ✅ Implemented |
| Soft bounce / deferral | 4xx temporary failure | Retry with exponential backoff | ✅ Implemented |
| Permanent rejection | 5xx after max attempts | Dead-letter, mark failed | ✅ Implemented |
| Complaint | Feedback loop / FBL event | Suppress immediately | ✅ Implemented via webhook |
| Blocked | Reputation/blocklist rejection | Mark bounced, investigate | ✅ Implemented |

## Retry policy
Implemented exponential backoff: `2^(attempt-1)` minutes, capped at 6 hours by the current
worker implementation. Max attempts default to 5 and are configurable via
`MAX_DELIVERY_ATTEMPTS`. **Maximum message age** is enforced via `MAX_MESSAGE_AGE`
(default 48h): jobs older than this are dead-lettered rather than retried.
Exhausted jobs are moved to the dead-letter queue (`dead_letter_queue` table) and can be
manually replayed via `POST /api/v1/delivery/dead-letter/{id}/replay`. Per-domain
concurrency limits are enforced at runtime (configurable via `DOMAIN_CONCURRENCY_LIMIT`).
Automatic operational pause on abuse signals is supported via
`organization_settings.paused_until`.

## Idempotency and crash recovery
- Every delivery job has a unique `id` and `message_id`.
- Before submitting, the worker checks persisted job status; a job already in a terminal state
  is not re-submitted.
- After a successful SMTP submission but before DB update (uncertain outcome), the job is
  reconciled on the next poll: `submitted` jobs are not duplicated.
- Worker startup calls `RepublishPending` with a 500-job batch. It atomically claims due deferred
  jobs and queued jobs that have not yet been successfully published.
- Startup recovery uses the same atomic claim and publish path as the scheduler.
  Every `SCHEDULER_INTERVAL` (15 seconds by default), each worker claims and republishes up to
  1,000 due jobs. Claims use `FOR UPDATE SKIP LOCKED`; only jobs for `sending` campaigns qualify,
  so multiple workers cannot claim the same job and paused/cancelled campaigns remain untouched.
- Migration `0035_delivery_job_publish_claims.sql` stores the claim and NATS-publish timestamps.
  Failed publishes return a job to `deferred` with a 15-second minimum retry delay; stale,
  unpublished claims can be reclaimed after five minutes. NATS publishes use the delivery-job ID
  as the message ID for broker deduplication.
- Warm-up-cap and domain-quota deferrals keep their next eligible time and clear publish markers.
  On resumption the job passes through normal worker checks again; changing or clearing a domain's
  warm-up override makes its deferred jobs due immediately, without bypassing quotas or safety
  controls.
- Job processing is idempotent: `max_deliveries` on the NATS consumer plus DB status checks.
- Campaign managers can cancel active campaigns. Completed and failed campaigns can be deleted;
  active campaigns must be cancelled before deletion.

## Sending limits and warm-up
- Conservative defaults: 20 emails/second per worker, max 5 attempts.
- Verified sender domains required; tenant quotas enforced.
- New sending IPs require warm-up: gradual volume increase, reputation monitoring,
  separate transactional/marketing identities.
- Per-domain concurrency controls, tenant quotas, and automatic operational pause on abuse signals
  are implemented in the worker and should still be validated against production configuration.

## Delivery reliability controls
- Migrations `0036_delivery_reliability.sql` and `0037_domain_warmup_graduation.sql` add delivery
  failure-age and processing lease fields, and per-domain warm-up graduation fields.
- `MAX_MESSAGE_AGE` applies only to repeated transient delivery failures, measured from
  `failure_started_at`. Warm-up, quota, pause, suspended-workspace and admin deferrals clear the
  delivery-age clock and never expire for age. A scheduler wake or override change restarts the
  eligible window.
- SMTP connection, greeting EOF, TLS and relay-infrastructure failures do not consume recipient
  delivery attempts or dead-letter jobs. The SMTP circuit breaker stops job intake after five
  consecutive infrastructure failures in 30 seconds, doubles the cool-down from 30 seconds to at
  most five minutes, and allows one probe to recover.
- Due deferred jobs and stale/processing/queued jobs are claimed atomically with
  `FOR UPDATE SKIP LOCKED`. Publishing is deduplicated with the delivery-job ID as the NATS
  message ID. `NATS_STALE_PUBLISH_TIMEOUT` defaults to ten minutes.
- Dead-letter replay is idempotent. Replay resets attempts and the failure-age clock and only
  requeues jobs that have not already submitted, accepted or delivered.
- Docker campaign workers must use `stalwart:587` for `SMTP_ADDR` and the public relay hostname
  for `SMTP_HOST` (TLS certificate identity). Do not point the worker at the host's public IP.

## Compliance
- RFC 8058 one-click unsubscribe: `List-Unsubscribe` and `List-Unsubscribe-Post` headers on
  marketing messages; clear unsubscribe link in every email.
- Signed, expiring unsubscribe/preference tokens (365-day TTL).
- Open tracking treated as approximate (privacy protections, image blocking).
- Include a physical mailing address in marketing emails where required by law; the current footer does not yet provide a configurable address.
- No purchased-list blasting, no sender-identity concealment, no spam-enabling features.

## Monitoring
Track: queue backlog, worker throughput, SMTP connection failures, deferred messages,
hard bounce rate, complaint rate, unsubscribe rate, authentication failures, disk space.
Alert on: queue growth, worker failure, Stalwart unavailable, database unavailable, high
bounce/complaint rates, domain authentication failures.

## Recipient delivery journey

Migration `0039_delivery_journey.sql` adds tenant-scoped current journey state and an
append-only, event-hash-deduplicated timeline per campaign recipient. The API exposes
`GET /api/v1/campaigns/{id}/recipients/{recipientId}/journey`; campaign reports expose
stage counts and the stale-submission count, and recipient CSV exports include the last
stage, SMTP code, reason, attempt count, and remote MX host.
The migration is forward-only. For an application rollback, revert the application
image while leaving these additive columns, tables, and status constraints in place;
do not delete journey events or restore the ambiguous legacy `accepted` label.

The customer UI calls the final positive SMTP result **Accepted by recipient server**.
That means only that the recipient's mail server accepted the message; it never means
inbox placement. `submitted_to_mail_server` means Stalwart accepted the SMTP submission.
Events are correlated by the signed VERP return path, Stalwart span ID, or transport
Message-ID, and all persisted records are organization scoped.

The pinned Stalwart image emits delivery telemetry as signed JSON batches. Its
`X-Signature` is Base64 HMAC-SHA256 over the raw request body; this differs from the
timestamped signature on the inbound DSN endpoint. For the pinned `v1.0.3` build, the
configured event set includes `delivery.attempt-start`, `delivery.attempt-end`,
connection/TLS/SMTP failures, `delivery.completed`, `delivery.delivered`,
`delivery.failed`, `delivery.dsn-success`, `delivery.dsn-temp-fail`,
`delivery.dsn-perm-fail`, and `queue.rescheduled`.

Configure the Stalwart webhook using the dry-run-by-default script. Do not put
credentials on the command line or in shell history; supply them as environment
variables through the operator's secret manager:

```sh
export STALWART_MANAGEMENT_URL='http://127.0.0.1:8081'
export STALWART_ADMIN_USERNAME='<operator>'
export STALWART_ADMIN_PASSWORD='<secret-manager value>'
export STALWART_EVENTS_WEBHOOK_URL='https://<sendwise-host>/api/v1/webhooks/stalwart-events'
export WEBHOOK_SECRET='<same secret configured for Sendwise>'
./scripts/configure-stalwart-events.sh
./scripts/configure-stalwart-events.sh --apply
```

The default invocation makes no network request. `--apply` creates or updates the
matching webhook on the Stalwart JMAP API. Never enable invalid TLS certificates for a
production endpoint. The Sendwise deploy smoke test verifies that the telemetry route
rejects an unsigned body and accepts a signed empty test batch without creating data.

The worker reconciles stale submitted/relaying recipients against Stalwart's JMAP
queue with one queue snapshot per tick: it pages `x:QueuedMessage/query` and
`x:QueuedMessage/get`, respects the JMAP session `maxObjectsInGet`, and indexes
messages by lower-cased VERP `returnPath`. DSN queue messages (`flags.dsn`) are
counted but ignored for campaign-recipient matching.

Recipient `status` is decoded as either the legacy string form or the tagged object
form. `@type` mapping is case-insensitive: `Scheduled` -> `relaying`,
`TemporaryFailure` -> `deferred_by_recipient`, `PermanentFailure` -> `bounced`,
`Completed` -> `accepted_by_recipient_server` (4xx/5xx SMTP response codes still take
precedence). Unknown `@type` values or unknown shapes never fail the decode; they
are recorded as `accepted_final_state_unknown` with the raw `@type`/reason included.
Field mapping uses `responseHostname`, `responseCode`, `responseEnhanced`, and
`responseMessage` falling back to `errorMessage`/`errorType`; attempt is
`retryCount + 1`; next retry is `retryDue`, else message `nextRetry`.

Per-job reconciliation errors are isolated: the worker logs a WARN with job id and a
short reason, updates `journey_last_reconciled_at` and `journey_attempts` so the job
goes to the back of the line, and continues the batch. The tick aborts only after 5
consecutive infrastructure failures (auth/connection/TLS/session/EOF). If the queue
snapshot is incomplete or errors midway, no job is marked not found. When a complete
snapshot does not contain the candidate, the job is recorded as
`accepted_final_state_unknown` with reason
`"left Stalwart queue; final outcome not reported"`.

### Inspecting and purging the Stalwart queue

Use `scripts/stalwart-queue.sh` on the Stalwart host. It accepts only loopback
management URLs. `STALWART_URL` defaults to `http://127.0.0.1:8080` when
`STALWART_HOST_NETWORK=true` and `http://127.0.0.1:8081` otherwise. Supply
`STALWART_ADMIN_USERNAME` and `STALWART_ADMIN_PASSWORD` through the operator's
secret manager or a non-echoing prompt; the password is written only to a
mode-0600 temporary curl config and is never printed.

```sh
export STALWART_HOST_NETWORK=true
export STALWART_URL=http://127.0.0.1:8080
read -r -p "Stalwart admin username: " STALWART_ADMIN_USERNAME
read -r -s -p "Stalwart admin password: " STALWART_ADMIN_PASSWORD
printf '\n'
export STALWART_ADMIN_USERNAME STALWART_ADMIN_PASSWORD

./scripts/stalwart-queue.sh list
./scripts/stalwart-queue.sh purge --return-path-domain bounces.pipsleague.com --older-than 7d
./scripts/stalwart-queue.sh purge --dsn-only
./scripts/stalwart-queue.sh purge --dsn-only --apply
```

`list` reports the total, campaign/DSN counts, recipient status types, the top
10 recipient domains, age buckets, and return-path domains. Queue details are
paged using the JMAP session's `maxObjectsInGet`. DSNs are identified by
`returnPath == "<>"` or `flags.dsn`. Purge is a dry run unless `--apply` is
present: it reports the match count and at most five sample ids with recipient
local parts masked. Filters may be combined; a filter is required unless using
`--all`. The all-queue switch is refused without `--i-understand`, including
for dry runs:

```sh
./scripts/stalwart-queue.sh purge --all --i-understand
./scripts/stalwart-queue.sh purge --all --i-understand --apply
```

Applied deletions are sent in batches of at most 200, with progress printed
between requests. The script takes a fresh queue snapshot afterwards and
reports the number of matching messages remaining; it exits with an error if
the snapshot was incomplete, any deletion failed, or matching messages remain.
It requests only `id`, `createdAt`, `returnPath`, `recipients`, and `flags`;
message bodies and full recipient lists are never displayed. To run its isolated
fixture test without contacting Stalwart, use
`scripts/test-stalwart-queue.sh`.

The script makes these JMAP calls:

1. HTTP `GET /jmap/session` to read `maxObjectsInGet`.
2. HTTP `POST /jmap/` with `x:QueuedMessage/query` to page queue ids, followed
   by `x:QueuedMessage/get` for each page. The get requests specify only the
   five properties listed above.
3. Only for `purge --apply`, `x:QueuedMessage/set` with a `destroy` array of up
   to 200 ids per request.
4. After an applied purge, repeats the query/get snapshot calls to verify the
   remaining matching count. `list` and default dry-run purges never call
   `x:QueuedMessage/set`.

Configure reconciliation with `DELIVERY_JOURNEY_RECONCILE_INTERVAL` (default `1m`),
`DELIVERY_JOURNEY_RECONCILE_BATCH` (default `100`), `DELIVERY_JOURNEY_STUCK_AFTER`
(default `30m`), and optional `DELIVERY_JOURNEY_LEGACY_BOUNCE_DOMAINS` (comma-
separated old bounce domains to match after `BOUNCE_DOMAIN` rotation, e.g.
`bounces.pipsleague.com`).

Each tick emits an INFO log `delivery journey reconciliation tick` with
`candidates`, `queue_size`, `dsn_in_queue`, `found`, `not_found`, `errors`,
`stages`, and `duration`. The `DeliveryJourneyStuck` Prometheus warning fires while
`delivery_journey_stuck_messages` is nonzero. The gauge is exported on the worker
metrics address (`WORKER_METRICS_ADDR`, default `:9091`):

```sh
curl -fsS http://127.0.0.1:9091/metrics | grep delivery_journey_stuck_messages
```

### Delivery timeline and exports

`delivery_journey_events` is append-only. Each event carries a UTC timestamp and a
source (`sendwise`, `stalwart_webhook`, `reconciliation`, `dsn`, `backfill`, or
`tracking`). Timeline event types include `queued`, `picked_up`, `processing`,
`smtp_attempt`, `deferred_by_sendwise`, `submitted_to_mail_server`, `relaying`,
`deferred_by_recipient`, `accepted_by_recipient_server`, `bounced`, `expired`,
`failed`, and `accepted_final_state_unknown`. SMTP attempt/deferral events include
remote MX host, SMTP code, enhanced code, reason, attempt number, and next retry
time when available from Sendwise or Stalwart telemetry.

The campaign report recipient panel shows the full timeline with full UTC timestamps
and local time on hover. Campaign-level delivery events can be exported as CSV from:

```sh
curl -fsS -H "Authorization: Bearer <token>" \
  "https://<host>/api/v1/campaigns/<campaign-id>/journey/events/export" -o journey-events.csv
```

### Delayed messages

Recipients in `submitted_to_mail_server` or `relaying` with no recent Stalwart event
older than `DELIVERY_JOURNEY_STUCK_AFTER` (default `30m`) are shown as **Delayed**
in the campaign report with the latest Stalwart reason. Delayed is a visibility
signal; it does not fabricate a terminal outcome.

### Outbound SMTP egress health

The `egress-probe` service checks outbound TCP port 25 connectivity every
`DELIVERY_EGRESS_CHECK_INTERVAL` (default `15m`, timeout
`DELIVERY_EGRESS_CHECK_TIMEOUT`, default `5s`) to the hosts in
`DELIVERY_EGRESS_CHECK_HOSTS` (comma-separated `host:port`, default
`gmail-smtp-in.l.google.com:25,mta5.am0.yahoodns.net:25,outlook-com.olc.protection.outlook.com:25,mail.protonmail.ch:25`).
In default Compose mode the probe shares Stalwart's network namespace. With
`docker-compose.host-network.yml`, both Stalwart and the probe use host
networking, so the probe measures the same outbound route without Docker bridge
NAT. The worker never probes or pauses sending based on its own container
network; it reads `delivery_egress_health` and, for KumoMTA, the
`delivery_egress_targets` table for metrics and the optional provider-specific
sending gate.

Hysteresis prevents flapping: a target becomes `blocked` only after 2 consecutive failed checks
and recovers after 1 successful check. For `CAMPAIGN_TRANSPORT=kumomta`, the probe checks all four
configured targets (Gmail, Yahoo, Outlook, generic) each cycle and stores their states in
`delivery_egress_targets`. KumoMTA worker jobs are deferred only when their recipient's provider
target is currently blocked. Gmail keeps flowing if Yahoo or Outlook is blocked; campaign queueing
is not globally paused by one provider's failure. Stalwart retains the existing aggregate IPv4/IPv6
gate. The probe stays running after failures and checks again at the configured interval (normally
15 minutes); it does not restart-loop while outbound SMTP is blocked.
`scripts/sync-stalwart-certs.sh` restarts `egress-probe` after restarting
Stalwart.
`scripts/deploy.sh` builds and starts `egress-probe` (after Stalwart is up),
and its smoke test waits for `delivery_egress_health.checked_at` to advance
within two check intervals (capped). The smoke check is skipped when
`SKIP_OUTBOUND_SMTP_CHECK=true` and warns, rather than failing, when
`DELIVERY_EGRESS_GATE_ENABLED=false`.

Staleness is fail-open: if the last reading is older than
`3 * DELIVERY_EGRESS_CHECK_INTERVAL`, the worker gate, the
`GET /api/v1/delivery/egress-health` API, the dashboard, and the worker metrics
treat the state as `unknown` with a visible "probe not reporting" state. Stale
readings never pause sends.

Results are stored in `delivery_egress_health` and, for KumoMTA, in
`delivery_egress_targets`. They are exposed via `GET /api/v1/delivery/egress-health`
and included in analytics overview as `egress_health`; KumoMTA responses include
a `targets` map.

`DELIVERY_EGRESS_GATE_ENABLED` (default `true`) is a master switch for the send
pause. When enabled and status is `blocked`, Stalwart pauses new queueing and
defers picked jobs. For KumoMTA, only jobs belonging to a blocked recipient
provider are deferred; queueing for other providers continues. Sends resume
automatically when checks recover. When disabled, the dashboard and API still
report egress status, but nothing is paused.

Metrics on the worker metrics address (`:9091`), refreshed by the worker from the
database:

```sh
curl -fsS http://127.0.0.1:9091/metrics | grep delivery_egress
# or, if curl is unavailable in the image:
wget -qO- http://127.0.0.1:9091/metrics | grep delivery_egress
```

`delivery_egress_blocked` is `1` when egress is blocked and `0` otherwise.
`delivery_egress_last_check_timestamp_seconds` records the last check time.
Prometheus alert `DeliveryEgressBlocked` fires at critical severity after 5 minutes
blocked.

### Safe sending speed defaults

Do not raise sending limits blindly; respect warm-up and recipient-domain/provider
limits.

- `SENDING_RATE_PER_SECOND` (default `20`): global Sendwise worker send rate. Keep
  low on new or recovering IPs/domains; increase only after warm-up metrics are
  healthy.
- `DOMAIN_CONCURRENCY_LIMIT` (default `10`): per-recipient-domain worker
  concurrency. Conservative default to avoid provider throttling.
- `RECIPIENT_DOMAIN_RATE_LIMITS`: use tighter limits for large providers where
  needed; keep `default` conservative.

Stalwart queue/retry settings should favor quick initial recovery without aggressive
flooding. Recommended safe starting point: first retries after 1-5 minutes, then
back off (for example 15m, 30m, 1h, 2h...) up to the configured max message age.
Do not configure hour-long initial retry gaps for transient 4xx/connection failures.
Review Stalwart's queue concurrency and retry schedule in Stalwart configuration
and keep them aligned with Sendwise warm-up and domain limits.

The campaign report shows per-campaign stage summary counts (queued, submitted,
relaying, deferred, accepted by recipient server, bounced, expired) and refreshes
automatically.

The super-admin Campaigns console provides a cursor-resumable historical backfill.
First run **Preview next batch** to see counts without writes, then **Apply next
batch** to record those reconciled states. Both operations require fresh MFA and a
typed reason and are written to the immutable admin audit log. Continue batches using
the returned cursor; jobs are never republished or resent by this operation. Jobs
without tracking rows are counted as `untracked`; missing Stalwart queue records
become `accepted_final_state_unknown`.

The campaign's **Delivery jobs** panel shows the oldest unresolved messages, their
last known journey stage/error, and the count older than the configured stuck
threshold. Investigate these with the configured JMAP poller and signed event stream;
do not use manual SQL updates to fabricate recipient outcomes.
