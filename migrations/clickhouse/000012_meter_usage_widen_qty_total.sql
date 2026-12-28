-- Decimal(18, 8) cannot hold quantities above about 92.2 billion, e.g. usage metered in bytes.
-- alter_sync = 0 returns before existing parts are rewritten. Re-running is a no-op.
ALTER TABLE flexprice.meter_usage
    MODIFY COLUMN qty_total Decimal(38, 15) CODEC(ZSTD(1))
    SETTINGS alter_sync = 0;
