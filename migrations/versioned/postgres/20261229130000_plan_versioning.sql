-- migrate:up
SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

CREATE TABLE IF NOT EXISTS "plan_versions" ("id" character varying(50) NOT NULL, "tenant_id" character varying(50) NOT NULL, "status" character varying(20) NOT NULL DEFAULT 'published', "created_at" timestamptz NOT NULL, "updated_at" timestamptz NOT NULL, "created_by" character varying NULL, "updated_by" character varying NULL, "environment_id" character varying(50) NULL DEFAULT '', "plan_id" character varying(50) NOT NULL, "version" bigint NOT NULL, "audience" character varying(20) NOT NULL, "price_sequence" bigint NOT NULL, "published_at" timestamptz NOT NULL, "published_by" character varying(50) NULL, PRIMARY KEY ("id"));

CREATE UNIQUE INDEX IF NOT EXISTS "planversion_tenant_id_environment_id_plan_id_version" ON "plan_versions" ("tenant_id", "environment_id", "plan_id", "version");

DO $$
BEGIN
  IF to_regclass('plans') IS NOT NULL THEN
    ALTER TABLE plans ADD COLUMN IF NOT EXISTS "version" bigint NOT NULL DEFAULT '0';
  END IF;
  IF to_regclass('subscriptions') IS NOT NULL THEN
    ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS "plan_version" bigint NOT NULL DEFAULT '0';
  END IF;
END $$;

-- migrate:down
SET LOCAL lock_timeout = '3s';
DO $$
BEGIN
  IF to_regclass('subscriptions') IS NOT NULL THEN
    ALTER TABLE subscriptions DROP COLUMN IF EXISTS "plan_version";
  END IF;
  IF to_regclass('plans') IS NOT NULL THEN
    ALTER TABLE plans DROP COLUMN IF EXISTS "version";
  END IF;
END $$;
DROP TABLE IF EXISTS "plan_versions";
