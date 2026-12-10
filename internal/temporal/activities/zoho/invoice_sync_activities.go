package zoho

import (
	"context"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/integration"
	"github.com/flexprice/flexprice/internal/integration/zoho"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/activities/billingentity"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/temporal"
)

type InvoiceSyncActivities struct {
	integrationFactory *integration.Factory
	invoiceService     interfaces.InvoiceService
	entityScope        interfaces.BillingEntityScope
	logger             *logger.Logger
}

func NewInvoiceSyncActivities(integrationFactory *integration.Factory, invoiceService interfaces.InvoiceService, entityScope interfaces.BillingEntityScope, logger *logger.Logger) *InvoiceSyncActivities {
	return &InvoiceSyncActivities{
		integrationFactory: integrationFactory,
		invoiceService:     invoiceService,
		entityScope:        entityScope,
		logger:             logger,
	}
}

func (a *InvoiceSyncActivities) SyncInvoiceToZoho(ctx context.Context, input models.ZohoBooksInvoiceSyncWorkflowInput) error {
	ctx = types.SetTenantID(ctx, input.TenantID)
	ctx = types.SetEnvironmentID(ctx, input.EnvironmentID)

	ctx, err := billingentity.ScopeActivity(ctx, a.entityScope, "", input.InvoiceID, "")
	if err != nil {
		return err
	}

	disabled, err := a.invoiceService.IsInvoiceSyncDisabled(ctx, input.InvoiceID, types.SecretProviderZohoBooks)
	if err != nil || disabled {
		return err
	}

	zohoIntegration, err := a.integrationFactory.GetZohoBooksIntegration(ctx)
	if err != nil {
		if ierr.IsNotFound(err) {
			return temporal.NewNonRetryableApplicationError("Zoho Books connection not configured", ierr.ErrConnectionNotFound, err)
		}
		a.logger.Error(ctx, "SyncInvoiceToZoho activity failed to get Zoho Books integration",
			"error", err,
			"invoice_id", input.InvoiceID,
			"tenant_id", input.TenantID,
			"environment_id", input.EnvironmentID,
		)
		return err
	}

	_, err = zohoIntegration.InvoiceSvc.SyncInvoiceToZoho(ctx, zoho.ZohoInvoiceSyncRequest{
		InvoiceID: input.InvoiceID,
		Resync:    input.Resync,
	})
	if err != nil {
		a.logger.Error(ctx, "Zoho Books invoice sync activity failed",
			"error", err,
			"invoice_id", input.InvoiceID,
			"tenant_id", input.TenantID,
			"environment_id", input.EnvironmentID)
		if zoho.IsZohoRequestRejected(err) {
			return temporal.NewNonRetryableApplicationError("Zoho Books rejected the invoice sync", "ZohoRequestRejected", err)
		}
	}
	return err
}

func (a *InvoiceSyncActivities) MarkZohoBooksInvoicePaid(ctx context.Context, input models.ZohoBooksInvoiceMarkPaidWorkflowInput) error {
	ctx = types.SetTenantID(ctx, input.TenantID())
	ctx = types.SetEnvironmentID(ctx, input.EnvironmentID())

	ctx, err := billingentity.ScopeActivity(ctx, a.entityScope, "", input.InvoiceID(), "")
	if err != nil {
		return err
	}

	zohoIntegration, err := a.integrationFactory.GetZohoBooksIntegration(ctx)
	if err != nil {
		if ierr.IsNotFound(err) {
			return temporal.NewNonRetryableApplicationError("Zoho Books connection not configured", ierr.ErrConnectionNotFound, err)
		}
		a.logger.Error(ctx, "MarkZohoBooksInvoicePaid activity failed to get Zoho Books integration",
			"error", err,
			"invoice_id", input.InvoiceID(),
			"tenant_id", input.TenantID(),
			"environment_id", input.EnvironmentID(),
		)
		return err
	}

	if err := zohoIntegration.InvoiceSvc.MarkInvoicePaidInZoho(ctx, input.InvoiceID()); err != nil {
		a.logger.Error(ctx, "MarkZohoBooksInvoicePaid activity failed",
			"error", err,
			"invoice_id", input.InvoiceID(),
			"tenant_id", input.TenantID(),
			"environment_id", input.EnvironmentID(),
		)
		return err
	}
	return nil
}
