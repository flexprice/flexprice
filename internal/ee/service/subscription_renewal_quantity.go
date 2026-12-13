package service

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

func billedRenewalQuantityPredecessor(
	item *subscription.SubscriptionLineItem,
	billedByID map[string]*invoice.InvoiceLineItem,
	versionsByID map[string]*subscription.SubscriptionLineItem,
	boundary time.Time,
) string {
	if item.StartDate.After(boundary) || (!item.EndDate.IsZero() && !item.EndDate.After(boundary)) ||
		item.InvoiceCadence != types.InvoiceCadenceAdvance || item.PriceType != types.PRICE_TYPE_FIXED {
		return ""
	}

	// Consecutive quantity changes create successive versions of the same price.
	// Only the version effective at the renewal boundary settles against the billed one.
	version := item
	for range len(versionsByID) {
		if version.PredecessorLineItemID == nil {
			break
		}
		id := *version.PredecessorLineItemID
		billed := billedByID[id]
		if billed != nil && billed.BillingInstalmentID == nil && billed.PeriodStart != nil &&
			billed.PeriodStart.Equal(boundary) && lo.FromPtr(billed.PriceID) == item.PriceID {
			return id
		}
		predecessor := versionsByID[id]
		if predecessor == nil || predecessor.PriceID != item.PriceID || predecessor.StartDate.After(version.StartDate) {
			break
		}
		version = predecessor
	}
	return ""
}

// A quantity version can already have been prorated for the closing cycle.
// If the renewal billed a predecessor for the next period, settle that difference using
// the renewal's prices, discounts and currency just as a scheduled plan change does.
func (s *subscriptionService) settleRenewalQuantityChanges(
	ctx context.Context,
	sub *subscription.Subscription,
	closingStart, boundary time.Time,
) ([]dto.ChangedInvoice, error) {
	ctx = types.WithForceWriter(ctx)
	renewal, err := findRenewalInvoice(ctx, s.InvoiceRepo, sub.ID, boundary)
	if err != nil || renewal == nil || renewal.PeriodStart == nil || renewal.PeriodEnd == nil ||
		renewal.InvoiceStatus == types.InvoiceStatusVoided || renewalInvoiceNeedsCompute(renewal) {
		return nil, err
	}

	lines, err := s.InvoiceLineItemRepo.ListByInvoiceID(ctx, renewal.ID)
	if err != nil {
		return nil, err
	}
	billedByID := make(map[string]*invoice.InvoiceLineItem, len(lines))
	billedSubscriptionIDs := make(map[string]bool)
	for _, line := range lines {
		if id := lo.FromPtr(line.SubscriptionLineItemID); id != "" {
			billedByID[id] = line
			billedSubscriptionIDs[lo.FromPtrOr(line.SubscriptionID, sub.ID)] = true
		}
	}
	incomingIDs, outgoingIDs := make(map[string]bool), make(map[string]bool)
	children, err := getGroupedInvoicingChildren(ctx, s.ServiceParams, sub, false)
	if err != nil {
		return nil, err
	}
	filter := types.NewNoLimitSubscriptionLineItemFilter()
	for _, member := range append([]*subscription.Subscription{sub}, children...) {
		if billedSubscriptionIDs[member.ID] && (member.EndDate == nil || boundary.Before(*member.EndDate)) {
			filter.SubscriptionIDs = append(filter.SubscriptionIDs, member.ID)
		}
	}
	if len(filter.SubscriptionIDs) == 0 {
		return nil, nil
	}
	filter.ActiveFilter = true
	filter.CurrentPeriodStart = &closingStart
	items, err := s.SubscriptionLineItemRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	versionsByID := lo.KeyBy(items, func(item *subscription.SubscriptionLineItem) string { return item.ID })
	for _, item := range items {
		if predecessor := billedRenewalQuantityPredecessor(item, billedByID, versionsByID, boundary); predecessor != "" {
			incomingIDs[item.ID] = true
			outgoingIDs[predecessor] = true
		}
	}
	if len(incomingIDs) == 0 {
		return nil, nil
	}

	quoteSub := *sub
	changed, _, err := s.settleRenewalReplacements(ctx, &quoteSub, renewal, incomingIDs, outgoingIDs,
		"renewal_quantity_change_"+renewal.ID, "Quantity change from the renewal date")
	return changed, err
}
