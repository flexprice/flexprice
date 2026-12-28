-- migrate:up
-- The next migration backfills existing rows before enforcing NOT NULL.
DO $$
BEGIN
    IF to_regclass('usage_records') IS NOT NULL THEN
        ALTER TABLE usage_records ADD COLUMN IF NOT EXISTS reporting_timestamp timestamptz;
    END IF;
END $$;

-- migrate:down
-- Retain stored metering times so retries keep their original identity.
