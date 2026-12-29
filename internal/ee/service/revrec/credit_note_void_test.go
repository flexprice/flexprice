package revrec_test

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	domainAccounting "github.com/flexprice/flexprice/internal/domain/accounting"
	billingsvc "github.com/flexprice/flexprice/internal/ee/service/billing"
	"github.com/flexprice/flexprice/internal/ee/service/revrec"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"

	"github.com/flexprice/flexprice/internal/domain/creditnote"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/domain/payment"
	domainPOB "github.com/flexprice/flexprice/internal/domain/pob"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/refund"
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
			name:     "full credit note after Jan recognized takes January's revenue back",
			cnAmount: 120,
			wantBalances: map[types.LedgerAccountKey]string{
				types.LedgerAccountReceivable:         "0",
				types.LedgerAccountDeferredRevenue:    "0",
				types.LedgerAccountUnbilledReceivable: "0",
				types.LedgerAccountRevenue:            "0",
				types.LedgerAccountContraRevenue:      "0",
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
				types.LedgerAccountRevenue:            "0",
				types.LedgerAccountContraRevenue:      "0",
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
			require.NoError(t, st.accounting.Handle(ctx, billingsvc.InvoiceEvents(inv)))

			// Recognize January ($10).
			require.NoError(t, st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: feb1, Scope: domainJournal.Scope{CustomerID: "cust_1"}}))

			cn := &creditnote.CreditNote{
				ID: "cn_1", InvoiceID: inv.ID, CustomerID: "cust_1", SubscriptionID: lo.ToPtr("subs_standalone"),
				CreditNoteStatus: types.CreditNoteStatusFinalized, CreditNoteType: types.CreditNoteTypeAdjustment,
				Currency: "usd", TotalAmount: decimal.NewFromInt(tt.cnAmount), FinalizedAt: lo.ToPtr(feb5), BaseModel: base,
				LineItems: []*creditnote.CreditNoteLineItem{{ID: "cnl_1", InvoiceLineItemID: inv.LineItems[0].ID, Amount: decimal.NewFromInt(tt.cnAmount), BaseModel: base}},
			}
			if tt.voidedDraft {
				cn.CreditNoteStatus, cn.FinalizedAt, cn.VoidedAt = types.CreditNoteStatusVoided, nil, lo.ToPtr(feb5)
			}
			cnRepo := st.creditNotes
			require.NoError(t, cnRepo.CreateWithLineItems(ctx, cn))
			if !tt.unposted {
				require.NoError(t, st.handleCreditNote(ctx, cn))
			}

			if tt.voidCN {
				voidAt := mar10
				if !tt.voidAt.IsZero() {
					// A run after the credit note drops the open month's preview; the void must bring it back.
					require.NoError(t, st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: feb5.Add(time.Hour), Scope: domainJournal.Scope{CustomerID: "cust_1"}}))
					require.Equal(t, "0", standaloneBalances()[types.LedgerAccountRevenue])
					voidAt = tt.voidAt
				}
				cn.CreditNoteStatus = types.CreditNoteStatusVoided
				cn.VoidedAt = lo.ToPtr(voidAt)
				require.NoError(t, cnRepo.Update(ctx, cn))
				require.NoError(t, st.handleCreditNote(ctx, cn))
			}

			// Recognize through year-end, or as of the row's time.
			asOf := lo.Ternary(tt.asOf.IsZero(), nextJan1, tt.asOf)
			if tt.unposted {
				st.revenue.asOf = asOf
				require.NoError(t, st.accounting.Reconcile(ctx, time.Time{}, domainJournal.Scope{CustomerID: "cust_1"}))
			}
			require.NoError(t, st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: asOf, Scope: domainJournal.Scope{CustomerID: "cust_1"}}))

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
			require.NoError(t, st.accounting.Handle(ctx, billingsvc.InvoiceEvents(inv)))

			if !tt.firstRunAt.IsZero() {
				require.NoError(t, st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: tt.firstRunAt, Scope: domainJournal.Scope{CustomerID: "cust_1"}}))
			}

			inv.InvoiceStatus = types.InvoiceStatusVoided
			inv.VoidedAt = lo.ToPtr(tt.voidAt)
			require.NoError(t, st.invoices.Update(ctx, inv))
			require.NoError(t, st.accounting.Handle(ctx, billingsvc.InvoiceEvents(inv)))
			require.NoError(t, st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: tt.asOf, Scope: domainJournal.Scope{CustomerID: "cust_1"}}))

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
// credit note is split by the credited line's own deferred balance.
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
		// wantRevenue is each line's revenue for January to December.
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
			name:        "a credit lowers only its own line, and one on a fully earned line takes revenue back in its month",
			lines:       a1a2,
			credits:     []credit{{line: 0, amount: 600, on: inIST(time.January, 20)}, {line: 1, amount: 100, on: inIST(time.May, 5)}},
			wantRevenue: map[string]string{"line_0": every("50"), "line_1": then("100 100 100 0 -100")},
			wantTotal:   "800", wantContra: "0",
		},
		{
			name:        "a credit above its line's unearned amount takes the rest back from revenue",
			lines:       a1a2,
			credits:     []credit{{line: 1, amount: 200, on: inIST(time.March, 20)}},
			wantRevenue: map[string]string{"line_0": every("100"), "line_1": then("100 100 -100")},
			wantTotal:   "1300", wantContra: "0",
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
			name:        "a credit line for March takes back its revenue when billed",
			lines:       []line{{amount: 300, from: time.January, months: 3}, {amount: -100, from: time.March, months: 1}},
			wantRevenue: map[string]string{"line_0": then("100 100 100"), "line_1": then("-100")},
			wantTotal:   "200", wantContra: "0",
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
			require.NoError(t, st.accounting.Handle(ctx, billingsvc.InvoiceEvents(inv)))

			cnRepo := st.creditNotes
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
					require.NoError(t, st.handleCreditNote(ctx, cn))
				}
				if !voidOn.IsZero() && voidOn.Before(asOf) {
					inv.InvoiceStatus, inv.VoidedAt = types.InvoiceStatusVoided, lo.ToPtr(voidOn)
					voidOn = time.Time{}
					require.NoError(t, st.invoices.Update(ctx, inv))
					require.NoError(t, st.accounting.Handle(ctx, billingsvc.InvoiceEvents(inv)))
				}
				require.NoError(t, st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: asOf, Scope: domainJournal.Scope{CustomerID: "cust_1"}}))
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
						require.Equal(t, strings.Replace(l.InvoiceLineItemID(), "line", "prod", 1), l.ProductID(), "revenue carries its line's product")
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
			reason       types.CreditNoteReason
			wantDeferred string
			wantUnbilled string
			wantRevenue  string
		}{
			{name: "a credit note of 50 leaves 70 to earn: two months are 11.67", cnAmount: 50, wantDeferred: "58.33", wantUnbilled: "0", wantRevenue: "11.67"},
			{name: "a full credit note takes January's revenue back", cnAmount: 120, wantDeferred: "0", wantUnbilled: "0", wantRevenue: "0"},
			{name: "a credit note of 50 for a billing error keeps revenue", cnAmount: 50, reason: types.CreditNoteReasonBillingError, wantDeferred: "50", wantUnbilled: "0", wantRevenue: "20"},
			{name: "a full credit note for a duplicate leaves what is earned as unbilled", cnAmount: 120, reason: types.CreditNoteReasonDuplicate, wantDeferred: "0", wantUnbilled: "20", wantRevenue: "20"},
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
				require.NoError(t, st.accounting.Handle(ctx, billingsvc.InvoiceEvents(inv)))
				err := st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: feb1, Scope: domainJournal.Scope{ContractID: "contract_1"}})
				require.NoError(t, err)

				cn := &creditnote.CreditNote{
					ID: "cn_c", InvoiceID: inv.ID, CustomerID: "cust_1", SubscriptionID: lo.ToPtr(testSubscriptionID), Reason: tt.reason,
					CreditNoteStatus: types.CreditNoteStatusFinalized, CreditNoteType: types.CreditNoteTypeAdjustment,
					Currency: "usd", TotalAmount: decimal.NewFromInt(tt.cnAmount), FinalizedAt: lo.ToPtr(feb5), BaseModel: base,
					LineItems: []*creditnote.CreditNoteLineItem{{ID: "cnl_c", InvoiceLineItemID: inv.LineItems[0].ID, Amount: decimal.NewFromInt(tt.cnAmount), BaseModel: base}},
				}
				require.NoError(t, st.handleCreditNote(ctx, cn))
				err = st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: mar1, Scope: domainJournal.Scope{ContractID: "contract_1"}})
				require.NoError(t, err)

				bal := accountBalances(t, ctx, st.store)
				require.Equal(t, tt.wantDeferred, bal[types.LedgerAccountDeferredRevenue])
				require.Equal(t, tt.wantUnbilled, bal[types.LedgerAccountUnbilledReceivable])
				require.Equal(t, "0", bal[types.LedgerAccountContraRevenue])
				require.Equal(t, tt.wantRevenue, bal[types.LedgerAccountRevenue])
			})
		}
	})

	t.Run("contract invoice void after recognition: the run moves the earned portion to unbilled", func(t *testing.T) {
		ctx := testutil.SetupContext()
		inv := subscriptionInvoice(ctx, "inv_c_void", types.InvoiceTypeSubscription, 120, jan1, jan1, jan1.AddDate(1, 0, 0))
		st := newTestStack(t, ctx, testSources{
			invoices: []*invoice.Invoice{inv},
			pob1:     testPOB1(decimal.NewFromInt(120), jan1.AddDate(1, 0, 0)),
		})
		require.NoError(t, st.accounting.Handle(ctx, billingsvc.InvoiceEvents(inv)))
		err := st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: feb1, Scope: domainJournal.Scope{ContractID: "contract_1"}})
		require.NoError(t, err)

		inv.InvoiceStatus = types.InvoiceStatusVoided
		inv.VoidedAt = lo.ToPtr(feb5)
		require.NoError(t, st.invoices.Update(ctx, inv))
		// The void takes the full 120 out of deferred and recalculates the contract: the 10 earned moves to unbilled.
		st.revenue.asOf = feb5.Add(2 * time.Hour)
		require.NoError(t, st.accounting.Handle(ctx, billingsvc.InvoiceEvents(inv)))

		bal := accountBalances(t, ctx, st.store)
		require.Equal(t, "0", bal[types.LedgerAccountReceivable])
		require.Equal(t, "0", bal[types.LedgerAccountDeferredRevenue])

		// Next month recognizes into unbilled cleanly.
		err = st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: mar1, Scope: domainJournal.Scope{ContractID: "contract_1"}})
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
			"debit deferred_revenue 120 pob_1",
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

			_, err := st.invoiceRec.Recognize(ctx, inv.ID, inIST(time.February, 1).Add(2*time.Hour), revrec.RecognizeOptions{})
			if tt.wantPending {
				require.ErrorContains(t, err, "billing entries are not posted yet")
				return
			}
			require.NoError(t, err)
		})
	}
}

// e.g. 120 for the year from Jan 1 (usage: 100 for January), handled Feb 1; the credit note or void a month later.
func TestHandleRecalculatesRevenue(t *testing.T) {
	jan1 := inIST(time.January, 1)
	feb1 := inIST(time.February, 1)
	feb5 := inIST(time.February, 5)
	mar1 := inIST(time.March, 1)
	mar10 := inIST(time.March, 10)
	apr1 := inIST(time.April, 1)

	const (
		standalone = "standalone invoice"
		fixed      = "fixed contract charge"
		usage      = "contract usage"

		fixedAsInvoiced = "yearly contract charge, as invoiced"
		usageAsInvoiced = "contract usage, as invoiced"

		creditNote       = "credit note on Feb 5"
		duplicateCredit  = "credit note for a duplicate on Feb 5"
		creditNoteVoided = "credit note on Feb 5, voided on Mar 10"
		invoiceVoided    = "invoice voided on Feb 5"
		creditedVoided   = "credit note on Feb 5, invoice voided on Mar 10"
		paymentAndRefund = "payment and refund on Feb 5"
	)
	tests := []struct {
		charge, event                           string
		wantDeferred, wantUnbilled, wantRevenue string
		wantContra                              string // empty is 0
	}{
		{charge: standalone, event: creditNote, wantDeferred: "58.33", wantUnbilled: "0", wantRevenue: "11.67"},
		{charge: standalone, event: creditNoteVoided, wantDeferred: "90", wantUnbilled: "0", wantRevenue: "30"},
		{charge: standalone, event: invoiceVoided, wantDeferred: "0", wantUnbilled: "0", wantRevenue: "0"},
		{charge: standalone, event: creditedVoided, wantDeferred: "0", wantUnbilled: "0", wantRevenue: "0"},
		{charge: standalone, event: paymentAndRefund, wantDeferred: "110", wantUnbilled: "0", wantRevenue: "10"},
		// 70 of the 120 is left, so two months earn 20 × 70/120 = 11.67.
		{charge: fixed, event: creditNote, wantDeferred: "58.33", wantUnbilled: "0", wantRevenue: "11.67"},
		// A duplicate credited back corrects the bill: the charge still earns its 10 a month.
		{charge: fixed, event: duplicateCredit, wantDeferred: "50", wantUnbilled: "0", wantRevenue: "20"},
		{charge: fixed, event: creditNoteVoided, wantDeferred: "90", wantUnbilled: "0", wantRevenue: "30"},
		{charge: fixed, event: invoiceVoided, wantDeferred: "0", wantUnbilled: "20", wantRevenue: "20"},
		// The credit goes with the invoice, so the contract earns its full 10 a month again.
		{charge: fixed, event: creditedVoided, wantDeferred: "0", wantUnbilled: "30", wantRevenue: "30"},
		{charge: fixed, event: paymentAndRefund, wantDeferred: "110", wantUnbilled: "0", wantRevenue: "10"},
		{charge: usage, event: creditNote, wantDeferred: "0", wantUnbilled: "0", wantRevenue: "70"},
		{charge: usage, event: duplicateCredit, wantDeferred: "0", wantUnbilled: "0", wantRevenue: "70"},
		{charge: usage, event: invoiceVoided, wantDeferred: "0", wantUnbilled: "0", wantRevenue: "0"},
		{charge: usage, event: creditedVoided, wantDeferred: "0", wantUnbilled: "0", wantRevenue: "0"},
		// A payment starts no run, so the Feb 1 invoice is not yet set against January's unbilled 100.
		{charge: usage, event: paymentAndRefund, wantDeferred: "100", wantUnbilled: "100", wantRevenue: "100"},
		// The whole year is earned on Jan 1, and a credit goes to contra revenue.
		{charge: fixedAsInvoiced, event: paymentAndRefund, wantDeferred: "0", wantUnbilled: "0", wantRevenue: "120"},
		{charge: fixedAsInvoiced, event: creditNote, wantDeferred: "0", wantUnbilled: "0", wantRevenue: "120", wantContra: "50"},
		{charge: fixedAsInvoiced, event: creditNoteVoided, wantDeferred: "0", wantUnbilled: "0", wantRevenue: "120"},
		{charge: fixedAsInvoiced, event: invoiceVoided, wantDeferred: "0", wantUnbilled: "0", wantRevenue: "0"},
		{charge: fixedAsInvoiced, event: creditedVoided, wantDeferred: "0", wantUnbilled: "0", wantRevenue: "0"},
		{charge: usageAsInvoiced, event: paymentAndRefund, wantDeferred: "0", wantUnbilled: "0", wantRevenue: "100"},
		{charge: usageAsInvoiced, event: creditNote, wantDeferred: "0", wantUnbilled: "0", wantRevenue: "100", wantContra: "30"},
		{charge: usageAsInvoiced, event: invoiceVoided, wantDeferred: "0", wantUnbilled: "0", wantRevenue: "0"},
		{charge: usageAsInvoiced, event: creditedVoided, wantDeferred: "0", wantUnbilled: "0", wantRevenue: "0"},
	}

	for _, tt := range tests {
		t.Run(tt.charge+": "+tt.event, func(t *testing.T) {
			ctx := testutil.SetupContext()
			base := types.GetDefaultBaseModel(ctx)
			inv := subscriptionInvoice(ctx, "inv_1", types.InvoiceTypeSubscription, 120, jan1, jan1, jan1.AddDate(1, 0, 0))
			src := testSources{pob1: testPOB1(decimal.NewFromInt(120), jan1.AddDate(1, 0, 0))}
			pobID, credited := "pob_1", int64(50)
			switch tt.charge {
			case standalone:
				inv.SubscriptionID, inv.LineItems[0].SubscriptionLineItemID = lo.ToPtr("subs_standalone"), lo.ToPtr("sli_standalone")
				pobID = ""
			case fixedAsInvoiced:
				src.pob1 = domainPOB.NewBuilder(src.pob1).WithRecognitionMethod(types.RecognitionMethodAsInvoiced).Build()
			case usage, usageAsInvoiced:
				inv = subscriptionInvoice(ctx, "inv_1", types.InvoiceTypeSubscription, 100, feb1, jan1, feb1)
				inv.LineItems[0].SubscriptionLineItemID, inv.LineItems[0].PriceID = lo.ToPtr("sli_usage"), lo.ToPtr("price_sli_usage")
				src.prices = []*price.Price{{ID: "price_sli_usage", ProductID: "prod_api", Type: types.PRICE_TYPE_USAGE, BillingPeriod: types.BILLING_PERIOD_MONTHLY, BaseModel: base}}
				src.pobs = []*domainPOB.PerformanceObligation{domainPOB.NewBuilder(nil).WithID("pob_usage").WithContractID("contract_1").WithProductID("prod_api").
					WithRecognitionMethod(lo.Ternary(tt.charge == usage, types.RecognitionMethodAsConsumed, types.RecognitionMethodAsInvoiced)).WithServiceStart(jan1).WithServiceEnd(lo.ToPtr(jan1.AddDate(1, 0, 0))).
					WithPOBStatus(types.PerformanceObligationStatusActive).WithStatus(types.StatusPublished).Build()}
				pobID, credited = "pob_usage", 30
			}
			src.invoices = []*invoice.Invoice{inv}
			st := newTestStack(t, ctx, src)
			require.NoError(t, st.subs.Create(ctx, &subscription.Subscription{SubscriptionStatus: types.SubscriptionStatusActive, ID: "subs_standalone", Timezone: "Asia/Kolkata", BaseModel: base}))

			// The charge's own deferred, unbilled, revenue and contra revenue: its POB's lines, or outside a contract the invoice's.
			balances := func() [4]string {
				entries, err := st.store.InMemoryStore.List(ctx, nil, nil, nil)
				require.NoError(t, err)
				sums := map[types.LedgerAccountKey]decimal.Decimal{}
				for _, e := range entries {
					for _, l := range e.Lines() {
						if l.POBID() == pobID && (pobID != "" || e.ContractID() == "") {
							sums[l.Account()] = sums[l.Account()].Add(l.Account().NormalBalance(l.Net()))
						}
					}
				}
				return [4]string{sums[types.LedgerAccountDeferredRevenue].String(), sums[types.LedgerAccountUnbilledReceivable].String(),
					sums[types.LedgerAccountRevenue].String(), sums[types.LedgerAccountContraRevenue].String()}
			}
			handle := func(asOf time.Time, events []domainAccounting.Event) {
				st.revenue.asOf = asOf.Add(2 * time.Hour)
				require.NoError(t, st.accounting.Handle(ctx, events))
			}

			handle(feb1, billingsvc.InvoiceEvents(inv))

			cn := &creditnote.CreditNote{
				ID: "cn_1", InvoiceID: inv.ID, CustomerID: "cust_1", SubscriptionID: inv.SubscriptionID,
				CreditNoteStatus: types.CreditNoteStatusFinalized, CreditNoteType: types.CreditNoteTypeAdjustment,
				Currency: "usd", TotalAmount: decimal.NewFromInt(credited), FinalizedAt: lo.ToPtr(feb5), BaseModel: base,
				LineItems: []*creditnote.CreditNoteLineItem{{ID: "cnl_1", InvoiceLineItemID: inv.LineItems[0].ID, Amount: decimal.NewFromInt(credited), BaseModel: base}},
			}
			switch tt.event {
			case creditNote, creditNoteVoided, duplicateCredit, creditedVoided:
				if tt.event == duplicateCredit {
					cn.Reason = types.CreditNoteReasonDuplicate
				}
				require.NoError(t, st.creditNotes.CreateWithLineItems(ctx, cn))
				handle(mar1, billingsvc.CreditNoteEvents(cn))
				if tt.event == creditNoteVoided {
					cn.CreditNoteStatus, cn.VoidedAt = types.CreditNoteStatusVoided, lo.ToPtr(mar10)
					require.NoError(t, st.creditNotes.Update(ctx, cn))
					handle(apr1, billingsvc.CreditNoteEvents(cn))
				}
				if tt.event == creditedVoided {
					inv.InvoiceStatus, inv.VoidedAt = types.InvoiceStatusVoided, lo.ToPtr(mar10)
					require.NoError(t, st.invoices.Update(ctx, inv))
					handle(apr1, billingsvc.InvoiceEvents(inv))
				}

			case invoiceVoided:
				inv.InvoiceStatus, inv.VoidedAt = types.InvoiceStatusVoided, lo.ToPtr(feb5)
				require.NoError(t, st.invoices.Update(ctx, inv))
				handle(mar1, billingsvc.InvoiceEvents(inv))

			case paymentAndRefund:
				p := &payment.Payment{ID: "pay_1", DestinationType: types.PaymentDestinationTypeInvoice, DestinationID: inv.ID,
					PaymentMethodType: types.PaymentMethodTypeCard, Amount: inv.Total, Currency: "usd",
					PaymentStatus: types.PaymentStatusSucceeded, SucceededAt: lo.ToPtr(feb5), BaseModel: base}
				require.NoError(t, st.payments.Create(ctx, p))
				handle(feb5, billingsvc.PaymentEvents(p))
				r := &refund.Refund{ID: "ref_1", InvoiceID: inv.ID, Amount: decimal.NewFromInt(credited), SettledAmount: decimal.NewFromInt(credited),
					Currency: "usd", RefundStatus: types.RefundStatusSucceeded, RefundDestination: types.RefundDestinationWallet,
					SucceededAt: lo.ToPtr(feb5), BaseModel: base}
				require.NoError(t, st.refunds.Create(ctx, r))
				handle(feb5, billingsvc.RefundEvents(r))
			}

			want := [4]string{tt.wantDeferred, tt.wantUnbilled, tt.wantRevenue, lo.CoalesceOrEmpty(tt.wantContra, "0")}
			require.Equal(t, want, balances(), "deferred, unbilled, revenue, contra revenue")
		})
	}
}

// e.g. a year from Jan 1 invoiced on Dec 20: its revenue entry is dated Dec 20, before the service starts.
func TestAsInvoicedRevenueIsDatedLikeTheInvoice(t *testing.T) {
	jan1, dec20, feb5 := inIST(time.January, 1), inIST(time.January, -11), inIST(time.February, 5)
	ctx := testutil.SetupContext()
	inv := subscriptionInvoice(ctx, "inv_1", types.InvoiceTypeSubscription, 120, dec20, jan1, jan1.AddDate(1, 0, 0))
	pob := domainPOB.NewBuilder(testPOB1(decimal.NewFromInt(120), jan1.AddDate(1, 0, 0))).WithRecognitionMethod(types.RecognitionMethodAsInvoiced).Build()
	st := newTestStack(t, ctx, testSources{invoices: []*invoice.Invoice{inv}, pob1: pob})

	revenue := func(asOf time.Time) []string {
		st.revenue.asOf = asOf
		require.NoError(t, st.accounting.Handle(ctx, billingsvc.InvoiceEvents(inv)))
		entries, err := st.store.List(ctx, &journalRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter(),
			EventTypes: []types.JournalEventType{types.JournalEventRevenueEarned, types.JournalEventRevenueOffset}})
		require.NoError(t, err)
		var got []string
		for _, e := range entries {
			for _, l := range e.Lines() {
				if l.Account() == types.LedgerAccountRevenue {
					got = append(got, fmt.Sprintf("%s %s %s", e.BusinessDate().Format(time.DateOnly), e.EntryStatus(), l.Net()))
				}
			}
		}
		sort.Strings(got)
		return got
	}

	require.Equal(t, []string{"2025-12-20 draft 120"}, revenue(dec20.Add(2*time.Hour)), "the day it is invoiced")
	require.Equal(t, []string{"2025-12-20 draft 120"}, revenue(feb5), "later runs add nothing")

	inv.InvoiceStatus, inv.VoidedAt = types.InvoiceStatusVoided, lo.ToPtr(feb5)
	require.NoError(t, st.invoices.Update(ctx, inv))
	require.Equal(t, []string{"2025-12-20 draft 120", "2026-02-05 draft -120"}, revenue(feb5.Add(2*time.Hour)), "a void takes it back on the day it is voided")

	forecast, err := st.contractRec.Recognize(ctx, "contract_1", inIST(time.June, 1), revrec.RecognizeOptions{ExcludeStatuses: []types.JournalEntryStatus{types.JournalEntryStatusPreview}})
	require.NoError(t, err)
	require.Empty(t, forecast, "a forecast on top of the saved entries adds nothing")
}

// e.g. three invoices and a credit note of one contract: handled live one by one, or rebuilt in one run, same entries.
func TestRebuildMatchesLive(t *testing.T) {
	jan1 := inIST(time.January, 1)
	asOf := jan1.AddDate(1, 0, 0).Add(2 * time.Hour)

	// 40 every four months on the 120 POB, and 10 credited on the second invoice.
	build := func(t *testing.T) (context.Context, *testStack, [][]domainAccounting.Event) {
		ctx := testutil.SetupContext()
		var invoices []*invoice.Invoice
		for i, month := range []time.Month{time.January, time.May, time.September} {
			start := inIST(month, 1)
			invoices = append(invoices, subscriptionInvoice(ctx, fmt.Sprintf("inv_%d", i+1), types.InvoiceTypeSubscription, 40, start, start, start.AddDate(0, 4, 0)))
		}
		st := newTestStack(t, ctx, testSources{invoices: invoices, pob1: testPOB1(decimal.NewFromInt(120), jan1.AddDate(1, 0, 0))})
		st.revenue.asOf = asOf

		base := types.GetDefaultBaseModel(ctx)
		cn := &creditnote.CreditNote{
			ID: "cn_1", InvoiceID: "inv_2", CustomerID: "cust_1", SubscriptionID: invoices[1].SubscriptionID,
			CreditNoteStatus: types.CreditNoteStatusFinalized, CreditNoteType: types.CreditNoteTypeAdjustment,
			Currency: "usd", TotalAmount: decimal.NewFromInt(10), FinalizedAt: lo.ToPtr(inIST(time.May, 10)), BaseModel: base,
			LineItems: []*creditnote.CreditNoteLineItem{{ID: "cnl_1", InvoiceLineItemID: invoices[1].LineItems[0].ID, Amount: decimal.NewFromInt(10), BaseModel: base}},
		}
		require.NoError(t, st.creditNotes.CreateWithLineItems(ctx, cn))
		return ctx, st, [][]domainAccounting.Event{
			billingsvc.InvoiceEvents(invoices[0]), billingsvc.InvoiceEvents(invoices[1]), billingsvc.CreditNoteEvents(cn), billingsvc.InvoiceEvents(invoices[2]),
		}
	}
	saved := func(ctx context.Context, st *testStack) (lines, ids []string) {
		entries, err := st.store.List(ctx, &journalRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter()})
		require.NoError(t, err)
		for _, e := range entries {
			ids = append(ids, e.ID())
			for _, l := range e.Lines() {
				lines = append(lines, fmt.Sprintf("%s %s %s %s %s %s", e.EventType(), e.SourceEntityID(), e.BusinessDate().Format(time.DateOnly), e.EntryStatus(), l.Account(), l.Net()))
			}
		}
		sort.Strings(lines)
		sort.Strings(ids)
		return lines, ids
	}

	ctx, live, documents := build(t)
	for _, events := range documents {
		require.NoError(t, live.accounting.Handle(ctx, events))
	}
	liveLines, _ := saved(ctx, live)
	require.Contains(t, strings.Join(liveLines, " "), string(types.JournalEventRevenueEarned))

	ctx, rebuilt, _ := build(t)
	require.NoError(t, rebuilt.accounting.Reconcile(ctx, time.Time{}, domainJournal.Scope{}))
	lines, ids := saved(ctx, rebuilt)
	require.Equal(t, liveLines, lines)

	require.NoError(t, rebuilt.accounting.Reconcile(ctx, time.Time{}, domainJournal.Scope{}))
	linesAgain, idsAgain := saved(ctx, rebuilt)
	require.Equal(t, lines, linesAgain)
	require.Equal(t, ids, idsAgain, "the second rebuild keeps every row")
}

// e.g. two standalone invoices of one customer: a change to one recalculates only that one.
func TestLiveStandaloneInvoiceRecalculatesOnlyItself(t *testing.T) {
	ctx := testutil.SetupContext()
	jan1 := inIST(time.January, 1)
	var invoices []*invoice.Invoice
	for _, id := range []string{"inv_a", "inv_b"} {
		inv := subscriptionInvoice(ctx, id, types.InvoiceTypeSubscription, 120, jan1, jan1, jan1.AddDate(1, 0, 0))
		inv.SubscriptionID, inv.LineItems[0].SubscriptionLineItemID = lo.ToPtr("subs_standalone"), lo.ToPtr("sli_standalone")
		invoices = append(invoices, inv)
	}
	st := newTestStack(t, ctx, testSources{invoices: invoices})
	require.NoError(t, st.subs.Create(ctx, &subscription.Subscription{SubscriptionStatus: types.SubscriptionStatusActive, ID: "subs_standalone",
		Timezone: "Asia/Kolkata", BaseModel: types.GetDefaultBaseModel(ctx)}))
	earnedOn := func(invoiceID string) []string {
		entries, err := st.store.List(ctx, &journalRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter(),
			SourceEntityIDs: []string{invoiceID}, EventTypes: []types.JournalEventType{types.JournalEventRevenueEarned}})
		require.NoError(t, err)
		var days []string
		for _, e := range entries {
			days = append(days, e.BusinessDate().Format(time.DateOnly))
		}
		sort.Strings(days)
		return days
	}

	st.revenue.asOf = inIST(time.February, 1).Add(2 * time.Hour)
	require.NoError(t, st.accounting.Handle(ctx, billingsvc.InvoiceEvents(invoices[1])))
	st.revenue.asOf = inIST(time.March, 1).Add(2 * time.Hour)
	require.NoError(t, st.accounting.Handle(ctx, billingsvc.InvoiceEvents(invoices[0])))

	require.Equal(t, []string{"2026-01-31", "2026-02-28"}, earnedOn("inv_a"))
	require.Equal(t, []string{"2026-01-31"}, earnedOn("inv_b"), "inv_b was not recalculated with inv_a")
}

// e.g. 300 earned by April, then a credit note of 60 dated August 1 whose live run failed: the daily run posts it and
// lowers the invoice's revenue, as a rebuild would.
func TestDailyRunCreditsAFullyEarnedStandaloneInvoice(t *testing.T) {
	ctx := testutil.SetupContext()
	base := types.GetDefaultBaseModel(ctx)
	inv := subscriptionInvoice(ctx, "inv_earned", types.InvoiceTypeSubscription, 300, inIST(time.January, 1), inIST(time.January, 1), inIST(time.April, 1))
	inv.SubscriptionID, inv.LineItems[0].SubscriptionLineItemID = lo.ToPtr("subs_standalone"), lo.ToPtr("sli_standalone")
	// The invoice last changed a year ago, so the daily run finds it only once the credit note touches it.
	inv.UpdatedAt = time.Now().AddDate(-1, 0, 0)
	st := newTestStack(t, ctx, testSources{invoices: []*invoice.Invoice{inv}})
	require.NoError(t, st.subs.Create(ctx, &subscription.Subscription{SubscriptionStatus: types.SubscriptionStatusActive, ID: "subs_standalone", Timezone: "Asia/Kolkata", BaseModel: base}))
	entryIDs := func() []string {
		entries, err := st.store.InMemoryStore.List(ctx, nil, nil, nil)
		require.NoError(t, err)
		ids := lo.Map(entries, func(e *domainJournal.Entry, _ int) string { return e.ID() })
		sort.Strings(ids)
		return ids
	}
	// earned is the revenue earned on the invoice itself, without contract_1's.
	earned := func() string {
		entries, err := st.store.List(ctx, &journalRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter(),
			SourceEntityIDs: []string{inv.ID}, EventTypes: []types.JournalEventType{types.JournalEventRevenueEarned}})
		require.NoError(t, err)
		sum := decimal.Zero
		for _, e := range entries {
			for _, l := range e.Lines() {
				if l.Account() == types.LedgerAccountRevenue {
					sum = sum.Add(l.Account().NormalBalance(l.Net()))
				}
			}
		}
		return sum.String()
	}
	weekAgo := time.Now().AddDate(0, 0, -7)

	st.revenue.asOf = inIST(time.August, 1).Add(2 * time.Hour)
	require.NoError(t, st.accounting.Reconcile(ctx, time.Time{}, domainJournal.Scope{}))
	require.Equal(t, "300", earned())

	require.NoError(t, st.creditNotes.CreateWithLineItems(ctx, &creditnote.CreditNote{
		ID: "cn_1", InvoiceID: inv.ID, CustomerID: "cust_1", SubscriptionID: lo.ToPtr("subs_standalone"),
		CreditNoteStatus: types.CreditNoteStatusFinalized, CreditNoteType: types.CreditNoteTypeAdjustment,
		Currency: "usd", TotalAmount: decimal.NewFromInt(60), FinalizedAt: lo.ToPtr(inIST(time.August, 1)), BaseModel: base,
		LineItems: []*creditnote.CreditNoteLineItem{{ID: "cnl_1", InvoiceLineItemID: inv.LineItems[0].ID, Amount: decimal.NewFromInt(60), BaseModel: base}},
	}))
	// Finalizing a credit note recalculates its invoice's amounts, which moves the invoice's updated_at.
	inv.UpdatedAt = time.Now()
	require.NoError(t, st.invoices.Update(ctx, inv))

	// Revenue is taken back at the end of the credit note's month, so the run is after it.
	st.revenue.asOf = inIST(time.September, 1).Add(2 * time.Hour)
	require.NoError(t, st.accounting.Reconcile(ctx, weekAgo, domainJournal.Scope{}))
	dailyIDs := entryIDs()
	require.Equal(t, "240", earned(), "the credit note lowers the earned revenue")

	require.NoError(t, st.accounting.Reconcile(ctx, weekAgo, domainJournal.Scope{}))
	require.Equal(t, dailyIDs, entryIDs(), "a second daily run writes nothing")

	require.NoError(t, st.accounting.Reconcile(ctx, time.Time{}, domainJournal.Scope{}))
	require.Equal(t, dailyIDs, entryIDs(), "a rebuild changes nothing after the daily run")
}
