-- migrate:up
-- When a subscription last changed plan. Nullable, so existing rows need no backfill.
SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';
DO $$
BEGIN
  IF to_regclass('subscriptions') IS NOT NULL THEN
    ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS plan_started_at timestamptz NULL;
  END IF;
END $$;

-- migrate:down
SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';
DO $$
BEGIN
  IF to_regclass('subscriptions') IS NOT NULL AND EXISTS (
    SELECT 1 FROM information_schema.columns
    WHERE table_schema = current_schema() AND table_name = 'subscriptions' AND column_name = 'plan_started_at'
  ) THEN
    LOCK TABLE subscriptions IN ACCESS EXCLUSIVE MODE;
    IF EXISTS (SELECT 1 FROM subscriptions WHERE pricing_mode = 'latest' AND plan_started_at IS NOT NULL) THEN
      RAISE EXCEPTION 'Latest subscriptions that changed plan would bill their whole life on the new plan without plan_started_at';
    END IF;
    ALTER TABLE subscriptions DROP COLUMN plan_started_at;
  END IF;
END $$;
