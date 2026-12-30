package accounting

import (
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/types"
)

type Payment struct {
	ID         string
	CustomerID string
	ContractID string
	Currency   string
	// Days in the customer's timezone; ReversedOn is zero unless refunded or voided.
	SucceededOn time.Time
	ReversedOn  time.Time

	Amount         decimal.Decimal
	PaidFromWallet bool
}

func (p Payment) Entries() []*journal.Entry {
	entry := journal.NewBuilder(nil).
		WithSource(types.RevRecEntityTypePayment, p.ID).
		WithCustomerID(p.CustomerID).
		WithContractID(p.ContractID).
		WithCurrency(p.Currency).
		WithEntryStatus(types.JournalEntryStatusDraft)

	entries := []*journal.Entry{
		entry.WithEventType(types.JournalEventPaymentSucceeded).WithBusinessDate(p.SucceededOn).WithLines(p.succeeded()).Build(),
	}
	if p.ReversedOn.IsZero() {
		return entries
	}
	return append(entries, entry.WithEventType(types.JournalEventPaymentReversed).WithBusinessDate(p.ReversedOn).WithLines(p.reversed()).
		WithReversalOf(journal.IdempotencyKey(types.JournalEventPaymentSucceeded, p.ID)).Build())
}

func (p Payment) paidFrom() types.LedgerAccountKey {
	if p.PaidFromWallet {
		return types.LedgerAccountCustomerCredit
	}
	return types.LedgerAccountCash
}

func (p Payment) succeeded() []*journal.Line {
	return slices.Concat(
		debit(p.paidFrom(), p.Amount),
		credit(types.LedgerAccountReceivable, p.Amount),
	)
}

func (p Payment) reversed() []*journal.Line {
	return slices.Concat(
		credit(p.paidFrom(), p.Amount),
		debit(types.LedgerAccountReceivable, p.Amount),
	)
}
