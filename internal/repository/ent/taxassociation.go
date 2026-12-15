package ent

import (
	"context"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/ent"
	entTaxConfig "github.com/flexprice/flexprice/ent/taxassociation"
	"github.com/flexprice/flexprice/internal/cache"
	domainTaxConfig "github.com/flexprice/flexprice/internal/domain/taxassociation"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

type taxAssociationRepository struct {
	client     postgres.IClient
	logger     *logger.Logger
	queryOpts  TaxAssociationQueryOptions
	redisCache cache.RedisCache
}

// NewTaxAssociationRepository creates a new tax association repository
func NewTaxAssociationRepository(client postgres.IClient, logger *logger.Logger, redisCache cache.RedisCache) domainTaxConfig.Repository {
	return &taxAssociationRepository{
		client:     client,
		logger:     logger,
		queryOpts:  TaxAssociationQueryOptions{},
		redisCache: redisCache,
	}
}

// Create creates a new tax config
func (r *taxAssociationRepository) Create(ctx context.Context, t *domainTaxConfig.TaxAssociation) error {
	client := r.client.Writer(ctx)
	r.logger.Debug(ctx, "creating tax association", "tax_association_id", t.ID, "tax_rate_id", t.TaxRateID, "entity_type", t.EntityType, "entity_id", t.EntityID)

	span := StartRepositorySpan(ctx, "taxassociation", "create", map[string]interface{}{
		"tax_association_id": t.ID,
		"tax_rate_id":        t.TaxRateID,
		"entity_type":        t.EntityType,
		"entity_id":          t.EntityID,
	})
	defer FinishSpan(span)

	if t.EnvironmentID == "" {
		t.EnvironmentID = types.GetEnvironmentID(ctx)
	}

	// Rows never store a null behavior; absent means exclusive.
	taxBehavior := lo.FromPtr(t.TaxBehavior)
	if taxBehavior == "" {
		taxBehavior = types.TaxBehaviorExclusive
	}

	_, err := client.TaxAssociation.Create().
		SetID(t.ID).
		SetTaxRateID(t.TaxRateID).
		SetEntityType(string(t.EntityType)).
		SetNillableCurrency(lo.EmptyableToPtr(t.Currency)).
		SetPriority(t.Priority).
		SetAutoApply(t.AutoApply).
		SetTaxBehavior(taxBehavior).
		SetMetadata(t.Metadata).
		SetEnvironmentID(t.EnvironmentID).
		SetEntityID(t.EntityID).
		SetCreatedAt(t.CreatedAt).
		SetUpdatedAt(t.UpdatedAt).
		SetCreatedBy(t.CreatedBy).
		SetTenantID(t.TenantID).
		SetUpdatedBy(t.UpdatedBy).
		SetStartDate(t.StartDate).
		SetNillableEndDate(t.EndDate).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)

		if ent.IsConstraintError(err) {
			return ierr.WithError(err).
				WithHint("Tax association with this entity id and tax rate id already exists").
				WithReportableDetails(map[string]interface{}{
					"tax_association_id": t.ID,
					"tax_rate_id":        t.TaxRateID,
					"entity_type":        t.EntityType,
					"entity_id":          t.EntityID,
				}).
				Mark(ierr.ErrAlreadyExists)
		}

		return ierr.WithError(err).
			WithHint("Failed to create tax association").
			WithReportableDetails(map[string]interface{}{
				"tax_association_id": t.ID,
				"tax_rate_id":        t.TaxRateID,
				"entity_type":        t.EntityType,
				"entity_id":          t.EntityID,
			}).
			Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return nil
}

// Get retrieves a tax association by ID
func (r *taxAssociationRepository) Get(ctx context.Context, id string) (*domainTaxConfig.TaxAssociation, error) {
	span := StartRepositorySpan(ctx, "taxassociation", "get", map[string]interface{}{
		"tax_association_id": id,
	})
	defer FinishSpan(span)

	if cached := r.GetCache(ctx, id); cached != nil {
		return cached, nil
	}

	client := r.client.Reader(ctx)
	r.logger.Debug(ctx, "getting tax association", "tax_association_id", id)

	tc, err := client.TaxAssociation.Query().
		Where(
			entTaxConfig.ID(id),
			entTaxConfig.TenantID(types.GetTenantID(ctx)),
			entTaxConfig.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHintf("TaxAssociation with ID %s was not found", id).
				WithReportableDetails(map[string]any{
					"tax_association_id": id,
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to get tax association").
			Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	taxAssociation := domainTaxConfig.FromEnt(tc)
	r.SetCache(ctx, taxAssociation)
	return taxAssociation, nil
}

// Update updates a tax association
func (r *taxAssociationRepository) Update(ctx context.Context, t *domainTaxConfig.TaxAssociation) error {
	client := r.client.Writer(ctx)
	r.logger.Debug(ctx, "updating tax association", "tax_association_id", t.ID)

	span := StartRepositorySpan(ctx, "taxassociation", "update", map[string]interface{}{
		"tax_association_id": t.ID,
	})
	defer FinishSpan(span)

	// Rows never store a null behavior; absent means exclusive.
	taxBehavior := lo.FromPtr(t.TaxBehavior)
	if taxBehavior == "" {
		taxBehavior = types.TaxBehaviorExclusive
	}

	update := client.TaxAssociation.Update().
		Where(
			entTaxConfig.ID(t.ID),
			entTaxConfig.TenantID(types.GetTenantID(ctx)),
			entTaxConfig.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		SetEntityID(t.EntityID).
		SetPriority(t.Priority).
		SetAutoApply(t.AutoApply).
		SetTaxBehavior(taxBehavior).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx)).
		SetNillableEndDate(t.EndDate).
		SetMetadata(t.Metadata)

	_, err := update.Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return ierr.WithError(err).
				WithHintf("TaxAssociation with ID %s was not found", t.ID).
				WithReportableDetails(map[string]any{
					"tax_association_id": t.ID,
				}).
				Mark(ierr.ErrNotFound)
		}
		return ierr.WithError(err).
			WithHint("Failed to update tax association").
			Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	r.DeleteCache(ctx, t)
	return nil
}

// Delete deletes a tax association by ID
func (r *taxAssociationRepository) Delete(ctx context.Context, t *domainTaxConfig.TaxAssociation) error {
	client := r.client.Writer(ctx)
	r.logger.Debug(ctx, "deleting tax association", "tax_association_id", t.ID)

	span := StartRepositorySpan(ctx, "taxassociation", "delete", map[string]interface{}{
		"tax_association_id": t.ID,
	})
	defer FinishSpan(span)

	_, err := client.TaxAssociation.Update().
		Where(
			entTaxConfig.ID(t.ID),
			entTaxConfig.TenantID(types.GetTenantID(ctx)),
			entTaxConfig.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		SetStatus(string(types.StatusArchived)).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx)).
		Save(ctx)

	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return ierr.WithError(err).
				WithHintf("TaxAssociation with ID %s was not found", t.ID).
				WithReportableDetails(map[string]any{
					"tax_association_id": t.ID,
				}).
				Mark(ierr.ErrNotFound)
		}
		return ierr.WithError(err).
			WithHint("Failed to delete tax association").
			Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	r.DeleteCache(ctx, t)
	return nil
}

// List retrieves tax configs based on filter
func (r *taxAssociationRepository) List(ctx context.Context, filter *types.TaxAssociationFilter) ([]*domainTaxConfig.TaxAssociation, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "taxassociation", "list", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	query := client.TaxAssociation.Query()
	query = ApplyQueryOptions(ctx, query, filter, r.queryOpts)
	query, err := r.queryOpts.applyEntityQueryOptions(ctx, filter, query)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list tax associations").
			Mark(ierr.ErrDatabase)
	}

	taxassociations, err := query.All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list tax associations").
			Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return domainTaxConfig.FromEntList(taxassociations), nil
}

// Count counts tax configs based on filter
func (r *taxAssociationRepository) Count(ctx context.Context, filter *types.TaxAssociationFilter) (int, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "taxassociation", "count", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	query := client.TaxAssociation.Query()
	query = ApplyQueryOptions(ctx, query, filter, r.queryOpts)
	query, err := r.queryOpts.applyEntityQueryOptions(ctx, filter, query)
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).
			WithHint("Failed to count tax associations").
			Mark(ierr.ErrDatabase)
	}
	count, err := query.Count(ctx)
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).
			WithHint("Failed to count tax associations").
			Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return count, nil
}

// Cache operations
func (r *taxAssociationRepository) SetCache(ctx context.Context, t *domainTaxConfig.TaxAssociation) {
	if inTransaction(ctx, r.client) {
		return
	}
	span, ctx := cache.StartRedisCacheSpan(ctx, "taxassociation", "set", map[string]interface{}{
		"tax_association_id": t.ID,
	})
	defer cache.FinishSpan(span)

	cacheKey := cache.GenerateKey(ctx, cache.PrefixTaxAssociation, t.ID)
	r.redisCache.Set(ctx, cacheKey, t, cache.ExpiryDefaultRedis)
}

func (r *taxAssociationRepository) GetCache(ctx context.Context, id string) *domainTaxConfig.TaxAssociation {
	if inTransaction(ctx, r.client) {
		return nil
	}
	span, ctx := cache.StartRedisCacheSpan(ctx, "taxassociation", "get", map[string]interface{}{
		"tax_association_id": id,
	})
	defer cache.FinishSpan(span)

	cacheKey := cache.GenerateKey(ctx, cache.PrefixTaxAssociation, id)
	value, found := r.redisCache.Get(ctx, cacheKey)
	if !found {
		return nil
	}
	tc, ok := cache.UnmarshalCacheValue[domainTaxConfig.TaxAssociation](value)
	if !ok {
		return nil
	}
	return tc
}

func (r *taxAssociationRepository) DeleteCache(ctx context.Context, t *domainTaxConfig.TaxAssociation) {
	id := t.ID
	cacheKey := cache.GenerateKey(ctx, cache.PrefixTaxAssociation, id)
	afterCommit(ctx, func() {
		span, spanCtx := cache.StartRedisCacheSpan(ctx, "taxassociation", "delete", map[string]interface{}{
			"tax_association_id": id,
		})
		defer cache.FinishSpan(span)

		r.redisCache.Delete(spanCtx, cacheKey)
	})
}

type TaxAssociationQuery = *ent.TaxAssociationQuery

type TaxAssociationQueryOptions struct{}

func (o TaxAssociationQueryOptions) ApplyTenantFilter(ctx context.Context, query TaxAssociationQuery) TaxAssociationQuery {
	return query.Where(entTaxConfig.TenantID(types.GetTenantID(ctx)))
}

func (o TaxAssociationQueryOptions) ApplyEnvironmentFilter(ctx context.Context, query TaxAssociationQuery) TaxAssociationQuery {
	envID := types.GetEnvironmentID(ctx)
	if envID != "" {
		return query.Where(entTaxConfig.EnvironmentID(envID))
	}
	return query
}

func (o TaxAssociationQueryOptions) ApplyStatusFilter(query TaxAssociationQuery, status string) TaxAssociationQuery {
	if status == "" {
		return query.Where(entTaxConfig.StatusEQ(string(types.StatusPublished)))
	}
	return query.Where(entTaxConfig.Status(status))
}

func (o TaxAssociationQueryOptions) ApplySortFilter(query TaxAssociationQuery, field, order string) TaxAssociationQuery {
	if field != "" {
		if order == types.OrderDesc {
			query = query.Order(ent.Desc(o.GetFieldName(field)))
		} else {
			query = query.Order(ent.Asc(o.GetFieldName(field)))
		}
	}
	return query
}

func (o TaxAssociationQueryOptions) ApplyPaginationFilter(query TaxAssociationQuery, limit, offset int) TaxAssociationQuery {
	if limit > 0 {
		query = query.Limit(limit)
	}
	if offset > 0 {
		query = query.Offset(offset)
	}
	return query
}

// GetFieldName returns the ent field name for tax_association; delegates to ent's ValidColumn so new schema fields are supported automatically.
func (o TaxAssociationQueryOptions) GetFieldName(field string) string {
	if entTaxConfig.ValidColumn(field) {
		return field
	}
	return ""
}

func (o TaxAssociationQueryOptions) applyEntityQueryOptions(_ context.Context, f *types.TaxAssociationFilter, query TaxAssociationQuery) (TaxAssociationQuery, error) {
	if f == nil {
		return query, nil
	}
	if len(f.TaxAssociationIDs) > 0 {
		query = query.Where(entTaxConfig.IDIn(f.TaxAssociationIDs...))
	}
	if len(f.TaxRateIDs) > 0 {
		query = query.Where(entTaxConfig.TaxRateIDIn(f.TaxRateIDs...))
	}
	if f.EntityType != "" {
		query = query.Where(entTaxConfig.EntityType(string(f.EntityType)))
	}
	if f.EntityID != "" {
		query = query.Where(entTaxConfig.EntityID(f.EntityID))
	}
	if f.Currency != "" {
		query = query.Where(entTaxConfig.Currency(f.Currency))
	}
	if f.AutoApply != nil {
		query = query.Where(entTaxConfig.AutoApply(lo.FromPtr(f.AutoApply)))
	}
	if f.TimeRangeFilter != nil {
		if f.TimeRangeFilter.StartTime != nil {
			query = query.Where(entTaxConfig.CreatedAtGTE(*f.TimeRangeFilter.StartTime))
		}
		if f.TimeRangeFilter.EndTime != nil {
			query = query.Where(entTaxConfig.CreatedAtLTE(*f.TimeRangeFilter.EndTime))
		}
	}
	if f.StartDate != nil && f.EndDate != nil {
		query = query.Where(
			entTaxConfig.StartDateLTE(lo.FromPtr(f.EndDate)),
			entTaxConfig.Or(
				entTaxConfig.EndDateIsNil(),
				entTaxConfig.EndDateGT(lo.FromPtr(f.StartDate)),
			),
		)
	}
	return query, nil
}
