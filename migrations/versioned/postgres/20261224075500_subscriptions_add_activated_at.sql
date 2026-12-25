-- migrate:up
-- When a subscription first became active, so an incomplete one that never paid can be told from a failed renewal.
SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

DO $$
BEGIN
  IF to_regclass('subscriptions') IS NOT NULL THEN
    ALTER TABLE "subscriptions" ADD COLUMN IF NOT EXISTS "activated_at" timestamptz NULL;
  END IF;
END $$;

-- migrate:down
SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

ALTER TABLE IF EXISTS "subscriptions" DROP COLUMN IF EXISTS "activated_at";
