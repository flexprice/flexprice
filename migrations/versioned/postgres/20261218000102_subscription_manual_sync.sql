-- migrate:up transaction:false
CREATE INDEX CONCURRENTLY idx_subscriptions_manual_sync
    ON subscriptions (tenant_id, environment_id, plan_id, synced_price_sequence, id)
    WHERE status = 'published' AND pricing_mode = 'manual';

-- migrate:down transaction:false
DROP INDEX CONCURRENTLY IF EXISTS idx_subscriptions_manual_sync;
