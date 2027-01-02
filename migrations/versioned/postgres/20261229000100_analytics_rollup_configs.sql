-- migrate:up
SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

CREATE TABLE IF NOT EXISTS analytics_rollup_configs (
    id varchar(50) PRIMARY KEY,
    tenant_id varchar(50) NOT NULL,
    environment_id varchar(50) DEFAULT '',
    property_mappings jsonb NOT NULL,
    live_ingestion_from timestamptz,
    backfill_complete boolean NOT NULL DEFAULT false,
    version bigint NOT NULL DEFAULT 1,
    status varchar(20) NOT NULL DEFAULT 'published',
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    created_by varchar,
    updated_by varchar
);

-- migrate:down
-- Retain historical property mappings and activation state on rollback.
