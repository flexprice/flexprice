package revrec_test

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	domainAccounting "github.com/flexprice/flexprice/internal/domain/accounting"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/creditnote"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	domainPOB "github.com/flexprice/flexprice/internal/domain/pob"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/taxapplied"
	accountingsvc "github.com/flexprice/flexprice/internal/ee/service/accounting"
	accountingperiodsvc "github.com/flexprice/flexprice/internal/ee/service/accountingperiod"
	billingsvc "github.com/flexprice/flexprice/internal/ee/service/billing"
	contractsvc "github.com/flexprice/flexprice/internal/ee/service/contract"
	journalsvc "github.com/flexprice/flexprice/internal/ee/service/journal"
	pobsvc "github.com/flexprice/flexprice/internal/ee/service/pob"
	"github.com/flexprice/flexprice/internal/ee/service/revrec"
	ierr "github.com/flexprice/flexprice/internal/errors"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
)

const testSubscriptionID = "subs_1"

type testSources struct {
	taxes    []*taxapplied.TaxApplied
	invoices []*invoice.Invoice
	pob1     *domainPOB.PerformanceObligation
	pobs     []*domainPOB.PerformanceObligation
	prices   []*price.Price
	// wrapSubs changes the subscription repository the revenue service reads.
	wrapSubs func(subscription.Repository) subscription.Repository
}

// asOfRevenue recalculates as of the time a test sets; the accounting service itself always uses now.
type asOfRevenue struct {
	revrec.RevenueRecognitionService
	asOf time.Time
}

func (r *asOfRevenue) RunRecognition(ctx context.Context, req revrec.RecognitionRunRequest) error {
	req.AsOf = r.asOf
	return r.RevenueRecognitionService.RunRecognition(ctx, req)
}

type testAccounting struct {
	accountingsvc.AccountingService
	billing billingsvc.BillingAccountingService
}

func (a testAccounting) Handle(ctx context.Context, events []domainAccounting.Event) error {
	return a.HandleEvents(ctx, accountingsvc.HandleEventsRequest{Events: events})
}

// Reconcile is a recognition run for the scope, or for the environment when the scope is empty.
func (a testAccounting) Reconcile(ctx context.Context, since time.Time, scope domainJournal.Scope) error {
	if scope.IsEmpty() {
		scope.EnvironmentID = types.GetEnvironmentID(ctx)
	}
	events, err := a.billing.EventsSince(ctx, since, scope)
	if err != nil {
		return err
	}
	return a.HandleEvents(ctx, accountingsvc.HandleEventsRequest{Events: events, Scope: scope, Since: since})
}

type testStack struct {
	svc           revrec.RevenueRecognitionService
	revenue       *asOfRevenue
	journal       journalsvc.JournalService
	accounting    testAccounting
	periods       accountingperiodsvc.AccountingPeriodService
	store         *testutil.InMemoryJournalStore
	contracts     *testutil.InMemoryContractStore
	pobs          *testutil.InMemoryPOBStore
	invoices      *testutil.InMemoryInvoiceStore
	creditNotes   *testutil.InMemoryCreditNoteStore
	payments      *testutil.InMemoryPaymentStore
	refunds       *testutil.InMemoryRefundStore
	subs          *testutil.InMemorySubscriptionStore
	customers     *testutil.InMemoryCustomerStore
	settingsStore *testutil.InMemorySettingsStore
	pobService    pobsvc.PerformanceObligationService
	contractRec   revrec.Recognizer
	invoiceRec    revrec.Recognizer
}

func (st *testStack) handleCreditNote(ctx context.Context, cn *creditnote.CreditNote) error {
	if _, err := st.creditNotes.Get(ctx, cn.ID); err != nil {
		if err := st.creditNotes.CreateWithLineItems(ctx, cn); err != nil {
			return err
		}
	}
	return st.accounting.Handle(ctx, billingsvc.CreditNoteEvents(cn))
}

func newTestStack(t *testing.T, ctx context.Context, src testSources) *testStack {
	periodStore := testutil.NewInMemoryAccountingPeriodStore()
	store := testutil.NewInMemoryJournalStore(periodStore)
	periods := accountingperiodsvc.NewAccountingPeriodService(periodStore)
	contracts := testutil.NewInMemoryContractStore()
	pobs := testutil.NewInMemoryPOBStore(contracts)
	subs := testutil.NewInMemorySubscriptionStore()
	customers := testutil.NewInMemoryCustomerStore()

	ist := "Asia/Kolkata"
	require.NoError(t, subs.Create(ctx, &subscription.Subscription{SubscriptionStatus: types.SubscriptionStatusActive, ID: testSubscriptionID, Timezone: ist, BaseModel: types.GetDefaultBaseModel(ctx)}))
	require.NoError(t, customers.Create(ctx, &customer.Customer{ID: "cust_1", Timezone: ist, BaseModel: types.GetDefaultBaseModel(ctx)}))
	c := domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID("contract_1").WithCustomerID("cust_1").WithCurrency("usd").
		WithContractStatus(types.ContractStatusActive).WithStatus(types.StatusPublished).Build()
	require.NoError(t, contracts.CreateWithAssociation(ctx, c, domainContract.NewAssociationBuilder(nil).
		WithID("contract_assoc_1").WithEntityType(types.RevRecEntityTypeSubscription).WithEntityID(testSubscriptionID).WithStatus(types.StatusPublished).Build()))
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
	settingsStore := testutil.NewInMemorySettingsStore()
	journal := journalsvc.NewJournalService(store, periods)
	pobService := pobsvc.NewPerformanceObligationService(pobs, contracts, subs, invoices, creditNotes, taxes, prices, settingsStore, journal)
	payments := testutil.NewInMemoryPaymentStore()
	refunds := testutil.NewInMemoryRefundStore()
	billing := billingsvc.NewFlexpriceBillingAccountingService(invoices, creditNotes, payments, refunds, taxes, subs, customers, contracts, pobService)
	subRepo := subscription.Repository(subs)
	if src.wrapSubs != nil {
		subRepo = src.wrapSubs(subs)
	}
	svc := revrec.NewRevenueRecognitionService(testutil.NewMockPostgresClient(nil), journal, contractsvc.NewContractService(contracts), pobService, periods,
		contracts, invoices, creditNotes, taxes, subRepo, customers, settingsStore, nil, nil)
	revenue := &asOfRevenue{RevenueRecognitionService: svc}
	accounting := testAccounting{billing: billing,
		AccountingService: accountingsvc.NewAccountingService(testutil.NewMockPostgresClient(nil), journal, billing, revenue)}

	return &testStack{
		svc:           svc,
		revenue:       revenue,
		payments:      payments,
		refunds:       refunds,
		journal:       journal,
		accounting:    accounting,
		periods:       periods,
		store:         store,
		contracts:     contracts,
		pobs:          pobs,
		invoices:      invoices,
		creditNotes:   creditNotes,
		subs:          subs,
		customers:     customers,
		settingsStore: settingsStore,
		pobService:    pobService,
		contractRec:   revrec.NewContractRecognizer(contracts, pobService, periods, journal, subs, customers),
		invoiceRec:    revrec.NewInvoiceRecognizer(invoices, creditNotes, taxes, contracts, journal, periods, subs, customers),
	}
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

func lineSummary(e *domainJournal.Entry) []string {
	return lo.Map(e.Lines(), func(l *domainJournal.Line, _ int) string {
		return strings.TrimSpace(fmt.Sprintf("%s %s %s %s", l.Direction(), l.Account(), l.Amount(), l.POBID()))
	})
}

func inIST(m time.Month, day int) time.Time {
	ist, _ := time.LoadLocation("Asia/Kolkata")
	return time.Date(2026, m, day, 0, 0, 0, 0, ist)
}

func pobBalances(t *testing.T, ctx context.Context, store *testutil.InMemoryJournalStore, m time.Month, day int) map[types.LedgerAccountKey]string {
	saved, err := store.InMemoryStore.List(ctx, nil, nil, nil)
	require.NoError(t, err)

	balances := map[types.LedgerAccountKey]decimal.Decimal{
		types.LedgerAccountDeferredRevenue: decimal.Zero, types.LedgerAccountUnbilledReceivable: decimal.Zero, types.LedgerAccountRevenue: decimal.Zero,
	}
	for _, e := range saved {
		if e.BusinessDate().After(time.Date(2026, m, day, 0, 0, 0, 0, time.UTC)) {
			continue
		}
		for _, l := range e.Lines() {
			if l.POBID() == "pob_1" {
				balances[l.Account()] = balances[l.Account()].Add(l.Account().NormalBalance(l.Net()))
			}
		}
	}
	return lo.MapValues(balances, func(v decimal.Decimal, _ types.LedgerAccountKey) string { return v.String() })
}

func subscriptionInvoice(ctx context.Context, id string, invoiceType types.InvoiceType, amount int64, finalizedAt, periodStart, periodEnd time.Time) *invoice.Invoice {
	return &invoice.Invoice{ID: id, CustomerID: "cust_1", SubscriptionID: lo.ToPtr(testSubscriptionID), InvoiceType: invoiceType,
		InvoiceStatus: types.InvoiceStatusFinalized, Currency: "usd", Subtotal: decimal.NewFromInt(amount), Total: decimal.NewFromInt(amount),
		FinalizedAt: lo.ToPtr(finalizedAt), EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
		LineItems: []*invoice.InvoiceLineItem{{ID: id + "_line", SubscriptionLineItemID: lo.ToPtr("sli_1"), PriceID: linePrice(lo.ToPtr("sli_1")), Amount: decimal.NewFromInt(amount),
			PeriodStart: lo.ToPtr(periodStart), PeriodEnd: lo.ToPtr(periodEnd), EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)}}}
}

func TestRecognizeExample1(t *testing.T) {
	ctx := testutil.SetupContext()
	annual := subscriptionInvoice(ctx, "inv_annual", types.InvoiceTypeSubscription, 1200, inIST(time.January, 1), inIST(time.January, 1), inIST(time.January, 1).AddDate(1, 0, 0))
	st := newTestStack(t, ctx, testSources{invoices: []*invoice.Invoice{annual}})
	require.NoError(t, st.accounting.Handle(ctx, billingsvc.InvoiceEvents(annual)))

	recognize := func(m time.Month, day int) []*domainJournal.Entry {
		err := st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: inIST(m, day).Add(2 * time.Hour), Scope: domainJournal.Scope{ContractID: "contract_1"}})
		require.NoError(t, err)
		saved, err := st.store.List(ctx, &journalRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter(),
			EventTypes: []types.JournalEventType{types.JournalEventRevenueEarned, types.JournalEventRevenueOffset}})
		require.NoError(t, err)
		return saved
	}

	janPreview := recognize(time.January, 20)
	require.Len(t, janPreview, 1, "open month writes a preview entry")
	require.Equal(t, types.JournalEntryStatusPreview, janPreview[0].EntryStatus())
	require.Equal(t, "2026-01-19", janPreview[0].BusinessDate().Format(time.DateOnly))

	saved := recognize(time.February, 1)
	require.Len(t, saved, 1, "ended month replaces preview with draft")
	require.Equal(t, types.JournalEntryStatusDraft, saved[0].EntryStatus())
	require.Equal(t, types.JournalEventRevenueEarned, saved[0].EventType())
	require.Equal(t, "2026-01-31", saved[0].BusinessDate().Format(time.DateOnly))
	require.Equal(t, types.RevRecEntityTypePOB, saved[0].SourceEntityType())
	require.Empty(t, saved[0].IdempotencyKey())
	require.ElementsMatch(t, []string{"debit deferred_revenue 100 pob_1", "credit revenue 100 pob_1"}, lineSummary(saved[0]))
	for _, l := range saved[0].Lines() {
		require.Equal(t, "prod_1", l.ProductID(), "the prepaid entry carries the POB's product")
		require.Empty(t, l.InvoiceLineItemID())
	}

	feb2 := recognize(time.February, 2)
	require.Len(t, lo.Filter(feb2, func(e *domainJournal.Entry, _ int) bool { return e.EntryStatus() == types.JournalEntryStatusDraft }), 1, "a rerun posts no duplicate draft")
	require.Len(t, lo.Filter(feb2, func(e *domainJournal.Entry, _ int) bool { return e.EntryStatus() == types.JournalEntryStatusPreview }), 1, "open February writes a preview entry")

	mar1 := recognize(time.March, 1)
	require.Len(t, mar1, 2, "February replaces preview with its draft entry")
	for _, e := range mar1 {
		require.Equal(t, types.JournalEntryStatusDraft, e.EntryStatus())
	}

	require.Equal(t, map[types.LedgerAccountKey]string{types.LedgerAccountDeferredRevenue: "1100", types.LedgerAccountUnbilledReceivable: "0", types.LedgerAccountRevenue: "100"},
		pobBalances(t, ctx, st.store, time.January, 31))
	require.Equal(t, map[types.LedgerAccountKey]string{types.LedgerAccountDeferredRevenue: "1000", types.LedgerAccountUnbilledReceivable: "0", types.LedgerAccountRevenue: "200"},
		pobBalances(t, ctx, st.store, time.February, 28))

	t.Run("a backdated billing cut lowers what is billed, not what is earned", func(t *testing.T) {
		cut := subscriptionInvoice(ctx, "inv_cut", types.InvoiceTypeOneOff, -10, inIST(time.March, 1), inIST(time.January, 1), inIST(time.February, 1))
		require.NoError(t, st.invoices.CreateWithLineItems(ctx, cut))
		require.NoError(t, st.accounting.Handle(ctx, billingsvc.InvoiceEvents(cut)))

		mar2 := recognize(time.March, 2)
		drafts := lo.Filter(mar2, func(e *domainJournal.Entry, _ int) bool { return e.EntryStatus() == types.JournalEntryStatusDraft })
		require.Len(t, drafts, 2, "no correction: the allocation still earns 100 a month")
		require.Equal(t, map[types.LedgerAccountKey]string{types.LedgerAccountDeferredRevenue: "986.77", types.LedgerAccountUnbilledReceivable: "0", types.LedgerAccountRevenue: "203.23"},
			pobBalances(t, ctx, st.store, time.March, 1))
	})
}

func TestRecognizeDryRun(t *testing.T) {
	tests := []struct {
		name       string
		recognized *time.Time
		previewAt  time.Time
		want       []string
	}{
		{
			name:      "nothing posted: January and February to date",
			previewAt: inIST(time.February, 15),
			want:      []string{"2026-01-31 revenue_earned 100", "2026-02-14 revenue_earned 50"},
		},
		{
			name:       "January posted: February to date only",
			recognized: lo.ToPtr(inIST(time.February, 1)),
			previewAt:  inIST(time.February, 15),
			want:       []string{"2026-02-14 revenue_earned 50"},
		},
		{
			name:      "on the 1st the open month has no days",
			previewAt: inIST(time.March, 1),
			want:      []string{"2026-01-31 revenue_earned 100", "2026-02-28 revenue_earned 100"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			annual := subscriptionInvoice(ctx, "inv_annual", types.InvoiceTypeSubscription, 1200, inIST(time.January, 1), inIST(time.January, 1), inIST(time.January, 1).AddDate(1, 0, 0))
			st := newTestStack(t, ctx, testSources{invoices: []*invoice.Invoice{annual}})
			st.revenue.asOf = inIST(time.January, 1)
			require.NoError(t, st.accounting.Handle(ctx, billingsvc.InvoiceEvents(annual)))
			if tt.recognized != nil {
				err := st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: tt.recognized.Add(2 * time.Hour), Scope: domainJournal.Scope{ContractID: "contract_1"}})
				require.NoError(t, err)
			}
			before, err := st.store.Count(ctx, journalRepo.NewFilter())
			require.NoError(t, err)

			preview, err := st.contractRec.Recognize(ctx, "contract_1", tt.previewAt.Add(2*time.Hour), revrec.RecognizeOptions{ExcludeStatuses: []types.JournalEntryStatus{types.JournalEntryStatusPreview}})
			require.NoError(t, err)

			require.ElementsMatch(t, tt.want, lo.Map(preview, func(e *domainJournal.Entry, _ int) string {
				return fmt.Sprintf("%s %s %s", e.BusinessDate().Format(time.DateOnly), e.EventType(), e.Lines()[0].Amount())
			}))
			after, err := st.store.Count(ctx, journalRepo.NewFilter())
			require.NoError(t, err)
			require.Equal(t, before, after, "a dry run saves nothing")
		})
	}
}

func TestRecognizeExample2(t *testing.T) {
	for _, invoicesFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("invoices posted first: %v", invoicesFirst), func(t *testing.T) {
			ctx := testutil.SetupContext()
			january := subscriptionInvoice(ctx, "inv_jan", types.InvoiceTypeSubscription, 300, inIST(time.February, 1).Add(5*time.Minute), inIST(time.January, 1), inIST(time.February, 1))
			february := subscriptionInvoice(ctx, "inv_feb", types.InvoiceTypeSubscription, 250, inIST(time.March, 1).Add(5*time.Minute), inIST(time.February, 1), inIST(time.March, 1))
			st := newTestStack(t, ctx, testSources{invoices: []*invoice.Invoice{january, february}, pob1: testPOB1(decimal.NewFromInt(550), inIST(time.March, 1))})

			postInvoices := func() {
				require.NoError(t, st.accounting.Handle(ctx, billingsvc.InvoiceEvents(january)))
				require.NoError(t, st.accounting.Handle(ctx, billingsvc.InvoiceEvents(february)))
			}
			if invoicesFirst {
				postInvoices()
			}
			err := st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: inIST(time.February, 1).Add(2 * time.Hour), Scope: domainJournal.Scope{ContractID: "contract_1"}})
			require.NoError(t, err)
			err = st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: inIST(time.March, 1).Add(2 * time.Hour), Scope: domainJournal.Scope{ContractID: "contract_1"}})
			require.NoError(t, err)
			if !invoicesFirst {
				postInvoices()
				err := st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: inIST(time.March, 2).Add(2 * time.Hour), Scope: domainJournal.Scope{ContractID: "contract_1"}})
				require.NoError(t, err)
			}

			require.Equal(t, map[types.LedgerAccountKey]string{types.LedgerAccountDeferredRevenue: "0", types.LedgerAccountUnbilledReceivable: "275", types.LedgerAccountRevenue: "275"},
				pobBalances(t, ctx, st.store, time.January, 31), "nothing billed by Jan 31")
			require.Equal(t, map[types.LedgerAccountKey]string{types.LedgerAccountDeferredRevenue: "0", types.LedgerAccountUnbilledReceivable: "250", types.LedgerAccountRevenue: "550"},
				pobBalances(t, ctx, st.store, time.February, 28))

			recognized, err := st.store.List(ctx, &journalRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter(),
				EventTypes: []types.JournalEventType{types.JournalEventRevenueEarned, types.JournalEventRevenueOffset}})
			require.NoError(t, err)
			require.NotEmpty(t, recognized)
			for _, e := range recognized {
				for _, l := range e.Lines() {
					require.Equal(t, "prod_1", l.ProductID(), "%s %s carries the POB's product", e.EventType(), l.Account())
					require.Empty(t, l.InvoiceLineItemID(), "a POB line names no invoice line")
				}
			}
		})
	}
}

func TestRunRecognition(t *testing.T) {
	ctx := testutil.SetupContext()
	annual := subscriptionInvoice(ctx, "inv_annual", types.InvoiceTypeSubscription, 1200, inIST(time.January, 1), inIST(time.January, 1), inIST(time.January, 1).AddDate(1, 0, 0))

	newRun := func(t *testing.T, enabled bool) *testStack {
		st := newTestStack(t, ctx, testSources{invoices: []*invoice.Invoice{annual}})
		require.NoError(t, st.settingsStore.Create(ctx, &settings.Setting{ID: "setting_revrec", Key: types.SettingKeyRevenueRecognitionConfig,
			Value: map[string]interface{}{"enabled": enabled}, EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)}))
		return st
	}
	recognized := func(t *testing.T, store *testutil.InMemoryJournalStore) []string {
		saved, err := store.List(ctx, &journalRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter(), EventTypes: []types.JournalEventType{types.JournalEventRevenueEarned}})
		require.NoError(t, err)
		return lo.Map(saved, func(e *domainJournal.Entry, _ int) string { return e.BusinessDate().Format(time.DateOnly) })
	}
	feb1, mar1 := inIST(time.February, 1).Add(2*time.Hour), inIST(time.March, 1).Add(2*time.Hour)
	environment := domainJournal.Scope{EnvironmentID: types.GetEnvironmentID(ctx)}

	t.Run("recognizes due units", func(t *testing.T) {
		st := newRun(t, true)
		require.NoError(t, st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: feb1, Scope: environment}))
		require.Equal(t, []string{"2026-01-31"}, recognized(t, st.store))
	})

	t.Run("a run with no scope is refused", func(t *testing.T) {
		st := newRun(t, true)
		require.True(t, ierr.IsValidation(st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: feb1})))
		require.Empty(t, recognized(t, st.store))
	})

	t.Run("a contract whose subscription is archived has no revenue", func(t *testing.T) {
		st := newRun(t, true)
		require.NoError(t, st.subs.InMemoryStore.Delete(ctx, testSubscriptionID), "the repository does not find an archived subscription")
		require.NoError(t, st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: feb1, Scope: environment}))
		require.Empty(t, recognized(t, st.store))
	})

	t.Run("a contract whose subscription is archived loses the entries it has", func(t *testing.T) {
		st := newRun(t, true)
		require.NoError(t, st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: feb1, Scope: environment}))
		before := recognized(t, st.store)
		require.NotEmpty(t, before)

		require.NoError(t, st.subs.InMemoryStore.Delete(ctx, testSubscriptionID))
		require.NoError(t, st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: mar1, Scope: environment}))
		require.Empty(t, recognized(t, st.store))
		require.NoError(t, st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: mar1, Scope: domainJournal.Scope{ContractID: "contract_1"}}))
		require.Empty(t, recognized(t, st.store))
	})
}

// e.g. the annual invoice is deleted: the daily run removes its entries and recalculates the contract without it.
func TestDeletedInvoiceLeavesTheBooks(t *testing.T) {
	ctx := testutil.SetupContext()
	annual := subscriptionInvoice(ctx, "inv_annual", types.InvoiceTypeSubscription, 1200, inIST(time.January, 1), inIST(time.January, 1), inIST(time.January, 1).AddDate(1, 0, 0))
	st := newTestStack(t, ctx, testSources{invoices: []*invoice.Invoice{annual}})
	require.NoError(t, st.settingsStore.Create(ctx, &settings.Setting{ID: "setting_revrec", Key: types.SettingKeyRevenueRecognitionConfig,
		Value: map[string]interface{}{"enabled": true}, EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)}))
	st.revenue.asOf = inIST(time.March, 1).Add(2 * time.Hour)

	// billed is the invoice's own entries; deferred is whether any entry still holds revenue billed ahead.
	books := func() (billed int, deferred bool) {
		saved, err := st.store.List(ctx, &journalRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter()})
		require.NoError(t, err)
		for _, e := range saved {
			if e.SourceEntityID() == annual.ID {
				billed++
			}
			for _, l := range e.Lines() {
				deferred = deferred || l.Account() == types.LedgerAccountDeferredRevenue
			}
		}
		return billed, deferred
	}
	require.NoError(t, st.accounting.Reconcile(ctx, time.Time{}, domainJournal.Scope{}))
	billed, deferred := books()
	require.Equal(t, 1, billed)
	require.True(t, deferred)

	deleted, err := st.invoices.Get(ctx, annual.ID)
	require.NoError(t, err)
	deleted.Status = types.StatusDeleted
	require.NoError(t, st.invoices.Update(ctx, deleted))

	require.NoError(t, st.accounting.Reconcile(ctx, time.Now().AddDate(0, 0, -7), domainJournal.Scope{}))
	billed, deferred = books()
	require.Zero(t, billed)
	require.False(t, deferred, "nothing is billed, so the contract's revenue no longer comes out of deferred revenue")
}

func TestRecognitionContracts(t *testing.T) {
	ctx := testutil.SetupContext()
	asOf := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	st := newTestStack(t, ctx, testSources{})

	add := func(id string, status types.ContractStatus, endedAt *time.Time) {
		require.NoError(t, st.contracts.CreateWithAssociation(ctx,
			domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID(id).WithContractStatus(status).WithEndedAt(endedAt).WithStatus(types.StatusPublished).Build(),
			domainContract.NewAssociationBuilder(nil).WithID(id+"_assoc").WithEntityType(types.RevRecEntityTypeSubscription).WithEntityID("subs_"+id).WithStatus(types.StatusPublished).Build()))
	}
	add("contract_ended_march", types.ContractStatusEnded, lo.ToPtr(time.Date(2026, 3, 20, 0, 0, 0, 0, time.UTC)))
	add("contract_ended_2025", types.ContractStatusEnded, lo.ToPtr(time.Date(2025, 6, 30, 0, 0, 0, 0, time.UTC)))
	add("contract_invoiced", types.ContractStatusEnded, lo.ToPtr(time.Date(2025, 6, 30, 0, 0, 0, 0, time.UTC)))
	add("contract_draft", types.ContractStatusDraft, nil)

	since := asOf.AddDate(0, 0, -1)
	err := st.journal.Post(ctx, testutil.NoJournalEntries, []*domainJournal.Entry{domainJournal.NewBuilder(nil).WithEventType(types.JournalEventInvoiceVoided).
		WithSource(types.RevRecEntityTypeInvoice, "inv_late_void").WithBusinessDate(since).WithCustomerID("cust_1").WithContractID("contract_invoiced").
		WithCurrency("usd").WithEntryStatus(types.JournalEntryStatusDraft).WithLines(domainJournal.LinesFrom([]domainJournal.Posting{
		{Account: types.LedgerAccountReceivable, Amount: decimal.NewFromInt(-50)}, {Account: types.LedgerAccountDeferredRevenue, Amount: decimal.NewFromInt(50)},
	})).Build()})
	require.NoError(t, err)

	ids, err := st.contractRec.Units(ctx, revrec.UnitFilter{Since: since, AsOf: asOf})
	require.NoError(t, err)
	require.Equal(t, []string{"contract_1", "contract_ended_march", "contract_invoiced"}, ids)
}

func TestBackfill(t *testing.T) {
	ctx := testutil.SetupContext()
	st := newTestStack(t, ctx, testSources{
		pobs: []*domainPOB.PerformanceObligation{domainPOB.NewBuilder(nil).WithID("pob_2").WithContractID("contract_2").WithProductID("prod_2").WithName("Annual").
			WithRecognitionMethod(types.RecognitionMethodStraightLine).WithAmortizationMethod(types.AmortizationPeriodEvenProrated).WithServiceStart(inIST(time.January, 1)).
			WithAllocatedAmount(decimal.NewFromInt(1200)).WithServiceEnd(lo.ToPtr(inIST(time.January, 1).AddDate(1, 0, 0))).
			WithPOBStatus(types.PerformanceObligationStatusActive).WithStatus(types.StatusPublished).Build()},
		prices: []*price.Price{{ID: "price_sli_2", ProductID: "prod_2", Type: types.PRICE_TYPE_FIXED, BillingPeriod: types.BILLING_PERIOD_ANNUAL, BaseModel: types.GetDefaultBaseModel(ctx)}},
	})

	require.NoError(t, st.subs.CreateWithLineItems(ctx, &subscription.Subscription{ID: "subs_2", CustomerID: "cust_1", Currency: "usd",
		Timezone: "Asia/Kolkata", SubscriptionStatus: types.SubscriptionStatusActive, StartDate: inIST(time.January, 1), BaseModel: types.GetDefaultBaseModel(ctx)},
		[]*subscription.SubscriptionLineItem{{ID: "sli_2", SubscriptionID: "subs_2", PriceID: "price_2", PriceType: types.PRICE_TYPE_FIXED,
			BillingPeriod: types.BILLING_PERIOD_ANNUAL, StartDate: inIST(time.January, 1), BaseModel: types.GetDefaultBaseModel(ctx)}}))
	annual := subscriptionInvoice(ctx, "inv_2", types.InvoiceTypeSubscription, 1200, inIST(time.January, 1), inIST(time.January, 1), inIST(time.January, 1).AddDate(1, 0, 0))
	annual.SubscriptionID = lo.ToPtr("subs_2")
	annual.LineItems[0].SubscriptionLineItemID, annual.LineItems[0].PriceID = lo.ToPtr("sli_2"), linePrice(lo.ToPtr("sli_2"))
	require.NoError(t, st.invoices.CreateWithLineItems(ctx, annual))
	require.NoError(t, st.contracts.CreateWithAssociation(ctx,
		domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID("contract_2").WithContractStatus(types.ContractStatusActive).WithStatus(types.StatusPublished).Build(),
		domainContract.NewAssociationBuilder(nil).WithID("contract_assoc_2").WithEntityType(types.RevRecEntityTypeSubscription).WithEntityID("subs_2").WithStatus(types.StatusPublished).Build()))

	saved := func() []*domainJournal.Entry {
		entries, err := st.store.List(ctx, &journalRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter()})
		require.NoError(t, err)
		return entries
	}
	require.NoError(t, st.settingsStore.Create(ctx, &settings.Setting{ID: "setting_revrec", Key: types.SettingKeyRevenueRecognitionConfig,
		Value: map[string]interface{}{"enabled": true}, EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)}))
	backfill := func() {
		require.NoError(t, st.svc.Backfill(ctx))
		st.revenue.asOf = inIST(time.March, 1).Add(2 * time.Hour)
		require.NoError(t, st.accounting.Reconcile(ctx, time.Time{}, domainJournal.Scope{}))
	}

	backfill()
	c, err := st.contracts.GetBySubscriptionID(ctx, "subs_2")
	require.NoError(t, err)
	pobIDs, err := st.pobService.POBIDsForInvoiceLines(ctx, c.ID(), annual.LineItems[:1])
	require.NoError(t, err)

	balances := map[types.LedgerAccountKey]decimal.Decimal{}
	for _, e := range saved() {
		require.True(t, e.ContractID() == c.ID() || e.ContractID() == "contract_1")
		for _, l := range e.Lines() {
			if l.POBID() == pobIDs[annual.LineItems[0].ID] && !e.BusinessDate().After(time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC)) {
				balances[l.Account()] = balances[l.Account()].Add(l.Account().NormalBalance(l.Net()))
			}
		}
	}
	require.Equal(t, "1000", balances[types.LedgerAccountDeferredRevenue].String(), "billing posted, two months offset")
	require.Equal(t, "200", balances[types.LedgerAccountRevenue].String(), "January and February recognized")
	require.True(t, balances[types.LedgerAccountUnbilledReceivable].IsZero())

	count := len(saved())
	backfill()
	require.Len(t, saved(), count, "a rerun posts nothing")
}

type activeByDefault struct{ subscription.Repository }

func (r activeByDefault) List(ctx context.Context, f *types.SubscriptionFilter) ([]*subscription.Subscription, error) {
	if len(f.SubscriptionStatus) == 0 {
		f.SubscriptionStatus = []types.SubscriptionStatus{types.SubscriptionStatusActive}
	}
	return r.Repository.List(ctx, f)
}

type failingSync struct{ subscription.Repository }

func (failingSync) GetWithLineItems(context.Context, string) (*subscription.Subscription, []*subscription.SubscriptionLineItem, error) {
	return nil, nil, errors.New("sync failed")
}

func TestBackfillSyncFailure(t *testing.T) {
	ctx := testutil.SetupContext()
	st := newTestStack(t, ctx, testSources{wrapSubs: func(subs subscription.Repository) subscription.Repository { return failingSync{subs} }})
	require.NoError(t, st.subs.Create(ctx, &subscription.Subscription{ID: "subs_unsynced", CustomerID: "cust_1", Currency: "usd",
		SubscriptionStatus: types.SubscriptionStatusActive, StartDate: inIST(time.January, 1), BaseModel: types.GetDefaultBaseModel(ctx)}))

	require.ErrorContains(t, st.svc.Backfill(ctx), "sync failed")
}

func TestBackfillCoversEverySubscriptionStatus(t *testing.T) {
	ctx := testutil.SetupContext()
	st := newTestStack(t, ctx, testSources{wrapSubs: func(subs subscription.Repository) subscription.Repository { return activeByDefault{subs} }})

	tests := []struct {
		status      types.SubscriptionStatus
		cancelledAt *time.Time
		want        types.ContractStatus
	}{
		{types.SubscriptionStatusCancelled, lo.ToPtr(inIST(time.February, 1)), types.ContractStatusEnded},
		{types.SubscriptionStatusPaused, nil, types.ContractStatusActive},
	}
	for _, tt := range tests {
		subID := "subs_" + string(tt.status)
		require.NoError(t, st.subs.CreateWithLineItems(ctx, &subscription.Subscription{ID: subID, CustomerID: "cust_1", Currency: "usd",
			Timezone: "Asia/Kolkata", SubscriptionStatus: tt.status, StartDate: inIST(time.January, 1), CancelledAt: tt.cancelledAt,
			BaseModel: types.GetDefaultBaseModel(ctx)}, nil))
		require.NoError(t, st.contracts.CreateWithAssociation(ctx,
			domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID("contract_"+string(tt.status)).WithContractStatus(types.ContractStatusDraft).WithStatus(types.StatusPublished).Build(),
			domainContract.NewAssociationBuilder(nil).WithID("assoc_"+string(tt.status)).WithEntityType(types.RevRecEntityTypeSubscription).
				WithEntityID(subID).WithStatus(types.StatusPublished).Build()))
	}

	require.NoError(t, st.svc.Backfill(ctx))
	for _, tt := range tests {
		t.Run(string(tt.status), func(t *testing.T) {
			c, err := st.contracts.GetBySubscriptionID(ctx, "subs_"+string(tt.status))
			require.NoError(t, err)
			require.Equal(t, tt.want, c.ContractStatus(), "backfill synced the contract")
		})
	}
}

func TestRecognizeStandaloneInvoices(t *testing.T) {
	asOf := inIST(time.April, 2).Add(2 * time.Hour)
	standaloneInvoice := func(ctx context.Context, id string, amount int64, finalizedAt, start, end time.Time) *invoice.Invoice {
		inv := subscriptionInvoice(ctx, id, types.InvoiceTypeSubscription, amount, finalizedAt, start, end)
		inv.SubscriptionID = lo.ToPtr("subs_standalone")
		inv.LineItems[0].SubscriptionLineItemID = lo.ToPtr("sli_standalone")
		return inv
	}
	byDate := func(entries []*domainJournal.Entry, account types.LedgerAccountKey) map[string]string {
		amounts := map[string]decimal.Decimal{}
		for _, e := range entries {
			for _, l := range e.Lines() {
				if l.Account() == account {
					day := e.BusinessDate().Format("2006-01-02")
					amounts[day] = amounts[day].Add(l.Net())
				}
			}
		}
		return lo.MapValues(amounts, func(d decimal.Decimal, _ string) string { return d.String() })
	}

	tests := []struct {
		name         string
		invoice      func(context.Context) *invoice.Invoice
		amortization types.AmortizationMethod
		wantRevenue  map[string]string
	}{
		{
			name: "annual prepaid earns period_even_prorated by default from January",
			invoice: func(ctx context.Context) *invoice.Invoice {
				return standaloneInvoice(ctx, "inv_annual", 1200, inIST(time.January, 1), inIST(time.January, 1), inIST(time.January, 1).AddDate(1, 0, 0))
			},
			wantRevenue: map[string]string{"2026-01-31": "100", "2026-02-28": "100", "2026-03-31": "100", "2026-04-01": "3.33"},
		},
		{
			name: "annual prepaid earns by the environment's amortization setting",
			invoice: func(ctx context.Context) *invoice.Invoice {
				return standaloneInvoice(ctx, "inv_annual", 1200, inIST(time.January, 1), inIST(time.January, 1), inIST(time.January, 1).AddDate(1, 0, 0))
			},
			amortization: types.AmortizationDaily,
			wantRevenue:  map[string]string{"2026-01-31": "101.92", "2026-02-28": "92.05", "2026-03-31": "101.92", "2026-04-01": "3.29"},
		},
		{
			name: "arrears catch up in the month billed",
			invoice: func(ctx context.Context) *invoice.Invoice {
				return standaloneInvoice(ctx, "inv_arrears", 590, inIST(time.March, 1), inIST(time.January, 1), inIST(time.March, 1))
			},
			wantRevenue: map[string]string{"2026-03-31": "590"},
		},
		{
			name: "a void reverses what was recognized",
			invoice: func(ctx context.Context) *invoice.Invoice {
				inv := standaloneInvoice(ctx, "inv_voided", 1200, inIST(time.January, 1), inIST(time.January, 1), inIST(time.January, 1).AddDate(1, 0, 0))
				inv.InvoiceStatus, inv.VoidedAt = types.InvoiceStatusVoided, lo.ToPtr(inIST(time.February, 10))
				return inv
			},
			wantRevenue: map[string]string{"2026-01-31": "100", "2026-02-28": "-100"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			inv := tt.invoice(ctx)
			st := newTestStack(t, ctx, testSources{invoices: []*invoice.Invoice{inv}})
			require.NoError(t, st.subs.Create(ctx, &subscription.Subscription{SubscriptionStatus: types.SubscriptionStatusActive, ID: "subs_standalone", Timezone: "Asia/Kolkata", BaseModel: types.GetDefaultBaseModel(ctx)}))
			if tt.amortization != "" {
				require.NoError(t, st.settingsStore.Create(ctx, &settings.Setting{ID: "setting_revrec", Key: types.SettingKeyRevenueRecognitionConfig,
					Value:         map[string]any{"enabled": true, "amortization_method": string(tt.amortization)},
					EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)}))
			}

			run := func() []*domainJournal.Entry {
				st.revenue.asOf = asOf
				require.NoError(t, st.accounting.Reconcile(ctx, time.Time{}, domainJournal.Scope{}))
				entries, err := st.store.List(ctx, &journalRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter(),
					SourceEntityType: types.RevRecEntityTypeInvoice, SourceEntityIDs: []string{inv.ID}})
				require.NoError(t, err)
				return entries
			}
			entries := run()

			billing := lo.Filter(entries, func(e *domainJournal.Entry, _ int) bool { return e.EventType() == types.JournalEventInvoiceFinalized })
			require.Len(t, billing, 1)
			require.Empty(t, billing[0].ContractID())
			for _, l := range billing[0].Lines() {
				require.Empty(t, l.POBID(), "a standalone line defers without a POB")
			}
			earned := lo.Filter(entries, func(e *domainJournal.Entry, _ int) bool { return e.EventType() == types.JournalEventRevenueEarned })
			require.Equal(t, tt.wantRevenue, byDate(earned, types.LedgerAccountRevenue))

			deferred := decimal.Zero
			for _, e := range entries {
				for _, l := range e.Lines() {
					if l.Account() == types.LedgerAccountDeferredRevenue {
						deferred = deferred.Add(l.Net())
					}
				}
			}
			recognized := decimal.Zero
			for _, amount := range byDate(earned, types.LedgerAccountRevenue) {
				recognized = recognized.Add(decimal.RequireFromString(amount))
			}
			if inv.InvoiceStatus == types.InvoiceStatusVoided {
				require.True(t, deferred.IsZero(), "the void and its reversal clear deferred, got %s", deferred)
			} else {
				require.Equal(t, decimal.NewFromInt(inv.Total.IntPart()).Sub(recognized).String(), deferred.String(), "deferred is what is left to earn")
			}

			// A void worked out before January's revenue was booked is worked out once more, against what January earned.
			settled := run()
			require.Len(t, run(), len(settled), "a rerun posts nothing")
		})
	}
}

func TestRecognizeAllocationNotBilling(t *testing.T) {
	ctx := testutil.SetupContext()
	yearEnd := inIST(time.January, 1).AddDate(1, 0, 0)
	q1 := subscriptionInvoice(ctx, "inv_q1", types.InvoiceTypeSubscription, 30000, inIST(time.April, 1), inIST(time.January, 1), inIST(time.April, 1))
	q1.LineItems[0].Amount = decimal.NewFromInt(18000)
	q1.LineItems = append(q1.LineItems, &invoice.InvoiceLineItem{ID: "inv_q1_usage_line", SubscriptionLineItemID: lo.ToPtr("sli_b"), PriceID: linePrice(lo.ToPtr("sli_b")),
		Amount: decimal.NewFromInt(12000), PeriodStart: lo.ToPtr(inIST(time.January, 1)), PeriodEnd: lo.ToPtr(inIST(time.April, 1)),
		EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)})

	st := newTestStack(t, ctx, testSources{
		invoices: []*invoice.Invoice{q1},
		pob1:     testPOB1(decimal.NewFromInt(60000), yearEnd),
		pobs: []*domainPOB.PerformanceObligation{domainPOB.NewBuilder(nil).WithID("pob_b").WithContractID("contract_1").WithProductID("prod_b").
			WithRecognitionMethod(types.RecognitionMethodStraightLine).WithAmortizationMethod(types.AmortizationPeriodEven).
			WithAllocatedAmount(decimal.NewFromInt(60000)).WithServiceStart(inIST(time.January, 1)).WithServiceEnd(lo.ToPtr(yearEnd)).
			WithPOBStatus(types.PerformanceObligationStatusActive).WithStatus(types.StatusPublished).Build()},
		prices: []*price.Price{{ID: "price_sli_b", ProductID: "prod_b", Type: types.PRICE_TYPE_FIXED, BillingPeriod: types.BILLING_PERIOD_QUARTER, BaseModel: types.GetDefaultBaseModel(ctx)}},
	})
	require.NoError(t, st.accounting.Handle(ctx, billingsvc.InvoiceEvents(q1)))
	err := st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: inIST(time.May, 1).Add(2 * time.Hour), Scope: domainJournal.Scope{ContractID: "contract_1"}})
	require.NoError(t, err)

	balances := func(pobID string) map[types.LedgerAccountKey]string {
		saved, err := st.store.InMemoryStore.List(ctx, nil, nil, nil)
		require.NoError(t, err)
		sums := map[types.LedgerAccountKey]decimal.Decimal{
			types.LedgerAccountDeferredRevenue: decimal.Zero, types.LedgerAccountUnbilledReceivable: decimal.Zero, types.LedgerAccountRevenue: decimal.Zero,
		}
		for _, e := range saved {
			for _, l := range e.Lines() {
				if l.POBID() == pobID {
					sums[l.Account()] = sums[l.Account()].Add(l.Account().NormalBalance(l.Net()))
				}
			}
		}
		return lo.MapValues(sums, func(v decimal.Decimal, _ types.LedgerAccountKey) string { return v.String() })
	}
	require.Equal(t, map[types.LedgerAccountKey]string{types.LedgerAccountDeferredRevenue: "0", types.LedgerAccountUnbilledReceivable: "2000", types.LedgerAccountRevenue: "20000"},
		balances("pob_1"), "billed 18,000 against 20,000 earned")
	require.Equal(t, map[types.LedgerAccountKey]string{types.LedgerAccountDeferredRevenue: "0", types.LedgerAccountUnbilledReceivable: "8000", types.LedgerAccountRevenue: "20000"},
		balances("pob_b"), "billed 12,000 against 20,000 earned")
}

func TestRecognizeScoped(t *testing.T) {
	asOf := inIST(time.March, 2).Add(2 * time.Hour)
	tests := []struct {
		name            string
		scope           domainJournal.Scope
		wantPOB         bool
		wantInvoicesFor []string
	}{
		{name: "a contract: its POBs, no standalone invoices", scope: domainJournal.Scope{ContractID: "contract_1"}, wantPOB: true},
		{name: "a customer: only that customer's standalone invoices", scope: domainJournal.Scope{CustomerID: "cust_2"}, wantInvoicesFor: []string{"inv_cust_2"}},
		{name: "the environment: everything due", wantPOB: true, wantInvoicesFor: []string{"inv_cust_1", "inv_cust_2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			annual := subscriptionInvoice(ctx, "inv_annual", types.InvoiceTypeSubscription, 1200, inIST(time.January, 1), inIST(time.January, 1), inIST(time.January, 1).AddDate(1, 0, 0))
			standalone := func(id, customerID string) *invoice.Invoice {
				inv := subscriptionInvoice(ctx, id, types.InvoiceTypeSubscription, 300, inIST(time.January, 1), inIST(time.January, 1), inIST(time.April, 1))
				inv.CustomerID, inv.SubscriptionID = customerID, lo.ToPtr("subs_standalone")
				return inv
			}
			// The repository does not find an archived subscription.
			broken := standalone("inv_broken", "cust_3")
			broken.SubscriptionID = lo.ToPtr("subs_missing")
			st := newTestStack(t, ctx, testSources{invoices: []*invoice.Invoice{annual, standalone("inv_cust_1", "cust_1"), standalone("inv_cust_2", "cust_2"), broken}})
			require.NoError(t, st.subs.Create(ctx, &subscription.Subscription{SubscriptionStatus: types.SubscriptionStatusActive, ID: "subs_standalone", Timezone: "Asia/Kolkata", BaseModel: types.GetDefaultBaseModel(ctx)}))
			require.NoError(t, st.customers.Create(ctx, &customer.Customer{ID: "cust_2", Timezone: "Asia/Kolkata", BaseModel: types.GetDefaultBaseModel(ctx)}))

			st.revenue.asOf = asOf
			err := st.accounting.Reconcile(ctx, time.Time{}, tt.scope)
			require.NoError(t, err, "inv_broken's subscription is archived, so it is skipped, not failed")

			earned, err := st.store.List(ctx, &journalRepo.Filter{QueryFilter: types.NewNoLimitQueryFilter(), EventTypes: []types.JournalEventType{types.JournalEventRevenueEarned}})
			require.NoError(t, err)
			recognizedPOB := lo.ContainsBy(earned, func(e *domainJournal.Entry) bool { return e.SourceEntityType() == types.RevRecEntityTypePOB })
			invoices := lo.Uniq(lo.FilterMap(earned, func(e *domainJournal.Entry, _ int) (string, bool) {
				return e.SourceEntityID(), e.SourceEntityType() == types.RevRecEntityTypeInvoice
			}))
			sort.Strings(invoices)
			require.Equal(t, tt.wantPOB, recognizedPOB, "contract_1's POB recognized")
			require.Equal(t, tt.wantInvoicesFor, lo.Ternary(len(invoices) == 0, nil, invoices))
		})
	}
}

func TestPreviewLifecycle(t *testing.T) {
	ctx := testutil.SetupContext()
	annual := subscriptionInvoice(ctx, "inv_annual", types.InvoiceTypeSubscription, 1200, inIST(time.January, 1), inIST(time.January, 1), inIST(time.January, 1).AddDate(1, 0, 0))
	st := newTestStack(t, ctx, testSources{invoices: []*invoice.Invoice{annual}})
	require.NoError(t, st.accounting.Handle(ctx, billingsvc.InvoiceEvents(annual)))

	listRec := func() []*domainJournal.Entry {
		entries, err := st.store.List(ctx, &journalRepo.Filter{
			QueryFilter: types.NewNoLimitQueryFilter(),
			EventTypes:  []types.JournalEventType{types.JournalEventRevenueEarned, types.JournalEventRevenueOffset},
		})
		require.NoError(t, err)
		return entries
	}

	// Jan 15: writes open-month preview entry.
	err := st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: inIST(time.January, 15).Add(2 * time.Hour), Scope: domainJournal.Scope{ContractID: "contract_1"}})
	require.NoError(t, err)
	entries := listRec()
	require.Len(t, entries, 1)
	require.Equal(t, types.JournalEntryStatusPreview, entries[0].EntryStatus())
	jan15ID := entries[0].ID()

	// Jan 20: replaces Jan 15 preview entry with updated amount.
	err = st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: inIST(time.January, 20).Add(2 * time.Hour), Scope: domainJournal.Scope{ContractID: "contract_1"}})
	require.NoError(t, err)
	entries = listRec()
	require.Len(t, entries, 1)
	require.Equal(t, types.JournalEntryStatusPreview, entries[0].EntryStatus())
	require.NotEqual(t, jan15ID, entries[0].ID())
	jan20ID := entries[0].ID()

	// Jan 20 rerun: unchanged preview entry keeps its ID.
	err = st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: inIST(time.January, 20).Add(2 * time.Hour), Scope: domainJournal.Scope{ContractID: "contract_1"}})
	require.NoError(t, err)
	entries = listRec()
	require.Len(t, entries, 1)
	require.Equal(t, jan20ID, entries[0].ID())

	// Feb 1: Jan ends; preview is deleted and replaced by Jan draft (100).
	err = st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: inIST(time.February, 1).Add(2 * time.Hour), Scope: domainJournal.Scope{ContractID: "contract_1"}})
	require.NoError(t, err)
	entries = listRec()
	require.Len(t, entries, 1)
	require.Equal(t, types.JournalEntryStatusDraft, entries[0].EntryStatus())
	require.Equal(t, "2026-01-31", entries[0].BusinessDate().Format(time.DateOnly))
	require.ElementsMatch(t, []string{"debit deferred_revenue 100 pob_1", "credit revenue 100 pob_1"}, lineSummary(entries[0]))
	janDraftID := entries[0].ID()

	// Feb 15: Jan draft is untouched; Feb preview is written.
	err = st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: inIST(time.February, 15).Add(2 * time.Hour), Scope: domainJournal.Scope{ContractID: "contract_1"}})
	require.NoError(t, err)
	entries = listRec()
	require.Len(t, entries, 2)
	byStatus := lo.GroupBy(entries, func(e *domainJournal.Entry) types.JournalEntryStatus { return e.EntryStatus() })
	require.Len(t, byStatus[types.JournalEntryStatusDraft], 1)
	require.Equal(t, janDraftID, byStatus[types.JournalEntryStatusDraft][0].ID())
	require.Len(t, byStatus[types.JournalEntryStatusPreview], 1)
	require.Equal(t, "2026-02-14", byStatus[types.JournalEntryStatusPreview][0].BusinessDate().Format(time.DateOnly))
}

func TestRecalculate(t *testing.T) {
	t.Run("a contract run recalculates every month in place", func(t *testing.T) {
		ctx := testutil.SetupContext()
		annual := subscriptionInvoice(ctx, "inv_annual", types.InvoiceTypeSubscription, 1200, inIST(time.January, 1), inIST(time.January, 1), inIST(time.January, 1).AddDate(1, 0, 0))
		st := newTestStack(t, ctx, testSources{invoices: []*invoice.Invoice{annual}})
		require.NoError(t, st.accounting.Handle(ctx, billingsvc.InvoiceEvents(annual)))

		// Recognize Jan (draft), then Feb (draft) and Mar 15 (preview).
		err := st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: inIST(time.February, 1).Add(2 * time.Hour), Scope: domainJournal.Scope{ContractID: "contract_1"}})
		require.NoError(t, err)

		mar15 := inIST(time.March, 15).Add(2 * time.Hour)
		err = st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: mar15, Scope: domainJournal.Scope{ContractID: "contract_1"}})
		require.NoError(t, err)

		beforeRecalc, err := st.store.List(ctx, &journalRepo.Filter{
			QueryFilter: types.NewNoLimitQueryFilter(),
			ContractIDs: []string{"contract_1"},
			EventTypes:  []types.JournalEventType{types.JournalEventRevenueEarned, types.JournalEventRevenueOffset},
		})
		require.NoError(t, err)
		require.Len(t, beforeRecalc, 3)

		// Update POB allocation from 1200 to 600 (50/month) and recalculate.
		updatedPOB := testPOB1(decimal.NewFromInt(600), inIST(time.January, 1).AddDate(1, 0, 0))
		require.NoError(t, st.pobs.Update(ctx, updatedPOB))

		require.NoError(t, st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{Scope: domainJournal.Scope{ContractID: "contract_1"}, AsOf: mar15}))

		afterRecalc, err := st.store.List(ctx, &journalRepo.Filter{
			QueryFilter: types.NewNoLimitQueryFilter(),
			ContractIDs: []string{"contract_1"},
			EventTypes:  []types.JournalEventType{types.JournalEventRevenueEarned, types.JournalEventRevenueOffset},
		})
		require.NoError(t, err)

		// Every month is recalculated at 50 and keeps its entry: Jan 50 + Feb 50 + Mar preview (14/31)*50 = 122.58.
		require.ElementsMatch(t, lo.Map(beforeRecalc, func(e *domainJournal.Entry, _ int) string { return e.ID() }),
			lo.Map(afterRecalc, func(e *domainJournal.Entry, _ int) string { return e.ID() }))
		totalRev := decimal.Zero
		for _, e := range afterRecalc {
			for _, l := range e.Lines() {
				if l.Account() == types.LedgerAccountRevenue {
					totalRev = totalRev.Add(l.Net())
				}
			}
		}
		require.Equal(t, "122.58", totalRev.String())

		idsBefore := lo.Map(afterRecalc, func(e *domainJournal.Entry, _ int) string { return e.ID() })
		require.NoError(t, st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{Scope: domainJournal.Scope{ContractID: "contract_1"}, AsOf: mar15}))
		afterSecond, err := st.store.List(ctx, &journalRepo.Filter{
			QueryFilter: types.NewNoLimitQueryFilter(),
			ContractIDs: []string{"contract_1"},
			EventTypes:  []types.JournalEventType{types.JournalEventRevenueEarned, types.JournalEventRevenueOffset},
		})
		require.NoError(t, err)
		require.ElementsMatch(t, idsBefore, lo.Map(afterSecond, func(e *domainJournal.Entry, _ int) string { return e.ID() }))
	})

	t.Run("a standalone invoice's void takes its revenue back", func(t *testing.T) {
		ctx := testutil.SetupContext()
		inv := subscriptionInvoice(ctx, "inv_standalone", types.InvoiceTypeSubscription, 1200, inIST(time.January, 1), inIST(time.January, 1), inIST(time.January, 1).AddDate(1, 0, 0))
		inv.CustomerID, inv.SubscriptionID = "cust_standalone", lo.ToPtr("subs_standalone")
		st := newTestStack(t, ctx, testSources{invoices: []*invoice.Invoice{inv}})
		require.NoError(t, st.subs.Create(ctx, &subscription.Subscription{SubscriptionStatus: types.SubscriptionStatusActive, ID: "subs_standalone", Timezone: "Asia/Kolkata", BaseModel: types.GetDefaultBaseModel(ctx)}))
		require.NoError(t, st.customers.Create(ctx, &customer.Customer{ID: "cust_standalone", Timezone: "Asia/Kolkata", BaseModel: types.GetDefaultBaseModel(ctx)}))

		// Recognize Jan (draft), then Mar 15 (Feb draft + Mar preview).
		require.NoError(t, st.accounting.Handle(ctx, billingsvc.InvoiceEvents(inv)))
		require.NoError(t, st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: inIST(time.February, 1).Add(2 * time.Hour), Scope: domainJournal.Scope{CustomerID: "cust_standalone"}}))
		mar15 := inIST(time.March, 15).Add(2 * time.Hour)
		require.NoError(t, st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{AsOf: mar15, Scope: domainJournal.Scope{CustomerID: "cust_standalone"}}))

		// Void the invoice on Feb 10 and recalculate.
		inv.InvoiceStatus = types.InvoiceStatusVoided
		inv.VoidedAt = lo.ToPtr(inIST(time.February, 10))
		require.NoError(t, st.invoices.Update(ctx, inv))

		require.NoError(t, st.accounting.Handle(ctx, billingsvc.InvoiceEvents(inv)))
		require.NoError(t, st.svc.RunRecognition(ctx, revrec.RecognitionRunRequest{Scope: domainJournal.Scope{CustomerID: "cust_standalone"}, AsOf: mar15}))

		earned, err := st.store.List(ctx, &journalRepo.Filter{
			QueryFilter:      types.NewNoLimitQueryFilter(),
			SourceEntityType: types.RevRecEntityTypeInvoice,
			SourceEntityIDs:  []string{"inv_standalone"},
			EventTypes:       []types.JournalEventType{types.JournalEventRevenueEarned},
		})
		require.NoError(t, err)
		require.Len(t, earned, 2, "January earns 100 and February takes it back; March has nothing left to preview")
		for _, e := range earned {
			require.Equal(t, types.JournalEntryStatusDraft, e.EntryStatus())
		}

		voids, err := st.store.List(ctx, &journalRepo.Filter{
			QueryFilter: types.NewNoLimitQueryFilter(),
			EventTypes:  []types.JournalEventType{types.JournalEventInvoiceVoided},
		})
		require.NoError(t, err)
		require.Len(t, voids, 1)
		require.ElementsMatch(t, []string{"credit accounts_receivable 1200", "debit deferred_revenue 1200"}, lineSummary(voids[0]))
	})
}
