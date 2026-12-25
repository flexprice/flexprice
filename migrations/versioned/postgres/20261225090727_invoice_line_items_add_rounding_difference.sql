-- migrate:up
-- A fixed charge's exact amount minus what its line billed, so later invoices can bill the cents rounding lost.
SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

DO $$
BEGIN
  IF to_regclass('invoice_line_items') IS NOT NULL THEN
    ALTER TABLE "invoice_line_items" ADD COLUMN IF NOT EXISTS "rounding_difference" numeric(25,15) NULL;
  END IF;
END $$;

-- migrate:down
SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

ALTER TABLE IF EXISTS "invoice_line_items" DROP COLUMN IF EXISTS "rounding_difference";
