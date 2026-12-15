-- migrate:up
-- Each pause's proration_behavior decides whether its paused days are taken off the fixed charges,
-- and proration_credit_applied is set once its paused share of advance fixed charges is credited.
-- Constant defaults are metadata-only, so existing rows read as none and false without a rewrite.
SET lock_timeout = '3s';
SET statement_timeout = '30s';

ALTER TABLE "subscription_pauses" ADD COLUMN IF NOT EXISTS "proration_behavior" character varying(50) NOT NULL DEFAULT 'none';
ALTER TABLE "subscription_pauses" ADD COLUMN IF NOT EXISTS "proration_credit_applied" boolean NOT NULL DEFAULT false;

-- migrate:down
SET lock_timeout = '3s';
SET statement_timeout = '30s';

ALTER TABLE "subscription_pauses" DROP COLUMN IF EXISTS "proration_credit_applied";
ALTER TABLE "subscription_pauses" DROP COLUMN IF EXISTS "proration_behavior";
