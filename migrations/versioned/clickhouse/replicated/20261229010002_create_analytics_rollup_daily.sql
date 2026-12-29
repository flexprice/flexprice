-- migrate:up
CREATE TABLE IF NOT EXISTS flexprice.analytics_rollup_daily ON CLUSTER '{cluster}'
(
    tenant_id LowCardinality(String),
    environment_id LowCardinality(String),
    external_customer_id LowCardinality(String),
    bucket_start DateTime('UTC'),
    meter_id LowCardinality(String),
    property_1 LowCardinality(String) DEFAULT '',
    property_2 LowCardinality(String) DEFAULT '',
    property_3 LowCardinality(String) DEFAULT '',
    property_4 LowCardinality(String) DEFAULT '',
    property_5 LowCardinality(String) DEFAULT '',
    property_6 LowCardinality(String) DEFAULT '',
    property_7 LowCardinality(String) DEFAULT '',
    property_8 LowCardinality(String) DEFAULT '',
    quantity SimpleAggregateFunction(sum, Decimal(38, 15)),
    event_count SimpleAggregateFunction(sum, Int64),
    max_qty SimpleAggregateFunction(max, Decimal(38, 15))
)
ENGINE = ReplicatedAggregatingMergeTree('/clickhouse/tables/{installation}/{shard}/flexprice/analytics_rollup_daily', '{replica}')
PARTITION BY (tenant_id, environment_id, toYYYYMMDD(bucket_start))
PRIMARY KEY (tenant_id, environment_id, external_customer_id, meter_id, bucket_start)
ORDER BY (tenant_id, environment_id, external_customer_id, meter_id, bucket_start,
          property_1, property_2, property_3, property_4, property_5, property_6, property_7, property_8)
SETTINGS index_granularity = 8192;

-- migrate:down
-- Retain analytics objects during rollback. Disable ingestion through the rollup configuration.
