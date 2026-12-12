-- migrate:up
-- Each customer's checkpointed usage per meter and UTC day. The old period rows and their watermarks are
-- replaced: the watermarks are deleted so each customer's next active hour checkpoints them from their period start.
SET lock_timeout = '3s';
SET statement_timeout = '30s';

CREATE TABLE IF NOT EXISTS "meter_usage_daily_rollup" ("id" character varying(50) NOT NULL, "tenant_id" character varying(50) NOT NULL, "status" character varying(20) NOT NULL DEFAULT 'published', "created_at" timestamptz NOT NULL, "updated_at" timestamptz NOT NULL, "created_by" character varying NULL, "updated_by" character varying NULL, "environment_id" character varying(50) NULL DEFAULT '', "customer_id" character varying(50) NOT NULL, "meter_id" character varying(50) NOT NULL, "aggregation_type" character varying(50) NOT NULL, "start_time" timestamptz NOT NULL, "end_time" timestamptz NOT NULL, "total" numeric(34,15) NOT NULL, PRIMARY KEY ("id"));
CREATE UNIQUE INDEX IF NOT EXISTS "meterusagedailyrollup_customer_meter_start" ON "meter_usage_daily_rollup" ("tenant_id", "environment_id", "customer_id", "meter_id", "start_time");
DELETE FROM meter_usage_checkpoint_watermarks;

-- migrate:down
DROP TABLE IF EXISTS "meter_usage_daily_rollup";
