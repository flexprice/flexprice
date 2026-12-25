-- migrate:up
--
-- Dunning email conversations.
--
--   1. Rename the old connections owner index, so the next file can build its replacement.
--   2. Create email_threads: one row per conversation about an invoice.
--   3. Extend email_logs, so every email in a conversation, sent or received, is one row.
--
-- Every new email_logs column is nullable or has a constant default, so no rows are rewritten.

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';


-- ── 1. connections: free the owner index name ───────────────────────────────────────────

DO $$
BEGIN
  IF to_regclass('idx_connections_owner_provider') IS NOT NULL
     AND to_regclass('idx_connections_owner_provider_old') IS NULL THEN
    ALTER INDEX idx_connections_owner_provider RENAME TO idx_connections_owner_provider_old;
  END IF;
END $$;


-- ── 2. email_threads ─────────────────────────────────────────────────────────────────────

CREATE TABLE IF NOT EXISTS "email_threads" (
  -- Base columns
  "id"                 varchar(50)  NOT NULL,
  "tenant_id"          varchar(50)  NOT NULL,
  "status"             varchar(20)  NOT NULL DEFAULT 'published',
  "created_at"         timestamptz  NOT NULL,
  "updated_at"         timestamptz  NOT NULL,
  "created_by"         varchar      NULL,
  "updated_by"         varchar      NULL,
  "environment_id"     varchar(50)  NULL     DEFAULT '',

  -- What the conversation is about (today always an invoice)
  "entity_type"        varchar(50)  NOT NULL,
  "entity_id"          varchar(50)  NOT NULL,

  -- Where it lives: the connected mailbox and the provider's own thread id
  "connection_id"      varchar(50)  NULL,
  -- The email provider (types.EmailProvider); today always 'nylas'
  "provider"           varchar(30)  NOT NULL,
  "provider_thread_id" varchar(255) NOT NULL,
  "subject"            text         NULL,

  -- Conversation state
  -- 'open', or 'closed' once the invoice is paid (types.EmailThreadStatus); a closed thread still records messages
  "thread_status"      varchar(30)  NOT NULL DEFAULT 'open',
  "last_message_at"    timestamptz  NULL,
  "awaiting_reply"     boolean      NOT NULL DEFAULT false,
  "last_exchange_at"   timestamptz  NULL,

  CONSTRAINT "email_threads_pkey" PRIMARY KEY ("id")
);

-- The table is new and empty, so plain (non-concurrent) index builds are instant.

-- An invoice's conversations. It has one or two, so they are sorted after the lookup.
CREATE INDEX IF NOT EXISTS "idx_email_threads_entity"
  ON "email_threads" ("tenant_id", "environment_id", "entity_type", "entity_id");

-- One row per provider thread in a mailbox, so a replayed webhook finds the existing thread.
CREATE UNIQUE INDEX IF NOT EXISTS "idx_email_threads_provider_thread"
  ON "email_threads" ("tenant_id", "environment_id", "connection_id", "provider_thread_id")
  WHERE connection_id IS NOT NULL AND ((status)::text = 'published'::text);


-- ── 3. email_logs: conversation columns ─────────────────────────────────────────────────

-- Guarded, since ADD COLUMN IF NOT EXISTS still fails on a deployment without the table.
DO $$
BEGIN
  IF to_regclass('email_logs') IS NOT NULL THEN
    ALTER TABLE "email_logs"
      -- 'outbound' (we or the merchant sent it) or 'inbound' (the customer sent it)
      ADD COLUMN IF NOT EXISTS "direction"             varchar(20)  NOT NULL DEFAULT 'outbound',
      -- The conversation and mailbox; both NULL for ordinary invoice emails
      ADD COLUMN IF NOT EXISTS "email_thread_id"       varchar(50)  NULL,
      ADD COLUMN IF NOT EXISTS "connection_id"         varchar(50)  NULL,
      -- The message itself
      ADD COLUMN IF NOT EXISTS "from_name"             varchar(320) NULL,
      ADD COLUMN IF NOT EXISTS "body_text"             text         NULL,
      ADD COLUMN IF NOT EXISTS "attachments"           jsonb        NULL,
      -- For a reply sent from the console: the inbound email_logs row it answers
      ADD COLUMN IF NOT EXISTS "answered_email_log_id" varchar(50)  NULL,
      -- When a queued email waiting out a provider rate limit may be tried again
      ADD COLUMN IF NOT EXISTS "next_attempt_at"                timestamptz  NULL,
      -- A sent email whose provider thread is not yet fully recorded, and the page of it to read next
      ADD COLUMN IF NOT EXISTS "pending_provider_thread_id"     varchar(255) NULL,
      ADD COLUMN IF NOT EXISTS "pending_provider_thread_cursor" text         NULL,
      -- Microsoft Graph message ids run past 100 characters; widening a varchar keeps its indexes
      ALTER COLUMN "provider_message_id" TYPE varchar(255);
  END IF;
END $$;


-- migrate:down
--
-- Destructive once conversations are stored: received emails, bodies, attachments and threads are
-- dropped, received rows left behind read as sent, and retry waits and unrecorded-thread marks are lost. Export them before rolling back.
-- provider_message_id stays varchar(255): narrowing it fails once a longer id is stored.
-- The old connections index gets its name back once 20261222110020's down has rebuilt it.

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

DO $$
BEGIN
  IF to_regclass('email_logs') IS NOT NULL THEN
    ALTER TABLE "email_logs"
      DROP COLUMN IF EXISTS "pending_provider_thread_cursor",
      DROP COLUMN IF EXISTS "pending_provider_thread_id",
      DROP COLUMN IF EXISTS "next_attempt_at",
      DROP COLUMN IF EXISTS "answered_email_log_id",
      DROP COLUMN IF EXISTS "attachments",
      DROP COLUMN IF EXISTS "body_text",
      DROP COLUMN IF EXISTS "from_name",
      DROP COLUMN IF EXISTS "connection_id",
      DROP COLUMN IF EXISTS "email_thread_id",
      DROP COLUMN IF EXISTS "direction";
  END IF;
END $$;

DROP TABLE IF EXISTS "email_threads";

DO $$
BEGIN
  IF to_regclass('idx_connections_owner_provider_old') IS NOT NULL
     AND to_regclass('idx_connections_owner_provider') IS NULL THEN
    ALTER INDEX idx_connections_owner_provider_old RENAME TO idx_connections_owner_provider;
  END IF;
END $$;
