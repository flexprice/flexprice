package recognition

import (
	"context"
	"sort"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	domainPOB "github.com/flexprice/flexprice/internal/domain/pob"
	domainRecognition "github.com/flexprice/flexprice/internal/domain/recognition"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	accountingperiodsvc "github.com/flexprice/flexprice/internal/ee/service/accountingperiod"
	pobsvc "github.com/flexprice/flexprice/internal/ee/service/pob"
	contractRepo "github.com/flexprice/flexprice/internal/repository/contract"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	pobRepo "github.com/flexprice/flexprice/internal/repository/pob"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
)

type contractRecognizer struct {
	contractRepo  contractRepo.Repository
	pobRepo       pobRepo.Repository
	pobService    pobsvc.PerformanceObligationService
	periodService accountingperiodsvc.AccountingPeriodService
	journalRepo   journalRepo.Repository
	invoiceRepo   invoice.Repository
	timezones     timezones
}

func NewContractRecognizer(
	contractRepo contractRepo.Repository,
	pobRepo pobRepo.Repository,
	pobService pobsvc.PerformanceObligationService,
	periodService accountingperiodsvc.AccountingPeriodService,
	journalRepo journalRepo.Repository,
	invoiceRepo invoice.Repository,
	subRepo subscription.Repository,
	customerRepo customer.Repository,
) ContractRecognizer {
	return &contractRecognizer{
		contractRepo:  contractRepo,
		pobRepo:       pobRepo,
		pobService:    pobService,
		periodService: periodService,
		journalRepo:   journalRepo,
		invoiceRepo:   invoiceRepo,
		timezones:     timezones{subRepo: subRepo, customerRepo: customerRepo},
	}
}

func (r *contractRecognizer) Kind() RecognizerKind {
	return RecognizerKindContract
}

func (r *contractRecognizer) LockKey(id string) string {
	return domainRecognition.ContractLockKey(id)
}

func (r *contractRecognizer) ReplaceFilter(id string, statuses []types.JournalEntryStatus) *journalRepo.Filter {
	return &journalRepo.Filter{
		ContractIDs:   []string{id},
		EventTypes:    []types.JournalEventType{types.JournalEventRevenueEarned, types.JournalEventRevenueOffset},
		EntryStatuses: statuses,
	}
}

func (r *contractRecognizer) Prepare(ctx context.Context, id string) error {
	return r.pobService.Reconcile(ctx, id)
}

func (r *contractRecognizer) Match(ctx context.Context, filter ForecastFilter) ([]string, error) {
	if len(filter.SubscriptionIDs) > 0 {
		return nil, nil
	}
	contracts, err := r.contractRepo.List(ctx, &contractRepo.Filter{
		QueryFilter:      types.NewNoLimitQueryFilter(),
		ContractIDs:      filter.ContractIDs,
		CustomerIDs:      filter.CustomerIDs,
		ContractStatuses: []types.ContractStatus{types.ContractStatusActive, types.ContractStatusEnded},
	})
	if err != nil {
		return nil, err
	}
	ids := lo.FilterMap(contracts, func(c *domainContract.Contract, _ int) (string, bool) {
		return c.ID(), !c.Legacy() && (filter.Currency == "" || c.Currency() == filter.Currency)
	})
	sort.Strings(ids)
	return ids, nil
}

// Due is the scoped contract, or every contract of the scoped customer; else every active contract, every contract
// ended in the last two months (it may still owe its last month), and every contract of a subscription with an
// invoice changed since `since`. Legacy contracts are never due.
func (r *contractRecognizer) Due(ctx context.Context, since, asOf time.Time, scope Scope) ([]string, error) {
	if scope.ContractID != "" {
		c, err := r.contractRepo.GetByID(ctx, scope.ContractID)
		if err != nil || c.Legacy() {
			return nil, err
		}
		return []string{scope.ContractID}, nil
	}
	if scope.CustomerID != "" {
		contracts, err := r.contractRepo.List(ctx, &contractRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter(), CustomerIDs: []string{scope.CustomerID}})
		if err != nil {
			return nil, err
		}
		return dueIDs(contracts), nil
	}

	active, err := r.contractRepo.List(ctx, &contractRepo.Filter{
		QueryFilter:      types.NewNoLimitQueryFilter(),
		ContractStatuses: []types.ContractStatus{types.ContractStatusActive},
	})
	if err != nil {
		return nil, err
	}
	ended, err := r.contractRepo.List(ctx, &contractRepo.Filter{
		QueryFilter:      types.NewNoLimitQueryFilter(),
		ContractStatuses: []types.ContractStatus{types.ContractStatusEnded},
		EndedAtGTE:       lo.ToPtr(asOf.AddDate(0, -2, 0)),
	})
	if err != nil {
		return nil, err
	}

	invoiceFilter := types.NewNoLimitInvoiceFilter()
	invoiceFilter.UpdatedAtGTE = &since
	invoices, err := r.invoiceRepo.List(ctx, invoiceFilter)
	if err != nil {
		return nil, err
	}
	subscriptionIDs := lo.Uniq(lo.FilterMap(invoices, func(inv *invoice.Invoice, _ int) (string, bool) {
		return lo.FromPtr(inv.SubscriptionID), lo.FromPtr(inv.SubscriptionID) != ""
	}))

	var billed []*domainContract.Contract
	if len(subscriptionIDs) > 0 {
		if billed, err = r.contractRepo.List(ctx, &contractRepo.Filter{
			QueryFilter:     types.NewNoLimitQueryFilter(),
			SubscriptionIDs: subscriptionIDs,
		}); err != nil {
			return nil, err
		}
	}

	return dueIDs(append(append(active, ended...), billed...)), nil
}

// dueIDs is the sorted, unique IDs of the contracts that are not legacy.
func dueIDs(contracts []*domainContract.Contract) []string {
	var ids []string
	for _, c := range contracts {
		if !c.Legacy() {
			ids = append(ids, c.ID())
		}
	}
	ids = lo.Uniq(ids)
	sort.Strings(ids)
	return ids
}

// Recognize is, for each month of the contract's active and satisfied POBs, the recognition and offset each POB is
// missing.
// e.g. a $1,200 annual prepaid from Jan 1, as of Feb 1: Dr deferred 100 / Cr revenue 100, dated Jan 31; usage billed
// $90 for January that a credit note later cuts to $80 gives −10 for January.
func (r *contractRecognizer) Recognize(ctx context.Context, id string, asOf time.Time, opts RecognizeOptions) ([]*domainJournal.Entry, error) {
	c, err := r.contractRepo.GetByID(ctx, id)
	if err != nil || c.Legacy() {
		return nil, err
	}
	pobs, err := r.pobRepo.List(ctx, &pobRepo.Filter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		ContractIDs: []string{id},
		POBStatuses: []types.PerformanceObligationStatus{types.PerformanceObligationStatusActive, types.PerformanceObligationStatusSatisfied},
	})
	if err != nil || len(pobs) == 0 {
		return nil, err
	}

	sources, err := r.contractRepo.ListAssociations(ctx, id)
	if err != nil {
		return nil, err
	}
	sub, _ := lo.Find(sources, func(a *domainContract.Association) bool { return a.EntityType() == types.RevRecEntityTypeSubscription })
	loc, err := r.timezones.of(ctx, c.CustomerID(), sub.EntityID())
	if err != nil {
		return nil, err
	}

	today := utils.LocalDay(asOf, loc)
	openMonthStart := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	first := utils.LocalDay(lo.Earliest(lo.Map(pobs, func(p *domainPOB.PerformanceObligation, _ int) time.Time { return p.ServiceStart() })...), loc)
	ends, err := r.periodService.PeriodEnds(ctx, first, today, opts.OpenMonth)
	if err != nil || len(ends) == 0 {
		return nil, err
	}

	earned, err := r.pobService.EarnedToDate(ctx, id, lo.Map(ends, func(m time.Time, _ int) time.Time { return localMidnight(m, loc) }))
	if err != nil {
		return nil, err
	}

	sums, err := r.journalRepo.SumEntryLines(ctx, &journalRepo.EntrySumFilter{
		POBIDs: lo.Map(pobs, func(p *domainPOB.PerformanceObligation, _ int) string { return p.ID() }),
	})
	if err != nil {
		return nil, err
	}
	sums = lo.Reject(sums, func(s *journalRepo.EntryLineSum, _ int) bool {
		return isRecognitionEvent(s.EventType) && lo.Contains(opts.ExcludeStatuses, s.EntryStatus)
	})
	sumsByPOB := lo.GroupBy(sums, func(s *journalRepo.EntryLineSum) string { return s.POBID })

	precision := types.GetCurrencyPrecision(c.Currency())
	var missing []*domainJournal.Entry
	for _, p := range pobs {
		// The sums come oldest first, so each month adds the ones dated up to its last day to the running position.
		pobSums := sumsByPOB[p.ID()]
		var pos pobPosition
		next := 0

		entry := func(eventType types.JournalEventType, lastDay time.Time, status types.JournalEntryStatus, postings []domainJournal.Posting) *domainJournal.Entry {
			return domainJournal.NewBuilder(nil).
				WithEventType(eventType).
				WithSource(types.RevRecEntityTypePOB, p.ID()).
				WithBusinessDate(lastDay).
				WithCustomerID(c.CustomerID()).
				WithContractID(c.ID()).
				WithCurrency(c.Currency()).
				WithEntryStatus(status).
				WithLines(domainJournal.LinesFrom(postings)).
				Build()
		}

		for i, monthEnd := range ends {
			lastDay := monthEnd.AddDate(0, 0, -1)
			status := entryStatusForDate(lastDay, openMonthStart)
			for ; next < len(pobSums) && !pobSums[next].BusinessDate.After(lastDay); next++ {
				pos.add(pobSums[next])
			}
			toRecognize, toOffset := computeMonth(pos, earned[i][p.ID()].Round(precision))

			// e.g. arrears Feb 28: [revenue_earned Dr unbilled 250, revenue_offset Dr deferred 300 / Cr unbilled 300]
			month := []*domainJournal.Entry{
				entry(types.JournalEventRevenueEarned, lastDay, status, []domainJournal.Posting{
					{Account: types.LedgerAccountUnbilledReceivable, Amount: toRecognize.Neg(), POBID: p.ID()},
					{Account: types.LedgerAccountRevenue, Amount: toRecognize, POBID: p.ID()},
				}),
				entry(types.JournalEventRevenueOffset, lastDay, status, []domainJournal.Posting{
					{Account: types.LedgerAccountDeferredRevenue, Amount: toOffset.Neg(), POBID: p.ID()},
					{Account: types.LedgerAccountUnbilledReceivable, Amount: toOffset, POBID: p.ID()},
				}),
			}
			// Billed ahead and fully earned with nothing in unbilled: unbilled would rise and fall by the same amount, so
			// one entry instead. e.g. prepaid Jan 31: revenue_earned Dr deferred 100 / Cr revenue 100
			if toOffset.Equal(toRecognize) && pos.revenue.Equal(pos.offset) {
				month = []*domainJournal.Entry{
					entry(types.JournalEventRevenueEarned, lastDay, status, []domainJournal.Posting{
						{Account: types.LedgerAccountDeferredRevenue, Amount: toRecognize.Neg(), POBID: p.ID()},
						{Account: types.LedgerAccountRevenue, Amount: toRecognize, POBID: p.ID()},
					}),
				}
			}

			// Zero amounts leave no lines. The month's own postings count toward the next month; the prepaid single entry
			// moves the same amounts, since its offset equals its recognition.
			month = lo.Filter(month, func(e *domainJournal.Entry, _ int) bool { return len(e.Lines()) > 0 })
			missing = append(missing, month...)
			pos.revenue = pos.revenue.Add(toRecognize)
			pos.offset = pos.offset.Add(toOffset)
		}
	}
	return missing, nil
}

// pobPosition is a POB's journal sums over entries dated on or before a month's last day.
type pobPosition struct {
	billed  decimal.Decimal // deferred credits − debits on billing entries
	revenue decimal.Decimal // revenue credits − debits on revenue_earned entries
	offset  decimal.Decimal // deferred debits − credits on recognition entries (offsets and prepaid single entries)
}

// add counts one entry's net on one of the POB's accounts.
// e.g. a Jan 1 invoice crediting deferred 1,200 and a Jan 31 offset debiting it 100 → billed 1,200, offset 100.
func (p *pobPosition) add(s *journalRepo.EntryLineSum) {
	switch {
	case isRecognitionEvent(s.EventType):
		// A prepaid month's single entry debits deferred directly, so it counts as offset too.
		switch s.Account {
		case types.LedgerAccountRevenue:
			p.revenue = p.revenue.Add(s.Net)
		case types.LedgerAccountDeferredRevenue:
			p.offset = p.offset.Sub(s.Net)
		}
	case s.EventType == types.JournalEventInvoiceVoided && s.Account == types.LedgerAccountUnbilledReceivable:
		p.billed = p.billed.Add(s.Net)
		p.offset = p.offset.Add(s.Net)
	case s.Account == types.LedgerAccountDeferredRevenue:
		p.billed = p.billed.Add(s.Net)
	}
}

// computeMonth is the month's recognition δ and offset given the position and the rounded earned-to-date at its end.
// e.g. Example 1 January: earned 100, position{billed: 1,200} → δ 100, offset 100; a rerun gives 0, 0.
func computeMonth(pos pobPosition, earned decimal.Decimal) (delta, offset decimal.Decimal) {
	// Recognition posts only what the journal is missing.
	delta = earned.Sub(pos.revenue)

	// What is both billed and earned sits in deferred and unbilled at once; earlier offsets removed part of it.
	billedAndEarned := decimal.Min(pos.billed, earned)
	offset = billedAndEarned.Sub(pos.offset)

	return delta, offset
}
