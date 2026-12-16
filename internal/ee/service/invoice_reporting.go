package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/feature"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

func (s *invoiceService) applyReportingUnits(ctx context.Context, invoices ...*dto.InvoiceResponse) {
	byMeter := make(map[string][]*dto.InvoiceLineItemResponse)
	for _, inv := range invoices {
		for _, line := range inv.LineItems {
			if line == nil || lo.FromPtr(line.PriceType) != string(types.PRICE_TYPE_USAGE) {
				continue
			}
			if id := lo.FromPtr(line.MeterID); id != "" {
				byMeter[id] = append(byMeter[id], line)
			}
		}
	}
	if len(byMeter) == 0 {
		return
	}
	filter := types.NewNoLimitFeatureFilter()
	filter.MeterIDs = lo.Keys(byMeter)
	features, err := s.FeatureRepo.List(ctx, filter)
	if err != nil {
		s.Logger.Info(ctx, "using base units for invoice after feature lookup failed", "error", err)
		return
	}
	// An invoice only identifies the meter. Avoid guessing when multiple features share it.
	for id, matches := range lo.GroupBy(features, func(f *feature.Feature) string { return f.MeterID }) {
		if len(matches) != 1 || matches[0].ReportingUnit == nil {
			continue
		}
		f := matches[0]
		for _, line := range byMeter[id] {
			line.QuantityDisplay = reportingQuantity(f, line.Quantity)
			for i, group := range line.UsageBreakdown {
				if usage, err := decimal.NewFromString(lo.FromPtr(group.Usage)); err == nil {
					line.UsageBreakdown[i].UsageDisplay = reportingQuantity(f, usage)
				}
			}
		}
	}
}

func reportingQuantity(f *feature.Feature, quantity decimal.Decimal) string {
	value, err := f.ToReportingValue(quantity)
	if err != nil {
		return ""
	}
	label := f.ReportingUnit.UnitPlural
	if value.Abs().Equal(decimal.NewFromInt(1)) {
		label = f.ReportingUnit.UnitSingular
	}
	return value.String() + " " + label
}
