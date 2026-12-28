-- migrate:up transaction:false
-- Treat a legacy insert and an explicit period-end insert as the same charge.
CREATE UNIQUE INDEX CONCURRENTLY usage_records_published_standard_window
    ON usage_records (tenant_id, environment_id, subscription_id, period_start, period_end)
    WHERE status = 'published' AND (reporting_timestamp IS NULL OR reporting_timestamp = period_end);

-- migrate:down transaction:false
-- Keep legacy writers protected until the original window index is restored.
