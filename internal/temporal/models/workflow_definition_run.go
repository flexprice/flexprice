package models

import (
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	workflowdef "github.com/flexprice/flexprice/internal/workflowdef"
)

// WorkflowRunWorkflowInput is the input of the workflow run workflow. Steps, input and actions stay out of workflow tracking.
type WorkflowRunWorkflowInput struct {
	TenantID             string                           `json:"tenant_id"`
	EnvironmentID        string                           `json:"environment_id"`
	UserID               string                           `json:"user_id"`
	WorkflowDefinitionID string                           `json:"workflow_definition_id"`
	WorkflowRunID        string                           `json:"workflow_run_id"`
	Steps                []workflowdef.Step               `json:"steps" tracking:"-"`
	Input                map[string]any                   `json:"input" tracking:"-"`
	Actions              map[string]WorkflowActionOptions `json:"actions" tracking:"-"`
}

func (i *WorkflowRunWorkflowInput) Validate() error {
	if i.TenantID == "" || i.EnvironmentID == "" || i.WorkflowRunID == "" {
		return ierr.NewError("tenant, environment and workflow run IDs are required").
			WithHint("Tenant, environment and workflow run IDs are required").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// WorkflowActionOptions are an action step's activity name, timeout and retry policy, fixed when the run is triggered.
type WorkflowActionOptions struct {
	ActivityName string                  `json:"activity_name"`
	StartToClose time.Duration           `json:"start_to_close"`
	Retry        workflowdef.RetryPolicy `json:"retry"`
}

// WorkflowActionInput is the input of an action activity.
type WorkflowActionInput struct {
	TenantID      string         `json:"tenant_id"`
	EnvironmentID string         `json:"environment_id"`
	UserID        string         `json:"user_id"`
	WorkflowRunID string         `json:"workflow_run_id"`
	StepID        string         `json:"step_id"`
	Inputs        map[string]any `json:"inputs"`
}

// MarkWorkflowRunStartedInput is the input of the mark started local activity.
type MarkWorkflowRunStartedInput struct {
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
	UserID        string `json:"user_id"`
	WorkflowRunID string `json:"workflow_run_id"`
	TemporalRunID string `json:"temporal_run_id"`
}

// MarkWorkflowRunStartedOutput reports a run that was already final, so the workflow skips its steps.
type MarkWorkflowRunStartedOutput struct {
	Final bool `json:"final"`
}

// FinishWorkflowRunInput is the input of the finish activity.
type FinishWorkflowRunInput struct {
	TenantID      string                  `json:"tenant_id"`
	EnvironmentID string                  `json:"environment_id"`
	UserID        string                  `json:"user_id"`
	WorkflowRunID string                  `json:"workflow_run_id"`
	Output        types.WorkflowRunOutput `json:"output"`
	Error         *types.WorkflowRunError `json:"error"`
}
