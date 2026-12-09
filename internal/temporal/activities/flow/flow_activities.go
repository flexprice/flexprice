package flow

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	flowdef "github.com/flexprice/flexprice/internal/flow"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
)

// FlowActivities runs the bookkeeping and action activities of flow runs.
type FlowActivities struct {
	runService service.FlowRunService
}

func NewFlowActivities(runService service.FlowRunService) *FlowActivities {
	return &FlowActivities{runService: runService}
}

func scopedCtx(ctx context.Context, tenantID, environmentID, userID string) context.Context {
	ctx = types.SetTenantID(ctx, tenantID)
	ctx = types.SetEnvironmentID(ctx, environmentID)
	ctx = types.SetUserID(ctx, userID)
	return types.WithForceWriter(ctx)
}

func (a *FlowActivities) MarkFlowRunStartedActivity(ctx context.Context, in models.MarkFlowRunStartedInput) (*models.MarkFlowRunStartedOutput, error) {
	ctx = scopedCtx(ctx, in.TenantID, in.EnvironmentID, in.UserID)
	final, err := a.runService.MarkStarted(ctx, in.FlowRunID, in.TemporalRunID)
	if err != nil {
		return nil, err
	}
	return &models.MarkFlowRunStartedOutput{Final: final}, nil
}

func (a *FlowActivities) FinishFlowRunActivity(ctx context.Context, in models.FinishFlowRunInput) error {
	ctx = scopedCtx(ctx, in.TenantID, in.EnvironmentID, in.UserID)
	return a.runService.FinishRun(ctx, in.FlowRunID, in.Output, in.Error)
}

func (a *FlowActivities) EnsureCustomerActivity(ctx context.Context, in models.FlowActionInput) (*flowdef.EnsureCustomerOutput, error) {
	var input flowdef.EnsureCustomerInput
	if err := decodeInputs(in, &input); err != nil {
		return nil, err
	}

	if err := input.Validate(); err != nil {
		return nil, &flowdef.StepError{Code: flowdef.ErrorCodeInvalidInput, Message: ierr.DisplayMessage(err)}
	}

	ctx = scopedCtx(ctx, in.TenantID, in.EnvironmentID, in.UserID)
	return a.runService.EnsureCustomer(ctx, in.FlowRunID, in.StepID, input)
}

func (a *FlowActivities) EnsureSubscriptionActivity(ctx context.Context, in models.FlowActionInput) (*flowdef.EnsureSubscriptionOutput, error) {
	var input flowdef.EnsureSubscriptionInput
	if err := decodeInputs(in, &input); err != nil {
		return nil, err
	}

	if err := input.Validate(); err != nil {
		return nil, &flowdef.StepError{Code: flowdef.ErrorCodeInvalidInput, Message: ierr.DisplayMessage(err)}
	}

	ctx = scopedCtx(ctx, in.TenantID, in.EnvironmentID, in.UserID)
	return a.runService.EnsureSubscription(ctx, in.FlowRunID, in.StepID, input)
}

// decodeInputs decodes a step's resolved inputs into its action's input struct.
func decodeInputs(in models.FlowActionInput, out any) error {
	raw, err := json.Marshal(in.Inputs)
	if err == nil {
		err = json.Unmarshal(raw, out)
	}
	if err != nil {
		return &flowdef.StepError{Code: flowdef.ErrorCodeInvalidInput, Message: "The inputs of step " + in.StepID + " don't match the action: " + strings.TrimPrefix(err.Error(), "json: ") + "."}
	}
	return nil
}
