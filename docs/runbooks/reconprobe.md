# reconprobe runbook

Operating guide for `reconprobe`, the read-only post-action billing reconciliation
service (`internal/ee/reconprobe`, design in
[2026-12-16-reconprobe-erd.md](../design/2026-12-16-reconprobe-erd.md)). It covers
provisioning, the pre-rollout checks, shadow calibration, the canary-to-fleet
rollout, rollback, and how it is monitored.

| What | Where |
|---|---|
| Binary | `internal/ee/reconprobe/cmd/reconprobe` (`run`, `once`, `validate`, `migrate`, `status`) |
| Image | `ghcr.io/flexprice/reconprobe`, built from `Dockerfile.reconprobe` by `.github/workflows/publish-reconprobe-image.yml` |
| Chart | `internal/ee/infrastructure/helm/flexprice/templates/reconprobe/`, values under `reconprobe:` |
| Staging overlay | `internal/ee/infrastructure/helm/values-reconprobe-staging.example.yaml` |
| HTTP | `GET /healthz` and `GET /status` on port 8095, ClusterIP only |
| Index migration | `migrations/versioned/postgres/20261217100000_system_events_entity_created_idx.sql` |

Everything below is run by an operator with the right access. Nothing here is
applied by CI or by the chart.

## 1. Provisioning

reconprobe touches four systems. It writes to exactly one of them, its own
`reconprobe` database.

| System | Access | Credential |
|---|---|---|
| `reconprobe` Postgres database (same RDS or Cloud SQL instance as Flexprice) | read/write, owns the database | `reconprobe_rw` → Secret key `store-dsn` |
| Flexprice Postgres | `SELECT` on six tables, read-only by default | `reconprobe_ro` → Secret key `source-pg-dsn` |
| ClickHouse holding `meter_usage` | `SELECT` on that one table, `readonly=1` | user `reconprobe_ro` → `source-ch-password` |
| Temporal frontend | visibility reads (`ListWorkflowExecutions`) | none: the client dials without TLS or an API key |

### 1.1 The `reconprobe` database and `reconprobe_rw`

Connect as the instance's admin user (the RDS master user, or `postgres` on Cloud
SQL), to the maintenance database.

```sql
CREATE ROLE reconprobe_rw LOGIN PASSWORD '<generate; store in your secret manager>';
-- RDS and Cloud SQL admins are not superusers: they must be a member of the
-- target role to create a database owned by it.
GRANT reconprobe_rw TO CURRENT_USER;
CREATE DATABASE reconprobe OWNER reconprobe_rw;
REVOKE ALL ON DATABASE reconprobe FROM PUBLIC;
-- The pool is 6 connections (store.max_open_conns). Leave headroom for migrate and status.
ALTER ROLE reconprobe_rw CONNECTION LIMIT 12;
```

`reconprobe_rw` needs nothing else: it owns the database, and `reconprobe migrate`
creates the tables and the monthly `recon_evaluations` partitions inside it. It
must not be granted anything on the Flexprice database.

Share the instance, not the load: `reconprobe` writes only state transitions and
non-OK findings (never an `OK` row per tick), and expired months are removed with
`DROP TABLE`, so there is no `DELETE` churn. Watch the instance's CPU, IOPS and
connection count for the first week anyway.

### 1.2 The read-only source role on Flexprice Postgres

Prefer a read replica as the target of `source-pg-dsn`. Run the following on the
**Flexprice** database as an admin. The table list is what
`internal/ee/reconprobe/sources/postgres.go` reads; re-derive it with
`grep -nE 'FROM|JOIN' internal/ee/reconprobe/sources/postgres.go` before
granting if that file has changed.

```sql
CREATE ROLE reconprobe_ro LOGIN PASSWORD '<generate; store in your secret manager>';

REVOKE CREATE ON SCHEMA public FROM PUBLIC;  -- upgraded PG 14 DBs retain PUBLIC CREATE; re-grant explicitly to roles that need it
REVOKE ALL ON SCHEMA public FROM reconprobe_ro;
GRANT USAGE ON SCHEMA public TO reconprobe_ro;
GRANT SELECT ON TABLE
    public.settings,
    public.wallets,
    public.wallet_transactions,
    public.alert_logs,
    public.system_events,
    public.customers
TO reconprobe_ro;

-- Belt and braces: the client opens read-only transactions, and the role defaults to
-- read-only (note: a session can override default_transaction_read_only, so table/schema
-- privileges above are the real enforcement boundary).
ALTER ROLE reconprobe_ro SET default_transaction_read_only = on;
ALTER ROLE reconprobe_ro SET statement_timeout = '15s';
ALTER ROLE reconprobe_ro SET idle_in_transaction_session_timeout = '30s';
ALTER ROLE reconprobe_ro CONNECTION LIMIT 8;   -- the pool is 4 (sources.postgres.max_open_conns)

-- Verify effective privilege (not just the transaction default):
SELECT has_schema_privilege('reconprobe_ro', 'public', 'CREATE');  -- must return false
```

Do not use `GRANT SELECT ON ALL TABLES`, and do not add default privileges: the
role reads six tables and should stay that way. `settings` holds tenant
configuration; the check reads only the alert-config rows.

Verify as `reconprobe_ro`:

```sql
SHOW default_transaction_read_only;          -- on
SELECT count(*) FROM system_events WHERE false;  -- ok
SELECT count(*) FROM invoices WHERE false;       -- ERROR: permission denied
CREATE TABLE _probe_write (x int);               -- ERROR: permission denied
```

### 1.3 The read-only ClickHouse user

`meter_usage` lives on whichever cluster serves it in this region: the events
cluster when `UsageOnEventsClickHouse` is true, the reports cluster otherwise
(see ERD §3). Point `reconprobe.sources.clickhouse` at that one.

```sql
CREATE SETTINGS PROFILE IF NOT EXISTS reconprobe_ro_profile
    SETTINGS readonly = 1, max_execution_time = 10, max_rows_to_read = 5000000,
             max_memory_usage = 96636764160;  -- matches the 90 GB client setting required by repository convention
CREATE USER IF NOT EXISTS reconprobe_ro
    IDENTIFIED WITH sha256_password BY '<generate; store in your secret manager>'
    SETTINGS PROFILE 'reconprobe_ro_profile';
GRANT SELECT ON flexprice.meter_usage TO reconprobe_ro;
```

Use the real database name for `flexprice`. Verify as that user:
`SELECT count() FROM flexprice.meter_usage WHERE timestamp >= now() - INTERVAL 1 HOUR`
works; `SELECT 1 FROM flexprice.events LIMIT 1` fails with `ACCESS_DENIED`; and
`INSERT` fails with `READONLY`. The binary sends `readonly=1`, `max_execution_time`,
`max_rows_to_read`, and `max_memory_usage` on every connection; the profile is the
server-side guarantee behind it. Under `readonly = 1`, ClickHouse rejects any
client-sent setting whose value differs from the profile—so keep
`sources.clickhouse.max_execution_seconds` and `max_rows_to_read` equal to the
profile values, or mark those settings `CHANGEABLE_IN_READONLY` (requires
`settings_constraints_replace_previous` on the server; never make `readonly`
changeable) and set `max_memory_usage` to match.

TLS is enabled by default for ClickHouse regardless of port (`sources.clickhouse.tls`
defaults to `true`). Set `sources.clickhouse.tls: false` explicitly only for plaintext
local or in-cluster ClusterIP ClickHouse endpoints. The password then crosses the
network unencrypted and a ClusterIP gives no authentication, so isolate the path with
a NetworkPolicy and prefer TLS wherever the endpoint supports it.

### 1.4 Temporal

Set `reconprobe.sources.temporal.address` and `namespace` to the frontend that
serves the `UsageAlertWorkflow` executions. The client dials **without TLS or an
API key**, so this works against an in-cluster frontend; Temporal Cloud (mTLS or API
key) is not supported by this client yet. Leaving the address empty disables the
source, and the check then skips the usage-alert-workflow track (Track B) with a
`skipping wallet_alerts usage_alert_workflow track: temporal source not configured`
log line. Nothing is evaluated and nothing is reported, so a missing address looks
like a clean track: confirm it is set before shadow.

### 1.5 Slack

- **Incoming webhook** (default): create it for the target channel and store the URL
  as `slack-webhook-url`. A webhook is bound to its own channel, and Slack answers
  `404 channel_not_found` when the payload names a channel. The notifier therefore
  sends a `channel` only in bot-token mode; `reconprobe.config.slack.channel` is
  ignored in webhook mode. Do not add a channel override to a webhook setup.
- **Bot token**: store it as `slack-bot-token`; `slack.channel` is then required
  and the bot must be invited to it.

The URL and the token are credentials. They reach the pod as environment variables
from the Secret, never from values or the ConfigMap, and the notifier strips the URL
from transport errors.

### 1.6 The Kubernetes Secret

Create it out of band (ExternalSecret, sealed secret or `kubectl`); the chart only
references it. Name and keys match `reconprobe.existingSecret` and
`reconprobe.secretKeys`:

| Key | Required | Value |
|---|---|---|
| `store-dsn` | yes | `postgres://reconprobe_rw:…@<host>:5432/reconprobe?sslmode=verify-full&sslrootcert=<ca path>` |
| `source-pg-dsn` | yes | `postgres://reconprobe_ro:…@<replica-host>:5432/<flexprice db>?sslmode=verify-full&sslrootcert=<ca path>` |
| `source-ch-password` | if ClickHouse is configured | the ClickHouse user's password |
| `slack-webhook-url` / `slack-bot-token` | for live alerts | see 1.5 |

`sslrootcert` must point at a CA bundle mounted into the pod.

Run the connectivity and permission checks from a throwaway pod or a laptop on the
VPN, with the same environment and rendered ConfigMap (`config.yaml`) the pod will have
(mounting the rendered config ensures settings such as `sources.clickhouse.tls: false`
for plaintext ClickHouse are honored instead of embedded defaults):

```bash
docker run --rm \
  -v "$(pwd)/config.yaml:/etc/reconprobe/config.yaml:ro" \
  -e RECONPROBE_STORE_DSN -e RECONPROBE_SOURCE_PG_DSN \
  -e RECONPROBE_SOURCE_CH_ADDR -e RECONPROBE_SOURCE_CH_DB \
  -e RECONPROBE_SOURCE_CH_USER -e RECONPROBE_SOURCE_CH_PASS \
  -e RECONPROBE_TEMPORAL_ADDR -e RECONPROBE_TEMPORAL_NAMESPACE \
  ghcr.io/flexprice/reconprobe:<sha> validate --config /etc/reconprobe/config.yaml
# → "config valid", after every CONFIGURED source answered a ping. A source with no
#   address is skipped silently, so check that the log line
#   "source connectivity verified" shows postgres, clickhouse and temporal all true.
docker run --rm -e RECONPROBE_STORE_DSN ghcr.io/flexprice/reconprobe:<sha> migrate
```

## 2. Pre-rollout checklist

Do these in staging first, then once more against the production replica before the
first production canary. Tick every box.

- [ ] **Index.** The `system_events` index exists and is valid on the database the
      source DSN points at (§3 below).
- [ ] **Roles.** The checks in 1.2 and 1.3 behave as described: writes and reads of
      other tables are refused.
- [ ] **`validate` passes** with the production environment.
- [ ] **`EXPLAIN (ANALYZE, BUFFERS)` on every source query**, as `reconprobe_ro`, on
      the production replica (or a production-sized staging copy), using a real
      canary tenant and environment in the `unnest` arrays and a window equal to
      `max_catchup_span`. Queries live in `internal/ee/reconprobe/sources/postgres.go`
      (settings, wallets, wallet_transactions, alert_logs ×2, system_events,
      customers) and `sources/clickhouse.go` (`meter_usage`).
      - Each must finish well inside the 15 s statement timeout. Aim for under 1 s.
      - No `Seq Scan` on `wallets`, `wallet_transactions`, `alert_logs`,
        `system_events` or `customers`; the plan must start from an index on
        `(tenant_id, environment_id, …)`. `system_events` should use
        `idx_system_events_tenant_env_entity_created`.
      - `Rows Removed by Filter` is not in the millions.
      - ClickHouse: `EXPLAIN indexes = 1` shows the `timestamp` partition pruned to
        one or two days, and `read_rows` stays far below `max_rows_to_read`.
      - Save the plans in the rollout ticket. A plan that changes shape after a
        large tenant joins is the first thing to look at when a check slows down.
- [ ] **Resources.** The replica has the headroom for 4 more connections; the
      `reconprobe` instance connection limit is not close to exhaustion.
- [ ] **Secret** exists in the target namespace with the keys in 1.6.

## 3. The `system_events` index

`wallet_alerts` Track C looks up `system_events` by `entity_id` and event name.
Without a better index that scans the whole `(tenant_id, environment_id)` range,
so the index ships before the check runs fleet-wide.

```sql
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_system_events_tenant_env_entity_created
    ON system_events (tenant_id, environment_id, entity_id, created_at DESC);
```

It is declared in `ent/schema/systemevent.go` and shipped as a hand-edited dbmate
migration (`transaction:false`, one statement), like the other concurrent index
migrations in `migrations/versioned/postgres/`. It applies with the normal
`./migrate postgres up` on deploy. It is additive: the application does not need
it, so it can land before or after the reconprobe rollout, but reconprobe's
`system_events` query should not run on a large database without it.

- **Build.** `CONCURRENTLY` takes no write lock, but it reads the table twice and
  adds write amplification while it builds. Apply it in a quiet period, watch
  replication lag, and do not run it twice in parallel. `statement_timeout` must be
  0 on the connection (`scripts/migrations/apply.sh` does this); a build killed by a
  timeout leaves an **invalid** index.
- **Check it is valid:**

  ```sql
  SELECT indexrelid::regclass, indisvalid
  FROM pg_index WHERE indexrelid = 'idx_system_events_tenant_env_entity_created'::regclass;
  SELECT indexrelid::regclass FROM pg_index WHERE NOT indisvalid;   -- must not list it
  ```

- **If a build failed or was cancelled**, `IF NOT EXISTS` will skip the invalid
  leftover on a retry. Drop it first, then re-run the migration:

  ```sql
  DROP INDEX CONCURRENTLY IF EXISTS idx_system_events_tenant_env_entity_created;
  ```

- **Rollback** is the same statement: nothing but reconprobe's read depends on the
  index, so it can be dropped at any time. The migration's `-- migrate:down` does
  exactly that.
- On a read replica the index replicates from the primary; build it there.

## 4. Shadow calibration

Goal: learn what a healthy fleet looks like, and set the SLA and alerting numbers so
the first live alert is a real one. No Slack is involved in either step.

### 4.1 Ad-hoc windows with `once --dry-run`

`once --dry-run` runs a check over an explicit window, prints the summary and every
evaluation as JSON, and persists nothing and posts nothing (with no
`RECONPROBE_STORE_DSN` it does not even need the `reconprobe` database). Run it with
the production source credentials, against canary tenants only:

```bash
reconprobe once --check wallet_alerts --dry-run \
  --tenant <canary tenant id> \
  --from 2026-12-17T00:00:00Z --to 2026-12-17T06:00:00Z > window-1.json
```

`--tenant` is appended to `scope.tenant_allowlist`; repeat the command (or set the
allowlist in a `--config` file) for several tenants. Run it for:

1. A quiet recent window (a few hours) as a smoke test.
2. A full 24 hours covering peak traffic.
3. A window around a known past incident, if one exists, to confirm the check
   would have caught it.

If the run fails with `truncated at limit`, more than `max_batch_size` customers had
usage in the window: split it into shorter consecutive `--from/--to` windows. Review
the query plans (§2) before raising `max_batch_size`.

Read the output (`summary` has `evaluated_count`, `ok_count`, `late_count`,
`missed_count`, `drift_count`; each evaluation uses PascalCase Go field names such as `Verdict` and `FailedHop`):

```bash
jq '.summary' window-1.json
jq -r '.evaluations[] | select(.Verdict != "ok") | [.Verdict, .FailedHop, .LagMs, .EntityID] | @tsv' window-1.json
```

Every non-OK evaluation is either a real problem (file it) or a threshold that is
too tight for this fleet (tune it, below). Do not go live while there are
unexplained non-OK evaluations on canary tenants.

### 4.2 The deployed shadow soak

Deploy with `reconprobe.slack.enabled=false` and `scope.tenant_allowlist` set to the
canary tenants (`values-reconprobe-staging.example.yaml`). Checks run on their
interval and record to the `reconprobe` database, but the log says
`neither slack.webhook_url nor slack.bot_token configured; alerts disabled`. Leave it
for **at least 7 days** so weekly cycles and a billing-period boundary are covered.
`<fullname>` is the release name with `-flexprice` appended, unless the release
name already contains `flexprice` or `fullnameOverride` is set.

Review daily:

```bash
kubectl exec deploy/<fullname>-reconprobe -- reconprobe status      # latest runs + open findings per check
kubectl port-forward svc/<fullname>-reconprobe 8095 &              # then: curl -s localhost:8095/status
```

```sql
-- on the reconprobe database
SELECT check_name, verdict, failed_hop, severity, state, consecutive_hits, first_seen_at, last_seen_at
FROM recon_findings ORDER BY first_seen_at DESC LIMIT 50;

SELECT check_name, status, count(*), max(duration_ms) AS max_ms, avg(duration_ms)::int AS avg_ms
FROM recon_runs WHERE started_at > now() - interval '24 hours' GROUP BY 1, 2;

SELECT entity_type, verdict, failed_hop,
       percentile_cont(0.5) WITHIN GROUP (ORDER BY lag_ms) AS p50_lag_ms,
       percentile_cont(0.99) WITHIN GROUP (ORDER BY lag_ms) AS p99_lag_ms, count(*)
FROM recon_evaluations WHERE evaluated_at > now() - interval '7 days' AND lag_ms IS NOT NULL
GROUP BY 1, 2, 3;
```

### 4.3 What to tune

Set these in `reconprobe.config` (snake_case keys; wallet-alert knobs under `checks.wallet_alerts.*`, Slack knobs under top-level `slack.*`;
defaults in `internal/ee/reconprobe/config/default.yaml`). Change one at a time, and
only on evidence from 4.1 or 4.2.

| Symptom in shadow | Knob | Direction |
|---|---|---|
| Late workflow findings clustered just over the line; real `usage_alert_config.schedule_delay_seconds` is larger than assumed | `sla.workflow_delay_buffer`, `sla.max_workflow_lag` | raise to just above the observed p99 lag plus margin |
| Late delivery findings while the webhook retry workflow is still retrying | `sla.max_delivery_lag` | keep above the retry window (default 15m) |
| Delivery findings for events that merely failed once | `sla.max_delivery_failures` | keep equal to the webhook retry `max_attempts` (5) |
| Overshoot `drift` on wallets that legitimately cross a threshold between ticks | `sla.max_overshoot_currency`, `sla.max_overshoot_percent` | raise to above the observed p99 overshoot |
| Findings that appear for one tick and vanish | `grace`, `overlap` | raise `grace` so slow producers are not judged early; keep `overlap` ≥ one `interval` |
| A single flaky tick would have paged | `alerting.after_hits_warning` (default 2) | raise; keep `after_hits_critical` at 1 only for findings that are never transient |
| Repeated infra errors (source timeouts) would have paged | `slack.infra_error_threshold` (default 3) | raise if the replica is occasionally slow, but also fix the slowness |
| Runs approach `timeout` (2m) or catch-up never finishes | `timeout`, `max_catchup_span`, `max_batch_size`, query plans (§2) | investigate before raising |
| Re-notification feels too frequent | `slack.renotify_every` (default 4h) | raise |

Record the final values and the evidence in the rollout ticket, and commit them to
the region's values file. A threshold is never loosened to silence a finding that
has not been explained.

Exit criteria for shadow: 7 days with every run `ok`, run durations well under
`timeout`, no unexplained open finding, and an agreed meaning for each remaining
finding type.

## 5. Rollout

Every step is a values change and a deploy of the chart. Stay on a step until its
exit criteria hold; each step can be reverted by the matching step in §6.

| Step | Values | Exit criteria |
|---|---|---|
| 0. Prerequisites | §1, §2 and §3 done in staging | all boxes ticked |
| 1. Staging shadow | `enabled: true`, `slack.enabled: false`, `tenant_allowlist: [canary…]` | §4 exit criteria, 7 days |
| 2. Staging live | `slack.enabled: true` | a deliberately broken canary produces exactly one grouped alert and, once fixed, one recovery; no stray alerts for 48 h |
| 3. Production canary, shadow | same as step 1 on production, internal or friendly tenants only | §4 exit criteria on production data, 7 days, plan review (§2) repeated at production scale |
| 4. Production canary, live | `slack.enabled: true` | 7 days; every alert was actionable; an on-call has read §7 |
| 5. Fleet | `config.scope.tenant_allowlist: []` **and** `allowFleetWide: true`; widen to a few tenants first if the canary list was tiny | the first 24 h of fleet-wide runs watched by a person; run durations, replica load and RDS metrics flat |

At step 5 the chart refuses to render until `allowFleetWide` is set, so going
fleet-wide cannot happen by emptying a list by accident. After step 5, keep
`tenant_excludelist` for tenants that must be skipped.

Per step, before declaring it done:

- `GET /healthz` is 200 and every check's `last_run_at` is within three intervals.
- `reconprobe status` shows `ok` runs and the expected open-finding counts.
- RDS: CPU, IOPS, connections and replica lag show no step change at the time of
  the deploy. ClickHouse: query log shows `meter_usage` reads inside the limits.
- The Slack channel (live steps) shows alerts in the documented format, with no
  tenant PII beyond ids.

## 6. Rollback

Order from least to most invasive. None of them touches Flexprice data: reconprobe
is read-only against it.

1. **Stop the noise, keep the data** (a bad alert): set
   `reconprobe.slack.enabled=false` and deploy. Checks keep running and recording.
2. **Narrow the scope**: put the canary list back in `config.scope.tenant_allowlist`
   and clear `allowFleetWide`, or add the affected tenant to `tenant_excludelist`.
3. **Disable one check**: `config.checks.wallet_alerts.enabled=false` (the pod's
   `/healthz` then reports the check as `disabled`, not stale).
4. **Stop reconprobe**: `reconprobe.enabled=false` and deploy. The Deployment,
   Service, ServiceAccount and ConfigMap are removed; the `reconprobe` database is
   untouched, so re-enabling resumes from the stored watermarks (catch-up is clamped
   to `max_catchup_span`).
5. **Shed load at the database**, if reconprobe is hurting the replica and the chart
   cannot be deployed right now: `kubectl scale deploy/<fullname>-reconprobe
   --replicas=0`, or on the instance `ALTER ROLE reconprobe_ro NOLOGIN;` (re-enable
   with `LOGIN`) and `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE
   usename = 'reconprobe_ro';`. Scaling to zero is overwritten by the next `helm
   upgrade`; set `enabled=false` as well.
6. **Remove the index** (only if the build itself is the problem): `DROP INDEX
   CONCURRENTLY IF EXISTS idx_system_events_tenant_env_entity_created;`
7. **Remove the state** (permanent, last): `DROP DATABASE reconprobe;`, the two
   roles, and the Secret.

A rollback of the **image** is a values change to `reconprobe.image.tag`. Store
migrations are forward-only and additive; an older image that finds a newer schema
keeps working as long as the migration only added objects. If one ever does not,
that is stated in the PR that adds the migration.

## 7. Monitoring and alerting

reconprobe cannot report its own death to Slack, so the dead-man's switch is
external.

- **Kubernetes.** Liveness and readiness probe `GET /healthz`. It returns `503`
  when the `reconprobe` database does not answer or when an enabled check has not
  completed a run within **3× its interval** (15 minutes for `wallet_alerts` at
  `5m`). Liveness restarts the pod after five consecutive failures (about 2.5
  minutes). It is healthy during start-up, so a fresh pod is not restarted before
  its first tick.
- **External ping (required before step 4).** Point an uptime monitor that is
  *outside* the cluster's own alerting path at `/healthz`, through whatever
  internal-network route you have (a blackbox exporter, a synthetic check in the
  cluster's monitoring stack, or a heartbeat job that curls the ClusterIP Service),
  and page on two consecutive non-200 responses. Also alert on
  `kube_deployment_status_replicas_available{deployment="<fullname>-reconprobe"} < 1`
  and on restarts above one per hour. Without one of these a silent reconprobe
  looks exactly like a healthy fleet.
- **`/healthz` is not a source-health signal.** A run that fails (a source DSN
  that is wrong, a replica that is down) is still a completed run, so `/healthz`
  stays 200 and `/status` shows `last_run_status: error` with a rising
  `consecutive_errors`. That condition reaches people only through the
  infrastructure notice below, so it needs live Slack (step 2 onward) or an alert on
  `consecutive_errors` from `/status` or `recon_runs`.
- **Self-reported.** Slack carries grouped incident, recovery and daily-digest
  messages; repeated source errors raise a single infrastructure notice after
  `slack.infra_error_threshold` consecutive failures. A digest that stops arriving
  at `slack.daily_digest_utc_hour` is itself a signal.
- **Logs.** JSON on stderr (`log/slog`); errors carry an `error` field. Search for
  `command failed`, `healthz store ping failed` and the check names.

### Security assumption: `/healthz` and `/status` are unauthenticated

Both endpoints are served without authentication and say which checks exist, how
they last ran and how many findings are open. They are safe only because the port is
reachable from inside the cluster network and nowhere else, so:

- The chart renders a `ClusterIP` Service only, and no Ingress, LoadBalancer or
  NodePort. Do not add one, do not add the Service to an ingress template, and do
  not `kubectl expose` or port-forward it onto a shared address.
- `/status` redacts raw error strings (`check_failed`), and `/healthz` returns a
  fixed `store_unavailable`, but treat both as internal.
- The assumption is tracked as `TODO(security)` in
  `internal/ee/reconprobe/httpserver/http.go`. If the Service ever has to be
  reachable beyond the cluster, add a bearer token or move the endpoints to an
  internal-only listener first.
- If the chart's `networkPolicy.enabled` is turned on, it currently covers only the
  api pod. Add an ingress rule limiting reconprobe's port to the monitoring
  namespace before relying on a NetworkPolicy for this.

## 8. Day-2

- **Image bumps.** Pin `reconprobe.image.tag` to the 12-character SHA tag published
  by the workflow (the `develop` and `main` tags move). Because the workflow pushes
  the SHA tag before Trivy runs, tag existence alone does not confirm the scan
  passed—verify the workflow run for that SHA completed successfully (reached the
  Promote step) before pinning it.
- **Config changes** roll the pod automatically (the config checksum annotation).
- **Secret rotations.** The out-of-band Secret is not included in the checksum annotation
  and is read into env vars at startup. After updating any key (e.g. `slack-webhook-url`
  or database passwords), restart the pod and wait for it to become ready:
  `kubectl rollout restart deploy/<fullname>-reconprobe && kubectl rollout status deploy/<fullname>-reconprobe`.
- **Retention.** `store.retention.evaluations_months` (3) and
  `resolved_findings_days` (180) bound the database. Partition creation and the
  `DROP TABLE` of expired months run inside `reconprobe run`.
- **A new check** extends `internal/ee/reconprobe/checks/`, registers in
  `cmd/reconprobe/main.go`, and goes through §2 to §5 again for its own queries.
