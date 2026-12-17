-- migrate:up transaction:false
-- system_events is large and live, so the index builds CONCURRENTLY to avoid a write lock.
-- Serves reconprobe's wallet_alerts delivery lookups (system_events by entity_id, newest first);
-- see docs/design/2026-12-16-reconprobe-erd.md section 5. Additive: running code keeps working
-- without it, so this can land before or after the reconprobe rollout.
--
-- statement_timeout must be 0 on the connection (scripts/migrations/apply.sh sets it); a build
-- killed by a timeout leaves an INVALID index behind, and IF NOT EXISTS would then silently skip
-- it on retry. Before re-running after a failure, drop any invalid leftover:
--   SELECT indexrelid::regclass FROM pg_index WHERE NOT indisvalid;
--   DROP INDEX CONCURRENTLY IF EXISTS "idx_system_events_tenant_env_entity_created";
CREATE INDEX CONCURRENTLY IF NOT EXISTS "idx_system_events_tenant_env_entity_created" ON "system_events" ("tenant_id", "environment_id", "entity_id", "created_at" DESC);

-- migrate:down transaction:false
-- Safe to run any time: nothing but reconprobe's read queries depends on this index.
DROP INDEX CONCURRENTLY IF EXISTS "idx_system_events_tenant_env_entity_created";
