-- migrate:up
-- Dunning email conversations: the email_threads table, and email_logs columns that make each conversation email,
-- sent or received, one email_logs row. The ADD COLUMNs are nullable or carry a constant default, so nothing is
-- rewritten. The old connections owner index is renamed so the next file can build its replacement under its name.
SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

DO $$
BEGIN
  IF to_regclass('idx_connections_owner_provider') IS NOT NULL
     AND to_regclass('idx_connections_owner_provider_old') IS NULL THEN
    ALTER INDEX idx_connections_owner_provider RENAME TO idx_connections_owner_provider_old;
  END IF;
END $$;

CREATE TABLE IF NOT EXISTS "email_threads" (
  "id" varchar(50) NOT NULL,
  "tenant_id" varchar(50) NOT NULL,
  "status" varchar(20) NOT NULL DEFAULT 'published',
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "created_by" varchar NULL,
  "updated_by" varchar NULL,
  "environment_id" varchar(50) NULL DEFAULT '',
  "entity_type" varchar(50) NOT NULL,
  "entity_id" varchar(50) NOT NULL,
  "connection_id" varchar(50) NULL,
  "provider" varchar(30) NOT NULL,
  "provider_thread_id" varchar(255) NOT NULL,
  "subject" text NULL,
  "thread_status" varchar(30) NOT NULL DEFAULT 'open',
  "last_message_at" timestamptz NULL,
  "awaiting_reply" boolean NOT NULL DEFAULT false,
  "last_exchange_at" timestamptz NULL,
  CONSTRAINT "email_threads_pkey" PRIMARY KEY ("id")
);
-- A new, empty table: plain index builds are instant here.
CREATE INDEX IF NOT EXISTS "idx_email_threads_entity_activity"
  ON "email_threads" ("tenant_id", "environment_id", "entity_type", "entity_id", "last_message_at" DESC);
CREATE UNIQUE INDEX IF NOT EXISTS "idx_email_threads_provider_thread"
  ON "email_threads" ("tenant_id", "environment_id", "connection_id", "provider_thread_id")
  WHERE connection_id IS NOT NULL AND ((status)::text = 'published'::text);

-- Microsoft Graph message ids run past the old 100 characters; widening a varchar keeps its indexes.
ALTER TABLE "email_logs"
  ADD COLUMN IF NOT EXISTS "direction" varchar(20) NOT NULL DEFAULT 'outbound',
  ADD COLUMN IF NOT EXISTS "email_thread_id" varchar(50) NULL,
  ADD COLUMN IF NOT EXISTS "connection_id" varchar(50) NULL,
  ADD COLUMN IF NOT EXISTS "from_name" varchar(320) NULL,
  ADD COLUMN IF NOT EXISTS "body_text" text NULL,
  ADD COLUMN IF NOT EXISTS "attachments" jsonb NULL,
  ADD COLUMN IF NOT EXISTS "answered_email_log_id" varchar(50) NULL,
  ALTER COLUMN "provider_message_id" TYPE varchar(255);

-- migrate:down
-- provider_message_id stays varchar(255): narrowing it fails once a longer id is stored. The old connections index
-- gets its name back only if it still exists, that is when 20261222100020 never dropped it.
SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

ALTER TABLE "email_logs"
  DROP COLUMN IF EXISTS "answered_email_log_id",
  DROP COLUMN IF EXISTS "attachments",
  DROP COLUMN IF EXISTS "body_text",
  DROP COLUMN IF EXISTS "from_name",
  DROP COLUMN IF EXISTS "connection_id",
  DROP COLUMN IF EXISTS "email_thread_id",
  DROP COLUMN IF EXISTS "direction";

DROP TABLE IF EXISTS "email_threads";

DO $$
BEGIN
  IF to_regclass('idx_connections_owner_provider_old') IS NOT NULL
     AND to_regclass('idx_connections_owner_provider') IS NULL THEN
    ALTER INDEX idx_connections_owner_provider_old RENAME TO idx_connections_owner_provider;
  END IF;
END $$;
