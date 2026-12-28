package revenuereport

import (
	"context"
	"sort"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/ee/service"
	revrecsvc "github.com/flexprice/flexprice/internal/ee/service/revrec"
	contractRepo "github.com/flexprice/flexprice/internal/repository/contract"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	productRepo "github.com/flexprice/flexprice/internal/repository/product"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
)

// RevenueReportService builds revenue reports from the journal; nothing is persisted.
type RevenueReportService interface {
	// GetRollforward returns the opening, movements by category and closing per ended month and account.
	GetRollforward(ctx context.Context, req *dto.RollforwardRequest) (*dto.RollforwardResponse, error)
	// GetWaterfall returns revenue per group and month: actual, pending and scheduled.
	GetWaterfall(ctx context.Context, req *dto.WaterfallRequest) (*dto.WaterfallResponse, error)
	// GetInvoicingSchedule returns the invoice totals per month: invoiced, voided and upcoming.
	GetInvoicingSchedule(ctx context.Context, req *dto.InvoicingScheduleRequest) (*dto.InvoicingScheduleResponse, error)
}

type revenueReportService struct {
	journalRepo        journalRepo.Repository
	recognitionService revrecsvc.RevenueRecognitionService
	contractRepo       contractRepo.Repository
	subRepo            subscription.Repository
	invoiceRepo        invoice.Repository
	invoiceService     service.InvoiceService
	productRepo        productRepo.Repository
}

func NewRevenueReportService(
	journalRepo journalRepo.Repository,
	recognitionService revrecsvc.RevenueRecognitionService,
	contractRepo contractRepo.Repository,
	subRepo subscription.Repository,
	invoiceRepo invoice.Repository,
	invoiceService service.InvoiceService,
	productRepo productRepo.Repository,
) RevenueReportService {
	return &revenueReportService{
		journalRepo:        journalRepo,
		recognitionService: recognitionService,
		contractRepo:       contractRepo,
		subRepo:            subRepo,
		invoiceRepo:        invoiceRepo,
		invoiceService:     invoiceService,
		productRepo:        productRepo,
	}
}

// groupKey is one account's rollforward line across periods; a key that is not grouped by stays empty.
type groupKey struct {
	account    types.LedgerAccountKey
	customerID string
	contractID string
	pobID      string
	productID  string
}

const (
	// defaultLimit is the item rows per page when the request sets none.
	defaultLimit = 50
	periodLayout = "2006-01"
)

// currencies lists every currency with entries, most entries first, and the one to report: the requested one, else
// the first.
func (s *revenueReportService) currencies(ctx context.Context, requested string) (string, []string, error) {
	currencies, err := s.journalRepo.Currencies(ctx)
	if err != nil {
		return "", nil, err
	}
	return lo.CoalesceOrEmpty(requested, lo.FirstOrEmpty(currencies)), currencies, nil
}

// GetRollforward carries each group's closing into the next month's opening, so opening(P) = closing(P−1).
// e.g. Feb deferred for acme: opening 1,100, earned −100, closing 1,000.
func (s *revenueReportService) GetRollforward(ctx context.Context, req *dto.RollforwardRequest) (*dto.RollforwardResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	currency, currencies, err := s.currencies(ctx, req.Currency)
	if err != nil {
		return nil, err
	}
	req.Currency = currency
	start, end, err := req.PeriodRange()
	if err != nil {
		return nil, err
	}

	// e.g. [{Feb, deferred, acme, opening 1100, earned −100, closing 1000}, {Feb, deferred, beta, opening 0, invoiced 100, earned −100, closing 0}]
	rows, err := s.rollforwardRows(ctx, &journalRepo.SumFilter{
		Currency:      req.Currency,
		PeriodStart:   start,
		PeriodEnd:     end,
		Accounts:      req.ReportAccounts(),
		EntryStatuses: types.DraftAndFinalizedJournalStatuses,
		CustomerIDs:   req.CustomerIDs,
		ContractIDs:   req.ContractIDs,
		POBIDs:        req.POBIDs,
		CreatedAtLTE:  req.PostedBy,
		GroupBy:       req.GroupBy,
	})
	if err != nil {
		return nil, err
	}

	// Totals e.g. [{Feb, deferred, opening 1100, invoiced 100, earned −200, closing 1000}]; items are the rows, paged.
	resp := &dto.RollforwardResponse{Currency: currency, Currencies: currencies, Totals: totalsOf(rows), Items: []*dto.RollforwardRow{}}
	if len(req.GroupBy) > 0 {
		limit := lo.Ternary(req.Limit > 0, req.Limit, defaultLimit)
		resp.Items = lo.Subset(rows, req.Offset, uint(limit))
		resp.Pagination = lo.ToPtr(types.NewPaginationResponse(len(rows), limit, req.Offset))
	}

	return resp, nil
}

// rollforwardRows returns every group's rows for the filter's months, ordered by customer, contract, POB, product and account.
func (s *revenueReportService) rollforwardRows(ctx context.Context, f *journalRepo.SumFilter) ([]*dto.RollforwardRow, error) {
	// e.g. [{opening, deferred, acme, 1100}, {Feb, deferred, revenue_offset, acme, −100}, {Feb, deferred, invoice_finalized, beta, 100}, ...]
	sums, err := s.journalRepo.SumLines(ctx, f)
	if err != nil {
		return nil, err
	}

	// e.g. {deferred, acme} → [opening 1100, Feb revenue_offset −100]; {deferred, beta} → [Feb invoice_finalized 100, ...]
	byGroup := lo.GroupBy(sums, func(sum *journalRepo.LineSum) groupKey {
		return groupKey{
			account:    sum.Account,
			customerID: lo.FromPtr(sum.CustomerID),
			contractID: lo.FromPtr(sum.ContractID),
			pobID:      lo.FromPtr(sum.POBID),
			productID:  lo.FromPtr(sum.ProductID),
		}
	})
	keys := lo.Keys(byGroup)
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.customerID != b.customerID {
			return a.customerID < b.customerID
		}
		if a.contractID != b.contractID {
			return a.contractID < b.contractID
		}
		if a.pobID != b.pobID {
			return a.pobID < b.pobID
		}
		if a.productID != b.productID {
			return a.productID < b.productID
		}
		return a.account < b.account
	})

	var rows []*dto.RollforwardRow
	for _, key := range keys {
		rows = append(rows, rollGroup(key, byGroup[key], f.PeriodStart, f.PeriodEnd)...)
	}
	return rows, nil
}

// rollGroup returns one group's rows from start to end, signed in the account's normal direction; months with no
// balance and no movement are skipped.
// e.g. unbilled with Dr 100 revenue_earned in Feb → Feb row: opening 0, earned +100, closing 100.
func rollGroup(key groupKey, sums []*journalRepo.LineSum, start, end time.Time) []*dto.RollforwardRow {
	// e.g. openings [opening 1100], moves [Feb revenue_offset −100]
	openings, moves := lo.FilterReject(sums, func(sum *journalRepo.LineSum, _ int) bool { return sum.PeriodStart == nil })

	opening := decimal.Zero
	for _, sum := range openings {
		opening = opening.Add(key.account.NormalBalance(sum.Net))
	}

	// Keyed by YYYY-MM, not time, so a database time zone cannot split a month.
	// e.g. {"2026-02": [revenue_offset −100]}
	byPeriod := lo.GroupBy(moves, func(sum *journalRepo.LineSum) string { return sum.PeriodStart.Format(periodLayout) })

	var rows []*dto.RollforwardRow
	for _, month := range utils.Months(start, end) {
		period := month.Format(periodLayout)

		// e.g. deferred in Feb: {invoiced: 100, earned: −200}
		movements := map[types.MovementCategory]decimal.Decimal{}
		for _, sum := range byPeriod[period] {
			category := movementCategory(sum.EventType, key.account)
			movements[category] = movements[category].Add(key.account.NormalBalance(sum.Net))
		}

		if opening.IsZero() && len(movements) == 0 {
			continue
		}

		closing := opening.Add(decimal.Sum(decimal.Zero, lo.Values(movements)...))
		rows = append(rows, &dto.RollforwardRow{
			Period:     period,
			Account:    key.account,
			CustomerID: lo.EmptyableToPtr(key.customerID),
			ContractID: lo.EmptyableToPtr(key.contractID),
			POBID:      lo.EmptyableToPtr(key.pobID),
			ProductID:  lo.EmptyableToPtr(key.productID),
			Opening:    opening,
			Movements:  movements,
			Closing:    closing,
		})
		opening = closing
	}

	return rows
}

// totalsOf sums rows per period and account across groups, ordered by period then account.
func totalsOf(rows []*dto.RollforwardRow) []*dto.RollforwardRow {
	type totalKey struct {
		period  string
		account types.LedgerAccountKey
	}

	// e.g. {Feb, deferred} → acme's row + beta's row: opening 1100 + 0, invoiced 0 + 100, earned −100 + −100
	totals := map[totalKey]*dto.RollforwardRow{}
	for _, row := range rows {
		key := totalKey{period: row.Period, account: row.Account}
		total, ok := totals[key]
		if !ok {
			total = &dto.RollforwardRow{Period: row.Period, Account: row.Account, Movements: map[types.MovementCategory]decimal.Decimal{}}
			totals[key] = total
		}
		total.Opening = total.Opening.Add(row.Opening)
		total.Closing = total.Closing.Add(row.Closing)
		for category, amount := range row.Movements {
			total.Movements[category] = total.Movements[category].Add(amount)
		}
	}

	result := lo.Values(totals)
	sort.Slice(result, func(i, j int) bool {
		if result[i].Period != result[j].Period {
			return result[i].Period < result[j].Period
		}
		return result[i].Account < result[j].Account
	})

	return result
}

// movementCategory maps a line to its rollforward category: the offset is earned on deferred and invoiced on unbilled.
func movementCategory(eventType types.JournalEventType, account types.LedgerAccountKey) types.MovementCategory {
	switch eventType {
	case types.JournalEventInvoiceFinalized, types.JournalEventInvoiceVoided:
		return types.MovementCategoryInvoiced
	case types.JournalEventRevenueEarned:
		return types.MovementCategoryEarned
	case types.JournalEventRevenueOffset:
		return lo.Ternary(account == types.LedgerAccountUnbilledReceivable, types.MovementCategoryInvoiced, types.MovementCategoryEarned)
	case types.JournalEventPaymentSucceeded, types.JournalEventPaymentReversed:
		return types.MovementCategoryPayments
	case types.JournalEventRefundSucceeded:
		return types.MovementCategoryRefunds
	default: // credit notes, and any manual adjustment event added later
		return types.MovementCategoryAdjustments
	}
}

// cellKey is one waterfall cell: the group (customer, contract, POB or product; "" when the line has none) and a YYYY-MM month.
type cellKey struct {
	group  string
	period string
}

// balance is a group's closing deferred and unbilled at a month end.
type balance struct {
	deferred decimal.Decimal
	unbilled decimal.Decimal
}

// GetWaterfall builds each cell from four sources: actual from the journal, pending from the daily run's previews,
// scheduled from a recognition dry run at the range's end, and month-end balances from the rollforward. Lines without
// the grouped key collect under a null-key row, so rows add up to totals.
// e.g. by customer on Mar 15, Jan–Apr: acme [Jan actual 200, Feb actual 200, Mar pending 90.32 + scheduled 109.68, Apr scheduled 100].
func (s *revenueReportService) GetWaterfall(ctx context.Context, req *dto.WaterfallRequest) (*dto.WaterfallResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	currency, currencies, err := s.currencies(ctx, req.Currency)
	if err != nil {
		return nil, err
	}
	req.Currency = currency
	start, end, err := req.PeriodRange()
	if err != nil {
		return nil, err
	}
	groupBy := req.ReportGroupBy()
	now := lo.FromPtrOr(req.AsOf, clock.Now()).UTC()

	// e.g. ["2026-01", "2026-02"]
	periods := lo.Map(utils.Months(start, end), func(month time.Time, _ int) string { return month.Format(periodLayout) })

	actual, err := s.postedRevenue(ctx, req, groupBy, start, end, types.DraftAndFinalizedJournalStatuses)
	if err != nil {
		return nil, err
	}
	pending, scheduled, err := s.forecastRevenue(ctx, req, groupBy, periods, start, end, now)
	if err != nil {
		return nil, err
	}
	balances, detailsThrough, err := s.monthEndBalances(ctx, req, groupBy, start, end, now)
	if err != nil {
		return nil, err
	}

	rows := waterfallRows(groupBy, periods, actual, pending, scheduled, balances, detailsThrough)
	limit := lo.Ternary(req.Limit > 0, req.Limit, defaultLimit)
	items := lo.Subset(rows, req.Offset, uint(limit))
	if groupBy == types.RevenueReportGroupByProduct {
		productIDs := lo.Compact(lo.Map(items, func(row *dto.WaterfallRow, _ int) string { return lo.FromPtr(row.ProductID) }))
		names, err := service.ProductNames(ctx, s.productRepo, productIDs)
		if err != nil {
			return nil, err
		}
		for _, row := range items {
			row.ProductName = lo.EmptyableToPtr(names[lo.FromPtr(row.ProductID)])
		}
	}

	return &dto.WaterfallResponse{
		Currency:   currency,
		Currencies: currencies,
		Totals:     waterfallTotals(periods, rows, detailsThrough),
		Items:      items,
		Pagination: lo.ToPtr(types.NewPaginationResponse(len(rows), limit, req.Offset)),
	}, nil
}

// postedRevenue is the revenue the journal holds in the statuses for each month of the range, per group.
// e.g. draft and finalized → {acme, 2026-01}: 200, {acme, 2026-02}: 200
func (s *revenueReportService) postedRevenue(ctx context.Context, req *dto.WaterfallRequest, groupBy types.RevenueReportGroupBy, start, end time.Time, statuses []types.JournalEntryStatus) (map[cellKey]decimal.Decimal, error) {
	sums, err := s.journalRepo.SumLines(ctx, &journalRepo.SumFilter{
		Currency:        req.Currency,
		PeriodStart:     start,
		PeriodEnd:       end,
		Accounts:        []types.LedgerAccountKey{types.LedgerAccountRevenue},
		EntryStatuses:   statuses,
		CustomerIDs:     req.CustomerIDs,
		ContractIDs:     req.ContractIDs,
		POBIDs:          req.POBIDs,
		ProductIDs:      req.ProductIDs,
		SubscriptionIDs: req.SubscriptionIDs,
		GroupBy:         []types.RevenueReportGroupBy{groupBy},
		ExcludeOpening:  true,
	})
	if err != nil {
		return nil, err
	}

	revenue := map[cellKey]decimal.Decimal{}
	for _, sum := range sums {
		key := cellKey{group: groupValue(groupBy, sum.CustomerID, sum.ContractID, sum.POBID, sum.ProductID), period: sum.PeriodStart.Format(periodLayout)}
		revenue[key] = revenue[key].Add(sum.Net)
	}
	return revenue, nil
}

// forecastRevenue is pending, the open month to date as the latest daily run previewed it, and scheduled, what a run at
// the range's end (or now, for a range already ended) would add on top: invoiced but not yet earned, and ended months not
// posted yet. So pending + scheduled is what each month still recognizes.
// e.g. on Mar 15, annual 1,200 from Jan 1: preview → Mar 45.16; at the range end → Mar–Dec 100 each; scheduled Mar 54.84.
func (s *revenueReportService) forecastRevenue(ctx context.Context, req *dto.WaterfallRequest, groupBy types.RevenueReportGroupBy, periods []string, start, end, now time.Time) (pending, scheduled map[cellKey]decimal.Decimal, err error) {
	// With no journal entries and no requested currency there is no single currency to forecast in.
	if req.Currency == "" {
		return map[cellKey]decimal.Decimal{}, map[cellKey]decimal.Decimal{}, nil
	}

	pending, err = s.postedRevenue(ctx, req, groupBy, start, end, []types.JournalEntryStatus{types.JournalEntryStatusPreview})
	if err != nil {
		return nil, nil, err
	}

	// Noon UTC on the 1st after the range is the 1st in every timezone, so no partial month is added. A range that has
	// already ended runs at now, which covers its months the daily run has not posted.
	asOf := end.AddDate(0, 1, 0).Add(12 * time.Hour)
	if asOf.Before(now) {
		asOf = now
	}
	endEntries, err := s.recognitionService.Forecast(ctx, revrecsvc.ForecastRequest{
		Filter: revrecsvc.UnitFilter{
			Currency:        req.Currency,
			CustomerIDs:     req.CustomerIDs,
			ContractIDs:     req.ContractIDs,
			SubscriptionIDs: req.SubscriptionIDs,
		},
		AsOf: asOf,
	})
	if err != nil {
		return nil, nil, err
	}
	scheduled = revenueByCell(endEntries, groupBy, periods, req.POBIDs, req.ProductIDs)
	for key, amount := range pending {
		scheduled[key] = scheduled[key].Sub(amount)
	}
	return pending, scheduled, nil
}

// monthEndBalances is each group's closing deferred and unbilled for the months in range ended by now, with the last
// such month; empty without details or when no month in range has ended.
// e.g. {acme, 2026-01}: {deferred 1100, unbilled 0}, {acme, 2026-02}: {deferred 1000, unbilled 0}; through "2026-02"
func (s *revenueReportService) monthEndBalances(ctx context.Context, req *dto.WaterfallRequest, groupBy types.RevenueReportGroupBy, start, end, now time.Time) (map[cellKey]balance, string, error) {
	lastEnded := utils.LastEndedMonth(now)
	if !req.Details || start.After(lastEnded) {
		return nil, "", nil
	}
	detailsEnd := lo.Ternary(end.After(lastEnded), lastEnded, end)

	rows, err := s.rollforwardRows(ctx, &journalRepo.SumFilter{
		Currency:        req.Currency,
		PeriodStart:     start,
		PeriodEnd:       detailsEnd,
		Accounts:        []types.LedgerAccountKey{types.LedgerAccountDeferredRevenue, types.LedgerAccountUnbilledReceivable},
		EntryStatuses:   types.DraftAndFinalizedJournalStatuses,
		CustomerIDs:     req.CustomerIDs,
		ContractIDs:     req.ContractIDs,
		POBIDs:          req.POBIDs,
		ProductIDs:      req.ProductIDs,
		SubscriptionIDs: req.SubscriptionIDs,
		GroupBy:         []types.RevenueReportGroupBy{groupBy},
	})
	if err != nil {
		return nil, "", err
	}

	balances := map[cellKey]balance{}
	for _, row := range rows {
		key := cellKey{group: groupValue(groupBy, row.CustomerID, row.ContractID, row.POBID, row.ProductID), period: row.Period}
		b := balances[key]
		if row.Account == types.LedgerAccountDeferredRevenue {
			b.deferred = row.Closing
		} else {
			b.unbilled = row.Closing
		}
		balances[key] = b
	}
	return balances, detailsEnd.Format(periodLayout), nil
}

// revenueByCell sums the revenue lines of earned entries per cell, for months in range and the POB and product filters.
// e.g. a Mar 14 revenue_earned entry crediting revenue 45.16 for acme → {acme, 2026-03}: 45.16
func revenueByCell(entries []*domainJournal.Entry, groupBy types.RevenueReportGroupBy, periods, pobIDs, productIDs []string) map[cellKey]decimal.Decimal {
	revenue := map[cellKey]decimal.Decimal{}
	for _, e := range entries {
		period := e.BusinessDate().Format(periodLayout)
		if e.EventType() != types.JournalEventRevenueEarned || period < periods[0] || period > periods[len(periods)-1] {
			continue
		}
		for _, l := range e.Lines() {
			if l.Account() != types.LedgerAccountRevenue || (len(pobIDs) > 0 && !lo.Contains(pobIDs, l.POBID())) {
				continue
			}
			if len(productIDs) > 0 && !lo.Contains(productIDs, l.ProductID()) {
				continue
			}
			key := cellKey{group: groupValue(groupBy, lo.ToPtr(e.CustomerID()), lo.EmptyableToPtr(e.ContractID()), lo.EmptyableToPtr(l.POBID()), lo.EmptyableToPtr(l.ProductID())), period: period}
			revenue[key] = revenue[key].Add(l.Net())
		}
	}
	return revenue
}

// groupValue picks the grouped key of a line sum; empty when the line has none.
func groupValue(groupBy types.RevenueReportGroupBy, customerID, contractID, pobID, productID *string) string {
	switch groupBy {
	case types.RevenueReportGroupByContract:
		return lo.FromPtr(contractID)
	case types.RevenueReportGroupByPOB:
		return lo.FromPtr(pobID)
	case types.RevenueReportGroupByProduct:
		return lo.FromPtr(productID)
	default:
		return lo.FromPtr(customerID)
	}
}

// waterfallRows gives each group with any amount one cell per period, ordered by group with the null-key row first;
// balances through detailsThrough default to zero, later ones stay empty.
// e.g. actual {beta, 2026-02}: 100 → [{customer_id: cust_beta, cells: [Jan 0, Feb actual 100 total 100]}]
func waterfallRows(groupBy types.RevenueReportGroupBy, periods []string, actual, pending, scheduled map[cellKey]decimal.Decimal, balances map[cellKey]balance, detailsThrough string) []*dto.WaterfallRow {
	keys := append(append(append(lo.Keys(actual), lo.Keys(pending)...), lo.Keys(scheduled)...), lo.Keys(balances)...)
	groups := lo.Uniq(lo.Map(keys, func(k cellKey, _ int) string { return k.group }))
	sort.Strings(groups)

	rows := []*dto.WaterfallRow{}
	for _, group := range groups {
		row := &dto.WaterfallRow{}
		groupPtr := lo.EmptyableToPtr(group)
		switch groupBy {
		case types.RevenueReportGroupByContract:
			row.ContractID = groupPtr
		case types.RevenueReportGroupByPOB:
			row.POBID = groupPtr
		case types.RevenueReportGroupByProduct:
			row.ProductID = groupPtr
		default:
			row.CustomerID = groupPtr
		}

		empty := true
		for _, period := range periods {
			key := cellKey{group: group, period: period}
			c := &dto.WaterfallCell{Period: period, Revenue: dto.RevenueBreakdown{
				Actual:    actual[key],
				Pending:   pending[key],
				Scheduled: scheduled[key],
			}}
			c.Revenue.Total = c.Revenue.Actual.Add(c.Revenue.Pending).Add(c.Revenue.Scheduled)
			if period <= detailsThrough {
				c.Deferred, c.Unbilled = lo.ToPtr(balances[key].deferred), lo.ToPtr(balances[key].unbilled)
			}
			empty = empty && c.Revenue.Total.IsZero() && lo.FromPtr(c.Deferred).IsZero() && lo.FromPtr(c.Unbilled).IsZero()
			row.Cells = append(row.Cells, c)
		}
		if !empty {
			rows = append(rows, row)
		}
	}
	return rows
}

// waterfallTotals sums every row's cells per period, before paging; balances only through detailsThrough.
// e.g. acme [Feb actual 100] + beta [Feb actual 100] → [Feb actual 200]
func waterfallTotals(periods []string, rows []*dto.WaterfallRow, detailsThrough string) []*dto.WaterfallCell {
	totals := lo.Map(periods, func(period string, _ int) *dto.WaterfallCell {
		total := &dto.WaterfallCell{Period: period}
		if period <= detailsThrough {
			total.Deferred, total.Unbilled = lo.ToPtr(decimal.Zero), lo.ToPtr(decimal.Zero)
		}
		return total
	})

	for _, row := range rows {
		for i, c := range row.Cells {
			if c.Deferred != nil {
				totals[i].Deferred = lo.ToPtr(totals[i].Deferred.Add(*c.Deferred))
				totals[i].Unbilled = lo.ToPtr(totals[i].Unbilled.Add(*c.Unbilled))
			}
			totals[i].Revenue.Total = totals[i].Revenue.Total.Add(c.Revenue.Total)
			totals[i].Revenue.Actual = totals[i].Revenue.Actual.Add(c.Revenue.Actual)
			totals[i].Revenue.Pending = totals[i].Revenue.Pending.Add(c.Revenue.Pending)
			totals[i].Revenue.Scheduled = totals[i].Revenue.Scheduled.Add(c.Revenue.Scheduled)
		}
	}
	return totals
}

// GetInvoicingSchedule sums each subscription's invoice totals per month of its own timezone: finalized invoices as
// invoiced and voided ones as void on their billing date, drafts and previews of invoices not created yet as upcoming.
// e.g. 100 a month in advance from Jan 1, invoiced through Mar 1, Jan–Apr: Jan invoiced 100, Feb invoiced 100, Mar upcoming
// 100, Apr upcoming 100.
func (s *revenueReportService) GetInvoicingSchedule(ctx context.Context, req *dto.InvoicingScheduleRequest) (*dto.InvoicingScheduleResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	start, end, err := req.PeriodRange()
	if err != nil {
		return nil, err
	}

	subIDs := append([]string{}, req.SubscriptionIDs...)
	for _, contractID := range req.ContractIDs {
		sources, err := s.contractRepo.ListAssociations(ctx, contractID)
		if err != nil {
			return nil, err
		}
		for _, source := range sources {
			if source.EntityType() == types.RevRecEntityTypeSubscription {
				subIDs = append(subIDs, source.EntityID())
			}
		}
	}

	months := lo.Map(utils.Months(start, end), func(month time.Time, _ int) *dto.InvoicingScheduleMonth {
		return &dto.InvoicingScheduleMonth{Period: month.Format(periodLayout)}
	})
	byPeriod := lo.KeyBy(months, func(m *dto.InvoicingScheduleMonth) string { return m.Period })
	for _, subID := range lo.Uniq(subIDs) {
		if err := s.addSubscriptionSchedule(ctx, byPeriod, subID, req.Currency, end); err != nil {
			return nil, err
		}
	}
	return &dto.InvoicingScheduleResponse{Months: months}, nil
}

// addSubscriptionSchedule adds one subscription's invoice totals to the months in range, keyed by YYYY-MM; lastMonth is
// the range's last month. Finalized invoices count as invoiced and voided ones as void on their billing date; drafts, and
// the preview of each cycle invoice not created yet, at its period's end, count as upcoming.
// e.g. monthly from Jan 1 with Jan and Feb cycle invoices finalized: Mar and Apr upcoming from the previews at Apr 1, May 1.
func (s *revenueReportService) addSubscriptionSchedule(ctx context.Context, months map[string]*dto.InvoicingScheduleMonth, subID, currency string, lastMonth time.Time) error {
	sub, err := s.subRepo.Get(ctx, subID)
	if err != nil {
		return err
	}
	filter := types.NewNoLimitInvoiceFilter()
	filter.SubscriptionID = sub.ID
	// Skipped is listed so its period, invoiced at zero, is not previewed again.
	filter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusFinalized, types.InvoiceStatusVoided, types.InvoiceStatusDraft, types.InvoiceStatusSkipped}
	invoices, err := s.invoiceRepo.List(ctx, filter)
	if err != nil {
		return err
	}

	loc := types.LoadTimezone(sub.Timezone)
	monthOf := func(t time.Time) *dto.InvoicingScheduleMonth {
		return months[utils.LocalDay(t, loc).Format(periodLayout)]
	}

	// The period ends cycle invoices already cover, in any status, so they are never previewed again.
	invoicedEnds := map[time.Time]bool{}
	for _, inv := range invoices {
		if inv.BillingReason == string(types.InvoiceBillingReasonSubscriptionCycle) && inv.PeriodEnd != nil {
			invoicedEnds[inv.PeriodEnd.Truncate(time.Second).UTC()] = true
		}
		m := monthOf(inv.BillingDate())
		if m == nil || !types.IsMatchingCurrency(inv.Currency, currency) {
			continue
		}
		switch inv.InvoiceStatus {
		case types.InvoiceStatusFinalized:
			m.Invoiced = m.Invoiced.Add(inv.Total)
		case types.InvoiceStatusVoided:
			m.Void = m.Void.Add(inv.Total)
		case types.InvoiceStatusDraft:
			m.Upcoming = m.Upcoming.Add(inv.Total)
		}
	}

	ended := sub.SubscriptionStatus == types.SubscriptionStatusCancelled || (sub.EndDate != nil && !sub.EndDate.After(clock.Now()))
	if ended || !types.IsMatchingCurrency(sub.Currency, currency) {
		return nil
	}

	// Each cycle invoice is created at its period's end, until the range ends or the subscription ends or cancels.
	horizon := time.Date(lastMonth.Year(), lastMonth.Month()+1, 1, 0, 0, 0, 0, loc)
	until := sub.EndDate
	if sub.CancelAt != nil && (until == nil || sub.CancelAt.Before(*until)) {
		until = sub.CancelAt
	}
	grid, err := types.NewBillingPeriodGrid(sub.BillingAnchor, sub.BillingPeriod, max(sub.BillingPeriodCount, 1), sub.Timezone)
	if err != nil {
		return err
	}
	for start := sub.StartDate; start.Before(horizon) && (until == nil || start.Before(*until)); {
		end := types.FullBillingPeriod(start, grid).End
		if until != nil && until.Before(end) {
			end = *until
		}
		if m := monthOf(end); m != nil && !invoicedEnds[end.Truncate(time.Second).UTC()] {
			preview, err := s.invoiceService.GetPreviewInvoice(ctx, dto.GetPreviewInvoiceRequest{SubscriptionID: sub.ID, PeriodStart: &start, PeriodEnd: &end})
			if err != nil {
				return err
			}
			m.Upcoming = m.Upcoming.Add(preview.Total)
		}
		start = end
	}
	return nil
}
