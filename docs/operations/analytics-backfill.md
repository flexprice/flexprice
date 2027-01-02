# Activate usage analytics rollups

Deploy the PostgreSQL and ClickHouse migrations, Temporal cron worker and meter usage consumers before enabling a tenant. Drain old consumers. API and consumer pods must share a Redis namespace. The worker needs access to the same ClickHouse data, permission to create and drop staging tables and permission to replace daily partitions. Use one consistent ClickHouse endpoint for staging and replacement.

## Initial activation

1. POST the immutable mapping to `/analytics/rollup-config`. Record the config ID, version and `live_ingestion_from`. The cutover is 15 minutes after creation or restoration. Consumers expand rows ingested at or after it, and the MV processes those inserts normally.
2. Creation, restoration and repeated POSTs never start a workflow. Start at or after `live_ingestion_from` plus 30 minutes. An earlier run fails immediately with `BackfillTooEarly` and the earliest UTC retry time. Use Temporal's Start Workflow action. Select workflow type `AnalyticsBackfillWorkflow`, task queue `cron` and workflow ID `analytics-backfill-<id>-<version>`. Supply only the tenant and environment. The worker reads the config ID, version and cutover from PostgreSQL.

   ```json
   {
     "TenantID": "tenant_example",
     "EnvironmentID": "env_example"
   }
   ```

   If `backfill_complete` is already true, the parent exits successfully without processing any days. Otherwise, monitor the parent workflow and its child in Temporal. The workflow processes each UTC event day in one activity. Each activity reads pre-cutover `meter_usage` in pages of 10,000. Each retry replays the whole day, preserving the original `ingested_at` for each version. It applies the current customer timezone and property mapping. Historical inserts carry `is_backfill=1` so the incremental MV skips them.
3. The parent finds the UTC dates of historical `local_day_start` values and starts `AnalyticsRollupRebuildWorkflow`. Each replacement covers one tenant, environment and UTC bucket date across all customers. The child aggregates **all** matching expanded rows with FINAL, including live usage. It replaces the partition and then checks the published sums, counts and maxima by customer, meter, bucket and property slots.
4. After successful expansion and partition rebuilds, the parent marks the original config version complete. Check that `backfill_complete` is true before relying on rollups. Failed writes and rebuilds retry in Temporal. If retries are exhausted, activation stops. Search for `expanded usage backfill page failed` or `daily rollup partition rebuild failed` using the config ID and date. Billing is unchanged.

## Recovery after activation

The workflow selects UTC partition dates from `meter_usage_expanded` rows marked `is_backfill = 1`, including earlier attempts. Reactivation uses the same rule. If a timezone change moves all events out of a previously published partition, its stale totals can remain. Correct the old partition separately before enabling rollup reads.

Forced replacements bypass the additive view. Ingestion failures and timezone changes do not automatically suspend rollup reads. For missing post-cutover rows, disable the mapping, restore the same slots, then run the workflow with the new cutover. Repeating a run with the old cutover only copies pre-cutover rows. Activation does not compare every event against canonical usage. Silent gaps and duplicate live deliveries can affect totals until reconciliation.

## Timing and recovery

A UTC bucket date can contain local midnights nearly 24 hours apart. Rebuilding and verification both scan 48 hours of event timestamps from UTC midnight, assuming a 24-hour local day. If a longer local day extends beyond this window, both queries miss the same events. The child waits 49 hours from UTC midnight, including one hour of grace. For example, a January 1 partition becomes eligible January 3 at 01:00 UTC. Old partitions proceed immediately. Future-dated rows can delay activation.

Grace reduces concurrent writes. A backdated insert can still race replacement. A verification mismatch retries the partition from a fresh snapshot. If the workflow fails, reads remain on canonical usage. Check customer timezones, missing expanded rows and ClickHouse errors before manually restarting the failed workflow with the same ID and input. Avoid starting a second run while one is active. Replays can temporarily increase storage and merge work. The rebuild reads `meter_usage_expanded FINAL` to select the latest version per key before replacing whole partitions.

The child accepts a Scope with TenantID, EnvironmentID, ConfigID, Version and Cutover, plus Days containing UTC midnight timestamps. It only rebuilds daily totals from expanded usage. Avoid overlapping runs for the same partitions. After a worker crash, check for orphaned analytics_rollup_stage_ tables before removing them. The manually started parent launches the child after expansion. Scheduled reconciliation and dedicated late-event routing remain future work.
