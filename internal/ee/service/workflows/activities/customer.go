package activities

import (
	"context"

	"github.com/flexprice/flexprice/internal/ee/service/workflows/actions"
	"github.com/flexprice/flexprice/internal/ee/service/workflows/runner"
)

type customerWorkflowActions interface {
	FindOrCreateCustomer(ctx context.Context, runID, stepID string, in actions.FindOrCreateCustomerInput) (*actions.FindOrCreateCustomerOutput, error)
}

type customerWorkflowActivities struct {
	actions customerWorkflowActions
}

// NewCustomerWorkflowActivities wires the customer action activities.
func NewCustomerWorkflowActivities(actions customerWorkflowActions) *customerWorkflowActivities {
	return &customerWorkflowActivities{actions: actions}
}

func (a *customerWorkflowActivities) FindOrCreateCustomerActivity(ctx context.Context, in runner.WorkflowActionInput) (*actions.FindOrCreateCustomerOutput, error) {
	var input actions.FindOrCreateCustomerInput
	if err := decodeInputs(in, &input); err != nil {
		return nil, err
	}

	ctx = scopedCtx(ctx, in.TenantID, in.EnvironmentID, in.UserID)
	return a.actions.FindOrCreateCustomer(ctx, in.WorkflowRunID, in.StepID, input)
}
