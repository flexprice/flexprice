-- migrate:up
SET lock_timeout = '3s';
SET statement_timeout = '30s';
ALTER TABLE analytics_rollup_configs
    ADD COLUMN IF NOT EXISTS live_ingestion_from timestamptz,
    ADD COLUMN IF NOT EXISTS backfill_complete boolean NOT NULL DEFAULT false;

-- migrate:down
-- Preserve cutover and verification state across rollback.
