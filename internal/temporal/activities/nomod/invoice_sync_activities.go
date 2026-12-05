package nomod

import (
	"context"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/integration"
	"github.com/flexprice/flexprice/internal/integration/nomod"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/activities/billingentity"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/temporal"
)

// InvoiceSyncActivities handles Nomod invoice sync activities
type InvoiceSyncActivities struct {
	integrationFactory *integration.Factory
	customerService    interfaces.CustomerService
	invoiceService     interfaces.InvoiceService
	entityScope        interfaces.BillingEntityScope
	logger             *logger.Logger
}

// NewInvoiceSyncActivities creates a new Nomod invoice sync activities handler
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

// SyncInvoiceToNomod syncs an invoice to Nomod
// This is a thin wrapper around the Nomod integration service
func (a *InvoiceSyncActivities) SyncInvoiceToNomod(
	ctx context.Context,
	input models.NomodInvoiceSyncWorkflowInput,
) error {
	a.logger.Info(ctx, "syncing invoice to Nomod",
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

	disabled, err := a.invoiceService.IsInvoiceSyncDisabled(ctx, input.InvoiceID, types.SecretProviderNomod)
	if err != nil || disabled {
		return err
	}

	// Get Nomod integration with runtime context
	nomodIntegration, err := a.integrationFactory.GetNomodIntegration(ctx)
	if err != nil {
		if ierr.IsNotFound(err) {
			a.logger.Debug(ctx, "Nomod connection not configured",
				"invoice_id", input.InvoiceID,
				"customer_id", input.CustomerID)
			// Return NON-RETRYABLE error - connection doesn't exist, retrying won't help
			return temporal.NewNonRetryableApplicationError(
				"Nomod connection not configured",
				ierr.ErrConnectionNotFound,
				err,
			)
		}
		a.logger.Error(ctx, "failed to get Nomod integration",
			"error", err,
			"invoice_id", input.InvoiceID,
			"customer_id", input.CustomerID)
		return err
	}

	// Perform the sync using the existing service
	syncReq := nomod.NomodInvoiceSyncRequest{
		InvoiceID: input.InvoiceID,
	}

	_, err = nomodIntegration.InvoiceSyncSvc.SyncInvoiceToNomod(ctx, syncReq, a.customerService)
	if err != nil {
		a.logger.Error(ctx, "failed to sync invoice to Nomod",
			"error", err,
			"invoice_id", input.InvoiceID)
		return err
	}

	a.logger.Info(ctx, "successfully synced invoice to Nomod",
		"invoice_id", input.InvoiceID,
		"customer_id", input.CustomerID)

	return nil
}
