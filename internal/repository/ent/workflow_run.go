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
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/workflows"
	"github.com/lib/pq"
)

type workflowRunRepository struct {
	client    postgres.IClient
	queryOpts WorkflowRunQueryOptions
}

func NewWorkflowRunRepository(client postgres.IClient) workflows.RunRepository {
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

func (r *workflowRunRepository) Create(ctx context.Context, run *workflows.Run) error {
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
		SetRequestHash(run.RequestHash).
		SetInput(run.Input).
		SetRunStatus(run.RunStatus).
		SetTemporalWorkflowID(run.TemporalWorkflowID).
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

func (r *workflowRunRepository) Get(ctx context.Context, id string) (*workflows.Run, error) {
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
	return workflowRunFromEnt(run), nil
}

func (r *workflowRunRepository) GetByIdempotencyKey(ctx context.Context, workflowDefinitionID, key string) (*workflows.Run, error) {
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
	return workflowRunFromEnt(run), nil
}

func (r *workflowRunRepository) List(ctx context.Context, filter *types.WorkflowRunFilter) ([]*workflows.Run, error) {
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
	return workflowRunFromEntList(runs), nil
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
	environmentID := types.GetEnvironmentID(ctx)
	if environmentID != "" {
		return query.Where(workflowrun.EnvironmentID(environmentID))
	}
	return query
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

// workflowRunFromEnt converts an ent WorkflowRun to a domain Run.
func workflowRunFromEnt(e *ent.WorkflowRun) *workflows.Run {
	if e == nil {
		return nil
	}

	return &workflows.Run{
		ID:                          e.ID,
		WorkflowDefinitionID:        e.WorkflowDefinitionID,
		WorkflowDefinitionVersionID: e.WorkflowDefinitionVersionID,
		IdempotencyKey:              e.IdempotencyKey,
		RequestHash:                 e.RequestHash,
		Input:                       e.Input,
		RunStatus:                   e.RunStatus,
		Output:                      e.Output,
		FailedStepID:                e.FailedStepID,
		FailureMessage:              e.FailureMessage,
		TemporalWorkflowID:          e.TemporalWorkflowID,
		TemporalRunID:               e.TemporalRunID,
		StartedAt:                   e.StartedAt,
		CompletedAt:                 e.CompletedAt,
		EnvironmentID:               e.EnvironmentID,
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

// workflowRunFromEntList converts ent WorkflowRuns to domain Runs.
func workflowRunFromEntList(list []*ent.WorkflowRun) []*workflows.Run {
	out := make([]*workflows.Run, 0, len(list))
	for _, e := range list {
		out = append(out, workflowRunFromEnt(e))
	}
	return out
}
