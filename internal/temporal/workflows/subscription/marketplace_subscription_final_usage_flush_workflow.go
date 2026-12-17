package subscription

import (
	"errors"
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	// Workflow name - must match the function name
	WorkflowMarketplaceSubscriptionFinalUsageFlush = "MarketplaceSubscriptionFinalUsageFlushWorkflow"
	// Activity name - must match the registered method name
	ActivityMarketplaceSubscriptionFinalUsageFlush = "MarketplaceSubscriptionFinalUsageFlushActivity"
	ActivityPublishMarketplaceFlushWebhook         = "PublishMarketplaceFlushWebhookActivity"
)

// MarketplaceSubscriptionFinalUsageFlushWorkflow reports a cancelled subscription's outstanding
// marketplace usage. It is started once per cancellation, after
// the cancellation commits, rather than on a schedule: AWS and GCP accept a final report for only
// about an hour afterwards, far tighter than the reporting crons' cadence.
func MarketplaceSubscriptionFinalUsageFlushWorkflow(
	ctx workflow.Context,
	input models.MarketplaceSubscriptionFinalUsageFlushWorkflowInput,
) (*models.MarketplaceSubscriptionFinalUsageFlushWorkflowResult, error) {
	log := workflow.GetLogger(ctx)
	log.Info("Starting MarketplaceSubscriptionFinalUsageFlushWorkflow", "subscription_id", input.SubscriptionID)

	ao := workflow.ActivityOptions{
		StartToCloseTimeout: 5 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    5 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    1 * time.Minute,
			MaximumAttempts:    5,
		},
	}
	ctx = workflow.WithActivityOptions(ctx, ao)

	var result models.MarketplaceSubscriptionFinalUsageFlushWorkflowResult
	err := workflow.ExecuteActivity(ctx, ActivityMarketplaceSubscriptionFinalUsageFlush, models.MarketplaceSubscriptionFinalUsageFlushActivityInput{
		SubscriptionID: input.SubscriptionID,
		CancelAt:       input.CancelAt,
		TenantID:       input.TenantID,
		EnvironmentID:  input.EnvironmentID,
	}).Get(ctx, &result)
	publishMarketplaceFlushOutcome(ctx, input, result, err)
	if err != nil {
		log.Error("MarketplaceSubscriptionFinalUsageFlushWorkflow activity failed",
			"subscription_id", input.SubscriptionID, "error", err)
		return nil, err
	}

	log.Info("MarketplaceSubscriptionFinalUsageFlushWorkflow completed",
		"subscription_id", input.SubscriptionID,
		"final_record_id", result.FinalRecordID,
		"records_succeeded", result.RecordsSucceeded,
		"records_skipped", result.RecordsSkipped)
	return &result, nil
}

// publishMarketplaceFlushOutcome reports the flush's outcome once, after every retry is spent; it
// never fails the workflow. A failed attempt carries its result as error details, so a failure still
// reports every record the last attempt could not send.
func publishMarketplaceFlushOutcome(
	ctx workflow.Context,
	input models.MarketplaceSubscriptionFinalUsageFlushWorkflowInput,
	result models.MarketplaceSubscriptionFinalUsageFlushWorkflowResult,
	flushErr error,
) {
	if temporal.IsCanceledError(flushErr) {
		return
	}
	info := workflow.GetInfo(ctx)
	webhookInput := models.MarketplaceFlushWebhookInput{
		TenantID:       input.TenantID,
		EnvironmentID:  input.EnvironmentID,
		SubscriptionID: input.SubscriptionID,
		CancelAt:       input.CancelAt,
		WorkflowRunID:  info.WorkflowExecution.RunID,
		Result:         result,
	}
	var appErr *temporal.ApplicationError
	if errors.As(flushErr, &appErr) && appErr.HasDetails() {
		if err := appErr.Details(&webhookInput.Result); err != nil {
			workflow.GetLogger(ctx).Error("failed to read the marketplace flush result from its error",
				"error", err, "subscription_id", input.SubscriptionID)
		}
	}
	if flushErr != nil {
		webhookInput.FailureReason, webhookInput.FailureMessage = flushFailureDetails(appErr)
	}

	ctx, _ = workflow.NewDisconnectedContext(ctx)
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 3},
	})

	if err := workflow.ExecuteActivity(ctx, ActivityPublishMarketplaceFlushWebhook, webhookInput).Get(ctx, nil); err != nil {
		workflow.GetLogger(ctx).Error("failed to publish marketplace flush webhook",
			"error", err, "subscription_id", input.SubscriptionID)
	}
}

// flushFailureDetails maps a Temporal application error to a safe webhook failure reason. Raw
// activity and database messages are dropped; only validated provider reasons forward their message,
// and any other failure falls back to flush_failed with no message.
func flushFailureDetails(appErr *temporal.ApplicationError) (types.MarketplaceFailureReason, string) {
	if appErr == nil {
		return types.MarketplaceFailureReasonFlushFailed, ""
	}
	reason := types.MarketplaceFailureReason(appErr.Type())
	if reason.Validate() != nil {
		return types.MarketplaceFailureReasonFlushFailed, ""
	}
	if !reason.HasProviderMessage() {
		return reason, ""
	}
	return reason, appErr.Message()
}
