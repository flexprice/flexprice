package workflow

import (
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/types"
)

// WorkflowRun is one execution of a workflow definition version.
type WorkflowRun struct {
	ID                          string                  `json:"id"`
	WorkflowDefinitionID        string                  `json:"workflow_definition_id"`
	WorkflowDefinitionVersionID string                  `json:"workflow_definition_version_id"`
	IdempotencyKey              string                  `json:"idempotency_key"`
	RequestHash                 string                  `json:"request_hash"`
	Input                       map[string]any          `json:"input"`
	RunStatus                   types.WorkflowRunStatus `json:"run_status"`
	Output                      types.WorkflowRunOutput `json:"output"`
	FailedStepID                *string                 `json:"failed_step_id"`
	FailureMessage              *string                 `json:"failure_message"`
	TemporalWorkflowID          string                  `json:"temporal_workflow_id"`
	TemporalRunID               *string                 `json:"temporal_run_id"`
	StartedAt                   *time.Time              `json:"started_at"`
	CompletedAt                 *time.Time              `json:"completed_at"`
	EnvironmentID               string                  `json:"environment_id"`
	types.BaseModel
}

// Failure returns the run's error, or nil unless it failed.
func (r *WorkflowRun) Failure() *types.WorkflowRunError {
	if r.RunStatus != types.WorkflowRunStatusFailed || r.FailureMessage == nil {
		return nil
	}

	out := &types.WorkflowRunError{Message: *r.FailureMessage}
	if r.FailedStepID != nil {
		out.StepID = *r.FailedStepID
	}
	return out
}

// WorkflowRunFromEnt converts an ent WorkflowRun to a domain WorkflowRun.
func WorkflowRunFromEnt(e *ent.WorkflowRun) *WorkflowRun {
	if e == nil {
		return nil
	}

	return &WorkflowRun{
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

// WorkflowRunFromEntList converts ent WorkflowRuns to domain WorkflowRuns.
func WorkflowRunFromEntList(list []*ent.WorkflowRun) []*WorkflowRun {
	out := make([]*WorkflowRun, 0, len(list))
	for _, e := range list {
		out = append(out, WorkflowRunFromEnt(e))
	}
	return out
}
