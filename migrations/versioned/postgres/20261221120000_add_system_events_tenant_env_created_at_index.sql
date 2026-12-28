-- migrate:up transaction:false
-- Supports ARR replay window queries on system_events without touching the existing idx_system_events_tenant_env.
-- statement_timeout must be 0; no IF NOT EXISTS, so a retry after a killed build fails loudly.
-- On failure, inspect and drop any INVALID index before retrying:
--   SELECT indexrelid::regclass FROM pg_index WHERE NOT indisvalid;
--   DROP INDEX CONCURRENTLY IF EXISTS "idx_system_events_tenant_env_created_at";
CREATE INDEX CONCURRENTLY "idx_system_events_tenant_env_created_at"
  ON "system_events" ("tenant_id", "environment_id", "created_at");

-- migrate:down transaction:false
DROP INDEX CONCURRENTLY IF EXISTS "idx_system_events_tenant_env_created_at";
