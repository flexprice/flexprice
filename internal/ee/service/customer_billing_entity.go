package service

import (
	"context"
	"fmt"
	"strings"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/activity"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

// ChangeBillingEntity corrects the billing entity of a customer. Draft invoices move with the
// customer so they finalize under the new entity; finalized, voided and skipped invoices keep
// the entity, snapshot and number they were issued with.
func (s *customerService) ChangeBillingEntity(ctx context.Context, id string, req dto.ChangeCustomerBillingEntityRequest) (*dto.CustomerResponse, error) {
	if id == "" {
		return nil, ierr.NewError("customer ID is required").
			WithHint("Customer ID is required").
			Mark(ierr.ErrValidation)
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}

	beService := NewBillingEntityService(s.ServiceParams).(*billingEntityService)
	if err := beService.requireEnabled(ctx); err != nil {
		return nil, err
	}

	var updated *customer.Customer
	var fromEntityID string
	changed := false
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.DB.LockWithWait(txCtx, postgres.LockRequest{Key: customerBillingEntityLockKey(txCtx, id)}); err != nil {
			return err
		}

		cust, err := s.CustomerRepo.Get(txCtx, id)
		if err != nil {
			return err
		}
		if cust.Status != types.StatusPublished {
			return ierr.NewErrorf("customer %s is not active", id).
				WithHint("Only active customers can change billing entity").
				WithReportableDetails(map[string]any{"customer_id": id, "status": cust.Status}).
				Mark(ierr.ErrValidation)
		}

		target, err := beService.entityInEnvironment(txCtx, req.BillingEntityID)
		if err != nil {
			return err
		}
		current, err := beService.EffectiveEntity(txCtx, cust)
		if err != nil {
			return err
		}
		if current != nil && current.ID == target.ID {
			updated = cust
			return nil
		}
		if current != nil {
			fromEntityID = current.ID
		}
		changed = true

		if err := s.requireNoCrossEntityInvoicing(txCtx, beService, cust.ID, target.ID); err != nil {
			return err
		}
		if err := s.requireNoActiveCheckout(txCtx, cust.ID); err != nil {
			return err
		}
		if err := s.moveDraftInvoices(txCtx, cust.ID, target.ID); err != nil {
			return err
		}

		updated = customer.NewCustomerBuilder(cust).
			WithBillingEntityID(lo.ToPtr(target.ID)).
			WithoutMetadataKeys(gatewayCustomerIDMetadataKeys...).
			Build()
		writeCtx := activity.WithAction(txCtx, updated.ID, activity.CustomerBillingEntityChanged)
		if err := s.CustomerRepo.UpdateBillingEntity(writeCtx, updated); err != nil {
			return err
		}

		if req.ReassignTaxRates {
			return s.reassignTaxRates(txCtx, updated.ID, target.ID)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	if changed {
		s.Logger.Info(ctx, "customer billing entity changed",
			"customer_id", updated.ID,
			"from_billing_entity_id", fromEntityID,
			"to_billing_entity_id", lo.FromPtr(updated.BillingEntityID))
		s.publishSystemEvent(ctx, types.WebhookEventCustomerUpdated, updated.ID)
	}

	return &dto.CustomerResponse{Customer: updated}, nil
}

// gatewayCustomerIDMetadataKeys are the provider customer ids cached on the customer. They
// belong to the old entity's connections, so the new entity's sync must resolve or create its own.
var gatewayCustomerIDMetadataKeys = []string{
	"stripe_customer_id",
	"razorpay_customer_id",
	"chargebee_customer_id",
	"nomod_customer_id",
	"quickbooks_customer_id",
}

func customerBillingEntityLockKey(ctx context.Context, customerID string) string {
	return fmt.Sprintf("customer_billing_entity:%s:%s:%s", types.GetTenantID(ctx), types.GetEnvironmentID(ctx), customerID)
}

// requireNoCrossEntityInvoicing keeps the invariant that customers billed together share one
// billing entity: every customer linked through a live subscription (invoicing customer or
// grouped-invoicing parent/child) must already belong to the target entity.
func (s *customerService) requireNoCrossEntityInvoicing(ctx context.Context, beService *billingEntityService, customerID, targetEntityID string) error {
	liveStatuses := lo.Without(types.AllSubscriptionStatuses(), types.SubscriptionStatusCancelled)

	owned, err := s.SubRepo.ListAll(ctx, &types.SubscriptionFilter{
		QueryFilter:        types.NewNoLimitQueryFilter(),
		CustomerID:         customerID,
		SubscriptionStatus: liveStatuses,
	})
	if err != nil {
		return err
	}
	invoiced, err := s.SubRepo.ListAll(ctx, &types.SubscriptionFilter{
		QueryFilter:          types.NewNoLimitQueryFilter(),
		InvoicingCustomerIDs: []string{customerID},
		SubscriptionStatus:   liveStatuses,
	})
	if err != nil {
		return err
	}

	parentIDs := lo.Uniq(lo.FilterMap(owned, func(sub *subscription.Subscription, _ int) (string, bool) {
		id := lo.FromPtr(sub.ParentSubscriptionID)
		return id, id != ""
	}))
	parents := make([]*subscription.Subscription, 0, len(parentIDs))
	if len(parentIDs) > 0 {
		parents, err = s.SubRepo.ListAll(ctx, &types.SubscriptionFilter{
			QueryFilter:        types.NewNoLimitQueryFilter(),
			SubscriptionIDs:    parentIDs,
			SubscriptionStatus: liveStatuses,
		})
		if err != nil {
			return err
		}
	}
	children := make([]*subscription.Subscription, 0)
	if len(owned) > 0 {
		children, err = s.SubRepo.ListAll(ctx, &types.SubscriptionFilter{
			QueryFilter:           types.NewNoLimitQueryFilter(),
			ParentSubscriptionIDs: lo.Map(owned, func(sub *subscription.Subscription, _ int) string { return sub.ID }),
			SubscriptionStatus:    liveStatuses,
		})
		if err != nil {
			return err
		}
	}

	linked := make([]string, 0)
	for _, sub := range owned {
		if other := lo.FromPtr(sub.InvoicingCustomerID); other != "" && other != customerID {
			linked = append(linked, other)
		}
	}
	for _, sub := range lo.Flatten([][]*subscription.Subscription{invoiced, parents, children}) {
		if sub.CustomerID != customerID {
			linked = append(linked, sub.CustomerID)
		}
	}

	conflicts := make([]string, 0)
	for _, otherID := range lo.Uniq(linked) {
		other, err := s.CustomerRepo.Get(ctx, otherID)
		if err != nil {
			return err
		}
		entity, err := beService.EffectiveEntity(ctx, other)
		if err != nil {
			return err
		}
		if entity == nil || entity.ID != targetEntityID {
			conflicts = append(conflicts, otherID)
		}
	}
	if len(conflicts) > 0 {
		return ierr.NewErrorf("customer %s shares subscriptions with customers in another billing entity", customerID).
			WithHintf("Customer is linked by subscription invoicing to %s; move them together or unlink them first", strings.Join(conflicts, ", ")).
			WithReportableDetails(map[string]any{"customer_id": customerID, "linked_customer_ids": conflicts}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// requireNoActiveCheckout blocks the move while a checkout is open: it is paid through the old
// entity's gateway and completes against invoices that would otherwise switch entity mid-flight.
func (s *customerService) requireNoActiveCheckout(ctx context.Context, customerID string) error {
	count, err := s.CheckoutSessionRepo.Count(ctx, &types.CheckoutSessionFilter{
		QueryFilter:      types.NewNoLimitQueryFilter(),
		CustomerIDs:      []string{customerID},
		CheckoutStatuses: types.ActiveCheckoutStatuses(),
	})
	if err != nil {
		return err
	}
	if count > 0 {
		return ierr.NewErrorf("customer %s has an open checkout session", customerID).
			WithHint("Wait for the customer's open checkout sessions to complete or expire, then change the billing entity").
			WithReportableDetails(map[string]any{"customer_id": customerID, "open_checkout_sessions": count}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// moveDraftInvoices re-points drafts that have not been numbered or snapshotted yet; each is
// locked and re-checked so a concurrent finalize keeps the entity it numbered under.
func (s *customerService) moveDraftInvoices(ctx context.Context, customerID, targetEntityID string) error {
	filter := types.NewNoLimitInvoiceFilter()
	filter.CustomerID = customerID
	filter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusDraft}
	drafts, err := s.InvoiceRepo.List(ctx, filter)
	if err != nil {
		return err
	}
	for _, d := range drafts {
		inv, err := s.InvoiceRepo.GetForUpdate(ctx, d.ID)
		if err != nil {
			return err
		}
		if inv.InvoiceStatus != types.InvoiceStatusDraft || inv.BillingEntity != nil || inv.InvoiceNumber != nil {
			continue
		}
		if lo.FromPtr(inv.BillingEntityID) == targetEntityID {
			continue
		}
		moved := invoice.NewInvoiceBuilder(inv).WithBillingEntityID(lo.ToPtr(targetEntityID)).Build()
		if err := s.InvoiceRepo.Update(ctx, moved); err != nil {
			return err
		}
	}
	return nil
}

func (s *customerService) reassignTaxRates(ctx context.Context, customerID, targetEntityID string) error {
	taxService := NewTaxService(s.ServiceParams)

	existingFilter := types.NewNoLimitTaxAssociationFilter()
	existingFilter.EntityType = types.TaxRateEntityTypeCustomer
	existingFilter.EntityID = customerID
	existing, err := taxService.ListTaxAssociations(ctx, existingFilter)
	if err != nil {
		return err
	}
	for _, assoc := range existing.Items {
		if err := taxService.DeleteTaxAssociation(ctx, assoc.ID); err != nil {
			return err
		}
	}

	defaultsFilter := types.NewNoLimitTaxAssociationFilter()
	defaultsFilter.EntityType = types.TaxRateEntityTypeBillingEntity
	defaultsFilter.EntityID = targetEntityID
	defaultsFilter.AutoApply = lo.ToPtr(true)
	defaults, err := taxService.ListTaxAssociations(ctx, defaultsFilter)
	if err != nil {
		return err
	}
	return taxService.LinkTaxRatesToEntity(ctx, dto.LinkTaxRateToEntityRequest{
		EntityType:              types.TaxRateEntityTypeCustomer,
		EntityID:                customerID,
		ExistingTaxAssociations: defaults.Items,
	})
}
