-- migrate:up
DO $$
BEGIN
    IF to_regclass('usage_records') IS NOT NULL THEN
        ALTER TABLE usage_records
            ADD COLUMN IF NOT EXISTS usage_policy varchar(50) NOT NULL DEFAULT 'STANDARD',
            ADD COLUMN IF NOT EXISTS cumulative_amount numeric(20,8) NOT NULL DEFAULT 0;
    END IF;
END $$;

-- migrate:down
-- Preserve billing history. Older versions ignore the extra columns.
