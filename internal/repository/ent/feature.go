package ent

import (
	"context"

	"entgo.io/ent/dialect/sql"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/feature"
	"github.com/flexprice/flexprice/ent/predicate"
	"github.com/flexprice/flexprice/internal/activity"
	"github.com/flexprice/flexprice/internal/cache"
	domainFeature "github.com/flexprice/flexprice/internal/domain/feature"
	"github.com/flexprice/flexprice/internal/dsl"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

type featureRepository struct {
	client     postgres.IClient
	log        *logger.Logger
	queryOpts  FeatureQueryOptions
	cache      cache.InMemoryCache
	redisCache cache.RedisCache
}

func NewFeatureRepository(client postgres.IClient, log *logger.Logger, cache cache.InMemoryCache, redisCache cache.RedisCache) domainFeature.Repository {
	return &featureRepository{
		client:     client,
		log:        log,
		queryOpts:  FeatureQueryOptions{},
		cache:      cache,
		redisCache: redisCache,
	}
}

func (r *featureRepository) Create(ctx context.Context, f *domainFeature.Feature) error {
	client := r.client.Writer(ctx)

	r.log.Debug(ctx, "creating feature",
		"feature_id", f.ID,
		"tenant_id", f.TenantID,
		"name", f.Name,
		"lookup_key", f.LookupKey,
	)

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "feature", "create", map[string]interface{}{
		"feature_id": f.ID,
		"name":       f.Name,
		"lookup_key": f.LookupKey,
	})
	defer FinishSpan(span)

	// Set environment ID from context if not already set
	if f.EnvironmentID == "" {
		f.EnvironmentID = types.GetEnvironmentID(ctx)
	}

	createQuery := client.Feature.Create().
		SetID(f.ID).
		SetName(f.Name).
		SetType(string(f.Type)).
		SetDescription(f.Description).
		SetLookupKey(f.LookupKey).
		SetStatus(string(f.Status)).
		SetUnitSingular(f.UnitSingular).
		SetUnitPlural(f.UnitPlural).
		SetMetadata(map[string]string(f.Metadata)).
		SetMeterID(f.MeterID).
		SetTenantID(f.TenantID).
		SetCreatedAt(f.CreatedAt).
		SetUpdatedAt(f.UpdatedAt).
		SetCreatedBy(f.CreatedBy).
		SetUpdatedBy(f.UpdatedBy).
		SetEnvironmentID(f.EnvironmentID)
	if f.GroupID != "" {
		createQuery = createQuery.SetGroupID(f.GroupID)
	}
	if f.ProductID != "" {
		createQuery = createQuery.SetProductID(f.ProductID)
	}

	if f.ReportingUnit != nil && f.ReportingUnit.ConversionRate != nil {
		ru := f.ReportingUnit
		createQuery = createQuery.
			SetReportingUnitSingular(ru.UnitSingular).
			SetReportingUnitPlural(ru.UnitPlural).
			SetReportingUnitConversionRate(*ru.ConversionRate)
	}

	// Set alert settings if provided
	if f.AlertSettings != nil {
		createQuery = createQuery.SetAlertSettings(*f.AlertSettings)
	}

	feature, err := createQuery.Save(ctx)

	if err != nil {
		SetSpanError(span, err)

		if ent.IsConstraintError(err) {
			return ierr.WithError(err).
				WithHint("A feature with this lookup key already exists").
				WithReportableDetails(map[string]any{
					"lookup_key": f.LookupKey,
				}).
				Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).
			WithHint("Failed to create feature").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	*f = *domainFeature.FromEnt(feature)
	return nil
}

func (r *featureRepository) Get(ctx context.Context, id string) (*domainFeature.Feature, error) {
	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "feature", "get", map[string]interface{}{
		"feature_id": id,
	})
	defer FinishSpan(span)

	// Try to get from cache first
	if cachedFeature := r.GetCache(ctx, id); cachedFeature != nil {
		return cachedFeature, nil
	}

	client := r.client.Reader(ctx)

	r.log.Debug(ctx, "getting feature",
		"feature_id", id,
		"tenant_id", types.GetTenantID(ctx),
	)

	f, err := client.Feature.Query().
		Where(
			feature.ID(id),
			feature.TenantID(types.GetTenantID(ctx)),
			feature.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Only(ctx)

	if err != nil {
		SetSpanError(span, err)

		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHintf("Feature with ID %s was not found", id).
				WithReportableDetails(map[string]any{
					"feature_id": id,
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHintf("Failed to get feature with ID %s", id).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	featureData := domainFeature.FromEnt(f)
	r.SetCache(ctx, featureData)
	return featureData, nil
}

func (r *featureRepository) List(ctx context.Context, filter *types.FeatureFilter) ([]*domainFeature.Feature, error) {
	if filter == nil {
		filter = &types.FeatureFilter{
			QueryFilter: types.NewDefaultQueryFilter(),
		}
	}

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "feature", "list", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	client := r.client.Reader(ctx)
	query := client.Feature.Query()

	// Apply entity-specific filters
	query, err := r.queryOpts.applyEntityQueryOptions(ctx, filter, query)
	if err != nil {
		return nil, err
	}

	// Apply common query options
	query = ApplyQueryOptions(ctx, query, filter, r.queryOpts)

	features, err := query.All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list features").
			WithReportableDetails(map[string]any{
				"filter": filter,
			}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainFeature.FromEntList(features), nil
}

func (r *featureRepository) Count(ctx context.Context, filter *types.FeatureFilter) (int, error) {
	client := r.client.Reader(ctx)

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "feature", "count", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	query := client.Feature.Query()

	query = ApplyBaseFilters(ctx, query, filter, r.queryOpts)
	query, err := r.queryOpts.applyEntityQueryOptions(ctx, filter, query)
	if err != nil {
		return 0, err
	}

	count, err := query.Count(ctx)
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).
			WithHint("Failed to count features").
			WithReportableDetails(map[string]any{
				"filter": filter,
			}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return count, nil
}

func (r *featureRepository) CountBy(ctx context.Context, filter *types.FeatureFilter, column string) (map[string]int, error) {
	span := StartRepositorySpan(ctx, "feature", "count_by", map[string]interface{}{
		"column": column,
	})
	defer FinishSpan(span)

	if !feature.ValidColumn(column) {
		return nil, ierr.NewErrorf("unknown column '%s' in feature count", column).
			Mark(ierr.ErrValidation)
	}

	query := ApplyBaseFilters(ctx, r.client.Reader(ctx).Feature.Query(), filter, r.queryOpts)
	query, err := r.queryOpts.applyEntityQueryOptions(ctx, filter, query)
	if err != nil {
		SetSpanError(span, err)
		return nil, err
	}

	var rows []struct {
		Value *string `json:"value"`
		Count int     `json:"count"`
	}
	groupByColumn := func(s *sql.Selector) string {
		s.GroupBy(s.C(column))
		return sql.As(s.C(column), "value")
	}
	if err := query.Aggregate(groupByColumn, ent.As(ent.Count(), "count")).Scan(ctx, &rows); err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to count features").
			Mark(ierr.ErrDatabase)
	}

	countByValue := make(map[string]int, len(rows))
	for _, row := range rows {
		if row.Value != nil && *row.Value != "" {
			countByValue[*row.Value] = row.Count
		}
	}

	SetSpanSuccess(span)
	return countByValue, nil
}

func (r *featureRepository) ListAll(ctx context.Context, filter *types.FeatureFilter) ([]*domainFeature.Feature, error) {
	if filter == nil {
		filter = types.NewNoLimitFeatureFilter()
	}

	if filter.QueryFilter == nil {
		filter.QueryFilter = types.NewNoLimitQueryFilter()
	}

	if !filter.IsUnlimited() {
		filter.QueryFilter.Limit = nil
	}

	if err := filter.Validate(); err != nil {
		return nil, ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation)
	}

	return r.List(ctx, filter)
}

func (r *featureRepository) Update(ctx context.Context, f *domainFeature.Feature) error {
	client := r.client.Writer(ctx)

	r.log.Debug(ctx, "updating feature",
		"feature_id", f.ID,
		"tenant_id", f.TenantID,
	)

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "feature", "update", map[string]interface{}{
		"feature_id": f.ID,
	})
	defer FinishSpan(span)

	updateQuery := client.Feature.Update().
		Where(
			feature.ID(f.ID),
			feature.TenantID(f.TenantID),
			feature.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		SetName(f.Name).
		SetDescription(f.Description).
		SetStatus(string(f.Status)).
		SetUnitSingular(f.UnitSingular).
		SetUnitPlural(f.UnitPlural).
		SetMetadata(map[string]string(f.Metadata)).
		SetMeterID(f.MeterID).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx))
	// GroupID: set by service from request; "" means clear. Caller must set intentionally (service only sets when req.GroupID != nil).
	if f.GroupID != "" {
		updateQuery = updateQuery.SetGroupID(f.GroupID)
	} else {
		updateQuery = updateQuery.ClearGroupID()
	}

	// Partial update: only set reporting unit columns when present (from request); never clear. Guard ConversionRate to avoid nil dereference.
	if f.ReportingUnit != nil && f.ReportingUnit.ConversionRate != nil {
		ru := f.ReportingUnit
		updateQuery = updateQuery.
			SetReportingUnitSingular(ru.UnitSingular).
			SetReportingUnitPlural(ru.UnitPlural).
			SetReportingUnitConversionRate(*ru.ConversionRate)
	}

	// Set alert settings if provided
	if f.AlertSettings != nil {
		updateQuery = updateQuery.SetAlertSettings(*f.AlertSettings)
	}

	_, err := updateQuery.SaveReturning(ctx)

	if err != nil {
		SetSpanError(span, err)

		if ent.IsNotFound(err) {
			return ierr.WithError(err).
				WithHintf("Feature with ID %s was not found", f.ID).
				WithReportableDetails(map[string]any{
					"feature_id": f.ID,
				}).
				Mark(ierr.ErrNotFound)
		}
		return ierr.WithError(err).
			WithHint("Failed to update feature").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	afterCommit(ctx, func() {
		r.DeleteCache(ctx, f.ID)
		r.deleteFeatureCacheByMeterID(ctx, f.MeterID)
	})
	return nil
}

func (r *featureRepository) Delete(ctx context.Context, id string) error {
	client := r.client.Writer(ctx)

	r.log.Debug(ctx, "deleting feature",
		"feature_id", id,
		"tenant_id", types.GetTenantID(ctx),
	)

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "feature", "delete", map[string]interface{}{
		"feature_id": id,
	})
	defer FinishSpan(span)

	// Capture the meter ID before archiving so its by-meter-ID cache entry can be invalidated.
	var meterID string
	if existing, err := r.Get(ctx, id); err == nil && existing != nil {
		meterID = existing.MeterID
	}

	ctx = activity.WithAction(ctx, id, activity.FeatureArchived)
	_, err := client.Feature.Update().
		Where(
			feature.ID(id),
			feature.TenantID(types.GetTenantID(ctx)),
			feature.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		SetStatus(string(types.StatusArchived)).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx)).
		SaveReturning(ctx)

	if err != nil {
		SetSpanError(span, err)

		if ent.IsNotFound(err) {
			return ierr.WithError(err).
				WithHintf("Feature with ID %s was not found", id).
				WithReportableDetails(map[string]any{
					"feature_id": id,
				}).
				Mark(ierr.ErrNotFound)
		}
		return ierr.WithError(err).
			WithHint("Failed to delete feature").
			WithReportableDetails(map[string]any{
				"feature_id": id,
			}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	r.DeleteCache(ctx, id)
	r.deleteFeatureCacheByMeterID(ctx, meterID)
	return nil
}

func (r *featureRepository) SetProduct(ctx context.Context, ids []string, productID string) error {
	span := StartRepositorySpan(ctx, "feature", "set_product", map[string]interface{}{
		"count":      len(ids),
		"product_id": productID,
	})
	defer FinishSpan(span)

	writeCtx := ctx
	for _, id := range ids {
		writeCtx = activity.WithAction(writeCtx, id, activity.FeatureProductChanged)
	}
	features, err := r.client.Writer(ctx).Feature.Update().
		Where(
			feature.IDIn(ids...),
			feature.TenantID(types.GetTenantID(ctx)),
			feature.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		SetProductID(productID).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx)).
		SaveReturning(writeCtx)
	if err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).WithHint("Failed to update the product of features").Mark(ierr.ErrDatabase)
	}

	afterCommit(ctx, func() {
		for _, f := range features {
			r.DeleteCache(ctx, f.ID)
			r.deleteFeatureCacheByMeterID(ctx, lo.FromPtr(f.MeterID))
		}
	})
	SetSpanSuccess(span)
	return nil
}

// ListByIDs retrieves features by their IDs, serving whatever is already cached
// and querying only the remainder.
func (r *featureRepository) ListByIDs(ctx context.Context, featureIDs []string) ([]*domainFeature.Feature, error) {
	if len(featureIDs) == 0 {
		return []*domainFeature.Feature{}, nil
	}

	span := StartRepositorySpan(ctx, "feature", "list_by_ids", map[string]interface{}{
		"feature_ids_count": len(featureIDs),
	})
	defer FinishSpan(span)

	result := make([]*domainFeature.Feature, 0, len(featureIDs))
	missing := make([]string, 0, len(featureIDs))
	seen := make(map[string]struct{}, len(featureIDs))

	for _, id := range featureIDs {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}

		if cached := r.GetCache(ctx, id); cached != nil {
			if cached.Status == types.StatusPublished || cached.Status == types.StatusArchived {
				result = append(result, cached)
			}
			continue
		}
		missing = append(missing, id)
	}

	if len(missing) == 0 {
		SetSpanSuccess(span)
		return result, nil
	}

	filter := &types.FeatureFilter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		FeatureIDs:  missing,
	}

	fetched, err := r.List(ctx, filter)
	if err != nil {
		SetSpanError(span, err)
		return nil, err
	}

	for _, f := range fetched {
		r.SetCache(ctx, f)
		result = append(result, f)
	}

	SetSpanSuccess(span)
	return result, nil
}

// GetFeaturesByMeterIDs returns the published feature for each of the given meter IDs
// (a meter has at most one published feature), serving whatever is already cached
// and querying only the remainder. Scoped by tenant and environment from context.
func (r *featureRepository) GetFeaturesByMeterIDs(ctx context.Context, meterIDs []string) ([]*domainFeature.Feature, error) {
	if len(meterIDs) == 0 {
		return []*domainFeature.Feature{}, nil
	}

	span := StartRepositorySpan(ctx, "feature", "get_by_meter_ids", map[string]interface{}{
		"meter_ids_count": len(meterIDs),
	})
	defer FinishSpan(span)

	result := make([]*domainFeature.Feature, 0, len(meterIDs))
	missing := make([]string, 0, len(meterIDs))
	seen := make(map[string]struct{}, len(meterIDs))

	for _, meterID := range meterIDs {
		if meterID == "" {
			continue
		}
		if _, dup := seen[meterID]; dup {
			continue
		}
		seen[meterID] = struct{}{}

		if cached := r.getFeatureCacheByMeterID(ctx, meterID); cached != nil {
			result = append(result, cached)
			continue
		}
		missing = append(missing, meterID)
	}

	if len(missing) == 0 {
		SetSpanSuccess(span)
		return result, nil
	}

	client := r.client.Reader(ctx)
	features, err := client.Feature.Query().
		Where(
			feature.MeterIDIn(missing...),
			feature.TenantID(types.GetTenantID(ctx)),
			feature.EnvironmentID(types.GetEnvironmentID(ctx)),
			feature.Status(string(types.StatusPublished)),
		).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to get features by meter IDs").
			WithReportableDetails(map[string]interface{}{
				"meter_ids": missing,
			}).
			Mark(ierr.ErrDatabase)
	}

	fetched := domainFeature.FromEntList(features)
	for _, f := range fetched {
		r.setFeatureCacheByMeterID(ctx, f)
		result = append(result, f)
	}

	SetSpanSuccess(span)
	return result, nil
}

// GetByGroupIDs returns features that belong to any of the given group IDs.
// Scoped by tenant and environment from context (consistent with Get, List, ClearByGroupID).
func (r *featureRepository) GetByGroupIDs(ctx context.Context, groupIDs []string) ([]*domainFeature.Feature, error) {
	if len(groupIDs) == 0 {
		return []*domainFeature.Feature{}, nil
	}
	client := r.client.Reader(ctx)
	features, err := client.Feature.Query().
		Where(
			feature.GroupIDIn(groupIDs...),
			feature.TenantID(types.GetTenantID(ctx)),
			feature.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		All(ctx)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to get features by group IDs").
			WithReportableDetails(map[string]interface{}{
				"group_ids": groupIDs,
			}).
			Mark(ierr.ErrDatabase)
	}
	return domainFeature.FromEntList(features), nil
}

// ClearByGroupID clears the group ID for all features in the given group.
// Invalidates per-feature cache for affected IDs so Get() does not return stale GroupID.
func (r *featureRepository) ClearByGroupID(ctx context.Context, groupID string) error {
	// Fetch affected feature IDs before update so we can invalidate cache
	reader := r.client.Reader(ctx)
	affected, err := reader.Feature.Query().
		Where(
			feature.GroupID(groupID),
			feature.TenantID(types.GetTenantID(ctx)),
			feature.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		IDs(ctx)
	if err != nil {
		return ierr.WithError(err).
			WithHint("Failed to list features for group clear").
			Mark(ierr.ErrDatabase)
	}

	client := r.client.Writer(ctx)
	_, err = client.Feature.Update().
		Where(
			feature.GroupID(groupID),
			feature.TenantID(types.GetTenantID(ctx)),
			feature.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		ClearGroupID().
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx)).
		SaveReturning(ctx)
	if err != nil {
		return ierr.WithError(err).
			WithHint("Failed to clear group ID from features").
			WithReportableDetails(map[string]interface{}{
				"group_id": groupID,
			}).
			Mark(ierr.ErrDatabase)
	}

	for _, featureID := range affected {
		r.DeleteCache(ctx, featureID)
	}
	return nil
}

// FeatureQuery type alias for better readability
type FeatureQuery = *ent.FeatureQuery

// FeatureQueryOptions implements query options for feature filtering and sorting
type FeatureQueryOptions struct{}

func (o FeatureQueryOptions) ApplyTenantFilter(ctx context.Context, query FeatureQuery) FeatureQuery {
	return query.Where(feature.TenantID(types.GetTenantID(ctx)))
}

func (o FeatureQueryOptions) ApplyEnvironmentFilter(ctx context.Context, query FeatureQuery) FeatureQuery {
	environmentID := types.GetEnvironmentID(ctx)
	if environmentID != "" {
		return query.Where(feature.EnvironmentIDEQ(environmentID))
	}
	return query
}

func (o FeatureQueryOptions) ApplyStatusFilter(query FeatureQuery, status string) FeatureQuery {
	if status == "" {
		return query.Where(feature.StatusIn(
			string(types.StatusPublished),
			string(types.StatusArchived),
		))
	}
	return query.Where(feature.Status(status))
}

func (o FeatureQueryOptions) ApplySortFilter(query FeatureQuery, field string, order string) FeatureQuery {
	orderFunc := ent.Desc
	if order == "asc" {
		orderFunc = ent.Asc
	}
	return query.Order(orderFunc(o.GetFieldName(field)))
}

func (o FeatureQueryOptions) ApplyPaginationFilter(query FeatureQuery, limit int, offset int) FeatureQuery {
	query = query.Limit(limit)
	if offset > 0 {
		query = query.Offset(offset)
	}
	return query
}

// GetFieldName returns the ent field name for feature; delegates to ent's ValidColumn so new schema fields are supported automatically.
func (o FeatureQueryOptions) GetFieldName(field string) string {
	if feature.ValidColumn(field) {
		return field
	}
	return ""
}

func (o FeatureQueryOptions) applyEntityQueryOptions(ctx context.Context, f *types.FeatureFilter, query FeatureQuery) (FeatureQuery, error) {
	var err error
	if f == nil {
		return query, nil
	}

	// Apply feature IDs filter if specified
	if len(f.FeatureIDs) > 0 {
		query = query.Where(feature.IDIn(f.FeatureIDs...))
	}

	// Apply meter IDs filter if specified
	if len(f.MeterIDs) > 0 {
		query = query.Where(feature.MeterIDIn(f.MeterIDs...))
	}

	if len(f.ProductIDs) > 0 {
		query = query.Where(feature.ProductIDIn(f.ProductIDs...))
	}

	if f.NoProduct {
		query = query.Where(feature.ProductIDIsNil())
	}

	// Apply key filter if specified
	if f.LookupKey != "" {
		query = query.Where(feature.LookupKey(f.LookupKey))
	}

	// Apply lookup keys filter if specified
	if len(f.LookupKeys) > 0 {
		query = query.Where(feature.LookupKeyIn(f.LookupKeys...))
	}

	if f.NameContains != "" {
		query = query.Where(feature.NameContainsFold(f.NameContains))
	}

	// Apply time range filters if specified
	if f.TimeRangeFilter != nil {
		if f.StartTime != nil {
			query = query.Where(feature.CreatedAtGTE(*f.StartTime))
		}
		if f.EndTime != nil {
			query = query.Where(feature.CreatedAtLTE(*f.EndTime))
		}
	}

	// Apply filters using the generic function
	if f.Filters != nil {
		query, err = dsl.ApplyFilters[FeatureQuery, predicate.Feature](
			query,
			f.Filters,
			o.GetFieldResolver,
			func(p dsl.Predicate) predicate.Feature { return predicate.Feature(p) },
		)
		if err != nil {
			return nil, err
		}
	}

	// Apply sorts using the generic function
	if f.Sort != nil {
		query, err = dsl.ApplySorts[FeatureQuery, feature.OrderOption](
			query,
			f.Sort,
			o.GetFieldResolver,
			func(o dsl.OrderFunc) feature.OrderOption { return feature.OrderOption(o) },
		)
		if err != nil {
			return nil, err
		}
	}

	return query, nil
}

func (o FeatureQueryOptions) GetFieldResolver(st string) (string, error) {
	fieldName := o.GetFieldName(st)
	if fieldName == "" {
		return "", ierr.NewErrorf("unknown field name '%s' in feature query", st).
			WithHintf("Unknown field name '%s' in feature query", st).
			Mark(ierr.ErrValidation)
	}
	return fieldName, nil
}

func (r *featureRepository) SetCache(ctx context.Context, feature *domainFeature.Feature) {
	span, ctx := cache.StartInMemoryCacheSpan(ctx, "feature", "set", map[string]interface{}{
		"feature_id": feature.ID,
	})
	defer cache.FinishSpan(span)

	cacheKey := cache.GenerateKey(ctx, cache.PrefixFeature, feature.ID)
	r.cache.Set(ctx, cacheKey, feature, cache.ExpiryDefaultInMemory)
}

func (r *featureRepository) GetCache(ctx context.Context, id string) *domainFeature.Feature {
	span, ctx := cache.StartInMemoryCacheSpan(ctx, "feature", "get", map[string]interface{}{
		"feature_id": id,
	})
	defer cache.FinishSpan(span)

	cacheKey := cache.GenerateKey(ctx, cache.PrefixFeature, id)
	value, found := r.cache.Get(ctx, cacheKey)
	if !found {
		return nil
	}
	f, ok := cache.UnmarshalCacheValue[domainFeature.Feature](value)
	if !ok {
		return nil
	}
	return f
}

func (r *featureRepository) DeleteCache(ctx context.Context, featureID string) {
	span, ctx := cache.StartInMemoryCacheSpan(ctx, "feature", "delete", map[string]interface{}{
		"feature_id": featureID,
	})
	defer cache.FinishSpan(span)

	cacheKey := cache.GenerateKey(ctx, cache.PrefixFeature, featureID)
	r.cache.Delete(ctx, cacheKey)
}

func (r *featureRepository) setFeatureCacheByMeterID(ctx context.Context, feature *domainFeature.Feature) {
	if feature.MeterID == "" {
		return
	}
	span, ctx := cache.StartRedisCacheSpan(ctx, "feature", "set_by_meter_id", map[string]interface{}{
		"feature_id": feature.ID,
		"meter_id":   feature.MeterID,
	})
	defer cache.FinishSpan(span)

	cacheKey := cache.GenerateKey(ctx, cache.PrefixMeterFeature, feature.MeterID)
	r.redisCache.ForceCacheSet(ctx, cacheKey, feature, cache.ExpiryDefaultRedis)
}

func (r *featureRepository) getFeatureCacheByMeterID(ctx context.Context, meterID string) *domainFeature.Feature {
	span, ctx := cache.StartRedisCacheSpan(ctx, "feature", "get_by_meter_id", map[string]interface{}{
		"meter_id": meterID,
	})
	defer cache.FinishSpan(span)

	cacheKey := cache.GenerateKey(ctx, cache.PrefixMeterFeature, meterID)
	value, found := r.redisCache.ForceCacheGet(ctx, cacheKey)
	if !found {
		return nil
	}
	f, ok := cache.UnmarshalCacheValue[domainFeature.Feature](value)
	if !ok {
		return nil
	}
	return f
}

func (r *featureRepository) deleteFeatureCacheByMeterID(ctx context.Context, meterID string) {
	if meterID == "" {
		return
	}
	span, ctx := cache.StartRedisCacheSpan(ctx, "feature", "delete_by_meter_id", map[string]interface{}{
		"meter_id": meterID,
	})
	defer cache.FinishSpan(span)

	cacheKey := cache.GenerateKey(ctx, cache.PrefixMeterFeature, meterID)
	r.redisCache.ForceCacheDelete(ctx, cacheKey)
}
