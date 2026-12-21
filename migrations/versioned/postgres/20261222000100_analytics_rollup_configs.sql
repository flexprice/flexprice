-- migrate:up
SET lock_timeout = '3s';
SET statement_timeout = '30s';

CREATE TABLE IF NOT EXISTS analytics_rollup_configs (
    id varchar(50) PRIMARY KEY,
    tenant_id varchar(50) NOT NULL,
    environment_id varchar(50) DEFAULT '',
    enabled boolean NOT NULL DEFAULT false,
    property_slots jsonb NOT NULL,
    slot_activated_at jsonb NOT NULL,
    version bigint NOT NULL DEFAULT 1,
    status varchar(20) NOT NULL DEFAULT 'published',
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    created_by varchar,
    updated_by varchar
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_analytics_rollup_configs_scope
    ON analytics_rollup_configs (tenant_id, environment_id);

-- migrate:down
-- Retain mappings because reassigning a slot would reinterpret historical usage.
