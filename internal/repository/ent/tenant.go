package ent

import (
	"context"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/flexprice/flexprice/ent"
	entTenant "github.com/flexprice/flexprice/ent/tenant"
	"github.com/flexprice/flexprice/internal/cache"
	domainTenant "github.com/flexprice/flexprice/internal/domain/tenant"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

type tenantRepository struct {
	client        postgres.IClient
	logger        *logger.Logger
	inMemoryCache cache.InMemoryCache
	redisCache    cache.RedisCache
}

// NewTenantRepository creates a new tenant repository
func NewTenantRepository(client postgres.IClient, logger *logger.Logger, inMemoryCache cache.InMemoryCache, redisCache cache.RedisCache) domainTenant.Repository {
	return &tenantRepository{
		client:        client,
		logger:        logger,
		inMemoryCache: inMemoryCache,
		redisCache:    redisCache,
	}
}

// Create creates a new tenant
func (r *tenantRepository) Create(ctx context.Context, tenant *domainTenant.Tenant) error {
	r.logger.Debug(ctx, "creating tenant", "tenant_id", tenant.ID, "name", tenant.Name)

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "tenant", "create", map[string]interface{}{
		"tenant_id": tenant.ID,
		"name":      tenant.Name,
	})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)
	builder := client.Tenant.
		Create().
		SetID(tenant.ID).
		SetName(tenant.Name).
		SetStatus(string(tenant.Status)).
		SetInternalStatus(string(tenant.InternalStatus)).
		SetCreatedAt(tenant.CreatedAt).
		SetUpdatedAt(tenant.UpdatedAt).
		SetBillingDetails(tenant.BillingDetails.ToSchema())

	if tenant.Metadata != nil {
		builder.SetMetadata(tenant.Metadata)
	}

	_, err := builder.Save(ctx)

	if err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).
			WithHint("Failed to create tenant").
			WithReportableDetails(map[string]interface{}{
				"tenant_id": tenant.ID,
				"name":      tenant.Name,
			}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return nil
}

// GetByID retrieves a tenant by ID.
// Cache lookup order: L1 (in-memory) → L2 (Redis) → DB.
// Both layers are populated on a DB hit; L1 is back-filled on an L2 hit.
func (r *tenantRepository) GetByID(ctx context.Context, id string) (*domainTenant.Tenant, error) {
	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "tenant", "get_by_id", map[string]interface{}{
		"tenant_id": id,
	})
	defer FinishSpan(span)

	if cached := r.getCachedTenant(ctx, id); cached != nil {
		return cached, nil
	}

	client := r.client.Reader(ctx)
	tenant, err := client.Tenant.
		Query().
		Where(
			entTenant.ID(id),
		).
		Only(ctx)

	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHint("Tenant not found").
				WithReportableDetails(map[string]interface{}{
					"tenant_id": id,
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to retrieve tenant").
			WithReportableDetails(map[string]interface{}{
				"tenant_id": id,
			}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	tenantData := domainTenant.FromEnt(tenant)
	if !inTransaction(ctx, r.client) {
		cacheKey := tenantCacheKey(id)
		r.inMemoryCache.ForceCacheSet(ctx, cacheKey, tenantData, cache.ExpiryDefaultInMemory)
		r.redisCache.Set(ctx, cacheKey, tenantData, cache.ExpiryDefaultRedis)
	}
	return tenantData, nil
}

func (r *tenantRepository) getCachedTenant(ctx context.Context, id string) *domainTenant.Tenant {
	if inTransaction(ctx, r.client) {
		return nil
	}

	cacheKey := tenantCacheKey(id)
	if value, found := r.inMemoryCache.ForceCacheGet(ctx, cacheKey); found {
		if t, ok := cache.UnmarshalCacheValue[domainTenant.Tenant](value); ok {
			return t
		}
	}
	if value, found := r.redisCache.Get(ctx, cacheKey); found {
		if t, ok := cache.UnmarshalCacheValue[domainTenant.Tenant](value); ok {
			r.inMemoryCache.ForceCacheSet(ctx, cacheKey, t, cache.ExpiryDefaultInMemory)
			return t
		}
	}
	return nil
}

// GetForUpdate row-locks the tenant and bypasses cache so read-decide-write callers see committed state.
func (r *tenantRepository) GetForUpdate(ctx context.Context, id string) (*domainTenant.Tenant, error) {
	span := StartRepositorySpan(ctx, "tenant", "get_for_update", map[string]interface{}{
		"tenant_id": id,
	})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)
	rows, err := client.QueryContext(ctx, `SELECT id FROM tenants WHERE id = $1 FOR UPDATE`, id)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to lock tenant").
			WithReportableDetails(map[string]interface{}{"tenant_id": id}).
			Mark(ierr.ErrDatabase)
	}
	// Check and close before running another query on the same connection.
	hasRow := rows.Next()
	rowErr := rows.Err()
	rows.Close() // #nosec G104 -- best-effort, error non-fatal
	if rowErr != nil {
		SetSpanError(span, rowErr)
		return nil, ierr.WithError(rowErr).
			WithHint("Failed to lock tenant").
			WithReportableDetails(map[string]interface{}{"tenant_id": id}).
			Mark(ierr.ErrDatabase)
	}
	if !hasRow {
		err := ierr.NewError("tenant not found").
			WithHint("Tenant not found").
			WithReportableDetails(map[string]interface{}{"tenant_id": id}).
			Mark(ierr.ErrNotFound)
		SetSpanError(span, err)
		return nil, err
	}

	t, err := client.Tenant.
		Query().
		Where(entTenant.ID(id)).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHint("Tenant not found").
				WithReportableDetails(map[string]interface{}{"tenant_id": id}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to retrieve tenant").
			WithReportableDetails(map[string]interface{}{"tenant_id": id}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainTenant.FromEnt(t), nil
}

// List retrieves all tenants
func (r *tenantRepository) List(ctx context.Context) ([]*domainTenant.Tenant, error) {
	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "tenant", "list", map[string]interface{}{})
	defer FinishSpan(span)

	client := r.client.Reader(ctx)
	tenants, err := client.Tenant.
		Query().
		Order(ent.Desc(entTenant.FieldCreatedAt)).
		All(ctx)

	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list tenants").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainTenant.FromEntList(tenants), nil
}

// ListIDs implements tenant.Repository.
func (r *tenantRepository) ListIDs(ctx context.Context) ([]string, error) {
	span := StartRepositorySpan(ctx, "tenant", "list_ids", map[string]interface{}{})
	defer FinishSpan(span)

	ids, err := r.client.Reader(ctx).Tenant.
		Query().
		Where(entTenant.Status(string(types.StatusPublished))).
		Order(ent.Asc(entTenant.FieldID)).
		IDs(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list tenant ids").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return ids, nil
}

// Update implements tenant.Repository.
func (r *tenantRepository) Update(ctx context.Context, tenant *domainTenant.Tenant) error {
	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "tenant", "update", map[string]interface{}{
		"tenant_id": tenant.ID,
		"name":      tenant.Name,
	})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)

	_, err := client.Tenant.
		UpdateOneID(tenant.ID).
		SetName(tenant.Name).
		SetStatus(string(tenant.Status)).
		SetInternalStatus(string(tenant.InternalStatus)).
		SetUpdatedAt(clock.Now()).
		SetMetadata(tenant.Metadata).
		SetBillingDetails(tenant.BillingDetails.ToSchema()).
		Save(ctx)

	if err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).
			WithHint("Failed to update tenant").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	r.DeleteCache(ctx, tenant.ID)
	return nil
}

func (r *tenantRepository) SetCache(ctx context.Context, tenant *domainTenant.Tenant) {
	if inTransaction(ctx, r.client) {
		return
	}
	span, ctx := cache.StartRedisCacheSpan(ctx, "tenant", "set", map[string]interface{}{
		"tenant_id": tenant.ID,
	})
	defer cache.FinishSpan(span)
	cacheKey := tenantCacheKey(tenant.ID)
	r.inMemoryCache.ForceCacheSet(ctx, cacheKey, tenant, cache.ExpiryDefaultInMemory)
	r.redisCache.Set(ctx, cacheKey, tenant, cache.ExpiryDefaultRedis)
}

func (r *tenantRepository) GetCache(ctx context.Context, key string) *domainTenant.Tenant {
	if inTransaction(ctx, r.client) {
		return nil
	}
	span, ctx := cache.StartRedisCacheSpan(ctx, "tenant", "get", map[string]interface{}{
		"tenant_id": key,
	})
	defer cache.FinishSpan(span)

	cacheKey := tenantCacheKey(key)
	// L1 first
	if value, found := r.inMemoryCache.ForceCacheGet(ctx, cacheKey); found {
		if t, ok := cache.UnmarshalCacheValue[domainTenant.Tenant](value); ok {
			return t
		}
	}
	// L2 fallback (recorded by the cache implementation itself)
	if value, found := r.redisCache.Get(ctx, cacheKey); found {
		if t, ok := cache.UnmarshalCacheValue[domainTenant.Tenant](value); ok {
			return t
		}
	}
	return nil
}

func (r *tenantRepository) DeleteCache(ctx context.Context, key string) {
	cacheKey := tenantCacheKey(key)
	afterCommit(ctx, func() {
		span, spanCtx := cache.StartRedisCacheSpan(ctx, "tenant", "delete", map[string]interface{}{
			"tenant_id": key,
		})
		defer cache.FinishSpan(span)

		r.inMemoryCache.ForceCacheDelete(spanCtx, cacheKey)
		r.redisCache.Delete(spanCtx, cacheKey)
	})
}

func tenantCacheKey(id string) string {
	return cache.GenerateKey(nil, cache.PrefixTenant, id)
}
