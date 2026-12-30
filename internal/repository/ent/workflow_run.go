package ent

import (
	"context"
	"errors"
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/predicate"
	"github.com/flexprice/flexprice/ent/schema"
	"github.com/flexprice/flexprice/ent/workflowrun"
	"github.com/flexprice/flexprice/internal/clock"
	domainWorkflow "github.com/flexprice/flexprice/internal/domain/workflow"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/lib/pq"
)

type workflowRunRepository struct {
	client    postgres.IClient
	queryOpts WorkflowRunQueryOptions
}

func NewWorkflowRunRepository(client postgres.IClient) domainWorkflow.RunRepository {
	return &workflowRunRepository{
		client:    client,
		queryOpts: WorkflowRunQueryOptions{},
	}
}

func (r *workflowRunRepository) scope(ctx context.Context, id string) []predicate.WorkflowRun {
	return []predicate.WorkflowRun{
		workflowrun.ID(id),
		workflowrun.TenantID(types.GetTenantID(ctx)),
		workflowrun.EnvironmentID(types.GetEnvironmentID(ctx)),
	}
}

func (r *workflowRunRepository) Create(ctx context.Context, run *domainWorkflow.WorkflowRun) error {
	client := r.client.Writer(ctx)

	span := StartRepositorySpan(ctx, "workflow_run", "create", map[string]interface{}{
		"workflow_run_id":        run.ID,
		"workflow_definition_id": run.WorkflowDefinitionID,
	})
	defer FinishSpan(span)

	if run.EnvironmentID == "" {
		run.EnvironmentID = types.GetEnvironmentID(ctx)
	}

	_, err := client.WorkflowRun.Create().
		SetID(run.ID).
		SetTenantID(run.TenantID).
		SetEnvironmentID(run.EnvironmentID).
		SetStatus(string(run.Status)).
		SetWorkflowDefinitionID(run.WorkflowDefinitionID).
		SetWorkflowDefinitionVersionID(run.WorkflowDefinitionVersionID).
		SetIdempotencyKey(run.IdempotencyKey).
		SetInput(run.Input).
		SetRunStatus(run.RunStatus).
		SetTemporalWorkflowID(run.TemporalWorkflowID).
		SetNillableStartedAt(run.StartedAt).
		SetCreatedAt(run.CreatedAt).
		SetUpdatedAt(run.UpdatedAt).
		SetCreatedBy(run.CreatedBy).
		SetUpdatedBy(run.UpdatedBy).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		var pqErr *pq.Error
		if ent.IsConstraintError(err) && errors.As(err, &pqErr) && pqErr.Constraint == schema.WorkflowRunWorkflowDefinitionIDIdempotencyKeyConstraint {
			return ierr.WithError(err).
				WithHint("A run with this idempotency_key already exists.").
				WithReportableDetails(map[string]any{
					"idempotency_key": run.IdempotencyKey,
				}).
				Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).
			WithHint("Failed to create workflow run").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return nil
}

func (r *workflowRunRepository) Get(ctx context.Context, id string) (*domainWorkflow.WorkflowRun, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "workflow_run", "get", map[string]interface{}{
		"workflow_run_id": id,
	})
	defer FinishSpan(span)

	run, err := client.WorkflowRun.Query().
		Where(r.scope(ctx, id)...).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHintf("Workflow run %s was not found.", id).
				WithReportableDetails(map[string]any{
					"workflow_run_id": id,
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to get workflow run").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainWorkflow.WorkflowRunFromEnt(run), nil
}

func (r *workflowRunRepository) GetByIdempotencyKey(ctx context.Context, workflowDefinitionID, key string) (*domainWorkflow.WorkflowRun, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "workflow_run", "get_by_idempotency_key", map[string]interface{}{
		"workflow_definition_id": workflowDefinitionID,
	})
	defer FinishSpan(span)

	run, err := client.WorkflowRun.Query().
		Where(
			workflowrun.WorkflowDefinitionID(workflowDefinitionID),
			workflowrun.IdempotencyKey(key),
			workflowrun.TenantID(types.GetTenantID(ctx)),
			workflowrun.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHint("No run uses this idempotency_key.").
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to get workflow run").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainWorkflow.WorkflowRunFromEnt(run), nil
}

func (r *workflowRunRepository) List(ctx context.Context, filter *types.WorkflowRunFilter) ([]*domainWorkflow.WorkflowRun, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "workflow_run", "list", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	query := r.queryOpts.applyEntityQueryOptions(ctx, filter, client.WorkflowRun.Query())
	query = ApplyQueryOptions(ctx, query, filter, r.queryOpts)

	runs, err := query.All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list workflow runs").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainWorkflow.WorkflowRunFromEntList(runs), nil
}

func (r *workflowRunRepository) Count(ctx context.Context, filter *types.WorkflowRunFilter) (int, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "workflow_run", "count", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	query := ApplyBaseFilters(ctx, client.WorkflowRun.Query(), filter, r.queryOpts)
	query = r.queryOpts.applyEntityQueryOptions(ctx, filter, query)

	count, err := query.Count(ctx)
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).
			WithHint("Failed to count workflow runs").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return count, nil
}

func (r *workflowRunRepository) CountByDefinition(ctx context.Context, filter *types.WorkflowRunFilter) (map[string]int, error) {
	span := StartRepositorySpan(ctx, "workflow_run", "count_by_definition", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	query := ApplyBaseFilters(ctx, r.client.Reader(ctx).WorkflowRun.Query(), filter, r.queryOpts)
	query = r.queryOpts.applyEntityQueryOptions(ctx, filter, query)

	var rows []struct {
		WorkflowDefinitionID string `json:"workflow_definition_id"`
		Count                int    `json:"count"`
	}
	if err := query.GroupBy(workflowrun.FieldWorkflowDefinitionID).Aggregate(ent.Count()).Scan(ctx, &rows); err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to count workflow runs").
			Mark(ierr.ErrDatabase)
	}

	counts := make(map[string]int, len(rows))
	for _, row := range rows {
		counts[row.WorkflowDefinitionID] = row.Count
	}
	SetSpanSuccess(span)
	return counts, nil
}

func (r *workflowRunRepository) SetTemporalRunID(ctx context.Context, id, runID string) error {
	span := StartRepositorySpan(ctx, "workflow_run", "set_temporal_run_id", map[string]interface{}{
		"workflow_run_id": id,
	})
	defer FinishSpan(span)

	_, err := r.client.Writer(ctx).WorkflowRun.Update().
		Where(r.scope(ctx, id)...).
		SetTemporalRunID(runID).
		SetUpdatedAt(clock.Now()).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).
			WithHint("Failed to update workflow run").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return nil
}

func (r *workflowRunRepository) MarkStarted(ctx context.Context, id, temporalRunID string, at time.Time) (bool, error) {
	span := StartRepositorySpan(ctx, "workflow_run", "mark_started", map[string]interface{}{
		"workflow_run_id": id,
	})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)
	moved, err := client.WorkflowRun.Update().
		Where(r.scope(ctx, id)...).
		Where(workflowrun.RunStatusIn(types.WorkflowRunStatusQueued)).
		SetRunStatus(types.WorkflowRunStatusRunning).
		SetStartedAt(at).
		SetUpdatedAt(clock.Now()).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		return false, ierr.WithError(err).
			WithHint("Failed to mark workflow run started").
			Mark(ierr.ErrDatabase)
	}

	_, err = client.WorkflowRun.Update().
		Where(r.scope(ctx, id)...).
		Where(workflowrun.TemporalRunIDIsNil()).
		SetTemporalRunID(temporalRunID).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		return false, ierr.WithError(err).
			WithHint("Failed to mark workflow run started").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return moved > 0, nil
}

func (r *workflowRunRepository) UpdateOutput(ctx context.Context, id string, output types.WorkflowRunOutput) (bool, error) {
	span := StartRepositorySpan(ctx, "workflow_run", "update_output", map[string]interface{}{
		"workflow_run_id": id,
	})
	defer FinishSpan(span)

	moved, err := r.client.Writer(ctx).WorkflowRun.Update().
		Where(r.scope(ctx, id)...).
		Where(workflowrun.RunStatus(types.WorkflowRunStatusRunning)).
		SetOutput(output).
		SetUpdatedAt(clock.Now()).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		return false, ierr.WithError(err).
			WithHint("Failed to update workflow run output").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return moved > 0, nil
}

func (r *workflowRunRepository) MarkCompleted(ctx context.Context, id string, output types.WorkflowRunOutput, at time.Time) (bool, error) {
	span := StartRepositorySpan(ctx, "workflow_run", "mark_completed", map[string]interface{}{
		"workflow_run_id": id,
	})
	defer FinishSpan(span)

	moved, err := r.client.Writer(ctx).WorkflowRun.Update().
		Where(r.scope(ctx, id)...).
		Where(workflowrun.RunStatusIn(types.WorkflowRunOpenStatuses...)).
		SetRunStatus(types.WorkflowRunStatusCompleted).
		SetOutput(output).
		SetCompletedAt(at).
		SetUpdatedAt(clock.Now()).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		return false, ierr.WithError(err).
			WithHint("Failed to mark workflow run completed").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return moved > 0, nil
}

func (r *workflowRunRepository) MarkFailed(ctx context.Context, id string, output types.WorkflowRunOutput, failure types.WorkflowRunError, at time.Time) (bool, error) {
	span := StartRepositorySpan(ctx, "workflow_run", "mark_failed", map[string]interface{}{
		"workflow_run_id": id,
	})
	defer FinishSpan(span)

	moved, err := r.client.Writer(ctx).WorkflowRun.Update().
		Where(r.scope(ctx, id)...).
		Where(workflowrun.RunStatusIn(types.WorkflowRunOpenStatuses...)).
		SetRunStatus(types.WorkflowRunStatusFailed).
		SetOutput(output).
		SetNillableFailedStepID(types.ToNillableString(failure.StepID)).
		SetFailureMessage(failure.Message).
		SetCompletedAt(at).
		SetUpdatedAt(clock.Now()).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		return false, ierr.WithError(err).
			WithHint("Failed to mark workflow run failed").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return moved > 0, nil
}

// WorkflowRunQuery type alias for better readability
type WorkflowRunQuery = *ent.WorkflowRunQuery

// WorkflowRunQueryOptions implements BaseQueryOptions for workflow run queries
type WorkflowRunQueryOptions struct{}

func (o WorkflowRunQueryOptions) ApplyTenantFilter(ctx context.Context, query WorkflowRunQuery) WorkflowRunQuery {
	return query.Where(workflowrun.TenantID(types.GetTenantID(ctx)))
}

func (o WorkflowRunQueryOptions) ApplyEnvironmentFilter(ctx context.Context, query WorkflowRunQuery) WorkflowRunQuery {
	return query.Where(workflowrun.EnvironmentID(types.GetEnvironmentID(ctx)))
}

// ApplyStatusFilter keeps published rows only; the status query parameter filters run_status instead.
func (o WorkflowRunQueryOptions) ApplyStatusFilter(query WorkflowRunQuery, _ string) WorkflowRunQuery {
	return query.Where(workflowrun.Status(string(types.StatusPublished)))
}

func (o WorkflowRunQueryOptions) ApplySortFilter(query WorkflowRunQuery, field string, order string) WorkflowRunQuery {
	fieldName := o.GetFieldName(field)
	if fieldName == "" {
		return query
	}
	if order == types.OrderDesc {
		return query.Order(ent.Desc(fieldName))
	}
	return query.Order(ent.Asc(fieldName))
}

func (o WorkflowRunQueryOptions) ApplyPaginationFilter(query WorkflowRunQuery, limit int, offset int) WorkflowRunQuery {
	if limit > 0 {
		query = query.Limit(limit)
	}
	if offset > 0 {
		query = query.Offset(offset)
	}
	return query
}

func (o WorkflowRunQueryOptions) GetFieldName(field string) string {
	if workflowrun.ValidColumn(field) {
		return field
	}
	return ""
}

func (o WorkflowRunQueryOptions) applyEntityQueryOptions(_ context.Context, f *types.WorkflowRunFilter, query WorkflowRunQuery) WorkflowRunQuery {
	if f == nil {
		return query
	}

	if f.WorkflowDefinitionID != "" {
		query = query.Where(workflowrun.WorkflowDefinitionID(f.WorkflowDefinitionID))
	}

	if len(f.RunStatus) > 0 {
		query = query.Where(workflowrun.RunStatusIn(f.RunStatus...))
	}

	if len(f.WorkflowDefinitionIDs) > 0 {
		query = query.Where(workflowrun.WorkflowDefinitionIDIn(f.WorkflowDefinitionIDs...))
	}

	if len(f.ExcludeWorkflowDefinitionIDs) > 0 {
		query = query.Where(workflowrun.WorkflowDefinitionIDNotIn(f.ExcludeWorkflowDefinitionIDs...))
	}

	if f.CompletedAfter != nil {
		query = query.Where(workflowrun.CompletedAtGTE(*f.CompletedAfter))
	}

	if f.TimeRangeFilter != nil {
		if f.StartTime != nil {
			query = query.Where(workflowrun.CreatedAtGTE(*f.StartTime))
		}
		if f.EndTime != nil {
			query = query.Where(workflowrun.CreatedAtLTE(*f.EndTime))
		}
	}

	return query
}
