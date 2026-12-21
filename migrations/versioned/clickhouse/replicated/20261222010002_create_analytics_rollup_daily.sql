-- migrate:up
CREATE TABLE IF NOT EXISTS flexprice.analytics_rollup_daily ON CLUSTER '{cluster}'
(
    tenant_id LowCardinality(String),
    environment_id LowCardinality(String),
    external_customer_id LowCardinality(String),
    bucket_start DateTime('UTC'),
    meter_id LowCardinality(String),
    customer_tz LowCardinality(String),
    f1 LowCardinality(String) DEFAULT '',
    f2 LowCardinality(String) DEFAULT '',
    f3 LowCardinality(String) DEFAULT '',
    f4 LowCardinality(String) DEFAULT '',
    f5 LowCardinality(String) DEFAULT '',
    f6 LowCardinality(String) DEFAULT '',
    f7 LowCardinality(String) DEFAULT '',
    f8 LowCardinality(String) DEFAULT '',
    quantity SimpleAggregateFunction(sum, Decimal(38, 15)),
    event_count SimpleAggregateFunction(sum, Int64),
    max_qty SimpleAggregateFunction(max, Decimal(25, 15))
)
ENGINE = ReplicatedAggregatingMergeTree('/clickhouse/tables/{installation}/{shard}/flexprice/analytics_rollup_daily', '{replica}')
PARTITION BY (tenant_id, environment_id, toYYYYMMDD(bucket_start))
PRIMARY KEY (tenant_id, environment_id, external_customer_id, meter_id, bucket_start)
ORDER BY (tenant_id, environment_id, external_customer_id, meter_id, bucket_start,
          customer_tz, f1, f2, f3, f4, f5, f6, f7, f8)
SETTINGS index_granularity = 8192;

-- migrate:down
-- Retain analytics objects during rollback. Disable ingestion through the rollup configuration.
