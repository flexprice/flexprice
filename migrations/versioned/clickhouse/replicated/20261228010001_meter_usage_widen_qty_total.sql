-- migrate:up
-- Decimal(18, 8) cannot hold quantities above about 92.2 billion, e.g. usage metered in bytes.
ALTER TABLE flexprice.meter_usage ON CLUSTER '{cluster}'
    MODIFY COLUMN qty_total Decimal(38, 15) CODEC(ZSTD(1))
    SETTINGS alter_sync = 0

-- migrate:down
-- Not reversed: narrowing fails on, or cuts, values stored after the widening.
