package customer

import (
	"context"
	"encoding/json"

	"github.com/flexprice/flexprice/internal/domain/automation"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/activity"
)

// CustomerActivities preserves the existing onboarding Temporal activity contracts.
type CustomerActivities struct {
	actions service.AutomationActions
}

// NewCustomerActivities binds onboarding to the shared business-action executor.
func NewCustomerActivities(p service.ServiceParams, _ *logger.Logger) *CustomerActivities {
	return &CustomerActivities{actions: service.NewAutomationActions(p)}
}

// scopedCtx preserves read-your-writes across separately retried activities.
func scopedCtx(ctx context.Context, tenantID, environmentID, userID string) context.Context {
	ctx = types.SetTenantID(ctx, tenantID)
	ctx = types.SetEnvironmentID(ctx, environmentID)
	ctx = types.SetUserID(ctx, userID)
	return types.WithForceWriter(ctx)
}

func (a *CustomerActivities) execute(ctx context.Context, command automation.ActionCommand, config any, out any) error {
	info := activity.GetInfo(ctx)
	command.Key = "onboarding:" + info.WorkflowExecution.ID + ":" + info.ActivityID
	data, err := json.Marshal(config)
	if err != nil {
		return err
	}
	command.Config = data
	result, err := a.actions.Execute(ctx, command)
	if err != nil {
		return err
	}
	return json.Unmarshal(result.Payload, out)
}

// CreateCustomerActivity reuses the registered customer action.
func (a *CustomerActivities) CreateCustomerActivity(ctx context.Context, input models.CreateCustomerActivityInput) (*models.CreateCustomerActivityResult, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}
	ctx = scopedCtx(ctx, input.TenantID, input.EnvironmentID, input.UserID)
	var out models.CreateCustomerActivityResult
	err := a.execute(ctx, automation.ActionCommand{Type: "create_customer", ExternalCustomerID: input.ExternalID, Name: input.Name, Email: input.Email}, &models.CreateCustomerActionConfig{}, &out)
	return &out, err
}

// CreateWalletActivity reuses the registered wallet action.
func (a *CustomerActivities) CreateWalletActivity(ctx context.Context, input models.CreateWalletActivityInput) (*models.CreateWalletActivityResult, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}
	ctx = scopedCtx(ctx, input.TenantID, input.EnvironmentID, input.UserID)
	var out models.CreateWalletActivityResult
	err := a.execute(ctx, automation.ActionCommand{Type: "create_wallet", CustomerID: input.CustomerID}, input.WalletConfig, &out)
	return &out, err
}

// CreateSubscriptionActivity reuses the registered subscription action.
func (a *CustomerActivities) CreateSubscriptionActivity(ctx context.Context, input models.CreateSubscriptionActivityInput) (*models.CreateSubscriptionActivityResult, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}
	ctx = scopedCtx(ctx, input.TenantID, input.EnvironmentID, input.UserID)
	var out models.CreateSubscriptionActivityResult
	err := a.execute(ctx, automation.ActionCommand{Type: "create_subscription", CustomerID: input.CustomerID, EventTimestamp: input.EventTimestamp}, input.SubscriptionConfig, &out)
	return &out, err
}
