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
	domainWorkflowDefinition "github.com/flexprice/flexprice/internal/domain/workflowdefinition"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/lib/pq"
)

var openWorkflowRunStatuses = []types.WorkflowRunStatus{types.WorkflowRunStatusQueued, types.WorkflowRunStatusRunning}

type workflowRunRepository struct {
	client    postgres.IClient
	queryOpts WorkflowRunQueryOptions
}

func NewWorkflowRunRepository(client postgres.IClient) domainWorkflowDefinition.RunRepository {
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

func (r *workflowRunRepository) Create(ctx context.Context, run *domainWorkflowDefinition.Run) error {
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
		SetNillableConcurrencyValue(run.ConcurrencyValue).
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

func (r *workflowRunRepository) Get(ctx context.Context, id string) (*domainWorkflowDefinition.Run, error) {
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
	return domainWorkflowDefinition.RunFromEnt(run), nil
}

func (r *workflowRunRepository) GetByIdempotencyKey(ctx context.Context, workflowDefinitionID, key string) (*domainWorkflowDefinition.Run, error) {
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
	return domainWorkflowDefinition.RunFromEnt(run), nil
}

func (r *workflowRunRepository) List(ctx context.Context, filter *types.WorkflowRunFilter) ([]*domainWorkflowDefinition.Run, error) {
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
	return domainWorkflowDefinition.RunFromEntList(runs), nil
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

func (r *workflowRunRepository) ListOpen(ctx context.Context, workflowDefinitionID, concurrencyValue string) ([]*domainWorkflowDefinition.Run, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "workflow_run", "list_open", map[string]interface{}{
		"workflow_definition_id": workflowDefinitionID,
	})
	defer FinishSpan(span)

	runs, err := client.WorkflowRun.Query().
		Where(
			workflowrun.TenantID(types.GetTenantID(ctx)),
			workflowrun.EnvironmentID(types.GetEnvironmentID(ctx)),
			workflowrun.WorkflowDefinitionID(workflowDefinitionID),
			workflowrun.ConcurrencyValue(concurrencyValue),
			workflowrun.RunStatusIn(openWorkflowRunStatuses...),
		).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list open workflow runs").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainWorkflowDefinition.RunFromEntList(runs), nil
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

func (r *workflowRunRepository) RecordStepDecision(ctx context.Context, id, stepID string, d types.WorkflowStepDecision) (bool, error) {
	span := StartRepositorySpan(ctx, "workflow_run", "record_step_decision", map[string]interface{}{
		"workflow_run_id": id,
		"step_id":         stepID,
	})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)
	run, err := client.WorkflowRun.Query().
		Where(r.scope(ctx, id)...).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return false, ierr.WithError(err).
				WithHintf("Workflow run %s was not found.", id).
				Mark(ierr.ErrNotFound)
		}
		return false, ierr.WithError(err).
			WithHint("Failed to get workflow run").
			Mark(ierr.ErrDatabase)
	}

	state := make(types.WorkflowStepStates, len(run.StepState)+1)
	for k, v := range run.StepState {
		state[k] = v
	}
	state[stepID] = d

	moved, err := client.WorkflowRun.Update().
		Where(r.scope(ctx, id)...).
		Where(workflowrun.RunStatusIn(openWorkflowRunStatuses...)).
		SetStepState(state).
		SetUpdatedAt(clock.Now()).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		return false, ierr.WithError(err).
			WithHint("Failed to record workflow step decision").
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
		Where(workflowrun.RunStatusIn(openWorkflowRunStatuses...)).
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
		"code":            failure.Code,
	})
	defer FinishSpan(span)

	moved, err := r.client.Writer(ctx).WorkflowRun.Update().
		Where(r.scope(ctx, id)...).
		Where(workflowrun.RunStatusIn(openWorkflowRunStatuses...)).
		SetRunStatus(types.WorkflowRunStatusFailed).
		SetOutput(output).
		SetNillableFailedStepID(types.ToNillableString(failure.StepID)).
		SetFailureReason(failure.Code).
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

func (r *workflowRunRepository) DeleteQueued(ctx context.Context, id string) (bool, error) {
	span := StartRepositorySpan(ctx, "workflow_run", "delete_queued", map[string]interface{}{
		"workflow_run_id": id,
	})
	defer FinishSpan(span)

	deleted, err := r.client.Writer(ctx).WorkflowRun.Delete().
		Where(r.scope(ctx, id)...).
		Where(workflowrun.RunStatusIn(types.WorkflowRunStatusQueued)).
		Exec(ctx)
	if err != nil {
		SetSpanError(span, err)
		return false, ierr.WithError(err).
			WithHint("Failed to delete queued workflow run").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return deleted > 0, nil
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

	if f.ConcurrencyValue != "" {
		query = query.Where(workflowrun.ConcurrencyValue(f.ConcurrencyValue))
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
