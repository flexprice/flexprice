# Activate usage analytics rollups

Deploy the PostgreSQL and ClickHouse migrations, the Temporal cron worker, and all meter usage consumers before enabling the API for a tenant. Verify that the consumer and worker use the same ClickHouse data and that API and consumer pods share the same Redis namespace. Wait for old consumers to drain. Do not run old and new consumers across the cutover.

## Activation

1. POST the tenant and environment's immutable property mapping to `/analytics/rollup-config`. Record the returned `id`, `version` and `live_ingestion_from`. The cutover is about 15 minutes after creation or restoration. Existing configs without a cutover require archival and restoration with the original mapping.
2. Monitor Temporal workflow `analytics-backfill-<id>-<version>` on the `cron` queue. Consumers keep writing canonical usage. Only rows with `ingested_at >= live_ingestion_from` take the live expanded write path. The workflow waits two more minutes for in-flight inserts, then copies earlier rows in UTC event-day order. Late events retain their original customer-local day. Historical expansion uses the customer's current timezone.
3. GET the config. Until `backfill_complete` is true, analytics uses canonical usage. The worker compares event identities, versions and quantities through a fixed watermark one minute behind the start of verification. It also checks the daily sums, counts and maxima against expanded rows by customer, meter, local day and property slots. No billing read path changes.

## Recovery

If workflow startup fails after PostgreSQL commits, repeat the same POST. An active workflow keeps its ID. A failed workflow can restart with the same cutover. Activity retries resume at the last acknowledged page. A new run scans again and skips replacement keys already present in expanded usage.

Both live and historical inserts feed the incremental view. The worker uses a deterministic block token and synchronous inserts. Standalone tables retain 4,096 deduplication entries. For replicated tables check the configured block and time windows against peak insert rates across tenants. Retention is finite. A retry after an ambiguous insert still checks the expanded keys.

If a check fails, reads stay on canonical usage. Inspect the failing day in Temporal. Concurrent writes can cause a transient mismatch. After retries are exhausted, compare the scoped canonical and expanded rows using `FINAL`, then compare expanded usage with the daily table for the affected bucket dates. Resolve missing customers or timezone issues before restarting. Replaying an already expanded row cannot safely repair a missing or duplicate MV contribution. Leave reads on canonical usage until that aggregate has been repaired and verified. This workflow does not replace live partitions or run recurring reconciliation.
