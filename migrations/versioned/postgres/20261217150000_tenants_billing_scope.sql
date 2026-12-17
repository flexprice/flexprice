-- migrate:up
-- Isolates tenants by deployment when multiple deployments share one database; NOT NULL DEFAULT '' is metadata-only in Postgres 11+.
SET LOCAL lock_timeout = '3s';

DO $$
BEGIN
  IF to_regclass('tenants') IS NOT NULL THEN
    ALTER TABLE "tenants" ADD COLUMN IF NOT EXISTS "billing_scope" character varying(64) NOT NULL DEFAULT '';
  END IF;
END $$;

-- migrate:down
SET LOCAL lock_timeout = '3s';

DO $$
BEGIN
  IF to_regclass('tenants') IS NOT NULL THEN
    ALTER TABLE "tenants" DROP COLUMN IF EXISTS "billing_scope";
  END IF;
END $$;
