# ent/schema

The data model. Everything else under `ent/` is generated from these files and is never edited by hand. Read the root `AGENTS.md` first; this file holds what is specific to writing a schema.

## A field

Copy the shape of a neighbour. The conventions, with `ent/schema/wallet.go` as the reference:

- **Ids** are `field.String("id")` with `SchemaType(map[string]string{"postgres": "varchar(50)"})`, `Unique()`, `Immutable()`. Values come from `types.GenerateUUIDWithPrefix(types.UUID_PREFIX_<ENTITY>)`; add the prefix in `internal/types/uuid.go`.
- **Strings** always carry a `SchemaType` with a `varchar(n)` sized for the value. Identity fields such as `customer_id` are `NotEmpty()` and `Immutable()`.
- **Money and quantities** are `field.Other("amount", decimal.Decimal{})` with `"postgres": "numeric(20,9)"`. Never float.
- **Structured data** is `field.JSON("...", &types.SomeStruct{})` or `map[string]string{}` with `"postgres": "jsonb"`. `Optional()` when the row can lack it.
- **Mixins** give every table its base columns: `baseMixin.BaseMixin{}` (`tenant_id`, `status`, `created_at`, `updated_at`, `created_by`, `updated_by`) and `baseMixin.EnvironmentMixin{}` (`environment_id`). `MetadataMixin` adds `metadata`. A new entity has both base mixins; a table without them cannot be tenant-filtered and is a finding.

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

The draft under `migrations/versioned/postgres/` is not the answer. Edit it: `CREATE INDEX` becomes `CREATE INDEX CONCURRENTLY` in its own `transaction:false` file holding exactly one statement; every file gets a real `-- migrate:down`, even if it is a comment saying why reversal is unsafe; guard with `to_regclass(...)` and make a re-run a no-op, because deployments hold different schemas. One logical change per file. Hand-written SQL (backfills, functions) starts from `make migrate-new name=...`. The full rules, including how deploys apply migrations before the new code rolls, are in `migrations/versioned/README.md`.

Old and new code run side by side during a deploy. Adding a column or index is safe; dropping or renaming one the running version still reads is a two-step change across two releases. `NOT NULL` without a default on an existing table locks it.

`make generate-migration` and `make migrate-ent` are legacy paths that bypass this flow; do not use them for a change that will ship.

## The rest of the change

A schema change is never alone. In the same PR: the domain model and `FromEnt` in `internal/domain/<entity>/`, the repository method in `internal/repository/ent/`, the in-memory store in `internal/testutil/inmemory_<entity>_store.go`, and, when the entity is activity-tracked, the snapshot tags (`activity:"redact"` / `activity:"drop"`) on the new domain fields. Generated files under `ent/` are committed with the schema.
