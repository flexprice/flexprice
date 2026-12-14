# FLE-2889: send one export to several destinations

Linear: https://linear.app/flexprice/issue/FLE-2889 (parent FLE-2285). Scheduled exports are live on staging and prod.

## Why

Today an export writes to one destination: one storage connection, or Flexprice-hosted storage when it has none. To get the same data into two buckets, or into S3 and GCS, a user creates one export per destination. Each of those runs the same report again and can drift from the others (different windows, different settings). One export should build its file once per run and deliver it to every destination it lists.

## Goals

- An export holds a list of destinations. Each run builds the file once and uploads that same file to every destination, in the same workflow.
- Each run records a delivery result per destination, next to the existing email deliveries.
- Portal: create and edit use one searchable multi-select of the tenant's configured connections. Each picked connection gets its own bucket, region and prefix fields.
- Existing single-destination exports, API clients and in-flight workflows keep working.

## Non-goals

- No new connection form in the portal (no GCS form). Any connection type the backend supports for exports shows up in the picker automatically.
- Customer-owned GCS. Exports to customer GCS are refused today (`custom GCS storage is not supported`); lifting that is its own ticket. The picker surfaces GCS once it ships.
- Flexprice-managed connections (`SyncConfig.Storage.IsFlexpriceManaged`) are not offered in the picker. No prod export uses one (checked 2026-12-14); existing rows keep working through the legacy fallback.
- Connections do not change. They stay credentials only.
- No per-destination schedule, data type, filter, compression or metadata columns. Those shape the file and stay per export.
- Flexprice-hosted storage is not a pickable destination next to customer buckets. It stays the fallback for an export with no destinations (FLE-2285 decision).

## Anti-goals

- Running the report once per destination. That costs N ClickHouse queries and lets destinations receive different data.
- A failing destination marking the whole run failed when other destinations got the file.
- A deleted connection silently rerouting an export's data to Flexprice storage.

## Decided

| Topic | Decision |
|---|---|
| Where bucket/prefix live | On the export, per destination. Connection stays credentials only. |
| Storage of the list | JSON `destinations` column on `scheduled_tasks` (like `email_config`). No new table. |
| Report execution | Once per run; the same workflow uploads the one file to each destination. |
| Run status on partial failure | `completed` if at least one destination got the file. Each destination's result is in the run's deliveries. |
| Connection delete | Removes that connection's destinations from every export using it; those exports keep sending to the rest. An export left with none is disabled, its schedule paused, and runs refused. |
| Transient upload failure | No extra retry. A failed destination misses that run's file; the next run delivers as usual. |
| Customer GCS | Out of scope; separate ticket. |
| Portal picker | Searchable multi-select of configured connections, same on create and edit. |

## Approaches considered

**Destination storage**
- **A. JSON `destinations` column on `scheduled_tasks` (picked).** Same pattern as `email_config`. Delete-by-connection uses a tenant-scoped `destinations @> '[{"connection_id": "..."}]'` query. No new table, repository or activity-log onboarding. Picked as simpler.
- B. `export_destinations` table. Clean joins and an index by connection, but a new table, repo, ent schema, activity-log registration and two-table writes. Only pays off if destinations get their own lifecycle.

**Fan-out mechanics**
- **One activity writes the file once and uploads it to each destination (picked).** `streamToStorage` already stages the CSV to a temp file before upload, so the file is on local disk; the upload loop reads it N times.
- Upload to a first destination, then copy from it in per-destination activities. Gives per-destination Temporal retries, but needs a read-back (`Storage.Download` returns `[]byte`, so whole file in memory) and a primary that may itself be the failed one.
- Run the export once per destination. Rejected (anti-goal).

## Design

Revised 2026-12-14 after an independent code review against `up/develop`. Line references are to that ref.

### Data model and the mirror invariant

New type in `internal/types/scheduled_task.go`:

```go
type ExportDestination struct {
    ConnectionID string           `json:"connection_id"`
    Bucket       string           `json:"bucket"`
    Region       string           `json:"region,omitempty"`
    KeyPrefix    string           `json:"key_prefix,omitempty"`
    Encryption   S3EncryptionType `json:"encryption,omitempty"`
    EndpointURL  string           `json:"endpoint_url,omitempty"`
    UsePathStyle bool             `json:"use_path_style,omitempty"`
    Provider     SecretProvider   `json:"provider,omitempty"` // server-set from the connection; client value ignored
}
```

Ent: `field.JSON("destinations", []types.ExportDestination{}).Optional()` on `ent/schema/scheduledtask.go`. NULL and `[]` mean different things:

| `destinations` | `connection_id` | Meaning |
|---|---|---|
| NULL | any | Not migrated: legacy single destination from `connection_id` + `job_config` (also Flexprice-managed connections, which stay on this path). |
| `[d1..dn]` | `d1.ConnectionID` | Multi-destination. |
| `[]` | `""` | Flexprice-hosted (user removed every destination). |
| `[]` | deleted connection id | Orphaned by connection delete: disabled, refuses to run (see Connection delete). |

**Mirror invariant:** every write that sets `destinations` also sets `connection_id` and the storage fields of `job_config` from the first destination, or, when going to zero by user edit, `connection_id = ""` and `job_config` from `flexpriceJobConfig`. So `IsManagedCopy()` (`ConnectionID == ""`, `domain/scheduledtask/model.go:33`) stays correct, old pods and in-flight workflows see a valid single destination, and the mirrored response fields stay meaningful. One helper owns this: `(*ScheduledTask).SetDestinations(dests []types.ExportDestination, flexprice *types.S3JobConfig)`.

`(*ScheduledTask).ResolvedDestinations() []types.ExportDestination`: `destinations` when non-nil; else one destination synthesised from `connection_id` + `job_config` when `connection_id != ""`; else empty.

Validation (create and edit):
- Each `connection_id` exists in tenant + environment, is published, is customer storage (`IsFlexpriceManaged` false), and is `s3` (customer GCS stays refused, `scheduled_task_export.go`). `Provider` is set from the connection.
- `bucket` required; the existing `S3JobConfig.Validate` rules (endpoint URL etc.) apply per destination.
- Duplicates rejected across all destinations by `(endpoint_url, bucket, key_prefix)`, so two connections cannot write the same key.
- At most 10 destinations.
- Write probe (`ValidateConnection` + `ValidateWrite`) runs per destination on create, and on edit only for new or changed destinations.
- Legacy request shape on a Flexprice-managed connection keeps today's `connectionJobConfig` path and leaves `destinations` NULL.

### Migration and rollout

1. Versioned SQL migration (`migrations/versioned/postgres/<ts>_scheduled_tasks_destinations.sql`, via `make generate-migration`) adds the nullable JSONB column.
2. Backfill in the same migration: rows with `connection_id <> ''` whose connection is not Flexprice-managed get a one-entry `destinations` from `connection_id` + `job_config` storage fields + the connection's `provider_type`. Managed-connection rows and rows with no connection stay NULL. `scheduled_tasks` is not in the activity-log registry, so plain SQL is fine.
   Prod (read-only, 2026-12-14): us-west1 10 connections / 12 exports, nane2 1 / 1, ap-south-1 67 / 176; no managed-connection exports. us-west1 has 1 customer GCS connection with 2 live exports despite the create-time guard: backfill them as-is (provider `gcs`) so they keep running; editing them will be refused until GCS ships.
3. Rollout flag `exports.multi_destination_enabled` (config, default false). Off: API rejects more than one destination; reads and runs use the new code paths. Turn on only after every API and worker pod runs the new binary, because an old pod's `DeleteConnection` matches only `connection_id` and archives whole exports, and because an old worker does not register `ExportDataToDestinations`; the workflow schedules it only for tasks with more than one destination, which the flag gates.
4. Dropping `connection_id` and legacy `job_config` storage fields: follow-up ticket, after a release with no legacy reads.

### API

- `CreateScheduledTaskRequest.Destinations []types.ExportDestination`. Legacy `connection_id` + `job_config` storage fields still accepted and mapped to one destination (managed connections: legacy path). Sending both forms is a validation error.
- `UpdateScheduledTaskRequest.Destinations *[]types.ExportDestination`: absent keeps, `[]` goes to Flexprice-hosted, list replaces. `Validate` counts it as an update field. Saved through `UpdateSettings` (compare-and-set, `repository/ent/scheduledtask.go:165`) with an explicit set (including clear), since `Create`/`Update` only set JSON when non-nil.
- Responses: `destinations` (resolved, so legacy rows show one entry), plus mirrored `connection_id` / `job_config` as today.
- `GET /tasks/scheduled?connection_id=X` (`api/v1/scheduled_task.go:130`, repo `List` at `scheduledtask.go:270`) matches any destination: `destinations @> '[{"connection_id":X}]' OR (destinations IS NULL AND connection_id = X)`. The portal's connection exports page uses this. Same predicate in `GetByConnection`. No index needed at ~190 rows; note for later.
- Swagger + SDK regeneration.

### Run (Temporal)

- `ScheduledTaskDetails` gains `Destinations []types.ExportDestination` (from `ResolvedDestinations`), keeps `ConnectionID`/`JobConfig` mirrored.
- New activity `ExportActivity.ExportDataToDestinations` (new name, so an old worker never gets the new input during a rolling deploy). Input: `ExportDataInput` plus `Destinations`. Output: `ExportDataOutput` plus `Results []DestinationResult{Destination types.ExportDestination; ObjectKey, FileURL, Status, Detail string}`.
- Workflow: `v := workflow.GetVersion(ctx, "export-multi-destination", DefaultVersion, 1)`. `v == 1` calls the new activity only when the task has more than one destination. Runs with zero or one destination (legacy, hosted, managed copy, single S3) stay on `ExportData`, which every worker already has. More than one destination exists only once the flag is on, after every pod runs the new binary, so no old worker is handed the new activity. An orphaned task still fails before any export. `DefaultVersion` calls `ExportData` as today.
- Activity: build the file once (temp file for streaming exporters, `csvBytes` otherwise). For each destination in order: load the connection (missing or archived = that destination fails, not the run), `BillingEntityService.ScopeToConnection(ctx, conn.ID, conn.ProviderType)`, `StorageResolver.ForConnectionExport`, upload from an `io.NewSectionReader` over the temp file, record a result. Heartbeat after each upload. Returns an error only if the build fails or every destination fails. `ExportActivity` gains a `BillingEntityService` dependency (`export_activity.go:60-89`, temporal registration wiring).
- Managed copy (no destinations, Flexprice-hosted) uses `ExportData` and records no destination snapshot; its downloads route by the run's own file URL. A single-destination run also uses `ExportData`, then the workflow (behind `workflow.GetVersion` id `export-single-destination-snapshot`) builds the snapshot from the run's one destination and the object key parsed from the returned file URL, and saves it through `RecordDeliveries` before `CompleteTask`.
- Heavy activity timeout: `StartToCloseTimeout = 30m + 10m × (len(destinations) − 1)`, computed in the workflow before the call; retry policy unchanged.
- Run status: completed when at least one destination delivered; failed when the build failed or none delivered. `tasks.file_url` = first delivered result.
- Deliveries: one `ExportDelivery` per result. `ExportDelivery` gains optional `ConnectionID`, `ObjectKey` and `Destination *ExportDestination` (snapshot used to presign later). Update every writer: `deliverRun`, the stale-export sweep (`stale_export_sweep_activities.go:97`).
- Email: `SendExportEmailsInput` gains per-destination results so the email can say "delivered to 2 of 3".

### Download from the run page

`taskService.GenerateDownloadURL` (`task.go:1233`): if the run's deliveries carry `Destination` snapshots, presign `ObjectKey` from the first delivered one whose connection still exists, building the store from the snapshot (region, endpoint, path style), not the export's current config. Runs without snapshots choose the managed-copy or connection path from the run's own file URL (scheme and bucket), not from the export's current settings. Destination snapshots are saved before the run is marked completed. The save retries up to 5 times with backoff; if it still fails the run is marked failed rather than completed without its snapshot, trading a failed status on a delivered file for correct download routing. None usable: today's "file unavailable" error.

### Connection delete

`connectionService.DeleteConnection` (`connection.go:1180`) stops archiving exports. For each export matched by the `GetByConnection` predicate:
- remove that connection's destinations and save, keeping the mirror invariant;
- none left: `destinations = []`, keep `connection_id` (now a deleted connection), `enabled = false`, pause the Temporal schedule. It does not become Flexprice-hosted.
- `TriggerForceRun` and the scheduled run refuse an export with `destinations = []` and `connection_id != ""`: "This export has no destination. Add one to run it." This covers manual exports, which ignore `enabled` today (`startForceRun`).
- The DELETE response is unchanged. The portal dialog lists affected exports with `GET /tasks/scheduled?connection_id=X`.

### Portal (`../portal`)

- `packages/domain/src/dataExport.ts`: `ExportDestination` type, draft holds `destinations[]`, per-destination validation (bucket, prefix).
- `packages/query/src/dataExports.ts`: send `destinations` on create and update; read `destinations` from responses.
- `packages/ui/src/pages/developers/exports/ExportForms.tsx`: replace the single connection select with a searchable multi-select of customer S3 connections; one card per picked connection with bucket, region, key prefix, and encryption / endpoint / path style under "More". Same component on create and edit. Hidden behind the backend capability flag (`GetCapabilities`) until rollout completes.
- `ExportRunDetail.tsx`: deliveries table shows one row per destination; warning banner when any failed on a completed run.
- Connection delete dialog (`S3ConnectionsPage.tsx`): list affected exports, mark those that become disabled.
- Mockup: https://claude.ai/artifact/Re9ajADYwdPEjBqsn954yR

### Tests

- Types: destination validation table (missing bucket, duplicate across connections, managed connection, GCS, both legacy and new fields, >10).
- Domain: `SetDestinations` mirror cases; `ResolvedDestinations` for NULL / list / `[]`.
- Repo: `UpdateSettings` clears `destinations`; `List`/`GetByConnection` match a non-first destination and legacy rows.
- Activity: one build and N uploads (assert the exporter ran once); one failing destination gives a partial result; all failing returns an error; missing connection fails only that destination; billing entities enabled with an owned connection per destination.
- Workflow: deliveries per destination; status rules; replay of a pre-change history; `v == 1` with legacy details synthesises one destination.
- Connection delete: export keeps other destinations; last destination gives disabled + paused + force run refused.
- Download: presign from snapshot after the export's destination was edited.

## Left to the builder

- Sequential vs bounded-concurrent uploads (each upload its own section reader either way).
- Whether managed copy calls the old activity or shares the new one.
- Swagger/SDK field docs and portal component choice.
