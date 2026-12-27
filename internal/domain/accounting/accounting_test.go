package accounting

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/types"
)

func TestEntries(t *testing.T) {
	day := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	amount := decimal.NewFromInt
	line := func(net int64) []*journal.Line {
		return []*journal.Line{journal.NewLineBuilder(nil).WithNet(amount(net)).Build()}
	}
	invoice := Invoice{
		FinalizedOn: day, Total: amount(100), WalletCreditsUsed: amount(20), Tax: amount(10),
		EarnedOverTimeLines: line(60), EarnedWhenBilledLines: line(30), WalletTopUpLines: line(20),
	}
	voidedInvoice := invoice
	voidedInvoice.VoidedOn = day
	creditNote := CreditNote{FinalizedOn: day, Total: amount(55), Tax: amount(5), EarnedOverTimeLines: line(30), EarnedWhenBilledLines: line(20)}
	voidedCreditNote := creditNote
	voidedCreditNote.VoidedOn = day

	tests := []struct {
		name     string
		document Document
		event    types.JournalEventType
		// want is what each account ends with, a credit being positive; nil when the event has not happened.
		want map[types.LedgerAccountKey]int64
	}{
		{
			name: "an invoice paid partly from the wallet", document: invoice, event: types.JournalEventInvoiceFinalized,
			want: map[types.LedgerAccountKey]int64{
				types.LedgerAccountReceivable: -100, types.LedgerAccountCustomerCredit: 0, types.LedgerAccountTaxPayable: 10,
				types.LedgerAccountDeferredRevenue: 60, types.LedgerAccountRevenue: 30,
			},
		},
		{
			name: "its void leaves the wallet credits to the refund", document: voidedInvoice, event: types.JournalEventInvoiceVoided,
			want: map[types.LedgerAccountKey]int64{
				types.LedgerAccountReceivable: 120, types.LedgerAccountCustomerCredit: -20, types.LedgerAccountTaxPayable: -10,
				types.LedgerAccountDeferredRevenue: -60, types.LedgerAccountRevenue: -30,
			},
		},
		{name: "an invoice that is not voided has no void entry", document: invoice, event: types.JournalEventInvoiceVoided},
		{
			name: "a credit note takes charges earned over time out of deferred revenue", document: creditNote, event: types.JournalEventCreditNoteFinalized,
			want: map[types.LedgerAccountKey]int64{
				types.LedgerAccountReceivable: 55, types.LedgerAccountTaxPayable: -5,
				types.LedgerAccountDeferredRevenue: -30, types.LedgerAccountContraRevenue: -20,
			},
		},
		{
			name: "its void is the exact opposite", document: voidedCreditNote, event: types.JournalEventCreditNoteVoided,
			want: map[types.LedgerAccountKey]int64{
				types.LedgerAccountReceivable: -55, types.LedgerAccountTaxPayable: 5,
				types.LedgerAccountDeferredRevenue: 30, types.LedgerAccountContraRevenue: 20,
			},
		},
		{
			name: "a payment from the wallet uses customer credit", document: Payment{SucceededOn: day, Amount: amount(40), PaidFromWallet: true}, event: types.JournalEventPaymentSucceeded,
			want: map[types.LedgerAccountKey]int64{types.LedgerAccountReceivable: 40, types.LedgerAccountCustomerCredit: -40},
		},
		{
			name: "a reversed payment puts the receivable back", document: Payment{SucceededOn: day, ReversedOn: day, Amount: amount(40)}, event: types.JournalEventPaymentReversed,
			want: map[types.LedgerAccountKey]int64{types.LedgerAccountReceivable: -40, types.LedgerAccountCash: 40},
		},
		{
			name: "a refund to the wallet gives the customer credit", document: Refund{SucceededOn: day, Amount: amount(20), ToWallet: true}, event: types.JournalEventRefundSucceeded,
			want: map[types.LedgerAccountKey]int64{types.LedgerAccountReceivable: -20, types.LedgerAccountCustomerCredit: 20},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var entry *journal.Entry
			for _, e := range tt.document.Entries() {
				if e.EventType() == tt.event {
					entry = e
				}
			}
			if tt.want == nil {
				require.Nil(t, entry)
				return
			}
			got := map[types.LedgerAccountKey]int64{}
			total := decimal.Zero
			for _, l := range entry.Lines() {
				got[l.Account()] += l.Net().IntPart()
				total = total.Add(l.Net())
			}
			require.Equal(t, tt.want, got)
			require.True(t, total.IsZero(), "debits equal credits")
		})
	}
}
