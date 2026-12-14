package suggestion

import (
	"context"
	"testing"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestInvoiceSuggestionService_Suggest(t *testing.T) {
	day := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	inv := func(id, number, remaining string, age int) *InvoiceRecord {
		return &InvoiceRecord{ID: id, Number: number, Remaining: decimal.RequireFromString(remaining), Currency: "usd", DueDate: day.AddDate(0, 0, age)}
	}
	open := []*InvoiceRecord{
		inv("inv_1", "INV-202611-00001", "100", 0),
		inv("inv_2", "INV-202611-00002", "250", 1),
		inv("inv_3", "INV-202611-00003", "40", 2),
	}
	type applied struct{ id, amount string }
	tests := []struct {
		name           string
		amount         string
		narration      string
		invoices       []*InvoiceRecord
		wantApplied    []applied
		wantWrittenOff string
		wantConfidence int
		wantSignal     string
	}{
		{name: "invoice number in the narration", amount: "250", narration: "NEFT CR inv202611/2 ACME",
			wantApplied: []applied{{"inv_2", "250"}}, wantWrittenOff: "0", wantConfidence: 95, wantSignal: SignalReferenceInNarration},
		{name: "number by its digits only", amount: "250", narration: "PAYMENT 202611 00002",
			wantApplied: []applied{{"inv_2", "250"}}, wantWrittenOff: "0", wantConfidence: 80, wantSignal: SignalReferenceInNarration},
		{name: "two numbers, overpaid: the rest is written off", amount: "400", narration: "INV-202611-00001 INV-202611-00003",
			wantApplied: []applied{{"inv_1", "100"}, {"inv_3", "40"}}, wantWrittenOff: "260", wantConfidence: 95, wantSignal: SignalReferenceInNarration},
		{name: "one invoice with the exact amount", amount: "100", narration: "NEFT CR ACME",
			wantApplied: []applied{{"inv_1", "100"}}, wantWrittenOff: "0", wantConfidence: 70, wantSignal: SignalExactAmount},
		{name: "two invoices with the exact amount", amount: "100", invoices: append(open, inv("inv_4", "INV-4", "100", 3)),
			wantWrittenOff: "100"},
		{name: "one exact set of invoices", amount: "290", wantApplied: []applied{{"inv_2", "250"}, {"inv_3", "40"}},
			wantWrittenOff: "0", wantConfidence: 75, wantSignal: SignalExactSubset},
		{name: "two exact sets of invoices", amount: "140", invoices: append(open, inv("inv_4", "INV-4", "20", 3), inv("inv_5", "INV-5", "60", 4), inv("inv_6", "INV-6", "80", 5)),
			wantWrittenOff: "140"},
		{name: "partial, oldest first", amount: "120", wantApplied: []applied{{"inv_1", "100"}, {"inv_2", "20"}},
			wantWrittenOff: "0", wantConfidence: 50, wantSignal: SignalOldestFirst},
		{name: "more than everything owed", amount: "500", wantApplied: []applied{{"inv_1", "100"}, {"inv_2", "250"}, {"inv_3", "40"}},
			wantWrittenOff: "110", wantConfidence: 50, wantSignal: SignalOldestFirst},
		{name: "only other currencies", amount: "100", invoices: []*InvoiceRecord{{ID: "inv_eur", Remaining: decimal.NewFromInt(100), Currency: "eur"}},
			wantWrittenOff: "100"},
		{name: "a short number is not a reference", amount: "250", narration: "REF 2", invoices: []*InvoiceRecord{inv("inv_2", "2", "250", 0), inv("inv_x", "9", "250", 1)},
			wantWrittenOff: "250"},
	}
	svc := NewInvoiceSuggestionService()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			invoices := tt.invoices
			if invoices == nil {
				invoices = open
			}
			got, err := svc.Suggest(context.Background(), &InvoiceRequest{Amount: decimal.RequireFromString(tt.amount), Currency: "USD",
				Narration: tt.narration, Invoices: invoices})
			require.NoError(t, err)
			require.Equal(t, SuggestionTypeInvoice, got.Type)
			gotApplied := []applied{}
			for _, c := range got.Invoice.Invoices {
				gotApplied = append(gotApplied, applied{c.InvoiceID, c.Amount.String()})
				require.Equal(t, tt.wantConfidence, c.Evidence.Confidence)
			}
			if tt.wantApplied == nil {
				tt.wantApplied = []applied{}
			}
			require.Equal(t, tt.wantApplied, gotApplied)
			require.Equal(t, tt.wantWrittenOff, got.Invoice.WrittenOffAmount.String())
			require.Equal(t, SuggestionSourceRules, got.Invoice.Evidence.Source)
			require.Equal(t, tt.wantConfidence, got.Invoice.Evidence.Confidence)
			require.NotEmpty(t, got.Invoice.Evidence.Reason)
			if tt.wantSignal != "" {
				require.Equal(t, []string{tt.wantSignal}, got.Invoice.Evidence.Signals)
			}
		})
	}
}

func TestInvoiceSuggestionService_RequiresAPositiveAmount(t *testing.T) {
	_, err := NewInvoiceSuggestionService().Suggest(context.Background(), &InvoiceRequest{Amount: decimal.Zero})
	require.True(t, ierr.IsValidation(err))
}
