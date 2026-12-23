package subscription

import (
	"context"

	"github.com/flexprice/flexprice/internal/ee/service/workflows/actions"
	"github.com/flexprice/flexprice/internal/ee/service/workflows/runner"
)

type subscriptionActions interface {
	ChangePlan(ctx context.Context, runID, stepID string, in actions.ChangePlanInput) (*actions.ChangePlanOutput, error)
}

// SubscriptionActivities runs the subscription workflow actions.
type SubscriptionActivities struct {
	actions subscriptionActions
}

func NewSubscriptionActivities(actions subscriptionActions) *SubscriptionActivities {
	return &SubscriptionActivities{actions: actions}
}

func (a *SubscriptionActivities) ChangePlanActivity(ctx context.Context, in runner.WorkflowActionInput) (*actions.ChangePlanOutput, error) {
	var input actions.ChangePlanInput
	if err := in.DecodeInputs(&input); err != nil {
		return nil, err
	}

	ctx = runner.ScopeContext(ctx, in.TenantID, in.EnvironmentID, in.UserID)
	return a.actions.ChangePlan(ctx, in.WorkflowRunID, in.StepID, input)
}
