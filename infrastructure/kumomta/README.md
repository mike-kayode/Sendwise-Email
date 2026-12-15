# KumoMTA on the app host

This bundle pins KumoMTA to `ghcr.io/kumocorp/kumomta:2026.09.29-b90d8bc1`. It runs with host networking, while its HTTPS listener binds only to the Docker host-gateway address (default `172.17.0.1:8000`). It does not configure `kumo.start_esmtp_listener` or bind public port 25; Stalwart retains inbound SMTP on 25/465/587. Kumo's [SMTP listener and AUTH guide](https://docs.kumomta.com/userguide/configuration/smtplisteners/) describes the ESMTP path, which this deployment intentionally does not enable.

The worker reaches injection at `https://host.docker.internal:8000/api/inject/v1` using HTTP Basic auth (`sendwise` plus `KUMOMTA_INJECT_TOKEN`). The listener is restricted to the host-gateway interface, uses a locally trusted TLS certificate, and requires the token. Keep this on the local Docker bridge; do not publish or firewall-forward port 8000 to the Internet.

## Host egress addresses

Configure the dedicated IPv4 source on `eth0` and set `KUMOMTA_EGRESS_IPV4_SOURCE` to that
address. IPv4 is the primary path and is required when KumoMTA is enabled. IPv6 is optional: leave
`KUMOMTA_EGRESS_IPV6_SOURCE` empty to run IPv4-only. If configured, KumoMTA uses IPv4 for MX
hosts with IPv4 addresses and IPv6 only when the recipient MX has no IPv4 address. The Kumo policy
binds each path to its configured source and uses the matching `Ipv4Only` or `Ipv6Only` lookup
strategy. DNS lookup errors fail the queue configuration instead of silently selecting a different
family.

The measured Hostinger limit is about five new outbound port-25 connections per minute total on
this IP; one IPv4 SMTP connection carried 20 Gmail messages in six seconds without issue. The
shaping defaults keep per-provider connection counts at one or two, reuse connections for up to
100 deliveries, and start Gmail, Yahoo, Outlook, and other-provider message rates at one message
per second. The worker's `KUMOMTA_INJECT_RATE` (three messages per second by default) limits
injection independently of the generic worker rate so ready queues do not grow faster than
provider delivery. The `max_message_rate` values in `shaping.toml` are the warm-up knob; increase
them gradually only after reviewing delivery, deferral, bounce, and complaint results. Sendwise's
existing warm-up, daily quota, recipient-domain limits, and concurrency controls remain in force.

The durable log hook sends only Reception, Delivery, Bounce, AdminBounce, OOB, Expiration, and
Feedback records. TransientFailure and Delayed events are intentionally disabled because frequent
retry notices can create spool files faster than they are delivered; older queued records of those
types are discarded locally by the hook. Hook batches contain up to 100 events with a two-second
latency target, retry from one to 20 minutes, and expire after three days. A read-only estimate of
the data spool can be sampled without walking it:

```sh
spool_volume="$(docker volume inspect --format '{{.Mountpoint}}' email-platform_kumomta-data)"
scripts/kumomta-spool-stats.sh "$spool_volume/data"
```

The sampler reads only shards `00`, `80`, and `ff` and extrapolates across 256 shards. Treat its
count as approximate; it warns above one million files unless a different threshold is supplied.

KumoMTA's documented [`additional_connection_limits`](https://docs.kumomta.com/reference/kumo/make_egress_path/additional_connection_limits/)
can enforce a shared maximum of two simultaneous outbound connections across destination sites.
Its documented [`max_connection_rate`](https://docs.kumomta.com/reference/kumo/make_egress_path/max_connection_rate/),
however, is scoped to a source/destination-site pair, so the shaping default of three per minute is
**not** a hard aggregate cap across all distinct MX sites. The current KumoMTA policy API does not
expose a documented global connection-creation rate limiter. Do not treat the per-site rate as
proof of a global three-per-minute ceiling; a strict aggregate cap would need a separate host-level
enforcement design.

The egress probe checks Gmail, Yahoo, Outlook, and a generic SMTP target independently every 15
minutes. Each target has its own persisted status and two consecutive failures are required before
it becomes blocked; one successful check recovers it. KumoMTA campaign jobs are deferred only when
the probe for that recipient's provider is blocked. A Yahoo or Outlook failure therefore does not
stop Gmail queueing or delivery. Unknown or stale readings fail open after three intervals.
Stalwart continues to use its existing IPv4/IPv6 family gate.

KumoMTA also writes Delivery, Bounce, TransientFailure, and Delayed records to compressed local
segments in the dedicated `kumomta-logs` volume. Segments rotate at 256 MiB or six hours, and the
`kumomta-log-pruner` removes files older than three days. These diagnostic records stay out of the
webhook hook: the hook continues to exclude TransientFailure and Delayed. For example, inspect the
mounted volume on the host with `docker volume inspect --format '{{.Mountpoint}}' email-platform_kumomta-logs`,
then inspect individual compressed segments with `zstdcat` and filter for the record type or
response reason. Restrict host access to this volume because records contain delivery metadata; do
not scan the KumoMTA message spool for logs.

Operators can read queue and connection metrics in Prometheus at `http://127.0.0.1:9090` when the
`observability` profile is enabled. That port is bound to host loopback only; KumoMTA's metrics
endpoint is scraped using the existing mounted secret and is not published publicly. Useful
Prometheus queries include `connection_count_by_provider`,
`queued_count_by_provider`, `ready_count`, and `scheduled_count`. If operating remotely, use an SSH
tunnel to the host's loopback address rather than exposing either metrics endpoint.

## Secrets and DKIM

Create an HTTPS certificate/key pair with `scripts/provision-kumomta-tls.sh`. By default it uses `host.docker.internal` as the certificate name; set `KUMOMTA_INJECT_HOSTNAME` to the exact DNS name used by the worker's `KUMOMTA_INJECT_URL` when deploying on a separate send node. Create the following files outside version control with permissions `0600`, ensuring they match `KUMOMTA_INJECT_TOKEN` and the effective KumoMTA webhook secret (`KUMOMTA_WEBHOOK_SECRET`, or `WEBHOOK_SECRET` when the dedicated secret is empty):

- `secrets/kumomta/inject-token`
- `secrets/kumomta/webhook-secret`
- `secrets/kumomta/tls/inject-key.pem` (created by the TLS script)
- `secrets/kumomta/tls/inject-cert.pem` (created by the TLS script)

In Sendwise's Domains page, an owner or admin can use **Download KumoMTA DKIM key** for each verified sending domain. Transfer each PEM securely to the host, then run:

```sh
scripts/kumomta-import-dkim-key.sh sender.example mail /secure/path/sender.example-mail.pem
```

Use the selector shown for that domain. The script installs the key as mode `0600` under `secrets/kumomta/dkim/<domain>/<selector>.key` and adds a selector-only entry to `secrets/kumomta/dkim_data.toml`; it never prints key material. Do not commit either the PEM or generated config/directory. Only workspace owners/admins can download the stored private key; the API response is marked `Cache-Control: no-store`.

The webhook posts durable KumoMTA log records to the API's loopback-published port 18080 with the existing timestamped HMAC format. Prometheus scrapes KumoMTA's `/metrics` endpoint using the injection token through a mounted Docker secret; the endpoint returns the documented [Prometheus text exposition format](https://docs.kumomta.com/reference/http/kumod/metrics_get/).
The API validates each signed batch and stores it in `kumomta_webhook_batches` before returning
`204`; a background processor records journey events transactionally and retries failures from
the durable queue. This keeps KumoMTA's webhook request path independent of event correlation and
journey-write latency.

## Compose

Configure `.env` with:

- `CAMPAIGN_TRANSPORT=kumomta`
- `KUMOMTA_INJECT_URL=https://host.docker.internal:8000/api/inject/v1`
- `KUMOMTA_INJECT_TOKEN` and `KUMOMTA_WEBHOOK_SECRET` (matching the mounted secret files)
- `KUMOMTA_EGRESS_IPV4_SOURCE` and optionally `KUMOMTA_EGRESS_IPV6_SOURCE`
- `KUMOMTA_DKIM_CONFIG_FILE` and `KUMOMTA_DKIM_DIR` if using non-default paths

The KumoMTA Compose overlay publishes the API webhook only on host loopback port 18080 and moves
the egress probe to host networking, so it checks the exact KumoMTA path even when Stalwart stays
on the default Compose bridge. Start the stack through `scripts/deploy.sh`; when
`CAMPAIGN_TRANSPORT=kumomta`, deploy includes this pinned KumoMTA service and its overlay:

```sh
scripts/check-env.sh --no-local
scripts/deploy.sh
```

The worker reads the selector-only `dkim_data.toml` file read-only and checks that its sender's
database DKIM selector is present before injection. The file contains no private key material and
is provisioned as mode `0644`; private files remain mode `0600`. The deploy sets KumoMTA-owned
files/directories to uid/gid `999:999` and DKIM directories to `0755`. Run deployment with
permission to apply those ownership changes. A one-shot Compose initializer also assigns the
persistent `kumomta-data` volume to `999:999` before KumoMTA starts.

For metrics, include the `observability` profile when starting the project. Verify that the KumoMTA metrics target is UP, the IPv4 egress reading is fresh, and a test message has a DKIM signature matching the DNS record before switching campaign traffic.
