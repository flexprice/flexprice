package accounting

import (
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/types"
)

// Invoice's lines are after discounts and before tax, and carry no account: the event's rule picks it.
type Invoice struct {
	ID         string
	CustomerID string
	ContractID string
	Currency   string
	// Timezone is the subscription's, or the customer's for a one-off invoice; the days below are days in it.
	Timezone *time.Location
	// VoidedOn is zero when not voided.
	FinalizedOn time.Time
	VoidedOn    time.Time

	Total             decimal.Decimal
	WalletCreditsUsed decimal.Decimal
	Tax               decimal.Decimal
	// EarnedOverTimeLines are subscription charges, one per invoice line.
	EarnedOverTimeLines []Line
	// EarnedWhenBilledLines are one-off lines, and credit lines outside a contract.
	EarnedWhenBilledLines []Line
	WalletTopUpLines      []Line
}

func (inv Invoice) Entries() []*journal.Entry {
	entry := journal.NewBuilder(nil).
		WithSource(types.RevRecEntityTypeInvoice, inv.ID).
		WithCustomerID(inv.CustomerID).
		WithContractID(inv.ContractID).
		WithCurrency(inv.Currency).
		WithEntryStatus(types.JournalEntryStatusDraft)

	entries := []*journal.Entry{
		entry.WithEventType(types.JournalEventInvoiceFinalized).WithBusinessDate(inv.FinalizedOn).WithLines(inv.finalized()).Build(),
	}
	if inv.VoidedOn.IsZero() {
		return entries
	}
	return append(entries, entry.WithEventType(types.JournalEventInvoiceVoided).WithBusinessDate(inv.VoidedOn).WithLines(inv.voided()).
		WithReversalOf(journal.IdempotencyKey(types.JournalEventInvoiceFinalized, inv.ID)).Build())
}

func (inv Invoice) finalized() []*journal.Line {
	return slices.Concat(
		debit(types.LedgerAccountReceivable, inv.Total),
		debit(types.LedgerAccountCustomerCredit, inv.WalletCreditsUsed),
		credit(types.LedgerAccountTaxPayable, inv.Tax),
		creditLines(types.LedgerAccountDeferredRevenue, sumByPOB(inv.EarnedOverTimeLines)),
		creditLines(types.LedgerAccountRevenue, inv.EarnedWhenBilledLines),
		creditLines(types.LedgerAccountCustomerCredit, inv.WalletTopUpLines),
	)
}

// voided: wallet credits come back through their own refund entry, so here they only come off what is owed.
func (inv Invoice) voided() []*journal.Line {
	return slices.Concat(
		credit(types.LedgerAccountReceivable, inv.Total.Add(inv.WalletCreditsUsed)),
		debit(types.LedgerAccountTaxPayable, inv.Tax),
		debitLines(types.LedgerAccountDeferredRevenue, sumByPOB(inv.EarnedOverTimeLines)),
		debitLines(types.LedgerAccountRevenue, inv.EarnedWhenBilledLines),
		debitLines(types.LedgerAccountCustomerCredit, inv.WalletTopUpLines),
	)
}

// Earned moves what the invoice's lines earned in the month ending on day out of deferred, where billing left it. Each
// line holds the month's change; a void or a credit note makes it negative.
// e.g. a $1,200 annual invoice billed Jan 1, on Jan 31: Dr deferred 101.92 / Cr revenue 101.92.
func (inv Invoice) Earned(day time.Time, status types.JournalEntryStatus, lines []Line) []*journal.Entry {
	var postings []journal.Posting
	for _, line := range lines {
		postings = append(postings,
			journal.Posting{Account: types.LedgerAccountDeferredRevenue, Amount: line.Amount.Neg(), ProductID: line.ProductID, InvoiceLineItemID: line.InvoiceLineItemID},
			journal.Posting{Account: types.LedgerAccountRevenue, Amount: line.Amount, ProductID: line.ProductID, InvoiceLineItemID: line.InvoiceLineItemID},
		)
	}
	earned := journal.LinesFrom(postings)
	if len(earned) == 0 {
		return nil
	}
	return []*journal.Entry{journal.NewBuilder(nil).
		WithEventType(types.JournalEventRevenueEarned).
		WithSource(types.RevRecEntityTypeInvoice, inv.ID).
		WithBusinessDate(day).
		WithCustomerID(inv.CustomerID).
		WithCurrency(inv.Currency).
		WithEntryStatus(status).
		WithLines(earned).
		Build()}
}
