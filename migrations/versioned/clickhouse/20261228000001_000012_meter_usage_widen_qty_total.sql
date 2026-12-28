-- migrate:up
-- Mirrors migrations/clickhouse/000012.
ALTER TABLE flexprice.meter_usage
    MODIFY COLUMN qty_total Decimal(38, 15) CODEC(ZSTD(1))
    SETTINGS alter_sync = 0

-- migrate:down
-- Not reversed: narrowing fails on, or cuts, values stored after the widening.
