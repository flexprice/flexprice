package revrec

import (
	"context"
	"sort"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/customer"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	domainPOB "github.com/flexprice/flexprice/internal/domain/pob"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	accountingperiodsvc "github.com/flexprice/flexprice/internal/ee/service/accountingperiod"
	journalsvc "github.com/flexprice/flexprice/internal/ee/service/journal"
	pobsvc "github.com/flexprice/flexprice/internal/ee/service/pob"
	ierr "github.com/flexprice/flexprice/internal/errors"
	contractRepo "github.com/flexprice/flexprice/internal/repository/contract"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	pobRepo "github.com/flexprice/flexprice/internal/repository/pob"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
)

type contractRecognizer struct {
	contractRepo  contractRepo.Repository
	pobService    pobsvc.PerformanceObligationService
	periodService accountingperiodsvc.AccountingPeriodService
	journals      journalsvc.JournalService
	timezones     timezones
}

func NewContractRecognizer(
	contractRepo contractRepo.Repository,
	pobService pobsvc.PerformanceObligationService,
	periodService accountingperiodsvc.AccountingPeriodService,
	journals journalsvc.JournalService,
	subRepo subscription.Repository,
	customerRepo customer.Repository,
) Recognizer {
	return &contractRecognizer{
		contractRepo:  contractRepo,
		pobService:    pobService,
		periodService: periodService,
		journals:      journals,
		timezones:     timezones{subRepo: subRepo, customerRepo: customerRepo},
	}
}

func (r *contractRecognizer) Kind() RecognizerKind {
	return RecognizerKindContract
}

// Units is the filter's active, ended and cancelled contracts; with Since, those active, ended in the last two months or posted to since.
func (r *contractRecognizer) Units(ctx context.Context, filter UnitFilter) ([]string, error) {
	if len(filter.SubscriptionIDs) > 0 || len(filter.InvoiceIDs) > 0 {
		return nil, nil
	}
	// A cancelled contract is visited so its old revenue entries are removed.
	recognized := []types.ContractStatus{types.ContractStatusActive, types.ContractStatusEnded, types.ContractStatusCancelled}
	list := func(f *contractRepo.Filter) ([]*domainContract.Contract, error) {
		f.QueryFilter = types.NewNoLimitQueryFilter()
		return r.contractRepo.List(ctx, f)
	}

	if filter.Since.IsZero() || len(filter.ContractIDs) > 0 || len(filter.CustomerIDs) > 0 {
		contracts, err := list(&contractRepo.Filter{ContractIDs: filter.ContractIDs, CustomerIDs: filter.CustomerIDs, ContractStatuses: recognized})
		if err != nil {
			return nil, err
		}
		return contractIDs(contracts, filter.Currency), nil
	}

	active, err := list(&contractRepo.Filter{ContractStatuses: []types.ContractStatus{types.ContractStatusActive}})
	if err != nil {
		return nil, err
	}
	ended, err := list(&contractRepo.Filter{
		ContractStatuses: []types.ContractStatus{types.ContractStatusEnded},
		EndedAtGTE:       lo.ToPtr(filter.AsOf.AddDate(0, -2, 0)),
	})
	if err != nil {
		return nil, err
	}
	postedIDs, err := r.journals.ContractIDsPostedSince(ctx, filter.Since)
	if err != nil {
		return nil, err
	}
	var posted []*domainContract.Contract
	if len(postedIDs) > 0 {
		if posted, err = list(&contractRepo.Filter{ContractIDs: postedIDs, ContractStatuses: recognized}); err != nil {
			return nil, err
		}
	}

	return contractIDs(append(append(active, ended...), posted...), filter.Currency), nil
}

func contractIDs(contracts []*domainContract.Contract, currency string) []string {
	var ids []string
	for _, c := range contracts {
		if currency == "" || c.Currency() == currency {
			ids = append(ids, c.ID())
		}
	}
	ids = lo.Uniq(ids)
	sort.Strings(ids)
	return ids
}

// e.g. a $1,200 annual prepaid from Jan 1, as of Feb 1: Dr deferred 100 / Cr revenue 100, dated Jan 31.
func (r *contractRecognizer) Recognize(ctx context.Context, id string, asOf time.Time, opts RecognizeOptions) ([]*domainJournal.Entry, error) {
	c, err := r.contractRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	// A draft contract has not started and a cancelled one earns nothing more.
	if c.ContractStatus() != types.ContractStatusActive && c.ContractStatus() != types.ContractStatusEnded {
		return nil, nil
	}
	pobs, err := r.pobService.List(ctx, &pobRepo.Filter{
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
	// An archived subscription is not found; its contract has no revenue, so its entries are removed.
	if ierr.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	sums, err := r.journals.SumEntryLines(ctx, &journalRepo.EntrySumFilter{
		POBIDs: lo.Map(pobs, func(p *domainPOB.PerformanceObligation, _ int) string { return p.ID() }),
	})
	if err != nil {
		return nil, err
	}
	sums = lo.Reject(sums, func(s *journalRepo.EntryLineSum, _ int) bool {
		return s.EventType.IsRecognitionEvent() && lo.Contains(opts.ExcludeStatuses, s.EntryStatus)
	})
	sumsByPOB := lo.GroupBy(sums, func(s *journalRepo.EntryLineSum) string { return s.POBID })

	today := utils.LocalDay(asOf, loc)
	invoiced, pobs := lo.FilterReject(pobs, func(p *domainPOB.PerformanceObligation, _ int) bool {
		return p.RecognitionMethod() == types.RecognitionMethodAsInvoiced
	})
	var missing []*domainJournal.Entry
	for _, p := range invoiced {
		missing = append(missing, recognizeAsInvoiced(c, p, sumsByPOB[p.ID()], today)...)
	}
	if len(pobs) == 0 {
		return missing, nil
	}

	openMonthStart := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	first := utils.LocalDay(lo.Earliest(lo.Map(pobs, func(p *domainPOB.PerformanceObligation, _ int) time.Time { return p.ServiceStart() })...), loc)
	ends, err := r.periodService.PeriodEnds(ctx, first, today, true)
	if err != nil || len(ends) == 0 {
		return missing, err
	}

	earned, err := r.pobService.EarnedToDate(ctx, dto.EarnedToDateRequest{
		ContractID: id,
		AsOfs:      lo.Map(ends, func(m time.Time, _ int) time.Time { return localMidnight(m, loc) }),
		Today:      today,
	})
	if err != nil {
		return nil, err
	}

	precision := types.GetCurrencyPrecision(c.Currency())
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
			status := types.JournalEntryStatusDraft
			if !lastDay.Before(openMonthStart) {
				status = types.JournalEntryStatusPreview
			}
			// The open month's preview counts billing posted today, so a void or credit note shows at once.
			billingBy := lastDay
			if status == types.JournalEntryStatusPreview {
				billingBy = today
			}
			for ; next < len(pobSums) && !pobSums[next].BusinessDate.After(billingBy); next++ {
				pos.add(pobSums[next])
			}
			toRecognize, toOffset := computeMonth(pos, earned[i][p.ID()].Round(precision))

			// e.g. arrears Feb 28: [revenue_earned Dr unbilled 250, revenue_offset Dr deferred 300 / Cr unbilled 300]
			month := []*domainJournal.Entry{
				entry(types.JournalEventRevenueEarned, lastDay, status, []domainJournal.Posting{
					{Account: types.LedgerAccountUnbilledReceivable, Amount: toRecognize.Neg(), POBID: p.ID(), ProductID: p.ProductID()},
					{Account: types.LedgerAccountRevenue, Amount: toRecognize, POBID: p.ID(), ProductID: p.ProductID()},
				}),
				entry(types.JournalEventRevenueOffset, lastDay, status, []domainJournal.Posting{
					{Account: types.LedgerAccountDeferredRevenue, Amount: toOffset.Neg(), POBID: p.ID(), ProductID: p.ProductID()},
					{Account: types.LedgerAccountUnbilledReceivable, Amount: toOffset, POBID: p.ID(), ProductID: p.ProductID()},
				}),
			}
			// Billed ahead and fully earned with nothing in unbilled: unbilled would rise and fall by the same amount, so
			// one entry instead. e.g. prepaid Jan 31: revenue_earned Dr deferred 100 / Cr revenue 100
			if toOffset.Equal(toRecognize) && pos.revenue.Equal(pos.offset) {
				month = []*domainJournal.Entry{
					entry(types.JournalEventRevenueEarned, lastDay, status, []domainJournal.Posting{
						{Account: types.LedgerAccountDeferredRevenue, Amount: toRecognize.Neg(), POBID: p.ID(), ProductID: p.ProductID()},
						{Account: types.LedgerAccountRevenue, Amount: toRecognize, POBID: p.ID(), ProductID: p.ProductID()},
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

// recognizeAsInvoiced earns whatever billing left in deferred, on the day it was billed.
// e.g. December usage of 90 invoiced on Jan 1 and voided on Feb 3: revenue 90 dated Jan 1, then -90 dated Feb 3.
func recognizeAsInvoiced(c *domainContract.Contract, p *domainPOB.PerformanceObligation, sums []*journalRepo.EntryLineSum, today time.Time) []*domainJournal.Entry {
	var days []time.Time
	deferredByDay := map[time.Time]decimal.Decimal{}
	for _, s := range sums {
		if s.Account != types.LedgerAccountDeferredRevenue || s.BusinessDate.After(today) {
			continue
		}
		days = append(days, s.BusinessDate)
		deferredByDay[s.BusinessDate] = deferredByDay[s.BusinessDate].Add(s.Net)
	}

	var entries []*domainJournal.Entry
	for _, day := range lo.Uniq(days) {
		amount := deferredByDay[day]
		if amount.IsZero() {
			continue
		}
		entries = append(entries, domainJournal.NewBuilder(nil).
			WithEventType(types.JournalEventRevenueEarned).
			WithSource(types.RevRecEntityTypePOB, p.ID()).
			WithBusinessDate(day).
			WithCustomerID(c.CustomerID()).
			WithContractID(c.ID()).
			WithCurrency(c.Currency()).
			WithEntryStatus(types.JournalEntryStatusDraft).
			WithLines(domainJournal.LinesFrom([]domainJournal.Posting{
				{Account: types.LedgerAccountDeferredRevenue, Amount: amount.Neg(), POBID: p.ID(), ProductID: p.ProductID()},
				{Account: types.LedgerAccountRevenue, Amount: amount, POBID: p.ID(), ProductID: p.ProductID()},
			})).
			Build())
	}
	return entries
}

type pobPosition struct {
	billed  decimal.Decimal // deferred credits − debits on billing entries
	revenue decimal.Decimal // revenue credits − debits on revenue_earned entries
	offset  decimal.Decimal // deferred debits − credits on recognition entries (offsets and prepaid single entries)
}

// e.g. a Jan 1 invoice crediting deferred 1,200 and a Jan 31 offset debiting it 100 → billed 1,200, offset 100.
func (p *pobPosition) add(s *journalRepo.EntryLineSum) {
	switch {
	case s.EventType.IsRecognitionEvent():
		// A prepaid month's single entry debits deferred directly, so it counts as offset too.
		switch s.Account {
		case types.LedgerAccountRevenue:
			p.revenue = p.revenue.Add(s.Net)
		case types.LedgerAccountDeferredRevenue:
			p.offset = p.offset.Sub(s.Net)
		}
	// Billing puts in unbilled what deferred no longer held, e.g. a void of revenue already earned.
	case s.Account == types.LedgerAccountUnbilledReceivable:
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
