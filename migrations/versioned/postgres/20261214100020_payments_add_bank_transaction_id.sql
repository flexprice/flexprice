-- migrate:up
-- The link from a payment back to the bank line that wrote it. A nullable column with no default only touches the catalog.
SET LOCAL lock_timeout = '3s';

DO $$
BEGIN
  IF to_regclass('payments') IS NOT NULL THEN
    ALTER TABLE "payments" ADD COLUMN IF NOT EXISTS "bank_transaction_id" varchar(50) NULL;
  END IF;
END $$;

-- migrate:down
SET LOCAL lock_timeout = '3s';

DO $$
BEGIN
  IF to_regclass('payments') IS NOT NULL THEN
    ALTER TABLE "payments" DROP COLUMN IF EXISTS "bank_transaction_id";
  END IF;
END $$;
