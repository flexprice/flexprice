-- migrate:up transaction:false
CREATE UNIQUE INDEX CONCURRENTLY usage_records_published_window_timestamp
    ON usage_records (tenant_id, environment_id, subscription_id, period_start, period_end, reporting_timestamp)
    WHERE ((status)::text = 'published'::text);

-- migrate:down transaction:false
-- Keep the uniqueness guarantee while daily records exist.
