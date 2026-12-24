-- migrate:up
-- Release the column-add lock before updating historical records.
DO $$
BEGIN
    IF to_regclass('usage_records') IS NOT NULL THEN
        UPDATE usage_records SET reporting_timestamp = period_end WHERE reporting_timestamp IS NULL;
        ALTER TABLE usage_records ALTER COLUMN reporting_timestamp SET NOT NULL;
    END IF;
END $$;

-- migrate:down
-- Clearing timestamps would change the identity of previously reported usage.
