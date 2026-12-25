package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/coupon"
	"github.com/flexprice/flexprice/internal/domain/coupon_application"
	"github.com/flexprice/flexprice/internal/domain/feature"
	"github.com/flexprice/flexprice/internal/domain/group"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/pdf"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/tenant"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

func groupingDay(d int) time.Time { return time.Date(2026, 6, d, 0, 0, 0, 0, time.UTC) }

func groupingUsage(id, priceID, meterID string, from, to int, quantity, amount int64) *invoice.InvoiceLineItem {
	return &invoice.InvoiceLineItem{
		ID: id, SubscriptionID: lo.ToPtr("sub"), EntityID: lo.ToPtr("plan"), EntityType: lo.ToPtr("plan"),
		PriceID: lo.ToPtr(priceID), MeterID: lo.ToPtr(meterID), PriceType: lo.ToPtr(string(types.PRICE_TYPE_USAGE)),
		DisplayName: lo.ToPtr("Speech to text"), Currency: "inr",
		Quantity: decimal.NewFromInt(quantity), Amount: decimal.NewFromInt(amount),
		PeriodStart: lo.ToPtr(groupingDay(from)), PeriodEnd: lo.ToPtr(groupingDay(to)),
	}
}

func groupingFixed(id, priceID string, from, to int, quantity, amount int64) *invoice.InvoiceLineItem {
	line := groupingUsage(id, priceID, "", from, to, quantity, amount)
	line.MeterID = nil
	line.PriceType = lo.ToPtr(string(types.PRICE_TYPE_FIXED))
	line.DisplayName = lo.ToPtr("Seats")
	return line
}

// setupGroupingCatalog adds a price lineage (v1 is the root, v2 and v3 its versions) and meters whose
// quantities do and do not add up over time.
func (s *InvoiceServiceSuite) setupGroupingCatalog() {
	ctx := s.GetContext()
	for id, aggregation := range map[string]types.AggregationType{
		"minutes": types.AggregationSum,
		"peak":    types.AggregationMax,
		"users":   types.AggregationCountUnique,
	} {
		s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, &meter.Meter{
			ID: id, Aggregation: meter.Aggregation{Type: aggregation}, BaseModel: types.GetDefaultBaseModel(ctx),
		}))
	}
	for _, p := range []*price.Price{
		{ID: "v1"},
		{ID: "v2", ParentPriceID: "v1"},
		{ID: "v3", ParentPriceID: "v1"},
		{ID: "other"},
		{ID: "hourly_peak", BucketSize: types.WindowSizeHour},
		{ID: "daily_peak", BucketSize: types.WindowSizeDay},
	} {
		p.BaseModel = types.GetDefaultBaseModel(ctx)
		s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, p))
	}
}

func (s *InvoiceServiceSuite) TestGroupLineItems() {
	s.setupGroupingCatalog()
	with := func(line *invoice.InvoiceLineItem, edit func(*invoice.InvoiceLineItem)) *invoice.InvoiceLineItem {
		edit(line)
		return line
	}

	tests := []struct {
		name  string
		lines []*invoice.InvoiceLineItem
		want  string // rows in order, combined ids joined by "+"; empty when nothing combines
	}{
		{"usage over price versions", []*invoice.InvoiceLineItem{
			groupingUsage("a", "v1", "minutes", 1, 11, 100, 200), groupingUsage("b", "v2", "minutes", 11, 21, 80, 240), groupingUsage("c", "v3", "minutes", 21, 30, 50, 200),
		}, "a+b+c"},
		{"usage on one meter under unrelated prices", []*invoice.InvoiceLineItem{
			groupingUsage("a", "v1", "minutes", 1, 11, 1, 1), groupingUsage("b", "other", "minutes", 11, 21, 1, 1),
		}, "a+b"},
		{"fixed charge over price versions", []*invoice.InvoiceLineItem{
			groupingFixed("a", "v1", 1, 11, 5, 50), groupingFixed("b", "v2", 11, 30, 5, 90),
		}, "a+b"},
		{"fixed charges with unrelated prices", []*invoice.InvoiceLineItem{
			groupingFixed("a", "v1", 1, 11, 5, 50), groupingFixed("b", "other", 11, 30, 5, 90),
		}, ""},
		{"row takes its first line's place and orders sources by period", []*invoice.InvoiceLineItem{
			groupingFixed("x", "other", 1, 30, 1, 1), groupingUsage("b", "v2", "minutes", 11, 21, 1, 1), groupingFixed("y", "hourly_peak", 1, 30, 1, 1), groupingUsage("a", "v1", "minutes", 1, 11, 1, 1),
		}, "x a+b y"},
		{"entitlement-covered usage at no charge", []*invoice.InvoiceLineItem{
			groupingUsage("a", "v1", "minutes", 1, 11, 0, 0), groupingUsage("b", "v2", "minutes", 11, 21, 80, 240),
		}, "a+b"},
		{"charges over the same days", []*invoice.InvoiceLineItem{
			groupingUsage("a", "v1", "minutes", 1, 12, 1, 1), groupingUsage("b", "other", "minutes", 11, 21, 1, 1),
		}, ""},
		{"one of several charges on a meter over price versions", []*invoice.InvoiceLineItem{
			groupingUsage("a", "other", "minutes", 1, 30, 3, 3), groupingUsage("b", "v1", "minutes", 1, 11, 1, 1), groupingUsage("c", "v2", "minutes", 11, 30, 2, 2),
			groupingUsage("d", "deleted", "minutes", 1, 30, 3, 3),
		}, "a b+c d"},
		{"versions of one price over the same days", []*invoice.InvoiceLineItem{
			groupingUsage("a", "v1", "minutes", 1, 12, 1, 1), groupingUsage("b", "v2", "minutes", 11, 21, 1, 1),
		}, ""},
		{"overage combines apart from normal usage", []*invoice.InvoiceLineItem{
			groupingUsage("a", "v1", "minutes", 1, 11, 1, 1),
			with(groupingUsage("a_over", "v1", "minutes", 1, 11, 1, 1), func(l *invoice.InvoiceLineItem) {
				l.Metadata = types.Metadata{types.MetadataKeyIsOverage: types.MetadataValueTrue}
			}),
			groupingUsage("b", "v2", "minutes", 11, 21, 1, 1),
			with(groupingUsage("b_over", "v2", "minutes", 11, 21, 1, 1), func(l *invoice.InvoiceLineItem) {
				l.Metadata = types.Metadata{types.MetadataKeyIsOverage: types.MetadataValueTrue}
			}),
		}, "a+b a_over+b_over"},
		{"distinct count", []*invoice.InvoiceLineItem{
			groupingUsage("a", "v1", "users", 1, 11, 10, 1), groupingUsage("b", "v2", "users", 11, 21, 10, 1),
		}, ""},
		{"peak over the whole period", []*invoice.InvoiceLineItem{
			groupingUsage("a", "v1", "peak", 1, 11, 10, 1), groupingUsage("b", "v2", "peak", 11, 21, 10, 1),
		}, ""},
		{"peak summed over hourly buckets", []*invoice.InvoiceLineItem{
			groupingUsage("a", "hourly_peak", "peak", 1, 11, 10, 1), groupingUsage("b", "hourly_peak", "peak", 11, 21, 10, 1),
		}, "a+b"},
		{"peak whose buckets change from hours to days", []*invoice.InvoiceLineItem{
			groupingUsage("a", "hourly_peak", "peak", 1, 11, 240, 1), groupingUsage("b", "daily_peak", "peak", 11, 21, 10, 1),
		}, ""},
		{"sum whose buckets change from hours to days", []*invoice.InvoiceLineItem{
			groupingUsage("a", "hourly_peak", "minutes", 1, 11, 240, 1), groupingUsage("b", "daily_peak", "minutes", 11, 21, 10, 1),
		}, "a+b"},
		{"plan and add-on", []*invoice.InvoiceLineItem{
			groupingUsage("a", "v1", "minutes", 1, 11, 1, 1),
			with(groupingUsage("b", "v2", "minutes", 11, 21, 1, 1), func(l *invoice.InvoiceLineItem) {
				l.EntityID, l.EntityType = lo.ToPtr("addon"), lo.ToPtr("addon")
			}),
		}, ""},
		{"contract prices that name only the subscription", []*invoice.InvoiceLineItem{
			with(groupingUsage("a", "v1", "minutes", 1, 11, 1, 1), func(l *invoice.InvoiceLineItem) {
				l.EntityID, l.EntityType = l.SubscriptionID, lo.ToPtr(string(types.SubscriptionLineItemEntityTypeSubscription))
			}),
			with(groupingUsage("b", "other", "minutes", 11, 21, 1, 1), func(l *invoice.InvoiceLineItem) {
				l.EntityID, l.EntityType = l.SubscriptionID, lo.ToPtr(string(types.SubscriptionLineItemEntityTypeSubscription))
			}),
		}, "a+b"},
		{"child subscription", []*invoice.InvoiceLineItem{
			groupingUsage("a", "v1", "minutes", 1, 11, 1, 1),
			with(groupingUsage("b", "v2", "minutes", 11, 21, 1, 1), func(l *invoice.InvoiceLineItem) { l.SubscriptionID = lo.ToPtr("child") }),
		}, ""},
		{"line with its own commitment", []*invoice.InvoiceLineItem{
			groupingUsage("a", "v1", "minutes", 1, 11, 1, 1),
			with(groupingUsage("b", "v2", "minutes", 11, 21, 1, 1), func(l *invoice.InvoiceLineItem) { l.CommitmentInfo = &types.CommitmentInfo{} }),
		}, ""},
		{"commitment overage names no commitment", []*invoice.InvoiceLineItem{
			groupingUsage("a", "v1", "minutes", 1, 11, 1, 1),
			with(groupingUsage("b", "v2", "minutes", 11, 21, 1, 1), func(l *invoice.InvoiceLineItem) {
				l.Metadata = types.Metadata{types.MetadataKeyCommitmentLineKind: string(types.CommitmentLineOverage)}
			}),
		}, ""},
		{"credit", []*invoice.InvoiceLineItem{
			groupingFixed("a", "v1", 1, 11, 5, 50), groupingFixed("b", "v1", 11, 30, 5, -20),
		}, ""},
		{"proration line names no catalogue entity", []*invoice.InvoiceLineItem{
			groupingFixed("a", "v1", 1, 11, 5, 50),
			with(groupingFixed("b", "v1", 11, 30, 5, 20), func(l *invoice.InvoiceLineItem) { l.EntityID, l.EntityType = nil, nil }),
		}, ""},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			inv := dto.NewInvoiceResponse(&invoice.Invoice{LineItems: tt.lines})

			s.Require().NoError(s.service.(*invoiceService).groupLineItems(s.GetContext(), inv))

			var rows []string
			for _, row := range inv.GroupedLineItems {
				if len(row.LineItemIDs) > 0 {
					rows = append(rows, strings.Join(row.LineItemIDs, "+"))
				} else {
					rows = append(rows, row.ID)
				}
			}
			s.Equal(tt.want, strings.Join(rows, " "))
			s.Len(inv.LineItems, len(tt.lines), "billed lines stay as they are")
		})
	}
}

func (s *InvoiceServiceSuite) TestGroupedRowSumsItsLines() {
	s.setupGroupingCatalog()
	line := func(id, priceID string, from, to int, quantity, amount, included, discount, invoiceDiscount, credits int64, metadata types.Metadata) *invoice.InvoiceLineItem {
		l := groupingUsage(id, priceID, "minutes", from, to, quantity, amount)
		l.AdjustedEntitlementQuantity = lo.ToPtr(decimal.NewFromInt(included))
		l.LineItemDiscount = decimal.NewFromInt(discount)
		l.InvoiceLevelDiscount = decimal.NewFromInt(invoiceDiscount)
		l.PrepaidCreditsApplied = decimal.NewFromInt(credits)
		l.PriceUnitAmount = lo.ToPtr(decimal.NewFromInt(amount * 10))
		l.CustomCurrency = &types.CustomCurrencyLineItem{Amount: decimal.NewFromInt(amount * 100)}
		l.FxConversion = &types.FxConversion{ChargeCurrency: "usd", Source: types.FxConversionSource{Net: decimal.NewFromInt(amount)}}
		l.SubscriptionLineItemID = lo.ToPtr("sli_" + id)
		l.Metadata = metadata
		return l
	}
	inv := dto.NewInvoiceResponse(&invoice.Invoice{LineItems: []*invoice.InvoiceLineItem{
		line("a", "v1", 1, 11, 100, 200, 10, 20, 1, 5, types.Metadata{"description": "STT", "grant": "1"}),
		line("b", "v2", 11, 21, 80, 240, 20, 15, 2, 6, types.Metadata{"description": "STT", "grant": "2"}),
		line("c", "v3", 21, 30, 50, 200, 30, 5, 3, 7, types.Metadata{"description": "STT", "grant": "3"}),
	}})
	breakdown := func(source string, cost, usage string, count int) dto.UsageBreakdownItem {
		totalCost, totalUsage := decimal.RequireFromString(cost), decimal.RequireFromString(usage)
		return dto.UsageBreakdownItem{
			GroupedBy: map[string]string{"source": source}, EventCount: lo.ToPtr(count),
			Cost: totalCost.StringFixed(2), Usage: lo.ToPtr(totalUsage.StringFixed(2)),
			TotalCost: totalCost, TotalUsage: totalUsage,
		}
	}
	inv.LineItems[0].UsageBreakdown = []dto.UsageBreakdownItem{breakdown("web", "1.004", "60.004", 2), breakdown("corrected", "1", "10", 1)}
	inv.LineItems[0].UsageBreakdown[0].UsageDisplay = "1 hour"
	inv.LineItems[1].UsageBreakdown = []dto.UsageBreakdownItem{breakdown("api", "3", "20", 1), breakdown("web", "1.004", "60.004", 3), breakdown("corrected", "-1", "-10", 1)}

	s.Require().NoError(s.service.(*invoiceService).groupLineItems(s.GetContext(), inv))

	s.Require().Len(inv.GroupedLineItems, 1)
	row := inv.GroupedLineItems[0]
	s.Equal("230", row.Quantity.String())
	s.Equal("640", row.Amount.String())
	s.Equal("60", row.AdjustedEntitlementQuantity.String())
	s.Equal("40", row.LineItemDiscount.String())
	s.Equal("6", row.InvoiceLevelDiscount.String())
	s.Equal("18", row.PrepaidCreditsApplied.String())
	s.Equal("6400", row.PriceUnitAmount.String())
	s.Equal("64000", row.CustomCurrency.Amount.String())
	s.Equal("640", row.FxConversion.Source.Net.String())
	s.Equal(groupingDay(1), *row.PeriodStart)
	s.Equal(groupingDay(30), *row.PeriodEnd)

	s.Equal([]string{"a", "b", "c"}, row.LineItemIDs)
	s.Equal("c", row.ID)
	s.Nil(row.PriceID, "billed at several rates")
	s.Nil(row.SubscriptionLineItemID)
	s.Equal(types.Metadata{"description": "STT"}, row.Metadata, "only what every line agrees on")

	s.Require().Len(row.UsageBreakdown, 3)
	s.Equal(map[string]string{"source": "web"}, row.UsageBreakdown[0].GroupedBy)
	s.Equal("120.01", lo.FromPtr(row.UsageBreakdown[0].Usage), "summed before rounding")
	s.Equal("2.01", row.UsageBreakdown[0].Cost)
	s.Equal(5, lo.FromPtr(row.UsageBreakdown[0].EventCount))
	s.Empty(row.UsageBreakdown[0].UsageDisplay, "one period's units do not describe the sum")
	s.Nil(row.UsageBreakdown[1].Usage, "a correction cancelled it")
	s.Equal("20.00", lo.FromPtr(row.UsageBreakdown[2].Usage))

	s.Equal("200", inv.LineItems[0].Amount.String(), "billed lines keep their amounts")
	s.Equal("3", inv.LineItems[2].Metadata["grant"])
	s.Equal("20000", inv.LineItems[2].CustomCurrency.Amount.String())
	s.Equal("200", inv.LineItems[2].FxConversion.Source.Net.String())
}

// A fixed charge's quantity sums like mergeIntoLineItem's, so one price over several months keeps its rate.
// A prorated month is charged less per seat, and the row must not average the two. Usage shows no rate
// worked out from its amount, so it keeps its price.
func (s *InvoiceServiceSuite) TestGroupedRowRate() {
	s.setupGroupingCatalog()
	month := func(from, to int, quantity int64, amount string) *invoice.InvoiceLineItem {
		line := groupingFixed(fmt.Sprintf("from_%d", from), "v1", from, to, quantity, 0)
		line.Amount = decimal.RequireFromString(amount)
		return line
	}

	stored := func(line *invoice.InvoiceLineItem, difference string) *invoice.InvoiceLineItem {
		line.RoundingDifference = decimal.RequireFromString(difference)
		return line
	}
	// Converted from US dollars at 90 to the dollar.
	converted := func(line *invoice.InvoiceLineItem) *invoice.InvoiceLineItem {
		line.FxConversion = &types.FxConversion{ChargeCurrency: "usd", Source: types.FxConversionSource{Subtotal: line.Amount}}
		line.Amount = line.Amount.Mul(decimal.NewFromInt(90))
		return line
	}

	tests := []struct {
		name          string
		lines         []*invoice.InvoiceLineItem
		quantity      string
		amount        string
		multipleRates bool
		roundOff      string // empty when there is none
	}{
		{"full months", []*invoice.InvoiceLineItem{month(1, 10, 5, "100"), month(10, 20, 5, "100"), month(20, 30, 5, "100")}, "15", "300", false, ""},
		{"seats added", []*invoice.InvoiceLineItem{month(1, 10, 5, "100"), month(10, 20, 8, "160")}, "13", "260", false, ""},
		{"amounts rounded from the same price", []*invoice.InvoiceLineItem{month(1, 10, 3, "1.00"), month(10, 20, 5, "1.67")}, "8", "2.67", false, ""},
		{"an amount that rounds up to another cent per seat", []*invoice.InvoiceLineItem{month(1, 10, 1, "0.33"), month(10, 20, 2, "0.67")}, "3", "1", false, ""},
		{"amounts no single price rounds to", []*invoice.InvoiceLineItem{month(1, 10, 1, "0.01"), month(10, 20, 1, "0.02")}, "2", "0.03", true, ""},
		{"no seats and no charge in either month", []*invoice.InvoiceLineItem{month(1, 10, 0, "0"), month(10, 20, 0, "0")}, "0", "0", false, ""},
		{"prorated by less than a cent per seat", []*invoice.InvoiceLineItem{month(1, 10, 1000, "10"), month(10, 20, 1000, "14")}, "2000", "24", true, ""},
		{"prorated first month", []*invoice.InvoiceLineItem{month(1, 10, 5, "50"), month(10, 20, 5, "100")}, "10", "150", true, ""},
		{"prorated middle month", []*invoice.InvoiceLineItem{month(1, 10, 5, "100"), month(10, 20, 5, "50"), month(20, 30, 5, "100")}, "15", "250", true, ""},
		{"usage partly covered by an entitlement", []*invoice.InvoiceLineItem{
			groupingUsage("a", "v1", "minutes", 1, 10, 100, 0), groupingUsage("b", "v1", "minutes", 10, 20, 80, 240),
		}, "180", "240", false, ""},
		{"one month bills a cent owed from earlier ones", []*invoice.InvoiceLineItem{
			stored(month(1, 10, 1, "8333.33"), "0.003333333333333"), stored(month(10, 20, 1, "8333.33"), "0.003333333333333"), stored(month(20, 30, 1, "8333.34"), "-0.006666666666667"),
		}, "3", "25000", false, ""},
		{"two months that lost most of a cent", []*invoice.InvoiceLineItem{
			stored(month(1, 10, 1, "8333.33"), "0.003333333333333"), stored(month(10, 20, 1, "8333.33"), "0.003333333333333"),
		}, "2", "16666.66", false, "-0.01"},
		{"two months, one with the cent", []*invoice.InvoiceLineItem{
			stored(month(1, 10, 1, "8333.33"), "0.003333333333333"), stored(month(10, 20, 1, "8333.34"), "-0.006666666666667"),
		}, "2", "16666.67", false, ""},
		{"a cent for earlier invoices on whole-cent months", []*invoice.InvoiceLineItem{
			month(1, 10, 1, "100"), stored(month(10, 20, 1, "100.01"), "-0.01"),
		}, "2", "200.01", false, "0.01"},
		{"converted months that lost most of a cent", []*invoice.InvoiceLineItem{
			converted(stored(month(1, 10, 1, "8333.33"), "0.003333333333333")), converted(stored(month(10, 20, 1, "8333.33"), "0.003333333333333")),
		}, "2", "1499999.4", false, "-0.9"},
		{"a price a cent higher", []*invoice.InvoiceLineItem{month(1, 10, 1, "8333.33"), month(10, 20, 1, "8333.34")}, "2", "16666.67", true, ""},
		{"month with no seats", []*invoice.InvoiceLineItem{month(1, 10, 0, "0"), month(10, 20, 5, "100")}, "5", "100", true, ""},
		{"charge without seats, then free seats", []*invoice.InvoiceLineItem{month(1, 10, 0, "20"), month(10, 20, 5, "0")}, "5", "20", true, ""},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			inv := dto.NewInvoiceResponse(&invoice.Invoice{LineItems: tt.lines, FxConversion: &types.FxConversion{Rate: decimal.NewFromInt(90)}})

			s.Require().NoError(s.service.(*invoiceService).groupLineItems(s.GetContext(), inv))

			s.Require().Len(inv.GroupedLineItems, 1)
			row := inv.GroupedLineItems[0]
			s.Equal(tt.quantity, row.Quantity.String())
			s.Equal(tt.amount, row.Amount.String())
			s.Equal(tt.multipleRates, row.PriceID == nil)
			s.Equal(tt.roundOff == "", row.RoundOff == nil)
			s.True(decimal.RequireFromString(lo.CoalesceOrEmpty(tt.roundOff, "0")).Equal(lo.FromPtr(row.RoundOff)), "round_off %s", row.RoundOff)
			s.Equal("v1", lo.FromPtr(inv.LineItems[0].PriceID), "billed lines keep their price")
		})
	}
}

type failingPriceList struct {
	price.Repository
}

func (failingPriceList) ListByIDs(context.Context, []string) ([]*price.Price, error) {
	return nil, errors.New("prices unavailable")
}

// Payment settlement and webhooks read the invoice too, so rows made only for display cannot fail it.
func (s *InvoiceServiceSuite) TestInvoiceReadSurvivesGroupingFailure() {
	s.setupGroupingCatalog()
	ctx := s.GetContext()
	svc := s.service.(*invoiceService)
	s.Require().NoError(svc.FeatureRepo.Create(ctx, &feature.Feature{
		ID: "speech", MeterID: "minutes", BaseModel: types.GetDefaultBaseModel(ctx),
		ReportingUnit: testutil.NewReportingUnit("hour", "hours", "60"),
	}))
	inv := &invoice.Invoice{
		ID: "inv_lookup_fails", CustomerID: s.testData.customer.ID, InvoiceType: types.InvoiceTypeOneOff, Currency: "inr",
		InvoiceStatus: types.InvoiceStatusFinalized, BaseModel: types.GetDefaultBaseModel(ctx),
		LineItems: []*invoice.InvoiceLineItem{
			groupingUsage("a", "v1", "minutes", 1, 11, 120, 200), groupingUsage("b", "v2", "minutes", 11, 21, 60, 240),
		},
	}
	for _, line := range inv.LineItems {
		line.BaseModel = types.GetDefaultBaseModel(ctx)
	}
	s.Require().NoError(s.invoiceRepo.CreateWithLineItems(ctx, inv))

	params := svc.ServiceParams
	params.PriceRepo = failingPriceList{Repository: svc.PriceRepo}
	failing := NewInvoiceService(params).(*invoiceService)
	got, err := failing.GetInvoice(ctx, inv.ID)

	s.Require().NoError(err)
	s.Require().Len(got.LineItems, 2)
	s.Empty(got.GroupedLineItems)
	s.Equal("2 hours", got.LineItems[0].QuantityDisplay)

	formatted, err := svc.GetInvoice(ctx, inv.ID)
	s.Require().NoError(err)
	s.Require().Len(formatted.GroupedLineItems, 1)
	failing.formatInvoicesForDisplay(ctx, formatted)
	s.Empty(formatted.GroupedLineItems, "rows from before the usage breakdown must not outlive it")
}

func (s *InvoiceServiceSuite) TestRowsShowByNameThenDate() {
	s.setupGroupingCatalog()
	named := func(name string, line *invoice.InvoiceLineItem) *invoice.InvoiceLineItem {
		line.DisplayName = lo.ToPtr(name)
		return line
	}

	tests := []struct {
		name        string
		invoiceType types.InvoiceType
		lines       []*invoice.InvoiceLineItem
		wantLines   string
		wantRows    string
	}{
		{"nothing combines", types.InvoiceTypeSubscription, []*invoice.InvoiceLineItem{
			named("Storage", groupingUsage("a", "v2", "peak", 11, 21, 1, 1)), named("Seats", groupingFixed("d", "hourly_peak", 1, 30, 1, 1)),
			named("api calls", groupingUsage("b", "other", "users", 1, 30, 1, 1)), named("Storage", groupingUsage("e", "v1", "peak", 1, 11, 1, 1)),
			named("Seats", groupingFixed("c", "daily_peak", 1, 30, 1, 1)),
		}, "b c d e a", ""},
		{"a combined row goes by its latest name", types.InvoiceTypeSubscription, []*invoice.InvoiceLineItem{
			named("Speech to text", groupingUsage("c", "v2", "minutes", 11, 21, 1, 1)), named("Audio", groupingUsage("b", "v1", "minutes", 1, 11, 1, 1)),
			named("Seats", groupingFixed("a", "other", 1, 30, 1, 1)),
		}, "b a c", "a c"},
		{"a one-off invoice keeps the order its lines were added in", types.InvoiceTypeOneOff, []*invoice.InvoiceLineItem{
			named("Extra hours", groupingFixed("c", "other", 1, 30, 1, 1)), named("Setup", groupingFixed("a", "v1", 1, 30, 1, 1)), named("Kickoff", groupingFixed("b", "hourly_peak", 1, 30, 1, 1)),
		}, "a b c", ""},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			inv := dto.NewInvoiceResponse(&invoice.Invoice{InvoiceType: tt.invoiceType, LineItems: tt.lines})

			s.service.(*invoiceService).formatInvoicesForDisplay(s.GetContext(), inv)

			ids := func(line *dto.InvoiceLineItemResponse, _ int) string { return line.ID }
			s.Equal(tt.wantLines, strings.Join(lo.Map(inv.LineItems, ids), " "))
			s.Equal(tt.wantRows, strings.Join(lo.Map(inv.GroupedLineItems, ids), " "))
		})
	}
}

// The PDF prints a heading whenever the group changes, and none above ungrouped rows.
func (s *InvoiceServiceSuite) TestPDFKeepsEachGroupTogether() {
	ctx := s.GetContext()
	s.Require().NoError(s.GetStores().TenantRepo.Create(ctx, &tenant.Tenant{ID: types.GetTenantID(ctx), Name: "Acme"}))
	for _, name := range []string{"Voice", "Messaging"} {
		s.Require().NoError(s.GetStores().GroupRepo.Create(ctx, &group.Group{ID: name, Name: name, BaseModel: types.GetDefaultBaseModel(ctx)}))
	}
	charges := []struct{ name, group string }{{"Transcription", "Voice"}, {"Seats", ""}, {"SMS", "Messaging"}, {"Dubbing", "Voice"}, {"Email", "Messaging"}}
	for _, charge := range charges {
		s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, &price.Price{ID: "price_" + charge.name, GroupID: charge.group, BaseModel: types.GetDefaultBaseModel(ctx)}))
	}

	for invoiceType, want := range map[types.InvoiceType][]string{
		types.InvoiceTypeSubscription: {": Seats", "Messaging: Email", "Messaging: SMS", "Voice: Dubbing", "Voice: Transcription"},
		types.InvoiceTypeOneOff:       {"Voice: Transcription", ": Seats", "Messaging: SMS", "Voice: Dubbing", "Messaging: Email"},
	} {
		s.Run(string(invoiceType), func() {
			inv := &invoice.Invoice{
				ID: "inv_" + string(invoiceType), CustomerID: s.testData.customer.ID, InvoiceType: invoiceType, Currency: "inr",
				SubscriptionID: lo.ToPtr("sub_archived"), InvoiceStatus: types.InvoiceStatusFinalized, BaseModel: types.GetDefaultBaseModel(ctx),
			}
			for i, charge := range charges {
				line := groupingFixed(fmt.Sprintf("%s_%d", inv.ID, i), "price_"+charge.name, 1, 30, 1, 10)
				line.DisplayName = lo.ToPtr(charge.name)
				line.BaseModel = types.GetDefaultBaseModel(ctx)
				inv.LineItems = append(inv.LineItems, line)
			}
			s.Require().NoError(s.invoiceRepo.CreateWithLineItems(ctx, inv))

			data, _, _, err := s.service.(*invoiceService).invoicePDFData(ctx, inv.ID)

			s.Require().NoError(err)
			s.Equal(want, lo.Map(data.LineItems, func(item pdf.LineItemData, _ int) string { return item.Group + ": " + item.DisplayName }))
		})
	}
}

func (s *InvoiceServiceSuite) TestInvoiceAndPDFShowOneRowPerCharge() {
	s.setupGroupingCatalog()
	ctx := s.GetContext()
	s.Require().NoError(s.GetStores().TenantRepo.Create(ctx, &tenant.Tenant{ID: types.GetTenantID(ctx), Name: "Acme"}))
	s.Require().NoError(s.GetStores().CouponRepo.Create(ctx, &coupon.Coupon{ID: "launch", Name: "Launch", Type: types.CouponTypeFixed, BaseModel: types.GetDefaultBaseModel(ctx)}))
	inv := &invoice.Invoice{
		ID: "inv_grouped", CustomerID: s.testData.customer.ID, InvoiceType: types.InvoiceTypeOneOff, Currency: "inr",
		InvoiceStatus: types.InvoiceStatusFinalized, Subtotal: decimal.NewFromInt(640), TotalDiscount: decimal.NewFromInt(40),
		TotalTax: decimal.NewFromInt(108), Total: decimal.NewFromInt(708), BaseModel: types.GetDefaultBaseModel(ctx),
		LineItems: []*invoice.InvoiceLineItem{
			groupingUsage("a", "v1", "minutes", 1, 11, 100, 200), groupingUsage("b", "v2", "minutes", 11, 21, 80, 240), groupingUsage("c", "v3", "minutes", 21, 30, 50, 200),
		},
	}
	for _, line := range inv.LineItems {
		line.BaseModel = types.GetDefaultBaseModel(ctx)
	}
	s.Require().NoError(s.invoiceRepo.CreateWithLineItems(ctx, inv))
	for lineID, discount := range map[string]int64{"a": 20, "b": 15, "c": 5} {
		s.Require().NoError(s.GetStores().CouponApplicationRepo.Create(ctx, &coupon_application.CouponApplication{
			ID: "ca_" + lineID, CouponID: "launch", InvoiceID: inv.ID, InvoiceLineItemID: lo.ToPtr(lineID), Currency: "inr",
			DiscountType: types.CouponTypeFixed, DiscountedAmount: decimal.NewFromInt(discount), BaseModel: types.GetDefaultBaseModel(ctx),
		}))
	}
	s.Require().NoError(s.GetStores().GroupRepo.Create(ctx, &group.Group{ID: "voice", Name: "Voice", BaseModel: types.GetDefaultBaseModel(ctx)}))
	latestPrice, err := s.GetStores().PriceRepo.Get(ctx, "v3")
	s.Require().NoError(err)
	latestPrice.GroupID, latestPrice.EndDate = "voice", lo.ToPtr(groupingDay(30))
	s.Require().NoError(s.GetStores().PriceRepo.Update(ctx, latestPrice, false))
	svc := s.service.(*invoiceService)

	got, err := svc.GetInvoice(ctx, inv.ID)
	s.Require().NoError(err)
	s.Len(got.LineItems, 3)
	s.Require().Len(got.GroupedLineItems, 1)

	data, _, _, err := svc.invoicePDFData(ctx, inv.ID)
	s.Require().NoError(err)
	s.Require().Len(data.LineItems, 1)
	s.Equal(640.0, data.LineItems[0].Amount)
	s.Equal(230.0, data.LineItems[0].Quantity)
	s.Equal("Voice", data.LineItems[0].Group, "the latest price keeps its heading after it ends")
	s.Equal(640.0, data.Subtotal)
	s.Require().Len(data.AppliedDiscounts, 1)
	s.Equal(40.0, data.AppliedDiscounts[0].DiscountAmount)
	s.Equal("Speech to text", data.AppliedDiscounts[0].LineItemRef)
}

// A 10% coupon on one of two billed lines is not 10% off the row they make.
func (s *InvoiceServiceSuite) TestPDFMarksPercentageOffPartOfRow() {
	s.setupGroupingCatalog()
	ctx := s.GetContext()
	converted := func(id, priceID string, from, to int, source int64) *invoice.InvoiceLineItem {
		line := groupingFixed(id, priceID, from, to, 5, source*80)
		line.FxConversion = &types.FxConversion{ChargeCurrency: "usd", Source: types.FxConversionSource{Subtotal: decimal.NewFromInt(source)}}
		return line
	}
	billed := func() []*invoice.InvoiceLineItem {
		return []*invoice.InvoiceLineItem{groupingFixed("a", "v1", 1, 11, 5, 100), groupingFixed("b", "v2", 11, 30, 5, 100)}
	}

	tests := []struct {
		name    string
		lines   []*invoice.InvoiceLineItem
		applied map[string]int64 // the amount the coupon was taken from, by line
		want    string
	}{
		{"every line", billed(), map[string]int64{"a": 100, "b": 100}, "Seats"},
		{"one line", billed(), map[string]int64{"a": 100}, "Seats (part of the charge)"},
		{"the only line that charged anything", []*invoice.InvoiceLineItem{
			groupingFixed("a", "v1", 1, 11, 5, 0), groupingFixed("b", "v2", 11, 30, 5, 100),
		}, map[string]int64{"b": 100}, "Seats"},
		{"a line shown on its own", billed()[:1], map[string]int64{"a": 100}, "Seats"},
		{"every line, before conversion", []*invoice.InvoiceLineItem{
			converted("a", "v1", 1, 11, 100), converted("b", "v2", 11, 30, 100),
		}, map[string]int64{"a": 100, "b": 100}, "Seats"},
	}
	for i, tt := range tests {
		s.Run(tt.name, func() {
			inv := dto.NewInvoiceResponse(&invoice.Invoice{ID: fmt.Sprintf("inv_partial_%d", i), LineItems: tt.lines})
			for lineID, amount := range tt.applied {
				s.Require().NoError(s.GetStores().CouponApplicationRepo.Create(ctx, &coupon_application.CouponApplication{
					ID: inv.ID + lineID, CouponID: "launch", InvoiceID: inv.ID, InvoiceLineItemID: lo.ToPtr(lineID), Currency: "inr",
					DiscountType: types.CouponTypePercentage, DiscountPercentage: lo.ToPtr(decimal.NewFromInt(10)),
					OriginalPrice: decimal.NewFromInt(amount), DiscountedAmount: decimal.NewFromInt(amount / 10), BaseModel: types.GetDefaultBaseModel(ctx),
				}))
			}
			svc := s.service.(*invoiceService)
			s.Require().NoError(svc.groupLineItems(ctx, inv))

			discounts, err := svc.getAppliedDiscountsForPDF(ctx, inv)

			s.Require().NoError(err)
			s.Require().Len(discounts, 1)
			s.Equal(tt.want, discounts[0].LineItemRef)
			s.Equal(10.0, discounts[0].Value)
		})
	}
}
