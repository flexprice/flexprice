-- migrate:up
-- A meter's time-of-day filters with their history. A nullable column with no default only touches the catalog.
SET LOCAL lock_timeout = '3s';

DO $$
BEGIN
  IF to_regclass('meters') IS NOT NULL THEN
    ALTER TABLE "meters" ADD COLUMN IF NOT EXISTS "time_filters" jsonb NULL;
  END IF;
END
$$;

-- migrate:down
SET LOCAL lock_timeout = '3s';

ALTER TABLE IF EXISTS "meters" DROP COLUMN IF EXISTS "time_filters";
