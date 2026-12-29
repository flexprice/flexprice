-- migrate:up
--
-- Keep each thread's count of customer replies and the time of the latest on the thread, so the reminders board reads
-- them from email_threads instead of joining every thread's email_logs. Threads hold no customer replies before this
-- release records them, so the defaults are their true values and no rows are rewritten.

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

DO $$
BEGIN
  IF to_regclass('email_threads') IS NOT NULL THEN
    ALTER TABLE "email_threads"
      ADD COLUMN IF NOT EXISTS "reply_count"   bigint      NOT NULL DEFAULT 0,
      ADD COLUMN IF NOT EXISTS "last_reply_at" timestamptz NULL;
  END IF;
END $$;


-- migrate:down

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

DO $$
BEGIN
  IF to_regclass('email_threads') IS NOT NULL THEN
    ALTER TABLE "email_threads"
      DROP COLUMN IF EXISTS "last_reply_at",
      DROP COLUMN IF EXISTS "reply_count";
  END IF;
END $$;
