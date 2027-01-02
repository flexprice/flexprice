-- migrate:up
CREATE MATERIALIZED VIEW IF NOT EXISTS flexprice.mv_meter_usage_expanded_to_daily ON CLUSTER '{cluster}'
TO flexprice.analytics_rollup_daily AS
SELECT tenant_id, environment_id, external_customer_id,
       local_day_start AS bucket_start, meter_id,
       property_1, property_2, property_3, property_4, property_5, property_6, property_7, property_8,
       sum(toDecimal128(qty_total, 15)) AS quantity,
       toInt64(count()) AS event_count, max(qty_total) AS max_qty
FROM flexprice.meter_usage_expanded
WHERE is_backfill = 0
GROUP BY tenant_id, environment_id, external_customer_id, local_day_start,
         meter_id, property_1, property_2, property_3, property_4, property_5, property_6, property_7, property_8;

-- migrate:down
-- Retain analytics objects during rollback. Disable ingestion through the rollup configuration.
