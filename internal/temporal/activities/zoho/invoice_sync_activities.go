package zoho

import (
	"context"
	"errors"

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
	entityScope        interfaces.BillingEntityScope
	logger             *logger.Logger
}

func NewInvoiceSyncActivities(integrationFactory *integration.Factory, entityScope interfaces.BillingEntityScope, logger *logger.Logger) *InvoiceSyncActivities {
	return &InvoiceSyncActivities{
		integrationFactory: integrationFactory,
		entityScope:        entityScope,
		logger:             logger,
	}
}

func (a *InvoiceSyncActivities) SyncInvoiceToZoho(ctx context.Context, input models.ZohoBooksInvoiceSyncWorkflowInput) (skipped bool, err error) {
	ctx = types.SetTenantID(ctx, input.TenantID)
	ctx = types.SetEnvironmentID(ctx, input.EnvironmentID)

	ctx, err = billingentity.ScopeActivity(ctx, a.entityScope, "", input.InvoiceID, "")
	if err != nil {
		return false, err
	}

	zohoIntegration, err := a.integrationFactory.GetZohoBooksIntegration(ctx)
	if err != nil {
		if ierr.IsNotFound(err) {
			return false, temporal.NewNonRetryableApplicationError("Zoho Books connection not configured", ierr.ErrConnectionNotFound, err)
		}
		a.logger.Error(ctx, "SyncInvoiceToZoho activity failed to get Zoho Books integration",
			"error", err,
			"invoice_id", input.InvoiceID,
			"tenant_id", input.TenantID,
			"environment_id", input.EnvironmentID,
		)
		return false, err
	}

	resp, err := zohoIntegration.InvoiceSvc.SyncInvoiceToZoho(ctx, zoho.ZohoInvoiceSyncRequest{
		InvoiceID: input.InvoiceID,
		Resync:    input.Resync,
	})
	if err != nil {
		a.logger.Error(ctx, "Zoho Books invoice sync activity failed",
			"error", err,
			"invoice_id", input.InvoiceID,
			"tenant_id", input.TenantID,
			"environment_id", input.EnvironmentID)
		if errors.Is(err, zoho.ErrNoSyncableLines) {
			return false, temporal.NewNonRetryableApplicationError(zoho.ErrNoSyncableLines.Error(), "ZohoNoSyncableLines", err)
		}
		if zoho.IsZohoRequestRejected(err) {
			return false, temporal.NewNonRetryableApplicationError("Zoho Books rejected the invoice sync", "ZohoRequestRejected", err)
		}
		return false, err
	}
	return resp.Skipped, nil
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
