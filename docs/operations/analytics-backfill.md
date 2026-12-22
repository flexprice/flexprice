# Activate usage analytics rollups

Deploy the PostgreSQL and ClickHouse migrations, Temporal cron worker and meter usage consumers before enabling a tenant. Drain old consumers. API and consumer pods must share a Redis namespace. The worker needs access to the same ClickHouse data, permission to create and drop staging tables and permission to replace daily partitions. Use one consistent ClickHouse endpoint for staging and replacement.

## Initial activation

1. POST the immutable mapping to `/analytics/rollup-config`. Record the config ID, version and `live_ingestion_from`. The cutover is 15 minutes after creation or restoration. Consumers expand rows ingested at or after it, and the MV processes those inserts normally.
2. Creation, restoration and repeated POSTs never start a workflow. Start at or after `live_ingestion_from` plus one hour. An earlier run fails immediately with `BackfillTooEarly` and the earliest UTC retry time. Use Temporal's Start Workflow action. Select workflow type `AnalyticsBackfillWorkflow`, task queue `cron` and workflow ID `analytics-backfill-<id>-<version>`. Supply only the tenant and environment. The worker reads the config ID, version and cutover from PostgreSQL.

   ```json
   {
     "TenantID": "tenant_example",
     "EnvironmentID": "env_example"
   }
   ```

   Monitor the parent workflow and its child in Temporal. The workflow processes each UTC event day in one activity. Each activity reads pre-cutover `meter_usage` in pages of 10,000. Each retry replays the whole day, preserving the original `ingested_at` for each version. It applies the current customer timezone and property mapping. Historical inserts carry `is_backfill=1` so the incremental MV skips them.
3. The parent finds the UTC dates of historical `local_day_start` values and starts `AnalyticsRollupRebuildWorkflow`. Each replacement covers one tenant, environment and UTC bucket date across all customers. The child aggregates **all** matching expanded rows with FINAL, including live usage. It verifies the staging table, replaces the partition and checks the published sums, counts and maxima by customer, meter, bucket and property slots.
4. After the rebuild succeeds, the parent marks the same config version complete. There is no separate check for missing live writes or missing expanded rows. GET the config to confirm `backfill_complete`. Until then, analytics reads canonical usage. Billing is unchanged.

## Timing and recovery

A UTC bucket date can contain local midnights nearly 24 hours apart. The child waits until 50 hours after the UTC date starts, allowing 24 hours for bucket starts, a 25-hour local day and one hour of grace. For example, a January 1 partition becomes eligible January 3 at 02:00 UTC. Old partitions proceed immediately. Future-dated rows can delay activation.

Grace reduces concurrent writes. A backdated insert can still race replacement. A verification mismatch retries the partition from a fresh snapshot. If the workflow fails, reads remain on canonical usage. Check customer timezones, missing expanded rows and ClickHouse errors before manually restarting the failed workflow with the same ID and input. Avoid starting a second run while one is active. Replays can temporarily increase storage and merge work. The rebuild reads `meter_usage_expanded FINAL` to select the latest version per key before replacing whole partitions.

The child accepts a Scope with TenantID, EnvironmentID, ConfigID, Version and Cutover, plus Days containing UTC midnight timestamps. It only rebuilds daily totals from expanded usage. Avoid overlapping runs for the same partitions. After a worker crash, check for orphaned analytics_rollup_stage_ tables before removing them. The manually started parent launches the child after expansion. Scheduled reconciliation, late-event routing and re-expansion after mapping or timezone changes remain future work.
