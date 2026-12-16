-- migrate:up
-- Markup percentage on a subscription, and on a subscription's marked-up price the plan or add-on price
-- version its amounts were computed from (overridden_price_id) and how (override_source).
-- Nullable, so existing rows need no backfill. The two price columns are set together, only on marked-up copies.
SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

ALTER TABLE "subscriptions" ADD COLUMN IF NOT EXISTS "markup_percent" decimal(10,2) NULL;
ALTER TABLE "prices" ADD COLUMN IF NOT EXISTS "overridden_price_id" varchar(50) NULL;
ALTER TABLE "prices" ADD COLUMN IF NOT EXISTS "override_source" varchar(50) NULL;

-- migrate:down
SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

ALTER TABLE "prices" DROP COLUMN IF EXISTS "override_source";
ALTER TABLE "prices" DROP COLUMN IF EXISTS "overridden_price_id";
ALTER TABLE "subscriptions" DROP COLUMN IF EXISTS "markup_percent";
