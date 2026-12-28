package subscription

import (
	"errors"
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const marketplaceFlushWebhookChangeID = "marketplace-flush-outcome-webhook"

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

	webhookVersion := workflow.GetVersion(ctx, marketplaceFlushWebhookChangeID, workflow.DefaultVersion, 1)
	var result models.MarketplaceSubscriptionFinalUsageFlushWorkflowResult
	flush := models.MarketplaceSubscriptionFinalUsageFlushActivityInput{
		AllowDelay:     true,
		SubscriptionID: input.SubscriptionID,
		CancelAt:       input.CancelAt,
		TenantID:       input.TenantID,
		EnvironmentID:  input.EnvironmentID,
	}
	err := workflow.ExecuteActivity(ctx, ActivityMarketplaceSubscriptionFinalUsageFlush, flush).Get(ctx, &result)
	if err == nil && result.DeferUntil != nil {
		// A timer releases the worker while the partner sends sealed usage.
		// Use the absolute target so queue time never extends the wait.
		if wait := result.DeferUntil.Sub(workflow.Now(ctx)); wait > 0 {
			if err := workflow.Sleep(ctx, wait); err != nil {
				return nil, err
			}
		}
		flush.AllowDelay = false
		result = models.MarketplaceSubscriptionFinalUsageFlushWorkflowResult{}
		err = workflow.ExecuteActivity(ctx, ActivityMarketplaceSubscriptionFinalUsageFlush, flush).Get(ctx, &result)
	}
	if webhookVersion == 1 {
		publishMarketplaceFlushOutcome(ctx, input, result, err)
	}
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
		if err := appErr.Details(&webhookInput.Result, &webhookInput.ProviderErrorCode); err != nil {
			workflow.GetLogger(ctx).Error("failed to read the marketplace flush result from its error",
				"error", err, "subscription_id", input.SubscriptionID)
		}
	}
	if flushErr != nil {
		webhookInput.FailureReason = flushFailureReason(appErr)
		if !webhookInput.FailureReason.HasProviderMessage() {
			webhookInput.ProviderErrorCode = ""
		}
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

func flushFailureReason(appErr *temporal.ApplicationError) types.MarketplaceFailureReason {
	if appErr == nil {
		return types.MarketplaceFailureReasonFlushFailed
	}
	reason := types.MarketplaceFailureReason(appErr.Type())
	if reason.Validate() != nil {
		return types.MarketplaceFailureReasonFlushFailed
	}
	return reason
}
