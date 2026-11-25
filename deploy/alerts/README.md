# Relay operations alerts

Three production signals are defined here:

| Alert | Source | Why |
| --- | --- | --- |
| `RelayBillingOutboxPending` / `RelayBillingOutboxBacklog` | relay `/metrics` → `relay_billing_outbox_pending` | Settle/release calls are not being acknowledged by the platform; money is stuck in the outbox |
| `ConsoleHTTP5xxRateHigh` / `ConsoleHTTP5xxBurst` | console `/metrics` → `roost_console_http_requests_total` | Auth, reserve and settle all go through the console API; the relay is fail-closed |
| `UsageEventsStale` / `UsageEventsVeryStale` | `billing.usage_events` freshness exporter | Usage analytics and margin dashboards stop receiving settlements |

`relay-ops.rules.yaml` is a Prometheus Operator `PrometheusRule` (the same
rule groups load into a plain Prometheus `rule_files` after dropping the CRD
wrapper). `usage-events-freshness.sh` is the missing exporter for the
`usage_events` freshness series. Nothing here is applied by CI and nothing here
touches production.

## Scrape contract

- **Relay**: `relay_billing_outbox_pending` is exposed on
  `server.metrics_listen` (`127.0.0.1:9095` in `configs/roost.yaml`). The
  listener is loopback-only by design, so Prometheus must scrape it through an
  agent on the host or a loopback proxy. The metric is a single gauge per relay
  process; Prometheus adds `instance`/`environment` target labels.
- **Console**: `roost_console_http_requests_total{method,route,status}` is
  exposed on the console API's own loopback `/metrics` listener. The `status`
  label is a string (`"500"`, `"502"`, ...), so `status=~"5.."` is correct.
- **usage_events**: install `usage-events-freshness.sh` on a host that can reach
  the console database and write the node_exporter textfile directory:

  ```sh
  install -m 0755 deploy/alerts/usage-events-freshness.sh \
    /usr/local/bin/usage-events-freshness.sh
  install -d -m 0755 /var/lib/node_exporter/textfile
  ```

  Run it as the `node_exporter` user every minute (systemd timer or cron), with
  libpq credentials from `~/.pgpass` or a service file:

  ```
  * * * * * node_exporter /usr/local/bin/usage-events-freshness.sh /var/lib/node_exporter/textfile/roost_usage_events.prom
  ```

  Point node_exporter at the directory with
  `--collector.textfile.directory=/var/lib/node_exporter/textfile`.

  The query needs only `SELECT` on `billing.usage_events`; the console migration
  grants that to `roost_api`. Prefer `.pgpass`/`PGHOST`/`PGDATABASE`/`PGUSER`
  over `ROOST_USAGE_EVENTS_DSN`, because a DSN in the environment or argv is
  visible to the process list. The script prints no connection details and
  replaces the textfile atomically; on any failure it writes
  `roost_usage_events_up 0` and exits 2.

## Threshold rationale

- **Outbox pending > 0 for 15m** (warning): short bursts are normal retries. A
  sustained non-zero gauge means the outbox worker is stalled or the console is
  rejecting calls. **> 50 for 5m** (critical) is a backlog that will not drain on
  its own.
- **Console 5xx ratio > 2% for 10m** (critical), guarded by at least 0.05
  req/s total traffic so one error on an idle console does not page. **> 1 5xx/s
  for 5m** (warning) catches a large console with degraded dependencies even
  when the ratio stays low.
- **usage_events older than 30m** (warning) and **6h** (critical). The table is
  written in the same transaction as a settlement, so 30 minutes without a row
  means either no settlements or a stuck writer. Tune for expected traffic: an
  intentionally idle period shorter than the threshold will not page.
- **`roost_usage_events_up` 0/absent for 15m** means the freshness exporter
  itself is broken; without this rule a dead exporter would silently disable
  the two freshness alerts.

## Runbooks

### RelayBillingOutboxPending

1. Check `relay_billing_outbox_pending` and `relay_platform_calls_total` on the
   relay metrics endpoint; a rising `result="retryable"`/`"unavailable"` means
   the platform is rejecting or timing out settle calls.
2. Check the console API 5xx dashboard and `billing.outbox` in the relay
   Postgres (`state`, `attempts`, `last_error`, `next_attempt_at`).
3. Do not delete outbox rows. Recovery is replay by the outbox worker; escalate
   with the row count and the error class.

### RelayBillingOutboxBacklog

1. Same checks as above; also confirm the relay process is healthy
   (`/healthz`, `/readyz`).
2. If the console is down, the backlog is expected and should drain once the
   console recovers. If the console is healthy but the backlog grows, restart
   the relay only after capturing `billing.outbox` counts and a few
   `last_error` values.

### ConsoleHTTP5xxRateHigh

1. Identify the affected route: `sum by (route) (rate(roost_console_http_requests_total{status=~"5.."}[5m]))`.
2. Check the console API logs and its database dependencies. Relay reserve and
   settle failures appear on the relay side as `relay_platform_calls_total`
   with a non-`ok` `result`.
3. The relay is fail-closed, so user requests may fail while this alert fires;
   restore the console before considering a relay rollback.

### UsageEventsStale

1. Check that settlements are still succeeding
   (`relay_platform_calls_total{op="settle"}`) and that the console settle path
   writes in the same transaction.
2. Query the table directly:

   ```sql
   SELECT max(created_at) FROM billing.usage_events;
   ```

3. If settlements are fine but the table is stale, the console usage writer is
   stuck; check the console API logs and the database transaction/lock state.
   Do not backfill rows by hand.
