package flow

import (
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/types"
)

// Run is one execution of a flow version.
type Run struct {
	ID                 string               `json:"id"`
	FlowID             string               `json:"flow_id"`
	FlowVersionID      string               `json:"flow_version_id"`
	IdempotencyKey     string               `json:"idempotency_key"`
	RequestHash        string               `json:"request_hash"`
	Input              map[string]any       `json:"input"`
	ConcurrencyValue   *string              `json:"concurrency_value"`
	RunStatus          types.FlowRunStatus  `json:"run_status"`
	Output             types.FlowRunOutput  `json:"output"`
	StepState          types.FlowStepStates `json:"step_state"`
	FailedStepID       *string              `json:"failed_step_id"`
	FailureReason      *string              `json:"failure_reason"`
	FailureMessage     *string              `json:"failure_message"`
	TemporalWorkflowID string               `json:"temporal_workflow_id"`
	TemporalRunID      *string              `json:"temporal_run_id"`
	StartedAt          *time.Time           `json:"started_at"`
	CompletedAt        *time.Time           `json:"completed_at"`
	EnvironmentID      string               `json:"environment_id"`
	types.BaseModel
}

// Failure returns the run's error, or nil unless it failed.
func (r *Run) Failure() *types.FlowRunError {
	if r.RunStatus != types.FlowRunStatusFailed || r.FailureReason == nil {
		return nil
	}

	out := &types.FlowRunError{Code: *r.FailureReason}
	if r.FailedStepID != nil {
		out.StepID = *r.FailedStepID
	}
	if r.FailureMessage != nil {
		out.Message = *r.FailureMessage
	}
	return out
}

// RunFromEnt converts an ent FlowRun to a domain Run.
func RunFromEnt(e *ent.FlowRun) *Run {
	if e == nil {
		return nil
	}

	return &Run{
		ID:                 e.ID,
		FlowID:             e.FlowID,
		FlowVersionID:      e.FlowVersionID,
		IdempotencyKey:     e.IdempotencyKey,
		RequestHash:        e.RequestHash,
		Input:              e.Input,
		ConcurrencyValue:   e.ConcurrencyValue,
		RunStatus:          e.RunStatus,
		Output:             e.Output,
		StepState:          e.StepState,
		FailedStepID:       e.FailedStepID,
		FailureReason:      e.FailureReason,
		FailureMessage:     e.FailureMessage,
		TemporalWorkflowID: e.TemporalWorkflowID,
		TemporalRunID:      e.TemporalRunID,
		StartedAt:          e.StartedAt,
		CompletedAt:        e.CompletedAt,
		EnvironmentID:      e.EnvironmentID,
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

// RunFromEntList converts ent FlowRuns to domain Runs.
func RunFromEntList(list []*ent.FlowRun) []*Run {
	out := make([]*Run, 0, len(list))
	for _, e := range list {
		out = append(out, RunFromEnt(e))
	}
	return out
}
