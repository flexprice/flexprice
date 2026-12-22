package customer

import (
	"context"

	"github.com/flexprice/flexprice/internal/ee/service/workflows/actions"
	"github.com/flexprice/flexprice/internal/ee/service/workflows/runner"
)

type customerActions interface {
	FindOrCreateCustomer(ctx context.Context, runID, stepID string, in actions.FindOrCreateCustomerInput) (*actions.FindOrCreateCustomerOutput, error)
}

// CustomerActivities runs the customer workflow actions.
type CustomerActivities struct {
	actions customerActions
}

func NewCustomerActivities(actions customerActions) *CustomerActivities {
	return &CustomerActivities{actions: actions}
}

func (a *CustomerActivities) FindOrCreateCustomerActivity(ctx context.Context, in runner.WorkflowActionInput) (*actions.FindOrCreateCustomerOutput, error) {
	var input actions.FindOrCreateCustomerInput
	if err := in.DecodeInputs(&input); err != nil {
		return nil, err
	}

	ctx = runner.ScopeContext(ctx, in.TenantID, in.EnvironmentID, in.UserID)
	return a.actions.FindOrCreateCustomer(ctx, in.WorkflowRunID, in.StepID, input)
}
