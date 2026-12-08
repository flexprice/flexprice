-- migrate:up
-- Markup percentage on a subscription, and the plan price a subscription's marked-up price was made from.
-- Nullable, so existing rows need no backfill.
SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

ALTER TABLE "subscriptions" ADD COLUMN IF NOT EXISTS "markup_percent" decimal(10,2) NULL;
ALTER TABLE "prices" ADD COLUMN IF NOT EXISTS "markup_source_price_id" varchar(50) NULL;

-- migrate:down
SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

ALTER TABLE "prices" DROP COLUMN IF EXISTS "markup_source_price_id";
ALTER TABLE "subscriptions" DROP COLUMN IF EXISTS "markup_percent";
