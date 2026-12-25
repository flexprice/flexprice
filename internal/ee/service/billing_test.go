package service

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/entitlement"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/feature"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

type BillingServiceSuite struct {
	testutil.BaseServiceTestSuite
	service     BillingService
	invoiceRepo *testutil.InMemoryInvoiceStore
	eventRepo   *testutil.InMemoryEventStore
	testData    struct {
		customer *customer.Customer
		plan     *plan.Plan
		meters   struct {
			apiCalls       *meter.Meter
			storage        *meter.Meter
			storageArchive *meter.Meter
		}
		prices struct {
			fixed          *price.Price
			fixedDaily     *price.Price
			apiCalls       *price.Price
			storageArchive *price.Price
		}
		subscription *subscription.Subscription
		now          time.Time
		events       struct {
			apiCalls *events.Event
			archived *events.Event
		}
	}
}

func TestBillingService(t *testing.T) {
	suite.Run(t, new(BillingServiceSuite))
}

func (s *BillingServiceSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.setupService()
	s.setupTestData()
}

func (s *BillingServiceSuite) TearDownTest() {
	s.BaseServiceTestSuite.TearDownTest()
	s.eventRepo.Clear()
	s.invoiceRepo.Clear()
}

func (s *BillingServiceSuite) setupService() {
	s.eventRepo = s.GetStores().EventRepo.(*testutil.InMemoryEventStore)
	s.invoiceRepo = s.GetStores().InvoiceRepo.(*testutil.InMemoryInvoiceStore)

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
		MeterUsageRepo:           s.GetStores().MeterUsageRepo,
		CommitmentRepo:           s.GetStores().CommitmentRepo,
		BillingTermRepo:          s.GetStores().BillingTermRepo,
		BillingInstalmentRepo:    s.GetStores().BillingInstalmentRepo,
	})
}

func (s *BillingServiceSuite) setupTestData() {
	// Clear any existing data
	s.BaseServiceTestSuite.ClearStores()

	// Create test customer
	s.testData.customer = &customer.Customer{
		ID:         "cust_123",
		ExternalID: "ext_cust_123",
		Name:       "Test Customer",
		Email:      "test@example.com",
		BaseModel:  types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(s.GetContext(), s.testData.customer))

	// Create test plan
	s.testData.plan = &plan.Plan{
		ID:          "plan_123",
		Name:        "Test Plan",
		Description: "Test Plan Description",
		BaseModel:   types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().PlanRepo.Create(s.GetContext(), s.testData.plan))

	// Create test meters
	s.testData.meters.apiCalls = &meter.Meter{
		ID:        "meter_api_calls",
		Name:      "API Calls",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type: types.AggregationCount,
		},
		BaseModel: types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(s.GetContext(), s.testData.meters.apiCalls))

	s.testData.meters.storage = &meter.Meter{
		ID:        "meter_storage",
		Name:      "Storage",
		EventName: "storage_usage",
		Aggregation: meter.Aggregation{
			Type:  types.AggregationSum,
			Field: "bytes_used",
		},
		Filters: []meter.Filter{
			{
				Key:    "region",
				Values: []string{"us-east-1"},
			},
			{
				Key:    "tier",
				Values: []string{"standard"},
			},
		},
		BaseModel: types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(s.GetContext(), s.testData.meters.storage))

	s.testData.meters.storageArchive = &meter.Meter{
		ID:        "meter_storage_archive",
		Name:      "Storage Archive",
		EventName: "storage_usage",
		Aggregation: meter.Aggregation{
			Type:  types.AggregationSum,
			Field: "bytes_used",
		},
		Filters: []meter.Filter{
			{
				Key:    "region",
				Values: []string{"us-east-1"},
			},
			{
				Key:    "tier",
				Values: []string{"archive"},
			},
		},
		BaseModel: types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(s.GetContext(), s.testData.meters.storageArchive))

	// Create test prices
	upTo1000 := uint64(1000)
	upTo5000 := uint64(5000)

	// API Calls - Usage-based with ARREAR invoice cadence
	s.testData.prices.apiCalls = &price.Price{
		ID:                 "price_api_calls",
		Amount:             decimal.Zero,
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           s.testData.plan.ID,
		Type:               types.PRICE_TYPE_USAGE,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_TIERED,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceArrear, // Usage charges should be arrear
		TierMode:           types.BILLING_TIER_SLAB,
		MeterID:            s.testData.meters.apiCalls.ID,
		Tiers: []price.PriceTier{
			{UpTo: &upTo1000, UnitAmount: decimal.NewFromFloat(0.02)},
			{UpTo: &upTo5000, UnitAmount: decimal.NewFromFloat(0.005)},
			{UpTo: nil, UnitAmount: decimal.NewFromFloat(0.01)},
		},
		BaseModel: types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), s.testData.prices.apiCalls))

	// Fixed - Fixed fee with ADVANCE invoice cadence
	s.testData.prices.fixed = &price.Price{
		ID:                 "price_fixed",
		Amount:             decimal.NewFromInt(10), // Fixed amount of 10
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           s.testData.plan.ID,
		Type:               types.PRICE_TYPE_FIXED, // Fixed price type
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceAdvance, // Fixed charges should be advance
		BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), s.testData.prices.fixed))

	// Fixed Daily - for testing daily line item quantity (e.g. Feb 22–Mar 22 = 28 days)
	s.testData.prices.fixedDaily = &price.Price{
		ID:                 "price_fixed_daily",
		Amount:             decimal.NewFromInt(1), // 1 per day
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           s.testData.plan.ID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_DAILY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), s.testData.prices.fixedDaily))

	// Archive Storage - Fixed fee with ARREAR invoice cadence (for testing fixed arrear)
	s.testData.prices.storageArchive = &price.Price{
		ID:                 "price_storage_archive",
		Amount:             decimal.NewFromInt(5), // Fixed amount of 5
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           s.testData.plan.ID,
		Type:               types.PRICE_TYPE_FIXED, // Fixed price type
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceArrear, // Fixed charges with arrear cadence
		MeterID:            s.testData.meters.storageArchive.ID,
		BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), s.testData.prices.storageArchive))

	s.testData.now = time.Now().UTC()
	// Use CurrentPeriodEnd as BillingAnchor so the next period is a full month (same day-of-month),
	// ensuring next-period advance charges (e.g. fixed price) are included when billing at period end.
	currentPeriodEnd := s.testData.now.Add(6 * 24 * time.Hour)
	// Keep the anchor day at or below 28: a later day makes AddDate(0, -1, 0) normalize past the
	// month end, so the period no longer matches the billing grid and amounts prorate by a day.
	if currentPeriodEnd.Day() > 28 {
		currentPeriodEnd = time.Date(currentPeriodEnd.Year(), currentPeriodEnd.Month(), 28,
			currentPeriodEnd.Hour(), currentPeriodEnd.Minute(), currentPeriodEnd.Second(), 0, time.UTC)
	}
	currentPeriodStart := currentPeriodEnd.AddDate(0, -1, 0)
	s.testData.subscription = &subscription.Subscription{
		ID:                 "sub_123",
		PlanID:             s.testData.plan.ID,
		CustomerID:         s.testData.customer.ID,
		StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
		BillingAnchor:      currentPeriodEnd,
		CurrentPeriodStart: currentPeriodStart,
		CurrentPeriodEnd:   currentPeriodEnd,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		SubscriptionStatus: types.SubscriptionStatusActive,
		BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
	}

	// Create line items for the subscription
	lineItems := []*subscription.SubscriptionLineItem{
		{
			ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:  s.testData.subscription.ID,
			CustomerID:      s.testData.subscription.CustomerID,
			EntityID:        s.testData.plan.ID,
			EntityType:      types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName: s.testData.plan.Name,
			PriceID:         s.testData.prices.fixed.ID,
			PriceType:       s.testData.prices.fixed.Type,
			DisplayName:     "Fixed",
			Quantity:        decimal.NewFromInt(1), // 1 unit of fixed
			Currency:        s.testData.subscription.Currency,
			BillingPeriod:   s.testData.subscription.BillingPeriod,
			InvoiceCadence:  types.InvoiceCadenceAdvance, // Advance billing
			StartDate:       s.testData.subscription.StartDate,
			BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
		},
		{
			ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:   s.testData.subscription.ID,
			CustomerID:       s.testData.subscription.CustomerID,
			EntityID:         s.testData.plan.ID,
			EntityType:       types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:  s.testData.plan.Name,
			PriceID:          s.testData.prices.apiCalls.ID,
			PriceType:        s.testData.prices.apiCalls.Type,
			MeterID:          s.testData.meters.apiCalls.ID,
			MeterDisplayName: s.testData.meters.apiCalls.Name,
			DisplayName:      "API Calls",
			Quantity:         decimal.Zero, // Usage-based, so quantity starts at 0
			Currency:         s.testData.subscription.Currency,
			BillingPeriod:    s.testData.subscription.BillingPeriod,
			InvoiceCadence:   types.InvoiceCadenceArrear, // Arrear billing
			StartDate:        s.testData.subscription.StartDate,
			BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
		},
		{
			ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:   s.testData.subscription.ID,
			CustomerID:       s.testData.subscription.CustomerID,
			EntityID:         s.testData.plan.ID,
			EntityType:       types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:  s.testData.plan.Name,
			PriceID:          s.testData.prices.storageArchive.ID,
			PriceType:        s.testData.prices.storageArchive.Type,
			MeterID:          s.testData.meters.storageArchive.ID,
			MeterDisplayName: s.testData.meters.storageArchive.Name,
			DisplayName:      "Archive Storage",
			Quantity:         decimal.NewFromInt(1), // 1 unit of archive storage
			Currency:         s.testData.subscription.Currency,
			BillingPeriod:    s.testData.subscription.BillingPeriod,
			InvoiceCadence:   types.InvoiceCadenceArrear, // Arrear billing for fixed price
			StartDate:        s.testData.subscription.StartDate,
			BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
		},
	}

	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), s.testData.subscription, lineItems))

	// Update the subscription object to include the line items
	s.testData.subscription.LineItems = lineItems

	// Populate meter_usage for tests that use GetMeterUsageBySubscription (final invoice, preview).
	// Mirrors what the meter-usage pipeline would produce from the raw events: one row per
	// (event × matched meter), qty=1 for COUNT aggregation.
	ts := s.testData.now.Add(-1 * time.Hour)
	apiCallsMURecords := make([]*events.MeterUsage, 0, 500)
	for i := 0; i < 500; i++ {
		id := s.GetUUID()
		apiCallsMURecords = append(apiCallsMURecords, &events.MeterUsage{
			Event: events.Event{
				ID:                 id,
				TenantID:           s.testData.subscription.TenantID,
				EnvironmentID:      s.testData.subscription.EnvironmentID,
				EventName:          s.testData.meters.apiCalls.EventName,
				ExternalCustomerID: s.testData.customer.ExternalID,
				CustomerID:         s.testData.subscription.CustomerID,
				Timestamp:          ts,
				IngestedAt:         ts,
			},
			MeterID:    s.testData.meters.apiCalls.ID,
			QtyTotal:   decimal.NewFromInt(1),
			UniqueHash: fmt.Sprintf("%s:%s", s.testData.meters.apiCalls.EventName, id),
		})
	}
	s.NoError(s.GetStores().MeterUsageRepo.BulkInsertMeterUsage(s.GetContext(), apiCallsMURecords))

	// Create test events
	for i := 0; i < 500; i++ {
		event := &events.Event{
			ID:                 s.GetUUID(),
			TenantID:           s.testData.subscription.TenantID,
			EventName:          s.testData.meters.apiCalls.EventName,
			ExternalCustomerID: s.testData.customer.ExternalID,
			Timestamp:          s.testData.now.Add(-1 * time.Hour),
			Properties:         map[string]interface{}{},
		}
		s.NoError(s.eventRepo.InsertEvent(s.GetContext(), event))
	}

	storageEvents := []struct {
		bytes float64
		tier  string
	}{
		{bytes: 30, tier: "standard"},
		{bytes: 20, tier: "standard"},
		{bytes: 300, tier: "archive"},
	}

	for _, se := range storageEvents {
		event := &events.Event{
			ID:                 s.GetUUID(),
			TenantID:           s.testData.subscription.TenantID,
			EventName:          s.testData.meters.storage.EventName,
			ExternalCustomerID: s.testData.customer.ExternalID,
			Timestamp:          s.testData.now.Add(-30 * time.Minute),
			Properties: map[string]interface{}{
				"bytes_used": se.bytes,
				"region":     "us-east-1",
				"tier":       se.tier,
			},
		}
		s.NoError(s.eventRepo.InsertEvent(s.GetContext(), event))
	}
}

func (s *BillingServiceSuite) TestPrepareSubscriptionInvoiceRequest() {
	tests := []struct {
		name                string
		referencePoint      types.InvoiceReferencePoint
		setupFunc           func(s *BillingServiceSuite)
		expectedAmount      decimal.Decimal
		expectedLineItems   int
		expectedAdvanceOnly bool
		validateFunc        func(req *dto.CreateInvoiceRequest, sub *subscription.Subscription)
	}{
		{
			name:                "period_start_reference_point",
			referencePoint:      types.ReferencePointPeriodStart,
			expectedAmount:      decimal.NewFromInt(10),
			expectedLineItems:   1,
			expectedAdvanceOnly: true,
			setupFunc:           func(s *BillingServiceSuite) {},
			validateFunc:        s.validatePeriodStartInvoice,
		},
		{
			name:                "period_end_reference_point",
			referencePoint:      types.ReferencePointPeriodEnd,
			expectedAmount:      decimal.NewFromInt(25),
			expectedLineItems:   3,
			expectedAdvanceOnly: false,
			setupFunc:           func(s *BillingServiceSuite) {},
			validateFunc:        s.validatePeriodEndInvoice,
		},
		{
			name:                "preview_reference_point",
			referencePoint:      types.ReferencePointPreview,
			expectedAmount:      decimal.Zero,
			expectedLineItems:   3,
			expectedAdvanceOnly: false,
			setupFunc:           func(s *BillingServiceSuite) {},
			validateFunc:        s.validatePreviewInvoice,
		},
		{
			name:                "existing_invoice_check_advance",
			referencePoint:      types.ReferencePointPeriodStart,
			expectedAmount:      decimal.Zero,
			expectedLineItems:   0,
			expectedAdvanceOnly: true,
			setupFunc: func(s *BillingServiceSuite) {
				// Create an existing invoice for the advance charge
				inv := &invoice.Invoice{
					ID:              "inv_test_1",
					CustomerID:      s.testData.customer.ID,
					SubscriptionID:  lo.ToPtr(s.testData.subscription.ID),
					InvoiceType:     types.InvoiceTypeSubscription,
					InvoiceStatus:   types.InvoiceStatusFinalized,
					PaymentStatus:   types.PaymentStatusPending,
					Currency:        "usd",
					AmountDue:       decimal.NewFromInt(10),
					AmountPaid:      decimal.Zero,
					AmountRemaining: decimal.NewFromInt(10),
					Description:     "Test Invoice",
					PeriodStart:     lo.ToPtr(s.testData.subscription.CurrentPeriodStart),
					PeriodEnd:       lo.ToPtr(s.testData.subscription.CurrentPeriodEnd),
					BillingReason:   string(types.InvoiceBillingReasonSubscriptionCycle),
					BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
					LineItems: []*invoice.InvoiceLineItem{
						{
							ID:             "li_test_1",
							InvoiceID:      "inv_test_1",
							CustomerID:     s.testData.customer.ID,
							SubscriptionID: lo.ToPtr(s.testData.subscription.ID),
							EntityID:       lo.ToPtr(s.testData.plan.ID),
							EntityType:     lo.ToPtr(string(types.SubscriptionLineItemEntityTypePlan)),
							PriceID:        lo.ToPtr(s.testData.prices.fixed.ID),
							Amount:         decimal.NewFromInt(10),
							Quantity:       decimal.NewFromInt(1),
							Currency:       "usd",
							PeriodStart:    lo.ToPtr(s.testData.subscription.CurrentPeriodStart),
							PeriodEnd:      lo.ToPtr(s.testData.subscription.CurrentPeriodEnd),
							BaseModel:      types.GetDefaultBaseModel(s.GetContext()),
						},
					},
				}
				s.invoiceRepo.CreateWithLineItems(s.GetContext(), inv)
			},
			validateFunc: s.validateExistingInvoiceCheckAdvance,
		},
		{
			name:                "existing_invoice_check_arrear",
			referencePoint:      types.ReferencePointPeriodEnd,
			expectedAmount:      decimal.NewFromInt(10),
			expectedLineItems:   1,
			expectedAdvanceOnly: true,
			setupFunc: func(s *BillingServiceSuite) {
				// Create an existing invoice for the arrear charges
				inv := &invoice.Invoice{
					ID:              "inv_test_2",
					CustomerID:      s.testData.customer.ID,
					SubscriptionID:  lo.ToPtr(s.testData.subscription.ID),
					InvoiceType:     types.InvoiceTypeSubscription,
					InvoiceStatus:   types.InvoiceStatusFinalized,
					PaymentStatus:   types.PaymentStatusPending,
					Currency:        "usd",
					AmountDue:       decimal.NewFromInt(15),
					AmountPaid:      decimal.Zero,
					AmountRemaining: decimal.NewFromInt(15),
					Description:     "Test Invoice",
					PeriodStart:     lo.ToPtr(s.testData.subscription.CurrentPeriodStart),
					PeriodEnd:       lo.ToPtr(s.testData.subscription.CurrentPeriodEnd),
					BillingReason:   string(types.InvoiceBillingReasonSubscriptionCycle),
					BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
					LineItems: []*invoice.InvoiceLineItem{
						{
							ID:             "li_test_2",
							InvoiceID:      "inv_test_2",
							CustomerID:     s.testData.customer.ID,
							SubscriptionID: lo.ToPtr(s.testData.subscription.ID),
							EntityID:       lo.ToPtr(s.testData.plan.ID),
							EntityType:     lo.ToPtr(string(types.SubscriptionLineItemEntityTypePlan)),
							PriceID:        lo.ToPtr(s.testData.prices.apiCalls.ID),
							Amount:         decimal.NewFromInt(10),
							Quantity:       decimal.NewFromInt(500),
							Currency:       "usd",
							PeriodStart:    lo.ToPtr(s.testData.subscription.CurrentPeriodStart),
							PeriodEnd:      lo.ToPtr(s.testData.subscription.CurrentPeriodEnd),
							BaseModel:      types.GetDefaultBaseModel(s.GetContext()),
						},
						{
							ID:             "li_test_3",
							InvoiceID:      "inv_test_2",
							CustomerID:     s.testData.customer.ID,
							SubscriptionID: lo.ToPtr(s.testData.subscription.ID),
							EntityID:       lo.ToPtr(s.testData.plan.ID),
							EntityType:     lo.ToPtr(string(types.SubscriptionLineItemEntityTypePlan)),
							PriceID:        lo.ToPtr(s.testData.prices.storageArchive.ID),
							Amount:         decimal.NewFromInt(5),
							Quantity:       decimal.NewFromInt(1),
							Currency:       "usd",
							PeriodStart:    lo.ToPtr(s.testData.subscription.CurrentPeriodStart),
							PeriodEnd:      lo.ToPtr(s.testData.subscription.CurrentPeriodEnd),
							BaseModel:      types.GetDefaultBaseModel(s.GetContext()),
						},
					},
				}
				s.invoiceRepo.CreateWithLineItems(s.GetContext(), inv)
			},
			validateFunc: s.validateNextPeriodAdvanceOnly,
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			// Clear existing invoices before each test
			s.invoiceRepo.Clear()

			// Setup test data if needed
			if tt.setupFunc != nil {
				tt.setupFunc(s)
			}

			// Get subscription with line items
			sub, _, err := s.GetStores().SubscriptionRepo.GetWithLineItems(s.GetContext(), s.testData.subscription.ID)
			s.NoError(err)

			// Calculate period start and end
			periodStart := sub.CurrentPeriodStart
			periodEnd := sub.CurrentPeriodEnd

			// Prepare invoice request
			req, err := s.service.PrepareSubscriptionInvoiceRequest(
				s.GetContext(),
				&dto.PrepareSubscriptionInvoiceRequestParams{
					Subscription:   sub,
					PeriodStart:    periodStart,
					PeriodEnd:      periodEnd,
					ReferencePoint: tt.referencePoint,
				},
			)

			s.NoError(err)
			s.NotNil(req)
			s.Equal(s.testData.customer.ID, req.CustomerID)
			s.Equal(s.testData.subscription.ID, *req.SubscriptionID)
			s.Equal(types.InvoiceTypeSubscription, req.InvoiceType)
			s.Equal(types.InvoiceStatusDraft, *req.InvoiceStatus)
			s.Equal("usd", req.Currency)
			s.True(tt.expectedAmount.IsZero() || tt.expectedAmount.Equal(req.AmountDue), "Amount due mismatch, expected: %s, got: %s", tt.expectedAmount.String(), req.AmountDue.String())
			s.Equal(sub.CurrentPeriodStart.Unix(), req.PeriodStart.Unix())
			s.Equal(sub.CurrentPeriodEnd.Unix(), req.PeriodEnd.Unix())
			s.Equal(tt.expectedLineItems, len(req.LineItems))

			// Skip further checks if no line items
			if len(req.LineItems) == 0 {
				return
			}

			// Check if only advance charges are included
			if tt.expectedAdvanceOnly {
				for _, li := range req.LineItems {
					// Find the corresponding subscription line item
					var subLineItem *subscription.SubscriptionLineItem
					for _, sli := range sub.LineItems {
						if sli.PriceID == lo.FromPtr(li.PriceID) {
							subLineItem = sli
							break
						}
					}
					s.NotNil(subLineItem, "Subscription line item not found")
					s.Equal(types.InvoiceCadenceAdvance, subLineItem.InvoiceCadence, "Expected only advance charges")
				}
			}

			if tt.validateFunc != nil {
				tt.validateFunc(req, sub)
			}
		})
	}
}

func (s *BillingServiceSuite) TestPrepareSubscriptionInvoiceRequest_IncludesHistoricalLineItemsWhenSubscriptionAdvanced() {
	ctx := s.GetContext()
	oldStart := s.testData.subscription.CurrentPeriodStart
	oldEnd := s.testData.subscription.CurrentPeriodEnd

	apiLI := s.testData.subscription.LineItems[1]
	s.Equal(s.testData.prices.apiCalls.ID, apiLI.PriceID)
	apiLI.EndDate = oldStart.Add(48 * time.Hour)
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, apiLI))

	s.testData.subscription.CurrentPeriodStart = oldEnd
	s.testData.subscription.CurrentPeriodEnd = oldEnd.Add(30 * 24 * time.Hour)
	s.NoError(s.GetStores().SubscriptionRepo.Update(ctx, s.testData.subscription))

	sub, lineItemsFromGet, err := s.GetStores().SubscriptionRepo.GetWithLineItems(ctx, s.testData.subscription.ID)
	s.NoError(err)
	foundAPI := false
	for _, li := range lineItemsFromGet {
		if li.PriceID == s.testData.prices.apiCalls.ID {
			foundAPI = true
			break
		}
	}
	s.False(foundAPI, "GetWithLineItems should omit line item whose EndDate is before new CurrentPeriodStart")

	// The API usage line has no events in this window, so keep zero usage lines to assert it is still picked up.
	raw, err := utils.ToMap(types.InvoiceConfig{IncludeZeroValueLineItems: true})
	s.NoError(err)
	invoiceConfigSetting := &settings.Setting{
		ID:            "setting_invoice_config",
		Key:           types.SettingKeyInvoiceConfig,
		Value:         raw,
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}
	invoiceConfigSetting.Status = types.StatusPublished
	s.NoError(s.GetStores().SettingsRepo.Create(ctx, invoiceConfigSetting))

	req, err := s.service.PrepareSubscriptionInvoiceRequest(ctx, &dto.PrepareSubscriptionInvoiceRequestParams{
		Subscription:   sub,
		PeriodStart:    oldStart,
		PeriodEnd:      oldEnd,
		ReferencePoint: types.ReferencePointPeriodEnd,
	})
	s.NoError(err)
	s.NotNil(req)

	hasAPI := false
	for _, li := range req.LineItems {
		if lo.FromPtr(li.PriceID) == s.testData.prices.apiCalls.ID {
			hasAPI = true
			break
		}
	}
	s.True(hasAPI, "PrepareSubscriptionInvoiceRequest for historical period should still bill API usage")
}

func (s *BillingServiceSuite) TestCreateInvoiceRequestForCharges_ZeroUsageLineItems() {
	tests := []struct {
		name                      string
		includeZeroUsageLineItems *bool
		referencePoint            types.InvoiceReferencePoint
		expectedPriceIDs          []string
	}{
		{
			name:             "setting absent skips zero usage line items",
			expectedPriceIDs: []string{"price_fixed_zero", "price_usage_qty_only", "price_usage_billed"},
		},
		{
			name:                      "setting enabled keeps zero usage line items",
			includeZeroUsageLineItems: lo.ToPtr(true),
			expectedPriceIDs:          []string{"price_fixed_zero", "price_usage_zero", "price_usage_qty_only", "price_usage_billed"},
		},
		{
			name:             "revenue facts keep zero value line items regardless of setting",
			referencePoint:   types.ReferencePointRevenueFacts,
			expectedPriceIDs: []string{"price_fixed_zero", "price_usage_zero", "price_usage_qty_only", "price_usage_billed"},
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.GetStores().SettingsRepo.(*testutil.InMemorySettingsStore).Clear()
			ctx := s.GetContext()

			if tt.includeZeroUsageLineItems != nil {
				raw, err := utils.ToMap(types.InvoiceConfig{IncludeZeroValueLineItems: *tt.includeZeroUsageLineItems})
				s.Require().NoError(err)
				invoiceConfigSetting := &settings.Setting{
					ID:            "setting_invoice_config",
					Key:           types.SettingKeyInvoiceConfig,
					Value:         raw,
					EnvironmentID: types.GetEnvironmentID(ctx),
					BaseModel:     types.GetDefaultBaseModel(ctx),
				}
				invoiceConfigSetting.Status = types.StatusPublished
				s.Require().NoError(s.GetStores().SettingsRepo.Create(ctx, invoiceConfigSetting))
			}

			sub := s.testData.subscription
			result := &dto.BillingCalculationResult{
				Currency:    sub.Currency,
				TotalAmount: decimal.NewFromInt(10),
				FixedCharges: []dto.CreateInvoiceLineItemRequest{
					{PriceID: lo.ToPtr("price_fixed_zero"), Quantity: decimal.Zero, Amount: decimal.Zero},
				},
				UsageCharges: []dto.CreateInvoiceLineItemRequest{
					{PriceID: lo.ToPtr("price_usage_zero"), Quantity: decimal.Zero, Amount: decimal.Zero},
					{PriceID: lo.ToPtr("price_usage_qty_only"), Quantity: decimal.NewFromInt(5), Amount: decimal.Zero},
					{PriceID: lo.ToPtr("price_usage_billed"), Quantity: decimal.NewFromInt(10), Amount: decimal.NewFromInt(10)},
				},
			}

			req, err := s.service.CreateInvoiceRequestForCharges(ctx, &dto.CreateInvoiceRequestForChargesParams{
				Subscription:   sub,
				Result:         result,
				PeriodStart:    sub.CurrentPeriodStart,
				PeriodEnd:      sub.CurrentPeriodEnd,
				ReferencePoint: tt.referencePoint,
			})
			s.Require().NoError(err)

			priceIDs := lo.Map(req.LineItems, func(li dto.CreateInvoiceLineItemRequest, _ int) string {
				return lo.FromPtr(li.PriceID)
			})
			s.ElementsMatch(tt.expectedPriceIDs, priceIDs)
			s.Len(result.UsageCharges, 3, "caller's calculation result must not be mutated")
		})
	}
}

// Helper methods for specific validations

func (s *BillingServiceSuite) validatePeriodStartInvoice(req *dto.CreateInvoiceRequest, sub *subscription.Subscription) {
	// Verify we only have the fixed price with advance cadence
	s.Equal(1, len(req.LineItems))
	s.Equal(s.testData.prices.fixed.ID, lo.FromPtr(req.LineItems[0].PriceID))

	// Verify the period matches the current subscription period
	s.Equal(sub.CurrentPeriodStart, *req.PeriodStart)
	s.Equal(sub.CurrentPeriodEnd, *req.PeriodEnd)
}

func (s *BillingServiceSuite) validatePeriodEndInvoice(req *dto.CreateInvoiceRequest, sub *subscription.Subscription) {
	// Should have 3 line items: 2 arrear (API calls and archive storage) and 1 advance for next period
	s.Equal(3, len(req.LineItems))

	// Check that we have the expected price IDs
	priceIDs := make(map[string]bool)
	for _, li := range req.LineItems {
		priceIDs[lo.FromPtr(li.PriceID)] = true
	}

	s.True(priceIDs[s.testData.prices.apiCalls.ID], "Should include API calls price")
	s.True(priceIDs[s.testData.prices.storageArchive.ID], "Should include archive storage price")
	s.True(priceIDs[s.testData.prices.fixed.ID], "Should include fixed price for next period")

	// Verify the period matches the current subscription period
	s.Equal(sub.CurrentPeriodStart, *req.PeriodStart)
	s.Equal(sub.CurrentPeriodEnd, *req.PeriodEnd)
}

func (s *BillingServiceSuite) validatePreviewInvoice(req *dto.CreateInvoiceRequest, sub *subscription.Subscription) {
	// Should have 3 line items: 2 arrear (API calls and archive storage) and 1 advance for next period
	s.Equal(3, len(req.LineItems))

	// Check that we have the expected price IDs
	priceIDs := make(map[string]bool)
	for _, li := range req.LineItems {
		priceIDs[lo.FromPtr(li.PriceID)] = true
	}

	s.True(priceIDs[s.testData.prices.apiCalls.ID], "Should include API calls price")
	s.True(priceIDs[s.testData.prices.storageArchive.ID], "Should include archive storage price")
	s.True(priceIDs[s.testData.prices.fixed.ID], "Should include fixed price for next period")

	// Verify the period matches the current subscription period
	s.Equal(sub.CurrentPeriodStart, *req.PeriodStart)
	s.Equal(sub.CurrentPeriodEnd, *req.PeriodEnd)
}

func (s *BillingServiceSuite) validateExistingInvoiceCheckAdvance(req *dto.CreateInvoiceRequest, sub *subscription.Subscription) {
	// Should have 0 line items
	s.Equal(0, len(req.LineItems))
	s.Equal(decimal.Zero.String(), req.AmountDue.String())
}

func (s *BillingServiceSuite) validateNextPeriodAdvanceOnly(req *dto.CreateInvoiceRequest, sub *subscription.Subscription) {
	// Should only have the fixed price for next period
	s.Equal(1, len(req.LineItems))
	s.Equal(s.testData.prices.fixed.ID, lo.FromPtr(req.LineItems[0].PriceID))

	// Verify the period matches the current subscription period
	s.Equal(sub.CurrentPeriodStart, *req.PeriodStart)
	s.Equal(sub.CurrentPeriodEnd, *req.PeriodEnd)
}

// A longer-cadence item renews on its own grid (calendar boundary, or the sub's anchor) and its first period is prorated.
func (s *BillingServiceSuite) TestCalculateFixedCharges_LongerCadenceAnchoredToSubGrid() {
	date := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	at := func(y int, m time.Month, d, h int) time.Time { return time.Date(y, m, d, h, 0, 0, 0, time.UTC) }

	tests := []struct {
		name                     string
		cycle                    types.BillingCycle
		subPeriod                types.BillingPeriod // default MONTHLY
		itemPeriod               types.BillingPeriod // default ANNUAL
		itemCount                int                 // default 1
		anchor, itemStart        time.Time
		behavior                 types.ProrationBehavior
		invoiceStart, invoiceEnd time.Time
		wantStart, wantEnd       time.Time
		wantAmount               int64 // 0 means no line
		wantAmountText           string
	}{
		{
			name: "calendar first period ends on Jan 1", cycle: types.BillingCycleCalendar,
			anchor: date(2026, 2, 1), itemStart: date(2026, 1, 15), behavior: types.ProrationBehaviorCreateProrations,
			invoiceStart: date(2026, 1, 15), invoiceEnd: date(2026, 2, 1),
			wantStart: date(2026, 1, 15), wantEnd: date(2027, 1, 1), wantAmount: 351,
		},
		{
			name: "none bills an item starting with the sub in full", cycle: types.BillingCycleCalendar,
			anchor: date(2026, 2, 1), itemStart: date(2026, 1, 15), behavior: types.ProrationBehaviorNone,
			invoiceStart: date(2026, 1, 15), invoiceEnd: date(2026, 2, 1),
			wantStart: date(2026, 1, 15), wantEnd: date(2027, 1, 1), wantAmount: 365,
		},
		{
			name: "calendar renews in full on Jan 1", cycle: types.BillingCycleCalendar,
			anchor: date(2026, 2, 1), itemStart: date(2026, 1, 15), behavior: types.ProrationBehaviorCreateProrations,
			invoiceStart: date(2027, 1, 1), invoiceEnd: date(2027, 2, 1),
			wantStart: date(2027, 1, 1), wantEnd: date(2028, 1, 1), wantAmount: 365,
		},
		{
			name: "anniversary attach mid-life ends on the sub anchor", cycle: types.BillingCycleAnniversary,
			anchor: date(2026, 1, 15), itemStart: date(2026, 3, 20), behavior: types.ProrationBehaviorCreateProrations,
			invoiceStart: date(2026, 3, 15), invoiceEnd: date(2026, 4, 15),
			wantStart: date(2026, 3, 20), wantEnd: date(2027, 1, 15), wantAmount: 301,
		},
		{
			name: "none leaves an item attached mid-period free", cycle: types.BillingCycleAnniversary,
			anchor: date(2026, 1, 15), itemStart: date(2026, 3, 20), behavior: types.ProrationBehaviorNone,
			invoiceStart: date(2026, 3, 15), invoiceEnd: date(2026, 4, 15),
		},
		{
			name: "6-month item on a calendar quarterly sub stubs to the sub grid", cycle: types.BillingCycleCalendar,
			subPeriod: types.BILLING_PERIOD_QUARTER, itemPeriod: types.BILLING_PERIOD_MONTHLY, itemCount: 6,
			anchor: date(2026, 7, 1), itemStart: date(2026, 4, 30), behavior: types.ProrationBehaviorCreateProrations,
			invoiceStart: date(2026, 4, 30), invoiceEnd: date(2026, 7, 1),
			wantStart: date(2026, 4, 30), wantEnd: date(2026, 7, 1), wantAmountText: "125.03",
		},
		{
			name: "attach earlier in the day than the anchor renews on that day's grid time", cycle: types.BillingCycleAnniversary,
			anchor: at(2026, 1, 15, 17), itemStart: at(2027, 1, 15, 9), behavior: types.ProrationBehaviorCreateProrations,
			invoiceStart: at(2027, 1, 15, 17), invoiceEnd: at(2027, 2, 15, 17),
			wantStart: at(2027, 1, 15, 17), wantEnd: at(2028, 1, 15, 17), wantAmount: 365,
		},
		{
			name: "anniversary item starting with the sub bills a full year from the anchor", cycle: types.BillingCycleAnniversary,
			anchor: date(2026, 1, 15), itemStart: date(2026, 1, 15), behavior: types.ProrationBehaviorCreateProrations,
			invoiceStart: date(2026, 1, 15), invoiceEnd: date(2026, 2, 15),
			wantStart: date(2026, 1, 15), wantEnd: date(2027, 1, 15), wantAmount: 365,
		},
		{
			name: "anniversary annual item bills nothing mid-year", cycle: types.BillingCycleAnniversary,
			anchor: date(2026, 1, 15), itemStart: date(2026, 1, 15), behavior: types.ProrationBehaviorCreateProrations,
			invoiceStart: date(2026, 6, 15), invoiceEnd: date(2026, 7, 15),
		},
		{
			// [Jan 15, Feb 1) of the 3-month period [Nov 1, Feb 1) = 17/92 x 365.
			name: "3-month item on a calendar monthly sub stubs to the next month start", cycle: types.BillingCycleCalendar,
			itemPeriod: types.BILLING_PERIOD_MONTHLY, itemCount: 3,
			anchor: date(2026, 2, 1), itemStart: date(2026, 1, 15), behavior: types.ProrationBehaviorCreateProrations,
			invoiceStart: date(2026, 1, 15), invoiceEnd: date(2026, 2, 1),
			wantStart: date(2026, 1, 15), wantEnd: date(2026, 2, 1), wantAmountText: "67.45",
		},
		{
			name: "3-month item on a calendar monthly sub renews every third month", cycle: types.BillingCycleCalendar,
			itemPeriod: types.BILLING_PERIOD_MONTHLY, itemCount: 3,
			anchor: date(2026, 2, 1), itemStart: date(2026, 1, 15), behavior: types.ProrationBehaviorCreateProrations,
			invoiceStart: date(2026, 2, 1), invoiceEnd: date(2026, 3, 1),
			wantStart: date(2026, 2, 1), wantEnd: date(2026, 5, 1), wantAmount: 365,
		},
		{
			name: "3-month item bills nothing between renewals", cycle: types.BillingCycleCalendar,
			itemPeriod: types.BILLING_PERIOD_MONTHLY, itemCount: 3,
			anchor: date(2026, 2, 1), itemStart: date(2026, 1, 15), behavior: types.ProrationBehaviorCreateProrations,
			invoiceStart: date(2026, 3, 1), invoiceEnd: date(2026, 4, 1),
		},
		{
			name: "2-year item skips the middle anniversary", cycle: types.BillingCycleAnniversary,
			itemCount: 2, anchor: date(2026, 1, 15), itemStart: date(2026, 1, 15), behavior: types.ProrationBehaviorCreateProrations,
			invoiceStart: date(2027, 1, 15), invoiceEnd: date(2027, 2, 15),
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.BaseServiceTestSuite.ClearStores()
			ctx := s.GetContext()
			subPeriod := lo.CoalesceOrEmpty(tt.subPeriod, types.BILLING_PERIOD_MONTHLY)
			itemPeriod := lo.CoalesceOrEmpty(tt.itemPeriod, types.BILLING_PERIOD_ANNUAL)
			itemCount := max(tt.itemCount, 1)

			annual := &price.Price{
				ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
				Amount:             decimal.NewFromInt(365),
				Currency:           "usd",
				Type:               types.PRICE_TYPE_FIXED,
				BillingPeriod:      itemPeriod,
				BillingPeriodCount: itemCount,
				BillingModel:       types.BILLING_MODEL_FLAT_FEE,
				BillingCadence:     types.BILLING_CADENCE_RECURRING,
				InvoiceCadence:     types.InvoiceCadenceAdvance,
				BaseModel:          types.GetDefaultBaseModel(ctx),
			}
			s.NoError(s.GetStores().PriceRepo.Create(ctx, annual))

			sub := &subscription.Subscription{
				ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
				CustomerID:         "cust_longer_grid",
				StartDate:          types.EarliestOf(tt.anchor, tt.itemStart),
				BillingAnchor:      tt.anchor,
				BillingCycle:       tt.cycle,
				CurrentPeriodStart: tt.invoiceStart,
				CurrentPeriodEnd:   tt.invoiceEnd,
				Currency:           "usd",
				BillingPeriod:      subPeriod,
				BillingPeriodCount: 1,
				ProrationBehavior:  tt.behavior,
				SubscriptionStatus: types.SubscriptionStatusActive,
				Timezone:           "UTC",
				BaseModel:          types.GetDefaultBaseModel(ctx),
			}
			item := &subscription.SubscriptionLineItem{
				ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
				SubscriptionID:     sub.ID,
				CustomerID:         sub.CustomerID,
				PriceID:            annual.ID,
				PriceType:          types.PRICE_TYPE_FIXED,
				DisplayName:        "Annual Fee",
				Quantity:           decimal.NewFromInt(1),
				Currency:           "usd",
				BillingPeriod:      itemPeriod,
				BillingPeriodCount: itemCount,
				InvoiceCadence:     types.InvoiceCadenceAdvance,
				StartDate:          tt.itemStart,
				BaseModel:          types.GetDefaultBaseModel(ctx),
			}
			s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, []*subscription.SubscriptionLineItem{item}))
			sub.LineItems = []*subscription.SubscriptionLineItem{item}

			result, err := s.service.CalculateFixedCharges(ctx, &dto.CalculateFixedChargesParams{
				Subscription: sub, PeriodStart: tt.invoiceStart, PeriodEnd: tt.invoiceEnd,
			})
			s.NoError(err)

			want := decimal.NewFromInt(tt.wantAmount)
			if tt.wantAmountText != "" {
				want = decimal.RequireFromString(tt.wantAmountText)
			}
			if want.IsZero() {
				s.Empty(result.LineItems)
				return
			}
			s.Require().Len(result.LineItems, 1)
			line := result.LineItems[0]
			s.True(line.Amount.Equal(want), "amount: got %s", line.Amount)
			s.True(line.PeriodStart.Equal(tt.wantStart), "start: got %s", line.PeriodStart)
			s.True(line.PeriodEnd.Equal(tt.wantEnd), "end: got %s", line.PeriodEnd)
		})
	}
}

// scenario1DailyExpectedTotals is the expected fixed charge total for each of 12 daily invoices
// (advance [start, end), arrear (start, end]; ProrationBehavior=None). Invoice i uses period [Jan i, Jan i+1).
// Invoice 1: advance 1500 + arrear 200 (daily arrear end Jan 2 in (Jan 1, Jan 2]) = 1700.
// Invoice 7: advance 100 (daily) + arrear 200 (daily) + 300 (weekly arrear end Jan 8 in (Jan 7, Jan 8]) = 600.
// Invoice 8: advance 300 (daily+weekly) + arrear 200 (daily only; weekly end Jan 8 excluded from (Jan 8, Jan 9]) = 500.
var scenario1DailyExpectedTotals = []int{1700, 300, 300, 300, 300, 300, 600, 500, 300, 300, 300, 300}

// setupScenario1DailySub creates a daily subscription (start Jan 1 2026) with 10 fixed line items:
// advance: daily 100, weekly 200, monthly 300, quarterly 400, annual 500;
// arrear: daily 200, weekly 300, monthly 400, quarterly 500, annual 600.
func (s *BillingServiceSuite) setupScenario1DailySub(ctx context.Context) (*subscription.Subscription, []*price.Price) {
	jan1 := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	cust := &customer.Customer{
		ID:         "cust_sc1",
		ExternalID: "ext_sc1",
		Name:       "Scenario 1 Customer",
		Email:      "sc1@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, cust))
	pl := &plan.Plan{
		ID:          "plan_sc1",
		Name:        "Scenario 1 Plan",
		Description: "Daily sub with mixed cadences",
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PlanRepo.Create(ctx, pl))

	specs := []struct {
		id      string
		period  types.BillingPeriod
		amount  int
		cadence types.InvoiceCadence
		display string
	}{
		{"price_daily_adv", types.BILLING_PERIOD_DAILY, 100, types.InvoiceCadenceAdvance, "Daily Advance"},
		{"price_weekly_adv", types.BILLING_PERIOD_WEEKLY, 200, types.InvoiceCadenceAdvance, "Weekly Advance"},
		{"price_monthly_adv", types.BILLING_PERIOD_MONTHLY, 300, types.InvoiceCadenceAdvance, "Monthly Advance"},
		{"price_quarterly_adv", types.BILLING_PERIOD_QUARTER, 400, types.InvoiceCadenceAdvance, "Quarterly Advance"},
		{"price_annual_adv", types.BILLING_PERIOD_ANNUAL, 500, types.InvoiceCadenceAdvance, "Annual Advance"},
		{"price_daily_arr", types.BILLING_PERIOD_DAILY, 200, types.InvoiceCadenceArrear, "Daily Arrear"},
		{"price_weekly_arr", types.BILLING_PERIOD_WEEKLY, 300, types.InvoiceCadenceArrear, "Weekly Arrear"},
		{"price_monthly_arr", types.BILLING_PERIOD_MONTHLY, 400, types.InvoiceCadenceArrear, "Monthly Arrear"},
		{"price_quarterly_arr", types.BILLING_PERIOD_QUARTER, 500, types.InvoiceCadenceArrear, "Quarterly Arrear"},
		{"price_annual_arr", types.BILLING_PERIOD_ANNUAL, 600, types.InvoiceCadenceArrear, "Annual Arrear"},
	}
	prices := make([]*price.Price, 0, len(specs))
	lineItems := make([]*subscription.SubscriptionLineItem, 0, len(specs))
	sub := &subscription.Subscription{
		ID:                 "sub_sc1",
		PlanID:             pl.ID,
		CustomerID:         cust.ID,
		StartDate:          jan1,
		BillingAnchor:      jan1,
		CurrentPeriodStart: jan1,
		CurrentPeriodEnd:   jan1.AddDate(0, 0, 1),
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_DAILY,
		BillingPeriodCount: 1,
		SubscriptionStatus: types.SubscriptionStatusActive,
		Timezone:           "UTC",
		ProrationBehavior:  types.ProrationBehaviorNone, // full amounts in tests
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	for _, spec := range specs {
		p := &price.Price{
			ID:                 spec.id,
			Amount:             decimal.NewFromInt(int64(spec.amount)),
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           pl.ID,
			Type:               types.PRICE_TYPE_FIXED,
			BillingPeriod:      spec.period,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			BillingCadence:     types.BILLING_CADENCE_RECURRING,
			InvoiceCadence:     spec.cadence,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
		s.NoError(s.GetStores().PriceRepo.Create(ctx, p))
		prices = append(prices, p)
		li := &subscription.SubscriptionLineItem{
			ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:     sub.ID,
			CustomerID:         sub.CustomerID,
			EntityID:           pl.ID,
			EntityType:         types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:    pl.Name,
			PriceID:            p.ID,
			PriceType:          types.PRICE_TYPE_FIXED,
			DisplayName:        spec.display,
			Quantity:           decimal.NewFromInt(1),
			Currency:           sub.Currency,
			BillingPeriod:      spec.period,
			BillingPeriodCount: 1,
			InvoiceCadence:     spec.cadence,
			StartDate:          jan1,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
		lineItems = append(lineItems, li)
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, lineItems))
	sub.LineItems = lineItems
	return sub, prices
}

// TestScenario1_DailySub_12Invoices asserts fixed charges for 12 daily invoices:
// advance at period start, arrear at period end. Expected totals from Orb doc.
func (s *BillingServiceSuite) TestScenario1_DailySub_12Invoices() {
	ctx := s.GetContext()
	s.BaseServiceTestSuite.ClearStores()
	sub, _ := s.setupScenario1DailySub(ctx)
	var advanceItems, arrearItems []*subscription.SubscriptionLineItem
	for _, li := range sub.LineItems {
		if li.InvoiceCadence == types.InvoiceCadenceAdvance {
			advanceItems = append(advanceItems, li)
		} else {
			arrearItems = append(arrearItems, li)
		}
	}
	subAdvance := *sub
	subAdvance.LineItems = advanceItems
	subArrear := *sub
	subArrear.LineItems = arrearItems

	for i := 0; i < 12; i++ {
		start := time.Date(2026, time.January, 1+i, 0, 0, 0, 0, time.UTC)
		end := time.Date(2026, time.January, 2+i, 0, 0, 0, 0, time.UTC)
		advResult, err := s.service.CalculateFixedCharges(ctx, &dto.CalculateFixedChargesParams{Subscription: &subAdvance, PeriodStart: start, PeriodEnd: end})
		s.NoError(err, "invoice %d advance", i+1)
		arrResult, err := s.service.CalculateFixedCharges(ctx, &dto.CalculateFixedChargesParams{Subscription: &subArrear, PeriodStart: start, PeriodEnd: end})
		s.NoError(err, "invoice %d arrear", i+1)
		got := advResult.TotalAmount.Add(arrResult.TotalAmount)
		expected := decimal.NewFromInt(int64(scenario1DailyExpectedTotals[i]))
		s.True(got.Equal(expected), "invoice %d: expected fixed total %s, got %s", i+1, expected, got)
	}
}

// LineItemSpecForPeriodTests defines a fixed line item for sub/line period scenario tests.
type LineItemSpecForPeriodTests struct {
	PriceID        string
	DisplayName    string
	BillingPeriod  types.BillingPeriod
	InvoiceCadence types.InvoiceCadence
	Amount         int
}

// setupSubWithFixedLineItemsForPeriodTests creates a subscription with fixed-only line items
// for testing sub-period × line-item period scenarios. refStart is the first period start (and billing anchor).
// Returns the subscription (with LineItems populated) and a slice of created prices in spec order.
func (s *BillingServiceSuite) setupSubWithFixedLineItemsForPeriodTests(
	ctx context.Context,
	scenarioName string,
	subBillingPeriod types.BillingPeriod,
	refStart time.Time,
	specs []LineItemSpecForPeriodTests,
) (*subscription.Subscription, []*price.Price) {
	firstPeriodEnd, err := types.NextBillingDate(&types.NextBillingDateParams{
		CurrentPeriodStart: refStart,
		BillingAnchor:      refStart,
		Unit:               1,
		Period:             subBillingPeriod,
	})
	s.Require().NoError(err)

	cust := &customer.Customer{
		ID:         "cust_pl_" + scenarioName,
		ExternalID: "ext_pl_" + scenarioName,
		Name:       "Period Test Customer",
		Email:      scenarioName + "@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, cust))
	pl := &plan.Plan{
		ID:          "plan_pl_" + scenarioName,
		Name:        "Period Test Plan",
		Description: "Sub/line period test",
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PlanRepo.Create(ctx, pl))

	sub := &subscription.Subscription{
		ID:                 "sub_pl_" + scenarioName,
		PlanID:             pl.ID,
		CustomerID:         cust.ID,
		StartDate:          refStart,
		BillingAnchor:      refStart,
		CurrentPeriodStart: refStart,
		CurrentPeriodEnd:   firstPeriodEnd,
		Currency:           "usd",
		BillingPeriod:      subBillingPeriod,
		BillingPeriodCount: 1,
		SubscriptionStatus: types.SubscriptionStatusActive,
		Timezone:           "UTC",
		ProrationBehavior:  types.ProrationBehaviorNone,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}

	prices := make([]*price.Price, 0, len(specs))
	lineItems := make([]*subscription.SubscriptionLineItem, 0, len(specs))
	for _, spec := range specs {
		p := &price.Price{
			ID:                 spec.PriceID,
			Amount:             decimal.NewFromInt(int64(spec.Amount)),
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           pl.ID,
			Type:               types.PRICE_TYPE_FIXED,
			BillingPeriod:      spec.BillingPeriod,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			BillingCadence:     types.BILLING_CADENCE_RECURRING,
			InvoiceCadence:     spec.InvoiceCadence,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
		s.NoError(s.GetStores().PriceRepo.Create(ctx, p))
		prices = append(prices, p)
		li := &subscription.SubscriptionLineItem{
			ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:     sub.ID,
			CustomerID:         sub.CustomerID,
			EntityID:           pl.ID,
			EntityType:         types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:    pl.Name,
			PriceID:            p.ID,
			PriceType:          types.PRICE_TYPE_FIXED,
			DisplayName:        spec.DisplayName,
			Quantity:           decimal.NewFromInt(1),
			Currency:           sub.Currency,
			BillingPeriod:      spec.BillingPeriod,
			BillingPeriodCount: 1,
			InvoiceCadence:     spec.InvoiceCadence,
			StartDate:          refStart,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
		lineItems = append(lineItems, li)
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, lineItems))
	sub.LineItems = lineItems
	return sub, prices
}

// nextPeriodsForSub returns the first n billing periods for a subscription from refStart,
// using the same logic as production (NextBillingDate).
func nextPeriodsForSub(refStart time.Time, subBillingPeriod types.BillingPeriod, n int) []periodWindow {
	out := make([]periodWindow, 0, n)
	start := refStart
	for i := 0; i < n; i++ {
		end, err := types.NextBillingDate(&types.NextBillingDateParams{
			CurrentPeriodStart: start,
			BillingAnchor:      refStart,
			Unit:               1,
			Period:             subBillingPeriod,
		})
		if err != nil {
			return out
		}
		out = append(out, periodWindow{Start: start, End: end})
		start = end
	}
	return out
}

// expectedLineForPeriodTests is one expected fixed line on an invoice (PriceID + period).
type expectedLineForPeriodTests struct {
	PriceID     string
	PeriodStart time.Time
	PeriodEnd   time.Time
}

// assertInvoiceRequestFixedLines asserts that req.LineItems contains exactly the expected fixed lines
// (same PriceID and period for each). Order may differ.
func (s *BillingServiceSuite) assertInvoiceRequestFixedLines(req *dto.CreateInvoiceRequest, expected []expectedLineForPeriodTests) {
	s.Require().NotNil(req)
	s.Require().Len(req.LineItems, len(expected), "expected %d line items", len(expected))
	used := make([]bool, len(expected))
	for _, li := range req.LineItems {
		pid := lo.FromPtr(li.PriceID)
		start := lo.FromPtr(li.PeriodStart)
		end := lo.FromPtr(li.PeriodEnd)
		found := false
		for j, exp := range expected {
			if used[j] {
				continue
			}
			if exp.PriceID == pid && exp.PeriodStart.Equal(start) && exp.PeriodEnd.Equal(end) {
				used[j] = true
				found = true
				break
			}
		}
		s.True(found, "unexpected line item PriceID=%s PeriodStart=%s PeriodEnd=%s", pid, start, end)
	}
	for j, u := range used {
		s.True(u, "missing expected line %d: PriceID=%s PeriodStart=%s PeriodEnd=%s",
			j, expected[j].PriceID, expected[j].PeriodStart, expected[j].PeriodEnd)
	}
}

// TestSubscriptionLineItemPeriodScenarios runs sub-period × line-item period tests: for each scenario
// (daily, weekly, monthly sub with mixed line items), generates period-end and preview for the first
// few periods and asserts correct line inclusion and correct PeriodStart/PeriodEnd on each invoice line.
func (s *BillingServiceSuite) TestSubscriptionLineItemPeriodScenarios() {
	ctx := s.GetContext()
	jan1 := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	feb1 := time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC)
	mar1 := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	apr1 := time.Date(2026, time.April, 1, 0, 0, 0, 0, time.UTC)
	may1 := time.Date(2026, time.May, 1, 0, 0, 0, 0, time.UTC)
	jul1 := time.Date(2026, time.July, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name            string
		subBilling      types.BillingPeriod
		refStart        time.Time
		specs           []LineItemSpecForPeriodTests
		periodsToAssert int
		// expectedPerPeriod[i] = expected fixed lines for period i (PeriodEnd and Preview same inclusion)
		expectedPerPeriod [][]expectedLineForPeriodTests
	}{
		{
			name:       "monthly_sub_monthly_quarterly_advance_arrear",
			subBilling: types.BILLING_PERIOD_MONTHLY,
			refStart:   jan1,
			specs: []LineItemSpecForPeriodTests{
				{PriceID: "p_mo_adv", DisplayName: "Monthly Advance", BillingPeriod: types.BILLING_PERIOD_MONTHLY, InvoiceCadence: types.InvoiceCadenceAdvance, Amount: 100},
				{PriceID: "p_mo_arr", DisplayName: "Monthly Arrear", BillingPeriod: types.BILLING_PERIOD_MONTHLY, InvoiceCadence: types.InvoiceCadenceArrear, Amount: 200},
				{PriceID: "p_q_adv", DisplayName: "Quarterly Advance", BillingPeriod: types.BILLING_PERIOD_QUARTER, InvoiceCadence: types.InvoiceCadenceAdvance, Amount: 300},
				{PriceID: "p_q_arr", DisplayName: "Quarterly Arrear", BillingPeriod: types.BILLING_PERIOD_QUARTER, InvoiceCadence: types.InvoiceCadenceArrear, Amount: 400},
			},
			periodsToAssert: 3,
			expectedPerPeriod: [][]expectedLineForPeriodTests{
				// Period 1: Jan 1 - Feb 1. PeriodEnd = current arrear + next advance. Equal-period: monthly arrear (Jan1-Feb1), monthly advance next (Feb1-Mar1). Quarterly arrear end Apr1 not in [Jan1,Feb1); quarterly advance next period Feb1-Mar1 has no quarter start in window.
				{
					{"p_mo_arr", jan1, feb1},
					{"p_mo_adv", feb1, mar1},
				},
				// Period 2: Feb 1 - Mar 1. Current arrear: monthly (Feb1-Mar1). Next advance: monthly (Mar1-Apr1). Quarter start Apr1 not in [Mar1,Apr1) so no quarterly advance.
				{
					{"p_mo_arr", feb1, mar1},
					{"p_mo_adv", mar1, apr1},
				},
				// Period 3: Mar 1 - Apr 1. Current arrear: monthly (Mar1-Apr1), quarterly (Jan1-Apr1, end Apr1 in (Mar1,Apr1]). Next advance: monthly (Apr1-May1), quarterly (Apr1-Jul1, natural period end).
				{
					{"p_mo_arr", mar1, apr1},
					{"p_q_arr", jan1, apr1},
					{"p_mo_adv", apr1, may1},
					{"p_q_adv", apr1, jul1},
				},
			},
		},
		{
			name:       "weekly_sub_weekly_monthly_quarterly_advance_arrear",
			subBilling: types.BILLING_PERIOD_WEEKLY,
			refStart:   jan1, // Jan 1 2026 = Thursday; weeks: Jan 1-8, Jan 8-15, ...
			specs: []LineItemSpecForPeriodTests{
				{PriceID: "p_w_adv", DisplayName: "Weekly Advance", BillingPeriod: types.BILLING_PERIOD_WEEKLY, InvoiceCadence: types.InvoiceCadenceAdvance, Amount: 70},
				{PriceID: "p_w_arr", DisplayName: "Weekly Arrear", BillingPeriod: types.BILLING_PERIOD_WEEKLY, InvoiceCadence: types.InvoiceCadenceArrear, Amount: 80},
				{PriceID: "p_m_adv", DisplayName: "Monthly Advance", BillingPeriod: types.BILLING_PERIOD_MONTHLY, InvoiceCadence: types.InvoiceCadenceAdvance, Amount: 300},
				{PriceID: "p_m_arr", DisplayName: "Monthly Arrear", BillingPeriod: types.BILLING_PERIOD_MONTHLY, InvoiceCadence: types.InvoiceCadenceArrear, Amount: 400},
				{PriceID: "p_q_adv", DisplayName: "Quarterly Advance", BillingPeriod: types.BILLING_PERIOD_QUARTER, InvoiceCadence: types.InvoiceCadenceAdvance, Amount: 900},
				{PriceID: "p_q_arr", DisplayName: "Quarterly Arrear", BillingPeriod: types.BILLING_PERIOD_QUARTER, InvoiceCadence: types.InvoiceCadenceArrear, Amount: 1000},
			},
			periodsToAssert: 4,
			expectedPerPeriod: [][]expectedLineForPeriodTests{
				// Period 1: Jan 1 - Jan 8. Equal-period: arrear uses invoice window (Jan1-Jan8), next advance (Jan8-Jan15).
				{
					{"p_w_arr", jan1, time.Date(2026, 1, 8, 0, 0, 0, 0, time.UTC)},
					{"p_w_adv", time.Date(2026, 1, 8, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)},
				},
				// Period 2: Jan 8 - Jan 15. Current arrear: window (Jan8-Jan15). Next advance: weekly (Jan15-Jan22).
				{
					{"p_w_arr", time.Date(2026, 1, 8, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)},
					{"p_w_adv", time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 22, 0, 0, 0, 0, time.UTC)},
				},
				// Period 3: Jan 15 - Jan 22. Current arrear: (Jan15-Jan22). Next advance: (Jan22-Jan29).
				{
					{"p_w_arr", time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 22, 0, 0, 0, 0, time.UTC)},
					{"p_w_adv", time.Date(2026, 1, 22, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 29, 0, 0, 0, 0, time.UTC)},
				},
				// Period 4: Jan 22 - Jan 29. Current arrear: (Jan22-Jan29). Next advance: weekly (Jan29-Feb5), monthly (Feb1-Mar1, natural period end).
				{
					{"p_w_arr", time.Date(2026, 1, 22, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 29, 0, 0, 0, 0, time.UTC)},
					{"p_w_adv", time.Date(2026, 1, 29, 0, 0, 0, 0, time.UTC), time.Date(2026, 2, 5, 0, 0, 0, 0, time.UTC)},
					{"p_m_adv", feb1, mar1},
				},
			},
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.BaseServiceTestSuite.ClearStores()
			sub, _ := s.setupSubWithFixedLineItemsForPeriodTests(ctx, tt.name, tt.subBilling, tt.refStart, tt.specs)
			periods := nextPeriodsForSub(tt.refStart, tt.subBilling, tt.periodsToAssert)
			s.Require().Len(periods, tt.periodsToAssert)

			for i, p := range periods {
				// Period-end reference point
				reqEnd, err := s.service.PrepareSubscriptionInvoiceRequest(ctx, &dto.PrepareSubscriptionInvoiceRequestParams{
					Subscription:   sub,
					PeriodStart:    p.Start,
					PeriodEnd:      p.End,
					ReferencePoint: types.ReferencePointPeriodEnd,
				})
				s.NoError(err, "period %d PeriodEnd", i+1)
				s.assertInvoiceRequestFixedLines(reqEnd, tt.expectedPerPeriod[i])

				// Preview (same window; no already-invoiced filter)
				reqPreview, err := s.service.PrepareSubscriptionInvoiceRequest(ctx, &dto.PrepareSubscriptionInvoiceRequestParams{
					Subscription:   sub,
					PeriodStart:    p.Start,
					PeriodEnd:      p.End,
					ReferencePoint: types.ReferencePointPreview,
				})
				s.NoError(err, "period %d Preview", i+1)
				s.assertInvoiceRequestFixedLines(reqPreview, tt.expectedPerPeriod[i])
			}

			// For monthly scenario only: assert ReferencePointPeriodStart for first period (advance-only, correct periods)
			if tt.name == "monthly_sub_monthly_quarterly_advance_arrear" {
				p := periods[0]
				reqStart, err := s.service.PrepareSubscriptionInvoiceRequest(ctx, &dto.PrepareSubscriptionInvoiceRequestParams{
					Subscription:   sub,
					PeriodStart:    p.Start,
					PeriodEnd:      p.End,
					ReferencePoint: types.ReferencePointPeriodStart,
				})
				s.NoError(err)
				// Period start = only advance for current period: monthly (Jan1-Feb1), quarterly (Jan1-Apr1, natural period end)
				s.assertInvoiceRequestFixedLines(reqStart, []expectedLineForPeriodTests{
					{"p_mo_adv", jan1, feb1},
					{"p_q_adv", jan1, apr1},
				})
			}
		})
	}
}

func (s *BillingServiceSuite) TestFilterLineItemsToBeInvoiced() {
	tests := []struct {
		name          string
		setupFunc     func()
		periodStart   time.Time
		periodEnd     time.Time
		expectedCount int
	}{
		{
			name:          "no_existing_invoices",
			periodStart:   s.testData.subscription.CurrentPeriodStart,
			periodEnd:     s.testData.subscription.CurrentPeriodEnd,
			expectedCount: 3, // All line items (fixed advance, fixed arrear, usage arrear)
		},
		{
			name: "fixed_advance_already_invoiced",
			setupFunc: func() {
				// Create an existing invoice for the advance charge
				inv := &invoice.Invoice{
					ID:              "inv_test_2",
					CustomerID:      s.testData.customer.ID,
					SubscriptionID:  lo.ToPtr(s.testData.subscription.ID),
					InvoiceType:     types.InvoiceTypeSubscription,
					InvoiceStatus:   types.InvoiceStatusFinalized,
					PaymentStatus:   types.PaymentStatusPending,
					Currency:        "usd",
					AmountDue:       decimal.NewFromInt(10),
					AmountPaid:      decimal.Zero,
					AmountRemaining: decimal.NewFromInt(10),
					Description:     "Test Invoice",
					PeriodStart:     lo.ToPtr(s.testData.subscription.CurrentPeriodStart),
					PeriodEnd:       lo.ToPtr(s.testData.subscription.CurrentPeriodEnd),
					BillingReason:   string(types.InvoiceBillingReasonSubscriptionCycle),
					BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
					LineItems: []*invoice.InvoiceLineItem{
						{
							ID:             "li_test_2",
							InvoiceID:      "inv_test_2",
							CustomerID:     s.testData.customer.ID,
							SubscriptionID: lo.ToPtr(s.testData.subscription.ID),
							EntityID:       lo.ToPtr(s.testData.plan.ID),
							EntityType:     lo.ToPtr(string(types.SubscriptionLineItemEntityTypePlan)),
							PriceID:        lo.ToPtr(s.testData.prices.fixed.ID), // Fixed charge with advance cadence
							Amount:         decimal.NewFromInt(10),
							Quantity:       decimal.NewFromInt(1),
							Currency:       "usd",
							PeriodStart:    lo.ToPtr(s.testData.subscription.CurrentPeriodStart),
							PeriodEnd:      lo.ToPtr(s.testData.subscription.CurrentPeriodEnd),
							BaseModel:      types.GetDefaultBaseModel(s.GetContext()),
						},
					},
				}
				s.invoiceRepo.CreateWithLineItems(s.GetContext(), inv)
			},
			periodStart:   s.testData.subscription.CurrentPeriodStart,
			periodEnd:     s.testData.subscription.CurrentPeriodEnd,
			expectedCount: 2, // Only the arrear charges (fixed arrear, usage arrear) are left to be invoiced
		},
		{
			name:          "different_period",
			periodStart:   s.testData.subscription.CurrentPeriodEnd,
			periodEnd:     s.testData.subscription.CurrentPeriodEnd.AddDate(0, 1, 0),
			expectedCount: 3, // All line items (different period)
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			// Clear any existing invoices before each test
			s.invoiceRepo.Clear()

			if tt.setupFunc != nil {
				tt.setupFunc()
			}

			// Get subscription with line items
			sub, _, err := s.GetStores().SubscriptionRepo.GetWithLineItems(s.GetContext(), s.testData.subscription.ID)
			s.NoError(err)

			// Filter line items
			filteredLineItems, err := s.service.FilterLineItemsToBeInvoiced(
				s.GetContext(),
				&dto.FilterLineItemsToBeInvoicedParams{
					Subscription: sub,
					PeriodStart:  tt.periodStart,
					PeriodEnd:    tt.periodEnd,
					LineItems:    sub.LineItems,
				},
			)
			s.NoError(err)
			s.Len(filteredLineItems, tt.expectedCount, "Filtered line item count mismatch")

			// Additional verification based on test case
			if tt.name == "fixed_advance_already_invoiced" {
				// Verify that the remaining items are the arrear charges
				for _, item := range filteredLineItems {
					s.Equal(types.InvoiceCadenceArrear, item.InvoiceCadence,
						"Expected only arrear charges when advance charges are already invoiced")
				}
			} else if tt.name == "arrear_charges_already_invoiced" {
				// Verify that the remaining item is the advance charge
				s.Len(filteredLineItems, 1, "Expected only one item when arrear charges are already invoiced")
				if len(filteredLineItems) > 0 {
					s.Equal(types.InvoiceCadenceAdvance, filteredLineItems[0].InvoiceCadence,
						"Expected only advance charges when arrear charges are already invoiced")
					s.Equal(s.testData.prices.fixed.ID, filteredLineItems[0].PriceID,
						"Expected the fixed price when arrear charges are already invoiced")
				}
			}
		})
	}
}

// newLineItemForFindMatching builds a minimal subscription line item for FindMatchingLineItemPeriodForInvoice tests.
func newLineItemForFindMatching(startDate, endDate time.Time, period types.BillingPeriod, periodCount int, cadence types.InvoiceCadence) *subscription.SubscriptionLineItem {
	return &subscription.SubscriptionLineItem{
		StartDate:          startDate,
		EndDate:            endDate,
		BillingPeriod:      period,
		BillingPeriodCount: periodCount,
		InvoiceCadence:     cadence,
		PriceType:          types.PRICE_TYPE_FIXED,
		Quantity:           decimal.NewFromInt(1),
		Currency:           "usd",
	}
}

func (s *BillingServiceSuite) TestFindMatchingLineItemPeriodForInvoice() {
	utc := time.UTC
	// Quarterly from Jan 1 2025: first period Jan 1 - Apr 1, second Apr 1 - Jul 1 (from types.NextBillingDate +3 months).
	jan1_2025 := time.Date(2025, 1, 1, 0, 0, 0, 0, utc)
	apr1_2025 := time.Date(2025, 4, 1, 0, 0, 0, 0, utc)
	jan31_2025 := time.Date(2025, 1, 31, 0, 0, 0, 0, utc)
	feb1_2025 := time.Date(2025, 2, 1, 0, 0, 0, 0, utc)
	feb28_2025 := time.Date(2025, 2, 28, 0, 0, 0, 0, utc)
	mar1_2025 := time.Date(2025, 3, 1, 0, 0, 0, 0, utc)
	mar31_2025 := time.Date(2025, 3, 31, 0, 0, 0, 0, utc)
	apr30_2025 := time.Date(2025, 4, 30, 0, 0, 0, 0, utc)
	feb15_2025 := time.Date(2025, 2, 15, 0, 0, 0, 0, utc)

	// Subsecond timestamps for "next period" / boundary truncation tests (Q Advanced on May 2 - Jun 2 preview)
	mar2_143010_418 := time.Date(2025, 3, 2, 14, 30, 10, 418000000, utc)
	jun2_143010_000 := time.Date(2025, 6, 2, 14, 30, 10, 0, utc)
	jul2_143010_000 := time.Date(2025, 7, 2, 14, 30, 10, 0, utc)
	sep2_143010_000 := time.Date(2025, 9, 2, 14, 30, 10, 0, utc)
	jan1_143010_418 := time.Date(2025, 1, 1, 14, 30, 10, 418000000, utc)
	apr1_143010_000 := time.Date(2025, 4, 1, 14, 30, 10, 0, utc)

	tests := []struct {
		name           string
		item           *subscription.SubscriptionLineItem
		periodStart    time.Time
		periodEnd      time.Time
		invoiceCadence types.InvoiceCadence
		wantOK         bool
		wantStart      time.Time
		wantEnd        time.Time
	}{
		{
			name:           "advance_quarterly_jan_window_match",
			item:           newLineItemForFindMatching(jan1_2025, time.Time{}, types.BILLING_PERIOD_QUARTER, 1, types.InvoiceCadenceAdvance),
			periodStart:    jan1_2025,
			periodEnd:      jan31_2025,
			invoiceCadence: types.InvoiceCadenceAdvance,
			wantOK:         true,
			wantStart:      jan1_2025,
			wantEnd:        apr1_2025, // natural quarter end, not clipped to window
		},
		{
			name:           "advance_quarterly_feb_window_no_match",
			item:           newLineItemForFindMatching(jan1_2025, time.Time{}, types.BILLING_PERIOD_QUARTER, 1, types.InvoiceCadenceAdvance),
			periodStart:    feb1_2025,
			periodEnd:      feb28_2025,
			invoiceCadence: types.InvoiceCadenceAdvance,
			wantOK:         false,
		},
		{
			name:           "arrear_quarterly_mar_window_match",
			item:           newLineItemForFindMatching(jan1_2025, time.Time{}, types.BILLING_PERIOD_QUARTER, 1, types.InvoiceCadenceArrear),
			periodStart:    mar1_2025,
			periodEnd:      apr30_2025,
			invoiceCadence: types.InvoiceCadenceArrear,
			wantOK:         true,
			wantStart:      jan1_2025,
			wantEnd:        apr1_2025,
		},
		{
			name:           "arrear_quarterly_jan_window_no_match_quarter_ends_april",
			item:           newLineItemForFindMatching(jan1_2025, time.Time{}, types.BILLING_PERIOD_QUARTER, 1, types.InvoiceCadenceArrear),
			periodStart:    jan1_2025,
			periodEnd:      jan31_2025,
			invoiceCadence: types.InvoiceCadenceArrear,
			wantOK:         false, // quarter ends Apr 1, not in Jan window
		},
		{
			name:           "advance_end_date_before_period_end_clips",
			item:           newLineItemForFindMatching(jan1_2025, feb15_2025, types.BILLING_PERIOD_QUARTER, 1, types.InvoiceCadenceAdvance),
			periodStart:    jan1_2025,
			periodEnd:      mar31_2025,
			invoiceCadence: types.InvoiceCadenceAdvance,
			wantOK:         true,
			wantStart:      jan1_2025,
			wantEnd:        feb15_2025,
		},
		{
			name:           "arrear_end_date_before_period_end",
			item:           newLineItemForFindMatching(jan1_2025, mar31_2025, types.BILLING_PERIOD_QUARTER, 1, types.InvoiceCadenceArrear),
			periodStart:    mar1_2025,
			periodEnd:      apr1_2025,
			invoiceCadence: types.InvoiceCadenceArrear,
			wantOK:         true,
			wantStart:      jan1_2025,
			wantEnd:        mar31_2025,
		},
		// Edge cases
		{
			name:           "edge_line_item_start_after_window_no_match",
			item:           newLineItemForFindMatching(feb1_2025, time.Time{}, types.BILLING_PERIOD_QUARTER, 1, types.InvoiceCadenceAdvance),
			periodStart:    jan1_2025,
			periodEnd:      jan31_2025,
			invoiceCadence: types.InvoiceCadenceAdvance,
			wantOK:         false,
		},
		{
			name:           "edge_arrear_period_end_equals_window_end_included",
			item:           newLineItemForFindMatching(jan1_2025, time.Time{}, types.BILLING_PERIOD_QUARTER, 1, types.InvoiceCadenceArrear),
			periodStart:    mar1_2025,
			periodEnd:      apr1_2025,
			invoiceCadence: types.InvoiceCadenceArrear,
			wantOK:         true,
			wantStart:      jan1_2025,
			wantEnd:        apr1_2025,
		},
		{
			name:           "edge_advance_monthly_line_quarter_window_returns_first_period",
			item:           newLineItemForFindMatching(jan1_2025, time.Time{}, types.BILLING_PERIOD_MONTHLY, 1, types.InvoiceCadenceAdvance),
			periodStart:    jan1_2025,
			periodEnd:      mar31_2025,
			invoiceCadence: types.InvoiceCadenceAdvance,
			wantOK:         true,
			wantStart:      jan1_2025,
			wantEnd:        feb1_2025,
		},
		// Second-level truncation: Q Advanced "next period" (window Jun 2 14:30:10.000 - Jul 2 14:30:10.0), line item start has .418ms; match uses truncation
		{
			name:           "advance_quarterly_next_period_window_subsecond_boundary_matches_with_truncation",
			item:           newLineItemForFindMatching(mar2_143010_418, time.Time{}, types.BILLING_PERIOD_QUARTER, 1, types.InvoiceCadenceAdvance),
			periodStart:    jun2_143010_000,
			periodEnd:      jul2_143010_000,
			invoiceCadence: types.InvoiceCadenceAdvance,
			wantOK:         true,
			wantStart:      jun2_143010_000, // NextBillingDate returns second precision
			wantEnd:        sep2_143010_000,
		},
		// Second-level truncation: arrear quarter end Apr 1 14:30:10.418, window end Apr 1 14:30:10.000 — should match
		{
			name:           "arrear_quarterly_period_end_subsecond_boundary_matches_with_truncation",
			item:           newLineItemForFindMatching(jan1_143010_418, time.Time{}, types.BILLING_PERIOD_QUARTER, 1, types.InvoiceCadenceArrear),
			periodStart:    mar1_2025,
			periodEnd:      apr1_143010_000,
			invoiceCadence: types.InvoiceCadenceArrear,
			wantOK:         true,
			wantStart:      jan1_143010_418, // period start preserves anchor; end from NextBillingDate is sec precision
			wantEnd:        apr1_143010_000,
		},
		// Arrear excluded when period end equals invoice period start (quarter ends Jun 2, invoice is Jun 2–Jul 2)
		{
			name:           "arrear_quarterly_period_end_equals_invoice_start_excluded",
			item:           newLineItemForFindMatching(mar2_143010_418, time.Time{}, types.BILLING_PERIOD_QUARTER, 1, types.InvoiceCadenceArrear),
			periodStart:    jun2_143010_000,
			periodEnd:      jul2_143010_000,
			invoiceCadence: types.InvoiceCadenceArrear,
			wantOK:         false,
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			res, err := FindMatchingLineItemPeriodForInvoice(FindMatchingLineItemPeriodInput{
				Item:           tt.item,
				Anchor:         tt.item.StartDate,
				PeriodStart:    tt.periodStart,
				PeriodEnd:      tt.periodEnd,
				InvoiceCadence: tt.invoiceCadence,
			})

			s.NoError(err)
			s.Equal(tt.wantOK, res.Ok, "Ok mismatch")
			if tt.wantOK {
				s.True(res.LineItemPeriodStart.Equal(tt.wantStart), "LineItemPeriodStart: got %v want %v", res.LineItemPeriodStart, tt.wantStart)
				s.True(res.LineItemPeriodEnd.Equal(tt.wantEnd), "LineItemPeriodEnd: got %v want %v", res.LineItemPeriodEnd, tt.wantEnd)
			}
		})
	}
}

func (s *BillingServiceSuite) TestCalculateUsageChargesWithEntitlements() {
	// Initialize test data
	s.setupTestData()

	// Initialize billing service
	s.service = NewBillingService(ServiceParams{
		Logger:                   s.GetLogger(),
		Config:                   s.GetConfig(),
		DB:                       s.GetDB(),
		SubRepo:                  s.GetStores().SubscriptionRepo,
		CommitmentRepo:           s.GetStores().CommitmentRepo,
		BillingTermRepo:          s.GetStores().BillingTermRepo,
		BillingInstalmentRepo:    s.GetStores().BillingInstalmentRepo,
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
		AddonAssociationRepo:     s.GetStores().AddonAssociationRepo,
		EventPublisher:           s.GetPublisher(),
		ProrationCalculator:      s.GetCalculator(),
		MeterUsageRepo:           s.GetStores().MeterUsageRepo,
	})

	tests := []struct {
		name                string
		setupFunc           func()
		expectedLineItems   int
		expectedTotalAmount decimal.Decimal
	}{
		{
			name: "usage_within_entitlement_limit",
			setupFunc: func() {
				// Create test feature
				testFeature := &feature.Feature{
					ID:          "feat_test_1",
					Name:        "Test Feature",
					Description: "Test Feature Description",
					Type:        types.FeatureTypeMetered,
					MeterID:     s.testData.meters.apiCalls.ID,
					BaseModel:   types.GetDefaultBaseModel(s.GetContext()),
				}
				err := s.GetStores().FeatureRepo.Create(s.GetContext(), testFeature)
				s.NoError(err)

				// Create entitlement with usage limit
				entitlement := &entitlement.Entitlement{
					ID:               "ent_test_1",
					EntityType:       types.ENTITLEMENT_ENTITY_TYPE_PLAN,
					EntityID:         s.testData.plan.ID,
					FeatureID:        testFeature.ID,
					FeatureType:      types.FeatureTypeMetered,
					IsEnabled:        true,
					UsageLimit:       lo.ToPtr(int64(1000)), // Allow 1000 units
					UsageResetPeriod: types.ENTITLEMENT_USAGE_RESET_PERIOD_MONTHLY,
					IsSoftLimit:      false,
					BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
				}
				_, err = s.GetStores().EntitlementRepo.Create(s.GetContext(), entitlement)
				s.NoError(err)
			},
			expectedLineItems:   1,
			expectedTotalAmount: decimal.Zero, // No charge as usage is within limit
		},
		{
			name: "usage_exceeds_entitlement_limit",
			setupFunc: func() {
				// Create test feature
				testFeature := &feature.Feature{
					ID:          "feat_test_2",
					Name:        "Test Feature 2",
					Description: "Test Feature Description 2",
					Type:        types.FeatureTypeMetered,
					MeterID:     s.testData.meters.apiCalls.ID,
					BaseModel:   types.GetDefaultBaseModel(s.GetContext()),
				}
				err := s.GetStores().FeatureRepo.Create(s.GetContext(), testFeature)
				s.NoError(err)

				// Create entitlement with lower usage limit
				entitlement := &entitlement.Entitlement{
					ID:               "ent_test_2",
					EntityType:       types.ENTITLEMENT_ENTITY_TYPE_PLAN,
					EntityID:         s.testData.plan.ID,
					FeatureID:        testFeature.ID,
					FeatureType:      types.FeatureTypeMetered,
					IsEnabled:        true,
					UsageLimit:       lo.ToPtr(int64(100)), // Only allow 100 units
					UsageResetPeriod: types.ENTITLEMENT_USAGE_RESET_PERIOD_MONTHLY,
					IsSoftLimit:      false,
					BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
				}
				_, err = s.GetStores().EntitlementRepo.Create(s.GetContext(), entitlement)
				s.NoError(err)
			},
			expectedLineItems:   1,
			expectedTotalAmount: decimal.NewFromFloat(8), // Should charge for 400 units (500-100) at $0.02/unit
		},
		{
			name: "unlimited_entitlement",
			setupFunc: func() {
				// Create test feature
				testFeature := &feature.Feature{
					ID:          "feat_test_3",
					Name:        "Test Feature 3",
					Description: "Test Feature Description 3",
					Type:        types.FeatureTypeMetered,
					MeterID:     s.testData.meters.apiCalls.ID,
					BaseModel:   types.GetDefaultBaseModel(s.GetContext()),
				}
				err := s.GetStores().FeatureRepo.Create(s.GetContext(), testFeature)
				s.NoError(err)

				// Create unlimited entitlement
				entitlement := &entitlement.Entitlement{
					ID:               "ent_test_3",
					EntityType:       types.ENTITLEMENT_ENTITY_TYPE_PLAN,
					EntityID:         s.testData.plan.ID,
					FeatureID:        testFeature.ID,
					FeatureType:      types.FeatureTypeMetered,
					IsEnabled:        true,
					UsageLimit:       nil, // Unlimited usage
					UsageResetPeriod: types.ENTITLEMENT_USAGE_RESET_PERIOD_MONTHLY,
					IsSoftLimit:      false,
					BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
				}
				_, err = s.GetStores().EntitlementRepo.Create(s.GetContext(), entitlement)
				s.NoError(err)
			},
			expectedLineItems:   1,
			expectedTotalAmount: decimal.Zero, // No charge for unlimited entitlement
		},
		{
			name: "disabled_entitlement",
			setupFunc: func() {
				// Create test feature
				testFeature := &feature.Feature{
					ID:          "feat_test_5",
					Name:        "Test Feature 5",
					Description: "Test Feature Description 5",
					Type:        types.FeatureTypeMetered,
					MeterID:     s.testData.meters.apiCalls.ID,
					BaseModel:   types.GetDefaultBaseModel(s.GetContext()),
				}
				err := s.GetStores().FeatureRepo.Create(s.GetContext(), testFeature)
				s.NoError(err)

				// Create disabled entitlement
				entitlement := &entitlement.Entitlement{
					ID:               "ent_test_5",
					EntityType:       types.ENTITLEMENT_ENTITY_TYPE_PLAN,
					EntityID:         s.testData.plan.ID,
					FeatureID:        testFeature.ID,
					FeatureType:      types.FeatureTypeMetered,
					IsEnabled:        false, // Disabled entitlement
					UsageLimit:       lo.ToPtr(int64(1000)),
					UsageResetPeriod: types.ENTITLEMENT_USAGE_RESET_PERIOD_MONTHLY,
					IsSoftLimit:      false,
					BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
				}
				_, err = s.GetStores().EntitlementRepo.Create(s.GetContext(), entitlement)
				s.NoError(err)

				// Create test events to simulate actual usage
				for i := 0; i < 500; i++ { // 500 units of usage
					event := &events.Event{
						ID:                 s.GetUUID(),
						TenantID:           s.testData.subscription.TenantID,
						EventName:          s.testData.meters.apiCalls.EventName,
						ExternalCustomerID: s.testData.customer.ExternalID,
						Timestamp:          s.testData.now.Add(-1 * time.Hour),
						Properties:         map[string]interface{}{},
					}
					s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), event))
				}

				// Update subscription with line items
				// First, remove any existing line items for the API calls price
				var updatedLineItems []*subscription.SubscriptionLineItem
				for _, item := range s.testData.subscription.LineItems {
					if item.PriceID != s.testData.prices.apiCalls.ID {
						updatedLineItems = append(updatedLineItems, item)
					}
				}

				// Add the new line item
				updatedLineItems = append(updatedLineItems,
					&subscription.SubscriptionLineItem{
						ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
						SubscriptionID:   s.testData.subscription.ID,
						CustomerID:       s.testData.subscription.CustomerID,
						EntityID:         s.testData.plan.ID,
						EntityType:       types.SubscriptionLineItemEntityTypePlan,
						PlanDisplayName:  s.testData.plan.Name,
						PriceID:          s.testData.prices.apiCalls.ID,
						PriceType:        s.testData.prices.apiCalls.Type,
						MeterID:          s.testData.meters.apiCalls.ID,
						MeterDisplayName: s.testData.meters.apiCalls.Name,
						DisplayName:      "API Calls",
						Currency:         s.testData.subscription.Currency,
						BillingPeriod:    s.testData.subscription.BillingPeriod,
						InvoiceCadence:   types.InvoiceCadenceArrear,
						StartDate:        s.testData.subscription.StartDate,
						BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
					},
				)

				s.testData.subscription.LineItems = updatedLineItems
				s.NoError(s.GetStores().SubscriptionRepo.Update(s.GetContext(), s.testData.subscription))
			},
			expectedLineItems:   1,
			expectedTotalAmount: decimal.NewFromFloat(10), // Should charge for all usage (500 units at $0.02/unit)
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			// Reset test data
			s.SetupTest()
			s.setupTestData() // Add this line to ensure test data is properly initialized

			// Setup test case
			if tt.setupFunc != nil {
				tt.setupFunc()
			}

			// Verify the subscription is properly set up
			s.NotNil(s.testData.subscription, "Subscription should not be nil")
			s.Equal(s.testData.plan.ID, s.testData.subscription.PlanID, "Subscription should have correct plan ID")

			// Get the line item for API calls
			var apiCallsLineItem *subscription.SubscriptionLineItem
			for _, item := range s.testData.subscription.LineItems {
				if item.PriceID == s.testData.prices.apiCalls.ID {
					apiCallsLineItem = item
					break
				}
			}
			s.NotNil(apiCallsLineItem, "Expected to find line item for API calls price")

			// Create usage data with proper subscription line item reference
			usage := &dto.GetUsageBySubscriptionResponse{
				StartTime: s.testData.subscription.CurrentPeriodStart,
				EndTime:   s.testData.subscription.CurrentPeriodEnd,
				Currency:  s.testData.subscription.Currency,
				Charges: []*dto.SubscriptionUsageByMetersResponse{
					{
						Price:     s.testData.prices.apiCalls,
						Quantity:  500, // 500 units of usage
						Amount:    10,  // $10 without entitlement adjustment (500 * 0.02)
						IsOverage: false,
						MeterID:   s.testData.meters.apiCalls.ID,
					},
				},
			}

			// Verify the usage data is properly set up
			s.Equal(1, len(usage.Charges), "Should have exactly one charge")
			s.Equal(s.testData.meters.apiCalls.ID, usage.Charges[0].MeterID, "Should be for API calls meter")
			s.Equal(float64(500), usage.Charges[0].Quantity, "Should have 500 units of usage")
			s.Equal(float64(10), usage.Charges[0].Amount, "Should have $10 of charges")

			// Calculate charges
			usageRes, err := s.service.CalculateUsageCharges(s.GetContext(), &dto.CalculateUsageChargesParams{
				Subscription: s.testData.subscription,
				Usage:        usage,
				PeriodStart:  s.testData.subscription.CurrentPeriodStart,
				PeriodEnd:    s.testData.subscription.CurrentPeriodEnd,
			})

			s.NoError(err)
			lineItems, totalAmount := usageRes.LineItems, usageRes.TotalAmount
			s.Len(lineItems, tt.expectedLineItems, "Expected %d line items, got %d", tt.expectedLineItems, len(lineItems))
			s.True(tt.expectedTotalAmount.Equal(totalAmount),
				"Expected total amount %s, got %s for test case %s", tt.expectedTotalAmount, totalAmount, tt.name)

			// Print more details for debugging
			if !tt.expectedTotalAmount.Equal(totalAmount) {
				s.T().Logf("Test case: %s", tt.name)
				s.T().Logf("Line items: %+v", lineItems)
				s.T().Logf("Usage data: %+v", usage)
			}
		})
	}
}

func (s *BillingServiceSuite) TestCalculateUsageChargesWithDailyReset() {
	// Setup test data for daily usage calculation
	ctx := s.GetContext()

	// Clear the event store to start with a clean slate
	s.eventRepo.Clear()

	// Create test feature with daily reset
	testFeature := &feature.Feature{
		ID:          "feat_daily_123",
		Name:        "Daily API Calls",
		Description: "API calls with daily reset",
		Type:        types.FeatureTypeMetered,
		MeterID:     s.testData.meters.apiCalls.ID,
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().FeatureRepo.Create(ctx, testFeature))

	// Create entitlement with daily reset
	entitlement := &entitlement.Entitlement{
		ID:               "ent_daily_123",
		EntityType:       types.ENTITLEMENT_ENTITY_TYPE_PLAN,
		EntityID:         s.testData.plan.ID,
		FeatureID:        testFeature.ID,
		FeatureType:      types.FeatureTypeMetered,
		IsEnabled:        true,
		UsageLimit:       lo.ToPtr(int64(10)), // 10 requests per day
		UsageResetPeriod: types.ENTITLEMENT_USAGE_RESET_PERIOD_DAILY,
		IsSoftLimit:      false,
		BaseModel:        types.GetDefaultBaseModel(ctx),
	}
	_, err := s.GetStores().EntitlementRepo.Create(ctx, entitlement)
	s.NoError(err)

	// Create test events for different days within the subscription period
	// We need to use different calendar days for daily reset to work properly
	// Day 1: 15 requests (5 over limit) - 2 days ago
	// Day 2: 3 requests (0 over limit) - yesterday
	// Day 3: 12 requests (2 over limit) - today
	eventDates := []time.Time{
		s.testData.now.Add(-48 * time.Hour), // Day 1 - 2 days ago
		s.testData.now.Add(-24 * time.Hour), // Day 2 - yesterday
		s.testData.now,                      // Day 3 - today
	}

	for i, eventDate := range eventDates {
		var eventCount int
		switch i {
		case 0:
			eventCount = 15 // Day 1: 15 requests
		case 1:
			eventCount = 3 // Day 2: 3 requests
		case 2:
			eventCount = 12 // Day 3: 12 requests
		}

		for j := 0; j < eventCount; j++ {
			event := &events.Event{
				ID:                 s.GetUUID(),
				TenantID:           s.testData.subscription.TenantID,
				EventName:          s.testData.meters.apiCalls.EventName,
				ExternalCustomerID: s.testData.customer.ExternalID,
				Timestamp:          eventDate,
				Properties:         map[string]interface{}{},
			}
			s.NoError(s.GetStores().EventRepo.InsertEvent(ctx, event))
		}
	}

	// Create usage data that would normally come from GetUsageBySubscription
	usage := &dto.GetUsageBySubscriptionResponse{
		StartTime: s.testData.subscription.CurrentPeriodStart,
		EndTime:   s.testData.subscription.CurrentPeriodEnd,
		Currency:  s.testData.subscription.Currency,
		Charges: []*dto.SubscriptionUsageByMetersResponse{
			{
				Price:     s.testData.prices.apiCalls,
				Quantity:  30,  // Total usage across all days (15+3+12)
				Amount:    0.6, // $0.6 without entitlement adjustment (30 * 0.02)
				IsOverage: false,
				MeterID:   s.testData.meters.apiCalls.ID,
			},
		},
	}

	// Calculate charges
	result, err := s.service.CalculateUsageCharges(ctx, &dto.CalculateUsageChargesParams{
		Subscription: s.testData.subscription,
		Usage:        usage,
		PeriodStart:  s.testData.subscription.CurrentPeriodStart,
		PeriodEnd:    s.testData.subscription.CurrentPeriodEnd,
	})
	lineItems, totalAmount := result.LineItems, result.TotalAmount

	s.NoError(err)
	s.Len(lineItems, 1, "Should have one line item for daily usage")

	// Expected calculation:
	// Day 1: 15 - 10 = 5 overage
	// Day 2: 3 - 10 = 0 overage (max(0, -7) = 0)
	// Day 3: 12 - 10 = 2 overage
	// Total overage: 5 + 0 + 2 = 7 requests
	// Total cost: 7 * $0.02 = $0.14 (using tiered pricing)
	expectedQuantity := decimal.NewFromInt(7)

	s.True(expectedQuantity.Equal(lineItems[0].Quantity),
		"Expected quantity %s, got %s", expectedQuantity, lineItems[0].Quantity)

	// Check that the amount is calculated correctly
	s.Equal(decimal.NewFromFloat(0.14), totalAmount, "Should have correct total amount for daily overage")

	// Check metadata indicates daily reset
	s.Equal("daily", lineItems[0].Metadata["usage_reset_period"])
}

func (s *BillingServiceSuite) TestCalculateUsageChargesWithBucketedMaxAggregation() {
	ctx := s.GetContext()

	tests := []struct {
		name             string
		setupPrice       func() *price.Price
		bucketValues     []decimal.Decimal // Max values per bucket
		expectedAmount   decimal.Decimal
		expectedQuantity decimal.Decimal
		description      string
	}{
		{
			name: "bucketed_max_flat_fee",
			setupPrice: func() *price.Price {
				return &price.Price{
					ID:                 "price_bucketed_flat",
					Amount:             decimal.NewFromFloat(0.10), // $0.10 per unit
					Currency:           "usd",
					EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
					EntityID:           s.testData.plan.ID,
					Type:               types.PRICE_TYPE_USAGE,
					BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
					BillingPeriodCount: 1,
					BillingModel:       types.BILLING_MODEL_FLAT_FEE,
					BillingCadence:     types.BILLING_CADENCE_RECURRING,
					InvoiceCadence:     types.InvoiceCadenceArrear,
					MeterID:            s.testData.meters.apiCalls.ID,
					BaseModel:          types.GetDefaultBaseModel(ctx),
				}
			},
			bucketValues:     []decimal.Decimal{decimal.NewFromInt(9), decimal.NewFromInt(10)}, // Bucket 1: max(2,5,6,9)=9, Bucket 2: max(10)=10
			expectedAmount:   decimal.NewFromFloat(1.9),                                        // (9 * 0.10) + (10 * 0.10) = $1.90
			expectedQuantity: decimal.NewFromInt(19),                                           // 9 + 10 = 19
			description:      "Flat fee: Bucket1[2,5,6,9]→max=9, Bucket2[10]→max=10, Total: 9*$0.10 + 10*$0.10 = $1.90",
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			// Clear stores for clean test
			s.BaseServiceTestSuite.ClearStores()
			s.setupTestData()

			// Create bucketed max meter
			bucketedMaxMeter := &meter.Meter{
				ID:        "meter_bucketed_max",
				Name:      "Bucketed Max Meter",
				EventName: "bucketed_event",
				Aggregation: meter.Aggregation{
					Type:       types.AggregationMax,
					Field:      "value",
					BucketSize: "minute", // Minute-level buckets
				},
				BaseModel: types.GetDefaultBaseModel(ctx),
			}
			s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, bucketedMaxMeter))

			// Create price with specific billing model
			testPrice := tt.setupPrice()
			testPrice.MeterID = bucketedMaxMeter.ID
			s.NoError(s.GetStores().PriceRepo.Create(ctx, testPrice))

			// Create subscription line item for this price
			lineItem := &subscription.SubscriptionLineItem{
				ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
				SubscriptionID:   s.testData.subscription.ID,
				CustomerID:       s.testData.subscription.CustomerID,
				EntityID:         s.testData.plan.ID,
				EntityType:       types.SubscriptionLineItemEntityTypePlan,
				PlanDisplayName:  s.testData.plan.Name,
				PriceID:          testPrice.ID,
				PriceType:        testPrice.Type,
				MeterID:          bucketedMaxMeter.ID,
				MeterDisplayName: bucketedMaxMeter.Name,
				DisplayName:      "Bucketed Max Test",
				Quantity:         decimal.Zero,
				Currency:         s.testData.subscription.Currency,
				BillingPeriod:    s.testData.subscription.BillingPeriod,
				InvoiceCadence:   types.InvoiceCadenceArrear,
				StartDate:        s.testData.subscription.StartDate,
				BaseModel:        types.GetDefaultBaseModel(ctx),
			}

			// Update subscription with new line item - save to repository
			s.testData.subscription.LineItems = append(s.testData.subscription.LineItems, lineItem)
			s.NoError(s.GetStores().SubscriptionRepo.Update(ctx, s.testData.subscription))

			// Insert events into the event store so GetUsageByMeter returns bucketed results.
			// Each bucket value gets events in a separate minute bucket.
			baseTime := s.testData.subscription.CurrentPeriodStart.Add(time.Hour)
			for i, bucketMax := range tt.bucketValues {
				s.NoError(s.GetStores().EventRepo.InsertEvent(ctx, &events.Event{
					ID:                 fmt.Sprintf("evt_bucketed_%s_%d", tt.name, i),
					TenantID:           types.GetTenantID(ctx),
					EnvironmentID:      types.GetEnvironmentID(ctx),
					EventName:          "bucketed_event",
					ExternalCustomerID: s.testData.customer.ExternalID,
					Timestamp:          baseTime.Add(time.Duration(i) * time.Minute),
					Properties: map[string]interface{}{
						"value": bucketMax.InexactFloat64(),
					},
				}))
			}

			// Create a copy of the subscription with the updated line items for CalculateUsageCharges
			subscriptionWithLineItems := *s.testData.subscription
			subscriptionWithLineItems.LineItems = make([]*subscription.SubscriptionLineItem, len(s.testData.subscription.LineItems))
			copy(subscriptionWithLineItems.LineItems, s.testData.subscription.LineItems)

			// Create mock usage data with bucketed results
			usage := &dto.GetUsageBySubscriptionResponse{
				StartTime: s.testData.subscription.CurrentPeriodStart,
				EndTime:   s.testData.subscription.CurrentPeriodEnd,
				Currency:  s.testData.subscription.Currency,
				Charges: []*dto.SubscriptionUsageByMetersResponse{
					{
						Price:     testPrice,
						Quantity:  tt.expectedQuantity.InexactFloat64(), // Sum of bucket values
						Amount:    tt.expectedAmount.InexactFloat64(),   // Will be recalculated
						IsOverage: false,
						MeterID:   bucketedMaxMeter.ID,
					},
				},
			}

			// Calculate charges
			result, err := s.service.CalculateUsageCharges(ctx, &dto.CalculateUsageChargesParams{
				Subscription: &subscriptionWithLineItems,
				Usage:        usage,
				PeriodStart:  subscriptionWithLineItems.CurrentPeriodStart,
				PeriodEnd:    subscriptionWithLineItems.CurrentPeriodEnd,
			})
			lineItems, totalAmount := result.LineItems, result.TotalAmount

			s.NoError(err, "Should not error for %s", tt.name)
			s.Len(lineItems, 1, "Should have one line item for %s", tt.name)

			s.True(tt.expectedAmount.Equal(totalAmount),
				"Expected amount %s, got %s for %s", tt.expectedAmount, totalAmount, tt.name)

			s.True(tt.expectedQuantity.Equal(lineItems[0].Quantity),
				"Expected quantity %s, got %s for %s", tt.expectedQuantity, lineItems[0].Quantity, tt.name)

			s.T().Logf("✅ %s: %s", tt.name, tt.description)
			s.T().Logf("   Bucket values: %v", tt.bucketValues)
			s.T().Logf("   Expected: Quantity=%s, Amount=%s", tt.expectedQuantity, tt.expectedAmount)
			s.T().Logf("   Actual:   Quantity=%s, Amount=%s", lineItems[0].Quantity, totalAmount)
		})
	}
}

func (s *BillingServiceSuite) TestCalculateMeterUsageCharges_SkipsInactiveLineItemWithSamePriceID() {
	// When two subscription line items share the same price_id (one active, one inactive),
	// usage.Charges may include a row for the inactive line item. CalculateMeterUsageCharges
	// must match by SubscriptionLineItemID and skip charges for inactive line items.
	ctx := s.GetContext()
	s.setupTestData()

	// Subscription has one active usage line item (API calls)
	apiCallsLineItem := s.testData.subscription.LineItems[1]
	s.Require().Equal(s.testData.prices.apiCalls.ID, apiCallsLineItem.PriceID)

	// Simulate usage from feature_usage for an INACTIVE line item (same price_id, different sub_line_item_id)
	// That inactive line item is NOT in sub.LineItems, so the charge should be skipped
	inactiveLineItemID := "sub_li_inactive_999" // Not in sub.LineItems

	usage := &dto.GetUsageBySubscriptionResponse{
		StartTime: s.testData.subscription.CurrentPeriodStart,
		EndTime:   s.testData.subscription.CurrentPeriodEnd,
		Currency:  s.testData.subscription.Currency,
		Charges: []*dto.SubscriptionUsageByMetersResponse{
			{
				SubscriptionLineItemID: inactiveLineItemID,
				Price:                  s.testData.prices.apiCalls,
				Quantity:               500,
				Amount:                 10,
				IsOverage:              false,
			},
		},
	}

	lineItems, totalAmount, err := s.service.CalculateMeterUsageCharges(ctx, s.testData.subscription, usage,
		s.testData.subscription.CurrentPeriodStart,
		s.testData.subscription.CurrentPeriodEnd,
		types.UsageSourceInvoiceCreation,
		nil,
	)

	s.NoError(err)
	s.Empty(lineItems, "Should have no invoice line items: charge was for inactive line item, not in invoiced set")
	s.True(totalAmount.IsZero(), "Total should be zero: no charges should be attributed to active line items")
}

func (s *BillingServiceSuite) TestCalculateMeterUsageCharges_ItemLevelCommitmentAppliedOnceWhenChargeIsSplit() {
	// A line item can carry its own (flat, non-windowed) commitment independent of the
	// subscription-level overage split. When the subscription-level split ALSO fires for
	// this same line item (producing a normal charge + an overage charge sharing one
	// SubscriptionLineItemID), the item's own commitment floor must be enforced ONCE for
	// the line item — not once per charge — otherwise a true-up floor gets applied twice.
	ctx := s.GetContext()
	s.setupTestData()

	itemCommitmentAmount := decimal.NewFromInt(5)
	itemOverageFactor := decimal.NewFromFloat(1.2)
	li := &subscription.SubscriptionLineItem{
		ID:                      "sub_li_item_commit_split",
		SubscriptionID:          s.testData.subscription.ID,
		CustomerID:              s.testData.subscription.CustomerID,
		EntityID:                s.testData.plan.ID,
		EntityType:              types.SubscriptionLineItemEntityTypePlan,
		PlanDisplayName:         s.testData.plan.Name,
		PriceID:                 s.testData.prices.apiCalls.ID,
		PriceType:               types.PRICE_TYPE_USAGE,
		MeterID:                 s.testData.meters.apiCalls.ID,
		MeterDisplayName:        s.testData.meters.apiCalls.Name,
		DisplayName:             "Item-Level Commitment Usage",
		Quantity:                decimal.Zero,
		Currency:                s.testData.subscription.Currency,
		BillingPeriod:           s.testData.subscription.BillingPeriod,
		InvoiceCadence:          types.InvoiceCadenceArrear,
		StartDate:               s.testData.subscription.StartDate,
		CommitmentType:          types.COMMITMENT_TYPE_AMOUNT,
		CommitmentAmount:        &itemCommitmentAmount,
		CommitmentOverageFactor: &itemOverageFactor,
		CommitmentTrueUpEnabled: true, // usage below commitment → floor charge up to the commitment amount
		CommitmentWindowed:      false,
		BaseModel:               types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	subCopy := *s.testData.subscription
	subCopy.LineItems = []*subscription.SubscriptionLineItem{li}

	usage := &dto.GetUsageBySubscriptionResponse{
		StartTime: subCopy.CurrentPeriodStart,
		EndTime:   subCopy.CurrentPeriodEnd,
		Currency:  subCopy.Currency,
		Charges: []*dto.SubscriptionUsageByMetersResponse{
			// Both charges are individually below the $5 item commitment, so the true-up
			// floor would fire on EACH of them if applied per-charge instead of per-item.
			{SubscriptionLineItemID: li.ID, Price: s.testData.prices.apiCalls, Quantity: 150, Amount: 3, IsOverage: false},
			{SubscriptionLineItemID: li.ID, Price: s.testData.prices.apiCalls, Quantity: 200, Amount: 4, IsOverage: true, OverageFactor: 2},
		},
	}

	lineItems, totalAmount, err := s.service.CalculateMeterUsageCharges(ctx, &subCopy, usage,
		subCopy.CurrentPeriodStart, subCopy.CurrentPeriodEnd, types.UsageSourceInvoiceCreation,
		nil,
	)

	s.NoError(err)
	s.Len(lineItems, 2, "Should still have one line item for the normal slab and one for the overage slab")
	// Correct: normal charge ($3) floors up to the $5 item commitment (true-up); the
	// overage charge ($4) passes through unmodified by the item-level commitment —
	// total = 5 + 4 = 9. Buggy (per-charge double-application): both charges
	// independently floor to $5 → total = 10.
	s.True(totalAmount.Equal(decimal.NewFromInt(9)),
		"item-level commitment must apply once per line item, not once per charge: expected 9, got %s", totalAmount)
}

func (s *BillingServiceSuite) TestCalculateMeterUsageCharges_WindowedTrueUp_UsesElapsedTimeOnly() {
	ctx := s.GetContext()
	s.setupTestData()

	now := time.Now().UTC()
	periodStart := now.Add(-48 * time.Hour)
	periodEnd := now.Add(72 * time.Hour)

	windowedMeter := &meter.Meter{
		ID:        "meter_windowed_sum_day",
		Name:      "Windowed Sum Day",
		EventName: "windowed_sum_day",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationSum,
			Field:      "units",
			BucketSize: types.WindowSizeDay,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, windowedMeter))

	commitmentQty := decimal.NewFromInt(1)
	overageFactor := decimal.NewFromInt(2)
	windowedLineItem := &subscription.SubscriptionLineItem{
		ID:                      "sub_li_windowed_trueup_elapsed",
		SubscriptionID:          s.testData.subscription.ID,
		CustomerID:              s.testData.subscription.CustomerID,
		EntityID:                s.testData.plan.ID,
		EntityType:              types.SubscriptionLineItemEntityTypePlan,
		PlanDisplayName:         s.testData.plan.Name,
		PriceID:                 s.testData.prices.apiCalls.ID,
		PriceType:               types.PRICE_TYPE_USAGE,
		MeterID:                 windowedMeter.ID,
		MeterDisplayName:        windowedMeter.Name,
		DisplayName:             "Windowed Commitment Usage",
		Quantity:                decimal.Zero,
		Currency:                s.testData.subscription.Currency,
		BillingPeriod:           s.testData.subscription.BillingPeriod,
		InvoiceCadence:          types.InvoiceCadenceArrear,
		StartDate:               s.testData.subscription.StartDate,
		CommitmentType:          types.COMMITMENT_TYPE_QUANTITY,
		CommitmentQuantity:      &commitmentQty,
		CommitmentOverageFactor: &overageFactor,
		CommitmentTrueUpEnabled: true,
		CommitmentWindowed:      true,
		BaseModel:               types.GetDefaultBaseModel(ctx),
	}

	subCopy := *s.testData.subscription
	subCopy.CurrentPeriodStart = periodStart
	subCopy.CurrentPeriodEnd = periodEnd
	subCopy.LineItems = []*subscription.SubscriptionLineItem{windowedLineItem}

	usage := &dto.GetUsageBySubscriptionResponse{
		StartTime: periodStart,
		EndTime:   periodEnd,
		Currency:  subCopy.Currency,
		Charges: []*dto.SubscriptionUsageByMetersResponse{
			{
				SubscriptionLineItemID: windowedLineItem.ID,
				Price:                  s.testData.prices.apiCalls,
				Quantity:               0,
				Amount:                 0,
				IsOverage:              false,
			},
		},
	}

	lineItems, totalAmount, err := s.service.CalculateMeterUsageCharges(ctx, &subCopy, usage,
		periodStart, periodEnd, types.UsageSourceInvoiceCreation,
		nil,
	)
	s.NoError(err)
	s.Len(lineItems, 1)

	lineStart := windowedLineItem.GetPeriodStart(periodStart)
	lineEnd := windowedLineItem.GetPeriodEnd(periodEnd)
	effectiveEnd := now.In(lineStart.Location())
	if effectiveEnd.Before(lineStart) {
		effectiveEnd = lineStart
	}
	if effectiveEnd.After(lineEnd) {
		effectiveEnd = lineEnd
	}

	elapsedBuckets := generateBucketStarts(lineStart, effectiveEnd, windowedMeter.Aggregation.BucketSize, &subCopy.BillingAnchor)
	fullPeriodBuckets := generateBucketStarts(lineStart, lineEnd, windowedMeter.Aggregation.BucketSize, &subCopy.BillingAnchor)
	s.Less(len(elapsedBuckets), len(fullPeriodBuckets), "test setup requires in-progress period with future buckets")

	priceService := NewPriceService(s.service.(*billingService).ServiceParams)
	perWindowCommitment := priceService.CalculateCost(ctx, s.testData.prices.apiCalls, commitmentQty)
	expectedTotal := perWindowCommitment.Mul(decimal.NewFromInt(int64(len(elapsedBuckets))))
	fullPeriodTotal := perWindowCommitment.Mul(decimal.NewFromInt(int64(len(fullPeriodBuckets))))

	s.True(totalAmount.Equal(expectedTotal), "expected elapsed-window true-up %s, got %s", expectedTotal, totalAmount)
	s.True(lineItems[0].Amount.Equal(expectedTotal), "line item amount should match elapsed-window commitment total")
	s.True(totalAmount.LessThan(fullPeriodTotal), "amount should not project full-period commitment")
}

func (s *BillingServiceSuite) TestCalculateMeterUsageCharges_DeferredCommitment_DoesNotChargeUntilStart() {
	ctx := s.GetContext()
	s.setupTestData()

	now := time.Now().UTC()
	periodStart := now.Add(-48 * time.Hour)
	periodEnd := now.Add(20 * 24 * time.Hour)
	futureStart := now.Add(13 * 24 * time.Hour)

	flatPrice := &price.Price{
		ID:                 "price_deferred_commitment_flat",
		Amount:             decimal.RequireFromString("12.50"),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           s.testData.plan.ID,
		Type:               types.PRICE_TYPE_USAGE,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		MeterID:            s.testData.meters.apiCalls.ID,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, flatPrice))

	commitmentQty := decimal.NewFromInt(30)
	overageFactor := decimal.NewFromInt(1)

	newDeferredItem := func(id string, start, end time.Time, windowed bool) *subscription.SubscriptionLineItem {
		return &subscription.SubscriptionLineItem{
			ID:                      id,
			SubscriptionID:          s.testData.subscription.ID,
			CustomerID:              s.testData.subscription.CustomerID,
			EntityID:                s.testData.plan.ID,
			EntityType:              types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:         s.testData.plan.Name,
			PriceID:                 flatPrice.ID,
			PriceType:               types.PRICE_TYPE_USAGE,
			MeterID:                 s.testData.meters.apiCalls.ID,
			MeterDisplayName:        s.testData.meters.apiCalls.Name,
			DisplayName:             "Deferred commitment",
			Quantity:                decimal.Zero,
			Currency:                s.testData.subscription.Currency,
			BillingPeriod:           s.testData.subscription.BillingPeriod,
			InvoiceCadence:          types.InvoiceCadenceArrear,
			StartDate:               start,
			EndDate:                 end,
			CommitmentType:          types.COMMITMENT_TYPE_QUANTITY,
			CommitmentQuantity:      &commitmentQty,
			CommitmentOverageFactor: &overageFactor,
			CommitmentTrueUpEnabled: true,
			CommitmentWindowed:      windowed,
			BaseModel:               types.GetDefaultBaseModel(ctx),
		}
	}

	tests := []struct {
		name     string
		item     *subscription.SubscriptionLineItem
		wantZero bool
	}{
		{
			name:     "future_start_non_windowed",
			item:     newDeferredItem("sub_li_deferred_flat", futureStart, time.Time{}, false),
			wantZero: true,
		},
		{
			name:     "future_start_windowed",
			item:     newDeferredItem("sub_li_deferred_windowed", futureStart, time.Time{}, true),
			wantZero: true,
		},
		{
			name:     "already_started_non_windowed_still_charges",
			item:     newDeferredItem("sub_li_active_commitment", s.testData.subscription.StartDate, time.Time{}, false),
			wantZero: false,
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			subCopy := *s.testData.subscription
			subCopy.CurrentPeriodStart = periodStart
			subCopy.CurrentPeriodEnd = periodEnd
			subCopy.LineItems = []*subscription.SubscriptionLineItem{tt.item}

			usage := &dto.GetUsageBySubscriptionResponse{
				StartTime: periodStart,
				EndTime:   periodEnd,
				Currency:  subCopy.Currency,
				Charges: []*dto.SubscriptionUsageByMetersResponse{
					{
						SubscriptionLineItemID: tt.item.ID,
						Price:                  flatPrice,
						Quantity:               0,
						Amount:                 0,
						IsOverage:              false,
					},
				},
			}

			lineItems, totalAmount, err := s.service.CalculateMeterUsageCharges(ctx, &subCopy, usage,
				periodStart, periodEnd, types.UsageSourceWallet,
				nil,
			)
			s.NoError(err)
			if tt.wantZero {
				s.True(totalAmount.IsZero(), "deferred/zero-length commitment must not affect balance, got %s", totalAmount)
				s.Empty(lineItems)
				return
			}
			expected := flatPrice.Amount.Mul(commitmentQty)
			s.True(totalAmount.Equal(expected), "active commitment should true-up to %s, got %s", expected, totalAmount)
			s.Len(lineItems, 1)
		})
	}
}

func (s *BillingServiceSuite) TestCalculateMeterUsageCharges_CumulativeCommitment() {
	// Monthly subscription with annual commitment ($60), overage factor 2x
	ctx := s.GetContext()
	s.setupTestData()
	s.invoiceRepo.Clear()

	commitmentAmount := decimal.NewFromInt(60)
	overageFactor := decimal.NewFromInt(2)
	commitmentDuration := types.BILLING_PERIOD_ANNUAL

	sub := *s.testData.subscription
	sub.CommitmentAmount = &commitmentAmount
	sub.OverageFactor = &overageFactor
	sub.CommitmentDuration = &commitmentDuration
	sub.EnableTrueUp = false
	// Use fixed period for deterministic commitment bounds
	sub.StartDate = time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	sub.CurrentPeriodStart = time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	sub.CurrentPeriodEnd = time.Date(2025, 4, 1, 0, 0, 0, 0, time.UTC)
	sub.BillingAnchor = sub.CurrentPeriodEnd

	// Realign the copied line items' StartDate to the overridden sub.StartDate.
	// setupTestData built them with StartDate = now - 30d, which is AFTER the
	// 2025 periods we've mocked here — that would cause the meter-usage
	// emit path to skip the items entirely (item inactive during the invoice
	// window). Copy each item, then repoint StartDate, so we don't mutate
	// shared testData.
	fixedCopy := *sub.LineItems[0]
	fixedCopy.StartDate = sub.StartDate
	usageCopy := *sub.LineItems[1]
	usageCopy.StartDate = sub.StartDate
	sub.LineItems = []*subscription.SubscriptionLineItem{&fixedCopy, &usageCopy} // Fixed + API Calls (default)
	apiCallsLineItem := &usageCopy

	// Second usage line item for multi-line-item test
	featureBLineItem := &subscription.SubscriptionLineItem{
		ID:               "sub_li_cumulative_feature_b",
		SubscriptionID:   sub.ID,
		CustomerID:       sub.CustomerID,
		EntityID:         sub.PlanID,
		EntityType:       types.SubscriptionLineItemEntityTypePlan,
		PlanDisplayName:  s.testData.plan.Name,
		PriceID:          s.testData.prices.apiCalls.ID,
		PriceType:        types.PRICE_TYPE_USAGE,
		MeterID:          s.testData.meters.apiCalls.ID,
		MeterDisplayName: s.testData.meters.apiCalls.Name,
		DisplayName:      "Feature B",
		Quantity:         decimal.Zero,
		Currency:         sub.Currency,
		BillingPeriod:    sub.BillingPeriod,
		InvoiceCadence:   types.InvoiceCadenceArrear,
		StartDate:        sub.StartDate,
		BaseModel:        types.GetDefaultBaseModel(ctx),
	}

	tests := []struct {
		name                string
		priorInvoices       []*invoice.Invoice
		currentUsageBase    float64
		customCharges       []*dto.SubscriptionUsageByMetersResponse
		customLineItems     []*subscription.SubscriptionLineItem
		expectedTotal       decimal.Decimal
		expectedOverageLine decimal.Decimal
		expectedAllocation  map[string]decimal.Decimal
	}{
		{
			// Case 1: Invoice 1 $30, Invoice 2 $20, Current $12 → prior base 50, current 12, total 62 → $2 overage → $4 overage charge
			name: "case1_simple_cumulative",
			priorInvoices: []*invoice.Invoice{
				{
					ID:             "inv_1",
					CustomerID:     sub.CustomerID,
					SubscriptionID: lo.ToPtr(sub.ID),
					InvoiceType:    types.InvoiceTypeSubscription,
					InvoiceStatus:  types.InvoiceStatusFinalized,
					PaymentStatus:  types.PaymentStatusPending,
					Currency:       "usd",
					AmountDue:      decimal.NewFromInt(30),
					PeriodStart:    lo.ToPtr(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)),
					PeriodEnd:      lo.ToPtr(time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)),
					BaseModel:      types.GetDefaultBaseModel(ctx),
					LineItems: []*invoice.InvoiceLineItem{
						{
							ID:             "li_1",
							InvoiceID:      "inv_1",
							CustomerID:     sub.CustomerID,
							SubscriptionID: lo.ToPtr(sub.ID),
							PriceID:        lo.ToPtr(s.testData.prices.apiCalls.ID),
							PriceType:      lo.ToPtr(string(types.PRICE_TYPE_USAGE)),
							Amount:         decimal.NewFromInt(30),
							Currency:       "usd",
							PeriodStart:    lo.ToPtr(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)),
							PeriodEnd:      lo.ToPtr(time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)),
							BaseModel:      types.GetDefaultBaseModel(ctx),
						},
					},
				},
				{
					ID:             "inv_2",
					CustomerID:     sub.CustomerID,
					SubscriptionID: lo.ToPtr(sub.ID),
					InvoiceType:    types.InvoiceTypeSubscription,
					InvoiceStatus:  types.InvoiceStatusFinalized,
					PaymentStatus:  types.PaymentStatusPending,
					Currency:       "usd",
					AmountDue:      decimal.NewFromInt(20),
					PeriodStart:    lo.ToPtr(time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)),
					PeriodEnd:      lo.ToPtr(time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)),
					BaseModel:      types.GetDefaultBaseModel(ctx),
					LineItems: []*invoice.InvoiceLineItem{
						{
							ID:             "li_2",
							InvoiceID:      "inv_2",
							CustomerID:     sub.CustomerID,
							SubscriptionID: lo.ToPtr(sub.ID),
							PriceID:        lo.ToPtr(s.testData.prices.apiCalls.ID),
							PriceType:      lo.ToPtr(string(types.PRICE_TYPE_USAGE)),
							Amount:         decimal.NewFromInt(20),
							Currency:       "usd",
							PeriodStart:    lo.ToPtr(time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)),
							PeriodEnd:      lo.ToPtr(time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)),
							BaseModel:      types.GetDefaultBaseModel(ctx),
						},
					},
				},
			},
			currentUsageBase:    12,
			expectedTotal:       decimal.NewFromInt(14), // 10 within + 4 overage
			expectedOverageLine: decimal.NewFromInt(4),
		},
		{
			// Same scenario as case1 (prior base 50, commitment 60, overage factor 2), but this
			// period's usage arrives PRE-SPLIT into a normal charge ($8) and an overage charge
			// ($8 at 2x, i.e. base-equivalent $4) for the SAME line item — exactly what
			// GetMeterUsageBySubscription produces when the per-period split fires. Combined
			// base-equivalent is 8+4=12, identical to case1's single currentUsageBase=12, so the
			// expected result must be identical: this pins that splitting one line item's usage
			// into two charges does NOT double-count its contribution to totalCurrentBase.
			name: "case1_equivalent_but_pre_split_into_normal_and_overage_charges",
			priorInvoices: []*invoice.Invoice{
				{
					ID:             "inv_1",
					CustomerID:     sub.CustomerID,
					SubscriptionID: lo.ToPtr(sub.ID),
					InvoiceType:    types.InvoiceTypeSubscription,
					InvoiceStatus:  types.InvoiceStatusFinalized,
					PaymentStatus:  types.PaymentStatusPending,
					Currency:       "usd",
					AmountDue:      decimal.NewFromInt(30),
					PeriodStart:    lo.ToPtr(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)),
					PeriodEnd:      lo.ToPtr(time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)),
					BaseModel:      types.GetDefaultBaseModel(ctx),
					LineItems: []*invoice.InvoiceLineItem{
						{
							ID:             "li_split_1",
							InvoiceID:      "inv_1",
							CustomerID:     sub.CustomerID,
							SubscriptionID: lo.ToPtr(sub.ID),
							PriceID:        lo.ToPtr(s.testData.prices.apiCalls.ID),
							PriceType:      lo.ToPtr(string(types.PRICE_TYPE_USAGE)),
							Amount:         decimal.NewFromInt(30),
							Currency:       "usd",
							PeriodStart:    lo.ToPtr(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)),
							PeriodEnd:      lo.ToPtr(time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)),
							BaseModel:      types.GetDefaultBaseModel(ctx),
						},
					},
				},
				{
					ID:             "inv_2",
					CustomerID:     sub.CustomerID,
					SubscriptionID: lo.ToPtr(sub.ID),
					InvoiceType:    types.InvoiceTypeSubscription,
					InvoiceStatus:  types.InvoiceStatusFinalized,
					PaymentStatus:  types.PaymentStatusPending,
					Currency:       "usd",
					AmountDue:      decimal.NewFromInt(20),
					PeriodStart:    lo.ToPtr(time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)),
					PeriodEnd:      lo.ToPtr(time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)),
					BaseModel:      types.GetDefaultBaseModel(ctx),
					LineItems: []*invoice.InvoiceLineItem{
						{
							ID:             "li_split_2",
							InvoiceID:      "inv_2",
							CustomerID:     sub.CustomerID,
							SubscriptionID: lo.ToPtr(sub.ID),
							PriceID:        lo.ToPtr(s.testData.prices.apiCalls.ID),
							PriceType:      lo.ToPtr(string(types.PRICE_TYPE_USAGE)),
							Amount:         decimal.NewFromInt(20),
							Currency:       "usd",
							PeriodStart:    lo.ToPtr(time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)),
							PeriodEnd:      lo.ToPtr(time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)),
							BaseModel:      types.GetDefaultBaseModel(ctx),
						},
					},
				},
			},
			customCharges: []*dto.SubscriptionUsageByMetersResponse{
				{SubscriptionLineItemID: apiCallsLineItem.ID, Price: s.testData.prices.apiCalls, Quantity: 400, Amount: 8, IsOverage: false, OverageFactor: 2},
				{SubscriptionLineItemID: apiCallsLineItem.ID, Price: s.testData.prices.apiCalls, Quantity: 200, Amount: 8, IsOverage: true, OverageFactor: 2},
			},
			expectedTotal:       decimal.NewFromInt(14), // Must match case1 exactly: 10 within + 4 overage
			expectedOverageLine: decimal.NewFromInt(4),
		},
		{
			// Case 2: Invoice 1 $30, Invoice 2 $40 (with $10 overage → $20 charged), Current $12 → prior base 70, all $12 overage → $24
			name: "case2_previous_overage_invoiced",
			priorInvoices: []*invoice.Invoice{
				{
					ID:             "inv_1",
					CustomerID:     sub.CustomerID,
					SubscriptionID: lo.ToPtr(sub.ID),
					InvoiceType:    types.InvoiceTypeSubscription,
					InvoiceStatus:  types.InvoiceStatusFinalized,
					PaymentStatus:  types.PaymentStatusPending,
					Currency:       "usd",
					AmountDue:      decimal.NewFromInt(30),
					PeriodStart:    lo.ToPtr(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)),
					PeriodEnd:      lo.ToPtr(time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)),
					BaseModel:      types.GetDefaultBaseModel(ctx),
					LineItems: []*invoice.InvoiceLineItem{
						{
							ID:             "li_1",
							InvoiceID:      "inv_1",
							CustomerID:     sub.CustomerID,
							SubscriptionID: lo.ToPtr(sub.ID),
							PriceID:        lo.ToPtr(s.testData.prices.apiCalls.ID),
							PriceType:      lo.ToPtr(string(types.PRICE_TYPE_USAGE)),
							Amount:         decimal.NewFromInt(30),
							Currency:       "usd",
							PeriodStart:    lo.ToPtr(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)),
							PeriodEnd:      lo.ToPtr(time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)),
							BaseModel:      types.GetDefaultBaseModel(ctx),
						},
					},
				},
				{
					ID:             "inv_2",
					CustomerID:     sub.CustomerID,
					SubscriptionID: lo.ToPtr(sub.ID),
					InvoiceType:    types.InvoiceTypeSubscription,
					InvoiceStatus:  types.InvoiceStatusFinalized,
					PaymentStatus:  types.PaymentStatusPending,
					Currency:       "usd",
					AmountDue:      decimal.NewFromInt(50), // 30 within + 20 overage
					PeriodStart:    lo.ToPtr(time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)),
					PeriodEnd:      lo.ToPtr(time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)),
					BaseModel:      types.GetDefaultBaseModel(ctx),
					LineItems: []*invoice.InvoiceLineItem{
						{
							ID:             "li_2a",
							InvoiceID:      "inv_2",
							CustomerID:     sub.CustomerID,
							SubscriptionID: lo.ToPtr(sub.ID),
							PriceID:        lo.ToPtr(s.testData.prices.apiCalls.ID),
							PriceType:      lo.ToPtr(string(types.PRICE_TYPE_USAGE)),
							Amount:         decimal.NewFromInt(30),
							Currency:       "usd",
							PeriodStart:    lo.ToPtr(time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)),
							PeriodEnd:      lo.ToPtr(time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)),
							BaseModel:      types.GetDefaultBaseModel(ctx),
						},
						{
							ID:             "li_2b",
							InvoiceID:      "inv_2",
							CustomerID:     sub.CustomerID,
							SubscriptionID: lo.ToPtr(sub.ID),
							PriceID:        lo.ToPtr(s.testData.prices.apiCalls.ID),
							PriceType:      lo.ToPtr(string(types.PRICE_TYPE_USAGE)),
							Amount:         decimal.NewFromInt(20),
							Currency:       "usd",
							Metadata:       types.Metadata{"is_overage": "true"},
							PeriodStart:    lo.ToPtr(time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)),
							PeriodEnd:      lo.ToPtr(time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)),
							BaseModel:      types.GetDefaultBaseModel(ctx),
						},
					},
				},
			},
			currentUsageBase:    12,
			expectedTotal:       decimal.NewFromInt(24), // all overage
			expectedOverageLine: decimal.NewFromInt(24),
		},
		{
			// First period: no prior invoices → use existing per-period logic (no cumulative)
			name:                "first_period_no_prior_invoices",
			priorInvoices:       nil,
			currentUsageBase:    12,
			expectedTotal:       decimal.NewFromInt(12), // no commitment in per-period when no prior
			expectedOverageLine: decimal.Zero,
		},
		{
			// Multiple line items: Feature A (API Calls) $5 + Feature B $7 = $12. Prior $50, commitment $60.
			// commitment_remaining=10, within=10, overage_base=2, overage_charge=$4.
			// Proportional allocation: A (5/12)*10≈$4.17, B (7/12)*10≈$5.83, one overage line $4
			name: "multiple_line_items_proportional_allocation",
			priorInvoices: []*invoice.Invoice{
				{
					ID:             "inv_m1",
					CustomerID:     sub.CustomerID,
					SubscriptionID: lo.ToPtr(sub.ID),
					InvoiceType:    types.InvoiceTypeSubscription,
					InvoiceStatus:  types.InvoiceStatusFinalized,
					PaymentStatus:  types.PaymentStatusPending,
					Currency:       "usd",
					AmountDue:      decimal.NewFromInt(30),
					PeriodStart:    lo.ToPtr(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)),
					PeriodEnd:      lo.ToPtr(time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)),
					BaseModel:      types.GetDefaultBaseModel(ctx),
					LineItems: []*invoice.InvoiceLineItem{
						{ID: "li_m1", InvoiceID: "inv_m1", CustomerID: sub.CustomerID, SubscriptionID: lo.ToPtr(sub.ID), PriceID: lo.ToPtr(s.testData.prices.apiCalls.ID), PriceType: lo.ToPtr(string(types.PRICE_TYPE_USAGE)), Amount: decimal.NewFromInt(30), Currency: "usd", PeriodStart: lo.ToPtr(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)), PeriodEnd: lo.ToPtr(time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)), BaseModel: types.GetDefaultBaseModel(ctx)},
					},
				},
				{
					ID:             "inv_m2",
					CustomerID:     sub.CustomerID,
					SubscriptionID: lo.ToPtr(sub.ID),
					InvoiceType:    types.InvoiceTypeSubscription,
					InvoiceStatus:  types.InvoiceStatusFinalized,
					PaymentStatus:  types.PaymentStatusPending,
					Currency:       "usd",
					AmountDue:      decimal.NewFromInt(20),
					PeriodStart:    lo.ToPtr(time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)),
					PeriodEnd:      lo.ToPtr(time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)),
					BaseModel:      types.GetDefaultBaseModel(ctx),
					LineItems: []*invoice.InvoiceLineItem{
						{ID: "li_m2", InvoiceID: "inv_m2", CustomerID: sub.CustomerID, SubscriptionID: lo.ToPtr(sub.ID), PriceID: lo.ToPtr(s.testData.prices.apiCalls.ID), PriceType: lo.ToPtr(string(types.PRICE_TYPE_USAGE)), Amount: decimal.NewFromInt(20), Currency: "usd", PeriodStart: lo.ToPtr(time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)), PeriodEnd: lo.ToPtr(time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)), BaseModel: types.GetDefaultBaseModel(ctx)},
					},
				},
			},
			currentUsageBase: 0,
			customCharges: []*dto.SubscriptionUsageByMetersResponse{
				// 250 units * $0.02 = $5, 350 units * $0.02 = $7 (apiCalls tier 0-1000)
				{SubscriptionLineItemID: apiCallsLineItem.ID, Price: s.testData.prices.apiCalls, Quantity: 250, Amount: 5, IsOverage: false, OverageFactor: 2},
				{SubscriptionLineItemID: featureBLineItem.ID, Price: s.testData.prices.apiCalls, Quantity: 350, Amount: 7, IsOverage: false, OverageFactor: 2},
			},
			customLineItems:     []*subscription.SubscriptionLineItem{sub.LineItems[0], apiCallsLineItem, featureBLineItem},
			expectedTotal:       decimal.NewFromInt(14),
			expectedOverageLine: decimal.NewFromInt(4),
			expectedAllocation: map[string]decimal.Decimal{
				"API Calls": decimal.NewFromFloat(4.17),
				"Feature B": decimal.NewFromFloat(5.83),
			},
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.invoiceRepo.Clear()
			for _, inv := range tt.priorInvoices {
				s.NoError(s.GetStores().InvoiceRepo.CreateWithLineItems(ctx, inv))
			}

			charges := tt.customCharges
			if len(charges) == 0 {
				charges = []*dto.SubscriptionUsageByMetersResponse{
					{
						SubscriptionLineItemID: apiCallsLineItem.ID,
						Price:                  s.testData.prices.apiCalls,
						Quantity:               600, // arbitrary, amount drives the charge
						Amount:                 tt.currentUsageBase,
						IsOverage:              false,
						OverageFactor:          2,
					},
				}
			}

			usage := &dto.GetUsageBySubscriptionResponse{
				StartTime: sub.CurrentPeriodStart,
				EndTime:   sub.CurrentPeriodEnd,
				Currency:  sub.Currency,
				Charges:   charges,
			}

			subToUse := &sub
			if len(tt.customLineItems) > 0 {
				subCopy := sub
				subCopy.LineItems = tt.customLineItems
				subToUse = &subCopy
			}

			lineItems, totalAmount, err := s.service.CalculateMeterUsageCharges(ctx, subToUse, usage,
				sub.CurrentPeriodStart, sub.CurrentPeriodEnd,
				types.UsageSourceInvoiceCreation,
				nil,
			)

			s.NoError(err)
			s.True(totalAmount.Equal(tt.expectedTotal), "expected total %s, got %s", tt.expectedTotal.String(), totalAmount.String())

			if tt.expectedOverageLine.GreaterThan(decimal.Zero) {
				var overageAmount decimal.Decimal
				for _, li := range lineItems {
					if li.Metadata != nil && li.Metadata["is_overage"] == "true" {
						overageAmount = overageAmount.Add(li.Amount)
					}
				}
				s.True(overageAmount.Equal(tt.expectedOverageLine), "expected overage line %s, got %s", tt.expectedOverageLine.String(), overageAmount.String())
			}

			if len(tt.expectedAllocation) > 0 {
				for _, li := range lineItems {
					if li.PriceType != nil && *li.PriceType == string(types.PRICE_TYPE_USAGE) && li.DisplayName != nil {
						exp, ok := tt.expectedAllocation[*li.DisplayName]
						if ok {
							diff := li.Amount.Sub(exp).Abs()
							s.True(diff.LessThanOrEqual(decimal.NewFromFloat(0.01)), "display=%s amount=%s expected≈%s", *li.DisplayName, li.Amount.String(), exp.String())
						}
					}
				}
			}
		})
	}
}

// --- Multi-Cadence PRD Appendix E tests ---

// TestApplyProrationToLineItem_RuntimeSafetyNet_MixedBillingPeriods implements PRD E.3.4.
// When subscription has mixed billing periods and ProrationBehavior=create_prorations,
// CalculateFixedCharges must bill each full window at its original amount.
func (s *BillingServiceSuite) TestApplyProrationToLineItem_RuntimeSafetyNet_MixedBillingPeriods() {
	ctx := s.GetContext()
	jan1 := time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC)
	mar1 := time.Date(2024, time.March, 1, 0, 0, 0, 0, time.UTC)
	apr1 := time.Date(2024, time.April, 1, 0, 0, 0, 0, time.UTC)

	s.BaseServiceTestSuite.ClearStores()
	cust := &customer.Customer{
		ID:         "cust_e34",
		ExternalID: "ext_e34",
		Name:       "E34 Customer",
		Email:      "e34@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, cust))
	pl := &plan.Plan{
		ID:        "plan_e34",
		Name:      "E34 Plan",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PlanRepo.Create(ctx, pl))

	priceMonthly := &price.Price{
		ID:                 "price_e34_m",
		Amount:             decimal.NewFromInt(10),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           pl.ID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, priceMonthly))
	priceQuarterly := &price.Price{
		ID:                 "price_e34_q",
		Amount:             decimal.NewFromInt(300),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           pl.ID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_QUARTER,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, priceQuarterly))

	sub := &subscription.Subscription{
		ID:                 "sub_e34",
		PlanID:             pl.ID,
		CustomerID:         cust.ID,
		StartDate:          jan1,
		BillingAnchor:      jan1,
		CurrentPeriodStart: mar1,
		CurrentPeriodEnd:   apr1,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		SubscriptionStatus: types.SubscriptionStatusActive,
		Timezone:           "UTC",
		ProrationBehavior:  types.ProrationBehaviorCreateProrations, // mixed + proration -> safety net
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	liM := &subscription.SubscriptionLineItem{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
		SubscriptionID:     sub.ID,
		CustomerID:         sub.CustomerID,
		EntityID:           pl.ID,
		EntityType:         types.SubscriptionLineItemEntityTypePlan,
		PlanDisplayName:    pl.Name,
		PriceID:            priceMonthly.ID,
		PriceType:          types.PRICE_TYPE_FIXED,
		DisplayName:        "Monthly",
		Quantity:           decimal.NewFromInt(1),
		Currency:           sub.Currency,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		StartDate:          jan1,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	liQ := &subscription.SubscriptionLineItem{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
		SubscriptionID:     sub.ID,
		CustomerID:         sub.CustomerID,
		EntityID:           pl.ID,
		EntityType:         types.SubscriptionLineItemEntityTypePlan,
		PlanDisplayName:    pl.Name,
		PriceID:            priceQuarterly.ID,
		PriceType:          types.PRICE_TYPE_FIXED,
		DisplayName:        "Quarterly",
		Quantity:           decimal.NewFromInt(1),
		Currency:           sub.Currency,
		BillingPeriod:      types.BILLING_PERIOD_QUARTER,
		BillingPeriodCount: 1,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		StartDate:          jan1,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, []*subscription.SubscriptionLineItem{liM, liQ}))
	sub.LineItems = []*subscription.SubscriptionLineItem{liM, liQ}

	// E.3.4 case 1: create_prorations + HasMixedPeriods -> return original amount (no proration)
	// Invoice period Mar 1 - Apr 1: quarterly (Jan 1 - Apr 1) included; should be full $300
	result, err := s.service.CalculateFixedCharges(ctx, &dto.CalculateFixedChargesParams{Subscription: sub, PeriodStart: mar1, PeriodEnd: apr1})
	s.NoError(err)
	lineItems, total := result.LineItems, result.TotalAmount
	s.Require().Len(lineItems, 2)
	var quarterlyAmt decimal.Decimal
	for _, li := range lineItems {
		if lo.FromPtr(li.PriceID) == priceQuarterly.ID {
			quarterlyAmt = li.Amount
			break
		}
	}
	s.True(quarterlyAmt.Equal(decimal.NewFromInt(300)), "E.3.4: mixed + create_prorations should get full amount 300 (safety net), got %s", quarterlyAmt)
	s.True(total.GreaterThanOrEqual(decimal.NewFromInt(300)), "total at least 300")
	s.True(total.LessThanOrEqual(decimal.NewFromInt(310)), "total at most 310")
}

// TestMultiCadence_12MonthSchedule_MQH_Arrear implements PRD E.6.1: Monthly + Quarterly + Half-Yearly all ARREAR ($10 + $100 + $200).
// Sub starts Jan 1. Verifies 12 invoice totals: $10, $10, $110, $10, $10, $310, $10, $10, $110, $10, $10, $310.
func (s *BillingServiceSuite) TestMultiCadence_12MonthSchedule_MQH_Arrear() {
	ctx := s.GetContext()
	jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s.BaseServiceTestSuite.ClearStores()
	sub, prices := s.setupMultiCadenceSubMQH(ctx, jan1, 10, 100, 200, types.InvoiceCadenceArrear, types.InvoiceCadenceArrear, types.InvoiceCadenceArrear)
	s.Require().NotNil(sub)
	s.Require().Len(prices, 3)

	expectedTotals := []int{10, 10, 110, 10, 10, 310, 10, 10, 110, 10, 10, 310} // E.6.1 table
	periodStarts := []time.Time{
		jan1, time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}
	for i := 0; i < 12; i++ {
		periodEnd := periodStarts[i].AddDate(0, 1, 0)
		result, err := s.service.CalculateFixedCharges(ctx, &dto.CalculateFixedChargesParams{Subscription: sub, PeriodStart: periodStarts[i], PeriodEnd: periodEnd})
		s.NoError(err, "invoice %d", i+1)
		s.True(result.TotalAmount.Equal(decimal.NewFromInt(int64(expectedTotals[i]))),
			"invoice %d: expected total %d, got %s (line count %d)", i+1, expectedTotals[i], result.TotalAmount.String(), len(result.LineItems))
	}
}

// setupMultiCadenceSubMQH creates a subscription with Monthly, Quarterly, Half-Yearly fixed line items (Jan 1 start).
func (s *BillingServiceSuite) setupMultiCadenceSubMQH(ctx context.Context, start time.Time, amtM, amtQ, amtH int, cadM, cadQ, cadH types.InvoiceCadence) (*subscription.Subscription, []*price.Price) {
	cust := &customer.Customer{
		ID:         "cust_mqh",
		ExternalID: "ext_mqh",
		Name:       "MQH",
		Email:      "mqh@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, cust))
	pl := &plan.Plan{ID: "plan_mqh", Name: "MQH", BaseModel: types.GetDefaultBaseModel(ctx)}
	s.NoError(s.GetStores().PlanRepo.Create(ctx, pl))

	prices := make([]*price.Price, 3)
	for i, spec := range []struct {
		id      string
		period  types.BillingPeriod
		amount  int
		cadence types.InvoiceCadence
	}{
		{"price_mqh_m", types.BILLING_PERIOD_MONTHLY, amtM, cadM},
		{"price_mqh_q", types.BILLING_PERIOD_QUARTER, amtQ, cadQ},
		{"price_mqh_h", types.BILLING_PERIOD_HALF_YEAR, amtH, cadH},
	} {
		p := &price.Price{
			ID:                 spec.id,
			Amount:             decimal.NewFromInt(int64(spec.amount)),
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           pl.ID,
			Type:               types.PRICE_TYPE_FIXED,
			BillingPeriod:      spec.period,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			BillingCadence:     types.BILLING_CADENCE_RECURRING,
			InvoiceCadence:     spec.cadence,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
		s.NoError(s.GetStores().PriceRepo.Create(ctx, p))
		prices[i] = p
	}

	feb1 := start.AddDate(0, 1, 0)
	sub := &subscription.Subscription{
		ID:                 "sub_mqh",
		PlanID:             pl.ID,
		CustomerID:         cust.ID,
		StartDate:          start,
		BillingAnchor:      start,
		CurrentPeriodStart: start,
		CurrentPeriodEnd:   feb1,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		SubscriptionStatus: types.SubscriptionStatusActive,
		Timezone:           "UTC",
		ProrationBehavior:  types.ProrationBehaviorNone,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	lineItems := make([]*subscription.SubscriptionLineItem, 3)
	for i, p := range prices {
		lineItems[i] = &subscription.SubscriptionLineItem{
			ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:     sub.ID,
			CustomerID:         sub.CustomerID,
			EntityID:           pl.ID,
			EntityType:         types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:    pl.Name,
			PriceID:            p.ID,
			PriceType:          types.PRICE_TYPE_FIXED,
			DisplayName:        p.ID,
			Quantity:           decimal.NewFromInt(1),
			Currency:           sub.Currency,
			BillingPeriod:      p.BillingPeriod,
			BillingPeriodCount: 1,
			InvoiceCadence:     p.InvoiceCadence,
			StartDate:          start,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, lineItems))
	sub.LineItems = lineItems
	return sub, prices
}

// setupMultiCadenceSubMQA creates a subscription with Monthly, Quarterly, Annual fixed line items (Jan 1 start).
func (s *BillingServiceSuite) setupMultiCadenceSubMQA(ctx context.Context, start time.Time, amtM, amtQ, amtA int, cadM, cadQ, cadA types.InvoiceCadence) (*subscription.Subscription, []*price.Price) {
	cust := &customer.Customer{
		ID:         "cust_mqa",
		ExternalID: "ext_mqa",
		Name:       "MQA",
		Email:      "mqa@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, cust))
	pl := &plan.Plan{ID: "plan_mqa", Name: "MQA", BaseModel: types.GetDefaultBaseModel(ctx)}
	s.NoError(s.GetStores().PlanRepo.Create(ctx, pl))

	prices := make([]*price.Price, 3)
	for i, spec := range []struct {
		id      string
		period  types.BillingPeriod
		amount  int
		cadence types.InvoiceCadence
	}{
		{"price_mqa_m", types.BILLING_PERIOD_MONTHLY, amtM, cadM},
		{"price_mqa_q", types.BILLING_PERIOD_QUARTER, amtQ, cadQ},
		{"price_mqa_a", types.BILLING_PERIOD_ANNUAL, amtA, cadA},
	} {
		p := &price.Price{
			ID:                 spec.id,
			Amount:             decimal.NewFromInt(int64(spec.amount)),
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           pl.ID,
			Type:               types.PRICE_TYPE_FIXED,
			BillingPeriod:      spec.period,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			BillingCadence:     types.BILLING_CADENCE_RECURRING,
			InvoiceCadence:     spec.cadence,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
		s.NoError(s.GetStores().PriceRepo.Create(ctx, p))
		prices[i] = p
	}

	feb1 := start.AddDate(0, 1, 0)
	sub := &subscription.Subscription{
		ID:                 "sub_mqa",
		PlanID:             pl.ID,
		CustomerID:         cust.ID,
		StartDate:          start,
		BillingAnchor:      start,
		CurrentPeriodStart: start,
		CurrentPeriodEnd:   feb1,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		SubscriptionStatus: types.SubscriptionStatusActive,
		Timezone:           "UTC",
		ProrationBehavior:  types.ProrationBehaviorNone,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	lineItems := make([]*subscription.SubscriptionLineItem, 3)
	for i, p := range prices {
		lineItems[i] = &subscription.SubscriptionLineItem{
			ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:     sub.ID,
			CustomerID:         sub.CustomerID,
			EntityID:           pl.ID,
			EntityType:         types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:    pl.Name,
			PriceID:            p.ID,
			PriceType:          types.PRICE_TYPE_FIXED,
			DisplayName:        p.ID,
			Quantity:           decimal.NewFromInt(1),
			Currency:           sub.Currency,
			BillingPeriod:      p.BillingPeriod,
			BillingPeriodCount: 1,
			InvoiceCadence:     p.InvoiceCadence,
			StartDate:          start,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, lineItems))
	sub.LineItems = lineItems
	return sub, prices
}

// setupMultiCadenceSubQA creates a subscription with Quarterly + Annual only (sub billing period QUARTERLY).
func (s *BillingServiceSuite) setupMultiCadenceSubQA(ctx context.Context, start time.Time, amtQ, amtA int, cadQ, cadA types.InvoiceCadence) (*subscription.Subscription, []*price.Price) {
	cust := &customer.Customer{
		ID:         "cust_qa",
		ExternalID: "ext_qa",
		Name:       "QA",
		Email:      "qa@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, cust))
	pl := &plan.Plan{ID: "plan_qa", Name: "QA", BaseModel: types.GetDefaultBaseModel(ctx)}
	s.NoError(s.GetStores().PlanRepo.Create(ctx, pl))

	prices := make([]*price.Price, 2)
	for i, spec := range []struct {
		id      string
		period  types.BillingPeriod
		amount  int
		cadence types.InvoiceCadence
	}{
		{"price_qa_q", types.BILLING_PERIOD_QUARTER, amtQ, cadQ},
		{"price_qa_a", types.BILLING_PERIOD_ANNUAL, amtA, cadA},
	} {
		p := &price.Price{
			ID:                 spec.id,
			Amount:             decimal.NewFromInt(int64(spec.amount)),
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           pl.ID,
			Type:               types.PRICE_TYPE_FIXED,
			BillingPeriod:      spec.period,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			BillingCadence:     types.BILLING_CADENCE_RECURRING,
			InvoiceCadence:     spec.cadence,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
		s.NoError(s.GetStores().PriceRepo.Create(ctx, p))
		prices[i] = p
	}

	apr1 := start.AddDate(0, 3, 0)
	sub := &subscription.Subscription{
		ID:                 "sub_qa",
		PlanID:             pl.ID,
		CustomerID:         cust.ID,
		StartDate:          start,
		BillingAnchor:      start,
		CurrentPeriodStart: start,
		CurrentPeriodEnd:   apr1,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_QUARTER,
		BillingPeriodCount: 1,
		SubscriptionStatus: types.SubscriptionStatusActive,
		Timezone:           "UTC",
		ProrationBehavior:  types.ProrationBehaviorNone,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	lineItems := make([]*subscription.SubscriptionLineItem, 2)
	for i, p := range prices {
		lineItems[i] = &subscription.SubscriptionLineItem{
			ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:     sub.ID,
			CustomerID:         sub.CustomerID,
			EntityID:           pl.ID,
			EntityType:         types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:    pl.Name,
			PriceID:            p.ID,
			PriceType:          types.PRICE_TYPE_FIXED,
			DisplayName:        p.ID,
			Quantity:           decimal.NewFromInt(1),
			Currency:           sub.Currency,
			BillingPeriod:      p.BillingPeriod,
			BillingPeriodCount: 1,
			InvoiceCadence:     p.InvoiceCadence,
			StartDate:          start,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, lineItems))
	sub.LineItems = lineItems
	return sub, prices
}

// TestMultiCadence_4InvoiceSchedule_QA_Arrear implements PRD E.6.4: Quarterly + Annual all ARREAR ($500+$5000).
func (s *BillingServiceSuite) TestMultiCadence_4InvoiceSchedule_QA_Arrear() {
	ctx := s.GetContext()
	jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s.BaseServiceTestSuite.ClearStores()
	sub, _ := s.setupMultiCadenceSubQA(ctx, jan1, 500, 5000, types.InvoiceCadenceArrear, types.InvoiceCadenceArrear)
	s.Require().NotNil(sub)

	// E.6.4: 4 invoices - Apr 1 $500, Jul 1 $500, Oct 1 $500, Jan 1 yr2 $5500
	periods := []struct {
		start time.Time
		total int
	}{
		{time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), 500},   // Jan-Apr: Q1 only
		{time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC), 500},   // Apr-Jul: Q2 only
		{time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC), 500},   // Jul-Oct: Q3 only
		{time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), 5500}, // Oct-Jan: Q4 + Annual
	}
	for i, p := range periods {
		periodEnd := p.start.AddDate(0, 3, 0)
		if i == 3 {
			periodEnd = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
		}
		result, err := s.service.CalculateFixedCharges(ctx, &dto.CalculateFixedChargesParams{Subscription: sub, PeriodStart: p.start, PeriodEnd: periodEnd})
		s.NoError(err, "invoice %d", i+1)
		s.True(result.TotalAmount.Equal(decimal.NewFromInt(int64(p.total))), "invoice %d: expected %d, got %s", i+1, p.total, result.TotalAmount.String())
	}
}

// TestMultiCadence_12MonthSchedule_MixedAdvanceArrear implements PRD E.6.3: M ADVANCE $20 + Q ARREAR $150 + A ADVANCE $2400.
func (s *BillingServiceSuite) TestMultiCadence_12MonthSchedule_MixedAdvanceArrear() {
	ctx := s.GetContext()
	jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	feb1 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	apr1 := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	may1 := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	jan1yr2 := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	s.BaseServiceTestSuite.ClearStores()
	sub, _ := s.setupMultiCadenceSubMQA(ctx, jan1, 20, 150, 2400,
		types.InvoiceCadenceAdvance, types.InvoiceCadenceArrear, types.InvoiceCadenceAdvance)
	s.Require().NotNil(sub)

	// E.6.3: Creation (period_start) — M-ADV (Jan) + A-ADV (Year 1) = $2420
	reqCreate, err := s.service.PrepareSubscriptionInvoiceRequest(ctx, &dto.PrepareSubscriptionInvoiceRequestParams{Subscription: sub, PeriodStart: jan1, PeriodEnd: feb1, ReferencePoint: types.ReferencePointPeriodStart})
	s.NoError(err)
	s.Require().NotNil(reqCreate)
	s.True(reqCreate.AmountDue.Equal(decimal.NewFromInt(2420)), "creation: expected $2420, got %s", reqCreate.AmountDue.String())

	// Feb 1 period_end — M-ADV (Feb next) = $20
	reqFeb, err := s.service.PrepareSubscriptionInvoiceRequest(ctx, &dto.PrepareSubscriptionInvoiceRequestParams{Subscription: sub, PeriodStart: jan1, PeriodEnd: feb1, ReferencePoint: types.ReferencePointPeriodEnd})
	s.NoError(err)
	s.Require().NotNil(reqFeb)
	s.True(reqFeb.AmountDue.Equal(decimal.NewFromInt(20)), "Feb 1: expected $20, got %s", reqFeb.AmountDue.String())

	// Apr 1 period_end — M-ADV (Apr) + Q-ARR (Q1) = $170
	reqApr, err := s.service.PrepareSubscriptionInvoiceRequest(ctx, &dto.PrepareSubscriptionInvoiceRequestParams{Subscription: sub, PeriodStart: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), PeriodEnd: apr1, ReferencePoint: types.ReferencePointPeriodEnd})
	s.NoError(err)
	s.Require().NotNil(reqApr)
	s.True(reqApr.AmountDue.Equal(decimal.NewFromInt(170)), "Apr 1: expected $170, got %s", reqApr.AmountDue.String())

	// Jan 1 yr2 period_end — M-ADV (Jan yr2) + Q-ARR (Q4) + A-ADV (Year 2) = $2570
	dec1 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	reqJan2, err := s.service.PrepareSubscriptionInvoiceRequest(ctx, &dto.PrepareSubscriptionInvoiceRequestParams{Subscription: sub, PeriodStart: dec1, PeriodEnd: jan1yr2, ReferencePoint: types.ReferencePointPeriodEnd})
	s.NoError(err)
	s.Require().NotNil(reqJan2)
	s.True(reqJan2.AmountDue.Equal(decimal.NewFromInt(2570)), "Jan 1 yr2: expected $2570, got %s", reqJan2.AmountDue.String())

	_ = may1
}

// TestMultiCadence_MidMonthStart implements PRD D.10.1: Sub starts Jan 15, M $10 + Q $100 ARREAR.
func (s *BillingServiceSuite) TestMultiCadence_MidMonthStart() {
	ctx := s.GetContext()
	jan15 := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	feb15 := time.Date(2026, 2, 15, 0, 0, 0, 0, time.UTC)
	mar15 := time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC)
	apr15 := time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC)
	may15 := time.Date(2026, 5, 15, 0, 0, 0, 0, time.UTC)
	s.BaseServiceTestSuite.ClearStores()
	cust := &customer.Customer{
		ID:         "cust_jan15",
		ExternalID: "ext_jan15",
		Name:       "Jan15",
		Email:      "jan15@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, cust))
	pl := &plan.Plan{ID: "plan_jan15", Name: "Jan15", BaseModel: types.GetDefaultBaseModel(ctx)}
	s.NoError(s.GetStores().PlanRepo.Create(ctx, pl))
	prices := make([]*price.Price, 2)
	for i, spec := range []struct {
		id      string
		period  types.BillingPeriod
		amount  int
		cadence types.InvoiceCadence
	}{
		{"price_jan15_m", types.BILLING_PERIOD_MONTHLY, 10, types.InvoiceCadenceArrear},
		{"price_jan15_q", types.BILLING_PERIOD_QUARTER, 100, types.InvoiceCadenceArrear},
	} {
		p := &price.Price{
			ID:                 spec.id,
			Amount:             decimal.NewFromInt(int64(spec.amount)),
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           pl.ID,
			Type:               types.PRICE_TYPE_FIXED,
			BillingPeriod:      spec.period,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			BillingCadence:     types.BILLING_CADENCE_RECURRING,
			InvoiceCadence:     spec.cadence,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
		s.NoError(s.GetStores().PriceRepo.Create(ctx, p))
		prices[i] = p
	}
	sub := &subscription.Subscription{
		ID:                 "sub_jan15",
		PlanID:             pl.ID,
		CustomerID:         cust.ID,
		StartDate:          jan15,
		BillingAnchor:      jan15,
		CurrentPeriodStart: jan15,
		CurrentPeriodEnd:   feb15,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		SubscriptionStatus: types.SubscriptionStatusActive,
		Timezone:           "UTC",
		ProrationBehavior:  types.ProrationBehaviorNone,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	lineItems := make([]*subscription.SubscriptionLineItem, 2)
	for i, p := range prices {
		lineItems[i] = &subscription.SubscriptionLineItem{
			ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:     sub.ID,
			CustomerID:         sub.CustomerID,
			EntityID:           pl.ID,
			EntityType:         types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:    pl.Name,
			PriceID:            p.ID,
			PriceType:          types.PRICE_TYPE_FIXED,
			DisplayName:        p.ID,
			Quantity:           decimal.NewFromInt(1),
			Currency:           sub.Currency,
			BillingPeriod:      p.BillingPeriod,
			BillingPeriodCount: 1,
			InvoiceCadence:     p.InvoiceCadence,
			StartDate:          jan15,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, lineItems))
	sub.LineItems = lineItems

	// D.10.1: Feb 15 invoice — M only ($10)
	fixedD101a, err := s.service.CalculateFixedCharges(ctx, &dto.CalculateFixedChargesParams{Subscription: sub, PeriodStart: jan15, PeriodEnd: feb15})
	s.NoError(err)
	s.True(fixedD101a.TotalAmount.Equal(decimal.NewFromInt(10)), "Feb 15: M $10")

	// Mar 15 — M only
	fixedD101b, err := s.service.CalculateFixedCharges(ctx, &dto.CalculateFixedChargesParams{Subscription: sub, PeriodStart: feb15, PeriodEnd: mar15})
	s.NoError(err)
	s.True(fixedD101b.TotalAmount.Equal(decimal.NewFromInt(10)), "Mar 15: M $10")

	// Apr 15 — M + Q (Q period Jan 15 - Apr 15 ends in this window)
	fixedD101c, err := s.service.CalculateFixedCharges(ctx, &dto.CalculateFixedChargesParams{Subscription: sub, PeriodStart: mar15, PeriodEnd: apr15})
	s.NoError(err)
	s.True(fixedD101c.TotalAmount.Equal(decimal.NewFromInt(110)), "Apr 15: M $10 + Q $100 = $110")

	// May 15 — M only
	fixedD101d, err := s.service.CalculateFixedCharges(ctx, &dto.CalculateFixedChargesParams{Subscription: sub, PeriodStart: apr15, PeriodEnd: may15})
	s.NoError(err)
	s.True(fixedD101d.TotalAmount.Equal(decimal.NewFromInt(10)), "May 15: M $10")

	_ = fixedD101a
	_ = fixedD101b
	_ = fixedD101c
	_ = fixedD101d
}

func (s *BillingServiceSuite) TestSplitInvoicePeriodByLineItemCadence_AnchorPreservesDayOfMonth() {
	// Regression: real prod invoice for a QUARTERLY sub with
	// BillingAnchor = 2026-03-31T18:30:00Z (Apr 1 IST, day-of-month 31)
	// produced 4 addon line items for Q3 (Sep 30 → Dec 31 UTC = 92 days)
	// instead of 3. Root cause: fan-out anchored at invoicePeriodStart
	// (Sep 30, day-30 — sub's day-31 preference already lost to Sep's
	// calendar clamp), so monthly steps land on day-30 and never climb
	// back to 31 — leaving a trailing 1-day sliver [Dec 30, Dec 31].
	//
	// Fix: anchor fan-out at sub.BillingAnchor (same anchor
	// NextBillingDate uses to compute the sub's own period boundaries).
	// Day-31 is restored whenever the target month allows, so the walk
	// lands exactly on invoicePeriodEnd (Dec 31) by construction.
	q3Start := time.Date(2026, 9, 30, 18, 30, 0, 0, time.UTC)
	q3End := time.Date(2026, 12, 31, 18, 30, 0, 0, time.UTC)
	sub := &subscription.Subscription{
		BillingPeriod:      types.BILLING_PERIOD_QUARTER,
		BillingPeriodCount: 1,
		BillingAnchor:      time.Date(2026, 3, 31, 18, 30, 0, 0, time.UTC),
		Timezone:           "UTC",
	}
	item := &subscription.SubscriptionLineItem{
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
	}

	windows, err := splitInvoicePeriodByLineItemCadence(q3Start, q3End, item, sub)
	s.Require().NoError(err)
	s.Require().Len(windows, 3, "monthly-on-quarterly with day-31 sub anchor must land cleanly on Dec 31 in 3 windows")
	// Oct restores 31 from the anchor
	s.Equal(q3Start, windows[0].Start)
	s.Equal(time.Date(2026, 10, 31, 18, 30, 0, 0, time.UTC), windows[0].End)
	// Nov has 30 days, clamps
	s.Equal(time.Date(2026, 10, 31, 18, 30, 0, 0, time.UTC), windows[1].Start)
	s.Equal(time.Date(2026, 11, 30, 18, 30, 0, 0, time.UTC), windows[1].End)
	// Dec restores 31 from the anchor — matches invoicePeriodEnd exactly
	s.Equal(time.Date(2026, 11, 30, 18, 30, 0, 0, time.UTC), windows[2].Start)
	s.Equal(q3End, windows[2].End, "last window must end exactly at invoicePeriodEnd")
}

func (s *BillingServiceSuite) TestCalculateFixedCharges_MonthlyPriceOnQuarterlySub_FansOut() {
	// Quarterly sub, monthly $10 fixed price → 3 line items of $10 each.
	ctx := s.GetContext()
	s.BaseServiceTestSuite.ClearStores()

	quarterStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	quarterEnd := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

	cust := &customer.Customer{
		ID:         "cust_fanout",
		ExternalID: "ext_fanout",
		Name:       "Fan-Out Customer",
		Email:      "fanout@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, cust))

	pl := &plan.Plan{
		ID:          "plan_fanout",
		Name:        "Fan-Out Plan",
		Description: "Monthly price on quarterly sub",
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PlanRepo.Create(ctx, pl))

	monthlyPrice := &price.Price{
		ID:                 "price_fanout_monthly",
		Amount:             decimal.NewFromInt(10),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           pl.ID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, monthlyPrice))

	sub := &subscription.Subscription{
		ID:                 "sub_fanout",
		PlanID:             pl.ID,
		CustomerID:         cust.ID,
		StartDate:          quarterStart,
		BillingAnchor:      quarterStart,
		CurrentPeriodStart: quarterStart,
		CurrentPeriodEnd:   quarterEnd,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_QUARTER,
		BillingPeriodCount: 1,
		SubscriptionStatus: types.SubscriptionStatusActive,
		Timezone:           "UTC",
		ProrationBehavior:  types.ProrationBehaviorNone,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	li := &subscription.SubscriptionLineItem{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
		SubscriptionID:     sub.ID,
		CustomerID:         sub.CustomerID,
		EntityID:           pl.ID,
		EntityType:         types.SubscriptionLineItemEntityTypePlan,
		PlanDisplayName:    pl.Name,
		PriceID:            monthlyPrice.ID,
		PriceType:          types.PRICE_TYPE_FIXED,
		DisplayName:        "Monthly Fee",
		Quantity:           decimal.NewFromInt(1),
		Currency:           sub.Currency,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		StartDate:          quarterStart,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, []*subscription.SubscriptionLineItem{li}))
	sub.LineItems = []*subscription.SubscriptionLineItem{li}

	result, err := s.service.CalculateFixedCharges(ctx, &dto.CalculateFixedChargesParams{
		Subscription: sub,
		PeriodStart:  quarterStart,
		PeriodEnd:    quarterEnd,
	})
	s.Require().NoError(err)
	s.Require().Len(result.LineItems, 3)
	s.True(decimal.NewFromInt(30).Equal(result.TotalAmount))

	// Assert each line item covers the right month.
	s.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), *result.LineItems[0].PeriodStart)
	s.Equal(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC), *result.LineItems[0].PeriodEnd)
	s.Equal(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC), *result.LineItems[1].PeriodStart)
	s.Equal(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), *result.LineItems[1].PeriodEnd)
	s.Equal(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), *result.LineItems[2].PeriodStart)
	s.Equal(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC), *result.LineItems[2].PeriodEnd)

	for _, lineItem := range result.LineItems {
		s.True(decimal.NewFromInt(10).Equal(lineItem.Amount), "each monthly line item is full $10, not prorated")
	}
}

func (s *BillingServiceSuite) TestCalculateMeterUsageCharges_MonthlyMeterOnQuarterlySub_FansOut() {
	// Quarterly sub, monthly-cadence metered price. Each month has distinct usage.
	// Expect: 3 GetMeterUsageBySubscription calls → 3 usage line items, one per month,
	// with amounts reflecting per-window tier reset (flat fee: 100×$0.01, 200×$0.01, 300×$0.01).
	ctx := s.GetContext()
	s.BaseServiceTestSuite.ClearStores()

	quarterStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	quarterEnd := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	janEnd := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	febEnd := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

	// Customer
	cust := &customer.Customer{
		ID:         "cust_fanout_usage",
		ExternalID: "ext_fanout_usage",
		Name:       "Fan-Out Usage Customer",
		Email:      "fanout-usage@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, cust))

	// Plan
	pl := &plan.Plan{
		ID:        "plan_fanout_usage",
		Name:      "Fan-Out Usage Plan",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PlanRepo.Create(ctx, pl))

	// Meter — Sum aggregation so QtyTotal sums directly into the usage quantity.
	apiMeter := &meter.Meter{
		ID:        "meter_fanout_api",
		Name:      "Fan-Out API Calls",
		EventName: "fanout_api_call",
		Aggregation: meter.Aggregation{
			Type: types.AggregationSum,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, apiMeter))

	// Price — monthly, flat fee, $0.01 per unit
	monthlyPrice := &price.Price{
		ID:                 "price_fanout_monthly_usage",
		Amount:             decimal.NewFromFloat(0.01),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           pl.ID,
		Type:               types.PRICE_TYPE_USAGE,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		MeterID:            apiMeter.ID,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, monthlyPrice))

	// Subscription — quarterly
	sub := &subscription.Subscription{
		ID:                 "sub_fanout_usage",
		PlanID:             pl.ID,
		CustomerID:         cust.ID,
		StartDate:          quarterStart,
		BillingAnchor:      quarterStart,
		CurrentPeriodStart: quarterStart,
		CurrentPeriodEnd:   quarterEnd,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_QUARTER,
		BillingPeriodCount: 1,
		SubscriptionStatus: types.SubscriptionStatusActive,
		Timezone:           "UTC",
		ProrationBehavior:  types.ProrationBehaviorNone,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	li := &subscription.SubscriptionLineItem{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
		SubscriptionID:     sub.ID,
		CustomerID:         sub.CustomerID,
		EntityID:           pl.ID,
		EntityType:         types.SubscriptionLineItemEntityTypePlan,
		PlanDisplayName:    pl.Name,
		PriceID:            monthlyPrice.ID,
		PriceType:          types.PRICE_TYPE_USAGE,
		MeterID:            apiMeter.ID,
		MeterDisplayName:   apiMeter.Name,
		DisplayName:        "Monthly API Calls",
		Quantity:           decimal.Zero,
		Currency:           sub.Currency,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		StartDate:          quarterStart,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, []*subscription.SubscriptionLineItem{li}))
	sub.LineItems = []*subscription.SubscriptionLineItem{li}

	// Seed meter usage: one record per month with total quantity = 100, 200, 300.
	// Each record's Timestamp falls within the respective month window; ExternalCustomerID
	// matches cust.ExternalID so GetMeterUsageBySubscription resolves the usage correctly.
	seedMeterUsage := func(ts time.Time, qty decimal.Decimal) {
		id := s.GetUUID()
		s.NoError(s.GetStores().MeterUsageRepo.BulkInsertMeterUsage(ctx, []*events.MeterUsage{
			{
				Event: events.Event{
					ID:                 id,
					TenantID:           sub.TenantID,
					EnvironmentID:      sub.EnvironmentID,
					EventName:          apiMeter.EventName,
					ExternalCustomerID: cust.ExternalID,
					CustomerID:         cust.ID,
					Timestamp:          ts,
					IngestedAt:         ts,
				},
				MeterID:    apiMeter.ID,
				QtyTotal:   qty,
				UniqueHash: id,
			},
		}))
	}

	// January: ts in Jan window, QtyTotal=100
	seedMeterUsage(time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC), decimal.NewFromInt(100))
	// February: ts in Feb window, QtyTotal=200
	seedMeterUsage(time.Date(2026, 2, 15, 12, 0, 0, 0, time.UTC), decimal.NewFromInt(200))
	// March: ts in Mar window, QtyTotal=300
	seedMeterUsage(time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC), decimal.NewFromInt(300))

	result, err := s.service.(*billingService).calculateMeterUsageCharges(ctx, types.UsageSourceInvoiceCreation, sub, sub.LineItems, quarterStart, quarterEnd, true, nil, nil)
	s.Require().NoError(err)
	s.Require().Len(result.UsageCharges, 3, "one usage line item per month")

	// Sort defensively by PeriodStart before asserting per-month amounts —
	// the fan-out loop's iteration order is deterministic (chronological),
	// but making the test robust to that guarantees clear failure messages.
	sort.Slice(result.UsageCharges, func(i, j int) bool {
		if result.UsageCharges[i].PeriodStart == nil {
			return true
		}
		if result.UsageCharges[j].PeriodStart == nil {
			return false
		}
		return result.UsageCharges[i].PeriodStart.Before(*result.UsageCharges[j].PeriodStart)
	})

	// Jan window: 100 × $0.01 = $1.00
	s.True(decimal.NewFromFloat(1.00).Equal(result.UsageCharges[0].Amount),
		"Jan: 100 × $0.01 = $1.00, got %s", result.UsageCharges[0].Amount)
	s.Equal(quarterStart, *result.UsageCharges[0].PeriodStart,
		"Jan line item PeriodStart should be quarter start")
	s.Equal(janEnd, *result.UsageCharges[0].PeriodEnd,
		"Jan line item PeriodEnd should be Feb 1")

	// Feb window: 200 × $0.01 = $2.00
	s.True(decimal.NewFromFloat(2.00).Equal(result.UsageCharges[1].Amount),
		"Feb: 200 × $0.01 = $2.00, got %s", result.UsageCharges[1].Amount)
	s.Equal(janEnd, *result.UsageCharges[1].PeriodStart,
		"Feb line item PeriodStart should be Feb 1")
	s.Equal(febEnd, *result.UsageCharges[1].PeriodEnd,
		"Feb line item PeriodEnd should be Mar 1")

	// Mar window: 300 × $0.01 = $3.00
	s.True(decimal.NewFromFloat(3.00).Equal(result.UsageCharges[2].Amount),
		"Mar: 300 × $0.01 = $3.00, got %s", result.UsageCharges[2].Amount)
	s.Equal(febEnd, *result.UsageCharges[2].PeriodStart,
		"Mar line item PeriodStart should be Mar 1")
	s.Equal(quarterEnd, *result.UsageCharges[2].PeriodEnd,
		"Mar line item PeriodEnd should be Apr 1")

	// Total usage cost: $1 + $2 + $3 = $6.00
	s.True(decimal.NewFromFloat(6.00).Equal(result.TotalAmount),
		"total: $1+$2+$3 = $6.00, got %s", result.TotalAmount)
}

// A usage price longer than the sub (annual, 3-month on monthly) is metered over each sub invoice
// period: the Feb invoice bills only February's 200 units at $0.01.
func (s *BillingServiceSuite) TestCalculateMeterUsageCharges_LongerCadenceUsage_MetersEachSubInvoice() {
	jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	feb1 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	mar1 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name   string
		period types.BillingPeriod
		count  int
	}{
		{name: "annual usage on monthly sub", period: types.BILLING_PERIOD_ANNUAL, count: 1},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.BaseServiceTestSuite.ClearStores()
			ctx := s.GetContext()
			cust := &customer.Customer{ID: "cust_longer_usage", ExternalID: "ext_longer_usage", Name: "Longer Usage", BaseModel: types.GetDefaultBaseModel(ctx)}
			s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, cust))
			m := &meter.Meter{ID: "meter_longer_usage", Name: "Calls", EventName: "longer_usage_call",
				Aggregation: meter.Aggregation{Type: types.AggregationSum}, BaseModel: types.GetDefaultBaseModel(ctx)}
			s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, m))
			pr := &price.Price{
				ID: "price_longer_usage", Amount: decimal.NewFromFloat(0.01), Currency: "usd",
				Type: types.PRICE_TYPE_USAGE, BillingPeriod: tt.period, BillingPeriodCount: tt.count,
				BillingModel: types.BILLING_MODEL_FLAT_FEE, BillingCadence: types.BILLING_CADENCE_RECURRING,
				InvoiceCadence: types.InvoiceCadenceArrear, MeterID: m.ID, BaseModel: types.GetDefaultBaseModel(ctx),
			}
			s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, pr))
			sub := &subscription.Subscription{
				ID: "sub_longer_usage", CustomerID: cust.ID, StartDate: jan1, BillingAnchor: jan1,
				CurrentPeriodStart: feb1, CurrentPeriodEnd: mar1, Currency: "usd",
				BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1, BillingCycle: types.BillingCycleAnniversary,
				SubscriptionStatus: types.SubscriptionStatusActive, Timezone: "UTC", BaseModel: types.GetDefaultBaseModel(ctx),
			}
			li := &subscription.SubscriptionLineItem{
				ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM), SubscriptionID: sub.ID,
				CustomerID: cust.ID, PriceID: pr.ID, PriceType: types.PRICE_TYPE_USAGE, MeterID: m.ID,
				DisplayName: "Calls", Quantity: decimal.Zero, Currency: "usd",
				BillingPeriod: tt.period, BillingPeriodCount: tt.count, InvoiceCadence: types.InvoiceCadenceArrear,
				StartDate: jan1, BaseModel: types.GetDefaultBaseModel(ctx),
			}
			s.Require().NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, []*subscription.SubscriptionLineItem{li}))
			sub.LineItems = []*subscription.SubscriptionLineItem{li}

			for i, qty := range []int64{100, 200, 300} {
				id := s.GetUUID()
				ts := time.Date(2026, time.Month(i+1), 15, 12, 0, 0, 0, time.UTC)
				s.Require().NoError(s.GetStores().MeterUsageRepo.BulkInsertMeterUsage(ctx, []*events.MeterUsage{{
					Event: events.Event{ID: id, TenantID: sub.TenantID, EnvironmentID: sub.EnvironmentID, EventName: m.EventName,
						ExternalCustomerID: cust.ExternalID, CustomerID: cust.ID, Timestamp: ts, IngestedAt: ts},
					MeterID: m.ID, QtyTotal: decimal.NewFromInt(qty), UniqueHash: id,
				}}))
			}

			result, err := s.service.(*billingService).calculateMeterUsageCharges(ctx, types.UsageSourceInvoiceCreation, sub, sub.LineItems, feb1, mar1, true, nil, nil)
			s.Require().NoError(err, "a longer usage item must not fail the invoice")
			s.Require().Len(result.UsageCharges, 1)
			s.Equal(feb1, *result.UsageCharges[0].PeriodStart)
			s.Equal(mar1, *result.UsageCharges[0].PeriodEnd)
			s.True(decimal.NewFromFloat(2).Equal(result.TotalAmount), "February usage only: got %s", result.TotalAmount)
		})
	}
}

var (
	groupingQ1Start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	groupingFebStar = time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	groupingMarStar = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	groupingQ1End   = time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
)

func groupingLine(sliID, priceID, displayName string, priceType types.PriceType, amount, qty string, start, end time.Time) dto.CreateInvoiceLineItemRequest {
	return dto.CreateInvoiceLineItemRequest{
		SubscriptionLineItemID: lo.ToPtr(sliID),
		PriceID:                lo.ToPtr(priceID),
		PriceType:              lo.ToPtr(string(priceType)),
		DisplayName:            lo.ToPtr(displayName),
		Amount:                 decimal.RequireFromString(amount),
		Quantity:               decimal.RequireFromString(qty),
		PeriodStart:            lo.ToPtr(start),
		PeriodEnd:              lo.ToPtr(end),
	}
}

func groupingSumAmounts(items []dto.CreateInvoiceLineItemRequest) decimal.Decimal {
	total := decimal.Zero
	for _, i := range items {
		total = total.Add(i.Amount)
	}
	return total
}

func groupingQuarterlySub(g types.LineItemGrouping) *subscription.Subscription {
	return &subscription.Subscription{
		ID:                 "sub_q",
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_QUARTER,
		BillingPeriodCount: 1,
		LineItemGrouping:   g,
	}
}

func groupingMonthlyChargesAcrossQuarter() *dto.BillingCalculationResult {
	return &dto.BillingCalculationResult{
		FixedCharges: []dto.CreateInvoiceLineItemRequest{
			groupingLine("sli_seat", "price_seat", "Seats", types.PRICE_TYPE_FIXED, "100", "5", groupingQ1Start, groupingFebStar),
			groupingLine("sli_seat", "price_seat", "Seats", types.PRICE_TYPE_FIXED, "100", "5", groupingFebStar, groupingMarStar),
			groupingLine("sli_seat", "price_seat", "Seats", types.PRICE_TYPE_FIXED, "100", "5", groupingMarStar, groupingQ1End),
		},
		UsageCharges: []dto.CreateInvoiceLineItemRequest{
			groupingLine("sli_api", "price_api", "API calls", types.PRICE_TYPE_USAGE, "10", "100", groupingQ1Start, groupingFebStar),
			groupingLine("sli_api", "price_api", "API calls", types.PRICE_TYPE_USAGE, "30", "300", groupingFebStar, groupingMarStar),
			groupingLine("sli_api", "price_api", "API calls", types.PRICE_TYPE_USAGE, "5", "50", groupingMarStar, groupingQ1End),
		},
		TotalAmount: decimal.RequireFromString("345"),
		Currency:    "usd",
	}
}

func (s *BillingServiceSuite) TestMergeLineItemsByBillingPeriod_UsageSumsQuantity() {
	in := []dto.CreateInvoiceLineItemRequest{
		groupingLine("sli_api", "price_api", "API calls", types.PRICE_TYPE_USAGE, "10", "100", groupingQ1Start, groupingFebStar),
		groupingLine("sli_api", "price_api", "API calls", types.PRICE_TYPE_USAGE, "30", "300", groupingFebStar, groupingMarStar),
		groupingLine("sli_api", "price_api", "API calls", types.PRICE_TYPE_USAGE, "5", "50", groupingMarStar, groupingQ1End),
	}

	got := mergeLineItemsByBillingPeriod(in)

	s.Require().Len(got, 1)
	s.True(got[0].Amount.Equal(decimal.RequireFromString("45")), "amount = %s, want 45", got[0].Amount)
	s.True(got[0].Quantity.Equal(decimal.RequireFromString("450")), "quantity = %s, want 450 (usage quantities sum)", got[0].Quantity)
	s.Equal(groupingQ1Start, *got[0].PeriodStart)
	s.Equal(groupingQ1End, *got[0].PeriodEnd)
}

// Quantity sums for fixed charges too, so amount / quantity stays the unit price:
// 5 seats billed for 3 months at $20 is 15 seat-months, not 5 seats at $60.
func (s *BillingServiceSuite) TestMergeLineItemsByBillingPeriod_FixedSumsQuantity() {
	in := []dto.CreateInvoiceLineItemRequest{
		groupingLine("sli_seat", "price_seat", "Seats", types.PRICE_TYPE_FIXED, "100", "5", groupingQ1Start, groupingFebStar),
		groupingLine("sli_seat", "price_seat", "Seats", types.PRICE_TYPE_FIXED, "100", "5", groupingFebStar, groupingMarStar),
		groupingLine("sli_seat", "price_seat", "Seats", types.PRICE_TYPE_FIXED, "100", "5", groupingMarStar, groupingQ1End),
	}

	got := mergeLineItemsByBillingPeriod(in)

	s.Require().Len(got, 1)
	s.True(got[0].Amount.Equal(decimal.RequireFromString("300")), "amount = %s, want 300", got[0].Amount)
	s.True(got[0].Quantity.Equal(decimal.RequireFromString("15")), "quantity = %s, want 15 (3 windows x 5 seats)", got[0].Quantity)

	unitPrice := got[0].Amount.Div(got[0].Quantity)
	s.True(unitPrice.Equal(decimal.RequireFromString("20")), "amount/quantity = %s, want the $20 unit price", unitPrice)
}

func (s *BillingServiceSuite) TestMergeLineItemsByBillingPeriod_KeepsOverageSeparate() {
	commitment := groupingLine("sli_api", "price_api", "API calls", types.PRICE_TYPE_USAGE, "10", "100", groupingQ1Start, groupingFebStar)
	overage := groupingLine("sli_api", "price_api", "API calls", types.PRICE_TYPE_USAGE, "4", "40", groupingQ1Start, groupingFebStar)
	overage.Metadata = types.Metadata{"is_overage": "true"}

	got := mergeLineItemsByBillingPeriod([]dto.CreateInvoiceLineItemRequest{commitment, overage})

	s.Len(got, 2, "commitment and overage must stay separate")
}

func (s *BillingServiceSuite) TestMergeLineItemsByBillingPeriod_DistinctLineItemsStaySeparate() {
	in := []dto.CreateInvoiceLineItemRequest{
		groupingLine("sli_api", "price_api", "API calls", types.PRICE_TYPE_USAGE, "10", "100", groupingQ1Start, groupingFebStar),
		groupingLine("sli_storage", "price_storage", "Storage", types.PRICE_TYPE_USAGE, "20", "200", groupingQ1Start, groupingFebStar),
	}

	got := mergeLineItemsByBillingPeriod(in)

	s.Len(got, 2)
}

// Plan-level cumulative overage carries no line item id and a fresh price id per window.
func (s *BillingServiceSuite) TestMergeLineItemsByBillingPeriod_LeavesUnkeyedRowsUntouched() {
	a := groupingLine("", "price_gen_1", "Plan Overage", types.PRICE_TYPE_FIXED, "10", "1", groupingQ1Start, groupingFebStar)
	a.SubscriptionLineItemID = nil
	b := groupingLine("", "price_gen_2", "Plan Overage", types.PRICE_TYPE_FIXED, "20", "2", groupingFebStar, groupingMarStar)
	b.SubscriptionLineItemID = nil

	got := mergeLineItemsByBillingPeriod([]dto.CreateInvoiceLineItemRequest{a, b})

	s.Len(got, 2)
}

// A monthly fixed + monthly usage charge on a quarterly sub: 3 line items each under
// per_charge_period, 1 each under per_billing_period, same total either way.
func (s *BillingServiceSuite) TestApplyLineItemGrouping_LineItemCountByGrouping() {
	tests := []struct {
		name      string
		grouping  types.LineItemGrouping
		wantFixed int
		wantUsage int
	}{
		{"per charge period fans out", types.LineItemGroupingPerChargePeriod, 3, 3},
		{"per billing period collapses", types.LineItemGroupingPerBillingPeriod, 1, 1},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			got := applyLineItemGrouping(groupingQuarterlySub(tt.grouping), groupingMonthlyChargesAcrossQuarter())

			s.Len(got.FixedCharges, tt.wantFixed)
			s.Len(got.UsageCharges, tt.wantUsage)

			wantTotal := decimal.RequireFromString("345")
			s.True(got.TotalAmount.Equal(wantTotal), "total = %s, want %s unchanged", got.TotalAmount, wantTotal)
			lineSum := groupingSumAmounts(append(got.FixedCharges, got.UsageCharges...))
			s.True(lineSum.Equal(wantTotal), "line item sum %s no longer reconciles with total %s", lineSum, wantTotal)
		})
	}
}

// Every monetary field on a line item is per-window and must survive the merge.
// Taking only the first window's values silently drops the rest.
func (s *BillingServiceSuite) TestMergeLineItemsByBillingPeriod_SumsAllMonetaryFields() {
	window := func(utilized, overage, trueUp, prepaid, lineDisc, invDisc string) dto.CreateInvoiceLineItemRequest {
		li := groupingLine("sli_api", "price_api", "API calls", types.PRICE_TYPE_USAGE, "10", "100", groupingQ1Start, groupingFebStar)
		li.CommitmentInfo = &types.CommitmentInfo{
			Type:                             types.COMMITMENT_TYPE_AMOUNT,
			Amount:                           decimal.RequireFromString("500"),
			OverageFactor:                    lo.ToPtr(decimal.RequireFromString("2")),
			TrueUpEnabled:                    true,
			ComputedCommitmentUtilizedAmount: decimal.RequireFromString(utilized),
			ComputedOverageAmount:            decimal.RequireFromString(overage),
			ComputedTrueUpAmount:             decimal.RequireFromString(trueUp),
		}
		li.PrepaidCreditsApplied = lo.ToPtr(decimal.RequireFromString(prepaid))
		li.LineItemDiscount = lo.ToPtr(decimal.RequireFromString(lineDisc))
		li.InvoiceLevelDiscount = lo.ToPtr(decimal.RequireFromString(invDisc))
		return li
	}

	in := []dto.CreateInvoiceLineItemRequest{
		window("100", "10", "1", "3", "0.50", "0.25"),
		window("200", "20", "2", "4", "1.50", "0.75"),
	}

	got := mergeLineItemsByBillingPeriod(in)
	s.Require().Len(got, 1)
	m := got[0]

	s.Require().NotNil(m.CommitmentInfo)
	s.True(m.CommitmentInfo.ComputedCommitmentUtilizedAmount.Equal(decimal.RequireFromString("300")),
		"utilized = %s, want 300", m.CommitmentInfo.ComputedCommitmentUtilizedAmount)
	s.True(m.CommitmentInfo.ComputedOverageAmount.Equal(decimal.RequireFromString("30")),
		"overage = %s, want 30", m.CommitmentInfo.ComputedOverageAmount)
	s.True(m.CommitmentInfo.ComputedTrueUpAmount.Equal(decimal.RequireFromString("3")),
		"true-up = %s, want 3", m.CommitmentInfo.ComputedTrueUpAmount)

	// Configuration echoed from the subscription line item is identical on every
	// window, so it carries over rather than accumulating.
	s.Equal(types.COMMITMENT_TYPE_AMOUNT, m.CommitmentInfo.Type)
	s.True(m.CommitmentInfo.Amount.Equal(decimal.RequireFromString("500")),
		"commitment amount = %s, want 500 (config, not summed)", m.CommitmentInfo.Amount)
	s.True(m.CommitmentInfo.TrueUpEnabled)

	s.True(lo.FromPtr(m.PrepaidCreditsApplied).Equal(decimal.RequireFromString("7")),
		"prepaid credits = %s, want 7", lo.FromPtr(m.PrepaidCreditsApplied))
	s.True(lo.FromPtr(m.LineItemDiscount).Equal(decimal.RequireFromString("2")),
		"line item discount = %s, want 2", lo.FromPtr(m.LineItemDiscount))
	s.True(lo.FromPtr(m.InvoiceLevelDiscount).Equal(decimal.RequireFromString("1")),
		"invoice level discount = %s, want 1", lo.FromPtr(m.InvoiceLevelDiscount))
}

func (s *BillingServiceSuite) TestLatestFixedReplacementBilling() {
	start := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	mid, end := start.AddDate(0, 0, 15), start.AddDate(0, 1, 0)
	ctx := s.GetContext()
	for _, tc := range []struct {
		name     string
		cadence  types.InvoiceCadence
		behavior types.ProrationBehavior
		want     int64
		count    int
	}{
		{"advance", types.InvoiceCadenceAdvance, types.ProrationBehaviorCreateProrations, 100, 1},
		{"arrears", types.InvoiceCadenceArrear, types.ProrationBehaviorCreateProrations, 130, 2},
		{"unprorated arrears", types.InvoiceCadenceArrear, types.ProrationBehaviorNone, 100, 1},
	} {
		s.Run(tc.name, func() {
			sub := *s.testData.subscription
			sub.ID = types.GenerateUUIDWithPrefix("subs")
			sub.StartDate, sub.BillingAnchor, sub.CurrentPeriodStart, sub.CurrentPeriodEnd = start, start, start, end
			sub.PricingMode, sub.ProrationBehavior = types.SubscriptionPricingLatest, tc.behavior
			sub.BillingPeriod, sub.BillingPeriodCount, sub.Timezone = types.BILLING_PERIOD_MONTHLY, 1, "UTC"
			sub.EndDate = nil
			a := *s.testData.prices.fixed
			a.ID, a.StartDate, a.EndDate, a.InvoiceCadence = types.GenerateUUIDWithPrefix("price"), &start, &mid, tc.cadence
			a.Amount = decimal.NewFromInt(100)
			b := a
			b.ID, b.ParentPriceID, b.StartDate, b.EndDate = types.GenerateUUIDWithPrefix("price"), a.ID, &mid, nil
			b.Amount = decimal.NewFromInt(160)
			lines, err := sub.LineItemsFromPlanPrices([]*price.Price{&a, &b}, "Growth", nil)
			s.Require().NoError(err)
			s.Require().Len(lines, 2)
			sub.LineItems = lines
			april, err := s.service.CalculateFixedCharges(ctx, &dto.CalculateFixedChargesParams{Subscription: &sub, PeriodStart: start, PeriodEnd: end})
			s.Require().NoError(err)
			s.Require().Len(april.LineItems, tc.count)
			s.True(april.TotalAmount.Equal(decimal.NewFromInt(tc.want)), "got %s", april.TotalAmount)
			may, err := s.service.CalculateFixedCharges(ctx, &dto.CalculateFixedChargesParams{Subscription: &sub, PeriodStart: end, PeriodEnd: end.AddDate(0, 1, 0)})
			s.Require().NoError(err)
			s.Require().Len(may.LineItems, 1)
			s.True(may.TotalAmount.Equal(decimal.NewFromInt(160)), "got %s", may.TotalAmount)
		})
	}
}

func (s *BillingServiceSuite) TestLatestPrepaidOpeningReplay() {
	ctx := s.GetContext()
	sub := *s.testData.subscription
	sub.PricingMode = types.SubscriptionPricingLatest
	start, end := sub.CurrentPeriodStart, sub.CurrentPeriodEnd
	rate := *s.testData.prices.fixed
	rate.ParentPriceID, rate.ID = rate.ID, types.GenerateUUIDWithPrefix("price")
	charge := &subscription.SubscriptionLineItem{PriceID: rate.ID, Price: &rate, InvoiceCadence: types.InvoiceCadenceAdvance}
	inv := &invoice.Invoice{
		ID: "inv_prepaid", SubscriptionID: &sub.ID, CustomerID: sub.CustomerID, Currency: sub.Currency,
		InvoiceStatus: types.InvoiceStatusFinalized, InvoiceType: types.InvoiceTypeSubscription, BaseModel: types.GetDefaultBaseModel(ctx),
		PeriodStart: lo.ToPtr(start.AddDate(0, -1, 0)), PeriodEnd: &start,
		LineItems: []*invoice.InvoiceLineItem{{
			ID: "ili_prepaid", InvoiceID: "inv_prepaid", SubscriptionID: &sub.ID, CustomerID: sub.CustomerID,
			PeriodStart: &start, PeriodEnd: &end, PriceID: &rate.ParentPriceID, Amount: decimal.NewFromInt(100), BaseModel: types.GetDefaultBaseModel(ctx),
		}},
	}
	s.Require().NoError(s.invoiceRepo.CreateWithLineItems(ctx, inv))
	params := &dto.FilterLineItemsToBeInvoicedParams{Subscription: &sub, PeriodStart: start, PeriodEnd: end, LineItems: []*subscription.SubscriptionLineItem{charge}}
	unbilled, err := s.service.FilterLineItemsToBeInvoiced(ctx, params)
	s.Require().NoError(err)
	s.Empty(unbilled)
	params.ExcludeInvoiceID = inv.ID
	unbilled, err = s.service.FilterLineItemsToBeInvoiced(ctx, params)
	s.Require().NoError(err)
	s.Require().Len(unbilled, 1)
}

func (s *BillingServiceSuite) TestSplitInvoicePeriodByLineItemCadence_FallsBackToInvoiceStartWhenNoAnchor() {
	// If sub.BillingAnchor is unset (older test fixtures / degenerate data),
	// fan-out anchors at invoicePeriodStart to preserve prior behavior.
	q3Start := time.Date(2026, 9, 30, 18, 30, 0, 0, time.UTC)
	q3End := time.Date(2026, 12, 31, 18, 30, 0, 0, time.UTC)
	sub := &subscription.Subscription{
		BillingPeriod:      types.BILLING_PERIOD_QUARTER,
		BillingPeriodCount: 1,
		Timezone:           "UTC",
		// BillingAnchor intentionally zero
	}
	item := &subscription.SubscriptionLineItem{
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
	}

	windows, err := splitInvoicePeriodByLineItemCadence(q3Start, q3End, item, sub)
	s.Require().NoError(err)
	s.Require().Len(windows, 3, "still exactly 3 windows even when the fallback anchor would otherwise drift")
	// With invoicePeriodStart anchor (day-30), monthly steps stay on day-30.
	// The last window is force-clamped to invoicePeriodEnd so no sliver leaks.
	s.Equal(q3Start, windows[0].Start)
	s.Equal(time.Date(2026, 10, 30, 18, 30, 0, 0, time.UTC), windows[0].End)
	s.Equal(time.Date(2026, 10, 30, 18, 30, 0, 0, time.UTC), windows[1].Start)
	s.Equal(time.Date(2026, 11, 30, 18, 30, 0, 0, time.UTC), windows[1].End)
	s.Equal(time.Date(2026, 11, 30, 18, 30, 0, 0, time.UTC), windows[2].Start)
	s.Equal(q3End, windows[2].End, "fallback path: last window force-clamps to invoicePeriodEnd instead of emitting a sliver")
}

// TestClassifyLineItems_MultiCadencePRD implements PRD E.5: ClassifyLineItems with M+Q+H line items.
// Sub starts Jan 1, current period = Mar 1 - Apr 1 (monthly sub). Verifies E.5.1 (three ARREAR), E.5.4 (Jan-Feb), E.5.5 (Jun-Jul).
func (s *BillingServiceSuite) TestClassifyLineItems_MultiCadencePRD() {
	ctx := s.GetContext()
	jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	mar1 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	apr1 := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	may1 := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	jun1 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	jul1 := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	s.BaseServiceTestSuite.ClearStores()
	cust := &customer.Customer{
		ID:         "cust_e5",
		ExternalID: "ext_e5",
		Name:       "E5",
		Email:      "e5@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, cust))
	pl := &plan.Plan{ID: "plan_e5", Name: "E5", BaseModel: types.GetDefaultBaseModel(ctx)}
	s.NoError(s.GetStores().PlanRepo.Create(ctx, pl))

	makeLI := func(period types.BillingPeriod, cadence types.InvoiceCadence, name string) *subscription.SubscriptionLineItem {
		return &subscription.SubscriptionLineItem{
			ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:     "sub_e5",
			CustomerID:         cust.ID,
			EntityID:           pl.ID,
			EntityType:         types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:    pl.Name,
			PriceID:            "price_" + name,
			PriceType:          types.PRICE_TYPE_FIXED,
			DisplayName:        name,
			Quantity:           decimal.NewFromInt(1),
			Currency:           "usd",
			BillingPeriod:      period,
			BillingPeriodCount: 1,
			InvoiceCadence:     cadence,
			StartDate:          jan1,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}
	}
	liM := makeLI(types.BILLING_PERIOD_MONTHLY, types.InvoiceCadenceArrear, "M")
	liQ := makeLI(types.BILLING_PERIOD_QUARTER, types.InvoiceCadenceArrear, "Q")
	liH := makeLI(types.BILLING_PERIOD_HALF_YEAR, types.InvoiceCadenceArrear, "H")

	sub := &subscription.Subscription{
		ID:                 "sub_e5",
		PlanID:             pl.ID,
		CustomerID:         cust.ID,
		StartDate:          jan1,
		BillingAnchor:      jan1,
		CurrentPeriodStart: mar1,
		CurrentPeriodEnd:   apr1,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		SubscriptionStatus: types.SubscriptionStatusActive,
		Timezone:           "UTC",
		ProrationBehavior:  types.ProrationBehaviorNone,
		BaseModel:          types.GetDefaultBaseModel(ctx),
		LineItems:          []*subscription.SubscriptionLineItem{liM, liQ, liH},
	}

	// E.5.1 / E.5.5: current period Mar 1 - Apr 1 -> M and Q in CurrentPeriodArrear, H not included (H end Jul 1)
	classification := s.service.ClassifyLineItems(&dto.ClassifyLineItemsParams{
		Subscription:       sub,
		CurrentPeriodStart: mar1,
		CurrentPeriodEnd:   apr1,
		NextPeriodStart:    apr1,
		NextPeriodEnd:      may1,
	})
	s.Require().NotNil(classification)
	s.Len(classification.CurrentPeriodArrear, 2, "E.5.1: Monthly and Quarterly ARREAR in current period")
	s.Len(classification.CurrentPeriodAdvance, 0)
	priceIDsArrear := make(map[string]bool)
	for _, it := range classification.CurrentPeriodArrear {
		priceIDsArrear[it.PriceID] = true
	}
	s.True(priceIDsArrear["price_M"])
	s.True(priceIDsArrear["price_Q"])
	s.Len(classification.NextPeriodAdvance, 0)

	// E.5.5: period Jun 1 - Jul 1 -> all three ARREAR (M, Q, H all have period end Jul 1)
	subJun := *sub
	subJun.CurrentPeriodStart = jun1
	subJun.CurrentPeriodEnd = jul1
	subJun.LineItems = sub.LineItems
	classificationJun := s.service.ClassifyLineItems(&dto.ClassifyLineItemsParams{
		Subscription:       &subJun,
		CurrentPeriodStart: jun1,
		CurrentPeriodEnd:   jul1,
		NextPeriodStart:    jul1,
		NextPeriodEnd:      time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC),
	})
	s.Require().NotNil(classificationJun)
	s.Len(classificationJun.CurrentPeriodArrear, 3, "E.5.5: Jun-Jul all three M, Q, H in CurrentPeriodArrear")
}
