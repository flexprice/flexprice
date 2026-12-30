-- migrate:up
--
-- Extend email_logs, so every email in a conversation, sent or received, is one row.
-- Every new column is nullable or has a constant default, so no rows are rewritten.

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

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
-- Destructive once conversations are stored: received emails, bodies and attachments are dropped,
-- received rows left behind read as sent, and retry waits and unrecorded-thread marks are lost.
-- Export them before rolling back. provider_message_id stays varchar(255): narrowing it fails once
-- a longer id is stored.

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
