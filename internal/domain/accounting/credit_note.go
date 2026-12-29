package accounting

import (
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/types"
)

// CreditNote's lines are before tax; each names its POB on a contract, or its invoice line outside one.
type CreditNote struct {
	ID         string
	InvoiceID  string
	CustomerID string
	ContractID string
	Currency   string
	Reason     types.CreditNoteReason
	// Days in the customer's timezone; VoidedOn is zero when not voided.
	FinalizedOn time.Time
	VoidedOn    time.Time

	Total                 decimal.Decimal
	Tax                   decimal.Decimal
	EarnedOverTimeLines   []Line
	EarnedWhenBilledLines []Line
}

func (cn CreditNote) Entries() []*journal.Entry {
	entry := journal.NewBuilder(nil).
		WithSource(types.RevRecEntityTypeCreditNote, cn.ID).
		WithCustomerID(cn.CustomerID).
		WithContractID(cn.ContractID).
		WithCurrency(cn.Currency).
		WithEntryStatus(types.JournalEntryStatusDraft)

	entries := []*journal.Entry{
		entry.WithEventType(types.JournalEventCreditNoteFinalized).WithBusinessDate(cn.FinalizedOn).WithLines(cn.finalized()).Build(),
	}
	if cn.VoidedOn.IsZero() {
		return entries
	}
	return append(entries, entry.WithEventType(types.JournalEventCreditNoteVoided).WithBusinessDate(cn.VoidedOn).WithLines(cn.voided()).
		WithReversalOf(journal.IdempotencyKey(types.JournalEventCreditNoteFinalized, cn.ID)).Build())
}

// finalized: a subscription charge's credit comes out of deferred in full. e.g. 50 off 120 leaves 70 to earn.
func (cn CreditNote) finalized() []*journal.Line {
	return slices.Concat(
		credit(types.LedgerAccountReceivable, cn.Total),
		debit(types.LedgerAccountTaxPayable, cn.Tax),
		debitLines(types.LedgerAccountDeferredRevenue, cn.EarnedOverTimeLines),
		debitLines(types.LedgerAccountContraRevenue, cn.EarnedWhenBilledLines),
	)
}

func (cn CreditNote) voided() []*journal.Line {
	return slices.Concat(
		debit(types.LedgerAccountReceivable, cn.Total),
		credit(types.LedgerAccountTaxPayable, cn.Tax),
		creditLines(types.LedgerAccountDeferredRevenue, cn.EarnedOverTimeLines),
		creditLines(types.LedgerAccountContraRevenue, cn.EarnedWhenBilledLines),
	)
}
