-- migrate:up
ALTER TABLE flexprice.analytics_rollup_daily MODIFY SETTING non_replicated_deduplication_window = 4096;

-- migrate:down
ALTER TABLE flexprice.analytics_rollup_daily RESET SETTING non_replicated_deduplication_window;
