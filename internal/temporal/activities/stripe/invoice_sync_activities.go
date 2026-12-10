package stripe

import (
	"context"

	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/activities/billingentity"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/temporal"
)

// InvoiceSyncActivities handles Stripe invoice sync activities.
type InvoiceSyncActivities struct {
	invoiceService service.InvoiceService
	entityScope    interfaces.BillingEntityScope
	logger         *logger.Logger
}

// NewInvoiceSyncActivities creates a new Stripe invoice sync activities handler.
func NewInvoiceSyncActivities(params service.ServiceParams, entityScope interfaces.BillingEntityScope, logger *logger.Logger) *InvoiceSyncActivities {
	return &InvoiceSyncActivities{
		invoiceService: service.NewInvoiceService(params),
		entityScope:    entityScope,
		logger:         logger,
	}
}

// SyncInvoiceToStripe syncs an invoice to Stripe via the service layer.
func (a *InvoiceSyncActivities) SyncInvoiceToStripe(ctx context.Context, input models.StripeInvoiceSyncWorkflowInput) error {
	a.logger.Info(ctx, "syncing invoice to Stripe",
		"invoice_id", input.InvoiceID,
		"customer_id", input.CustomerID,
		"tenant_id", input.TenantID,
		"environment_id", input.EnvironmentID)

	ctx = types.SetTenantID(ctx, input.TenantID)
	ctx = types.SetEnvironmentID(ctx, input.EnvironmentID)

	ctx, err := billingentity.ScopeActivity(ctx, a.entityScope, input.CustomerID, input.InvoiceID, "")
	if err != nil {
		return err
	}

	if err := a.invoiceService.SyncInvoiceToStripeIfEnabled(ctx, input.InvoiceID, input.CollectionMethod); err != nil {
		// Stripe rejected the invoice itself: a retry cannot succeed, and the workflow reports it to the tenant.
		if ierr.IsValidation(err) {
			a.logger.Info(ctx, "Stripe rejected the invoice, not retrying",
				"error", err,
				"invoice_id", input.InvoiceID,
				"customer_id", input.CustomerID)
			return temporal.NewNonRetryableApplicationError(err.Error(), "InvoiceSyncRejected", err)
		}
		a.logger.Error(ctx, "failed to sync invoice to Stripe",
			"error", err,
			"invoice_id", input.InvoiceID,
			"customer_id", input.CustomerID)
		return err
	}

	a.logger.Info(ctx, "successfully synced invoice to Stripe",
		"invoice_id", input.InvoiceID,
		"customer_id", input.CustomerID)

	return nil
}
