package revrec

import (
	"context"
	"slices"
	"sort"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/domain/creditnote"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	domainRevrec "github.com/flexprice/flexprice/internal/domain/revrec"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/taxapplied"
	accountingperiodsvc "github.com/flexprice/flexprice/internal/ee/service/accountingperiod"
	journalsvc "github.com/flexprice/flexprice/internal/ee/service/journal"
	contractRepo "github.com/flexprice/flexprice/internal/repository/contract"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
)

// idsPerQuery bounds the IDs one query binds, well under Postgres's 65,535 parameters.
const idsPerQuery = 5000

type invoiceRecognizer struct {
	invoiceRepo    invoice.Repository
	creditNoteRepo creditnote.Repository
	taxAppliedRepo taxapplied.Repository
	contractRepo   contractRepo.Repository
	journals       journalsvc.JournalService
	periodService  accountingperiodsvc.AccountingPeriodService
	timezones      timezones
}

func NewInvoiceRecognizer(
	invoiceRepo invoice.Repository,
	creditNoteRepo creditnote.Repository,
	taxAppliedRepo taxapplied.Repository,
	contractRepo contractRepo.Repository,
	journals journalsvc.JournalService,
	periodService accountingperiodsvc.AccountingPeriodService,
	subRepo subscription.Repository,
	customerRepo customer.Repository,
) Recognizer {
	return &invoiceRecognizer{
		invoiceRepo:    invoiceRepo,
		creditNoteRepo: creditNoteRepo,
		taxAppliedRepo: taxAppliedRepo,
		contractRepo:   contractRepo,
		journals:       journals,
		periodService:  periodService,
		timezones:      timezones{subRepo: subRepo, customerRepo: customerRepo},
	}
}

func (r *invoiceRecognizer) Kind() RecognizerKind {
	return RecognizerKindInvoice
}

// Units is every matching invoice outside a contract with revenue left to post; with Since, only those changed or ended lately.
// e.g. an invoice issued Apr 15 for January earns at Apr 30, so the May 1 run still picks it up; a $0 one never does.
func (r *invoiceRecognizer) Units(ctx context.Context, filter UnitFilter) ([]string, error) {
	if len(filter.ContractIDs) > 0 {
		return nil, nil
	}
	if len(filter.InvoiceIDs) > 0 {
		return filter.InvoiceIDs, nil
	}
	unearnedIDs, earningIDs, err := r.unearnedInvoiceIDs(ctx, filter)
	if err != nil || len(unearnedIDs) == 0 {
		return nil, err
	}
	list := func(f *types.InvoiceFilter, invoiceIDs []string) ([]*invoice.Invoice, error) {
		f.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusFinalized, types.InvoiceStatusVoided}
		f.Currency = filter.Currency
		f.SkipLineItems = true
		if len(filter.CustomerIDs) == 1 {
			f.CustomerID = filter.CustomerIDs[0]
		}
		if len(filter.SubscriptionIDs) == 1 {
			f.SubscriptionID = filter.SubscriptionIDs[0]
		}
		var invoices []*invoice.Invoice
		for _, ids := range lo.Chunk(invoiceIDs, idsPerQuery) {
			f.InvoiceIDs = ids
			page, err := r.invoiceRepo.List(ctx, f)
			if err != nil {
				return nil, err
			}
			invoices = append(invoices, page...)
		}
		return invoices, nil
	}

	var candidates []*invoice.Invoice
	if filter.Since.IsZero() || len(filter.CustomerIDs) > 0 || len(filter.SubscriptionIDs) > 0 {
		all, err := list(types.NewNoLimitInvoiceFilter(), unearnedIDs)
		if err != nil {
			return nil, err
		}
		candidates = all
	} else {
		changed := types.NewNoLimitInvoiceFilter()
		// A day before the previous month's start, so no timezone shifts an invoice out of it.
		changed.UpdatedAtGTE = lo.ToPtr(lo.Earliest(filter.Since, filter.AsOf.AddDate(0, -1, -filter.AsOf.Day())))
		changedInvoices, err := list(changed, unearnedIDs)
		if err != nil {
			return nil, err
		}
		recent := types.NewNoLimitInvoiceFilter()
		recent.PeriodEndGTE = lo.ToPtr(filter.AsOf.AddDate(0, -2, 0))
		recentInvoices, err := list(recent, unearnedIDs)
		if err != nil {
			return nil, err
		}
		// A yearly line on a monthly invoice earns long after the invoice's own period.
		earningInvoices, err := list(types.NewNoLimitInvoiceFilter(), earningIDs)
		if err != nil {
			return nil, err
		}
		candidates = lo.UniqBy(slices.Concat(changedInvoices, recentInvoices, earningInvoices), func(inv *invoice.Invoice) string { return inv.ID })
	}

	var matched []*invoice.Invoice
	for _, inv := range candidates {
		if filter.Currency != "" && inv.Currency != filter.Currency {
			continue
		}
		if len(filter.CustomerIDs) > 0 && !lo.Contains(filter.CustomerIDs, inv.CustomerID) {
			continue
		}
		// A wallet top-up earns nothing here.
		if inv.Metadata["wallet_transaction_id"] != "" {
			continue
		}
		subID := lo.FromPtr(inv.SubscriptionID)
		if subID == "" || (len(filter.SubscriptionIDs) > 0 && !lo.Contains(filter.SubscriptionIDs, subID)) {
			continue
		}
		matched = append(matched, inv)
	}

	subIDs := lo.Uniq(lo.Map(matched, func(inv *invoice.Invoice, _ int) string { return lo.FromPtr(inv.SubscriptionID) }))
	standalone, err := r.standaloneSubscriptions(ctx, subIDs)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, inv := range matched {
		if standalone[lo.FromPtr(inv.SubscriptionID)] {
			ids = append(ids, inv.ID)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// unearnedInvoiceIDs is every invoice with revenue left to post, and those of them with deferred left outside a contract.
// e.g. billed 1,200 with 300 earned → kept; with 1,200 earned → not.
func (r *invoiceRecognizer) unearnedInvoiceIDs(ctx context.Context, filter UnitFilter) (unearned, earning []string, err error) {
	sums, err := r.journals.SumEntryLines(ctx, &journalRepo.EntrySumFilter{
		Accounts:         []types.LedgerAccountKey{types.LedgerAccountDeferredRevenue},
		EntryStatuses:    []types.JournalEntryStatus{types.JournalEntryStatusPreview, types.JournalEntryStatusDraft},
		SourceEntityType: types.RevRecEntityTypeInvoice,
		Currency:         filter.Currency,
		CustomerIDs:      filter.CustomerIDs,
		SubscriptionIDs:  filter.SubscriptionIDs,
	})
	if err != nil {
		return nil, nil, err
	}

	type ledger struct {
		balance, outsideContract      decimal.Decimal
		billedOn, voidedOn            time.Time
		offsetting, earned, previewed bool
	}
	ledgers := map[string]*ledger{}
	for _, sum := range sums {
		l, ok := ledgers[sum.SourceEntityID]
		if !ok {
			l = &ledger{}
			ledgers[sum.SourceEntityID] = l
		}
		if sum.EntryStatus == types.JournalEntryStatusPreview {
			l.previewed = true
			continue
		}
		l.balance = l.balance.Add(sum.Net)
		if sum.POBID == "" {
			l.outsideContract = l.outsideContract.Add(sum.Net)
		}
		switch sum.EventType {
		case types.JournalEventInvoiceFinalized:
			// A negative line bills a debit to deferred: its months earn against the others', so the balance can pass
			// through zero before the last month.
			l.billedOn, l.offsetting = sum.BusinessDate, l.offsetting || sum.Debit.IsPositive()
		case types.JournalEventInvoiceVoided:
			l.voidedOn = sum.BusinessDate
		case types.JournalEventRevenueEarned:
			l.earned = true
		}
	}

	for id, l := range ledgers {
		voidMonth := time.Date(l.voidedOn.Year(), l.voidedOn.Month(), 1, 0, 0, 0, 0, time.UTC)
		voidedLater := !l.voidedOn.IsZero() && voidMonth.After(l.billedOn)
		if !l.balance.IsZero() || l.offsetting || (voidedLater && !l.earned) || l.previewed || (filter.ReplacesDrafts && l.earned) {
			unearned = append(unearned, id)
		}
		if l.outsideContract.IsPositive() {
			earning = append(earning, id)
		}
	}
	sort.Strings(unearned)
	return unearned, earning, nil
}

// standaloneSubscriptions is which of the subscriptions have no contract. An archived subscription is not, since its
// invoices never post billing either.
func (r *invoiceRecognizer) standaloneSubscriptions(ctx context.Context, subIDs []string) (map[string]bool, error) {
	covered := map[string]bool{}
	for _, ids := range lo.Chunk(subIDs, idsPerQuery) {
		contracts, err := r.contractRepo.List(ctx, &contractRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter(), SubscriptionIDs: ids})
		if err != nil {
			return nil, err
		}
		for _, c := range contracts {
			sources, err := r.contractRepo.ListAssociations(ctx, c.ID())
			if err != nil {
				return nil, err
			}
			for _, source := range sources {
				if source.EntityType() == types.RevRecEntityTypeSubscription {
					covered[source.EntityID()] = true
				}
			}
		}
	}

	uncovered := lo.Reject(subIDs, func(id string, _ int) bool { return covered[id] })
	standalone := map[string]bool{}
	for _, ids := range lo.Chunk(uncovered, idsPerQuery) {
		filter := types.NewNoLimitSubscriptionFilter()
		filter.SubscriptionIDs = ids
		// List keeps only active subscriptions by default; a cancelled one's invoices still earn.
		filter.SubscriptionStatus = types.AllSubscriptionStatuses()
		subs, err := r.timezones.subRepo.List(ctx, filter)
		if err != nil {
			return nil, err
		}
		for _, sub := range subs {
			standalone[sub.ID] = true
		}
	}
	return standalone, nil
}

// Recognize is each month's change in earned-to-date from the month the invoice was billed; arrears catch up in that month.
// e.g. a $1,200 annual invoice billed Jan 1: 101.92 on Jan 31; a Mar 1 arrears invoice for Jan–Feb: all of it on Mar 31.
func (r *invoiceRecognizer) Recognize(ctx context.Context, id string, asOf time.Time, opts RecognizeOptions) ([]*domainJournal.Entry, error) {
	inv, err := r.invoiceRepo.Get(ctx, id)
	if err != nil || inv.FinalizedAt == nil {
		return nil, err
	}
	invoiceEntries, err := r.journals.List(ctx, &journalRepo.Filter{
		QueryFilter:      types.NewNoLimitQueryFilter(),
		EventTypes:       []types.JournalEventType{types.JournalEventInvoiceFinalized, types.JournalEventInvoiceVoided, types.JournalEventRevenueEarned},
		SourceEntityType: types.RevRecEntityTypeInvoice,
		SourceEntityIDs:  []string{inv.ID},
	})
	if err != nil {
		return nil, err
	}
	entries, billed := lo.FilterReject(invoiceEntries, func(e *domainJournal.Entry, _ int) bool {
		return e.EventType() == types.JournalEventRevenueEarned
	})
	entries = lo.Reject(entries, func(e *domainJournal.Entry, _ int) bool {
		return lo.Contains(opts.ExcludeStatuses, e.EntryStatus())
	})
	// Revenue comes out of the deferred balance billing posted, so it waits for the invoice's billing entries.
	wantBilled := 1
	if inv.InvoiceStatus == types.InvoiceStatusVoided && inv.VoidedAt != nil {
		wantBilled = 2
	}
	taxFilter := types.NewNoLimitTaxAppliedFilter()
	taxFilter.EntityType = types.TaxRateEntityTypeInvoice
	taxFilter.EntityIDs = []string{inv.ID}
	taxes, err := r.taxAppliedRepo.List(ctx, taxFilter)
	if err != nil {
		return nil, err
	}
	nets := inv.LineNets(taxes)
	if len(billed) < wantBilled {
		// Every amount zero: billing posts no entry and there is nothing to earn.
		if inv.Total.IsZero() && inv.TotalPrepaidCreditsApplied.IsZero() && inv.TotalTax.IsZero() &&
			lo.EveryBy(lo.Values(nets), func(n decimal.Decimal) bool { return n.IsZero() }) {
			return nil, nil
		}
		return nil, errBillingPending
	}
	loc, err := r.timezones.of(ctx, inv.CustomerID, lo.FromPtr(inv.SubscriptionID))
	if err != nil {
		return nil, err
	}

	today := utils.LocalDay(asOf, loc)
	openMonthStart := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	ends, err := r.periodService.PeriodEnds(ctx, utils.LocalDay(inv.BillingDate(), loc), today, true)
	if err != nil || len(ends) == 0 {
		return nil, err
	}

	cnEntries, err := r.creditNoteDeferredEntries(ctx, inv.ID, asOf)
	if err != nil {
		return nil, err
	}

	// Each subscription line earns on its own; a one-off line was revenue when billed, and a top-up earns nothing here.
	var lines []*invoice.InvoiceLineItem
	if inv.Metadata["wallet_transaction_id"] == "" {
		lines = lo.Filter(inv.LineItems, func(li *invoice.InvoiceLineItem, _ int) bool {
			// A credit line is revenue taken back when billed.
			return lo.FromPtr(li.SubscriptionLineItemID) != "" && !nets[li.ID].IsNegative()
		})
	}

	precision := types.GetCurrencyPrecision(inv.Currency)
	var missing []*domainJournal.Entry
	for _, monthEnd := range ends {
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
		voided := inv.InvoiceStatus == types.InvoiceStatusVoided && inv.VoidedAt != nil && inv.VoidedAt.Before(localMidnight(billingBy.AddDate(0, 0, 1), loc))
		var postings []domainJournal.Posting
		for _, li := range lines {
			// A void takes back the revenue its line had earned, so it counts toward what is recognized.
			prior := recognizedBy(entries, lastDay, li.ID).Add(recognizedBy(billed, billingBy, li.ID))
			earned := decimal.Zero
			if !voided {
				cnDeferred := creditNoteDeferredDebit(cnEntries, billingBy, li.ID)
				earned = lineEarned(li, nets[li.ID], *inv.FinalizedAt, localMidnight(monthEnd, loc), loc, opts.Amortization, cnDeferred)
				// A fully earned line takes its exact amount: an edited line can hold part of a cent, and rounding
				// each line would leave the difference in deferred revenue for good.
				fullyEarned := earned.Equal(nets[li.ID].Sub(cnDeferred))
				if !fullyEarned {
					earned = earned.Round(precision)
				}
			}
			delta := earned.Sub(prior)
			productID := lo.FromPtr(li.ProductID)
			postings = append(postings,
				domainJournal.Posting{Account: types.LedgerAccountDeferredRevenue, Amount: delta.Neg(), ProductID: productID, InvoiceLineItemID: li.ID},
				domainJournal.Posting{Account: types.LedgerAccountRevenue, Amount: delta, ProductID: productID, InvoiceLineItemID: li.ID},
			)
		}

		e := domainJournal.NewBuilder(nil).
			WithEventType(types.JournalEventRevenueEarned).
			WithSource(types.RevRecEntityTypeInvoice, inv.ID).
			WithBusinessDate(lastDay).
			WithCustomerID(inv.CustomerID).
			WithCurrency(inv.Currency).
			WithEntryStatus(status).
			WithLines(domainJournal.LinesFrom(postings)).
			Build()
		if len(e.Lines()) == 0 {
			continue
		}
		entries = append(entries, e)
		missing = append(missing, e)
	}
	return missing, nil
}

// creditNoteDeferredEntries is the invoice's credit note entries; billing must have posted each finalization and void
// before asOf, while later ones cannot affect the months it computes.
func (r *invoiceRecognizer) creditNoteDeferredEntries(ctx context.Context, invoiceID string, asOf time.Time) ([]*domainJournal.Entry, error) {
	if r.creditNoteRepo == nil {
		return nil, nil
	}
	cnFilter := types.NewNoLimitCreditNoteFilter()
	cnFilter.InvoiceID = invoiceID
	cns, err := r.creditNoteRepo.List(ctx, cnFilter)
	if err != nil || len(cns) == 0 {
		return nil, err
	}
	cnIDs := lo.Map(cns, func(cn *creditnote.CreditNote, _ int) string { return cn.ID })
	entries, err := r.journals.List(ctx, &journalRepo.Filter{
		QueryFilter:      types.NewNoLimitQueryFilter(),
		EventTypes:       []types.JournalEventType{types.JournalEventCreditNoteFinalized, types.JournalEventCreditNoteVoided},
		SourceEntityType: types.RevRecEntityTypeCreditNote,
		SourceEntityIDs:  cnIDs,
	})
	if err != nil {
		return nil, err
	}

	// Each finalized credit note needs its entry, and a voided one its void too, before revenue can account for it.
	posted := lo.CountValues(lo.Map(entries, func(e *domainJournal.Entry, _ int) string { return e.SourceEntityID() }))
	for _, cn := range cns {
		want := 0
		if cn.FinalizedAt != nil && cn.FinalizedAt.Before(asOf) {
			want = 1
		}
		// A draft voided before it was finalized posts nothing.
		if want == 1 && cn.CreditNoteStatus == types.CreditNoteStatusVoided && cn.VoidedAt != nil && cn.VoidedAt.Before(asOf) {
			want = 2
		}
		if posted[cn.ID] < want {
			return nil, errBillingPending
		}
	}
	return entries, nil
}

func creditNoteDeferredDebit(entries []*domainJournal.Entry, lastDay time.Time, lineID string) decimal.Decimal {
	total := decimal.Zero
	for _, e := range entries {
		if e.BusinessDate().After(lastDay) {
			continue
		}
		for _, l := range e.Lines() {
			if l.Account() == types.LedgerAccountDeferredRevenue && l.InvoiceLineItemID() == lineID {
				total = total.Sub(l.Net())
			}
		}
	}
	return total
}

// lineEarned is what one subscription line earned before asOf's local day, less what credit notes took from it.
// e.g. a $300 line over [Jan 1, Apr 1) before Feb 1 → 103.33.
func lineEarned(li *invoice.InvoiceLineItem, net decimal.Decimal, finalizedAt, asOf time.Time, loc *time.Location, amortization types.AmortizationMethod, cnDeferredDebit decimal.Decimal) decimal.Decimal {
	start := lo.FromPtrOr(li.PeriodStart, finalizedAt)
	end := lo.FromPtrOr(li.PeriodEnd, start)
	earned := domainRevrec.Earned(net, start, end, types.RecognitionMethodStraightLine, amortization, asOf, loc)

	if cnDeferredDebit.IsPositive() && net.IsPositive() {
		reduced := decimal.Max(net.Sub(cnDeferredDebit), decimal.Zero)
		return earned.Mul(reduced).Div(net)
	}
	return earned
}

func recognizedBy(entries []*domainJournal.Entry, lastDay time.Time, lineID string) decimal.Decimal {
	recognized := decimal.Zero
	for _, e := range entries {
		if e.BusinessDate().After(lastDay) {
			continue
		}
		for _, l := range e.Lines() {
			if l.Account() == types.LedgerAccountRevenue && l.InvoiceLineItemID() == lineID {
				recognized = recognized.Add(l.Net())
			}
		}
	}
	return recognized
}
