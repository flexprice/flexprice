package subscription

import (
	"context"

	"go.temporal.io/sdk/activity"

	ierr "github.com/flexprice/flexprice/internal/errors"
	subscriptionModels "github.com/flexprice/flexprice/internal/temporal/models/subscription"
	temporalService "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
)

// ScheduleEarlyCycleInvoicesActivity starts the subscription billing workflow for each subscription whose cycle
// invoice is due early. The workflow raises that invoice and leaves the period to the rollover at period end.
func (s *SubscriptionActivities) ScheduleEarlyCycleInvoicesActivity(ctx context.Context) error {
	logger := activity.GetLogger(ctx)

	environments, err := s.subscriptionService.ListEarlyCycleEnvironments(ctx)
	if err != nil {
		logger.Error("Failed to list environments for early cycle invoices", "error", err)
		return err
	}

	temporalSvc := temporalService.GetGlobalTemporalService()
	startedCount := 0
	for _, environment := range environments {
		envCtx := types.SetTenantID(ctx, environment.TenantID)
		envCtx = types.SetEnvironmentID(envCtx, environment.EnvironmentID)
		subs, err := s.subscriptionService.ListEarlyCycleSubscriptions(envCtx)
		if err != nil {
			logger.Error("Failed to list subscriptions for early cycle invoices",
				"tenant_id", environment.TenantID,
				"environment_id", environment.EnvironmentID,
				"error", err)
			continue
		}

		for _, sub := range subs {
			activity.RecordHeartbeat(ctx, sub.ID)

			subCtx := types.SetUserID(envCtx, sub.CreatedBy)
			_, err := temporalSvc.ExecuteWorkflow(
				subCtx,
				WorkflowProcessSubscriptionBilling,
				subscriptionModels.ProcessSubscriptionBillingWorkflowInput{
					SubscriptionID: sub.ID,
					TenantID:       environment.TenantID,
					EnvironmentID:  environment.EnvironmentID,
					UserID:         sub.CreatedBy,
					PeriodStart:    sub.CurrentPeriodStart,
					PeriodEnd:      sub.CurrentPeriodEnd,
				},
			)
			if ierr.IsAlreadyExists(err) {
				logger.Info("Billing workflow already running, skipping early cycle invoice", "subscription_id", sub.ID)
				continue
			}
			if err != nil {
				logger.Error("Failed to start billing workflow for early cycle invoice", "subscription_id", sub.ID, "error", err)
				continue
			}
			startedCount++
		}
	}

	logger.Info("Completed scheduling early cycle invoices", "triggered", startedCount)
	return nil
}
