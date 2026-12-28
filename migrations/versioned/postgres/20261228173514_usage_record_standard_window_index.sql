-- migrate:up transaction:false
-- Treat a legacy insert and an explicit period-end insert as the same charge.
CREATE UNIQUE INDEX CONCURRENTLY usage_records_published_standard_window
    ON usage_records (tenant_id, environment_id, subscription_id, period_start, period_end)
    WHERE status = 'published' AND (reporting_timestamp IS NULL OR reporting_timestamp = period_end);

-- migrate:down transaction:false
-- Keep legacy writers protected until the original window index is restored.
-- Before reapplying after rollback, check pg_index.indisvalid and compare
-- pg_get_indexdef for the retained index with the CREATE UNIQUE INDEX above.
-- Only if valid and identical, record version 20261228173514 as applied in
-- schema_migrations and resume. If invalid or different, stop and repair it first.
