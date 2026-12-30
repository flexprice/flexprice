-- migrate:up
-- An expression an event must satisfy to count towards the meter. A nullable column with no default only touches the catalog.
SET LOCAL lock_timeout = '3s';

DO $$
BEGIN
  IF to_regclass('meters') IS NOT NULL THEN
    ALTER TABLE "meters" ADD COLUMN IF NOT EXISTS "filter_expression" character varying(2048) NULL;
  END IF;
END
$$;

-- migrate:down
SET LOCAL lock_timeout = '3s';

ALTER TABLE IF EXISTS "meters" DROP COLUMN IF EXISTS "filter_expression";
