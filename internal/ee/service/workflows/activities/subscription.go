package activities

import (
	"context"

	"github.com/flexprice/flexprice/internal/ee/service/workflows/actions"
	"github.com/flexprice/flexprice/internal/ee/service/workflows/runner"
)

type subscriptionWorkflowActions interface {
	ChangePlan(ctx context.Context, runID, stepID string, in actions.ChangePlanInput) (*actions.ChangePlanOutput, error)
}

type subscriptionWorkflowActivities struct {
	actions subscriptionWorkflowActions
}

// NewSubscriptionWorkflowActivities wires the subscription action activities.
func NewSubscriptionWorkflowActivities(actions subscriptionWorkflowActions) *subscriptionWorkflowActivities {
	return &subscriptionWorkflowActivities{actions: actions}
}

func (a *subscriptionWorkflowActivities) ChangePlanActivity(ctx context.Context, in runner.WorkflowActionInput) (*actions.ChangePlanOutput, error) {
	var input actions.ChangePlanInput
	if err := decodeInputs(in, &input); err != nil {
		return nil, err
	}

	ctx = scopedCtx(ctx, in.TenantID, in.EnvironmentID, in.UserID)
	return a.actions.ChangePlan(ctx, in.WorkflowRunID, in.StepID, input)
}
