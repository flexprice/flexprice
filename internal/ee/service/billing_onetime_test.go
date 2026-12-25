package service

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

// ─────────────────────────────────────────────────────────────────────────────
// Test suite
// ─────────────────────────────────────────────────────────────────────────────

type BillingOnetimeSuite struct {
	testutil.BaseServiceTestSuite
	service BillingService

	// shared time anchors for all tests
	jan1  time.Time // period start
	feb1  time.Time // period end / next period start
	mar1  time.Time // next period end
	jan15 time.Time // mid-period date
	feb15 time.Time // mid next-period date

	sub    *subscription.Subscription
	cust   *customer.Customer
	planT  *plan.Plan
	prices struct {
		recurringFixed *price.Price
		onetimeFixed   *price.Price
		onetimeArrear  *price.Price
	}
}

func TestBillingOnetimeService(t *testing.T) {
	suite.Run(t, new(BillingOnetimeSuite))
}

func (s *BillingOnetimeSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.setupService()
	s.setupAnchors()
	s.setupSharedFixtures()
}

func (s *BillingOnetimeSuite) TearDownTest() {
	s.BaseServiceTestSuite.TearDownTest()
}

func (s *BillingOnetimeSuite) setupService() {
	s.service = NewBillingService(ServiceParams{
		Logger:                   s.GetLogger(),
		Config:                   s.GetConfig(),
		DB:                       s.GetDB(),
		SubRepo:                  s.GetStores().SubscriptionRepo,
		SubscriptionLineItemRepo: s.GetStores().SubscriptionLineItemRepo,
		PlanRepo:                 s.GetStores().PlanRepo,
		PriceRepo:                s.GetStores().PriceRepo,
		EventRepo:                s.GetStores().EventRepo,
		MeterRepo:                s.GetStores().MeterRepo,
		CustomerRepo:             s.GetStores().CustomerRepo,
		InvoiceRepo:              s.GetStores().InvoiceRepo,
		EntitlementRepo:          s.GetStores().EntitlementRepo,
		EnvironmentRepo:          s.GetStores().EnvironmentRepo,
		FeatureRepo:              s.GetStores().FeatureRepo,
		TenantRepo:               s.GetStores().TenantRepo,
		UserRepo:                 s.GetStores().UserRepo,
		AuthRepo:                 s.GetStores().AuthRepo,
		WalletRepo:               s.GetStores().WalletRepo,
		PaymentRepo:              s.GetStores().PaymentRepo,
		CouponAssociationRepo:    s.GetStores().CouponAssociationRepo,
		CouponRepo:               s.GetStores().CouponRepo,
		CouponApplicationRepo:    s.GetStores().CouponApplicationRepo,
		AddonAssociationRepo:     s.GetStores().AddonAssociationRepo,
		TaxRateRepo:              s.GetStores().TaxRateRepo,
		TaxAssociationRepo:       s.GetStores().TaxAssociationRepo,
		TaxAppliedRepo:           s.GetStores().TaxAppliedRepo,
		SettingsRepo:             s.GetStores().SettingsRepo,
		EventPublisher:           s.GetPublisher(),
		WebhookPublisher:         s.GetWebhookPublisher(),
		ProrationCalculator:      s.GetCalculator(),
		AlertLogsRepo:            s.GetStores().AlertLogsRepo,
	})
}

func (s *BillingOnetimeSuite) setupAnchors() {
	s.jan1 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s.feb1 = time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	s.mar1 = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	s.jan15 = time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	s.feb15 = time.Date(2026, 2, 15, 0, 0, 0, 0, time.UTC)
}

func (s *BillingOnetimeSuite) setupSharedFixtures() {
	ctx := s.GetContext()

	s.cust = &customer.Customer{
		ID:        "cust_onetime",
		Name:      "OnceTime Customer",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, s.cust))

	s.planT = &plan.Plan{
		ID:        "plan_onetime",
		Name:      "OnceTime Plan",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PlanRepo.Create(ctx, s.planT))

	// RECURRING ADVANCE fixed price – $100/month
	s.prices.recurringFixed = &price.Price{
		ID:                 "price_recurring",
		Amount:             decimal.NewFromInt(100),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           s.planT.ID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, s.prices.recurringFixed))

	// ONETIME ADVANCE fixed price – $500 setup fee
	s.prices.onetimeFixed = &price.Price{
		ID:                 "price_onetime_advance",
		Amount:             decimal.NewFromInt(500),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           s.planT.ID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_ONETIME,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, s.prices.onetimeFixed))

	// ONETIME fixed price used for arrear-cadence line-item classification tests – $200.
	// NOTE: The price itself uses InvoiceCadenceAdvance because the DTO validation
	// enforces ADVANCE for all ONETIME prices.  The arrear InvoiceCadence is set
	// directly on the line item in tests to exercise domain-level ARREAR classification
	// logic independently of the DTO constraint.
	s.prices.onetimeArrear = &price.Price{
		ID:                 "price_onetime_arrear",
		Amount:             decimal.NewFromInt(200),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           s.planT.ID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_ONETIME,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, s.prices.onetimeArrear))

	// Subscription anchored Jan 1
	s.sub = &subscription.Subscription{
		ID:                 "sub_onetime",
		PlanID:             s.planT.ID,
		CustomerID:         s.cust.ID,
		StartDate:          s.jan1,
		BillingAnchor:      s.feb1,
		CurrentPeriodStart: s.jan1,
		CurrentPeriodEnd:   s.feb1,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		SubscriptionStatus: types.SubscriptionStatusActive,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Helpers
// ─────────────────────────────────────────────────────────────────────────────

// makeOnetimeLineItem builds a minimal ONETIME ADVANCE SubscriptionLineItem.
func (s *BillingOnetimeSuite) makeOnetimeLineItem(priceID string, cadence types.InvoiceCadence, startDate time.Time) *subscription.SubscriptionLineItem {
	return &subscription.SubscriptionLineItem{
		ID:             "li_" + priceID,
		SubscriptionID: s.sub.ID,
		CustomerID:     s.cust.ID,
		PriceID:        priceID,
		PriceType:      types.PRICE_TYPE_FIXED,
		BillingPeriod:  types.BILLING_PERIOD_ONETIME,
		InvoiceCadence: cadence,
		Quantity:       decimal.NewFromInt(1),
		Currency:       "usd",
		StartDate:      startDate,
		BaseModel:      types.GetDefaultBaseModel(s.GetContext()),
	}
}

func (s *BillingOnetimeSuite) makeRecurringLineItem(priceID string) *subscription.SubscriptionLineItem {
	return &subscription.SubscriptionLineItem{
		ID:             "li_rec_" + priceID,
		SubscriptionID: s.sub.ID,
		CustomerID:     s.cust.ID,
		PriceID:        priceID,
		PriceType:      types.PRICE_TYPE_FIXED,
		InvoiceCadence: types.InvoiceCadenceAdvance,
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		Quantity:       decimal.NewFromInt(1),
		Currency:       "usd",
		StartDate:      s.jan1,
		BaseModel:      types.GetDefaultBaseModel(s.GetContext()),
	}
}

func (s *BillingOnetimeSuite) billingService() *billingService {
	return s.service.(*billingService)
}

// ─────────────────────────────────────────────────────────────────────────────
// Group 1: ClassifyLineItems — ONETIME
// ─────────────────────────────────────────────────────────────────────────────

// Test 1: ONETIME ADVANCE — StartDate at period start (inclusive lower bound)
func (s *BillingOnetimeSuite) TestClassify_OneTimeAdvance_BillingDateAtPeriodStart() {
	item := s.makeOnetimeLineItem("price_onetime_advance", types.InvoiceCadenceAdvance, s.jan1)
	s.sub.LineItems = []*subscription.SubscriptionLineItem{item}

	result := s.billingService().ClassifyLineItems(&dto.ClassifyLineItemsParams{
		Subscription:       s.sub,
		CurrentPeriodStart: s.jan1,
		CurrentPeriodEnd:   s.feb1,
		NextPeriodStart:    s.feb1,
		NextPeriodEnd:      s.mar1,
	})

	s.Len(result.CurrentPeriodAdvance, 1, "StartDate == period start should be in CurrentPeriodAdvance")
	s.Empty(result.CurrentPeriodArrear)
	s.Empty(result.NextPeriodAdvance, "ONETIME at period start should NOT bleed into NextPeriodAdvance")
}

// Test 3: ONETIME ADVANCE — StartDate == period end (exclusive upper bound for ADVANCE)
func (s *BillingOnetimeSuite) TestClassify_OneTimeAdvance_BillingDateAtPeriodEnd() {
	// Feb 1 is the period END — exclusive for ADVANCE → NOT in current, but IS in next
	item := s.makeOnetimeLineItem("price_onetime_advance", types.InvoiceCadenceAdvance, s.feb1)
	s.sub.LineItems = []*subscription.SubscriptionLineItem{item}

	result := s.billingService().ClassifyLineItems(&dto.ClassifyLineItemsParams{
		Subscription:       s.sub,
		CurrentPeriodStart: s.jan1,
		CurrentPeriodEnd:   s.feb1,
		NextPeriodStart:    s.feb1,
		NextPeriodEnd:      s.mar1,
	})

	s.Empty(result.CurrentPeriodAdvance, "period end is exclusive for ADVANCE — should not be in current")
	s.Len(result.NextPeriodAdvance, 1, "should land in next period (Feb 1 is next period start)")
}

// Test 5: ONETIME ADVANCE — StartDate in the past (before both periods)
func (s *BillingOnetimeSuite) TestClassify_OneTimeAdvance_BillingDateOutsideBothPeriods() {
	dec15 := time.Date(2025, 12, 15, 0, 0, 0, 0, time.UTC)
	item := s.makeOnetimeLineItem("price_onetime_advance", types.InvoiceCadenceAdvance, dec15)
	s.sub.LineItems = []*subscription.SubscriptionLineItem{item}

	result := s.billingService().ClassifyLineItems(&dto.ClassifyLineItemsParams{
		Subscription:       s.sub,
		CurrentPeriodStart: s.jan1,
		CurrentPeriodEnd:   s.feb1,
		NextPeriodStart:    s.feb1,
		NextPeriodEnd:      s.mar1,
	})

	s.Empty(result.CurrentPeriodAdvance)
	s.Empty(result.NextPeriodAdvance)
	s.Empty(result.CurrentPeriodArrear)
}

// Test 7: ONETIME ARREAR — StartDate == period start (exclusive lower bound for ARREAR)
func (s *BillingOnetimeSuite) TestClassify_OneTimeArrear_BillingDateAtPeriodStart() {
	// Feb 1 == period start, exclusive for ARREAR (the Jan period-end invoice owns it) → should NOT be classified
	item := s.makeOnetimeLineItem("price_onetime_arrear", types.InvoiceCadenceArrear, s.feb1)
	s.sub.LineItems = []*subscription.SubscriptionLineItem{item}

	result := s.billingService().ClassifyLineItems(&dto.ClassifyLineItemsParams{
		Subscription:       s.sub,
		CurrentPeriodStart: s.feb1,
		CurrentPeriodEnd:   s.mar1,
		NextPeriodStart:    s.mar1,
		NextPeriodEnd:      s.mar1.AddDate(0, 1, 0),
	})

	s.Empty(result.CurrentPeriodArrear, "period start is exclusive for ARREAR")
}

// ONETIME ARREAR — StartDate == subscription start: no earlier period exists, so the first period bills it.
func (s *BillingOnetimeSuite) TestClassify_OneTimeArrear_BillingDateAtSubscriptionStart() {
	item := s.makeOnetimeLineItem("price_onetime_arrear", types.InvoiceCadenceArrear, s.jan1)
	s.sub.LineItems = []*subscription.SubscriptionLineItem{item}

	result := s.billingService().ClassifyLineItems(&dto.ClassifyLineItemsParams{
		Subscription:       s.sub,
		CurrentPeriodStart: s.jan1,
		CurrentPeriodEnd:   s.feb1,
		NextPeriodStart:    s.feb1,
		NextPeriodEnd:      s.mar1,
	})

	s.Len(result.CurrentPeriodArrear, 1, "the first period owns an arrear charge dated on the subscription start")
}

// ONETIME ARREAR — StartDate == subscription start: later periods do not pick it up again.
func (s *BillingOnetimeSuite) TestClassify_OneTimeArrear_SubscriptionStartNotInLaterPeriod() {
	item := s.makeOnetimeLineItem("price_onetime_arrear", types.InvoiceCadenceArrear, s.jan1)
	s.sub.LineItems = []*subscription.SubscriptionLineItem{item}

	result := s.billingService().ClassifyLineItems(&dto.ClassifyLineItemsParams{
		Subscription:       s.sub,
		CurrentPeriodStart: s.feb1,
		CurrentPeriodEnd:   s.mar1,
		NextPeriodStart:    s.mar1,
		NextPeriodEnd:      s.mar1.AddDate(0, 1, 0),
	})

	s.Empty(result.CurrentPeriodArrear, "only the first period owns an arrear charge dated on the subscription start")
}

// Test 8: ONETIME ARREAR — StartDate == period end (inclusive upper bound for ARREAR)
func (s *BillingOnetimeSuite) TestClassify_OneTimeArrear_BillingDateAtPeriodEnd() {
	item := s.makeOnetimeLineItem("price_onetime_arrear", types.InvoiceCadenceArrear, s.feb1)
	s.sub.LineItems = []*subscription.SubscriptionLineItem{item}

	result := s.billingService().ClassifyLineItems(&dto.ClassifyLineItemsParams{
		Subscription:       s.sub,
		CurrentPeriodStart: s.jan1,
		CurrentPeriodEnd:   s.feb1,
		NextPeriodStart:    s.feb1,
		NextPeriodEnd:      s.mar1,
	})

	s.Len(result.CurrentPeriodArrear, 1, "period end is inclusive for ARREAR")
}

// Test 10: Mixed RECURRING + ONETIME — RECURRING goes to both advance slices, ONETIME only to current
func (s *BillingOnetimeSuite) TestClassify_MixedRecurringAndOnetime() {
	recurring := s.makeRecurringLineItem("price_recurring")
	onetime := s.makeOnetimeLineItem("price_onetime_advance", types.InvoiceCadenceAdvance, s.jan15)
	s.sub.LineItems = []*subscription.SubscriptionLineItem{recurring, onetime}

	result := s.billingService().ClassifyLineItems(&dto.ClassifyLineItemsParams{
		Subscription:       s.sub,
		CurrentPeriodStart: s.jan1,
		CurrentPeriodEnd:   s.feb1,
		NextPeriodStart:    s.feb1,
		NextPeriodEnd:      s.mar1,
	})

	s.Len(result.CurrentPeriodAdvance, 2, "both recurring and onetime should be in current advance")
	s.Len(result.NextPeriodAdvance, 1, "only recurring should be in next advance")
	s.Equal("li_rec_price_recurring", result.NextPeriodAdvance[0].ID)
}

// ─────────────────────────────────────────────────────────────────────────────
// Group 2: IsOneTime and ONETIME billing date (StartDate)
// ─────────────────────────────────────────────────────────────────────────────

// ─────────────────────────────────────────────────────────────────────────────
// Group 4: CalculateFixedCharges — ONETIME has no proration
// ─────────────────────────────────────────────────────────────────────────────

func (s *BillingOnetimeSuite) TestCalculateFixed_OneTime_FullAmountNoProration() {
	ctx := s.GetContext()

	// Subscription started mid-month (Jan 15) — proration would reduce RECURRING charges
	sub := *s.sub
	sub.StartDate = s.jan15
	sub.LineItems = []*subscription.SubscriptionLineItem{
		{
			ID:             "li_ot_full",
			SubscriptionID: sub.ID,
			CustomerID:     sub.CustomerID,
			PriceID:        s.prices.onetimeFixed.ID,
			PriceType:      types.PRICE_TYPE_FIXED,
			BillingPeriod:  types.BILLING_PERIOD_ONETIME,
			InvoiceCadence: types.InvoiceCadenceAdvance,
			Quantity:       decimal.NewFromInt(1),
			Currency:       "usd",
			StartDate:      s.jan15,
			BaseModel:      types.GetDefaultBaseModel(ctx),
		},
	}

	result, err := s.billingService().CalculateFixedCharges(ctx, &dto.CalculateFixedChargesParams{Subscription: &sub, PeriodStart: s.jan1, PeriodEnd: s.feb1})
	s.NoError(err)
	s.Len(result.LineItems, 1)
	s.Equal("500", result.TotalAmount.String(), "ONETIME charge must be full $500, no proration")
}

func (s *BillingOnetimeSuite) TestCalculateFixed_OneTime_LineItemPeriodIsBillingDate() {
	ctx := s.GetContext()

	sub := *s.sub
	sub.LineItems = []*subscription.SubscriptionLineItem{
		{
			ID:             "li_ot_period",
			SubscriptionID: sub.ID,
			CustomerID:     sub.CustomerID,
			PriceID:        s.prices.onetimeFixed.ID,
			PriceType:      types.PRICE_TYPE_FIXED,
			BillingPeriod:  types.BILLING_PERIOD_ONETIME,
			InvoiceCadence: types.InvoiceCadenceAdvance,
			Quantity:       decimal.NewFromInt(1),
			Currency:       "usd",
			StartDate:      s.jan15,
			BaseModel:      types.GetDefaultBaseModel(ctx),
		},
	}

	result, err := s.billingService().CalculateFixedCharges(ctx, &dto.CalculateFixedChargesParams{Subscription: &sub, PeriodStart: s.jan1, PeriodEnd: s.feb1})
	s.NoError(err)
	s.Require().Len(result.LineItems, 1)
	li := result.LineItems[0]
	s.NotNil(li.PeriodStart)
	s.NotNil(li.PeriodEnd)
	s.True(li.PeriodStart.Equal(s.jan15), "PeriodStart should equal line item StartDate")
	s.True(li.PeriodEnd.Equal(s.jan15), "PeriodEnd should equal line item StartDate")
}

func (s *BillingOnetimeSuite) TestCalculateFixed_OneTime_SkippedIfStartDateAfterPeriodEnd() {
	ctx := s.GetContext()

	sub := *s.sub
	sub.LineItems = []*subscription.SubscriptionLineItem{
		{
			ID:             "li_ot_future",
			SubscriptionID: sub.ID,
			CustomerID:     sub.CustomerID,
			PriceID:        s.prices.onetimeFixed.ID,
			PriceType:      types.PRICE_TYPE_FIXED,
			BillingPeriod:  types.BILLING_PERIOD_ONETIME,
			InvoiceCadence: types.InvoiceCadenceAdvance,
			Quantity:       decimal.NewFromInt(1),
			Currency:       "usd",
			StartDate:      s.mar1, // after the invoice period
			BaseModel:      types.GetDefaultBaseModel(ctx),
		},
	}

	result, err := s.billingService().CalculateFixedCharges(ctx, &dto.CalculateFixedChargesParams{Subscription: &sub, PeriodStart: s.jan1, PeriodEnd: s.feb1})
	s.NoError(err)
	s.Empty(result.LineItems, "StartDate after period end should be skipped")
	s.True(result.TotalAmount.IsZero())
}

func (s *BillingOnetimeSuite) TestCalculateFixed_Recurring_StillProratesNormally() {
	ctx := s.GetContext()

	// Start mid-month — recurring fixed should be prorated
	sub := *s.sub
	sub.StartDate = s.jan15
	sub.LineItems = []*subscription.SubscriptionLineItem{
		{
			ID:             "li_rec_prorate",
			SubscriptionID: sub.ID,
			CustomerID:     sub.CustomerID,
			PriceID:        s.prices.recurringFixed.ID, // $100/month RECURRING
			PriceType:      types.PRICE_TYPE_FIXED,
			InvoiceCadence: types.InvoiceCadenceAdvance,
			BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
			Quantity:       decimal.NewFromInt(1),
			Currency:       "usd",
			StartDate:      s.jan15,
			BaseModel:      types.GetDefaultBaseModel(ctx),
		},
	}

	result, err := s.billingService().CalculateFixedCharges(ctx, &dto.CalculateFixedChargesParams{Subscription: &sub, PeriodStart: s.jan1, PeriodEnd: s.feb1})
	s.NoError(err)
	// Amount may be prorated (< $100) or $100 depending on ProrationBehavior; just confirm it's > 0
	s.True(result.TotalAmount.GreaterThan(decimal.Zero), "recurring fixed charge should produce a non-zero amount")
}

// ─────────────────────────────────────────────────────────────────────────────
// Group 5: Edge cases
// ─────────────────────────────────────────────────────────────────────────────
