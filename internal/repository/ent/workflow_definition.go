package ent

import (
	"context"
	"errors"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/schema"
	"github.com/flexprice/flexprice/ent/workflowdefinition"
	"github.com/flexprice/flexprice/internal/clock"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/workflows"
	"github.com/lib/pq"
)

type workflowDefinitionRepository struct {
	client    postgres.IClient
	queryOpts WorkflowDefinitionQueryOptions
}

func NewWorkflowDefinitionRepository(client postgres.IClient) workflows.Repository {
	return &workflowDefinitionRepository{
		client:    client,
		queryOpts: WorkflowDefinitionQueryOptions{},
	}
}

func (r *workflowDefinitionRepository) Create(ctx context.Context, f *workflows.WorkflowDefinition) error {
	client := r.client.Writer(ctx)

	span := StartRepositorySpan(ctx, "workflow_definition", "create", map[string]interface{}{
		"workflow_definition_id": f.ID,
		"lookup_key":             f.LookupKey,
	})
	defer FinishSpan(span)

	if f.EnvironmentID == "" {
		f.EnvironmentID = types.GetEnvironmentID(ctx)
	}

	_, err := client.WorkflowDefinition.Create().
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
		if ent.IsConstraintError(err) && errors.As(err, &pqErr) && pqErr.Constraint == schema.WorkflowDefinitionTenantIDEnvironmentIDLookupKeyConstraint {
			return ierr.WithError(err).
				WithHintf("A workflow with lookup key %s already exists.", f.LookupKey).
				WithReportableDetails(map[string]any{
					"lookup_key": f.LookupKey,
				}).
				Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).
			WithHint("Failed to create workflow").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return nil
}

func (r *workflowDefinitionRepository) Get(ctx context.Context, id string) (*workflows.WorkflowDefinition, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "workflow_definition", "get", map[string]interface{}{
		"workflow_definition_id": id,
	})
	defer FinishSpan(span)

	f, err := client.WorkflowDefinition.Query().
		Where(
			workflowdefinition.ID(id),
			workflowdefinition.TenantID(types.GetTenantID(ctx)),
			workflowdefinition.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHintf("Workflow definition %s was not found.", id).
				WithReportableDetails(map[string]any{
					"workflow_definition_id": id,
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to get workflow").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return workflowDefinitionFromEnt(f), nil
}

func (r *workflowDefinitionRepository) GetByLookupKey(ctx context.Context, lookupKey string) (*workflows.WorkflowDefinition, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "workflow_definition", "get_by_lookup_key", map[string]interface{}{
		"lookup_key": lookupKey,
	})
	defer FinishSpan(span)

	f, err := client.WorkflowDefinition.Query().
		Where(
			workflowdefinition.LookupKey(lookupKey),
			workflowdefinition.TenantID(types.GetTenantID(ctx)),
			workflowdefinition.EnvironmentID(types.GetEnvironmentID(ctx)),
			workflowdefinition.Status(string(types.StatusPublished)),
		).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHintf("Workflow definition %s was not found.", lookupKey).
				WithReportableDetails(map[string]any{
					"lookup_key": lookupKey,
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to get workflow").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return workflowDefinitionFromEnt(f), nil
}

func (r *workflowDefinitionRepository) ListByIDs(ctx context.Context, ids []string) ([]*domainWorkflowDefinition.WorkflowDefinition, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "workflow_definition", "list_by_ids", map[string]interface{}{
		"count": len(ids),
	})
	defer FinishSpan(span)

	definitions, err := client.WorkflowDefinition.Query().
		Where(
			workflowdefinition.IDIn(ids...),
			workflowdefinition.TenantID(types.GetTenantID(ctx)),
			workflowdefinition.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list workflows").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainWorkflowDefinition.FromEntList(definitions), nil
}

func (r *workflowDefinitionRepository) List(ctx context.Context, filter *types.WorkflowDefinitionFilter) ([]*domainWorkflowDefinition.WorkflowDefinition, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "workflow_definition", "list", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	query := r.queryOpts.applyEntityQueryOptions(ctx, filter, client.WorkflowDefinition.Query())
	query = ApplyQueryOptions(ctx, query, filter, r.queryOpts)

	definitions, err := query.All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list workflows").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return workflowDefinitionFromEntList(definitions), nil
}

func (r *workflowDefinitionRepository) Count(ctx context.Context, filter *types.WorkflowDefinitionFilter) (int, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "workflow_definition", "count", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	query := ApplyBaseFilters(ctx, client.WorkflowDefinition.Query(), filter, r.queryOpts)
	query = r.queryOpts.applyEntityQueryOptions(ctx, filter, query)

	count, err := query.Count(ctx)
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).
			WithHint("Failed to count workflows").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return count, nil
}

func (r *workflowDefinitionRepository) SetCurrentVersion(ctx context.Context, id, name, versionID string) (*workflows.WorkflowDefinition, error) {
	client := r.client.Writer(ctx)

	span := StartRepositorySpan(ctx, "workflow_definition", "set_current_version", map[string]interface{}{
		"workflow_definition_id": id,
		"version_id":             versionID,
	})
	defer FinishSpan(span)

	f, err := client.WorkflowDefinition.UpdateOneID(id).
		Where(
			workflowdefinition.TenantID(types.GetTenantID(ctx)),
			workflowdefinition.EnvironmentID(types.GetEnvironmentID(ctx)),
			workflowdefinition.Status(string(types.StatusPublished)),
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
				WithHintf("Workflow definition %s was not found.", id).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to update workflow").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return workflowDefinitionFromEnt(f), nil
}

func (r *workflowDefinitionRepository) Archive(ctx context.Context, id string) error {
	client := r.client.Writer(ctx)

	span := StartRepositorySpan(ctx, "workflow_definition", "archive", map[string]interface{}{
		"workflow_definition_id": id,
	})
	defer FinishSpan(span)

	rows, err := client.WorkflowDefinition.Update().
		Where(
			workflowdefinition.ID(id),
			workflowdefinition.TenantID(types.GetTenantID(ctx)),
			workflowdefinition.EnvironmentID(types.GetEnvironmentID(ctx)),
			workflowdefinition.Status(string(types.StatusPublished)),
		).
		SetStatus(string(types.StatusArchived)).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx)).
		SaveReturning(ctx)
	if err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).
			WithHint("Failed to archive workflow").
			Mark(ierr.ErrDatabase)
	}
	if len(rows) == 0 {
		return ierr.NewErrorf("workflow %s not found", id).
			WithHintf("Workflow definition %s was not found.", id).
			Mark(ierr.ErrNotFound)
	}

	SetSpanSuccess(span)
	return nil
}

// WorkflowDefinitionQuery type alias for better readability
type WorkflowDefinitionQuery = *ent.WorkflowDefinitionQuery

// WorkflowDefinitionQueryOptions implements BaseQueryOptions for workflow queries
type WorkflowDefinitionQueryOptions struct{}

func (o WorkflowDefinitionQueryOptions) ApplyTenantFilter(ctx context.Context, query WorkflowDefinitionQuery) WorkflowDefinitionQuery {
	return query.Where(workflowdefinition.TenantID(types.GetTenantID(ctx)))
}

func (o WorkflowDefinitionQueryOptions) ApplyEnvironmentFilter(ctx context.Context, query WorkflowDefinitionQuery) WorkflowDefinitionQuery {
	environmentID := types.GetEnvironmentID(ctx)
	if environmentID != "" {
		return query.Where(workflowdefinition.EnvironmentID(environmentID))
	}
	return query
}

func (o WorkflowDefinitionQueryOptions) ApplyStatusFilter(query WorkflowDefinitionQuery, status string) WorkflowDefinitionQuery {
	if status == "" {
		return query.Where(workflowdefinition.Status(string(types.StatusPublished)))
	}
	return query.Where(workflowdefinition.Status(status))
}

func (o WorkflowDefinitionQueryOptions) ApplySortFilter(query WorkflowDefinitionQuery, field string, order string) WorkflowDefinitionQuery {
	fieldName := o.GetFieldName(field)
	if fieldName == "" {
		return query
	}
	if order == types.OrderDesc {
		return query.Order(ent.Desc(fieldName))
	}
	return query.Order(ent.Asc(fieldName))
}

func (o WorkflowDefinitionQueryOptions) ApplyPaginationFilter(query WorkflowDefinitionQuery, limit int, offset int) WorkflowDefinitionQuery {
	if limit > 0 {
		query = query.Limit(limit)
	}
	if offset > 0 {
		query = query.Offset(offset)
	}
	return query
}

func (o WorkflowDefinitionQueryOptions) GetFieldName(field string) string {
	if workflowdefinition.ValidColumn(field) {
		return field
	}
	return ""
}

func (o WorkflowDefinitionQueryOptions) applyEntityQueryOptions(_ context.Context, f *types.WorkflowDefinitionFilter, query WorkflowDefinitionQuery) WorkflowDefinitionQuery {
	if f == nil {
		return query
	}

	if len(f.LookupKeys) > 0 {
		query = query.Where(workflowdefinition.LookupKeyIn(f.LookupKeys...))
	}

	if f.TimeRangeFilter != nil {
		if f.StartTime != nil {
			query = query.Where(workflowdefinition.CreatedAtGTE(*f.StartTime))
		}
		if f.EndTime != nil {
			query = query.Where(workflowdefinition.CreatedAtLTE(*f.EndTime))
		}
	}

	return query
}

// workflowDefinitionFromEnt converts an ent Workflow to a domain Workflow.
func workflowDefinitionFromEnt(e *ent.WorkflowDefinition) *workflows.WorkflowDefinition {
	if e == nil {
		return nil
	}

	return &workflows.WorkflowDefinition{
		ID:               e.ID,
		LookupKey:        e.LookupKey,
		Name:             e.Name,
		CurrentVersionID: e.CurrentVersionID,
		EnvironmentID:    e.EnvironmentID,
		BaseModel: types.BaseModel{
			TenantID:  e.TenantID,
			Status:    types.Status(e.Status),
			CreatedAt: e.CreatedAt,
			UpdatedAt: e.UpdatedAt,
			CreatedBy: e.CreatedBy,
			UpdatedBy: e.UpdatedBy,
		},
	}
}

// workflowDefinitionFromEntList converts ent Workflows to domain Workflows.
func workflowDefinitionFromEntList(list []*ent.WorkflowDefinition) []*workflows.WorkflowDefinition {
	out := make([]*workflows.WorkflowDefinition, 0, len(list))
	for _, e := range list {
		out = append(out, workflowDefinitionFromEnt(e))
	}
	return out
}
