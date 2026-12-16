-- migrate:up
-- Product that the commitment's true-up line is billed under. A nullable column with no default only touches the catalog.
SET LOCAL lock_timeout = '3s';

DO $$
BEGIN
  IF to_regclass('commitments') IS NOT NULL THEN
    ALTER TABLE "commitments" ADD COLUMN IF NOT EXISTS "product_id" character varying(50) NULL;
  END IF;
END $$;

-- migrate:down
SET LOCAL lock_timeout = '3s';

DO $$
BEGIN
  IF to_regclass('commitments') IS NOT NULL THEN
    ALTER TABLE "commitments" DROP COLUMN IF EXISTS "product_id";
  END IF;
END $$;
