-- migrate:up
ALTER TABLE flexprice.meter_usage_expanded MODIFY SETTING non_replicated_deduplication_window = 4096;

-- migrate:down
ALTER TABLE flexprice.meter_usage_expanded RESET SETTING non_replicated_deduplication_window;
