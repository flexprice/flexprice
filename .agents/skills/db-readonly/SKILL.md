---
name: db-readonly
description: Run read-only SQL against a Flexprice Postgres or ClickHouse environment (local, staging, prod-us, prod-india). Use when a question needs real data rather than code — a specific customer's subscriptions or invoices, event or usage volumes, row counts, whether a column is populated in practice, or reproducing a billing discrepancy.
allowed-tools: Bash(.agents/skills/db-readonly/bin/pg *) Bash(.agents/skills/db-readonly/bin/ch *) Bash(.agents/skills/db-readonly/bin/import-dbeaver)
---

# db-readonly

```bash
.agents/skills/db-readonly/bin/pg <profile> "SELECT …"
.agents/skills/db-readonly/bin/ch <profile> "SELECT …"
.agents/skills/db-readonly/bin/pg --list      # which profiles are configured
```

Both accept the query as the second argument or on stdin (use stdin for
anything multi-line), and return CSV with a header row. Credentials come from
the gitignored `.env`; never compose a `psql` or `curl` command yourself, and
never print a connection URL.

## The profile is mandatory

There is no default environment — every invocation names one, so no query
reaches production because a flag was forgotten.

**Run `--list` first; never assume a profile exists.** Profiles are whatever the
developer has in `.env`, and they differ per machine and per engine — `ch` may
have `staging` while `pg` does not. A profile is absent either because it is not
configured or because no verified read-only role exists for it. Either way, say
so and stop; do not substitute a different environment.

**Start at the lowest environment that can answer the question.** Schema shape,
"does this query work", "what are the enum values" → `local`. Only go to a prod
profile when the answer depends on real production data, and say which profile
you used in your reply. Never run exploratory or iterative queries against prod
— get the query right on `local` first.

## When a profile is missing or stale

`make db-profiles` re-probes every connection and reports each profile as
`in-sync`, `new` or `changed`, plus any `SKILL_DB_*` in `.env` that no live
connection produces. It writes nothing, and is pre-approved — run it whenever a
profile is missing or a query fails to connect.

Repairing it writes credentials, so that is the developer's call, not yours:
report what drifted and tell them to run `make db-profiles-sync`. The bare
report form is allowed; `--write-env` is deliberately not.

## Non-negotiables

**Filter on `tenant_id` AND `environment_id`, in every query, in both stores.**
Every table carries both. A query missing either is wrong even when it returns
plausible rows — it is reading across tenants. Get the ids first:

```bash
.agents/skills/db-readonly/bin/pg staging "SELECT id, tenant_id, environment_id, external_id
                                   FROM customers WHERE external_id = 'cust-123' LIMIT 5"
```

**Always bound the result.** `LIMIT` on every Postgres query. On ClickHouse also
bound time — `timestamp >= now() - INTERVAL 7 DAY` or an explicit range.
`events` is large; prefer `count()`, `uniqExact()` or a `GROUP BY` over
selecting rows, and never `SELECT *` on `events`, `events_processed` or
`raw_events` (`properties` alone can be large per row).

**Treat prod as prod.** Two different guarantees, so do not confuse them:

- Every profile runs read-only at the connection — Postgres with
  `default_transaction_read_only=on`, ClickHouse with `readonly`. A write is
  refused on *any* profile, including local.
- Production profiles are additionally backed by a role with no write grants (a
  replica or a SELECT-only user), verified by `bin/import-dbeaver`.
  **Local and staging profiles may hold writable credentials** — the wrapper is
  the only thing stopping a write there, so never bypass it.

The wrappers also set a 30s statement timeout. You cannot corrupt anything, but
you can still load a replica: no cross joins on event tables, no `pg_sleep`, no
`ORDER BY` over millions of rows to find a max (use `max()`).

ClickHouse additionally refuses any result over 10k rows outright
(`max_result_rows` with `result_overflow_mode=throw`): you get an error, never a
silently truncated answer. Add a `LIMIT` or aggregate rather than raising the
cap. Postgres has no row cap — only the timeout — so `LIMIT` there is on you.

**Don't paste personal data into the conversation.** Emails, names, addresses,
`metadata` blobs: aggregate, count, or select the id instead. If the user needs
a specific record, return the fields they asked about, not the whole row.

## Schema: read the codebase first

Cheaper and more complete than querying, and it gives you column semantics and
enum values a live `information_schema` read cannot:

| Store | Where |
|---|---|
| Postgres tables | `ent/schema/*.go` — one file per entity (74 of them), the source of truth |
| Postgres generated DDL | `ent/migrate/schema.go` — exact column names and types |
| Postgres hand-written migrations | `migrations/postgres/V*.sql` |
| ClickHouse tables | `migrations/clickhouse/*.sql` — `CREATE TABLE` plus ORDER BY keys and indexes |
| Enum values and status constants | `internal/types/*.go` |

Grep those before reaching for a query. Confirm against the live database only
when the replica may have drifted from the branch, or when you need to know what
is actually *populated* rather than what exists:

```bash
.agents/skills/db-readonly/bin/pg local "SELECT column_name, data_type FROM information_schema.columns
                                 WHERE table_name = 'invoices' ORDER BY ordinal_position"
.agents/skills/db-readonly/bin/ch local "DESCRIBE TABLE events"
```

## Which store

- **Postgres** — transactional entities: `customers`, `subscriptions`,
  `subscription_line_items`, `invoices`, `invoice_line_items`, `plans`,
  `prices`, `payments`, `wallets`, `credit_notes`, `journal_entries`, `meters`,
  `products`, `features`, `entitlements`.
- **ClickHouse** — `events`, `events_processed`, `meter_usage`, `raw_events`,
  `activity_logs`.

## Conventions that will bite you

- **Soft deletes.** Most Postgres tables have a `status` column; rows are
  retired, not deleted. Add `AND status = 'published'` unless you want retired
  rows. Check actual values with a `GROUP BY status` if unsure.
- **Money.** Amounts are `numeric` with a separate `currency`. Never sum across
  currencies; `GROUP BY currency`.
- **Time.** Postgres instants are whole microseconds. ClickHouse `events` are
  `DateTime64(3)` (ms) and `meter_usage` timestamps are whole-second window
  starts. Never equality-compare a timestamp across the two stores — use ranges.
- **Prefixed ids.** Ids are typed strings (`cust_…`, `subs_…`, `inv_…`), not
  UUIDs — except `tenant_id` and `environment_id`, which may be UUIDs or
  `env_…`. Quote all of them.
- **Databases differ by profile.** Production Postgres is `prod_flexprice`,
  local is `flexprice`. The profile's URL already encodes this.

## Reporting results

Name the profile and the filters you used, and the row count you got, so the
user can tell a genuine zero from a mis-scoped query. If a result is empty, say
which filter is the likely cause before concluding the data isn't there — a
wrong `environment_id` returns zero rows just as convincingly as an empty table.
