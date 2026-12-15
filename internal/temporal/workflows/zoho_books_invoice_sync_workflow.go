package workflows

import (
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	WorkflowZohoBooksInvoiceSync     = "ZohoBooksInvoiceSyncWorkflow"
	ActivitySyncInvoiceToZoho        = "SyncInvoiceToZoho"
	WorkflowZohoBooksInvoiceMarkPaid = "ZohoBooksInvoiceMarkPaidWorkflow"
	ActivityMarkZohoBooksInvoicePaid = "MarkZohoBooksInvoicePaid"
	WorkflowZohoBooksCreditNoteSync  = "ZohoBooksCreditNoteSyncWorkflow"
	ActivitySyncCreditNoteToZoho     = "SyncCreditNoteToZoho"
)

// ZohoBooksInvoiceSyncWorkflow syncs finalized invoices to Zoho Books.
func ZohoBooksInvoiceSyncWorkflow(ctx workflow.Context, input models.ZohoBooksInvoiceSyncWorkflowInput) (err error) {
	logger := workflow.GetLogger(ctx)
	if err := input.Validate(); err != nil {
		logger.Error("Invalid workflow input", "error", err)
		return err
	}

	var skipped bool
	defer func() {
		if skipped {
			return
		}
		publishInvoiceSyncOutcome(ctx, types.SecretProviderZohoBooks, input.InvoiceID, input.TenantID, input.EnvironmentID, err)
	}()

	opts := workflow.ActivityOptions{
		StartToCloseTimeout: 5 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			MaximumAttempts: 3,
		},
	}
	ctx = workflow.WithActivityOptions(ctx, opts)

	if err := workflow.Sleep(ctx, 5*time.Second); err != nil {
		return err
	}
	return workflow.ExecuteActivity(ctx, ActivitySyncInvoiceToZoho, input).Get(ctx, &skipped)
}

// ZohoBooksInvoiceMarkPaidWorkflow marks the corresponding Zoho Books invoice as paid
// when FlexPrice marks the invoice paid.
func ZohoBooksInvoiceMarkPaidWorkflow(ctx workflow.Context, input models.ZohoBooksInvoiceMarkPaidWorkflowInput) error {
	logger := workflow.GetLogger(ctx)
	logger.Info("Starting Zoho Books mark-paid workflow",
		"invoice_id", input.InvoiceID(),
		"tenant_id", input.TenantID(),
		"environment_id", input.EnvironmentID())

	if err := input.Validate(); err != nil {
		logger.Error("Invalid workflow input", "error", err)
		return err
	}

	opts := workflow.ActivityOptions{
		StartToCloseTimeout: 2 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			MaximumAttempts: 3,
		},
	}
	ctx = workflow.WithActivityOptions(ctx, opts)

	if err := workflow.ExecuteActivity(ctx, ActivityMarkZohoBooksInvoicePaid, input).Get(ctx, nil); err != nil {
		logger.Error("Failed to mark Zoho Books invoice as paid", "error", err, "invoice_id", input.InvoiceID())
		return err
	}

	logger.Info("Successfully marked Zoho Books invoice as paid", "invoice_id", input.InvoiceID())
	return nil
}

// ZohoBooksCreditNoteSyncWorkflow syncs a finalized credit note, and its refunds or invoice
// application, to Zoho Books.
func ZohoBooksCreditNoteSyncWorkflow(ctx workflow.Context, input models.ZohoBooksCreditNoteSyncWorkflowInput) error {
	logger := workflow.GetLogger(ctx)
	if err := input.Validate(); err != nil {
		logger.Error("Invalid workflow input", "error", err)
		return err
	}

	opts := workflow.ActivityOptions{
		StartToCloseTimeout: 5 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			MaximumAttempts: 3,
		},
	}
	ctx = workflow.WithActivityOptions(ctx, opts)

	if err := workflow.ExecuteActivity(ctx, ActivitySyncCreditNoteToZoho, input).Get(ctx, nil); err != nil {
		logger.Error("Failed to sync credit note to Zoho Books", "error", err, "credit_note_id", input.CreditNoteID)
		return err
	}
	return nil
}
