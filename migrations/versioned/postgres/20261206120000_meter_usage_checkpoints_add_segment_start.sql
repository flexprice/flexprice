-- migrate:up
-- Step 1 of 3. Nullable with no default: metadata-only, but still takes ACCESS EXCLUSIVE briefly.
-- Existing period rows are one segment starting at their period start.
SET lock_timeout = '3s';
ALTER TABLE meter_usage_checkpoints ADD COLUMN IF NOT EXISTS segment_start timestamptz NULL;
UPDATE meter_usage_checkpoints SET segment_start = period_start
WHERE period_start IS NOT NULL AND segment_start IS NULL;

-- migrate:down
SET lock_timeout = '3s';
ALTER TABLE meter_usage_checkpoints DROP COLUMN IF EXISTS segment_start;
