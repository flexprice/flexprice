-- migrate:up transaction:false
CREATE UNIQUE INDEX CONCURRENTLY idx_analytics_rollup_configs_scope
    ON analytics_rollup_configs (tenant_id, environment_id);

-- migrate:down transaction:false
DROP INDEX CONCURRENTLY IF EXISTS idx_analytics_rollup_configs_scope;
