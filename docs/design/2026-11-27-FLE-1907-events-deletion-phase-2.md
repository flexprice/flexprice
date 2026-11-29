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

Which of these hit production is not yet known. The production row's `deletion_status` and timestamps decide it, and they are read before the repair in section 8.

## 2. Goals

- **Async.** `POST /v1/events/delete` returns `202` with a `request_id`, and the workflow starts at once. `GET /v1/events/delete/{request_id}` reports status.
- **Durable.** The deletion runs as a Temporal workflow and survives worker restarts and deploys.
- **Resumable.** A deletion that has started always finishes the same set of events. It never re-decides what to delete.
- **Verified.** A deletion is `COMPLETED` only after a check, on every replica, confirms that nothing in scope remains in `events` or `meter_usage`. A second check an hour later confirms it stayed gone.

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

**B. Delete by predicate, no id list.** Deleting by tenant, customer, meter and time range is naturally repeatable. But `events` has no meter column, so a feature-narrowed delete cannot be expressed against it. This is the case that failed in production.

**C. Store the id set in Postgres or object storage.** Works, but it is a second copy of what the audit log already holds.

## 5. Design

### 5.1 Flow

The request handler keeps everything that can reject the call. Everything after runs in the workflow.

In the request (unchanged from Phase 1 unless noted):

1. Validate. Resolve meters, customers, subscriptions and parents.
2. New: generate `request_id` with `types.GenerateUUIDWithPrefix` and a new `evtdel` prefix.
3. New: start the workflow. If the start fails or its outcome is unknown, return an error and write nothing.
4. In one transaction: take the advisory locks, run the marketplace and finalized-invoice guards, insert the `DELETING` fence rows with `request_id` and the request scope.
5. Return `202`.

The workflow starts before the rows exist, so committed rows always have a workflow behind them. `CLAIMING` waits up to two minutes for the rows to appear. If they never do, because the transaction failed, a guard refused, or the start outcome was unknown and the caller got an error, the workflow exits without touching data.

In the workflow, one step at a time. `WAITING` and `RECHECK_WAIT` are workflow timers; every other step is one activity. The delete scope is always the customers the caller named; parents and delegated owners are fenced but never deleted from.

| Step | What it does |
|---|---|
| `CLAIMING` | Compare-and-set `claimed_at` on the rows where `deletion_status = 'DELETING' AND claimed_at IS NULL AND failure_reason IS NULL`. If no row is claimed within two minutes, the workflow exits without touching data. A claim is refused on rows older than the 60-minute abandon age, and repeating a claim that succeeded returns success |
| `WAITING` | Sleep 30s for the ingestion suppression cache, counted from the claim so it always follows the fence commit |
| `RECORDING` | Run the too-many-events and stranded-meter guards as count queries. Write the manifest with one quorum `INSERT ... SELECT` that runs inside ClickHouse. Store `manifest_rows`, `deleted_events` and `deleted_meter_usage_rows` and set `manifest_recorded_at` |
| `DELETING_METER_USAGE` | Delete from `meter_usage` the ids in the manifest |
| `DELETING_EVENTS` | Delete from `events` the ids in the manifest |
| `VERIFYING` | See 5.3 |
| `RECOMPUTING` | Recompute the overlapping drafts. Retried until it succeeds; a permanent error holds the fence and is surfaced through `last_error` |
| `COMPLETING` | Release dedup locks, mark the rows `COMPLETED`. The fence lifts here |
| `RECHECK_WAIT`, `RECHECKING` | See 5.7 |

Rules:

- **Resume skips what is done.** A run that finds `manifest_recorded_at` set skips to the deletes. A run that finds `claimed_at` set by an earlier run of the same workflow id continues.
- **Every manifest read is checked.** Before a delete or a verify, the activity counts the manifest rows for the request and fails, retryably, unless the count equals `manifest_rows`. A replica that has not yet received the manifest cannot shrink the set.
- **Prior attempts are folded in.** For the same customer, period and meters, `RECORDING` adds ids that an earlier request already wrote to `deleted_events_logs`, that are still present in `events`, and that have no `meter_usage` row on any meter. This closes failure 1 across requests, including attempts made by Phase 1, and it repairs the production customer.
- **Guard failure after a partial manifest write** deletes the manifest rows for the request before marking the rows `FAILED`, so the audit table never lists events that were not deleted.
- **Order stays `meter_usage` then `events`.** A surviving `meter_usage` row keeps billing; a surviving `events` row has no reader.
- **`step` is its own column.** `deletion_status` keeps its three values, and the in-progress index is unchanged.

### 5.2 Mutations

- The delete statement keeps its Phase 1 predicates: tenant, environment, customers, time range, plus meter for `meter_usage`. The id filter is a subquery on the manifest: `id IN (SELECT event_id FROM deleted_events_logs WHERE tenant_id = ? AND environment_id = ? AND request_id = ?)`.
- **Ids never enter Go.** Recording, deleting and verifying are statements that run inside ClickHouse; the worker sends short SQL and reads counts. This keeps worker memory flat at any request size, and keeps the mutation command small enough for Keeper.
- A delete that verification does not pass is re-armed under a new marker attempt, so the next delete submits a fresh mutation.
- The mutation marker is a prefix derived from `request_id` and the table, plus an attempt number. The current attempt per table is stored on the rows, because finished mutations are eventually cleaned out of `system.mutations`.
- On each attempt the activity looks up its marker on every replica:
  - Running anywhere: heartbeat and keep polling.
  - Done everywhere: return.
  - Failing: keep polling while ClickHouse retries it. Only after the same failure repeats past a threshold, kill it and submit the next attempt.
  - Absent, and the stored attempt says it was never submitted: submit.
- **No kill on slowness.** The 10-minute mutation deadline and the 45-minute run deadline are removed.
- **One deletion mutation per table at a time, across all tenants.** Before submitting, the activity waits while any other deletion marker is running on that table. Mutations on a table already run in order, so two submitted in a race only queue; the check stops a backlog from forming behind a slow one.

### 5.3 Verification

`VERIFYING` passes only when all of these hold, read on every replica:

1. No manifest id remains in `meter_usage` or `events`, using the same predicate as the delete.
2. No `meter_usage` row remains in the request scope. This catches a row that reached ClickHouse after resolution because it passed the suppression check before the fence.
3. When the request named no feature, no `events` row remains in the request scope.

If check 2 or 3 finds rows that are not in the manifest, they are appended to the manifest under the same request, `manifest_rows` is updated, and the workflow returns to the deletes. The loop runs at most three times. After that the rows stay `DELETING` with `last_error` set, and an alert fires.

### 5.4 Failure handling and the fence

- **Before the claim:** nothing has been touched. A row nobody claims within 60 minutes is closed as `ABANDONED` by the next request, as in Phase 1. If a slow workflow arrives after that, its claim fails and it exits.
- **After the claim, before the manifest:** a guard failure marks the rows `FAILED`. Any other error retries.
- **After the manifest:** there is no path to `FAILED`. Activities retry with capped backoff. The rows keep holding the fence, which covers invoice finalization, the payment gates, and ingestion for that customer and period, including the parent and delegated customers the request fenced.
- **Visibility:** every failed attempt writes `attempts` and a sanitized `last_error` to the rows, and the status endpoint returns them. An alert fires on any claimed row older than a threshold.
- **Accepted risk: Kafka partition stalls.** A consumer that meets an in-window event holds the message: it is not acked and not sent to the DLQ, and it is redelivered until the fence lifts. Phase 1 bounded that hold at 45 minutes; Phase 2 has no bound. One stuck deletion plus one late event for that customer stalls a partition for every tenant on it until the deletion verifies. This is accepted. It is bounded by the stuck-deletion alert and the resume endpoint, and HTTP ingest is unaffected because it returns `409`.
- **Resume:** `POST /v1/events/delete/{request_id}/resume`, super-admin only, starts the workflow again under the same id. It accepts only rows that are `DELETING` and claimed, and is a no-op while a run is open. There is no force-close.

Staleness lives in two shared filters in `internal/ee/service/event_deletion.go`, `inProgressDeletionFilter` and `abandonedDeletionFilter`. The invoice gate and the ingestion window both go through the first. The change touches:

- Both filters: in progress when `claimed_at` is set, regardless of age; abandoned only when it is unset and the row is older than 60 minutes.
- `types.EventDeletionRequestFilter` and its translation in the ent repository.
- The `DeletionRequest` domain struct, `FromEnt`, `CreateBulk` and `MarkTerminal`, for the new columns.

### 5.5 Postgres

New columns on `event_deletion_requests`, set identically on every row of one request:

| Column | Purpose |
|---|---|
| `scope` (jsonb) | Named customer ids, meter ids, event ids. The named customers define the delete scope; `external_customer_id` per row is the fence. Period stays in its existing columns, which the invoice gate and ingestion window read |
| `step` | Current step |
| `claimed_at` | Set by the workflow's compare-and-set |
| `manifest_recorded_at`, `manifest_rows` | Set once the id set is saved |
| `deleted_events`, `deleted_meter_usage_rows` | Counted at resolution |
| `mutation_attempts` (jsonb) | Current marker attempt per table |
| `attempts`, `last_error` | Retry visibility; `last_error` is a code, never a raw driver message |
| `verified_at` | Set when verification passes |
| `rechecked_at`, `recheck_survivors`, `recheck_reingested` | Result of the delayed recheck |

`request_id` keeps its column and now holds the generated id. No new table: a request is its set of fence rows. New repository reads: get rows by `request_id`, scoped by tenant and environment.

Rows written by Phase 1 have none of the new columns. They are never claimed, so they age out under the existing 60-minute rule.

### 5.6 ClickHouse

- `deleted_events_logs` stays `MergeTree`. The request id is now stable, the manifest is read with `DISTINCT (event_id, meter_id)`, and its size is checked against `manifest_rows`.
- Its sort key already leads with `(tenant_id, environment_id, request_id)`, which is the manifest lookup.
- Spike result (local 2-replica cluster, ClickHouse 24.9, 1M ids): the subquery delete needs `allow_nondeterministic_mutations = 1`; each replica evaluates it against its own manifest copy, and a replica with a stale copy reports the mutation done while keeping rows. Deletes therefore run only after every replica holds the full manifest, and completion is proven by survivor counts, never by `is_done`. Prod-scale timing was not measured; staging ClickHouse was unreachable.
- Manifest inserts use `insert_quorum`. Verification and mutation lookups read every replica. Whether that is `clusterAllReplicas`, `select_sequential_consistency`, or neither on a single-node deployment is confirmed per environment in the spike.

### 5.7 Delayed recheck

- After `COMPLETING`, the workflow sleeps one hour, then runs checks 1 and 2 of section 5.3 again.
- A row with `ingested_at` after `verified_at` is a legitimate re-ingest, which `releaseDedupLocks` exists to allow. It is counted in `recheck_reingested`, not as a survivor.
- Anything else is a survivor, logged as an error so alerting fires. Nothing is deleted again: the fence is gone and an invoice may have finalized. An operator decides.
- It is audit only and does not hold the fence.

### 5.8 API

`POST /v1/events/delete`

- Request body unchanged.
- `202` with `{request_id, status}`. The route is super-admin only, so callers are internal; list them, and regenerate Swagger and the SDKs.
- Rejections from the guards in the request stay synchronous. The too-many-events and stranded-meter guards now fail the deletion asynchronously, visible through the status endpoint.
- The in-progress conflict already returns the `request_id` of the running deletion. It now carries the generated id.

`GET /v1/events/delete/{request_id}`

- Returns `request_id`, `status`, `step`, `failure_reason`, `last_error`, `attempts`, `deleted_events`, `deleted_meter_usage_rows`, `verified_at`, `rechecked_at`, `recheck_survivors`, `recheck_reingested`, `started_at`, `completed_at`, `failed_at`.
- Same access rule as the delete route. `@x-scope "read"`.
- `404` when no row matches in the caller's tenant and environment.

`POST /v1/events/delete/{request_id}/resume`: see 5.4.

### 5.9 Temporal

- Workflow input: tenant id, environment id, request id. Activities load everything else from Postgres and return counts only.
- Activity errors are sanitized to a type and code before they leave the activity. The ClickHouse repository wraps raw driver errors whose text can echo inlined customer and event ids, and Temporal stores activity failures in history.
- Add the workflow type to `exclusiveWorkflowIDKeys` and `extractWorkflowContextID` in `internal/temporal/service/service.go`, so the id is fixed per request and a second start returns `ErrAlreadyExists`. An id can be started again after its run closes, which is what resume relies on.
- Runs stay open for over an hour and indefinitely while retrying. Any later change to the workflow goes through `workflow.GetVersion`.
- Follow `ReprocessRawEventsWorkflow` for registration, queue mapping and start.
- **Reusable by offboarding (FLE-1841):** the delete-by-manifest and verify activities take only `(tenant_id, environment_id, request_id)` and know nothing of how the manifest was built.

## 6. Constraints

- Every read and write is scoped by tenant and environment.
- Activities are safe to retry.
- Workflows cannot call `clock.Now()`. Timestamps are set inside activities with `clock.Now()`.
- `event_deletion_requests` is not a registered activity-log entity, so no activity-log work is needed.
- Every ClickHouse query keeps the `max_memory_usage` bound.
- Every error log carries the literal `"error"` key.

## 7. Testing

- Extend the table in `internal/ee/service/event_deletion_test.go` for: resume with the manifest recorded, a failed claim, verification that finds out-of-manifest rows, and a manifest count mismatch.
- Workflow tests for: worker restart between the two deletes, re-attaching to a running mutation, a mutation failing past the threshold, and the recheck counting a re-ingest separately.
- A test for failure 1 across requests: `meter_usage` gone and `events` present from an earlier request, then a new feature-narrowed request deletes the events.
- One ClickHouse integration test covering resolve, manifest, both deletes and verify. Phase 1 has none for this SQL.

## 8. Rollout

1. **Spike on the replicated staging cluster:** confirm that a replicated `ALTER TABLE ... DELETE` accepts the manifest subquery and that every replica applies the same set, including whether `allow_nondeterministic_mutations` is needed. Run it at one million ids. Confirm the replica-read mechanism per environment. If the subquery is refused, stop and bring it back to design: the fallback is inlined ids with a lower `MaxEventsPerRequest`.
2. **Read the production row** for the half-done deletion and record which failure in section 1 it was.
3. **Deploy.** The route changes in one release. A Phase 1 run on an old pod during the rolling deploy can still be left half done; the prior-attempt fold-in in 5.1 picks up its leftovers on the next request.
4. **Repair the production customer** by submitting the same deletion again. The fold-in finds the events their first attempt recorded.

## 9. Left to the builder

- Task queue choice, activity timeouts and heartbeat intervals.
- Backoff cap, the mutation-failure threshold, and the alert age threshold.
- Whether `step` and counts are written by each activity or by one shared status activity.
- Correcting the schema and audit-read comments that describe `request_id`.

## 10. Known gaps outside this spec

- `/raw/reprocess` does not skip ids in `deleted_events_logs`, although the Phase 1 design said it would. Reprocessing can bring deleted events back. The recheck reports such rows as re-ingested.
- Retention of `external_customer_id` and payloads in `deleted_events_logs` is for the offboarding work to decide.
