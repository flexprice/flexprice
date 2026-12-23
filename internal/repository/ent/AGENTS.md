# internal/repository/ent

Postgres repositories. Each file implements the interface in `internal/domain/<entity>/repository.go` and owns writes to that entity's table. Read the root `AGENTS.md` first; this file holds what every method here must do. `wallet.go` and `customer.go` are the reference implementations.

## Shape of a repository

```go
type walletRepository struct {
	client     postgres.IClient
	log        *logger.Logger
	queryOpts  WalletQueryOptions
	redisCache cache.RedisCache // only when the entity is cached
}

func NewWalletRepository(client postgres.IClient, log *logger.Logger, redisCache cache.RedisCache) walletdomain.Repository
```

The constructor returns the domain interface and is provided in `cmd/server/main.go`. A new method goes on the domain interface, here, and in `internal/testutil/inmemory_<entity>_store.go`, in the same PR; the service tests run on the in-memory store.

## Repository ownership

- Route writes through the repository that owns the entity. Services coordinate changes across repositories and define transaction boundaries.
- For reads within the same database, use joins, EXISTS or NOT EXISTS when they avoid unnecessary round trips or let the database filter and limit results. Prefer existing methods when they are equally efficient.
- Scope every participating table to the tenant and environment and apply its visibility and status rules. Keep business decisions in the service. Test isolation and eligibility for cross-table queries.
- Consider a dedicated query repository for complex projections spanning several domains.

## Every method

1. **Span first.** Use `span, ctx := startRepositorySpanWithContext(ctx, "<entity>", "<snake_case_operation>", params)` and `defer FinishSpan(span)`. Pass the returned context to database, cache and nested repository calls so their spans have the right parent. On failure `SetSpanError(span, err)`; on success `SetSpanSuccess(span)`. Operation names read like `get_wallet_by_id`, `update_wallet_status`.
2. **Reader for reads, Writer for writes.** `r.client.Reader(ctx)` for queries, `r.client.Writer(ctx)` for mutations. Inside `s.DB.WithTx(ctx, func(txCtx) ...)` both resolve to the transaction when called with `txCtx`.
3. **Both tenant filters, every query.** `entity.TenantID(types.GetTenantID(ctx))` and `entity.EnvironmentID(types.GetEnvironmentID(ctx))`, plus `entity.StatusEQ(string(types.StatusPublished))` unless the caller asked for archived rows. Lists use the entity's `QueryOptions` through `ApplyBaseFilters(ctx, query, filter, r.queryOpts)` and `dsl.ApplySorts`, never hand-rolled pagination.
4. **Convert at the edge.** Return domain types through `FromEnt` / `FromEntList`; never let an `*ent.X` leave this package.

## Errors

Map every ent error to an `ierr` sentinel here; services pass them through unchanged.

```go
if err != nil {
	SetSpanError(span, err)
	if ent.IsNotFound(err) {
		return nil, ierr.WithError(err).
			WithHint("Wallet not found").
			WithReportableDetails(map[string]interface{}{"wallet_id": id}).
			Mark(ierr.ErrNotFound)
	}
	return nil, ierr.WithError(err).
		WithHint("Failed to retrieve wallet").
		WithReportableDetails(map[string]interface{}{"wallet_id": id}).
		Mark(ierr.ErrDatabase)
}
```

- `ent.IsNotFound` → `ierr.ErrNotFound`. `ent.IsConstraintError` → `ierr.ErrAlreadyExists` with a hint naming the identifier. Anything else → `ierr.ErrDatabase`.
- `WithHint` is customer-facing text; `WithReportableDetails` carries the ids. Internals, SQL and provider payloads go in neither.
- A bulk `Update()` or `Delete()` uses `SaveReturning(ctx)` / `ExecReturning(ctx)`; count-only `Save`/`Exec` hides the rows from the activity log. When the method targets one row by id, zero rows back is `ierr.ErrNotFound` ("not found or already updated"), not success. A method that legitimately matches nothing (a delete by id set, a sweep) says so on its interface and returns nil; keep whichever contract the interface states.
- A method that is allowed to find nothing (an optional lookup) says so on the interface, in one of two shapes: it returns `ierr.ErrNotFound`, which callers test with `ierr.IsNotFound(err)` (never `ent.IsNotFound`: the in-memory store returns the `ierr` sentinel without an ent error underneath), or it returns `(nil, nil)` as `GetLastAutoTopupTransactionForWallet` does. Each method's interface comment states its shape; follow it, and state it when you add a method.

## Caching

Only some entities are cached (41 of 87 repositories today). Do not add a cache to a repository that has none without a measured reason. When the repository already caches:

- Keys come from `cache.GenerateKey(ctx, cache.Prefix<Entity>, id)`; prefixes are declared in `internal/cache/cache.go` and carry a version (`"wallet:v1:"`), so a changed shape bumps the prefix instead of serving stale rows.
- `SetCache` after a successful read, `DeleteCache` after every write path that touches the row, each wrapped in `cache.StartRedisCacheSpan` / `cache.FinishSpan`.
- **Skip the cache inside a transaction.** `inTx := r.client.TxFromContext(ctx) != nil`; a read in a transaction must see the row it just locked or updated, not the cached copy.
- A write inside a transaction invalidates after commit: `afterCommit(ctx, func() { r.DeleteCache(ctx, id) })` (`helper.go`). Deleting before commit lets a concurrent reader repopulate the cache with the old row.
- Row locks (`ForUpdate`) always bypass the cache and go to the Writer.

## Do not

- Apply business rules here. A repository filters, reads, writes and maps errors; whether a wallet may be frozen is the service's decision.
- Query in a loop. Add a `List` with an id filter or a bulk method.
- Return `ent` types, `fmt.Errorf`, or an error without `Mark`.
