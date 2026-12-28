package service

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// validateAddToGroupedInvoicing checks all constraints required before a child subscription
// can be attached to a parent for grouped invoicing. It performs no writes.
func (s *subscriptionService) validateAddToGroupedInvoicing(
	ctx context.Context,
	parentSub *subscription.Subscription,
	child *subscription.Subscription,
) error {
	if err := parentSub.PricingMode.RequireManual(types.ManualHierarchy); err != nil {
		return err
	}
	if err := child.PricingMode.RequireManual(types.ManualHierarchy); err != nil {
		return err
	}

	// 1. child must be standalone
	if child.SubscriptionType != types.SubscriptionTypeStandalone {
		return ierr.NewError("child subscription must be standalone").
			WithHint("Only standalone subscriptions can be added to grouped invoicing").
			WithReportableDetails(map[string]any{
				"child_subscription_id":   child.ID,
				"child_subscription_type": child.SubscriptionType,
			}).
			Mark(ierr.ErrValidation)
	}

	// 2. child status must be active or trialing
	if child.SubscriptionStatus != types.SubscriptionStatusActive &&
		child.SubscriptionStatus != types.SubscriptionStatusTrialing {
		return ierr.NewError("child subscription must be active or trialing").
			WithHint("Only active or trialing subscriptions can be added to grouped invoicing").
			WithReportableDetails(map[string]any{
				"child_subscription_id":     child.ID,
				"child_subscription_status": child.SubscriptionStatus,
			}).
			Mark(ierr.ErrValidation)
	}

	// 3. child must not already have a parent
	if child.ParentSubscriptionID != nil {
		return ierr.NewError("child subscription already has a parent").
			WithHint("Subscription is already attached to a parent; detach it first").
			WithReportableDetails(map[string]any{
				"child_subscription_id": child.ID,
				"current_parent_sub_id": *child.ParentSubscriptionID,
			}).
			Mark(ierr.ErrValidation)
	}

	// 4. parent must have type "parent" or "standalone" (standalone will be promoted to parent)
	if parentSub.SubscriptionType != types.SubscriptionTypeParent &&
		parentSub.SubscriptionType != types.SubscriptionTypeStandalone {
		return ierr.NewError("parent subscription must have type 'parent' or 'standalone'").
			WithHint("Only parent or standalone subscriptions can act as a grouped invoicing parent; standalone subscriptions are automatically promoted").
			WithReportableDetails(map[string]any{
				"parent_subscription_id":   parentSub.ID,
				"parent_subscription_type": parentSub.SubscriptionType,
			}).
			Mark(ierr.ErrValidation)
	}

	// 5. parent status must be active or trialing
	if parentSub.SubscriptionStatus != types.SubscriptionStatusActive &&
		parentSub.SubscriptionStatus != types.SubscriptionStatusTrialing {
		return ierr.NewError("parent subscription must be active or trialing").
			WithHint("Only active or trialing parent subscriptions can accept grouped invoicing children").
			WithReportableDetails(map[string]any{
				"parent_subscription_id":     parentSub.ID,
				"parent_subscription_status": parentSub.SubscriptionStatus,
			}).
			Mark(ierr.ErrValidation)
	}

	// 6. billing periods must match
	if child.BillingPeriod != parentSub.BillingPeriod {
		return ierr.NewError("billing period mismatch between child and parent subscriptions").
			WithHint("Child and parent subscriptions must have the same billing period").
			WithReportableDetails(map[string]any{
				"child_billing_period":  child.BillingPeriod,
				"parent_billing_period": parentSub.BillingPeriod,
			}).
			Mark(ierr.ErrValidation)
	}

	// 7. billing period counts must match
	if child.BillingPeriodCount != parentSub.BillingPeriodCount {
		return ierr.NewError("billing period count mismatch between child and parent subscriptions").
			WithHint("Child and parent subscriptions must have the same billing period count").
			WithReportableDetails(map[string]any{
				"child_billing_period_count":  child.BillingPeriodCount,
				"parent_billing_period_count": parentSub.BillingPeriodCount,
			}).
			Mark(ierr.ErrValidation)
	}

	// 8. billing anchors must share the same day-of-month, hour, minute, and second (DD:HH:MM:SS).
	// Year and month are zeroed on both sides before comparing so that a child added in a later
	// month is accepted as long as its intra-cycle cadence aligns with the parent's.
	billingAnchorKey := func(t time.Time) time.Time {
		return time.Date(0, 1, t.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.UTC)
	}
	if !billingAnchorKey(child.BillingAnchor).Equal(billingAnchorKey(parentSub.BillingAnchor)) {
		return ierr.NewError("billing anchor mismatch between child and parent subscriptions").
			WithHint("Child and parent subscriptions must share the same day-of-month and time-of-day billing anchor").
			WithReportableDetails(map[string]any{
				"child_billing_anchor":  child.BillingAnchor,
				"parent_billing_anchor": parentSub.BillingAnchor,
			}).
			Mark(ierr.ErrValidation)
	}

	// 9. currencies must match — grouped invoicing merges line items into a single invoice
	if child.Currency != parentSub.Currency {
		return ierr.NewError("currency mismatch between child and parent subscriptions").
			WithHint("Child and parent subscriptions must use the same currency for grouped invoicing").
			WithReportableDetails(map[string]any{
				"child_subscription_id":  child.ID,
				"child_currency":         child.Currency,
				"parent_subscription_id": parentSub.ID,
				"parent_currency":        parentSub.Currency,
			}).
			Mark(ierr.ErrValidation)
	}

	// 10. child start date must be >= parent start date
	if child.StartDate.Before(parentSub.StartDate) {
		return ierr.NewError("child subscription start date is before parent subscription start date").
			WithHint("Child subscription cannot start before its parent").
			WithReportableDetails(map[string]any{
				"child_start_date":  child.StartDate,
				"parent_start_date": parentSub.StartDate,
			}).
			Mark(ierr.ErrValidation)
	}

	// 11. both must be invoiced by Flexprice, or neither
	if child.SkipsInvoicing() != parentSub.SkipsInvoicing() {
		return ierr.NewError("skip_invoicing mismatch between child and parent subscriptions").
			WithHint("A subscription invoiced outside Flexprice can only be grouped with others invoiced outside Flexprice").
			WithReportableDetails(map[string]any{
				"child_subscription_id":  child.ID,
				"parent_subscription_id": parentSub.ID,
			}).
			Mark(ierr.ErrValidation)
	}

	// 12. child and parent customers must share a billing entity
	return requireSameBillingEntity(ctx, s.ServiceParams, child.CustomerID, parentSub.CustomerID)
}

// addToGroupedInvoicing fetches the child by ID, validates all constraints, then persists the
// type and parent-link changes.
//
// Timing note: addition takes effect at the next billing period boundary. For the current period
// any advance charges on the child have already been invoiced independently; only usage accrued
// after the period rolls over will appear on the consolidated parent invoice.
func (s *subscriptionService) addToGroupedInvoicing(
	ctx context.Context,
	parentSub *subscription.Subscription,
	childSubID string,
) error {
	child, err := s.SubRepo.Get(ctx, childSubID)
	if err != nil {
		return err
	}

	if err := s.validateAddToGroupedInvoicing(ctx, parentSub, child); err != nil {
		return err
	}

	// Promote standalone parent to parent type on first child attachment
	if parentSub.SubscriptionType == types.SubscriptionTypeStandalone {
		parentSub.SubscriptionType = types.SubscriptionTypeParent
		if err := s.SubRepo.Update(ctx, parentSub); err != nil {
			return err
		}
	}

	child.SubscriptionType = types.SubscriptionTypeGroupedInvoicing
	child.ParentSubscriptionID = lo.ToPtr(parentSub.ID)

	return s.SubRepo.Update(ctx, child)
}

// removeFromGroupedInvoicing fetches the child, verifies it is currently grouped_invoicing,
// resets it to standalone and clears the parent link.
//
// Timing note: removal applies to the entire current billing period. The child's invoice for the
// full current period (all usage and charges) will be raised directly against the child customer,
// regardless of when during the period the removal occurred.
func (s *subscriptionService) removeFromGroupedInvoicing(
	ctx context.Context,
	childSubID string,
) error {
	child, err := s.SubRepo.Get(ctx, childSubID)
	if err != nil {
		return err
	}

	if child.SubscriptionType != types.SubscriptionTypeGroupedInvoicing {
		return ierr.NewError("subscription is not of type grouped_invoicing").
			WithHint("Only grouped_invoicing subscriptions can be removed from grouped invoicing").
			WithReportableDetails(map[string]any{
				"subscription_id":   child.ID,
				"subscription_type": child.SubscriptionType,
			}).
			Mark(ierr.ErrValidation)
	}

	child.SubscriptionType = types.SubscriptionTypeStandalone
	child.ParentSubscriptionID = nil

	return s.SubRepo.Update(ctx, child)
}

// validateAddToGroupedInvoicingDryRun fetches the child and runs all constraints without
// writing anything to the database.
func (s *subscriptionService) validateAddToGroupedInvoicingDryRun(
	ctx context.Context,
	parentSub *subscription.Subscription,
	childSubID string,
) error {
	child, err := s.SubRepo.Get(ctx, childSubID)
	if err != nil {
		return err
	}

	return s.validateAddToGroupedInvoicing(ctx, parentSub, child)
}

// validateRemoveFromGroupedInvoicingDryRun fetches the child and verifies it is of type
// grouped_invoicing, without writing anything.
func (s *subscriptionService) validateRemoveFromGroupedInvoicingDryRun(
	ctx context.Context,
	childSubID string,
) error {
	child, err := s.SubRepo.Get(ctx, childSubID)
	if err != nil {
		return err
	}

	if child.SubscriptionType != types.SubscriptionTypeGroupedInvoicing {
		return ierr.NewError("subscription is not of type grouped_invoicing").
			WithHint("Only grouped_invoicing subscriptions can be removed from grouped invoicing").
			WithReportableDetails(map[string]any{
				"subscription_id":   child.ID,
				"subscription_type": child.SubscriptionType,
			}).
			Mark(ierr.ErrValidation)
	}

	return nil
}

// getGroupedInvoicingChildren returns the children whose charges belong on this parent's invoice.
// Empty for any subscription that is not a parent.
func getGroupedInvoicingChildren(
	ctx context.Context,
	sp ServiceParams,
	parent *subscription.Subscription,
	withLineItems bool,
) ([]*subscription.Subscription, error) {
	if parent.SubscriptionType != types.SubscriptionTypeParent {
		return nil, nil
	}

	filter := types.NewNoLimitSubscriptionFilter()
	filter.QueryFilter.Status = lo.ToPtr(types.StatusPublished)
	filter.ParentSubscriptionIDs = []string{parent.ID}
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeGroupedInvoicing}
	filter.SubscriptionStatus = []types.SubscriptionStatus{
		types.SubscriptionStatusActive,
		types.SubscriptionStatusTrialing,
	}

	// A draft parent is only ever invoiced by the checkout pricing pass, and its inline children
	// are draft too, so they belong on the amount the customer is asked to pay.
	if parent.SubscriptionStatus == types.SubscriptionStatusDraft {
		filter.SubscriptionStatus = append(filter.SubscriptionStatus, types.SubscriptionStatusDraft)
	}

	// A cancelled parent's final invoice still carries the children cancelled with it.
	parentEnd := subscriptionEndDate(parent)
	if parent.SubscriptionStatus == types.SubscriptionStatusCancelled && parentEnd != nil {
		filter.SubscriptionStatus = append(filter.SubscriptionStatus, types.SubscriptionStatusCancelled)
	}

	filter.WithLineItems = withLineItems

	children, err := sp.SubRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	return lo.Filter(children, func(child *subscription.Subscription, _ int) bool {
		return child.SubscriptionStatus != types.SubscriptionStatusCancelled ||
			(parentEnd != nil && child.EndDate != nil && child.EndDate.Equal(*parentEnd))
	}), nil
}

// subscriptionEndDate is when a cancelled subscription stops: its end date, else its scheduled cancel date.
func subscriptionEndDate(sub *subscription.Subscription) *time.Time {
	if sub.EndDate != nil {
		return sub.EndDate
	}
	return sub.CancelAt
}

// invoicingSubscription returns the subscription whose invoice carries sub's charges: the parent for a grouped child, else sub.
func invoicingSubscription(ctx context.Context, sp ServiceParams, sub *subscription.Subscription) (*subscription.Subscription, error) {
	if sub.SubscriptionType != types.SubscriptionTypeGroupedInvoicing || lo.FromPtr(sub.ParentSubscriptionID) == "" {
		return sub, nil
	}

	return sp.SubRepo.Get(ctx, *sub.ParentSubscriptionID)
}

// checkoutPayerID returns the customer who pays sub's checkout: the parent's invoicing customer for a grouped child, else sub's customer.
func checkoutPayerID(ctx context.Context, sp ServiceParams, sub *subscription.Subscription) (string, error) {
	invoicingSub, err := invoicingSubscription(ctx, sp, sub)
	if err != nil {
		return "", err
	}
	if invoicingSub == sub {
		return sub.CustomerID, nil
	}

	return invoicingSub.GetInvoicingCustomerID(), nil
}

// validateGroupedChangeTarget checks that target is the parent itself or one of its live grouped children.
func validateGroupedChangeTarget(parent, target *subscription.Subscription) error {
	isLive := func(sub *subscription.Subscription) bool {
		return sub.SubscriptionStatus == types.SubscriptionStatusActive ||
			sub.SubscriptionStatus == types.SubscriptionStatusTrialing
	}

	if parent.SubscriptionType != types.SubscriptionTypeParent || !isLive(parent) {
		return ierr.NewError("subscription must be an active or trialing parent").
			WithHint("Grouped invoicing action 'modify' runs on the parent subscription").
			WithReportableDetails(map[string]any{
				"parent_subscription_id":     parent.ID,
				"parent_subscription_type":   parent.SubscriptionType,
				"parent_subscription_status": parent.SubscriptionStatus,
			}).
			Mark(ierr.ErrValidation)
	}

	if target.ID == parent.ID {
		return nil
	}

	if target.SubscriptionType != types.SubscriptionTypeGroupedInvoicing ||
		lo.FromPtr(target.ParentSubscriptionID) != parent.ID || !isLive(target) {
		return ierr.NewError("subscription is not an active or trialing member of this group").
			WithHint("Each change must target the parent or one of its grouped invoicing children").
			WithReportableDetails(map[string]any{
				"parent_subscription_id": parent.ID,
				"subscription_id":        target.ID,
				"subscription_type":      target.SubscriptionType,
				"subscription_status":    target.SubscriptionStatus,
			}).
			Mark(ierr.ErrValidation)
	}

	return nil
}
