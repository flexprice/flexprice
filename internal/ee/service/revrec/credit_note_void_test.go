package revrec

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/creditnote"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func accountBalances(t *testing.T, ctx context.Context, store *testutil.InMemoryJournalStore) map[types.LedgerAccountKey]string {
	entries, err := store.InMemoryStore.List(ctx, nil, nil, nil)
	require.NoError(t, err)
	sums := map[types.LedgerAccountKey]decimal.Decimal{
		types.LedgerAccountReceivable:         decimal.Zero,
		types.LedgerAccountDeferredRevenue:    decimal.Zero,
		types.LedgerAccountUnbilledReceivable: decimal.Zero,
		types.LedgerAccountRevenue:            decimal.Zero,
		types.LedgerAccountContraRevenue:      decimal.Zero,
	}
	for _, e := range entries {
		for _, l := range e.Lines() {
			sums[l.Account()] = sums[l.Account()].Add(l.Account().NormalBalance(l.Net()))
		}
	}
	return lo.MapValues(sums, func(v decimal.Decimal, _ types.LedgerAccountKey) string { return v.String() })
}

func TestStandaloneCreditNoteDeferredFirst(t *testing.T) {
	jan1 := inIST(time.January, 1)
	feb1 := inIST(time.February, 1).Add(2 * time.Hour)
	feb5 := inIST(time.February, 5)
	mar10 := inIST(time.March, 10)
	nextJan1 := jan1.AddDate(1, 0, 0).Add(2 * time.Hour)

	tests := []struct {
		name     string
		cnAmount int64
		voidCN   bool
		// voidAt is when voidCN voids it, after a run in between; zero voids on Mar 10 with no run between.
		voidAt time.Time
		// unposted leaves the credit note without its entry, as when its post fails after commit.
		unposted bool
		// voidedDraft voids the credit note before it is finalized, so it posts nothing.
		voidedDraft bool
		// asOf is the last run's time; zero runs through year-end.
		asOf         time.Time
		wantBalances map[types.LedgerAccountKey]string
	}{
		{
			name:        "a draft voided before finalization posts nothing and leaves full recognition",
			cnAmount:    120,
			voidedDraft: true,
			wantBalances: map[types.LedgerAccountKey]string{
				types.LedgerAccountReceivable:         "120",
				types.LedgerAccountDeferredRevenue:    "0",
				types.LedgerAccountUnbilledReceivable: "0",
				types.LedgerAccountRevenue:            "120",
				types.LedgerAccountContraRevenue:      "0",
			},
		},
		{
			name:     "partial credit note with sufficient deferred reduces deferred and future recognition",
			cnAmount: 50,
			wantBalances: map[types.LedgerAccountKey]string{
				types.LedgerAccountReceivable:         "70",
				types.LedgerAccountDeferredRevenue:    "0",
				types.LedgerAccountUnbilledReceivable: "0",
				types.LedgerAccountRevenue:            "70",
				types.LedgerAccountContraRevenue:      "0",
			},
		},
		{
			name:     "a credit note whose post failed is posted by the billing reconcile before recognition",
			cnAmount: 50,
			unposted: true,
			wantBalances: map[types.LedgerAccountKey]string{
				types.LedgerAccountReceivable:         "70",
				types.LedgerAccountDeferredRevenue:    "0",
				types.LedgerAccountUnbilledReceivable: "0",
				types.LedgerAccountRevenue:            "70",
				types.LedgerAccountContraRevenue:      "0",
			},
		},
		{
			name:     "full credit note after Jan recognized overflows earned portion to contra_revenue",
			cnAmount: 120,
			wantBalances: map[types.LedgerAccountKey]string{
				types.LedgerAccountReceivable:         "0",
				types.LedgerAccountDeferredRevenue:    "0",
				types.LedgerAccountUnbilledReceivable: "0",
				types.LedgerAccountRevenue:            "10",
				types.LedgerAccountContraRevenue:      "10",
			},
		},
		{
			name:     "a full credit note finalized today drops the open month's preview at once",
			cnAmount: 120,
			asOf:     feb5.Add(2 * time.Hour),
			wantBalances: map[types.LedgerAccountKey]string{
				types.LedgerAccountReceivable:         "0",
				types.LedgerAccountDeferredRevenue:    "0",
				types.LedgerAccountUnbilledReceivable: "0",
				types.LedgerAccountRevenue:            "10",
				types.LedgerAccountContraRevenue:      "10",
			},
		},
		{
			name:     "a credit note finalized and voided the same day restores the open month's preview at once",
			cnAmount: 120,
			voidCN:   true,
			voidAt:   feb5.Add(3 * time.Hour),
			asOf:     feb5.Add(4 * time.Hour),
			wantBalances: map[types.LedgerAccountKey]string{
				types.LedgerAccountReceivable:         "120",
				types.LedgerAccountDeferredRevenue:    "108.57",
				types.LedgerAccountUnbilledReceivable: "0",
				types.LedgerAccountRevenue:            "11.43",
				types.LedgerAccountContraRevenue:      "0",
			},
		},
		{
			name:     "voided credit note restores deferred and full recognition",
			cnAmount: 120,
			voidCN:   true,
			wantBalances: map[types.LedgerAccountKey]string{
				types.LedgerAccountReceivable:         "120",
				types.LedgerAccountDeferredRevenue:    "0",
				types.LedgerAccountUnbilledReceivable: "0",
				types.LedgerAccountRevenue:            "120",
				types.LedgerAccountContraRevenue:      "0",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			base := types.GetDefaultBaseModel(ctx)
			inv := subscriptionInvoice(ctx, "inv_sa", types.InvoiceTypeSubscription, 120, jan1, jan1, jan1.AddDate(1, 0, 0))
			inv.SubscriptionID = lo.ToPtr("subs_standalone")
			inv.LineItems[0].SubscriptionLineItemID = lo.ToPtr("sli_standalone")

			st := newTestStack(t, ctx, testSources{invoices: []*invoice.Invoice{inv}})
			// The standalone cust_1 invoice and credit note balances, without contract_1's entries.
			standaloneBalances := func() map[types.LedgerAccountKey]string {
				entries, err := st.store.InMemoryStore.List(ctx, nil, nil, nil)
				require.NoError(t, err)
				sums := map[types.LedgerAccountKey]decimal.Decimal{
					types.LedgerAccountReceivable:         decimal.Zero,
					types.LedgerAccountDeferredRevenue:    decimal.Zero,
					types.LedgerAccountUnbilledReceivable: decimal.Zero,
					types.LedgerAccountRevenue:            decimal.Zero,
					types.LedgerAccountContraRevenue:      decimal.Zero,
				}
				for _, e := range entries {
					if e.ContractID() != "" {
						continue
					}
					for _, l := range e.Lines() {
						sums[l.Account()] = sums[l.Account()].Add(l.Account().NormalBalance(l.Net()))
					}
				}
				return lo.MapValues(sums, func(v decimal.Decimal, _ types.LedgerAccountKey) string { return v.String() })
			}
			require.NoError(t, st.subs.Create(ctx, &subscription.Subscription{SubscriptionStatus: types.SubscriptionStatusActive, ID: "subs_standalone", Timezone: "Asia/Kolkata", BaseModel: base}))
			require.NoError(t, st.billing.PostInvoice(ctx, inv))

			// Recognize January ($10).
			require.NoError(t, st.svc.recognizeEnvironment(ctx, RecognitionRunRequest{AsOf: feb1, Scope: domainJournal.Scope{CustomerID: "cust_1"}}, nil, &progress{}))

			cn := &creditnote.CreditNote{
				ID: "cn_1", InvoiceID: inv.ID, CustomerID: "cust_1", SubscriptionID: lo.ToPtr("subs_standalone"),
				CreditNoteStatus: types.CreditNoteStatusFinalized, CreditNoteType: types.CreditNoteTypeAdjustment,
				Currency: "usd", TotalAmount: decimal.NewFromInt(tt.cnAmount), FinalizedAt: lo.ToPtr(feb5), BaseModel: base,
				LineItems: []*creditnote.CreditNoteLineItem{{ID: "cnl_1", InvoiceLineItemID: inv.LineItems[0].ID, Amount: decimal.NewFromInt(tt.cnAmount), BaseModel: base}},
			}
			if tt.voidedDraft {
				cn.CreditNoteStatus, cn.FinalizedAt, cn.VoidedAt = types.CreditNoteStatusVoided, nil, lo.ToPtr(feb5)
			}
			cnRepo := st.svc.recognizers[1].(*invoiceRecognizer).creditNoteRepo
			require.NoError(t, cnRepo.CreateWithLineItems(ctx, cn))
			if !tt.unposted {
				require.NoError(t, st.billing.PostCreditNote(ctx, cn))
			}

			if tt.voidCN {
				voidAt := mar10
				if !tt.voidAt.IsZero() {
					// A run after the credit note drops the open month's preview; the void must bring it back.
					require.NoError(t, st.svc.recognizeEnvironment(ctx, RecognitionRunRequest{AsOf: feb5.Add(time.Hour), Scope: domainJournal.Scope{CustomerID: "cust_1"}}, nil, &progress{}))
					require.Equal(t, "10", standaloneBalances()[types.LedgerAccountRevenue])
					voidAt = tt.voidAt
				}
				cn.CreditNoteStatus = types.CreditNoteStatusVoided
				cn.VoidedAt = lo.ToPtr(voidAt)
				require.NoError(t, cnRepo.Update(ctx, cn))
				require.NoError(t, st.billing.PostCreditNote(ctx, cn))
			}

			if tt.unposted {
				require.NoError(t, st.billing.Reconcile(ctx, time.Time{}, domainJournal.Scope{CustomerID: "cust_1"}))
			}

			// Recognize through year-end, or as of the row's time.
			asOf := lo.Ternary(tt.asOf.IsZero(), nextJan1, tt.asOf)
			require.NoError(t, st.svc.recognizeEnvironment(ctx, RecognitionRunRequest{AsOf: asOf, Scope: domainJournal.Scope{CustomerID: "cust_1"}}, nil, &progress{}))

			require.Equal(t, tt.wantBalances, standaloneBalances())
		})
	}
}

func TestStandaloneInvoiceVoid(t *testing.T) {
	jan1 := inIST(time.January, 1)
	jan15 := inIST(time.January, 15)
	feb1 := inIST(time.February, 1).Add(2 * time.Hour)
	feb5 := inIST(time.February, 5)
	mar1 := inIST(time.March, 1).Add(2 * time.Hour)

	feb10 := inIST(time.February, 10)

	tests := []struct {
		name string
		// firstRunAt runs recognition before the void; zero runs none.
		firstRunAt time.Time
		voidAt     time.Time
		asOf       time.Time
	}{
		{name: "voided before any recognition zeroes all accounts", voidAt: jan15, asOf: feb1},
		{name: "voided after January recognition reverses revenue with no unbilled", firstRunAt: feb1, voidAt: feb5, asOf: mar1},
		{name: "voided today: the open month's preview reverses at once", firstRunAt: feb10.Add(10 * time.Hour), voidAt: feb10.Add(12 * time.Hour), asOf: feb10.Add(14 * time.Hour)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			base := types.GetDefaultBaseModel(ctx)
			inv := subscriptionInvoice(ctx, "inv_sa_void", types.InvoiceTypeSubscription, 120, jan1, jan1, jan1.AddDate(1, 0, 0))
			inv.SubscriptionID = lo.ToPtr("subs_standalone")
			inv.LineItems[0].SubscriptionLineItemID = lo.ToPtr("sli_standalone")

			st := newTestStack(t, ctx, testSources{invoices: []*invoice.Invoice{inv}})
			require.NoError(t, st.subs.Create(ctx, &subscription.Subscription{SubscriptionStatus: types.SubscriptionStatusActive, ID: "subs_standalone", Timezone: "Asia/Kolkata", BaseModel: base}))
			require.NoError(t, st.billing.PostInvoice(ctx, inv))

			if !tt.firstRunAt.IsZero() {
				require.NoError(t, st.svc.recognizeEnvironment(ctx, RecognitionRunRequest{AsOf: tt.firstRunAt, Scope: domainJournal.Scope{CustomerID: "cust_1"}}, nil, &progress{}))
			}

			inv.InvoiceStatus = types.InvoiceStatusVoided
			inv.VoidedAt = lo.ToPtr(tt.voidAt)
			require.NoError(t, st.invoices.Update(ctx, inv))
			require.NoError(t, st.billing.PostInvoice(ctx, inv))
			require.NoError(t, st.svc.recognizeEnvironment(ctx, RecognitionRunRequest{AsOf: tt.asOf, Scope: domainJournal.Scope{CustomerID: "cust_1"}}, nil, &progress{}))

			entries, err := st.store.InMemoryStore.List(ctx, nil, nil, nil)
			require.NoError(t, err)
			sums := map[types.LedgerAccountKey]decimal.Decimal{
				types.LedgerAccountReceivable:         decimal.Zero,
				types.LedgerAccountDeferredRevenue:    decimal.Zero,
				types.LedgerAccountUnbilledReceivable: decimal.Zero,
				types.LedgerAccountRevenue:            decimal.Zero,
			}
			for _, e := range entries {
				if e.ContractID() != "" {
					continue
				}
				for _, l := range e.Lines() {
					sums[l.Account()] = sums[l.Account()].Add(l.Account().NormalBalance(l.Net()))
				}
			}
			for acct, bal := range sums {
				require.True(t, bal.IsZero(), "account %s should be 0, got %s", acct, bal)
			}
		})
	}
}

// TestStandaloneRecognitionPerLine: outside a contract each subscription line of an invoice earns on its own, and a
// credit note is split by the credited line's own deferred balance. An invoice finalized before journal lines named
// their invoice line stays one group.
func TestStandaloneRecognitionPerLine(t *testing.T) {
	type line struct {
		amount float64
		// from and months are the service period: months whole months from the first of from.
		from   time.Month
		months int
	}
	type credit struct {
		line   int
		amount int64
		on     time.Time
	}
	every := func(v string) string { return strings.TrimSpace(strings.Repeat(v+" ", 12)) }
	then := func(first string) string { return first + strings.Repeat(" 0", 12-len(strings.Fields(first))) }
	a1a2 := []line{{amount: 1200, from: time.January, months: 12}, {amount: 300, from: time.January, months: 3}}

	tests := []struct {
		name    string
		lines   []line
		credits []credit
		voidOn  time.Time
		// legacy posts the finalize entry as it was before journal lines named their invoice line.
		legacy bool
		// wantRevenue is each line's revenue for January to December; the key "" is lines with no invoice line.
		wantRevenue map[string]string
		wantTotal   string
		wantContra  string
	}{
		{
			name:        "one subscription line earns what it did",
			lines:       []line{{amount: 120, from: time.January, months: 12}},
			wantRevenue: map[string]string{"line_0": every("10")},
			wantTotal:   "120", wantContra: "0",
		},
		{
			name:        "an annual line and a January line each earn over their own period",
			lines:       []line{{amount: 1200, from: time.January, months: 12}, {amount: 100, from: time.January, months: 1}},
			wantRevenue: map[string]string{"line_0": every("100"), "line_1": then("100")},
			wantTotal:   "1300", wantContra: "0",
		},
		{
			name:  "two lines of 100 a year each round their own running total",
			lines: []line{{amount: 100, from: time.January, months: 12}, {amount: 100, from: time.January, months: 12}},
			wantRevenue: map[string]string{
				"line_0": "8.33 8.34 8.33 8.33 8.34 8.33 8.33 8.34 8.33 8.33 8.34 8.33",
				"line_1": "8.33 8.34 8.33 8.33 8.34 8.33 8.33 8.34 8.33 8.33 8.34 8.33",
			},
			wantTotal: "200", wantContra: "0",
		},
		{
			name:  "three lines of 100 a year add to 24.99, 25.02, 24.99 a month",
			lines: []line{{amount: 100, from: time.January, months: 12}, {amount: 100, from: time.January, months: 12}, {amount: 100, from: time.January, months: 12}},
			wantRevenue: map[string]string{
				"line_0": "8.33 8.34 8.33 8.33 8.34 8.33 8.33 8.34 8.33 8.33 8.34 8.33",
				"line_1": "8.33 8.34 8.33 8.33 8.34 8.33 8.33 8.34 8.33 8.33 8.34 8.33",
				"line_2": "8.33 8.34 8.33 8.33 8.34 8.33 8.33 8.34 8.33 8.33 8.34 8.33",
			},
			wantTotal: "300", wantContra: "0",
		},
		{
			name:        "lines holding part of a cent end at their exact amounts",
			lines:       []line{{amount: 10.005, from: time.January, months: 1}, {amount: 10.005, from: time.January, months: 3}},
			wantRevenue: map[string]string{"line_0": then("10.005"), "line_1": then("3.34 3.33 3.335")},
			wantTotal:   "20.01", wantContra: "0",
		},
		{
			name:        "a credit lowers only its own line, and one on a fully earned line is contra revenue",
			lines:       a1a2,
			credits:     []credit{{line: 0, amount: 600, on: inIST(time.January, 20)}, {line: 1, amount: 100, on: inIST(time.May, 5)}},
			wantRevenue: map[string]string{"line_0": every("50"), "line_1": then("100 100 100")},
			wantTotal:   "900", wantContra: "100",
		},
		{
			name:        "a credit above its line's unearned amount takes the rest to contra revenue",
			lines:       a1a2,
			credits:     []credit{{line: 1, amount: 200, on: inIST(time.March, 20)}},
			wantRevenue: map[string]string{"line_0": every("100"), "line_1": then("100 100")},
			wantTotal:   "1400", wantContra: "100",
		},
		{
			name:        "a swap of -100 and +100 in January posts both lines",
			lines:       []line{{amount: -100, from: time.January, months: 1}, {amount: 100, from: time.January, months: 1}},
			wantRevenue: map[string]string{"line_0": then("-100"), "line_1": then("100")},
			wantTotal:   "0", wantContra: "0",
		},
		{
			name:        "a void in February reverses each line's January",
			lines:       []line{{amount: 1200, from: time.January, months: 12}, {amount: 100, from: time.January, months: 1}},
			voidOn:      inIST(time.February, 10),
			wantRevenue: map[string]string{"line_0": then("100 -100"), "line_1": then("100 -100")},
			wantTotal:   "0", wantContra: "0",
		},
		{
			name:        "a negative March line does not hold back the other line's March",
			lines:       []line{{amount: 300, from: time.January, months: 3}, {amount: -100, from: time.March, months: 1}},
			wantRevenue: map[string]string{"line_0": then("100 100 100"), "line_1": then("0 0 -100")},
			wantTotal:   "200", wantContra: "0",
		},
		{
			name:        "an invoice finalized before the change keeps one group, the invoice-wide credit split and no invoice line",
			lines:       a1a2,
			credits:     []credit{{line: 0, amount: 600, on: inIST(time.January, 20)}, {line: 1, amount: 100, on: inIST(time.May, 5)}},
			legacy:      true,
			wantRevenue: map[string]string{"": "120 120 120 60 6.67 53.33 53.33 53.34 53.33 53.33 53.34 53.33"},
			wantTotal:   "800", wantContra: "0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			base := types.GetDefaultBaseModel(ctx)
			jan1 := inIST(time.January, 1)
			inv := subscriptionInvoice(ctx, "inv_lines", types.InvoiceTypeSubscription, 0, jan1, jan1, jan1)
			inv.SubscriptionID = lo.ToPtr("subs_standalone")
			inv.LineItems = nil
			for i, l := range tt.lines {
				inv.Subtotal, inv.Total = inv.Subtotal.Add(decimal.NewFromFloat(l.amount)), inv.Total.Add(decimal.NewFromFloat(l.amount))
				inv.LineItems = append(inv.LineItems, &invoice.InvoiceLineItem{
					ID: fmt.Sprintf("line_%d", i), SubscriptionLineItemID: lo.ToPtr(fmt.Sprintf("sli_%d", i)), ProductID: lo.ToPtr(fmt.Sprintf("prod_%d", i)),
					Amount: decimal.NewFromFloat(l.amount), PeriodStart: lo.ToPtr(inIST(l.from, 1)), PeriodEnd: lo.ToPtr(inIST(l.from, 1).AddDate(0, l.months, 0)),
					EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: base,
				})
			}

			st := newTestStack(t, ctx, testSources{invoices: []*invoice.Invoice{inv}})
			require.NoError(t, st.subs.Create(ctx, &subscription.Subscription{SubscriptionStatus: types.SubscriptionStatusActive, ID: "subs_standalone", Timezone: "Asia/Kolkata", BaseModel: base}))
			if tt.legacy {
				_, err := st.journal.Post(ctx, domainJournal.NewBuilder(nil).
					WithEventType(types.JournalEventInvoiceFinalized).WithSource(types.RevRecEntityTypeInvoice, inv.ID).
					WithBusinessDate(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)).WithCustomerID(inv.CustomerID).WithCurrency(inv.Currency).
					WithEntryStatus(types.JournalEntryStatusDraft).
					WithLines(domainJournal.LinesFrom([]domainJournal.Posting{
						{Account: types.LedgerAccountReceivable, Amount: inv.Total.Neg()},
						{Account: types.LedgerAccountDeferredRevenue, Amount: inv.Total},
					})).Build())
				require.NoError(t, err)
			}
			require.NoError(t, st.billing.PostInvoice(ctx, inv))

			cnRepo := st.svc.recognizers[1].(*invoiceRecognizer).creditNoteRepo
			credits := tt.credits
			voidOn := tt.voidOn
			run := func(asOf time.Time) {
				for len(credits) > 0 && credits[0].on.Before(asOf) {
					c := credits[0]
					credits = credits[1:]
					id := fmt.Sprintf("cn_%d", len(credits))
					cn := &creditnote.CreditNote{
						ID: id, InvoiceID: inv.ID, CustomerID: "cust_1", SubscriptionID: inv.SubscriptionID,
						CreditNoteStatus: types.CreditNoteStatusFinalized, CreditNoteType: types.CreditNoteTypeAdjustment,
						Currency: "usd", TotalAmount: decimal.NewFromInt(c.amount), FinalizedAt: lo.ToPtr(c.on), BaseModel: base,
						LineItems: []*creditnote.CreditNoteLineItem{{ID: id + "_line", InvoiceLineItemID: inv.LineItems[c.line].ID, Amount: decimal.NewFromInt(c.amount), BaseModel: base}},
					}
					require.NoError(t, cnRepo.CreateWithLineItems(ctx, cn))
					require.NoError(t, st.billing.PostCreditNote(ctx, cn))
				}
				if !voidOn.IsZero() && voidOn.Before(asOf) {
					inv.InvoiceStatus, inv.VoidedAt = types.InvoiceStatusVoided, lo.ToPtr(voidOn)
					voidOn = time.Time{}
					require.NoError(t, st.invoices.Update(ctx, inv))
					require.NoError(t, st.billing.PostInvoice(ctx, inv))
				}
				require.NoError(t, st.svc.recognizeEnvironment(ctx, RecognitionRunRequest{AsOf: asOf, Scope: domainJournal.Scope{CustomerID: "cust_1"}}, nil, &progress{}))
			}
			for m := time.February; m <= time.December; m++ {
				run(inIST(m, 1).Add(2 * time.Hour))
			}
			yearEnd := jan1.AddDate(1, 0, 0).Add(2 * time.Hour)
			run(yearEnd)

			standalone := func() []*domainJournal.Entry {
				entries, err := st.store.InMemoryStore.List(ctx, nil, nil, nil)
				require.NoError(t, err)
				return lo.Filter(entries, func(e *domainJournal.Entry, _ int) bool { return e.ContractID() == "" })
			}
			entries := standalone()
			revenue := map[string][]decimal.Decimal{}
			deferred := map[string]decimal.Decimal{}
			total, contra := decimal.Zero, decimal.Zero
			for _, e := range entries {
				for _, l := range e.Lines() {
					switch l.Account() {
					case types.LedgerAccountDeferredRevenue:
						deferred[l.InvoiceLineItemID()] = deferred[l.InvoiceLineItemID()].Add(l.Net())
					case types.LedgerAccountContraRevenue:
						contra = contra.Add(l.Account().NormalBalance(l.Net()))
					case types.LedgerAccountRevenue:
						if revenue[l.InvoiceLineItemID()] == nil {
							revenue[l.InvoiceLineItemID()] = make([]decimal.Decimal, 12)
						}
						month := e.BusinessDate().Month() - 1
						revenue[l.InvoiceLineItemID()][month] = revenue[l.InvoiceLineItemID()][month].Add(l.Net())
						total = total.Add(l.Net())
						if !tt.legacy {
							require.Equal(t, strings.Replace(l.InvoiceLineItemID(), "line", "prod", 1), l.ProductID(), "revenue carries its line's product")
						}
					}
				}
			}
			got := map[string]string{}
			for lineID, months := range revenue {
				amounts := lo.Map(months, func(d decimal.Decimal, _ int) string { return d.String() })
				got[lineID] = strings.Join(amounts, " ")
			}
			require.Equal(t, tt.wantRevenue, got)
			require.Equal(t, tt.wantTotal, total.String(), "revenue")
			require.Equal(t, tt.wantContra, contra.String(), "contra revenue")
			for lineID, balance := range deferred {
				require.True(t, balance.IsZero(), "deferred revenue of line %q ends at %s", lineID, balance)
			}

			// A second run writes nothing.
			ids := lo.Map(entries, func(e *domainJournal.Entry, _ int) string { return e.ID() })
			run(yearEnd)
			require.ElementsMatch(t, ids, lo.Map(standalone(), func(e *domainJournal.Entry, _ int) string { return e.ID() }))
		})
	}
}

func TestContractPOB_CreditNoteAndVoid(t *testing.T) {
	jan1 := inIST(time.January, 1)
	feb1 := inIST(time.February, 1).Add(2 * time.Hour)
	feb5 := inIST(time.February, 5)
	mar1 := inIST(time.March, 1).Add(2 * time.Hour)

	t.Run("partial and full credit notes after January recognition", func(t *testing.T) {
		tests := []struct {
			name         string
			cnAmount     int64
			wantDeferred string
			wantContra   string
		}{
			{name: "partial CN 50 hits deferred only", cnAmount: 50, wantDeferred: "60", wantContra: "0"},
			{name: "full CN 120 clears deferred 110 and overflows 10 to contra", cnAmount: 120, wantDeferred: "0", wantContra: "10"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				ctx := testutil.SetupContext()
				base := types.GetDefaultBaseModel(ctx)
				inv := subscriptionInvoice(ctx, "inv_c", types.InvoiceTypeSubscription, 120, jan1, jan1, jan1.AddDate(1, 0, 0))
				st := newTestStack(t, ctx, testSources{
					invoices: []*invoice.Invoice{inv},
					pob1:     testPOB1(decimal.NewFromInt(120), jan1.AddDate(1, 0, 0)),
				})
				require.NoError(t, st.billing.PostInvoice(ctx, inv))
				_, err := st.svc.recognizeUnit(ctx, st.contractRec, "contract_1", feb1, "")
				require.NoError(t, err)

				cn := &creditnote.CreditNote{
					ID: "cn_c", InvoiceID: inv.ID, CustomerID: "cust_1", SubscriptionID: lo.ToPtr(testSubscriptionID),
					CreditNoteStatus: types.CreditNoteStatusFinalized, CreditNoteType: types.CreditNoteTypeAdjustment,
					Currency: "usd", TotalAmount: decimal.NewFromInt(tt.cnAmount), FinalizedAt: lo.ToPtr(feb5), BaseModel: base,
					LineItems: []*creditnote.CreditNoteLineItem{{ID: "cnl_c", InvoiceLineItemID: inv.LineItems[0].ID, Amount: decimal.NewFromInt(tt.cnAmount), BaseModel: base}},
				}
				require.NoError(t, st.billing.PostCreditNote(ctx, cn))

				bal := accountBalances(t, ctx, st.store)
				require.Equal(t, tt.wantDeferred, bal[types.LedgerAccountDeferredRevenue])
				require.Equal(t, tt.wantContra, bal[types.LedgerAccountContraRevenue])
				require.Equal(t, "10", bal[types.LedgerAccountRevenue])
			})
		}
	})

	t.Run("contract invoice void after recognition moves earned portion to unbilled", func(t *testing.T) {
		ctx := testutil.SetupContext()
		inv := subscriptionInvoice(ctx, "inv_c_void", types.InvoiceTypeSubscription, 120, jan1, jan1, jan1.AddDate(1, 0, 0))
		st := newTestStack(t, ctx, testSources{
			invoices: []*invoice.Invoice{inv},
			pob1:     testPOB1(decimal.NewFromInt(120), jan1.AddDate(1, 0, 0)),
		})
		require.NoError(t, st.billing.PostInvoice(ctx, inv))
		_, err := st.svc.recognizeUnit(ctx, st.contractRec, "contract_1", feb1, "")
		require.NoError(t, err)

		inv.InvoiceStatus = types.InvoiceStatusVoided
		inv.VoidedAt = lo.ToPtr(feb5)
		require.NoError(t, st.invoices.Update(ctx, inv))
		require.NoError(t, st.billing.PostInvoice(ctx, inv))

		bal := accountBalances(t, ctx, st.store)
		require.Equal(t, "0", bal[types.LedgerAccountReceivable])
		require.Equal(t, "0", bal[types.LedgerAccountDeferredRevenue])
		require.Equal(t, "10", bal[types.LedgerAccountUnbilledReceivable])
		require.Equal(t, "10", bal[types.LedgerAccountRevenue])

		// A run the same day counts the void: the open month's preview earns into unbilled, not out of deferred.
		_, err = st.svc.recognizeUnit(ctx, st.contractRec, "contract_1", feb5.Add(2*time.Hour), "")
		require.NoError(t, err)
		require.Equal(t, "0", accountBalances(t, ctx, st.store)[types.LedgerAccountDeferredRevenue])

		// Next month recognizes into unbilled cleanly.
		_, err = st.svc.recognizeUnit(ctx, st.contractRec, "contract_1", mar1, "")
		require.NoError(t, err)
		bal = accountBalances(t, ctx, st.store)
		require.Equal(t, "0", bal[types.LedgerAccountDeferredRevenue])
		require.Equal(t, "20", bal[types.LedgerAccountUnbilledReceivable])
		require.Equal(t, "20", bal[types.LedgerAccountRevenue])

		// Check the void entry lines directly.
		entries, err := st.store.InMemoryStore.List(ctx, nil, nil, nil)
		require.NoError(t, err)
		voidEntry, ok := lo.Find(entries, func(e *domainJournal.Entry) bool { return e.EventType() == types.JournalEventInvoiceVoided })
		require.True(t, ok)
		require.ElementsMatch(t, []string{
			"credit accounts_receivable 120",
			"debit deferred_revenue 110 pob_1",
			"debit unbilled_receivable 10 pob_1",
		}, lineSummary(voidEntry))
	})
}

func TestStandaloneZeroInvoiceBilling(t *testing.T) {
	jan1 := inIST(time.January, 1)
	tests := []struct {
		name           string
		prepaidApplied int64
		wantPending    bool
	}{
		{name: "an all-zero invoice posts no billing and is not pending"},
		{name: "a zero total paid by prepaid credits still waits for its billing entry", prepaidApplied: 120, wantPending: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			inv := subscriptionInvoice(ctx, "inv_zero", types.InvoiceTypeSubscription, 0, jan1, jan1, jan1.AddDate(1, 0, 0))
			inv.SubscriptionID = lo.ToPtr("subs_standalone")
			if tt.prepaidApplied > 0 {
				inv.TotalPrepaidCreditsApplied = decimal.NewFromInt(tt.prepaidApplied)
				inv.LineItems[0].Amount = decimal.NewFromInt(tt.prepaidApplied)
			}
			st := newTestStack(t, ctx, testSources{invoices: []*invoice.Invoice{inv}})
			require.NoError(t, st.subs.Create(ctx, &subscription.Subscription{SubscriptionStatus: types.SubscriptionStatusActive, ID: "subs_standalone", Timezone: "Asia/Kolkata", BaseModel: types.GetDefaultBaseModel(ctx)}))

			_, err := st.svc.recognizers[1].Recognize(ctx, inv.ID, inIST(time.February, 1).Add(2*time.Hour), RecognizeOptions{OpenMonth: true})
			if tt.wantPending {
				require.ErrorIs(t, err, errBillingPending)
				return
			}
			require.NoError(t, err)
		})
	}
}
