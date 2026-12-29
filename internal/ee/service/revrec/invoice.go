package revrec

import (
	"context"
	"slices"
	"sort"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	domainAccounting "github.com/flexprice/flexprice/internal/domain/accounting"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	domainRevrec "github.com/flexprice/flexprice/internal/domain/revrec"
	accountingperiodsvc "github.com/flexprice/flexprice/internal/ee/service/accountingperiod"
	billingsvc "github.com/flexprice/flexprice/internal/ee/service/billing"
	journalsvc "github.com/flexprice/flexprice/internal/ee/service/journal"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
)

// idsPerQuery bounds the IDs one query binds, well under Postgres's 65,535 parameters.
const idsPerQuery = 5000

type invoiceRecognizer struct {
	billing       billingsvc.BillingAccountingService
	journals      journalsvc.JournalService
	periodService accountingperiodsvc.AccountingPeriodService
}

func NewInvoiceRecognizer(
	billing billingsvc.BillingAccountingService,
	journals journalsvc.JournalService,
	periodService accountingperiodsvc.AccountingPeriodService,
) Recognizer {
	return &invoiceRecognizer{
		billing:       billing,
		journals:      journals,
		periodService: periodService,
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

	var filters []*types.InvoiceFilter
	add := func(candidate *types.InvoiceFilter, invoiceIDs []string) {
		for _, ids := range lo.Chunk(invoiceIDs, idsPerQuery) {
			f := *candidate
			f.InvoiceIDs = ids
			f.Currency = filter.Currency
			if len(filter.CustomerIDs) == 1 {
				f.CustomerID = filter.CustomerIDs[0]
			}
			if len(filter.SubscriptionIDs) == 1 {
				f.SubscriptionID = filter.SubscriptionIDs[0]
			}
			filters = append(filters, &f)
		}
	}
	if filter.Since.IsZero() || len(filter.CustomerIDs) > 0 || len(filter.SubscriptionIDs) > 0 {
		add(types.NewNoLimitInvoiceFilter(), unearnedIDs)
	} else {
		changed := types.NewNoLimitInvoiceFilter()
		// A day before the previous month's start, so no timezone shifts an invoice out of it.
		changed.UpdatedAtGTE = lo.ToPtr(lo.Earliest(filter.Since, filter.AsOf.AddDate(0, -1, -filter.AsOf.Day())))
		add(changed, unearnedIDs)
		recent := types.NewNoLimitInvoiceFilter()
		recent.PeriodEndGTE = lo.ToPtr(filter.AsOf.AddDate(0, -2, 0))
		add(recent, unearnedIDs)
		// A yearly line on a monthly invoice earns long after the invoice's own period.
		add(types.NewNoLimitInvoiceFilter(), earningIDs)
	}
	invoices, err := r.billing.StandaloneInvoices(ctx, filters...)
	if err != nil {
		return nil, err
	}

	var ids []string
	for _, inv := range invoices {
		if filter.Currency != "" && inv.Currency != filter.Currency {
			continue
		}
		if len(filter.CustomerIDs) > 0 && !lo.Contains(filter.CustomerIDs, inv.CustomerID) {
			continue
		}
		if len(filter.SubscriptionIDs) > 0 && !lo.Contains(filter.SubscriptionIDs, lo.FromPtr(inv.SubscriptionID)) {
			continue
		}
		ids = append(ids, inv.ID)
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
		if !l.outsideContract.IsZero() {
			earning = append(earning, id)
		}
	}
	sort.Strings(unearned)
	return unearned, earning, nil
}

// Recognize is each month's change in earned-to-date from the month the invoice was billed; arrears catch up in that month.
// e.g. a $1,200 annual invoice billed Jan 1: 101.92 on Jan 31; a Mar 1 arrears invoice for Jan–Feb: all of it on Mar 31.
func (r *invoiceRecognizer) Recognize(ctx context.Context, id string, asOf time.Time, opts RecognizeOptions) ([]*domainJournal.Entry, error) {
	invoices, creditNotes, err := r.billing.RevenueDocuments(ctx, domainJournal.Scope{InvoiceID: id})
	if err != nil || len(invoices) == 0 {
		return nil, err
	}
	inv := invoices[0]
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
	if !inv.VoidedOn.IsZero() {
		wantBilled = 2
	}
	if len(billed) < wantBilled {
		// Every amount zero: billing posts no entry and there is nothing to earn.
		lines := slices.Concat(inv.EarnedOverTimeLines, inv.EarnedWhenBilledLines, inv.WalletTopUpLines)
		if inv.Total.IsZero() && inv.WalletCreditsUsed.IsZero() && inv.Tax.IsZero() &&
			lo.EveryBy(lines, func(l domainAccounting.Line) bool { return l.Amount.IsZero() }) {
			return nil, nil
		}
		return nil, errBillingPending
	}
	loc := inv.Timezone
	today := utils.LocalDay(asOf, loc)
	openMonthStart := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	ends, err := r.periodService.PeriodEnds(ctx, inv.FinalizedOn, today, true)
	if err != nil || len(ends) == 0 {
		return nil, err
	}
	if err := r.creditNotesPosted(ctx, creditNotes, today); err != nil {
		return nil, err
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
		voided := !inv.VoidedOn.IsZero() && !inv.VoidedOn.After(billingBy)
		var lines []domainAccounting.Line
		// Each subscription line earns on its own; a one-off line was revenue when billed, and a top-up earns nothing here.
		for _, line := range inv.EarnedOverTimeLines {
			lineID := line.InvoiceLineItemID
			// A void takes back the revenue its line had earned, so it counts toward what is recognized.
			prior := recognizedBy(entries, lastDay, lineID).Add(recognizedBy(billed, billingBy, lineID))
			earned := decimal.Zero
			if !voided {
				credited := creditedBy(creditNotes, billingBy, lineID)
				earned = lineEarned(line, localMidnight(monthEnd, loc), loc, opts.Amortization, credited)
				// A fully earned line takes its exact amount: an edited line can hold part of a cent, and rounding
				// each line would leave the difference in deferred revenue for good.
				fullyEarned := earned.Equal(line.Amount.Sub(credited))
				if !fullyEarned {
					earned = earned.Round(precision)
				}
			}
			lines = append(lines, domainAccounting.Line{InvoiceLineItemID: lineID, ProductID: line.ProductID, Amount: earned.Sub(prior)})
		}

		month := inv.Earned(lastDay, status, lines)
		entries = append(entries, month...)
		missing = append(missing, month...)
	}
	return missing, nil
}

// creditNotesPosted reports errBillingPending until billing has posted each credit note's finalization, and its void,
// dated up to today; later ones cannot affect the months computed.
func (r *invoiceRecognizer) creditNotesPosted(ctx context.Context, creditNotes []domainAccounting.CreditNote, today time.Time) error {
	if len(creditNotes) == 0 {
		return nil
	}
	entries, err := r.journals.List(ctx, &journalRepo.Filter{
		QueryFilter:      types.NewNoLimitQueryFilter(),
		EventTypes:       []types.JournalEventType{types.JournalEventCreditNoteFinalized, types.JournalEventCreditNoteVoided},
		SourceEntityType: types.RevRecEntityTypeCreditNote,
		SourceEntityIDs:  lo.Map(creditNotes, func(cn domainAccounting.CreditNote, _ int) string { return cn.ID }),
	})
	if err != nil {
		return err
	}

	posted := lo.CountValues(lo.Map(entries, func(e *domainJournal.Entry, _ int) string { return e.SourceEntityID() }))
	for _, cn := range creditNotes {
		want := 0
		if !cn.FinalizedOn.After(today) {
			want = 1
		}
		if want == 1 && !cn.VoidedOn.IsZero() && !cn.VoidedOn.After(today) {
			want = 2
		}
		if posted[cn.ID] < want {
			return errBillingPending
		}
	}
	return nil
}

// creditedBy is what credit notes took from the line's deferred revenue by a day; a voided credit note gives it back.
func creditedBy(creditNotes []domainAccounting.CreditNote, day time.Time, lineID string) decimal.Decimal {
	total := decimal.Zero
	for _, cn := range creditNotes {
		for _, line := range cn.EarnedOverTimeLines {
			if line.InvoiceLineItemID != lineID {
				continue
			}
			if !cn.FinalizedOn.After(day) {
				total = total.Add(line.Amount)
			}
			if !cn.VoidedOn.IsZero() && !cn.VoidedOn.After(day) {
				total = total.Sub(line.Amount)
			}
		}
	}
	return total
}

// lineEarned is what one subscription line earned before asOf's local day, less what credit notes took from it.
// e.g. a $300 line over [Jan 1, Apr 1) before Feb 1 → 103.33.
func lineEarned(line domainAccounting.Line, asOf time.Time, loc *time.Location, amortization types.AmortizationMethod, credited decimal.Decimal) decimal.Decimal {
	earned := domainRevrec.Earned(line.Amount, line.PeriodStart, line.PeriodEnd, types.RecognitionMethodStraightLine, amortization, asOf, loc)

	if credited.IsPositive() && line.Amount.IsPositive() {
		reduced := decimal.Max(line.Amount.Sub(credited), decimal.Zero)
		return earned.Mul(reduced).Div(line.Amount)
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
