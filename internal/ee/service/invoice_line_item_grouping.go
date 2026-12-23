package service

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/coupon_application"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// prepareLineItemDisplay sets the rows and quantities customers see on each invoice. Payment settlement
// and webhooks read invoices too, so a failed lookup leaves the billed lines to show instead of an error.
func (s *invoiceService) prepareLineItemDisplay(ctx context.Context, invoices ...*dto.InvoiceResponse) {
	if err := s.groupLineItems(ctx, invoices...); err != nil {
		invoiceIDs := lo.Map(invoices, func(inv *dto.InvoiceResponse, _ int) string { return inv.ID })
		s.Logger.Info(ctx, "showing billed invoice lines after grouping them failed", "error", err, "invoice_ids", invoiceIDs)
	}
	s.applyReportingUnits(ctx, invoices...)
}

// groupLineItems sets GroupedLineItems: one row per usage meter or fixed charge, summed over its price
// changes and charge periods. LineItems stay as billed, because billing, credit notes and provider
// syncs read them.
func (s *invoiceService) groupLineItems(ctx context.Context, invoices ...*dto.InvoiceResponse) error {
	var candidates []*dto.InvoiceLineItemResponse
	for _, inv := range invoices {
		inv.GroupedLineItems = nil
		for _, line := range inv.LineItems {
			if isGroupableLineItem(line) {
				candidates = append(candidates, line)
			}
		}
	}
	if len(candidates) < 2 {
		return nil
	}

	grouper, err := s.newLineItemGrouper(ctx, candidates)
	if err != nil {
		return err
	}
	for _, inv := range invoices {
		inv.GroupedLineItems = grouper.group(inv.LineItems)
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

type lineItemGrouper struct {
	pricesByID map[string]*price.Price
	metersByID map[string]*meter.Meter
}

func (s *invoiceService) newLineItemGrouper(ctx context.Context, lines []*dto.InvoiceLineItemResponse) (*lineItemGrouper, error) {
	var priceIDs, meterIDs []string
	for _, line := range lines {
		priceIDs = append(priceIDs, lo.FromPtr(line.PriceID))
		meterIDs = append(meterIDs, lo.FromPtr(line.MeterID))
	}

	prices, err := s.PriceRepo.ListByIDs(ctx, priceIDs)
	if err != nil {
		return nil, err
	}
	meters, err := s.MeterRepo.ListByIDs(ctx, meterIDs)
	if err != nil {
		return nil, err
	}

	return &lineItemGrouper{
		pricesByID: lo.KeyBy(prices, func(p *price.Price) string { return p.ID }),
		metersByID: lo.KeyBy(meters, func(m *meter.Meter) string { return m.ID }),
	}, nil
}

// group returns the lines with every mergeable charge combined at its first line's position, or nil
// when nothing combines.
func (g *lineItemGrouper) group(lines []*dto.InvoiceLineItemResponse) []*dto.InvoiceLineItemResponse {
	linesByCharge := make(map[chargeKey][]*dto.InvoiceLineItemResponse)
	for _, line := range lines {
		if key, ok := g.chargeKey(line); ok {
			linesByCharge[key] = append(linesByCharge[key], line)
		}
	}

	combinedByCharge := make(map[chargeKey]*dto.InvoiceLineItemResponse)
	for key, sources := range linesByCharge {
		if len(sources) < 2 {
			continue
		}
		slices.SortStableFunc(sources, func(a, b *dto.InvoiceLineItemResponse) int {
			return a.PeriodStart.Compare(*b.PeriodStart)
		})
		if !periodsOverlap(sources) {
			combinedByCharge[key] = combineLineItems(sources)
		}
	}
	if len(combinedByCharge) == 0 {
		return nil
	}

	rows := make([]*dto.InvoiceLineItemResponse, 0, len(lines))
	shown := make(map[chargeKey]bool, len(combinedByCharge))
	for _, line := range lines {
		key, _ := g.chargeKey(line)
		combined, ok := combinedByCharge[key]
		if !ok {
			rows = append(rows, line)
			continue
		}
		if !shown[key] {
			rows = append(rows, combined)
			shown[key] = true
		}
	}
	return rows
}

// chargeKey reports the charge a line bills, and false when the line must be shown on its own.
func (g *lineItemGrouper) chargeKey(line *dto.InvoiceLineItemResponse) (chargeKey, bool) {
	if !isGroupableLineItem(line) {
		return chargeKey{}, false
	}

	chargeID := g.rootPriceID(line)
	var peakBucket types.WindowSize
	if lo.FromPtr(line.PriceType) == string(types.PRICE_TYPE_USAGE) {
		if !g.hasAdditiveQuantity(line) {
			return chargeKey{}, false
		}
		chargeID = lo.FromPtr(line.MeterID)
		peakBucket = g.peakBucket(line)
	}
	if chargeID == "" {
		return chargeKey{}, false
	}

	return chargeKey{
		subscriptionID: lo.FromPtr(line.SubscriptionID),
		entityType:     lo.FromPtr(line.EntityType),
		entityID:       lo.FromPtr(line.EntityID),
		priceType:      lo.FromPtr(line.PriceType),
		chargeID:       chargeID,
		currency:       line.Currency,
		priceUnit:      lo.FromPtr(line.PriceUnit),
		isOverage:      line.Metadata[types.MetadataKeyIsOverage],
		peakBucket:     peakBucket,
	}, true
}

// rootPriceID is the price every later version and override of it descends from.
func (g *lineItemGrouper) rootPriceID(line *dto.InvoiceLineItemResponse) string {
	priceID := lo.FromPtr(line.PriceID)
	if p, ok := g.pricesByID[priceID]; ok {
		return p.GetRootPriceID()
	}
	return priceID
}

// hasAdditiveQuantity reports whether the line's usage can be summed over periods. A peak or a distinct
// count cannot: 10 unique users in each half of a month may be the same 10.
func (g *lineItemGrouper) hasAdditiveQuantity(line *dto.InvoiceLineItemResponse) bool {
	m, ok := g.metersByID[lo.FromPtr(line.MeterID)]
	if !ok {
		return false
	}
	return m.Aggregation.Type.AdditiveAcrossWindows() || g.peakBucket(line) != ""
}

// peakBucket is the window a line's peaks are taken over and summed, and empty for any other usage.
func (g *lineItemGrouper) peakBucket(line *dto.InvoiceLineItemResponse) types.WindowSize {
	p := g.pricesByID[lo.FromPtr(line.PriceID)]
	m := g.metersByID[lo.FromPtr(line.MeterID)]
	if !price.IsBucketedMax(p, m) {
		return ""
	}
	return price.ResolveBucketSize(p, m)
}

// periodsOverlap takes lines sorted by period start. Charges over the same days bill the same usage
// twice, so adding their quantities would overstate it.
func periodsOverlap(lines []*dto.InvoiceLineItemResponse) bool {
	for i := 1; i < len(lines); i++ {
		if lines[i].PeriodStart.Before(*lines[i-1].PeriodEnd) {
			return true
		}
	}
	return false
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

	for _, line := range lines[:len(lines)-1] {
		addLineItemAmounts(&row, line)
		row.PriceID = keepIfEqual(row.PriceID, line.PriceID)
		if lo.FromPtr(line.PriceType) == string(types.PRICE_TYPE_FIXED) && !sameUnitRate(line, latest) {
			row.PriceID = nil
		}
		row.SubscriptionLineItemID = keepIfEqual(row.SubscriptionLineItemID, line.SubscriptionLineItemID)
		maps.DeleteFunc(row.Metadata, func(key, value string) bool { return line.Metadata[key] != value })
	}
	return &row
}

// sameUnitRate reports whether two lines of a fixed charge show the same amount per unit. A prorated
// period costs less per unit at the same price.
func sameUnitRate(a, b *dto.InvoiceLineItemResponse) bool {
	if a.Quantity.IsZero() || b.Quantity.IsZero() {
		return a.Quantity.Equal(b.Quantity)
	}

	precision := types.GetCurrencyPrecision(a.Currency)
	rateA := a.Amount.Div(a.Quantity).Round(precision)
	rateB := b.Amount.Div(b.Quantity).Round(precision)
	return rateA.Equal(rateB)
}

func addLineItemAmounts(row, line *dto.InvoiceLineItemResponse) {
	row.Amount = row.Amount.Add(line.Amount)
	// Summed for fixed charges too, as mergeIntoLineItem does: 5 seats over 3 months is 15 seat-months.
	row.Quantity = row.Quantity.Add(line.Quantity)
	row.LineItemDiscount = row.LineItemDiscount.Add(line.LineItemDiscount)
	row.InvoiceLevelDiscount = row.InvoiceLevelDiscount.Add(line.InvoiceLevelDiscount)
	row.PrepaidCreditsApplied = row.PrepaidCreditsApplied.Add(line.PrepaidCreditsApplied)
	row.PriceUnitAmount = types.AddDecimalPtr(row.PriceUnitAmount, line.PriceUnitAmount)
	row.AdjustedEntitlementQuantity = types.AddDecimalPtr(row.AdjustedEntitlementQuantity, line.AdjustedEntitlementQuantity)
	row.CustomCurrency = addCustomCurrencyAmounts(row.CustomCurrency, line.CustomCurrency)
	row.FxConversion = addFxSourceAmounts(row.FxConversion, line.FxConversion)
}

func addCustomCurrencyAmounts(a, b *types.CustomCurrencyLineItem) *types.CustomCurrencyLineItem {
	if a == nil || b == nil {
		return nil
	}
	return &types.CustomCurrencyLineItem{
		Amount:                a.Amount.Add(b.Amount),
		LineItemDiscount:      a.LineItemDiscount.Add(b.LineItemDiscount),
		InvoiceLevelDiscount:  a.InvoiceLevelDiscount.Add(b.InvoiceLevelDiscount),
		PrepaidCreditsApplied: a.PrepaidCreditsApplied.Add(b.PrepaidCreditsApplied),
	}
}

func addFxSourceAmounts(a, b *types.FxConversion) *types.FxConversion {
	if a == nil || b == nil {
		return nil
	}
	sum := *a
	sum.Source = types.FxConversionSource{
		Subtotal:                   a.Source.Subtotal.Add(b.Source.Subtotal),
		TotalDiscount:              a.Source.TotalDiscount.Add(b.Source.TotalDiscount),
		TotalPrepaidCreditsApplied: a.Source.TotalPrepaidCreditsApplied.Add(b.Source.TotalPrepaidCreditsApplied),
		Net:                        a.Source.Net.Add(b.Source.Net),
	}
	return &sum
}

func keepIfEqual(a, b *string) *string {
	if lo.FromPtr(a) != lo.FromPtr(b) {
		return nil
	}
	return a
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
			combined[i] = dto.NewUsageBreakdownItem(
				item.GroupedBy,
				combined[i].TotalCost.Add(item.TotalCost),
				combined[i].TotalUsage.Add(item.TotalUsage),
				lo.FromPtr(combined[i].EventCount)+lo.FromPtr(item.EventCount),
			)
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

// coversPartOfRow reports whether a percentage was taken off only some of the lines a row combines, so
// it does not read as a percentage of the row. Coupons apply before the invoice is converted.
func coversPartOfRow(app *coupon_application.CouponApplication, row *dto.InvoiceLineItemResponse) bool {
	if !row.IsCombined() || app.DiscountPercentage == nil {
		return false
	}
	rowAmount := row.Amount
	if row.FxConversion != nil {
		rowAmount = row.FxConversion.Source.Subtotal
	}
	return app.OriginalPrice.LessThan(rowAmount)
}
