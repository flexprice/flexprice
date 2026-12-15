---
name: self-review
description: Use before opening or updating a pull request, or when asked to review your own diff. Runs the same five angles the flexprice/harness PR reviewer runs (security, infra, product, billing, practices) against the branch, so the bots and the maintainer only see what a person needs to judge.
---

# Self-review before the PR

This mirrors `flexprice/harness` `skills/pr-review` and `skills/review-{security,infra,product,billing,practices}`. When those skills change, change this file; when `AGENTS.md` changes, the harness skills follow it, not the other way round.

Work the diff the way the reviewer does: read the whole function around each hunk and every caller of a changed signature, table or response shape. A finding you cannot tie to a line and a concrete trigger is not a finding; fix it or drop it. Then walk the angles.

## Security

- Every new or changed query filters `tenant_id` and `environment_id`; raw SQL and ClickHouse too. An id taken from the request is loaded inside the caller's tenant before anything uses it.
- Cross-tenant reads only in the places the root `AGENTS.md` lists.
- New routes: auth middleware present, `@x-scope "read"` on a read-only POST, `"delete"` on finalize/void/destroy. Admin routes stay on the admin router.
- Nothing secret or personal in logs, error hints, responses or the activity snapshot; new domain fields carry `activity:"redact"` / `activity:"drop"` as needed.
- Webhook signatures compared in constant time and never skipped on error. No URLs from user input fetched without a guard.

## Infra

- Schema change → generated migration via `make migrate-generate`, edited per `ent/schema/AGENTS.md`, `make migrate-check` green. Indexes `CONCURRENTLY`; no `NOT NULL` without default on a live table; no drop or rename of a column the running version reads.
- New config key has a default in `internal/config/config.yaml`. New dependency provided in `cmd/server/main.go` for the right deployment modes.
- New Kafka topic or consumer group created where deploys run, not only locally. Consumers and activities idempotent. Workflow command order unchanged or versioned.
- Long work in a handler runs on the request context and dies with it; multi-step work that must finish once started needs a detached context or a workflow.
- Every ClickHouse query keeps the 90 GB `max_memory_usage`.

## Product

- API changes additive and optional; nothing renamed, retyped or made required. `make swagger` run; the spec in the diff.
- Rows created before the change still read, render and bill the same. A changed default is opt-in or has a migration plan.
- Webhook payloads, exports and provider sync unchanged unless the PR says so.
- The PR does what its title says; partial delivery is stated.

## Billing

- `decimal.Decimal` end to end; rounding once at the documented step; no currency or price-unit mixing.
- Periods half-open `[start, end)`; overlap is `startA < endB && endA > startB`.
- Every path that finalizes or pays an invoice (manual, cron, auto-finalize, paid in full, activities) goes through the same gate you added.
- Duplicate events and retries do not count or charge twice. Finalized and voided invoices stay immutable.
- Changed money logic has table-driven tests for zero, negative, nil, boundary and empty-aggregate inputs.

## Practices

- Reused, not reimplemented: `types.GetDefaultBaseModel`, `types.GenerateUUIDWithPrefix`, `types.NewDefaultQueryFilter` / `NewNoLimit…Filter`, the entity's `QueryOptions`, `FromEnt`/`FromEntList`, existing service methods, `decimal`, `types` enums.
- Errors: `ierr` with `Mark`, right sentinel, hint for the customer; repositories map `ent` errors, services pass them through.
- No `context.Background()` on a request path; ctx first on every I/O call; no ctx in a struct.
- No abstraction with one caller, no `bool`/`mode` flag that makes one function two, no query in a loop, no `map[string]any` where a DTO fits, no copy-pasted branches differing in one value.
- Interface change → in-memory store in `internal/testutil` updated. Functions under about 100 lines (funlen); a plain loop where a `lo` literal needs more than one statement or a branch, or one `lo` call feeds another (CL009); no `lo.Reduce`, `lo.FlatMap`, `lo.TernaryF` or `lo.Must` (forbidigo).
- Tests on `testutil.BaseServiceTestSuite`, table-driven, added to the existing suite; no `time.Sleep`.

## Output

Fix what you found. For anything you decide not to fix, write the one-line reason down for the PR body's Follow-ups, with a ticket when it is real work. Then run the checks under Verifying in the root `AGENTS.md`. Open the PR, with Problem, Change and Verification, only when the developer asked for one; otherwise report what you found and fixed.
