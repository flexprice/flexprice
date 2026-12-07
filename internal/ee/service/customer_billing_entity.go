package service

import (
	"context"
	"fmt"
	"sort"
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

const savedPaymentMethodsWarning = "Payment methods saved with the previous billing entity's payment provider are not carried over; add a payment method under the new entity before the next automatic charge."

// gatewayCustomerIDMetadataKeys are the provider customer ids cached on the customer. They
// belong to the old entity's connections, so the new entity's sync must resolve or create its own.
var gatewayCustomerIDMetadataKeys = []string{
	"stripe_customer_id",
	"razorpay_customer_id",
	"chargebee_customer_id",
	"nomod_customer_id",
	"quickbooks_customer_id",
}

// ChangeBillingEntity corrects the billing entity of a customer. Its grouped-invoicing children
// and every draft invoice move with it so they finalize under the new entity; finalized, voided
// and skipped invoices keep the entity, snapshot and number they were issued with.
func (s *customerService) ChangeBillingEntity(ctx context.Context, id string, req dto.ChangeCustomerBillingEntityRequest) (*dto.ChangeCustomerBillingEntityResponse, error) {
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

	resp := &dto.ChangeCustomerBillingEntityResponse{
		DryRun:            req.DryRun,
		ToBillingEntityID: req.BillingEntityID,
		ChildCustomerIDs:  []string{},
		Warnings:          []string{},
	}
	var moved []*customer.Customer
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
		resp.Customer = &dto.CustomerResponse{Customer: cust}
		if current != nil {
			resp.FromBillingEntityID = current.ID
		}
		if current != nil && current.ID == target.ID {
			return nil
		}

		group, err := s.billingGroupToMove(txCtx, beService, cust, target.ID)
		if err != nil {
			return err
		}
		for _, member := range group[1:] {
			if err := s.DB.LockWithWait(txCtx, postgres.LockRequest{Key: customerBillingEntityLockKey(txCtx, member.ID)}); err != nil {
				return err
			}
		}
		for _, member := range group {
			if err := s.requireNoActiveCheckout(txCtx, member.ID); err != nil {
				return err
			}
		}

		for _, member := range group {
			count, err := s.moveDraftInvoices(txCtx, member.ID, target.ID, req.DryRun)
			if err != nil {
				return err
			}
			resp.MovedDraftInvoiceCount += count

			updated := customer.NewCustomerBuilder(member).
				WithBillingEntityID(lo.ToPtr(target.ID)).
				WithoutMetadataKeys(gatewayCustomerIDMetadataKeys...).
				Build()
			moved = append(moved, updated)
			if req.DryRun {
				continue
			}
			writeCtx := activity.WithAction(txCtx, updated.ID, activity.CustomerBillingEntityChanged)
			if err := s.CustomerRepo.UpdateBillingEntity(writeCtx, updated); err != nil {
				return err
			}
			if req.ReassignTaxRates {
				if err := s.reassignTaxRates(txCtx, updated.ID, target.ID); err != nil {
					return err
				}
			}
		}

		resp.Changed = true
		resp.Customer = &dto.CustomerResponse{Customer: moved[0]}
		resp.ChildCustomerIDs = lo.Map(moved[1:], func(c *customer.Customer, _ int) string { return c.ID })
		resp.Warnings = append(resp.Warnings, savedPaymentMethodsWarning)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if req.DryRun {
		return resp, nil
	}

	syncService := &integrationSyncService{ServiceParams: s.ServiceParams}
	for _, member := range moved {
		s.Logger.Info(ctx, "customer billing entity changed",
			"customer_id", member.ID,
			"moved_with_customer_id", lo.Ternary(member.ID == id, "", id),
			"from_billing_entity_id", resp.FromBillingEntityID,
			"to_billing_entity_id", resp.ToBillingEntityID)
		s.publishSystemEvent(ctx, types.WebhookEventCustomerUpdated, member.ID)
		// Providers that do not create the customer on first invoice or payment need it pushed
		// to the new entity's connections now.
		if err := syncService.syncCustomer(ctx, member.ID); err != nil {
			s.Logger.Error(ctx, "failed to sync customer to the new billing entity's connections",
				"customer_id", member.ID,
				"billing_entity_id", resp.ToBillingEntityID,
				"error", err)
		}
	}

	return resp, nil
}

func customerBillingEntityLockKey(ctx context.Context, customerID string) string {
	return fmt.Sprintf("customer_billing_entity:%s:%s:%s", types.GetTenantID(ctx), types.GetEnvironmentID(ctx), customerID)
}

// billingGroupToMove returns the customer followed by every grouped-invoicing child (direct or
// nested) not yet in the target entity, keeping the invariant that customers billed together
// share one billing entity. It rejects a customer billed through a parent outside the target,
// and a child that is also billed through another parent that would stay behind.
func (s *customerService) billingGroupToMove(ctx context.Context, beService *billingEntityService, root *customer.Customer, targetEntityID string) ([]*customer.Customer, error) {
	inTarget := func(customerID string) (bool, error) {
		c, err := s.CustomerRepo.Get(ctx, customerID)
		if err != nil {
			return false, err
		}
		entity, err := beService.EffectiveEntity(ctx, c)
		if err != nil {
			return false, err
		}
		return entity != nil && entity.ID == targetEntityID, nil
	}

	rootParents, err := s.billingParents(ctx, root.ID)
	if err != nil {
		return nil, err
	}
	parentsElsewhere := make([]string, 0)
	for _, parentID := range rootParents {
		ok, err := inTarget(parentID)
		if err != nil {
			return nil, err
		}
		if !ok {
			parentsElsewhere = append(parentsElsewhere, parentID)
		}
	}
	if len(parentsElsewhere) > 0 {
		return nil, ierr.NewErrorf("customer %s is billed through parent customers in another billing entity", root.ID).
			WithHintf("Customer is billed through %s; change the parent customer's billing entity instead", strings.Join(parentsElsewhere, ", ")).
			WithReportableDetails(map[string]any{"customer_id": root.ID, "parent_customer_ids": parentsElsewhere}).
			Mark(ierr.ErrValidation)
	}

	group := []*customer.Customer{root}
	seen := map[string]bool{root.ID: true}
	for queue := []string{root.ID}; len(queue) > 0; queue = queue[1:] {
		children, err := s.billingChildren(ctx, queue[0])
		if err != nil {
			return nil, err
		}
		for _, childID := range children {
			if seen[childID] {
				continue
			}
			seen[childID] = true
			ok, err := inTarget(childID)
			if err != nil {
				return nil, err
			}
			if ok {
				continue
			}
			child, err := s.CustomerRepo.Get(ctx, childID)
			if err != nil {
				return nil, err
			}
			group = append(group, child)
			queue = append(queue, childID)
		}
	}

	moving := lo.SliceToMap(group, func(c *customer.Customer) (string, bool) { return c.ID, true })
	conflicts := make([]string, 0)
	for _, member := range group[1:] {
		parents, err := s.billingParents(ctx, member.ID)
		if err != nil {
			return nil, err
		}
		for _, parentID := range parents {
			if moving[parentID] {
				continue
			}
			ok, err := inTarget(parentID)
			if err != nil {
				return nil, err
			}
			if !ok {
				conflicts = append(conflicts, fmt.Sprintf("%s (also billed through %s)", member.ID, parentID))
			}
		}
	}
	if len(conflicts) > 0 {
		sort.Strings(conflicts)
		return nil, ierr.NewErrorf("customer %s has children also billed through parents in another billing entity", root.ID).
			WithHintf("Moving these children would split their other billing group: %s. Unlink them or move those parents first", strings.Join(conflicts, ", ")).
			WithReportableDetails(map[string]any{"customer_id": root.ID, "conflicts": conflicts}).
			Mark(ierr.ErrValidation)
	}
	return group, nil
}

func liveSubscriptionStatuses() []types.SubscriptionStatus {
	return lo.Without(types.AllSubscriptionStatuses(), types.SubscriptionStatusCancelled)
}

// billingParents returns the other customers that bill this customer's live subscriptions,
// through invoicing_customer_id or a grouped-invoicing parent subscription. Inherited
// subscriptions are not invoiced to the child, so they do not tie the two entities together.
func (s *customerService) billingParents(ctx context.Context, customerID string) ([]string, error) {
	owned, err := s.SubRepo.ListAll(ctx, &types.SubscriptionFilter{
		QueryFilter:        types.NewNoLimitQueryFilter(),
		CustomerID:         customerID,
		SubscriptionStatus: liveSubscriptionStatuses(),
	})
	if err != nil {
		return nil, err
	}

	parentIDs := make([]string, 0)
	parentSubIDs := make([]string, 0)
	for _, sub := range owned {
		if sub.SubscriptionType == types.SubscriptionTypeInherited {
			continue
		}
		if other := lo.FromPtr(sub.InvoicingCustomerID); other != "" {
			parentIDs = append(parentIDs, other)
		}
		if parentSub := lo.FromPtr(sub.ParentSubscriptionID); parentSub != "" {
			parentSubIDs = append(parentSubIDs, parentSub)
		}
	}
	if len(parentSubIDs) > 0 {
		parents, err := s.SubRepo.ListAll(ctx, &types.SubscriptionFilter{
			QueryFilter:        types.NewNoLimitQueryFilter(),
			SubscriptionIDs:    lo.Uniq(parentSubIDs),
			SubscriptionStatus: liveSubscriptionStatuses(),
		})
		if err != nil {
			return nil, err
		}
		parentIDs = append(parentIDs, lo.Map(parents, func(sub *subscription.Subscription, _ int) string { return sub.CustomerID })...)
	}
	return lo.Without(lo.Uniq(parentIDs), customerID), nil
}

// billingChildren returns the other customers whose live subscriptions this customer bills,
// through invoicing_customer_id or a grouped-invoicing parent subscription.
func (s *customerService) billingChildren(ctx context.Context, customerID string) ([]string, error) {
	invoiced, err := s.SubRepo.ListAll(ctx, &types.SubscriptionFilter{
		QueryFilter:          types.NewNoLimitQueryFilter(),
		InvoicingCustomerIDs: []string{customerID},
		SubscriptionStatus:   liveSubscriptionStatuses(),
	})
	if err != nil {
		return nil, err
	}
	owned, err := s.SubRepo.ListAll(ctx, &types.SubscriptionFilter{
		QueryFilter:        types.NewNoLimitQueryFilter(),
		CustomerID:         customerID,
		SubscriptionStatus: liveSubscriptionStatuses(),
	})
	if err != nil {
		return nil, err
	}
	grouped := make([]*subscription.Subscription, 0)
	if len(owned) > 0 {
		grouped, err = s.SubRepo.ListAll(ctx, &types.SubscriptionFilter{
			QueryFilter:           types.NewNoLimitQueryFilter(),
			ParentSubscriptionIDs: lo.Map(owned, func(sub *subscription.Subscription, _ int) string { return sub.ID }),
			SubscriptionStatus:    liveSubscriptionStatuses(),
		})
		if err != nil {
			return nil, err
		}
	}
	billed := lo.Reject(append(invoiced, grouped...), func(sub *subscription.Subscription, _ int) bool {
		return sub.SubscriptionType == types.SubscriptionTypeInherited
	})
	childIDs := lo.Map(billed, func(sub *subscription.Subscription, _ int) string { return sub.CustomerID })
	return lo.Without(lo.Uniq(childIDs), customerID), nil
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
// locked and re-checked so a concurrent finalize keeps the entity it numbered under. A dry run
// only counts them.
func (s *customerService) moveDraftInvoices(ctx context.Context, customerID, targetEntityID string, dryRun bool) (int, error) {
	filter := types.NewNoLimitInvoiceFilter()
	filter.CustomerID = customerID
	filter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusDraft}
	drafts, err := s.InvoiceRepo.List(ctx, filter)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, d := range drafts {
		inv, err := s.InvoiceRepo.GetForUpdate(ctx, d.ID)
		if err != nil {
			return 0, err
		}
		if inv.InvoiceStatus != types.InvoiceStatusDraft || inv.BillingEntity != nil || inv.InvoiceNumber != nil {
			continue
		}
		if lo.FromPtr(inv.BillingEntityID) == targetEntityID {
			continue
		}
		count++
		if dryRun {
			continue
		}
		moved := invoice.NewInvoiceBuilder(inv).WithBillingEntityID(lo.ToPtr(targetEntityID)).Build()
		if err := s.InvoiceRepo.Update(ctx, moved); err != nil {
			return 0, err
		}
	}
	return count, nil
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
