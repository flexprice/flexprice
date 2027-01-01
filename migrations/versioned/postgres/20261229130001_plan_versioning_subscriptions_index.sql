-- migrate:up transaction:false
-- Serves the plan version publish: the subscriptions a version still targets and the per-version counts.
-- statement_timeout must be 0; no IF NOT EXISTS, so a retry after a killed build fails loudly.
-- On failure, inspect and drop any INVALID index before retrying:
--   SELECT indexrelid::regclass FROM pg_index WHERE NOT indisvalid;
--   DROP INDEX CONCURRENTLY IF EXISTS "idx_subscriptions_plan_version";
CREATE INDEX CONCURRENTLY "idx_subscriptions_plan_version"
  ON "subscriptions" ("tenant_id", "environment_id", "plan_id", "plan_version", "id")
  WHERE ((status)::text = 'published'::text);

-- migrate:down transaction:false
DROP INDEX CONCURRENTLY IF EXISTS "idx_subscriptions_plan_version";
