package testutil

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/workflow"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// InMemoryWorkflowRunStore implements workflow.RunRepository.
type InMemoryWorkflowRunStore struct {
	*InMemoryStore[*workflow.WorkflowRun]
}

func NewInMemoryWorkflowRunStore() *InMemoryWorkflowRunStore {
	return &InMemoryWorkflowRunStore{
		InMemoryStore: NewInMemoryStore[*workflow.WorkflowRun](),
	}
}

func copyStringPointer(value *string) *string {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func copyWorkflowRunOutput(output types.WorkflowRunOutput) types.WorkflowRunOutput {
	if output == nil {
		return nil
	}
	out := make(types.WorkflowRunOutput, len(output))
	for stepID, result := range output {
		copied := result
		copied.Output = deepCopyJSONMap(result.Output)
		if result.Error != nil {
			runError := *result.Error
			copied.Error = &runError
		}
		out[stepID] = copied
	}
	return out
}

func copyWorkflowRun(run *workflow.WorkflowRun) *workflow.WorkflowRun {
	if run == nil {
		return nil
	}
	copied := *run
	copied.Input = deepCopyJSONMap(run.Input)
	copied.Output = copyWorkflowRunOutput(run.Output)
	copied.FailedStepID = copyStringPointer(run.FailedStepID)
	copied.FailureMessage = copyStringPointer(run.FailureMessage)
	copied.TemporalRunID = copyStringPointer(run.TemporalRunID)
	copied.StartedAt = copyTimestamp(run.StartedAt)
	copied.CompletedAt = copyTimestamp(run.CompletedAt)
	return &copied
}

func workflowRunScopeMatches(ctx context.Context, run *workflow.WorkflowRun) bool {
	return run.TenantID == types.GetTenantID(ctx) && run.EnvironmentID == types.GetEnvironmentID(ctx)
}

func (s *InMemoryWorkflowRunStore) Create(ctx context.Context, run *workflow.WorkflowRun) error {
	if run == nil {
		return ierr.NewError("workflow run cannot be nil").
			WithHint("Workflow run cannot be nil").
			Mark(ierr.ErrValidation)
	}
	if run.EnvironmentID == "" {
		run.EnvironmentID = types.GetEnvironmentID(ctx)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.items[run.ID]; exists {
		return ierr.NewError("workflow run already exists").
			WithHintf("Workflow run %s already exists.", run.ID).
			WithReportableDetails(map[string]any{"workflow_run_id": run.ID}).
			Mark(ierr.ErrAlreadyExists)
	}
	for _, existing := range s.items {
		if existing.TenantID == run.TenantID && existing.EnvironmentID == run.EnvironmentID &&
			existing.WorkflowDefinitionID == run.WorkflowDefinitionID && existing.IdempotencyKey == run.IdempotencyKey {
			return ierr.NewError("workflow run idempotency key already exists").
				WithHint("A run with this idempotency_key already exists.").
				WithReportableDetails(map[string]any{"idempotency_key": run.IdempotencyKey}).
				Mark(ierr.ErrAlreadyExists)
		}
	}

	s.items[run.ID] = copyWorkflowRun(run)
	return nil
}

func (s *InMemoryWorkflowRunStore) Get(ctx context.Context, id string) (*workflow.WorkflowRun, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	run, exists := s.items[id]
	if !exists || !workflowRunScopeMatches(ctx, run) {
		return nil, ierr.NewError("workflow run not found").
			WithHintf("Workflow run %s was not found.", id).
			WithReportableDetails(map[string]any{"workflow_run_id": id}).
			Mark(ierr.ErrNotFound)
	}
	return copyWorkflowRun(run), nil
}

func (s *InMemoryWorkflowRunStore) GetByIdempotencyKey(ctx context.Context, workflowDefinitionID, key string) (*workflow.WorkflowRun, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, run := range s.items {
		if workflowRunScopeMatches(ctx, run) && run.WorkflowDefinitionID == workflowDefinitionID && run.IdempotencyKey == key {
			return copyWorkflowRun(run), nil
		}
	}
	return nil, ierr.NewError("workflow run not found").
		WithHint("No run uses this idempotency_key.").
		Mark(ierr.ErrNotFound)
}

func workflowRunFilterFn(ctx context.Context, run *workflow.WorkflowRun, filter interface{}) bool {
	if !workflowRunScopeMatches(ctx, run) || run.Status != types.StatusPublished {
		return false
	}

	filtered, ok := filter.(*types.WorkflowRunFilter)
	if !ok || filtered == nil {
		return true
	}
	if filtered.WorkflowDefinitionID != "" && run.WorkflowDefinitionID != filtered.WorkflowDefinitionID {
		return false
	}
	if len(filtered.RunStatus) > 0 {
		matched := false
		for _, status := range filtered.RunStatus {
			if run.RunStatus == status {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(filtered.WorkflowDefinitionIDs) > 0 && !lo.Contains(filtered.WorkflowDefinitionIDs, run.WorkflowDefinitionID) {
		return false
	}
	if lo.Contains(filtered.ExcludeWorkflowDefinitionIDs, run.WorkflowDefinitionID) {
		return false
	}
	if filtered.CompletedAfter != nil && (run.CompletedAt == nil || run.CompletedAt.Before(*filtered.CompletedAfter)) {
		return false
	}
	if filtered.TimeRangeFilter != nil {
		if filtered.StartTime != nil && run.CreatedAt.Before(*filtered.StartTime) {
			return false
		}
		if filtered.EndTime != nil && run.CreatedAt.After(*filtered.EndTime) {
			return false
		}
	}
	return true
}

func workflowRunSortFn(i, j *workflow.WorkflowRun) bool {
	if i.CreatedAt.Equal(j.CreatedAt) {
		return i.ID < j.ID
	}
	return i.CreatedAt.After(j.CreatedAt)
}

func (s *InMemoryWorkflowRunStore) List(ctx context.Context, filter *types.WorkflowRunFilter) ([]*workflow.WorkflowRun, error) {
	runs, err := s.InMemoryStore.List(ctx, filter, workflowRunFilterFn, workflowRunSortFn)
	if err != nil {
		return nil, err
	}

	out := make([]*workflow.WorkflowRun, len(runs))
	for i, run := range runs {
		out[i] = copyWorkflowRun(run)
	}
	return out, nil
}

func (s *InMemoryWorkflowRunStore) Count(ctx context.Context, filter *types.WorkflowRunFilter) (int, error) {
	return s.InMemoryStore.Count(ctx, filter, workflowRunFilterFn)
}

func (s *InMemoryWorkflowRunStore) CountByDefinition(ctx context.Context, filter *types.WorkflowRunFilter) (map[string]int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	counts := map[string]int{}
	for _, run := range s.items {
		if workflowRunFilterFn(ctx, run, filter) {
			counts[run.WorkflowDefinitionID]++
		}
	}
	return counts, nil
}

func (s *InMemoryWorkflowRunStore) SetTemporalRunID(ctx context.Context, id, runID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	run, exists := s.items[id]
	if !exists || !workflowRunScopeMatches(ctx, run) {
		return nil
	}

	updated := copyWorkflowRun(run)
	updated.TemporalRunID = &runID
	updated.UpdatedAt = clock.Now()
	s.items[id] = updated
	return nil
}

func (s *InMemoryWorkflowRunStore) MarkStarted(ctx context.Context, id, temporalRunID string, at time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	run, exists := s.items[id]
	if !exists || !workflowRunScopeMatches(ctx, run) {
		return false, nil
	}

	updated := copyWorkflowRun(run)
	moved := run.RunStatus == types.WorkflowRunStatusQueued
	if moved {
		updated.RunStatus = types.WorkflowRunStatusRunning
		updated.StartedAt = copyTimestamp(&at)
		updated.UpdatedAt = clock.Now()
	}
	if updated.TemporalRunID == nil {
		updated.TemporalRunID = copyStringPointer(&temporalRunID)
	}
	s.items[id] = updated
	return moved, nil
}

func (s *InMemoryWorkflowRunStore) UpdateOutput(ctx context.Context, id string, output types.WorkflowRunOutput) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	run, exists := s.items[id]
	if !exists || !workflowRunScopeMatches(ctx, run) || run.RunStatus != types.WorkflowRunStatusRunning {
		return false, nil
	}

	updated := copyWorkflowRun(run)
	updated.Output = copyWorkflowRunOutput(output)
	updated.UpdatedAt = clock.Now()
	s.items[id] = updated
	return true, nil
}

func (s *InMemoryWorkflowRunStore) MarkCompleted(ctx context.Context, id string, output types.WorkflowRunOutput, at time.Time) (bool, error) {
	return s.markFinal(ctx, id, output, nil, types.WorkflowRunStatusCompleted, at)
}

func (s *InMemoryWorkflowRunStore) MarkFailed(ctx context.Context, id string, output types.WorkflowRunOutput, failure types.WorkflowRunError, at time.Time) (bool, error) {
	return s.markFinal(ctx, id, output, &failure, types.WorkflowRunStatusFailed, at)
}

func (s *InMemoryWorkflowRunStore) markFinal(ctx context.Context, id string, output types.WorkflowRunOutput, failure *types.WorkflowRunError, status types.WorkflowRunStatus, at time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	run, exists := s.items[id]
	if !exists || !workflowRunScopeMatches(ctx, run) {
		return false, nil
	}
	if run.RunStatus != types.WorkflowRunStatusQueued && run.RunStatus != types.WorkflowRunStatusRunning {
		return false, nil
	}

	updated := copyWorkflowRun(run)
	updated.RunStatus = status
	updated.Output = copyWorkflowRunOutput(output)
	updated.CompletedAt = copyTimestamp(&at)
	updated.UpdatedAt = clock.Now()
	if failure != nil {
		updated.FailureMessage = copyStringPointer(&failure.Message)
		if failure.StepID == "" {
			updated.FailedStepID = nil
		} else {
			updated.FailedStepID = copyStringPointer(&failure.StepID)
		}
	}
	s.items[id] = updated
	return true, nil
}
