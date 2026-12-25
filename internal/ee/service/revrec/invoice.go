package revrec

import (
	"context"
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
	journalRepo    journalRepo.Repository
	periodService  accountingperiodsvc.AccountingPeriodService
	timezones      timezones
}

// NewInvoiceRecognizer recognizes the invoices of subscriptions with no contract, per invoice.
func NewInvoiceRecognizer(
	invoiceRepo invoice.Repository,
	creditNoteRepo creditnote.Repository,
	taxAppliedRepo taxapplied.Repository,
	contractRepo contractRepo.Repository,
	journalRepo journalRepo.Repository,
	periodService accountingperiodsvc.AccountingPeriodService,
	subRepo subscription.Repository,
	customerRepo customer.Repository,
) Recognizer {
	return &invoiceRecognizer{
		invoiceRepo:    invoiceRepo,
		creditNoteRepo: creditNoteRepo,
		taxAppliedRepo: taxAppliedRepo,
		contractRepo:   contractRepo,
		journalRepo:    journalRepo,
		periodService:  periodService,
		timezones:      timezones{subRepo: subRepo, customerRepo: customerRepo},
	}
}

func (r *invoiceRecognizer) Kind() RecognizerKind {
	return RecognizerKindInvoice
}

// Units is every invoice of a subscription with no contract that the filter matches and that has revenue left to post;
// none when it names contracts. With Since and no customer or subscription, only those changed since `since` or the
// previous month's start, or whose period ended in the last two months (they may still owe their last month).
// e.g. an invoice issued Apr 15 for January earns at Apr 30, so the May 1 run still picks it up; a $0 one never does.
func (r *invoiceRecognizer) Units(ctx context.Context, filter UnitFilter) ([]string, error) {
	if len(filter.ContractIDs) > 0 {
		return nil, nil
	}
	unearnedIDs, err := r.unearnedInvoiceIDs(ctx, filter)
	if err != nil || len(unearnedIDs) == 0 {
		return nil, err
	}
	list := func(f *types.InvoiceFilter) ([]*invoice.Invoice, error) {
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
		for _, ids := range lo.Chunk(unearnedIDs, idsPerQuery) {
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
		all, err := list(types.NewNoLimitInvoiceFilter())
		if err != nil {
			return nil, err
		}
		candidates = all
	} else {
		changed := types.NewNoLimitInvoiceFilter()
		// A day before the previous month's start, so no timezone shifts an invoice out of it.
		changed.UpdatedAtGTE = lo.ToPtr(lo.Earliest(filter.Since, filter.AsOf.AddDate(0, -1, -filter.AsOf.Day())))
		changedInvoices, err := list(changed)
		if err != nil {
			return nil, err
		}
		recent := types.NewNoLimitInvoiceFilter()
		recent.PeriodEndGTE = lo.ToPtr(filter.AsOf.AddDate(0, -2, 0))
		recentInvoices, err := list(recent)
		if err != nil {
			return nil, err
		}
		candidates = lo.UniqBy(append(changedInvoices, recentInvoices...), func(inv *invoice.Invoice) string { return inv.ID })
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

// unearnedInvoiceIDs is every invoice the filter matches whose draft and finalized entries have not earned all its
// billed deferred revenue. Kept despite a zero balance: a negative line (months still earn), a void in a later month
// with nothing earned yet (earned then reversed), a preview (a run replaces it), and for a recalculation, any draft
// revenue (it rebuilds those months). e.g. billed 1,200 with 300 earned → kept; with 1,200 earned → not.
func (r *invoiceRecognizer) unearnedInvoiceIDs(ctx context.Context, filter UnitFilter) ([]string, error) {
	sums, err := r.journalRepo.SumEntryLines(ctx, &journalRepo.EntrySumFilter{
		Accounts:         []types.LedgerAccountKey{types.LedgerAccountDeferredRevenue},
		EntryStatuses:    append([]types.JournalEntryStatus{types.JournalEntryStatusPreview}, types.DraftAndFinalizedJournalStatuses...),
		SourceEntityType: types.RevRecEntityTypeInvoice,
		Currency:         filter.Currency,
		CustomerIDs:      filter.CustomerIDs,
		SubscriptionIDs:  filter.SubscriptionIDs,
	})
	if err != nil {
		return nil, err
	}

	type ledger struct {
		balance                       decimal.Decimal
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

	var ids []string
	for id, l := range ledgers {
		voidMonth := time.Date(l.voidedOn.Year(), l.voidedOn.Month(), 1, 0, 0, 0, 0, time.UTC)
		voidedLater := !l.voidedOn.IsZero() && voidMonth.After(l.billedOn)
		if !l.balance.IsZero() || l.offsetting || (voidedLater && !l.earned) || l.previewed || (filter.ReplacesDrafts && l.earned) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids, nil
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

// Recognize is, for each month from the month the invoice was billed, the change in its earned-to-date as Dr deferred /
// Cr revenue on the month's last day. Nothing earns before it is billed, so arrears catch up in that month.
// e.g. a $1,200 annual invoice billed Jan 1: 101.92 on Jan 31; a Mar 1 arrears invoice for Jan–Feb: all of it on Mar 31.
func (r *invoiceRecognizer) Recognize(ctx context.Context, id string, asOf time.Time, opts RecognizeOptions) ([]*domainJournal.Entry, error) {
	inv, err := r.invoiceRepo.Get(ctx, id)
	if err != nil || inv.FinalizedAt == nil {
		return nil, err
	}
	invoiceEntries, err := r.journalRepo.List(ctx, &journalRepo.Filter{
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
	ends, err := r.periodService.PeriodEnds(ctx, utils.LocalDay(inv.BillingDate(), loc), today, opts.OpenMonth)
	if err != nil || len(ends) == 0 {
		return nil, err
	}

	cnEntries, err := r.creditNoteDeferredEntries(ctx, inv.ID, asOf)
	if err != nil {
		return nil, err
	}

	// An invoice whose finalize entry names its invoice lines earns each subscription line on its own; one finalized
	// before journal lines carried them stays one group with no invoice line, as it was posted.
	lineIDs := []string{""}
	lineProducts := map[string]string{}
	perLine := false
	for _, e := range billed {
		for _, l := range e.Lines() {
			perLine = perLine || l.InvoiceLineItemID() != ""
		}
	}
	if perLine {
		lineIDs = nil
		for _, li := range inv.LineItems {
			if lo.FromPtr(li.SubscriptionLineItemID) == "" {
				continue
			}
			lineIDs = append(lineIDs, li.ID)
			lineProducts[li.ID] = lo.FromPtr(li.ProductID)
		}
	}

	precision := types.GetCurrencyPrecision(inv.Currency)
	var missing []*domainJournal.Entry
	for _, monthEnd := range ends {
		lastDay := monthEnd.AddDate(0, 0, -1)
		status := entryStatusForDate(lastDay, openMonthStart)
		// The open month's preview counts billing posted today, so a void or credit note shows at once.
		billingBy := lastDay
		if status == types.JournalEntryStatusPreview {
			billingBy = today
		}
		voided := inv.InvoiceStatus == types.InvoiceStatusVoided && inv.VoidedAt != nil && inv.VoidedAt.Before(localMidnight(billingBy.AddDate(0, 0, 1), loc))
		var postings []domainJournal.Posting
		for _, lineID := range lineIDs {
			prior := recognizedBy(entries, lastDay, lineID)
			earned := decimal.Zero
			if !voided {
				cnDeferred := creditNoteDeferredDebit(cnEntries, billingBy, lineID)
				earned = invoiceEarned(inv, nets, localMidnight(monthEnd, loc), loc, opts.Amortization, cnDeferred, prior, lineID)
				// A fully earned line takes its exact amount: an edited line can hold part of a cent, and rounding
				// each line would leave the difference in deferred revenue for good.
				fullyEarned := lineID != "" && earned.Equal(nets[lineID].Sub(cnDeferred))
				if !fullyEarned {
					earned = earned.Round(precision)
				}
			}
			delta := earned.Sub(prior)
			postings = append(postings,
				domainJournal.Posting{Account: types.LedgerAccountDeferredRevenue, Amount: delta.Neg(), ProductID: lineProducts[lineID], InvoiceLineItemID: lineID},
				domainJournal.Posting{Account: types.LedgerAccountRevenue, Amount: delta, ProductID: lineProducts[lineID], InvoiceLineItemID: lineID},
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
	entries, err := r.journalRepo.List(ctx, &journalRepo.Filter{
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

// creditNoteDeferredDebit is what the credit note entries dated on or before lastDay took out of the deferred revenue of
// one invoice line; the empty lineID is the lines posted with no invoice line.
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

// invoiceEarned is what the invoice's subscription lines, or the one named by lineID, earned before asOf's local day,
// each line's net ratably over its service period; a top-up earns nothing here. The caller zeroes it from a void on.
// e.g. a $300 line over [Jan 1, Apr 1) before Feb 1 → 103.33.
func invoiceEarned(inv *invoice.Invoice, nets map[string]decimal.Decimal, asOf time.Time, loc *time.Location, amortization types.AmortizationMethod, cnDeferredDebit, priorRecognized decimal.Decimal, lineID string) decimal.Decimal {
	if inv.Metadata["wallet_transaction_id"] != "" {
		return decimal.Zero
	}

	earned := decimal.Zero
	totalNet := decimal.Zero
	for _, li := range inv.LineItems {
		if lo.FromPtr(li.SubscriptionLineItemID) == "" || (lineID != "" && li.ID != lineID) {
			continue
		}
		start := lo.FromPtrOr(li.PeriodStart, *inv.FinalizedAt)
		end := lo.FromPtrOr(li.PeriodEnd, start)
		lineNet := nets[li.ID]
		totalNet = totalNet.Add(lineNet)
		earned = earned.Add(domainRevrec.Earned(lineNet, start, end, types.RecognitionMethodStraightLine, amortization, asOf, loc))
	}

	if cnDeferredDebit.IsPositive() && totalNet.IsPositive() {
		reduced := decimal.Max(totalNet.Sub(cnDeferredDebit), decimal.Zero)
		scaled := earned.Mul(reduced).Div(totalNet)
		return decimal.Max(priorRecognized, scaled)
	}
	return earned
}

// recognizedBy is the revenue credited to one invoice line by the entries dated on or before lastDay; the empty lineID
// is the lines posted with no invoice line.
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
