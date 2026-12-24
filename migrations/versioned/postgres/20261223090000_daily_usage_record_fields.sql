-- migrate:up
-- Workers running the previous version omit the timestamp during a rolling deploy.
CREATE OR REPLACE FUNCTION usage_records_default_reporting_timestamp()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.reporting_timestamp := NEW.period_end;
    RETURN NEW;
END;
$$;

DO $$
BEGIN
    IF to_regclass('usage_records') IS NOT NULL THEN
        ALTER TABLE usage_records ADD COLUMN IF NOT EXISTS reporting_timestamp timestamptz;
        CREATE OR REPLACE TRIGGER usage_records_set_reporting_timestamp
            BEFORE INSERT ON usage_records FOR EACH ROW
            WHEN (NEW.reporting_timestamp IS NULL)
            EXECUTE FUNCTION usage_records_default_reporting_timestamp();
    END IF;
END $$;

-- migrate:down
-- Retain stored metering times and the default for older workers.
