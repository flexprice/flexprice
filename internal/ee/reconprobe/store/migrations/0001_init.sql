-- 1. Safe per-check execution lease (works cleanly with connection pools & PgBouncer)
CREATE TABLE IF NOT EXISTS recon_leases (
    check_name  TEXT PRIMARY KEY,
    holder_id   TEXT NOT NULL,
    acquired_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at  TIMESTAMPTZ NOT NULL
);

-- 2. Cursor state per check (survives restarts)
CREATE TABLE IF NOT EXISTS recon_watermarks (
    check_name  TEXT PRIMARY KEY,
    cursor_ts   TIMESTAMPTZ NOT NULL,
    last_run_id TEXT NOT NULL,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 3. Execution audit log (powers /healthz dead-man's switch & run health)
CREATE TABLE IF NOT EXISTS recon_runs (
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

CREATE INDEX IF NOT EXISTS idx_recon_runs_check_started
    ON recon_runs (check_name, started_at DESC);

-- 4. Active & historical deduplicated incidents (drives Slack state machine)
CREATE TABLE IF NOT EXISTS recon_findings (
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
    notify_count     INT NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_recon_findings_open
    ON recon_findings (check_name, state, tenant_id, environment_id)
    WHERE state = 'open';

CREATE INDEX IF NOT EXISTS idx_recon_findings_tenant_time
    ON recon_findings (tenant_id, check_name, first_seen_at DESC);

-- 5. Monthly range-partitioned evaluation history (events/transitions + findings only)
-- Zero DELETE vacuum churn: expired months are removed via DROP TABLE.
CREATE TABLE IF NOT EXISTS recon_evaluations (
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

CREATE INDEX IF NOT EXISTS idx_recon_evals_check_time
    ON recon_evaluations (check_name, evaluated_at DESC);

CREATE INDEX IF NOT EXISTS idx_recon_evals_tenant_time
    ON recon_evaluations (check_name, tenant_id, evaluated_at DESC);
