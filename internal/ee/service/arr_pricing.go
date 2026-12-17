package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/types"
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
