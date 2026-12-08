package recognition

import (
	"testing"
	"time"

	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	accountingperiodsvc "github.com/flexprice/flexprice/internal/ee/service/accountingperiod"
	journalsvc "github.com/flexprice/flexprice/internal/ee/service/journal"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestInvoiceRecognizerDue(t *testing.T) {
	ctx := testutil.SetupContext()
	asOf := time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC)
	invoices := testutil.NewInMemoryInvoiceStore()
	subs := testutil.NewInMemorySubscriptionStore()
	contracts := testutil.NewInMemoryContractStore()

	for _, id := range []string{"subs_standalone", "subs_contract"} {
		require.NoError(t, subs.Create(ctx, &subscription.Subscription{ID: id, BaseModel: types.GetDefaultBaseModel(ctx)}))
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
		// Ended long ago and unchanged since the run's window: due only for a customer run.
		newInvoice("inv_old", "subs_standalone", "cust_1", asOf.AddDate(-1, 0, 0)),
		newInvoice("inv_other_customer", "subs_standalone", "cust_2", asOf),
		late,
	} {
		require.NoError(t, invoices.CreateWithLineItems(ctx, inv))
	}

	r := NewInvoiceRecognizer(invoices, nil, testutil.NewInMemoryTaxAppliedStore(), contracts, nil, nil, subs, testutil.NewInMemoryCustomerStore(), nil)
	weekAgo := asOf.AddDate(0, 0, -7)
	tests := []struct {
		name  string
		since time.Time
		scope Scope
		want  []string
	}{
		{name: "environment: recent standalone invoices and those changed since last month; not a contract's, nor an unreadable subscription's",
			since: weekAgo, want: []string{"inv_late", "inv_other_customer", "inv_standalone"}},
		{name: "customer: all of the customer's standalone invoices", since: weekAgo, scope: Scope{CustomerID: "cust_1"}, want: []string{"inv_late", "inv_old", "inv_standalone"}},
		{name: "contract: no standalone invoices", scope: Scope{ContractID: "contract_1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			due, err := r.Due(ctx, tt.since, asOf, tt.scope)
			require.NoError(t, err)
			require.Equal(t, tt.want, due)
		})
	}
}

func TestContractRecognizerDueScope(t *testing.T) {
	ctx := testutil.SetupContext()
	contracts := testutil.NewInMemoryContractStore()
	for id, customerID := range map[string]string{"contract_a": "cust_1", "contract_b": "cust_1", "contract_c": "cust_2"} {
		require.NoError(t, contracts.Create(ctx, domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID(id).WithCustomerID(customerID).
			WithContractStatus(types.ContractStatusActive).WithStatus(types.StatusPublished).Build()))
	}
	// A contract made per subscription before contract upload, with no document.
	require.NoError(t, contracts.Create(ctx, domainContract.NewBuilder(nil).WithID("contract_legacy").WithCustomerID("cust_1").
		WithContractStatus(types.ContractStatusActive).WithStatus(types.StatusPublished).Build()))
	r := NewContractRecognizer(contracts, nil, nil, nil, nil, testutil.NewInMemoryInvoiceStore(), nil, nil)

	due, err := r.Due(ctx, time.Time{}, time.Now(), Scope{ContractID: "contract_c"})
	require.NoError(t, err)
	require.Equal(t, []string{"contract_c"}, due)

	due, err = r.Due(ctx, time.Time{}, time.Now(), Scope{CustomerID: "cust_1"})
	require.NoError(t, err)
	require.Equal(t, []string{"contract_a", "contract_b"}, due, "every contract of the customer but the legacy one")

	due, err = r.Due(ctx, time.Time{}, time.Now(), Scope{ContractID: "contract_legacy"})
	require.NoError(t, err)
	require.Empty(t, due, "a legacy contract is never recognized")

	due, err = r.Due(ctx, time.Time{}, time.Now(), Scope{})
	require.NoError(t, err)
	require.Equal(t, []string{"contract_a", "contract_b", "contract_c"}, due, "every active contract but the legacy one")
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
			settingsStore := testutil.NewInMemorySettingsStore()
			if tt.configured != "" {
				require.NoError(t, settingsStore.Create(ctx, &settings.Setting{
					ID:            "setting_revrec",
					Key:           types.SettingKeyRevenueRecognitionConfig,
					Value:         map[string]any{"enabled": true, "amortization_method": string(tt.configured)},
					EnvironmentID: types.GetEnvironmentID(ctx),
					BaseModel:     types.GetDefaultBaseModel(ctx),
				}))
			}

			require.NoError(t, subs.Create(ctx, &subscription.Subscription{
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
				_, err := journalsvc.NewJournalService(store, periods).Post(ctx, domainJournal.NewBuilder(nil).
					WithEventType(types.JournalEventInvoiceFinalized).WithSource(types.RevRecEntityTypeInvoice, inv.ID).WithEntryStatus(types.JournalEntryStatusDraft).
					WithBusinessDate(d(2026, 1, 15)).WithCustomerID(inv.CustomerID).WithCurrency(inv.Currency).
					WithLines(domainJournal.LinesFrom([]domainJournal.Posting{
						{Account: types.LedgerAccountReceivable, Amount: decimal.NewFromInt(-300)},
						{Account: types.LedgerAccountDeferredRevenue, Amount: decimal.NewFromInt(300)},
					})).Build())
				require.NoError(t, err)
			}
			r := NewInvoiceRecognizer(invoices, nil, testutil.NewInMemoryTaxAppliedStore(), testutil.NewInMemoryContractStore(),
				store, periods, subs, testutil.NewInMemoryCustomerStore(), settingsStore)

			entries, err := r.Recognize(ctx, inv.ID, d(2026, 5, 1), RecognizeOptions{})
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

func TestRecognizerMatch(t *testing.T) {
	ctx := testutil.SetupContext()
	invoices := testutil.NewInMemoryInvoiceStore()
	subs := testutil.NewInMemorySubscriptionStore()
	contracts := testutil.NewInMemoryContractStore()

	for _, id := range []string{"subs_standalone", "subs_other", "subs_contract"} {
		require.NoError(t, subs.Create(ctx, &subscription.Subscription{ID: id, BaseModel: types.GetDefaultBaseModel(ctx)}))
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
	}

	cRec := NewContractRecognizer(contracts, nil, nil, nil, nil, invoices, subs, nil)
	iRec := NewInvoiceRecognizer(invoices, nil, testutil.NewInMemoryTaxAppliedStore(), contracts, nil, nil, subs, nil, nil)

	require.Equal(t, RecognizerKindContract, cRec.Kind())
	require.Equal(t, RecognizerKindInvoice, iRec.Kind())

	cIDs, err := cRec.Match(ctx, ForecastFilter{Currency: "usd"})
	require.NoError(t, err)
	require.Equal(t, []string{"contract_usd"}, cIDs)

	iIDs, err := iRec.Match(ctx, ForecastFilter{Currency: "usd"})
	require.NoError(t, err)
	require.Equal(t, []string{"inv_other", "inv_usd_1", "inv_usd_2", "inv_void"}, iIDs)

	iCust, err := iRec.Match(ctx, ForecastFilter{Currency: "usd", CustomerIDs: []string{"cust_1"}})
	require.NoError(t, err)
	require.Equal(t, []string{"inv_other", "inv_usd_1", "inv_void"}, iCust)

	iSub, err := iRec.Match(ctx, ForecastFilter{Currency: "usd", SubscriptionIDs: []string{"subs_standalone"}})
	require.NoError(t, err)
	require.Equal(t, []string{"inv_usd_1", "inv_usd_2", "inv_void"}, iSub)

	cSub, err := cRec.Match(ctx, ForecastFilter{Currency: "usd", SubscriptionIDs: []string{"subs_contract"}})
	require.NoError(t, err)
	require.Empty(t, cSub, "contract revenue is not matched by subscription")

	iScopedContract, err := iRec.Match(ctx, ForecastFilter{Currency: "usd", ContractIDs: []string{"contract_usd"}})
	require.NoError(t, err)
	require.Empty(t, iScopedContract)
}
