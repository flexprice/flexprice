package paddle

import (
	"context"
	"fmt"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/integration"
	paddleint "github.com/flexprice/flexprice/internal/integration/paddle"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/activities/billingentity"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/temporal"
)

// SubscriptionSyncActivities handles Paddle subscription sync activities.
type SubscriptionSyncActivities struct {
	integrationFactory *integration.Factory
	invoiceService     interfaces.InvoiceService
	entityScope        interfaces.BillingEntityScope
	logger             *logger.Logger
}

// NewSubscriptionSyncActivities creates a new SubscriptionSyncActivities.
func NewSubscriptionSyncActivities(
	integrationFactory *integration.Factory,
	invoiceService interfaces.InvoiceService,
	entityScope interfaces.BillingEntityScope,
	log *logger.Logger,
) *SubscriptionSyncActivities {
	return &SubscriptionSyncActivities{
		integrationFactory: integrationFactory,
		invoiceService:     invoiceService,
		entityScope:        entityScope,
		logger:             log,
	}
}

// IsSubscriptionSyncDisabled reports whether the subscription or its billed customer turned Paddle off.
// Checked before any Paddle setup, so a turned-off subscription gets no Paddle customer or checkout.
func (a *SubscriptionSyncActivities) IsSubscriptionSyncDisabled(
	ctx context.Context,
	input models.PaddleSubscriptionSyncWorkflowInput,
) (bool, error) {
	if err := input.Validate(); err != nil {
		return false, temporal.NewNonRetryableApplicationError(err.Error(), "ValidationError", err)
	}

	ctx = types.SetTenantID(ctx, input.TenantID)
	ctx = types.SetEnvironmentID(ctx, input.EnvironmentID)

	ctx, err := billingentity.ScopeActivity(ctx, a.entityScope, input.CustomerID, "", input.SubscriptionID)
	if err != nil {
		return false, err
	}

	return a.invoiceService.IsSubscriptionInvoiceSyncDisabled(ctx, input.SubscriptionID, types.SecretProviderPaddle)
}

// SyncSubscriptionToPaddle creates the $0 bootstrap Paddle transaction for a subscription.
// Non-retryable on validation errors (missing address, no line items, no Paddle connection).
func (a *SubscriptionSyncActivities) SyncSubscriptionToPaddle(
	ctx context.Context,
	input models.PaddleSubscriptionSyncWorkflowInput,
) error {
	if err := input.Validate(); err != nil {
		return temporal.NewNonRetryableApplicationError(err.Error(), "ValidationError", err)
	}

	ctx = types.SetTenantID(ctx, input.TenantID)
	ctx = types.SetEnvironmentID(ctx, input.EnvironmentID)

	ctx, err := billingentity.ScopeActivity(ctx, a.entityScope, input.CustomerID, "", input.SubscriptionID)
	if err != nil {
		return err
	}

	a.logger.Info(ctx, "syncing subscription to Paddle",
		"subscription_id", input.SubscriptionID,
		"customer_id", input.CustomerID,
		"tenant_id", input.TenantID,
		"environment_id", input.EnvironmentID)

	paddleIntegration, err := a.integrationFactory.GetPaddleIntegration(ctx)
	if err != nil {
		if ierr.IsNotFound(err) {
			return temporal.NewNonRetryableApplicationError(
				"Paddle connection not configured",
				ierr.ErrConnectionNotFound,
				err,
			)
		}
		a.logger.Error(ctx, "failed to get Paddle integration for subscription sync",
			"error", err,
			"subscription_id", input.SubscriptionID)
		return err
	}

	// Load the full subscription with line items.
	sub, _, fetchErr := paddleIntegration.SyncSvc.GetSubscriptionWithLineItems(ctx, input.SubscriptionID)
	if fetchErr != nil {
		a.logger.Error(ctx, "SyncSubscriptionToPaddle activity failed: fetch subscription",
			"error", fetchErr,
			"subscription_id", input.SubscriptionID,
			"customer_id", input.CustomerID,
			"tenant_id", input.TenantID,
			"environment_id", input.EnvironmentID,
		)
		return fmt.Errorf("fetching subscription: %w", fetchErr)
	}

	// Sync all line item prices to Paddle products.
	productItems := make([]paddleint.EnsureBulkProductSyncedItem, 0, len(sub.LineItems))
	for _, li := range sub.LineItems {
		if li == nil || li.PriceID == "" {
			continue
		}
		name := li.PriceID
		if li.DisplayName != "" {
			name = li.DisplayName
		}
		productItems = append(productItems, paddleint.EnsureBulkProductSyncedItem{
			PriceID: li.PriceID,
			Name:    name,
		})
	}

	productsResp, prodErr := paddleIntegration.SyncSvc.EnsureBulkProductSynced(ctx, paddleint.EnsureBulkProductSyncedRequest{Items: productItems})
	if prodErr != nil {
		if ierr.IsValidation(prodErr) {
			return temporal.NewNonRetryableApplicationError(prodErr.Error(), "ValidationError", prodErr)
		}
		a.logger.Error(ctx, "SyncSubscriptionToPaddle activity failed: sync products",
			"error", prodErr,
			"subscription_id", input.SubscriptionID,
			"customer_id", input.CustomerID,
			"tenant_id", input.TenantID,
			"environment_id", input.EnvironmentID,
		)
		return fmt.Errorf("syncing products: %w", prodErr)
	}

	_, err = paddleIntegration.SyncSvc.EnsureSubscriptionSynced(ctx, paddleint.EnsureSubscriptionSyncedRequest{
		Subscription:       sub,
		PriceIDToProductID: productsResp.PriceIDToPaddleProductID,
	})
	if err != nil {
		if ierr.IsValidation(err) {
			return temporal.NewNonRetryableApplicationError(err.Error(), "ValidationError", err)
		}
		a.logger.Error(ctx, "failed to ensure subscription synced to Paddle",
			"error", err,
			"subscription_id", input.SubscriptionID)
		return err
	}

	a.logger.Info(ctx, "successfully synced subscription to Paddle",
		"subscription_id", input.SubscriptionID,
		"customer_id", input.CustomerID)
	return nil
}

// CheckSubscriptionSyncStatus checks whether the subscription linked to the given invoice
// has an activated Paddle mapping.
// It returns a SubscriptionSyncStatusResult with Status "activated", "not_synced", or
// SubscriptionSyncStatusInvoiceSyncDisabled when the invoice's customer or subscription turned Paddle off,
// plus the resolved SubscriptionID and CustomerID so the parent workflow can pass them
// directly to the child PaddleSubscriptionSyncWorkflow.
func (a *SubscriptionSyncActivities) CheckSubscriptionSyncStatus(
	ctx context.Context,
	input models.PaddleInvoiceSyncWorkflowInput,
) (*models.SubscriptionSyncStatusResult, error) {
	ctx = types.SetTenantID(ctx, input.TenantID)
	ctx = types.SetEnvironmentID(ctx, input.EnvironmentID)

	if validationErr := input.Validate(); validationErr != nil {
		return nil, temporal.NewNonRetryableApplicationError(
			validationErr.Error(), "ValidationError", validationErr)
	}

	ctx, err := billingentity.ScopeActivity(ctx, a.entityScope, input.CustomerID, input.InvoiceID, input.SubscriptionID)
	if err != nil {
		return nil, err
	}

	// Checked before any Paddle setup, so a turned-off invoice does not start subscription sync.
	disabled, err := a.invoiceService.IsInvoiceSyncDisabled(ctx, input.InvoiceID, types.SecretProviderPaddle)
	if err != nil {
		return nil, err
	}
	if disabled {
		return &models.SubscriptionSyncStatusResult{Status: models.SubscriptionSyncStatusInvoiceSyncDisabled}, nil
	}

	paddleIntegration, err := a.integrationFactory.GetPaddleIntegration(ctx)
	if err != nil {
		if ierr.IsNotFound(err) {
			// No Paddle connection — treat as activated (no sub sync needed).
			a.logger.Info(context.Background(), "Paddle connection not configured, treating subscription as activated",
				"invoice_id", input.InvoiceID)
			return &models.SubscriptionSyncStatusResult{Status: "activated"}, nil
		}
		a.logger.Error(ctx, "CheckSubscriptionSyncStatus activity failed: get integration",
			"error", err,
			"invoice_id", input.InvoiceID,
			"subscription_id", input.SubscriptionID,
			"customer_id", input.CustomerID,
			"tenant_id", input.TenantID,
			"environment_id", input.EnvironmentID,
		)
		return nil, err
	}

	// Resolve subscription_id and customer_id: prefer input fields, fall back to invoice lookup.
	subID := input.SubscriptionID
	customerID := input.CustomerID
	if subID == "" || customerID == "" {
		inv, invErr := paddleIntegration.SyncSvc.GetInvoiceByID(ctx, input.InvoiceID)
		if invErr != nil {
			a.logger.Error(ctx, "CheckSubscriptionSyncStatus activity failed: fetch invoice",
				"error", invErr,
				"invoice_id", input.InvoiceID,
				"tenant_id", input.TenantID,
				"environment_id", input.EnvironmentID,
			)
			return nil, fmt.Errorf("fetching invoice to resolve subscription_id: %w", invErr)
		}
		if subID == "" {
			if inv.SubscriptionID == nil || *inv.SubscriptionID == "" {
				// Invoice not linked to a subscription — no sub sync needed.
				a.logger.Info(ctx, "invoice has no subscription_id, treating as activated",
					"invoice_id", input.InvoiceID)
				return &models.SubscriptionSyncStatusResult{
					Status:     "activated",
					CustomerID: inv.CustomerID,
				}, nil
			}
			subID = *inv.SubscriptionID
		}
		if customerID == "" {
			customerID = inv.CustomerID
		}
	}

	activated, err := paddleIntegration.SyncSvc.GetSubscriptionMappingStatus(ctx, subID)
	if err != nil {
		a.logger.Error(ctx, "CheckSubscriptionSyncStatus activity failed: get subscription mapping status",
			"error", err,
			"subscription_id", subID,
			"invoice_id", input.InvoiceID,
			"customer_id", customerID,
			"tenant_id", input.TenantID,
			"environment_id", input.EnvironmentID,
		)
		return nil, err
	}
	if activated {
		a.logger.Info(ctx, "Paddle subscription mapping exists, status: activated",
			"subscription_id", subID,
			"invoice_id", input.InvoiceID)
		return &models.SubscriptionSyncStatusResult{
			Status:         "activated",
			SubscriptionID: subID,
			CustomerID:     customerID,
		}, nil
	}
	a.logger.Info(ctx, "no Paddle subscription mapping found, status: not_synced",
		"subscription_id", subID,
		"invoice_id", input.InvoiceID)
	return &models.SubscriptionSyncStatusResult{
		Status:         "not_synced",
		SubscriptionID: subID,
		CustomerID:     customerID,
	}, nil
}
