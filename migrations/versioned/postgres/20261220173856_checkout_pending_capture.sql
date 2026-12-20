-- migrate:up transaction:false
CREATE INDEX CONCURRENTLY idx_checkout_pending_capture
    ON checkout_sessions (tenant_id, environment_id, id)
    WHERE (provider_result ? 'capture_pending');

-- migrate:down transaction:false
DROP INDEX CONCURRENTLY IF EXISTS idx_checkout_pending_capture;
