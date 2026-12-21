package activities

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/ee/service/workflows/actions"
	"github.com/flexprice/flexprice/internal/ee/service/workflows/runner"
)

// WorkflowRunActivities records workflow starts and results.
type WorkflowRunActivities struct {
	runService service.WorkflowRunService
}

func NewWorkflowRunActivities(runService service.WorkflowRunService) *WorkflowRunActivities {
	return &WorkflowRunActivities{runService: runService}
}

func scopedCtx(ctx context.Context, tenantID, environmentID, userID string) context.Context {
	ctx = types.SetTenantID(ctx, tenantID)
	ctx = types.SetEnvironmentID(ctx, environmentID)
	ctx = types.SetUserID(ctx, userID)
	return types.WithForceWriter(ctx)
}

func (a *WorkflowRunActivities) MarkWorkflowRunStartedActivity(ctx context.Context, in runner.MarkWorkflowRunStartedInput) (*runner.MarkWorkflowRunStartedOutput, error) {
	ctx = scopedCtx(ctx, in.TenantID, in.EnvironmentID, in.UserID)
	final, err := a.runService.MarkStarted(ctx, in.WorkflowRunID, in.TemporalRunID)
	if err != nil {
		return nil, err
	}
	return &runner.MarkWorkflowRunStartedOutput{Final: final}, nil
}

func (a *WorkflowRunActivities) FinishWorkflowRunActivity(ctx context.Context, in runner.FinishWorkflowRunInput) error {
	ctx = scopedCtx(ctx, in.TenantID, in.EnvironmentID, in.UserID)
	return a.runService.FinishRun(ctx, in.WorkflowRunID, in.Output, in.Error)
}

// decodeInputs decodes a step's resolved inputs into its action's input struct.
func decodeInputs(in runner.WorkflowActionInput, out any) error {
	raw, err := json.Marshal(in.Inputs)
	if err == nil {
		err = json.Unmarshal(raw, out)
	}
	if err != nil {
		return &actions.StepError{Message: "The inputs of step " + in.StepID + " don't match the action: " + strings.TrimPrefix(err.Error(), "json: ") + "."}
	}
	return nil
}
