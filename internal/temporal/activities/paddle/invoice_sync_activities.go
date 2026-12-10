package paddle

import (
	"context"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/integration"
	"github.com/flexprice/flexprice/internal/integration/paddle"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/activities/billingentity"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/temporal"
)

// InvoiceSyncActivities handles Paddle invoice sync activities
type InvoiceSyncActivities struct {
	integrationFactory *integration.Factory
	customerService    interfaces.CustomerService
	invoiceService     interfaces.InvoiceService
	entityScope        interfaces.BillingEntityScope
	logger             *logger.Logger
}

// NewInvoiceSyncActivities creates a new Paddle invoice sync activities handler
func NewInvoiceSyncActivities(
	integrationFactory *integration.Factory,
	customerService interfaces.CustomerService,
	invoiceService interfaces.InvoiceService,
	entityScope interfaces.BillingEntityScope,
	logger *logger.Logger,
) *InvoiceSyncActivities {
	return &InvoiceSyncActivities{
		integrationFactory: integrationFactory,
		customerService:    customerService,
		invoiceService:     invoiceService,
		entityScope:        entityScope,
		logger:             logger,
	}
}

// SyncInvoiceToPaddle syncs an invoice to Paddle.
//
// Validation errors (e.g. missing Paddle address) are returned as NonRetryableApplicationError
// because retrying cannot fix a data-quality problem — the operator must update the customer
// first and then re-trigger the workflow.
func (a *InvoiceSyncActivities) SyncInvoiceToPaddle(
	ctx context.Context,
	input models.PaddleInvoiceSyncWorkflowInput,
) error {
	a.logger.Info(ctx, "syncing invoice to Paddle",
		"invoice_id", input.InvoiceID,
		"customer_id", input.CustomerID,
		"tenant_id", input.TenantID,
		"environment_id", input.EnvironmentID)

	// Set context values for tenant and environment
	ctx = types.SetTenantID(ctx, input.TenantID)
	ctx = types.SetEnvironmentID(ctx, input.EnvironmentID)

	ctx, err := billingentity.ScopeActivity(ctx, a.entityScope, input.CustomerID, input.InvoiceID, "")
	if err != nil {
		return err
	}

	// The workflow checks this first; checked again for workflows started by workers that predate the check.
	disabled, err := a.invoiceService.IsInvoiceSyncDisabled(ctx, input.InvoiceID, types.SecretProviderPaddle)
	if err != nil || disabled {
		return err
	}

	// Get Paddle integration with runtime context
	paddleIntegration, err := a.integrationFactory.GetPaddleIntegration(ctx)
	if err != nil {
		if ierr.IsNotFound(err) {
			a.logger.Info(context.Background(), "Paddle connection not configured",
				"invoice_id", input.InvoiceID,
				"customer_id", input.CustomerID)
			return temporal.NewNonRetryableApplicationError(
				"Paddle connection not configured",
				ierr.ErrConnectionNotFound,
				err,
			)
		}
		a.logger.Error(ctx, "failed to get Paddle integration",
			"error", err,
			"invoice_id", input.InvoiceID,
			"customer_id", input.CustomerID)
		return err
	}

	// Sync the invoice to Paddle.
	syncReq := paddle.SyncInvoiceRequest{
		InvoiceID: input.InvoiceID,
	}

	_, err = paddleIntegration.SyncSvc.SyncInvoice(ctx, syncReq)
	if err != nil {
		if ierr.IsValidation(err) {
			a.logger.Info(context.Background(), "invoice cannot be synced to Paddle: validation error (non-retryable)",
				"invoice_id", input.InvoiceID,
				"error", err)
			return temporal.NewNonRetryableApplicationError(
				err.Error(),
				"InvoiceValidationError",
				err,
			)
		}
		a.logger.Error(ctx, "failed to sync invoice to Paddle",
			"error", err,
			"invoice_id", input.InvoiceID)
		return err
	}

	a.logger.Info(ctx, "successfully synced invoice to Paddle",
		"invoice_id", input.InvoiceID,
		"customer_id", input.CustomerID)

	return nil
}

// PullAndUpdatePaddleInvoice polls Paddle for the payment status of a synced invoice and
// updates the FlexPrice invoice if the Paddle transaction is completed.
func (a *InvoiceSyncActivities) PullAndUpdatePaddleInvoice(
	ctx context.Context,
	input models.PaddleInvoicePullSyncWorkflowInput,
) error {
	a.logger.Info(ctx, "pulling and updating Paddle invoice",
		"invoice_id", input.InvoiceID,
		"tenant_id", input.TenantID,
		"environment_id", input.EnvironmentID)

	ctx = types.SetTenantID(ctx, input.TenantID)
	ctx = types.SetEnvironmentID(ctx, input.EnvironmentID)

	ctx, err := billingentity.ScopeActivity(ctx, a.entityScope, "", input.InvoiceID, "")
	if err != nil {
		return err
	}

	paddleIntegration, err := a.integrationFactory.GetPaddleIntegration(ctx)
	if err != nil {
		if ierr.IsNotFound(err) {
			a.logger.Info(context.Background(), "Paddle connection not configured",
				"invoice_id", input.InvoiceID)
			return temporal.NewNonRetryableApplicationError(
				"Paddle connection not configured",
				ierr.ErrConnectionNotFound,
				err,
			)
		}
		return err
	}

	if err := paddleIntegration.SyncSvc.PullAndUpdateInvoice(ctx, input.InvoiceID); err != nil {
		if ierr.IsNotFound(err) {
			a.logger.Info(context.Background(), "no Paddle mapping for invoice, skipping",
				"invoice_id", input.InvoiceID, "error", err)
			return temporal.NewNonRetryableApplicationError(
				err.Error(),
				"MappingNotFound",
				err,
			)
		}
		a.logger.Error(ctx, "failed to pull and update Paddle invoice",
			"invoice_id", input.InvoiceID, "error", err)
		return temporal.NewNonRetryableApplicationError(
			err.Error(),
			"PullAndUpdateFailed",
			err,
		)
	}

	a.logger.Info(ctx, "successfully pulled and updated Paddle invoice",
		"invoice_id", input.InvoiceID)

	return nil
}
