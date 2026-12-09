package ent

import (
	"context"
	"errors"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/flow"
	"github.com/flexprice/flexprice/ent/schema"
	"github.com/flexprice/flexprice/internal/activity"
	"github.com/flexprice/flexprice/internal/clock"
	domainFlow "github.com/flexprice/flexprice/internal/domain/flow"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/lib/pq"
)

type flowRepository struct {
	client    postgres.IClient
	queryOpts FlowQueryOptions
}

func NewFlowRepository(client postgres.IClient) domainFlow.Repository {
	return &flowRepository{
		client:    client,
		queryOpts: FlowQueryOptions{},
	}
}

func (r *flowRepository) Create(ctx context.Context, f *domainFlow.Flow) error {
	client := r.client.Writer(ctx)

	span := StartRepositorySpan(ctx, "flow", "create", map[string]interface{}{
		"flow_id":    f.ID,
		"lookup_key": f.LookupKey,
	})
	defer FinishSpan(span)

	if f.EnvironmentID == "" {
		f.EnvironmentID = types.GetEnvironmentID(ctx)
	}

	_, err := client.Flow.Create().
		SetID(f.ID).
		SetTenantID(f.TenantID).
		SetEnvironmentID(f.EnvironmentID).
		SetStatus(string(f.Status)).
		SetLookupKey(f.LookupKey).
		SetName(f.Name).
		SetCurrentVersionID(f.CurrentVersionID).
		SetCreatedAt(f.CreatedAt).
		SetUpdatedAt(f.UpdatedAt).
		SetCreatedBy(f.CreatedBy).
		SetUpdatedBy(f.UpdatedBy).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		var pqErr *pq.Error
		if ent.IsConstraintError(err) && errors.As(err, &pqErr) && pqErr.Constraint == schema.FlowTenantIDEnvironmentIDLookupKeyConstraint {
			return ierr.WithError(err).
				WithHintf("A flow with lookup key %s already exists.", f.LookupKey).
				WithReportableDetails(map[string]any{
					"lookup_key": f.LookupKey,
				}).
				Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).
			WithHint("Failed to create flow").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return nil
}

func (r *flowRepository) Get(ctx context.Context, id string) (*domainFlow.Flow, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "flow", "get", map[string]interface{}{
		"flow_id": id,
	})
	defer FinishSpan(span)

	f, err := client.Flow.Query().
		Where(
			flow.ID(id),
			flow.TenantID(types.GetTenantID(ctx)),
			flow.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHintf("Flow %s was not found.", id).
				WithReportableDetails(map[string]any{
					"flow_id": id,
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to get flow").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainFlow.FromEnt(f), nil
}

func (r *flowRepository) GetByLookupKey(ctx context.Context, lookupKey string) (*domainFlow.Flow, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "flow", "get_by_lookup_key", map[string]interface{}{
		"lookup_key": lookupKey,
	})
	defer FinishSpan(span)

	f, err := client.Flow.Query().
		Where(
			flow.LookupKey(lookupKey),
			flow.TenantID(types.GetTenantID(ctx)),
			flow.EnvironmentID(types.GetEnvironmentID(ctx)),
			flow.Status(string(types.StatusPublished)),
		).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHintf("Flow %s was not found.", lookupKey).
				WithReportableDetails(map[string]any{
					"lookup_key": lookupKey,
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to get flow").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainFlow.FromEnt(f), nil
}

func (r *flowRepository) ListByIDs(ctx context.Context, ids []string) ([]*domainFlow.Flow, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "flow", "list_by_ids", map[string]interface{}{
		"count": len(ids),
	})
	defer FinishSpan(span)

	flows, err := client.Flow.Query().
		Where(
			flow.IDIn(ids...),
			flow.TenantID(types.GetTenantID(ctx)),
			flow.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list flows").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainFlow.FromEntList(flows), nil
}

func (r *flowRepository) List(ctx context.Context, filter *types.FlowFilter) ([]*domainFlow.Flow, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "flow", "list", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	query := r.queryOpts.applyEntityQueryOptions(ctx, filter, client.Flow.Query())
	query = ApplyQueryOptions(ctx, query, filter, r.queryOpts)

	flows, err := query.All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list flows").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainFlow.FromEntList(flows), nil
}

func (r *flowRepository) Count(ctx context.Context, filter *types.FlowFilter) (int, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "flow", "count", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	query := ApplyBaseFilters(ctx, client.Flow.Query(), filter, r.queryOpts)
	query = r.queryOpts.applyEntityQueryOptions(ctx, filter, query)

	count, err := query.Count(ctx)
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).
			WithHint("Failed to count flows").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return count, nil
}

func (r *flowRepository) SetCurrentVersion(ctx context.Context, id, name, versionID string) (*domainFlow.Flow, error) {
	client := r.client.Writer(ctx)

	span := StartRepositorySpan(ctx, "flow", "set_current_version", map[string]interface{}{
		"flow_id":    id,
		"version_id": versionID,
	})
	defer FinishSpan(span)

	f, err := client.Flow.UpdateOneID(id).
		Where(
			flow.TenantID(types.GetTenantID(ctx)),
			flow.EnvironmentID(types.GetEnvironmentID(ctx)),
			flow.Status(string(types.StatusPublished)),
		).
		SetName(name).
		SetCurrentVersionID(versionID).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx)).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHintf("Flow %s was not found.", id).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to update flow").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainFlow.FromEnt(f), nil
}

func (r *flowRepository) Archive(ctx context.Context, id string) error {
	client := r.client.Writer(ctx)

	span := StartRepositorySpan(ctx, "flow", "archive", map[string]interface{}{
		"flow_id": id,
	})
	defer FinishSpan(span)

	ctx = activity.WithAction(ctx, id, activity.FlowArchived)
	rows, err := client.Flow.Update().
		Where(
			flow.ID(id),
			flow.TenantID(types.GetTenantID(ctx)),
			flow.EnvironmentID(types.GetEnvironmentID(ctx)),
			flow.Status(string(types.StatusPublished)),
		).
		SetStatus(string(types.StatusArchived)).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx)).
		SaveReturning(ctx)
	if err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).
			WithHint("Failed to archive flow").
			Mark(ierr.ErrDatabase)
	}
	if len(rows) == 0 {
		return ierr.NewErrorf("flow %s not found", id).
			WithHintf("Flow %s was not found.", id).
			Mark(ierr.ErrNotFound)
	}

	SetSpanSuccess(span)
	return nil
}

// FlowQuery type alias for better readability
type FlowQuery = *ent.FlowQuery

// FlowQueryOptions implements BaseQueryOptions for flow queries
type FlowQueryOptions struct{}

func (o FlowQueryOptions) ApplyTenantFilter(ctx context.Context, query FlowQuery) FlowQuery {
	return query.Where(flow.TenantID(types.GetTenantID(ctx)))
}

func (o FlowQueryOptions) ApplyEnvironmentFilter(ctx context.Context, query FlowQuery) FlowQuery {
	environmentID := types.GetEnvironmentID(ctx)
	if environmentID != "" {
		return query.Where(flow.EnvironmentID(environmentID))
	}
	return query
}

func (o FlowQueryOptions) ApplyStatusFilter(query FlowQuery, status string) FlowQuery {
	if status == "" {
		return query.Where(flow.Status(string(types.StatusPublished)))
	}
	return query.Where(flow.Status(status))
}

func (o FlowQueryOptions) ApplySortFilter(query FlowQuery, field string, order string) FlowQuery {
	fieldName := o.GetFieldName(field)
	if fieldName == "" {
		return query
	}
	if order == types.OrderDesc {
		return query.Order(ent.Desc(fieldName))
	}
	return query.Order(ent.Asc(fieldName))
}

func (o FlowQueryOptions) ApplyPaginationFilter(query FlowQuery, limit int, offset int) FlowQuery {
	if limit > 0 {
		query = query.Limit(limit)
	}
	if offset > 0 {
		query = query.Offset(offset)
	}
	return query
}

func (o FlowQueryOptions) GetFieldName(field string) string {
	if flow.ValidColumn(field) {
		return field
	}
	return ""
}

func (o FlowQueryOptions) applyEntityQueryOptions(_ context.Context, f *types.FlowFilter, query FlowQuery) FlowQuery {
	if f == nil {
		return query
	}

	if len(f.LookupKeys) > 0 {
		query = query.Where(flow.LookupKeyIn(f.LookupKeys...))
	}

	if f.TimeRangeFilter != nil {
		if f.StartTime != nil {
			query = query.Where(flow.CreatedAtGTE(*f.StartTime))
		}
		if f.EndTime != nil {
			query = query.Where(flow.CreatedAtLTE(*f.EndTime))
		}
	}

	return query
}
