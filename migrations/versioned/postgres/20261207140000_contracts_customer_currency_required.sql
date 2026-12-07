-- migrate:up
SET lock_timeout = '3s';
SET statement_timeout = '30s';

-- Contracts need a customer and currency again; skipped where a draft without them remains.
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM "contracts" WHERE "customer_id" IS NULL) THEN
    ALTER TABLE "contracts" ALTER COLUMN "customer_id" SET NOT NULL;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM "contracts" WHERE "currency" IS NULL) THEN
    ALTER TABLE "contracts" ALTER COLUMN "currency" SET NOT NULL;
  END IF;
END $$;

-- migrate:down
SET lock_timeout = '3s';
SET statement_timeout = '30s';

ALTER TABLE "contracts" ALTER COLUMN "customer_id" DROP NOT NULL;
ALTER TABLE "contracts" ALTER COLUMN "currency" DROP NOT NULL;
