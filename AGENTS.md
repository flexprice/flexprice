# Flexprice backend

Flexprice is monetization infrastructure for AI-native and SaaS companies: usage metering, credits, pricing, invoicing and payments. It is one Go service (Gin, Uber FX, Ent, Temporal, Kafka) over PostgreSQL and ClickHouse that `FLEXPRICE_DEPLOYMENT_MODE` splits into `api`, `consumer`, `temporal_worker` and `admin` processes. The core is AGPLv3; `internal/ee/` is commercial.

`CLAUDE.md` includes this file. A directory's own `AGENTS.md` adds what is specific to that directory and is loaded when you work there; `ent/schema/AGENTS.md`, `internal/repository/ent/AGENTS.md` and `internal/activity/AGENTS.md` carry the schema, repository and activity-log conventions. Commands, local stack and environment setup: [docs/operations/development.md](docs/operations/development.md).

## What we never compromise on

1. **Money is right.** An invoice, wallet balance or payment is either exactly right or clearly failed. Every write path that touches them is idempotent and safe to retry, because Kafka redelivers and Temporal replays.
2. **Tenants never see each other.** Every row carries `tenant_id` and `environment_id` and every query filters on both. The only cross-tenant reads are listed under [Multi-tenancy](#multi-tenancy).
3. **The API is a contract.** SDKs and the MCP server are generated from `docs/swagger`. A DTO change ships with the regenerated spec, and existing fields keep their meaning.
4. **Open at the core.** Users run forks of this repo. `internal/ee/` is the commercial boundary: nothing outside it may depend on a paid service, a hosted endpoint or a Flexprice-only secret, and nothing inside it may be the only way to run the server. Today the server still reaches into `internal/ee` directly, from `cmd/server/main.go` and from `internal/api/router.go`; that is the gap to close, not a licence to widen.

## A note from the maintainers

We like small systems that make the correct behaviour unsurprising. Find the real constraint, then fight for the smallest change that satisfies it. Do not preserve complexity because it exists, and do not add machinery because it looks thorough.

Use `discover` before adding an abstraction. Most of what you need already exists: a service method, a builder, a `testutil` store, a flow in `docs/FLOWS`. Search for it, read it, extend it. A wrapper around an existing method, a near-copy of an existing function, or a branch for a state the code cannot reach are the three things reviewers reject most.

Write for the reader, not for the token count. A 20-line function with a guard clause and a named intermediate value beats a 6-line one that nests three calls. Never compress code to save output. Keep a tiny check inline when repeating it in up to three places is clearer than introducing a helper. Extract shared decisions that must stay consistent, and keep helpers in the file that owns the behaviour, even in large files like `invoice.go` and `subscription.go`. Create a separate file when the logic has a distinct responsibility worth navigating to on its own.

These are good defaults, not laws. The developer's preferences override them. If a rule here fights the task in front of you, say so plainly and get a human decision before breaking it.

Shared workflows live in [Flexprice Harness](https://github.com/flexprice/harness). With access, run `./tools/install-skills.py --profile backend` from that checkout. On forks or machines without Harness, follow the equivalent steps here directly. The checks and review requirements still apply.

## Glossary

- **tenant**, **environment**: the isolation boundary and the production/development split under it. Every entity is scoped to both.
- **billing entity**: the legal entity a connection belongs to when billing entities are on. See [Billing entity scope](#billing-entity-scope).
- **customer**, **plan**, **price**, **subscription**, **line item**: who is billed, the catalogue, one charge, the customer's active plan, one priced row on it.
- **period edge**: a billing period boundary. Edges are whole seconds; see [Time precision](#time-precision).
- **invoice**: `draft` is recomputable, `finalized` is a document, `voided` is dead. Finalize and void are one-way.
- **wallet**, **credit grant**, **commitment**: prepaid balance, an allocation into it, and a promise to spend that is billed by **billing terms** and **instalments**.
- **meter**, **event**, **meter_usage**: what we measure, one raw usage record, the windowed aggregate ClickHouse serves.
- **feature**, **entitlement**: a capability and the customer's allowance for it.
- **connection**, **provider**: a tenant's credentials for Stripe, Razorpay, Chargebee or another integration, and the adapter that uses them.
- **activity log**: the per-entity write history an ent hook captures and ClickHouse stores.
- **you**: the agent reading this. **we**: the maintainers. **user**: a Flexprice customer's engineer calling the API.

## Ways to hurt yourself

1. **Migrating the wrong database.** `make migrate-ent` reads `.env`, which may point at a shared or production database. Local work uses `make migrate-local`, which reads the committed `.env.local`.
2. **A query without both tenant filters.** It is a data leak, not a bug. Every repository method takes them from ctx through `types.GetTenantID` and `types.GetEnvironmentID`; new queries copy that pattern.
3. **A provider call outside its billing entity.** Before any `IntegrationFactory.Get*`, `connectionRepo.GetByProvider` or provider client, put the owning entity in ctx with `BillingEntityService.ScopeTo*`. Never fall back to the default entity or the first connection.
4. **A count-only bulk write on a tracked entity.** `Update()…Save()` and `Delete()…Exec()` hide their rows from the activity log. Use `SaveReturning` / `ExecReturning`. Lint CL004.
5. **Hand-editing generated code.** `ent/` (except `ent/schema`), `api/{go,python,typescript}` and `docs/swagger` are outputs; edit the schema or the handler annotations and run the `make` target. `make generate-migration` is a legacy target; migrations follow `ent/schema/AGENTS.md`.
6. **`time.Now()` in business code.** Use `clock.Now()`. Lint LL010.
7. **Running repo-wide checks in a loop.** `make test` runs thousands of tests. While iterating, run the suite beside your change (`go test ./internal/ee/service -run TestWalletServiceSuite`), then the checks under [Verifying](#verifying) before you push. CI runs the full suite.

## Where code lives

| Path | What is there | Rule |
|---|---|---|
| `internal/domain/<entity>/` | Models, repository interfaces, builders, `FromEnt` | Depends on nothing above it |
| `internal/repository/ent/`, `internal/repository/clickhouse/` | Repository implementations | The only packages that run queries; see `internal/repository/ent/AGENTS.md` |
| `internal/ee/service/` | All business logic; `ServiceParams` in `factory.go` wires it | Keep related helpers with their service. Name new files for distinct responsibilities. |
| `internal/ee/service/{admin,revenue,selfbilling}/` | Sub-domains with their own `AGENTS.md` | |
| `internal/ee/journeys/` | Tests that follow one customer through several features and periods | See its `AGENTS.md` |
| `internal/api/v1/`, `internal/api/dto/` | Public handlers and wire types | Parse, validate, delegate, respond |
| `internal/api/admin/` | Operator handlers, admin mode only | Never mounted on the public router |
| `internal/integration/<provider>/` | Provider adapters behind `internal/integration/factory.go` | Gateway SDK types stay here |
| `internal/temporal/` | Workflows, activities, `registration.go` | Activities are idempotent |
| `internal/activity/` | Activity log registry and hook | |
| `internal/clock/` | The storage precision contract | |
| `internal/types/` | Enums, filters, ids, ctx accessors shared by every layer | An enum is a Go type here, never a string column |
| `internal/testutil/` | In-memory stores and `BaseServiceTestSuite` | Tests use these, not mocks of business logic |
| `cmd/server/main.go` | Every FX provider | A new dependency is registered here |
| `ent/schema/` | Data model | See `ent/schema/AGENTS.md` |
| `migrations/versioned/` | dbmate SQL, Postgres and ClickHouse | New file sorts last; `make migrate-check` passes |
| `docs/FLOWS/`, `docs/design/` | How a flow works end to end; dated design docs | Update the flow doc when the flow changes |

There is no internal/service package any more; business logic lives in `internal/ee/service/`.

## Hit every surface

The commonest defect is a change that works on the path you tested and is missing everywhere else. Before you call work done, walk this list and say which entries applied.

- **API shape.** Handler, DTO, validation, Swagger annotation with `@x-scope` where the HTTP method does not match the semantics, `make swagger`. The SDKs and MCP server follow from the spec.
- **Both entry points.** A behaviour reachable from the API is usually also reachable from a Temporal workflow, a Kafka consumer or the admin API. That only works when it is a service method, not handler code.
- **Preview and real.** Invoice preview, subscription change preview and usage analytics must agree with what finalize and billing actually produce.
- **The way back out.** Create needs cancel or void, pause needs resume, a schedule needs delete. A one-way door that is not meant to be one is a bug.
- **Billing entities on and off.** `ScopeTo*` is a no-op when billing entities are off, so a missing scope only shows up on. Test the provider path with billing entities enabled and an owned connection.
- **Activity log.** A new entity that users act on is registered in `internal/activity/entities.go`; a new state change declares its action. Procedure: `internal/activity/AGENTS.md`.
- **Webhooks and events.** A new provider webhook event is listed in `cmd/migrate/data.json`. A new system event has a consumer that tolerates duplicates and arrival out of order.
- **Backfill.** A new aggregation handles the events that already exist.
- **The in-memory store.** A new or changed domain repository method is mirrored in `internal/testutil/inmemory_<entity>_store.go`, or the service tests cannot run.
- **Docs.** If the change makes a `docs/FLOWS` page or an `AGENTS.md` inaccurate, fix it in the same PR.

## Hard invariants

### Layering
Handlers call services and nothing else. Domain interfaces live in `internal/domain`, implementations in `internal/repository`. Gateway SDK types never leave `internal/integration`. New dependencies are provided in `cmd/server/main.go`. Lint CL002.

### Multi-tenancy
Every entity carries `tenant_id` and `environment_id`; every query filters on both. The admin portal may resolve a tenant from an operator-supplied email, only inside `internal/ee/service/admin`. Self-billing may read hourly event counts, invoice totals, environment types, billing scopes for tenants with usage and published tenant IDs filtered by billing scope across tenants, only inside `internal/ee/service/selfbilling` through `domain/selfbilling.ClickHouseRepository` and `PostgresRepository`. System maintenance jobs (Temporal crons and startup reconciles) may list ids across tenants, and every follow-up read or write runs in a context scoped to that tenant and environment; the current jobs are the stale export run sweep (`ListStaleExportTasks`, then `FailStaleExportTask`), the export schedule timeout reconcile, checkout session expiry, wallet expiry and the daily ARR replay (`ARRReplayCron`: `ListEnabledEnvironments`, then `StartReplay`) and the all-environments ARR backfill (`ARRBackfillWorkflow`: `ListEnabledEnvironments`, then `StartBackfill`) and early cycle invoices (`ListEarlyCycleEnvironments`, then `ListEarlyCycleSubscriptions` per environment), and a new job joins this list in the same PR. Those are the only cross-tenant reads.

### Event processing
Handlers are idempotent. Order is by event timestamp, not arrival. Every Kafka consumer and Temporal activity is safe to retry. ClickHouse queries carry the hardcoded `max_memory_usage` of 90 GB; analytics reads go to ClickHouse, transactional reads and writes to PostgreSQL.

### Time precision
Every stored instant is whole microseconds, because lib/pq rounds nanoseconds half-up. Four boundaries hold the contract, and business code never calls `.Truncate(time.Microsecond)`: `clock.Now()`; the Gin bindings in `internal/rest/middleware/binding.go`; the Temporal interceptor in `internal/temporal/interceptor/time_precision_interceptor.go`; the ent hook in `internal/postgres/ent_hooks.go`. Billing period edges are whole seconds (`CreateSubscriptionRequest.ApplyDefaults` drops the fraction). A commitment date within a second after an edge is that edge (`atPeriodEdge`). ClickHouse keeps its own precision (`DateTime64(3)`) and event timestamps are never exact-compared against stored rows. Lint LL010 and CL005.

### Activity log
Writes to registered entities return their rows. New fields on a registered domain struct are stored in the snapshot unless tagged `activity:"redact"` (secrets, provider payloads) or `activity:"drop"` (bookkeeping, personal data). Actors are ids only. The full procedure is `internal/activity/AGENTS.md`.

### Billing entity scope
Each connection belongs to one billing entity. Lookups return only the connection of the entity in ctx and return none when ctx has no entity but owned connections exist. Scope once at the service entry point with `ScopeToCustomer`, `ScopeToInvoice`, `ScopeToSubscription`, `ScopeToPayment` or `ScopeToConnection` and pass that ctx down.

### Observability
Log through the injected `internal/logger` with ctx first. `Error` always carries an `"error"` field. `Warn` is for bootstrap only; a recovered or skipped condition is `Info`. Log meaningful state changes, failures and operational decisions with their ids, at the boundary that owns the failure. Details: `internal/logger/README.md`. Lint LL001–LL010 (`make lint-ci`).

## Code shape

- **Names.** Clarity over brevity; length grows with distance from the declaration. Name a value for what it holds, not its type: `pricesByID`, not `priceMap` (lint CL007). Receivers are one or two letters and consistent across a type. Packages are named for what they provide; no `utils`, `helpers`, `common` (lint CL006).
- **Functions.** Guard clauses and early returns; the happy path reads top to bottom unindented. Over about 100 lines or three levels of nesting, extract a function named for what it does. Avoid several same-typed parameters in a row and nil-tolerant parameters that fork behaviour.
- **Readable, not short.** No crammed one-liners and no `lo` chains written to save lines: one step per line, a blank line between logical steps, and a plain loop in place of `lo.Map`/`lo.Filter`/`lo.Reduce` when the function literal needs more than one statement or any branch, or when one `lo` call feeds another. `lo.ToPtr`, `lo.FromPtr`, `lo.Uniq` and a single-statement `lo.Map` are fine. Lint CL009. `lo.Reduce`, `lo.FlatMap`, `lo.TernaryF` and `lo.Must` are not used at all: an accumulator, a flatten, a lazy branch and a panic each read better written out (forbidigo).
- **Enums and constants.** An enum is a Go type with constants and a `Validate()` in `internal/types`, used everywhere including the ent schema (`ent/schema/AGENTS.md`). No string literals for statuses, types or providers where a type exists. A question about an enum value (`status.IsEditable()`) and a named set of its values live on the type in `internal/types`, never as a helper or a `[]types.X` var in the package that happened to need them first; lint CL008.
- **Structs.** New structs are private with constructors and nil-safe getters. Two exceptions by long convention: domain models (`internal/domain`) have exported fields and are mutated through their builders; wire types (DTOs, Temporal inputs, config) keep exported fields for JSON.
- **Builders.** Update a domain entity through its builder. If none exists, add one that takes the existing entity and sets only what changed.
- **Errors.** Build errors with `ierr`: `ierr.WithError(err).WithHint(...).WithReportableDetails(...).Mark(ierr.Err…)`. Repositories map ent errors to sentinels (`internal/repository/ent/AGENTS.md`); services return repository errors without re-wrapping. Never `fmt.Errorf` or bare `errors.New` across a layer, never `err.Error()` in a response body. Return errors from helpers; log at the boundary. Lint CL011.
- **Context.** Tenant and environment ride on ctx. Never `context.Background()` or `context.TODO()` on a request, workflow or consumer path; never store ctx in a struct. A compensating action that must outlive a cancelled request uses `context.WithoutCancel(ctx)`. Lint CL010.
- **Comments.** Default to none. One to four lines for a constraint, an external quirk, or an invariant the code cannot show. No restating the name, no narrating steps, no history, no ticket numbers, no section dividers. A TODO links its ticket. Document exported symbols with what they are for; skip methods that implement an interface. Lint CL001.
- **Lint suppressions.** A suppression always carries its reason: `//lint:ignore CL007 <why>` for codelint (lint CL000), `//nolint:<linter> // <why>` elsewhere. A PR that adds one needs a human reviewer to agree with it.

## Tests

A test earns its place by failing for a mistake that a customer, or the person on call, would notice. A green run, a line count and coverage are not reasons to keep one.

**Before you keep a test, answer three questions.** If one answer is no, delete the test.

1. Which realistic mistake makes it fail? Name the wrong amount, state, leak or lost write, put it in the code and watch the test reject it (`verify`).
2. Would we hotfix that mistake? Money, tenant isolation, security, data loss, migrations and provider protocols always qualify.
3. Does nothing else catch it: a type, a lint, or a test that already exists?

Checks you ran to convince yourself are evidence for the pull request, not tests to commit. `Tests kept: none` with the evidence beside it is a good answer.

**Start from what customers do.** Of 231 past billing fixes, four in five needed two or more features together, nearly nine in ten failed every time the steps were followed, and one in twenty-five was a race.

- **Features used together, or a billing period passing:** add a step to a journey in `internal/ee/journeys`.
- **A rule inside one feature:** add a row to the table beside that code, at the lowest layer that fails without the fix. Do not repeat it at every call site.
- **Doing it twice** (retry, redelivery, double click): one test per operation, checked on the stored result. Further interleavings of the same guard are not worth keeping.
- **SQL, constraints, locks and column types:** a `pgintegration` test. An in-memory store cannot prove them.

**Do not test** what types guarantee, getters, wording, the in-memory stores, that a mock was called, input our own code never produces, several unlikely conditions stacked together, or a store failing at one exact line. There is always one more edge case; stop at the ones above.

**How to write it**

- **Extend before you add.** When a suite or table already covers the function, add a row or an assertion there. A new test file is for a new source file, not a new scenario; reviewers will ask you to move it.
- **Shape.** Table-driven with one scenario per row and a name that says the behaviour. A test over 100 lines that is not a table is several tests. Use `testutil.BaseServiceTestSuite` and the in-memory stores; never mock business logic.
- **Assert the outcome.** Check the amount, state or row, with expected amounts worked out by hand and written as literals. `NoError` alone proves nothing. Compare amounts by value (CL015), and what calls left behind, not how many were made (CL016).
- **Store a row that must not come back.** A test of a query or a total also stores another customer's or subscription's row. Without one a dropped filter goes unnoticed; when we dropped 333 filter and parameter assignments in the service package one at a time, about seven in ten did.
- **Determinism.** No `time.Sleep`, no polling, no calendar arithmetic on today's date (CL017). Use a fixed date or a `synctest` bubble, drain the queue, assert on the persisted result. An unconditional `t.Skip` is a quarantined test and needs `// quarantine: FLE-1234 <why>` on the line above. Lint CL003 covers this and the 100-line shape rule.
- **Bug fixes** start with the fewest tests that fail on `develop` for that reason, then the fix, as separate commits in that order, so the history shows the test failing before the change that makes it pass.

`make lint-changed` prints how many cases and lines of tests a branch adds, less those it removes. Past 10 cases or 200 lines it asks you to go through the three questions again; list what is left under `Tests kept` in the pull request.

## What review will check

Every PR is reviewed by CodeRabbit (`.coderabbit.config.ts`) and Devin, then by a maintainer. The harness reviewer (`flexprice/harness`, skills `pr-review` and `review-{security,infra,product,billing,practices}`) is being piloted and runs only on PRs it is pointed at. The bots judge changed lines against the rules in this file; a maintainer should only have to think about the design. Clearing these is the author's job, not the bots': run the `self-review` skill before you open the PR and before every push to it, and say in the PR body that you did. Reviewers may send back a PR that skipped it.

- **Security.** Both tenant filters on every query, raw SQL and ClickHouse included. An id from the request is loaded inside the caller's tenant before use. New routes carry auth middleware and the right `@x-scope`. Secrets and personal data never reach logs, errors, responses or the activity snapshot. Webhook signatures are compared in constant time and never skipped on error. A URL that came from a user is fetched only through an allow-list, never as given.
- **Infra.** Migrations follow `ent/schema/AGENTS.md`: additive, guarded, `CONCURRENTLY` for indexes, a real `-- migrate:down`. Old and new code run side by side during a deploy, so a column the running version reads is never dropped or renamed in one step. Schema and migration changes (`ent/`, `migrations/`) must ship in their own PR with no implementation code mixed in; if a PR mixes them, do not approve it and ask the author to split. New config keys have defaults in `internal/config/config.yaml`. New services are provided in `cmd/server/main.go` for the deployment modes that need them.
- **Product.** API changes are additive and optional; the spec is regenerated; existing rows created before the change still read, render and bill the same; a changed default is opt-in or has a migration plan.
- **Billing.** `decimal.Decimal` end to end, rounding once at the documented step, no currency mixing. Periods are half-open `[start, end)`. Every path that finalizes or pays an invoice goes through the same checks. Changed money logic has table-driven tests for the edges.
- **Practices.** Reuse `types.GetDefaultBaseModel`, `types.GenerateUUIDWithPrefix`, `types.NewDefaultQueryFilter`, the entity's `QueryOptions`, `FromEnt`/`FromEntList` and the existing service methods instead of reimplementing them. No abstraction with one caller, no flag argument that makes one function two, no query inside a loop where a bulk method exists, no interface change without its in-memory store.
- **Correctness.** Every write path: what must succeed together runs in one transaction and side effects (Kafka, Temporal, webhooks, gateway calls) run after commit; guards are read on the locked row, in the lock order every other path to that row uses; a retry, redelivery or double click cannot apply twice, and the unique index, status guard or idempotency key that prevents it is named; nothing kept in process memory is work a second pod or a restart would repeat or lose.

Severity as reviewers use it: `critical` is data loss, a cross-tenant leak, wrong money or an outage; `high` is a real bug on a plausible path or a deploy that breaks running traffic; `medium` is an edge-path bug or missing test for changed business logic; `low` and `nitpick` are the rest.

## Verifying

- While iterating: `go test ./internal/<pkg> -run <Suite or Test>`.
- Before you push: the `self-review` skill, then `make check-changed` with `LINT_BASE` set to the PR target ref (see the operations doc), plus `make migrate-check` when you added a migration and `make swagger` when you changed a DTO or handler.
- Behaviour that spans services, Kafka or Temporal gets one pass on the local stack (`make run-local`, see the operations doc) or on staging. Say what you ran and what you saw.
- CI runs the full suite, loglint and the agent-docs check on every pull request, and changed-line checks on every PR except releases into `main`. Stacked PRs compare against their immediate base.

## Pull requests

- Never open a PR unless the developer asks. Feature branches go to `flexprice/flexprice:develop`; `main` is releases only.
- Self-review is mandatory. Run the `self-review` skill before opening the PR and before every push to it, fix what it finds, and put what it found under Verification in the body. Compare the full diff from the merge base with the target branch, include untracked files, and confirm the intended changes are committed before pushing. Review the six angles under [What review will check](#what-review-will-check) against the rules in this file.
- One problem per PR. Title in conventional-commit form, plain language: `fix(wallet): compute balance changes from the locked row`. Body: Problem, Change, Verification (what you ran and what you saw, each claim marked measured or inferred), Tradeoffs when you rejected an alternative a reviewer would otherwise ask about, and the follow-ups you accepted but are not fixing here.
- **Hard bifurcation for `ent/`, `migrations/`, and API contract changes.** Schema/migration changes (`ent/schema/`, generated `ent/`, `migrations/`) go in a dedicated PR containing only those changes — no domain, repository, service, handler, or test implementation mixed in. Public API contract changes (`internal/api/dto/`, `internal/api/v1/` contract/annotations, and regenerated `docs/swagger/`) likewise go in their own contract-only PR without business-logic implementation. These PRs require human review (never auto-approved); reviewers must not approve (and must comment to split) any PR that mixes `ent/` or `migrations/` changes with other code.
- Review replies name the commit and the proof: `Fixed in 3afe93e: reused afterCommit, dropped the ent hook.` or `Not changing: <reason, with the invariant or data that supports it>.` A valid finding you defer gets a ticket and a line in the PR body, not a promise in a thread.
- Verify each bot finding against the source before acting on it. Fix the real ones; dismiss the rest with a written reason. Stop when the bots are green on the latest commit. Use `babysit-pr`. Resolve conflicts by merging the PR base into the head. Batch verified fixes before pushing. Reply in the original thread with evidence and leave unresolved decisions to a maintainer. Never force-push or merge the PR during monitoring.
- Review comments do not widen the PR. A fix the reviewer asked for that is not this problem is a follow-up.

## Documentation

- Most changes need no documentation; agents and people can read the code.
- `docs/FLOWS/` explains how a flow works across layers. Update it when the flow changes; do not append a second account.
- `docs/design/` holds dated design docs. Decisions and their reasons go there, not in code comments.
- An `AGENTS.md` carries constraints, invariants and traps for its directory, with a one-line `CLAUDE.md` beside it containing `@AGENTS.md`. Never a feature list, a file catalog or a command dump. Every repository path it names in backticks (one that starts with a tracked top-level directory, such as `internal/` or `docs/`) or a relative link must exist (`make check-agent-docs`); a bare filename may live anywhere in the tree. For any tracked file matching the glob `.agents/skills/*/SKILL.md`, the check also verifies that the frontmatter names the skill after its directory and describes when to use it.
- Do not commit plans, research notes or agent scratch files. The merged PR is the record.

## Enforcement

Use `correct` when the same mistake appears in two independent PRs. Prefer a type, then a lint, then a test, prose last. The PR adding a rule links both reviews and their fixes and shows the replay results.

| Gate | Checks | Scope |
|---|---|---|
| `make lint-ci` (loglint LL001–LL010) | ctx-first logging, `"error"` field, `Warn` only in bootstrap, no `fmt.Print*`, `clock.Now()` | whole repo; CI on pushes and PRs into `main`, and inside `lint-changed` on other PRs |
| `make lint-changed` | [Blocking codelint rules CL000–CL011](tools/lint/README.md#codelint-rules) and loglint | codelint on lines changed from the PR base, loglint on all of `internal/` |
| `make lint-changed` (advisory) | CL012 flags competing expansion enums, CL013 missing Ent enum typing in mappers and CL014 literal enum defaults in `ent/schema`. In tests, CL015 flags amounts compared by structure, CL016 counted calls and CL017 calendar arithmetic on today's date. Test growth past 10 cases or 200 lines. | Changed lines only. Warnings do not block. |
| `make lint-go` (golangci-lint, `.golangci.yml`) | functions over 100 lines or 3 levels deep (funlen, gocognit, nestif), Go naming and guard-clause shape (revive), `//nolint` with a reason (nolintlint), no `lo.Reduce`/`FlatMap`/`TernaryF`/`Must` (forbidigo), gofmt and goimports | lines changed from the PR base, except on PRs into `main` |
| `make check-agent-docs` | every backticked path under a tracked top-level directory, brace group, bare filename and relative link in an `AGENTS.md` or skill file resolves; a skill's frontmatter names it after its directory and has a description | tracked `AGENTS.md` files and matches for the `.agents/skills/*/SKILL.md` glob, CI |
| `make migrate-check` | migration order, checksums, Ent/SQL sync, ClickHouse parity | `migrations/`, CI |
| CodeRabbit (`.coderabbit.config.ts`) | the review themes above, on changed lines only | pull requests |
| Harness reviewer (`flexprice/harness`) | the six angles under [What review will check](#what-review-will-check) | pull requests it is pointed at, while piloted |

The struct and builder conventions in [Code shape](#code-shape) are review-enforced today.
