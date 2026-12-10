package workflows

import (
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	// WorkflowPaddleInvoiceSync is the Temporal workflow type name used to start this workflow.
	WorkflowPaddleInvoiceSync = "PaddleInvoiceSyncWorkflow"
	// Activity type names — must match the method names registered with the Temporal worker.
	ActivitySyncInvoiceToPaddle          = "SyncInvoiceToPaddle"
	ActivityEnsureCustomerSyncedToPaddle = "EnsureCustomerSyncedToPaddle"
)

// PaddleInvoiceSyncWorkflow orchestrates the Paddle invoice synchronization process.
//
// Steps:
//  1. Sleep 5 s — allow invoice to commit to the database.
//  2. Ensure customer exists in Paddle (create if missing). Fails immediately on validation
//     errors (e.g. customer has no email or no address country) so operators see a clear
//     failure reason in the Temporal UI without waiting for retries to be exhausted.
//  3. Sync invoice to Paddle — create the Paddle transaction and persist the checkout URL.
func PaddleInvoiceSyncWorkflow(ctx workflow.Context, input models.PaddleInvoiceSyncWorkflowInput) (err error) {
	logger := workflow.GetLogger(ctx)

	logger.Info("Starting Paddle invoice sync workflow",
		"invoice_id", input.InvoiceID,
		"customer_id", input.CustomerID,
		"tenant_id", input.TenantID,
		"environment_id", input.EnvironmentID)

	if err := input.Validate(); err != nil {
		logger.Error("Invalid workflow input", "error", err)
		return err
	}

	// A skipped sync reports nothing, so a settings change before the publisher runs cannot turn it into a success.
	skipped := false
	defer func() {
		if !skipped {
			publishInvoiceSyncOutcome(ctx, types.SecretProviderPaddle, input.InvoiceID, input.TenantID, input.EnvironmentID, err)
		}
	}()

	activityOptions := workflow.ActivityOptions{
		StartToCloseTimeout: 5 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			MaximumAttempts: 3,
		},
	}
	ctx = workflow.WithActivityOptions(ctx, activityOptions)

	// invoiceCommitDelay is the time the workflow waits for the invoice row to be
	// fully committed to the database before attempting Paddle sync.
	var invoiceCommitDelay = 5 * time.Second

	// Step 1: Sleep to allow invoice to be committed to the database.
	logger.Info("Step 1: Waiting for invoice to be committed to database",
		"invoice_id", input.InvoiceID,
		"wait_duration", invoiceCommitDelay.String())

	if err := workflow.Sleep(ctx, invoiceCommitDelay); err != nil {
		logger.Error("Sleep was interrupted", "error", err)
		return err
	}

	logger.Info("Wait completed, proceeding to customer pre-check", "invoice_id", input.InvoiceID)

	// Step 2: Ensure the customer exists in Paddle before attempting invoice sync.
	// If the customer's initial sync workflow failed (e.g. missing email), this step
	// retries the creation now. Validation errors fail immediately (non-retryable).
	logger.Info("Step 2: Ensuring customer is synced to Paddle", "customer_id", input.CustomerID)

	customerInput := models.PaddleCustomerSyncWorkflowInput{
		CustomerID:    input.CustomerID,
		InvoiceID:     input.InvoiceID,
		TenantID:      input.TenantID,
		EnvironmentID: input.EnvironmentID,
	}

	if err := workflow.ExecuteActivity(ctx, ActivityEnsureCustomerSyncedToPaddle, customerInput).Get(ctx, nil); err != nil {
		logger.Error("Customer pre-check failed, aborting invoice sync",
			"error", err,
			"invoice_id", input.InvoiceID,
			"customer_id", input.CustomerID)
		return err
	}

	logger.Info("Customer pre-check passed, proceeding to invoice sync", "invoice_id", input.InvoiceID)

	// Step 2.5: Check if the subscription is synced to Paddle.
	// If the subscription mapping does not exist yet, fire-and-forget PaddleSubscriptionSyncWorkflow
	// and return a non-retryable error. The operator must re-trigger this workflow after the
	// customer completes the Paddle checkout flow.
	logger.Info("Step 2.5: Checking subscription Paddle sync status", "invoice_id", input.InvoiceID)

	var subSyncResult models.SubscriptionSyncStatusResult
	if err := workflow.ExecuteActivity(ctx, ActivityCheckSubscriptionSyncStatus, input).Get(ctx, &subSyncResult); err != nil {
		logger.Error("Failed to check subscription sync status",
			"error", err, "invoice_id", input.InvoiceID)
		return err
	}

	if subSyncResult.Status == models.SubscriptionSyncStatusInvoiceSyncDisabled {
		logger.Info("Paddle invoice sync is turned off for this invoice's customer or subscription", "invoice_id", input.InvoiceID)
		skipped = true
		return nil
	}

	if subSyncResult.Status == "not_synced" {
		logger.Info("Subscription not synced to Paddle — firing PaddleSubscriptionSyncWorkflow",
			"invoice_id", input.InvoiceID, "subscription_id", subSyncResult.SubscriptionID)

		childCtx := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{
			// Key by subscription_id (not invoice_id) so concurrent invoice syncs for the
			// same subscription don't spawn duplicate subscription-sync workflows.
			WorkflowID:        WorkflowPaddleSubscriptionSync + "-" + subSyncResult.SubscriptionID,
			ParentClosePolicy: enumspb.PARENT_CLOSE_POLICY_ABANDON,
		})
		childFuture := workflow.ExecuteChildWorkflow(childCtx, PaddleSubscriptionSyncWorkflow, models.PaddleSubscriptionSyncWorkflowInput{
			SubscriptionID: subSyncResult.SubscriptionID,
			CustomerID:     subSyncResult.CustomerID,
			TenantID:       input.TenantID,
			EnvironmentID:  input.EnvironmentID,
		})
		// Wait for child start only (ParentClosePolicy ABANDON lets it run after parent exits).
		if err := childFuture.GetChildWorkflowExecution().Get(childCtx, nil); err != nil {
			logger.Error("Failed to start Paddle subscription sync child workflow",
				"error", err, "invoice_id", input.InvoiceID, "subscription_id", subSyncResult.SubscriptionID)
			return err
		}

		return temporal.NewNonRetryableApplicationError(
			"paddle subscription sync triggered; re-run invoice sync after customer completes checkout",
			"SubscriptionNotSynced",
			nil,
		)
	}

	logger.Info("Step 2.5: Subscription is activated, proceeding to invoice sync",
		"invoice_id", input.InvoiceID)

	// Step 3: Sync invoice to Paddle.
	logger.Info("Step 3: Syncing invoice to Paddle", "invoice_id", input.InvoiceID)

	if err := workflow.ExecuteActivity(ctx, ActivitySyncInvoiceToPaddle, input).Get(ctx, nil); err != nil {
		logger.Error("Failed to sync invoice to Paddle",
			"error", err,
			"invoice_id", input.InvoiceID,
			"customer_id", input.CustomerID)
		return err
	}

	logger.Info("Successfully completed Paddle invoice sync workflow",
		"invoice_id", input.InvoiceID,
		"customer_id", input.CustomerID)

	return nil
}
