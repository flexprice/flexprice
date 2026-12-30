package accounting

import (
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/types"
)

type Refund struct {
	ID         string
	CustomerID string
	ContractID string
	Currency   string
	// A day in the customer's timezone.
	SucceededOn time.Time

	Amount   decimal.Decimal
	ToWallet bool
}

func (r Refund) Entries() []*journal.Entry {
	return []*journal.Entry{journal.NewBuilder(nil).
		WithEventType(types.JournalEventRefundSucceeded).
		WithSource(types.RevRecEntityTypeRefund, r.ID).
		WithBusinessDate(r.SucceededOn).
		WithCustomerID(r.CustomerID).
		WithContractID(r.ContractID).
		WithCurrency(r.Currency).
		WithEntryStatus(types.JournalEntryStatusDraft).
		WithLines(r.succeeded()).
		Build()}
}

// succeeded: we gave back part of what the customer paid, so they owe it again.
func (r Refund) succeeded() []*journal.Line {
	refundedTo := types.LedgerAccountCash
	if r.ToWallet {
		refundedTo = types.LedgerAccountCustomerCredit
	}
	return slices.Concat(
		debit(types.LedgerAccountReceivable, r.Amount),
		credit(refundedTo, r.Amount),
	)
}
