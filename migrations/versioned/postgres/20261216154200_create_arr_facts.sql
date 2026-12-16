-- migrate:up
-- One row per (subscription_id, product_id) segment over which its annualized rate doesn't change.
SET lock_timeout = '3s';
SET statement_timeout = '30s';

CREATE TABLE IF NOT EXISTS "arr_facts" ("id" character varying(50) NOT NULL, "tenant_id" character varying(50) NOT NULL, "environment_id" character varying(50) NOT NULL, "customer_id" character varying(50) NOT NULL, "subscription_id" character varying(50) NOT NULL, "plan_id" character varying(50) NULL, "product_id" character varying(50) NOT NULL DEFAULT '', "segment_start" date NOT NULL, "segment_end" date NULL, "currency" character varying(10) NOT NULL, "gross_amount" numeric(38,9) NOT NULL, "discount_applied" numeric(38,9) NOT NULL, PRIMARY KEY ("id"));
CREATE UNIQUE INDEX IF NOT EXISTS "arr_facts_segment" ON "arr_facts" ("tenant_id", "environment_id", "subscription_id", "product_id", "segment_start");
CREATE INDEX IF NOT EXISTS "arr_facts_subscription" ON "arr_facts" ("tenant_id", "environment_id", "subscription_id");

-- migrate:down
DROP TABLE IF EXISTS "arr_facts";
