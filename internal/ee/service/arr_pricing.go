package service

import (
	"context"
	"slices"
	"time"

	"github.com/flexprice/flexprice/internal/domain/commitment"
	"github.com/flexprice/flexprice/internal/domain/coupon"
	"github.com/flexprice/flexprice/internal/domain/coupon_association"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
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

// arrFixedLine holds one active fixed line's annualized gross and accumulated recurring discount on a segment.
type arrFixedLine struct {
	lineID        string
	productID     string
	billingPeriod types.BillingPeriod
	billingCount  int
	gross         decimal.Decimal
	discount      decimal.Decimal
}

func isRecurringCouponActive(ca *coupon_association.CouponAssociation, segmentStart time.Time, loc *time.Location) bool {
	if ca == nil || ca.Coupon == nil {
		return false
	}
	if ca.Status != "" && ca.Status != types.StatusPublished {
		return false
	}
	if ca.Coupon.Cadence != types.CouponCadenceRepeated && ca.Coupon.Cadence != types.CouponCadenceForever {
		return false
	}
	if !ca.StartDate.IsZero() && utils.LocalDay(ca.StartDate, loc).After(segmentStart) {
		return false
	}
	if ca.EndDate != nil && !ca.EndDate.IsZero() && !utils.LocalDay(*ca.EndDate, loc).After(segmentStart) {
		return false
	}
	return true
}

func applyAnnualizedCoupon(c *coupon.Coupon, base decimal.Decimal, period types.BillingPeriod, count int, currency string) decimal.Decimal {
	if c == nil || !base.IsPositive() {
		return decimal.Zero
	}
	switch c.Type {
	case types.CouponTypePercentage:
		if c.PercentageOff == nil || !c.PercentageOff.IsPositive() {
			return decimal.Zero
		}
		return c.ApplyDiscount(base, currency).Discount
	case types.CouponTypeFixed:
		if c.AmountOff == nil || !c.AmountOff.IsPositive() {
			return decimal.Zero
		}
		annualOff := types.Annualize(*c.AmountOff, period, count)
		if !annualOff.IsPositive() {
			return decimal.Zero
		}
		scaled := *c
		scaled.AmountOff = &annualOff
		return scaled.ApplyDiscount(base, currency).Discount
	default:
		return decimal.Zero
	}
}

// applyRecurringCoupons applies active recurring line coupons first (compounding on their line)
// and subscription coupons second (spread proportionally across fixed lines by remaining gross - discount,
// sorted desc then lineID asc, rounded to currency precision with remainder on the last line).
// e.g. $12k line with 20% line coupon → $2,400 discount; $100/mo sub coupon over two equal lines → $600 each.
func applyRecurringCoupons(
	lines []*arrFixedLine,
	coupons []*coupon_association.CouponAssociation,
	segmentStart time.Time,
	loc *time.Location,
	subPeriod types.BillingPeriod,
	subCount int,
	currency string,
) {
	if len(lines) == 0 || len(coupons) == 0 {
		return
	}

	active := make([]*coupon_association.CouponAssociation, 0, len(coupons))
	for _, ca := range coupons {
		if isRecurringCouponActive(ca, segmentStart, loc) {
			active = append(active, ca)
		}
	}
	if len(active) == 0 {
		return
	}

	slices.SortFunc(active, func(a, b *coupon_association.CouponAssociation) int {
		if cmp := a.CreatedAt.Compare(b.CreatedAt); cmp != 0 {
			return cmp
		}
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})

	linesByID := make(map[string]*arrFixedLine, len(lines))
	for _, l := range lines {
		linesByID[l.lineID] = l
	}

	// Pass 1: line-level coupons compound directly on their line.
	for _, ca := range active {
		if !ca.IsSubscriptionLineItemLevel() {
			continue
		}
		l := linesByID[*ca.SubscriptionLineItemID]
		if l == nil {
			continue
		}
		rem := l.gross.Sub(l.discount)
		if !rem.IsPositive() {
			continue
		}
		disc := applyAnnualizedCoupon(ca.Coupon, rem, l.billingPeriod, l.billingCount, currency)
		l.discount = l.discount.Add(disc)
	}

	// Pass 2: subscription-level coupons spread proportionally over active fixed lines.
	for _, ca := range active {
		if ca.IsSubscriptionLineItemLevel() {
			continue
		}
		eligible := make([]*arrFixedLine, 0, len(lines))
		totalRemaining := decimal.Zero
		for _, l := range lines {
			rem := l.gross.Sub(l.discount)
			if rem.IsPositive() {
				eligible = append(eligible, l)
				totalRemaining = totalRemaining.Add(rem)
			}
		}
		if len(eligible) == 0 || !totalRemaining.IsPositive() {
			break
		}

		subDiscount := applyAnnualizedCoupon(ca.Coupon, totalRemaining, subPeriod, subCount, currency)
		if !subDiscount.IsPositive() {
			continue
		}

		slices.SortFunc(eligible, func(a, b *arrFixedLine) int {
			if cmp := b.gross.Sub(b.discount).Cmp(a.gross.Sub(a.discount)); cmp != 0 {
				return cmp
			}
			if a.lineID < b.lineID {
				return -1
			}
			if a.lineID > b.lineID {
				return 1
			}
			return 0
		})

		remainingDiscount := subDiscount
		for i, l := range eligible {
			rem := l.gross.Sub(l.discount)
			var share decimal.Decimal
			if i == len(eligible)-1 {
				share = remainingDiscount
			} else {
				share = types.RoundToCurrencyPrecision(rem.Div(totalRemaining).Mul(subDiscount), currency)
			}
			if share.GreaterThan(rem) {
				share = rem
			}
			if share.IsNegative() {
				share = decimal.Zero
			}
			l.discount = l.discount.Add(share)
			remainingDiscount = remainingDiscount.Sub(share)
		}
	}
}
