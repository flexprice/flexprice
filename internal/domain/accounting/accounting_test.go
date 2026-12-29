package accounting

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/domain/pob"
	"github.com/flexprice/flexprice/internal/types"
)

func TestEntries(t *testing.T) {
	day := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	amount := decimal.NewFromInt
	line := func(net int64) []Line {
		return []Line{{Amount: amount(net)}}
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

// TestObligationEarned: the month posts what the journal is missing, and moves out of deferred what is billed and earned.
func TestObligationEarned(t *testing.T) {
	d := decimal.NewFromInt
	tests := []struct {
		name                       string
		billed, recognized, offset int64
		earned                     int64
		wantRevenue, wantDeferred  int64
		wantEvents                 []types.JournalEventType
	}{
		{"example 1, Feb 1 run for January: one entry", 1200, 0, 0, 100, 100, -100, []types.JournalEventType{types.JournalEventRevenueEarned}},
		{"example 1, Feb 2 rerun", 1200, 100, 100, 100, 0, 0, nil},
		{"example 1, Mar 1 run for February", 1200, 100, 100, 200, 100, -100, []types.JournalEventType{types.JournalEventRevenueEarned}},
		{"example 1, backdated cut of January to 90", 1200, 100, 100, 90, -10, 10, []types.JournalEventType{types.JournalEventRevenueEarned}},
		{"example 2, January: nothing billed by Jan 31", 0, 0, 0, 300, 300, 0, []types.JournalEventType{types.JournalEventRevenueEarned}},
		{"example 2, February: 300 billed by Feb 28", 300, 300, 0, 550, 250, -300, []types.JournalEventType{types.JournalEventRevenueEarned, types.JournalEventRevenueOffset}},
		{"a void after the offset gives it back", 0, 100, 100, 100, 0, 100, []types.JournalEventType{types.JournalEventRevenueOffset}},
		{"a void moved to unbilled leaves nothing to post", 0, 300, 0, 300, 0, 0, nil},
		{"its replacement invoice clears unbilled", 300, 300, 0, 300, 0, -300, []types.JournalEventType{types.JournalEventRevenueOffset}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entries := pob.NewBuilder(nil).WithID("pob_1").Build().Earned(nil, time.Time{}, "", d(tt.earned), d(tt.billed), d(tt.recognized), d(tt.offset))

			var events []types.JournalEventType
			net := map[types.LedgerAccountKey]decimal.Decimal{}
			for _, e := range entries {
				require.NoError(t, journal.ValidateEntry(e.Lines()))
				events = append(events, e.EventType())
				for _, l := range e.Lines() {
					net[l.Account()] = net[l.Account()].Add(l.Net())
				}
			}
			require.Equal(t, tt.wantEvents, events)
			require.Equal(t, d(tt.wantRevenue).String(), net[types.LedgerAccountRevenue].String(), "revenue")
			require.Equal(t, d(tt.wantDeferred).String(), net[types.LedgerAccountDeferredRevenue].String(), "deferred")
			require.Equal(t, d(tt.wantRevenue+tt.wantDeferred).Neg().String(), net[types.LedgerAccountUnbilledReceivable].String(), "unbilled takes the difference")
		})
	}
}
