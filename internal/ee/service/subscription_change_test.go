package service

import (
	"fmt"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	"github.com/flexprice/flexprice/internal/domain/events"
	invoicedomain "github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/proration"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	walletdomain "github.com/flexprice/flexprice/internal/domain/wallet"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

type SubscriptionChangeServiceTestSuite struct {
	testutil.BaseServiceTestSuite
	subscriptionChangeService *subscriptionChangeService
	subscriptionService       *subscriptionService
	planService               *planService
	priceService              *priceService
}

func (s *SubscriptionChangeServiceTestSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.setupServices()
}

func (s *SubscriptionChangeServiceTestSuite) TearDownTest() {
	s.BaseServiceTestSuite.TearDownTest()
}

func (s *SubscriptionChangeServiceTestSuite) setupServices() {
	serviceParams := ServiceParams{
		CheckoutSessionRepo:          s.GetStores().CheckoutSessionRepo,
		Logger:                       s.GetLogger(),
		Config:                       s.GetConfig(),
		DB:                           s.GetDB(),
		TaxAssociationRepo:           s.GetStores().TaxAssociationRepo,
		TaxRateRepo:                  s.GetStores().TaxRateRepo,
		AuthRepo:                     s.GetStores().AuthRepo,
		UserRepo:                     s.GetStores().UserRepo,
		EventRepo:                    s.GetStores().EventRepo,
		MeterRepo:                    s.GetStores().MeterRepo,
		MeterUsageRepo:               s.GetStores().MeterUsageRepo,
		PriceRepo:                    s.GetStores().PriceRepo,
		PriceUnitRepo:                s.GetStores().PriceUnitRepo,
		CustomerRepo:                 s.GetStores().CustomerRepo,
		PlanRepo:                     s.GetStores().PlanRepo,
		SubRepo:                      s.GetStores().SubscriptionRepo,
		SubscriptionLineItemRepo:     s.GetStores().SubscriptionLineItemRepo,
		SubscriptionPhaseRepo:        s.GetStores().SubscriptionPhaseRepo,
		SubScheduleRepo:              s.GetStores().SubscriptionScheduleRepo,
		WalletRepo:                   s.GetStores().WalletRepo,
		InvoiceLineItemRepo:          s.GetStores().InvoiceLineItemRepo,
		TenantRepo:                   s.GetStores().TenantRepo,
		InvoiceRepo:                  s.GetStores().InvoiceRepo,
		HostedInvoiceTokenRepo:       s.GetStores().HostedInvoiceTokenRepo,
		FeatureRepo:                  s.GetStores().FeatureRepo,
		EntitlementRepo:              s.GetStores().EntitlementRepo,
		EntitlementGrantRepo:         s.GetStores().EntitlementGrantRepo,
		PaymentRepo:                  s.GetStores().PaymentRepo,
		SecretRepo:                   s.GetStores().SecretRepo,
		EnvironmentRepo:              s.GetStores().EnvironmentRepo,
		TaskRepo:                     s.GetStores().TaskRepo,
		CreditGrantRepo:              s.GetStores().CreditGrantRepo,
		CreditGrantApplicationRepo:   s.GetStores().CreditGrantApplicationRepo,
		CouponRepo:                   s.GetStores().CouponRepo,
		CouponAssociationRepo:        s.GetStores().CouponAssociationRepo,
		CouponApplicationRepo:        s.GetStores().CouponApplicationRepo,
		AddonAssociationRepo:         s.GetStores().AddonAssociationRepo,
		TaxAppliedRepo:               s.GetStores().TaxAppliedRepo,
		CreditNoteRepo:               s.GetStores().CreditNoteRepo,
		CreditNoteLineItemRepo:       s.GetStores().CreditNoteLineItemRepo,
		ConnectionRepo:               s.GetStores().ConnectionRepo,
		EntityIntegrationMappingRepo: s.GetStores().EntityIntegrationMappingRepo,
		SettingsRepo:                 s.GetStores().SettingsRepo,
		CommitmentRepo:               s.GetStores().CommitmentRepo,
		BillingTermRepo:              s.GetStores().BillingTermRepo,
		BillingInstalmentRepo:        s.GetStores().BillingInstalmentRepo,
		AlertLogsRepo:                s.GetStores().AlertLogsRepo,
		EventPublisher:               s.GetPublisher(),
		WebhookPublisher:             s.GetWebhookPublisher(),
		ProrationCalculator:          s.GetCalculator(),
		IntegrationFactory:           s.GetIntegrationFactory(),
		PlanPriceSyncRepo:            s.GetStores().PlanPriceSyncRepo,
		AddonPriceSyncRepo:           s.GetStores().AddonPriceSyncRepo,
	}

	s.subscriptionChangeService = NewSubscriptionChangeService(serviceParams).(*subscriptionChangeService)
	s.subscriptionService = NewSubscriptionService(serviceParams).(*subscriptionService)
	s.planService = NewPlanService(serviceParams).(*planService)
	s.priceService = NewPriceService(serviceParams).(*priceService)
}

func (s *SubscriptionChangeServiceTestSuite) createTestPlan(name string, amount decimal.Decimal) *plan.Plan {
	ctx := s.GetContext()

	planReq := dto.CreatePlanRequest{
		Name:        name,
		Description: "Test plan for subscription changes",
	}

	planResponse, err := s.planService.CreatePlan(ctx, planReq)
	require.NoError(s.T(), err)

	// Create a price for the plan
	amt := amount
	priceReq := dto.CreatePriceRequest{
		Amount:             &amt,
		Currency:           "usd",
		Type:               types.PRICE_TYPE_FIXED,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           planResponse.Plan.ID,
	}

	_, err = s.priceService.CreatePrice(ctx, priceReq)
	require.NoError(s.T(), err)

	return planResponse.Plan
}

func (s *SubscriptionChangeServiceTestSuite) createTestSubscription(planID, customerID string) *subscription.Subscription {
	ctx := s.GetContext()

	subReq := dto.CreateSubscriptionRequest{
		CustomerID:         customerID,
		PlanID:             planID,
		Currency:           "usd",
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
	}

	subResponse, err := s.subscriptionService.CreateSubscription(ctx, subReq)
	require.NoError(s.T(), err)

	// Get the subscription with line items
	sub, _, err := s.GetStores().SubscriptionRepo.GetWithLineItems(ctx, subResponse.Subscription.ID)
	require.NoError(s.T(), err)

	return sub
}

// Helper method to create test customer
func (s *SubscriptionChangeServiceTestSuite) createTestCustomer() *customer.Customer {
	ctx := s.GetContext()

	customer := &customer.Customer{
		ID:         s.GetUUID(),
		ExternalID: "ext_" + s.GetUUID(),
		Name:       "Test Customer",
		Email:      "test@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}

	err := s.GetStores().CustomerRepo.Create(ctx, customer)
	require.NoError(s.T(), err)

	return customer
}

// Helper method to create subscription change request with all required fields
func (s *SubscriptionChangeServiceTestSuite) createSubscriptionChangeRequest(targetPlanID string, prorationBehavior types.ProrationBehavior) dto.SubscriptionChangeRequest {
	return dto.SubscriptionChangeRequest{
		TargetPlanID:       targetPlanID,
		ProrationBehavior:  prorationBehavior,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
	}
}

// Helper method to create test plan with specific billing period
func (s *SubscriptionChangeServiceTestSuite) createTestPlanWithBilling(name string, amount decimal.Decimal, billingPeriod types.BillingPeriod) *plan.Plan {
	ctx := s.GetContext()

	planReq := dto.CreatePlanRequest{
		Name:        name,
		Description: "Test plan for subscription changes",
	}

	planResponse, err := s.planService.CreatePlan(ctx, planReq)
	require.NoError(s.T(), err)

	// Create a price for the plan
	amt := amount
	priceReq := dto.CreatePriceRequest{
		Amount:             &amt,
		Currency:           "usd",
		Type:               types.PRICE_TYPE_FIXED,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingPeriod:      billingPeriod,
		BillingPeriodCount: 1,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           planResponse.Plan.ID,
	}

	_, err = s.priceService.CreatePrice(ctx, priceReq)
	require.NoError(s.T(), err)

	return planResponse.Plan
}

// Helper method to create subscription with specific billing cycle
func (s *SubscriptionChangeServiceTestSuite) createTestSubscriptionWithCycle(planID, customerID string, billingCycle types.BillingCycle, billingPeriod types.BillingPeriod) *subscription.Subscription {
	ctx := s.GetContext()

	subReq := dto.CreateSubscriptionRequest{
		CustomerID:         customerID,
		PlanID:             planID,
		Currency:           "usd",
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		BillingPeriod:      billingPeriod,
		BillingPeriodCount: 1,
		BillingCycle:       billingCycle,
	}

	subResponse, err := s.subscriptionService.CreateSubscription(ctx, subReq)
	require.NoError(s.T(), err)

	// Get the subscription with line items
	sub, _, err := s.GetStores().SubscriptionRepo.GetWithLineItems(ctx, subResponse.Subscription.ID)
	require.NoError(s.T(), err)

	return sub
}

// Helper method to create usage-based plan
func (s *SubscriptionChangeServiceTestSuite) createUsageBasedPlan(name string, fixedAmount decimal.Decimal, usageAmount decimal.Decimal) (*plan.Plan, *meter.Meter) {
	ctx := s.GetContext()

	// Create meter for usage tracking
	meter := &meter.Meter{
		ID:        s.GetUUID(),
		Name:      "API Calls",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type: types.AggregationCount,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	err := s.GetStores().MeterRepo.CreateMeter(ctx, meter)
	require.NoError(s.T(), err)

	// Create plan
	planReq := dto.CreatePlanRequest{
		Name:        name,
		Description: "Usage-based test plan",
	}

	planResponse, err := s.planService.CreatePlan(ctx, planReq)
	require.NoError(s.T(), err)

	// Create fixed price
	if !fixedAmount.IsZero() {
		amt := fixedAmount
		fixedPriceReq := dto.CreatePriceRequest{
			Amount:             &amt,
			Currency:           "usd",
			Type:               types.PRICE_TYPE_FIXED,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			InvoiceCadence:     types.InvoiceCadenceAdvance,
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           planResponse.Plan.ID,
		}

		_, err = s.priceService.CreatePrice(ctx, fixedPriceReq)
		require.NoError(s.T(), err)
	}

	// Create usage price
	usageAmt := usageAmount
	usagePriceReq := dto.CreatePriceRequest{
		Amount:             &usageAmt,
		Currency:           "usd",
		Type:               types.PRICE_TYPE_USAGE,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           planResponse.Plan.ID,
		MeterID:            meter.ID,
	}

	_, err = s.priceService.CreatePrice(ctx, usagePriceReq)
	require.NoError(s.T(), err)

	return planResponse.Plan, meter
}

// Helper method to create usage-based plan with multiple meters
func (s *SubscriptionChangeServiceTestSuite) createMultiMeterUsagePlan(name string, fixedAmount decimal.Decimal, meters []struct {
	name        string
	eventName   string
	amount      decimal.Decimal
	aggregation types.AggregationType
}) (*plan.Plan, []*meter.Meter) {
	ctx := s.GetContext()

	// Create meters for usage tracking
	createdMeters := make([]*meter.Meter, len(meters))
	for i, meterSpec := range meters {
		meter := &meter.Meter{
			ID:        s.GetUUID(),
			Name:      meterSpec.name,
			EventName: meterSpec.eventName,
			Aggregation: meter.Aggregation{
				Type: meterSpec.aggregation,
			},
			BaseModel: types.GetDefaultBaseModel(ctx),
		}
		err := s.GetStores().MeterRepo.CreateMeter(ctx, meter)
		require.NoError(s.T(), err)
		createdMeters[i] = meter
	}

	// Create plan
	planReq := dto.CreatePlanRequest{
		Name:        name,
		Description: "Multi-meter usage-based test plan",
	}

	planResponse, err := s.planService.CreatePlan(ctx, planReq)
	require.NoError(s.T(), err)

	// Create fixed price component if specified
	if !fixedAmount.IsZero() {
		amt := fixedAmount
		fixedPriceReq := dto.CreatePriceRequest{
			Amount:             &amt,
			Currency:           "usd",
			Type:               types.PRICE_TYPE_FIXED,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			InvoiceCadence:     types.InvoiceCadenceAdvance,
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           planResponse.Plan.ID,
		}

		_, err = s.priceService.CreatePrice(ctx, fixedPriceReq)
		require.NoError(s.T(), err)
	}

	// Create usage prices for each meter
	for i, meterSpec := range meters {
		usageAmt := meterSpec.amount
		usagePriceReq := dto.CreatePriceRequest{
			Amount:             &usageAmt,
			Currency:           "usd",
			Type:               types.PRICE_TYPE_USAGE,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			InvoiceCadence:     types.InvoiceCadenceArrear,
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           planResponse.Plan.ID,
			MeterID:            createdMeters[i].ID,
		}

		_, err = s.priceService.CreatePrice(ctx, usagePriceReq)
		require.NoError(s.T(), err)
	}

	return planResponse.Plan, createdMeters
}

// backdateSub moves the subscription into a monthly period that started daysUsed days ago.
// Returns the refreshed subscription.
func (s *SubscriptionChangeServiceTestSuite) backdateSub(
	sub *subscription.Subscription,
	daysUsed int,
) *subscription.Subscription {
	ctx := s.GetContext()
	sub.CurrentPeriodStart = time.Now().UTC().AddDate(0, 0, -daysUsed)
	sub.CurrentPeriodEnd = sub.CurrentPeriodStart.AddDate(0, 1, 0)
	sub.BillingAnchor = sub.CurrentPeriodStart
	require.NoError(s.T(), s.GetStores().SubscriptionRepo.Update(ctx, sub))
	refreshed, _, err := s.GetStores().SubscriptionRepo.GetWithLineItems(ctx, sub.ID)
	require.NoError(s.T(), err)
	return refreshed
}

// unusedCredit is amount scaled by the part of the current period still ahead.
func (s *SubscriptionChangeServiceTestSuite) unusedCredit(sub *subscription.Subscription, amount float64) decimal.Decimal {
	coefficient, _, err := proration.CalculateProrationCoefficient(sub, sub.BillingPeriod, sub.BillingPeriodCount,
		types.Period{Start: time.Now().UTC(), End: sub.CurrentPeriodEnd}, types.StrategySecondBased)
	require.NoError(s.T(), err)
	return decimal.NewFromFloat(amount).Mul(coefficient)
}

// getInvoicesForSub lists all invoices (any status) for the given subscription ID.
// Results are returned oldest-first to make tests deterministic.
func (s *SubscriptionChangeServiceTestSuite) getInvoicesForSub(subID string) []*invoicedomain.Invoice {
	ctx := s.GetContext()
	sort := "created_at"
	order := "asc"
	filter := &types.InvoiceFilter{
		QueryFilter:    types.NewDefaultQueryFilter(),
		SubscriptionID: subID,
	}
	filter.QueryFilter.Sort = &sort
	filter.QueryFilter.Order = &order
	invoices, err := s.GetStores().InvoiceRepo.List(ctx, filter)
	require.NoError(s.T(), err)
	return invoices
}

func (s *SubscriptionChangeServiceTestSuite) getOpeningInvoiceForSub(subID string) *invoicedomain.Invoice {
	s.T().Helper()
	invoices := s.getInvoicesForSub(subID)
	require.NotEmpty(s.T(), invoices, "expected at least one invoice for subscription %s", subID)
	for _, inv := range invoices {
		reason := types.InvoiceBillingReason(inv.BillingReason)
		if reason.IsFirstSubscriptionOpenInvoiceReason() {
			return inv
		}
	}
	require.FailNow(s.T(), "expected an opening invoice with a subscription open reason", "subscription_id=%s", subID)
	return nil
}

// getWalletForCustomer returns the first wallet whose CustomerID matches,
// or nil if no wallet exists yet. Tests run with an isolated in-memory store
// so the only wallets present belong to the current test's customer(s).
func (s *SubscriptionChangeServiceTestSuite) getWalletForCustomer(customerID string) *walletdomain.Wallet {
	ctx := s.GetContext()
	wallets, err := s.GetStores().WalletRepo.GetWalletsByFilter(ctx, &types.WalletFilter{
		QueryFilter: types.NewDefaultQueryFilter(),
	})
	require.NoError(s.T(), err)
	for _, w := range wallets {
		if w.CustomerID == customerID {
			return w
		}
	}
	return nil
}

// assertAmountNear fails the test if |actual - expected| >= tol.
// Use for proration amounts where wall-clock timing introduces sub-cent variance.
func (s *SubscriptionChangeServiceTestSuite) assertAmountNear(expected, actual decimal.Decimal, tol float64, msg string) {
	s.T().Helper()
	diff := actual.Sub(expected).Abs()
	tolDec := decimal.NewFromFloat(tol)
	assert.True(s.T(), diff.LessThan(tolDec),
		"%s: expected %s ≈ %s (tol=%s), got diff=%s", msg, expected, actual, tolDec, diff)
}

func (s *SubscriptionChangeServiceTestSuite) TestPreviewSubscriptionUpgrade() {
	ctx := s.GetContext()

	// Create test data
	customer := s.createTestCustomer()
	basicPlan := s.createTestPlan("Basic", decimal.NewFromFloat(10.00))
	premiumPlan := s.createTestPlan("Premium", decimal.NewFromFloat(20.00))
	testSub := s.createTestSubscription(basicPlan.ID, customer.ID)

	// Create preview request
	req := s.createSubscriptionChangeRequest(premiumPlan.ID, types.ProrationBehaviorCreateProrations)

	// Test preview
	response, err := s.subscriptionChangeService.PreviewSubscriptionChange(ctx, testSub.ID, req)

	// Assertions
	require.NoError(s.T(), err)
	assert.NotNil(s.T(), response)
	assert.Equal(s.T(), testSub.ID, response.SubscriptionID)
	assert.Equal(s.T(), basicPlan.ID, response.CurrentPlan.ID)
	assert.Equal(s.T(), premiumPlan.ID, response.TargetPlan.ID)
	assert.Equal(s.T(), types.SubscriptionChangeTypeUpgrade, response.ChangeType)
	assert.NotNil(s.T(), response.ProrationDetails)
	assert.NotNil(s.T(), response.NextInvoicePreview)
}

func (s *SubscriptionChangeServiceTestSuite) TestPreviewSubscriptionDowngrade() {
	ctx := s.GetContext()

	// Create test data
	customer := s.createTestCustomer()
	basicPlan := s.createTestPlan("Basic", decimal.NewFromFloat(10.00))
	premiumPlan := s.createTestPlan("Premium", decimal.NewFromFloat(20.00))
	testSub := s.createTestSubscription(premiumPlan.ID, customer.ID)

	// Create preview request
	req := s.createSubscriptionChangeRequest(basicPlan.ID, types.ProrationBehaviorCreateProrations)

	// Test preview
	response, err := s.subscriptionChangeService.PreviewSubscriptionChange(ctx, testSub.ID, req)

	// Assertions
	require.NoError(s.T(), err)
	assert.NotNil(s.T(), response)
	assert.Equal(s.T(), testSub.ID, response.SubscriptionID)
	assert.Equal(s.T(), premiumPlan.ID, response.CurrentPlan.ID)
	assert.Equal(s.T(), basicPlan.ID, response.TargetPlan.ID)
	assert.Equal(s.T(), types.SubscriptionChangeTypeDowngrade, response.ChangeType)
	assert.Contains(s.T(), response.Warnings, "This is a downgrade. You may lose access to certain features.")
}

func (s *SubscriptionChangeServiceTestSuite) TestPreviewSubscriptionLateral() {
	ctx := s.GetContext()

	// Create test data
	customer := s.createTestCustomer()
	plan1 := s.createTestPlan("Plan A", decimal.NewFromFloat(15.00))
	plan2 := s.createTestPlan("Plan B", decimal.NewFromFloat(15.00))
	testSub := s.createTestSubscription(plan1.ID, customer.ID)

	// Create preview request
	req := s.createSubscriptionChangeRequest(plan2.ID, types.ProrationBehaviorCreateProrations)

	// Test preview
	response, err := s.subscriptionChangeService.PreviewSubscriptionChange(ctx, testSub.ID, req)

	// Assertions
	require.NoError(s.T(), err)
	assert.NotNil(s.T(), response)
	assert.Equal(s.T(), types.SubscriptionChangeTypeLateral, response.ChangeType)
}

func (s *SubscriptionChangeServiceTestSuite) TestPreviewQuotesPricesExecuteAttaches() {
	type planPrice struct {
		amount   int64
		currency string
		period   types.BillingPeriod
		count    int
	}

	tests := []struct {
		name          string
		planPrices    []planPrice
		requestPeriod types.BillingPeriod
	}{
		{
			name: "price on another period is not quoted",
			planPrices: []planPrice{
				{amount: 20, currency: "usd", period: types.BILLING_PERIOD_MONTHLY, count: 1},
				{amount: 200, currency: "usd", period: types.BILLING_PERIOD_ANNUAL, count: 1},
			},
			requestPeriod: types.BILLING_PERIOD_MONTHLY,
		},
		{
			name: "requested period is quoted, not the current one",
			planPrices: []planPrice{
				{amount: 20, currency: "usd", period: types.BILLING_PERIOD_MONTHLY, count: 1},
				{amount: 200, currency: "usd", period: types.BILLING_PERIOD_ANNUAL, count: 1},
			},
			requestPeriod: types.BILLING_PERIOD_ANNUAL,
		},
		{
			name: "price in another currency is not quoted",
			planPrices: []planPrice{
				{amount: 20, currency: "usd", period: types.BILLING_PERIOD_MONTHLY, count: 1},
				{amount: 18, currency: "eur", period: types.BILLING_PERIOD_MONTHLY, count: 1},
			},
			requestPeriod: types.BILLING_PERIOD_MONTHLY,
		},
		{
			name: "multi-year prices follow execute",
			planPrices: []planPrice{
				{amount: 20, currency: "usd", period: types.BILLING_PERIOD_MONTHLY, count: 1},
				{amount: 200, currency: "usd", period: types.BILLING_PERIOD_ANNUAL, count: 1},
				{amount: 380, currency: "usd", period: types.BILLING_PERIOD_ANNUAL, count: 2},
				{amount: 540, currency: "usd", period: types.BILLING_PERIOD_ANNUAL, count: 3},
			},
			requestPeriod: types.BILLING_PERIOD_ANNUAL,
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			ctx := s.GetContext()

			targetPlan := &plan.Plan{
				ID:        types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PLAN),
				Name:      "Target",
				BaseModel: types.GetDefaultBaseModel(ctx),
			}
			s.Require().NoError(s.GetStores().PlanRepo.Create(ctx, targetPlan))
			for _, planPrice := range tt.planPrices {
				s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, &price.Price{
					ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
					Amount:             decimal.NewFromInt(planPrice.amount),
					Currency:           planPrice.currency,
					EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
					EntityID:           targetPlan.ID,
					Type:               types.PRICE_TYPE_FIXED,
					BillingPeriod:      planPrice.period,
					BillingPeriodCount: planPrice.count,
					BillingModel:       types.BILLING_MODEL_FLAT_FEE,
					BillingCadence:     types.BILLING_CADENCE_RECURRING,
					InvoiceCadence:     types.InvoiceCadenceAdvance,
					BaseModel:          types.GetDefaultBaseModel(ctx),
				}))
			}

			currentPlan := s.createTestPlan("Current", decimal.NewFromInt(10))
			sub := s.createTestSubscription(currentPlan.ID, s.createTestCustomer().ID)
			req := s.createSubscriptionChangeRequest(targetPlan.ID, types.ProrationBehaviorNone)
			req.BillingPeriod = tt.requestPeriod

			preview, err := s.subscriptionChangeService.PreviewSubscriptionChange(ctx, sub.ID, req)
			s.Require().NoError(err)
			executed, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, sub.ID, req)
			s.Require().NoError(err)

			var quoted []string
			for _, line := range preview.NextInvoicePreview.LineItems {
				quoted = append(quoted, line.Amount.String())
			}

			_, attachedLines, err := s.GetStores().SubscriptionRepo.GetWithLineItems(ctx, executed.NewSubscription.ID)
			s.Require().NoError(err)
			var attached []string
			attachedTotal := decimal.Zero
			for _, line := range attachedLines {
				attachedPrice, err := s.GetStores().PriceRepo.Get(ctx, line.PriceID)
				s.Require().NoError(err)
				attached = append(attached, attachedPrice.Amount.String())
				attachedTotal = attachedTotal.Add(attachedPrice.Amount)
			}

			s.Require().NotEmpty(attached)
			s.ElementsMatch(attached, quoted)
			s.Equal(attachedTotal.String(), preview.NextInvoicePreview.Total.String())
		})
	}
}

// A period-end change is refused when it is scheduled, not left to fail at renewal.
func (s *SubscriptionChangeServiceTestSuite) TestPlanWithoutMatchingPriceIsRefused() {
	for _, changeAt := range []types.ScheduleType{types.ScheduleTypeImmediate, types.ScheduleTypePeriodEnd} {
		s.Run(string(changeAt), func() {
			s.SetupTest()
			ctx := s.GetContext()

			currentPlan := s.createTestPlan("Current", decimal.NewFromInt(10))
			yearlyPlan := s.createTestPlanWithBilling("Yearly", decimal.NewFromInt(200), types.BILLING_PERIOD_ANNUAL)
			sub := s.createTestSubscription(currentPlan.ID, s.createTestCustomer().ID)
			req := s.createSubscriptionChangeRequest(yearlyPlan.ID, types.ProrationBehaviorNone)
			req.ChangeAt = lo.ToPtr(changeAt)

			_, previewErr := s.subscriptionChangeService.PreviewSubscriptionChange(ctx, sub.ID, req)
			_, executeErr := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, sub.ID, req)

			s.Require().True(ierr.IsValidation(executeErr))
			s.ErrorContains(executeErr, "no prices found for entity")
			s.EqualError(previewErr, executeErr.Error())

			schedule, err := s.GetStores().SubscriptionScheduleRepo.GetPendingBySubscriptionAndType(
				ctx, sub.ID, types.SubscriptionScheduleChangeTypePlanChange)
			s.Require().NoError(err)
			s.Nil(schedule)
		})
	}
}

// A period-end change to a plan with a matching price is still scheduled.
func (s *SubscriptionChangeServiceTestSuite) TestPeriodEndChangeWithMatchingPriceIsScheduled() {
	ctx := s.GetContext()

	currentPlan := s.createTestPlan("Current", decimal.NewFromInt(10))
	yearlyPlan := s.createTestPlanWithBilling("Yearly", decimal.NewFromInt(200), types.BILLING_PERIOD_ANNUAL)
	sub := s.createTestSubscription(currentPlan.ID, s.createTestCustomer().ID)
	req := s.createSubscriptionChangeRequest(yearlyPlan.ID, types.ProrationBehaviorNone)
	req.BillingPeriod = types.BILLING_PERIOD_ANNUAL
	req.ChangeAt = lo.ToPtr(types.ScheduleTypePeriodEnd)

	resp, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, sub.ID, req)
	s.Require().NoError(err)

	schedule, err := s.GetStores().SubscriptionScheduleRepo.GetPendingBySubscriptionAndType(
		ctx, sub.ID, types.SubscriptionScheduleChangeTypePlanChange)
	s.Require().NoError(err)
	s.Require().NotNil(schedule)
	s.Equal(lo.FromPtr(resp.ScheduleID), schedule.ID)
}

func (s *SubscriptionChangeServiceTestSuite) TestCreateSubscriptionHonoursPreGeneratedID() {
	ctx := s.GetContext()

	customer := s.createTestCustomer()
	plan := s.createTestPlan("Basic", decimal.NewFromFloat(10.00))

	preGeneratedID := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION)

	req := dto.CreateSubscriptionRequest{
		ID:                 preGeneratedID,
		CustomerID:         customer.ID,
		PlanID:             plan.ID,
		Currency:           "usd",
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
	}

	response, err := s.subscriptionService.CreateSubscription(ctx, req)
	require.NoError(s.T(), err)
	assert.Equal(s.T(), preGeneratedID, response.Subscription.ID)
}

func (s *SubscriptionChangeServiceTestSuite) TestExecuteSubscriptionUpgrade() {
	ctx := s.GetContext()

	// Create test data
	customer := s.createTestCustomer()
	basicPlan := s.createTestPlan("Basic", decimal.NewFromFloat(10.00))
	premiumPlan := s.createTestPlan("Premium", decimal.NewFromFloat(20.00))
	testSub := s.createTestSubscription(basicPlan.ID, customer.ID)
	originalSubID := testSub.ID
	testSub.Settings = &types.SettingsOverride{SubscriptionConfig: &types.SubscriptionConfigOverride{GracePeriodDays: lo.ToPtr(10)}}
	require.NoError(s.T(), s.GetStores().SubscriptionRepo.Update(ctx, testSub))

	// Create execute request
	req := s.createSubscriptionChangeRequest(premiumPlan.ID, types.ProrationBehaviorCreateProrations)

	// Test execution
	response, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, testSub.ID, req)

	// Assertions
	require.NoError(s.T(), err)
	assert.NotNil(s.T(), response)
	assert.Equal(s.T(), types.SubscriptionChangeTypeUpgrade, response.ChangeType)
	assert.Equal(s.T(), originalSubID, response.OldSubscription.ID)
	assert.NotEqual(s.T(), originalSubID, response.NewSubscription.ID)
	assert.Equal(s.T(), types.SubscriptionStatusCancelled, response.OldSubscription.Status)
	assert.Equal(s.T(), types.SubscriptionStatusActive, response.NewSubscription.Status)
	assert.Equal(s.T(), premiumPlan.ID, response.NewSubscription.PlanID)

	// Verify old subscription is archived
	oldSub, err := s.GetStores().SubscriptionRepo.Get(ctx, originalSubID)
	require.NoError(s.T(), err)
	assert.Equal(s.T(), types.SubscriptionStatusCancelled, oldSub.SubscriptionStatus)
	assert.NotNil(s.T(), oldSub.CancelledAt)

	// Verify new subscription exists
	newSub, err := s.GetStores().SubscriptionRepo.Get(ctx, response.NewSubscription.ID)
	require.NoError(s.T(), err)
	assert.Equal(s.T(), types.SubscriptionStatusActive, newSub.SubscriptionStatus)
	assert.Equal(s.T(), premiumPlan.ID, newSub.PlanID)
	assert.Equal(s.T(), customer.ID, newSub.CustomerID)
	assert.Equal(s.T(), testSub.Settings, newSub.Settings)
}

func (s *SubscriptionChangeServiceTestSuite) TestExecuteSubscriptionChangeWithoutProration() {
	ctx := s.GetContext()

	// Create test data
	customer := s.createTestCustomer()
	basicPlan := s.createTestPlan("Basic", decimal.NewFromFloat(10.00))
	premiumPlan := s.createTestPlan("Premium", decimal.NewFromFloat(20.00))
	testSub := s.createTestSubscription(basicPlan.ID, customer.ID)

	// Create execute request without proration
	req := s.createSubscriptionChangeRequest(premiumPlan.ID, types.ProrationBehaviorNone)

	// Test execution
	response, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, testSub.ID, req)

	// Assertions
	require.NoError(s.T(), err)
	assert.NotNil(s.T(), response)
	assert.Nil(s.T(), response.ProrationApplied)
	assert.Nil(s.T(), response.Invoice)
}

func (s *SubscriptionChangeServiceTestSuite) TestPreviewSubscriptionChangeValidation() {
	ctx := s.GetContext()

	// Test with invalid subscription ID
	req := s.createSubscriptionChangeRequest("invalid-plan-id", types.ProrationBehaviorCreateProrations)

	_, err := s.subscriptionChangeService.PreviewSubscriptionChange(ctx, "invalid-sub-id", req)
	assert.Error(s.T(), err)
}

func (s *SubscriptionChangeServiceTestSuite) TestExecuteSubscriptionChangeValidation() {
	ctx := s.GetContext()

	// Test with invalid subscription ID
	req := s.createSubscriptionChangeRequest("invalid-plan-id", types.ProrationBehaviorCreateProrations)

	_, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, "invalid-sub-id", req)
	assert.Error(s.T(), err)
}

// TestMultiCadence_ProrationMutualExclusion_PlanChange: M only -> M+Q plan with MONTHLY billing_period.
// The billing-period filter now correctly picks only the MONTHLY price from the M+Q plan,
// so the resulting subscription has no mixed periods and the change succeeds.
func (s *SubscriptionChangeServiceTestSuite) TestMultiCadence_ProrationMutualExclusion_PlanChange() {
	ctx := s.GetContext()

	// Plan M only (single monthly price)
	planM := s.createTestPlan("Plan M", decimal.NewFromFloat(10.00))
	cust := s.createTestCustomer()
	testSub := s.createTestSubscription(planM.ID, cust.ID)

	// Plan M+Q (monthly + quarterly) - create via repo so we have two prices
	planMQ := &plan.Plan{
		ID:          types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PLAN),
		Name:        "Plan M+Q",
		Description: "Multi-cadence",
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}
	require.NoError(s.T(), s.GetStores().PlanRepo.Create(ctx, planMQ))
	priceM := &price.Price{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		Amount:             decimal.NewFromInt(10),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           planMQ.ID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	require.NoError(s.T(), s.GetStores().PriceRepo.Create(ctx, priceM))
	priceQ := &price.Price{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		Amount:             decimal.NewFromInt(100),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           planMQ.ID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_QUARTER,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	require.NoError(s.T(), s.GetStores().PriceRepo.Create(ctx, priceQ))

	// With BillingPeriod=MONTHLY, the filter picks only the MONTHLY price from M+Q.
	// No mixed billing periods in the new subscription → change succeeds with create_prorations.
	req := s.createSubscriptionChangeRequest(planMQ.ID, types.ProrationBehaviorCreateProrations)
	resp, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, testSub.ID, req)
	require.NoError(s.T(), err, "MONTHLY billing_period change to M+Q plan should succeed: only MONTHLY price is selected")
	assert.NotNil(s.T(), resp)
	assert.Equal(s.T(), planMQ.ID, resp.NewSubscription.PlanID)
}

func (s *SubscriptionChangeServiceTestSuite) TestCalculatePeriodEndHelper() {
	service := s.subscriptionChangeService
	start := time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC)

	// Test daily
	end := service.calculatePeriodEnd(start, types.BILLING_PERIOD_DAILY, 7)
	expected := start.AddDate(0, 0, 7)
	assert.Equal(s.T(), expected, end)

	// Test weekly
	end = service.calculatePeriodEnd(start, types.BILLING_PERIOD_WEEKLY, 2)
	expected = start.AddDate(0, 0, 14)
	assert.Equal(s.T(), expected, end)

	// Test monthly
	end = service.calculatePeriodEnd(start, types.BILLING_PERIOD_MONTHLY, 3)
	expected = start.AddDate(0, 3, 0)
	assert.Equal(s.T(), expected, end)

	// Test annual
	end = service.calculatePeriodEnd(start, types.BILLING_PERIOD_ANNUAL, 1)
	expected = start.AddDate(1, 0, 0)
	assert.Equal(s.T(), expected, end)
}

func (s *SubscriptionChangeServiceTestSuite) TestGenerateWarningsHelper() {
	service := s.subscriptionChangeService

	// Create test subscription with trial end in the future
	futureTime := time.Now().UTC().AddDate(1, 0, 0) // one year from now
	testSub := &subscription.Subscription{
		TrialEnd: &futureTime,
	}

	// Create test plan
	testPlan := &plan.Plan{
		Name: "Test Plan",
	}

	// Test downgrade warnings
	warnings := service.generateWarnings(testSub, testPlan, types.SubscriptionChangeTypeDowngrade, types.ProrationBehaviorCreateProrations)
	assert.Contains(s.T(), warnings, "This is a downgrade. You may lose access to certain features.")
	assert.Contains(s.T(), warnings, "Changing plans during trial period may end your trial immediately.")
	assert.Contains(s.T(), warnings, "Proration charges or credits will be applied to your next invoice.")

	// Test upgrade warnings (no downgrade warning)
	warnings = service.generateWarnings(testSub, testPlan, types.SubscriptionChangeTypeUpgrade, types.ProrationBehaviorNone)
	assert.NotContains(s.T(), warnings, "This is a downgrade. You may lose access to certain features.")
	assert.Contains(s.T(), warnings, "Changing plans during trial period may end your trial immediately.")
	assert.NotContains(s.T(), warnings, "Proration charges or credits will be applied to your next invoice.")
}

// ========================================
// BASIC TEST CASES
// ========================================

// TC-001: Upgrade from Basic Plan to Pro Plan
func (s *SubscriptionChangeServiceTestSuite) TestUpgradeBasicToPro() {
	ctx := s.GetContext()

	// Create test data
	customer := s.createTestCustomer()
	basicPlan := s.createTestPlan("Basic", decimal.NewFromFloat(10.00))
	proPlan := s.createTestPlan("Pro", decimal.NewFromFloat(30.00))
	testSub := s.createTestSubscription(basicPlan.ID, customer.ID)

	// Create upgrade request
	req := s.createSubscriptionChangeRequest(proPlan.ID, types.ProrationBehaviorCreateProrations)

	// Test preview first
	previewReq := req
	previewResponse, err := s.subscriptionChangeService.PreviewSubscriptionChange(ctx, testSub.ID, previewReq)

	// Assertions for preview
	require.NoError(s.T(), err)
	assert.NotNil(s.T(), previewResponse)
	assert.Equal(s.T(), types.SubscriptionChangeTypeUpgrade, previewResponse.ChangeType)
	assert.Equal(s.T(), basicPlan.ID, previewResponse.CurrentPlan.ID)
	assert.Equal(s.T(), proPlan.ID, previewResponse.TargetPlan.ID)
	assert.NotNil(s.T(), previewResponse.ProrationDetails)

	// Execute the change
	executeResponse, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, testSub.ID, req)

	// Assertions for execution
	require.NoError(s.T(), err)
	assert.NotNil(s.T(), executeResponse)
	assert.Equal(s.T(), types.SubscriptionChangeTypeUpgrade, executeResponse.ChangeType)
	assert.NotEqual(s.T(), testSub.ID, executeResponse.NewSubscription.ID)
	assert.Equal(s.T(), proPlan.ID, executeResponse.NewSubscription.PlanID)

	// Verify old subscription is archived
	oldSub, err := s.GetStores().SubscriptionRepo.Get(ctx, testSub.ID)
	require.NoError(s.T(), err)
	assert.Equal(s.T(), types.SubscriptionStatusCancelled, oldSub.SubscriptionStatus)
	assert.NotNil(s.T(), oldSub.CancelledAt)
}

// TC-002: Downgrade from Pro Plan to Basic Plan
func (s *SubscriptionChangeServiceTestSuite) TestDowngradeProToBasic() {
	ctx := s.GetContext()

	// Create test data
	customer := s.createTestCustomer()
	basicPlan := s.createTestPlan("Basic", decimal.NewFromFloat(10.00))
	proPlan := s.createTestPlan("Pro", decimal.NewFromFloat(30.00))
	testSub := s.createTestSubscription(proPlan.ID, customer.ID)

	// Create downgrade request
	req := s.createSubscriptionChangeRequest(basicPlan.ID, types.ProrationBehaviorCreateProrations)

	// Test preview
	previewReq := req
	previewResponse, err := s.subscriptionChangeService.PreviewSubscriptionChange(ctx, testSub.ID, previewReq)

	// Assertions for preview
	require.NoError(s.T(), err)
	assert.NotNil(s.T(), previewResponse)
	assert.Equal(s.T(), types.SubscriptionChangeTypeDowngrade, previewResponse.ChangeType)
	assert.Contains(s.T(), previewResponse.Warnings, "This is a downgrade. You may lose access to certain features.")

	// Execute the change
	executeResponse, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, testSub.ID, req)

	// Assertions for execution
	require.NoError(s.T(), err)
	assert.NotNil(s.T(), executeResponse)
	assert.Equal(s.T(), types.SubscriptionChangeTypeDowngrade, executeResponse.ChangeType)
	assert.Equal(s.T(), basicPlan.ID, executeResponse.NewSubscription.PlanID)
}

// ========================================
// BILLING PERIOD CHANGE TEST CASES
// ========================================

// TC-005: Monthly to Yearly Plan Change
func (s *SubscriptionChangeServiceTestSuite) TestMonthlyToYearlyChange() {
	ctx := s.GetContext()

	// Create test data
	customer := s.createTestCustomer()
	monthlyPlan := s.createTestPlanWithBilling("Basic Monthly", decimal.NewFromFloat(10.00), types.BILLING_PERIOD_MONTHLY)
	yearlyPlan := s.createTestPlanWithBilling("Basic Yearly", decimal.NewFromFloat(100.00), types.BILLING_PERIOD_ANNUAL)
	testSub := s.createTestSubscriptionWithCycle(monthlyPlan.ID, customer.ID, types.BillingCycleAnniversary, types.BILLING_PERIOD_MONTHLY)

	// Create change request — billing period must match the target plan's price period (ANNUAL)
	req := dto.SubscriptionChangeRequest{
		TargetPlanID:       yearlyPlan.ID,
		ProrationBehavior:  types.ProrationBehaviorCreateProrations,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		BillingPeriod:      types.BILLING_PERIOD_ANNUAL,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
	}

	// Test preview
	previewReq := req
	previewResponse, err := s.subscriptionChangeService.PreviewSubscriptionChange(ctx, testSub.ID, previewReq)

	// Assertions
	require.NoError(s.T(), err)
	assert.NotNil(s.T(), previewResponse)
	assert.Equal(s.T(), types.SubscriptionChangeTypeUpgrade, previewResponse.ChangeType)
	assert.NotNil(s.T(), previewResponse.ProrationDetails)

	// Execute the change
	executeResponse, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, testSub.ID, req)

	// Assertions
	require.NoError(s.T(), err)
	assert.NotNil(s.T(), executeResponse)
	assert.Equal(s.T(), yearlyPlan.ID, executeResponse.NewSubscription.PlanID)
	// Note: BillingPeriod is not exposed in SubscriptionSummary DTO, but we can verify the plan change
	assert.Equal(s.T(), yearlyPlan.ID, executeResponse.NewSubscription.PlanID)
}

// TC-006: Weekly to Monthly Plan Change
func (s *SubscriptionChangeServiceTestSuite) TestWeeklyToMonthlyChange() {
	ctx := s.GetContext()

	// Create test data
	customer := s.createTestCustomer()
	weeklyPlan := s.createTestPlanWithBilling("Pro Weekly", decimal.NewFromFloat(8.00), types.BILLING_PERIOD_WEEKLY)
	monthlyPlan := s.createTestPlanWithBilling("Pro Monthly", decimal.NewFromFloat(30.00), types.BILLING_PERIOD_MONTHLY)
	testSub := s.createTestSubscriptionWithCycle(weeklyPlan.ID, customer.ID, types.BillingCycleAnniversary, types.BILLING_PERIOD_WEEKLY)

	// Create change request
	req := s.createSubscriptionChangeRequest(monthlyPlan.ID, types.ProrationBehaviorCreateProrations)

	// Execute the change
	executeResponse, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, testSub.ID, req)

	// Assertions
	require.NoError(s.T(), err)
	assert.NotNil(s.T(), executeResponse)
	assert.Equal(s.T(), monthlyPlan.ID, executeResponse.NewSubscription.PlanID)
	// Note: BillingPeriod is not exposed in SubscriptionSummary DTO, but we can verify the plan change
	assert.Equal(s.T(), monthlyPlan.ID, executeResponse.NewSubscription.PlanID)
}

// ========================================
// PRORATION TEST CASES
// ========================================

// TC-008: Anniversary Billing Proration
func (s *SubscriptionChangeServiceTestSuite) TestAnniversaryBillingProration() {
	ctx := s.GetContext()

	// Create test data
	customer := s.createTestCustomer()
	basicPlan := s.createTestPlan("Basic", decimal.NewFromFloat(20.00))
	proPlan := s.createTestPlan("Pro", decimal.NewFromFloat(50.00))
	testSub := s.createTestSubscriptionWithCycle(basicPlan.ID, customer.ID, types.BillingCycleAnniversary, types.BILLING_PERIOD_MONTHLY)

	// Create change request
	req := s.createSubscriptionChangeRequest(proPlan.ID, types.ProrationBehaviorCreateProrations)

	// Test preview to verify proration calculation
	previewReq := req
	previewResponse, err := s.subscriptionChangeService.PreviewSubscriptionChange(ctx, testSub.ID, previewReq)

	// Assertions
	require.NoError(s.T(), err)
	assert.NotNil(s.T(), previewResponse)
	assert.NotNil(s.T(), previewResponse.ProrationDetails)
	assert.Equal(s.T(), types.BillingCycleAnniversary, testSub.BillingCycle)
}

// TC-009: Calendar Billing Proration
func (s *SubscriptionChangeServiceTestSuite) TestCalendarBillingProration() {
	ctx := s.GetContext()

	// Create test data
	customer := s.createTestCustomer()
	basicPlan := s.createTestPlan("Basic", decimal.NewFromFloat(30.00))
	proPlan := s.createTestPlan("Pro", decimal.NewFromFloat(60.00))
	testSub := s.createTestSubscriptionWithCycle(basicPlan.ID, customer.ID, types.BillingCycleCalendar, types.BILLING_PERIOD_MONTHLY)

	// Create change request
	req := s.createSubscriptionChangeRequest(proPlan.ID, types.ProrationBehaviorCreateProrations)

	// Test preview to verify proration calculation
	previewReq := req
	previewResponse, err := s.subscriptionChangeService.PreviewSubscriptionChange(ctx, testSub.ID, previewReq)

	// Assertions
	require.NoError(s.T(), err)
	assert.NotNil(s.T(), previewResponse)
	assert.NotNil(s.T(), previewResponse.ProrationDetails)
	assert.Equal(s.T(), types.BillingCycleCalendar, testSub.BillingCycle)
}

// ========================================
// ADVANCED TEST CASES
// ========================================

// TC-010: Mid-Period Upgrade with Usage Charges
func (s *SubscriptionChangeServiceTestSuite) TestMidPeriodUpgradeWithUsage() {
	ctx := s.GetContext()

	// Create test data
	customer := s.createTestCustomer()
	starterPlan, _ := s.createUsageBasedPlan("Starter", decimal.NewFromFloat(10.00), decimal.NewFromFloat(0.10))
	proPlan, _ := s.createUsageBasedPlan("Pro", decimal.NewFromFloat(30.00), decimal.NewFromFloat(0.05))
	testSub := s.createTestSubscription(starterPlan.ID, customer.ID)

	// Create change request
	req := s.createSubscriptionChangeRequest(proPlan.ID, types.ProrationBehaviorCreateProrations)

	// Execute the change
	executeResponse, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, testSub.ID, req)

	// Assertions
	require.NoError(s.T(), err)
	assert.NotNil(s.T(), executeResponse)
	assert.Equal(s.T(), proPlan.ID, executeResponse.NewSubscription.PlanID)
	assert.NotNil(s.T(), executeResponse.ProrationApplied)
}

// ========================================
// USAGE-BASED PRICING TEST CASES
// ========================================

// TC-011: Fixed Plan to Usage Plan Transition
func (s *SubscriptionChangeServiceTestSuite) TestFixedToUsagePlanTransition() {
	ctx := s.GetContext()

	// Create test data
	customer := s.createTestCustomer()
	fixedPlan := s.createTestPlan("Fixed Plan", decimal.NewFromFloat(50.00))
	usagePlan, _ := s.createUsageBasedPlan("Usage Plan", decimal.NewFromFloat(10.00), decimal.NewFromFloat(0.05))
	testSub := s.createTestSubscription(fixedPlan.ID, customer.ID)

	// Create change request
	req := s.createSubscriptionChangeRequest(usagePlan.ID, types.ProrationBehaviorCreateProrations)

	// Test preview
	previewResponse, err := s.subscriptionChangeService.PreviewSubscriptionChange(ctx, testSub.ID, req)
	require.NoError(s.T(), err)
	assert.NotNil(s.T(), previewResponse)
	assert.Equal(s.T(), types.SubscriptionChangeTypeDowngrade, previewResponse.ChangeType) // Assuming usage plans are considered downgrades from fixed high-value plans
	assert.NotNil(s.T(), previewResponse.ProrationDetails)

	// Execute the change
	executeResponse, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, testSub.ID, req)
	require.NoError(s.T(), err)
	assert.NotNil(s.T(), executeResponse)
	assert.Equal(s.T(), usagePlan.ID, executeResponse.NewSubscription.PlanID)
	assert.NotNil(s.T(), executeResponse.ProrationApplied)
}

// TestPlanChangeInvoicesCancelUsageAndDebitsPrepaidWallet verifies that an immediate
// plan change raises a cancel invoice for arrear usage on the old subscription and
// applies prepaid credits (wallet debit) so usage liability is not dropped.
func (s *SubscriptionChangeServiceTestSuite) TestPlanChangeInvoicesCancelUsageAndDebitsPrepaidWallet() {
	ctx := s.GetContext()

	cust := s.createTestCustomer()
	usagePlan, m := s.createUsageBasedPlan("Usage Source", decimal.Zero, decimal.NewFromInt(1))
	targetPlan := s.createTestPlan("Target Fixed", decimal.NewFromInt(20))
	sub := s.createTestSubscription(usagePlan.ID, cust.ID)

	// Widen the cancel window and align line-item start so seeded usage is billable.
	periodStart := time.Now().UTC().Add(-2 * time.Hour)
	sub.CurrentPeriodStart = periodStart
	require.NoError(s.T(), s.GetStores().SubscriptionRepo.Update(ctx, sub))
	lineItems, err := s.GetStores().SubscriptionLineItemRepo.ListBySubscription(ctx, sub)
	require.NoError(s.T(), err)
	for _, li := range lineItems {
		li.StartDate = periodStart
		require.NoError(s.T(), s.GetStores().SubscriptionLineItemRepo.Update(ctx, li))
	}
	sub, _, err = s.GetStores().SubscriptionRepo.GetWithLineItems(ctx, sub.ID)
	require.NoError(s.T(), err)

	walletBalance := decimal.NewFromInt(100)
	w := &walletdomain.Wallet{
		ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_WALLET),
		CustomerID:     cust.ID,
		Currency:       "usd",
		Balance:        walletBalance,
		CreditBalance:  walletBalance,
		ConversionRate: decimal.NewFromInt(1),
		WalletStatus:   types.WalletStatusActive,
		WalletType:     types.WalletTypePrePaid,
		EnvironmentID:  types.GetEnvironmentID(ctx),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	require.NoError(s.T(), s.GetStores().WalletRepo.CreateWallet(ctx, w))
	require.NoError(s.T(), s.GetStores().WalletRepo.CreateTransaction(ctx, &walletdomain.Transaction{
		ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_WALLET_TRANSACTION),
		WalletID:         w.ID,
		Type:             types.TransactionTypeCredit,
		Amount:           walletBalance,
		CreditAmount:     walletBalance,
		CreditsAvailable: walletBalance,
		TxStatus:         types.TransactionStatusCompleted,
		BaseModel:        types.GetDefaultBaseModel(ctx),
	}))

	const usageQty int64 = 10
	usageAmount := decimal.NewFromInt(usageQty) // $1/unit
	ts := periodStart.Add(time.Hour)
	records := make([]*events.MeterUsage, 0, usageQty)
	for i := int64(0); i < usageQty; i++ {
		id := types.GenerateUUIDWithPrefix("mu")
		records = append(records, &events.MeterUsage{
			Event: events.Event{
				ID:                 id,
				TenantID:           types.GetTenantID(ctx),
				EnvironmentID:      types.GetEnvironmentID(ctx),
				EventName:          m.EventName,
				CustomerID:         cust.ID,
				ExternalCustomerID: cust.ExternalID,
				Timestamp:          ts,
				IngestedAt:         ts,
				Properties:         map[string]interface{}{},
			},
			MeterID:    m.ID,
			QtyTotal:   decimal.NewFromInt(1),
			UniqueHash: fmt.Sprintf("%s:%s", m.EventName, id),
		})
	}
	require.NoError(s.T(), s.GetStores().MeterUsageRepo.BulkInsertMeterUsage(ctx, records))

	req := s.createSubscriptionChangeRequest(targetPlan.ID, types.ProrationBehaviorNone)
	execResp, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, sub.ID, req)
	require.NoError(s.T(), err)
	require.NotNil(s.T(), execResp)
	assert.Equal(s.T(), types.SubscriptionStatusCancelled, execResp.OldSubscription.Status)

	oldInvoices := s.getInvoicesForSub(sub.ID)
	var cancelInv *invoicedomain.Invoice
	for _, inv := range oldInvoices {
		if types.InvoiceBillingReason(inv.BillingReason) == types.InvoiceBillingReasonProration {
			cancelInv = inv
			break
		}
	}
	require.NotNil(s.T(), cancelInv, "plan change should create a cancel invoice on the old subscription")
	require.NotEmpty(s.T(), cancelInv.LineItems, "cancel invoice should include usage line items")

	var usageLine *invoicedomain.InvoiceLineItem
	for i := range cancelInv.LineItems {
		li := cancelInv.LineItems[i]
		if li.MeterID != nil && *li.MeterID == m.ID {
			usageLine = li
			break
		}
	}
	require.NotNil(s.T(), usageLine, "cancel invoice must include a usage line for the meter")
	assert.True(s.T(), usageAmount.Equal(usageLine.Amount),
		"usage line amount: want %s, got %s", usageAmount, usageLine.Amount)

	updatedWallet, err := s.GetStores().WalletRepo.GetWalletByID(ctx, w.ID)
	require.NoError(s.T(), err)
	expectedBalance := walletBalance.Sub(usageAmount)
	assert.True(s.T(), expectedBalance.Equal(updatedWallet.Balance),
		"prepaid wallet should be debited for cancel usage: want %s, got %s", expectedBalance, updatedWallet.Balance)
}

// // TC-012: Usage Plan to Fixed Plan Transition
// func (s *SubscriptionChangeServiceTestSuite) TestUsageToFixedPlanTransition() {
// 	ctx := s.GetContext()

// 	// Create test data
// 	customer := s.createTestCustomer()
// 	usagePlan, _ := s.createUsageBasedPlan("Usage Plan", decimal.NewFromFloat(5.00), decimal.NewFromFloat(0.10))
// 	fixedPlan := s.createTestPlan("Premium Fixed", decimal.NewFromFloat(100.00))
// 	testSub := s.createTestSubscription(usagePlan.ID, customer.ID)

// 	// Create change request
// 	req := s.createSubscriptionChangeRequest(fixedPlan.ID, types.ProrationBehaviorCreateProrations)

// 	// Test preview
// 	previewResponse, err := s.subscriptionChangeService.PreviewSubscriptionChange(ctx, testSub.ID, req)
// 	require.NoError(s.T(), err)
// 	assert.NotNil(s.T(), previewResponse)
// 	assert.Equal(s.T(), types.SubscriptionChangeTypeUpgrade, previewResponse.ChangeType)
// 	assert.NotNil(s.T(), previewResponse.ProrationDetails)

// 	// Execute the change
// 	executeResponse, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, testSub.ID, req)
// 	require.NoError(s.T(), err)
// 	assert.NotNil(s.T(), executeResponse)
// 	assert.Equal(s.T(), fixedPlan.ID, executeResponse.NewSubscription.PlanID)
// }

// // TC-013: Usage-Only Plan (No Fixed Component)
// func (s *SubscriptionChangeServiceTestSuite) TestUsageOnlyPlanTransition() {
// 	ctx := s.GetContext()

// 	// Create test data
// 	customer := s.createTestCustomer()
// 	fixedPlan := s.createTestPlan("Fixed Plan", decimal.NewFromFloat(25.00))
// 	usageOnlyPlan, _ := s.createUsageBasedPlan("Usage Only", decimal.Zero, decimal.NewFromFloat(0.02)) // No fixed amount
// 	testSub := s.createTestSubscription(fixedPlan.ID, customer.ID)

// 	// Create change request
// 	req := s.createSubscriptionChangeRequest(usageOnlyPlan.ID, types.ProrationBehaviorCreateProrations)

// 	// Execute the change
// 	executeResponse, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, testSub.ID, req)
// 	require.NoError(s.T(), err)
// 	assert.NotNil(s.T(), executeResponse)
// 	assert.Equal(s.T(), usageOnlyPlan.ID, executeResponse.NewSubscription.PlanID)
// 	assert.NotNil(s.T(), executeResponse.ProrationApplied)
// }

// // TC-014: Different Usage Pricing Models Transition
// func (s *SubscriptionChangeServiceTestSuite) TestDifferentUsagePricingTransition() {
// 	ctx := s.GetContext()

// 	// Create test data
// 	customer := s.createTestCustomer()
// 	lowUsagePlan, _ := s.createUsageBasedPlan("Low Usage", decimal.NewFromFloat(10.00), decimal.NewFromFloat(0.10))
// 	highUsagePlan, _ := s.createUsageBasedPlan("High Usage", decimal.NewFromFloat(50.00), decimal.NewFromFloat(0.01))
// 	testSub := s.createTestSubscription(lowUsagePlan.ID, customer.ID)

// 	// Create change request
// 	req := s.createSubscriptionChangeRequest(highUsagePlan.ID, types.ProrationBehaviorCreateProrations)

// 	// Test preview
// 	previewResponse, err := s.subscriptionChangeService.PreviewSubscriptionChange(ctx, testSub.ID, req)
// 	require.NoError(s.T(), err)
// 	assert.NotNil(s.T(), previewResponse)
// 	assert.Equal(s.T(), types.SubscriptionChangeTypeUpgrade, previewResponse.ChangeType) // Higher fixed fee typically means upgrade
// 	assert.NotNil(s.T(), previewResponse.ProrationDetails)

// 	// Execute the change
// 	executeResponse, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, testSub.ID, req)
// 	require.NoError(s.T(), err)
// 	assert.NotNil(s.T(), executeResponse)
// 	assert.Equal(s.T(), highUsagePlan.ID, executeResponse.NewSubscription.PlanID)
// }

// // TC-015: Usage Plan with Multiple Meters
// func (s *SubscriptionChangeServiceTestSuite) TestUsagePlanWithMultipleMeters() {
// 	ctx := s.GetContext()

// 	// Create customer
// 	customer := s.createTestCustomer()

// 	// Create a simple fixed plan for comparison
// 	simplePlan := s.createTestPlan("Simple Plan", decimal.NewFromFloat(20.00))

// 	// Create a complex usage plan with multiple meters using the new helper
// 	meterSpecs := []struct {
// 		name        string
// 		eventName   string
// 		amount      decimal.Decimal
// 		aggregation types.AggregationType
// 	}{
// 		{"API Calls", "api_call", decimal.NewFromFloat(0.01), types.AggregationCount},
// 		{"Data Transfer", "data_transfer", decimal.NewFromFloat(0.05), types.AggregationSum},
// 		{"Storage Usage", "storage_usage", decimal.NewFromFloat(0.10), types.AggregationMax},
// 	}

// 	complexPlan, createdMeters := s.createMultiMeterUsagePlan("Complex Multi-Meter Plan", decimal.NewFromFloat(50.00), meterSpecs)

// 	// Create subscription with simple plan first
// 	testSub := s.createTestSubscription(simplePlan.ID, customer.ID)

// 	// Create change request to complex usage plan
// 	req := s.createSubscriptionChangeRequest(complexPlan.ID, types.ProrationBehaviorCreateProrations)

// 	// Execute the change
// 	executeResponse, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, testSub.ID, req)
// 	require.NoError(s.T(), err)
// 	assert.NotNil(s.T(), executeResponse)
// 	assert.Equal(s.T(), complexPlan.ID, executeResponse.NewSubscription.PlanID)

// 	// Verify the new subscription has the complex pricing structure
// 	newSub, lineItems, err := s.GetStores().SubscriptionRepo.GetWithLineItems(ctx, executeResponse.NewSubscription.ID)
// 	require.NoError(s.T(), err)
// 	assert.NotNil(s.T(), newSub)
// 	assert.True(s.T(), len(lineItems) >= 4) // Should have fixed + 3 usage line items
// 	assert.Len(s.T(), createdMeters, 3)     // Verify we created the expected number of meters

// 	// Verify that each meter has different aggregation types
// 	aggregationTypes := make(map[types.AggregationType]bool)
// 	for _, meter := range createdMeters {
// 		aggregationTypes[meter.Aggregation.Type] = true
// 	}
// 	assert.Contains(s.T(), aggregationTypes, types.AggregationCount)
// 	assert.Contains(s.T(), aggregationTypes, types.AggregationSum)
// 	assert.Contains(s.T(), aggregationTypes, types.AggregationMax)
// }

// // TC-016: Usage Plan Billing Period Changes
// func (s *SubscriptionChangeServiceTestSuite) TestUsagePlanBillingPeriodChange() {
// 	ctx := s.GetContext()

// 	// Create test data
// 	customer := s.createTestCustomer()

// 	// Create monthly usage plan
// 	monthlyUsagePlan, _ := s.createUsageBasedPlan("Monthly Usage", decimal.NewFromFloat(15.00), decimal.NewFromFloat(0.08))

// 	// Create annual usage plan
// 	annualUsagePlan := s.createTestPlanWithBilling("Annual Usage", decimal.NewFromFloat(150.00), types.BILLING_PERIOD_ANNUAL)

// 	testSub := s.createTestSubscription(monthlyUsagePlan.ID, customer.ID)

// 	// Create change request
// 	req := s.createSubscriptionChangeRequest(annualUsagePlan.ID, types.ProrationBehaviorCreateProrations)

// 	// Execute the change
// 	executeResponse, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, testSub.ID, req)
// 	require.NoError(s.T(), err)
// 	assert.NotNil(s.T(), executeResponse)
// 	assert.Equal(s.T(), annualUsagePlan.ID, executeResponse.NewSubscription.PlanID)
// 	assert.NotNil(s.T(), executeResponse.ProrationApplied)
// }

// // TC-017: Usage Plan Without Proration
// func (s *SubscriptionChangeServiceTestSuite) TestUsagePlanChangeWithoutProration() {
// 	ctx := s.GetContext()

// 	// Create test data
// 	customer := s.createTestCustomer()
// 	basicUsagePlan, _ := s.createUsageBasedPlan("Basic Usage", decimal.NewFromFloat(10.00), decimal.NewFromFloat(0.05))
// 	premiumUsagePlan, _ := s.createUsageBasedPlan("Premium Usage", decimal.NewFromFloat(30.00), decimal.NewFromFloat(0.03))
// 	testSub := s.createTestSubscription(basicUsagePlan.ID, customer.ID)

// 	// Create change request without proration
// 	req := s.createSubscriptionChangeRequest(premiumUsagePlan.ID, types.ProrationBehaviorNone)

// 	// Execute the change
// 	executeResponse, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, testSub.ID, req)
// 	require.NoError(s.T(), err)
// 	assert.NotNil(s.T(), executeResponse)
// 	assert.Equal(s.T(), premiumUsagePlan.ID, executeResponse.NewSubscription.PlanID)
// 	assert.Nil(s.T(), executeResponse.ProrationApplied) // No proration should be applied
// }

// // TC-018: Complex Usage Scenario with Edge Cases
// func (s *SubscriptionChangeServiceTestSuite) TestComplexUsageScenarioEdgeCases() {
// 	ctx := s.GetContext()

// 	// Create test data
// 	customer := s.createTestCustomer()

// 	// Create plan with zero fixed cost but high usage cost
// 	highUsagePlan, _ := s.createUsageBasedPlan("High Per-Unit", decimal.Zero, decimal.NewFromFloat(1.00))

// 	// Create plan with high fixed cost but low usage cost
// 	lowUsagePlan, _ := s.createUsageBasedPlan("Low Per-Unit", decimal.NewFromFloat(100.00), decimal.NewFromFloat(0.001))

// 	testSub := s.createTestSubscription(highUsagePlan.ID, customer.ID)

// 	// Test transition from high per-unit to low per-unit pricing
// 	req := s.createSubscriptionChangeRequest(lowUsagePlan.ID, types.ProrationBehaviorCreateProrations)

// 	// Test preview
// 	previewResponse, err := s.subscriptionChangeService.PreviewSubscriptionChange(ctx, testSub.ID, req)
// 	require.NoError(s.T(), err)
// 	assert.NotNil(s.T(), previewResponse)
// 	// This should be considered an upgrade due to higher fixed costs
// 	assert.Equal(s.T(), types.SubscriptionChangeTypeUpgrade, previewResponse.ChangeType)

// 	// Execute the change
// 	executeResponse, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, testSub.ID, req)
// 	require.NoError(s.T(), err)
// 	assert.NotNil(s.T(), executeResponse)
// 	assert.Equal(s.T(), lowUsagePlan.ID, executeResponse.NewSubscription.PlanID)
// }

// // ========================================
// // VALIDATION TEST CASES
// // ========================================

// // TC-021: Invalid Plan Transition
// func (s *SubscriptionChangeServiceTestSuite) TestInvalidPlanTransition() {
// 	ctx := s.GetContext()

// 	// Create test data
// 	customer := s.createTestCustomer()
// 	basicPlan := s.createTestPlan("Basic", decimal.NewFromFloat(10.00))
// 	testSub := s.createTestSubscription(basicPlan.ID, customer.ID)

// 	// Try to change to the same plan
// 	req := s.createSubscriptionChangeRequest(basicPlan.ID, types.ProrationBehaviorCreateProrations)

// 	// This should fail
// 	_, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, testSub.ID, req)
// 	assert.Error(s.T(), err)
// 	assert.Contains(s.T(), err.Error(), "cannot change subscription to the same plan")
// }

// // TC-022: Cancelled Subscription Change Attempt
// func (s *SubscriptionChangeServiceTestSuite) TestCancelledSubscriptionChangeAttempt() {
// 	ctx := s.GetContext()

// 	// Create test data
// 	customer := s.createTestCustomer()
// 	basicPlan := s.createTestPlan("Basic", decimal.NewFromFloat(10.00))
// 	proPlan := s.createTestPlan("Pro", decimal.NewFromFloat(30.00))
// 	testSub := s.createTestSubscription(basicPlan.ID, customer.ID)

// 	// Cancel the subscription first
// 	testSub.SubscriptionStatus = types.SubscriptionStatusCancelled
// 	now := time.Now().UTC()
// 	testSub.CancelledAt = &now
// 	err := s.GetStores().SubscriptionRepo.Update(ctx, testSub)
// 	require.NoError(s.T(), err)

// 	// Try to change the cancelled subscription
// 	req := s.createSubscriptionChangeRequest(proPlan.ID, types.ProrationBehaviorCreateProrations)

// 	// This should fail
// 	_, err = s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, testSub.ID, req)
// 	assert.Error(s.T(), err)
// }

// // ========================================
// // EDGE CASES
// // ========================================

// // TC-023: No Proration Behavior
// func (s *SubscriptionChangeServiceTestSuite) TestNoProrationBehavior() {
// 	ctx := s.GetContext()

// 	// Create test data
// 	customer := s.createTestCustomer()
// 	basicPlan := s.createTestPlan("Basic", decimal.NewFromFloat(10.00))
// 	proPlan := s.createTestPlan("Pro", decimal.NewFromFloat(30.00))
// 	testSub := s.createTestSubscription(basicPlan.ID, customer.ID)

// 	// Create change request without proration
// 	req := s.createSubscriptionChangeRequest(proPlan.ID, types.ProrationBehaviorNone)

// 	// Execute the change
// 	executeResponse, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, testSub.ID, req)

// 	// Assertions
// 	require.NoError(s.T(), err)
// 	assert.NotNil(s.T(), executeResponse)
// 	assert.Equal(s.T(), proPlan.ID, executeResponse.NewSubscription.PlanID)
// 	// No proration should be applied
// 	assert.Nil(s.T(), executeResponse.ProrationApplied)
// }

// // TC-024: Lateral Plan Change
// func (s *SubscriptionChangeServiceTestSuite) TestLateralPlanChange() {
// 	ctx := s.GetContext()

// 	// Create test data
// 	customer := s.createTestCustomer()
// 	plan1 := s.createTestPlan("Plan A", decimal.NewFromFloat(15.00))
// 	plan2 := s.createTestPlan("Plan B", decimal.NewFromFloat(15.00))
// 	testSub := s.createTestSubscription(plan1.ID, customer.ID)

// 	// Create change request
// 	req := s.createSubscriptionChangeRequest(plan2.ID, types.ProrationBehaviorCreateProrations)

// 	// Test preview
// 	previewReq := req
// 	previewResponse, err := s.subscriptionChangeService.PreviewSubscriptionChange(ctx, testSub.ID, previewReq)

// 	// Assertions
// 	require.NoError(s.T(), err)
// 	assert.NotNil(s.T(), previewResponse)
// 	assert.Equal(s.T(), types.SubscriptionChangeTypeLateral, previewResponse.ChangeType)
// }

// // ========================================
// // HELPER METHOD TESTS
// // ========================================

// // Test the determine change type functionality
// func (s *SubscriptionChangeServiceTestSuite) TestDetermineChangeType() {
// 	ctx := s.GetContext()

// 	// Create test plans with different prices
// 	basicPlan := s.createTestPlan("Basic", decimal.NewFromFloat(10.00))
// 	proPlan := s.createTestPlan("Pro", decimal.NewFromFloat(30.00))
// 	enterprisePlan := s.createTestPlan("Enterprise", decimal.NewFromFloat(100.00))
// 	samePricePlan := s.createTestPlan("Alternative", decimal.NewFromFloat(10.00))

// 	service := s.subscriptionChangeService

// 	// Test upgrade
// 	changeType, err := service.determineChangeType(ctx, basicPlan, proPlan)
// 	require.NoError(s.T(), err)
// 	assert.Equal(s.T(), types.SubscriptionChangeTypeUpgrade, changeType)

// 	// Test major upgrade
// 	changeType, err = service.determineChangeType(ctx, basicPlan, enterprisePlan)
// 	require.NoError(s.T(), err)
// 	assert.Equal(s.T(), types.SubscriptionChangeTypeUpgrade, changeType)

// 	// Test downgrade
// 	changeType, err = service.determineChangeType(ctx, proPlan, basicPlan)
// 	require.NoError(s.T(), err)
// 	assert.Equal(s.T(), types.SubscriptionChangeTypeDowngrade, changeType)

// 	// Test lateral change
// 	changeType, err = service.determineChangeType(ctx, basicPlan, samePricePlan)
// 	require.NoError(s.T(), err)
// 	assert.Equal(s.T(), types.SubscriptionChangeTypeLateral, changeType)
// }

// // Test subscription validation
// func (s *SubscriptionChangeServiceTestSuite) TestValidateSubscriptionForChange() {
// 	_ = s.GetContext()

// 	// Create test data
// 	customer := s.createTestCustomer()
// 	basicPlan := s.createTestPlan("Basic", decimal.NewFromFloat(10.00))
// 	testSub := s.createTestSubscription(basicPlan.ID, customer.ID)

// 	service := s.subscriptionChangeService

// 	// Test with active subscription (should pass)
// 	testSub.SubscriptionStatus = types.SubscriptionStatusActive
// 	err := service.validateSubscriptionForChange(testSub)
// 	assert.NoError(s.T(), err)

// 	// Test with cancelled subscription (should fail)
// 	testSub.SubscriptionStatus = types.SubscriptionStatusCancelled
// 	err = service.validateSubscriptionForChange(testSub)
// 	assert.Error(s.T(), err)
// }

// // ========================================
// // PERFORMANCE TEST CASES
// // ========================================

// // TC-025: Multiple Subscription Changes
// func (s *SubscriptionChangeServiceTestSuite) TestMultipleSubscriptionChanges() {
// 	ctx := s.GetContext()

// 	// Create test data
// 	customer := s.createTestCustomer()
// 	basicPlan := s.createTestPlan("Basic", decimal.NewFromFloat(10.00))
// 	proPlan := s.createTestPlan("Pro", decimal.NewFromFloat(30.00))
// 	enterprisePlan := s.createTestPlan("Enterprise", decimal.NewFromFloat(100.00))

// 	// Create multiple subscriptions
// 	subscriptions := make([]*subscription.Subscription, 5)
// 	for i := 0; i < 5; i++ {
// 		subscriptions[i] = s.createTestSubscription(basicPlan.ID, customer.ID)
// 	}

// 	// Perform changes on all subscriptions
// 	for i, sub := range subscriptions {
// 		targetPlan := proPlan
// 		if i%2 == 0 {
// 			targetPlan = enterprisePlan
// 		}

// 		req := s.createSubscriptionChangeRequest(targetPlan.ID, types.ProrationBehaviorCreateProrations)

// 		// Execute the change
// 		executeResponse, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, sub.ID, req)

// 		// Assertions
// 		require.NoError(s.T(), err)
// 		assert.NotNil(s.T(), executeResponse)
// 		assert.Equal(s.T(), targetPlan.ID, executeResponse.NewSubscription.PlanID)
// 	}
// }

// TestUpgradeNoneProration verifies that when a customer upgrades plans with
// ProrationBehaviorNone, no proration credit is applied: the opening invoice for the
// new subscription reflects the full new plan price, no wallet is created, and
// ProrationApplied is nil on the execute response.
func (s *SubscriptionChangeServiceTestSuite) TestUpgradeNoneProration() {
	ctx := s.GetContext()

	// Setup
	cust := s.createTestCustomer()
	plan600 := s.createTestPlan("Plan600NP", decimal.NewFromFloat(600))
	plan2000 := s.createTestPlan("Plan2000NP", decimal.NewFromFloat(2000))
	sub := s.createTestSubscription(plan600.ID, cust.ID)

	// Execute upgrade with no proration
	req := s.createSubscriptionChangeRequest(plan2000.ID, types.ProrationBehaviorNone)
	execResp, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, sub.ID, req)
	require.NoError(s.T(), err)
	require.NotNil(s.T(), execResp)

	s.Run("execute/new_sub_active", func() {
		require.NotNil(s.T(), execResp.NewSubscription)
		assert.Equal(s.T(), types.SubscriptionStatusActive, execResp.NewSubscription.Status)
		assert.Equal(s.T(), plan2000.ID, execResp.NewSubscription.PlanID)
	})

	s.Run("execute/opening_invoice_full_price", func() {
		openingInvoice := s.getOpeningInvoiceForSub(execResp.NewSubscription.ID)
		assert.True(s.T(), openingInvoice.AmountDue.Equal(decimal.NewFromFloat(2000)),
			"expected opening invoice AmountDue to be 2000, got %s", openingInvoice.AmountDue.String())
	})

	s.Run("execute/no_wallet_credit", func() {
		wallet := s.getWalletForCustomer(cust.ID)
		if wallet != nil {
			assert.True(s.T(), wallet.Balance.IsZero(),
				"expected wallet balance to be 0 for ProrationBehaviorNone, got %s", wallet.Balance.String())
		}
		// wallet == nil is also acceptable (no wallet created at all)
	})

	s.Run("execute/no_proration_applied", func() {
		assert.Nil(s.T(), execResp.ProrationApplied,
			"expected ProrationApplied to be nil for ProrationBehaviorNone")
	})
}

// TestCancelWithCreateProrations verifies that when a customer cancels mid-period
// with ProrationBehaviorCreateProrations (the normal cancel path, NOT a plan change):
//   - The response TotalCreditAmount is the unused part of the $600/mo period
//   - A wallet is created for the customer
//   - The wallet balance matches the credit
//   - The subscription ends up in the "cancelled" state
func (s *SubscriptionChangeServiceTestSuite) TestCancelWithCreateProrations() {
	ctx := s.GetContext()

	// Setup: customer, $600/month plan, subscription 15 days into its period
	cust := s.createTestCustomer()
	plan600 := s.createTestPlan("Plan600", decimal.NewFromFloat(600))
	sub := s.createTestSubscription(plan600.ID, cust.ID)
	sub = s.backdateSub(sub, 15)

	// Call CancelSubscription with create_prorations — no SkipProrationWalletCredit
	cancelResp, err := s.subscriptionService.CancelSubscription(ctx, sub.ID, &dto.CancelSubscriptionRequest{
		ProrationBehavior: types.ProrationBehaviorCreateProrations,
		CancellationType:  types.CancellationTypeImmediate,
	})
	require.NoError(s.T(), err)
	require.NotNil(s.T(), cancelResp)
	credit := s.unusedCredit(sub, 600)

	s.Run("cancel/response_total_credit_amount", func() {
		s.assertAmountNear(credit, cancelResp.TotalCreditAmount, 1.0, "response TotalCreditAmount")
	})

	w := s.getWalletForCustomer(cust.ID)

	s.Run("cancel/wallet_exists_for_customer", func() {
		assert.NotNil(s.T(), w, "expected a wallet to be created for customer")
	})

	s.Run("cancel/wallet_balance_matches_credit", func() {
		require.NotNil(s.T(), w, "wallet must exist to check balance")
		s.assertAmountNear(credit, w.Balance, 1.0, "wallet balance")
	})

	s.Run("cancel/subscription_is_cancelled", func() {
		refreshed, _, err := s.GetStores().SubscriptionRepo.GetWithLineItems(ctx, sub.ID)
		require.NoError(s.T(), err)
		assert.Equal(s.T(), types.SubscriptionStatusCancelled, refreshed.SubscriptionStatus)
	})
}

// TestUpgradeWithCreateProrations verifies that when a customer upgrades plans
// immediately with ProrationBehaviorCreateProrations:
//   - The preview shows the correct credit amount (~$300 for 15/30 days of $600/mo)
//   - The preview next invoice total is $2000 reduced by that credit
//   - The old subscription is cancelled and no wallet credit is created
//   - The new subscription's opening invoice has BillingReason=SUBSCRIPTION_UPDATE
func (s *SubscriptionChangeServiceTestSuite) TestUpgradeWithCreateProrations() {
	ctx := s.GetContext()

	// Setup: customer, $600/month plan, $2000/month plan
	cust := s.createTestCustomer()
	sourcePlan := s.createTestPlan("Source600", decimal.NewFromFloat(600))
	targetPlan := s.createTestPlan("Target2000", decimal.NewFromFloat(2000))

	// Create subscription on the $600 plan
	sub := s.createTestSubscription(sourcePlan.ID, cust.ID)

	// Backdate: 15 days into a monthly period
	sub = s.backdateSub(sub, 15)

	// Build request with create_prorations
	req := s.createSubscriptionChangeRequest(targetPlan.ID, types.ProrationBehaviorCreateProrations)

	// --- Preview ---
	previewResp, err := s.subscriptionChangeService.PreviewSubscriptionChange(ctx, sub.ID, req)
	require.NoError(s.T(), err)
	require.NotNil(s.T(), previewResp)

	s.Run("preview/shows_proration_details", func() {
		assert.NotNil(s.T(), previewResp.ProrationDetails)
	})

	credit := s.unusedCredit(sub, 600)

	s.Run("preview/credit_amount_for_unused_time", func() {
		require.NotNil(s.T(), previewResp.ProrationDetails)
		s.assertAmountNear(credit, previewResp.ProrationDetails.CreditAmount, 1.0, "credit amount")
	})

	s.Run("preview/next_invoice_total_net_of_credit", func() {
		require.NotNil(s.T(), previewResp.NextInvoicePreview)
		s.assertAmountNear(decimal.NewFromFloat(2000).Sub(credit), previewResp.NextInvoicePreview.Total, 1.0, "next invoice total")
	})

	s.Run("preview/period_end_quotes_full_price", func() {
		periodEndReq := req
		periodEndReq.ChangeAt = lo.ToPtr(types.ScheduleTypePeriodEnd)
		periodEndPreview, err := s.subscriptionChangeService.PreviewSubscriptionChange(ctx, sub.ID, periodEndReq)
		s.Require().NoError(err)
		s.Equal("2000", periodEndPreview.NextInvoicePreview.Total.String())
	})

	// --- Execute ---
	execResp, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, sub.ID, req)
	require.NoError(s.T(), err)
	require.NotNil(s.T(), execResp)

	s.Run("execute/old_sub_cancelled", func() {
		assert.Equal(s.T(), types.SubscriptionStatusCancelled, execResp.OldSubscription.Status)
	})

	s.Run("execute/new_sub_active_on_target_plan", func() {
		assert.Equal(s.T(), types.SubscriptionStatusActive, execResp.NewSubscription.Status)
		assert.Equal(s.T(), targetPlan.ID, execResp.NewSubscription.PlanID)
	})

	s.Run("execute/opening_invoice_billing_reason", func() {
		openingInvoice := s.getOpeningInvoiceForSub(execResp.NewSubscription.ID)
		assert.Equal(s.T(), string(types.InvoiceBillingReasonSubscriptionUpdate), string(openingInvoice.BillingReason))
	})

	s.Run("execute/opening_invoice_amount_net_of_credit", func() {
		openingInvoice := s.getOpeningInvoiceForSub(execResp.NewSubscription.ID)
		s.assertAmountNear(decimal.NewFromFloat(2000).Sub(credit), openingInvoice.AmountDue, 1.0, "opening invoice total")
	})

	s.Run("execute/no_wallet_credit", func() {
		wallet := s.getWalletForCustomer(cust.ID)
		if wallet != nil {
			assert.True(s.T(), wallet.Balance.IsZero(), "wallet balance should be zero, got %s", wallet.Balance)
		}
		// nil wallet also satisfies the requirement
	})
}

// TestApplyOpeningInvoiceAdjustmentToLineItems verifies the billing helper that
// distributes opening-invoice credit across fixed line items in order.
func (s *SubscriptionChangeServiceTestSuite) TestApplyOpeningInvoiceAdjustmentToLineItems() {
	mkItem := func(amount float64) dto.CreateInvoiceLineItemRequest {
		return dto.CreateInvoiceLineItemRequest{Amount: decimal.NewFromFloat(amount)}
	}

	cases := []struct {
		name        string
		credit      decimal.Decimal
		items       []dto.CreateInvoiceLineItemRequest
		wantAmts    []float64 // expected Amount per output item
		wantApplied float64   // expected total actually applied
	}{
		{
			name:        "credit_smaller_than_single_item",
			credit:      decimal.NewFromFloat(300),
			items:       []dto.CreateInvoiceLineItemRequest{mkItem(2000)},
			wantAmts:    []float64{1700},
			wantApplied: 300,
		},
		{
			name:        "credit_spans_two_items_exhausts_first",
			credit:      decimal.NewFromFloat(300),
			items:       []dto.CreateInvoiceLineItemRequest{mkItem(200), mkItem(200)},
			wantAmts:    []float64{0, 100},
			wantApplied: 300,
		},
		{
			name:        "credit_equals_total",
			credit:      decimal.NewFromFloat(400),
			items:       []dto.CreateInvoiceLineItemRequest{mkItem(200), mkItem(200)},
			wantAmts:    []float64{0, 0},
			wantApplied: 400,
		},
		{
			name:        "credit_exceeds_total_capped_at_zero",
			credit:      decimal.NewFromFloat(500),
			items:       []dto.CreateInvoiceLineItemRequest{mkItem(200), mkItem(200)},
			wantAmts:    []float64{0, 0},
			wantApplied: 400, // applied MUST equal sum(items), NOT the requested 500
		},
		{
			name:        "zero_credit_leaves_items_unchanged",
			credit:      decimal.Zero,
			items:       []dto.CreateInvoiceLineItemRequest{mkItem(200)},
			wantAmts:    []float64{200},
			wantApplied: 0,
		},
		{
			name:        "empty_items_returns_empty",
			credit:      decimal.NewFromFloat(300),
			items:       []dto.CreateInvoiceLineItemRequest{},
			wantAmts:    []float64{},
			wantApplied: 0,
		},
		{
			name:        "negative_credit_treated_as_zero",
			credit:      decimal.NewFromInt(-100),
			items:       []dto.CreateInvoiceLineItemRequest{mkItem(200)},
			wantAmts:    []float64{200}, // unchanged
			wantApplied: 0,
		},
	}

	for _, tc := range cases {
		tc := tc
		s.Run(tc.name, func() {
			result, applied := applyOpeningInvoiceAdjustmentToLineItems(tc.items, tc.credit)
			require.Len(s.T(), result, len(tc.wantAmts),
				"result length mismatch for case %q", tc.name)
			for i, wantF := range tc.wantAmts {
				want := decimal.NewFromFloat(wantF)
				assert.True(s.T(), result[i].Amount.Equal(want),
					"item[%d] amount: want %s got %s", i, want, result[i].Amount)
				assert.False(s.T(), result[i].Amount.IsNegative(),
					"item[%d] must not be negative", i)
			}

			wantApplied := decimal.NewFromFloat(tc.wantApplied)
			assert.True(s.T(), applied.Equal(wantApplied),
				"applied: want %s got %s", wantApplied, applied)

			// Invariant: applied MUST equal sum(items_before) - sum(items_after).
			// This is what keeps the caller's fixedCost in lock-step with the
			// line items after adjustment. Guards against re-introducing the
			// divergence bug (fixedCost.Sub(requested_adj) with adj > sum).
			var sumBefore, sumAfter decimal.Decimal
			for _, it := range tc.items {
				sumBefore = sumBefore.Add(it.Amount)
			}
			for _, it := range result {
				sumAfter = sumAfter.Add(it.Amount)
			}
			assert.True(s.T(), applied.Equal(sumBefore.Sub(sumAfter)),
				"applied (%s) must equal sum_before (%s) - sum_after (%s)",
				applied, sumBefore, sumAfter)
		})
	}
}

// TestIsFirstSubscriptionOpenInvoiceReason verifies that the billing-reason helper
// correctly identifies which reasons trigger subscription activation on full payment.
// SUBSCRIPTION_UPDATE was added in PR #1733 (plan-change opening invoice).
func (s *SubscriptionChangeServiceTestSuite) TestIsFirstSubscriptionOpenInvoiceReason() {
	cases := []struct {
		reason   types.InvoiceBillingReason
		wantTrue bool
	}{
		{types.InvoiceBillingReasonSubscriptionCreate, true},
		{types.InvoiceBillingReasonSubscriptionTrialEnd, true},
		{types.InvoiceBillingReasonSubscriptionUpdate, true}, // added in PR #1733
		{types.InvoiceBillingReasonSubscriptionCycle, false},
		{types.InvoiceBillingReasonProration, false},
		{types.InvoiceBillingReasonManual, false},
	}
	for _, tc := range cases {
		tc := tc
		s.Run(string(tc.reason), func() {
			got := tc.reason.IsFirstSubscriptionOpenInvoiceReason()
			assert.Equal(s.T(), tc.wantTrue, got,
				"IsFirstSubscriptionOpenInvoiceReason() for reason %q", tc.reason)
		})
	}
}

func (s *SubscriptionChangeServiceTestSuite) TestExecuteSubscriptionChangeTrialingNoProration() {
	ctx := s.GetContext()

	// Arrange: create a trialing subscription
	customer := s.createTestCustomer()
	basicPlan := s.createTestPlan("Basic", decimal.NewFromFloat(10.00))
	premiumPlan := s.createTestPlan("Premium", decimal.NewFromFloat(20.00))
	testSub := s.createTestSubscription(basicPlan.ID, customer.ID)

	// Force subscription into trialing state (no payment collected yet)
	testSub.SubscriptionStatus = types.SubscriptionStatusTrialing
	trialEnd := time.Now().UTC().AddDate(0, 0, 7)
	testSub.TrialEnd = &trialEnd
	require.NoError(s.T(), s.GetStores().SubscriptionRepo.Update(ctx, testSub))

	// Act: upgrade during trial with proration requested
	req := s.createSubscriptionChangeRequest(premiumPlan.ID, types.ProrationBehaviorCreateProrations)
	response, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, testSub.ID, req)

	// Assert: no proration applied — ghost adjustment must not appear
	require.NoError(s.T(), err)
	assert.Nil(s.T(), response.ProrationApplied,
		"trialing subscription plan change must not produce a proration adjustment")

	// New subscription's opening invoice must have zero adjustment amount
	openingInv := s.getOpeningInvoiceForSub(response.NewSubscription.ID)
	assert.True(s.T(), openingInv.AmountDue.IsPositive(),
		"new subscription invoice should charge the full plan amount")
}

func (s *SubscriptionChangeServiceTestSuite) TestPaddleEntityMappingInheritedOnPlanChange() {
	ctx := s.GetContext()

	cust := s.createTestCustomer()
	basicPlan := s.createTestPlan("Basic", decimal.NewFromFloat(10.00))
	premiumPlan := s.createTestPlan("Premium", decimal.NewFromFloat(20.00))
	testSub := s.createTestSubscription(basicPlan.ID, cust.ID)

	// Seed a Paddle entity mapping on the old subscription
	paddleEntityID := "paddle_sub_test_" + testSub.ID
	existingMapping := &entityintegrationmapping.EntityIntegrationMapping{
		ID:               "eim_test_" + testSub.ID,
		EntityID:         testSub.ID,
		EntityType:       types.IntegrationEntityTypeSubscription,
		ProviderType:     "paddle",
		ProviderEntityID: paddleEntityID,
		Metadata:         map[string]interface{}{"paddle_subscription_id": paddleEntityID},
		EnvironmentID:    types.GetEnvironmentID(ctx),
		BaseModel:        types.GetDefaultBaseModel(ctx),
	}
	require.NoError(s.T(), s.GetStores().EntityIntegrationMappingRepo.Create(ctx, existingMapping))

	// Execute upgrade
	req := s.createSubscriptionChangeRequest(premiumPlan.ID, types.ProrationBehaviorNone)
	response, err := s.subscriptionChangeService.ExecuteSubscriptionChange(ctx, testSub.ID, req)
	require.NoError(s.T(), err)

	newSubID := response.NewSubscription.ID

	// Verify: new subscription has a Paddle mapping pointing to the same Paddle entity
	filter := types.NewNoLimitEntityIntegrationMappingFilter()
	filter.EntityID = newSubID
	filter.EntityType = types.IntegrationEntityTypeSubscription
	filter.ProviderTypes = []string{"paddle"}
	mappings, err := s.GetStores().EntityIntegrationMappingRepo.List(ctx, filter)
	require.NoError(s.T(), err)
	require.Len(s.T(), mappings, 1, "new subscription must have exactly one Paddle mapping")
	assert.Equal(s.T(), paddleEntityID, mappings[0].ProviderEntityID,
		"new mapping must point to the same Paddle subscription ID")
	assert.NotEqual(s.T(), existingMapping.ID, mappings[0].ID,
		"new mapping must have a different record ID")
}

// TestSubscriptionChangeServiceTestSuite runs the subscription change suite.
func TestSubscriptionChangeServiceTestSuite(t *testing.T) {
	suite.Run(t, new(SubscriptionChangeServiceTestSuite))
}
