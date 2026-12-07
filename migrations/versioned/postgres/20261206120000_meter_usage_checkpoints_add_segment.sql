-- migrate:up
-- Step 1 of 3. Nullable with no default: metadata-only, but still takes ACCESS EXCLUSIVE briefly.
-- Period rows have no segment to backfill, so they and the watermarks are dropped; the next job run
-- rebuilds them from the period start, and reads use ClickHouse until then.
SET lock_timeout = '3s';
ALTER TABLE meter_usage_checkpoints ADD COLUMN IF NOT EXISTS segment_start timestamptz NULL;
ALTER TABLE meter_usage_checkpoints ADD COLUMN IF NOT EXISTS segment_end timestamptz NULL;
DELETE FROM meter_usage_checkpoints WHERE period_start IS NOT NULL;
DELETE FROM meter_usage_checkpoint_watermarks;

-- migrate:down
SET lock_timeout = '3s';
ALTER TABLE meter_usage_checkpoints DROP COLUMN IF EXISTS segment_end;
ALTER TABLE meter_usage_checkpoints DROP COLUMN IF EXISTS segment_start;
