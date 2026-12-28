package pob

import (
	"context"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	domainPOB "github.com/flexprice/flexprice/internal/domain/pob"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/taxapplied"
	journalsvc "github.com/flexprice/flexprice/internal/ee/service/journal"
	pobRepo "github.com/flexprice/flexprice/internal/repository/pob"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
)

func TestDerivePOB(t *testing.T) {
	now := time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC)
	mar31 := time.Date(2026, 3, 31, 0, 0, 0, 0, time.UTC)
	jun30 := time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name           string
		contractStatus types.ContractStatus
		serviceEnd     *time.Time
		want           types.PerformanceObligationStatus
	}{
		{name: "draft contract keeps the POB draft", contractStatus: types.ContractStatusDraft, serviceEnd: &mar31, want: types.PerformanceObligationStatusDraft},
		{name: "cancelled contract cancels the POB", contractStatus: types.ContractStatusCancelled, want: types.PerformanceObligationStatusCancelled},
		{name: "ended contract satisfies the POB", contractStatus: types.ContractStatusEnded, serviceEnd: &jun30, want: types.PerformanceObligationStatusSatisfied},
		{name: "open service is active", contractStatus: types.ContractStatusActive, want: types.PerformanceObligationStatusActive},
		{name: "service end not yet passed is active", contractStatus: types.ContractStatusActive, serviceEnd: &jun30, want: types.PerformanceObligationStatusActive},
		{name: "service end passed is satisfied", contractStatus: types.ContractStatusActive, serviceEnd: &mar31, want: types.PerformanceObligationStatusSatisfied},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			existing := domainPOB.NewBuilder(nil).WithServiceEnd(tt.serviceEnd).WithPOBStatus(types.PerformanceObligationStatusDraft).Build()
			c := domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithContractStatus(tt.contractStatus).Build()

			got := derivePOB(existing, c, now)

			require.Equal(t, tt.want, got.POBStatus())
			require.Equal(t, tt.serviceEnd, got.ServiceEnd(), "service end is kept")
		})
	}
}

type POBServiceSuite struct {
	suite.Suite
	ctx        context.Context
	pobService PerformanceObligationService
	pobRepo    *testutil.InMemoryPOBStore
	contract   *domainContract.Contract
}

func TestPOBService(t *testing.T) {
	suite.Run(t, new(POBServiceSuite))
}

func (s *POBServiceSuite) SetupTest() {
	s.ctx = testutil.SetupContext()
	contracts := testutil.NewInMemoryContractStore()
	s.pobRepo = testutil.NewInMemoryPOBStore(contracts)
	s.pobService = NewPerformanceObligationService(s.pobRepo, contracts, nil, nil, nil, nil, nil, testutil.NewInMemorySettingsStore(), nil)
	s.contract = domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).
		WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CONTRACT)).
		WithContractStatus(types.ContractStatusDraft).
		WithStatus(types.StatusPublished).
		Build()
}

func (s *POBServiceSuite) TestCreateForContract() {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)

	pobs, err := s.pobService.CreateForContract(s.ctx, s.contract, []dto.CreatePOBRequest{
		{Name: "Platform", ProductID: "prod_platform", RecognitionMethod: types.RecognitionMethodStraightLine, ServiceStart: start, ServiceEnd: end, AllocatedAmount: decimal.NewFromInt(60000)},
		{Name: "API usage", ProductID: "prod_api", RecognitionMethod: types.RecognitionMethodAsConsumed, ServiceStart: start, ServiceEnd: end},
	})
	s.Require().NoError(err)
	s.Require().Len(pobs, 2)

	got, err := s.pobRepo.GetByID(s.ctx, pobs[0].ID())
	s.Require().NoError(err)
	s.Equal(s.contract.ID(), got.ContractID())
	s.Equal("Platform", got.Name())
	s.Equal("prod_platform", got.ProductID())
	s.Equal(types.RecognitionMethodStraightLine, got.RecognitionMethod())
	s.True(got.ServiceStart().Equal(start))
	s.True(got.ServiceEnd().Equal(end))
	s.Equal("60000", got.AllocatedAmount().String())
	s.Equal(types.PerformanceObligationStatusDraft, got.POBStatus(), "a draft contract's POBs are drafts")
	s.True(pobs[1].AllocatedAmount().IsZero())
}

func TestCreateForContract_AmortizationConfig(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name       string
		configured types.AmortizationMethod
		want       types.AmortizationMethod
	}{
		{name: "unset defaults to period_even_prorated", want: types.AmortizationPeriodEvenProrated},
		{name: "daily override", configured: types.AmortizationDaily, want: types.AmortizationDaily},
		{name: "period_even override", configured: types.AmortizationPeriodEven, want: types.AmortizationPeriodEven},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			contracts := testutil.NewInMemoryContractStore()
			pobs := testutil.NewInMemoryPOBStore(contracts)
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

			svc := NewPerformanceObligationService(pobs, contracts, nil, nil, nil, nil, nil, settingsStore, nil)
			c := domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID("contract_1").WithContractStatus(types.ContractStatusDraft).WithStatus(types.StatusPublished).Build()

			created, err := svc.CreateForContract(ctx, c, []dto.CreatePOBRequest{
				{Name: "Platform", ProductID: "prod_platform", RecognitionMethod: types.RecognitionMethodStraightLine, ServiceStart: start, ServiceEnd: end, AllocatedAmount: decimal.NewFromInt(1200)},
			})
			require.NoError(t, err)
			require.Len(t, created, 1)
			require.Equal(t, tt.want, created[0].AmortizationMethod())
		})
	}
}

func (s *POBServiceSuite) TestSyncForContractFollowsContract() {
	past := time.Now().UTC().Add(-time.Hour)
	pobs, err := s.pobService.CreateForContract(s.ctx, s.contract, []dto.CreatePOBRequest{
		{Name: "Platform", ProductID: "prod_platform", RecognitionMethod: types.RecognitionMethodStraightLine, ServiceStart: past.AddDate(0, -1, 0), ServiceEnd: past.AddDate(1, 0, 0)},
		{Name: "Setup", ProductID: "prod_setup", RecognitionMethod: types.RecognitionMethodPointInTime, ServiceStart: past.AddDate(0, -1, 0), ServiceEnd: past},
	})
	s.Require().NoError(err)

	active := domainContract.NewBuilder(s.contract).WithContractStatus(types.ContractStatusActive).Build()
	synced, err := s.pobService.SyncForContract(s.ctx, active)
	s.Require().NoError(err)
	s.Len(synced, 2)

	open, err := s.pobRepo.GetByID(s.ctx, pobs[0].ID())
	s.Require().NoError(err)
	s.Equal(types.PerformanceObligationStatusActive, open.POBStatus())
	ended, err := s.pobRepo.GetByID(s.ctx, pobs[1].ID())
	s.Require().NoError(err)
	s.Equal(types.PerformanceObligationStatusSatisfied, ended.POBStatus())
}

func TestEarnedByPOB(t *testing.T) {
	d := decimal.RequireFromString
	at := func(m time.Month, day int) time.Time { return time.Date(2026, m, day, 0, 0, 0, 0, time.UTC) }
	seats := domainPOB.NewBuilder(nil).WithID("pob_seats").WithRecognitionMethod(types.RecognitionMethodStraightLine).WithAmortizationMethod(types.AmortizationDaily).Build()
	setup := domainPOB.NewBuilder(nil).WithID("pob_setup").WithRecognitionMethod(types.RecognitionMethodPointInTime).WithAmortizationMethod(types.AmortizationDaily).Build()
	asInvoiced := domainPOB.NewBuilder(nil).WithID("pob_invoiced").WithRecognitionMethod(types.RecognitionMethodAsInvoiced).WithAmortizationMethod(types.AmortizationDaily).Build()
	pricePOBs := map[string]*domainPOB.PerformanceObligation{"price_sli_seats": seats, "price_sli_setup": setup, "price_sli_invoiced": asInvoiced}

	line := func(id, sli, amount string, start, end *time.Time) *invoice.InvoiceLineItem {
		return &invoice.InvoiceLineItem{ID: id, SubscriptionLineItemID: lo.ToPtr(sli), PriceID: lo.ToPtr("price_" + sli), Amount: d(amount), PeriodStart: start, PeriodEnd: end}
	}
	inv := func(id string, invoiceType types.InvoiceType, finalizedAt time.Time, lines ...*invoice.InvoiceLineItem) *invoice.Invoice {
		return &invoice.Invoice{ID: id, InvoiceType: invoiceType, Currency: "usd", FinalizedAt: lo.ToPtr(finalizedAt), LineItems: lines}
	}

	april := inv("inv_apr", types.InvoiceTypeSubscription, at(4, 1),
		line("l_apr", "sli_seats", "90", lo.ToPtr(at(4, 1)), lo.ToPtr(at(5, 1))),
		line("l_setup", "sli_setup", "50", nil, nil),
		line("l_other", "sli_unknown", "999", lo.ToPtr(at(4, 1)), lo.ToPtr(at(5, 1))))
	upgrade := inv("inv_upgrade", types.InvoiceTypeOneOff, at(4, 21),
		line("l_credit", "sli_seats", "-30", lo.ToPtr(at(4, 21)), lo.ToPtr(at(5, 1))),
		line("l_charge", "sli_seats", "40", lo.ToPtr(at(4, 21)), lo.ToPtr(at(5, 1))))
	// Issued on May 1 and finalized two days later: its journal entry is dated May 1.
	may := inv("inv_may", types.InvoiceTypeSubscription, at(5, 3),
		line("l_usage", "sli_invoiced", "90", lo.ToPtr(at(4, 1)), lo.ToPtr(at(5, 1))),
		line("l_yearly", "sli_invoiced", "1200", lo.ToPtr(at(5, 1)), lo.ToPtr(at(17, 1))))
	may.IssueDate = lo.ToPtr(at(5, 1))

	tests := []struct {
		name   string
		inputs *earningInputs
		asOf   time.Time
		want   map[string]string
	}{
		{
			name:   "invoice lines and proration lines add, each over its own period",
			inputs: &earningInputs{invoices: []*invoice.Invoice{april, upgrade}},
			asOf:   at(5, 1),
			want:   map[string]string{"pob_seats": "100", "pob_setup": "50"},
		},
		{
			name:   "a line without a period earns at finalization",
			inputs: &earningInputs{invoices: []*invoice.Invoice{april}},
			asOf:   at(4, 2),
			want:   map[string]string{"pob_seats": "3", "pob_setup": "50"},
		},
		{
			name: "a priced line with no subscription line item earns nothing, as it posts to revenue",
			inputs: &earningInputs{invoices: []*invoice.Invoice{april, inv("inv_manual", types.InvoiceTypeOneOff, at(4, 1),
				&invoice.InvoiceLineItem{ID: "l_manual", PriceID: lo.ToPtr("price_sli_seats"), Amount: d("500"), PeriodStart: lo.ToPtr(at(4, 1)), PeriodEnd: lo.ToPtr(at(5, 1))})}},
			asOf: at(5, 1),
			want: map[string]string{"pob_seats": "90", "pob_setup": "50"},
		},
		{
			name:   "as-invoiced: April usage invoiced on May 1 earns nothing in April",
			inputs: &earningInputs{invoices: []*invoice.Invoice{may}},
			asOf:   at(5, 1),
			want:   map[string]string{"pob_invoiced": "0"},
		},
		{
			name:   "as-invoiced: the usage and the year billed in advance earn in full on the issue date",
			inputs: &earningInputs{invoices: []*invoice.Invoice{may}},
			asOf:   at(5, 2),
			want:   map[string]string{"pob_invoiced": "1290"},
		},
		{
			name: "inclusive tax comes off through the invoice's line nets",
			inputs: &earningInputs{
				invoices: []*invoice.Invoice{inv("inv_tax", types.InvoiceTypeSubscription, at(4, 1), line("l_tax", "sli_seats", "110", lo.ToPtr(at(4, 1)), lo.ToPtr(at(5, 1))))},
				taxes:    []*taxapplied.TaxApplied{{EntityType: types.TaxRateEntityTypeInvoice, EntityID: "inv_tax", TaxAmount: d("10"), TaxBehavior: types.TaxBehaviorInclusive}},
			},
			asOf: at(5, 1),
			want: map[string]string{"pob_seats": "100"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := earnedByPOB(pricePOBs, tt.inputs, tt.asOf, time.UTC)

			require.Len(t, got, len(tt.want))
			for id, want := range tt.want {
				require.True(t, d(want).Equal(got[id].Round(2)), "%s: want %s, got %s", id, want, got[id])
			}
		})
	}
}

// TestEarnedToDate earns a straight-line POB from its allocation and an as-consumed POB from its invoices,
// through the in-memory stores.
func TestEarnedToDate(t *testing.T) {
	ctx := testutil.SetupContext()
	at := func(m time.Month, day int) time.Time { return time.Date(2026, m, day, 0, 0, 0, 0, time.UTC) }

	contracts := testutil.NewInMemoryContractStore()
	pobs := testutil.NewInMemoryPOBStore(contracts)
	subs := testutil.NewInMemorySubscriptionStore()
	invoices := testutil.NewInMemoryInvoiceStore()
	prices := testutil.NewInMemoryPriceStore()
	journals := testutil.NewInMemoryJournalStore(testutil.NewInMemoryAccountingPeriodStore())
	creditNotes := testutil.NewInMemoryCreditNoteStore()
	service := NewPerformanceObligationService(pobs, contracts, subs, invoices, creditNotes, testutil.NewInMemoryTaxAppliedStore(), prices, nil, journalsvc.NewJournalService(journals, nil))

	sub := &subscription.Subscription{ID: "subs_1", Timezone: "UTC", BaseModel: types.GetDefaultBaseModel(ctx)}
	require.NoError(t, subs.Create(ctx, sub))
	lineItem := func(id string, priceType types.PriceType) *subscription.SubscriptionLineItem {
		return &subscription.SubscriptionLineItem{ID: id, SubscriptionID: sub.ID, PriceID: "price_" + id, PriceType: priceType,
			BillingPeriod: types.BILLING_PERIOD_MONTHLY, StartDate: at(4, 1), BaseModel: types.GetDefaultBaseModel(ctx)}
	}
	sub.LineItems = []*subscription.SubscriptionLineItem{lineItem("sli_seats", types.PRICE_TYPE_FIXED), lineItem("sli_usage", types.PRICE_TYPE_USAGE)}

	c := domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID("contract_1").WithContractStatus(types.ContractStatusActive).WithStatus(types.StatusPublished).Build()
	require.NoError(t, contracts.CreateWithAssociation(ctx, c, domainContract.NewAssociationBuilder(nil).
		WithID("contract_assoc_1").WithEntityType(types.RevRecEntityTypeSubscription).WithEntityID(sub.ID).WithStatus(types.StatusPublished).Build()))
	// One POB per line item's Product: seats earn their 90 allocated over April straight line, usage what it bills.
	for _, li := range sub.LineItems {
		productID := "prod_" + li.ID
		usage := li.PriceType == types.PRICE_TYPE_USAGE
		require.NoError(t, prices.Create(ctx, &price.Price{ID: li.PriceID, ProductID: productID, Type: li.PriceType,
			BillingPeriod: types.BILLING_PERIOD_MONTHLY, BaseModel: types.GetDefaultBaseModel(ctx)}))
		require.NoError(t, pobs.Create(ctx, domainPOB.NewBuilder(nil).WithID("pob_"+li.ID).WithContractID(c.ID()).WithProductID(productID).WithName(li.ID).
			WithRecognitionMethod(lo.Ternary(usage, types.RecognitionMethodAsConsumed, types.RecognitionMethodStraightLine)).
			WithAllocatedAmount(lo.Ternary(usage, decimal.Zero, decimal.NewFromInt(90))).WithServiceStart(at(4, 1)).WithServiceEnd(lo.ToPtr(at(5, 1))).
			WithAmortizationMethod(types.AmortizationPeriodEvenProrated).WithPOBStatus(types.PerformanceObligationStatusActive).WithStatus(types.StatusPublished).Build()))
	}

	// The seats product also has an as-invoiced POB, as for its usage: the seats' lines must not earn there too.
	require.NoError(t, pobs.Create(ctx, domainPOB.NewBuilder(nil).WithID("pob_seats_invoiced").WithContractID(c.ID()).WithProductID("prod_sli_seats").
		WithRecognitionMethod(types.RecognitionMethodAsInvoiced).WithServiceStart(at(4, 1)).WithServiceEnd(lo.ToPtr(at(5, 1))).
		WithPOBStatus(types.PerformanceObligationStatusActive).WithStatus(types.StatusPublished).Build()))

	newInvoice := func(id string, status types.InvoiceStatus, lines ...*invoice.InvoiceLineItem) *invoice.Invoice {
		return &invoice.Invoice{ID: id, SubscriptionID: lo.ToPtr(sub.ID), InvoiceType: types.InvoiceTypeSubscription, InvoiceStatus: status,
			Currency: "usd", FinalizedAt: lo.ToPtr(at(4, 1)), LineItems: lines, EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)}
	}
	newLine := func(id, sli, amount string) *invoice.InvoiceLineItem {
		return &invoice.InvoiceLineItem{ID: id, SubscriptionLineItemID: lo.ToPtr(sli), PriceID: lo.ToPtr("price_" + sli), Amount: decimal.RequireFromString(amount),
			PeriodStart: lo.ToPtr(at(4, 1)), PeriodEnd: lo.ToPtr(at(5, 1)), EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)}
	}
	require.NoError(t, invoices.CreateWithLineItems(ctx, newInvoice("inv_apr", types.InvoiceStatusFinalized, newLine("l_seats", "sli_seats", "90"), newLine("l_usage", "sli_usage", "50"))))
	require.NoError(t, invoices.CreateWithLineItems(ctx, newInvoice("inv_void", types.InvoiceStatusVoided, newLine("l_void", "sli_seats", "1000"))))
	// A 100 credit note on usage on Apr 20, more than it earned, then its void on Apr 25.
	for i, eventType := range []types.JournalEventType{types.JournalEventCreditNoteFinalized, types.JournalEventCreditNoteVoided} {
		require.NoError(t, journals.CreateWithLines(ctx, domainJournal.NewBuilder(nil).WithID("je_cn_"+string(eventType)).
			WithEventType(eventType).WithSource(types.RevRecEntityTypeCreditNote, "cn_1").WithEntryStatus(types.JournalEntryStatusDraft).WithBusinessDate(lo.Ternary(i == 0, at(4, 20), at(4, 25))).WithCurrency("usd").
			WithLines([]*domainJournal.Line{
				domainJournal.NewLineBuilder(nil).WithID("jl_d_" + string(eventType)).WithAccount(types.LedgerAccountDeferredRevenue).
					WithDirection(lo.Ternary(i == 0, types.JournalDirectionDebit, types.JournalDirectionCredit)).WithAmount(decimal.NewFromInt(100)).WithPOBID("pob_sli_usage").Build(),
				domainJournal.NewLineBuilder(nil).WithID("jl_ar_" + string(eventType)).WithAccount(types.LedgerAccountReceivable).
					WithDirection(lo.Ternary(i == 0, types.JournalDirectionCredit, types.JournalDirectionDebit)).WithAmount(decimal.NewFromInt(100)).Build(),
			}).Build()))
	}

	// Apr 20 is today: the open month's preview ends there but counts the credit note posted that day.
	byDate, err := service.EarnedToDate(ctx, dto.EarnedToDateRequest{
		ContractID: c.ID(),
		AsOfs:      []time.Time{at(4, 16), at(4, 22), at(5, 3), at(4, 20)},
		Today:      at(4, 20),
	})
	require.NoError(t, err)
	require.Len(t, byDate, 4, "one map per asOf")
	midApril, credited, earned, creditedToday := byDate[0], byDate[1], byDate[2], byDate[3]

	seats, err := pobs.GetByID(ctx, "pob_sli_seats")
	require.NoError(t, err)
	usage, err := pobs.GetByID(ctx, "pob_sli_usage")
	require.NoError(t, err)
	require.Len(t, earned, 3, "every POB of the contract is present")
	require.Equal(t, "0", earned["pob_seats_invoiced"].String(), "the seats' lines belong to their straight-line POB only")
	require.Equal(t, "90", earned[seats.ID()].String(), "seats earn their allocation over April, whatever is billed")
	require.Equal(t, "50", earned[usage.ID()].String(), "usage: April's invoiced 50 only; the voided credit note nets out")
	require.Equal(t, "45", midApril[seats.ID()].String(), "15 of April's 30 days of the allocation")
	require.Equal(t, "25", midApril[usage.ID()].String(), "usage earns daily: 15 of April's 30 days")
	require.Equal(t, "0", credited[usage.ID()].String(), "the credit note takes the 35 earned by Apr 22 to zero until its void")
	require.Equal(t, "0", creditedToday[usage.ID()].String(), "a credit note posted today takes today's preview to zero at once")

	// On Jun 1 the asOf ends May, not a preview: a credit note posted that day belongs to June.
	require.NoError(t, journals.CreateWithLines(ctx, domainJournal.NewBuilder(nil).WithID("je_cn_jun1").
		WithEventType(types.JournalEventCreditNoteFinalized).WithSource(types.RevRecEntityTypeCreditNote, "cn_2").WithEntryStatus(types.JournalEntryStatusDraft).WithBusinessDate(at(6, 1)).WithCurrency("usd").
		WithLines([]*domainJournal.Line{
			domainJournal.NewLineBuilder(nil).WithID("jl_d_jun1").WithAccount(types.LedgerAccountDeferredRevenue).
				WithDirection(types.JournalDirectionDebit).WithAmount(decimal.NewFromInt(10)).WithPOBID("pob_sli_usage").Build(),
			domainJournal.NewLineBuilder(nil).WithID("jl_ar_jun1").WithAccount(types.LedgerAccountReceivable).
				WithDirection(types.JournalDirectionCredit).WithAmount(decimal.NewFromInt(10)).Build(),
		}).Build()))
	firstOfMonth, err := service.EarnedToDate(ctx, dto.EarnedToDateRequest{ContractID: c.ID(), AsOfs: []time.Time{at(6, 1)}, Today: at(6, 1)})
	require.NoError(t, err)
	require.Equal(t, "50", firstOfMonth[0][usage.ID()].String(), "a credit note on the 1st does not reduce the month before")
}

func TestSyncAndRead(t *testing.T) {
	ctx := testutil.SetupContext()
	contracts := testutil.NewInMemoryContractStore()
	pobs := testutil.NewInMemoryPOBStore(contracts)
	periods := testutil.NewInMemoryAccountingPeriodStore()
	journals := testutil.NewInMemoryJournalStore(periods)
	service := NewPerformanceObligationService(pobs, contracts, nil, nil, nil, nil, nil, nil, journalsvc.NewJournalService(journals, nil))

	c := domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID("contract_1").WithCustomerID("cust_1").WithCurrency("usd").WithContractStatus(types.ContractStatusActive).WithStatus(types.StatusPublished).Build()
	require.NoError(t, contracts.Create(ctx, c))

	// A posted revenue entry counts toward earned to date; a preview does not.
	jan, err := periods.GetOrCreate(ctx, time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	for _, status := range []types.JournalEntryStatus{types.JournalEntryStatusDraft, types.JournalEntryStatusPreview} {
		require.NoError(t, journals.CreateWithLines(ctx, domainJournal.NewBuilder(nil).WithID("je_"+string(status)).
			WithEventType(types.JournalEventRevenueEarned).WithSource(types.RevRecEntityTypePOB, "pob_prod_platform").
			WithAccountingPeriodID(jan.ID()).WithCustomerID("cust_1").WithContractID(c.ID()).WithCurrency("usd").
			WithEntryStatus(status).WithCreatedAt(time.Now().UTC()).
			WithLines([]*domainJournal.Line{
				domainJournal.NewLineBuilder(nil).WithID("jl_d_" + string(status)).WithAccount(types.LedgerAccountDeferredRevenue).
					WithDirection(types.JournalDirectionDebit).WithAmount(decimal.NewFromInt(100)).WithPOBID("pob_prod_platform").Build(),
				domainJournal.NewLineBuilder(nil).WithID("jl_r_" + string(status)).WithAccount(types.LedgerAccountRevenue).
					WithDirection(types.JournalDirectionCredit).WithAmount(decimal.NewFromInt(100)).WithPOBID("pob_prod_platform").Build(),
			}).Build()))
	}
	for id, method := range map[string]types.RecognitionMethod{"prod_platform": types.RecognitionMethodStraightLine, "prod_api": types.RecognitionMethodAsConsumed} {
		require.NoError(t, pobs.Create(ctx, domainPOB.NewBuilder(nil).WithID("pob_"+id).WithContractID(c.ID()).WithProductID(id).WithName(id).
			WithRecognitionMethod(method).WithPOBStatus(types.PerformanceObligationStatusDraft).WithStatus(types.StatusPublished).Build()))
	}

	// A sync activates the POBs of the active contract a missed hook left as drafts, and a second one changes nothing.
	for range 2 {
		_, err = service.SyncForContract(ctx, c)
		require.NoError(t, err)
	}
	all, err := service.GetPerformanceObligations(ctx, nil)
	require.NoError(t, err)
	require.Len(t, all.Items, 2)
	earned := lo.SliceToMap(all.Items, func(p *dto.PerformanceObligationResponse) (string, string) { return p.ID, p.EarnedToDate.String() })
	require.Equal(t, map[string]string{"pob_prod_platform": "100", "pob_prod_api": "0"}, earned)

	one, err := service.GetPerformanceObligations(ctx, &pobRepo.Filter{QueryFilter: types.NewDefaultQueryFilter(), PerformanceObligationIDs: []string{"pob_prod_platform"}})
	require.NoError(t, err)
	require.Len(t, one.Items, 1)
	got := one.Items[0]
	require.Equal(t, c.ID(), got.ContractID)
	require.Equal(t, "prod_platform", got.ProductID)
	require.Equal(t, types.PerformanceObligationStatusActive, got.POBStatus)

	filter := pobRepo.NewFilter()
	filter.CustomerIDs = []string{"cust_1"}
	filter.RecognitionMethods = []types.RecognitionMethod{types.RecognitionMethodAsConsumed}
	usageOnly, err := service.GetPerformanceObligations(ctx, filter)
	require.NoError(t, err)
	require.Len(t, usageOnly.Items, 1)
	require.Equal(t, types.RecognitionMethodAsConsumed, usageOnly.Items[0].RecognitionMethod)

	filter.CustomerIDs = []string{"cust_other"}
	none, err := service.GetPerformanceObligations(ctx, filter)
	require.NoError(t, err)
	require.Empty(t, none.Items)
}

func TestPOBIDsForInvoiceLines(t *testing.T) {
	ctx := testutil.SetupContext()
	contracts := testutil.NewInMemoryContractStore()
	pobs := testutil.NewInMemoryPOBStore(contracts)
	prices := testutil.NewInMemoryPriceStore()
	service := NewPerformanceObligationService(pobs, contracts, nil, nil, nil, nil, prices, nil, nil)

	for id, pr := range map[string]*price.Price{
		"price_monthly": {ProductID: "prod_platform", Type: types.PRICE_TYPE_FIXED, BillingPeriod: types.BILLING_PERIOD_MONTHLY},
		"price_setup":   {ProductID: "prod_platform", Type: types.PRICE_TYPE_FIXED, BillingPeriod: types.BILLING_PERIOD_ONETIME},
		"price_api":     {ProductID: "prod_api", Type: types.PRICE_TYPE_USAGE, BillingPeriod: types.BILLING_PERIOD_MONTHLY},
		"price_other":   {ProductID: "prod_other", Type: types.PRICE_TYPE_FIXED, BillingPeriod: types.BILLING_PERIOD_MONTHLY},

		"price_license_monthly": {ProductID: "prod_license", Type: types.PRICE_TYPE_FIXED, BillingPeriod: types.BILLING_PERIOD_MONTHLY},
		"price_support_once":    {ProductID: "prod_support", Type: types.PRICE_TYPE_FIXED, BillingPeriod: types.BILLING_PERIOD_ONETIME},

		"price_platform_usage": {ProductID: "prod_platform", Type: types.PRICE_TYPE_USAGE, BillingPeriod: types.BILLING_PERIOD_MONTHLY},
		"price_api_fee":        {ProductID: "prod_api", Type: types.PRICE_TYPE_FIXED, BillingPeriod: types.BILLING_PERIOD_MONTHLY},
	} {
		pr.ID, pr.BaseModel = id, types.GetDefaultBaseModel(ctx)
		require.NoError(t, prices.Create(ctx, pr))
	}
	for id, key := range map[string]struct {
		productID string
		method    types.RecognitionMethod
	}{
		"pob_access": {"prod_platform", types.RecognitionMethodStraightLine},
		"pob_setup":  {"prod_platform", types.RecognitionMethodPointInTime},
		"pob_api":    {"prod_api", types.RecognitionMethodAsConsumed},

		"pob_license": {"prod_license", types.RecognitionMethodPointInTime},
		"pob_support": {"prod_support", types.RecognitionMethodStraightLine},

		"pob_platform_invoiced": {"prod_platform", types.RecognitionMethodAsInvoiced},
		"pob_api_invoiced":      {"prod_api", types.RecognitionMethodAsInvoiced},
	} {
		require.NoError(t, pobs.Create(ctx, domainPOB.NewBuilder(nil).WithID(id).WithContractID("contract_1").WithProductID(key.productID).
			WithRecognitionMethod(key.method).WithStatus(types.StatusPublished).Build()))
	}

	tests := []struct {
		name string
		line *invoice.InvoiceLineItem
		want string
	}{
		{name: "recurring fee of a product → its straight-line POB", line: &invoice.InvoiceLineItem{SubscriptionLineItemID: lo.ToPtr("sli_1"), PriceID: lo.ToPtr("price_monthly")}, want: "pob_access"},
		{name: "one-time fee of the same product → its point-in-time POB", line: &invoice.InvoiceLineItem{SubscriptionLineItemID: lo.ToPtr("sli_2"), PriceID: lo.ToPtr("price_setup")}, want: "pob_setup"},
		{name: "usage → its as-consumed POB", line: &invoice.InvoiceLineItem{SubscriptionLineItemID: lo.ToPtr("sli_3"), PriceID: lo.ToPtr("price_api")}, want: "pob_api"},
		{name: "monthly charge on delivery → the product's only fixed POB", line: &invoice.InvoiceLineItem{SubscriptionLineItemID: lo.ToPtr("sli_5"), PriceID: lo.ToPtr("price_license_monthly")}, want: "pob_license"},
		{name: "one-time fee evenly → the product's only fixed POB", line: &invoice.InvoiceLineItem{SubscriptionLineItemID: lo.ToPtr("sli_7"), PriceID: lo.ToPtr("price_support_once")}, want: "pob_support"},
		{name: "usage of a product with fixed and as-invoiced POBs → the as-invoiced POB", line: &invoice.InvoiceLineItem{SubscriptionLineItemID: lo.ToPtr("sli_8"), PriceID: lo.ToPtr("price_platform_usage")}, want: "pob_platform_invoiced"},
		{name: "fee of a product with as-consumed and as-invoiced POBs → the as-invoiced POB", line: &invoice.InvoiceLineItem{SubscriptionLineItemID: lo.ToPtr("sli_9"), PriceID: lo.ToPtr("price_api_fee")}, want: "pob_api_invoiced"},
		{name: "no subscription line item has no POB", line: &invoice.InvoiceLineItem{PriceID: lo.ToPtr("price_monthly")}, want: ""},
		{name: "a product with no POB in the contract is left out", line: &invoice.InvoiceLineItem{SubscriptionLineItemID: lo.ToPtr("sli_4"), PriceID: lo.ToPtr("price_other")}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := service.POBIDsForInvoiceLines(ctx, "contract_1", []*invoice.InvoiceLineItem{tt.line})
			require.NoError(t, err)
			require.Equal(t, tt.want, got[tt.line.ID])
		})
	}
}
