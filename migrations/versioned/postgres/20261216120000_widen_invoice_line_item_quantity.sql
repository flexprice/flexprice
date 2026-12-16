-- migrate:up
-- Token meters reach 10^12 units a month, past numeric(20,8); adjusted_entitlement_quantity is up to quantity. Raising
-- a numeric's precision at the same scale only touches the catalog (no table rewrite), and no index or view reads
-- either column.
SET LOCAL lock_timeout = '3s';

DO $$
BEGIN
  IF to_regclass('invoice_line_items') IS NOT NULL THEN
    ALTER TABLE "invoice_line_items"
      ALTER COLUMN "quantity" TYPE numeric(30,8),
      ALTER COLUMN "adjusted_entitlement_quantity" TYPE numeric(30,8);
  END IF;
END $$;

-- migrate:down
-- Fails if any value no longer fits numeric(20,8); narrowing would truncate billed usage, so it is left to fail.
SET LOCAL lock_timeout = '3s';

DO $$
BEGIN
  IF to_regclass('invoice_line_items') IS NOT NULL THEN
    ALTER TABLE "invoice_line_items"
      ALTER COLUMN "quantity" TYPE numeric(20,8),
      ALTER COLUMN "adjusted_entitlement_quantity" TYPE numeric(20,8);
  END IF;
END $$;
