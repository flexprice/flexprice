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
	ActivityScheduleBilling            = "ScheduleBillingActivity"
	ActivityScheduleEarlyCycleInvoices = "ScheduleEarlyCycleInvoicesActivity"
)

const scheduleEarlyCycleInvoicesChangeID = "schedule-early-cycle-invoices"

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

	// Best effort: the next run picks up the early cycle invoices this one leaves.
	if workflow.GetVersion(ctx, scheduleEarlyCycleInvoicesChangeID, workflow.DefaultVersion, 1) == 1 {
		if err := workflow.ExecuteActivity(ctx, ActivityScheduleEarlyCycleInvoices).Get(ctx, nil); err != nil {
			logger.Error("Failed to schedule early cycle invoices", "error", err)
		}
	}

	return &result, nil
}
