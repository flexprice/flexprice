-- migrate:up
--
-- Drop last_message_at and last_exchange_at: threads are ordered by their own messages, and an invoice awaits a reply
-- when any of its threads does, so nothing reads either column.

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

DO $$
BEGIN
  IF to_regclass('email_threads') IS NOT NULL THEN
    ALTER TABLE "email_threads"
      DROP COLUMN IF EXISTS "last_message_at",
      DROP COLUMN IF EXISTS "last_exchange_at";
  END IF;
END $$;


-- migrate:down

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

DO $$
BEGIN
  IF to_regclass('email_threads') IS NOT NULL THEN
    ALTER TABLE "email_threads"
      ADD COLUMN IF NOT EXISTS "last_message_at"  timestamptz NULL,
      ADD COLUMN IF NOT EXISTS "last_exchange_at" timestamptz NULL;
  END IF;
END $$;
