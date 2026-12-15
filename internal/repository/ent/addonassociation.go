package ent

import (
	"context"
	"errors"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/lib/pq"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/addonassociation"
	"github.com/flexprice/flexprice/ent/predicate"
	"github.com/flexprice/flexprice/internal/cache"
	domainAddonAssociation "github.com/flexprice/flexprice/internal/domain/addonassociation"
	"github.com/flexprice/flexprice/internal/dsl"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

const addonAssociationBatchSize = 1000

type addonAssociationRepository struct {
	client     postgres.IClient
	log        *logger.Logger
	queryOpts  AddonAssociationQueryOptions
	redisCache cache.RedisCache
}

func NewAddonAssociationRepository(client postgres.IClient, log *logger.Logger, redisCache cache.RedisCache) domainAddonAssociation.Repository {
	return &addonAssociationRepository{
		client:     client,
		log:        log,
		queryOpts:  AddonAssociationQueryOptions{},
		redisCache: redisCache,
	}
}

// applyActiveAddonAssociationFilter applies a time-window filter to return associations active during the window
// Active means: published AND addon_status = active AND starts on/before window end AND (no end or end after window start)
// If both bounds are nil, it simply enforces published + active status.
func (o *AddonAssociationQueryOptions) applyActiveAddonAssociationFilter(query *ent.AddonAssociationQuery, windowStart, windowEnd *time.Time, addonStatuses []string) *ent.AddonAssociationQuery {
	if len(addonStatuses) == 0 {
		addonStatuses = []string{string(types.AddonStatusActive)}
	}

	query = query.Where(
		addonassociation.Status(string(types.StatusPublished)),
		addonassociation.AddonStatusIn(addonStatuses...),
	)

	// If no bounds provided, return status-qualified associations
	if windowStart == nil && windowEnd == nil {
		return query
	}

	// Derive bounds
	var start time.Time
	if windowStart != nil {
		start = *windowStart
	} else if windowEnd != nil {
		// If only end provided, treat start as end (point-in-time)
		start = *windowEnd
	}

	var end time.Time
	if windowEnd != nil {
		end = *windowEnd
	} else {
		// If only start provided, treat end as start (point-in-time)
		end = start
	}

	// Overlap condition: start_date <= windowEnd AND (end_date is nil OR end_date > windowStart)
	return query.Where(
		addonassociation.Or(
			addonassociation.StartDateLTE(end),
			addonassociation.StartDateIsNil(),
		),
		addonassociation.Or(
			addonassociation.EndDateGT(start),
			addonassociation.EndDateIsNil(),
		),
	)
}

func (r *addonAssociationRepository) Create(ctx context.Context, a *domainAddonAssociation.AddonAssociation) error {
	client := r.client.Writer(ctx)

	r.log.Debug(ctx, "creating addon association",
		"addon_association_id", a.ID,
		"addon_id", a.AddonID,
		"entity_id", a.EntityID,
		"entity_type", a.EntityType,
	)

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "addon_association", "create", map[string]interface{}{
		"addon_association_id": a.ID,
		"addon_id":             a.AddonID,
		"entity_id":            a.EntityID,
		"entity_type":          a.EntityType,
	})
	defer FinishSpan(span)

	_, err := client.AddonAssociation.Create().
		SetID(a.ID).
		SetTenantID(types.GetTenantID(ctx)).
		SetEnvironmentID(a.EnvironmentID).
		SetEntityID(a.EntityID).
		SetEntityType(string(a.EntityType)).
		SetAddonID(a.AddonID).
		SetNillableStartDate(a.StartDate).
		SetNillableEndDate(a.EndDate).
		SetAddonStatus(string(a.AddonStatus)).
		SetCancellationReason(a.CancellationReason).
		SetNillableCancelledAt(a.CancelledAt).
		SetMetadata(a.Metadata).
		SetSyncedPriceSequence(a.SyncedPriceSequence).
		SetCreatedBy(types.GetUserID(ctx)).
		SetUpdatedBy(types.GetUserID(ctx)).
		SetCreatedAt(a.CreatedAt).
		SetUpdatedAt(a.UpdatedAt).
		Save(ctx)

	if err != nil {
		SetSpanError(span, err)
		if ent.IsConstraintError(err) {
			var pqErr *pq.Error
			if errors.As(err, &pqErr) {
				return ierr.WithError(err).
					WithHint("Addon association with same entity ID, environment ID and addon ID already exists").
					WithReportableDetails(map[string]any{
						"entity_id":      a.EntityID,
						"environment_id": a.EnvironmentID,
						"addon_id":       a.AddonID,
					}).
					Mark(ierr.ErrAlreadyExists)
			}
			return ierr.WithError(err).
				WithHint("Addon association with same entity ID, environment ID and addon ID already exists").
				WithReportableDetails(map[string]any{
					"entity_id":      a.EntityID,
					"environment_id": a.EnvironmentID,
					"addon_id":       a.AddonID,
				}).
				Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).
			WithHint("Failed to create addon association").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return nil
}

func (r *addonAssociationRepository) GetByID(ctx context.Context, id string) (*domainAddonAssociation.AddonAssociation, error) {
	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "addon_association", "get", map[string]interface{}{
		"addon_association_id": id,
	})
	defer FinishSpan(span)

	// Try to get from cache first
	if cachedAddonAssociation := r.GetCache(ctx, id); cachedAddonAssociation != nil {
		return cachedAddonAssociation, nil
	}

	client := r.client.Reader(ctx)

	r.log.Debug(ctx, "getting addon association",
		"addon_association_id", id,
		"tenant_id", types.GetTenantID(ctx),
	)

	a, err := client.AddonAssociation.Query().
		Where(
			addonassociation.ID(id),
			addonassociation.TenantID(types.GetTenantID(ctx)),
			addonassociation.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Only(ctx)

	if err != nil {
		SetSpanError(span, err)

		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHintf("Addon association with ID %s was not found", id).
				WithReportableDetails(map[string]any{
					"addon_association_id": id,
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHintf("Failed to get addon association with ID %s", id).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	addonAssociationData := domainAddonAssociation.FromEnt(a)
	r.SetCache(ctx, addonAssociationData)
	return addonAssociationData, nil
}

func (r *addonAssociationRepository) List(ctx context.Context, filter *types.AddonAssociationFilter) ([]*domainAddonAssociation.AddonAssociation, error) {
	if filter == nil {
		filter = &types.AddonAssociationFilter{
			QueryFilter: types.NewDefaultQueryFilter(),
		}
	}

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "addon_association", "list", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	client := r.client.Reader(ctx)
	query := client.AddonAssociation.Query()

	// Apply entity-specific filters
	query, err := r.queryOpts.applyEntityQueryOptions(ctx, filter, query)
	if err != nil {
		return nil, err
	}

	// Apply common query options
	query = ApplyQueryOptions(ctx, query, filter, r.queryOpts)

	addonAssociations, err := query.All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list addon associations").
			WithReportableDetails(map[string]any{
				"filter": filter,
			}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainAddonAssociation.FromEntList(addonAssociations), nil
}

func (r *addonAssociationRepository) Count(ctx context.Context, filter *types.AddonAssociationFilter) (int, error) {
	client := r.client.Reader(ctx)

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "addon_association", "count", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	query := client.AddonAssociation.Query()

	query = ApplyBaseFilters(ctx, query, filter, r.queryOpts)
	query, err := r.queryOpts.applyEntityQueryOptions(ctx, filter, query)
	if err != nil {
		return 0, err
	}

	count, err := query.Count(ctx)
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).
			WithHint("Failed to count addon associations").
			WithReportableDetails(map[string]any{
				"filter": filter,
			}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return count, nil
}

func (r *addonAssociationRepository) Update(ctx context.Context, a *domainAddonAssociation.AddonAssociation) error {
	client := r.client.Writer(ctx)

	r.log.Debug(ctx, "updating addon association",
		"addon_association_id", a.ID,
		"tenant_id", types.GetTenantID(ctx),
	)

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "addon_association", "update", map[string]interface{}{
		"addon_association_id": a.ID,
	})
	defer FinishSpan(span)

	_, err := client.AddonAssociation.Update().
		Where(
			addonassociation.ID(a.ID),
			addonassociation.TenantID(types.GetTenantID(ctx)),
			addonassociation.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		SetNillableStartDate(a.StartDate).
		SetNillableEndDate(a.EndDate).
		SetAddonStatus(string(a.AddonStatus)).
		SetCancellationReason(a.CancellationReason).
		SetNillableCancelledAt(a.CancelledAt).
		SetMetadata(a.Metadata).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx)).
		Save(ctx)

	if err != nil {
		SetSpanError(span, err)

		if ent.IsNotFound(err) {
			return ierr.WithError(err).
				WithHintf("Addon association with ID %s was not found", a.ID).
				WithReportableDetails(map[string]any{
					"addon_association_id": a.ID,
				}).
				Mark(ierr.ErrNotFound)
		}
		return ierr.WithError(err).
			WithHint("Failed to update addon association").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	r.DeleteCache(ctx, a.ID)
	return nil
}

func (r *addonAssociationRepository) Delete(ctx context.Context, id string) error {
	client := r.client.Writer(ctx)

	r.log.Debug(ctx, "deleting addon association",
		"addon_association_id", id,
		"tenant_id", types.GetTenantID(ctx),
	)

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "addon_association", "delete", map[string]interface{}{
		"addon_association_id": id,
	})
	defer FinishSpan(span)

	_, err := client.AddonAssociation.Update().
		Where(
			addonassociation.ID(id),
			addonassociation.TenantID(types.GetTenantID(ctx)),
			addonassociation.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		SetStatus(string(types.StatusArchived)).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx)).
		Save(ctx)

	if err != nil {
		SetSpanError(span, err)

		if ent.IsNotFound(err) {
			return ierr.WithError(err).
				WithHintf("Addon association with ID %s was not found", id).
				WithReportableDetails(map[string]any{
					"addon_association_id": id,
				}).
				Mark(ierr.ErrNotFound)
		}
		return ierr.WithError(err).
			WithHint("Failed to delete addon association").
			WithReportableDetails(map[string]any{
				"addon_association_id": id,
			}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	r.DeleteCache(ctx, id)
	return nil
}

func (r *addonAssociationRepository) CreateBulk(ctx context.Context, associations []*domainAddonAssociation.AddonAssociation) error {
	if len(associations) == 0 {
		return nil
	}

	span := StartRepositorySpan(ctx, "addon_association", "create_bulk", map[string]interface{}{
		"count": len(associations),
	})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)

	bulk := make([]*ent.AddonAssociationCreate, len(associations))
	for i, a := range associations {
		if a.EnvironmentID == "" {
			a.EnvironmentID = types.GetEnvironmentID(ctx)
		}

		bulk[i] = client.AddonAssociation.Create().
			SetID(a.ID).
			SetTenantID(types.GetTenantID(ctx)).
			SetEnvironmentID(a.EnvironmentID).
			SetEntityID(a.EntityID).
			SetEntityType(string(a.EntityType)).
			SetAddonID(a.AddonID).
			SetNillableStartDate(a.StartDate).
			SetNillableEndDate(a.EndDate).
			SetAddonStatus(string(a.AddonStatus)).
			SetCancellationReason(a.CancellationReason).
			SetNillableCancelledAt(a.CancelledAt).
			SetMetadata(a.Metadata).
			SetSyncedPriceSequence(a.SyncedPriceSequence).
			SetStatus(string(a.Status)).
			SetCreatedBy(types.GetUserID(ctx)).
			SetUpdatedBy(types.GetUserID(ctx)).
			SetCreatedAt(a.CreatedAt).
			SetUpdatedAt(a.UpdatedAt)
	}

	for i := 0; i < len(bulk); i += addonAssociationBatchSize {
		end := min(i+addonAssociationBatchSize, len(bulk))

		if _, err := client.AddonAssociation.CreateBulk(bulk[i:end]...).Save(ctx); err != nil {
			SetSpanError(span, err)
			if ent.IsConstraintError(err) {
				return ierr.WithError(err).
					WithHint("An addon association with the same entity ID, environment ID and addon ID already exists").
					WithReportableDetails(map[string]any{
						"count":       len(associations),
						"batch_start": i,
						"batch_end":   end,
					}).
					Mark(ierr.ErrAlreadyExists)
			}
			return ierr.WithError(err).
				WithHint("Failed to create addon associations in bulk").
				WithReportableDetails(map[string]any{
					"count":       len(associations),
					"batch_start": i,
					"batch_end":   end,
				}).
				Mark(ierr.ErrDatabase)
		}
	}

	SetSpanSuccess(span)
	return nil
}

func (r *addonAssociationRepository) CancelBulk(ctx context.Context, ids []string, effectiveAt time.Time, reason string) error {
	if len(ids) == 0 {
		return nil
	}

	span := StartRepositorySpan(ctx, "addon_association", "cancel_bulk", map[string]interface{}{
		"count": len(ids),
	})
	defer FinishSpan(span)

	update := r.client.Writer(ctx).AddonAssociation.Update().
		Where(
			addonassociation.IDIn(ids...),
			addonassociation.TenantID(types.GetTenantID(ctx)),
			addonassociation.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		SetEndDate(effectiveAt).
		SetCancelledAt(effectiveAt).
		SetAddonStatus(string(types.AddonStatusCancelled)).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx))

	if reason != "" {
		update = update.SetCancellationReason(reason)
	}

	if _, err := update.Save(ctx); err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).
			WithHint("Failed to cancel addon associations in bulk").
			WithReportableDetails(map[string]any{"addon_association_ids": ids}).
			Mark(ierr.ErrDatabase)
	}

	for _, id := range ids {
		r.DeleteCache(ctx, id)
	}

	SetSpanSuccess(span)
	return nil
}

func (r *addonAssociationRepository) ActivateBulk(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}

	span := StartRepositorySpan(ctx, "addon_association", "activate_bulk", map[string]interface{}{
		"count": len(ids),
	})
	defer FinishSpan(span)

	update := r.client.Writer(ctx).AddonAssociation.Update().
		Where(
			addonassociation.IDIn(ids...),
			addonassociation.TenantID(types.GetTenantID(ctx)),
			addonassociation.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		SetAddonStatus(string(types.AddonStatusActive)).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx))

	if _, err := update.Save(ctx); err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).
			WithHint("Failed to activate addon associations in bulk").
			WithReportableDetails(map[string]any{"addon_association_ids": ids}).
			Mark(ierr.ErrDatabase)
	}

	for _, id := range ids {
		r.DeleteCache(ctx, id)
	}

	SetSpanSuccess(span)
	return nil
}

func (r *addonAssociationRepository) DeleteBulk(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}

	span := StartRepositorySpan(ctx, "addon_association", "delete_bulk", map[string]interface{}{
		"count": len(ids),
	})
	defer FinishSpan(span)

	update := r.client.Writer(ctx).AddonAssociation.Update().
		Where(
			addonassociation.IDIn(ids...),
			addonassociation.TenantID(types.GetTenantID(ctx)),
			addonassociation.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		SetStatus(string(types.StatusArchived)).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx))

	if _, err := update.Save(ctx); err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).
			WithHint("Failed to archive addon associations in bulk").
			WithReportableDetails(map[string]any{"addon_association_ids": ids}).
			Mark(ierr.ErrDatabase)
	}

	for _, id := range ids {
		r.DeleteCache(ctx, id)
	}

	SetSpanSuccess(span)
	return nil
}

func (r *addonAssociationRepository) GetByIDs(ctx context.Context, ids []string) ([]*domainAddonAssociation.AddonAssociation, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	span := StartRepositorySpan(ctx, "addon_association", "get_by_ids", map[string]interface{}{
		"count": len(ids),
	})
	defer FinishSpan(span)

	client := r.client.Reader(ctx)

	associations, err := client.AddonAssociation.Query().
		Where(
			addonassociation.IDIn(ids...),
			addonassociation.TenantID(types.GetTenantID(ctx)),
			addonassociation.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		All(ctx)

	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to get addon associations").
			WithReportableDetails(map[string]any{"addon_association_ids": ids}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainAddonAssociation.FromEntList(associations), nil
}

// AddonAssociationQuery type alias for better readability
type AddonAssociationQuery = *ent.AddonAssociationQuery

// AddonAssociationQueryOptions implements query options for addon association filtering and sorting
type AddonAssociationQueryOptions struct{}

func (o AddonAssociationQueryOptions) ApplyTenantFilter(ctx context.Context, query AddonAssociationQuery) AddonAssociationQuery {
	return query.Where(addonassociation.TenantID(types.GetTenantID(ctx)))
}

func (o AddonAssociationQueryOptions) ApplyEnvironmentFilter(ctx context.Context, query AddonAssociationQuery) AddonAssociationQuery {
	environmentID := types.GetEnvironmentID(ctx)
	if environmentID != "" {
		return query.Where(addonassociation.EnvironmentIDEQ(environmentID))
	}
	return query
}

func (o AddonAssociationQueryOptions) ApplyStatusFilter(query AddonAssociationQuery, status string) AddonAssociationQuery {
	if status == "" {
		return query.Where(addonassociation.StatusEQ(string(types.StatusPublished)))
	}
	return query.Where(addonassociation.Status(status))
}

func (o AddonAssociationQueryOptions) ApplySortFilter(query AddonAssociationQuery, field string, order string) AddonAssociationQuery {
	orderFunc := ent.Desc
	if order == "asc" {
		orderFunc = ent.Asc
	}
	return query.Order(orderFunc(o.GetFieldName(field)))
}

func (o AddonAssociationQueryOptions) ApplyPaginationFilter(query AddonAssociationQuery, limit int, offset int) AddonAssociationQuery {
	query = query.Limit(limit)
	if offset > 0 {
		query = query.Offset(offset)
	}
	return query
}

// GetFieldName returns the ent field name for addon_association; delegates to ent's ValidColumn so new schema fields are supported automatically.
func (o AddonAssociationQueryOptions) GetFieldName(field string) string {
	if addonassociation.ValidColumn(field) {
		return field
	}
	return ""
}

func (o AddonAssociationQueryOptions) applyEntityQueryOptions(ctx context.Context, f *types.AddonAssociationFilter, query AddonAssociationQuery) (AddonAssociationQuery, error) {
	var err error
	if f == nil {
		return query, nil
	}

	if len(f.AssociationIDs) > 0 {
		query = query.Where(addonassociation.IDIn(f.AssociationIDs...))
	}

	// Apply addon IDs filter if specified
	if len(f.AddonIDs) > 0 {
		query = query.Where(addonassociation.AddonIDIn(f.AddonIDs...))
	}

	// Apply entity type filter if specified
	if f.EntityType != nil {
		query = query.Where(addonassociation.EntityType(string(*f.EntityType)))
	}

	// Apply entity IDs filter if specified
	if len(f.EntityIDs) > 0 {
		query = query.Where(addonassociation.EntityIDIn(f.EntityIDs...))
	}

	// Apply addon status filter if specified
	if len(f.AddonStatuses) > 0 {
		query = query.Where(addonassociation.AddonStatusIn(f.AddonStatuses...))
	}
	if f.AddonStatus != nil {
		query = query.Where(addonassociation.AddonStatus(*f.AddonStatus))
	}

	// Apply active window filter if specified
	if f.StartDate != nil || f.EndDate != nil {
		query = o.applyActiveAddonAssociationFilter(query, f.StartDate, f.EndDate, f.AddonStatuses)
	}

	if f.ActiveAt != nil {
		query = query.Where(
			addonassociation.StartDateLTE(*f.ActiveAt),
			addonassociation.Or(
				addonassociation.EndDateIsNil(),
				addonassociation.EndDateGT(*f.ActiveAt),
			),
		)
	}

	// Apply time range filters if specified
	if f.TimeRangeFilter != nil {
		if f.StartTime != nil {
			query = query.Where(addonassociation.CreatedAtGTE(*f.StartTime))
		}
		if f.EndTime != nil {
			query = query.Where(addonassociation.CreatedAtLTE(*f.EndTime))
		}
	}

	// Apply filters using the generic function
	if f.Filters != nil {
		query, err = dsl.ApplyFilters[AddonAssociationQuery, predicate.AddonAssociation](
			query,
			f.Filters,
			o.GetFieldResolver,
			func(p dsl.Predicate) predicate.AddonAssociation { return predicate.AddonAssociation(p) },
		)
		if err != nil {
			return nil, err
		}
	}

	// Apply sorts using the generic function
	if f.Sort != nil {
		query, err = dsl.ApplySorts[AddonAssociationQuery, addonassociation.OrderOption](
			query,
			f.Sort,
			o.GetFieldResolver,
			func(o dsl.OrderFunc) addonassociation.OrderOption { return addonassociation.OrderOption(o) },
		)
		if err != nil {
			return nil, err
		}
	}

	return query, nil
}

func (o AddonAssociationQueryOptions) GetFieldResolver(st string) (string, error) {
	fieldName := o.GetFieldName(st)
	if fieldName == "" {
		return "", ierr.NewErrorf("unknown field name '%s' in addon association query", st).
			WithHintf("Unknown field name '%s' in addon association query", st).
			Mark(ierr.ErrValidation)
	}
	return fieldName, nil
}

func (r *addonAssociationRepository) SetCache(ctx context.Context, addonAssociation *domainAddonAssociation.AddonAssociation) {
	if inTransaction(ctx, r.client) {
		return
	}
	span, ctx := cache.StartRedisCacheSpan(ctx, "addon_association", "set", map[string]interface{}{
		"addon_association_id": addonAssociation.ID,
	})
	defer cache.FinishSpan(span)

	cacheKey := cache.GenerateKey(ctx, cache.PrefixAddonAssociation, addonAssociation.ID)
	r.redisCache.Set(ctx, cacheKey, addonAssociation, cache.ExpiryDefaultRedis)
}

func (r *addonAssociationRepository) GetCache(ctx context.Context, id string) *domainAddonAssociation.AddonAssociation {
	if inTransaction(ctx, r.client) {
		return nil
	}
	span, ctx := cache.StartRedisCacheSpan(ctx, "addon_association", "get", map[string]interface{}{
		"addon_association_id": id,
	})
	defer cache.FinishSpan(span)

	cacheKey := cache.GenerateKey(ctx, cache.PrefixAddonAssociation, id)
	value, found := r.redisCache.Get(ctx, cacheKey)
	if !found {
		return nil
	}
	aa, ok := cache.UnmarshalCacheValue[domainAddonAssociation.AddonAssociation](value)
	if !ok {
		return nil
	}
	return aa
}

func (r *addonAssociationRepository) DeleteCache(ctx context.Context, addonAssociationID string) {
	cacheKey := cache.GenerateKey(ctx, cache.PrefixAddonAssociation, addonAssociationID)
	afterCommit(ctx, func() {
		span, spanCtx := cache.StartRedisCacheSpan(ctx, "addon_association", "delete", map[string]interface{}{
			"addon_association_id": addonAssociationID,
		})
		defer cache.FinishSpan(span)

		r.redisCache.Delete(spanCtx, cacheKey)
	})
}
