# Playbooks DSL and execution model

Status: implemented by the `feat/playbooks-engine` PR · 7 December 2026

Sources: [Playbook PRD](https://linear.app/flexprice/document/playbook-prd-71f2088fba93) and
[Playbook ERD](https://linear.app/flexprice/document/playbook-erd-d48f71adb97d). There is no separate NPRD; the
non-functional rules below come from the ERD (sections 4, 6, 6A, 7) and the repository constitution.

Each rule is tagged:

- **[PRD]** or **[ERD]**: required by that document.
- **[IMPL]**: an implementation decision made here where the documents leave the question open. The ERD lists
  these as open decisions; each one is chosen conservatively and can be changed without a schema change.

## 1. Shape

A Playbook revision stores four JSON documents [ERD §3, §5]:

| Revision field | Meaning |
| -- | -- |
| `trigger` | What starts an evaluation: `schedule`, `manual` (on demand) or `event` |
| `target` | Which resource type is evaluated (`invoice`, `customer`, `subscription`) and the entry filter (`input_space`) |
| `steps` | The root step: a tree of groups, actions, waits, branches and exits |
| `settings` | Participation, concurrency and failure policy |

```json
{
  "trigger": { "type": "schedule", "schedule": { "frequency": "daily", "local_time": "09:00", "timezone": "Asia/Kolkata" } },
  "target": {
    "resource": "invoice",
    "filter": { "all": [
      { "field": "invoice.total", "op": "gt", "value": { "amount": "10000.00", "currency": "USD" } },
      { "field": "invoice.payment_status", "op": "neq", "value": "succeeded" }
    ] }
  },
  "steps": { "id": "root", "type": "group", "mode": "parallel", "steps": [ "…" ] },
  "settings": { "participation": "occurrence", "max_concurrency": 10, "failure_policy": "isolate" }
}
```

## 2. Triggers [PRD §4, ERD §6]

| Type | Fields | Behaviour |
| -- | -- | -- |
| `schedule` | `frequency` (`daily`, `weekly`, `monthly`, `hourly`), `local_time`, `timezone`, `day_of_week`, `day_of_month` | One Temporal schedule per published Playbook. Each fire is one logical occurrence. Hourly schedules run on the hour. |
| `manual` | none | Started from the API ("Run now"). Each request is one logical occurrence with its own ID. |
| `event` | `event` (a registered system event name) | Started when that event is published for a record of the target resource; the population is that one record. |

Every Playbook can also be run on demand, whatever its trigger [PRD §4 "explicit request"].

**[IMPL] Missed schedules** are skipped, not caught up (Temporal schedule overlap policy `skip`, catch-up
window 1 minute). Exact-day conditions therefore never fire late. The ERD lists catch-up as open; skipping is the
option that can never send a reminder on the wrong day.

## 3. Target selection and conditions [PRD §4]

`target.resource` picks a registered **resource adapter**. Each adapter declares a field catalogue, loads
pages of candidates for a tenant/environment, and reloads one record for a fresh check before every effect.

### Fields

Fields are dotted paths. Related records are reached only through relations the adapter declares
(`invoice.customer.*`), so an invoice rule can never be satisfied by an unrelated customer [PRD §4].

| Resource | Fields |
| -- | -- |
| `invoice` | `id`, `number`, `status`, `payment_status`, `invoice_type`, `currency`, `total`, `amount_due`, `amount_paid`, `amount_remaining`, `due_date`, `days_overdue`, `days_until_due`, `created_at`, `subscription_id`, `metadata.<key>`, `customer.*` |
| `customer` | `id`, `name`, `email`, `external_id`, `segment`, `created_at`, `days_since_created`, `metadata.<key>` |
| `subscription` | `id`, `status`, `currency`, `plan_id`, `start_date`, `current_period_end`, `days_until_period_end`, `cancel_at_period_end`, `metadata.<key>`, `customer.*` |

`days_overdue` is negative before the due date (and `days_until_due` positive); both are calendar days in UTC.
Event triggers per resource: invoice `invoice.update.finalized`, `invoice.payment.overdue`,
`invoice.update.payment`; customer `customer.created`, `customer.updated`; subscription `subscription.created`,
`subscription.updated`.

`customer.segment` is an alias for `customer.metadata.segment`.

Original total and remaining balance are separate fields: a partial payment changes `amount_remaining`, never
`total` [PRD §6A].

### Expression

```json
{ "all": [ <expr>, … ] }      // AND
{ "any": [ <expr>, … ] }      // OR
{ "not": <expr> }
{ "field": "invoice.days_overdue", "op": "eq", "value": 7 }
```

Operators: `eq`, `neq`, `gt`, `gte`, `lt`, `lte`, `in`, `not_in`, `exists`, `not_exists`, `contains`.

Value types are checked against the field type when the draft is saved:

| Field type | Value | Operators |
| -- | -- | -- |
| `money` | `{ "amount": "10000.00", "currency": "USD" }` (decimal string) | comparisons, `eq`, `neq` |
| `number` | JSON number | comparisons, `eq`, `neq`, `in`, `not_in` |
| `string`, `enum` | string, or array for `in` / `not_in` | `eq`, `neq`, `in`, `not_in`, `contains`, `exists` |
| `time` | RFC 3339 string | comparisons |
| `bool` | boolean | `eq`, `neq` |

A money comparison is false when currencies differ. Money is never converted between currencies.

Depth is limited to 6 and each list to 50 items.

## 4. Steps

Every step has a stable `id` (unique in the revision, `^[a-z0-9_]{1,64}$`), an optional `name`, and an optional
`when` expression (its eligibility gate) [ERD §2].

### `group`

```json
{ "id": "reminders", "type": "group", "mode": "parallel", "steps": [ … ] }
```

- `mode: "sequential"`: children run in order. A child starts only after the previous child finishes.
- `mode: "parallel"`: children are independent. Each starts from the same target and checks its own `when`
  [PRD §4, ERD §2].
- **[IMPL] Join**: a group finishes when all its children have finished (succeeded, skipped, failed, waiting
  ended). There is no "any" join; nothing in the PRD needs one.
- **[IMPL] Failure**: `settings.failure_policy` is `isolate` (default) or `fail_fast`. With `isolate`, a failed
  child is recorded and its siblings continue; a sequential group stops at the failed child. With `fail_fast`,
  the target's whole path stops at the first failure.

### `action`

```json
{
  "id": "reminder_day_7",
  "type": "action",
  "action": "send_invoice_reminder",
  "when": { "field": "invoice.days_overdue", "op": "eq", "value": 7 },
  "inputs": { "subject": "Invoice {{invoice.number}} is 7 days overdue", "body": "…" },
  "review": "require_review",
  "retry": { "max_attempts": 3 }
}
```

- `action` names an entry in the **action catalogue** (section 6). Its `inputs` are validated against the
  catalogue schema when the draft is saved.
- `inputs` strings can use `{{field}}` references to the target's fields, and `{{steps.<id>.output.<key>}}`
  references to an earlier step's output in the same sequential path.
- `review` (actions that support it): `inherit`, `require_review` or `automatic_if_allowed`. The tenant's
  mandatory controls always win: a Playbook can ask for more review, never less [PRD §7].
- After a review is approved the record is reloaded and the action re-checks that its effect still applies
  (for example, the invoice is still owed). The step's `when` is not evaluated again, so a day-1 reminder
  approved on day 2 is still sent.

### `wait`

```json
{ "id": "wait_3d", "type": "wait", "duration": "P3D" }
{ "id": "wait_due", "type": "wait", "until": { "field": "subscription.current_period_end", "offset": "-P14D" } }
```

A wait pauses that target's path. When it ends, later steps re-read the record, so they see current facts
[PRD §7 "Conditions change during a wait"].

### `approval`

```json
{ "id": "renewal_approval", "type": "approval",
  "title": "Approve renewal for {{subscription.customer.name}}",
  "timeout": "P5D",
  "on_timeout": "exit" }
```

Creates one approval request and waits for a decision, the timeout, or the record leaving eligibility
[ERD trace 2]. Approve continues the path; reject exits it; timeout follows `on_timeout` (`exit` or
`continue`). A timeout is never an approval.

**[IMPL] Ordering**: the first decision accepted by the database wins. The request row moves from `pending`
to exactly one of `approved`, `rejected` or `timed_out` in a single conditional update; a later
or repeated decision gets `409 Conflict` and causes no effect. The deadline is exclusive: a decision accepted
at or after `deadline` is rejected.

### `branch`

```json
{ "id": "by_segment", "type": "branch",
  "cases": [
    { "when": { "field": "invoice.customer.segment", "op": "eq", "value": "reliable" }, "steps": [ … ] },
    { "when": { "field": "invoice.customer.segment", "op": "eq", "value": "chronic_late" }, "steps": [ … ] }
  ],
  "default": [ … ] }
```

**[IMPL] Matching**: the first case whose `when` is true runs, else `default`, else nothing. Cases are
evaluated against freshly loaded facts.

### `exit`

```json
{ "id": "stop_if_paid", "type": "exit", "when": { "field": "invoice.amount_remaining", "op": "lte", "value": { "amount": "0", "currency": "USD" } }, "reason": "settled" }
```

Ends this target's path, records the reason, and leaves every other target untouched.

### False `when`

**[IMPL]** A step whose `when` is false is **skipped** with reason `condition_not_met`; the path moves on. It
does not wait for another evaluation. Repeated evaluation comes from the schedule, not from waiting inside a
run.

## 5. Settings

| Setting | Values | Meaning |
| -- | -- | -- |
| `participation` | `occurrence` (default), `resource` | `occurrence`: every evaluation processes every matching record afresh (batch checks such as day-1/7/14 reminders). `resource`: a record enters the Playbook once and stays in it across evaluations until its path ends (renewal approval). |
| `reentry` | `never` (default), `after_completion` | With `resource` participation: may a record enter again after its previous path ended? |
| `max_concurrency` | 1 to 50, default 10 | Targets processed at once in one evaluation. |
| `failure_policy` | `isolate` (default), `fail_fast` | See groups. |

## 6. Action catalogue

Only registered actions can be published. An unknown or unavailable action fails validation with a specific
message [PRD §7 "Unsupported capability"]. Every action is executed by the service that owns its effect.

| Action | Resources | Owning service | Effect identity |
| -- | -- | -- | -- |
| `send_invoice_reminder` | invoice | email service, reminder template (re-checks the invoice is still owed when it sends) | automation + step + invoice |
| `send_email` | invoice, customer, subscription | email service, `playbook_message` template, to the customer's contacts | automation + step + target + day |
| `notify_team` | invoice, customer, subscription | email service, `playbook_message` template, to one address | automation + step + target + day |
| `create_wallet` | customer | wallet service (same config model as customer onboarding) | automation + step + customer |
| `create_subscription` | customer | subscription service (same config model as customer onboarding) | automation + step + customer |
| `update_metadata` | invoice, customer, subscription | customer service: sets one key on the record's customer | automation + step + target + day |

`send_invoice_reminder` and `send_email` support review. The company control `playbooks_config.require_review`
(default `true`) makes them wait for a person unless the step asks for nothing more; `require_review` on a step
always waits.

### Effect identity, retries and reruns [ERD §6A]

- The **effect key** names the logical business action: `automation_id`, `step_id`, target and business cycle.
  It does not include the revision, the occurrence or the Temporal attempt, so an edit or a new evaluation
  never resends a completed effect.
- **[IMPL] Business cycle** is the target ID for one-off effects, and the occurrence's evaluation date for
  repeating effects (`send_email`, `notify_team`, `update_metadata`). A repeating effect can therefore happen
  at most once per target per day.
- Before calling the owning service, the step claims the key in `automation_step_results` (unique index). If
  the key is held by a result that succeeded or is still open (running, waiting for review), the step is
  recorded as `skipped` with reason `already_done`. A key held by a result that failed, was skipped (rejected,
  timed out) or was cancelled never produced the effect, so the new attempt takes it over.
- Temporal retries the activity; retries never create a second result row. `attempts` counts them.
- A **deliberate rerun** (API `POST /automations/{id}/runs` with `rerun_of` and `repeat_effects: true`) is
  recorded with its own run ID, trigger `rerun`, the run it repeats and the actor; its effect keys gain the rerun's
  ID, so effects happen again only for that rerun. Without `repeat_effects`, a rerun still respects completed
  effects.

## 7. Execution model

```
schedule / manual / event
        │
        ▼
PlaybookRunWorkflow  (one per logical occurrence; workflow ID = run ID)
  1. bind:     create the run row and pin the published revision (idempotent on run ID)
  2. select:   page the adapter at a fixed evaluation time; count evaluated and matched
  3. dispatch: start one PlaybookTargetWorkflow per matched target (bounded concurrency)
  4. finish:   aggregate step results into the run's business outcome
        │
        ▼
PlaybookTargetWorkflow  (one per target per occurrence, or per target for `resource` participation)
  interprets the pinned step tree; waits use Temporal timers; approvals use signals;
  every action is an activity that re-reads the record, re-checks `when` and controls, claims the
  effect key, calls the owning service and records the result.
```

- **Revision pinning** [ERD §6A]: the run row stores the revision ID before any effect. Recovery of the same
  run reuses it; a newly published revision is used only by new occurrences. A `resource` participation keeps
  its revision until its path ends.
- **Participation identity**: the target workflow ID is `playbook-target-<run>-<target>` for `occurrence`
  participation and `playbook-target-<automation>-<target>` for `resource` participation. Temporal rejects a
  second start for a running ID, so a repeated scan leaves the existing participation alone instead of creating
  another [ERD trace 2]; the scan records nothing for that record.
- **Population boundary** [ERD §6A]: each occurrence fixes `evaluated_at`. Pages of 200 are read in creation
  order by offset; records created after `evaluated_at` are excluded and enter the next occurrence. Values are
  read while scanning (no snapshot); every effect re-checks current facts first. A record deleted during a scan
  can shift the offset by one; that record is picked up by the next occurrence.
- **Started runs finish**: a run that has started keeps its pinned revision until it ends, even if the
  Playbook is paused or archived meanwhile (archive cancels the record paths that are still waiting).
- **Temporal owns execution** [ERD §4]. Database rows are a projection for reporting. They never drive what
  runs next.

## 8. Reporting [PRD §7, ERD §7]

`automation_runs` holds one row per logical occurrence: trigger, revision, `evaluated_count`,
`matched_count`, execution status (`running`, `completed`, `failed`, `cancelled`) and business outcome
(`no_matches`, `completed`, `partial_failure`, `failed`, `running`).

`automation_step_results` holds one row per step per target per run (one consistent grain). Step and stage
counts are derived from it by `GROUP BY`. States: `pending`, `running`, `waiting`, `succeeded`, `failed`,
`skipped`, `cancelled`. Each row keeps its reason (`condition_not_met`, `already_done`, `settled`, …), an
`outcome` for messages (`queued`, `sent`, `delivered`, `failed`) and the owning service's reference.

The monitoring example from the PRD reads directly from these rows:

| PRD measure | Source |
| -- | -- |
| evaluated 1,000 / matched 120 | `automation_runs.evaluated_count` / `matched_count` |
| 30 qualify for the day-1 step | rows for that step not skipped with `condition_not_met` |
| 2 settle before sending | rows skipped with reason `settled` or `condition_not_met` on the pre-effect check |
| 28 attempted: 24 sent, 2 failed, 2 queued | rows with an effect, grouped by `state` and `outcome` |

Retries are counted in `attempts`, never as extra rows.

## 9. Worked examples

### A. High-value invoice follow-up (PRD example A, ERD trace 1)

```json
{
  "trigger": { "type": "schedule", "schedule": { "frequency": "daily", "local_time": "09:00", "timezone": "UTC" } },
  "target": { "resource": "invoice", "filter": { "all": [
    { "field": "invoice.total", "op": "gt", "value": { "amount": "10000.00", "currency": "USD" } },
    { "field": "invoice.amount_remaining", "op": "gt", "value": { "amount": "0", "currency": "USD" } }
  ] } },
  "steps": { "id": "root", "type": "group", "mode": "parallel", "steps": [
    { "id": "day_1", "type": "action", "action": "send_invoice_reminder",
      "when": { "field": "invoice.days_overdue", "op": "eq", "value": 1 },
      "inputs": { "subject": "A reminder about invoice {{invoice.number}}", "body": "…" } },
    { "id": "day_7", "type": "action", "action": "send_invoice_reminder",
      "when": { "field": "invoice.days_overdue", "op": "eq", "value": 7 },
      "inputs": { "subject": "Invoice {{invoice.number}} is a week overdue", "body": "…" } },
    { "id": "day_14", "type": "action", "action": "send_invoice_reminder",
      "when": { "field": "invoice.days_overdue", "op": "eq", "value": 14 },
      "inputs": { "subject": "Final notice for invoice {{invoice.number}}", "body": "…" },
      "review": "require_review" }
  ] },
  "settings": { "participation": "occurrence" }
}
```

Checks against the PRD and ERD:

- Day 1, 7 and 14 are independent: day 7 does not depend on day 1 having been sent.
- Equality stays equality (no switch to `gte`); missed days are skipped.
- A paid invoice fails the pre-effect re-check and is skipped with reason `settled`; other invoices continue.
- A worker crash after the reminder service accepted the request is recovered by the effect key: the retry
  finds the existing reminder and records it, without creating another.

### B. Soft reminder, wait, then branch by segment (PRD example B)

```json
{
  "trigger": { "type": "schedule", "schedule": { "frequency": "daily", "local_time": "09:00", "timezone": "UTC" } },
  "target": { "resource": "invoice", "filter": { "field": "invoice.days_overdue", "op": "eq", "value": 1 } },
  "steps": { "id": "root", "type": "group", "mode": "sequential", "steps": [
    { "id": "soft", "type": "action", "action": "send_invoice_reminder", "inputs": { "subject": "…", "body": "…" } },
    { "id": "wait_3d", "type": "wait", "duration": "P3D" },
    { "id": "stop_if_paid", "type": "exit", "reason": "settled",
      "when": { "field": "invoice.amount_remaining", "op": "lte", "value": { "amount": "0", "currency": "USD" } } },
    { "id": "by_segment", "type": "branch",
      "cases": [
        { "when": { "field": "invoice.customer.segment", "op": "eq", "value": "reliable" },
          "steps": [ { "id": "gentle", "type": "action", "action": "send_invoice_reminder", "inputs": { "subject": "…", "body": "…" } } ] },
        { "when": { "field": "invoice.customer.segment", "op": "eq", "value": "chronic_late" },
          "steps": [ { "id": "escalate", "type": "action", "action": "notify_team", "inputs": { "to": "ar@example.com", "subject": "Escalate {{invoice.number}}", "body": "…" } } ] }
      ],
      "default": [ { "id": "firm", "type": "action", "action": "send_invoice_reminder", "inputs": { "subject": "…", "body": "…" } } ] }
  ] },
  "settings": { "participation": "resource" }
}
```

One Playbook handles several segments after an action; it does not need one Playbook per segment.

### C. Customer onboarding (PRD example C, non-dunning journey)

```json
{
  "trigger": { "type": "event", "event": "customer.created" },
  "target": { "resource": "customer", "filter": { "field": "customer.metadata.plan_tier", "op": "eq", "value": "starter" } },
  "steps": { "id": "root", "type": "group", "mode": "sequential", "steps": [
    { "id": "wallet", "type": "action", "action": "create_wallet", "inputs": { "currency": "USD", "initial_credits": 100 } },
    { "id": "subscription", "type": "action", "action": "create_subscription", "inputs": { "plan_id": "plan_123", "currency": "USD" } },
    { "id": "tag", "type": "action", "action": "update_metadata", "inputs": { "key": "onboarding_wallet", "value": "{{steps.wallet.output.wallet_id}}" } }
  ] },
  "settings": { "participation": "resource", "reentry": "never" }
}
```

The steps run in order. If the wallet step fails, the later steps do not run (they are recorded as skipped with
reason `upstream_failed`), and the failure is shown on the wallet step. The last step uses the wallet step's output.

### D. Contract renewal approval (ERD trace 2)

```json
{
  "trigger": { "type": "schedule", "schedule": { "frequency": "daily", "local_time": "08:00", "timezone": "UTC" } },
  "target": { "resource": "subscription", "filter": { "all": [
    { "field": "subscription.status", "op": "eq", "value": "active" },
    { "field": "subscription.days_until_period_end", "op": "lte", "value": 30 }
  ] } },
  "steps": { "id": "root", "type": "group", "mode": "sequential", "steps": [
    { "id": "approval", "type": "approval", "title": "Renew {{subscription.id}} for {{subscription.customer.name}}?", "timeout": "P7D", "on_timeout": "exit" },
    { "id": "still_active", "type": "exit", "reason": "no_longer_eligible",
      "when": { "field": "subscription.status", "op": "neq", "value": "active" } },
    { "id": "mark", "type": "action", "action": "update_metadata", "inputs": { "key": "renewal_approved", "value": "true" } }
    // update_metadata tags the subscription's customer.
  ] },
  "settings": { "participation": "resource", "reentry": "after_completion" }
}
```

| ERD trace 2 scenario | Behaviour |
| -- | -- |
| Repeated scan finds the same subscription | The target workflow ID is per subscription, so the start is rejected and the existing path continues; nothing new is recorded. |
| Approval before the deadline | The decision moves the request to `approved` once, then the subscription is reloaded before `mark` runs. |
| Duplicate approval | `409 Conflict`; no second effect. |
| Timeout | `on_timeout: exit`; never treated as approval. |
| Approval after timeout | `409 Conflict`; the request stays `timed_out`. |
| Subscription cancelled while waiting | `still_active` exits after the decision. |
| Unauthorized approver | `403` from RBAC before the request is read. |
| Worker recovery | Temporal replays the same workflow; the approval request row is keyed by run, step and target, so it is not created twice. |

## 10. Validation rules (enforced on save and publish)

| Rule | When |
| -- | -- |
| JSON shape, step types, unique step IDs, depth ≤ 6 | save |
| Fields exist for the resource; operators and values fit the field type | save |
| Action exists, supports the resource, and its inputs pass the catalogue schema | save |
| Durations are ISO 8601 and between 1 minute and 365 days | save |
| `{{…}}` references name known fields or earlier steps | save |
| Name present, at least one action, trigger complete, schedule timezone valid | publish |
| Action available in this environment (for example email configured) | publish |

Drafts can be incomplete; publish is blocked with the full list of problems, each with a path such as
`steps.steps[1].inputs.subject` [PRD §7 "Invalid configuration"].

## 11. Storage and ERD alignment

| ERD | Implemented | Why |
| -- | -- | -- |
| `automations` | Same: identity, `state`, `version`, `published_revision_id`; plus `draft_revision_id`, and the published name and trigger copied for listing and event routing | One draft at a time; the list and the event router need no revision join |
| `automation_revisions` with `recurring_config`, `input_evaluation`, `config` | Same table; columns `trigger`, `target`, `steps`, `settings` (jsonb) | The four DSL parts, named as in the DSL |
| Extend `workflow_executions` with automation, revision, `logical_run_id` and outcome metadata | **Deviation:** a separate `automation_runs` table, one row per logical occurrence; the Playbook workflows are excluded from `workflow_executions` tracking | ERD §4 notes tracking is per physical run, non-fatal on failure and keyed by Temporal status. Runs need a unique occurrence key, typed counts and an outcome that the product lists and filters |
| `automation_step_results` (mixed node-summary/target grain, under review) | One consistent grain: one row per step per target per run. Summaries are `GROUP BY` | ERD §5 prefers a consistent grain with derived summaries |
| Approval requests | **Addition:** decision columns on the step result (`deadline`, `decision`, `decided_by`, `decided_at`) | A first-wins conditional update needs durable state; no separate table |
| No outbox | Same | Runs are bound before their workflow starts, and the occurrence key is unique |

Four tables in all. Migration: `migrations/versioned/postgres/20261207100000_playbooks.sql` (new tables only).

## 12. API

All under `/v1/automations`, permission entity `playbook` (read / write).

| Method and path | Purpose |
| -- | -- |
| `GET /catalog` | Resources with fields and events, actions with inputs and availability, company controls |
| `POST /` · `GET /` · `GET /{id}` | Create with a draft · list · read with draft, published version and publishing issues |
| `PUT /{id}/draft` · `POST /{id}/draft/discard` | Save the draft (`expected_version`) · discard it |
| `POST /{id}/publish` · `/pause` · `/resume` · `/archive` | Lifecycle; publish validates and syncs the Temporal schedule |
| `GET /{id}/revisions` · `POST /{id}/revisions/{rev}/restore` | Version history · copy an old version into the draft |
| `POST /{id}/preview` | Effect-free evaluation: evaluated, matched, per-step matches, a sample with step decisions |
| `POST /{id}/runs` · `GET /{id}/runs` | Run now (all records, one record, or a rerun) · run history |
| `GET /runs/{run_id}` · `GET /runs/{run_id}/results` | One run with per-step counts · step results with email delivery status |
| `GET /approvals` · `POST /results/{id}/decision` | Reviews and approvals waiting for a decision (filter by Playbook or exact record ID) · approve or reject (first decision wins; `409` after) |

## 13. Known limitations

- **Approver permission** is `playbook` write. There is no separate approver role or delegation yet (PRD §8
  "Controls" is open).
- **Event triggers** start from the system-event consumer (`internal/webhook/handler`), so they need webhook
  processing enabled in the deployment.
- **Selection reads every record** of the resource in pages of 200 and filters in memory. That is correct but not
  cheap for very large tenants; pushing simple filters into SQL is a follow-up.
- **One business cycle per day** for repeating effects: a `send_email` step sends at most once per record per day.
- **Missed schedule fires are skipped**, not caught up.
- **Runs older than Temporal retention** keep their database rows; their workflow history is gone.
