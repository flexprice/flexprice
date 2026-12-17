# `reconprobe` — Post-Action Billing Reconciliation & Guardrail Service

**Status:** Build-Ready (v1 — Post Carbon Review); PR 3 packaging and rollout runbook added  
**Date:** 2026-12-16  
**Module:** `internal/ee/reconprobe/`

---

## 1. Executive Summary

Flexprice already has [`e2eprobe`](../../docs/design/2026-11-19-e2eprobe-redesign.md) to verify live pipelines against synthetic personas in a single dedicated tenant. `e2eprobe` answers *"does the pipeline work right now for our synthetic user?"* — it explicitly does not inspect real customer data or detect silent failures across production tenants.

**`reconprobe`** is the complementary **post-action fleet reconciliation service**. It runs as an independent, read-only watchdog outside Temporal and the main Flexprice API server, looking backward from past expected actions to present observed state across real tenants and asking:

- *Was the system supposed to perform an action? Did it happen?*
- *If yes — how late was it, and was the value accurate?*
- *If no — which hop in the causal chain broke, and what is the financial exposure?*

### Locked Architectural Decisions (v1)

| Decision | Choice | Rationale |
|---|---|---|
| **Service name & ownership** | `reconprobe` (`internal/ee/reconprobe/`, standalone `go.mod`) | Mirrors `e2eprobe` (`e2eprobe` = forward synthetic, `reconprobe` = backward fleet truth); fully decoupled from Flexprice write services. |
| **Runtime independence** | Standalone Go binary & single-replica K8s Deployment (`maxSurge: 0`) | Must not run inside Temporal or the main API server — if Temporal stalls, it cannot be responsible for alerting on its own failure. |
| **Execution model** | In-process per-check scheduler (`reconprobe run`) + ad-hoc CLI (`reconprobe once`) | Scheduled polling detects silence (missing events/workflows). Keeps DB pools warm and avoids per-check K8s CronJob sprawl. |
| **Destination DB (state + history)** | Single new Postgres database `reconprobe` inside the existing RDS instance | Survives restarts, gives ACID upserts for watermarks & incident dedup, stores queryable evaluation history, avoids managing two destination DBs. Monthly partitioning + transition-only logging protects shared RDS IOPS/autovacuum. |
| **Read sources** | Flexprice Postgres (RO, tenant-scoped) + ClickHouse `meter_usage` (RO, partition-bounded) + Temporal Visibility API (RO, bulk list) | Hard read-only guarantees; zero SQL re-implementation of Flexprice's rating engine; pluggable adapters allow moving PG reads to ClickHouse B synced tables per check over time. |
| **Alerting (v1)** | Slack only (grouped incidents + hop-by-hop chain + recovery + daily digest) + external `/healthz` dead-man's monitoring | Minimal v1 surface; behind a `Notifier` interface so OTel / PagerDuty can plug in later without touching checks. |
| **Anchor Use Case #1** | `wallet_alerts` (ledger credit breaches + usage→workflow verification + `alert_logs`→`system_events`→delivery chain) | Exercises every part of the base layer while staying 100% exact against Flexprice's real semantics (no approximate SQL rating). |

---

## 2. Goals & Non-Goals

### Goals
1. **Reusable Base Layer:** Provide a single, clean `Check` abstraction (supporting both windowed checks and point-in-time sweeps), lease-guarded runner, durable Postgres store, and grouped Slack incident engine so adding future checks (invoices, usage deduction, credit expiry, ledger, overpayments, etc.) requires writing only one check package — zero new plumbing.
2. **Complete Causal Visibility:** Reconstruct multi-hop async chains with per-hop timestamps and failure reasons, pinpointing *exactly* where an action stalled or drifted.
3. **Durable History Across Restarts:** Persist watermarks, run summaries, deduplicated findings, and evaluation history in the dedicated `reconprobe` RDS database.
4. **Zero Production Blast Radius:** Strictly read-only, tenant-scoped, partition-bounded queries against Flexprice stores with hard timeouts, small connection pools, and zero `DELETE` vacuum storms on shared RDS.
5. **Low-Noise Alerting:** Group incidents by `(check_name, tenant_id, environment_id, failed_hop)` with open/remind/resolve semantics so a multi-wallet outage sends one actionable Slack message instead of hundreds of pages.

### Non-Goals (v1)
- **No auto-remediation / write-back** to Flexprice Postgres or Kafka. `reconprobe` is strictly detect-and-alert in v1 (future remediation can adopt the `Plan → Apply` pattern used in [`internal/kafka/reconcile/reconcile.go`](../../internal/kafka/reconcile/reconcile.go)).
- **No custom SQL re-implementation of Flexprice's real-time rating engine** (`GetWalletBalanceV2` / `CalculateMeterUsageCharges`). Silent ongoing-balance verification beyond `UsageAlertWorkflow` + `alert_logs` is deferred to v1b via an internal read-only Flexprice balance API call.
- **No second destination DB** (no writing recon telemetry to ClickHouse).
- **No web UI or OTel metric exporter** in v1 (just Slack + Postgres + `/healthz` & `/status` HTTP endpoints).
- **No raw ClickHouse `events` table scans** — ClickHouse reads are restricted strictly to `meter_usage`, always bounded by `(tenant_id, environment_id)` AND `timestamp` partition.

---

## 3. System Architecture

```mermaid
flowchart LR
    subgraph ReadOnly["Read-Only Sources (Flexprice)"]
        PGRO["Flexprice Postgres (RO)\n(settings, wallets, wallet_transactions,\nalert_logs, system_events, customers)"]
        CHRO["ClickHouse (RO)\n(meter_usage — tenant & timestamp\npartition-bounded)"]
        TPRO["Temporal Visibility (RO)\n(bulk ListWorkflowExecutions)"]
    end

    subgraph Recon["reconprobe (Standalone Deployment, replicas=1, maxSurge=0)"]
        SCHED["Scheduler & Runner\n• recon_leases table guard\n• windowed & sweep modes\n• panic/timeout isolation"]
        CHK["Check Registry\n• wallet_alerts (v1)\n• invoice_generation (v2)\n• usage_deduction (v2)\n• ..."]
        INC["Incident Tracker\n• fingerprint dedup\n• open → remind → resolve\n• group by (check, tenant, env, hop)"]
        HTTP["HTTP Server\n• /healthz (dead-man's switch)\n• /status"]
    end

    subgraph Outputs["Dedicated Outputs"]
        RDB[("RDS: reconprobe DB\n• recon_leases\n• recon_watermarks\n• recon_runs\n• recon_findings\n• recon_evaluations (partitioned)")]
        SLACK["Slack\n• Grouped incident alerts\n• Full hop-by-hop chains\n• Recovery + daily digest"]
        MON["External Uptime / K8s Probe\n(alerts if /healthz fails\nor pod/RDS stalls)"]
    end

    PGRO --> CHK
    CHRO --> CHK
    TPRO --> CHK
    SCHED --> CHK
    CHK --> INC
    SCHED --> RDB
    INC --> RDB
    INC --> SLACK
    RDB --> HTTP
    HTTP --> MON
```

### Read-Only & Production Stability Safety Rails
1. **Flexprice Postgres connection:** Dedicated read-only role (`GRANT SELECT` only) + connection-level `default_transaction_read_only=on`, `statement_timeout=15000` (15s), `MaxOpenConns=4`. Pointed at a read replica when available. **Every discovery query is scoped by alert-enabled `(tenant_id, environment_id)` pairs** from the tiny `settings` table — never unscoped cross-tenant scans on `wallets`, `wallet_transactions`, or `alert_logs`.
2. **ClickHouse connection:** Read-only ClickHouse user with `readonly=1`, `max_execution_time=10`, `max_rows_to_read` cap. Configured with explicit DSN because `meter_usage` may live on Events CH (CH A) rather than Reports CH (CH B) when `UsageOnEventsClickHouse = true` ([`reports.go`](../../internal/repository/clickhouse/reports.go#L67-L77)). Every query constrains both `(tenant_id, environment_id)` AND `timestamp` (the partition key in [`000007_create_meter_usage.sql`](../../migrations/clickhouse/000007_create_meter_usage.sql#L29-L31)).
3. **Temporal Visibility client:** Uses **bulk `ListWorkflowExecutions`** (`WorkflowType = 'UsageAlertWorkflow' AND StartTime >= ...`) per tick rather than per-customer `DescribeWorkflowExecution` RPCs, preventing N+1 RPC storms against Temporal Cloud.
4. **Shared RDS protection:** Because the `reconprobe` DB shares the existing RDS instance (CPU, IOPS, WAL, autovacuum):
   - `recon_evaluations` is **monthly range-partitioned** (`PARTITION BY RANGE (evaluated_at)`), so retention drops whole expired partitions via `DROP TABLE` (zero `DELETE` vacuum churn).
   - `recon_evaluations` records **actual alert events, state transitions, and non-OK findings** — never repeating unchanged `OK` rows every 5 minutes.
5. **External dead-man's switch (solving the Watchdog Paradox):** If RDS degrades or `reconprobe` OOMs/deadlocks, `reconprobe` cannot notify Slack itself. `/healthz` checks both `reconprobe` DB connectivity and runner heartbeat freshness (returning HTTP `503` if any enabled check has not completed a tick within `3 * interval`), monitored externally by Kubernetes readiness/liveness + an external uptime/alert check.

---

## 4. Base Layer Design

### 4.1 Core Domain Model (`core/types.go`)

Every check in `reconprobe` — whether a multi-hop async pipeline (`wallet_alerts`) or a 1-hop invariant (`wallet_ledger`) — produces the same typed `Evaluation` model:

```go
type Verdict string

const (
    VerdictOK     Verdict = "ok"     // Expected action occurred within SLA and value tolerance
    VerdictLate   Verdict = "late"   // Occurred, but lag exceeded SLA
    VerdictMissed Verdict = "missed" // Still missing past due_at + grace
    VerdictDrift  Verdict = "drift"  // Occurred, but value deviated beyond tolerance (e.g. overshoot)
)

type Severity string

const (
    SeverityInfo     Severity = "info"
    SeverityWarning  Severity = "warning"
    SeverityCritical Severity = "critical"
)

type HopStatus string

const (
    HopOK      HopStatus = "ok"
    HopLate    HopStatus = "late"
    HopMissing HopStatus = "missing"
    HopFailed  HopStatus = "failed"
    HopSkipped HopStatus = "skipped" // Intentional skip (e.g. native/unsubscribed webhook, percentage base==0)
)

type Hop struct {
    Name       string         `json:"name"`
    Status     HopStatus      `json:"status"`
    ObservedAt *time.Time     `json:"observed_at,omitempty"`
    LagMs      *int64         `json:"lag_ms,omitempty"`
    RefID      string         `json:"ref_id,omitempty"`  // alert_log id, system_event id, workflow run_id
    Detail     string         `json:"detail,omitempty"`  // Human-readable note / failure_reason
    Metadata   map[string]any `json:"metadata,omitempty"`
}

type Evaluation struct {
    CheckName     string
    TenantID      string
    EnvironmentID string
    CustomerID    string // Top-level for fast SQL filtering
    EntityType    string // e.g. "wallet", "customer", "invoice", "subscription"
    EntityID      string
    Fingerprint   string // Stable dedup key: "<check>:<subcheck>:<tenant>:<env>:<entity_id>:<epoch>"

    Verdict       Verdict
    Severity      Severity
    FailedHop     string          // Empty when Verdict == ok
    ExpectedAt    *time.Time
    ActualAt      *time.Time
    LagMs         *int64
    ExpectedValue *decimal.Decimal
    ActualValue   *decimal.Decimal
    DriftValue    *decimal.Decimal
    AmountAtRisk  *decimal.Decimal
    Currency      string
    Hops          []Hop

    // RecordHistory controls whether an OK evaluation is appended to recon_evaluations
    // (true for actual alert transitions/completions; false for unchanged steady-state OKs).
    RecordHistory bool
}
```

### 4.2 The `Check` Plugin Interface

Supports both **sliding-window** checks (`UseWatermark: true`, e.g. `wallet_alerts`, `invoice_generation`) and **point-in-time sweep** checks (`UseWatermark: false`, e.g. `wallet_ledger`, `overpaid_invoices`, `checkout_expiry`):

```go
type Policy struct {
    Enabled        bool
    UseWatermark   bool          // true = sliding [cursor-overlap, now-grace]; false = point-in-time sweep
    Interval       time.Duration // Tick cadence (e.g. 5m)
    Grace          time.Duration // Buffer before evaluating (e.g. 10m) — avoids false positives on in-flight work
    Overlap        time.Duration // Lookback overlap behind watermark (e.g. 5m)
    MaxCatchupSpan time.Duration // Max window per tick after downtime (e.g. 2h)
    Timeout        time.Duration // Hard context deadline per tick (e.g. 2m)
    MaxBatchSize   int           // Cap on subjects evaluated per tick
}

type Window struct {
    Start        time.Time       // cursor_ts - overlap (zero for non-windowed sweeps)
    End          time.Time       // now - grace (or now for sweeps)
    OpenEntities []OpenEntityRef // Currently-open findings to re-verify for auto-resolution
}

type Check interface {
    Name() string
    DefaultPolicy() Policy
    Run(ctx context.Context, w Window, src sources.Sources) ([]Evaluation, error)
}
```

### 4.3 Runner Lifecycle & Concurrency Guard (`core/runner.go`)

```text
14:00          14:05          14:10          14:20 (tick fires)
  |── overlap ───|── new span ──|─── grace ───|
  └────────── evaluated window ─┘  (in-flight,
                                    checked next tick)
```

For each tick of check `C`:
1. **Lease Acquisition (No Advisory Lock Pool Pitfalls):**
   - Primary isolation is Kubernetes `replicas: 1` with `RollingUpdate { maxSurge: 0, maxUnavailable: 1 }` (matching [`templates/probe/deployment.yaml`](../../internal/ee/infrastructure/helm/flexprice/templates/probe/deployment.yaml)).
   - As defense-in-depth (e.g., an operator runs `reconprobe once` while the daemon is live), acquire a row lease in `recon_leases` (`INSERT ... ON CONFLICT (check_name) DO UPDATE ... WHERE expires_at < now()`, TTL = `policy.Timeout + 30s`). Works safely across `*sql.DB` connection pools and PgBouncer transaction pooling.
2. **Compute Window:**
   - If `UseWatermark`: load `cursor_ts` from `recon_watermarks` (initializing to `now - grace - initial_lookback` on first run). Compute `window_end = min(now - grace, cursor_ts + max_catchup_span)`. Skip if `window_end <= cursor_ts`.
   - Load `OpenEntities` (`state = 'open'` in `recon_findings` for `check_name`) so delayed actions auto-resolve even after the watermark advances.
3. **Execute Check:** Run `check.Run(ctxWithTimeout, window, sources)` with panic recovery.
4. **Persist Results (Single Atomic Transaction in `reconprobe` DB):**
   - Append `Evaluation` rows to `recon_evaluations` **where `Verdict != VerdictOK || RecordHistory == true`**.
   - Upsert non-OK evaluations into `recon_findings` by `fingerprint`:
     - New finding → `state = 'open'`, `first_seen_at = now`, `last_seen_at = now`, `consecutive_hits = 1`.
     - Existing open finding → update `verdict`, `severity`, `failed_hop`, `lag_ms`, `drift_value`, `amount_at_risk`, `chain_json`, `last_seen_at = now`, `consecutive_hits++`.
   - For any `OpenEntityRef` that now evaluated to `VerdictOK` → transition `recon_findings.state = 'resolved'`, `resolved_at = now`.
   - Insert `recon_runs` audit row (`status = 'ok'`).
   - If `UseWatermark`, advance `recon_watermarks.cursor_ts = window.End`.
   - Release `recon_leases` row.
   - *(On check error: record `recon_runs` with `status = 'error'`, **do not** advance `cursor_ts`, release lease, and increment consecutive error counter for `[RECON INFRA]` Slack alerting.)*
5. **Dispatch Slack Notifications:** Evaluate `IncidentTracker` over open/newly-resolved findings and send grouped Slack updates, updating `last_notified_at` / `notify_count` on `recon_findings`.
6. **Partition Maintenance & Retention (Daily):**
   - Pre-create next month's `recon_evaluations_YYYY_MM` partition if missing.
   - `DROP TABLE IF EXISTS recon_evaluations_YYYY_MM` for partitions older than `evaluations_retention_months` (default `3` months — instant, zero vacuum overhead).
   - Prune resolved `recon_findings` older than `resolved_findings_days` (default `180d`) in small batches.

---

## 5. Data Model (`reconprobe` Postgres Database)

Hosted as a dedicated database `reconprobe` inside the existing RDS Postgres instance. `reconprobe` embeds and runs its own forward-only SQL migrations (`store/migrations/`) at startup (independent of Flexprice's Ent/Atlas migrations).

```sql
-- 1. Safe per-check execution lease (works cleanly with connection pools & PgBouncer)
CREATE TABLE recon_leases (
    check_name  TEXT PRIMARY KEY,
    holder_id   TEXT NOT NULL,
    acquired_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at  TIMESTAMPTZ NOT NULL
);

-- 2. Cursor state per check (survives restarts)
CREATE TABLE recon_watermarks (
    check_name  TEXT PRIMARY KEY,
    cursor_ts   TIMESTAMPTZ NOT NULL,
    last_run_id TEXT NOT NULL,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 3. Execution audit log (powers /healthz dead-man's switch & run health)
CREATE TABLE recon_runs (
    run_id          TEXT PRIMARY KEY,
    check_name      TEXT NOT NULL,
    window_start    TIMESTAMPTZ NOT NULL,
    window_end      TIMESTAMPTZ NOT NULL,
    evaluated_count INT NOT NULL DEFAULT 0,
    ok_count        INT NOT NULL DEFAULT 0,
    late_count      INT NOT NULL DEFAULT 0,
    missed_count    INT NOT NULL DEFAULT 0,
    drift_count     INT NOT NULL DEFAULT 0,
    status          TEXT NOT NULL, -- 'ok' | 'error'
    duration_ms     BIGINT NOT NULL,
    error           TEXT,
    started_at      TIMESTAMPTZ NOT NULL,
    finished_at     TIMESTAMPTZ NOT NULL
);

CREATE INDEX idx_recon_runs_check_started
    ON recon_runs (check_name, started_at DESC);

-- 4. Active & historical deduplicated incidents (drives Slack state machine)
CREATE TABLE recon_findings (
    id               TEXT PRIMARY KEY,
    check_name       TEXT NOT NULL,
    fingerprint      TEXT NOT NULL UNIQUE,
    tenant_id        TEXT NOT NULL,
    environment_id   TEXT NOT NULL,
    customer_id      TEXT,
    entity_type      TEXT NOT NULL,
    entity_id        TEXT NOT NULL,
    verdict          TEXT NOT NULL, -- 'late' | 'missed' | 'drift'
    severity         TEXT NOT NULL, -- 'info' | 'warning' | 'critical'
    failed_hop       TEXT NOT NULL,
    lag_ms           BIGINT,
    expected_value   NUMERIC(24, 9),
    actual_value     NUMERIC(24, 9),
    drift_value      NUMERIC(24, 9),
    amount_at_risk   NUMERIC(24, 9),
    currency         TEXT,
    chain_json       JSONB NOT NULL,
    state            TEXT NOT NULL DEFAULT 'open', -- 'open' | 'resolved' | 'muted'
    consecutive_hits INT NOT NULL DEFAULT 1,
    first_seen_at    TIMESTAMPTZ NOT NULL,
    last_seen_at     TIMESTAMPTZ NOT NULL,
    resolved_at      TIMESTAMPTZ,
    last_notified_at TIMESTAMPTZ,
    notify_count     INT NOT NULL DEFAULT 0,
    recovery_notified_at TIMESTAMPTZ -- added by 0002_recovery_notified.sql; NULL until the recovery notice is delivered
);

CREATE INDEX idx_recon_findings_open
    ON recon_findings (check_name, state, tenant_id, environment_id)
    WHERE state = 'open';

CREATE INDEX idx_recon_findings_tenant_time
    ON recon_findings (tenant_id, check_name, first_seen_at DESC);

-- 5. Monthly range-partitioned evaluation history (events/transitions + findings only)
-- Zero DELETE vacuum churn: expired months are removed via DROP TABLE.
CREATE TABLE recon_evaluations (
    id             BIGSERIAL,
    run_id         TEXT NOT NULL,
    check_name     TEXT NOT NULL,
    evaluated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    tenant_id      TEXT NOT NULL,
    environment_id TEXT NOT NULL,
    customer_id    TEXT,
    entity_type    TEXT NOT NULL,
    entity_id      TEXT NOT NULL,
    verdict        TEXT NOT NULL, -- 'ok' | 'late' | 'missed' | 'drift'
    failed_hop     TEXT,
    expected_at    TIMESTAMPTZ,
    actual_at      TIMESTAMPTZ,
    lag_ms         BIGINT,
    expected_value NUMERIC(24, 9),
    actual_value   NUMERIC(24, 9),
    drift_value    NUMERIC(24, 9),
    amount_at_risk NUMERIC(24, 9),
    currency       TEXT,
    hops_json      JSONB NOT NULL,
    PRIMARY KEY (id, evaluated_at)
) PARTITION BY RANGE (evaluated_at);

CREATE INDEX idx_recon_evals_check_time
    ON recon_evaluations (check_name, evaluated_at DESC);

CREATE INDEX idx_recon_evals_tenant_time
    ON recon_evaluations (check_name, tenant_id, evaluated_at DESC);
```

### Read-Side Index Prerequisite on Flexprice Postgres
Verified against [`ent/schema/systemevent.go`](../../ent/schema/systemevent.go#L67-L81) and `migrations/versioned/postgres/`:
- `system_events` currently only has `idx_system_events_tenant_env` on `(tenant_id, environment_id)`. Before running `wallet_alerts` fleet-wide against Flexprice Postgres (unless reading `system_events` from CH B), add a non-blocking index:

```sql
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_system_events_tenant_env_entity_created
    ON system_events (tenant_id, environment_id, entity_id, created_at DESC);
```

- `alert_logs` already has [`idx_alertlogs_entity_created_at`](../../ent/schema/alertlogs.go#L118-L120) on `(tenant_id, environment_id, entity_type, entity_id, created_at)` and `idx_alertlogs_type` on `(tenant_id, environment_id, alert_type)`.
- `wallets` and `wallet_transactions` have indexes leading with `(tenant_id, environment_id, ...)` (no standalone `created_at` or `balance` indexes), which is why **all discovery queries in §7 strictly filter by alert-enabled `(tenant_id, environment_id)` first**.

---

## 6. Incident State Machine & Slack Alerting

Adopts the state-machine principles from [`internal/ee/e2eprobe/incident/tracker.go`](../../internal/ee/e2eprobe/incident/tracker.go) and [`slack.go`](../../internal/ee/e2eprobe/incident/slack.go) (opaque IDs + numbers only — zero customer PII), extended for **multi-tenant fleets**:

### Lifecycle & Anti-Noise Rules
- **Thresholding (`after_hits`, default `2` for warning / `1` for critical):** Eliminates single-tick race/replication-lag noise.
- **Grouping Key:** `(check_name, tenant_id, environment_id, failed_hop)`. If Svix or Temporal stalls across 120 wallets for tenant `t_acme`, `reconprobe` sends **1 grouped Slack message** listing affected count (`120`), worst lag/overshoot, and top 3 full chain traces — never 120 messages.
- **Reminder Cadence (`renotify_every`, default `4h`):** Re-posts a compact reminder while a group remains open.
- **Auto-Resolution:** When all findings in a notified group transition to `resolved`, posts a single green recovery summary with total duration.
  - **Durable recovery retry:** Recovery notices are driven by store state, not only by the run that resolved a finding. `recon_findings.recovery_notified_at` (migration `0002_recovery_notified.sql`) stays `NULL` until a recovery notice is delivered; each tick the runner merges resolved findings that were announced (`notify_count > 0`), have no `recovery_notified_at`, and resolved within the last 7 days into the tracker's input, and the tracker sets `recovery_notified_at` only after `NotifyResolved` succeeds. A Slack failure or restart therefore delays the notice instead of losing it. A group that opens again suppresses the notice until it is fully clear, and groups that were never announced are never retried.
- **Daily Digest:** Once per day (configurable UTC hour), posts a concise rollup: checks run, total evaluations, open findings, p50/p95 lag, and worst overshoot across the last 24h.
- **Check Health / Infra Guard:** If a check fails `N` consecutive runs (default `3`) due to DB/CH/Temporal query errors, posts a dedicated `[RECON INFRA]` Slack warning (complemented by external `/healthz` monitoring if RDS or the pod itself dies).

### Example Slack Alert Format

```text
:rotating_light: [RECON MISSED] wallet_alerts | tenant=t_acme (env_prod) | failed_hop=webhook_delivered
Affected entities: 3  |  Max lag: 18m 40s  |  Worst balance: -18.90 USD

1) wallet=wlt_01J9... (customer=cus_01J2..., alert_type=low_ongoing_balance)
   • alert_evaluated   ✓ 14:07:15Z  value_at_time=-18.90 vs threshold=0.00 (overshoot=18.90)
   • event_persisted   ✓ 14:07:16Z  +1s     system_event=se_... (wallet.ongoing_balance.dropped)
   • webhook_delivered ✗ FAILED     >15m    published_at=NULL failure_count=5 reason="svix 503"

2) wallet=wlt_01J8... ...
```

---

## 7. Anchor Use Case #1: `wallet_alerts` (Verified End-to-End Design)

### 7.1 Ground-Truth Flexprice Semantics Verified in Code

All rules below were verified directly against Flexprice's source code to eliminate false positives:

1. **Two distinct wallet alert pipelines exist:**
   - **`low_credit_balance`** (`wallet.go:1744-1841`, `logCreditBalanceAlert`, fired synchronously after wallet credit/debit transactions): compares **`wallets.credit_balance`** (NOT `wallets.balance` — they diverge whenever `conversion_rate != 1`), skips `alert_threshold_type = 'percentage'`, and does **not** persist `wallets.alert_state`.
   - **`low_ongoing_balance`** ([`wallet.go:3968-4135`](../../internal/ee/service/wallet.go#L3968-L4135), `processWalletBalanceAlert`, fired by `UsageAlertWorkflow`): for `absolute` compares currency **`RealTimeBalance`**, for `percentage` compares **`RealTimeCreditBalance / period_credit_base * 100`** (skipping when `base == 0`), and updates `wallets.alert_state`.
2. **Tenant gating & wallet overrides:**
   - `wallets.alert_settings` overrides environment-level `settings` (`key = 'wallet_balance_alert_config'`, `status = 'published'`; [`resolveWalletAlertSettings`](../../internal/ee/service/wallet.go#L3848-L3859)).
   - For `UsageAlertWorkflow` / `low_ongoing_balance`, [`EvaluateWalletAlertsForCustomer`](../../internal/ee/service/alert_evaluation.go#L144-L154) and `effectiveUsageAlertFlags` **hard-gate on tenant-level `wallet_balance_alert_config.alert_enabled == true`**. If the tenant toggle is false, `UsageAlertWorkflow` will not run even if a wallet has `w.alert_settings.alert_enabled = true`.
   - Threshold checks are **inclusive** (`<=` for `below`, `>=` for `above`) across `critical` (`in_alarm`), `warning`, and `info`. Only `wallets.status = 'published' AND wallets.wallet_status = 'active'` wallets are eligible.
3. **State-transition dedup (`alert_logs`):**
   - `alertLogsService.LogAlert` (`alertlogs.go:167-207`) **only inserts a row on state transition** (`latest.AlertStatus == req.AlertStatus` → skipped; no prior row + `ok` → skipped). Checking "debit in last 1h → new `alert_logs` row in last 1h" is wrong; recon must compare expected state against the **latest** `alert_logs` row for `(entity_type='wallet', entity_id, alert_type)`.
4. **Usage trigger & Temporal timing:**
   - `UsageAlertWorkflow` uses deterministic ID `wf_UsageAlertWorkflow_<tenantID>_<environmentID>_<customerID>` ([`meter_usage_tracking_post_insert.go:154-163`](../../internal/ee/service/meter_usage_tracking_post_insert.go#L154-L163)) and is excluded from Postgres `workflow_execution` ([`temporal.go:149-152`](../../internal/types/temporal.go#L149-L152)).
   - Default `ScheduleDelay = 5m30s` and `StaleAfter = 1h` are **overridable per environment** via `settings.key = 'usage_alert_config'` (`schedule_delay_seconds`, `stale_after_seconds`), and a stale workflow may yield once via `ContinueAsNew` ([`usage_alert_workflow.go:50-63`](../../internal/temporal/workflows/usage_alert_workflow.go#L50-L63)).
5. **`system_events` persistence & delivery semantics:**
   - [`webhookPublisher.PublishWebhook`](../../internal/webhook/publisher/publisher.go#L94-L101) inserts the `system_events` row **synchronously at publish time** (inside `OnConsumed`), NOT at Kafka consume time. A missing `system_events` row after `alert_logs` catches a swallowed failure in [`LogAlert → walletService.PublishEvent`](../../internal/ee/service/alertlogs.go#L288-L302) (e.g. `GetWalletBalanceV2` timeout before publish).
   - [`deliverSvix`](../../internal/webhook/handler/handler.go#L303-L335) (for unsubscribed events) AND `deliverNative` (`handler.go:413-420`, for native HTTP webhooks) both call `OnDelivered(id, nil)` → **`published_at != NULL, webhook_message_id = NULL`**. Therefore **`published_at IS NULL`** is the sole undelivered predicate (NEVER `webhook_message_id IS NULL` alone).
   - `OutboundWebhookStaleRetryWorkflow` already retries `published_at IS NULL` every 2m up to `max_attempts = 5` ([`internal/webhook/service.go:100-165`](../../internal/webhook/service.go)).
6. **Why v1 does NOT recompute `RealTimeBalance` in SQL:**
   - [`computeRealtimeBalanceDefault`](../../internal/ee/service/wallet.go#L3506-L3608) depends on Flexprice's full rating engine (`CalculateMeterUsageCharges`, tiered/volume/package/matrix pricing, `COUNT_UNIQUE`, windowed entitlements, commitments, overage factors, usage coupons, unpaid invoices, `CurrentPeriodCreditsApplied`). Re-implementing this in SQL would guarantee drift and false pages.

### 7.2 Three Exact Sub-Tracks of `wallet_alerts` (v1)

Instead of fragile approximate rating, `wallet_alerts` v1 verifies the entire end-to-end chain through **3 exact, zero-guesswork sub-tracks** (all scoped strictly to alert-enabled `(tenant_id, environment_id)` environments from `settings` first):

#### Track A: Ledger Credit Balance Breach → Alert → Delivery (`subcheck = credit_balance_breach`)
- **Scope:** Active published wallets (`status = 'published' AND wallet_status = 'active'`) inside environments with wallet alert configs (or wallets with `alert_settings IS NOT NULL`) that have `absolute` thresholds and had a completed debit `wallet_transactions` row in `[window.Start, window.End]` (plus `OpenEntities` for auto-resolution).
- **Chain:**
  1. `credit_balance_breached` — Evaluates exact `wallets.credit_balance` against effective `absolute` `AlertSettings` (`<=` / `>=`, `info`/`warning`/`in_alarm`). Skips `percentage` configs (matching `logCreditBalanceAlert`).
  2. `alert_evaluated` — Queries latest `alert_logs` row for `(entity_type='wallet', entity_id=w.ID, alert_type='low_credit_balance')`. Verifies latest `alert_status` matches or exceeds expected severity (avoiding state-transition false positives when already `in_alarm`). Records `eval_lag` and `overshoot = threshold - alert_info.value_at_time`.
  3. `event_persisted` — Queries `system_events` for `(tenant_id, environment_id, entity_id=w.ID, event_name IN ('wallet.credit_balance.dropped','wallet.credit_balance.recovered'))` within `[alert_log.created_at - 1s, alert_log.created_at + 2m]`. Missing row catches swallowed errors in `LogAlert → PublishEvent`.
  4. `webhook_delivered` — Evaluates `system_events.published_at`, `failure_count`, `failure_reason`. `published_at != NULL` is `HopOK` (or `HopSkipped` with detail if `webhook_message_id IS NULL`); `published_at IS NULL` past retry grace (or `failure_count >= 5`) is `HopMissing`/`HopFailed`.

#### Track B: Usage Activity → `UsageAlertWorkflow` Execution (`subcheck = usage_alert_workflow`)
- **Scope:** Strictly `(tenant_id, environment_id)` pairs where `wallet_balance_alert_config.alert_enabled == true` (and `UsageAlerts.Enabled == true` in cluster config).
- **Discovery (Partition-Safe ClickHouse Query):**
  - Query `flexprice.meter_usage` with **`WHERE tenant_id IN (...) AND environment_id IN (...) AND timestamp >= toStartOfDay(toDateTime(window.Start) - INTERVAL 1 DAY) AND ingested_at BETWEEN window.Start AND window.End`** for distinct `(tenant_id, environment_id, external_customer_id)`.
  - Map `(tenant_id, environment_id, external_customer_id) → customers.id` via Postgres, filtered to customers who have at least one active `PRE_PAID` wallet.
- **Chain:**
  1. `usage_ingested` — Latest `meter_usage.ingested_at` for the customer in `[window.Start, window.End]`.
  2. `workflow_executed` — **Single bulk Temporal Visibility query** (`ListWorkflowExecutions` with `WorkflowType = 'UsageAlertWorkflow' AND StartTime >= window.Start - maxDelay`), matched in memory by deterministic `WorkflowId = wf_UsageAlertWorkflow_<tenant>_<env>_<customer>`.
     - Computes per-environment deadline using `usage_alert_config.schedule_delay_seconds` (default `5m30s`) + configured buffer.
     - `COMPLETED` within SLA → `HopOK`.
     - `RUNNING` within `schedule_delay + buffer` → still in `StartDelay` (`OK`, not flagged).
     - `TIMED_OUT` / `FAILED` / `TERMINATED`, or no execution found past `schedule_delay + buffer` → `VerdictMissed` (`failed_hop = workflow_executed`).
     - `COMPLETED` past `schedule_delay + max_workflow_lag` (including `ContinueAsNew` yields) → `VerdictLate`.

#### Track C: Alert Logged → Outbound Delivery & Overshoot Audit (`subcheck = alert_delivery`)
- **Scope:** All `alert_logs` rows with `entity_type = 'wallet'` and `alert_type IN ('low_ongoing_balance', 'low_credit_balance')` created in `[window.Start, window.End]` (tenant-scoped, plus `OpenEntities`).
- **Chain:**
  1. `alert_evaluated` — Reads `alert_logs` row (`created_at`, `alert_status`, `alert_info.value_at_time`, `alert_info.alert_settings`). Computes **overshoot** (`threshold - value_at_time` for `below` alerts, e.g., fired at `-100` on a `0` threshold → `drift_value = 100`). Marks `RecordHistory = true` so every wallet alert ever fired is captured in `recon_evaluations` for 30-day distribution analytics!
  2. `event_persisted` — Matches `system_events` row (`entity_id = alert_log.entity_id`, `event_name` per [`alertWebhookMapping`](../../internal/ee/service/alertlogs.go#L374-L406), `created_at` in `[al.created_at - 1s, al.created_at + 2m]`). Missing row → `VerdictMissed` (`failed_hop = event_persisted`).
  3. `webhook_delivered` — Evaluates `published_at`, `webhook_message_id`, `failure_count`, `failure_reason`:
     - `published_at != NULL` within `max_delivery_lag` → `HopOK` (notes `native_or_unsubscribed` when `webhook_message_id IS NULL`).
     - `published_at != NULL` with `published_at - se.created_at > max_delivery_lag` → `VerdictLate`.
     - `published_at IS NULL` past retry grace (default `15m`, exceeding `OutboundWebhookStaleRetryWorkflow`'s retry cycle) OR `failure_count >= 5` → `VerdictMissed` (`failed_hop = webhook_delivered`, attaching `failure_reason`).

> **Phase 1b Plug-In (Silent Ongoing-Balance Gap):** Once v1 is live, adding an optional read-only client to Flexprice's internal balance endpoint (`GetWalletBalanceV2`) lets Track B also verify that a customer whose `UsageAlertWorkflow` completed actually produced a `low_ongoing_balance` `alert_logs` row if their live balance is below threshold — without duplicating a single line of Flexprice's rating engine.

### 7.3 Verdict & Severity Matrix (`wallet_alerts`)

| Condition | Verdict | Severity | `failed_hop` |
|---|---|---|---|
| All hops within SLA & overshoot tolerance | `ok` | `info` | `""` |
| Track A: `credit_balance` breaches threshold, latest `alert_logs` not in alarm past grace | `missed` | `critical` if `credit_balance <= 0` else `warning` | `alert_evaluated` |
| Track B: usage ingested for alert-enabled customer, `UsageAlertWorkflow` missing / failed / timed out past `schedule_delay + buffer` | `missed` | `critical` | `workflow_executed` |
| Track A/C: `alert_logs` exists, no `system_events` row within forward window | `missed` | `critical` | `event_persisted` |
| Track A/C: `system_events` exists, `published_at IS NULL` past retry grace or `failure_count >= 5` | `missed` | `critical` | `webhook_delivered` |
| All hops completed, but workflow or delivery lag exceeded SLA | `late` | `warning` | Slowest hop (`workflow_executed` / `webhook_delivered`) |
| Alert fired, but `overshoot > max_overshoot` (e.g., fired at `-100` on `0` threshold) | `drift` | `warning` (or `critical` above severe threshold) | `alert_evaluated` |

### 7.4 Fingerprint & Auto-Resolution
- **Track A fingerprint:** `wallet_alerts:credit_breach:<tenant>:<env>:<wallet_id>:<expected_state>:<last_ok_ts>`
- **Track B fingerprint:** `wallet_alerts:usage_wf:<tenant>:<env>:<customer_id>:<window_bucket>` (auto-resolves as soon as a subsequent `UsageAlertWorkflow` completes)
- **Track C fingerprint:** `wallet_alerts:delivery:<tenant>:<env>:<alert_log_id>` (1:1 per logged alert; auto-resolves once `system_events.published_at` is stamped)

### 7.5 Example Historical Queries Enabled Immediately on `reconprobe` DB

```sql
-- 1. Distribution of balance values at which wallet alerts fired over the last 30 days
SELECT
    tenant_id,
    COUNT(*) AS alerts_fired,
    PERCENTILE_CONT(0.50) WITHIN GROUP (ORDER BY actual_value) AS p50_alert_balance,
    PERCENTILE_CONT(0.05) WITHIN GROUP (ORDER BY actual_value) AS p05_worst_balance,
    MIN(actual_value) AS min_alert_balance,
    PERCENTILE_CONT(0.95) WITHIN GROUP (ORDER BY lag_ms) / 1000.0 AS p95_delivery_lag_sec
FROM recon_evaluations
WHERE check_name = 'wallet_alerts'
  AND evaluated_at >= now() - INTERVAL '30 days'
  AND actual_value IS NOT NULL
GROUP BY tenant_id
ORDER BY min_alert_balance ASC;

-- 2. Where are wallet alerts breaking most often?
SELECT failed_hop, verdict, COUNT(*) AS findings
FROM recon_findings
WHERE check_name = 'wallet_alerts'
  AND first_seen_at >= now() - INTERVAL '7 days'
GROUP BY failed_hop, verdict
ORDER BY findings DESC;
```

---

## 8. Package Layout, Configuration & Deployment

### 8.1 Package Structure (`internal/ee/reconprobe/`)

```text
internal/ee/reconprobe/
├── go.mod                          # Independent module (mirrors internal/ee/e2eprobe)
├── Dockerfile
├── cmd/reconprobe/main.go          # Subcommands: run | once | validate | migrate | status
├── config/
│   ├── config.go                   # YAML + env loader & validator
│   └── default.yaml
├── core/
│   ├── types.go                    # Evaluation, Hop, Verdict, Severity, Window, Policy, Check
│   ├── registry.go
│   └── runner.go                   # Scheduler, recon_leases guard, catch-up clamping, partition maintenance
├── sources/
│   ├── interfaces.go               # Narrow read-only interfaces per domain
│   ├── postgres.go                 # Flexprice PG RO adapter (read-only tx + statement_timeout + tenant scoping)
│   ├── clickhouse.go               # Partition-bounded meter_usage reader
│   └── temporal.go                 # Bulk ListWorkflowExecutions RO client (gracefully optional)
├── store/
│   ├── store.go                    # ReconStore interface
│   ├── postgres.go                 # Dedicated `reconprobe` RDS DB implementation
│   └── migrations/
│       └── 0001_init.sql           # 5 tables + initial monthly partitions
├── incident/
│   ├── tracker.go                  # Fingerprint upsert, grouping, open/remind/resolve
│   └── slack.go                    # Webhook / Bot Token Slack renderer + daily digest (secret-safe, no PII)
├── httpserver/
│   └── http.go                     # /healthz (DB + heartbeat freshness), /status
└── checks/
    └── wallet_alerts/
        ├── check.go                # Implements core.Check (orchestrates Tracks A, B, C)
        ├── alert_settings.go       # Exact threshold evaluator (golden-tested against internal/types/alert.go)
        ├── track_credit.go         # Track A: ledger credit_balance breach
        ├── track_workflow.go       # Track B: meter_usage → bulk UsageAlertWorkflow check
        ├── track_delivery.go       # Track C: alert_logs → system_events → webhook delivery + overshoot
        └── check_test.go           # Table-driven tests with fake Sources
```

### 8.2 Configuration (`config.yaml` + `RECONPROBE_*` env overrides)

```yaml
http:
  port: 8095

store:
  # Dedicated `reconprobe` DB inside existing RDS (read/write)
  dsn: "${RECONPROBE_STORE_DSN}"
  max_open_conns: 6
  retention:
    evaluations_months: 3
    resolved_findings_days: 180

sources:
  postgres:
    # Flexprice Postgres read-only user / replica
    dsn: "${RECONPROBE_SOURCE_PG_DSN}"
    statement_timeout: 15s
    max_open_conns: 4
  clickhouse:
    # Events CH (CH A) or CH B — whichever hosts flexprice.meter_usage in this region
    addr: "${RECONPROBE_SOURCE_CH_ADDR}"
    database: "${RECONPROBE_SOURCE_CH_DB}"
    username: "${RECONPROBE_SOURCE_CH_USER}"
    password: "${RECONPROBE_SOURCE_CH_PASS}"
    max_execution_seconds: 10
    max_rows_to_read: 5000000
  temporal:
    enabled: true
    address: "${RECONPROBE_TEMPORAL_ADDR}"
    namespace: "${RECONPROBE_TEMPORAL_NAMESPACE}"
    page_size: 1000

scope:
  # Roll out safely to canary/internal tenants first, then leave empty for fleet-wide
  tenant_allowlist: []
  tenant_excludelist: []

slack:
  webhook_url: "${RECONPROBE_SLACK_WEBHOOK_URL}"
  channel: "#billing-recon-alerts"
  renotify_every: 4h
  daily_digest_utc_hour: 9

checks:
  wallet_alerts:
    enabled: true
    use_watermark: true
    interval: 5m
    grace: 10m
    overlap: 5m
    timeout: 2m
    max_catchup_span: 2h
    usage_alerts_enabled: true        # Mirrors cluster UsageAlerts.Enabled flag
    sla:
      workflow_delay_buffer: 5m       # Added on top of each env's usage_alert_config.schedule_delay_seconds
      max_workflow_lag: 20m
      max_delivery_lag: 15m           # Exceeds OutboundWebhookStaleRetryWorkflow retry window
      max_delivery_failures: 5        # Matches webhook retry max_attempts
      max_overshoot_currency: 10.00   # Flag DRIFT if alert fires >$10 past threshold
      max_overshoot_percent: 10.0     # Flag DRIFT if % alert fires >10pp past threshold
    alerting:
      after_hits_warning: 2
      after_hits_critical: 1
```

### 8.3 CLI & Deployment (Helm)

- **CLI:**
  - `reconprobe run --config /etc/reconprobe/config.yaml` — runs migrations & partition setup on `reconprobe` DB, starts HTTP server (`/healthz`, `/status`) and per-check scheduler.
  - `reconprobe once --check wallet_alerts --from ... --to ... --dry-run` — one-shot backfill or local verification without posting to Slack.
  - `reconprobe validate --config ...` — validates YAML configuration and optionally pings the destination `reconprobe` store when `store.dsn` is set (source Postgres, ClickHouse, and Temporal connectivity checks and read-only permission validation are deferred).
- **Helm (`internal/ee/infrastructure/helm/flexprice/templates/reconprobe/`):**
  - Single-replica `Deployment` (`replicas: 1`, `strategy.rollingUpdate: { maxSurge: 0, maxUnavailable: 1 }`, mirroring `templates/probe/deployment.yaml`), ConfigMap for `config.yaml`, Secret for DSNs & Slack webhook, liveness/readiness probes on `/healthz`.
  - **HTTP exposure (security assumption):** `/healthz` and `/status` are deliberately unauthenticated. `reconprobe` always runs inside the internal network: expose it with a `ClusterIP` Service only, with no public Ingress or LoadBalancer. If that assumption changes, add a token or move the endpoints to an internal-only listener first (tracked by a `TODO(security)` in `httpserver/http.go`).
  - **One-time RDS provisioning:**
    1. `CREATE DATABASE reconprobe;` + dedicated `reconprobe_rw` role owning only `reconprobe`.
    2. Dedicated `reconprobe_ro` role on Flexprice DB with `GRANT SELECT` only and `ALTER ROLE reconprobe_ro SET default_transaction_read_only = on; ALTER ROLE reconprobe_ro SET statement_timeout = '15s';`.

---

## 9. Extensibility Roadmap: How the Rest of the Guardrail Stack Plugs In

Every future post-action check implements the **exact same `core.Check` interface** (`UseWatermark: true` for windowed checks, `false` for sweeps) and drops into `checks/<name>/` with zero base-layer changes:

| Future Check (`checks/<name>`) | Mode | Guardrail Item(s) | Chain Hops / Invariant | Cadence / Grace |
|---|---|---|---|---|
| `wallet_alerts` v1b | Windowed | Silent ongoing-balance breach | Optional internal RO `GetWalletBalanceV2` API check for active usage customers | `5m` / `10m` |
| `invoice_generation` | Windowed | Missed invoices & stuck drafts | `period_ended` → `draft_created` → `draft_computed` → `finalized` → `system_events` (respecting 3h credit-expiry hold in [`credit_expiry.go`](../../internal/ee/service/credit_expiry.go)) | `15m` / `45m` |
| `usage_deduction` | Windowed | Usage deducted? Sampled invoice recon (#6) | Sampled finalized/draft invoice line items vs analytics API recomputation (`ε = 0.000001`) + prepaid invoice → `wallet_transactions` debit match | `1h` / `30m` |
| `credit_expiry` | Sweep | Credits expired in time (#7) | `wallet_transactions` (`type='credit'`, `credits_available > 0`, `expiry_date < now - 2h30m`) respecting `2h` `settlementGracePeriod` | `15m` / `2h30m` |
| `credit_grants` | Sweep | Credit grants issued in time (#8) | `credit_grant_applications` (`PENDING` past `scheduled_for + 30m`, `FAILED`, or `applied_at - scheduled_for > SLA`) → `wallet_transactions` credit | `15m` / `30m` |
| `entitlement_grants` | Sweep | Entitlement grants issued & fresh (#9) | Active subs with grant config → covering `entitlement_grants` row → `last_computed_at` fresh vs `meter_usage` → `alert_logs` | `30m` / `30m` |
| `wallet_ledger` | Windowed | Ledger sum matches wallet balance (#10) | `wallets.credit_balance == SUM(credits) - SUM(debits) == SUM(credits_available)` + `before/after` chain integrity (incremental on `updated_at`) | `1h` / `5m` |
| `overpaid_invoices` | Sweep | Double payments / overpayments (#11) | `invoices.payment_status = 'OVERPAID'` OR `SUM(succeeded payments) > amount_due` OR duplicate `gateway_payment_id`s | `15m` / `5m` |
| `checkout_expiry` | Sweep | Checkouts expired in time (#15) | `checkout_sessions` (`initiated\|pending` with `expires_at < now - 45m`, flagging blocked invoice unique locks) | `30m` / `45m` |
| `integration_sync` | Windowed | Integration sync lag & sanity (#13, #14) | Finalized invoice (scoped by `billing_entity_id`) → `system_events` → `workflow_executions` → `entity_integration_mappings` | `15m` / `15m` |
| `temporal_blast_radius` | Sweep | Async workflow delay financial loss (Theme #1) | Temporal schedule last-run lag + failed `workflow_executions` joined to invoice/wallet `$ at risk` | `10m` / `10m` |

*(Items #1, #4, #5, #12 — event volume anomaly, wallet balance API cache-vs-CH counts, analytics API anomaly, and refund rate anomaly — are high-frequency runtime/time-series signals best emitted inline via [`internal/metrics/metrics.go`](../../internal/metrics/metrics.go) to SigNoz.)*

---

## 10. Testing & Phased Implementation Plan

### Testing Strategy
- **Unit tests (deterministic, no DB):**
  - Golden tests ensuring `checks/wallet_alerts/alert_settings.go` matches Flexprice's `internal/types/alert.go` (`below`/`above`, inclusive `<=`/`>=`, `critical`/`warning`/`info`, percentage vs absolute).
  - Table-driven tests with fake `sources.Sources` covering Tracks A, B, and C: healthy delivery, native HTTP & unsubscribed Svix skips (`published_at != NULL, webhook_message_id == NULL` → `OK`), state-transition dedup (already `in_alarm` → no false positive), swallowed `PublishEvent` error (Hop `event_persisted` missing), exhausted webhook retries (`failure_count >= 5`), bulk `ListWorkflowExecutions` diff with per-tenant `schedule_delay_seconds` and `RUNNING` in-delay exclusion, balance overshoot (`DRIFT`), and Set C auto-resolution.
- **Integration tests:** Ephemeral Postgres running `store/migrations/0001_init.sql` to verify `recon_leases` contention, watermark catch-up clamping, monthly partition creation/drop, and fingerprint upsert/resolve.
- **Pre-rollout DB verification:** Run `EXPLAIN ANALYZE` for every `sources/postgres.go` and `sources/clickhouse.go` query against staging/prod-replica scale before enabling live scheduling.
- **Shadow dry-run in prod:** Run `reconprobe once --check wallet_alerts --dry-run` with `tenant_allowlist` set to internal/canary tenants to calibrate SLAs before turning on Slack alerts.

### Implementation Breakdown
1. **PR 1 — Base Layer (`internal/ee/reconprobe/`):** Standalone `go.mod`, config, `core` types & runner (`recon_leases`, windowed + sweep modes, partition maintenance), `store` Postgres migrations + repository, `incident` tracker + Slack notifier, HTTP `/healthz` + `/status`, CLI (`run`, `once`, `validate`, `migrate`).
2. **PR 2 — Sources & Anchor Check (`wallet_alerts`):** Tenant-scoped Flexprice PG RO + partition-bounded ClickHouse `meter_usage` + bulk Temporal `ListWorkflowExecutions` adapters, Tracks A/B/C (`credit_balance_breach`, `usage_alert_workflow`, `alert_delivery`) + full unit/integration tests.
3. **PR 3 — Packaging & Rollout:** Dockerfile, Helm templates (`templates/reconprobe/`), non-blocking `system_events` index migration, RDS role/DB provisioning runbook, shadow dry-run calibration, canary → fleet rollout.
   - Delivered: `Dockerfile.reconprobe`, chart templates under `templates/reconprobe/` (disabled by default, shadow mode, tenant-allowlist latch), the `system_events` index migration (`migrations/versioned/postgres/20261217100000_system_events_entity_created_idx.sql`, also declared in `ent/schema/systemevent.go`), CI (`publish-reconprobe-image.yml`, `reconprobe module tests`, chart render checks), and the provisioning, calibration, rollout and rollback procedures in [`docs/runbooks/reconprobe.md`](../runbooks/reconprobe.md). Remaining is operational: execute the runbook (staging shadow, canary, fleet).
