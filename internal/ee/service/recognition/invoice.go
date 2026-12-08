package recognition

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
	domainRecognition "github.com/flexprice/flexprice/internal/domain/recognition"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/taxapplied"
	accountingperiodsvc "github.com/flexprice/flexprice/internal/ee/service/accountingperiod"
	ierr "github.com/flexprice/flexprice/internal/errors"
	contractRepo "github.com/flexprice/flexprice/internal/repository/contract"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
)

type invoiceRecognizer struct {
	invoiceRepo    invoice.Repository
	creditNoteRepo creditnote.Repository
	taxAppliedRepo taxapplied.Repository
	contractRepo   contractRepo.Repository
	journalRepo    journalRepo.Repository
	periodService  accountingperiodsvc.AccountingPeriodService
	settingsRepo   settings.Repository
	timezones      timezones
}

func NewInvoiceRecognizer(
	invoiceRepo invoice.Repository,
	creditNoteRepo creditnote.Repository,
	taxAppliedRepo taxapplied.Repository,
	contractRepo contractRepo.Repository,
	journalRepo journalRepo.Repository,
	periodService accountingperiodsvc.AccountingPeriodService,
	subRepo subscription.Repository,
	customerRepo customer.Repository,
	settingsRepo settings.Repository,
) InvoiceRecognizer {
	return &invoiceRecognizer{
		invoiceRepo:    invoiceRepo,
		creditNoteRepo: creditNoteRepo,
		taxAppliedRepo: taxAppliedRepo,
		contractRepo:   contractRepo,
		journalRepo:    journalRepo,
		periodService:  periodService,
		settingsRepo:   settingsRepo,
		timezones:      timezones{subRepo: subRepo, customerRepo: customerRepo},
	}
}

func (r *invoiceRecognizer) Kind() RecognizerKind {
	return RecognizerKindInvoice
}

func (r *invoiceRecognizer) LockKey(id string) string {
	return domainRecognition.InvoiceLockKey(id)
}

func (r *invoiceRecognizer) ReplaceFilter(id string, statuses []types.JournalEntryStatus) *journalRepo.Filter {
	return &journalRepo.Filter{
		SourceEntityType: types.RevRecEntityTypeInvoice,
		SourceEntityIDs:  []string{id},
		EventTypes:       []types.JournalEventType{types.JournalEventRevenueEarned},
		EntryStatuses:    statuses,
	}
}

func (r *invoiceRecognizer) Prepare(_ context.Context, _ string) error {
	return nil
}

func (r *invoiceRecognizer) Match(ctx context.Context, filter ForecastFilter) ([]string, error) {
	if len(filter.ContractIDs) > 0 {
		return nil, nil
	}
	f := types.NewNoLimitInvoiceFilter()
	f.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusFinalized, types.InvoiceStatusVoided}
	f.Currency = filter.Currency
	if len(filter.CustomerIDs) == 1 {
		f.CustomerID = filter.CustomerIDs[0]
	}
	if len(filter.SubscriptionIDs) == 1 {
		f.SubscriptionID = filter.SubscriptionIDs[0]
	}
	candidates, err := r.invoiceRepo.List(ctx, f)
	if err != nil {
		return nil, err
	}

	standalone := make(map[string]bool)
	var ids []string
	for _, inv := range candidates {
		if filter.Currency != "" && inv.Currency != filter.Currency {
			continue
		}
		if len(filter.CustomerIDs) > 0 && !lo.Contains(filter.CustomerIDs, inv.CustomerID) {
			continue
		}
		if inv.Metadata["wallet_transaction_id"] != "" {
			continue
		}
		subID := lo.FromPtr(inv.SubscriptionID)
		if subID == "" || (len(filter.SubscriptionIDs) > 0 && !lo.Contains(filter.SubscriptionIDs, subID)) {
			continue
		}
		if _, ok := standalone[subID]; !ok {
			if standalone[subID], err = r.isStandalone(ctx, subID); err != nil {
				return nil, err
			}
		}
		if standalone[subID] {
			ids = append(ids, inv.ID)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// Due is every finalized or voided invoice of a subscription with no contract: all of the scoped customer's, none for a
// scoped contract, else those that changed since `since` or the start of the previous month, or whose period ended in
// the last two months (they may still owe their last month).
// e.g. an invoice issued Apr 15 for January earns at Apr 30, so the May 1 run must still pick it up.
func (r *invoiceRecognizer) Due(ctx context.Context, since, asOf time.Time, scope Scope) ([]string, error) {
	if scope.ContractID != "" {
		return nil, nil
	}
	list := func(f *types.InvoiceFilter) ([]*invoice.Invoice, error) {
		f.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusFinalized, types.InvoiceStatusVoided}
		f.CustomerID = scope.CustomerID
		return r.invoiceRepo.List(ctx, f)
	}

	var candidates []*invoice.Invoice
	if scope.CustomerID != "" {
		all, err := list(types.NewNoLimitInvoiceFilter())
		if err != nil {
			return nil, err
		}
		candidates = all
	} else {
		changed := types.NewNoLimitInvoiceFilter()
		// A day before the previous month's start, so no timezone shifts an invoice out of it.
		changed.UpdatedAtGTE = lo.ToPtr(lo.Earliest(since, asOf.AddDate(0, -1, -asOf.Day())))
		changedInvoices, err := list(changed)
		if err != nil {
			return nil, err
		}
		recent := types.NewNoLimitInvoiceFilter()
		recent.PeriodEndGTE = lo.ToPtr(asOf.AddDate(0, -2, 0))
		recentInvoices, err := list(recent)
		if err != nil {
			return nil, err
		}
		candidates = lo.UniqBy(append(changedInvoices, recentInvoices...), func(inv *invoice.Invoice) string { return inv.ID })
	}

	standalone := make(map[string]bool)
	var ids []string
	var err error
	for _, inv := range candidates {
		subID := lo.FromPtr(inv.SubscriptionID)
		if subID == "" {
			continue
		}
		if _, ok := standalone[subID]; !ok {
			if standalone[subID], err = r.isStandalone(ctx, subID); err != nil {
				return nil, err
			}
		}
		if standalone[subID] {
			ids = append(ids, inv.ID)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// isStandalone reports whether the subscription has no contract. An archived subscription is not, since its invoices
// never post billing either.
func (r *invoiceRecognizer) isStandalone(ctx context.Context, subscriptionID string) (bool, error) {
	if _, err := r.timezones.subRepo.Get(ctx, subscriptionID); err != nil {
		if ierr.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	_, err := r.contractRepo.GetBySubscriptionID(ctx, subscriptionID)
	if ierr.IsNotFound(err) {
		return true, nil
	}
	return false, err
}

// Recognize is, for each month from the month the invoice was billed, the change in its earned-to-date as Dr deferred /
// Cr revenue on the month's last day. Nothing earns before it is billed, so arrears catch up in that month.
// e.g. a $1,200 annual invoice billed Jan 1: 101.92 on Jan 31; a Mar 1 arrears invoice for Jan–Feb: all of it on Mar 31.
func (r *invoiceRecognizer) Recognize(ctx context.Context, id string, asOf time.Time, opts RecognizeOptions) ([]*domainJournal.Entry, error) {
	inv, err := r.invoiceRepo.Get(ctx, id)
	if err != nil || inv.FinalizedAt == nil {
		return nil, err
	}
	// Revenue comes out of the deferred balance billing posted, so it waits for the invoice's billing entries.
	billed, err := r.journalRepo.List(ctx, &journalRepo.Filter{
		QueryFilter:      types.NewNoLimitQueryFilter(),
		EventTypes:       []types.JournalEventType{types.JournalEventInvoiceFinalized, types.JournalEventInvoiceVoided},
		SourceEntityType: types.RevRecEntityTypeInvoice,
		SourceEntityIDs:  []string{inv.ID},
	})
	if err != nil {
		return nil, err
	}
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

	entries, err := r.journalRepo.List(ctx, &journalRepo.Filter{
		QueryFilter:      types.NewNoLimitQueryFilter(),
		EventTypes:       []types.JournalEventType{types.JournalEventRevenueEarned},
		SourceEntityType: types.RevRecEntityTypeInvoice,
		SourceEntityIDs:  []string{inv.ID},
	})
	if err != nil {
		return nil, err
	}
	if len(opts.ExcludeStatuses) > 0 {
		entries = lo.Reject(entries, func(e *domainJournal.Entry, _ int) bool {
			return lo.Contains(opts.ExcludeStatuses, e.EntryStatus())
		})
	}

	cnEntries, err := r.creditNoteDeferredEntries(ctx, inv.ID)
	if err != nil {
		return nil, err
	}

	// TODO: snapshot amortization_method on standalone invoices at finalization (or lock changes once JEs exist)
	// so changing the tenant setting mid-term does not emit per-period true-up deltas for already-recognized periods.
	cfg, err := settings.GetRevenueRecognitionConfig(ctx, r.settingsRepo)
	if err != nil {
		return nil, err
	}
	amortization := cfg.EffectiveAmortizationMethod()

	precision := types.GetCurrencyPrecision(inv.Currency)
	var missing []*domainJournal.Entry
	for _, monthEnd := range ends {
		lastDay := monthEnd.AddDate(0, 0, -1)
		status := entryStatusForDate(lastDay, openMonthStart)
		prior := recognizedBy(entries, lastDay)
		cnDeferred := creditNoteDeferredDebit(cnEntries, lastDay)
		delta := invoiceEarned(inv, nets, localMidnight(monthEnd, loc), loc, amortization, cnDeferred, prior).Round(precision).Sub(prior)

		e := domainJournal.NewBuilder(nil).
			WithEventType(types.JournalEventRevenueEarned).
			WithSource(types.RevRecEntityTypeInvoice, inv.ID).
			WithBusinessDate(lastDay).
			WithCustomerID(inv.CustomerID).
			WithCurrency(inv.Currency).
			WithEntryStatus(status).
			WithLines(domainJournal.LinesFrom([]domainJournal.Posting{
				{Account: types.LedgerAccountDeferredRevenue, Amount: delta.Neg()},
				{Account: types.LedgerAccountRevenue, Amount: delta},
			})).
			Build()
		if len(e.Lines()) == 0 {
			continue
		}
		entries = append(entries, e)
		missing = append(missing, e)
	}
	return missing, nil
}

func (r *invoiceRecognizer) creditNoteDeferredEntries(ctx context.Context, invoiceID string) ([]*domainJournal.Entry, error) {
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
		if cn.FinalizedAt != nil {
			want = 1
		}
		// A draft voided before it was finalized posts nothing.
		if cn.CreditNoteStatus == types.CreditNoteStatusVoided && cn.VoidedAt != nil && cn.FinalizedAt != nil {
			want = 2
		}
		if posted[cn.ID] < want {
			return nil, errBillingPending
		}
	}
	return entries, nil
}

func creditNoteDeferredDebit(entries []*domainJournal.Entry, lastDay time.Time) decimal.Decimal {
	total := decimal.Zero
	for _, e := range entries {
		if e.BusinessDate().After(lastDay) {
			continue
		}
		for _, l := range e.Lines() {
			if l.Account() == types.LedgerAccountDeferredRevenue {
				total = total.Sub(l.Net())
			}
		}
	}
	return total
}

// invoiceEarned is what the invoice's subscription lines earned before asOf's local day, each line's net ratably over
// its service period; a top-up earns nothing here, and a voided invoice nothing from its void on.
// e.g. a $300 line over [Jan 1, Apr 1) before Feb 1 → 103.33; voided Jan 20 → 0 at Jan 31.
func invoiceEarned(inv *invoice.Invoice, nets map[string]decimal.Decimal, asOf time.Time, loc *time.Location, amortization types.AmortizationMethod, cnDeferredDebit, priorRecognized decimal.Decimal) decimal.Decimal {
	if inv.Metadata["wallet_transaction_id"] != "" {
		return decimal.Zero
	}
	if inv.InvoiceStatus == types.InvoiceStatusVoided && inv.VoidedAt != nil && inv.VoidedAt.Before(asOf) {
		return decimal.Zero
	}

	earned := decimal.Zero
	totalNet := decimal.Zero
	for _, li := range inv.LineItems {
		if lo.FromPtr(li.SubscriptionLineItemID) == "" {
			continue
		}
		start := lo.FromPtrOr(li.PeriodStart, *inv.FinalizedAt)
		end := lo.FromPtrOr(li.PeriodEnd, start)
		lineNet := nets[li.ID]
		totalNet = totalNet.Add(lineNet)
		earned = earned.Add(domainRecognition.Earned(lineNet, start, end, types.RecognitionMethodStraightLine, amortization, asOf, loc))
	}

	if cnDeferredDebit.IsPositive() && totalNet.IsPositive() {
		reduced := decimal.Max(totalNet.Sub(cnDeferredDebit), decimal.Zero)
		scaled := earned.Mul(reduced).Div(totalNet)
		return decimal.Max(priorRecognized, scaled)
	}
	return earned
}

// recognizedBy is the revenue credited by the entries dated on or before lastDay.
func recognizedBy(entries []*domainJournal.Entry, lastDay time.Time) decimal.Decimal {
	recognized := decimal.Zero
	for _, e := range entries {
		if e.BusinessDate().After(lastDay) {
			continue
		}
		for _, l := range e.Lines() {
			if l.Account() == types.LedgerAccountRevenue {
				recognized = recognized.Add(l.Net())
			}
		}
	}
	return recognized
}
