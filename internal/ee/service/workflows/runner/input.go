package runner

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/ee/service/workflows/actions"
	"github.com/flexprice/flexprice/internal/ee/service/workflows/engine"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// WorkflowRunWorkflowInput is the input of the workflow run workflow. Steps, input and actions stay out of workflow tracking.
type WorkflowRunWorkflowInput struct {
	TenantID             string                           `json:"tenant_id"`
	EnvironmentID        string                           `json:"environment_id"`
	UserID               string                           `json:"user_id"`
	WorkflowDefinitionID string                           `json:"workflow_definition_id"`
	WorkflowRunID        string                           `json:"workflow_run_id"`
	Steps                []engine.Step                    `json:"steps" tracking:"-"`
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
	ActivityName string              `json:"activity_name"`
	StartToClose time.Duration       `json:"start_to_close"`
	Retry        actions.RetryPolicy `json:"retry"`
}

type WorkflowActionInput struct {
	TenantID      string         `json:"tenant_id"`
	EnvironmentID string         `json:"environment_id"`
	UserID        string         `json:"user_id"`
	WorkflowRunID string         `json:"workflow_run_id"`
	StepID        string         `json:"step_id"`
	Inputs        map[string]any `json:"inputs"`
}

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

type FinishWorkflowRunInput struct {
	TenantID      string                  `json:"tenant_id"`
	EnvironmentID string                  `json:"environment_id"`
	UserID        string                  `json:"user_id"`
	WorkflowRunID string                  `json:"workflow_run_id"`
	Output        types.WorkflowRunOutput `json:"output"`
	Error         *types.WorkflowRunError `json:"error"`
}

// ScopeContext puts the run's tenant, environment and user on ctx and reads from the writer.
func ScopeContext(ctx context.Context, tenantID, environmentID, userID string) context.Context {
	ctx = types.SetTenantID(ctx, tenantID)
	ctx = types.SetEnvironmentID(ctx, environmentID)
	ctx = types.SetUserID(ctx, userID)
	return types.WithForceWriter(ctx)
}

// DecodeInputs decodes the step's resolved inputs into its action's input struct.
func (in WorkflowActionInput) DecodeInputs(out any) error {
	raw, err := json.Marshal(in.Inputs)
	if err == nil {
		err = json.Unmarshal(raw, out)
	}
	if err != nil {
		return &actions.StepError{Message: "The inputs of step " + in.StepID + " don't match the action: " + strings.TrimPrefix(err.Error(), "json: ") + "."}
	}
	return nil
}
