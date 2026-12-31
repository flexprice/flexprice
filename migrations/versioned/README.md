# Versioned migrations

Every schema change ships as a reviewed SQL file. `dbmate` applies what a database
has not seen yet and records it in `schema_migrations`.

This replaces Ent AutoMigrate as the deploy mechanism. Ent stays the *source of
truth* for the schema and the CI oracle; it no longer runs against a real database.

```text
migrations/versioned/postgres/               the timeline, baseline first
migrations/versioned/clickhouse/             ClickHouse, single node
migrations/versioned/clickhouse/replicated/  ClickHouse, replicated cluster
migrations/clickhouse/                       ClickHouse, what a default install applies
scripts/migrations/                          adoption + the CI gates
```

`migrations/baseline/` holds the schema snapshot the timeline starts from.
`migrations/postgres/` is the older set of Postgres scripts, which Compose still
runs when it creates the database. Neither takes new changes.

## Two kinds of database

**A new one** gets the whole timeline. `20260819000000_baseline.sql` builds the
schema, then everything after it applies. Nothing special to run.

**An existing one is adopted** — its versions are recorded and nothing executes:

```bash
make migrate-adopt url="postgres://..." dry=1   # print the plan, write nothing
make migrate-adopt url="postgres://..."         # record everything written so far
```

Run the dry pass first. This is done by hand, once per deployment and per client,
against production.

Only migrations added *after* that point ever run there. That is deliberate: the
existing files describe history each deployment already lived through by its own
route. India prod grew under AutoMigrate, GCP staging was DMS-migrated from AWS into
AlloyDB and then diverged — measured on 2026-08-26, by 610 catalog lines. Replaying
that history would be wrong, and `20260825000400` would drop a live uniqueness index
on staging.

**Forgetting to adopt is safe.** The baseline is the first migration, so it hits
`CREATE TABLE` on a table that already exists and stops with nothing recorded —
rather than applying later migrations to a schema nobody checked.

Once every current deployment is adopted, adoption is only needed for a database
that predates all this. New ones take the normal path.

## The rule for everything after the baseline

Migrations run on deployments you cannot inspect, so **do not assume a starting
state**. Guard on `to_regclass(...)` before touching a table, prefer matching
indexes on shape over Ent-derived names, and make re-running a no-op.

The `20260825000100`–`000400` entitlements migrations predate this rule and assume
India prod's layout. They are applied there by hand.

## How it runs on a deployment

Nobody applies migrations by hand. Both deploy paths run the same command,
`./migrate postgres up`, from the image being deployed — so the migrations that
run are always the ones that shipped with the code.

**Kubernetes / Helm** (GCP, and every client running the chart). The migration
Job is a `pre-install,pre-upgrade` hook, so it completes before any pod rolls.
Step 7 of that Job is `run-postgres-migrations`, gated on
`migration.steps.dbmate`. A client who will not allow a migration Job sets
`migration.enabled: false` and runs the same command themselves.

**AWS / ECS.** The `migrate` job in `.github/workflows/deploy.yml` runs one
task per target before the canary and before the production rollout, built from
the API service's own task definition so it inherits the same secrets, role,
subnets and security groups the application uses. A non-zero exit blocks every
deploy job.

Migrations therefore land **before** the new code, and on ECS before the
production approval gate. That only works because migrations are additive by the
rule above: the running old code keeps working against the migrated schema, and
a rejected approval leaves a schema the old image still serves.

The Job prints `--status` before applying, so the log says what was pending even
when a migration then fails. dbmate commits transactional files one at a time.
A concurrent index build runs outside a transaction and can finish before
dbmate records the migration version.

To see what a database would receive without touching it:

```bash
./migrate postgres up --status
```

## Everyday change

```bash
# 1. edit ent/schema/x.go
make generate-ent

# 2. draft the migration — writes the file with the DDL already in it
make migrate-generate name=add_currency_to_invoices

# 3. EDIT the draft, then verify
make migrate-check
```

`migrate-generate` builds a throwaway database the way a fresh install is built,
asks Ent what is still missing, and writes that DDL into a new dbmate file. You do
not write SQL from scratch. If nothing is missing it says so and writes nothing.

Columns and tables come out with `IF NOT EXISTS` already applied — deployments hold
different schemas, so a migration may meet something that already exists. Index
creation deliberately does not: the draft is meant to gain `CONCURRENTLY` by hand,
and `IF NOT EXISTS` on a concurrent build silently skips an INVALID index left by an
earlier failure.

**The draft is not the answer.** It has no `CONCURRENTLY`, no lane placement, and a
`TODO` where the down block goes. Editing it is the review step, and it is where the
decisions in this document get applied.

**To run the SQL you drafted,** use `make migrate-up` with `DATABASE_URL` set to an
empty local database. It stops at the baseline on a database built by
`make migrate-local`, which syncs tables from the Ent schema and does not run
these files. Never use `make migrate-ent`: it reads `.env`, which can point at
production.

Use `make migrate-new name=...` for an empty file when the change is not something
Ent models — data backfills, functions, anything hand-written.

## Rules

**One logical change per file.** dbmate runs a file in one transaction; small files
keep the blast radius of a failure small.

**Always write `-- migrate:down`,** even if it is only a comment explaining why
reversal is unsafe. A silent empty down is unreadable in six months.

**`transaction:false` files hold exactly one statement.** dbmate sends the body as a
single multi-statement query, which Postgres wraps in an implicit transaction — so
`CREATE INDEX CONCURRENTLY` fails if anything precedes it, including a `SET`.

**Timeouts come from the connection, not the file**, because a `transaction:false`
file may hold exactly one statement and there is no room for a `SET`. Apply through
the wrapper rather than a bare `dbmate up`, which does not set them:

```bash
make migrate-up                      # or: ./scripts/migrations/apply.sh <dir>
```

It sets `lock_timeout=3s` so a blocked `ALTER` gives up instead of queueing every
query behind it, and `statement_timeout=0` because a `CREATE INDEX CONCURRENTLY`
killed by a timeout leaves an **INVALID** index — one that costs write overhead
forever while inspection reports it as present, so nothing retries it. Drop it
before retrying:

```bash
psql "$URL" -c "SELECT indexrelid::regclass FROM pg_index WHERE NOT indisvalid;"
```

If the index name exists after an interruption, check the migration version
in `schema_migrations` and inspect the intended index with `pg_get_indexdef`
and `pg_index.indisvalid`. For an invalid build, drop just that index with
`DROP INDEX CONCURRENTLY` outside a transaction and retry the migration.
If the index is valid and the version is missing, verify the table, columns,
uniqueness and predicate against the single-statement migration. Once they
match, reconcile that one version in the migration ledger before resuming.
Stop on a mismatch. An existence check alone cannot distinguish these cases.

In a transactional file use `SET LOCAL`, never plain `SET`: a plain `SET` stays on
the connection and applies to every later file in the same run.

**ClickHouse takes one statement per file** — the protocol rejects multi-statement
bodies outright. Enforced by `make migrate-check-clickhouse`.

## Adopting an existing database

Records the baseline as applied and executes nothing.

```bash
make migrate-adopt url="postgres://..."          # adopts at head
```

**Head is the normal choice for an existing deployment.** Everything already
written is recorded as applied and nothing runs, so only migrations added *after*
this point ever execute there. The existing files describe history each deployment
already lived through by its own route — replaying them would be wrong, and on GCP
staging `20260825000400` would drop a live uniqueness index.

Pass `version=<timestamp>` only when a deployment genuinely needs some of the
existing set applied.

Adoption records a **claim** that the database already contains everything those
migrations would have created. Nothing verifies it afterwards, and if the claim is
wrong dbmate skips that DDL forever. So pass a reference — a scratch database built
from the same migration set — and the fingerprints must match before anything is
written:

```bash
./scripts/migrations/adopt.sh "$PROD_URL" migrations/versioned/postgres \
  20260819000000 --reference "$SCRATCH_URL"
```

Without `--reference` it warns and proceeds; treat that as a local-only shortcut.

Verify with a fingerprint either side — it must be identical:

```bash
make migrate-fingerprint url="postgres://..."
```

It fails rather than printing a hash if the database is unreachable or returns
nothing. That matters: `psql ... | shasum` reports the *pipeline's* last status, so
a failed connection still exits 0 and hashes the empty string —
`e3b0c442...b7852b855` — and two unreachable databases then compare as identical.

## CI gates

`make migrate-check` runs the gates marked "both". CI runs all of them.

| Gate | Runs in | Catches |
|---|---|---|
| ent codegen current | CI | a schema edit without `make generate-ent` — first, because a stale `ent/` makes every later gate read the wrong schema and pass |
| `migrate-check-sync` | both | a missing migration or DDL that Ent repeatedly proposes |
| `migrate-check-checksum` | both | edits to a shipped migration, and migrations missing from `.hashes` |
| `migrate-check-order` | both | parallel branches merging out of timestamp order |
| replay from zero | CI | the set does not apply to an empty database |
| `migrate-check-clickhouse` | both | multi-statement ClickHouse files |
| `migrate-check-clickhouse-replication` | both | a replicated file without `ON CLUSTER` or a replicated engine, or a single-node file with one |
| `migrate-check-clickhouse-parity` | both | a table, column, index or projection missing from one of the three ClickHouse folders |

`.hashes` is authoritative and is not rewritten by the check. Adding a migration
means recording it deliberately:

```bash
./scripts/migrations/checksum-check.sh --update
git add migrations/.hashes
```

The sync check applies the committed migrations to two throwaway databases and
runs Ent on one of them. Different schema fingerprints mean a migration is
missing. If the fingerprints match, the check runs Ent again in dry-run mode
on the database Ent just updated. Any remaining SQL fails the check because
it would block migration generation.

It builds throwaway databases on your local Postgres — the one
`docker compose up -d postgres` provides on `:5432`. Point it elsewhere with
`PGHOST_` / `PGPORT_`.

## Orphaned indexes — a known, unsolved gap

`DropIndex` is in the skip set at every level, including CI. So an index that exists
in a database but is not declared in `ent/schema/` is never reported and never
removed. Two ways they appear:

- **Ent renames on change.** Adding a column to an index gives it a new name, so the
  diff emits `CREATE` for the new one and nothing for the one it replaced. Both then
  exist. This is how
  `entitlement_tenant_id_environment_id_entity_type_entity_id_feat` ended up
  duplicating the index Ent manages — migration `20260825000400` cleans that one up.
- **Deliberate hand-made indexes** added during an incident and never declared.

Unskipping `DropIndex` was tried and reverted: against the production baseline it
proposes dropping a dozen indexes the schema does not declare, some of them
deliberate. That is a report for a human, not DDL to auto-draft.

Nothing here detects them yet. The mechanism to build is a one-directional
comparison the other way — objects the database has that Ent does not declare —
run as a report against real deployments, not as a PR gate.

## Partial index predicates

Ent compares index predicates as strings. PostgreSQL can store an `IN (...)`
condition as `= ANY (...)` with explicit casts. When the Ent annotation differs
from that stored form, Ent proposes dropping and recreating the same index on
every run. Both databases have identical fingerprints, but the second Ent pass
in `make migrate-check-sync` catches the repeated SQL.

If CI reports a recurring index change, run `make migrate-generate name=check_predicates`
against a scratch PostgreSQL instance matching CI (major version 16). The generator
applies its proposed changes to a scratch database, then asks Ent for another diff.
If changes recur, it refuses to write a draft and prints the stored predicates.
Copy each expression into the corresponding `entsql.IndexWhere` or
`entsql.IndexAnnotation.Where` in `ent/schema/`, preserving other index options.
Run `make generate-ent` and `make migrate-check-sync` again.

A spelling correction alone needs no SQL migration. Rebuilding an equivalent
index can lock a busy table.

## A ClickHouse change goes in three folders

| Folder | Who applies it |
|---|---|
| `migrations/clickhouse/` | `make migrate-clickhouse`, `./migrate clickhouse`, and the Helm migration Job unless `migration.clickhouseFile` names another file |
| `migrations/versioned/clickhouse/` | Nobody automatically. The versioned form of the same change, for a single node |
| `migrations/versioned/clickhouse/replicated/` | Nobody automatically. The same change for a replicated cluster, with `ON CLUSTER` and a `Replicated*` engine |

On a cluster, a statement without `ON CLUSTER` reaches one node, while the ledger
replicates to all of them. The other replicas then report the migration as applied
without having the table. That is why the replicated form has its own folder.

`make migrate-check-clickhouse-parity` fails when the three folders disagree on
tables, column names, indexes or projections. It does not compare column types,
engines or `MODIFY` statements, so check those by eye.
