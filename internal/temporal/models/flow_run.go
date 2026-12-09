package models

import (
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	flowdef "github.com/flexprice/flexprice/internal/flow"
	"github.com/flexprice/flexprice/internal/types"
)

// FlowRunWorkflowInput is the input of the flow run workflow. Steps, input and actions stay out of workflow tracking.
type FlowRunWorkflowInput struct {
	TenantID      string                       `json:"tenant_id"`
	EnvironmentID string                       `json:"environment_id"`
	UserID        string                       `json:"user_id"`
	FlowID        string                       `json:"flow_id"`
	FlowRunID     string                       `json:"flow_run_id"`
	Steps         []flowdef.Step               `json:"steps" tracking:"-"`
	Input         map[string]any               `json:"input" tracking:"-"`
	Actions       map[string]FlowActionOptions `json:"actions" tracking:"-"`
}

func (i *FlowRunWorkflowInput) Validate() error {
	if i.TenantID == "" || i.EnvironmentID == "" || i.FlowRunID == "" {
		return ierr.NewError("tenant, environment and flow run IDs are required").
			WithHint("Tenant, environment and flow run IDs are required").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// FlowActionOptions are an action step's activity name, timeout and retry policy, fixed when the run is triggered.
type FlowActionOptions struct {
	ActivityName string              `json:"activity_name"`
	StartToClose time.Duration       `json:"start_to_close"`
	Retry        flowdef.RetryPolicy `json:"retry"`
}

// FlowActionInput is the input of an action activity.
type FlowActionInput struct {
	TenantID      string         `json:"tenant_id"`
	EnvironmentID string         `json:"environment_id"`
	UserID        string         `json:"user_id"`
	FlowRunID     string         `json:"flow_run_id"`
	StepID        string         `json:"step_id"`
	Inputs        map[string]any `json:"inputs"`
}

// MarkFlowRunStartedInput is the input of the mark started local activity.
type MarkFlowRunStartedInput struct {
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
	UserID        string `json:"user_id"`
	FlowRunID     string `json:"flow_run_id"`
	TemporalRunID string `json:"temporal_run_id"`
}

// MarkFlowRunStartedOutput reports a run that was already final, so the workflow skips its steps.
type MarkFlowRunStartedOutput struct {
	Final bool `json:"final"`
}

// FinishFlowRunInput is the input of the finish activity.
type FinishFlowRunInput struct {
	TenantID      string              `json:"tenant_id"`
	EnvironmentID string              `json:"environment_id"`
	UserID        string              `json:"user_id"`
	FlowRunID     string              `json:"flow_run_id"`
	Output        types.FlowRunOutput `json:"output"`
	Error         *types.FlowRunError `json:"error"`
}
