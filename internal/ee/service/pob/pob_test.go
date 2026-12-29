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
	s.pobService = NewPerformanceObligationService(s.pobRepo, contracts, nil, testutil.NewInMemorySettingsStore(), nil)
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

			svc := NewPerformanceObligationService(pobs, contracts, nil, settingsStore, nil)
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

func TestSyncAndRead(t *testing.T) {
	ctx := testutil.SetupContext()
	contracts := testutil.NewInMemoryContractStore()
	pobs := testutil.NewInMemoryPOBStore(contracts)
	periods := testutil.NewInMemoryAccountingPeriodStore()
	journals := testutil.NewInMemoryJournalStore(periods)
	service := NewPerformanceObligationService(pobs, contracts, nil, nil, journalsvc.NewJournalService(journals, nil))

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

func TestPOBsForInvoiceLines(t *testing.T) {
	ctx := testutil.SetupContext()
	contracts := testutil.NewInMemoryContractStore()
	pobs := testutil.NewInMemoryPOBStore(contracts)
	prices := testutil.NewInMemoryPriceStore()
	service := NewPerformanceObligationService(pobs, contracts, prices, nil, nil)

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
			got, err := service.POBsForInvoiceLines(ctx, "contract_1", []*invoice.InvoiceLineItem{tt.line})
			require.NoError(t, err)
			require.Equal(t, tt.want, got[tt.line.ID].ID())
		})
	}
}
