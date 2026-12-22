-- migrate:up transaction:false
CREATE INDEX CONCURRENTLY idx_subscriptions_plan_pricing_mode
    ON subscriptions (tenant_id, environment_id, plan_id, pricing_mode, id);

-- migrate:down transaction:false
DROP INDEX CONCURRENTLY IF EXISTS idx_subscriptions_plan_pricing_mode;
