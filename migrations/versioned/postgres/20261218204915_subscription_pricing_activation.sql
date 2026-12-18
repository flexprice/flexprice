-- migrate:up
SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';
DO $$
BEGIN
  IF to_regclass('subscriptions') IS NOT NULL THEN
    ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS pricing_activated_at timestamptz;
  END IF;
END $$;

-- migrate:down
SET LOCAL lock_timeout = '3s';
DO $$
BEGIN
  IF to_regclass('subscriptions') IS NOT NULL AND EXISTS (
    SELECT 1 FROM information_schema.columns
    WHERE table_schema = current_schema() AND table_name = 'subscriptions' AND column_name = 'pricing_activated_at'
  ) THEN
    LOCK TABLE subscriptions IN ACCESS EXCLUSIVE MODE;
    IF EXISTS (SELECT 1 FROM subscriptions WHERE pricing_activated_at IS NOT NULL) THEN
      RAISE EXCEPTION 'Preserve activated plan charge history before removing pricing_activated_at';
    END IF;
    ALTER TABLE subscriptions DROP COLUMN IF EXISTS pricing_activated_at;
  END IF;
END $$;
