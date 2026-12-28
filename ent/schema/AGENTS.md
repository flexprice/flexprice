# ent/schema

The data model. Everything else under `ent/` is generated from these files and is never edited by hand. Read the root `AGENTS.md` first; this file holds what is specific to writing a schema.

## A field

Copy the shape of a neighbour. The conventions, with `ent/schema/wallet.go` as the reference:

- **Ids** are `field.String("id")` with `SchemaType(map[string]string{"postgres": "varchar(50)"})`, `Unique()`, `Immutable()`. Values come from `types.GenerateUUIDWithPrefix(types.UUID_PREFIX_<ENTITY>)`; add the prefix in `internal/types/uuid.go`.
- **Strings** always carry a `SchemaType` with a `varchar(n)` sized for the value. Identity fields such as `customer_id` are `NotEmpty()` and `Immutable()`.
- **Money and quantities** are `field.Other("amount", decimal.Decimal{})` with `"postgres": "numeric(20,9)"`. Never float.
- **Structured data** is `field.JSON("...", &types.SomeStruct{})` or `map[string]string{}` with `"postgres": "jsonb"`. `Optional()` when the row can lack it.
- **Mixins** give a table its base columns: `baseMixin.BaseMixin{}` (`tenant_id`, `status`, `created_at`, `updated_at`, `created_by`, `updated_by`) and `baseMixin.EnvironmentMixin{}` (`environment_id`). `MetadataMixin` adds `metadata`. A new entity takes both base mixins unless it has a reason to declare the fields itself (`RevenueFact` does: its audit columns are `computed_at` and `version`, so `BaseMixin`'s would be dead weight); what matters is that every tenant-scoped table has `tenant_id` and `environment_id` and its repository filters on both.

## Enums

An enum is a Go type in `internal/types`, never a bare string column and never a type defined in this package:

```go
// internal/types/wallet.go
type WalletStatus string

const (
	WalletStatusActive WalletStatus = "active"
	WalletStatusFrozen WalletStatus = "frozen"
)

func (s WalletStatus) Validate() error { /* ierr.ErrValidation listing the allowed values */ }
```

```go
// ent/schema/wallet.go
field.String("wallet_status").
	SchemaType(map[string]string{"postgres": "varchar(50)"}).
	Default(string(types.WalletStatusActive)).
	GoType(types.WalletStatus("")),
```

`GoType` makes the generated setters and `FromEnt` typed, so a string literal does not compile. `field.Enum("...").GoType(types.X(""))` is the same storage with a generated validator and is also acceptable; do not mix the two forms on one entity. Postgres stores both as varchar, so adding a value is a code change, not a migration.

## Indexes

- Every lookup index leads with `"tenant_id", "environment_id"`, then the columns the query filters on: `index.Fields("tenant_id", "environment_id", "customer_id", "status")`.
- Uniqueness is almost always partial, so archived rows do not block a new one: `index.Fields(...).Unique().Annotations(entsql.IndexWhere("((status)::text = 'published'::text)"))`. Copy the predicate text exactly; a different spelling makes `migrate-check` report drift.
- Think about the query that will use it before adding one. An index that serves no query costs every write.

## Changing a schema

```bash
# 1. edit ent/schema/<entity>.go
make generate-ent

# 2. draft the migration; Ent writes the DDL that is missing
make migrate-generate name=add_currency_to_invoices

# 3. edit the draft, then verify
make migrate-check
```

The draft under `migrations/versioned/postgres/` is not the answer. Edit it, one logical change per file, every file with a real `-- migrate:down` even if it is a comment saying why reversal is unsafe:

- **Tables and columns**: the draft already carries `IF NOT EXISTS`, but `ADD COLUMN IF NOT EXISTS` still fails when the table is missing, so wrap column changes in a `to_regclass('<table>') IS NOT NULL` guard, and keep every re-run a no-op; deployments hold different schemas.
- **Indexes** are the exception. `CREATE INDEX CONCURRENTLY` goes alone in its own `transaction:false` file, as the only statement, and without `IF NOT EXISTS`: that would silently skip an INVALID index left by an earlier failed build. If a concurrent build fails, drop the INVALID index, then retry.

Hand-written SQL (backfills, functions) starts from `make migrate-new name=...`. The full rules, including how deploys apply migrations before the new code rolls and the timeouts the apply wrapper sets, are in `migrations/versioned/README.md`.

Old and new code run side by side during a deploy. Adding a column or index is safe; dropping or renaming one the running version still reads is a two-step change across two releases. `NOT NULL` without a default on an existing table locks it.

`make generate-migration` and `make migrate-ent` are legacy paths that bypass this flow; do not use them for a change that will ship.

## Separate PR required

Schema and migration changes ship in their own PR and are never auto-approved. Include only `ent/schema/`, generated files under `ent/`, and the SQL migration under `migrations/` (plus `migrations/.hashes`). Do not mix domain models, repository methods (`internal/repository/ent/`), services (`internal/ee/service/`), handlers, or in-memory stores (`internal/testutil/`) into the same PR — land the schema/migration PR after human review, then follow up with implementation in a separate PR. A PR that mixes `ent/` or `migrations/` changes with implementation code must not be approved.
