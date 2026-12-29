package service

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/coupon"
	"github.com/flexprice/flexprice/internal/domain/coupon_association"
	"github.com/flexprice/flexprice/internal/domain/entitlement"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/price"
	priceDomain "github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/priceunit"
	"github.com/flexprice/flexprice/internal/domain/proration"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// FindMatchingLineItemPeriodInput is the input for FindMatchingLineItemPeriodForInvoice.
type FindMatchingLineItemPeriodInput struct {
	Item           *subscription.SubscriptionLineItem
	Anchor         time.Time
	PeriodStart    time.Time
	PeriodEnd      time.Time
	InvoiceCadence types.InvoiceCadence
	Timezone       string
}

// FindMatchingLineItemPeriodResult is the result of FindMatchingLineItemPeriodForInvoice.
type FindMatchingLineItemPeriodResult struct {
	LineItemPeriodStart time.Time
	LineItemPeriodEnd   time.Time
	Ok                  bool
}

// BillingService handles all billing calculations
type BillingService interface {
	// UsageNetForWindow returns sub's usage charges for [periodStart, until) after coupon
	// discounts, priced as an invoice for that window would be.
	UsageNetForWindow(ctx context.Context, sub *subscription.Subscription, periodStart, until time.Time) (decimal.Decimal, error)

	// CalculateFixedCharges calculates all fixed charges for a subscription.
	CalculateFixedCharges(ctx context.Context, params *dto.CalculateFixedChargesParams) (*dto.CalculateFixedChargesResult, error)

	// CalculateUsageCharges calculates all usage-based charges.
	CalculateUsageCharges(ctx context.Context, params *dto.CalculateUsageChargesParams) (*dto.CalculateUsageChargesResult, error)

	// CalculateAllCharges calculates both fixed and usage charges.
	CalculateAllCharges(ctx context.Context, params *dto.CalculateAllChargesParams) (*dto.BillingCalculationResult, error)

	// PrepareSubscriptionInvoiceRequest prepares a complete invoice request for a subscription period
	// using the reference point to determine which charges to include.
	PrepareSubscriptionInvoiceRequest(ctx context.Context, params *dto.PrepareSubscriptionInvoiceRequestParams) (*dto.CreateInvoiceRequest, error)

	// CollectRoundOff moves the full cents rounding lost on each fixed charge's invoices, up or down, into the charge's
	// last line on this one, and returns the updated invoice request. params.Invoice is left as it was.
	CollectRoundOff(ctx context.Context, params *dto.CollectRoundOffParams) (*dto.CreateInvoiceRequest, error)

	// ClassifyLineItems classifies line items based on cadence and type.
	ClassifyLineItems(params *dto.ClassifyLineItemsParams) *dto.LineItemClassification

	// FilterLineItemsToBeInvoiced filters the line items to be invoiced for the given period.
	FilterLineItemsToBeInvoiced(ctx context.Context, params *dto.FilterLineItemsToBeInvoicedParams) ([]*subscription.SubscriptionLineItem, error)

	// CalculateCharges calculates charges for the given line items and period.
	CalculateCharges(ctx context.Context, params *dto.CalculateChargesParams) (*dto.BillingCalculationResult, error)

	// CalculateMeterUsageCharges computes usage-based invoice line items from meter_usage.
	// asOf is optional (variadic to stay additive for existing callers): pass a resolved
	// reference instant (see resolveAsOf) to clip line items/windowed commitments against a
	// day other than now; omit or pass a zero value to keep today's clock.Now() behavior.
	CalculateMeterUsageCharges(ctx context.Context, sub *subscription.Subscription, usage *dto.GetUsageBySubscriptionResponse, periodStart, periodEnd time.Time, source types.UsageSource, asOfOverride *time.Time) ([]dto.CreateInvoiceLineItemRequest, decimal.Decimal, error)

	// SumUsageAmountForSubscription returns the total usage cost for a subscription over
	// [periodStart, periodEnd) using the same per-cadence-group fan-out as invoice
	// generation. Callers comparing usage against a threshold (e.g. auto-invoice threshold
	// checks) get the same amount they'd see on the resulting invoice — matters for subs
	// with mixed cadences (e.g. monthly meter on quarterly sub with tiered pricing).
	// Requires sub.LineItems to be populated by the caller.
	SumUsageAmountForSubscription(ctx context.Context, sub *subscription.Subscription, periodStart, periodEnd time.Time) (decimal.Decimal, error)

	// CreateInvoiceRequestForCharges creates an invoice creation request for the given charges.
	CreateInvoiceRequestForCharges(ctx context.Context, params *dto.CreateInvoiceRequestForChargesParams) (*dto.CreateInvoiceRequest, error)

	// GetCustomerEntitlements returns aggregated entitlements for a customer across all subscriptions.
	GetCustomerEntitlements(ctx context.Context, customerID string, req *dto.GetCustomerEntitlementsRequest) (*dto.CustomerEntitlementsResponse, error)

	GetCustomerEntitlementsForSubscriptions(ctx context.Context, customerID string, subscriptions []*subscription.Subscription, req *dto.GetCustomerEntitlementsRequest) (*dto.CustomerEntitlementsResponse, error)

	// AggregateEntitlements aggregates entitlements from multiple sources into a unified view.
	// If SubscriptionID is provided in params, it will be used for sources that don't have one set.
	AggregateEntitlements(params *dto.AggregateEntitlementsParams) []*dto.AggregatedFeature

	// GetCustomerUsageSummary returns usage summaries for a customer's features.
	GetCustomerUsageSummary(ctx context.Context, customerID string, req *dto.GetCustomerUsageSummaryRequest) (*dto.CustomerUsageSummaryResponse, error)
}

type billingService struct {
	ServiceParams
}

func NewBillingService(params ServiceParams) BillingService {
	return newBillingService(params)
}

// newBillingService hands same-package callers the concrete type, for helpers beyond the public API.
func newBillingService(params ServiceParams) *billingService {
	return &billingService{ServiceParams: params}
}

// bucketedMeterCost holds the result of calculating cost for a bucketed meter
type bucketedMeterCost struct {
	Amount   decimal.Decimal
	Quantity decimal.Decimal
}

// calculateBucketedMeterCost calculates cost for a bucketed meter using usage results.
// For meters with group_by and tiered pricing, each group's usage is priced independently.
func calculateBucketedMeterCost(
	ctx context.Context,
	priceService PriceService,
	priceObj *price.Price,
	usageResult *events.AggregationResult,
	hasGroupBy bool,
) bucketedMeterCost {
	usePerGroupPricing := hasGroupBy && priceObj.BillingModel == types.BILLING_MODEL_TIERED
	if usePerGroupPricing {
		return bucketedMeterCost{
			Amount:   priceService.CalculateCostFromUsageResults(ctx, priceObj, usageResult.Results),
			Quantity: usageResult.Value,
		}
	}
	bucketedValues := make([]decimal.Decimal, len(usageResult.Results))
	for i, r := range usageResult.Results {
		bucketedValues[i] = r.Value
	}
	totalQuantity := usageResult.Value
	if totalQuantity.IsZero() {
		for _, v := range bucketedValues {
			totalQuantity = totalQuantity.Add(v)
		}
	}
	return bucketedMeterCost{
		Amount:   priceService.CalculateBucketedCost(ctx, priceObj, bucketedValues),
		Quantity: totalQuantity,
	}
}

func (s *billingService) CalculateFixedCharges(
	ctx context.Context,
	params *dto.CalculateFixedChargesParams,
) (*dto.CalculateFixedChargesResult, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	sub := params.Subscription
	periodStart := params.PeriodStart
	periodEnd := params.PeriodEnd
	fixedCost := decimal.Zero
	fixedCostLineItems := make([]dto.CreateInvoiceLineItemRequest, 0)

	priceService := NewPriceService(s.ServiceParams)

	// Process fixed charges from line items
	for _, item := range sub.LineItems {
		if item.PriceType != types.PRICE_TYPE_FIXED {
			continue
		}

		// skip if the line item start date is after the period end
		if item.StartDate.After(periodEnd) {
			s.Logger.Debug(ctx, "skipping fixed charge line item because it starts after the period end",
				"subscription_id", sub.ID,
				"line_item_id", item.ID,
				"price_id", item.PriceID,
				"start_date", item.StartDate,
				"period_end", periodEnd)
			continue
		}

		price := item.Price
		if price == nil {
			resp, err := priceService.GetPrice(ctx, item.PriceID)
			if err != nil {
				return nil, err
			}
			price = resp.Price
		}

		var amount decimal.Decimal
		var linePeriodStart, linePeriodEnd time.Time

		// ONETIME charge: full amount, no proration; service period = line item start (billing date).
		if price.BillingPeriod == types.BILLING_PERIOD_ONETIME {
			amount = priceService.CalculateCost(ctx, price, item.Quantity)
			linePeriodStart = item.StartDate
			// For one-time charges the service period collapses to a single point (the billing date).
			// If EndDate is not explicitly set, use StartDate so PeriodStart == PeriodEnd.
			if item.EndDate.IsZero() {
				linePeriodEnd = item.StartDate
			} else {
				linePeriodEnd = item.EndDate
			}
			line, roundedAmount, include := s.buildFixedInvoiceLineItem(ctx, sub, item, amount, linePeriodStart, linePeriodEnd)
			if !include {
				continue
			}
			fixedCostLineItems = append(fixedCostLineItems, line)
			fixedCost = fixedCost.Add(roundedAmount)
		} else if types.IsLongerCadence(item.BillingPeriod, item.BillingPeriodCount, sub.BillingPeriod, sub.BillingPeriodCount) {
			// Line item has longer cadence than subscription (e.g. quarterly line on monthly sub):
			// Advance: include when line-item period start falls in [periodStart, periodEnd).
			// Arrear: include when line-item period end falls in [periodStart, periodEnd).
			anchor := longerItemAnchor(sub, item)
			res, err := FindMatchingLineItemPeriodForInvoice(FindMatchingLineItemPeriodInput{
				Item:           item,
				Anchor:         anchor,
				PeriodStart:    periodStart,
				PeriodEnd:      periodEnd,
				InvoiceCadence: item.InvoiceCadence,
				Timezone:       sub.Timezone,
			})
			if err != nil {
				return nil, err
			}
			if !res.Ok {
				s.Logger.Debug(ctx, "skipping fixed charge line item: no matching line-item period in invoice period",
					"subscription_id", sub.ID,
					"line_item_id", item.ID,
					"price_id", item.PriceID,
					"invoice_cadence", item.InvoiceCadence,
					"period_start", periodStart,
					"period_end", periodEnd)
				continue
			}

			// A first or last item period shorter than a full one is prorated against the item's own period.
			// e.g. annual item from Mar 20 on a Jan 1 grid: [Mar 20, Jan 1) bills 287/365, then $365 per year.
			linePeriodStart, linePeriodEnd = res.LineItemPeriodStart, res.LineItemPeriodEnd
			serviceablePeriod := types.Period{Start: linePeriodStart, End: linePeriodEnd}
			subPeriodStart, err := subPeriodStartAt(sub, linePeriodStart)
			if err != nil {
				return nil, err
			}

			var skip bool
			amount, skip, err = prorateFixedCharge(sub, item, anchor,
				priceService.CalculateCost(ctx, price, item.Quantity), serviceablePeriod, subPeriodStart)
			if err != nil {
				return nil, err
			}
			if skip {
				continue
			}
			// TODO: prorated pauses are not taken off longer-cadence arrear charges. e.g. a $90 quarterly arrear line on a
			// monthly subscription paused 10 days in January is billed $90 in March, since the pause is only known for its own month.

			line, roundedAmount, include := s.buildFixedInvoiceLineItem(ctx, sub, item, amount, linePeriodStart, linePeriodEnd)
			if !include {
				continue
			}
			fixedCostLineItems = append(fixedCostLineItems, line)
			fixedCost = fixedCost.Add(roundedAmount)
		} else {
			// Same or shorter cadence than subscription. Fan out per sub-window so a
			// monthly price on a quarterly sub emits 3 line items (one per month)
			// instead of a single prorated line covering the whole quarter.
			//
			// When line-item cadence == subscription cadence, splitInvoicePeriodByLineItemCadence
			// returns exactly one window == [periodStart, periodEnd) and this loop
			// reduces to today's behavior byte-for-byte.
			windows, err := splitInvoicePeriodByLineItemCadence(periodStart, periodEnd, item, sub)
			if err != nil {
				return nil, err
			}

			for _, w := range windows {
				effectiveStart, effectiveEnd := item.GetPeriod(w.Start, w.End)
				if !effectiveEnd.After(effectiveStart) {
					s.Logger.Debug(ctx, "skipping line item window: not active in invoice sub-period",
						"line_item_id", item.ID,
						"window_start", w.Start,
						"window_end", w.End,
						"effective_start", effectiveStart,
						"effective_end", effectiveEnd)
					continue
				}

				serviceablePeriod := types.Period{Start: effectiveStart, End: effectiveEnd}
				wAmount, skip, err := prorateFixedCharge(sub, item, sub.BillingAnchor,
					priceService.CalculateCost(ctx, price, item.Quantity), serviceablePeriod, w.Start)
				if err != nil {
					return nil, err
				}
				if skip {
					continue
				}
				if item.InvoiceCadence == types.InvoiceCadenceArrear {
					wAmount = wAmount.Mul(billedFractionOutsidePauses(serviceablePeriod, params.ProratedPausedPeriods))
				}

				// Shared: price unit + rounding. Emit one invoice line item per window.
				line, roundedAmount, include := s.buildFixedInvoiceLineItem(ctx, sub, item, wAmount, effectiveStart, effectiveEnd)
				if !include {
					continue
				}
				fixedCostLineItems = append(fixedCostLineItems, line)
				fixedCost = fixedCost.Add(roundedAmount)
			}
		}
	}

	// Optional opening-invoice credit (e.g. plan-change netting): reduce fixed line amounts in order,
	// capped per line, and keep total consistent.
	if params.OpeningInvoiceAdjustmentAmount != nil {
		adj := lo.FromPtr(params.OpeningInvoiceAdjustmentAmount)
		var applied decimal.Decimal
		fixedCostLineItems, applied = applyOpeningInvoiceAdjustmentToLineItems(fixedCostLineItems, adj)
		fixedCost = fixedCost.Sub(applied)
		if applied.LessThan(adj) {
			s.Logger.Info(ctx, "opening invoice adjustment exceeds fixed charges, excess credit not applied to this invoice",
				"subscription_id", sub.ID,
				"requested_adjustment", adj,
				"applied_adjustment", applied,
				"unapplied_excess", adj.Sub(applied))
		}
	}

	return &dto.CalculateFixedChargesResult{LineItems: fixedCostLineItems, TotalAmount: fixedCost}, nil
}

// buildFixedInvoiceLineItem constructs an invoice line item for a single
// fixed charge and returns it alongside the rounded amount the caller should
// add to the running total. include=false signals the caller to skip this
// line item (currently only when the price-unit lookup or conversion fails,
// matching pre-refactor behavior). Extracted from CalculateFixedCharges so
// the ONETIME, longer-cadence, and per-window fan-out paths share it.
func (s *billingService) buildFixedInvoiceLineItem(
	ctx context.Context,
	sub *subscription.Subscription,
	item *subscription.SubscriptionLineItem,
	amount decimal.Decimal,
	linePeriodStart, linePeriodEnd time.Time,
) (line dto.CreateInvoiceLineItemRequest, roundedAmount decimal.Decimal, include bool) {
	var priceUnitAmount decimal.Decimal
	if item.PriceUnit != nil {
		priceUnit, err := s.PriceUnitRepo.GetByCode(ctx, lo.FromPtr(item.PriceUnit))
		if err != nil {
			s.Logger.Info(ctx, "failed to get price unit",
				"error", err,
				"price_unit", lo.ToPtr(item.PriceUnit),
				"subscription_id", sub.ID,
				"line_item_id", item.ID)
			return dto.CreateInvoiceLineItemRequest{}, decimal.Zero, false
		}
		priceUnitAmount, err = priceunit.ConvertToPriceUnitAmount(ctx, amount, priceUnit.ConversionRate, priceUnit.BaseCurrency)
		if err != nil {
			s.Logger.Info(ctx, "failed to convert amount to price unit",
				"error", err,
				"price_unit", lo.FromPtr(item.PriceUnit),
				"subscription_id", sub.ID,
				"line_item_id", item.ID)
			return dto.CreateInvoiceLineItemRequest{}, decimal.Zero, false
		}
	}

	roundedAmount = types.RoundToCurrencyPrecision(amount, sub.Currency)

	line = dto.CreateInvoiceLineItemRequest{
		EntityID:               lo.ToPtr(item.EntityID),
		EntityType:             lo.ToPtr(string(item.EntityType)),
		PlanDisplayName:        lo.ToPtr(item.PlanDisplayName),
		PriceID:                lo.ToPtr(item.PriceID),
		PriceType:              lo.ToPtr(string(item.PriceType)),
		PriceUnit:              item.PriceUnit,
		PriceUnitAmount:        lo.ToPtr(priceUnitAmount),
		DisplayName:            lo.ToPtr(item.DisplayName),
		Amount:                 roundedAmount,
		RoundingDifference:     lo.ToPtr(amount.Sub(roundedAmount)),
		Quantity:               item.Quantity,
		PeriodStart:            lo.ToPtr(linePeriodStart),
		PeriodEnd:              lo.ToPtr(linePeriodEnd),
		SubscriptionLineItemID: lo.ToPtr(item.ID),
		Metadata: types.Metadata{
			"description": fmt.Sprintf("%s (Fixed Charge)", item.DisplayName),
		},
	}
	return line, roundedAmount, true
}

// applyOpeningInvoiceAdjustmentToLineItems reduces line Amounts in slice order: for each line, take min(remaining credit, line amount).
// Returns the adjusted items and the total amount actually applied — which is min(creditsToAdjust, sum(items.Amount)), never more.
// Callers must subtract the returned applied amount (not the requested credit) from any running total they keep alongside the line items.
func applyOpeningInvoiceAdjustmentToLineItems(
	items []dto.CreateInvoiceLineItemRequest,
	creditsToAdjust decimal.Decimal,
) ([]dto.CreateInvoiceLineItemRequest, decimal.Decimal) {
	if len(items) == 0 || !creditsToAdjust.GreaterThan(decimal.Zero) {
		return slices.Clone(items), decimal.Zero
	}
	remaining := creditsToAdjust
	adjusted := lo.Map(items, func(item dto.CreateInvoiceLineItemRequest, _ int) dto.CreateInvoiceLineItemRequest {
		if remaining.IsZero() {
			return item
		}
		take := decimal.Min(remaining, item.Amount)
		item.Amount = item.Amount.Sub(take)
		remaining = remaining.Sub(take)
		return item
	})
	return adjusted, creditsToAdjust.Sub(remaining)
}

// lineItemMergeKey identifies invoice line items that are the same charge billed
// across consecutive sub-windows of one invoice period.
//
// SubscriptionLineItemID alone is not enough: one line item can emit several rows
// within a single window (commitment vs overage), which must not merge together.
type lineItemMergeKey struct {
	subscriptionLineItemID string
	priceID                string
	meterID                string
	displayName            string
	priceUnit              string
	isOverage              string
}

func newLineItemMergeKey(item dto.CreateInvoiceLineItemRequest) lineItemMergeKey {
	return lineItemMergeKey{
		subscriptionLineItemID: lo.FromPtr(item.SubscriptionLineItemID),
		priceID:                lo.FromPtr(item.PriceID),
		meterID:                lo.FromPtr(item.MeterID),
		displayName:            lo.FromPtr(item.DisplayName),
		priceUnit:              lo.FromPtr(item.PriceUnit),
		isOverage:              item.Metadata[types.MetadataKeyIsOverage],
	}
}

// mergeLineItemsByBillingPeriod collapses the sub-window rows of each charge into one
// row spanning them. Member amounts are already rounded, so the total is unchanged.
// Rows without a subscription line item id (plan-level overage) pass through as-is.
func mergeLineItemsByBillingPeriod(items []dto.CreateInvoiceLineItemRequest) []dto.CreateInvoiceLineItemRequest {
	if len(items) < 2 {
		return items
	}

	merged := make([]dto.CreateInvoiceLineItemRequest, 0, len(items))
	indexByKey := make(map[lineItemMergeKey]int, len(items))

	for _, item := range items {
		if lo.FromPtr(item.SubscriptionLineItemID) == "" {
			merged = append(merged, item)
			continue
		}

		key := newLineItemMergeKey(item)
		idx, seen := indexByKey[key]
		if !seen {
			indexByKey[key] = len(merged)
			merged = append(merged, item)
			continue
		}

		merged[idx] = mergeIntoLineItem(merged[idx], item)
	}

	return merged
}

// mergeIntoLineItem folds a later window of the same charge into target.
func mergeIntoLineItem(target, addition dto.CreateInvoiceLineItemRequest) dto.CreateInvoiceLineItemRequest {
	target.Amount = target.Amount.Add(addition.Amount)
	target.RoundingDifference = types.AddDecimalPtr(target.RoundingDifference, addition.RoundingDifference)

	// Summed for fixed charges too, so amount / quantity stays the unit price:
	// 5 seats over 3 months is 15 seat-months at $20, not 5 seats at $60.
	target.Quantity = target.Quantity.Add(addition.Quantity)

	target.AdjustedEntitlementQuantity = types.AddDecimalPtr(target.AdjustedEntitlementQuantity, addition.AdjustedEntitlementQuantity)

	// PriceUnitAmount is the line's total converted into the price unit currency,
	// not a per-unit rate, so it tracks Amount.
	target.PriceUnitAmount = types.AddDecimalPtr(target.PriceUnitAmount, addition.PriceUnitAmount)

	// Every other per-window money field, or the later windows' values are lost.
	target.PrepaidCreditsApplied = types.AddDecimalPtr(target.PrepaidCreditsApplied, addition.PrepaidCreditsApplied)
	target.LineItemDiscount = types.AddDecimalPtr(target.LineItemDiscount, addition.LineItemDiscount)
	target.InvoiceLevelDiscount = types.AddDecimalPtr(target.InvoiceLevelDiscount, addition.InvoiceLevelDiscount)
	target.CommitmentInfo = mergeCommitmentInfo(target.CommitmentInfo, addition.CommitmentInfo)

	target.PeriodStart = types.EarliestOfPtr(target.PeriodStart, addition.PeriodStart)
	target.PeriodEnd = types.LatestOfPtr(target.PeriodEnd, addition.PeriodEnd)

	return target
}

// mergeCommitmentInfo sums the computed amounts across windows. The remaining
// fields are configuration echoed from the subscription line item — identical on
// every window — so they carry over from the first. Returns a new value: the
// inputs belong to the caller's line items.
func mergeCommitmentInfo(target, addition *types.CommitmentInfo) *types.CommitmentInfo {
	if target == nil {
		return addition
	}
	if addition == nil {
		return target
	}

	merged := *target
	merged.ComputedCommitmentUtilizedAmount = target.ComputedCommitmentUtilizedAmount.Add(addition.ComputedCommitmentUtilizedAmount)
	merged.ComputedOverageAmount = target.ComputedOverageAmount.Add(addition.ComputedOverageAmount)
	merged.ComputedTrueUpAmount = target.ComputedTrueUpAmount.Add(addition.ComputedTrueUpAmount)
	return &merged
}

// applyLineItemGrouping merges per-charge-period rows when the subscription opts in.
// TotalAmount is left alone: the merge only redistributes already-rounded amounts.
func applyLineItemGrouping(
	sub *subscription.Subscription,
	result *dto.BillingCalculationResult,
) *dto.BillingCalculationResult {
	if result == nil || sub == nil || !sub.LineItemGrouping.MergesIntoBillingPeriod() {
		return result
	}

	merged := *result
	merged.FixedCharges = mergeLineItemsByBillingPeriod(result.FixedCharges)
	merged.UsageCharges = mergeLineItemsByBillingPeriod(result.UsageCharges)
	return &merged
}

// endDateBoundaryForMatching returns periodEnd + one billing period length so that
// CalculateBillingPeriods generates enough periods to cover the invoice window without
// generating an excessive number (e.g. 365 for daily with a 1-year buffer).
func endDateBoundaryForMatching(periodEnd time.Time, billingPeriod types.BillingPeriod, periodCount int) time.Time {
	if periodCount <= 0 {
		periodCount = 1
	}
	switch billingPeriod {
	case types.BILLING_PERIOD_DAILY:
		return periodEnd.AddDate(0, 0, periodCount)
	case types.BILLING_PERIOD_WEEKLY:
		return periodEnd.AddDate(0, 0, 7*periodCount)
	case types.BILLING_PERIOD_MONTHLY:
		return periodEnd.AddDate(0, periodCount, 0)
	case types.BILLING_PERIOD_QUARTER:
		return periodEnd.AddDate(0, 3*periodCount, 0)
	case types.BILLING_PERIOD_HALF_YEAR:
		return periodEnd.AddDate(0, 6*periodCount, 0)
	case types.BILLING_PERIOD_ANNUAL:
		return periodEnd.AddDate(periodCount, 0, 0)
	default:
		return periodEnd.AddDate(1, 0, 0) // fallback: 1 year
	}
}

// longerItemAnchor is the anchor of a longer-cadence item's billing grid: the calendar boundary of its
// cadence on calendar subs when that boundary is a sub billing date, the sub's anchor otherwise.
// e.g. annual item on a calendar monthly sub → Jan 1; 6-month item on a calendar quarterly sub from
// Apr 30 → May 1 is not a quarter start, so the sub anchor (Jul 1) is used.
func longerItemAnchor(sub *subscription.Subscription, item *subscription.SubscriptionLineItem) time.Time {
	if sub.BillingCycle != types.BillingCycleCalendar {
		return sub.BillingAnchor
	}

	anchor := types.CalculateCalendarBillingAnchor(item.StartDate, item.BillingPeriod, sub.Timezone)
	// Off the sub's grid, item periods would start between invoices and never be billed.
	grid, err := types.NewBillingPeriodGrid(sub.BillingAnchor, sub.BillingPeriod, max(sub.BillingPeriodCount, 1), sub.Timezone)
	if err != nil || !types.FullBillingPeriod(anchor, grid).Start.Equal(anchor) {
		return sub.BillingAnchor
	}

	return anchor
}

// longerItemPeriod is the period of a longer-cadence item's own grid that contains t, starting no
// earlier than the item itself.
// e.g. annual item from Mar 20 on a Jan 1 grid, t = Jun 10 → [Mar 20, Jan 1).
func longerItemPeriod(sub *subscription.Subscription, item *subscription.SubscriptionLineItem, t time.Time) (types.Period, error) {
	grid, err := types.NewBillingPeriodGrid(longerItemAnchor(sub, item), item.BillingPeriod, max(item.BillingPeriodCount, 1), sub.Timezone)
	if err != nil {
		return types.Period{}, err
	}

	full := types.FullBillingPeriod(t, grid)
	return types.Period{Start: types.LatestOf(full.Start, item.StartDate), End: full.End}, nil
}

// prorateFixedCharge prices a fixed charge for its serviceable period, measured on the item's grid
// from anchor. Under none, an item starting after periodStart is free until its next period (skip).
// e.g. $31 monthly, serviceable [Jan 20, Feb 1) on a Feb 1 grid: $12 (12/31); under none skipped if
// periodStart is Jan 1, $31 if periodStart is Jan 20.
func prorateFixedCharge(
	sub *subscription.Subscription,
	item *subscription.SubscriptionLineItem,
	anchor time.Time,
	amount decimal.Decimal,
	serviceablePeriod types.Period,
	periodStart time.Time,
) (decimal.Decimal, bool, error) {
	gridSub := *sub
	gridSub.BillingAnchor = anchor
	fraction, _, err := proration.CalculateProrationCoefficient(&gridSub, item.BillingPeriod, item.BillingPeriodCount,
		serviceablePeriod, types.StrategySecondBased)
	if err != nil {
		return decimal.Zero, false, err
	}

	if !fraction.LessThan(decimal.NewFromInt(1)) {
		return amount, false, nil
	}

	if sub.ProrationBehavior == types.ProrationBehaviorNone {
		return amount, serviceablePeriod.Start.Sub(periodStart).Round(time.Second) > 0, nil
	}

	return amount.Mul(fraction), false, nil
}

// subPeriodStartAt is the start of the sub's billing period containing t, never before the sub start.
// e.g. calendar monthly sub from Jan 15: t = Jan 20 → Jan 15; t = Mar 20 → Mar 1.
func subPeriodStartAt(sub *subscription.Subscription, t time.Time) (time.Time, error) {
	grid, err := types.NewBillingPeriodGrid(sub.BillingAnchor, sub.BillingPeriod, max(sub.BillingPeriodCount, 1), sub.Timezone)
	if err != nil {
		return time.Time{}, err
	}

	return types.LatestOf(types.FullBillingPeriod(t, grid).Start, sub.StartDate), nil
}

// usageWindows is where a usage item is metered: its own cadence windows, or the whole invoice period
// when its cadence is longer than the sub's, so its usage is billed on every sub invoice.
// e.g. annual usage price on a monthly sub → one window per monthly invoice.
func usageWindows(periodStart, periodEnd time.Time, item *subscription.SubscriptionLineItem, sub *subscription.Subscription) ([]periodWindow, error) {
	if types.IsLongerCadence(item.BillingPeriod, item.BillingPeriodCount, sub.BillingPeriod, sub.BillingPeriodCount) {
		return []periodWindow{{Start: periodStart, End: periodEnd}}, nil
	}
	return splitInvoicePeriodByLineItemCadence(periodStart, periodEnd, item, sub)
}

// sameCadenceAsSubscription reports whether the line item bills on exactly the subscription's
// cadence, treating an unset count as 1.
func sameCadenceAsSubscription(item *subscription.SubscriptionLineItem, sub *subscription.Subscription) bool {
	itemCount := item.BillingPeriodCount
	if itemCount <= 0 {
		itemCount = 1
	}
	subCount := sub.BillingPeriodCount
	if subCount <= 0 {
		subCount = 1
	}
	return item.BillingPeriod == sub.BillingPeriod && itemCount == subCount
}

// periodWindow is a half-open [Start, End) sub-range of an invoice period.
type periodWindow struct {
	Start time.Time
	End   time.Time
}

// splitInvoicePeriodByLineItemCadence returns the sub-windows this line item
// contributes to within [invoicePeriodStart, invoicePeriodEnd).
//
// Contract:
//   - Line item cadence equal to sub cadence (both period and count): returns
//     exactly one window = the full invoice period. This is today's behavior;
//     the common path stays byte-identical.
//   - Line item cadence strictly divides the sub cadence (e.g. MONTHLY on
//     QUARTER): returns the N sub-windows walked via types.NextBillingDate
//     with the line item's cadence, anchored at invoicePeriodStart, using
//     sub.Timezone for local-boundary semantics.
//   - Anything else: error. Line-item creation validates the divides-or-equal
//     relationship (dto.CreateSubscriptionLineItemRequest.Validate), so an
//     error here is a data-integrity signal, not a routine skip.
func splitInvoicePeriodByLineItemCadence(
	invoicePeriodStart, invoicePeriodEnd time.Time,
	lineItem *subscription.SubscriptionLineItem,
	sub *subscription.Subscription,
) ([]periodWindow, error) {
	itemCount := lineItem.BillingPeriodCount
	if itemCount <= 0 {
		itemCount = 1
	}
	subCount := sub.BillingPeriodCount
	if subCount <= 0 {
		subCount = 1
	}

	// Same cadence (period + count) → single window (today's behavior).
	// Covers month-based AND sub-month periods (DAILY/WEEKLY) uniformly.
	// The fan-out path below relies on month math that doesn't apply to
	// sub-month periods, so DAILY×N-on-DAILY×N must take this fast path.
	if sameCadenceAsSubscription(lineItem, sub) {
		return []periodWindow{{Start: invoicePeriodStart, End: invoicePeriodEnd}}, nil
	}

	// Require: sub cadence is an integer multiple of line-item cadence in months.
	// IsCadenceCompatible rejects sub-month combinations that aren't identical
	// (period + count), so passing it here guarantees positive month math below.
	if !types.IsCadenceCompatible(sub.BillingPeriod, subCount, lineItem.BillingPeriod, itemCount) {
		return nil, ierr.NewError("line item cadence does not divide subscription cadence").
			WithHint("line item billing_period must equal or strictly divide the subscription billing_period").
			WithReportableDetails(map[string]interface{}{
				"sub_billing_period":        sub.BillingPeriod,
				"sub_billing_period_count":  subCount,
				"line_billing_period":       lineItem.BillingPeriod,
				"line_billing_period_count": itemCount,
			}).
			Mark(ierr.ErrValidation)
	}

	subMonths := types.EffectiveMonths(sub.BillingPeriod, subCount)
	itemMonths := types.EffectiveMonths(lineItem.BillingPeriod, itemCount)
	expected := subMonths / itemMonths
	if expected < 1 {
		expected = 1
	}

	// Anchor at sub.BillingAnchor — the same anchor NextBillingDate uses
	// to compute the sub's own period boundaries.
	// Fallback to invoicePeriodStart preserves behavior when the sub has
	// no anchor set (older test fixtures / degenerate data).
	anchor := invoicePeriodStart
	if !sub.BillingAnchor.IsZero() {
		anchor = sub.BillingAnchor
	}
	windows := make([]periodWindow, 0, expected)
	current := invoicePeriodStart
	for i := 0; i < expected; i++ {
		var next time.Time
		if i == expected-1 {
			//  window ends exactly at invoicePeriodEnd. With a correct
			// anchLastor this equals what NextBillingDate would return anyway;
			// forcing it also defends against misconfigured anchors so we
			// never emit a trailing sliver.
			next = invoicePeriodEnd
		} else {
			var err error
			next, err = types.NextBillingDate(&types.NextBillingDateParams{
				CurrentPeriodStart: current,
				BillingAnchor:      anchor,
				Unit:               itemCount,
				Period:             lineItem.BillingPeriod,
				Timezone:           sub.Timezone,
			})
			if err != nil {
				return nil, err
			}
			if !next.After(current) || !next.Before(invoicePeriodEnd) {
				next = invoicePeriodEnd
			}
		}
		windows = append(windows, periodWindow{Start: current, End: next})
		current = next
		if !current.Before(invoicePeriodEnd) {
			break
		}
	}
	return windows, nil
}

// Used when the line item has a longer cadence than the subscription (e.g. quarterly on monthly).
// Periods start at the item's StartDate and renew on the grid of in.Anchor.
// Window bounds are symmetric: advance uses inclusive start / exclusive end, arrear the reverse.
// - Advance: include when period start is in [periodStart, periodEnd) — start inclusive, end exclusive.
// - Arrear: include when period end is in (periodStart, periodEnd] — start exclusive, end inclusive.
//
// Boundary for generating periods is periodEnd + one line-item period (billing-period aware)
// so future windows are covered without excess (e.g. daily → +1 day, quarterly → +3 months).
func FindMatchingLineItemPeriodForInvoice(in FindMatchingLineItemPeriodInput) (FindMatchingLineItemPeriodResult, error) {
	item := in.Item
	periodStart := in.PeriodStart
	periodEnd := in.PeriodEnd
	invoiceCadence := in.InvoiceCadence

	periodCount := item.BillingPeriodCount
	if periodCount <= 0 {
		periodCount = 1
	}
	endDate := endDateBoundaryForMatching(periodEnd, item.BillingPeriod, periodCount)
	if !item.EndDate.IsZero() && item.EndDate.Before(endDate) {
		endDate = item.EndDate
	}
	grid, err := types.NewBillingPeriodGrid(in.Anchor, item.BillingPeriod, periodCount, in.Timezone)
	if err != nil {
		return FindMatchingLineItemPeriodResult{}, err
	}

	// Exact grid periods, the same ones attach-time proration (longerItemPeriod) measures.
	// e.g. annual item from Jan 15 09:00 on a Jan 15 17:00 grid → [Jan 15 09:00, Jan 15 17:00), then yearly.
	var periods []types.Period
	for start := item.StartDate; start.Before(endDate); {
		end := types.FullBillingPeriod(start, grid).End
		if !item.EndDate.IsZero() && item.EndDate.Before(end) {
			end = item.EndDate
		}
		periods = append(periods, types.Period{Start: start, End: end})
		start = end
	}
	for _, p := range periods {
		if invoiceCadence == types.InvoiceCadenceAdvance {
			// Advance: period start in [periodStart, periodEnd); second precision for boundaries
			startSec := p.Start.Truncate(time.Second)
			winStartSec := periodStart.Truncate(time.Second)
			winEndSec := periodEnd.Truncate(time.Second)
			if !startSec.Before(winStartSec) && startSec.Before(winEndSec) {
				return FindMatchingLineItemPeriodResult{LineItemPeriodStart: p.Start, LineItemPeriodEnd: p.End, Ok: true}, nil
			}
		} else {
			// Arrear: period end in (periodStart, periodEnd]; start exclusive, end inclusive; second precision
			endSec := p.End.Truncate(time.Second)
			winStartSec := periodStart.Truncate(time.Second)
			winEndSec := periodEnd.Truncate(time.Second)
			if endSec.After(winStartSec) && !endSec.After(winEndSec) {
				return FindMatchingLineItemPeriodResult{LineItemPeriodStart: p.Start, LineItemPeriodEnd: p.End, Ok: true}, nil
			}
		}
	}
	return FindMatchingLineItemPeriodResult{}, nil
}

func (s *billingService) CalculateUsageCharges(
	ctx context.Context,
	params *dto.CalculateUsageChargesParams,
) (*dto.CalculateUsageChargesResult, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	sub := params.Subscription
	usage := params.Usage
	periodStart := params.PeriodStart
	periodEnd := params.PeriodEnd

	if usage == nil {
		return &dto.CalculateUsageChargesResult{TotalAmount: decimal.Zero}, nil
	}

	usageCharges := make([]dto.CreateInvoiceLineItemRequest, 0)
	totalUsageCost := decimal.Zero

	// Use subscription service to get aggregated entitlements
	subscriptionService := NewSubscriptionService(s.ServiceParams)
	aggregatedEntitlements, err := subscriptionService.GetAggregatedSubscriptionEntitlements(ctx, sub.ID, nil)
	if err != nil {
		return nil, err
	}

	// Map aggregated entitlements by meter ID for efficient lookup
	entitlementsByMeterID := make(map[string]*dto.AggregatedEntitlement)
	for _, feature := range aggregatedEntitlements.Features {
		if feature.Feature != nil && types.FeatureType(feature.Feature.Type) == types.FeatureTypeMetered &&
			feature.Feature.MeterID != "" && feature.Entitlement != nil {
			entitlementsByMeterID[feature.Feature.MeterID] = feature.Entitlement
		}
	}

	// Create price service once before processing charges
	priceService := NewPriceService(s.ServiceParams)

	// First collect all meter IDs from line items and charges
	meterIDs := make([]string, 0)
	for _, item := range sub.LineItems {
		if item.PriceType == types.PRICE_TYPE_USAGE && item.MeterID != "" {
			meterIDs = append(meterIDs, item.MeterID)
		}
	}
	meterIDs = lo.Uniq(meterIDs)

	// Fetch all meters at once (routes through per-id cache).
	meters, err := s.MeterRepo.ListByIDs(ctx, meterIDs)
	if err != nil {
		return nil, err
	}

	// Create meter lookup map
	meterMap := make(map[string]*meter.Meter)
	for _, m := range meters {
		meterMap[m.ID] = m
	}

	extCustomerIDsForUsage, err := subscriptionService.ExternalCustomerIDsForSubscription(ctx, sub)
	if err != nil {
		return nil, err
	}
	eventService := NewEventService(s.EventRepo, s.MeterUsageRepo, s.MeterRepo, s.EventPublisher, s.Logger, s.Config, s.TracingSvc, nil)

	commitments, err := s.newCommitmentLoader(
		ctx, sub, periodStart, periodEnd, clock.Now(), rawChargesByLine(sub, usage), meterMap, "",
	)
	if err != nil {
		return nil, err
	}

	handledByCommitments := commitments.HandledLineIDs()

	// filter out line items that are not active
	for _, item := range sub.LineItems {
		if item.PriceType != types.PRICE_TYPE_USAGE || handledByCommitments[item.ID] {
			continue
		}

		// Find matching usage charges - may have multiple if there's overage
		var matchingCharges []*dto.SubscriptionUsageByMetersResponse
		for _, charge := range usage.Charges {
			if charge.Price.ID == item.PriceID {
				matchingCharges = append(matchingCharges, charge)
			}
		}

		if len(matchingCharges) == 0 {
			s.Logger.Debug(ctx, "no matching charge found for usage line item",
				"subscription_id", sub.ID,
				"line_item_id", item.ID,
				"price_id", item.PriceID)
			continue
		}

		// Process each matching charge individually (normal and overage charges)
		for _, matchingCharge := range matchingCharges {
			quantityForCalculation := matchingCharge.QuantityDecimal()
			matchingEntitlement, entitlementOk := entitlementsByMeterID[item.MeterID]
			var entitlementAdjustedQty *decimal.Decimal

			// Get meter from pre-fetched map for bucketed meter checks
			meter, meterOk := meterMap[item.MeterID]
			if !meterOk {
				return nil, ierr.NewError("meter not found").
					WithHint(fmt.Sprintf("Meter with ID %s not found", item.MeterID)).
					WithReportableDetails(map[string]interface{}{
						"meter_id": item.MeterID,
					}).
					Mark(ierr.ErrNotFound)
			}

			// Handle bucketed meters (max or sum) - calculate cost using bucket values.
			// Per-group tiered pricing only applies to max meters with group_by;
			// sum meters don't use per-group pricing.
			if matchingCharge.Price != nil && (price.IsBucketedMax(matchingCharge.Price, meter) || price.IsBucketedSum(matchingCharge.Price, meter)) {
				hasGroupBy := price.BucketedGroupBy(matchingCharge.Price, meter) != ""
				usageRequest := &dto.GetUsageByMeterRequest{
					MeterID:             item.MeterID,
					PriceID:             item.PriceID,
					Price:               matchingCharge.Price,
					ExternalCustomerIDs: extCustomerIDsForUsage,
					StartTime:           item.GetPeriodStart(periodStart),
					EndTime:             item.GetPeriodEnd(periodEnd),
					WindowSize:          price.ResolveBucketSize(matchingCharge.Price, meter),
					BillingAnchor:       &sub.BillingAnchor,
					Filters:             meter.UsageQueryFilters(),
					Meter:               meter,
					Timezone:            sub.Timezone,
				}
				usageResult, err := eventService.GetUsageByMeter(ctx, usageRequest)
				if err != nil {
					return nil, err
				}

				cost := calculateBucketedMeterCost(ctx, priceService, matchingCharge.Price, usageResult, hasGroupBy)
				matchingCharge.SetAmountWithCurrencyPrecision(cost.Amount, matchingCharge.Price.Currency)
				matchingCharge.SetQuantityDecimal(cost.Quantity)
				quantityForCalculation = cost.Quantity
			}

			rawQtyBeforeEntitlement := quantityForCalculation

			// Apply entitlement adjustments for bucketed meters.
			// Bucketed meters price each bucket independently, so entitlements apply at the
			// aggregate level (total quantity = sum of bucket maxes).
			// For unlimited entitlements → zero cost. For usage-limited entitlements →
			// reduce total quantity and recalculate with standard pricing.
			if !matchingCharge.IsOverage && entitlementOk && matchingEntitlement.IsEnabled &&
				(price.IsBucketedMax(matchingCharge.Price, meter) || price.IsBucketedSum(matchingCharge.Price, meter)) {
				if matchingEntitlement.UsageLimit != nil {
					usageAllowed := decimal.NewFromFloat(float64(*matchingEntitlement.UsageLimit))
					adjustedQuantity := decimal.Max(quantityForCalculation.Sub(usageAllowed), decimal.Zero)
					if !adjustedQuantity.Equal(quantityForCalculation) {
						quantityForCalculation = adjustedQuantity
						if matchingCharge.Price != nil {
							adjustedAmount := priceService.CalculateCost(ctx, matchingCharge.Price, quantityForCalculation)
							matchingCharge.SetAmountWithCurrencyPrecision(adjustedAmount, matchingCharge.Price.Currency)
						}
						adj := rawQtyBeforeEntitlement.Sub(quantityForCalculation)
						entitlementAdjustedQty = &adj
					}
				} else {
					// Unlimited entitlement → zero cost
					quantityForCalculation = decimal.Zero
					matchingCharge.SetAmountDecimal(decimal.Zero)
					entitlementAdjustedQty = lo.ToPtr(decimal.Max(rawQtyBeforeEntitlement, decimal.Zero))
				}
			}

			// Apply entitlement adjustments for non-bucketed meters:
			// 1. This is not an overage charge
			// 2. There is a matching entitlement
			// 3. The entitlement is enabled
			// 4. This is not a bucketed meter (handled above)
			if !matchingCharge.IsOverage && entitlementOk && matchingEntitlement.IsEnabled && !price.IsBucketedMax(matchingCharge.Price, meter) && !price.IsBucketedSum(matchingCharge.Price, meter) {
				if matchingEntitlement.UsageLimit != nil {

					// consider the usage reset period
					// TODO: Support other reset periods i.e. weekly, yearly
					// usage limit is set, so we decrement the usage quantity by the already entitled usage

					// case 1 : when the usage reset period is billing period
					if (matchingEntitlement.UsageResetPeriod) == types.EntitlementUsageResetPeriod(sub.BillingPeriod) {

						usageAllowed := decimal.NewFromFloat(float64(*matchingEntitlement.UsageLimit))
						adjustedQuantity := matchingCharge.QuantityDecimal().Sub(usageAllowed)
						quantityForCalculation = decimal.Max(adjustedQuantity, decimal.Zero)
						adj := rawQtyBeforeEntitlement.Sub(quantityForCalculation)
						entitlementAdjustedQty = lo.ToPtr(decimal.Max(adj, decimal.Zero))

					} else if matchingEntitlement.UsageResetPeriod == types.ENTITLEMENT_USAGE_RESET_PERIOD_DAILY {

						// case 2 : when the usage reset period is daily
						// For daily reset periods, we need to fetch usage with daily window size
						// and calculate overage per day, then sum the total overage

						// Create usage request with daily window size
						usageRequest := &dto.GetUsageByMeterRequest{
							MeterID:             item.MeterID,
							PriceID:             item.PriceID,
							Price:               matchingCharge.Price,
							ExternalCustomerIDs: extCustomerIDsForUsage,
							StartTime:           item.GetPeriodStart(periodStart),
							EndTime:             item.GetPeriodEnd(periodEnd),
							WindowSize:          types.WindowSizeDay, // Use daily window size
							Filters:             meter.UsageQueryFilters(),
							Meter:               meter,
							Timezone:            sub.Timezone,
						}

						// Get usage data with daily windows
						usageResult, err := eventService.GetUsageByMeter(ctx, usageRequest)
						if err != nil {
							return nil, err
						}

						// Calculate daily limit
						dailyLimit := decimal.NewFromFloat(float64(*matchingEntitlement.UsageLimit))
						totalBillableQuantity := decimal.Zero

						s.Logger.Debug(ctx, "calculating daily usage charges",
							"subscription_id", sub.ID,
							"line_item_id", item.ID,
							"meter_id", item.MeterID,
							"daily_limit", dailyLimit,
							"num_daily_windows", len(usageResult.Results))

						// Process each daily window
						for _, dailyResult := range usageResult.Results {
							dailyUsage := dailyResult.Value

							// Calculate overage for this day: max(0, daily_usage - daily_limit)
							dailyOverage := decimal.Max(decimal.Zero, dailyUsage.Sub(dailyLimit))

							if dailyOverage.GreaterThan(decimal.Zero) {
								// Add to total billable quantity
								totalBillableQuantity = totalBillableQuantity.Add(dailyOverage)

								s.Logger.Debug(ctx, "daily overage calculated",
									"subscription_id", sub.ID,
									"line_item_id", item.ID,
									"date", dailyResult.WindowSize,
									"daily_usage", dailyUsage,
									"daily_limit", dailyLimit,
									"daily_overage", dailyOverage)
							}
						}

						// Use the total billable quantity for calculation
						quantityForCalculation = totalBillableQuantity
						adj := rawQtyBeforeEntitlement.Sub(totalBillableQuantity)
						entitlementAdjustedQty = lo.ToPtr(decimal.Max(adj, decimal.Zero))

					} else if matchingEntitlement.UsageResetPeriod == types.ENTITLEMENT_USAGE_RESET_PERIOD_MONTHLY {

						// case 3 : when the usage reset period is monthly
						// For monthly reset periods, we need to fetch usage with monthly window size
						// and calculate overage per month, then sum the total overage

						// Create usage request with monthly window size
						usageRequest := &dto.GetUsageByMeterRequest{
							MeterID:             item.MeterID,
							PriceID:             item.PriceID,
							Price:               matchingCharge.Price,
							ExternalCustomerIDs: extCustomerIDsForUsage,
							StartTime:           item.GetPeriodStart(periodStart),
							EndTime:             item.GetPeriodEnd(periodEnd),
							BillingAnchor:       &sub.BillingAnchor,
							WindowSize:          types.WindowSizeMonth, // Use monthly window size
							Filters:             meter.UsageQueryFilters(),
							Meter:               meter,
							Timezone:            sub.Timezone,
						}

						// Get usage data with monthly windows
						usageResult, err := eventService.GetUsageByMeter(ctx, usageRequest)
						if err != nil {
							return nil, err
						}

						// Calculate monthly limit
						monthlyLimit := decimal.NewFromFloat(float64(*matchingEntitlement.UsageLimit))
						totalBillableQuantity := decimal.Zero

						s.Logger.Debug(ctx, "calculating monthly usage charges",
							"subscription_id", sub.ID,
							"line_item_id", item.ID,
							"meter_id", item.MeterID,
							"monthly_limit", monthlyLimit,
							"num_monthly_windows", len(usageResult.Results))

						// Process each monthly window
						for _, monthlyResult := range usageResult.Results {
							monthlyUsage := monthlyResult.Value

							// Calculate overage for this month: max(0, monthly_usage - monthly_limit)
							monthlyOverage := decimal.Max(decimal.Zero, monthlyUsage.Sub(monthlyLimit))

							if monthlyOverage.GreaterThan(decimal.Zero) {
								// Add to total billable quantity
								totalBillableQuantity = totalBillableQuantity.Add(monthlyOverage)

								s.Logger.Debug(ctx, "monthly overage calculated",
									"subscription_id", sub.ID,
									"line_item_id", item.ID,
									"month", monthlyResult.WindowSize,
									"monthly_usage", monthlyUsage,
									"monthly_limit", monthlyLimit,
									"monthly_overage", monthlyOverage)
							}
						}

						// Use the total billable quantity for calculation
						quantityForCalculation = totalBillableQuantity
						adj := rawQtyBeforeEntitlement.Sub(totalBillableQuantity)
						entitlementAdjustedQty = lo.ToPtr(decimal.Max(adj, decimal.Zero))

					} else if matchingEntitlement.UsageResetPeriod == types.ENTITLEMENT_USAGE_RESET_PERIOD_NEVER {
						// Calculate usage for never reset entitlements using helper function
						usageAllowed := decimal.NewFromFloat(float64(*matchingEntitlement.UsageLimit))
						quantityForCalculation, err = s.calculateNeverResetUsage(ctx, sub, item, extCustomerIDsForUsage, eventService, periodStart, periodEnd, usageAllowed)
						if err != nil {
							return nil, err
						}
						adj := rawQtyBeforeEntitlement.Sub(quantityForCalculation)
						entitlementAdjustedQty = lo.ToPtr(decimal.Max(adj, decimal.Zero))
					} else {
						usageAllowed := decimal.NewFromFloat(float64(*matchingEntitlement.UsageLimit))
						adjustedQuantity := matchingCharge.QuantityDecimal().Sub(usageAllowed)
						quantityForCalculation = decimal.Max(adjustedQuantity, decimal.Zero)
						adj := rawQtyBeforeEntitlement.Sub(quantityForCalculation)
						entitlementAdjustedQty = lo.ToPtr(decimal.Max(adj, decimal.Zero))
					}

					// Recalculate the amount based on the adjusted quantity (only for non-bucketed meters)
					if matchingCharge.Price != nil {
						// For regular pricing, use standard cost calculation
						adjustedAmount := priceService.CalculateCost(ctx, matchingCharge.Price, quantityForCalculation)
						matchingCharge.SetAmountDecimal(adjustedAmount)
					}
				} else {
					// unlimited usage allowed, so we set the usage quantity for calculation to 0
					quantityForCalculation = decimal.Zero
					matchingCharge.SetAmountDecimal(decimal.Zero)
					entitlementAdjustedQty = lo.ToPtr(decimal.Max(rawQtyBeforeEntitlement, decimal.Zero))
				}
			}
			// For all other cases (no entitlement, disabled entitlement, or overage),
			// use the full quantity and calculate the amount normally

			// Add the amount to total usage cost
			lineItemAmount := matchingCharge.AmountDecimal()

			// Store commitment info separately
			var commitmentInfo *types.CommitmentInfo

			// Apply line-item commitment if configured
			// Line item commitment takes precedence over subscription-level commitment
			if item.HasAnyCommitment() {
				// Defensive check: skip commitment application if Price is nil
				if matchingCharge.Price == nil {
					s.Logger.Debug(ctx, "skipping commitment application due to missing price",
						"subscription_id", sub.ID,
						"line_item_id", item.ID,
						"price_id", item.PriceID)
				} else {
					commitmentCalc := newCommitmentCalculator(s.Logger, priceService)

					// Check if this is window-based commitment
					if item.CommitmentWindowed {
						// For window commitment, we need bucketed values
						// Get meter to access bucket configuration
						meter, ok := meterMap[item.MeterID]
						if !ok {
							return nil, ierr.NewError("meter not found for window commitment").
								WithHint(fmt.Sprintf("Meter with ID %s not found", item.MeterID)).
								WithReportableDetails(map[string]interface{}{
									"meter_id":     item.MeterID,
									"line_item_id": item.ID,
								}).
								Mark(ierr.ErrNotFound)
						}

						// Fetch bucketed usage values
						usageRequest := &dto.GetUsageByMeterRequest{
							MeterID:             item.MeterID,
							PriceID:             item.PriceID,
							Price:               matchingCharge.Price,
							ExternalCustomerIDs: extCustomerIDsForUsage,
							StartTime:           item.GetPeriodStart(periodStart),
							EndTime:             item.GetPeriodEnd(periodEnd),
							WindowSize:          price.ResolveBucketSize(matchingCharge.Price, meter),
							BillingAnchor:       &sub.BillingAnchor,
							Meter:               meter,
							Filters:             meter.UsageQueryFilters(),
							Timezone:            sub.Timezone,
						}

						usageResult, err := eventService.GetUsageByMeter(ctx, usageRequest)
						if err != nil {
							return nil, err
						}

						bucketedValues, bucketStarts := s.fillBucketedValuesForWindowedCommitment(
							item,
							usageResult,
							item.GetPeriodStart(periodStart),
							item.GetPeriodEnd(periodEnd),
							price.ResolveBucketSize(matchingCharge.Price, meter),
							&sub.BillingAnchor,
							meter.Aggregation.Type,
						)

						// Apply window-based commitment
						adjustedAmount, info, err := commitmentCalc.applyWindowCommitmentToLineItem(
							ctx, item, bucketedValues, bucketStarts, matchingCharge.Price)
						if err != nil {
							return nil, err
						}

						lineItemAmount = adjustedAmount
						matchingCharge.SetAmountDecimal(adjustedAmount)
						commitmentInfo = info
					} else {
						// Non-window commitment: apply to aggregated usage cost
						adjustedAmount, info, err := commitmentCalc.applyCommitmentToLineItem(
							ctx, item, lineItemAmount, matchingCharge.Price)
						if err != nil {
							return nil, err
						}

						lineItemAmount = adjustedAmount
						matchingCharge.SetAmountDecimal(adjustedAmount)
						commitmentInfo = info
					}
				}
			}

			// Round line item amount to currency precision before creating invoice line item
			// This ensures all line items use proper currency precision from the start
			// Example: $10.278798 → $10.28 for USD (2 decimals), ¥1023.45 → ¥1023 for JPY (0 decimals)
			roundedLineItemAmount := types.RoundToCurrencyPrecision(lineItemAmount, sub.Currency)

			// Add rounded amount to total to ensure subtotal = sum of rounded line items
			totalUsageCost = totalUsageCost.Add(roundedLineItemAmount)

			// Create metadata for the line item, including overage information if applicable
			metadata := types.Metadata{
				"description": fmt.Sprintf("%s (Usage Charge)", item.DisplayName),
			}

			displayName := lo.ToPtr(item.DisplayName)

			// Add overage specific information
			if matchingCharge.IsOverage {
				metadata[types.MetadataKeyIsOverage] = types.MetadataValueTrue
				metadata[types.MetadataKeyOverageFactor] = fmt.Sprintf("%v", matchingCharge.OverageFactor)
				metadata["description"] = fmt.Sprintf("%s (Overage Charge)", item.DisplayName)
				displayName = lo.ToPtr(fmt.Sprintf("%s (Overage)", item.DisplayName))
			}

			// Add usage reset period metadata if entitlement has daily, monthly, or never reset
			if !matchingCharge.IsOverage && entitlementOk && matchingEntitlement.IsEnabled {
				switch matchingEntitlement.UsageResetPeriod {
				case types.ENTITLEMENT_USAGE_RESET_PERIOD_DAILY:
					metadata[types.MetadataKeyUsageResetPeriod] = "daily"
				case types.ENTITLEMENT_USAGE_RESET_PERIOD_MONTHLY:
					metadata[types.MetadataKeyUsageResetPeriod] = "monthly"
				case types.ENTITLEMENT_USAGE_RESET_PERIOD_NEVER:
					metadata[types.MetadataKeyUsageResetPeriod] = "never"
				}
			}

			s.Logger.Debug(ctx, "usage charges for line item",
				"amount", matchingCharge.Amount,
				"quantity", matchingCharge.Quantity,
				"is_overage", matchingCharge.IsOverage,
				"subscription_id", sub.ID,
				"line_item_id", item.ID,
				"price_id", item.PriceID)

			// Calculate price unit amount if price unit is available
			var priceUnitAmount decimal.Decimal
			if item.PriceUnit != nil {
				priceUnit, err := s.PriceUnitRepo.GetByCode(ctx, lo.FromPtr(item.PriceUnit))
				if err != nil {
					s.Logger.Info(context.Background(), "failed to get price unit",
						"error", err,
						"price_unit", lo.FromPtr(item.PriceUnit),
						"amount", lineItemAmount)
					continue
				}
				convertedAmount, err := priceunit.ConvertToPriceUnitAmount(ctx, lineItemAmount, priceUnit.ConversionRate, priceUnit.BaseCurrency)
				if err != nil {
					s.Logger.Info(context.Background(), "failed to convert amount to price unit",
						"error", err,
						"price_unit", lo.FromPtr(item.PriceUnit),
						"amount", lineItemAmount)
					continue
				}
				priceUnitAmount = convertedAmount
			}

			usageCharges = append(usageCharges, dto.CreateInvoiceLineItemRequest{
				EntityID:                    lo.ToPtr(item.EntityID),
				EntityType:                  lo.ToPtr(string(item.EntityType)),
				PlanDisplayName:             lo.ToPtr(item.PlanDisplayName),
				PriceType:                   lo.ToPtr(string(item.PriceType)),
				PriceID:                     lo.ToPtr(item.PriceID),
				MeterID:                     lo.ToPtr(item.MeterID),
				MeterDisplayName:            lo.ToPtr(item.MeterDisplayName),
				PriceUnit:                   item.PriceUnit,
				PriceUnitAmount:             lo.ToPtr(priceUnitAmount),
				DisplayName:                 displayName,
				Amount:                      roundedLineItemAmount,
				Quantity:                    quantityForCalculation,
				PeriodStart:                 lo.ToPtr(item.GetPeriodStart(periodStart)),
				PeriodEnd:                   lo.ToPtr(item.GetPeriodEnd(periodEnd)),
				SubscriptionLineItemID:      lo.ToPtr(item.ID),
				Metadata:                    metadata,
				CommitmentInfo:              commitmentInfo,
				AdjustedEntitlementQuantity: entitlementAdjustedQty,
			})
		}
	}

	// Add commitment true-up line item if there's remaining commitment
	commitmentAmount := lo.FromPtr(sub.CommitmentAmount)
	overageFactor := lo.FromPtr(sub.OverageFactor)
	hasCommitment := commitmentAmount.GreaterThan(decimal.Zero) && overageFactor.GreaterThan(decimal.NewFromInt(1))

	if hasCommitment {
		// If there's overage, commitment is fully utilized, so no true-up needed
		if !usage.HasOverage && sub.EnableTrueUp {
			remainingCommitment := s.calculateRemainingCommitment(usage, commitmentAmount)

			if remainingCommitment.GreaterThan(decimal.Zero) {
				// Get plan display name from line items
				planDisplayName := ""
				for _, item := range sub.LineItems {
					if item.PlanDisplayName != "" {
						planDisplayName = item.PlanDisplayName
						break
					}
				}
				// Round remaining commitment to currency precision (2 decimal places for most currencies)
				precision := types.GetCurrencyPrecision(sub.Currency)
				roundedRemainingCommitment := remainingCommitment.Round(precision)
				commitmentUtilized := commitmentAmount.Sub(roundedRemainingCommitment)
				trueUpLineItem := dto.CreateInvoiceLineItemRequest{
					EntityID:        lo.ToPtr(sub.PlanID),
					EntityType:      lo.ToPtr(string(types.SubscriptionLineItemEntityTypePlan)),
					PriceType:       lo.ToPtr(string(types.PRICE_TYPE_FIXED)),
					PlanDisplayName: lo.ToPtr(planDisplayName),
					DisplayName:     lo.ToPtr(fmt.Sprintf("%s True Up", planDisplayName)), // Plan display name with true up suffix
					Amount:          roundedRemainingCommitment,
					Quantity:        decimal.NewFromInt(1),
					PeriodStart:     &periodStart,
					PeriodEnd:       &periodEnd,
					PriceID:         lo.ToPtr(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE)),
					Metadata: types.Metadata{
						types.MetadataKeyIsCommitmentTrueup: types.MetadataValueTrue,
						"description":                       "Remaining commitment amount for billing period",
						types.MetadataKeyCommitmentAmount:   commitmentAmount.String(),
						types.MetadataKeyCommitmentUtilized: commitmentUtilized.String(),
					},
				}

				usageCharges = append(usageCharges, trueUpLineItem)
				totalUsageCost = totalUsageCost.Add(roundedRemainingCommitment)
			}
		}
	}

	if len(handledByCommitments) > 0 {
		commitmentLines, commitmentTotal, err := commitments.BillingLines(ctx)
		if err != nil {
			return nil, err
		}

		usageCharges = append(usageCharges, commitmentLines...)
		totalUsageCost = totalUsageCost.Add(commitmentTotal)
	}

	return &dto.CalculateUsageChargesResult{LineItems: usageCharges, TotalAmount: totalUsageCost}, nil
}

// getCumulativePriorBaseFromInvoices derives total_prior_base from prior invoice line items
// for subscriptions with cumulative commitment. Returns (totalPriorBase, hasPriorInvoices).
// When hasPriorInvoices is false, caller should use existing per-period logic.
func (s *billingService) getCumulativePriorBaseFromInvoices(
	ctx context.Context,
	subscriptionID string,
	commitmentStart, periodStart time.Time,
	overageFactor decimal.Decimal,
) (decimal.Decimal, bool, error) {
	filter := types.NewNoLimitInvoiceFilter()
	filter.SubscriptionID = subscriptionID
	filter.PeriodStartGTE = &commitmentStart
	filter.PeriodEndLTE = &periodStart
	filter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusFinalized}
	filter.SkipLineItems = false

	invoices, err := s.InvoiceRepo.List(ctx, filter)
	if err != nil {
		return decimal.Zero, false, err
	}
	if len(invoices) == 0 {
		return decimal.Zero, false, nil
	}

	totalPriorBase := decimal.Zero
	for _, inv := range invoices {
		for _, item := range inv.LineItems {
			// Only usage line items; exclude fixed and true-up
			if item.PriceType == nil || *item.PriceType != string(types.PRICE_TYPE_USAGE) {
				continue
			}
			if item.Metadata != nil {
				if v, ok := item.Metadata[types.MetadataKeyIsCommitmentTrueup]; ok && v == "true" {
					continue
				}
			}
			// Overage line: base = amount / overage_factor; else base = amount
			if item.Metadata != nil {
				if v, ok := item.Metadata[types.MetadataKeyIsOverage]; ok && v == "true" {
					if overageFactor.GreaterThan(decimal.Zero) {
						totalPriorBase = totalPriorBase.Add(item.Amount.Div(overageFactor))
					}
					continue
				}
			}
			totalPriorBase = totalPriorBase.Add(item.Amount)
		}
	}

	return totalPriorBase, true, nil
}

// calculateRemainingCommitment calculates the remaining commitment amount
// that needs to be charged as a true-up
func (s *billingService) calculateRemainingCommitment(
	usage *dto.GetUsageBySubscriptionResponse,
	commitmentAmount decimal.Decimal,
) decimal.Decimal {
	if usage == nil {
		return decimal.Zero
	}

	commitmentUtilized := decimal.NewFromFloat(usage.CommitmentUtilized)
	remainingCommitment := commitmentAmount.Sub(commitmentUtilized)
	return decimal.Max(remainingCommitment, decimal.Zero)
}

// aggregateUsageResultsByWindow reduces multiple results per window (e.g. from group_by)
// into one value per window using the meter aggregation type (SUM or MAX).
func aggregateUsageResultsByWindow(results []events.UsageResult, aggType types.AggregationType) map[time.Time]decimal.Decimal {
	out := make(map[time.Time]decimal.Decimal)
	for _, r := range results {
		existing, ok := out[r.WindowSize]
		if !ok {
			out[r.WindowSize] = r.Value
			continue
		}
		switch aggType {
		case types.AggregationMax:
			if r.Value.GreaterThan(existing) {
				out[r.WindowSize] = r.Value
			}
		default:
			// SUM and others: sum values per window
			out[r.WindowSize] = existing.Add(r.Value)
		}
	}
	return out
}

// fillBucketedValuesForWindowedCommitment returns one value per expected bucket in the period.
// When multiple results exist per bucket (e.g. from group_by), they are aggregated into one
// value per window using aggType (SUM or MAX). When true-up is enabled (top-level OR on
// any commitment time bucket), fills missing buckets (no usage) with zero so that windowed
// commitment true-up is applied to every window. Otherwise returns one value per unique
// window in sorted order.
// fillBucketedValuesForWindowedCommitment returns parallel slices of bucket values
// and their corresponding window starts. The two slices are 1:1 — bucketStarts[i] is
// the start timestamp of the window whose usage is bucketedValues[i]. Returns
// (nil, nil) when there is no usage data to bucket.
func (s *billingService) fillBucketedValuesForWindowedCommitment(
	item *subscription.SubscriptionLineItem,
	usageResult *events.AggregationResult,
	periodStart, periodEnd time.Time,
	bucketSize types.WindowSize,
	billingAnchor *time.Time,
	aggType types.AggregationType,
) ([]decimal.Decimal, []time.Time) {
	if usageResult == nil {
		return nil, nil
	}
	usageByWindow := aggregateUsageResultsByWindow(usageResult.Results, aggType)
	// HasTrueUpEnabled() covers bucket-level true-up too: a line item whose only
	// true-up is on a commitment time bucket must still fill empty windows so the
	// bucket's committed minimum is billed (mirrors the analytics fill gate).
	if !item.HasTrueUpEnabled() {
		// Return one value per unique window in sorted order.
		keys := make([]time.Time, 0, len(usageByWindow))
		for t := range usageByWindow {
			keys = append(keys, t)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i].Before(keys[j]) })
		bucketedValues := make([]decimal.Decimal, len(keys))
		for i, t := range keys {
			bucketedValues[i] = usageByWindow[t]
		}
		return bucketedValues, keys
	}
	expectedStarts := generateBucketStarts(periodStart, periodEnd, bucketSize, billingAnchor)
	if len(expectedStarts) == 0 {
		return nil, nil
	}
	// Always bill every window that has real usage. For EMPTY windows, only fill the
	// ones that can actually true-up: inside a true-up bucket, or out-of-bucket only
	// when the line item's own commitment has true-up (shouldFillWindow). Empty
	// windows that cannot charge bill $0 regardless, so filling them would just
	// inflate the calculation — and for partial bucket configs would synthesize
	// out-of-bucket windows that shouldn't be billed at all.
	bucketedValues := make([]decimal.Decimal, 0, len(expectedStarts))
	bucketStarts := make([]time.Time, 0, len(expectedStarts))
	for _, t := range expectedStarts {
		if v, ok := usageByWindow[t]; ok {
			bucketedValues = append(bucketedValues, v)
			bucketStarts = append(bucketStarts, t)
		} else if shouldFillWindow(item, t) {
			bucketedValues = append(bucketedValues, decimal.Zero)
			bucketStarts = append(bucketStarts, t)
		}
	}
	return bucketedValues, bucketStarts
}

func (s *billingService) CalculateAllCharges(
	ctx context.Context,
	params *dto.CalculateAllChargesParams,
) (*dto.BillingCalculationResult, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	sub := params.Subscription
	usage := params.Usage
	periodStart := params.PeriodStart
	periodEnd := params.PeriodEnd

	fixedResult, err := s.CalculateFixedCharges(ctx, &dto.CalculateFixedChargesParams{
		Subscription:                   sub,
		PeriodStart:                    periodStart,
		PeriodEnd:                      periodEnd,
		OpeningInvoiceAdjustmentAmount: params.OpeningInvoiceAdjustmentAmount,
	})
	if err != nil {
		return nil, err
	}

	usageResult, err := s.CalculateUsageCharges(ctx, &dto.CalculateUsageChargesParams{
		Subscription: sub,
		Usage:        usage,
		PeriodStart:  periodStart,
		PeriodEnd:    periodEnd,
	})
	if err != nil {
		return nil, err
	}

	return &dto.BillingCalculationResult{
		FixedCharges: fixedResult.LineItems,
		UsageCharges: usageResult.LineItems,
		TotalAmount:  fixedResult.TotalAmount.Add(usageResult.TotalAmount),
		Currency:     sub.Currency,
	}, nil
}

// use the attached price without an additional per-item DB call.
func (s *billingService) attachPricesToLineItems(ctx context.Context, lineItems []*subscription.SubscriptionLineItem) error {
	if len(lineItems) == 0 {
		return nil
	}

	var priceIDs []string
	for _, li := range lineItems {
		if li.Price != nil && subscription.ProjectedLineItemOwnerID(li.ID) != "" {
			continue
		}
		priceIDs = append(priceIDs, li.PriceID)
	}

	priceIDs = lo.Uniq(priceIDs)
	if len(priceIDs) == 0 {
		return nil
	}

	prices, err := s.PriceRepo.ListByIDs(ctx, priceIDs)
	if err != nil {
		return err
	}

	priceMap := make(map[string]*priceDomain.Price, len(prices))
	for _, p := range prices {
		priceMap[p.ID] = p
	}

	for _, li := range lineItems {
		if p, ok := priceMap[li.PriceID]; ok {
			li.Price = p
		}
	}
	return nil
}

// periodLineItems returns the line items billed in the period starting at periodStart, with prices attached.
// Line items loaded via GetWithLineItems are filtered by sub.CurrentPeriodStart, so historical periods
// (recalculation, past invoices) reload them by the invoice's period start.
func (s *billingService) periodLineItems(ctx context.Context, subscriptionID string, periodStart time.Time) ([]*subscription.SubscriptionLineItem, error) {
	lineItems, err := listActiveLineItems(ctx, s.SubscriptionLineItemRepo, subscriptionID, periodStart)
	if err != nil {
		return nil, err
	}
	if err := s.attachPricesToLineItems(ctx, lineItems); err != nil {
		return nil, err
	}
	return lineItems, nil
}

func (s *billingService) PrepareSubscriptionInvoiceRequest(
	ctx context.Context,
	params *dto.PrepareSubscriptionInvoiceRequestParams,
) (*dto.CreateInvoiceRequest, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	sub := params.Subscription
	periodStart := params.PeriodStart
	periodEnd := params.PeriodEnd
	referencePoint := params.ReferencePoint
	excludeInvoiceID := params.ExcludeInvoiceID
	asOf := resolveAsOf(params)
	// Validate that the billing period respects subscription end date
	if err := s.validatePeriodAgainstSubscriptionEndDate(sub, periodStart); err != nil {
		return nil, err
	}

	// Line items loaded via GetWithLineItems are filtered by sub.CurrentPeriodStart; for historical
	// periods (recalculation, past invoices) reload using the invoice billing period start.
	lineItems := params.LineItems
	if len(lineItems) == 0 {
		var err error
		lineItems, err = listActiveLineItems(ctx, s.SubscriptionLineItemRepo, sub.ID, periodStart)
		if err != nil {
			return nil, err
		}
	}

	// A price published after signup can add an advance charge to a future opening.
	if sub.PricingMode == types.SubscriptionPricingLatest && referencePoint == types.ReferencePointPeriodStart && periodStart.Equal(sub.StartDate) {
		if err := validateLatestOpening(sub.StartDate, lineItems); err != nil {
			return nil, err
		}
	}

	sub.LineItems = lineItems

	// Attach prices so cost calculations (CalculateFixedCharges, tiers, etc.) have the full price object.
	if err := s.attachPricesToLineItems(ctx, sub.LineItems); err != nil {
		return nil, err
	}

	// Previews stay read-only and bill from the stored grant usage.
	if !referencePoint.IsPreview() && s.EntitlementGrantRepo != nil {
		if err := s.refreshEntitlementGrantsForInvoice(ctx, sub, periodStart, periodEnd, asOf); err != nil {
			return nil, err
		}
	}

	// nothing to invoice default response 0$ invoice
	zeroAmountInvoice, err := s.CreateInvoiceRequestForCharges(ctx, &dto.CreateInvoiceRequestForChargesParams{
		Subscription:   sub,
		Result:         nil,
		PeriodStart:    periodStart,
		PeriodEnd:      periodEnd,
		Description:    "",
		Metadata:       types.Metadata{},
		ReferencePoint: params.ReferencePoint,
	})
	if err != nil {
		return nil, err
	}

	// Calculate next period for advance charges
	nextPeriodStart := periodEnd
	nextPeriodEnd, err := types.NextBillingDate(&types.NextBillingDateParams{
		CurrentPeriodStart:  nextPeriodStart,
		BillingAnchor:       sub.BillingAnchor,
		Unit:                sub.BillingPeriodCount,
		Period:              sub.BillingPeriod,
		SubscriptionEndDate: sub.EndDate,
		Timezone:            sub.Timezone,
	})
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("failed to calculate next billing date").
			Mark(ierr.ErrSystem)
	}

	// Classify line items
	classification := s.ClassifyLineItems(&dto.ClassifyLineItemsParams{
		Subscription:       sub,
		CurrentPeriodStart: periodStart,
		CurrentPeriodEnd:   periodEnd,
		NextPeriodStart:    nextPeriodStart,
		NextPeriodEnd:      nextPeriodEnd,
	})

	var instalments []dto.CreateInvoiceLineItemRequest
	instalmentTotal := decimal.Zero
	if billAt, ok := instalmentBillAt(referencePoint, periodStart, periodEnd); ok {
		if instalments, instalmentTotal, err = s.dueInstalmentLines(ctx, sub, billAt); err != nil {
			return nil, err
		}
	}

	var calculationResult *dto.BillingCalculationResult
	var metadata types.Metadata = make(types.Metadata)

	switch referencePoint {
	case types.ReferencePointPeriodStart:
		// Only include advance charges for current period
		advanceLineItems, err := s.FilterLineItemsToBeInvoiced(ctx, &dto.FilterLineItemsToBeInvoicedParams{
			Subscription:     sub,
			PeriodStart:      periodStart,
			PeriodEnd:        periodEnd,
			LineItems:        classification.CurrentPeriodAdvance,
			ExcludeInvoiceID: excludeInvoiceID,
		})
		if err != nil {
			return nil, err
		}

		if len(advanceLineItems) == 0 && len(instalments) == 0 {
			return zeroAmountInvoice, nil
		}

		calculationResult, err = s.CalculateCharges(ctx, &dto.CalculateChargesParams{
			Subscription:                   sub,
			LineItems:                      advanceLineItems,
			PeriodStart:                    periodStart,
			PeriodEnd:                      periodEnd,
			IncludeUsage:                   false, // No usage for advance
			OpeningInvoiceAdjustmentAmount: params.OpeningInvoiceAdjustmentAmount,
		})
		if err != nil {
			return nil, err
		}

	case types.ReferencePointPeriodEnd:
		// Include both arrear charges for current period and advance charges for next period
		// Use calculateMeterUsageCharges for arrear so cumulative commitment is applied
		arrearLineItems, err := s.FilterLineItemsToBeInvoiced(ctx, &dto.FilterLineItemsToBeInvoicedParams{
			Subscription:     sub,
			PeriodStart:      periodStart,
			PeriodEnd:        periodEnd,
			LineItems:        classification.CurrentPeriodArrear,
			ExcludeInvoiceID: excludeInvoiceID,
		})
		if err != nil {
			return nil, err
		}

		// Then, process advance charges for next period
		advanceLineItems, err := s.FilterLineItemsToBeInvoiced(ctx, &dto.FilterLineItemsToBeInvoicedParams{
			Subscription:     sub,
			PeriodStart:      nextPeriodStart,
			PeriodEnd:        nextPeriodEnd,
			LineItems:        classification.NextPeriodAdvance,
			ExcludeInvoiceID: excludeInvoiceID,
		})
		if err != nil {
			return nil, err
		}

		// Combine both sets of line items
		combinedLineItems := append(arrearLineItems, advanceLineItems...)
		if len(combinedLineItems) == 0 && len(instalments) == 0 {
			// A parent that ended this period has nothing of its own left, but still bills its children.
			return s.mergeGroupedInvoicingChildren(ctx, sub, zeroAmountInvoice, periodStart, periodEnd, referencePoint)
		}

		// For current period arrear charges (meter_usage path when enabled for
		// cumulative commitment support; falls back to raw-events CalculateCharges otherwise)
		arrearResult, err := s.calculateMeterUsageCharges(
			ctx,
			types.UsageSourceInvoiceCreation,
			sub,
			arrearLineItems,
			periodStart,
			periodEnd,
			classification.HasUsageCharges, // Include usage for arrear
			&asOf,
			lineItems,
		)
		if err != nil {
			return nil, err
		}

		// For next period advance charges
		advanceResult, err := s.calculateMeterUsageCharges(
			ctx,
			types.UsageSourceInvoiceCreation,
			sub,
			advanceLineItems,
			nextPeriodStart,
			nextPeriodEnd,
			false, // No usage for advance
			&asOf,
			nil,
		)
		if err != nil {
			return nil, err
		}

		// Combine results
		calculationResult = &dto.BillingCalculationResult{
			FixedCharges: append(arrearResult.FixedCharges, advanceResult.FixedCharges...),
			UsageCharges: arrearResult.UsageCharges, // Only arrear has usage
			TotalAmount:  arrearResult.TotalAmount.Add(advanceResult.TotalAmount),
			Currency:     sub.Currency,
		}

	case types.ReferencePointPreview, types.ReferencePointRevenueFacts:
		// Both include current-period arrear and next-period advance without
		// filtering already-invoiced items; usage reads meter_usage (FINAL).
		// revenue_facts matches preview today — split this arm when the rollup
		// needs facts-only behavior (e.g. coupon application without DB writes).

		// For current period arrear charges
		arrearResult, err := s.calculateMeterUsageCharges(
			ctx,
			types.UsageSourceInvoiceCreation,
			sub,
			classification.CurrentPeriodArrear,
			periodStart,
			periodEnd,
			classification.HasUsageCharges, // Include usage for arrear
			&asOf,
			lineItems,
		)
		if err != nil {
			return nil, err
		}

		// For next period advance charges
		advanceResult, err := s.calculateMeterUsageCharges(
			ctx,
			types.UsageSourceInvoiceCreation,
			sub,
			classification.NextPeriodAdvance,
			nextPeriodStart,
			nextPeriodEnd,
			false, // No usage for advance
			&asOf,
			nil,
		)
		if err != nil {
			return nil, err
		}

		// Combine results
		calculationResult = &dto.BillingCalculationResult{
			FixedCharges: append(arrearResult.FixedCharges, advanceResult.FixedCharges...),
			UsageCharges: arrearResult.UsageCharges, // Only arrear has usage
			TotalAmount:  arrearResult.TotalAmount.Add(advanceResult.TotalAmount),
			Currency:     sub.Currency,
		}

		metadata[types.MetadataKeyIsPreview] = types.MetadataValueTrue

	case types.ReferencePointInternalPreview:
		// Same as ReferencePointPreview but uses CalculateCharges (regular usage path)
		// instead of calculateMeterUsageCharges (ClickHouse FINAL meter_usage path).

		// For current period arrear charges
		arrearResult, err := s.CalculateCharges(ctx, &dto.CalculateChargesParams{
			Subscription: sub,
			LineItems:    classification.CurrentPeriodArrear,
			PeriodStart:  periodStart,
			PeriodEnd:    periodEnd,
			IncludeUsage: classification.HasUsageCharges, // Include usage for arrear
		})
		if err != nil {
			return nil, err
		}

		// For next period advance charges
		advanceResult, err := s.CalculateCharges(ctx, &dto.CalculateChargesParams{
			Subscription: sub,
			LineItems:    classification.NextPeriodAdvance,
			PeriodStart:  nextPeriodStart,
			PeriodEnd:    nextPeriodEnd,
			IncludeUsage: false, // No usage for advance
		})
		if err != nil {
			return nil, err
		}

		// Combine results
		calculationResult = &dto.BillingCalculationResult{
			FixedCharges: append(arrearResult.FixedCharges, advanceResult.FixedCharges...),
			UsageCharges: arrearResult.UsageCharges, // Only arrear has usage
			TotalAmount:  arrearResult.TotalAmount.Add(advanceResult.TotalAmount),
			Currency:     sub.Currency,
		}

		metadata[types.MetadataKeyIsPreview] = types.MetadataValueTrue

	case types.ReferencePointCancel:
		// for cancel, include arrear line items only using meter_usage for cumulative commitment
		arrearLineItems, err := s.FilterLineItemsToBeInvoiced(ctx, &dto.FilterLineItemsToBeInvoicedParams{
			Subscription:     sub,
			PeriodStart:      periodStart,
			PeriodEnd:        periodEnd,
			LineItems:        classification.CurrentPeriodArrear,
			ExcludeInvoiceID: excludeInvoiceID,
		})
		if err != nil {
			return nil, err
		}

		// For current period arrear charges
		arrearResult, err := s.calculateMeterUsageCharges(
			ctx,
			types.UsageSourceInvoiceCreation,
			sub,
			arrearLineItems,
			periodStart,
			periodEnd,
			true, // Include usage for arrear
			&asOf,
			lineItems,
		)
		if err != nil {
			return nil, err
		}

		calculationResult = &dto.BillingCalculationResult{
			FixedCharges: arrearResult.FixedCharges,
			UsageCharges: arrearResult.UsageCharges, // Only arrear has usage
			TotalAmount:  arrearResult.TotalAmount,
			Currency:     sub.Currency,
		}

	default:
		return nil, ierr.NewError("invalid reference point").
			WithHint(fmt.Sprintf("Reference point '%s' is not supported", referencePoint)).
			Mark(ierr.ErrValidation)
	}

	calculationResult.FixedCharges = append(calculationResult.FixedCharges, instalments...)
	calculationResult.TotalAmount = calculationResult.TotalAmount.Add(instalmentTotal)

	// Create invoice request for the calculated charges
	invReq, err := s.CreateInvoiceRequestForCharges(ctx, &dto.CreateInvoiceRequestForChargesParams{
		Subscription:   sub,
		Result:         calculationResult,
		PeriodStart:    periodStart,
		PeriodEnd:      periodEnd,
		Metadata:       metadata,
		ReferencePoint: referencePoint,
	})
	if err != nil {
		return nil, err
	}

	return s.mergeGroupedInvoicingChildren(ctx, sub, invReq, periodStart, periodEnd, referencePoint)
}

// mergeGroupedInvoicingChildren adds a parent's grouped_invoicing children's charges to its invoice request.
func (s *billingService) mergeGroupedInvoicingChildren(
	ctx context.Context,
	sub *subscription.Subscription,
	invReq *dto.CreateInvoiceRequest,
	periodStart, periodEnd time.Time,
	referencePoint types.InvoiceReferencePoint,
) (*dto.CreateInvoiceRequest, error) {
	if sub.SubscriptionType == types.SubscriptionTypeParent {
		children, err := getGroupedInvoicingChildren(ctx, s.ServiceParams, sub, false)
		if err != nil {
			return nil, err
		}

		for _, child := range children {
			// NOTE: ExcludeInvoiceID and OpeningInvoiceAdjustmentAmount from the parent params
			// are intentionally not forwarded here.
			//   - ExcludeInvoiceID: child subscriptions maintain their own invoice history;
			//     filtering is done independently per child.
			//   - OpeningInvoiceAdjustmentAmount: plan-change opening credits apply only to the
			//     parent subscription's line items, not to grouped-invoicing children.
			childReq, err := s.PrepareSubscriptionInvoiceRequest(ctx, &dto.PrepareSubscriptionInvoiceRequestParams{
				Subscription:   child,
				PeriodStart:    periodStart,
				PeriodEnd:      periodEnd,
				ReferencePoint: referencePoint,
			})
			if err != nil {
				return nil, err
			}
			for i := range childReq.LineItems {
				childReq.LineItems[i].SubscriptionID = lo.ToPtr(child.ID)
				if child.CustomerID != "" {
					if childReq.LineItems[i].Metadata == nil {
						childReq.LineItems[i].Metadata = types.Metadata{}
					}
					childReq.LineItems[i].Metadata[types.InvoiceLineItemMetadataKeyChildCustomerID] = child.CustomerID
				}
			}
			invReq.LineItems = append(invReq.LineItems, childReq.LineItems...)
			invReq.LineItemCoupons = append(invReq.LineItemCoupons, childReq.LineItemCoupons...)
		}
		// Recalculate totals from merged line items
		if len(children) > 0 {
			var subtotal decimal.Decimal
			for _, li := range invReq.LineItems {
				subtotal = subtotal.Add(li.Amount)
			}
			invReq.Subtotal = subtotal
			invReq.Total = subtotal
			invReq.AmountDue = subtotal
		}
	}

	return invReq, nil
}

func (s *billingService) CollectRoundOff(ctx context.Context, params *dto.CollectRoundOffParams) (*dto.CreateInvoiceRequest, error) {
	updated := *params.Invoice
	updated.LineItems = slices.Clone(params.Invoice.LineItems)

	lines := updated.LineItems
	total := decimal.Zero
	differences := make(map[string]decimal.Decimal)
	lastLineIndexes := make(map[string]int)
	periodStarts := make(map[string][]time.Time)
	subscriptionIDs := []string{lo.FromPtr(updated.SubscriptionID)}
	for i, line := range lines {
		total = total.Add(line.Amount)
		if line.RoundingDifference == nil {
			continue
		}

		charge := lo.FromPtr(line.SubscriptionLineItemID)
		differences[charge] = differences[charge].Add(*line.RoundingDifference)
		lastLineIndexes[charge] = i
		periodStarts[charge] = append(periodStarts[charge], lo.FromPtr(line.PeriodStart))
		// A grouped invoice also bills its child subscriptions.
		if line.SubscriptionID != nil {
			subscriptionIDs = append(subscriptionIDs, *line.SubscriptionID)
		}
	}
	if len(differences) == 0 {
		return &updated, nil
	}

	otherInvoices, err := s.InvoiceLineItemRepo.GetRoundingDifferences(ctx, invoice.RoundingDifferencesRequest{
		SubscriptionIDs:          lo.Uniq(subscriptionIDs),
		PeriodStartsByLineItemID: periodStarts,
		ExcludeInvoiceID:         params.ExcludeInvoiceID,
	})
	if err != nil {
		return nil, err
	}

	for _, preview := range params.EarlierPreviews {
		for _, line := range preview.LineItems {
			charge := lo.FromPtr(line.SubscriptionLineItemID)
			otherInvoices[charge] = otherInvoices[charge].Add(lo.FromPtr(line.RoundingDifference))
		}
	}

	precision := types.GetCurrencyPrecision(updated.Currency)
	collected := decimal.Zero
	for i := range lines {
		line := &lines[i]
		charge := lo.FromPtr(line.SubscriptionLineItemID)
		if line.RoundingDifference == nil || lastLineIndexes[charge] != i {
			continue
		}

		// Rounded before cutting to full cents: 3 × 0.003333333333333 is 0.009999999999999, a full cent.
		owed := differences[charge].Add(otherInvoices[charge])
		cents := owed.Round(6).Truncate(precision)

		// A cent that would take the line or the invoice below zero stays owed. A negative invoice bills zero, so a cent
		// added to it would count as collected without being billed.
		invoiceTotal := total.Add(collected)
		if invoiceTotal.IsNegative() || decimal.Min(line.Amount, invoiceTotal).Add(cents).IsNegative() {
			cents = decimal.Zero
		}

		line.Amount = line.Amount.Add(cents)
		line.RoundingDifference = lo.ToPtr(line.RoundingDifference.Sub(cents))
		collected = collected.Add(cents)
	}

	updated.Subtotal = updated.Subtotal.Add(collected)
	updated.Total = updated.Total.Add(collected)
	updated.AmountDue = updated.AmountDue.Add(collected)
	return &updated, nil
}

// validatePeriodAgainstSubscriptionEndDate ensures billing periods don't exceed subscription end date
func (s *billingService) validatePeriodAgainstSubscriptionEndDate(
	sub *subscription.Subscription,
	periodStart time.Time,
) error {
	// If no end date, no validation needed
	if sub.EndDate == nil {
		return nil
	}

	// Period start should not be after subscription end date
	if periodStart.After(*sub.EndDate) {
		return ierr.NewError("billing period starts after subscription end date").
			WithHint("Cannot bill for periods that start after subscription has ended").
			WithReportableDetails(map[string]interface{}{
				"subscription_id":       sub.ID,
				"period_start":          periodStart,
				"subscription_end_date": *sub.EndDate,
			}).
			Mark(ierr.ErrValidation)
	}

	return nil
}
func (s *billingService) checkIfChargeInvoiced(
	invoice *invoice.Invoice,
	charge *subscription.SubscriptionLineItem,
	periodStart,
	periodEnd time.Time,
) bool {
	for _, item := range invoice.LineItems {
		if lo.FromPtr(item.PriceID) != charge.PriceID {
			continue
		}
		if item.PeriodStart == nil || item.PeriodEnd == nil {
			continue
		}
		/*
			Match when the invoice line's period equals the given window (original behaviour) or overlaps it.
			Equal: lineStart == periodStart && lineEnd == periodEnd (e.g. monthly line on monthly sub).
			Overlap: lineStart < periodEnd && lineEnd > periodStart (e.g. quarterly line Jan–Mar vs window Jan 1–31).
		*/
		exactMatch := item.PeriodStart.Equal(periodStart) && item.PeriodEnd.Equal(periodEnd)
		overlap := item.PeriodStart.Before(periodEnd) && item.PeriodEnd.After(periodStart)
		if !exactMatch && !overlap {
			continue
		}
		return true
	}
	return false
}

// ClassifyLineItems classifies line items based on cadence and type
func (s *billingService) ClassifyLineItems(
	params *dto.ClassifyLineItemsParams,
) *dto.LineItemClassification {
	sub := params.Subscription
	currentPeriodStart := params.CurrentPeriodStart
	currentPeriodEnd := params.CurrentPeriodEnd
	nextPeriodStart := params.NextPeriodStart
	nextPeriodEnd := params.NextPeriodEnd
	result := &dto.LineItemClassification{
		CurrentPeriodAdvance: make([]*subscription.SubscriptionLineItem, 0),
		CurrentPeriodArrear:  make([]*subscription.SubscriptionLineItem, 0),
		NextPeriodAdvance:    make([]*subscription.SubscriptionLineItem, 0),
		HasUsageCharges:      false,
	}

	/*
		Classify each line item into advance/arrear buckets for the current (and next) invoice period.

		Fixed charges:
		- Equal period (line item = sub, e.g. both monthly): include by cadence; no period-matching.
		- Longer period (line item > sub, e.g. quarterly on monthly): use FindMatchingLineItemPeriodForInvoice
		  to see if a line-item period falls in the invoice window. Advance = period start in window;
		  arrear = period end in window. No match for current → skip current; advance items can still match next → NextPeriodAdvance.
	*/
	for _, item := range sub.LineItems {
		// Usage: always set flag; arrear usage goes to CurrentPeriodArrear (no period-matching for usage here).
		if item.PriceType == types.PRICE_TYPE_USAGE {
			result.HasUsageCharges = true
			if item.InvoiceCadence == types.InvoiceCadenceArrear {
				result.CurrentPeriodArrear = append(result.CurrentPeriodArrear, item)
			}
			continue
		}

		if item.PriceType != types.PRICE_TYPE_FIXED {
			continue
		}

		// ONETIME charges: classified by whether the line item start (billing date) falls in the period.
		// They are never auto-added to both current and next (unlike RECURRING ADVANCE).
		// FilterLineItemsToBeInvoiced prevents double-billing if the charge was already invoiced.
		if item.BillingPeriod == types.BILLING_PERIOD_ONETIME {
			billingDate := item.StartDate
			if item.InvoiceCadence == types.InvoiceCadenceAdvance {
				// Advance: billing date in [currentPeriodStart, currentPeriodEnd)
				if !billingDate.Before(currentPeriodStart) && billingDate.Before(currentPeriodEnd) {
					result.CurrentPeriodAdvance = append(result.CurrentPeriodAdvance, item)
				}
				// Also check if billing date falls in the next period window
				if !billingDate.Before(nextPeriodStart) && billingDate.Before(nextPeriodEnd) {
					result.NextPeriodAdvance = append(result.NextPeriodAdvance, item)
				}
			} else {
				// Arrear: billing date in (currentPeriodStart, currentPeriodEnd]; the first period also owns the sub start
				firstPeriodStart := currentPeriodStart.Equal(sub.StartDate) && billingDate.Equal(sub.StartDate)
				if (billingDate.After(currentPeriodStart) || firstPeriodStart) && !billingDate.After(currentPeriodEnd) {
					result.CurrentPeriodArrear = append(result.CurrentPeriodArrear, item)
				}
			}
			continue
		}

		/*
			Fixed, longer billing period than subscription (e.g. quarterly line on monthly sub).
			Check once whether the line item has a period in the current window, and for advance items once for the next window.
			Match current → add to CurrentPeriodAdvance or CurrentPeriodArrear by cadence; if advance and matches next → also add to NextPeriodAdvance.
			No match for current → skip for current; no match for next → add only to NextPeriodAdvance.
		*/
		if types.IsLongerCadence(item.BillingPeriod, item.BillingPeriodCount, sub.BillingPeriod, sub.BillingPeriodCount) {
			anchor := longerItemAnchor(sub, item)
			resCurrent, errCurrent := FindMatchingLineItemPeriodForInvoice(FindMatchingLineItemPeriodInput{
				Item:           item,
				Anchor:         anchor,
				PeriodStart:    currentPeriodStart,
				PeriodEnd:      currentPeriodEnd,
				InvoiceCadence: item.InvoiceCadence,
				Timezone:       sub.Timezone,
			})
			hasPeriodInCurrentWindow := errCurrent == nil && resCurrent.Ok
			var hasPeriodInNextWindow bool
			if item.InvoiceCadence == types.InvoiceCadenceAdvance {
				resNext, errNext := FindMatchingLineItemPeriodForInvoice(FindMatchingLineItemPeriodInput{
					Item:           item,
					Anchor:         anchor,
					PeriodStart:    nextPeriodStart,
					PeriodEnd:      nextPeriodEnd,
					InvoiceCadence: types.InvoiceCadenceAdvance,
					Timezone:       sub.Timezone,
				})
				hasPeriodInNextWindow = errNext == nil && resNext.Ok
			}
			// No match for current: skip current; advance items that match next go to NextPeriodAdvance only.
			if !hasPeriodInCurrentWindow {
				if item.InvoiceCadence == types.InvoiceCadenceAdvance && hasPeriodInNextWindow {
					result.NextPeriodAdvance = append(result.NextPeriodAdvance, item)
				}
				continue
			}
			// Match for current: add to current by cadence; advance items that match next also go to NextPeriodAdvance.
			if item.InvoiceCadence == types.InvoiceCadenceAdvance {
				result.CurrentPeriodAdvance = append(result.CurrentPeriodAdvance, item)
				if hasPeriodInNextWindow {
					result.NextPeriodAdvance = append(result.NextPeriodAdvance, item)
				}
			} else {
				result.CurrentPeriodArrear = append(result.CurrentPeriodArrear, item)
			}
			continue
		}

		// Fixed, equal billing period: existing behavior (advance → both slices; arrear → CurrentPeriodArrear).
		if item.InvoiceCadence == types.InvoiceCadenceAdvance {
			result.CurrentPeriodAdvance = append(result.CurrentPeriodAdvance, item)
			// Only include in next period if still active after that period starts.
			// Ended items were already handled via proration invoices and must not be
			// re-billed; an item ending exactly at nextPeriodStart covers nothing of it.
			if item.EndDate.IsZero() || item.EndDate.After(nextPeriodStart) {
				result.NextPeriodAdvance = append(result.NextPeriodAdvance, item)
			}
		}
		if item.InvoiceCadence == types.InvoiceCadenceArrear {
			result.CurrentPeriodArrear = append(result.CurrentPeriodArrear, item)
		}
	}

	return result
}

// FilterLineItemsToBeInvoiced filters the line items to be invoiced for the given period
// by checking if an invoice already exists for those line items and period
func (s *billingService) FilterLineItemsToBeInvoiced(
	ctx context.Context,
	params *dto.FilterLineItemsToBeInvoicedParams,
) ([]*subscription.SubscriptionLineItem, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	sub := params.Subscription
	periodStart := params.PeriodStart
	periodEnd := params.PeriodEnd
	lineItems := params.LineItems
	excludeInvoiceID := params.ExcludeInvoiceID
	// If no line items to process, return empty slice immediately
	if len(lineItems) == 0 {
		return []*subscription.SubscriptionLineItem{}, nil
	}

	// Validate period against subscription end date
	if sub.EndDate != nil && !periodStart.Before(*sub.EndDate) {
		s.Logger.Debug(ctx, "period starts at or after subscription end date, no line items to invoice",
			"subscription_id", sub.ID,
			"period_start", periodStart,
			"subscription_end_date", *sub.EndDate)
		return []*subscription.SubscriptionLineItem{}, nil
	}

	filteredLineItems := make([]*subscription.SubscriptionLineItem, 0, len(lineItems))

	// Get existing invoices for this period
	invoiceFilter := types.NewNoLimitInvoiceFilter()
	invoiceFilter.SubscriptionID = sub.ID
	invoiceFilter.InvoiceType = types.InvoiceTypeSubscription
	invoiceFilter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusDraft, types.InvoiceStatusFinalized}
	invoiceFilter.TimeRangeFilter = &types.TimeRangeFilter{
		StartTime: lo.ToPtr(periodStart),
		EndTime:   lo.ToPtr(periodEnd),
	}

	if sub.PricingMode == types.SubscriptionPricingLatest {
		// The previous closing invoice can contain this opening's advance.
		invoiceFilter.TimeRangeFilter = nil
		invoiceFilter.PeriodEndGTE = &periodStart
		invoiceFilter.PeriodStartLTE = &periodEnd
	}

	invoices, err := s.InvoiceRepo.List(ctx, invoiceFilter)
	if err != nil {
		return nil, err
	}

	// If no invoices exist, return all line items
	if len(invoices) == 0 {
		s.Logger.Debug(ctx, "no existing invoices found for period, including all line items",
			"subscription_id", sub.ID,
			"period_start", periodStart,
			"period_end", periodEnd,
			"num_line_items", len(lineItems))
		return lineItems, nil
	}

	if sub.PricingMode == types.SubscriptionPricingLatest {
		return s.unbilledPlanCharges(ctx, invoices, params)
	}

	// Check line items against existing invoices to determine which are not yet invoiced
	for _, lineItem := range lineItems {
		lineItemInvoiced := false

		for _, invoice := range invoices {
			if excludeInvoiceID != "" && invoice.ID == excludeInvoiceID {
				continue
			}
			if s.checkIfChargeInvoiced(invoice, lineItem, periodStart, periodEnd) {
				lineItemInvoiced = true
				break
			}
		}

		// Include line item only if it has not been invoiced yet
		if !lineItemInvoiced {
			filteredLineItems = append(filteredLineItems, lineItem)
		}
	}

	s.Logger.Debug(ctx, "filtered line items to be invoiced",
		"subscription_id", sub.ID,
		"period_start", periodStart,
		"period_end", periodEnd,
		"total_line_items", len(lineItems),
		"filtered_line_items", len(filteredLineItems))

	return filteredLineItems, nil
}

func (s *billingService) CalculateCharges(
	ctx context.Context,
	params *dto.CalculateChargesParams,
) (*dto.BillingCalculationResult, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	sub := params.Subscription
	lineItems := params.LineItems
	periodStart := params.PeriodStart
	periodEnd := params.PeriodEnd
	includeUsage := params.IncludeUsage

	// Create a filtered subscription with only the specified line items
	filteredSub := *sub
	filteredSub.LineItems = lineItems

	// Get usage data if needed
	var usage *dto.GetUsageBySubscriptionResponse
	var err error

	if includeUsage {
		subscriptionService := NewSubscriptionService(s.ServiceParams)
		usage, err = subscriptionService.GetUsageBySubscription(ctx, &dto.GetUsageBySubscriptionRequest{
			SubscriptionID: sub.ID,
			StartTime:      periodStart,
			EndTime:        periodEnd,
		})
		if err != nil {
			return nil, err
		}
	}

	// Calculate charges
	return s.CalculateAllCharges(ctx, &dto.CalculateAllChargesParams{
		Subscription:                   &filteredSub,
		Usage:                          usage,
		PeriodStart:                    periodStart,
		PeriodEnd:                      periodEnd,
		OpeningInvoiceAdjustmentAmount: params.OpeningInvoiceAdjustmentAmount,
	})
}

// SumUsageAmountForSubscription is a thin public wrapper over
// calculateMeterUsageCharges that returns just the summed USAGE cost. Used by
// callers (e.g. auto-invoice threshold checks) that need the priced-usage
// number the resulting invoice would show, not raw meter aggregation.
func (s *billingService) SumUsageAmountForSubscription(
	ctx context.Context,
	sub *subscription.Subscription,
	periodStart, periodEnd time.Time,
) (decimal.Decimal, error) {
	result, err := s.calculateMeterUsageCharges(ctx, types.UsageSourceInvoiceCreation, sub, sub.LineItems, periodStart, periodEnd, true, nil, nil)
	if err != nil {
		return decimal.Zero, err
	}
	total := decimal.Zero
	for _, line := range result.UsageCharges {
		total = total.Add(line.Amount)
	}
	return total, nil
}

// calculateMeterUsageCharges computes fixed + usage charges for the given
// line items over [periodStart, periodEnd).
//
// Fan-out contract: USAGE line items whose cadence strictly divides the
// subscription cadence (e.g. monthly metered on quarterly sub) trigger one
// GetMeterUsageBySubscription call per sub-window and emit one line item per
// sub-window. Same-cadence USAGE line items keep today's single-call behavior.
//
// periodLineItems, when set, are the active line items at periodStart. source sets how usage is read:
// only invoice creation deduplicates with FINAL.
func (s *billingService) calculateMeterUsageCharges(
	ctx context.Context,
	source types.UsageSource,
	sub *subscription.Subscription,
	lineItems []*subscription.SubscriptionLineItem,
	periodStart,
	periodEnd time.Time,
	includeUsage bool,
	asOfOverride *time.Time,
	periodLineItems []*subscription.SubscriptionLineItem,
) (*dto.BillingCalculationResult, error) {
	filteredSub := *sub
	filteredSub.LineItems = lineItems

	// Paused time bills no usage, and prorated paused time is taken off arrear fixed charges.
	pauses, err := s.SubRepo.ListPauses(ctx, sub.ID)
	if err != nil {
		return nil, err
	}
	stretches := pausedStretches(pauses, periodStart, periodEnd)
	pausedPeriods := lo.Map(stretches, func(st pausedStretch, _ int) types.Period { return st.period })

	// Fixed charges (all of them, one call — CalculateFixedCharges fans out per item).
	fixedResult, err := s.CalculateFixedCharges(ctx, &dto.CalculateFixedChargesParams{
		Subscription:          &filteredSub,
		PeriodStart:           periodStart,
		PeriodEnd:             periodEnd,
		ProratedPausedPeriods: proratedPausedPeriods(stretches),
	})
	if err != nil {
		return nil, err
	}

	allUsage := make([]dto.CreateInvoiceLineItemRequest, 0)
	totalUsage := decimal.Zero

	if includeUsage {
		subscriptionService := NewSubscriptionService(s.ServiceParams)

		// Partition USAGE line items by cadence key (period + count). Items in
		// the same cadence group share window boundaries, so one usage query
		// per (group, window) covers them all.
		type cadenceKey struct {
			Period types.BillingPeriod
			Count  int
		}
		groups := make(map[cadenceKey][]*subscription.SubscriptionLineItem)
		for _, item := range lineItems {
			if item.PriceType != types.PRICE_TYPE_USAGE {
				continue
			}
			count := item.BillingPeriodCount
			if count <= 0 {
				count = 1
			}
			k := cadenceKey{Period: item.BillingPeriod, Count: count}
			groups[k] = append(groups[k], item)
		}

		for _, groupItems := range groups {
			windows, err := usageWindows(periodStart, periodEnd, groupItems[0], sub)
			if err != nil {
				return nil, err
			}
			for _, w := range windows {
				windowSub := *sub
				windowSub.LineItems = groupItems

				// Inherited subs bill the parent's line items.
				var windowLineItems []*subscription.SubscriptionLineItem
				if len(periodLineItems) > 0 && w.Start.Equal(periodStart) && sub.SubscriptionType != types.SubscriptionTypeInherited {
					windowLineItems = slices.Clone(periodLineItems)
				}

				usage, err := subscriptionService.GetMeterUsageBySubscription(ctx, &dto.GetUsageBySubscriptionRequest{
					SubscriptionID: sub.ID,
					StartTime:      w.Start,
					EndTime:        w.End,
					Source:         string(source),
					LineItems:      windowLineItems,
					PausedPeriods:  pausedPeriods,
				})
				if err != nil {
					return nil, err
				}

				lines, cost, err := s.CalculateMeterUsageCharges(ctx, &windowSub, usage, w.Start, w.End, source, asOfOverride)
				if err != nil {
					return nil, err
				}
				allUsage = append(allUsage, lines...)
				totalUsage = totalUsage.Add(cost)
			}
		}
	}

	return &dto.BillingCalculationResult{
		FixedCharges: fixedResult.LineItems,
		UsageCharges: allUsage,
		TotalAmount:  fixedResult.TotalAmount.Add(totalUsage),
		Currency:     sub.Currency,
	}, nil
}

// subscriptionInvoiceDueDate returns the due date of a subscription invoice issued at issueDate: subscription
// payment terms, else tenant payment terms, else tenant due_date_days. Months use the subscription's timezone.
func subscriptionInvoiceDueDate(sub *subscription.Subscription, invoiceConfig types.InvoiceConfig, issueDate time.Time) time.Time {
	if loc, err := time.LoadLocation(sub.Timezone); err == nil {
		issueDate = issueDate.In(loc)
	}
	dueDate, ok := lo.FromPtr(sub.PaymentTermsType).DueDate(lo.FromPtr(sub.PaymentTermsDays), issueDate)
	if !ok {
		tenantType, tenantDays := lo.FromPtr(invoiceConfig.PaymentTerms).Parts()
		dueDate, ok = lo.FromPtr(tenantType).DueDate(lo.FromPtr(tenantDays), issueDate)
	}
	if !ok {
		dueDate = issueDate.AddDate(0, 0, lo.FromPtr(invoiceConfig.DueDateDays))
	}
	return dueDate.UTC()
}

// CreateInvoiceRequestForCharges creates an invoice for the given charges
func (s *billingService) CreateInvoiceRequestForCharges(
	ctx context.Context,
	params *dto.CreateInvoiceRequestForChargesParams,
) (*dto.CreateInvoiceRequest, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	sub := params.Subscription
	result := params.Result
	periodStart := params.PeriodStart
	periodEnd := params.PeriodEnd
	description := params.Description
	metadata := params.Metadata
	// Get invoice config for tenant
	settingsSvc := NewSettingsService(s.ServiceParams).(*settingsService)
	invoiceConfig, err := GetSetting[types.InvoiceConfig](
		settingsSvc,
		ctx,
		types.SettingKeyInvoiceConfig,
	)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to get invoice configuration").
			Mark(ierr.ErrValidation)
	}

	// Provisional due date, counted from the invoice's billing boundary, else period end or now if later.
	issueDate := clock.Now()
	if periodEnd.After(issueDate) {
		issueDate = periodEnd
	}
	reason := lo.CoalesceOrEmpty(params.BillingReason, types.InvoiceBillingReasonSubscriptionCycle)
	issueDate = lo.FromPtrOr(invoice.IssueDateFor(reason, &periodStart, &periodEnd), issueDate)
	invoiceDueDate := subscriptionInvoiceDueDate(sub, invoiceConfig, issueDate)

	if result == nil {
		// prepare result for zero amount invoice
		result = &dto.BillingCalculationResult{
			TotalAmount:  decimal.Zero,
			Currency:     sub.Currency,
			FixedCharges: make([]dto.CreateInvoiceLineItemRequest, 0),
			UsageCharges: make([]dto.CreateInvoiceLineItemRequest, 0),
		}
	}

	// Revenue facts record zero-revenue periods, so they always keep zero value lines.
	if !invoiceConfig.IncludeZeroValueLineItems && params.ReferencePoint != types.ReferencePointRevenueFacts {
		filtered := *result
		filtered.UsageCharges = lo.Filter(result.UsageCharges, func(item dto.CreateInvoiceLineItemRequest, _ int) bool {
			return !(item.Quantity.IsZero() && item.Amount.IsZero())
		})
		result = &filtered
	}

	// Must run before coupon selection below, which keys off the set of price IDs
	// on the invoice — a set the merge preserves.
	result = applyLineItemGrouping(sub, result)

	// Apply Coupons if any - both subscription level and line item level.
	// Selection mechanics (fetch active associations + split sub/line + price mapping) are shared
	// with the analytics path via selectSubscriptionCoupons; billing supplies its own validation
	// predicate (ValidateCoupon over the eager-loaded coupon).
	couponValidationService := NewCouponValidationService(s.ServiceParams)
	filter := func(c *coupon.Coupon, _ *coupon_association.CouponAssociation) bool {
		return couponValidationService.ValidateCoupon(ctx, *c, sub) == nil
	}
	sel, err := selectSubscriptionCoupons(ctx, s.ServiceParams, []*subscription.Subscription{sub}, periodStart, periodEnd, filter)
	if err != nil {
		return nil, err
	}
	validCoupons, validLineItemCoupons := invoiceCouponsFromSelection(sel, append(result.FixedCharges, result.UsageCharges...))

	// Resolve tax rates for invoice level (invoice-level only per scope)
	// Prepare minimal request for tax resolution using subscription context
	// Use invoicing customer ID if available, otherwise fallback to subscription customer ID
	invoicingCustomerID := sub.GetInvoicingCustomerID()
	taxService := NewTaxService(s.ServiceParams)
	taxPrepareReq := dto.CreateInvoiceRequest{
		SubscriptionID: lo.ToPtr(sub.ID),
		CustomerID:     invoicingCustomerID,
	}
	preparedTaxRates, err := taxService.PrepareTaxRatesForInvoice(ctx, taxPrepareReq)
	if err != nil {
		return nil, err
	}
	// Create invoice request
	// Use invoicing customer ID if available, otherwise fallback to subscription customer ID
	req := &dto.CreateInvoiceRequest{
		CustomerID:       invoicingCustomerID,
		SubscriptionID:   lo.ToPtr(sub.ID),
		InvoiceType:      types.InvoiceTypeSubscription,
		InvoiceStatus:    lo.ToPtr(types.InvoiceStatusDraft),
		PaymentStatus:    lo.ToPtr(types.PaymentStatusPending),
		Currency:         sub.Currency,
		AmountDue:        decimal.Max(result.TotalAmount, decimal.Zero),
		Total:            decimal.Max(result.TotalAmount, decimal.Zero),
		Subtotal:         decimal.Max(result.TotalAmount, decimal.Zero),
		Description:      description,
		DueDate:          lo.ToPtr(invoiceDueDate),
		BillingPeriod:    lo.ToPtr(string(sub.BillingPeriod)),
		PeriodStart:      &periodStart,
		PeriodEnd:        &periodEnd,
		BillingReason:    reason,
		Metadata:         metadata,
		LineItems:        append(result.FixedCharges, result.UsageCharges...),
		InvoiceCoupons:   validCoupons,
		LineItemCoupons:  validLineItemCoupons,
		PreparedTaxRates: preparedTaxRates,
	}

	if params.InvoiceType != "" {
		req.InvoiceType = params.InvoiceType
	}

	// The revenue-facts rollup needs discount amounts, which normal previews
	// resolve later during invoice assembly — dry-run them here so the rollup
	// gets fully priced line items without owning any coupon logic.
	if params.ReferencePoint == types.ReferencePointRevenueFacts {
		if err := s.applyCouponPreview(ctx, req); err != nil {
			return nil, err
		}
	}

	return req, nil
}

// aggregateMeteredEntitlementsForBilling merges the entitlements that target the
// same metered feature.
//
//   - additive (default): one merged view — UsageLimit and grant quotas sum
//     into a single bucket.
//   - parallel: each contributor keeps its own bucket, exposed via Buckets;
//     UsageLimit still reports the sum for legacy display.
func aggregateMeteredEntitlementsForBilling(entitlements []*entitlement.Entitlement) *dto.AggregatedEntitlement {
	hasUnlimitedEntitlement := false
	isSoftLimit := false
	var totalLimit int64 = 0
	var usageResetPeriod types.EntitlementUsageResetPeriod
	resetPeriodCounts := make(map[types.EntitlementUsageResetPeriod]int)

	aggregationMode := types.EntitlementAggregationModeAdditive

	var grantMeasure types.EntitlementGrantMeasure
	var grantDurationValue *int
	var grantDurationUnit types.EntitlementGrantDurationUnit
	grantQuota := decimal.Zero
	hasAdditiveGrantConfigs, grantUnlimited := false, false

	for _, e := range entitlements {
		if !e.IsEnabled {
			continue
		}

		if e.HasGrantConfig() && e.AggregationMode == types.EntitlementAggregationModeAdditive {
			hasAdditiveGrantConfigs = true
			grantMeasure = e.GrantMeasure
			grantDurationValue = e.GrantDurationValue
			grantDurationUnit = e.GrantDurationUnit
			grantQuota = grantQuota.Add(lo.FromPtr(e.GrantQuota))
			if e.IsUnlimitedGrant() {
				grantUnlimited = true
			}
		}

		if e.AggregationMode == types.EntitlementAggregationModeParallel {
			aggregationMode = types.EntitlementAggregationModeParallel
		}

		// A grant-backed entitlement carries its ceiling in GrantQuota: deriveGrantConfig
		// moves usage_limit there and clears it. Reading UsageLimit alone would report
		// every grant as unlimited, including a capped one.
		switch {
		case e.HasGrantConfig():
			if e.IsUnlimitedGrant() {
				hasUnlimitedEntitlement = true
			} else {
				totalLimit += e.GrantQuota.IntPart()
			}
		case e.UsageLimit == nil:
			hasUnlimitedEntitlement = true
		default:
			totalLimit += *e.UsageLimit
		}

		if e.IsSoftLimit {
			isSoftLimit = true
		}

		if e.UsageResetPeriod != "" {
			resetPeriodCounts[e.UsageResetPeriod]++
		}
	}

	// TODO: handle this better
	maxCount := 0
	for period, count := range resetPeriodCounts {
		if count > maxCount {
			maxCount = count
			usageResetPeriod = period
		}
	}

	var finalLimit *int64
	if !hasUnlimitedEntitlement {
		finalLimit = &totalLimit
	}

	out := &dto.AggregatedEntitlement{
		IsEnabled:        len(entitlements) > 0,
		UsageLimit:       finalLimit,
		IsSoftLimit:      isSoftLimit,
		UsageResetPeriod: usageResetPeriod,
		AggregationMode:  aggregationMode,
	}

	if hasAdditiveGrantConfigs {
		out.GrantConfig = dto.GrantConfig{
			GrantMeasure:       grantMeasure,
			GrantDurationValue: grantDurationValue,
			GrantDurationUnit:  grantDurationUnit,
			GrantUnlimited:     grantUnlimited,
		}
		if !grantUnlimited {
			out.GrantQuota = &grantQuota
		}
	}

	if aggregationMode == types.EntitlementAggregationModeParallel {
		out.Buckets = make([]*dto.AggregatedEntitlementBucket, 0, len(entitlements))
		for _, e := range entitlements {
			if !e.IsEnabled {
				continue
			}
			out.Buckets = append(out.Buckets, &dto.AggregatedEntitlementBucket{
				EntitlementID:  e.ID,
				SourceEntityID: e.EntityID,
				UsageLimit:     e.UsageLimit,
				GrantConfig: dto.GrantConfig{
					GrantMeasure:       e.GrantMeasure,
					GrantQuota:         e.GrantQuota,
					GrantDurationValue: e.GrantDurationValue,
					GrantDurationUnit:  e.GrantDurationUnit,
					GrantUnlimited:     e.IsUnlimitedGrant(),
				},
			})
		}
	}

	return out
}

func aggregateBooleanEntitlementsForBilling(entitlements []*entitlement.Entitlement) *dto.AggregatedEntitlement {
	isEnabled := false

	// If any subscription enables the feature, it's enabled
	for _, e := range entitlements {
		if e.IsEnabled {
			isEnabled = true
			break
		}
	}

	return &dto.AggregatedEntitlement{
		IsEnabled: isEnabled,
	}
}

func aggregateConfigEntitlementsForBilling(entitlements []*entitlement.Entitlement) *dto.AggregatedEntitlement {
	isEnabled := false
	configValues := make([]map[string]any, 0)

	for _, e := range entitlements {
		if e.IsEnabled {
			isEnabled = true
			if len(e.ConfigValue) > 0 {
				configValues = append(configValues, e.ConfigValue)
			}
		}
	}

	return &dto.AggregatedEntitlement{
		IsEnabled:    isEnabled,
		ConfigValues: configValues,
	}
}

func aggregateStaticEntitlementsForBilling(entitlements []*entitlement.Entitlement) *dto.AggregatedEntitlement {
	isEnabled := false
	staticValues := []string{}
	valueMap := make(map[string]bool) // To deduplicate values

	for _, e := range entitlements {
		if e.IsEnabled {
			isEnabled = true
			if e.StaticValue != "" && !valueMap[e.StaticValue] {
				staticValues = append(staticValues, e.StaticValue)
				valueMap[e.StaticValue] = true
			}
		}
	}

	return &dto.AggregatedEntitlement{
		IsEnabled:    isEnabled,
		StaticValues: staticValues,
	}
}

// AggregateEntitlements is a generic function that aggregates entitlements from multiple sources
// into a unified view. It can be used for both customer and subscription entitlements.
// If subscriptionID is provided, it will be used for sources that don't have a subscription ID set
func (s *billingService) AggregateEntitlements(params *dto.AggregateEntitlementsParams) []*dto.AggregatedFeature {
	entitlements := params.Entitlements
	subscriptionID := params.SubscriptionID
	// Map to store entitlements by feature ID
	featureIDs := make([]string, 0)
	entitlementsByFeature := make(map[string][]*dto.EntitlementResponse)
	sourcesByFeature := make(map[string][]*dto.EntitlementSource)

	// Process each entitlement
	for _, ent := range entitlements {
		// Skip disabled entitlements
		if !ent.IsEnabled || ent.Status != (types.StatusPublished) {
			continue
		}

		// Add feature ID to list
		featureIDs = append(featureIDs, ent.FeatureID)

		// Initialize collections if needed
		if _, ok := entitlementsByFeature[ent.FeatureID]; !ok {
			entitlementsByFeature[ent.FeatureID] = make([]*dto.EntitlementResponse, 0)
			sourcesByFeature[ent.FeatureID] = make([]*dto.EntitlementSource, 0)
		}

		// Add entitlement to feature entitlements
		entitlementsByFeature[ent.FeatureID] = append(entitlementsByFeature[ent.FeatureID], ent)

		// Create source for this entitlement
		entityType := dto.EntitlementSourceEntityTypePlan
		entityName := ""

		// Determine entity type and name
		switch ent.EntityType {
		case types.ENTITLEMENT_ENTITY_TYPE_PLAN:
			entityType = dto.EntitlementSourceEntityTypePlan
			if ent.Plan != nil {
				entityName = ent.Plan.Name
			}
		case types.ENTITLEMENT_ENTITY_TYPE_ADDON:
			entityType = dto.EntitlementSourceEntityTypeAddon
			if ent.Addon != nil {
				entityName = ent.Addon.Name
			}
		case types.ENTITLEMENT_ENTITY_TYPE_SUBSCRIPTION:
			entityType = dto.EntitlementSourceEntityTypeSubscription
			// entity_id is the subscription, which names nothing a customer recognises.
			// An override carries the plan or addon it replaced, so name it after that;
			// a net-new subscription entitlement replaces nothing and stays unnamed.
			if ent.Plan != nil {
				entityName = ent.Plan.Name
			} else if ent.Addon != nil {
				entityName = ent.Addon.Name
			}
		}

		// For subscription ID, use the one from the source if available, otherwise use the provided one
		sourceSubscriptionID := subscriptionID

		source := &dto.EntitlementSource{
			SubscriptionID: sourceSubscriptionID,
			EntityID:       ent.EntityID,
			EntityType:     entityType,
			EntityName:     entityName,
			Quantity:       1, // Default to 1, could be refined based on addon occurrences
			EntitlementID:  ent.ID,
			IsEnabled:      ent.IsEnabled,
			UsageLimit:     ent.UsageLimit,
			StaticValue:    ent.StaticValue,
			ConfigValue:    ent.ConfigValue,
		}

		// Add source to feature sources
		sourcesByFeature[ent.FeatureID] = append(sourcesByFeature[ent.FeatureID], source)
	}

	// Deduplicate feature IDs
	featureIDs = lo.Uniq(featureIDs)

	// Aggregate entitlements by feature and build the response
	aggregatedFeatures := make([]*dto.AggregatedFeature, 0, len(featureIDs))

	for _, featureID := range featureIDs {
		entResponses := entitlementsByFeature[featureID]
		if len(entResponses) == 0 {
			continue
		}

		// Use the first entitlement to get feature details
		if entResponses[0].Feature == nil {
			continue
		}

		featureResponse := entResponses[0].Feature

		// Convert dto.EntitlementResponse to entitlement.Entitlement for aggregation
		domainEntitlements := make([]*entitlement.Entitlement, 0, len(entResponses))
		for _, entResp := range entResponses {
			domainEnt := &entitlement.Entitlement{
				ID:                 entResp.ID,
				EntityType:         types.EntitlementEntityType(entResp.EntityType),
				EntityID:           entResp.EntityID,
				FeatureID:          entResp.FeatureID,
				FeatureType:        types.FeatureType(entResp.FeatureType),
				IsEnabled:          entResp.IsEnabled,
				UsageLimit:         entResp.UsageLimit,
				UsageResetPeriod:   types.EntitlementUsageResetPeriod(entResp.UsageResetPeriod),
				IsSoftLimit:        entResp.IsSoftLimit,
				StaticValue:        entResp.StaticValue,
				ConfigValue:        entResp.ConfigValue,
				GrantMeasure:       entResp.GrantMeasure,
				GrantDurationValue: entResp.GrantDurationValue,
				GrantDurationUnit:  entResp.GrantDurationUnit,
				GrantQuota:         entResp.GrantQuota,
				AggregationMode:    entResp.AggregationMode,
			}
			domainEntitlements = append(domainEntitlements, domainEnt)
		}

		// Aggregate entitlements based on feature type
		var aggregatedEntitlement *dto.AggregatedEntitlement
		switch types.FeatureType(featureResponse.Type) {
		case types.FeatureTypeMetered:
			aggregatedEntitlement = aggregateMeteredEntitlementsForBilling(domainEntitlements)
		case types.FeatureTypeBoolean:
			aggregatedEntitlement = aggregateBooleanEntitlementsForBilling(domainEntitlements)
		case types.FeatureTypeStatic:
			aggregatedEntitlement = aggregateStaticEntitlementsForBilling(domainEntitlements)
		case types.FeatureTypeConfig:
			aggregatedEntitlement = aggregateConfigEntitlementsForBilling(domainEntitlements)
		default:
			// Skip unknown feature types
			continue
		}

		// Create aggregated feature with sources
		aggregatedFeature := &dto.AggregatedFeature{
			Feature:     featureResponse,
			Entitlement: aggregatedEntitlement,
			Sources:     sourcesByFeature[featureID],
		}

		aggregatedFeatures = append(aggregatedFeatures, aggregatedFeature)
	}

	return aggregatedFeatures
}

func (s *billingService) GetCustomerEntitlements(ctx context.Context, customerID string, req *dto.GetCustomerEntitlementsRequest) (*dto.CustomerEntitlementsResponse, error) {
	if customerID == "" {
		return nil, ierr.NewError("customer_id is required").Mark(ierr.ErrValidation)
	}

	subscriptions, err := s.SubRepo.List(ctx, &types.SubscriptionFilter{
		QueryFilter:        types.NewNoLimitQueryFilter(),
		CustomerID:         customerID,
		SubscriptionStatus: []types.SubscriptionStatus{types.SubscriptionStatusActive, types.SubscriptionStatusTrialing},
		WithLineItems:      false,
	})
	if err != nil {
		return nil, err
	}

	return s.GetCustomerEntitlementsForSubscriptions(ctx, customerID, subscriptions, req)
}

func (s *billingService) GetCustomerEntitlementsForSubscriptions(ctx context.Context, customerID string, subscriptions []*subscription.Subscription, req *dto.GetCustomerEntitlementsRequest) (*dto.CustomerEntitlementsResponse, error) {
	if customerID == "" {
		return nil, ierr.NewError("customer_id is required").Mark(ierr.ErrValidation)
	}
	if req == nil {
		req = &dto.GetCustomerEntitlementsRequest{}
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}

	resp := &dto.CustomerEntitlementsResponse{
		CustomerID:    customerID,
		Subscriptions: []*dto.SubscriptionResponse{},
		Features:      []*dto.AggregatedFeature{},
	}

	subscriptionService := NewSubscriptionService(s.ServiceParams)

	// Filter subscriptions if IDs are specified
	if len(req.SubscriptionIDs) > 0 {
		filteredSubscriptions := make([]*subscription.Subscription, 0)
		for _, sub := range subscriptions {
			if lo.Contains(req.SubscriptionIDs, sub.ID) {
				filteredSubscriptions = append(filteredSubscriptions, sub)
			}
		}
		subscriptions = filteredSubscriptions
	}

	// Return empty response if no subscriptions found
	if len(subscriptions) == 0 {
		return resp, nil
	}

	// Collect all entitlements from all subscriptions
	allEntitlements := make([]*dto.EntitlementResponse, 0)
	allSubscriptions := make([]*dto.SubscriptionResponse, 0, len(subscriptions))

	// Process each subscription to get its entitlements (including both plan and addon entitlements)
	for _, sub := range subscriptions {

		// Skip inherited subscriptions, they are handled by the parent subscription
		if sub.SubscriptionType == types.SubscriptionTypeInherited {
			continue
		}

		// Get all entitlements for this subscription (plan + addons)
		subEntitlements, err := subscriptionService.GetActiveSubscriptionEntitlementsForSubscription(ctx, sub, clock.Now())
		if err != nil {
			s.Logger.Info(ctx, "failed to get subscription entitlements, skipping",
				"subscription_id", sub.ID,
				"error", err)
			continue
		}

		// Filter by feature IDs if specified
		if len(req.FeatureIDs) > 0 {
			for _, ent := range subEntitlements {
				if lo.Contains(req.FeatureIDs, ent.FeatureID) {
					allEntitlements = append(allEntitlements, ent)
				}
			}
		} else {
			allEntitlements = append(allEntitlements, subEntitlements...)
		}

		allSubscriptions = append(allSubscriptions, &dto.SubscriptionResponse{Subscription: sub})
	}

	// Use the generic aggregation function
	aggregatedFeatures := s.AggregateEntitlements(&dto.AggregateEntitlementsParams{
		Entitlements:   allEntitlements,
		SubscriptionID: subscriptions[0].ID,
	})

	if req != nil && req.RefreshGrants && s.Config.EntitlementGrants.RefreshOnRead {
		cust, err := s.CustomerRepo.Get(ctx, customerID)
		if err == nil {
			err = NewAlertService(s.ServiceParams).EvaluateAndAlertEntitlementGrants(ctx, cust, subscriptions, clock.Now())
		}
		if err != nil {
			s.Logger.Error(ctx, "entitlement grant refresh before read failed; returning stored usage",
				"error", err, "customer_id", customerID)
		}
	}
	s.attachGrantState(ctx, aggregatedFeatures, subscriptions)

	// Build final response
	response := &dto.CustomerEntitlementsResponse{
		CustomerID:    customerID,
		Subscriptions: allSubscriptions,
		Features:      aggregatedFeatures,
	}

	return response, nil
}

func (s *billingService) attachGrantState(
	ctx context.Context,
	features []*dto.AggregatedFeature,
	subscriptions []*subscription.Subscription,
) {
	grantSvc := NewEntitlementGrantService(s.ServiceParams)
	at := clock.Now()

	byFeature := make(map[string]*dto.GrantState)
	for _, sub := range subscriptions {
		if sub == nil || sub.SubscriptionType == types.SubscriptionTypeInherited {
			continue
		}
		states, err := grantSvc.GrantStateByFeature(ctx, sub, at)
		if err != nil {
			s.Logger.Error(ctx, "failed to load entitlement grant state for subscription, skipping",
				"error", err, "subscription_id", sub.ID)
			continue
		}
		for featureID, state := range states {
			existing, ok := byFeature[featureID]
			if !ok {
				byFeature[featureID] = state
				continue
			}
			existing.Allowances = append(existing.Allowances, state.Allowances...)
		}
	}

	for _, f := range features {
		if f == nil || f.Feature == nil {
			continue
		}
		if state, ok := byFeature[f.Feature.ID]; ok && f.Entitlement != nil {
			f.Entitlement.GrantState = state
		}
	}
}

func (s *billingService) GetCustomerUsageSummary(ctx context.Context, customerID string, req *dto.GetCustomerUsageSummaryRequest) (*dto.CustomerUsageSummaryResponse, error) {
	if customerID == "" {
		return nil, ierr.NewError("customer_id is required").Mark(ierr.ErrValidation)
	}
	if req == nil {
		req = &dto.GetCustomerUsageSummaryRequest{}
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	subscriptionService := NewSubscriptionService(s.ServiceParams)
	eventService := NewEventService(s.EventRepo, s.MeterUsageRepo, s.MeterRepo, s.EventPublisher, s.Logger, s.Config, s.TracingSvc, nil)

	// get customer
	customer, err := s.CustomerRepo.Get(ctx, customerID)
	if err != nil {
		return nil, err
	}

	// Convert feature lookup keys to IDs if provided
	featureIDs := req.FeatureIDs
	if len(req.FeatureLookupKeys) > 0 {
		// Use built-in LookupKeys filter for efficient batch lookup
		filter := types.NewDefaultFeatureFilter()
		filter.LookupKeys = req.FeatureLookupKeys
		features, err := s.FeatureRepo.List(ctx, filter)
		if err != nil {
			return nil, err
		}
		for _, f := range features {
			featureIDs = append(featureIDs, f.ID)
		}
	}

	// 1. Get customer entitlements first
	entitlementsReq := &dto.GetCustomerEntitlementsRequest{
		SubscriptionIDs: req.SubscriptionIDs,
		FeatureIDs:      featureIDs,
		RefreshGrants:   req.RefreshGrants,
	}

	entitlements, err := s.GetCustomerEntitlements(ctx, customerID, entitlementsReq)
	if err != nil {
		return nil, err
	}

	// If no features found, return empty response
	if len(entitlements.Features) == 0 {
		return &dto.CustomerUsageSummaryResponse{
			CustomerID: customerID,
			Features:   make([]*dto.FeatureUsageSummary, 0),
		}, nil
	}

	// 2. Build subscription and feature maps for efficient lookup
	subscriptionMap := make(map[string]*subscription.Subscription)
	featureSubscriptionMap := make(map[string]*subscription.Subscription) // feature ID -> subscription
	usageByFeature := make(map[string]decimal.Decimal)
	meterFeatureMap := make(map[string]string)
	featureMeterMap := make(map[string]string) // feature ID -> meter ID
	featureUsageResetPeriodMap := make(map[string]types.EntitlementUsageResetPeriod)

	// Collect unique subscription IDs and build feature maps
	subscriptionIDs := make([]string, 0)
	for _, feature := range entitlements.Features {
		usageByFeature[feature.Feature.ID] = decimal.Zero
		meterFeatureMap[feature.Feature.MeterID] = feature.Feature.ID
		featureMeterMap[feature.Feature.ID] = feature.Feature.MeterID
		featureUsageResetPeriodMap[feature.Feature.ID] = feature.Entitlement.UsageResetPeriod

		// Map feature to its subscription (use first source)
		if len(feature.Sources) > 0 {
			subscriptionIDs = append(subscriptionIDs, feature.Sources[0].SubscriptionID)
		}
	}
	subscriptionIDs = lo.Uniq(subscriptionIDs)

	// Fetch all subscriptions at once
	for _, subscriptionID := range subscriptionIDs {
		sub, err := s.SubRepo.Get(ctx, subscriptionID)
		if err != nil {
			s.Logger.Info(ctx, "failed to get subscription", "subscription_id", subscriptionID, "error", err)
			continue
		}
		subscriptionMap[subscriptionID] = sub
	}

	// Map features to their subscriptions
	for _, feature := range entitlements.Features {
		if len(feature.Sources) > 0 {
			subscriptionID := feature.Sources[0].SubscriptionID
			if sub, exists := subscriptionMap[subscriptionID]; exists {
				featureSubscriptionMap[feature.Feature.ID] = sub
			}
		}
	}

	// 3. Process usage data for each subscription
	for _, subscriptionID := range subscriptionIDs {
		sub := subscriptionMap[subscriptionID]
		if sub == nil {
			continue
		}

		extCustomerIDsForMeter, err := subscriptionService.ExternalCustomerIDsForSubscription(ctx, sub)
		if err != nil {
			return nil, err
		}

		usageReq := &dto.GetUsageBySubscriptionRequest{
			SubscriptionID: subscriptionID,
			Source:         string(types.UsageSourceAnalytics),
		}

		usage, err := subscriptionService.GetMeterUsageBySubscription(ctx, usageReq)
		if err != nil {
			s.Logger.Info(ctx, "failed to get usage for subscription", "subscription_id", subscriptionID, "error", err)
			continue
		}

		// Process usage data for features that have charges
		for _, charge := range usage.Charges {
			if featureID, ok := meterFeatureMap[charge.MeterID]; ok {
				resetPeriod := featureUsageResetPeriodMap[featureID]
				if resetPeriod.String() == sub.BillingPeriod.String() {
					currentUsage := usageByFeature[featureID]
					usageByFeature[featureID] = currentUsage.Add(charge.QuantityDecimal())
				} else if resetPeriod == types.ENTITLEMENT_USAGE_RESET_PERIOD_DAILY {
					// Handle daily reset features: get today's usage from daily windows
					meterID := featureMeterMap[featureID]
					// Create usage request with daily window size for current billing period
					usageRequest := &dto.GetUsageByMeterRequest{
						MeterID:             meterID,
						ExternalCustomerIDs: extCustomerIDsForMeter,
						StartTime:           sub.CurrentPeriodStart,
						EndTime:             sub.CurrentPeriodEnd,
						WindowSize:          types.WindowSizeDay,
						Timezone:            sub.Timezone,
					}

					// Get usage data with daily windows
					usageResult, err := eventService.GetUsageByMeter(ctx, usageRequest)
					if err != nil {
						s.Logger.Info(ctx, "failed to get daily usage for feature",
							"feature_id", featureID,
							"meter_id", meterID,
							"subscription_id", subscriptionID,
							"error", err)
						continue
					}

					// Pick the last bucket (today's usage) if available
					dailyUsage := decimal.Zero
					usageLoc := time.UTC
					if sub.Timezone != "" && sub.Timezone != types.DefaultTimezone {
						if loc, err := time.LoadLocation(sub.Timezone); err == nil {
							usageLoc = loc
						}
					}
					today := clock.Now().In(usageLoc)
					todayStart := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, today.Location())

					todayEnd := todayStart.AddDate(0, 0, 1)
					if len(usageResult.Results) > 0 {
						lastBucket := usageResult.Results[len(usageResult.Results)-1]
						// check if last bucket is today's usage
						if (lastBucket.WindowSize.After(todayStart) || lastBucket.WindowSize.Equal(todayStart)) && lastBucket.WindowSize.Before(todayEnd) {
							dailyUsage = lastBucket.Value
						}

						s.Logger.Debug(ctx, "using daily usage for feature summary",
							"customer_id", customerID,
							"external_customer_id", customer.ExternalID,
							"feature_id", featureID,
							"meter_id", meterID,
							"subscription_id", subscriptionID,
							"today_usage", dailyUsage,
							"today_start", todayStart,
							"today_end", todayEnd,
							"last_bucket", lastBucket.WindowSize,
							"last_bucket_value", lastBucket.Value,
							"total_daily_windows", len(usageResult.Results))
					}
					usageByFeature[featureID] = dailyUsage
				} else if resetPeriod == types.ENTITLEMENT_USAGE_RESET_PERIOD_MONTHLY {
					// Handle monthly reset features: get current month's usage from monthly windows
					meterID := featureMeterMap[featureID]

					// Create usage request for current month with monthly window size
					usageRequest := &dto.GetUsageByMeterRequest{
						MeterID:             meterID,
						ExternalCustomerIDs: extCustomerIDsForMeter,
						StartTime:           sub.CurrentPeriodStart,
						EndTime:             sub.CurrentPeriodEnd,
						WindowSize:          types.WindowSizeMonth,
						BillingAnchor:       &sub.BillingAnchor,
						Timezone:            sub.Timezone,
					}

					// Get usage data for current month
					usageResult, err := eventService.GetUsageByMeter(ctx, usageRequest)
					if err != nil {
						s.Logger.Info(ctx, "failed to get monthly usage for feature",
							"feature_id", featureID,
							"meter_id", meterID,
							"subscription_id", subscriptionID,
							"error", err)
						continue
					}

					// Get the current month's usage (last bucket if available)
					monthlyUsage := decimal.Zero
					usageLoc2 := time.UTC
					if sub.Timezone != "" && sub.Timezone != types.DefaultTimezone {
						if loc, err := time.LoadLocation(sub.Timezone); err == nil {
							usageLoc2 = loc
						}
					}
					currentTime := clock.Now().In(usageLoc2)
					if len(usageResult.Results) > 0 {
						// Find the current month's bucket
						for _, result := range usageResult.Results {
							windowStart := result.WindowSize
							// Calculate window end (next month's start)
							windowEnd := windowStart.AddDate(0, 1, 0)
							// TODO : critical think of cliff cases here ex 28th feb of a leap year adding 1 month
							// will miss factoring in the 29th feb from this bucket
							// TODO : move this all to flexprice calculated buckets logics upfront
							// rather than relying on clickhouse calculated window sizes

							// Check if current time falls within this window
							if (currentTime.Equal(windowStart) || currentTime.After(windowStart)) && currentTime.Before(windowEnd) {
								monthlyUsage = result.Value
								break
							}
						}
					}

					s.Logger.Debug(ctx, "using monthly usage for feature summary",
						"customer_id", customerID,
						"external_customer_id", customer.ExternalID,
						"feature_id", featureID,
						"meter_id", meterID,
						"subscription_id", subscriptionID,
						"current_time", currentTime,
						"monthly_usage", monthlyUsage)

					usageByFeature[featureID] = monthlyUsage
				} else if resetPeriod == types.ENTITLEMENT_USAGE_RESET_PERIOD_NEVER {
					// Handle never reset features: get cumulative usage from subscription start
					meterID := featureMeterMap[featureID]

					// For never reset features, calculate cumulative usage from subscription start to current period end
					// This maintains consistency with the billing logic
					totalUsageRequest := &dto.GetUsageByMeterRequest{
						MeterID:             meterID,
						ExternalCustomerIDs: extCustomerIDsForMeter,
						StartTime:           sub.StartDate,
						EndTime:             sub.CurrentPeriodEnd,
					}

					totalUsageResult, err := eventService.GetUsageByMeter(ctx, totalUsageRequest)
					if err != nil {
						s.Logger.Info(ctx, "failed to get total usage for never reset feature",
							"feature_id", featureID,
							"meter_id", meterID,
							"subscription_id", subscriptionID,
							"error", err)
						continue
					}

					// Calculate total cumulative usage from subscription start
					usageByFeature[featureID] = totalUsageResult.Value

					s.Logger.Debug(ctx, "using cumulative usage for never reset feature summary",
						"customer_id", customerID,
						"external_customer_id", customer.ExternalID,
						"feature_id", featureID,
						"meter_id", meterID,
						"subscription_id", subscriptionID,
						"subscription_start", sub.StartDate,
						"current_period_end", sub.CurrentPeriodEnd,
						"total_cumulative_usage", totalUsageResult.Value)
				}
			}
		}
	}

	currentTime := clock.Now()
	// 4. Calculate next usage reset at for metered features only
	// Boolean and static features don't have usage reset periods
	featureNextUsageResetAtMap := make(map[string]*time.Time)
	for _, feature := range entitlements.Features {
		featureID := feature.Feature.ID
		// Only calculate reset time for metered features
		if types.FeatureType(feature.Feature.Type) != types.FeatureTypeMetered {
			continue
		}
		if sub, exists := featureSubscriptionMap[featureID]; exists {
			resetPeriod := featureUsageResetPeriodMap[featureID]
			// Skip if reset period is empty (shouldn't happen for metered, but defensive check)
			if resetPeriod == "" {
				continue
			}
			nextUsageResetAt, err := types.GetNextUsageResetAt(&types.GetNextUsageResetAtParams{
				CurrentTime:                 currentTime,
				SubscriptionStart:           sub.StartDate,
				SubscriptionEnd:             sub.EndDate,
				BillingAnchor:               sub.BillingAnchor,
				EntitlementUsageResetPeriod: resetPeriod,
				Timezone:                    sub.Timezone,
			})
			if err != nil {
				s.Logger.Info(ctx, "failed to get next usage reset at for feature",
					"feature_id", featureID,
					"subscription_id", sub.ID,
					"error", err)
				continue
			}
			featureNextUsageResetAtMap[featureID] = &nextUsageResetAt
		}
	}

	// 5. Sort features by type and name
	features := entitlements.Features
	featureOrder := map[types.FeatureType]int{
		types.FeatureTypeMetered: 1,
		types.FeatureTypeStatic:  2,
		types.FeatureTypeBoolean: 3,
		types.FeatureTypeConfig:  4,
	}

	sort.SliceStable(features, func(i, j int) bool {
		// Compare by FeatureType priority first
		if featureOrder[features[i].Feature.Type] != featureOrder[features[j].Feature.Type] {
			return featureOrder[features[i].Feature.Type] < featureOrder[features[j].Feature.Type]
		}
		// If same FeatureType, sort by Name alphabetically
		return features[i].Feature.Name < features[j].Feature.Name
	})

	// 6. Build final response combining entitlements and usage
	resp := &dto.CustomerUsageSummaryResponse{
		CustomerID: customerID,
		Features:   make([]*dto.FeatureUsageSummary, 0, len(features)),
	}

	for _, feature := range features {
		featureID := feature.Feature.ID
		usage := usageByFeature[featureID]
		nextUsageResetAt := featureNextUsageResetAtMap[featureID]

		totalLimit := feature.Entitlement.UsageLimit
		isUnlimited := feature.Entitlement.UsageLimit == nil
		if feature.Entitlement.GrantUnlimited {
			totalLimit = nil
			isUnlimited = true
		} else if feature.Entitlement.GrantQuota != nil {
			quota := feature.Entitlement.GrantQuota.IntPart()
			totalLimit = &quota
			isUnlimited = false
		}

		// The accumulation loop above skips grant-backed features entirely — it keys off
		// usage_reset_period, which a grant config does not set — so without this they
		// report zero however much the customer has spent.
		if figures, ok := grantUsageFigures(feature.Entitlement.GrantState); ok {
			usage = figures.usage
			if figures.unlimited {
				totalLimit = nil
				isUnlimited = true
			} else {
				// Zero included: a spent allowance reopens at zero to hold its slot, and
				// falling back to the entitlement's ceiling here would tell the customer
				// they still have the full amount. getUsagePercent reads it as 100%.
				q := figures.quota.IntPart()
				totalLimit = &q
				isUnlimited = false
			}
		}

		featureSummary := &dto.FeatureUsageSummary{
			Feature:          feature.Feature,
			TotalLimit:       totalLimit,
			IsUnlimited:      isUnlimited,
			CurrentUsage:     usage,
			UsagePercent:     s.getUsagePercent(usage, totalLimit),
			IsEnabled:        feature.Entitlement.IsEnabled,
			IsSoftLimit:      feature.Entitlement.IsSoftLimit,
			Sources:          feature.Sources,
			NextUsageResetAt: nextUsageResetAt,
			GrantState:       feature.Entitlement.GrantState,
			// A parallel feature's budgets are independent, so the scalars above cannot
			// describe them. Passed through so the reader can show each on its own.
			Buckets:     feature.Entitlement.Buckets,
			GrantConfig: feature.Entitlement.GrantConfig,
		}

		resp.Features = append(resp.Features, featureSummary)
	}

	return resp, nil
}

// grantFigures is one span's worth of allowance, as the usage summary reports it.
type grantFigures struct {
	usage     decimal.Decimal
	quota     decimal.Decimal
	unlimited bool
}

// grantUsageFigures picks the usage and the ceiling to report for a grant-backed feature,
// both describing the same span — the quota is per allowance, so pairing it with period
// usage would compare two different things. ok is false when there is no ledger to read.
//
// An open allowance is reported on its own. Between allowances — the hourly one ended at
// 10:00 and it is 10:30 — the one that just closed is, since the ledger is capped at the
// most recent few and summing it would describe the cap rather than the customer.
//
// Across several open allowances quotas sum, because separate subscriptions each grant
// their own, but usage takes the max: every allowance meters the same customer's event
// stream, so adding them would count it twice.
func grantUsageFigures(gs *dto.GrantState) (grantFigures, bool) {
	if gs == nil {
		return grantFigures{}, false
	}

	active := lo.Filter(gs.Allowances, func(a *dto.GrantAllowanceState, _ int) bool {
		return a != nil && a.IsActive
	})
	if len(active) == 0 {
		last := lo.LastOrEmpty(gs.Allowances)
		if last == nil {
			return grantFigures{}, false
		}
		return grantFigures{usage: last.Usage, quota: last.Quota, unlimited: last.Unlimited}, true
	}

	out := grantFigures{usage: decimal.Zero, quota: decimal.Zero}
	for _, a := range active {
		if a.Unlimited {
			out.unlimited = true
		}
		if a.Usage.GreaterThan(out.usage) {
			out.usage = a.Usage
		}
		out.quota = out.quota.Add(a.Quota)
	}
	return out, true
}

func (s *billingService) getUsagePercent(usage decimal.Decimal, limit *int64) decimal.Decimal {
	if limit == nil {
		return decimal.Zero
	}

	if *limit <= 0 {
		return decimal.NewFromInt(100)
	}

	return usage.Div(decimal.NewFromInt(*limit))
}

// calculateNeverResetUsage calculates billable usage for never reset entitlements with line item lifecycle awareness
// This function is optimized for period-end billing scenarios where we need to calculate cumulative usage
// that respects line item boundaries and lifecycle states.
//
// Never Reset Entitlement Logic:
// - Usage accumulates from subscription start date and never resets
// - Respects line item lifecycle: active, expired, or future states
// - Only bills for the intersection of line item active period and billing period
// - Handles line item transitions gracefully (similar to plan sync logic)
//
// Calculation Method:
// - totalUsage: From subscription start to line item period end
// - previousPeriodUsage: From subscription start to line item period start
// - billableQuantity: totalUsage - previousPeriodUsage - usageAllowed
// - Ensures billable quantity is never negative (max with zero)
func (s *billingService) calculateNeverResetUsage(
	ctx context.Context,
	sub *subscription.Subscription,
	item *subscription.SubscriptionLineItem,
	externalCustomerIDs []string,
	eventService EventService,
	periodStart,
	periodEnd time.Time,
	usageAllowed decimal.Decimal,
) (decimal.Decimal, error) {

	// Calculate line item period boundaries
	lineItemPeriodStart := item.GetPeriodStart(periodStart)
	lineItemPeriodEnd := item.GetPeriodEnd(periodEnd)

	// For never reset entitlements, calculate cumulative usage from subscription start
	// This maintains the "never reset" behavior while respecting line item boundaries

	// Get total cumulative usage from subscription start to line item period end
	totalUsageRequest := &dto.GetUsageByMeterRequest{
		MeterID:             item.MeterID,
		PriceID:             item.PriceID,
		ExternalCustomerIDs: externalCustomerIDs,
		StartTime:           sub.StartDate,
		EndTime:             lineItemPeriodEnd,
		BillingAnchor:       &sub.BillingAnchor,
	}

	totalUsageResult, err := eventService.GetUsageByMeter(ctx, totalUsageRequest)
	if err != nil {
		return decimal.Zero, err
	}

	// Get cumulative usage from subscription start to line item period start
	// This represents usage that was already billed in previous periods
	previousPeriodUsageRequest := &dto.GetUsageByMeterRequest{
		MeterID:             item.MeterID,
		PriceID:             item.PriceID,
		ExternalCustomerIDs: externalCustomerIDs,
		StartTime:           sub.StartDate,
		EndTime:             lineItemPeriodStart,
	}

	previousPeriodUsageResult, err := eventService.GetUsageByMeter(ctx, previousPeriodUsageRequest)
	if err != nil {
		return decimal.Zero, err
	}

	// Calculate cumulative usage totals
	totalUsage := totalUsageResult.Value
	previousPeriodUsage := previousPeriodUsageResult.Value

	// Calculate billable quantity = totalUsage - previousPeriodUsage - usageAllowed
	periodUsage := totalUsage.Sub(previousPeriodUsage)
	billableQuantity := totalUsage.Sub(previousPeriodUsage).Sub(usageAllowed)

	// Ensure billable quantity is not negative
	billableQuantity = decimal.Max(billableQuantity, decimal.Zero)

	s.Logger.Debug(ctx, "calculated never reset usage for line item",
		"line_item_id", item.ID,
		"meter_id", item.MeterID,
		"subscription_start", sub.StartDate,
		"line_item_period_start", lineItemPeriodStart,
		"line_item_period_end", lineItemPeriodEnd,
		"total_cumulative_usage", totalUsage,
		"previous_period_usage", previousPeriodUsage,
		"period_usage", periodUsage,
		"usage_allowed", usageAllowed,
		"billable_quantity", billableQuantity)

	return billableQuantity, nil
}

// applyCouponPreview computes coupon discounts for the prepared request
// without persisting anything or counting redemptions (same calculator the
// customer preview uses), then writes each line's own discount plus its
// proportional share of invoice-level discounts onto the line items, summing
// exactly to the calculated totals.
func (s *billingService) applyCouponPreview(ctx context.Context, req *dto.CreateInvoiceRequest) error {
	if len(req.InvoiceCoupons) == 0 && len(req.LineItemCoupons) == 0 {
		return nil
	}

	inv, err := req.ToInvoice(ctx)
	if err != nil {
		return err
	}
	if len(inv.LineItems) != len(req.LineItems) {
		return ierr.NewError("preview invoice line items diverged from the request").
			WithHint("cannot map coupon discounts back onto preview line items").
			Mark(ierr.ErrSystem)
	}

	result, err := NewCouponApplicationService(s.ServiceParams).CalculateCouponsForInvoice(ctx, dto.ApplyCouponsToInvoiceRequest{
		Invoice:         inv,
		InvoiceCoupons:  req.InvoiceCoupons,
		LineItemCoupons: req.LineItemCoupons,
	})
	if err != nil {
		return err
	}

	weights := make([]decimal.Decimal, len(req.LineItems))
	for i, li := range inv.LineItems {
		lineDiscount := lo.FromPtr(req.LineItems[i].LineItemDiscount).Add(li.LineItemDiscount)
		req.LineItems[i].LineItemDiscount = lo.ToPtr(lineDiscount)
		weights[i] = req.LineItems[i].Amount.Sub(lineDiscount)
	}
	for i, share := range SpreadAmount(result.TotalInvoiceLevelDiscount, weights) {
		req.LineItems[i].InvoiceLevelDiscount = lo.ToPtr(lo.FromPtr(req.LineItems[i].InvoiceLevelDiscount).Add(share))
	}
	return nil
}

// invoiceCouponsFromSelection turns selected coupon associations into an invoice's subscription-level
// and line-item coupons. Line coupons are kept only for line items whose price is on the invoice. The
// wallet's real-time balance uses it too, so its discount matches the invoice.
func invoiceCouponsFromSelection(
	sel *subscriptionCouponSelection, lineItems []dto.CreateInvoiceLineItemRequest,
) ([]dto.InvoiceCoupon, []dto.InvoiceLineItemCoupon) {
	invoicePriceIDs := make(map[string]bool)
	for _, lineItem := range lineItems {
		if lineItem.PriceID != nil {
			invoicePriceIDs[*lineItem.PriceID] = true
		}
	}

	subscriptionCoupons := make([]dto.InvoiceCoupon, 0)
	for _, assocs := range sel.SubLevel {
		for _, assoc := range assocs {
			subscriptionCoupons = append(subscriptionCoupons, dto.InvoiceCoupon{
				CouponID:            assoc.CouponID,
				CouponAssociationID: &assoc.ID,
			})
		}
	}

	lineItemCoupons := make([]dto.InvoiceLineItemCoupon, 0)
	for sliID, assocs := range sel.LineLevel {
		priceID, ok := sel.SubLineItemIDToPriceID[sliID]
		if !ok || priceID == "" || !invoicePriceIDs[priceID] {
			continue
		}
		for _, assoc := range assocs {
			lineItemCoupons = append(lineItemCoupons, dto.InvoiceLineItemCoupon{
				LineItemID:             priceID,
				SubscriptionLineItemID: lo.ToPtr(sliID),
				CouponID:               assoc.CouponID,
				CouponAssociationID:    &assoc.ID,
			})
		}
	}
	return subscriptionCoupons, lineItemCoupons
}

// listActiveLineItems returns published line items of subscriptionID not ended before from.
func listActiveLineItems(
	ctx context.Context,
	repo subscription.LineItemRepository,
	subscriptionID string,
	from time.Time,
) ([]*subscription.SubscriptionLineItem, error) {
	filter := types.NewNoLimitSubscriptionLineItemFilter()
	filter.SubscriptionIDs = []string{subscriptionID}
	filter.ActiveFilter = true
	filter.CurrentPeriodStart = &from
	return repo.List(ctx, filter)
}

func billedPlanPrices(invoices []*invoice.Invoice, params *dto.FilterLineItemsToBeInvoicedParams) map[string]bool {
	billed := map[string]bool{}
	for _, inv := range invoices {
		if inv.ID == params.ExcludeInvoiceID {
			continue
		}

		for _, line := range inv.LineItems {
			if line.PriceID == nil || line.PeriodStart == nil || line.PeriodEnd == nil || line.Amount.IsNegative() {
				continue
			}
			if line.SubscriptionID != nil && *line.SubscriptionID != params.Subscription.ID {
				continue
			}
			overlap := line.PeriodStart.Before(params.PeriodEnd) && line.PeriodEnd.After(params.PeriodStart)
			point := line.PeriodStart.Equal(params.PeriodStart) && line.PeriodEnd.Equal(params.PeriodStart)
			if overlap || point {
				billed[*line.PriceID] = true
			}
		}
	}

	return billed
}

// A prepaid opening is a single obligation even if a new price version
// appeared after an early invoice. Arrears can have several versions in one period.
func (s *billingService) unbilledPlanCharges(ctx context.Context, invoices []*invoice.Invoice, params *dto.FilterLineItemsToBeInvoicedParams) ([]*subscription.SubscriptionLineItem, error) {
	billed := billedPlanPrices(invoices, params)
	if len(billed) == 0 {
		return params.LineItems, nil
	}

	advanced := map[string]bool{}
	if slices.ContainsFunc(params.LineItems, func(li *subscription.SubscriptionLineItem) bool {
		return li.InvoiceCadence == types.InvoiceCadenceAdvance && !billed[li.PriceID]
	}) {
		prices, err := s.PriceRepo.ListByIDs(ctx, lo.Keys(billed))
		if err != nil {
			return nil, err
		}
		if len(prices) != len(billed) {
			return nil, ierr.NewError("missing billed plan price").
				WithHint("Restore the price history before retrying the invoice.").
				Mark(ierr.ErrValidation)
		}

		for _, rate := range prices {
			advanced[rate.GetRootPriceID()] = true
		}
	}

	var remaining []*subscription.SubscriptionLineItem
	for _, li := range params.LineItems {
		if billed[li.PriceID] {
			continue
		}
		if li.InvoiceCadence == types.InvoiceCadenceAdvance && li.Price != nil && advanced[li.Price.GetRootPriceID()] {
			continue
		}
		remaining = append(remaining, li)
	}

	return remaining, nil
}
