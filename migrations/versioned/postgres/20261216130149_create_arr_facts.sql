-- migrate:up
-- One row per line segment over which a subscription line's or commitment's annualized rate doesn't change.
SET lock_timeout = '3s';
SET statement_timeout = '30s';

CREATE TABLE IF NOT EXISTS "arr_facts" ("id" text NOT NULL, "tenant_id" text NOT NULL, "environment_id" text NOT NULL, "customer_id" text NOT NULL, "subscription_id" text NOT NULL, "plan_id" text NULL, "product_id" text NULL, "line_type" text NOT NULL, "line_id" text NOT NULL, "seg_start" date NOT NULL, "seg_end" date NULL, "currency" text NOT NULL, "gross_arr" numeric(38,9) NOT NULL, "discount_arr" numeric(38,9) NOT NULL, PRIMARY KEY ("id"));
CREATE UNIQUE INDEX IF NOT EXISTS "arr_facts_segment" ON "arr_facts" ("tenant_id", "environment_id", "line_id", "seg_start");
CREATE INDEX IF NOT EXISTS "arr_facts_subscription" ON "arr_facts" ("tenant_id", "environment_id", "subscription_id");

-- migrate:down
DROP TABLE IF EXISTS "arr_facts";
