package revrec

import (
	"context"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	accountingperiodsvc "github.com/flexprice/flexprice/internal/ee/service/accountingperiod"
	billingsvc "github.com/flexprice/flexprice/internal/ee/service/billing"
	journalsvc "github.com/flexprice/flexprice/internal/ee/service/journal"
	contractRepo "github.com/flexprice/flexprice/internal/repository/contract"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
)

func TestInvoiceRecognizerUnits(t *testing.T) {
	ctx := testutil.SetupContext()
	asOf := time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC)
	invoices := testutil.NewInMemoryInvoiceStore()
	subs := testutil.NewInMemorySubscriptionStore()
	contracts := testutil.NewInMemoryContractStore()
	journal, _, periods := newBillingJournal()

	for _, id := range []string{"subs_standalone", "subs_contract"} {
		require.NoError(t, subs.Create(ctx, &subscription.Subscription{SubscriptionStatus: types.SubscriptionStatusActive, ID: id, BaseModel: types.GetDefaultBaseModel(ctx)}))
	}
	require.NoError(t, contracts.CreateWithAssociation(ctx,
		domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID("contract_1").WithContractStatus(types.ContractStatusActive).WithStatus(types.StatusPublished).Build(),
		domainContract.NewAssociationBuilder(nil).WithID("assoc_1").WithEntityType(types.RevRecEntityTypeSubscription).WithEntityID("subs_contract").
			WithStatus(types.StatusPublished).Build()))
	// Each invoice last changed a year before the run unless it says otherwise.
	newInvoice := func(id, subID, customerID string, periodEnd time.Time) *invoice.Invoice {
		base := types.GetDefaultBaseModel(ctx)
		base.UpdatedAt = asOf.AddDate(-1, 0, 0)
		return &invoice.Invoice{ID: id, CustomerID: customerID, SubscriptionID: lo.ToPtr(subID),
			InvoiceStatus: types.InvoiceStatusFinalized, Currency: "usd", Total: decimal.NewFromInt(100), FinalizedAt: lo.ToPtr(asOf.AddDate(-1, 0, 0)),
			PeriodEnd: lo.ToPtr(periodEnd), EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: base}
	}
	// Issued mid-March for a period that ended in January: its March month closes on this run.
	late := newInvoice("inv_late", "subs_standalone", "cust_1", asOf.AddDate(0, -3, 0))
	late.UpdatedAt = time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC)
	for _, inv := range []*invoice.Invoice{
		newInvoice("inv_standalone", "subs_standalone", "cust_1", asOf),
		newInvoice("inv_archived", "subs_archived", "cust_1", asOf),
		newInvoice("inv_contract", "subs_contract", "cust_1", asOf),
		// Its own period ended a year ago, but a yearly line on it still earns. No preview: the run on the 1st leaves none.
		newInvoice("inv_yearly_line", "subs_standalone", "cust_2", asOf.AddDate(-1, 0, 0)),
		newInvoice("inv_other_customer", "subs_standalone", "cust_2", asOf),
		late,
	} {
		require.NoError(t, invoices.CreateWithLineItems(ctx, inv))
		billInvoice(ctx, t, journal, inv, 100, 0, types.JournalEntryStatusDraft)
	}
	// Ended long ago, unchanged since the run's window and fully earned: due only for a customer run.
	old := newInvoice("inv_old", "subs_standalone", "cust_1", asOf.AddDate(-1, 0, 0))
	require.NoError(t, invoices.CreateWithLineItems(ctx, old))
	billInvoice(ctx, t, journal, old, 100, 100, types.JournalEntryStatusDraft)
	// Ended long ago, and rounding each month took more than was billed: the last month still has to take it back.
	overEarned := newInvoice("inv_over_earned", "subs_standalone", "cust_2", asOf.AddDate(-1, 0, 0))
	require.NoError(t, invoices.CreateWithLineItems(ctx, overEarned))
	billInvoice(ctx, t, journal, overEarned, 100, 101, types.JournalEntryStatusDraft)
	// Recent, but billing posted nothing for it (every amount zero) or it has earned all it billed, in a closed month:
	// nothing to recognize.
	require.NoError(t, invoices.CreateWithLineItems(ctx, newInvoice("inv_zero", "subs_standalone", "cust_1", asOf)))
	earned := newInvoice("inv_earned", "subs_standalone", "cust_1", asOf)
	require.NoError(t, invoices.CreateWithLineItems(ctx, earned))
	billInvoice(ctx, t, journal, earned, 100, 100, types.JournalEntryStatusDraft)
	// Billed Jan 31 and voided: in February, January's share is still recognized and then reversed; in January, nothing,
	// though a preview the run saved before the void still has to be replaced.
	feb10, jan31 := time.Date(2026, 2, 10, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)
	for _, v := range []struct {
		id        string
		voidedOn  time.Time
		previewed bool
	}{{"inv_voided_later", feb10, false}, {"inv_voided_same_month", jan31, false}, {"inv_voided_previewed", jan31, true}} {
		id, voidedOn := v.id, v.voidedOn
		voided := newInvoice(id, "subs_standalone", "cust_2", asOf)
		require.NoError(t, invoices.CreateWithLineItems(ctx, voided))
		billInvoice(ctx, t, journal, voided, 100, 0, types.JournalEntryStatusDraft)
		err := journal.Post(ctx, testutil.NoJournalEntries, []*domainJournal.Entry{domainJournal.NewBuilder(nil).
			WithEventType(types.JournalEventInvoiceVoided).WithSource(types.RevRecEntityTypeInvoice, id).WithEntryStatus(types.JournalEntryStatusDraft).
			WithBusinessDate(voidedOn).WithCustomerID(voided.CustomerID).WithCurrency(voided.Currency).
			WithLines(domainJournal.LinesFrom([]domainJournal.Posting{
				{Account: types.LedgerAccountReceivable, Amount: decimal.NewFromInt(100)},
				{Account: types.LedgerAccountDeferredRevenue, Amount: decimal.NewFromInt(-100)},
			})).Build()})
		require.NoError(t, err)
		if !v.previewed {
			continue
		}
		err = journal.Post(ctx, testutil.NoJournalEntries, []*domainJournal.Entry{domainJournal.NewBuilder(nil).
			WithEventType(types.JournalEventRevenueEarned).WithSource(types.RevRecEntityTypeInvoice, id).WithEntryStatus(types.JournalEntryStatusPreview).
			WithBusinessDate(jan31).WithCustomerID(voided.CustomerID).WithCurrency(voided.Currency).
			WithLines(domainJournal.LinesFrom([]domainJournal.Posting{
				{Account: types.LedgerAccountDeferredRevenue, Amount: decimal.NewFromInt(-40)},
				{Account: types.LedgerAccountRevenue, Amount: decimal.NewFromInt(40)},
			})).Build()})
		require.NoError(t, err)
	}

	// +200 for Jan–Feb and −100 for March: once January earns 100 the balance is zero, yet February and March still post.
	offsetting := newInvoice("inv_offsetting", "subs_standalone", "cust_2", asOf)
	require.NoError(t, invoices.CreateWithLineItems(ctx, offsetting))
	for _, e := range []struct {
		eventType types.JournalEventType
		postings  []domainJournal.Posting
	}{
		{types.JournalEventInvoiceFinalized, []domainJournal.Posting{
			{Account: types.LedgerAccountReceivable, Amount: decimal.NewFromInt(-100)},
			{Account: types.LedgerAccountDeferredRevenue, Amount: decimal.NewFromInt(200)},
			{Account: types.LedgerAccountDeferredRevenue, Amount: decimal.NewFromInt(-100)},
		}},
		{types.JournalEventRevenueEarned, []domainJournal.Posting{
			{Account: types.LedgerAccountDeferredRevenue, Amount: decimal.NewFromInt(-100)},
			{Account: types.LedgerAccountRevenue, Amount: decimal.NewFromInt(100)},
		}},
	} {
		err := journal.Post(ctx, testutil.NoJournalEntries, []*domainJournal.Entry{domainJournal.NewBuilder(nil).
			WithEventType(e.eventType).WithSource(types.RevRecEntityTypeInvoice, offsetting.ID).WithEntryStatus(types.JournalEntryStatusDraft).
			WithBusinessDate(jan31).WithCustomerID(offsetting.CustomerID).WithCurrency(offsetting.Currency).
			WithLines(domainJournal.LinesFrom(e.postings)).Build()})
		require.NoError(t, err)
	}

	r := NewInvoiceRecognizer(testBilling(invoices, contracts, subs), journal, periods)
	weekAgo := asOf.AddDate(0, 0, -7)
	tests := []struct {
		name  string
		since time.Time
		scope domainJournal.Scope
		want  []string
	}{
		{name: "environment: recent standalone invoices and those changed since last month, also a fully earned one; not a contract's, an unreadable subscription's, a $0 one or one voided the month it was billed with no preview",
			since: weekAgo, want: []string{"inv_earned", "inv_late", "inv_offsetting", "inv_other_customer", "inv_over_earned", "inv_standalone", "inv_voided_later", "inv_voided_previewed", "inv_yearly_line"}},
		{name: "customer: all of the customer's standalone invoices, also a fully earned one", since: weekAgo, scope: domainJournal.Scope{CustomerID: "cust_1"}, want: []string{"inv_earned", "inv_late", "inv_old", "inv_standalone"}},
		{name: "recalculation: also a fully earned invoice, since it rebuilds revenue under the current settings", scope: domainJournal.Scope{CustomerID: "cust_1"},
			want: []string{"inv_earned", "inv_late", "inv_old", "inv_standalone"}},
		{name: "contract: no standalone invoices", scope: domainJournal.Scope{ContractID: "contract_1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			due, err := r.Units(ctx, scopeFilter(tt.scope, tt.since, asOf))
			require.NoError(t, err)
			require.Equal(t, tt.want, due)
		})
	}

	rebuild, err := r.Units(ctx, scopeFilter(domainJournal.Scope{EnvironmentID: "env_1"}, time.Time{}, asOf))
	require.NoError(t, err)
	require.Contains(t, rebuild, "inv_earned", "a full rebuild also visits a fully earned invoice")
}

func TestContractRecognizerUnitsScope(t *testing.T) {
	ctx := testutil.SetupContext()
	contracts := testutil.NewInMemoryContractStore()
	for id, customerID := range map[string]string{"contract_a": "cust_1", "contract_b": "cust_1", "contract_c": "cust_2"} {
		require.NoError(t, contracts.Create(ctx, domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID(id).WithCustomerID(customerID).
			WithContractStatus(types.ContractStatusActive).WithStatus(types.StatusPublished).Build()))
	}
	r := NewContractRecognizer(contracts, nil, nil, nil, nil, nil, nil)

	due, err := r.Units(ctx, scopeFilter(domainJournal.Scope{ContractID: "contract_c"}, time.Time{}, time.Now()))
	require.NoError(t, err)
	require.Equal(t, []string{"contract_c"}, due)

	due, err = r.Units(ctx, scopeFilter(domainJournal.Scope{CustomerID: "cust_1"}, time.Time{}, time.Now()))
	require.NoError(t, err)
	require.Equal(t, []string{"contract_a", "contract_b"}, due, "every contract of the customer")

	due, err = r.Units(ctx, scopeFilter(domainJournal.Scope{}, time.Time{}, time.Now()))
	require.NoError(t, err)
	require.Equal(t, []string{"contract_a", "contract_b", "contract_c"}, due, "every active contract")

	require.NoError(t, contracts.Create(ctx, domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID("contract_d").WithCustomerID("cust_3").
		WithContractStatus(types.ContractStatusCancelled).WithStatus(types.StatusPublished).Build()))
	due, err = r.Units(ctx, scopeFilter(domainJournal.Scope{ContractID: "contract_d"}, time.Time{}, time.Now()))
	require.NoError(t, err)
	require.Equal(t, []string{"contract_d"}, due, "a cancelled contract is visited, so its old revenue entries are removed")
}

func TestInvoiceRecognizer_AmortizationConfig(t *testing.T) {
	d := func(y int, m time.Month, day int) time.Time {
		return time.Date(y, m, day, 0, 0, 0, 0, time.UTC)
	}

	tests := []struct {
		name       string
		configured types.AmortizationMethod
		unbilled   bool
		want       map[string]string
	}{
		{
			name: "unset defaults to period_even_prorated",
			want: map[string]string{"2026-01-31": "54.56", "2026-02-28": "99.51", "2026-03-31": "99.5", "2026-04-30": "46.43"},
		},
		{
			name:       "daily override",
			configured: types.AmortizationDaily,
			want:       map[string]string{"2026-01-31": "56.67", "2026-02-28": "93.33", "2026-03-31": "103.33", "2026-04-30": "46.67"},
		},
		{
			name:       "period_even override",
			configured: types.AmortizationPeriodEven,
			want:       map[string]string{"2026-01-31": "100", "2026-02-28": "100", "2026-03-31": "100"},
		},
		{
			name:     "nothing before billing posts the invoice",
			unbilled: true,
			want:     map[string]string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			invoices := testutil.NewInMemoryInvoiceStore()
			subs := testutil.NewInMemorySubscriptionStore()
			require.NoError(t, subs.Create(ctx, &subscription.Subscription{SubscriptionStatus: types.SubscriptionStatusActive,
				ID:        "subs_1",
				Timezone:  "UTC",
				BaseModel: types.GetDefaultBaseModel(ctx),
			}))
			inv := &invoice.Invoice{
				ID:             "inv_1",
				CustomerID:     "cust_1",
				SubscriptionID: lo.ToPtr("subs_1"),
				InvoiceStatus:  types.InvoiceStatusFinalized,
				Currency:       "usd",
				Subtotal:       decimal.NewFromInt(300),
				Total:          decimal.NewFromInt(300),
				FinalizedAt:    lo.ToPtr(d(2026, 1, 15)),
				EnvironmentID:  types.GetEnvironmentID(ctx),
				BaseModel:      types.GetDefaultBaseModel(ctx),
				LineItems: []*invoice.InvoiceLineItem{{
					ID:                     "li_1",
					SubscriptionLineItemID: lo.ToPtr("sli_1"),
					Amount:                 decimal.NewFromInt(300),
					PeriodStart:            lo.ToPtr(d(2026, 1, 15)),
					PeriodEnd:              lo.ToPtr(d(2026, 4, 15)),
					EnvironmentID:          types.GetEnvironmentID(ctx),
					BaseModel:              types.GetDefaultBaseModel(ctx),
				}},
			}
			require.NoError(t, invoices.CreateWithLineItems(ctx, inv))

			periodStore := testutil.NewInMemoryAccountingPeriodStore()
			periods := accountingperiodsvc.NewAccountingPeriodService(periodStore)
			store := testutil.NewInMemoryJournalStore(periodStore)
			if !tt.unbilled {
				err := journalsvc.NewJournalService(store, periods).Post(ctx, testutil.NoJournalEntries, []*domainJournal.Entry{domainJournal.NewBuilder(nil).
					WithEventType(types.JournalEventInvoiceFinalized).WithSource(types.RevRecEntityTypeInvoice, inv.ID).WithEntryStatus(types.JournalEntryStatusDraft).
					WithBusinessDate(d(2026, 1, 15)).WithCustomerID(inv.CustomerID).WithCurrency(inv.Currency).
					WithLines(domainJournal.LinesFrom([]domainJournal.Posting{
						{Account: types.LedgerAccountReceivable, Amount: decimal.NewFromInt(-300)},
						{Account: types.LedgerAccountDeferredRevenue, Amount: decimal.NewFromInt(300)},
					})).Build()})
				require.NoError(t, err)
			}
			r := NewInvoiceRecognizer(testBilling(invoices, testutil.NewInMemoryContractStore(), subs),
				journalsvc.NewJournalService(store, periods), periods)

			entries, err := r.Recognize(ctx, inv.ID, d(2026, 5, 1), RecognizeOptions{Amortization: tt.configured})
			if tt.unbilled {
				require.ErrorIs(t, err, errBillingPending)
				return
			}
			require.NoError(t, err)

			got := map[string]string{}
			for _, e := range entries {
				for _, l := range e.Lines() {
					if l.Account() == types.LedgerAccountRevenue {
						date := e.BusinessDate().Format("2006-01-02")
						require.NotContains(t, got, date, "one entry per month")
						got[date] = l.Net().String()
					}
				}
			}
			require.Equal(t, tt.want, got)
		})
	}
}

func TestRecognizerUnitsFilter(t *testing.T) {
	ctx := testutil.SetupContext()
	invoices := testutil.NewInMemoryInvoiceStore()
	subs := testutil.NewInMemorySubscriptionStore()
	contracts := testutil.NewInMemoryContractStore()
	journal, _, _ := newBillingJournal()

	for _, id := range []string{"subs_standalone", "subs_other", "subs_contract"} {
		require.NoError(t, subs.Create(ctx, &subscription.Subscription{SubscriptionStatus: types.SubscriptionStatusActive, ID: id, BaseModel: types.GetDefaultBaseModel(ctx)}))
	}
	require.NoError(t, contracts.CreateWithAssociation(ctx,
		domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID("contract_usd").WithCustomerID("cust_1").WithCurrency("usd").
			WithContractStatus(types.ContractStatusActive).WithStatus(types.StatusPublished).Build(),
		domainContract.NewAssociationBuilder(nil).WithID("assoc_1").WithEntityType(types.RevRecEntityTypeSubscription).
			WithEntityID("subs_contract").WithStatus(types.StatusPublished).Build()))
	require.NoError(t, contracts.Create(ctx, domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID("contract_eur").WithCustomerID("cust_2").WithCurrency("eur").
		WithContractStatus(types.ContractStatusEnded).WithStatus(types.StatusPublished).Build()))
	require.NoError(t, contracts.Create(ctx, domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID("contract_draft").WithCustomerID("cust_1").WithCurrency("usd").
		WithContractStatus(types.ContractStatusDraft).WithStatus(types.StatusPublished).Build()))

	for _, inv := range []*invoice.Invoice{
		{ID: "inv_usd_1", CustomerID: "cust_1", SubscriptionID: lo.ToPtr("subs_standalone"), InvoiceStatus: types.InvoiceStatusFinalized, Currency: "usd", EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)},
		{ID: "inv_usd_2", CustomerID: "cust_2", SubscriptionID: lo.ToPtr("subs_standalone"), InvoiceStatus: types.InvoiceStatusFinalized, Currency: "usd", EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)},
		{ID: "inv_eur", CustomerID: "cust_1", SubscriptionID: lo.ToPtr("subs_standalone"), InvoiceStatus: types.InvoiceStatusFinalized, Currency: "eur", EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)},
		{ID: "inv_contract", CustomerID: "cust_1", SubscriptionID: lo.ToPtr("subs_contract"), InvoiceStatus: types.InvoiceStatusFinalized, Currency: "usd", EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)},
		{ID: "inv_void", CustomerID: "cust_1", SubscriptionID: lo.ToPtr("subs_standalone"), InvoiceStatus: types.InvoiceStatusVoided, Currency: "usd", EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)},
		{ID: "inv_other", CustomerID: "cust_1", SubscriptionID: lo.ToPtr("subs_other"), InvoiceStatus: types.InvoiceStatusFinalized, Currency: "usd", EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)},
	} {
		require.NoError(t, invoices.CreateWithLineItems(ctx, inv))
		billInvoice(ctx, t, journal, inv, 100, 0, types.JournalEntryStatusDraft)
	}

	cRec := NewContractRecognizer(contracts, nil, nil, nil, subs, nil, nil)
	iRec := NewInvoiceRecognizer(testBilling(invoices, contracts, subs), journal, nil)

	require.Equal(t, RecognizerKindContract, cRec.Kind())
	require.Equal(t, RecognizerKindInvoice, iRec.Kind())

	cIDs, err := cRec.Units(ctx, UnitFilter{Currency: "usd"})
	require.NoError(t, err)
	require.Equal(t, []string{"contract_usd"}, cIDs)

	iIDs, err := iRec.Units(ctx, UnitFilter{Currency: "usd"})
	require.NoError(t, err)
	require.Equal(t, []string{"inv_other", "inv_usd_1", "inv_usd_2", "inv_void"}, iIDs)

	iCust, err := iRec.Units(ctx, UnitFilter{Currency: "usd", CustomerIDs: []string{"cust_1"}})
	require.NoError(t, err)
	require.Equal(t, []string{"inv_other", "inv_usd_1", "inv_void"}, iCust)

	iSub, err := iRec.Units(ctx, UnitFilter{Currency: "usd", SubscriptionIDs: []string{"subs_standalone"}})
	require.NoError(t, err)
	require.Equal(t, []string{"inv_usd_1", "inv_usd_2", "inv_void"}, iSub)

	cSub, err := cRec.Units(ctx, UnitFilter{Currency: "usd", SubscriptionIDs: []string{"subs_contract"}})
	require.NoError(t, err)
	require.Empty(t, cSub, "contract revenue is not matched by subscription")

	iScopedContract, err := iRec.Units(ctx, UnitFilter{Currency: "usd", ContractIDs: []string{"contract_usd"}})
	require.NoError(t, err)
	require.Empty(t, iScopedContract)
}

// newBillingJournal is an in-memory journal with its store and accounting periods.
func newBillingJournal() (journalsvc.JournalService, *testutil.InMemoryJournalStore, accountingperiodsvc.AccountingPeriodService) {
	periodStore := testutil.NewInMemoryAccountingPeriodStore()
	periods := accountingperiodsvc.NewAccountingPeriodService(periodStore)
	store := testutil.NewInMemoryJournalStore(periodStore)
	return journalsvc.NewJournalService(store, periods), store, periods
}

// billInvoice posts the invoice's billing entry deferring billed, then a recognition earning earned of it, both in status.
func billInvoice(ctx context.Context, t *testing.T, journal journalsvc.JournalService, inv *invoice.Invoice, billed, earned int64, status types.JournalEntryStatus) {
	date := time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)
	post := func(eventType types.JournalEventType, postings []domainJournal.Posting) {
		err := journal.Post(ctx, testutil.NoJournalEntries, []*domainJournal.Entry{domainJournal.NewBuilder(nil).
			WithEventType(eventType).WithSource(types.RevRecEntityTypeInvoice, inv.ID).WithEntryStatus(status).
			WithBusinessDate(date).WithCustomerID(inv.CustomerID).WithCurrency(inv.Currency).
			WithLines(domainJournal.LinesFrom(postings)).Build()})
		require.NoError(t, err)
	}
	post(types.JournalEventInvoiceFinalized, []domainJournal.Posting{
		{Account: types.LedgerAccountReceivable, Amount: decimal.NewFromInt(-billed)},
		{Account: types.LedgerAccountDeferredRevenue, Amount: decimal.NewFromInt(billed)},
	})
	if earned != 0 {
		post(types.JournalEventRevenueEarned, []domainJournal.Posting{
			{Account: types.LedgerAccountDeferredRevenue, Amount: decimal.NewFromInt(-earned)},
			{Account: types.LedgerAccountRevenue, Amount: decimal.NewFromInt(earned)},
		})
	}
}

func testBilling(invoices invoice.Repository, contracts contractRepo.Repository, subs subscription.Repository) billingsvc.BillingAccountingService {
	return billingsvc.NewBillingAccountingService(invoices, testutil.NewInMemoryCreditNoteStore(), testutil.NewInMemoryPaymentStore(), testutil.NewInMemoryRefundStore(),
		testutil.NewInMemoryTaxAppliedStore(), subs, testutil.NewInMemoryCustomerStore(), contracts, nil)
}
