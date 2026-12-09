package ent

import (
	"context"
	"errors"
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/flowrun"
	"github.com/flexprice/flexprice/ent/predicate"
	"github.com/flexprice/flexprice/ent/schema"
	"github.com/flexprice/flexprice/internal/clock"
	domainFlow "github.com/flexprice/flexprice/internal/domain/flow"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/lib/pq"
)

var openFlowRunStatuses = []types.FlowRunStatus{types.FlowRunStatusQueued, types.FlowRunStatusRunning}

type flowRunRepository struct {
	client    postgres.IClient
	queryOpts FlowRunQueryOptions
}

func NewFlowRunRepository(client postgres.IClient) domainFlow.RunRepository {
	return &flowRunRepository{
		client:    client,
		queryOpts: FlowRunQueryOptions{},
	}
}

func (r *flowRunRepository) scope(ctx context.Context, id string) []predicate.FlowRun {
	return []predicate.FlowRun{
		flowrun.ID(id),
		flowrun.TenantID(types.GetTenantID(ctx)),
		flowrun.EnvironmentID(types.GetEnvironmentID(ctx)),
	}
}

func (r *flowRunRepository) Create(ctx context.Context, run *domainFlow.Run) error {
	client := r.client.Writer(ctx)

	span := StartRepositorySpan(ctx, "flow_run", "create", map[string]interface{}{
		"flow_run_id": run.ID,
		"flow_id":     run.FlowID,
	})
	defer FinishSpan(span)

	if run.EnvironmentID == "" {
		run.EnvironmentID = types.GetEnvironmentID(ctx)
	}

	_, err := client.FlowRun.Create().
		SetID(run.ID).
		SetTenantID(run.TenantID).
		SetEnvironmentID(run.EnvironmentID).
		SetStatus(string(run.Status)).
		SetFlowID(run.FlowID).
		SetFlowVersionID(run.FlowVersionID).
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
		if ent.IsConstraintError(err) && errors.As(err, &pqErr) && pqErr.Constraint == schema.FlowRunFlowIDIdempotencyKeyConstraint {
			return ierr.WithError(err).
				WithHint("A run with this idempotency_key already exists.").
				WithReportableDetails(map[string]any{
					"idempotency_key": run.IdempotencyKey,
				}).
				Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).
			WithHint("Failed to create flow run").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return nil
}

func (r *flowRunRepository) Get(ctx context.Context, id string) (*domainFlow.Run, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "flow_run", "get", map[string]interface{}{
		"flow_run_id": id,
	})
	defer FinishSpan(span)

	run, err := client.FlowRun.Query().
		Where(r.scope(ctx, id)...).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHintf("Flow run %s was not found.", id).
				WithReportableDetails(map[string]any{
					"flow_run_id": id,
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to get flow run").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainFlow.RunFromEnt(run), nil
}

func (r *flowRunRepository) GetByIdempotencyKey(ctx context.Context, flowID, key string) (*domainFlow.Run, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "flow_run", "get_by_idempotency_key", map[string]interface{}{
		"flow_id": flowID,
	})
	defer FinishSpan(span)

	run, err := client.FlowRun.Query().
		Where(
			flowrun.FlowID(flowID),
			flowrun.IdempotencyKey(key),
			flowrun.TenantID(types.GetTenantID(ctx)),
			flowrun.EnvironmentID(types.GetEnvironmentID(ctx)),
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
			WithHint("Failed to get flow run").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainFlow.RunFromEnt(run), nil
}

func (r *flowRunRepository) List(ctx context.Context, filter *types.FlowRunFilter) ([]*domainFlow.Run, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "flow_run", "list", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	query := r.queryOpts.applyEntityQueryOptions(ctx, filter, client.FlowRun.Query())
	query = ApplyQueryOptions(ctx, query, filter, r.queryOpts)

	runs, err := query.All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list flow runs").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainFlow.RunFromEntList(runs), nil
}

func (r *flowRunRepository) Count(ctx context.Context, filter *types.FlowRunFilter) (int, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "flow_run", "count", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	query := ApplyBaseFilters(ctx, client.FlowRun.Query(), filter, r.queryOpts)
	query = r.queryOpts.applyEntityQueryOptions(ctx, filter, query)

	count, err := query.Count(ctx)
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).
			WithHint("Failed to count flow runs").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return count, nil
}

func (r *flowRunRepository) ListOpen(ctx context.Context, flowID, concurrencyValue string) ([]*domainFlow.Run, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "flow_run", "list_open", map[string]interface{}{
		"flow_id": flowID,
	})
	defer FinishSpan(span)

	runs, err := client.FlowRun.Query().
		Where(
			flowrun.TenantID(types.GetTenantID(ctx)),
			flowrun.EnvironmentID(types.GetEnvironmentID(ctx)),
			flowrun.FlowID(flowID),
			flowrun.ConcurrencyValue(concurrencyValue),
			flowrun.RunStatusIn(openFlowRunStatuses...),
		).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list open flow runs").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainFlow.RunFromEntList(runs), nil
}

func (r *flowRunRepository) SetTemporalRunID(ctx context.Context, id, runID string) error {
	span := StartRepositorySpan(ctx, "flow_run", "set_temporal_run_id", map[string]interface{}{
		"flow_run_id": id,
	})
	defer FinishSpan(span)

	_, err := r.client.Writer(ctx).FlowRun.Update().
		Where(r.scope(ctx, id)...).
		SetTemporalRunID(runID).
		SetUpdatedAt(clock.Now()).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).
			WithHint("Failed to update flow run").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return nil
}

func (r *flowRunRepository) MarkStarted(ctx context.Context, id, temporalRunID string, at time.Time) (bool, error) {
	span := StartRepositorySpan(ctx, "flow_run", "mark_started", map[string]interface{}{
		"flow_run_id": id,
	})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)
	moved, err := client.FlowRun.Update().
		Where(r.scope(ctx, id)...).
		Where(flowrun.RunStatusIn(types.FlowRunStatusQueued)).
		SetRunStatus(types.FlowRunStatusRunning).
		SetStartedAt(at).
		SetUpdatedAt(clock.Now()).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		return false, ierr.WithError(err).
			WithHint("Failed to mark flow run started").
			Mark(ierr.ErrDatabase)
	}

	_, err = client.FlowRun.Update().
		Where(r.scope(ctx, id)...).
		Where(flowrun.TemporalRunIDIsNil()).
		SetTemporalRunID(temporalRunID).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		return false, ierr.WithError(err).
			WithHint("Failed to mark flow run started").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return moved > 0, nil
}

func (r *flowRunRepository) RecordStepDecision(ctx context.Context, id, stepID string, d types.FlowStepDecision) (bool, error) {
	span := StartRepositorySpan(ctx, "flow_run", "record_step_decision", map[string]interface{}{
		"flow_run_id": id,
		"step_id":     stepID,
	})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)
	run, err := client.FlowRun.Query().
		Where(r.scope(ctx, id)...).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return false, ierr.WithError(err).
				WithHintf("Flow run %s was not found.", id).
				Mark(ierr.ErrNotFound)
		}
		return false, ierr.WithError(err).
			WithHint("Failed to get flow run").
			Mark(ierr.ErrDatabase)
	}

	state := make(types.FlowStepStates, len(run.StepState)+1)
	for k, v := range run.StepState {
		state[k] = v
	}
	state[stepID] = d

	moved, err := client.FlowRun.Update().
		Where(r.scope(ctx, id)...).
		Where(flowrun.RunStatusIn(openFlowRunStatuses...)).
		SetStepState(state).
		SetUpdatedAt(clock.Now()).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		return false, ierr.WithError(err).
			WithHint("Failed to record flow step decision").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return moved > 0, nil
}

func (r *flowRunRepository) MarkCompleted(ctx context.Context, id string, output types.FlowRunOutput, at time.Time) (bool, error) {
	span := StartRepositorySpan(ctx, "flow_run", "mark_completed", map[string]interface{}{
		"flow_run_id": id,
	})
	defer FinishSpan(span)

	moved, err := r.client.Writer(ctx).FlowRun.Update().
		Where(r.scope(ctx, id)...).
		Where(flowrun.RunStatusIn(openFlowRunStatuses...)).
		SetRunStatus(types.FlowRunStatusCompleted).
		SetOutput(output).
		SetCompletedAt(at).
		SetUpdatedAt(clock.Now()).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		return false, ierr.WithError(err).
			WithHint("Failed to mark flow run completed").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return moved > 0, nil
}

func (r *flowRunRepository) MarkFailed(ctx context.Context, id string, output types.FlowRunOutput, failure types.FlowRunError, at time.Time) (bool, error) {
	span := StartRepositorySpan(ctx, "flow_run", "mark_failed", map[string]interface{}{
		"flow_run_id": id,
		"code":        failure.Code,
	})
	defer FinishSpan(span)

	moved, err := r.client.Writer(ctx).FlowRun.Update().
		Where(r.scope(ctx, id)...).
		Where(flowrun.RunStatusIn(openFlowRunStatuses...)).
		SetRunStatus(types.FlowRunStatusFailed).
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
			WithHint("Failed to mark flow run failed").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return moved > 0, nil
}

func (r *flowRunRepository) DeleteQueued(ctx context.Context, id string) (bool, error) {
	span := StartRepositorySpan(ctx, "flow_run", "delete_queued", map[string]interface{}{
		"flow_run_id": id,
	})
	defer FinishSpan(span)

	deleted, err := r.client.Writer(ctx).FlowRun.Delete().
		Where(r.scope(ctx, id)...).
		Where(flowrun.RunStatusIn(types.FlowRunStatusQueued)).
		Exec(ctx)
	if err != nil {
		SetSpanError(span, err)
		return false, ierr.WithError(err).
			WithHint("Failed to delete queued flow run").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return deleted > 0, nil
}

// FlowRunQuery type alias for better readability
type FlowRunQuery = *ent.FlowRunQuery

// FlowRunQueryOptions implements BaseQueryOptions for flow run queries
type FlowRunQueryOptions struct{}

func (o FlowRunQueryOptions) ApplyTenantFilter(ctx context.Context, query FlowRunQuery) FlowRunQuery {
	return query.Where(flowrun.TenantID(types.GetTenantID(ctx)))
}

func (o FlowRunQueryOptions) ApplyEnvironmentFilter(ctx context.Context, query FlowRunQuery) FlowRunQuery {
	environmentID := types.GetEnvironmentID(ctx)
	if environmentID != "" {
		return query.Where(flowrun.EnvironmentID(environmentID))
	}
	return query
}

// ApplyStatusFilter keeps published rows only; the status query parameter filters run_status instead.
func (o FlowRunQueryOptions) ApplyStatusFilter(query FlowRunQuery, _ string) FlowRunQuery {
	return query.Where(flowrun.Status(string(types.StatusPublished)))
}

func (o FlowRunQueryOptions) ApplySortFilter(query FlowRunQuery, field string, order string) FlowRunQuery {
	fieldName := o.GetFieldName(field)
	if fieldName == "" {
		return query
	}
	if order == types.OrderDesc {
		return query.Order(ent.Desc(fieldName))
	}
	return query.Order(ent.Asc(fieldName))
}

func (o FlowRunQueryOptions) ApplyPaginationFilter(query FlowRunQuery, limit int, offset int) FlowRunQuery {
	if limit > 0 {
		query = query.Limit(limit)
	}
	if offset > 0 {
		query = query.Offset(offset)
	}
	return query
}

func (o FlowRunQueryOptions) GetFieldName(field string) string {
	if flowrun.ValidColumn(field) {
		return field
	}
	return ""
}

func (o FlowRunQueryOptions) applyEntityQueryOptions(_ context.Context, f *types.FlowRunFilter, query FlowRunQuery) FlowRunQuery {
	if f == nil {
		return query
	}

	if f.FlowID != "" {
		query = query.Where(flowrun.FlowID(f.FlowID))
	}

	if len(f.RunStatus) > 0 {
		query = query.Where(flowrun.RunStatusIn(f.RunStatus...))
	}

	if f.ConcurrencyValue != "" {
		query = query.Where(flowrun.ConcurrencyValue(f.ConcurrencyValue))
	}

	if f.TimeRangeFilter != nil {
		if f.StartTime != nil {
			query = query.Where(flowrun.CreatedAtGTE(*f.StartTime))
		}
		if f.EndTime != nil {
			query = query.Where(flowrun.CreatedAtLTE(*f.EndTime))
		}
	}

	return query
}
