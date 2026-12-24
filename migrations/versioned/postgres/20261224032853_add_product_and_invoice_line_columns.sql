-- migrate:up
-- Nullable columns with no default only touch the catalog.
SET LOCAL lock_timeout = '3s';

DO $$
BEGIN
  IF to_regclass('features') IS NOT NULL THEN
    ALTER TABLE "features" ADD COLUMN IF NOT EXISTS "product_id" character varying(50) NULL;
  END IF;
  IF to_regclass('invoice_line_items') IS NOT NULL THEN
    ALTER TABLE "invoice_line_items" ADD COLUMN IF NOT EXISTS "product_id" character varying(50) NULL;
  END IF;
  IF to_regclass('journal_lines') IS NOT NULL THEN
    ALTER TABLE "journal_lines" ADD COLUMN IF NOT EXISTS "product_id" character varying(50) NULL, ADD COLUMN IF NOT EXISTS "invoice_line_item_id" character varying(50) NULL;
  END IF;
END $$;

-- migrate:down
SET LOCAL lock_timeout = '3s';

DO $$
BEGIN
  IF to_regclass('features') IS NOT NULL THEN
    ALTER TABLE "features" DROP COLUMN IF EXISTS "product_id";
  END IF;
  IF to_regclass('invoice_line_items') IS NOT NULL THEN
    ALTER TABLE "invoice_line_items" DROP COLUMN IF EXISTS "product_id";
  END IF;
  IF to_regclass('journal_lines') IS NOT NULL THEN
    ALTER TABLE "journal_lines" DROP COLUMN IF EXISTS "product_id", DROP COLUMN IF EXISTS "invoice_line_item_id";
  END IF;
END $$;
