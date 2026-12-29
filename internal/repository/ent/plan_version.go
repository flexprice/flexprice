package ent

import (
	"context"

	"github.com/flexprice/flexprice/ent"
	entplanversion "github.com/flexprice/flexprice/ent/planversion"
	"github.com/flexprice/flexprice/internal/domain/planversion"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

type planVersionRepository struct {
	client    postgres.IClient
	log       *logger.Logger
	queryOpts PlanVersionQueryOptions
}

// NewPlanVersionRepository returns the Ent-backed plan version repository.
func NewPlanVersionRepository(client postgres.IClient, log *logger.Logger) planversion.Repository {
	return &planVersionRepository{
		client:    client,
		log:       log,
		queryOpts: PlanVersionQueryOptions{},
	}
}

func (r *planVersionRepository) Create(ctx context.Context, v *planversion.PlanVersion) error {
	span, ctx := startRepositorySpanWithContext(ctx, "plan_version", "create_plan_version", map[string]interface{}{
		"plan_id": v.PlanID,
		"version": v.Version,
	})
	defer FinishSpan(span)

	environmentID := v.EnvironmentID
	if environmentID == "" {
		environmentID = types.GetEnvironmentID(ctx)
	}

	_, err := r.client.Writer(ctx).PlanVersion.Create().
		SetID(v.ID).
		SetPlanID(v.PlanID).
		SetVersion(v.Version).
		SetAudience(v.Audience).
		SetPriceSequence(v.PriceSequence).
		SetPublishedAt(v.PublishedAt).
		SetPublishedBy(v.PublishedBy).
		SetTenantID(v.TenantID).
		SetEnvironmentID(environmentID).
		SetStatus(string(v.Status)).
		SetCreatedAt(v.CreatedAt).
		SetUpdatedAt(v.UpdatedAt).
		SetCreatedBy(v.CreatedBy).
		SetUpdatedBy(v.UpdatedBy).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		details := map[string]interface{}{"plan_id": v.PlanID, "version": v.Version}
		if ent.IsConstraintError(err) {
			return ierr.WithError(err).
				WithHint("This plan version already exists").
				WithReportableDetails(details).
				Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).
			WithHint("Failed to create plan version").
			WithReportableDetails(details).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return nil
}

func (r *planVersionRepository) List(ctx context.Context, filter *types.PlanVersionFilter) ([]*planversion.PlanVersion, error) {
	if filter == nil {
		filter = types.NewPlanVersionFilter()
	}

	span, ctx := startRepositorySpanWithContext(ctx, "plan_version", "list_plan_versions", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	if err := filter.Validate(); err != nil {
		SetSpanError(span, err)
		return nil, err
	}

	query := r.queryOpts.applyEntityQueryOptions(filter, r.client.Reader(ctx).PlanVersion.Query())
	query = ApplyQueryOptions(ctx, query, filter, r.queryOpts)

	rows, err := query.All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list plan versions").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return planversion.FromEntList(rows), nil
}

func (r *planVersionRepository) Count(ctx context.Context, filter *types.PlanVersionFilter) (int, error) {
	if filter == nil {
		filter = types.NewPlanVersionFilter()
	}

	span, ctx := startRepositorySpanWithContext(ctx, "plan_version", "count_plan_versions", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	if err := filter.Validate(); err != nil {
		SetSpanError(span, err)
		return 0, err
	}

	query := r.queryOpts.applyEntityQueryOptions(filter, r.client.Reader(ctx).PlanVersion.Query())
	query = ApplyBaseFilters(ctx, query, filter, r.queryOpts)

	count, err := query.Count(ctx)
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).
			WithHint("Failed to count plan versions").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return count, nil
}

// PlanVersionQueryOptions implements BaseQueryOptions for plan version queries.
type PlanVersionQueryOptions struct{}

type PlanVersionQuery = *ent.PlanVersionQuery

func (o PlanVersionQueryOptions) ApplyTenantFilter(ctx context.Context, query PlanVersionQuery) PlanVersionQuery {
	return query.Where(entplanversion.TenantID(types.GetTenantID(ctx)))
}

func (o PlanVersionQueryOptions) ApplyEnvironmentFilter(ctx context.Context, query PlanVersionQuery) PlanVersionQuery {
	return query.Where(entplanversion.EnvironmentID(types.GetEnvironmentID(ctx)))
}

func (o PlanVersionQueryOptions) ApplyStatusFilter(query PlanVersionQuery, status string) PlanVersionQuery {
	if status == "" {
		return query.Where(entplanversion.Status(string(types.StatusPublished)))
	}
	return query.Where(entplanversion.Status(status))
}

func (o PlanVersionQueryOptions) ApplySortFilter(query PlanVersionQuery, field string, order string) PlanVersionQuery {
	orderFunc := ent.Desc
	if order == "asc" {
		orderFunc = ent.Asc
	}
	return query.Order(orderFunc(o.GetFieldName(field)))
}

func (o PlanVersionQueryOptions) ApplyPaginationFilter(query PlanVersionQuery, limit int, offset int) PlanVersionQuery {
	query = query.Limit(limit)
	if offset > 0 {
		query = query.Offset(offset)
	}
	return query
}

// GetFieldName returns the column for a sort field; ent's ValidColumn keeps it in step with the schema.
func (o PlanVersionQueryOptions) GetFieldName(field string) string {
	if entplanversion.ValidColumn(field) {
		return field
	}
	return ""
}

func (o PlanVersionQueryOptions) GetFieldResolver(field string) (string, error) {
	fieldName := o.GetFieldName(field)
	if fieldName == "" {
		return "", ierr.NewErrorf("unknown field name '%s' in plan version query", field).
			Mark(ierr.ErrValidation)
	}
	return fieldName, nil
}

func (o PlanVersionQueryOptions) applyEntityQueryOptions(f *types.PlanVersionFilter, query PlanVersionQuery) PlanVersionQuery {
	if len(f.PlanIDs) > 0 {
		query = query.Where(entplanversion.PlanIDIn(f.PlanIDs...))
	}

	if len(f.Versions) > 0 {
		query = query.Where(entplanversion.VersionIn(f.Versions...))
	}

	if len(f.Audiences) > 0 {
		query = query.Where(entplanversion.AudienceIn(f.Audiences...))
	}

	if f.TimeRangeFilter != nil {
		if f.StartTime != nil {
			query = query.Where(entplanversion.PublishedAtGTE(*f.StartTime))
		}
		if f.EndTime != nil {
			query = query.Where(entplanversion.PublishedAtLTE(*f.EndTime))
		}
	}

	return query
}
