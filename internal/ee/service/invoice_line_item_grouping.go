package service

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/coupon_application"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// formatInvoicesForDisplay sets what customers see on each invoice: one row per charge, by name and then
// date, with quantities in reporting units. Payment settlement and webhooks read invoices too, so a failed
// lookup leaves the billed lines to show instead of an error.
func (s *invoiceService) formatInvoicesForDisplay(ctx context.Context, invoices ...*dto.InvoiceResponse) {
	if err := s.groupLineItems(ctx, invoices...); err != nil {
		invoiceIDs := lo.Map(invoices, func(inv *dto.InvoiceResponse, _ int) string { return inv.ID })
		s.Logger.Info(ctx, "showing billed invoice lines after grouping them failed", "error", err, "invoice_ids", invoiceIDs)
	}
	s.applyReportingUnits(ctx, invoices...)

	for _, inv := range invoices {
		for _, rows := range [][]*dto.InvoiceLineItemResponse{inv.LineItems, inv.GroupedLineItems} {
			slices.SortStableFunc(rows, func(a, b *dto.InvoiceLineItemResponse) int {
				// Ids increase as lines are added. Whoever typed a one-off invoice chose that order.
				added := strings.Compare(a.ID, b.ID)
				if inv.InvoiceType == types.InvoiceTypeOneOff {
					return added
				}
				return cmp.Or(
					strings.Compare(strings.ToLower(lo.FromPtr(a.DisplayName)), strings.ToLower(lo.FromPtr(b.DisplayName))),
					lo.FromPtr(a.PeriodStart).Compare(lo.FromPtr(b.PeriodStart)),
					added,
				)
			})
		}
	}
}

// groupLineItems sets GroupedLineItems: one row per usage meter or fixed charge, summed over its price
// changes and charge periods. LineItems stay as billed, because billing, credit notes and provider
// syncs read them.
func (s *invoiceService) groupLineItems(ctx context.Context, invoices ...*dto.InvoiceResponse) error {
	// Only lines for different periods combine, so most invoices have none and need no lookup.
	type billed struct{ entityID, meterID string }
	var candidates []*dto.InvoiceLineItemResponse
	for _, inv := range invoices {
		inv.GroupedLineItems = nil // a usage breakdown formats the invoice twice
		linesByBilled := make(map[billed][]*dto.InvoiceLineItemResponse)
		for _, line := range inv.LineItems {
			if isGroupableLineItem(line) {
				key := billed{entityID: lo.FromPtr(line.EntityID), meterID: lo.FromPtr(line.MeterID)}
				linesByBilled[key] = append(linesByBilled[key], line)
			}
		}
		for _, lines := range linesByBilled {
			if slices.ContainsFunc(lines, func(line *dto.InvoiceLineItemResponse) bool {
				return !line.PeriodStart.Equal(*lines[0].PeriodStart)
			}) {
				candidates = append(candidates, lines...)
			}
		}
	}
	if len(candidates) == 0 {
		return nil
	}

	priceIDs := lo.Map(candidates, func(line *dto.InvoiceLineItemResponse, _ int) string { return lo.FromPtr(line.PriceID) })
	prices, err := s.PriceRepo.ListByIDs(ctx, priceIDs)
	if err != nil {
		return err
	}
	meterIDs := lo.Map(candidates, func(line *dto.InvoiceLineItemResponse, _ int) string { return lo.FromPtr(line.MeterID) })
	meters, err := s.MeterRepo.ListByIDs(ctx, meterIDs)
	if err != nil {
		return err
	}

	pricesByID := lo.KeyBy(prices, func(p *price.Price) string { return p.ID })
	metersByID := lo.KeyBy(meters, func(m *meter.Meter) string { return m.ID })
	for _, inv := range invoices {
		inv.GroupedLineItems = combineLinesByCharge(inv.LineItems, pricesByID, metersByID)
		for _, row := range inv.GroupedLineItems {
			row.RoundOff = inv.RoundOff(&row.InvoiceLineItem)
		}
	}
	return nil
}

// isGroupableLineItem reports whether a line is a plain catalogue charge over a period. One-off and
// proration lines name no catalogue entity; credits and commitment lines are only clear on their own.
func isGroupableLineItem(line *dto.InvoiceLineItemResponse) bool {
	if line == nil || lo.FromPtr(line.EntityID) == "" || line.Amount.IsNegative() {
		return false
	}
	if line.CommitmentInfo != nil || line.CommitmentID != nil || line.BillingInstalmentID != nil ||
		line.Metadata[types.MetadataKeyCommitmentLineKind] != "" {
		return false
	}
	return line.PeriodStart != nil && line.PeriodEnd != nil && line.PeriodEnd.After(*line.PeriodStart)
}

// combineLinesByCharge returns the lines with every charge that combines at its first line's position,
// or nil when nothing combines.
func combineLinesByCharge(
	lines []*dto.InvoiceLineItemResponse,
	pricesByID map[string]*price.Price,
	metersByID map[string]*meter.Meter,
) []*dto.InvoiceLineItemResponse {
	linesByCharge := make(map[chargeKey][]*dto.InvoiceLineItemResponse)
	for _, line := range lines {
		if !isGroupableLineItem(line) {
			continue
		}
		key, ok := newChargeKey(line, pricesByID[lo.FromPtr(line.PriceID)], metersByID[lo.FromPtr(line.MeterID)])
		if ok {
			linesByCharge[key] = append(linesByCharge[key], line)
		}
	}

	rowByLine := make(map[*dto.InvoiceLineItemResponse]*dto.InvoiceLineItemResponse)
	charges := lo.Values(linesByCharge)
	for len(charges) > 0 {
		sources := charges[0]
		charges = charges[1:]
		slices.SortStableFunc(sources, func(a, b *dto.InvoiceLineItemResponse) int {
			return a.PeriodStart.Compare(*b.PeriodStart)
		})

		overlap := false
		for i := 1; i < len(sources); i++ {
			if sources[i].PeriodStart.Before(*sources[i-1].PeriodEnd) {
				overlap = true
			}
		}
		if overlap {
			// Lines over the same days bill the same usage twice, so adding their quantities would overstate it.
			// When they are several charges on one meter, each can still combine with its own price versions.
			linesByRootPrice := make(map[string][]*dto.InvoiceLineItemResponse)
			for _, line := range sources {
				rootPriceID := lo.FromPtr(line.PriceID)
				if p := pricesByID[rootPriceID]; p != nil {
					rootPriceID = p.GetRootPriceID()
				}
				linesByRootPrice[rootPriceID] = append(linesByRootPrice[rootPriceID], line)
			}
			if len(linesByRootPrice) > 1 {
				charges = append(charges, lo.Values(linesByRootPrice)...)
			}
			continue
		}
		if len(sources) < 2 {
			continue
		}

		row := combineLineItems(sources)
		for _, line := range sources {
			rowByLine[line] = row
		}
	}
	if len(rowByLine) == 0 {
		return nil
	}

	rows := make([]*dto.InvoiceLineItemResponse, 0, len(lines))
	shown := make(map[*dto.InvoiceLineItemResponse]bool)
	for _, line := range lines {
		row, combined := rowByLine[line]
		if !combined {
			row = line
		}
		if !shown[row] {
			rows = append(rows, row)
			shown[row] = true
		}
	}
	return rows
}

// chargeKey is one charge on an invoice. Lines sharing it differ only by price version or charge period.
type chargeKey struct {
	subscriptionID string
	entityType     string
	entityID       string
	priceType      string
	chargeID       string // the meter for usage, the root price for a fixed charge
	currency       string
	priceUnit      string
	isOverage      string
	peakBucket     types.WindowSize // hourly peaks and daily peaks count different things
}

// newChargeKey reports the charge a line bills, and false when the line must be shown on its own. The
// price and meter are nil when they were not found.
func newChargeKey(line *dto.InvoiceLineItemResponse, p *price.Price, m *meter.Meter) (chargeKey, bool) {
	key := chargeKey{
		subscriptionID: lo.FromPtr(line.SubscriptionID),
		entityType:     lo.FromPtr(line.EntityType),
		entityID:       lo.FromPtr(line.EntityID),
		priceType:      lo.FromPtr(line.PriceType),
		chargeID:       lo.FromPtr(line.PriceID),
		currency:       line.Currency,
		priceUnit:      lo.FromPtr(line.PriceUnit),
		isOverage:      line.Metadata[types.MetadataKeyIsOverage],
	}
	if key.priceType != string(types.PRICE_TYPE_USAGE) {
		if p != nil {
			key.chargeID = p.GetRootPriceID()
		}
		return key, key.chargeID != ""
	}

	if m == nil {
		return chargeKey{}, false
	}
	key.chargeID = m.ID
	if price.IsBucketedMax(p, m) {
		key.peakBucket = price.ResolveBucketSize(p, m)
		return key, true
	}
	// Any other peak, or a distinct count, does not add up: 10 unique users in each half of a month may be
	// the same 10.
	return key, m.Aggregation.Type.AdditiveAcrossWindows()
}

// combineLineItems sums lines, sorted by period, into one row named after the latest.
func combineLineItems(lines []*dto.InvoiceLineItemResponse) *dto.InvoiceLineItemResponse {
	latest := lines[len(lines)-1]
	row := *latest
	row.PeriodStart = lines[0].PeriodStart
	row.ParentLineItemID = nil
	row.QuantityDisplay = ""
	row.Metadata = maps.Clone(latest.Metadata)
	row.LineItemIDs = lo.Map(lines, func(line *dto.InvoiceLineItemResponse, _ int) string { return line.ID })
	row.UsageBreakdown = combineUsageBreakdowns(lines)
	if latest.CustomCurrency != nil {
		row.CustomCurrency = lo.ToPtr(*latest.CustomCurrency)
	}
	if latest.FxConversion != nil {
		row.FxConversion = lo.ToPtr(*latest.FxConversion)
	}

	isFixed := lo.FromPtr(latest.PriceType) == string(types.PRICE_TYPE_FIXED)
	halfUnit := decimal.New(5, -types.GetCurrencyPrecision(latest.Currency)-1)
	// Exact amounts, so a cent collected for earlier rounding is not a new price. On a converted line the
	// difference is in the original currency, so it can't be added.
	exactAmount := func(line *dto.InvoiceLineItemResponse) decimal.Decimal {
		if line.FxConversion != nil || line.CustomCurrency != nil {
			return line.Amount
		}
		return line.Amount.Add(line.RoundingDifference)
	}
	for _, line := range lines[:len(lines)-1] {
		row.Amount = row.Amount.Add(line.Amount)
		row.RoundingDifference = row.RoundingDifference.Add(line.RoundingDifference)
		// Summed for fixed charges too, as mergeIntoLineItem does: 5 seats over 3 months is 15 seat-months.
		row.Quantity = row.Quantity.Add(line.Quantity)
		row.LineItemDiscount = row.LineItemDiscount.Add(line.LineItemDiscount)
		row.InvoiceLevelDiscount = row.InvoiceLevelDiscount.Add(line.InvoiceLevelDiscount)
		row.PrepaidCreditsApplied = row.PrepaidCreditsApplied.Add(line.PrepaidCreditsApplied)
		row.PriceUnitAmount = types.AddDecimalPtr(row.PriceUnitAmount, line.PriceUnitAmount)
		row.AdjustedEntitlementQuantity = types.AddDecimalPtr(row.AdjustedEntitlementQuantity, line.AdjustedEntitlementQuantity)

		if row.CustomCurrency == nil || line.CustomCurrency == nil {
			row.CustomCurrency = nil
		} else {
			sum, add := row.CustomCurrency, line.CustomCurrency
			sum.Amount = sum.Amount.Add(add.Amount)
			sum.LineItemDiscount = sum.LineItemDiscount.Add(add.LineItemDiscount)
			sum.InvoiceLevelDiscount = sum.InvoiceLevelDiscount.Add(add.InvoiceLevelDiscount)
			sum.PrepaidCreditsApplied = sum.PrepaidCreditsApplied.Add(add.PrepaidCreditsApplied)
		}
		if row.FxConversion == nil || line.FxConversion == nil {
			row.FxConversion = nil
		} else {
			sum, add := &row.FxConversion.Source, line.FxConversion.Source
			sum.Subtotal = sum.Subtotal.Add(add.Subtotal)
			sum.TotalDiscount = sum.TotalDiscount.Add(add.TotalDiscount)
			sum.TotalPrepaidCreditsApplied = sum.TotalPrepaidCreditsApplied.Add(add.TotalPrepaidCreditsApplied)
			sum.Net = sum.Net.Add(add.Net)
		}

		// A prorated period of a fixed charge costs less per unit at the same price. Rounding moves each
		// amount by up to half the currency's smallest unit, so amount / quantity may differ by that much.
		sameRate := line.Quantity.IsZero() == latest.Quantity.IsZero()
		if sameRate && !line.Quantity.IsZero() {
			gap := exactAmount(line).Mul(latest.Quantity).Sub(exactAmount(latest).Mul(line.Quantity)).Abs()
			sameRate = gap.LessThan(halfUnit.Mul(line.Quantity.Add(latest.Quantity)))
		}
		if lo.FromPtr(line.PriceID) != lo.FromPtr(latest.PriceID) || (isFixed && !sameRate) {
			row.PriceID = nil
		}
		if lo.FromPtr(line.SubscriptionLineItemID) != lo.FromPtr(latest.SubscriptionLineItemID) {
			row.SubscriptionLineItemID = nil
		}
		maps.DeleteFunc(row.Metadata, func(key, value string) bool { return line.Metadata[key] != value })
	}
	return &row
}

// combineUsageBreakdowns sums the lines' breakdowns by group, in first-seen order.
func combineUsageBreakdowns(lines []*dto.InvoiceLineItemResponse) []dto.UsageBreakdownItem {
	var combined []dto.UsageBreakdownItem
	indexByGroup := make(map[string]int)
	for _, line := range lines {
		for _, item := range line.UsageBreakdown {
			group := fmt.Sprintf("%q", item.GroupedBy) // fmt prints a map in key order
			i, seen := indexByGroup[group]
			if !seen {
				indexByGroup[group] = len(combined)
				combined = append(combined, item)
				continue
			}

			sum := &combined[i]
			sum.TotalCost = sum.TotalCost.Add(item.TotalCost)
			sum.Cost = sum.TotalCost.StringFixed(2)
			sum.TotalUsage = sum.TotalUsage.Add(item.TotalUsage)
			sum.Usage, sum.UsageDisplay = nil, ""
			if !sum.TotalUsage.IsZero() {
				sum.Usage = lo.ToPtr(sum.TotalUsage.StringFixed(2))
			}
			if item.EventCount != nil {
				sum.EventCount = lo.ToPtr(lo.FromPtr(sum.EventCount) + *item.EventCount)
			}
		}
	}
	return combined
}

// combineCouponApplications sums each coupon over the line items its row combines, so the discount
// table has one entry per coupon and row.
func combineCouponApplications(
	applications []*coupon_application.CouponApplication,
	rows []*dto.InvoiceLineItemResponse,
) []*coupon_application.CouponApplication {
	rowIDByLineID := make(map[string]string)
	for _, row := range rows {
		for _, lineID := range row.LineItemIDs {
			rowIDByLineID[lineID] = row.ID
		}
	}

	type couponOnRow struct {
		couponID   string
		percentage string
		rowID      string
	}
	combinedByCoupon := make(map[couponOnRow]*coupon_application.CouponApplication)
	out := make([]*coupon_application.CouponApplication, 0, len(applications))
	for _, app := range applications {
		rowID, ok := rowIDByLineID[lo.FromPtr(app.InvoiceLineItemID)]
		if !ok {
			out = append(out, app)
			continue
		}

		key := couponOnRow{couponID: app.CouponID, percentage: lo.FromPtrOr(app.DiscountPercentage, decimal.Zero).String(), rowID: rowID}
		if combined, seen := combinedByCoupon[key]; seen {
			combined.OriginalPrice = combined.OriginalPrice.Add(app.OriginalPrice)
			combined.FinalPrice = combined.FinalPrice.Add(app.FinalPrice)
			combined.DiscountedAmount = combined.DiscountedAmount.Add(app.DiscountedAmount)
			continue
		}
		combined := *app
		combined.InvoiceLineItemID = lo.ToPtr(rowID)
		combinedByCoupon[key] = &combined
		out = append(out, &combined)
	}
	return out
}
