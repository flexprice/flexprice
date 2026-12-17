package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/domain/commitment"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// fixedLineGrossARR returns the annualized gross ARR for a recurring fixed line item.
// e.g. $50/month × 10 seats → 6,000; usage, one-time, cost-sheet, and zero-cost lines return false.
func fixedLineGrossARR(
	ctx context.Context,
	priceSvc PriceService,
	li *subscription.SubscriptionLineItem,
	p *price.Price,
) (decimal.Decimal, bool) {
	if li == nil || p == nil {
		return decimal.Zero, false
	}
	if li.Status != "" && li.Status != types.StatusPublished {
		return decimal.Zero, false
	}

	priceType := li.PriceType
	if priceType == "" {
		priceType = p.Type
	}
	if priceType != types.PRICE_TYPE_FIXED {
		return decimal.Zero, false
	}
	if li.IsOneTime() || p.BillingPeriod == types.BILLING_PERIOD_ONETIME {
		return decimal.Zero, false
	}
	if p.EntityType == types.PRICE_ENTITY_TYPE_COSTSHEET {
		return decimal.Zero, false
	}

	period := li.BillingPeriod
	if period == "" {
		period = p.BillingPeriod
	}
	count := li.BillingPeriodCount
	if count <= 0 {
		count = p.BillingPeriodCount
	}

	periodCost := priceSvc.CalculateCost(ctx, p, li.Quantity)
	gross := types.Annualize(periodCost, period, count)
	if !gross.IsPositive() {
		return decimal.Zero, false
	}
	return gross, true
}

// commitmentGrossARR returns the annualized gross ARR for a binding commitment row.
// e.g. $5,000/month billing_period → 60,000; $10/hour window active 8h/day → 29,200.
func commitmentGrossARR(
	ctx context.Context,
	priceSvc PriceService,
	sub *subscription.Subscription,
	c *commitment.Commitment,
	lines []*subscription.SubscriptionLineItem,
	pricesByID map[string]*price.Price,
	metersByID map[string]*meter.Meter,
) (decimal.Decimal, bool) {
	if c == nil || sub == nil || !c.Binding || !c.Value.IsPositive() {
		return decimal.Zero, false
	}
	if c.Status != "" && c.Status != types.StatusPublished {
		return decimal.Zero, false
	}

	perUnit := c.Value
	if c.Type == types.COMMITMENT_TYPE_QUANTITY {
		var ratePrice *price.Price
		if c.CommittedPriceID != nil {
			ratePrice = pricesByID[*c.CommittedPriceID]
		}
		if ratePrice == nil && c.ScopeEntityType == types.CommitmentScopePrice {
			ratePrice = pricesByID[c.ScopeEntityID]
		}
		if ratePrice == nil {
			return decimal.Zero, false
		}
		perUnit = priceSvc.CalculateCost(ctx, ratePrice, c.Value)
	}
	if !perUnit.IsPositive() {
		return decimal.Zero, false
	}

	var gross decimal.Decimal
	if c.Measurement == types.CommitmentMeasurementWindow {
		var bucket types.WindowSize
		for _, li := range lines {
			if !commitmentCoversLine(c, li, pricesByID[li.PriceID]) {
				continue
			}
			if bs := price.ResolveBucketSize(pricesByID[li.PriceID], metersByID[li.MeterID]); bs != "" {
				bucket = bs
				break
			}
		}
		if bucket == "" && c.CommittedPriceID != nil {
			bucket = price.ResolveBucketSize(pricesByID[*c.CommittedPriceID], nil)
		}
		gross = perUnit.Mul(bucket.WindowsPerYear(c.ActiveWindows))
	} else {
		gross = types.Annualize(perUnit, sub.BillingPeriod, sub.BillingPeriodCount)
	}

	if !gross.IsPositive() {
		return decimal.Zero, false
	}
	return gross, true
}

// legacySubCommitmentGrossARR returns annualized ARR for a legacy subscription-level commitment.
// Counts only when EnableTrueUp is on (legacy form of binding).
func legacySubCommitmentGrossARR(sub *subscription.Subscription) (decimal.Decimal, bool) {
	if sub == nil || !sub.EnableTrueUp || sub.CommitmentAmount == nil || !sub.CommitmentAmount.IsPositive() {
		return decimal.Zero, false
	}

	period := sub.BillingPeriod
	count := sub.BillingPeriodCount
	if sub.CommitmentDuration != nil && *sub.CommitmentDuration != "" {
		period = *sub.CommitmentDuration
		count = 1
	}

	gross := types.Annualize(*sub.CommitmentAmount, period, count)
	if !gross.IsPositive() {
		return decimal.Zero, false
	}
	return gross, true
}

// legacyLineItemCommitmentGrossARR returns annualized ARR for a legacy line-item commitment
// (amount, quantity, windowed, or time-of-day buckets) when true-up is enabled.
func legacyLineItemCommitmentGrossARR(
	ctx context.Context,
	priceSvc PriceService,
	li *subscription.SubscriptionLineItem,
	p *price.Price,
	m *meter.Meter,
	pricesByID map[string]*price.Price,
) (decimal.Decimal, bool) {
	if li == nil || p == nil || !li.HasAnyCommitment() {
		return decimal.Zero, false
	}
	if li.Status != "" && li.Status != types.StatusPublished {
		return decimal.Zero, false
	}

	if li.HasCommitmentTimeBuckets() {
		bucketSize := price.ResolveBucketSize(p, m)
		if bucketSize == "" {
			return decimal.Zero, false
		}
		total := decimal.Zero
		for _, b := range li.CommitmentTimeBuckets {
			if !b.TrueUpEnabled || !b.HasCommitment() {
				continue
			}
			perWindow := b.CommitmentValue
			if b.CommitmentType == types.COMMITMENT_TYPE_QUANTITY {
				bp := pricesByID[b.PriceID]
				if bp == nil {
					bp = p
				}
				perWindow = priceSvc.CalculateCost(ctx, bp, b.CommitmentValue)
			}
			win := types.ActiveWindows{{Start: b.Start, End: b.End}}
			total = total.Add(perWindow.Mul(bucketSize.WindowsPerYear(win)))
		}
		if !total.IsPositive() {
			return decimal.Zero, false
		}
		return total, true
	}

	if !li.CommitmentTrueUpEnabled || !li.HasCommitment() {
		return decimal.Zero, false
	}

	var perUnit decimal.Decimal
	if li.CommitmentType == types.COMMITMENT_TYPE_QUANTITY || (li.CommitmentAmount == nil && li.CommitmentQuantity != nil) {
		perUnit = priceSvc.CalculateCost(ctx, p, lo.FromPtr(li.CommitmentQuantity))
	} else {
		perUnit = lo.FromPtr(li.CommitmentAmount)
	}
	if !perUnit.IsPositive() {
		return decimal.Zero, false
	}

	var gross decimal.Decimal
	if li.CommitmentWindowed {
		gross = perUnit.Mul(price.ResolveBucketSize(p, m).WindowsPerYear(nil))
	} else {
		period := li.BillingPeriod
		count := li.BillingPeriodCount
		if li.CommitmentDuration != nil && *li.CommitmentDuration != "" {
			period = *li.CommitmentDuration
			count = 1
		} else if period == "" {
			period = p.BillingPeriod
			count = p.BillingPeriodCount
		}
		gross = types.Annualize(perUnit, period, count)
	}

	if !gross.IsPositive() {
		return decimal.Zero, false
	}
	return gross, true
}
