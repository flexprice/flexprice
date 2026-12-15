-- migrate:up
-- What matching suggests for a pending bank line: one entry per suggestion type, the latest run's. A nullable column
-- with no default only touches the catalog.
SET LOCAL lock_timeout = '3s';

ALTER TABLE "bank_transactions" ADD COLUMN IF NOT EXISTS "suggestions" jsonb NULL;

-- migrate:down
SET LOCAL lock_timeout = '3s';

ALTER TABLE "bank_transactions" DROP COLUMN IF EXISTS "suggestions";
