-- migrate:up
CREATE TABLE IF NOT EXISTS flexprice.meter_usage_expanded ON CLUSTER '{cluster}'
(
    tenant_id LowCardinality(String),
    environment_id LowCardinality(String),
    external_customer_id LowCardinality(String),
    timestamp DateTime('UTC') CODEC(DoubleDelta, ZSTD(1)),
    meter_id LowCardinality(String),
    id String CODEC(ZSTD(1)),
    ingested_at DateTime64(3, 'UTC'),
    local_day_start DateTime('UTC'),
    qty_total Decimal(38, 15),
    is_backfill UInt8 DEFAULT 0,
    property_1 LowCardinality(String) DEFAULT '',
    property_2 LowCardinality(String) DEFAULT '',
    property_3 LowCardinality(String) DEFAULT '',
    property_4 LowCardinality(String) DEFAULT '',
    property_5 LowCardinality(String) DEFAULT '',
    property_6 LowCardinality(String) DEFAULT '',
    property_7 LowCardinality(String) DEFAULT '',
    property_8 LowCardinality(String) DEFAULT ''
)
ENGINE = ReplicatedReplacingMergeTree('/clickhouse/tables/{installation}/{shard}/flexprice/meter_usage_expanded', '{replica}', ingested_at)
PARTITION BY toYYYYMMDD(timestamp)
PRIMARY KEY (tenant_id, environment_id, external_customer_id, timestamp, meter_id)
ORDER BY (tenant_id, environment_id, external_customer_id, timestamp, meter_id, id)
SETTINGS index_granularity = 8192;

-- migrate:down
-- Retain analytics objects during rollback. Disable ingestion through the rollup configuration.
