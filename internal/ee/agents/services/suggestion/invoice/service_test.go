package invoice

import (
	"context"
	"fmt"
	"testing"
	"time"

	cerrors "github.com/cockroachdb/errors"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func inv(id, number string, remaining int64, currency string, dueDay int) *InvoiceRecord {
	return &InvoiceRecord{ID: id, Number: number, Remaining: decimal.NewFromInt(remaining), Currency: currency,
		DueDate: time.Date(2026, 11, dueDay, 0, 0, 0, 0, time.UTC)}
}

func TestSuggest_Rules(t *testing.T) {
	notYetDue := &InvoiceRecord{ID: "inv_0", Number: "INV-0", Remaining: decimal.NewFromInt(100), Currency: "usd",
		DueDate: time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)}
	manyInvoices := []*InvoiceRecord{}
	for i := range subsetPool + 1 {
		manyInvoices = append(manyInvoices, inv(fmt.Sprintf("inv_m%02d", i), fmt.Sprintf("M-%04d", 1000+i), 7, "usd", 1+i))
	}
	tests := []struct {
		name      string
		amount    int64
		narration string
		invoices  []*InvoiceRecord
		signal    string
		applied   map[string]int64
		unapplied int64
	}{
		{name: "reference that fits", amount: 100, narration: "NEFT CR INV-1001",
			invoices: []*InvoiceRecord{inv("inv_1", "INV-1001", 100, "usd", 2), inv("inv_2", "INV-1002", 100, "usd", 1)},
			signal:   SignalReference, applied: map[string]int64{"inv_1": 100}},
		{name: "reference paid in part", amount: 40, narration: "inv1001",
			invoices: []*InvoiceRecord{inv("inv_1", "INV-1001", 100, "usd", 2), inv("inv_2", "INV-1002", 40, "usd", 1)},
			signal:   SignalReference, applied: map[string]int64{"inv_1": 40}},
		{name: "two references", amount: 150, narration: "INV-1001 INV-1002",
			invoices: []*InvoiceRecord{inv("inv_1", "INV-1001", 100, "usd", 2), inv("inv_2", "INV-1002", 50, "usd", 1)},
			signal:   SignalReference, applied: map[string]int64{"inv_1": 100, "inv_2": 50}},
		{name: "reference that does not fit: named invoice first, then the oldest", amount: 150, narration: "INV-01",
			invoices: []*InvoiceRecord{inv("inv_01", "INV-01", 100, "usd", 9), inv("inv_00", "INV-00", 500, "usd", 1)},
			signal:   SignalOldestFirst, applied: map[string]int64{"inv_01": 100, "inv_00": 50}},
		{name: "reference that does not fit gives way to the exact amount", amount: 150, narration: "INV-01",
			invoices: []*InvoiceRecord{inv("inv_01", "INV-01", 100, "usd", 9), inv("inv_02", "INV-02", 150, "usd", 1)},
			signal:   SignalExactAmount, applied: map[string]int64{"inv_02": 150}},
		{name: "digits-only reference gives way to a unique exact amount", amount: 250, narration: "PAYMENT 12345",
			invoices: []*InvoiceRecord{inv("inv_b", "BILL-12345", 300, "usd", 1), inv("inv_9", "INV-9", 250, "usd", 2)},
			signal:   SignalExactAmount, applied: map[string]int64{"inv_9": 250}},
		{name: "digits-only reference stands without an exact amount", amount: 300, narration: "PAYMENT 12345",
			invoices: []*InvoiceRecord{inv("inv_b", "BILL-12345", 300, "usd", 1), inv("inv_9", "INV-9", 250, "usd", 2)},
			signal:   SignalDigitsReference, applied: map[string]int64{"inv_b": 300}},
		{name: "one number, two invoices: the most overdue", amount: 300, narration: "12345",
			invoices: []*InvoiceRecord{inv("inv_i", "INV-12345", 300, "usd", 2), inv("inv_b", "BILL-12345", 300, "usd", 1)},
			signal:   SignalAmbiguous, applied: map[string]int64{"inv_b": 300}},
		{name: "one number, two invoices: the one the payment fits before the most overdue", amount: 300, narration: "12345",
			invoices: []*InvoiceRecord{inv("inv_i", "INV-12345", 100, "usd", 1), inv("inv_b", "BILL-12345", 300, "usd", 2)},
			signal:   SignalAmbiguous, applied: map[string]int64{"inv_b": 300}},
		{name: "the number with its letters wins", amount: 300, narration: "INV-12345",
			invoices: []*InvoiceRecord{inv("inv_i", "INV-12345", 300, "usd", 2), inv("inv_b", "BILL-12345", 300, "usd", 1)},
			signal:   SignalReference, applied: map[string]int64{"inv_i": 300}},
		{name: "a prefix with digits is never dropped", amount: 90, narration: "2026-AB-5678",
			invoices: []*InvoiceRecord{inv("inv_25", "2025-AB-5678", 100, "usd", 1)},
			signal:   SignalOldestFirst, applied: map[string]int64{"inv_25": 90}},
		{name: "referenced invoice in another currency: no pick", amount: 100, narration: "INV-7001",
			invoices: []*InvoiceRecord{inv("inv_eur", "INV-7001", 100, "eur", 1), inv("inv_usd", "INV-7002", 100, "usd", 2)},
			signal:   SignalCurrencyMismatch, unapplied: 100},
		{name: "open invoices only in another currency: no pick", amount: 100,
			invoices: []*InvoiceRecord{inv("inv_eur", "INV-7001", 100, "eur", 1)},
			signal:   SignalCurrencyMismatch, unapplied: 100},
		{name: "no open invoice", amount: 100,
			invoices:  []*InvoiceRecord{inv("inv_paid", "INV-1", 0, "usd", 1)},
			unapplied: 100},
		{name: "one exact amount", amount: 250,
			invoices: []*InvoiceRecord{inv("inv_1", "INV-1", 100, "usd", 1), inv("inv_2", "INV-2", 250, "usd", 2)},
			signal:   SignalExactAmount, applied: map[string]int64{"inv_2": 250}},
		{name: "two exact amounts: the most overdue", amount: 250,
			invoices: []*InvoiceRecord{inv("inv_1", "INV-1", 250, "usd", 2), inv("inv_2", "INV-2", 250, "usd", 1)},
			signal:   SignalAmbiguous, applied: map[string]int64{"inv_2": 250}},
		{name: "three equal amounts: the most overdue, not the lowest number", amount: 1200,
			invoices: []*InvoiceRecord{inv("inv_43", "INV-202612-00043", 1200, "usd", 20), inv("inv_18", "INV-202612-00018", 1200, "usd", 3),
				inv("inv_17", "INV-202612-00017", 1200, "usd", 5)},
			signal: SignalAmbiguous, applied: map[string]int64{"inv_18": 1200}},
		{name: "equal amounts: an overdue invoice before one not yet due", amount: 100,
			invoices: []*InvoiceRecord{notYetDue, inv("inv_9", "INV-9", 100, "usd", 30)},
			signal:   SignalAmbiguous, applied: map[string]int64{"inv_9": 100}},
		{name: "equal amounts due the same day: the lower id", amount: 100,
			invoices: []*InvoiceRecord{inv("inv_b", "INV-B", 100, "usd", 4), inv("inv_a", "INV-A", 100, "usd", 4)},
			signal:   SignalAmbiguous, applied: map[string]int64{"inv_a": 100}},
		{name: "one exact set", amount: 300,
			invoices: []*InvoiceRecord{inv("inv_1", "INV-1", 100, "usd", 1), inv("inv_2", "INV-2", 200, "usd", 2), inv("inv_3", "INV-3", 50, "usd", 3)},
			signal:   SignalExactSubset, applied: map[string]int64{"inv_1": 100, "inv_2": 200}},
		{name: "two exact sets: the most overdue", amount: 300,
			invoices: []*InvoiceRecord{inv("inv_3", "INV-3", 120, "usd", 3), inv("inv_4", "INV-4", 180, "usd", 4), inv("inv_2", "INV-2", 200, "usd", 2), inv("inv_1", "INV-1", 100, "usd", 1)},
			signal:   SignalAmbiguous, applied: map[string]int64{"inv_1": 100, "inv_2": 200}},
		{name: "covers two of three equal invoices: the two most overdue", amount: 200,
			invoices: []*InvoiceRecord{inv("inv_new", "INV-3", 100, "usd", 9), inv("inv_old", "INV-1", 100, "usd", 1), inv("inv_mid", "INV-2", 100, "usd", 5)},
			signal:   SignalAmbiguous, applied: map[string]int64{"inv_old": 100, "inv_mid": 100}},
		{name: "more open invoices than the set search covers: oldest first", amount: 14, invoices: manyInvoices,
			signal: SignalOldestFirst, applied: map[string]int64{"inv_m00": 7, "inv_m01": 7}},
		{name: "less than owed: oldest first", amount: 120,
			invoices: []*InvoiceRecord{inv("inv_new", "INV-2", 100, "usd", 9), inv("inv_old", "INV-1", 100, "usd", 1), inv("inv_mid", "INV-3", 100, "usd", 5)},
			signal:   SignalOldestFirst, applied: map[string]int64{"inv_old": 100, "inv_mid": 20}},
		{name: "less than owed: overdue first, then the one not yet due", amount: 150,
			invoices: []*InvoiceRecord{notYetDue, inv("inv_9", "INV-9", 120, "usd", 30)},
			signal:   SignalOldestFirst, applied: map[string]int64{"inv_9": 120, "inv_0": 30}},
		{name: "more than owed: the rest stays unapplied", amount: 500,
			invoices: []*InvoiceRecord{inv("inv_1", "INV-1", 100, "usd", 1), inv("inv_2", "INV-2", 150, "usd", 2)},
			signal:   SignalOldestFirst, applied: map[string]int64{"inv_1": 100, "inv_2": 150}, unapplied: 250},
	}
	// reasons is the "why this matches" text each row shows.
	reasons := map[string]string{
		"reference that fits":    "INV-1001 is in the narration",
		"reference paid in part": "INV-1001 is in the narration",
		"two references":         "INV-1002, INV-1001 are in the narration",
		"reference that does not fit: named invoice first, then the oldest":          "INV-01 from the narration first, then the oldest open invoices",
		"reference that does not fit gives way to the exact amount":                  "INV-02 owes exactly the payment",
		"digits-only reference gives way to a unique exact amount":                   "INV-9 owes exactly the payment",
		"digits-only reference stands without an exact amount":                       "The digits of BILL-12345 are in the narration",
		"one number, two invoices: the most overdue":                                 "More than one invoice has the number in the narration; BILL-12345 is the most overdue",
		"one number, two invoices: the one the payment fits before the most overdue": "More than one invoice has the number in the narration; BILL-12345 owes exactly the payment",
		"the number with its letters wins":                                           "INV-12345 is in the narration",
		"a prefix with digits is never dropped":                                      "Pays the oldest open invoices first: 2025-AB-5678",
		"referenced invoice in another currency: no pick":                            "The invoice in the narration is in another currency",
		"open invoices only in another currency: no pick":                            "No open invoice in USD",
		"no open invoice":                     "No open invoice",
		"one exact amount":                    "INV-2 owes exactly the payment",
		"two exact amounts: the most overdue": "More than one open invoice has the exact amount; INV-2 is the most overdue",
		"three equal amounts: the most overdue, not the lowest number": "More than one open invoice has the exact amount; INV-202612-00018 is the most overdue",
		"equal amounts: an overdue invoice before one not yet due":     "More than one open invoice has the exact amount; INV-9 is the most overdue",
		"equal amounts due the same day: the lower id":                 "More than one open invoice has the exact amount; INV-A is the most overdue",
		"covers two of three equal invoices: the two most overdue":     "More than one set of invoices adds up to the payment; INV-1, INV-2 are the most overdue",
		"less than owed: overdue first, then the one not yet due":      "Pays the oldest open invoices first: INV-9, INV-0",
		"one exact set":                    "INV-1, INV-2 add up to the payment",
		"two exact sets: the most overdue": "More than one set of invoices adds up to the payment; INV-1, INV-2 are the most overdue",
		"more open invoices than the set search covers: oldest first": "Pays the oldest open invoices first: M-1000, M-1001",
		"less than owed: oldest first":                                "Pays the oldest open invoices first: INV-1, INV-3",
		"more than owed: the rest stays unapplied":                    "Pays the oldest open invoices first: INV-1, INV-2; the payment is more than they owe, 250 stays unapplied",
	}
	svc := NewInvoiceSuggestionService()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := svc.Suggest(context.Background(), &InvoiceRequest{Items: []*InvoiceQuery{{
				Amount: decimal.NewFromInt(tt.amount), Currency: "USD", Narration: tt.narration, Invoices: tt.invoices,
			}}})
			require.NoError(t, err)
			s := got[0].GetInvoice()
			require.Equal(t, lo.Compact([]string{tt.signal}), s.Evidence.Signals, s.Evidence.Reason)
			require.Equal(t, reasons[tt.name], s.Evidence.Reason, "the reason shown for why it matches")
			remainingByID := make(map[string]decimal.Decimal, len(tt.invoices))
			for _, rec := range tt.invoices {
				remainingByID[rec.ID] = rec.Remaining
			}
			applied := map[string]int64{}
			for _, c := range s.Invoices {
				applied[c.InvoiceID] = c.Amount.IntPart()
				require.NotNil(t, c.AmountRemaining, "amount_remaining must be populated for %s", c.InvoiceID)
				require.True(t, remainingByID[c.InvoiceID].Equal(*c.AmountRemaining),
					"amount_remaining for %s: got %s want %s", c.InvoiceID, c.AmountRemaining, remainingByID[c.InvoiceID])
			}
			require.Equal(t, lo.Ternary(tt.applied == nil, map[string]int64{}, tt.applied), applied)
			require.Equal(t, tt.unapplied, s.UnappliedAmount.IntPart())
		})
	}
}

func TestSuggest_Validation(t *testing.T) {
	ok := func(amount int64) *InvoiceQuery {
		return &InvoiceQuery{Amount: decimal.NewFromInt(amount), Currency: "usd"}
	}
	for name, req := range map[string]*InvoiceRequest{
		"nil":            nil,
		"no items":       {},
		"zero amount":    {Items: []*InvoiceQuery{{Currency: "usd"}}},
		"no currency":    {Items: []*InvoiceQuery{{Amount: decimal.NewFromInt(1)}}},
		"nil query item": {Items: []*InvoiceQuery{nil}},
	} {
		_, err := NewInvoiceSuggestionService().Suggest(context.Background(), req)
		require.True(t, cerrors.Is(err, ierr.ErrValidation), name)
	}

	open := []*InvoiceRecord{{ID: "inv_2", Number: "INV-2", Remaining: decimal.NewFromInt(2), Currency: "usd"}}
	first, second := ok(2), ok(1)
	first.Invoices = open
	got, err := NewInvoiceSuggestionService().Suggest(context.Background(), &InvoiceRequest{Items: []*InvoiceQuery{first, second}})
	require.NoError(t, err)
	require.Len(t, got, 2, "one suggestion per item, in item order")
	require.Len(t, got[0].GetInvoice().Invoices, 1, "the first item pays inv_2 exactly")
	require.Empty(t, got[1].GetInvoice().Invoices, "the second item has no open invoice")
}
