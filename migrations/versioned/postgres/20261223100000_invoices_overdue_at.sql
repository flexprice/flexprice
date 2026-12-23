-- migrate:up
-- When the overdue detector first saw the invoice past due and unpaid; set once, and the invoice.overdue event goes
-- out with it. A nullable column with no default only touches the catalog.
SET LOCAL lock_timeout = '3s';

DO $$
BEGIN
  IF to_regclass('invoices') IS NOT NULL THEN
    ALTER TABLE "invoices" ADD COLUMN IF NOT EXISTS "overdue_at" timestamptz NULL;
  END IF;
END $$;

-- migrate:down
SET LOCAL lock_timeout = '3s';

DO $$
BEGIN
  IF to_regclass('invoices') IS NOT NULL THEN
    ALTER TABLE "invoices" DROP COLUMN IF EXISTS "overdue_at";
  END IF;
END $$;
