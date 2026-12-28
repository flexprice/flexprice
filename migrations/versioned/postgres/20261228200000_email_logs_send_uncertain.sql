-- migrate:up
--
-- Mark a queued email an earlier attempt may have sent with a column rather than in metadata, so the console reply
-- sweeps filter on it without reading metadata. A constant default, so no rows are rewritten.

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

DO $$
BEGIN
  IF to_regclass('email_logs') IS NOT NULL THEN
    ALTER TABLE "email_logs"
      ADD COLUMN IF NOT EXISTS "send_uncertain" boolean NOT NULL DEFAULT false;
  END IF;
END $$;


-- migrate:down
--
-- A queued email marked uncertain reads as never attempted after this, so a retry may send it again under a new key.

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

DO $$
BEGIN
  IF to_regclass('email_logs') IS NOT NULL THEN
    ALTER TABLE "email_logs" DROP COLUMN IF EXISTS "send_uncertain";
  END IF;
END $$;
