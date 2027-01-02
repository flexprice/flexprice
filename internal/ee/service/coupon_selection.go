package service

import (
	"context"
	"sort"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/coupon"
	ca "github.com/flexprice/flexprice/internal/domain/coupon_association"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// subscriptionCouponSelection is the split, deterministically-ordered set of active coupon
// associations for a group of subscriptions. Shared by analytics and billing.
type subscriptionCouponSelection struct {
	// SubLevel: associations with SubscriptionLineItemID == nil, keyed by SubscriptionID.
	SubLevel map[string][]*ca.CouponAssociation
	// LineLevel: associations with SubscriptionLineItemID != nil, keyed by SubscriptionLineItemID.
	LineLevel map[string][]*ca.CouponAssociation
	// SubLineItemIDToPriceID maps each subscription line item ID to its price ID (for callers
	// that key line-item coupons by price, e.g. invoice line items).
	SubLineItemIDToPriceID map[string]string
}

// splitAndOrderAssociations is the pure core: given subscriptions and their associations, keep
// those matching the predicate, split into sub-level vs line-level, and order each slice
// deterministically (StartDate, then ID) so compounding is stable.
//
// If filter is nil, all associations are accepted.
//
// subs[*].LineItems must be populated for SubLineItemIDToPriceID to be useful; callers needing
// price-keyed lookups must fetch subscriptions with their line items eager-loaded.
func splitAndOrderAssociations(
	subs []*subscription.Subscription,
	associations []*ca.CouponAssociation,
	filter func(*coupon.Coupon, *ca.CouponAssociation) bool,
) *subscriptionCouponSelection {
	sel := &subscriptionCouponSelection{
		SubLevel:               map[string][]*ca.CouponAssociation{},
		LineLevel:              map[string][]*ca.CouponAssociation{},
		SubLineItemIDToPriceID: map[string]string{},
	}
	for _, s := range subs {
		for _, li := range s.LineItems {
			if li.PriceID != "" {
				sel.SubLineItemIDToPriceID[li.ID] = li.PriceID
			}
		}
	}
	for _, a := range associations {
		if a == nil || a.Coupon == nil {
			continue
		}
		if filter != nil && !filter(a.Coupon, a) {
			continue
		}
		if a.SubscriptionLineItemID != nil {
			k := *a.SubscriptionLineItemID
			sel.LineLevel[k] = append(sel.LineLevel[k], a)
		} else {
			sel.SubLevel[a.SubscriptionID] = append(sel.SubLevel[a.SubscriptionID], a)
		}
	}
	order := func(m map[string][]*ca.CouponAssociation) {
		for _, v := range m {
			sort.SliceStable(v, func(i, j int) bool {
				if !v[i].StartDate.Equal(v[j].StartDate) {
					return v[i].StartDate.Before(v[j].StartDate)
				}
				return v[i].ID < v[j].ID
			})
		}
	}
	order(sel.SubLevel)
	order(sel.LineLevel)
	return sel
}

// listSubscriptionCoupons returns every coupon attached to subs, past and future, with repeated ones
// ended after their N periods. subs need their line items loaded.
func listSubscriptionCoupons(ctx context.Context, sp ServiceParams, subs []*subscription.Subscription) ([]*ca.CouponAssociation, error) {
	if len(subs) == 0 {
		return nil, nil
	}
	caFilter := types.NewNoLimitCouponAssociationFilter()
	for _, s := range subs {
		caFilter.SubscriptionIDs = append(caFilter.SubscriptionIDs, s.ID)
	}

	associations, err := sp.CouponAssociationRepo.List(ctx, caFilter)
	if err != nil {
		return nil, err
	}
	for _, s := range subs {
		if err := endRepeatedCoupons(s, s.LineItems, associations); err != nil {
			return nil, err
		}
	}
	return associations, nil
}

// selectSubscriptionCoupons returns the coupons attached to subs that cover any part of [start, end)
// and pass filter.
func selectSubscriptionCoupons(
	ctx context.Context, sp ServiceParams,
	subs []*subscription.Subscription, start, end time.Time,
	filter func(*coupon.Coupon, *ca.CouponAssociation) bool,
) (*subscriptionCouponSelection, error) {
	associations, err := listSubscriptionCoupons(ctx, sp, subs)
	if err != nil {
		return nil, err
	}

	covering := make([]*ca.CouponAssociation, 0, len(associations))
	for _, a := range associations {
		if a.Overlaps(start, end) {
			covering = append(covering, a)
		}
	}
	return splitAndOrderAssociations(subs, covering, filter), nil
}

// endRepeatedCoupons sets each of sub's repeated coupons to end after its N periods, so every reader
// stops at the same date even when the stored end date is missing or too late.
func endRepeatedCoupons(sub *subscription.Subscription, lineItems []*subscription.SubscriptionLineItem, associations []*ca.CouponAssociation) error {
	linesByID := make(map[string]*subscription.SubscriptionLineItem, len(lineItems))
	for _, li := range lineItems {
		linesByID[li.ID] = li
	}

	for _, a := range associations {
		if a == nil || a.Coupon == nil || a.SubscriptionID != sub.ID {
			continue
		}
		end, err := couponEndDate(a, sub, linesByID[lo.FromPtr(a.SubscriptionLineItemID)])
		if err != nil {
			return err
		}
		a.EndDate = end
	}
	return nil
}

// couponEndDate is when a coupon stops: its own end date or, if sooner, 1s before its Nth period ends.
// A line coupon counts the line's periods, any other the subscription's. e.g. "for 2" from 1 Jan on a
// monthly line billed quarterly → 28 Feb 23:59:59; on the quarterly subscription → 30 Jun 23:59:59.
func couponEndDate(a *ca.CouponAssociation, sub *subscription.Subscription, line *subscription.SubscriptionLineItem) (*time.Time, error) {
	periods := lo.FromPtr(a.Coupon.DurationInPeriods)
	if a.Coupon.Cadence != types.CouponCadenceRepeated || periods <= 0 {
		return a.EndDate, nil
	}

	start := a.StartDate
	if start.IsZero() {
		start = sub.StartDate
	}
	period, count, anchor := sub.BillingPeriod, sub.BillingPeriodCount, sub.BillingAnchor
	if line != nil && line.BillingPeriod != "" && line.BillingPeriod != types.BILLING_PERIOD_ONETIME {
		period, count = line.BillingPeriod, line.BillingPeriodCount
		start = types.LatestOf(start, line.StartDate)
		if types.IsLongerCadence(period, count, sub.BillingPeriod, sub.BillingPeriodCount) {
			anchor = longerItemAnchor(sub, line)
		}
	}
	if anchor.IsZero() {
		anchor = start
	}

	next := start
	for range periods {
		var err error
		next, err = types.NextBillingDate(&types.NextBillingDateParams{
			CurrentPeriodStart: next,
			BillingAnchor:      anchor,
			Unit:               max(count, 1),
			Period:             period,
			Timezone:           sub.Timezone,
		})
		if err != nil {
			return nil, err
		}
	}

	end := next.Add(-time.Second)
	if a.EndDate != nil && a.EndDate.Before(end) {
		return a.EndDate, nil
	}
	return &end, nil
}

// selectInvoiceCoupons returns the coupons for an invoice of subs[0], with the line coupons of all subs.
// A whole-subscription coupon must cover part of the cycle the invoice bills: the next one when
// billsNextCycle, its own period otherwise. e.g. the 1 Apr invoice (period Jan–Mar) → Apr–Jun when it
// has the Apr–Jun fee, Jan–Mar when it has only usage.
func selectInvoiceCoupons(
	ctx context.Context, sp ServiceParams,
	subs []*subscription.Subscription, periodStart, periodEnd time.Time, billsNextCycle bool,
) ([]dto.InvoiceCoupon, []dto.InvoiceLineItemCoupon, error) {
	sub := subs[0]
	cycleStart, cycleEnd := periodStart, periodEnd
	if billsNextCycle {
		var err error
		cycleStart = periodEnd
		cycleEnd, err = types.NextBillingDate(&types.NextBillingDateParams{
			CurrentPeriodStart:  cycleStart,
			BillingAnchor:       sub.BillingAnchor,
			Unit:                max(sub.BillingPeriodCount, 1),
			Period:              sub.BillingPeriod,
			SubscriptionEndDate: sub.EndDate,
			Timezone:            sub.Timezone,
		})
		if err != nil {
			return nil, nil, err
		}
	}

	associations, err := listSubscriptionCoupons(ctx, sp, subs)
	if err != nil {
		return nil, nil, err
	}
	sel := splitAndOrderAssociations(subs, associations, nil)

	invoiceCoupons := make([]dto.InvoiceCoupon, 0)
	for _, a := range sel.SubLevel[sub.ID] {
		if a.Overlaps(cycleStart, cycleEnd) {
			invoiceCoupons = append(invoiceCoupons, dto.InvoiceCoupon{CouponID: a.CouponID, CouponAssociationID: &a.ID, Association: a})
		}
	}

	lineItemCoupons := make([]dto.InvoiceLineItemCoupon, 0)
	for lineID, attached := range sel.LineLevel {
		priceID := sel.SubLineItemIDToPriceID[lineID]
		if priceID == "" {
			continue
		}
		for _, a := range attached {
			lineItemCoupons = append(lineItemCoupons, newInvoiceLineItemCoupon(priceID, a))
		}
	}
	return invoiceCoupons, lineItemCoupons, nil
}

func newInvoiceLineItemCoupon(priceID string, a *ca.CouponAssociation) dto.InvoiceLineItemCoupon {
	return dto.InvoiceLineItemCoupon{
		LineItemID:             priceID,
		SubscriptionLineItemID: a.SubscriptionLineItemID,
		CouponID:               a.CouponID,
		CouponAssociationID:    &a.ID,
		Association:            a,
	}
}

// couponRefAssociation is the association a coupon ref becomes once line is created.
func couponRefAssociation(ref types.CouponRef, line *subscription.SubscriptionLineItem) *ca.CouponAssociation {
	return &ca.CouponAssociation{
		ID:                     ref.AssociationID,
		CouponID:               ref.CouponID,
		SubscriptionID:         line.SubscriptionID,
		SubscriptionLineItemID: &line.ID,
		StartDate:              ref.StartDate,
		EndDate:                ref.EndDate,
	}
}

// projectAnalyticsCoupons converts the selection into the applicator's pure analyticsCoupon maps:
// line coupons keyed by SubscriptionLineItemID, sub coupons keyed by SubscriptionID.
//
// The returned analyticsCoupon.Coupon is a SHARED pointer to the association's coupon and must
// not be mutated by callers.
//
// SubLineItemIDToPriceID is NOT included in the returned pair; callers needing price-keyed
// lookups should read sel.SubLineItemIDToPriceID directly.
func projectAnalyticsCoupons(sel *subscriptionCouponSelection) (line, sub map[string][]*analyticsCoupon) {
	line = map[string][]*analyticsCoupon{}
	sub = map[string][]*analyticsCoupon{}

	for k, as := range sel.LineLevel {
		for _, a := range as {
			line[k] = append(line[k], &analyticsCoupon{
				Coupon:    a.Coupon,
				StartDate: a.StartDate,
				EndDate:   a.EndDate,
			})
		}
	}
	for k, as := range sel.SubLevel {
		for _, a := range as {
			sub[k] = append(sub[k], &analyticsCoupon{
				Coupon:    a.Coupon,
				StartDate: a.StartDate,
				EndDate:   a.EndDate,
			})
		}
	}
	return line, sub
}
