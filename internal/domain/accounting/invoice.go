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
	// Days in the customer's timezone; VoidedOn is zero when not voided.
	FinalizedOn time.Time
	VoidedOn    time.Time

	Total             decimal.Decimal
	WalletCreditsUsed decimal.Decimal
	Tax               decimal.Decimal
	// EarnedOverTimeLines are subscription charges: one line per POB on a contract, one per invoice line outside one.
	EarnedOverTimeLines []*journal.Line
	// EarnedWhenBilledLines are one-off lines, and credit lines outside a contract.
	EarnedWhenBilledLines []*journal.Line
	WalletTopUpLines      []*journal.Line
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
		creditLines(types.LedgerAccountDeferredRevenue, inv.EarnedOverTimeLines),
		creditLines(types.LedgerAccountRevenue, inv.EarnedWhenBilledLines),
		creditLines(types.LedgerAccountCustomerCredit, inv.WalletTopUpLines),
	)
}

// voided: wallet credits come back through their own refund entry, so here they only come off what is owed.
func (inv Invoice) voided() []*journal.Line {
	return slices.Concat(
		credit(types.LedgerAccountReceivable, inv.Total.Add(inv.WalletCreditsUsed)),
		debit(types.LedgerAccountTaxPayable, inv.Tax),
		debitLines(types.LedgerAccountDeferredRevenue, inv.EarnedOverTimeLines),
		debitLines(types.LedgerAccountRevenue, inv.EarnedWhenBilledLines),
		debitLines(types.LedgerAccountCustomerCredit, inv.WalletTopUpLines),
	)
}
