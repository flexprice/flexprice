-- migrate:up
SET lock_timeout = '3s';
SET statement_timeout = '30s';

ALTER TABLE "event_deletion_requests"
  ADD COLUMN IF NOT EXISTS "scope" jsonb NULL,
  ADD COLUMN IF NOT EXISTS "step" character varying(32) NULL,
  ADD COLUMN IF NOT EXISTS "claimed_at" timestamptz NULL,
  ADD COLUMN IF NOT EXISTS "manifest_recorded_at" timestamptz NULL,
  ADD COLUMN IF NOT EXISTS "verified_at" timestamptz NULL,
  ADD COLUMN IF NOT EXISTS "rechecked_at" timestamptz NULL,
  ADD COLUMN IF NOT EXISTS "manifest_rows" bigint NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS "deleted_events" bigint NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS "deleted_meter_usage_rows" bigint NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS "mutation_attempts" jsonb NULL,
  ADD COLUMN IF NOT EXISTS "attempts" bigint NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS "last_error" character varying(64) NULL,
  ADD COLUMN IF NOT EXISTS "recheck_survivors" bigint NULL,
  ADD COLUMN IF NOT EXISTS "recheck_reingested" bigint NULL;

-- migrate:down
SET lock_timeout = '3s';
SET statement_timeout = '30s';

ALTER TABLE "event_deletion_requests"
  DROP COLUMN IF EXISTS "scope",
  DROP COLUMN IF EXISTS "step",
  DROP COLUMN IF EXISTS "claimed_at",
  DROP COLUMN IF EXISTS "manifest_recorded_at",
  DROP COLUMN IF EXISTS "verified_at",
  DROP COLUMN IF EXISTS "rechecked_at",
  DROP COLUMN IF EXISTS "manifest_rows",
  DROP COLUMN IF EXISTS "deleted_events",
  DROP COLUMN IF EXISTS "deleted_meter_usage_rows",
  DROP COLUMN IF EXISTS "mutation_attempts",
  DROP COLUMN IF EXISTS "attempts",
  DROP COLUMN IF EXISTS "last_error",
  DROP COLUMN IF EXISTS "recheck_survivors",
  DROP COLUMN IF EXISTS "recheck_reingested";
