package subscription

import (
	"time"

	subscriptionModels "github.com/flexprice/flexprice/internal/temporal/models/subscription"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	// Workflow name - must match the function name
	WorkflowScheduleSubscriptionBilling = "ScheduleSubscriptionBillingWorkflow"
	// Activity names - must match the registered method names
	ActivityScheduleBilling      = "ScheduleBillingActivity"
	ActivityRaiseRenewalInvoices = "RaiseRenewalInvoicesActivity"
)

// ScheduleSubscriptionBillingWorkflow schedules subscription billing workflows
func ScheduleSubscriptionBillingWorkflow(ctx workflow.Context, input subscriptionModels.ScheduleSubscriptionBillingWorkflowInput) (*subscriptionModels.ScheduleSubscriptionBillingWorkflowResult, error) {
	// Validate input
	if err := input.Validate(); err != nil {
		return nil, err
	}

	logger := workflow.GetLogger(ctx)

	ao := workflow.ActivityOptions{
		StartToCloseTimeout: time.Hour,
		HeartbeatTimeout:    2 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second * 10,
			BackoffCoefficient: 2.0,
			MaximumInterval:    time.Minute * 10,
			MaximumAttempts:    3,
		},
	}
	ctx = workflow.WithActivityOptions(ctx, ao)

	// Execute the main schedule subscription billing activity
	var result subscriptionModels.ScheduleSubscriptionBillingWorkflowResult

	activityInput := subscriptionModels.ScheduleSubscriptionBillingWorkflowInput{
		BatchSize: input.BatchSize,
	}
	err := workflow.ExecuteActivity(ctx, ActivityScheduleBilling, activityInput).Get(ctx, &result)

	if err != nil {
		logger.Error("Schedule subscription billing workflow failed", "error", err)
		return nil, err
	}

	// Renewal invoices are raised after the rollovers are dispatched. A failure here never undoes the rollovers.
	if workflow.GetVersion(ctx, "raise-early-renewal-invoices", workflow.DefaultVersion, 1) == 1 {
		// Leave room for the next two-minute rollover tick. The next run picks up
		// renewals that were not reached, so a Temporal retry would only delay it.
		renewalCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			ScheduleToCloseTimeout: time.Minute,
			RetryPolicy:            &temporal.RetryPolicy{MaximumAttempts: 1},
		})
		if err := workflow.ExecuteActivity(renewalCtx, ActivityRaiseRenewalInvoices).Get(renewalCtx, nil); err != nil {
			logger.Error("Raise renewal invoices failed", "error", err)
		}
	}

	return &result, nil
}
