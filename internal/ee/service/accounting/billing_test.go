package accounting

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	domainAccounting "github.com/flexprice/flexprice/internal/domain/accounting"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/creditnote"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/domain/payment"
	domainPOB "github.com/flexprice/flexprice/internal/domain/pob"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/refund"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/taxapplied"
	accountingperiodsvc "github.com/flexprice/flexprice/internal/ee/service/accountingperiod"
	billingsvc "github.com/flexprice/flexprice/internal/ee/service/billing"
	journalsvc "github.com/flexprice/flexprice/internal/ee/service/journal"
	pobsvc "github.com/flexprice/flexprice/internal/ee/service/pob"
	revrecsvc "github.com/flexprice/flexprice/internal/ee/service/revrec"
	ierr "github.com/flexprice/flexprice/internal/errors"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestPostInvoice(t *testing.T) {
	ctx := testutil.SetupContext()
	newInvoice := func(id string, subscriptionID *string, lines ...*invoice.InvoiceLineItem) *invoice.Invoice {
		subtotal := decimal.Zero
		for _, l := range lines {
			subtotal = subtotal.Add(l.Amount)
		}
		return &invoice.Invoice{ID: id, CustomerID: "cust_1", SubscriptionID: subscriptionID, InvoiceStatus: types.InvoiceStatusFinalized,
			Currency: "usd", Subtotal: subtotal, Total: subtotal, FinalizedAt: lo.ToPtr(finalizedAt), LineItems: lines, BaseModel: types.GetDefaultBaseModel(ctx)}
	}
	newLine := func(id string, sli *string, amount int64) *invoice.InvoiceLineItem {
		return &invoice.InvoiceLineItem{ID: id, SubscriptionLineItemID: sli, PriceID: linePrice(sli), Amount: decimal.NewFromInt(amount), BaseModel: types.GetDefaultBaseModel(ctx)}
	}
	withProduct := func(line *invoice.InvoiceLineItem, productID string) *invoice.InvoiceLineItem {
		line.ProductID = lo.ToPtr(productID)
		return line
	}
	sub := lo.ToPtr(testSubscriptionID)

	tests := []struct {
		name    string
		invoice func() *invoice.Invoice
		taxes   []*taxapplied.TaxApplied
		// earned is revenue already taken out of pob_1's deferred before the void, by a Nov 1 recognition.
		earned       int64
		earnedStatus types.JournalEntryStatus
		wantLines    map[types.JournalEventType][]string
		wantDate     string
		wantErr      bool
		// the product the caller's copy of the first line still has; the stored invoice is what invoice() returns
		callerReadProduct string
	}{
		{
			name: "100 with 20 credits applied, then voided",
			invoice: func() *invoice.Invoice {
				inv := newInvoice("inv_1", sub, newLine("l_1", lo.ToPtr("sli_1"), 100))
				inv.TotalPrepaidCreditsApplied, inv.Total = decimal.NewFromInt(20), decimal.NewFromInt(80)
				inv.InvoiceStatus, inv.VoidedAt = types.InvoiceStatusVoided, lo.ToPtr(voidedAt)
				return inv
			},
			wantLines: map[types.JournalEventType][]string{
				types.JournalEventInvoiceFinalized: {"debit accounts_receivable 80", "debit customer_credit 20", "credit deferred_revenue 100 pob_1"},
				types.JournalEventInvoiceVoided:    {"credit accounts_receivable 100", "debit deferred_revenue 100 pob_1"},
			},
		},
		{
			name: "void of revenue already earned still comes out of deferred in full",
			invoice: func() *invoice.Invoice {
				inv := newInvoice("inv_8", sub, newLine("l_8", lo.ToPtr("sli_1"), 100))
				inv.InvoiceStatus, inv.VoidedAt = types.InvoiceStatusVoided, lo.ToPtr(voidedAt)
				return inv
			},
			earned: 100,
			wantLines: map[types.JournalEventType][]string{
				types.JournalEventRevenueEarned:    {"debit deferred_revenue 100 pob_1", "credit revenue 100 pob_1"},
				types.JournalEventInvoiceFinalized: {"debit accounts_receivable 100", "credit deferred_revenue 100 pob_1"},
				types.JournalEventInvoiceVoided:    {"credit accounts_receivable 100", "debit deferred_revenue 100 pob_1"},
			},
		},
		{
			name: "void part-way through is the opposite of the invoice",
			invoice: func() *invoice.Invoice {
				inv := newInvoice("inv_9", sub, newLine("l_9", lo.ToPtr("sli_1"), 100))
				inv.InvoiceStatus, inv.VoidedAt = types.InvoiceStatusVoided, lo.ToPtr(voidedAt)
				return inv
			},
			earned: 40,
			wantLines: map[types.JournalEventType][]string{
				types.JournalEventRevenueEarned:    {"debit deferred_revenue 40 pob_1", "credit revenue 40 pob_1"},
				types.JournalEventInvoiceFinalized: {"debit accounts_receivable 100", "credit deferred_revenue 100 pob_1"},
				types.JournalEventInvoiceVoided:    {"credit accounts_receivable 100", "debit deferred_revenue 100 pob_1"},
			},
		},
		{
			name: "a POB's charge and credit lines post as one line",
			invoice: func() *invoice.Invoice {
				inv := newInvoice("inv_10", sub, newLine("l_10a", lo.ToPtr("sli_1"), 100), newLine("l_10b", lo.ToPtr("sli_1"), -30))
				inv.InvoiceStatus, inv.VoidedAt = types.InvoiceStatusVoided, lo.ToPtr(voidedAt)
				return inv
			},
			earned: 50,
			wantLines: map[types.JournalEventType][]string{
				types.JournalEventRevenueEarned:    {"debit deferred_revenue 50 pob_1", "credit revenue 50 pob_1"},
				types.JournalEventInvoiceFinalized: {"debit accounts_receivable 70", "credit deferred_revenue 70 pob_1"},
				types.JournalEventInvoiceVoided:    {"credit accounts_receivable 70", "debit deferred_revenue 70 pob_1"},
			},
		},
		{
			name: "an open-month preview does not take from the deferred a void reverses",
			invoice: func() *invoice.Invoice {
				inv := newInvoice("inv_11", sub, newLine("l_11", lo.ToPtr("sli_1"), 100))
				inv.InvoiceStatus, inv.VoidedAt = types.InvoiceStatusVoided, lo.ToPtr(voidedAt)
				return inv
			},
			earned:       40,
			earnedStatus: types.JournalEntryStatusPreview,
			wantLines: map[types.JournalEventType][]string{
				types.JournalEventRevenueEarned:    {"debit deferred_revenue 40 pob_1", "credit revenue 40 pob_1"},
				types.JournalEventInvoiceFinalized: {"debit accounts_receivable 100", "credit deferred_revenue 100 pob_1"},
				types.JournalEventInvoiceVoided:    {"credit accounts_receivable 100", "debit deferred_revenue 100 pob_1"},
			},
		},
		{
			name: "inclusive tax is not revenue",
			invoice: func() *invoice.Invoice {
				inv := newInvoice("inv_2", sub, newLine("l_2", lo.ToPtr("sli_1"), 118))
				inv.TotalTax = decimal.NewFromInt(18)
				return inv
			},
			taxes: []*taxapplied.TaxApplied{{ID: "ta_1", EntityType: types.TaxRateEntityTypeInvoice, EntityID: "inv_2",
				TaxBehavior: types.TaxBehaviorInclusive, TaxAmount: decimal.NewFromInt(18), BaseModel: types.GetDefaultBaseModel(ctx)}},
			wantLines: map[types.JournalEventType][]string{
				types.JournalEventInvoiceFinalized: {"debit accounts_receivable 118", "credit tax_payable 18", "credit deferred_revenue 100 pob_1"},
			},
		},
		{
			name:    "standalone one-off line is revenue",
			invoice: func() *invoice.Invoice { return newInvoice("inv_3", nil, newLine("l_3", nil, 50)) },
			wantLines: map[types.JournalEventType][]string{
				types.JournalEventInvoiceFinalized: {"debit accounts_receivable 50", "credit revenue 50 line=l_3"},
			},
		},
		{
			name: "a POB line carries its product and no invoice line, also on the void",
			invoice: func() *invoice.Invoice {
				inv := newInvoice("inv_12", sub, withProduct(newLine("l_12", lo.ToPtr("sli_1"), 100), "prod_1"))
				inv.InvoiceStatus, inv.VoidedAt = types.InvoiceStatusVoided, lo.ToPtr(voidedAt)
				return inv
			},
			earned: 40,
			wantLines: map[types.JournalEventType][]string{
				types.JournalEventRevenueEarned:    {"debit deferred_revenue 40 pob_1", "credit revenue 40 pob_1"},
				types.JournalEventInvoiceFinalized: {"debit accounts_receivable 100", "credit deferred_revenue 100 pob_1 product=prod_1"},
				types.JournalEventInvoiceVoided:    {"credit accounts_receivable 100", "debit deferred_revenue 100 pob_1 product=prod_1"},
			},
		},
		{
			name: "outside a contract each line carries its product and its invoice line, and the void reverses them",
			invoice: func() *invoice.Invoice {
				inv := newInvoice("inv_13", nil,
					withProduct(newLine("l_13a", lo.ToPtr("sli_a"), 100), "prod_a"),
					withProduct(newLine("l_13b", nil, 50), "prod_b"),
					newLine("l_13c", lo.ToPtr("sli_c"), 30))
				inv.TotalTax, inv.Total = decimal.NewFromInt(18), decimal.NewFromInt(198)
				inv.InvoiceStatus, inv.VoidedAt = types.InvoiceStatusVoided, lo.ToPtr(voidedAt)
				return inv
			},
			taxes: []*taxapplied.TaxApplied{{ID: "ta_13", EntityType: types.TaxRateEntityTypeInvoice, EntityID: "inv_13",
				TaxBehavior: types.TaxBehaviorExclusive, TaxAmount: decimal.NewFromInt(18), BaseModel: types.GetDefaultBaseModel(ctx)}},
			wantLines: map[types.JournalEventType][]string{
				types.JournalEventInvoiceFinalized: {"debit accounts_receivable 198", "credit tax_payable 18",
					"credit deferred_revenue 100 product=prod_a line=l_13a", "credit revenue 50 product=prod_b line=l_13b", "credit deferred_revenue 30 line=l_13c"},
				types.JournalEventInvoiceVoided: {"credit accounts_receivable 198", "debit tax_payable 18",
					"debit deferred_revenue 100 product=prod_a line=l_13a", "debit revenue 50 product=prod_b line=l_13b", "debit deferred_revenue 30 line=l_13c"},
			},
		},
		{
			name: "a line whose product changed after the caller read the invoice posts with the stored product",
			invoice: func() *invoice.Invoice {
				return newInvoice("inv_14", nil, withProduct(newLine("l_14", lo.ToPtr("sli_a"), 100), "prod_now"))
			},
			callerReadProduct: "prod_before",
			wantLines: map[types.JournalEventType][]string{
				types.JournalEventInvoiceFinalized: {"debit accounts_receivable 100", "credit deferred_revenue 100 product=prod_now line=l_14"},
			},
		},
		{
			name: "wallet top-up is customer credit, with no product or invoice line",
			invoice: func() *invoice.Invoice {
				inv := newInvoice("inv_4", nil, withProduct(newLine("l_4", nil, 500), "prod_wallet"))
				inv.Metadata = types.Metadata{"wallet_transaction_id": "wtx_1"}
				return inv
			},
			wantLines: map[types.JournalEventType][]string{
				types.JournalEventInvoiceFinalized: {"debit accounts_receivable 500", "credit customer_credit 500"},
			},
		},
		{
			name: "a cancelled subscription's invoice is still posted",
			invoice: func() *invoice.Invoice {
				return newInvoice("inv_15", lo.ToPtr("subs_cancelled"), newLine("l_15", lo.ToPtr("sli_1"), 100))
			},
			wantLines: map[types.JournalEventType][]string{
				types.JournalEventInvoiceFinalized: {"debit accounts_receivable 100", "credit deferred_revenue 100 pob_1"},
			},
		},
		{
			name: "draft posts nothing",
			invoice: func() *invoice.Invoice {
				inv := newInvoice("inv_5", sub, newLine("l_5", lo.ToPtr("sli_1"), 100))
				inv.InvoiceStatus, inv.FinalizedAt = types.InvoiceStatusDraft, nil
				return inv
			},
			wantLines: map[types.JournalEventType][]string{},
		},
		{
			name: "backdated invoice is dated on its issue date",
			invoice: func() *invoice.Invoice {
				inv := newInvoice("inv_7", nil, newLine("l_7", nil, 50))
				inv.IssueDate = lo.ToPtr(time.Date(2026, 1, 14, 20, 0, 0, 0, time.UTC))
				return inv
			},
			wantLines: map[types.JournalEventType][]string{
				types.JournalEventInvoiceFinalized: {"debit accounts_receivable 50", "credit revenue 50 line=l_7"},
			},
			wantDate: "2026-01-15",
		},
		{
			name: "line item without a POB fails",
			invoice: func() *invoice.Invoice {
				return newInvoice("inv_6", sub, newLine("l_6", lo.ToPtr("sli_unsynced"), 100))
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inv := tt.invoice()
			_, _, store, accounting := newTestService(ctx, t, testSources{taxes: tt.taxes, invoices: []*invoice.Invoice{inv}})
			if tt.callerReadProduct != "" {
				inv.LineItems[0].ProductID = lo.ToPtr(tt.callerReadProduct)
			}
			if tt.earned > 0 {
				earned := decimal.NewFromInt(tt.earned)
				require.NoError(t, store.CreateWithLines(ctx, domainJournal.NewBuilder(nil).WithID("je_earned").
					WithEventType(types.JournalEventRevenueEarned).WithEntryStatus(lo.CoalesceOrEmpty(tt.earnedStatus, types.JournalEntryStatusDraft)).WithSource(types.RevRecEntityTypePOB, "pob_1").
					WithBusinessDate(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)).WithCustomerID("cust_1").WithContractID("contract_1").
					WithCurrency("usd").WithLines(domainJournal.LinesFrom([]domainJournal.Posting{
					{Account: types.LedgerAccountDeferredRevenue, Amount: earned.Neg(), POBID: "pob_1"},
					{Account: types.LedgerAccountRevenue, Amount: earned, POBID: "pob_1"},
				})).Build()))
			}

			err := accounting.HandleEvents(ctx, HandleEventsRequest{Events: billingsvc.InvoiceEvents(inv)})
			if tt.wantErr {
				require.ErrorIs(t, err, domainJournal.ErrUnitFailed)
				require.ErrorContains(t, err, "performance obligation not found")
				return
			}
			require.NoError(t, err)
			require.NoError(t, accounting.HandleEvents(ctx, HandleEventsRequest{Events: billingsvc.InvoiceEvents(inv)}), "a repeat posts nothing new")

			saved, err := store.InMemoryStore.List(ctx, nil, nil, nil)
			require.NoError(t, err)
			require.Len(t, saved, len(tt.wantLines))
			for _, e := range saved {
				require.ElementsMatch(t, tt.wantLines[e.EventType()], lineSummary(e))
				require.Equal(t, lo.Ternary(inv.SubscriptionID == nil, "", "contract_1"), e.ContractID())
				wantDate := lo.Ternary(e.EventType() == types.JournalEventInvoiceVoided, "2026-11-05", lo.CoalesceOrEmpty(tt.wantDate, "2026-11-01"))
				require.Equal(t, wantDate, e.BusinessDate().Format(time.DateOnly), "local date in the subscription or customer timezone")
			}
			requireReversal(t, saved, types.JournalEventInvoiceVoided, types.JournalEventInvoiceFinalized)
		})
	}
}

func TestPostCreditNote(t *testing.T) {
	ctx := testutil.SetupContext()
	inv := &invoice.Invoice{ID: "inv_1", CustomerID: "cust_1", Currency: "usd", BaseModel: types.GetDefaultBaseModel(ctx),
		LineItems: []*invoice.InvoiceLineItem{
			{ID: "l_pob", SubscriptionLineItemID: lo.ToPtr("sli_1"), PriceID: linePrice(lo.ToPtr("sli_1")), ProductID: lo.ToPtr("prod_1"), Amount: decimal.NewFromInt(100), BaseModel: types.GetDefaultBaseModel(ctx)},
			{ID: "l_plain", ProductID: lo.ToPtr("prod_plain"), Amount: decimal.NewFromInt(100), BaseModel: types.GetDefaultBaseModel(ctx)},
			{ID: "l_unassigned", Amount: decimal.NewFromInt(100), BaseModel: types.GetDefaultBaseModel(ctx)},
		}}
	cnLine := func(id, invoiceLineID string, amount int64) *creditnote.CreditNoteLineItem {
		return &creditnote.CreditNoteLineItem{ID: id, InvoiceLineItemID: invoiceLineID, Amount: decimal.NewFromInt(amount), BaseModel: types.GetDefaultBaseModel(ctx)}
	}
	newCreditNote := func(id string, subscriptionID *string, total int64, lines ...*creditnote.CreditNoteLineItem) *creditnote.CreditNote {
		return &creditnote.CreditNote{ID: id, InvoiceID: inv.ID, CustomerID: "cust_1", SubscriptionID: subscriptionID,
			CreditNoteStatus: types.CreditNoteStatusFinalized, CreditNoteType: types.CreditNoteTypeAdjustment, Currency: "usd",
			TotalAmount: decimal.NewFromInt(total), LineItems: lines, FinalizedAt: lo.ToPtr(finalizedAt), BaseModel: types.GetDefaultBaseModel(ctx)}
	}
	reversalTax := func(creditNoteID string, amount int64) *taxapplied.TaxApplied {
		return &taxapplied.TaxApplied{ID: "ta_" + creditNoteID, EntityType: types.TaxRateEntityTypeCreditNote, EntityID: creditNoteID,
			TaxAmount: decimal.NewFromInt(amount), TaxTransactionType: types.TaxTransactionTypeReversal, BaseModel: types.GetDefaultBaseModel(ctx)}
	}
	finalized := []string{"debit deferred_revenue 100 pob_1 product=prod_1", "debit tax_payable 18", "credit accounts_receivable 118"}
	sub := lo.ToPtr(testSubscriptionID)

	tests := []struct {
		name       string
		creditNote func() *creditnote.CreditNote
		taxes      []*taxapplied.TaxApplied
		wantLines  map[types.JournalEventType][]string
	}{
		{
			name:       "exclusive tax on a POB line",
			creditNote: func() *creditnote.CreditNote { return newCreditNote("cn_1", sub, 118, cnLine("cnl_1", "l_pob", 100)) },
			taxes:      []*taxapplied.TaxApplied{reversalTax("cn_1", 18)},
			wantLines:  map[types.JournalEventType][]string{types.JournalEventCreditNoteFinalized: finalized},
		},
		{
			name: "voided adjustment is reversed",
			creditNote: func() *creditnote.CreditNote {
				cn := newCreditNote("cn_2", sub, 118, cnLine("cnl_2", "l_pob", 100))
				cn.CreditNoteStatus, cn.VoidedAt = types.CreditNoteStatusVoided, lo.ToPtr(voidedAt)
				return cn
			},
			taxes: []*taxapplied.TaxApplied{reversalTax("cn_2", 18)},
			wantLines: map[types.JournalEventType][]string{
				types.JournalEventCreditNoteFinalized: finalized,
				types.JournalEventCreditNoteVoided:    {"credit deferred_revenue 100 pob_1 product=prod_1", "credit tax_payable 18", "debit accounts_receivable 118"},
			},
		},
		{
			name: "inclusive tax comes off every line pro rata",
			creditNote: func() *creditnote.CreditNote {
				return newCreditNote("cn_3", sub, 100, cnLine("cnl_3a", "l_pob", 60), cnLine("cnl_3b", "l_plain", 40))
			},
			taxes: []*taxapplied.TaxApplied{reversalTax("cn_3", 12)},
			wantLines: map[types.JournalEventType][]string{
				types.JournalEventCreditNoteFinalized: {"debit deferred_revenue 52.8 pob_1 product=prod_1", "debit contra_revenue 35.2 product=prod_plain line=l_plain", "debit tax_payable 12", "credit accounts_receivable 100"},
			},
		},
		{
			name: "each line carries its invoice line's product, and the void reverses it",
			creditNote: func() *creditnote.CreditNote {
				cn := newCreditNote("cn_6", sub, 100, cnLine("cnl_6a", "l_pob", 60), cnLine("cnl_6b", "l_plain", 30), cnLine("cnl_6c", "l_unassigned", 10))
				cn.CreditNoteStatus, cn.VoidedAt = types.CreditNoteStatusVoided, lo.ToPtr(voidedAt)
				return cn
			},
			wantLines: map[types.JournalEventType][]string{
				types.JournalEventCreditNoteFinalized: {"debit deferred_revenue 60 pob_1 product=prod_1", "debit contra_revenue 30 product=prod_plain line=l_plain",
					"debit contra_revenue 10 line=l_unassigned", "credit accounts_receivable 100"},
				types.JournalEventCreditNoteVoided: {"credit deferred_revenue 60 pob_1 product=prod_1", "credit contra_revenue 30 product=prod_plain line=l_plain",
					"credit contra_revenue 10 line=l_unassigned", "debit accounts_receivable 100"},
			},
		},
		{
			name:       "untaxed without a subscription",
			creditNote: func() *creditnote.CreditNote { return newCreditNote("cn_4", nil, 50, cnLine("cnl_4", "l_plain", 50)) },
			wantLines: map[types.JournalEventType][]string{
				types.JournalEventCreditNoteFinalized: {"debit contra_revenue 50 product=prod_plain line=l_plain", "credit accounts_receivable 50"},
			},
		},
		{
			name: "draft posts nothing",
			creditNote: func() *creditnote.CreditNote {
				cn := newCreditNote("cn_5", nil, 50, cnLine("cnl_5", "l_plain", 50))
				cn.CreditNoteStatus, cn.FinalizedAt = types.CreditNoteStatusDraft, nil
				return cn
			},
			wantLines: map[types.JournalEventType][]string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cn := tt.creditNote()
			// A credit note is in the same books as its invoice.
			ofCreditNote := *inv
			ofCreditNote.SubscriptionID = cn.SubscriptionID
			_, billing, store, _ := newTestService(ctx, t, testSources{taxes: tt.taxes, invoices: []*invoice.Invoice{&ofCreditNote}})
			require.NoError(t, handleCreditNote(ctx, billing, cn))
			require.NoError(t, handleCreditNote(ctx, billing, cn), "a repeat posts nothing new")

			saved, err := store.InMemoryStore.List(ctx, nil, nil, nil)
			require.NoError(t, err)
			require.Len(t, saved, len(tt.wantLines))
			for _, e := range saved {
				require.ElementsMatch(t, tt.wantLines[e.EventType()], lineSummary(e))
				require.Equal(t, lo.Ternary(cn.SubscriptionID == nil, "", "contract_1"), e.ContractID())
				wantDate := lo.Ternary(e.EventType() == types.JournalEventCreditNoteVoided, "2026-11-05", "2026-11-01")
				require.Equal(t, wantDate, e.BusinessDate().Format(time.DateOnly))
			}
			requireReversal(t, saved, types.JournalEventCreditNoteVoided, types.JournalEventCreditNoteFinalized)
		})
	}
}

func TestPostPayment(t *testing.T) {
	ctx := testutil.SetupContext()
	inv := &invoice.Invoice{ID: "inv_1", CustomerID: "cust_1", SubscriptionID: lo.ToPtr(testSubscriptionID), Currency: "usd", BaseModel: types.GetDefaultBaseModel(ctx)}
	newPayment := func(id string, method types.PaymentMethodType) *payment.Payment {
		return &payment.Payment{ID: id, DestinationType: types.PaymentDestinationTypeInvoice, DestinationID: inv.ID, PaymentMethodType: method,
			Amount: decimal.NewFromInt(80), Currency: "usd", PaymentStatus: types.PaymentStatusSucceeded, SucceededAt: lo.ToPtr(finalizedAt),
			BaseModel: types.GetDefaultBaseModel(ctx)}
	}
	byCard := []string{"debit cash 80", "credit accounts_receivable 80"}

	tests := []struct {
		name      string
		payment   func() *payment.Payment
		wantLines map[types.JournalEventType][]string
	}{
		{
			name:      "card payment",
			payment:   func() *payment.Payment { return newPayment("pay_1", types.PaymentMethodTypeCard) },
			wantLines: map[types.JournalEventType][]string{types.JournalEventPaymentSucceeded: byCard},
		},
		{
			name:    "wallet credits payment",
			payment: func() *payment.Payment { return newPayment("pay_2", types.PaymentMethodTypeCredits) },
			wantLines: map[types.JournalEventType][]string{
				types.JournalEventPaymentSucceeded: {"debit customer_credit 80", "credit accounts_receivable 80"},
			},
		},
		{
			name: "refunded payment is reversed",
			payment: func() *payment.Payment {
				p := newPayment("pay_3", types.PaymentMethodTypeCard)
				p.PaymentStatus, p.RefundedAt = types.PaymentStatusRefunded, lo.ToPtr(voidedAt)
				return p
			},
			wantLines: map[types.JournalEventType][]string{
				types.JournalEventPaymentSucceeded: byCard,
				types.JournalEventPaymentReversed:  {"credit cash 80", "debit accounts_receivable 80"},
			},
		},
		{
			name: "voided payment is reversed",
			payment: func() *payment.Payment {
				p := newPayment("pay_4", types.PaymentMethodTypeCard)
				p.PaymentStatus, p.VoidedAt = types.PaymentStatusVoided, lo.ToPtr(voidedAt)
				return p
			},
			wantLines: map[types.JournalEventType][]string{
				types.JournalEventPaymentSucceeded: byCard,
				types.JournalEventPaymentReversed:  {"credit cash 80", "debit accounts_receivable 80"},
			},
		},
		{
			name: "pending payment posts nothing",
			payment: func() *payment.Payment {
				p := newPayment("pay_5", types.PaymentMethodTypeCard)
				p.PaymentStatus, p.SucceededAt = types.PaymentStatusPending, nil
				return p
			},
			wantLines: map[types.JournalEventType][]string{},
		},
		{
			name: "customer destination posts nothing",
			payment: func() *payment.Payment {
				p := newPayment("pay_6", types.PaymentMethodTypeCard)
				p.DestinationType, p.DestinationID = types.PaymentDestinationTypeCustomer, "cust_1"
				return p
			},
			wantLines: map[types.JournalEventType][]string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, billing, store, _ := newTestService(ctx, t, testSources{invoices: []*invoice.Invoice{inv}})
			p := tt.payment()
			require.NoError(t, billing.PostPayment(ctx, p))
			require.NoError(t, billing.PostPayment(ctx, p), "a repeat posts nothing new")

			saved, err := store.InMemoryStore.List(ctx, nil, nil, nil)
			require.NoError(t, err)
			require.Len(t, saved, len(tt.wantLines))
			for _, e := range saved {
				require.ElementsMatch(t, tt.wantLines[e.EventType()], lineSummary(e))
				require.Equal(t, "contract_1", e.ContractID())
				wantDate := lo.Ternary(e.EventType() == types.JournalEventPaymentReversed, "2026-11-05", "2026-11-01")
				require.Equal(t, wantDate, e.BusinessDate().Format(time.DateOnly))
			}
			requireReversal(t, saved, types.JournalEventPaymentReversed, types.JournalEventPaymentSucceeded)
		})
	}
}

func TestPostRefund(t *testing.T) {
	ctx := testutil.SetupContext()
	inv := &invoice.Invoice{ID: "inv_1", CustomerID: "cust_1", Currency: "usd", BaseModel: types.GetDefaultBaseModel(ctx)}
	newRefund := func(id string, destination types.RefundDestination, settled int64) *refund.Refund {
		return &refund.Refund{ID: id, InvoiceID: inv.ID, Amount: decimal.NewFromInt(100), SettledAmount: decimal.NewFromInt(settled),
			Currency: "usd", RefundStatus: types.RefundStatusSucceeded, RefundDestination: destination, SucceededAt: lo.ToPtr(voidedAt),
			BaseModel: types.GetDefaultBaseModel(ctx)}
	}

	tests := []struct {
		name      string
		refund    *refund.Refund
		wantLines []string
	}{
		{name: "to the wallet", refund: newRefund("ref_1", types.RefundDestinationWallet, 100), wantLines: []string{"debit accounts_receivable 100", "credit customer_credit 100"}},
		{name: "to the gateway", refund: newRefund("ref_2", types.RefundDestinationGateway, 100), wantLines: []string{"debit accounts_receivable 100", "credit cash 100"}},
		{name: "out of band", refund: newRefund("ref_3", types.RefundDestinationOutOfBand, 100), wantLines: []string{"debit accounts_receivable 100", "credit cash 100"}},
		{name: "partially settled posts the settled amount", refund: newRefund("ref_4", types.RefundDestinationGateway, 60), wantLines: []string{"debit accounts_receivable 60", "credit cash 60"}},
		{name: "pending posts nothing", refund: func() *refund.Refund {
			r := newRefund("ref_5", types.RefundDestinationGateway, 0)
			r.RefundStatus, r.SucceededAt = types.RefundStatusPending, nil
			return r
		}()},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, billing, store, _ := newTestService(ctx, t, testSources{invoices: []*invoice.Invoice{inv}})
			require.NoError(t, billing.PostRefund(ctx, tt.refund))
			require.NoError(t, billing.PostRefund(ctx, tt.refund), "a repeat posts nothing new")

			saved, err := store.InMemoryStore.List(ctx, nil, nil, nil)
			require.NoError(t, err)
			if tt.wantLines == nil {
				require.Empty(t, saved)
				return
			}
			require.Len(t, saved, 1)
			require.ElementsMatch(t, tt.wantLines, lineSummary(saved[0]))
			require.Equal(t, "", saved[0].ContractID())
			require.Equal(t, "2026-11-05", saved[0].BusinessDate().Format(time.DateOnly))
		})
	}
}

func postLifecycle(ctx context.Context, t *testing.T) (journalsvc.JournalService, *testutil.InMemoryJournalStore) {
	inv := &invoice.Invoice{ID: "inv_1", CustomerID: "cust_1", SubscriptionID: lo.ToPtr(testSubscriptionID), Currency: "usd",
		InvoiceStatus: types.InvoiceStatusVoided, Subtotal: decimal.NewFromInt(100), Total: decimal.NewFromInt(80),
		TotalPrepaidCreditsApplied: decimal.NewFromInt(20), FinalizedAt: lo.ToPtr(finalizedAt), VoidedAt: lo.ToPtr(voidedAt),
		LineItems: []*invoice.InvoiceLineItem{{ID: "l_1", SubscriptionLineItemID: lo.ToPtr("sli_1"), PriceID: linePrice(lo.ToPtr("sli_1")), Amount: decimal.NewFromInt(100), BaseModel: types.GetDefaultBaseModel(ctx)}},
		BaseModel: types.GetDefaultBaseModel(ctx)}
	svc, billing, store, accounting := newTestService(ctx, t, testSources{invoices: []*invoice.Invoice{inv}})
	require.NoError(t, accounting.HandleEvents(ctx, HandleEventsRequest{Events: billingsvc.InvoiceEvents(inv)}))
	require.NoError(t, billing.PostPayment(ctx, &payment.Payment{ID: "pay_1", DestinationType: types.PaymentDestinationTypeInvoice, DestinationID: inv.ID,
		PaymentMethodType: types.PaymentMethodTypeCard, Amount: decimal.NewFromInt(80), Currency: "usd",
		PaymentStatus: types.PaymentStatusSucceeded, SucceededAt: lo.ToPtr(finalizedAt), BaseModel: types.GetDefaultBaseModel(ctx)}))
	require.NoError(t, billing.PostRefund(ctx, &refund.Refund{ID: "ref_1", InvoiceID: inv.ID, Amount: decimal.NewFromInt(100),
		SettledAmount: decimal.NewFromInt(100), Currency: "usd", RefundStatus: types.RefundStatusSucceeded,
		RefundDestination: types.RefundDestinationWallet, SucceededAt: lo.ToPtr(voidedAt), BaseModel: types.GetDefaultBaseModel(ctx)}))
	require.Equal(t, []revrecsvc.RecognitionRunRequest{{Scope: domainJournal.Scope{ContractID: "contract_1"}}}, billing.revenue.runs,
		"the payment and the refund recalculate no revenue")
	return svc, store
}

func TestBillingLifecycleBalances(t *testing.T) {
	ctx := testutil.SetupContext()
	_, store := postLifecycle(ctx, t)

	saved, err := store.InMemoryStore.List(ctx, nil, nil, nil)
	require.NoError(t, err)
	balances := map[types.LedgerAccountKey]decimal.Decimal{}
	for _, e := range saved {
		for _, l := range e.Lines() {
			balances[l.Account()] = balances[l.Account()].Add(l.Account().NormalBalance(l.Net()))
		}
	}
	require.True(t, balances[types.LedgerAccountReceivable].IsZero(), "AR nets to zero, got %s", balances[types.LedgerAccountReceivable])
	require.Equal(t, "80", balances[types.LedgerAccountCustomerCredit].String(), "the paid cash moved to the wallet, the 20 credits restored")
	require.Equal(t, "80", balances[types.LedgerAccountCash].String())
	require.True(t, balances[types.LedgerAccountDeferredRevenue].IsZero())
}

func TestReconcile(t *testing.T) {
	ctx := testutil.SetupContext()
	base := types.GetDefaultBaseModel(ctx)
	// Every document last changed a month ago and has no entry yet.
	base.UpdatedAt = clock.Now().AddDate(0, -1, 0)
	newInvoice := func(id, sli string) *invoice.Invoice {
		return &invoice.Invoice{ID: id, CustomerID: "cust_1", SubscriptionID: lo.ToPtr(testSubscriptionID), Currency: "usd",
			InvoiceStatus: types.InvoiceStatusFinalized, Subtotal: decimal.NewFromInt(100), Total: decimal.NewFromInt(100),
			FinalizedAt: lo.ToPtr(finalizedAt), BaseModel: base,
			LineItems: []*invoice.InvoiceLineItem{{ID: "l_" + id, SubscriptionLineItemID: lo.ToPtr(sli), PriceID: linePrice(lo.ToPtr(sli)), Amount: decimal.NewFromInt(100), BaseModel: base}}}
	}
	// The invoice that fails is left out; the documents posted in the same batch are still posted.
	unsynced := newInvoice("inv_unsynced", "sli_unsynced")
	// The customer's other subscription is archived, which the repository does not find, so its invoice is skipped.
	other := newInvoice("inv_other", "sli_1")
	other.SubscriptionID = lo.ToPtr("subs_missing")
	_, billing, store, _ := newTestService(ctx, t, testSources{
		invoices: []*invoice.Invoice{newInvoice("inv_ok", "sli_1"), unsynced, other},
		creditNotes: []*creditnote.CreditNote{{ID: "cn_1", InvoiceID: "inv_ok", CustomerID: "cust_1", SubscriptionID: lo.ToPtr(testSubscriptionID),
			CreditNoteStatus: types.CreditNoteStatusFinalized, CreditNoteType: types.CreditNoteTypeAdjustment, Currency: "usd",
			TotalAmount: decimal.NewFromInt(10), FinalizedAt: lo.ToPtr(finalizedAt), BaseModel: base,
			LineItems: []*creditnote.CreditNoteLineItem{{ID: "cnl_1", InvoiceLineItemID: "l_inv_ok", Amount: decimal.NewFromInt(10), BaseModel: base}}}},
		payments: []*payment.Payment{{ID: "pay_1", DestinationType: types.PaymentDestinationTypeInvoice, DestinationID: "inv_ok",
			PaymentMethodType: types.PaymentMethodTypeCard, Amount: decimal.NewFromInt(90), Currency: "usd",
			PaymentStatus: types.PaymentStatusSucceeded, SucceededAt: lo.ToPtr(finalizedAt), BaseModel: base}},
		refunds: []*refund.Refund{{ID: "ref_1", InvoiceID: "inv_ok", Amount: decimal.NewFromInt(5), SettledAmount: decimal.NewFromInt(5),
			Currency: "usd", RefundStatus: types.RefundStatusSucceeded, RefundDestination: types.RefundDestinationWallet,
			SucceededAt: lo.ToPtr(voidedAt), BaseModel: base}},
	})

	// The daily run looks back a week, so it posts none of them.
	require.NoError(t, billing.Reconcile(ctx, clock.Now().AddDate(0, 0, -7), domainJournal.Scope{}))
	missed, err := store.InMemoryStore.List(ctx, nil, nil, nil)
	require.NoError(t, err)
	require.Empty(t, missed)

	// A run for a contract, a customer or the environment covers all of its history: every invoice, and the credit
	// notes, payments and refunds of those invoices. A second run changes nothing.
	for _, scope := range []domainJournal.Scope{{ContractID: "contract_1"}, {CustomerID: "cust_1"}, {}, {}} {
		err := billing.Reconcile(ctx, time.Time{}, scope)
		require.ErrorContains(t, err, "inv_unsynced")
		require.NotContains(t, err.Error(), "inv_other")

		saved, err := store.InMemoryStore.List(ctx, nil, nil, nil)
		require.NoError(t, err)
		require.ElementsMatch(t, []types.JournalEventType{
			types.JournalEventInvoiceFinalized, types.JournalEventCreditNoteFinalized,
			types.JournalEventPaymentSucceeded, types.JournalEventRefundSucceeded,
		}, lo.Map(saved, func(e *domainJournal.Entry, _ int) types.JournalEventType { return e.EventType() }))
	}

	// A contract-scoped run reconciles the contract's subscription, not the customer's other one.
	err = billing.Reconcile(ctx, time.Time{}, domainJournal.Scope{ContractID: "contract_1"})
	require.ErrorContains(t, err, "inv_unsynced")
	require.NotContains(t, err.Error(), "inv_other")
}

// Two credit notes on one line: each comes out of deferred in full in any order, and voiding one leaves the other.
// e.g. a refund archived yesterday: the daily run removes its entry, and so does a rebuild.
func TestReconcileRemovesArchivedDocuments(t *testing.T) {
	ctx := testutil.SetupContext()
	weekAgo := clock.Now().AddDate(0, 0, -7)

	// A deleted invoice's credit note, payment and refund did not change, so only a rebuild sends them; they leave with it.
	tests := []struct {
		name            string
		archive         func(books *testBooks) error
		removed         types.JournalEventType
		wantLeftRebuilt int
	}{
		{name: "a deleted invoice", removed: types.JournalEventInvoiceFinalized, wantLeftRebuilt: 0, archive: func(books *testBooks) error {
			inv, err := books.invoices.Get(ctx, "inv_1")
			require.NoError(t, err)
			inv.Status, inv.UpdatedAt = types.StatusDeleted, clock.Now()
			return books.invoices.Update(ctx, inv)
		}},
		{name: "an archived credit note", removed: types.JournalEventCreditNoteFinalized, wantLeftRebuilt: 3, archive: func(books *testBooks) error {
			cn, err := books.creditNotes.Get(ctx, "cn_1")
			require.NoError(t, err)
			cn.Status = types.StatusArchived
			return books.creditNotes.Update(ctx, cn)
		}},
		{name: "an archived payment", removed: types.JournalEventPaymentSucceeded, wantLeftRebuilt: 3, archive: func(books *testBooks) error {
			p, err := books.payments.Get(ctx, "pay_1")
			require.NoError(t, err)
			p.Status = types.StatusArchived
			return books.payments.Update(ctx, p)
		}},
		{name: "an archived refund", removed: types.JournalEventRefundSucceeded, wantLeftRebuilt: 3, archive: func(books *testBooks) error {
			r, err := books.refunds.Get(ctx, "ref_1")
			require.NoError(t, err)
			r.Status = types.StatusArchived
			return books.refunds.Update(ctx, r)
		}},
	}
	for _, tt := range tests {
		for _, since := range []time.Time{weekAgo, {}} {
			t.Run(tt.name+lo.Ternary(since.IsZero(), ", on a rebuild", ", on the daily run"), func(t *testing.T) {
				base := types.GetDefaultBaseModel(ctx)
				base.UpdatedAt = clock.Now().AddDate(0, -1, 0)
				_, books, store, _ := newTestService(ctx, t, testSources{
					invoices: []*invoice.Invoice{{ID: "inv_1", CustomerID: "cust_1", SubscriptionID: lo.ToPtr(testSubscriptionID), Currency: "usd",
						InvoiceStatus: types.InvoiceStatusFinalized, Subtotal: decimal.NewFromInt(100), Total: decimal.NewFromInt(100),
						FinalizedAt: lo.ToPtr(finalizedAt), BaseModel: base,
						LineItems: []*invoice.InvoiceLineItem{{ID: "l_1", SubscriptionLineItemID: lo.ToPtr("sli_1"), PriceID: linePrice(lo.ToPtr("sli_1")), Amount: decimal.NewFromInt(100), BaseModel: base}}}},
					creditNotes: []*creditnote.CreditNote{{ID: "cn_1", InvoiceID: "inv_1", CustomerID: "cust_1", SubscriptionID: lo.ToPtr(testSubscriptionID),
						CreditNoteStatus: types.CreditNoteStatusFinalized, CreditNoteType: types.CreditNoteTypeAdjustment, Currency: "usd",
						TotalAmount: decimal.NewFromInt(10), FinalizedAt: lo.ToPtr(finalizedAt), BaseModel: base,
						LineItems: []*creditnote.CreditNoteLineItem{{ID: "cnl_1", InvoiceLineItemID: "l_1", Amount: decimal.NewFromInt(10), BaseModel: base}}}},
					payments: []*payment.Payment{{ID: "pay_1", DestinationType: types.PaymentDestinationTypeInvoice, DestinationID: "inv_1",
						PaymentMethodType: types.PaymentMethodTypeCard, Amount: decimal.NewFromInt(90), Currency: "usd",
						PaymentStatus: types.PaymentStatusSucceeded, SucceededAt: lo.ToPtr(finalizedAt), BaseModel: base}},
					refunds: []*refund.Refund{{ID: "ref_1", InvoiceID: "inv_1", Amount: decimal.NewFromInt(5), SettledAmount: decimal.NewFromInt(5),
						Currency: "usd", RefundStatus: types.RefundStatusSucceeded, RefundDestination: types.RefundDestinationWallet,
						SucceededAt: lo.ToPtr(voidedAt), BaseModel: base}},
				})
				posted := func() []string {
					saved, err := store.InMemoryStore.List(ctx, nil, nil, nil)
					require.NoError(t, err)
					ids := lo.Map(saved, func(e *domainJournal.Entry, _ int) string { return string(e.EventType()) + " " + e.ID() })
					slices.Sort(ids)
					return ids
				}
				require.NoError(t, books.Reconcile(ctx, time.Time{}, domainJournal.Scope{}))
				require.Len(t, posted(), 4)

				require.NoError(t, tt.archive(books))
				require.NoError(t, books.Reconcile(ctx, since, domainJournal.Scope{}))
				for _, entry := range posted() {
					require.NotContains(t, entry, string(tt.removed))
				}

				require.NoError(t, books.Reconcile(ctx, time.Time{}, domainJournal.Scope{}))
				rebuilt := posted()
				require.Len(t, rebuilt, tt.wantLeftRebuilt)
				require.NoError(t, books.Reconcile(ctx, time.Time{}, domainJournal.Scope{}))
				require.Equal(t, rebuilt, posted(), "a second rebuild writes nothing")
			})
		}
	}
}

func TestPostCreditNotesOnOneLine(t *testing.T) {
	ctx := testutil.SetupContext()
	base := types.GetDefaultBaseModel(ctx)
	inv := &invoice.Invoice{ID: "inv_1", CustomerID: "cust_1", SubscriptionID: lo.ToPtr(testSubscriptionID), Currency: "usd",
		InvoiceStatus: types.InvoiceStatusFinalized, Subtotal: decimal.NewFromInt(100), Total: decimal.NewFromInt(100),
		FinalizedAt: lo.ToPtr(finalizedAt), BaseModel: base,
		LineItems: []*invoice.InvoiceLineItem{{ID: "l_pob", SubscriptionLineItemID: lo.ToPtr("sli_1"), PriceID: linePrice(lo.ToPtr("sli_1")), Amount: decimal.NewFromInt(100), BaseModel: base}}}
	newCreditNote := func(id string, at time.Time) *creditnote.CreditNote {
		return &creditnote.CreditNote{ID: id, InvoiceID: inv.ID, CustomerID: "cust_1", SubscriptionID: lo.ToPtr(testSubscriptionID),
			CreditNoteStatus: types.CreditNoteStatusFinalized, CreditNoteType: types.CreditNoteTypeAdjustment, Currency: "usd",
			TotalAmount: decimal.NewFromInt(60), FinalizedAt: lo.ToPtr(at), BaseModel: base,
			LineItems: []*creditnote.CreditNoteLineItem{{ID: id + "_line", InvoiceLineItemID: "l_pob", Amount: decimal.NewFromInt(60), BaseModel: base}}}
	}
	_, billing, store, _ := newTestService(ctx, t, testSources{invoices: []*invoice.Invoice{inv}})

	later, earlier := newCreditNote("cn_later", voidedAt), newCreditNote("cn_earlier", finalizedAt)
	require.NoError(t, handleCreditNote(ctx, billing, later))
	require.NoError(t, handleCreditNote(ctx, billing, earlier))
	earlier.CreditNoteStatus, earlier.VoidedAt = types.CreditNoteStatusVoided, lo.ToPtr(voidedAt)
	require.NoError(t, handleCreditNote(ctx, billing, earlier))

	want := map[string]map[types.JournalEventType][]string{
		earlier.ID: {
			types.JournalEventCreditNoteFinalized: {"debit deferred_revenue 60 pob_1", "credit accounts_receivable 60"},
			types.JournalEventCreditNoteVoided:    {"credit deferred_revenue 60 pob_1", "debit accounts_receivable 60"},
		},
		later.ID: {
			types.JournalEventCreditNoteFinalized: {"debit deferred_revenue 60 pob_1", "credit accounts_receivable 60"},
		},
	}
	for creditNoteID, wantByEvent := range want {
		entries, err := store.List(ctx, &journalRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter(), SourceEntityIDs: []string{creditNoteID}})
		require.NoError(t, err)
		require.Len(t, entries, len(wantByEvent))
		for _, e := range entries {
			require.ElementsMatch(t, wantByEvent[e.EventType()], lineSummary(e))
		}
	}
}

// 118 with 18 tax, 59 of it credited with 9 tax: voiding the invoice takes back both, so every account ends at zero.
func TestVoidOfACreditedInvoice(t *testing.T) {
	ctx := testutil.SetupContext()
	voidInvoice := func(books *testBooks) *invoice.Invoice {
		inv, err := books.invoices.Get(ctx, "inv_1")
		require.NoError(t, err)
		inv.InvoiceStatus, inv.VoidedAt, inv.UpdatedAt = types.InvoiceStatusVoided, lo.ToPtr(voidedAt), clock.Now()
		require.NoError(t, books.invoices.Update(ctx, inv))
		return inv
	}
	voidCreditNote := func(books *testBooks, at time.Time) {
		cn, err := books.creditNotes.Get(ctx, "cn_1")
		require.NoError(t, err)
		cn.CreditNoteStatus, cn.VoidedAt = types.CreditNoteStatusVoided, lo.ToPtr(at)
		require.NoError(t, handleCreditNote(ctx, books, cn))
	}

	tests := []struct {
		name               string
		void               func(books *testBooks)
		wantCreditVoidedOn string
	}{
		{name: "the invoice alone", wantCreditVoidedOn: "2026-11-05", void: func(books *testBooks) {
			require.NoError(t, books.Handle(ctx, billingsvc.InvoiceEvents(voidInvoice(books))))
		}},
		{name: "found by the daily run, though the credit note last changed a month ago", wantCreditVoidedOn: "2026-11-05", void: func(books *testBooks) {
			voidInvoice(books)
			require.NoError(t, books.Reconcile(ctx, clock.Now().AddDate(0, 0, -7), domainJournal.Scope{}))
		}},
		{name: "the invoice, then its credit note", wantCreditVoidedOn: "2026-11-05", void: func(books *testBooks) {
			require.NoError(t, books.Handle(ctx, billingsvc.InvoiceEvents(voidInvoice(books))))
			voidCreditNote(books, voidedAt.AddDate(0, 0, 3))
		}},
		{name: "the credit note, then its invoice", wantCreditVoidedOn: "2026-11-03", void: func(books *testBooks) {
			voidCreditNote(books, voidedAt.AddDate(0, 0, -2))
			require.NoError(t, books.Handle(ctx, billingsvc.InvoiceEvents(voidInvoice(books))))
		}},
		{name: "the invoice, then its draft credit note is finalized", wantCreditVoidedOn: "2026-11-08", void: func(books *testBooks) {
			require.NoError(t, books.Handle(ctx, billingsvc.InvoiceEvents(voidInvoice(books))))
			cn, err := books.creditNotes.Get(ctx, "cn_1")
			require.NoError(t, err)
			cn.FinalizedAt = lo.ToPtr(voidedAt.AddDate(0, 0, 3))
			require.NoError(t, handleCreditNote(ctx, books, cn))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := types.GetDefaultBaseModel(ctx)
			base.UpdatedAt = clock.Now().AddDate(0, -1, 0)
			tax := func(id string, of types.TaxRateEntityType, entityID string, amount int64) *taxapplied.TaxApplied {
				return &taxapplied.TaxApplied{ID: id, EntityType: of, EntityID: entityID, TaxBehavior: types.TaxBehaviorExclusive,
					TaxAmount: decimal.NewFromInt(amount), BaseModel: base}
			}
			_, books, store, _ := newTestService(ctx, t, testSources{
				taxes: []*taxapplied.TaxApplied{tax("ta_inv", types.TaxRateEntityTypeInvoice, "inv_1", 18), tax("ta_cn", types.TaxRateEntityTypeCreditNote, "cn_1", 9)},
				invoices: []*invoice.Invoice{{ID: "inv_1", CustomerID: "cust_1", SubscriptionID: lo.ToPtr(testSubscriptionID), Currency: "usd",
					InvoiceStatus: types.InvoiceStatusFinalized, Subtotal: decimal.NewFromInt(100), TotalTax: decimal.NewFromInt(18), Total: decimal.NewFromInt(118),
					FinalizedAt: lo.ToPtr(finalizedAt), BaseModel: base,
					LineItems: []*invoice.InvoiceLineItem{
						{ID: "l_pob", SubscriptionLineItemID: lo.ToPtr("sli_1"), PriceID: linePrice(lo.ToPtr("sli_1")), Amount: decimal.NewFromInt(60), BaseModel: base},
						{ID: "l_one_off", Amount: decimal.NewFromInt(40), BaseModel: base},
					}}},
				creditNotes: []*creditnote.CreditNote{{ID: "cn_1", InvoiceID: "inv_1", CustomerID: "cust_1", SubscriptionID: lo.ToPtr(testSubscriptionID),
					CreditNoteStatus: types.CreditNoteStatusFinalized, CreditNoteType: types.CreditNoteTypeAdjustment, Currency: "usd",
					TotalAmount: decimal.NewFromInt(59), FinalizedAt: lo.ToPtr(finalizedAt), BaseModel: base,
					LineItems: []*creditnote.CreditNoteLineItem{
						{ID: "cnl_pob", InvoiceLineItemID: "l_pob", Amount: decimal.NewFromInt(30), BaseModel: base},
						{ID: "cnl_one_off", InvoiceLineItemID: "l_one_off", Amount: decimal.NewFromInt(20), BaseModel: base},
					}}},
			})
			balances := func() map[types.LedgerAccountKey]string {
				saved, err := store.InMemoryStore.List(ctx, nil, nil, nil)
				require.NoError(t, err)
				nets := map[types.LedgerAccountKey]decimal.Decimal{}
				for _, e := range saved {
					for _, l := range e.Lines() {
						nets[l.Account()] = nets[l.Account()].Add(l.Net())
					}
				}
				return lo.MapValues(nets, func(net decimal.Decimal, _ types.LedgerAccountKey) string { return net.String() })
			}

			require.NoError(t, books.Reconcile(ctx, time.Time{}, domainJournal.Scope{}))
			require.Equal(t, map[types.LedgerAccountKey]string{
				types.LedgerAccountReceivable: "-59", types.LedgerAccountTaxPayable: "9", types.LedgerAccountDeferredRevenue: "30",
				types.LedgerAccountRevenue: "40", types.LedgerAccountContraRevenue: "-20",
			}, balances(), "before the void")

			tt.void(books)
			require.Equal(t, map[types.LedgerAccountKey]string{
				types.LedgerAccountReceivable: "0", types.LedgerAccountTaxPayable: "0", types.LedgerAccountDeferredRevenue: "0",
				types.LedgerAccountRevenue: "0", types.LedgerAccountContraRevenue: "0",
			}, balances())

			voids, err := store.List(ctx, &journalRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter(), EventTypes: []types.JournalEventType{types.JournalEventCreditNoteVoided}})
			require.NoError(t, err)
			require.Len(t, voids, 1)
			require.Equal(t, tt.wantCreditVoidedOn, voids[0].BusinessDate().Format(time.DateOnly))
		})
	}
}

func TestPostCreditNoteStandalone(t *testing.T) {
	ctx := testutil.SetupContext()
	base := types.GetDefaultBaseModel(ctx)
	inv := subscriptionInvoice(ctx, "inv_standalone", types.InvoiceTypeSubscription, 100, finalizedAt, finalizedAt, finalizedAt.AddDate(0, 1, 0))
	inv.SubscriptionID = lo.ToPtr("subs_standalone")
	inv.LineItems[0].ProductID = lo.ToPtr("prod_standalone")
	cn := &creditnote.CreditNote{ID: "cn_standalone", InvoiceID: inv.ID, CustomerID: "cust_1", SubscriptionID: lo.ToPtr("subs_standalone"),
		CreditNoteStatus: types.CreditNoteStatusFinalized, CreditNoteType: types.CreditNoteTypeAdjustment, Currency: "usd",
		TotalAmount: decimal.NewFromInt(10), FinalizedAt: lo.ToPtr(finalizedAt), BaseModel: base,
		LineItems: []*creditnote.CreditNoteLineItem{{ID: "cnl_standalone", InvoiceLineItemID: inv.LineItems[0].ID, Amount: decimal.NewFromInt(10), BaseModel: base}}}
	_, billing, store, _ := newTestService(ctx, t, testSources{invoices: []*invoice.Invoice{inv}})
	require.NoError(t, billing.subs.Create(ctx, &subscription.Subscription{ID: "subs_standalone", SubscriptionStatus: types.SubscriptionStatusActive, Timezone: "Asia/Kolkata", BaseModel: base}))

	require.NoError(t, billing.Handle(ctx, billingsvc.InvoiceEvents(inv)))
	require.NoError(t, handleCreditNote(ctx, billing, cn))
	invoiceEntries, err := store.List(ctx, &journalRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter(), SourceEntityIDs: []string{inv.ID}})
	require.NoError(t, err)
	require.Len(t, invoiceEntries, 1)
	require.ElementsMatch(t, []string{"debit accounts_receivable 100", "credit deferred_revenue 100 product=prod_standalone line=inv_standalone_line"}, lineSummary(invoiceEntries[0]))
	entries, err := store.List(ctx, &journalRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter(), SourceEntityIDs: []string{cn.ID}})
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.ElementsMatch(t, []string{"debit deferred_revenue 10 product=prod_standalone line=inv_standalone_line", "credit accounts_receivable 10"}, lineSummary(entries[0]))
}

// A one-off line has no deferred revenue, so its credit note and the void name its invoice line whatever else is deferred.
func TestPostCreditNoteOneOffLine(t *testing.T) {
	ctx := testutil.SetupContext()
	base := types.GetDefaultBaseModel(ctx)
	oneOff := &invoice.InvoiceLineItem{ID: "l_one_off", ProductID: lo.ToPtr("prod_1"), Amount: decimal.NewFromInt(50), BaseModel: base}
	pobLine := &invoice.InvoiceLineItem{ID: "l_pob", SubscriptionLineItemID: lo.ToPtr("sli_1"), PriceID: linePrice(lo.ToPtr("sli_1")), Amount: decimal.NewFromInt(100), BaseModel: base}

	tests := []struct {
		name           string
		subscriptionID *string
		total          int64
		lines          []*invoice.InvoiceLineItem
	}{
		{name: "the invoice's only line", total: 50, lines: []*invoice.InvoiceLineItem{oneOff}},
		{name: "beside a POB's deferred line", subscriptionID: lo.ToPtr(testSubscriptionID), total: 150, lines: []*invoice.InvoiceLineItem{pobLine, oneOff}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inv := &invoice.Invoice{ID: "inv_one_off", CustomerID: "cust_1", SubscriptionID: tt.subscriptionID, Currency: "usd", InvoiceStatus: types.InvoiceStatusFinalized,
				Subtotal: decimal.NewFromInt(tt.total), Total: decimal.NewFromInt(tt.total), FinalizedAt: lo.ToPtr(finalizedAt), BaseModel: base, LineItems: tt.lines}
			cn := &creditnote.CreditNote{ID: "cn_one_off", InvoiceID: inv.ID, CustomerID: "cust_1", SubscriptionID: tt.subscriptionID,
				CreditNoteStatus: types.CreditNoteStatusVoided, CreditNoteType: types.CreditNoteTypeAdjustment, Currency: "usd",
				TotalAmount: decimal.NewFromInt(20), FinalizedAt: lo.ToPtr(finalizedAt), VoidedAt: lo.ToPtr(voidedAt), BaseModel: base,
				LineItems: []*creditnote.CreditNoteLineItem{{ID: "cnl_one_off", InvoiceLineItemID: "l_one_off", Amount: decimal.NewFromInt(20), BaseModel: base}}}
			_, billing, store, _ := newTestService(ctx, t, testSources{invoices: []*invoice.Invoice{inv}})
			require.NoError(t, handleCreditNote(ctx, billing, cn))

			entries, err := store.List(ctx, &journalRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter(), SourceEntityIDs: []string{cn.ID}})
			require.NoError(t, err)
			require.Len(t, entries, 2)
			byType := lo.KeyBy(entries, func(e *domainJournal.Entry) types.JournalEventType { return e.EventType() })
			require.ElementsMatch(t, []string{"debit contra_revenue 20 product=prod_1 line=l_one_off", "credit accounts_receivable 20"},
				lineSummary(byType[types.JournalEventCreditNoteFinalized]))
			require.ElementsMatch(t, []string{"credit contra_revenue 20 product=prod_1 line=l_one_off", "debit accounts_receivable 20"},
				lineSummary(byType[types.JournalEventCreditNoteVoided]))
		})
	}
}

func requireReversal(t *testing.T, saved []*domainJournal.Entry, reverse, original types.JournalEventType) {
	byType := lo.KeyBy(saved, func(e *domainJournal.Entry) types.JournalEventType { return e.EventType() })
	if r, ok := byType[reverse]; ok {
		require.Equal(t, byType[original].ID(), r.ReversalOf())
	}
}

type testSources struct {
	taxes       []*taxapplied.TaxApplied
	invoices    []*invoice.Invoice
	creditNotes []*creditnote.CreditNote
	payments    []*payment.Payment
	refunds     []*refund.Refund
	pob1        *domainPOB.PerformanceObligation
	pobs        []*domainPOB.PerformanceObligation
	prices      []*price.Price
}

func testPOB1(amount decimal.Decimal, end time.Time) *domainPOB.PerformanceObligation {
	return domainPOB.NewBuilder(nil).WithID("pob_1").WithContractID("contract_1").WithProductID("prod_1").
		WithRecognitionMethod(types.RecognitionMethodStraightLine).WithAmortizationMethod(types.AmortizationPeriodEven).
		WithAllocatedAmount(amount).WithServiceStart(inIST(time.January, 1)).WithServiceEnd(lo.ToPtr(end)).
		WithPOBStatus(types.PerformanceObligationStatusActive).WithStatus(types.StatusPublished).Build()
}

func linePrice(sli *string) *string {
	if sli == nil {
		return nil
	}
	return lo.ToPtr("price_" + *sli)
}

type testBooks struct {
	AccountingService
	billing     billingsvc.BillingAccountingService
	revenue     *revenueStub
	subs        subscription.Repository
	invoices    invoice.Repository
	creditNotes creditnote.Repository
	payments    payment.Repository
	refunds     refund.Repository
}

func newTestService(ctx context.Context, t *testing.T, src testSources) (journalsvc.JournalService, *testBooks, *testutil.InMemoryJournalStore, AccountingService) {
	periodStore := testutil.NewInMemoryAccountingPeriodStore()
	store := testutil.NewInMemoryJournalStore(periodStore)
	periods := accountingperiodsvc.NewAccountingPeriodService(periodStore)
	contracts := testutil.NewInMemoryContractStore()
	pobs := testutil.NewInMemoryPOBStore(contracts)
	subs := testutil.NewInMemorySubscriptionStore()
	customers := testutil.NewInMemoryCustomerStore()

	ist := "Asia/Kolkata"
	require.NoError(t, subs.Create(ctx, &subscription.Subscription{ID: testSubscriptionID, SubscriptionStatus: types.SubscriptionStatusActive, Timezone: ist, BaseModel: types.GetDefaultBaseModel(ctx)}))
	require.NoError(t, subs.Create(ctx, &subscription.Subscription{ID: "subs_cancelled", SubscriptionStatus: types.SubscriptionStatusCancelled, Timezone: ist, BaseModel: types.GetDefaultBaseModel(ctx)}))
	require.NoError(t, customers.Create(ctx, &customer.Customer{ID: "cust_1", Timezone: ist, BaseModel: types.GetDefaultBaseModel(ctx)}))
	c := domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID("contract_1").WithCustomerID("cust_1").WithCurrency("usd").
		WithContractStatus(types.ContractStatusActive).WithStatus(types.StatusPublished).Build()
	require.NoError(t, contracts.CreateWithAssociation(ctx, c, domainContract.NewAssociationBuilder(nil).
		WithID("contract_assoc_1").WithEntityType(types.RevRecEntityTypeSubscription).WithEntityID(testSubscriptionID).WithStatus(types.StatusPublished).Build()))
	// The contract's second subscription is cancelled.
	require.NoError(t, contracts.CreateAssociation(ctx, domainContract.NewAssociationBuilder(nil).
		WithID("contract_assoc_2").WithContractID("contract_1").WithEntityType(types.RevRecEntityTypeSubscription).WithEntityID("subs_cancelled").WithStatus(types.StatusPublished).Build()))
	prices := testutil.NewInMemoryPriceStore()
	require.NoError(t, prices.Create(ctx, &price.Price{ID: "price_sli_1", ProductID: "prod_1", Type: types.PRICE_TYPE_FIXED,
		BillingPeriod: types.BILLING_PERIOD_MONTHLY, BaseModel: types.GetDefaultBaseModel(ctx)}))
	pob1 := src.pob1
	if pob1 == nil {
		pob1 = testPOB1(decimal.NewFromInt(1200), inIST(time.January, 1).AddDate(1, 0, 0))
	}
	require.NoError(t, pobs.Create(ctx, pob1))
	for _, p := range src.pobs {
		require.NoError(t, pobs.Create(ctx, p))
	}
	for _, pr := range src.prices {
		require.NoError(t, prices.Create(ctx, pr))
	}

	taxes := testutil.NewInMemoryTaxAppliedStore()
	for _, ta := range src.taxes {
		require.NoError(t, taxes.Create(ctx, ta))
	}
	invoices := testutil.NewInMemoryInvoiceStore()
	for _, inv := range src.invoices {
		require.NoError(t, invoices.CreateWithLineItems(ctx, inv))
	}
	creditNotes := testutil.NewInMemoryCreditNoteStore()
	for _, cn := range src.creditNotes {
		require.NoError(t, creditNotes.CreateWithLineItems(ctx, cn))
	}
	payments := testutil.NewInMemoryPaymentStore()
	for _, p := range src.payments {
		require.NoError(t, payments.Create(ctx, p))
	}
	refunds := testutil.NewInMemoryRefundStore()
	for _, r := range src.refunds {
		require.NoError(t, refunds.Create(ctx, r))
	}

	settingsStore := testutil.NewInMemorySettingsStore()
	journal := journalsvc.NewJournalService(store, periods)
	pobService := pobsvc.NewPerformanceObligationService(pobs, contracts, subs, invoices, creditNotes, taxes, prices, settingsStore, journal)
	billing := billingsvc.NewBillingAccountingService(invoices, creditNotes, payments, refunds, taxes, activeByDefault{subs}, customers, contracts, pobService)
	revenue := &revenueStub{}
	accounting := NewAccountingService(testutil.NewMockPostgresClient(nil), journal, billing, revenue)
	return journal, &testBooks{AccountingService: accounting, billing: billing, revenue: revenue, subs: subs, invoices: invoices, creditNotes: creditNotes, payments: payments, refunds: refunds}, store, accounting
}

func (b *testBooks) Handle(ctx context.Context, events []domainAccounting.Event) error {
	return b.HandleEvents(ctx, HandleEventsRequest{Events: events})
}

// Reconcile is a recognition run for the scope, or for the environment when the scope is empty.
func (b *testBooks) Reconcile(ctx context.Context, since time.Time, scope domainJournal.Scope) error {
	if scope.IsEmpty() {
		scope.EnvironmentID = types.GetEnvironmentID(ctx)
	}
	events, err := b.billing.EventsSince(ctx, since, scope)
	if err != nil {
		return err
	}
	return b.HandleEvents(ctx, HandleEventsRequest{Events: events, Scope: scope, Since: since})
}

// activeByDefault lists only active subscriptions unless told otherwise, as the real repository does.
type activeByDefault struct{ subscription.Repository }

func (r activeByDefault) List(ctx context.Context, f *types.SubscriptionFilter) ([]*subscription.Subscription, error) {
	if len(f.SubscriptionStatus) == 0 {
		f.SubscriptionStatus = []types.SubscriptionStatus{types.SubscriptionStatusActive}
	}
	return r.Repository.List(ctx, f)
}

func handleCreditNote(ctx context.Context, books *testBooks, cn *creditnote.CreditNote) error {
	if _, err := books.creditNotes.Get(ctx, cn.ID); err != nil {
		if err := books.creditNotes.CreateWithLineItems(ctx, cn); err != nil {
			return err
		}
	} else if err := books.creditNotes.Update(ctx, cn); err != nil {
		return err
	}
	return books.Handle(ctx, billingsvc.CreditNoteEvents(cn))
}

func (b *testBooks) PostPayment(ctx context.Context, p *payment.Payment) error {
	if _, err := b.payments.Get(ctx, p.ID); err != nil {
		if err := b.payments.Create(ctx, p); err != nil {
			return err
		}
	} else if err := b.payments.Update(ctx, p); err != nil {
		return err
	}
	return b.Handle(ctx, billingsvc.PaymentEvents(p))
}

func (b *testBooks) PostRefund(ctx context.Context, r *refund.Refund) error {
	if _, err := b.refunds.Get(ctx, r.ID); err != nil {
		if err := b.refunds.Create(ctx, r); err != nil {
			return err
		}
	} else if err := b.refunds.Update(ctx, r); err != nil {
		return err
	}
	return b.Handle(ctx, billingsvc.RefundEvents(r))
}

func lineSummary(e *domainJournal.Entry) []string {
	summaries := make([]string, 0, len(e.Lines()))
	for _, l := range e.Lines() {
		summary := strings.TrimSpace(fmt.Sprintf("%s %s %s %s", l.Direction(), l.Account(), l.Amount(), l.POBID()))
		if l.ProductID() != "" {
			summary += " product=" + l.ProductID()
		}
		if l.InvoiceLineItemID() != "" {
			summary += " line=" + l.InvoiceLineItemID()
		}
		summaries = append(summaries, summary)
	}
	return summaries
}

func inIST(m time.Month, day int) time.Time {
	ist, _ := time.LoadLocation("Asia/Kolkata")
	return time.Date(2026, m, day, 0, 0, 0, 0, ist)
}

func subscriptionInvoice(ctx context.Context, id string, invoiceType types.InvoiceType, amount int64, finalizedAt, periodStart, periodEnd time.Time) *invoice.Invoice {
	return &invoice.Invoice{ID: id, CustomerID: "cust_1", SubscriptionID: lo.ToPtr(testSubscriptionID), InvoiceType: invoiceType,
		InvoiceStatus: types.InvoiceStatusFinalized, Currency: "usd", Subtotal: decimal.NewFromInt(amount), Total: decimal.NewFromInt(amount),
		FinalizedAt: lo.ToPtr(finalizedAt), EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
		LineItems: []*invoice.InvoiceLineItem{{ID: id + "_line", SubscriptionLineItemID: lo.ToPtr("sli_1"), PriceID: linePrice(lo.ToPtr("sli_1")), Amount: decimal.NewFromInt(amount),
			PeriodStart: lo.ToPtr(periodStart), PeriodEnd: lo.ToPtr(periodEnd), EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)}}}
}

const testSubscriptionID = "subs_1"

var (
	finalizedAt = time.Date(2026, 10, 31, 20, 0, 0, 0, time.UTC) // Nov 1 in IST
	voidedAt    = time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
)

func TestGetJournalEntries(t *testing.T) {
	ctx := testutil.SetupContext()
	svc, _ := postLifecycle(ctx, t)

	tests := []struct {
		name      string
		filter    *journalRepo.Filter
		wantCount int
	}{
		{name: "all", filter: journalRepo.NewFilter(), wantCount: 4},
		{name: "by event type", filter: &journalRepo.Filter{EventTypes: []types.JournalEventType{types.JournalEventPaymentSucceeded}}, wantCount: 1},
		{name: "by account", filter: &journalRepo.Filter{Accounts: []types.LedgerAccountKey{types.LedgerAccountDeferredRevenue}}, wantCount: 2},
		{name: "by POB", filter: &journalRepo.Filter{POBIDs: []string{"pob_1"}}, wantCount: 2},
		{name: "by source", filter: &journalRepo.Filter{SourceEntityType: types.RevRecEntityTypeInvoice, SourceEntityIDs: []string{"inv_1"}}, wantCount: 2},
		{name: "by contract", filter: &journalRepo.Filter{ContractIDs: []string{"contract_1"}}, wantCount: 4},
		{name: "by other customer", filter: &journalRepo.Filter{CustomerIDs: []string{"cust_2"}}, wantCount: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := svc.GetJournalEntries(ctx, tt.filter)
			require.NoError(t, err)
			require.Len(t, resp.Items, tt.wantCount)
		})
	}

	t.Run("get with lines", func(t *testing.T) {
		list, err := svc.GetJournalEntries(ctx, &journalRepo.Filter{EventTypes: []types.JournalEventType{types.JournalEventInvoiceVoided}})
		require.NoError(t, err)
		require.Len(t, list.Items, 1)

		got, err := svc.GetJournalEntry(ctx, list.Items[0].ID)
		require.NoError(t, err)
		require.Len(t, got.Lines, 2)
		require.NotEmpty(t, got.ReversalOf)

		_, err = svc.GetJournalEntry(ctx, "je_missing")
		require.True(t, ierr.IsNotFound(err))
	})
}
