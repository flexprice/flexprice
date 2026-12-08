# Event deletion Phase 2: durable, resumable, verified

- Ticket: FLE-1907 (parent FLE-1601)
- Phase 1 design: `docs/design/2026-09-29-FLE-687-events-deletion.md`
- Status: draft, revised after staff review

## 1. Why

A customer deleted one month of events for one customer and one feature. The call timed out. Some rows were deleted and the rest were left, and the request row carried no failure reason.

Phase 1 runs the whole deletion inside the HTTP request. Tracing the code shows several ways it ends half done, and one way a retry then reports success without finishing:

| # | Failure | What Phase 1 leaves |
|---|---|---|
| 1 | Retry after `meter_usage` is gone and `events` remain, request narrowed by feature | Ids are resolved from `meter_usage` only, so the retry matches nothing and the row goes `COMPLETED` with zero. The leftover events are never found again |
| 2 | A mutation runs longer than 10 minutes | The mutation is killed. Some parts are rewritten and some are not. The `events` delete never starts |
| 3 | The run exceeds 45 minutes | The row goes `FAILED` and the fence is released while a mutation may still be running |
| 4 | The process is killed mid-run | The row stays `DELETING`. Nothing resumes it |
| 5 | The audit insert fails partway | Partial audit rows. A retry writes them again under a different request id |
| 6 | Both deletes finish, the final status write fails | Data is gone, the caller is told it failed |
| 7 | The mutation reports done but rows remain | Nothing checks. Reported counts come from the resolve step, not from what was removed |
| 8 | The client times out | The caller cannot find out what happened. The request id is the HTTP header id and is not returned |

A timed-out phase-1 delete leaves partial state, so any of these can leave a customer half deleted until the same deletion is submitted again.

## 2. Goals

- **Async.** `POST /v1/events/delete` returns `202` with a `request_id` and queues the request. A schedule that runs every 30 minutes picks it up; pickup can take longer behind other requests. `GET /v1/events/delete/{request_id}` reports status.
- **Durable.** The deletion runs in a scheduled Temporal workflow and survives worker restarts and deploys.
- **Resumable.** A deletion that has started always finishes the same set of events. It never re-decides what to delete.
- **Verified.** A deletion is `COMPLETED` only after a check, confirms that nothing in scope remains in `events` or `meter_usage`. A second check an hour later confirms it stayed gone.

## 3. Non-goals

- Periods longer than one month.
- `POST /v1/events/delete/preview`.
- An undo window or cancel endpoint.

Anti-goals:

- A deletion must never report `COMPLETED` while rows in scope remain.
- Invoices must never finalize on half-deleted usage or on a draft computed before the deletion.
- One customer's stuck deletion must not stall ClickHouse mutations for every tenant.

## 4. Approaches considered

**A. The audit log is the manifest (chosen).** The workflow writes the full id set to `deleted_events_logs` under a stable request id. The deletes and the verification both read that set back. One mechanism gives resume, replay safety and proof.

**B. Delete by predicate, no id list.** Deleting by tenant, customer, meter and time range is naturally repeatable. But `events` has no meter column, so a feature-narrowed delete cannot be expressed against it. This is the case where a timed-out phase-1 delete leaves partial state.

**C. Store the id set in Postgres or object storage.** Works, but it is a second copy of what the audit log already holds.

## 5. Design

### 5.1 Flow

The request handler keeps everything that can reject the call and never talks to Temporal, so the endpoint works while the workflow engine is down. Everything after runs in a scheduled workflow.

In the request (unchanged from Phase 1 unless noted):

1. Validate. Resolve meters, customers, subscriptions and parents.
2. New: generate `request_id` with `types.GenerateUUIDWithPrefix` and a `evdrun` prefix.
3. In one transaction: take the advisory locks, run the marketplace and finalized-invoice guards, insert the `DELETING` fence rows at step `WAITING` with `request_id` and the request scope.
4. Return `202`.

A `DELETING` row holds the fence from the insert. The rows wait for the schedule.

The schedule `event-deletion` fires `EventDeletionSchedulerWorkflow` every 30 minutes on the dedicated `event_deletion` task queue, so long ClickHouse mutations never hold cron worker slots. Overlap policy is skip: a run that outlasts the interval delays the next one.

A run first calls `ListPending`, which walks every tenant and environment with tenant-scoped queries and returns, oldest first:

- deletions: `DELETING` requests with no `last_error` whose fence is at least 30 seconds old, which covers the ingestion suppression cache;
- rechecks: `COMPLETED` requests completed at least one hour ago whose recheck is not recorded.

The run then handles each deletion in turn, one activity per step, and then each recheck. The delete scope is always the customers the caller named; parents and delegated owners are fenced but never deleted from.

| Step | What it does |
|---|---|
| `WAITING` | Queued. No work until the schedule picks the request up |
| `RECORDING` | Run the too-many-events and stranded-meter guards as count queries. Write the manifest with one quorum `INSERT ... SELECT` that runs inside ClickHouse. Store `manifest_rows`, `manifest_events` and `deleted_meter_usage_rows` |
| `DELETING_METER_USAGE` | Delete from `meter_usage` the ids in the manifest |
| `DELETING_EVENTS` | Delete from `events` the ids in the manifest |
| `VERIFYING` | See 5.3 |
| `RECOMPUTING` | Delete the named customers' `meter_usage_checkpoints` that end after the window start, then recompute the overlapping drafts, including when the manifest is empty. A permanent error holds the fence and is surfaced through `last_error` |
| `COMPLETING` | Release dedup locks, mark the rows `COMPLETED`. The fence lifts here |
| `RECHECKING` | See 5.7 |

Rules:

- **A later run skips what is done.** A request whose `step` is past `RECORDING` goes straight to the deletes, so a retried request continues where it stopped.
- **Every manifest read is checked.** Before a delete or a verify, the activity counts the manifest rows for the request and fails, retryably, unless the count equals `manifest_rows`. A replica that has not yet received the manifest cannot shrink the set.
- **Prior attempts are folded in.** For the same customer, period and meters, `RECORDING` adds ids that an earlier request already wrote to `deleted_events_logs`, that are still present in `events` with the same `ingested_at`, and that have no `meter_usage` row on any meter. This closes failure 1 across requests, including attempts made by Phase 1, so resubmitting the same deletion repairs a half-deleted customer.
- **Guard failure after a partial manifest write** deletes the manifest rows for the request before marking the rows `FAILED`, so the audit table never lists events that were not deleted.
- **Order stays `meter_usage` then `events`.** A surviving `meter_usage` row keeps billing; a surviving `events` row has no reader.
- **`step` is its own column.** `deletion_status` keeps its three values, and the in-progress index is unchanged.

### 5.2 Mutations

- The delete statement keeps its Phase 1 predicates: tenant, environment, customers, time range, plus meter for `meter_usage`. The filter is a subquery on the manifest: `id IN (SELECT event_id ...)` for `events`, `(id, meter_id) IN (SELECT event_id, meter_id ...)` for `meter_usage`, scoped by tenant, environment and `request_id`.
- **Ids never enter Go.** Recording, deleting and verifying are statements that run inside ClickHouse; the worker sends short SQL and reads counts. This keeps worker memory flat at any request size, and keeps the mutation command small enough for Keeper.
- A delete that verification does not pass is re-armed under a new marker attempt, so the next delete submits a fresh mutation.
- The mutation marker is a prefix derived from `request_id` and the table, plus an attempt number. The current attempt per table is stored on the rows, because finished mutations are eventually cleaned out of `system.mutations`.
- On each attempt the activity looks up its marker:
  - Running: heartbeat and keep polling.
  - Done: return.
  - Failing: keep polling while ClickHouse retries it. Only after the same failure repeats past a threshold, kill it and submit the next attempt.
  - Absent, and the stored attempt says it was never submitted: submit.
- **No kill on slowness.** The 10-minute mutation deadline and the 45-minute run deadline are removed.
- **One deletion mutation per table at a time, across all tenants.** Before submitting, the activity waits while any other deletion marker is running on that table. Mutations on a table already run in order, so two submitted in a race only queue; the check stops a backlog from forming behind a slow one.

### 5.3 Verification

`VERIFYING` passes only when all of these hold:

1. No manifest id remains in `meter_usage` or `events`, using the same predicate as the delete.
2. No `meter_usage` row remains in the request scope. This catches a row that reached ClickHouse after resolution because it passed the suppression check before the fence.
3. When the request named no feature, no `events` row remains in the request scope.
4. When the request named features, the stranded-meter check passes again, because a late row can land on another meter after recording.

If check 2 or 3 finds rows that are not in the manifest, they are appended to the manifest under the same request, `manifest_rows` and `manifest_events` are recounted from ClickHouse, and the workflow returns to the deletes. The loop runs at most three times. After that the rows stay `DELETING` with `last_error` set, and an alert fires.

### 5.4 Failure handling and the fence

- **Manually edited drafts:** a request is refused (`MANUALLY_EDITED_DRAFT`) when an affected subscription has an overlapping draft with manual line-item edits. Recompute skips any such draft created later.
- **Before the manifest:** a guard failure marks the rows `FAILED`. Any other error is retried.
- **After the manifest:** there is no path to `FAILED`. Each step activity makes up to five attempts. If it still fails, the run records `last_error` and moves on to the next request; one request never fails the run. The rows keep holding the fence, which covers invoice finalization, the payment gates, and ingestion for that customer and period, including the parent and delegated customers the request fenced.
- **Skipped until retried:** a `DELETING` request with a `last_error` is not listed again until an operator retries it.
- **Visibility:** every failed attempt writes a sanitized `last_error` to the rows, and the status endpoint returns them. An alert fires on any `DELETING` row older than a threshold.
- **Accepted risk: Kafka partition stalls.** A consumer that meets an in-window event holds the message: it is not acked and not sent to the DLQ, and it is redelivered until the fence lifts. Phase 1 bounded that hold at 45 minutes; Phase 2 has no bound. One stuck deletion plus one late event for that customer stalls a partition for every tenant on it until the deletion verifies. This is accepted. It is bounded by the stuck-deletion alert and the retry endpoint, and HTTP ingest is unaffected because it returns `409`.
- **Retry:** `POST /v1/events/delete/{request_id}/retry`, super-admin only, clears `last_error` on a `DELETING` request so the next run picks it up. A `DELETING` request without `last_error` is already queued (`409`); any other status is refused (`400`). There is no force-close.

The fence is one shared filter in `internal/ee/service/event_deletion.go`, `inProgressDeletionFilter`: every `DELETING` row holds it regardless of age or step. The invoice gate and the ingestion window both go through it. There is no abandonment: every row is picked up by the schedule.

The change touches:

- `types.EventDeletionRequestFilter` and its translation in the ent repository: last-error, completed-before and rechecked filters for `ListPending`.
- The `DeletionRequest` domain struct, `FromEnt`, `CreateBulk` and `MarkTerminal`, for the new columns.

### 5.5 Postgres

New columns on `event_deletion_requests`, set identically on every row of one request:

| Column | Purpose |
|---|---|
| `scope` (jsonb) | The request's external customer ids, feature ids, event ids, as sent. The named customers define the delete scope; `external_customer_id` per row is the fence. Period stays in its existing columns, which the invoice gate and ingestion window read |
| `step` | Current step |
| `manifest_rows` | Distinct (event, meter) pairs, recounted from ClickHouse whenever the manifest changes |
| `manifest_events` | Distinct event ids in the manifest |
| `deleted_meter_usage_rows` | Counted at resolution |
| `mutation_attempts` (jsonb) | Current marker attempt per table |
| `last_error` | Retry visibility; a code, never a raw driver message |
| `recheck` (jsonb) | Result of the delayed recheck: checked time, survivors, reingested |

`request_id` keeps its column and now holds the generated id. No new table: a request is its set of fence rows. New repository reads: get rows by `request_id`, scoped by tenant and environment.

Rows written by Phase 1 have no `step`. The schedule skips them, and they hold the fence until an operator closes them.

### 5.6 ClickHouse

- `deleted_events_logs` keeps its engine (replicated in production). The request id is now stable, the manifest is read with `DISTINCT (event_id, meter_id)`, and its size is checked against `manifest_rows`.
- Its sort key already leads with `(tenant_id, environment_id, request_id)`, which is the manifest lookup.
- The same code runs on single-node and replicated ClickHouse, with no cluster setting:
  - Manifest inserts use `insert_quorum = 'auto'`, so every replica holds the manifest before a delete reads it. Plain `MergeTree` ignores the setting. With a replica down, the insert fails and the step retries.
  - Deletes run with `allow_nondeterministic_mutations = 1`. Each replica evaluates the manifest subquery against its own copy of `deleted_events_logs`.
  - `system.mutations` reports only the local replica. A mutation counts as done only when every replica's `mutation_pointer` in Keeper (read through `system.zookeeper`) has reached its `mutation_id`, the same check `mutations_sync = 2` uses. A table with no `system.replicas` row uses the local status.
  - Survivor and recheck counts read one replica. They run after every replica has applied the delete, and the recheck catches rows that replicated late.

### 5.7 Delayed recheck

- A scheduled run picks a `COMPLETED` request up one hour after completion, then runs checks 1 and 2 of section 5.3 again, once.
- A row with `ingested_at` after `verified_at` is a legitimate re-ingest, which `releaseDedupLocks` exists to allow. It is counted in `recheck_reingested`, not as a survivor.
- Anything else is a survivor, logged as an error so alerting fires. Nothing is deleted again: the fence is gone and an invoice may have finalized. An operator decides.
- It is audit only and does not hold the fence.

### 5.8 API

`POST /v1/events/delete`

- Request body unchanged.
- `202` with `{request_id}`; `GET` reports status. A run starts every 30 minutes; pickup can take longer. The route is super-admin only, so callers are internal; list them, and regenerate Swagger and the SDKs.
- Rejections from the guards in the request stay synchronous. The too-many-events and stranded-meter guards now fail the deletion asynchronously, visible through the status endpoint.
- The in-progress conflict already returns the `request_id` of the running deletion. It now carries the generated id.

`GET /v1/events/delete/{request_id}`

- Returns `request_id`, `status`, `step`, `failure_reason`, `last_error`, `deleted_events` (distinct events), `deleted_meter_usage_rows` (both null until the step is past `DELETING_EVENTS`), `recheck`, `started_at`, `completed_at`, `failed_at`.
- Same access rule as the delete route. `@x-scope "read"`.
- `404` when no row matches in the caller's tenant and environment.

`POST /v1/events/delete/{request_id}/retry`: see 5.4. It returns `202` with `{request_id}`.

### 5.9 Temporal

- The scheduled workflow takes no input. `ListPending` returns tenant id, environment id, user id and request id per item; step activities load everything else from Postgres and return counts only.
- Activity errors are sanitized to a type and code before they leave the activity. The ClickHouse repository wraps raw driver errors whose text can echo inlined customer and event ids, and Temporal stores activity failures in history.
- The schedule is declared in `AllTemporalScheduleConfigs` with its own task queue, `event_deletion`. The workflow is referenced by name there because the workflow package imports the temporal service package.
- Step activities make at most five attempts with capped backoff, keep their heartbeats, and classify permanent errors as non-retryable. `ListPending` and `NoteFailure` do not heartbeat.
- Runs can stay open for hours. Any later change to the workflow goes through `workflow.GetVersion`.
- **Reusable by offboarding (FLE-1841):** the delete-by-manifest and verify activities take only `(tenant_id, environment_id, request_id)` and know nothing of how the manifest was built.

## 6. Constraints

- Every read and write is scoped by tenant and environment.
- Activities are safe to retry.
- Workflows cannot call `clock.Now()`. Timestamps are set inside activities with `clock.Now()`.
- `event_deletion_requests` is not a registered activity-log entity, so no activity-log work is needed.
- Every ClickHouse query keeps the `max_memory_usage` bound.
- Every error log carries the literal `"error"` key.

## 7. Testing

- Extend the table in `internal/ee/service/event_deletion_test.go` for: retry with the manifest recorded, `ListPending` selection, a queued row holding the fence, verification that finds out-of-manifest rows, and a manifest count mismatch.
- Scheduler workflow tests for: a request processed end to end, nothing pending, one failing request not stopping the next, capped retries, a due recheck, and verification exhausted.
- A test for failure 1 across requests: `meter_usage` gone and `events` present from an earlier request, then a new feature-narrowed request deletes the events.
- One ClickHouse integration test covering resolve, manifest, both deletes and verify. Phase 1 has none for this SQL.

## 8. Rollout

1. **Replicated ClickHouse.** Every production region runs one shard with two replicas. A local two-replica cluster (ClickHouse 24.8) confirmed three things: the subquery delete needs `allow_nondeterministic_mutations`; `system.mutations` reports done while another replica is paused; and the `mutation_pointer` check reports running until that replica catches up. Still to measure: mutation time at one million ids on staging.
2. **Deploy.** The route changes in one release. A Phase 1 run on an old pod during the rolling deploy can still be left half done; the prior-attempt fold-in in 5.1 picks up its leftovers on the next request.
3. **Repair half-deleted customers** by submitting the same deletion again. The fold-in finds the events their first attempt recorded.

## 9. Left to the builder

- Task queue choice, activity timeouts and heartbeat intervals.
- Backoff cap, the mutation-failure threshold, and the alert age threshold.
- Whether `step` and counts are written by each activity or by one shared status activity.
- Correcting the schema and audit-read comments that describe `request_id`.

## 10. Known gaps outside this spec

- `/raw/reprocess` does not skip ids in `deleted_events_logs`, although the Phase 1 design said it would. Reprocessing can bring deleted events back. The recheck reports such rows as re-ingested.
- Retention of `external_customer_id` and payloads in `deleted_events_logs` is for the offboarding work to decide.
