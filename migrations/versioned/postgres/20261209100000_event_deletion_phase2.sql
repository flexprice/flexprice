-- migrate:up
SET lock_timeout = '3s';
SET statement_timeout = '30s';

ALTER TABLE "event_deletion_requests"
  ADD COLUMN IF NOT EXISTS "scope" jsonb NULL,
  ADD COLUMN IF NOT EXISTS "step" character varying(32) NULL,
  ADD COLUMN IF NOT EXISTS "manifest_rows" bigint NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS "manifest_events" bigint NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS "deleted_meter_usage_rows" bigint NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS "mutation_attempts" jsonb NULL,
  ADD COLUMN IF NOT EXISTS "last_error" character varying(64) NULL,
  ADD COLUMN IF NOT EXISTS "recheck" jsonb NULL;

-- migrate:down
SET lock_timeout = '3s';
SET statement_timeout = '30s';

ALTER TABLE "event_deletion_requests"
  DROP COLUMN IF EXISTS "scope",
  DROP COLUMN IF EXISTS "step",
  DROP COLUMN IF EXISTS "manifest_rows",
  DROP COLUMN IF EXISTS "manifest_events",
  DROP COLUMN IF EXISTS "deleted_meter_usage_rows",
  DROP COLUMN IF EXISTS "mutation_attempts",
  DROP COLUMN IF EXISTS "last_error",
  DROP COLUMN IF EXISTS "recheck";
