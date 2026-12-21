-- migrate:up
-- Dunning Playbooks live on workflow_definitions: workflow_use_case separates them from general workflows,
-- position orders them (first match wins), is_default marks the locked catch-all and enabled switches one off.
-- Constant defaults are metadata-only in Postgres 11+.
SET LOCAL lock_timeout = '3s';

DO $$
BEGIN
  IF to_regclass('workflow_definitions') IS NOT NULL THEN
    ALTER TABLE "workflow_definitions"
      ADD COLUMN IF NOT EXISTS "workflow_use_case" character varying(50) NOT NULL DEFAULT 'automation',
      ADD COLUMN IF NOT EXISTS "position" bigint NOT NULL DEFAULT 0,
      ADD COLUMN IF NOT EXISTS "is_default" boolean NOT NULL DEFAULT false,
      ADD COLUMN IF NOT EXISTS "enabled" boolean NOT NULL DEFAULT true;
  END IF;
END $$;

-- migrate:down
SET LOCAL lock_timeout = '3s';

DO $$
BEGIN
  IF to_regclass('workflow_definitions') IS NOT NULL THEN
    ALTER TABLE "workflow_definitions"
      DROP COLUMN IF EXISTS "enabled",
      DROP COLUMN IF EXISTS "is_default",
      DROP COLUMN IF EXISTS "position",
      DROP COLUMN IF EXISTS "workflow_use_case";
  END IF;
END $$;
