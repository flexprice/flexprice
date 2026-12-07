-- migrate:up transaction:false
-- Step 3 of 3. One row per period no longer holds: a period has a row per segment. Until the new code is out,
-- the old job's upsert fails for lack of this index and retries on the next run.
DROP INDEX CONCURRENTLY IF EXISTS meterusagecheckpoint_period_total;

-- migrate:down transaction:false
-- Fails while any period has more than one segment. Run by hand only:
--   CREATE UNIQUE INDEX CONCURRENTLY meterusagecheckpoint_period_total
--     ON meter_usage_checkpoints (tenant_id, environment_id, customer_id, meter_id, period_start)
--     WHERE (period_start IS NOT NULL);
