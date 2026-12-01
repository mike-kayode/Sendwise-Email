# KumoMTA on the app host

This bundle pins KumoMTA to `ghcr.io/kumocorp/kumomta:2026.09.29-b90d8bc1`. It runs with host networking, while its HTTPS listener binds only to the Docker host-gateway address (default `172.17.0.1:8000`). It does not configure `kumo.start_esmtp_listener` or bind public port 25; Stalwart retains inbound SMTP on 25/465/587. Kumo's [SMTP listener and AUTH guide](https://docs.kumomta.com/userguide/configuration/smtplisteners/) describes the ESMTP path, which this deployment intentionally does not enable.

The worker reaches injection at `https://host.docker.internal:8000/api/inject/v1` using HTTP Basic auth (`sendwise` plus `KUMOMTA_INJECT_TOKEN`). The listener is restricted to the host-gateway interface, uses a locally trusted TLS certificate, and requires the token. Keep this on the local Docker bridge; do not publish or firewall-forward port 8000 to the Internet.

## Host egress addresses

Add a dedicated global IPv6 address to `eth0` using the host's network configuration before starting KumoMTA. Set `KUMOMTA_EGRESS_IPV6_SOURCE` to that exact IPv6 literal. Set `KUMOMTA_EGRESS_IPV4_SOURCE` to the dedicated IPv4 source address when the host has one. KumoMTA binds outgoing connections to the configured source address; the IPv6 source is required.

KumoMTA resolves the recipient domain's MX hosts and their A/AAAA records. Any MX AAAA result selects the IPv6-only source pool; the IPv4-only pool is selected only when every resolved MX host has no AAAA address. DNS resolution errors fail the queue configuration instead of being treated as proof that IPv4 fallback is appropriate. The IPv4 source is capped at four source selections per minute, with a burst of one. The worker's warm-up, daily, and per-domain limits remain in force; KumoMTA's provider shaping is an additional conservative cap, not permission to increase those limits.

The bundled egress probe uses `tcp4` and `tcp6` from host networking and binds each check to the configured KumoMTA source address for that family. It writes each family's status to `delivery_egress_health` and changes a family to blocked after two failed five-minute checks. A successful check recovers that family immediately. The KumoMTA campaign gate uses the IPv6 status because IPv6 is the primary configured path; Stalwart uses the aggregate status and pauses only when both families are blocked. Stale readings fail open after three intervals. The dashboard exposes both family states and the last-check times.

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

## Compose

Configure `.env` with:

- `CAMPAIGN_TRANSPORT=kumomta`
- `KUMOMTA_INJECT_URL=https://host.docker.internal:8000/api/inject/v1`
- `KUMOMTA_INJECT_TOKEN` and `KUMOMTA_WEBHOOK_SECRET` (matching the mounted secret files)
- `KUMOMTA_EGRESS_IPV6_SOURCE` and, when IPv4 fallback is enabled, `KUMOMTA_EGRESS_IPV4_SOURCE`
- `KUMOMTA_DKIM_CONFIG_FILE` and `KUMOMTA_DKIM_DIR` if using non-default paths

The KumoMTA Compose overlay publishes the API webhook only on host loopback port 18080 and moves
the egress probe to host networking, so it checks the exact KumoMTA path even when Stalwart stays
on the default Compose bridge. Start the stack through `scripts/deploy.sh`; when
`CAMPAIGN_TRANSPORT=kumomta`, deploy includes this pinned KumoMTA service and its overlay:

```sh
scripts/check-env.sh --no-local
scripts/deploy.sh
```

For metrics, include the `observability` profile when starting the project. Verify that the KumoMTA metrics target is UP, both egress-family readings are fresh, and a test message has a DKIM signature matching the DNS record before switching campaign traffic.
