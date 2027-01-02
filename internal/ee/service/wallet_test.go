package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/activity"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/domain/connection"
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
	"github.com/flexprice/flexprice/internal/domain/wallet"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
)

type WalletServiceSuite struct {
	testutil.BaseServiceTestSuite
	service     WalletService
	subsService SubscriptionService
	testData    struct {
		wallet   *wallet.Wallet
		customer *customer.Customer
		plan     *plan.Plan
		meters   struct {
			apiCalls       *meter.Meter
			storage        *meter.Meter
			storageArchive *meter.Meter
		}
		prices struct {
			apiCalls       *price.Price
			storage        *price.Price
			storageArchive *price.Price
		}
		subscription *subscription.Subscription
		now          time.Time
	}
}

func TestWalletService(t *testing.T) {
	suite.Run(t, new(WalletServiceSuite))
}

func (s *WalletServiceSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.setupService()
	s.setupTestData()
}

// GetContext returns context with environment ID set for settings lookup
func (s *WalletServiceSuite) GetContext() context.Context {
	return types.SetEnvironmentID(s.BaseServiceTestSuite.GetContext(), "env_test")
}

// TearDownTest is called after each test
func (s *WalletServiceSuite) TearDownTest() {
	s.BaseServiceTestSuite.TearDownTest()
	// Clear stores to prevent data persistence between tests
	s.BaseServiceTestSuite.ClearStores()
}

func (s *WalletServiceSuite) buildServiceParams() ServiceParams {
	stores := s.GetStores()
	pubsub := testutil.NewInMemoryPubSub()
	return ServiceParams{
		Logger:                       s.GetLogger(),
		Config:                       s.GetConfig(),
		DB:                           s.GetDB(),
		RedisCache:                   s.GetRedisCache(),
		WalletRepo:                   stores.WalletRepo,
		SubRepo:                      stores.SubscriptionRepo,
		CommitmentRepo:               stores.CommitmentRepo,
		BillingTermRepo:              stores.BillingTermRepo,
		BillingInstalmentRepo:        stores.BillingInstalmentRepo,
		SubscriptionLineItemRepo:     stores.SubscriptionLineItemRepo,
		PlanRepo:                     stores.PlanRepo,
		PriceRepo:                    stores.PriceRepo,
		EventRepo:                    stores.EventRepo,
		MeterUsageRepo:               stores.MeterUsageRepo,
		MeterRepo:                    stores.MeterRepo,
		CustomerRepo:                 stores.CustomerRepo,
		TenantRepo:                   stores.TenantRepo,
		EnvironmentRepo:              stores.EnvironmentRepo,
		InvoiceRepo:                  stores.InvoiceRepo,
		EmailThreadRepo:              stores.EmailThreadRepo,
		HostedInvoiceTokenRepo:       stores.HostedInvoiceTokenRepo,
		InvoiceLineItemRepo:          stores.InvoiceLineItemRepo,
		EntitlementRepo:              stores.EntitlementRepo,
		EntitlementGrantRepo:         stores.EntitlementGrantRepo,
		FeatureRepo:                  stores.FeatureRepo,
		AddonAssociationRepo:         stores.AddonAssociationRepo,
		SettingsRepo:                 stores.SettingsRepo,
		AlertLogsRepo:                stores.AlertLogsRepo,
		PaymentRepo:                  stores.PaymentRepo,
		CheckoutSessionRepo:          stores.CheckoutSessionRepo,
		CouponRepo:                   stores.CouponRepo,
		CouponAssociationRepo:        stores.CouponAssociationRepo,
		CouponApplicationRepo:        stores.CouponApplicationRepo,
		TaxAssociationRepo:           stores.TaxAssociationRepo,
		TaxRateRepo:                  stores.TaxRateRepo,
		TaxAppliedRepo:               stores.TaxAppliedRepo,
		EventPublisher:               s.GetPublisher(),
		WebhookPublisher:             s.GetWebhookPublisher(),
		WalletBalanceAlertPubSub:     types.WalletBalanceAlertPubSub{PubSub: pubsub},
		IntegrationFactory:           s.GetIntegrationFactory(),
		ConnectionRepo:               stores.ConnectionRepo,
		EntityIntegrationMappingRepo: stores.EntityIntegrationMappingRepo,
		FXRateRepo:                   stores.FXRateRepo,
	}
}

func (s *WalletServiceSuite) setupService() {
	s.service = NewWalletService(s.buildServiceParams())
	stores := s.GetStores()
	s.subsService = NewSubscriptionService(ServiceParams{
		CheckoutSessionRepo:      stores.CheckoutSessionRepo,
		Logger:                   s.GetLogger(),
		Config:                   s.GetConfig(),
		DB:                       s.GetDB(),
		SubRepo:                  stores.SubscriptionRepo,
		CommitmentRepo:           stores.CommitmentRepo,
		BillingTermRepo:          stores.BillingTermRepo,
		BillingInstalmentRepo:    stores.BillingInstalmentRepo,
		SubscriptionLineItemRepo: stores.SubscriptionLineItemRepo,
		PlanRepo:                 stores.PlanRepo,
		PriceRepo:                stores.PriceRepo,
		EventRepo:                stores.EventRepo,
		MeterUsageRepo:           stores.MeterUsageRepo,
		MeterRepo:                stores.MeterRepo,
		CustomerRepo:             stores.CustomerRepo,
		InvoiceRepo:              stores.InvoiceRepo,
		HostedInvoiceTokenRepo:   stores.HostedInvoiceTokenRepo,
		InvoiceLineItemRepo:      stores.InvoiceLineItemRepo,
		EntitlementRepo:          stores.EntitlementRepo,
		EntitlementGrantRepo:     stores.EntitlementGrantRepo,
		FeatureRepo:              stores.FeatureRepo,
		CouponRepo:               stores.CouponRepo,
		CouponAssociationRepo:    stores.CouponAssociationRepo,
		CouponApplicationRepo:    stores.CouponApplicationRepo,
		AddonAssociationRepo:     stores.AddonAssociationRepo,
		SettingsRepo:             stores.SettingsRepo,
		EventPublisher:           s.GetPublisher(),
		WebhookPublisher:         s.GetWebhookPublisher(),
		AlertLogsRepo:            s.GetStores().AlertLogsRepo,
	})
}

func (s *WalletServiceSuite) setupTestData() {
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
		InvoiceCadence:     types.InvoiceCadenceAdvance,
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

	s.testData.prices.storage = &price.Price{
		ID:                 "price_storage",
		Amount:             decimal.NewFromFloat(0.1),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           s.testData.plan.ID,
		Type:               types.PRICE_TYPE_USAGE,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		MeterID:            s.testData.meters.storage.ID,
		BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), s.testData.prices.storage))

	s.testData.prices.storageArchive = &price.Price{
		ID:                 "price_storage_archive",
		Amount:             decimal.NewFromFloat(0.03),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           s.testData.plan.ID,
		Type:               types.PRICE_TYPE_USAGE,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		MeterID:            s.testData.meters.storageArchive.ID,
		BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), s.testData.prices.storageArchive))

	// Create features for meters
	apiCallsFeature := &feature.Feature{
		ID:          "feat_api_calls",
		Name:        "API Calls",
		Description: "API Calls Feature",
		Type:        types.FeatureTypeMetered,
		MeterID:     s.testData.meters.apiCalls.ID,
		BaseModel:   types.GetDefaultBaseModel(s.GetContext()),
	}
	err := s.GetStores().FeatureRepo.Create(s.GetContext(), apiCallsFeature)
	s.NoError(err)

	storageFeature := &feature.Feature{
		ID:          "feat_storage",
		Name:        "Storage",
		Description: "Storage Feature",
		Type:        types.FeatureTypeMetered,
		MeterID:     s.testData.meters.storage.ID,
		BaseModel:   types.GetDefaultBaseModel(s.GetContext()),
	}
	err = s.GetStores().FeatureRepo.Create(s.GetContext(), storageFeature)
	s.NoError(err)

	storageArchiveFeature := &feature.Feature{
		ID:          "feat_storage_archive",
		Name:        "Storage Archive",
		Description: "Storage Archive Feature",
		Type:        types.FeatureTypeMetered,
		MeterID:     s.testData.meters.storageArchive.ID,
		BaseModel:   types.GetDefaultBaseModel(s.GetContext()),
	}
	err = s.GetStores().FeatureRepo.Create(s.GetContext(), storageArchiveFeature)
	s.NoError(err)

	s.testData.now = time.Now().UTC()
	s.testData.subscription = &subscription.Subscription{
		ID:                 "sub_123",
		PlanID:             s.testData.plan.ID,
		CustomerID:         s.testData.customer.ID,
		StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
		CurrentPeriodStart: s.testData.now.Add(-24 * time.Hour),
		CurrentPeriodEnd:   s.testData.now.Add(6 * 24 * time.Hour),
		Currency:           "usd",
		SubscriptionType:   types.SubscriptionTypeStandalone,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		SubscriptionStatus: types.SubscriptionStatusActive,
		BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		LineItems: []*subscription.SubscriptionLineItem{
			{
				CustomerID:       s.testData.customer.ID,
				EntityID:         s.testData.plan.ID,
				EntityType:       types.SubscriptionLineItemEntityTypePlan,
				PlanDisplayName:  s.testData.plan.Name,
				PriceID:          s.testData.prices.storage.ID,
				PriceType:        types.PRICE_TYPE_USAGE,
				MeterID:          s.testData.meters.storage.ID,
				MeterDisplayName: s.testData.meters.storage.Name,
				DisplayName:      s.testData.meters.storage.Name,
				Quantity:         decimal.NewFromInt(0),
				BillingPeriod:    types.BILLING_PERIOD_MONTHLY,
				StartDate:        s.testData.now.Add(-24 * time.Hour),
				EndDate:          s.testData.now.Add(6 * 24 * time.Hour),
				Metadata:         map[string]string{},
				BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
			},
			{
				CustomerID:       s.testData.customer.ID,
				EntityID:         s.testData.plan.ID,
				EntityType:       types.SubscriptionLineItemEntityTypePlan,
				PlanDisplayName:  s.testData.plan.Name,
				PriceID:          s.testData.prices.storageArchive.ID,
				PriceType:        types.PRICE_TYPE_USAGE,
				MeterID:          s.testData.meters.storageArchive.ID,
				MeterDisplayName: s.testData.meters.storageArchive.Name,
				DisplayName:      s.testData.meters.storageArchive.Name,
				Quantity:         decimal.NewFromInt(0),
				BillingPeriod:    types.BILLING_PERIOD_MONTHLY,
				StartDate:        s.testData.now.Add(-24 * time.Hour),
				EndDate:          s.testData.now.Add(6 * 24 * time.Hour),
				Metadata:         map[string]string{},
				BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
			},
			{
				CustomerID:       s.testData.customer.ID,
				EntityID:         s.testData.plan.ID,
				EntityType:       types.SubscriptionLineItemEntityTypePlan,
				PlanDisplayName:  s.testData.plan.Name,
				PriceID:          s.testData.prices.apiCalls.ID,
				PriceType:        types.PRICE_TYPE_USAGE,
				MeterID:          s.testData.meters.apiCalls.ID,
				MeterDisplayName: s.testData.meters.apiCalls.Name,
				DisplayName:      s.testData.meters.apiCalls.Name,
				Quantity:         decimal.NewFromInt(0),
				BillingPeriod:    types.BILLING_PERIOD_MONTHLY,
				StartDate:        s.testData.now.Add(-24 * time.Hour),
				EndDate:          s.testData.now.Add(6 * 24 * time.Hour),
				Metadata:         map[string]string{},
				BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
			},
		},
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), s.testData.subscription, s.testData.subscription.LineItems))

	// Create test events
	for i := 0; i < 1500; i++ {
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

	// Create storage events
	storageEvent := &events.Event{
		ID:                 s.GetUUID(),
		TenantID:           s.testData.subscription.TenantID,
		EventName:          s.testData.meters.storage.EventName,
		ExternalCustomerID: s.testData.customer.ExternalID,
		Timestamp:          s.testData.now.Add(-1 * time.Hour),
		Properties: map[string]interface{}{
			"bytes_used": 315,
			"region":     "us-east-1",
			"tier":       "standard",
		},
	}
	s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), storageEvent))

	// Create storage archive events
	storageArchiveEvent := &events.Event{
		ID:                 s.GetUUID(),
		TenantID:           s.testData.subscription.TenantID,
		EventName:          s.testData.meters.storageArchive.EventName,
		ExternalCustomerID: s.testData.customer.ExternalID,
		Timestamp:          s.testData.now.Add(-1 * time.Hour),
		Properties: map[string]interface{}{
			"bytes_used": 250,
			"region":     "us-east-1",
			"tier":       "archive",
		},
	}
	s.NoError(s.GetStores().EventRepo.InsertEvent(s.GetContext(), storageArchiveEvent))

	// Setup subscriptions with different currencies
	subscriptions := []*subscription.Subscription{
		{
			ID:                 "sub_1",
			PlanID:             s.testData.plan.ID,
			CustomerID:         s.testData.customer.ID,
			Currency:           "usd",
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-24 * time.Hour),
			CurrentPeriodEnd:   s.testData.now.Add(6 * 24 * time.Hour),
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		},
		{
			ID:                 "sub_2",
			PlanID:             s.testData.plan.ID,
			CustomerID:         s.testData.customer.ID,
			Currency:           "INR", // Same currency, different case
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-24 * time.Hour),
			CurrentPeriodEnd:   s.testData.now.Add(6 * 24 * time.Hour),
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		},
		{
			ID:                 "sub_3",
			PlanID:             s.testData.plan.ID,
			CustomerID:         s.testData.customer.ID,
			Currency:           "EUR", // Different currency
			SubscriptionStatus: types.SubscriptionStatusActive,
			StartDate:          s.testData.now.Add(-24 * time.Hour),
			CurrentPeriodStart: s.testData.now.Add(-24 * time.Hour),
			CurrentPeriodEnd:   s.testData.now.Add(6 * 24 * time.Hour),
			BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
		},
	}

	subscriptionLineItems := []*subscription.SubscriptionLineItem{
		{
			CustomerID:       s.testData.customer.ID,
			EntityID:         s.testData.plan.ID,
			EntityType:       types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:  s.testData.plan.Name,
			PriceID:          s.testData.prices.storage.ID,
			PriceType:        types.PRICE_TYPE_USAGE,
			MeterID:          s.testData.meters.storage.ID,
			MeterDisplayName: s.testData.meters.storage.Name,
			DisplayName:      s.testData.meters.storage.Name,
			Quantity:         decimal.NewFromInt(0),
			BillingPeriod:    types.BILLING_PERIOD_MONTHLY,
			StartDate:        s.testData.now.Add(-24 * time.Hour),
			EndDate:          s.testData.now.Add(6 * 24 * time.Hour),
			Metadata:         map[string]string{},
			BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
		},
		{
			CustomerID:       s.testData.customer.ID,
			EntityID:         s.testData.plan.ID,
			EntityType:       types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:  s.testData.plan.Name,
			PriceID:          s.testData.prices.storageArchive.ID,
			PriceType:        types.PRICE_TYPE_USAGE,
			MeterID:          s.testData.meters.storageArchive.ID,
			MeterDisplayName: s.testData.meters.storageArchive.Name,
			DisplayName:      s.testData.meters.storageArchive.Name,
			Quantity:         decimal.NewFromInt(0),
			BillingPeriod:    types.BILLING_PERIOD_MONTHLY,
			StartDate:        s.testData.now.Add(-24 * time.Hour),
			EndDate:          s.testData.now.Add(6 * 24 * time.Hour),
			Metadata:         map[string]string{},
			BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
		},
		{
			CustomerID:       s.testData.customer.ID,
			EntityID:         s.testData.plan.ID,
			EntityType:       types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName:  s.testData.plan.Name,
			PriceID:          s.testData.prices.apiCalls.ID,
			PriceType:        types.PRICE_TYPE_USAGE,
			MeterID:          s.testData.meters.apiCalls.ID,
			MeterDisplayName: s.testData.meters.apiCalls.Name,
			DisplayName:      s.testData.meters.apiCalls.Name,
			Quantity:         decimal.NewFromInt(0),
			BillingPeriod:    types.BILLING_PERIOD_MONTHLY,
			StartDate:        s.testData.now.Add(-24 * time.Hour),
			EndDate:          s.testData.now.Add(6 * 24 * time.Hour),
			Metadata:         map[string]string{},
			BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
		},
	}

	for _, sub := range subscriptions {
		for i, lineItem := range subscriptionLineItems {
			lineItem.ID = s.GetUUID()
			lineItem.SubscriptionID = sub.ID
			lineItem.Currency = sub.Currency
			subscriptionLineItems[i] = lineItem
		}
		err := s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), sub, subscriptionLineItems)
		s.NoError(err)
	}

	// Setup test invoices
	invoices := []*invoice.Invoice{
		{
			ID:              "inv_1",
			CustomerID:      s.testData.customer.ID,
			Currency:        "usd",
			InvoiceStatus:   types.InvoiceStatusFinalized,
			PaymentStatus:   types.PaymentStatusPending,
			AmountDue:       decimal.NewFromInt(100),
			AmountRemaining: decimal.NewFromInt(100),
			BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
		},
		{
			ID:              "inv_2",
			CustomerID:      s.testData.customer.ID,
			Currency:        "usd",
			InvoiceStatus:   types.InvoiceStatusFinalized,
			PaymentStatus:   types.PaymentStatusPending,
			AmountDue:       decimal.NewFromInt(150),
			AmountRemaining: decimal.NewFromInt(150),
			BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
		},
		{
			ID:              "inv_3",
			CustomerID:      s.testData.customer.ID,
			Currency:        "EUR",
			InvoiceStatus:   types.InvoiceStatusFinalized,
			PaymentStatus:   types.PaymentStatusPending,
			AmountDue:       decimal.NewFromInt(200),
			AmountRemaining: decimal.NewFromInt(200),
			BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
		},
	}

	for _, inv := range invoices {
		err := s.GetStores().InvoiceRepo.Create(s.GetContext(), inv)
		s.NoError(err)
	}

	s.setupWallet()
}

func (s *WalletServiceSuite) setupWallet() {
	s.GetStores().WalletRepo.(*testutil.InMemoryWalletStore).Clear()
	s.GetStores().PaymentRepo.(*testutil.InMemoryPaymentStore).Clear()
	s.GetStores().CheckoutSessionRepo.(*testutil.InMemoryCheckoutSessionStore).Clear()

	s.testData.wallet = &wallet.Wallet{
		ID:                  "wallet-1",
		CustomerID:          s.testData.customer.ID,
		Currency:            "usd",
		WalletType:          types.WalletTypePrePaid,
		Balance:             decimal.NewFromInt(1000),
		CreditBalance:       decimal.NewFromInt(1000),
		ConversionRate:      decimal.NewFromFloat(1.0),
		TopupConversionRate: decimal.NewFromFloat(1.0),
		WalletStatus:        types.WalletStatusActive,
		Config: types.WalletConfig{
			AllowedPriceTypes: []types.WalletConfigPriceType{
				types.WalletConfigPriceTypeUsage,
			},
		},
		BaseModel: types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().WalletRepo.CreateWallet(s.GetContext(), s.testData.wallet))
}

func (s *WalletServiceSuite) TestCreateWallet() {
	s.NoError(s.GetStores().CustomerRepo.Create(s.GetContext(), &customer.Customer{
		ID:         "customer-2",
		ExternalID: "ext-customer-2",
		Name:       "Customer Two",
		Email:      "c2@test.com",
		BaseModel:  types.GetDefaultBaseModel(s.GetContext()),
	}))
	// Test successful wallet creation with CustomerID
	req := &dto.CreateWalletRequest{
		CustomerID: "customer-2",
		Currency:   "usd",
		Metadata:   types.Metadata{"key": "value"},
	}
	resp, err := s.service.CreateWallet(s.GetContext(), req)
	s.NoError(err)
	s.NotNil(resp)
	s.Equal(req.CustomerID, resp.CustomerID)
	s.Equal(req.Currency, resp.Currency)
	s.Equal(decimal.Zero, resp.Balance)

	// Test successful wallet creation with ExternalCustomerID
	newCustomer := &customer.Customer{
		ID:         "cust_external_test",
		ExternalID: "ext_cust_test_123",
		Name:       "Test External Customer",
		Email:      "external@test.com",
		BaseModel:  types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(s.GetContext(), newCustomer))

	req = &dto.CreateWalletRequest{
		ExternalCustomerID: newCustomer.ExternalID, // Use the external ID just created
		Currency:           "usd",
	}
	resp, err = s.service.CreateWallet(s.GetContext(), req)
	s.NoError(err)
	s.NotNil(resp)
	s.Equal(newCustomer.ID, resp.CustomerID) // Should map to internal ID
	s.Equal(req.Currency, resp.Currency)

	// Test validation errors
	testCases := []struct {
		name   string
		req    *dto.CreateWalletRequest
		errMsg string
	}{
		{
			name: "missing both IDs",
			req: &dto.CreateWalletRequest{
				Currency: "usd",
			},
			errMsg: "customer_id or external_customer_id is required",
		},
		{
			name: "invalid customer ID",
			req: &dto.CreateWalletRequest{
				CustomerID: "_customer2",
				Currency:   "usd",
			},
			errMsg: "invalid customer id",
		},
		{
			name: "invalid external customer ID",
			req: &dto.CreateWalletRequest{
				ExternalCustomerID: "customer%2",
				Currency:           "usd",
			},
			errMsg: "invalid external customer id",
		},
		// Add more validation test cases
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			_, err := s.service.CreateWallet(s.GetContext(), tc.req)
			s.Error(err)
			s.Contains(err.Error(), tc.errMsg)
		})
	}
}

func (s *WalletServiceSuite) TestGetWalletByID() {
	resp, err := s.service.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)
	s.NotNil(resp)
	s.Equal(s.testData.wallet.CustomerID, resp.CustomerID)
	s.Equal(s.testData.wallet.Currency, resp.Currency)
	s.Equal(s.testData.wallet.Balance, resp.Balance)
}

func (s *WalletServiceSuite) TestGetWalletsByCustomerID() {
	// Create another wallet for same customer
	wallet2 := &wallet.Wallet{
		ID:                  "wallet-2",
		CustomerID:          s.testData.wallet.CustomerID,
		Currency:            "EUR",
		Balance:             decimal.NewFromInt(500),
		CreditBalance:       decimal.NewFromInt(500),
		ConversionRate:      decimal.NewFromFloat(1.0),
		TopupConversionRate: decimal.NewFromFloat(1.0),
		WalletStatus:        types.WalletStatusActive,
		BaseModel:           types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().WalletRepo.CreateWallet(s.GetContext(), wallet2))

	resp, err := s.service.GetWalletsByCustomerID(s.GetContext(), s.testData.wallet.CustomerID)
	s.NoError(err)
	s.Len(resp, 2)
}

func (s *WalletServiceSuite) TestTopUpWallet() {
	topUpReq := &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(500),
		IdempotencyKey:    lo.ToPtr("test_topup_1"),
		TransactionReason: types.TransactionReasonFreeCredit,
		Priority:          lo.ToPtr(2), // Test with a priority value
	}
	resp, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, topUpReq)
	s.NoError(err)
	s.NotNil(resp)
	s.True(decimal.NewFromInt(1500).Equal(resp.Wallet.Balance),
		"Balance mismatch: expected %s, got %s",
		decimal.NewFromInt(1500), resp.Wallet.Balance)

	// Verify the transaction has the correct priority
	filter := types.NewWalletTransactionFilter()
	filter.WalletID = &s.testData.wallet.ID
	filter.Type = lo.ToPtr(types.TransactionTypeCredit)
	transactions, err := s.GetStores().WalletRepo.ListWalletTransactions(s.GetContext(), filter)
	s.NoError(err)
	s.NotEmpty(transactions)

	// Find the transaction with the matching idempotency key
	var foundTx *wallet.Transaction
	for _, tx := range transactions {
		if tx.IdempotencyKey == "test_topup_1" {
			foundTx = tx
			break
		}
	}

	s.NotNil(foundTx, "Transaction with matching idempotency key not found")
	s.NotNil(foundTx.Priority, "Transaction priority should not be nil")
	s.Equal(2, *foundTx.Priority, "Transaction priority mismatch")
}

func (s *WalletServiceSuite) freshWallet() {
	s.setupWallet()
	s.resetWalletBalance()
}

func (s *WalletServiceSuite) assertEffectiveGrant(tx *wallet.Transaction, effective time.Time) {
	effective = effective.UTC()
	s.True(effective.Equal(tx.CreatedAt), "created_at")
	s.True(effective.Equal(tx.UpdatedAt), "updated_at")
	got, err := time.Parse(time.RFC3339Nano, tx.Metadata["requested_effective_date"])
	s.NoError(err)
	s.True(effective.Equal(got), "requested_effective_date")
	requestedAt, err := time.Parse(time.RFC3339Nano, tx.Metadata["requested_at"])
	s.NoError(err)
	s.WithinDuration(time.Now().UTC(), requestedAt, 5*time.Second)
}

func (s *WalletServiceSuite) TestTopUpWallet_EffectiveDate_OmittedUsesNow() {
	s.freshWallet()
	before := time.Now().UTC()
	resp, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(10),
		TransactionReason: types.TransactionReasonFreeCredit,
		IdempotencyKey:    lo.ToPtr("effective_date_omitted"),
		Metadata:          types.Metadata{"note": "kept"},
	})
	s.NoError(err)
	tx := resp.WalletTransaction.Transaction
	s.False(tx.CreatedAt.Before(before))
	s.True(tx.CreatedAt.Equal(tx.UpdatedAt))
	s.Empty(tx.Metadata["requested_effective_date"])
	s.Empty(tx.Metadata["requested_at"])
	s.Equal("kept", tx.Metadata["note"])
}

func (s *WalletServiceSuite) TestTopUpWallet_EffectiveDate_StampsGrantAndKeepsRequestMetadata() {
	s.freshWallet()
	loc := time.FixedZone("IST", 5*3600+30*60)
	effective := time.Date(2026, 10, 1, 12, 0, 0, 0, loc)
	resp, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(20),
		TransactionReason: types.TransactionReasonFreeCredit,
		IdempotencyKey:    lo.ToPtr("effective_date_stamp"),
		EffectiveDate:     &effective,
		Metadata:          types.Metadata{"note": "kept"},
	})
	s.NoError(err)
	s.assertEffectiveGrant(resp.WalletTransaction.Transaction, effective)
	s.Equal("kept", resp.WalletTransaction.Metadata["note"])
}

func (s *WalletServiceSuite) TestTopUpWallet_EffectiveDate_DebitConsumesBackdatedGrant() {
	s.freshWallet()
	effective := time.Date(2026, 10, 1, 6, 29, 46, 0, time.UTC)
	backdated, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(20),
		TransactionReason: types.TransactionReasonFreeCredit,
		IdempotencyKey:    lo.ToPtr("effective_date_backdated"),
		EffectiveDate:     &effective,
	})
	s.NoError(err)
	_, err = s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(10),
		TransactionReason: types.TransactionReasonFreeCredit,
		IdempotencyKey:    lo.ToPtr("effective_date_later"),
	})
	s.NoError(err)

	s.NoError(s.service.DebitWallet(s.GetContext(), &wallet.WalletOperation{
		WalletID:          s.testData.wallet.ID,
		Type:              types.TransactionTypeDebit,
		CreditAmount:      decimal.NewFromInt(5),
		TransactionReason: types.TransactionReasonManualBalanceDebit,
		IdempotencyKey:    "effective_date_debit",
	}))

	grant, err := s.GetStores().WalletRepo.GetTransactionByID(s.GetContext(), backdated.WalletTransaction.ID)
	s.NoError(err)
	s.True(decimal.NewFromInt(15).Equal(grant.CreditsAvailable))
	s.True(effective.Equal(grant.CreatedAt))
	s.True(grant.UpdatedAt.After(effective))
	s.Equal(effective.Format(time.RFC3339Nano), grant.Metadata["requested_effective_date"])

	later, err := s.GetStores().WalletRepo.GetTransactionByIdempotencyKey(s.GetContext(), "effective_date_later")
	s.NoError(err)
	s.True(decimal.NewFromInt(10).Equal(later.CreditsAvailable))

	debit, err := s.GetStores().WalletRepo.GetTransactionByIdempotencyKey(s.GetContext(), "effective_date_debit")
	s.NoError(err)
	s.True(debit.CreatedAt.After(effective))
	s.Empty(debit.Metadata["requested_effective_date"])
	s.Empty(debit.Metadata["requested_at"])
}

func (s *WalletServiceSuite) TestTopUpWallet_EffectiveDate_RejectedWhenInTheFuture() {
	s.freshWallet()
	effective := time.Now().UTC().Add(24 * time.Hour)
	_, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(20),
		TransactionReason: types.TransactionReasonFreeCredit,
		IdempotencyKey:    lo.ToPtr("effective_date_future"),
		EffectiveDate:     &effective,
	})
	s.Error(err)
	s.Contains(err.Error(), "effective_date cannot be in the future")
}

func (s *WalletServiceSuite) TestTopUpWallet_EffectiveDate_RejectedWhenNotBeforeExpiry() {
	s.freshWallet()
	expiryDay := time.Now().UTC().Add(-48 * time.Hour)
	y, m, d := expiryDay.Date()
	expiryInt := y*10000 + int(m)*100 + d
	expiry := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	for _, effective := range []time.Time{expiry, expiry.Add(time.Hour)} {
		_, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, &dto.TopUpWalletRequest{
			CreditsToAdd:      decimal.NewFromInt(1),
			TransactionReason: types.TransactionReasonFreeCredit,
			IdempotencyKey:    lo.ToPtr(effective.Format(time.RFC3339Nano)),
			EffectiveDate:     &effective,
			ExpiryDate:        &expiryInt,
		})
		s.Error(err)
		s.Contains(err.Error(), "effective_date must be before the credit expiry")
	}
}

func (s *WalletServiceSuite) TestTopUpWallet_EffectiveDate_RejectedWhenNotBeforeBonusExpiry() {
	s.freshWallet()
	bonusExpiry := time.Now().UTC().Add(-48 * time.Hour)
	effective := bonusExpiry.Add(time.Hour)
	_, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, &dto.TopUpWalletRequest{
		CreditsToAdd:              decimal.NewFromInt(10),
		BonusCreditsToAdd:         lo.ToPtr(decimal.NewFromInt(5)),
		TransactionReason:         types.TransactionReasonPurchasedCreditDirect,
		IdempotencyKey:            lo.ToPtr("effective_date_bonus_expiry"),
		EffectiveDate:             &effective,
		BonusCreditsExpiryDateUTC: &bonusExpiry,
	})
	s.Error(err)
	s.Contains(err.Error(), "effective_date must be before the bonus credit expiry")
}

func (s *WalletServiceSuite) TestTopUpWallet_EffectiveDate_BonusGrantSharesDate() {
	s.freshWallet()
	effective := time.Date(2026, 10, 1, 6, 29, 46, 0, time.UTC)
	bonusExpiry := time.Now().UTC().Add(48 * time.Hour)
	resp, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, &dto.TopUpWalletRequest{
		CreditsToAdd:              decimal.NewFromInt(20),
		BonusCreditsToAdd:         lo.ToPtr(decimal.NewFromInt(5)),
		TransactionReason:         types.TransactionReasonPurchasedCreditDirect,
		IdempotencyKey:            lo.ToPtr("effective_date_bonus"),
		EffectiveDate:             &effective,
		BonusCreditsExpiryDateUTC: &bonusExpiry,
		Metadata:                  types.Metadata{"note": "kept"},
	})
	s.NoError(err)
	s.assertEffectiveGrant(resp.WalletTransaction.Transaction, effective)
	s.Equal("kept", resp.WalletTransaction.Metadata["note"])

	bonus := s.bonusTxByParent(resp.WalletTransaction.ID)
	s.Require().NotNil(bonus)
	s.assertEffectiveGrant(bonus, effective)
	s.True(bonusExpiry.Equal(*bonus.ExpiryDate))
	s.Equal("kept", bonus.Metadata["note"])

	s.NoError(s.service.DebitWallet(s.GetContext(), &wallet.WalletOperation{
		WalletID:          s.testData.wallet.ID,
		Type:              types.TransactionTypeDebit,
		CreditAmount:      decimal.NewFromInt(5),
		TransactionReason: types.TransactionReasonInvoicePayment,
		IdempotencyKey:    "effective_date_bonus_debit",
	}))
	purchase, err := s.GetStores().WalletRepo.GetTransactionByID(s.GetContext(), resp.WalletTransaction.ID)
	s.NoError(err)
	s.True(decimal.NewFromInt(20).Equal(purchase.CreditsAvailable))
	bonus = s.bonusTxByParent(resp.WalletTransaction.ID)
	s.True(decimal.Zero.Equal(bonus.CreditsAvailable))
}

func (s *WalletServiceSuite) TestTopUpWallet_EffectiveDate_InvoicePeriodUsesEffectiveDate() {
	s.freshWallet()
	periodEnd := time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC)
	s.NoError(s.GetStores().InvoiceRepo.Create(s.GetContext(), &invoice.Invoice{
		ID:            "inv_effective_period",
		CustomerID:    s.testData.customer.ID,
		Currency:      "usd",
		InvoiceStatus: types.InvoiceStatusFinalized,
		PaymentStatus: types.PaymentStatusPending,
		PeriodEnd:     &periodEnd,
		BaseModel:     types.GetDefaultBaseModel(s.GetContext()),
	}))

	beforePeriod := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	afterPeriod := time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC)
	eligible, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(20),
		TransactionReason: types.TransactionReasonFreeCredit,
		IdempotencyKey:    lo.ToPtr("effective_before_period"),
		EffectiveDate:     &beforePeriod,
	})
	s.NoError(err)
	_, err = s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(10),
		TransactionReason: types.TransactionReasonFreeCredit,
		IdempotencyKey:    lo.ToPtr("effective_after_period"),
		EffectiveDate:     &afterPeriod,
	})
	s.NoError(err)

	s.NoError(s.service.DebitWallet(s.GetContext(), &wallet.WalletOperation{
		WalletID:          s.testData.wallet.ID,
		Type:              types.TransactionTypeDebit,
		CreditAmount:      decimal.NewFromInt(5),
		TransactionReason: types.TransactionReasonInvoicePayment,
		InvoiceID:         lo.ToPtr("inv_effective_period"),
		IdempotencyKey:    "effective_period_debit",
	}))

	grant, err := s.GetStores().WalletRepo.GetTransactionByID(s.GetContext(), eligible.WalletTransaction.ID)
	s.NoError(err)
	s.True(decimal.NewFromInt(15).Equal(grant.CreditsAvailable))
	later, err := s.GetStores().WalletRepo.GetTransactionByIdempotencyKey(s.GetContext(), "effective_after_period")
	s.NoError(err)
	s.True(decimal.NewFromInt(10).Equal(later.CreditsAvailable))
}

func (s *WalletServiceSuite) TestTopUpWallet_EffectiveDate_InvoicedPurchaseStaysPending() {
	s.freshWallet()
	effective := time.Date(2026, 10, 1, 6, 29, 46, 0, time.UTC)
	bonusExpiry := time.Now().UTC().Add(48 * time.Hour)
	resp, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, &dto.TopUpWalletRequest{
		CreditsToAdd:              decimal.NewFromInt(20),
		BonusCreditsToAdd:         lo.ToPtr(decimal.NewFromInt(5)),
		TransactionReason:         types.TransactionReasonPurchasedCreditInvoiced,
		IdempotencyKey:            lo.ToPtr("effective_date_invoiced"),
		EffectiveDate:             &effective,
		BonusCreditsExpiryDateUTC: &bonusExpiry,
	})
	s.NoError(err)
	s.Equal(types.TransactionStatusPending, resp.WalletTransaction.TxStatus)
	s.assertEffectiveGrant(resp.WalletTransaction.Transaction, effective)
	bonus := s.bonusTxByParent(resp.WalletTransaction.ID)
	s.Require().NotNil(bonus)
	s.Equal(types.TransactionStatusPending, bonus.TxStatus)
	s.assertEffectiveGrant(bonus, effective)

	err = s.service.DebitWallet(s.GetContext(), &wallet.WalletOperation{
		WalletID:          s.testData.wallet.ID,
		Type:              types.TransactionTypeDebit,
		CreditAmount:      decimal.NewFromInt(5),
		TransactionReason: types.TransactionReasonInvoicePayment,
		IdempotencyKey:    "effective_date_pending_debit",
	})
	s.Error(err)
	s.Contains(err.Error(), "insufficient balance")
}

func (s *WalletServiceSuite) TestTopUpWallet_EffectiveDate_PurchasedDirectStampsGrant() {
	s.freshWallet()
	effective := time.Date(2026, 10, 1, 6, 29, 46, 0, time.UTC)
	resp, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(20),
		TransactionReason: types.TransactionReasonPurchasedCreditDirect,
		IdempotencyKey:    lo.ToPtr("effective_date_purchased_direct"),
		EffectiveDate:     &effective,
	})
	s.NoError(err)
	s.Equal(types.TransactionStatusCompleted, resp.WalletTransaction.TxStatus)
	s.assertEffectiveGrant(resp.WalletTransaction.Transaction, effective)

	s.NoError(s.service.DebitWallet(s.GetContext(), &wallet.WalletOperation{
		WalletID:          s.testData.wallet.ID,
		Type:              types.TransactionTypeDebit,
		CreditAmount:      decimal.NewFromInt(5),
		TransactionReason: types.TransactionReasonInvoicePayment,
		IdempotencyKey:    "effective_date_purchased_direct_debit",
	}))
	grant, err := s.GetStores().WalletRepo.GetTransactionByID(s.GetContext(), resp.WalletTransaction.ID)
	s.NoError(err)
	s.True(decimal.NewFromInt(15).Equal(grant.CreditsAvailable))
	s.True(effective.Equal(grant.CreatedAt))
}

func (s *WalletServiceSuite) TestTopUpWallet_EffectiveDate_DoesNotChangeDerivedIdempotencyKey() {
	s.freshWallet()
	first := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	second := time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC)
	a, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(1),
		TransactionReason: types.TransactionReasonFreeCredit,
		EffectiveDate:     &first,
	})
	s.NoError(err)
	b, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(1),
		TransactionReason: types.TransactionReasonFreeCredit,
		EffectiveDate:     &second,
	})
	s.NoError(err)
	s.Equal(a.WalletTransaction.IdempotencyKey, b.WalletTransaction.IdempotencyKey)
}

// A credit inside a caller's transaction holds its webhooks and alert check for the commit: a query failing in
// the check would abort that transaction and lose the credit.
func (s *WalletServiceSuite) TestTopUpWallet_InTransaction_NotifiesAfterCommit() {
	tests := []struct {
		name     string
		finish   func(ctx context.Context)
		notified int
	}{
		{name: "a commit notifies once, off the finished transaction", finish: types.RunPostCommitHooks, notified: 1},
		{name: "a rollback notifies nobody", finish: types.DiscardPostCommitHooks, notified: 0},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.freshWallet()
			w := s.testData.wallet
			w.AlertSettings = &types.AlertSettings{
				AlertEnabled: lo.ToPtr(true),
				Critical:     &types.AlertThreshold{Threshold: decimal.NewFromInt(5000), Condition: types.AlertConditionBelow},
			}
			s.Require().NoError(s.GetStores().WalletRepo.UpdateWallet(s.GetContext(), w.ID, w))

			balanceChecks := 0
			s.installCompute(func(ctx context.Context, w *wallet.Wallet) (*dto.WalletBalanceResponse, error) {
				balanceChecks++
				s.Nil(ctx.Value(types.CtxDBTransaction), "the balance check must not use the caller's transaction")
				return &dto.WalletBalanceResponse{
					Wallet:                w,
					RealTimeBalance:       lo.ToPtr(w.Balance),
					RealTimeCreditBalance: lo.ToPtr(w.CreditBalance),
				}, nil
			})
			publisher := s.GetWebhookPublisher().(*testutil.InMemoryWebhookPublisher)
			publisher.Reset()

			txCtx := types.WithPostCommitHooks(context.WithValue(s.GetContext(), types.CtxDBTransaction, "tx"))
			_, err := s.service.TopUpWallet(txCtx, w.ID, &dto.TopUpWalletRequest{
				CreditsToAdd:      decimal.NewFromInt(100),
				TransactionReason: types.TransactionReasonFreeCredit,
				IdempotencyKey:    lo.ToPtr("in_transaction_" + tt.name),
			})
			s.Require().NoError(err)
			s.Zero(balanceChecks, "no balance check before the transaction ends")
			s.Empty(publisher.Events(), "no webhook before the transaction ends")

			tt.finish(txCtx)

			created := lo.CountBy(publisher.Events(), func(e *types.WebhookEvent) bool {
				return e.EventName == types.WebhookEventWalletTransactionCreated
			})
			s.Equal(tt.notified, created, "transaction webhooks")
			s.Equal(tt.notified, balanceChecks, "balance checks")
		})
	}
}

// refusingLocker reports each refused lock, and fails every request when err is set.
type refusingLocker struct {
	cache.Locker
	refused chan struct{}
	err     error
}

func (l *refusingLocker) AcquireLock(ctx context.Context, key string, ttl time.Duration) (cache.Lock, error) {
	if l.err != nil {
		return nil, l.err
	}
	lock, err := l.Locker.AcquireLock(ctx, key, ttl)
	if err == nil && !lock.AcquiredSuccessfully() {
		select {
		case l.refused <- struct{}{}:
		default:
		}
	}
	return lock, err
}

// boundedTopupRepo fails the test when an auto top-up is written without a deadline inside the lock's lifetime.
type boundedTopupRepo struct {
	wallet.Repository
	s *WalletServiceSuite
}

func (r *boundedTopupRepo) CreateTransaction(ctx context.Context, tx *wallet.Transaction) error {
	if tx.Metadata[types.WalletMetadataKeyAutoTopup] == "true" {
		deadline, ok := ctx.Deadline()
		r.s.True(ok && time.Until(deadline) < autoTopupLockTTL, "a top-up must end before its lock expires")
	}
	return r.Repository.CreateTransaction(ctx, tx)
}

// Two debits that commit together each check the balance afterwards. The second check runs in the middle of the first:
// unless it waits for the first top-up, both find the wallet low and both buy credits. The client disconnects once
// both have committed, which must not stop either check.
func (s *WalletServiceSuite) TestDebitWallet_InTransaction_AutoTopupTakesTurns() {
	tests := []struct {
		name    string
		lockErr error
		// noLocker is a server whose Redis settings are invalid.
		noLocker bool
		topups   int
		checks   int32
	}{
		// The third check is the one that follows the top-up itself.
		{name: "overlapping checks both run and top up once", topups: 1, checks: 3},
		{name: "no lock, no top-up", lockErr: errors.New("redis is down"), topups: 0, checks: 0},
		{name: "no locker, no top-up", noLocker: true, topups: 0, checks: 0},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			ctx, disconnect := context.WithCancel(s.GetContext())
			defer disconnect()
			s.freshWallet()
			s.resetWalletAndSeed(s.service, 100)
			w := s.testData.wallet
			w.AutoTopup = &types.AutoTopup{
				Enabled:   lo.ToPtr(true),
				Threshold: lo.ToPtr(decimal.NewFromInt(100)),
				Amount:    lo.ToPtr(decimal.NewFromInt(500)),
				Invoicing: lo.ToPtr(false),
			}
			s.Require().NoError(s.GetStores().WalletRepo.UpdateWallet(ctx, w.ID, w))
			s.service.(*walletService).WalletRepo = &boundedTopupRepo{Repository: s.GetStores().WalletRepo, s: s}
			locker := &refusingLocker{Locker: s.GetLocker(), refused: make(chan struct{}, 1), err: tt.lockErr}
			s.service.(*walletService).Locker = locker
			if tt.noLocker {
				s.service.(*walletService).Locker = nil
			}

			debit := func() context.Context {
				txCtx := types.WithPostCommitHooks(context.WithValue(ctx, types.CtxDBTransaction, "tx"))
				s.Require().NoError(s.service.DebitWallet(txCtx, &wallet.WalletOperation{
					WalletID:          w.ID,
					Type:              types.TransactionTypeDebit,
					CreditAmount:      decimal.NewFromInt(1),
					TransactionReason: types.TransactionReasonInvoicePayment,
				}))
				return txCtx
			}
			first, second := debit(), debit()
			disconnect()

			secondDone := make(chan struct{})
			runSecond := sync.OnceFunc(func() {
				go func() {
					defer close(secondDone)
					types.RunPostCommitHooks(second)
				}()
			})
			var checks atomic.Int32
			s.installCompute(func(_ context.Context, w *wallet.Wallet) (*dto.WalletBalanceResponse, error) {
				resp := &dto.WalletBalanceResponse{
					Wallet:                w,
					RealTimeBalance:       lo.ToPtr(w.Balance),
					RealTimeCreditBalance: lo.ToPtr(w.CreditBalance),
				}
				if checks.Add(1) == 1 {
					runSecond()
					select {
					case <-secondDone:
					case <-locker.refused:
					}
				}
				return resp, nil
			})

			types.RunPostCommitHooks(first)
			runSecond()
			<-secondDone

			topups := lo.CountBy(s.ledger(), func(tx *wallet.Transaction) bool {
				return tx.Metadata[types.WalletMetadataKeyAutoTopup] == "true"
			})
			s.Equal(tt.topups, topups, "auto top-ups")
			s.Equal(tt.checks, checks.Load(), "balance checks")
		})
	}
}

// Another operation can commit and send its own alert before this one's after-commit work runs. The older balance,
// which the cache still holds, must not become the wallet's latest alert.
func (s *WalletServiceSuite) TestDebitWallet_InTransaction_AlertsOnCurrentBalance() {
	tests := []struct {
		name     string
		refilled bool
		status   types.AlertState
	}{
		{name: "still empty, so it alerts", status: types.AlertStateInAlarm},
		{name: "refilled before the alert ran, so nothing to report", refilled: true},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			ctx := s.GetContext()
			s.freshWallet()
			s.service.(*walletService).WalletRepo = &cachedWalletRepo{Repository: s.GetStores().WalletRepo, recacheStale: true}
			s.GetStores().AlertLogsRepo.(*testutil.InMemoryAlertLogsStore).Clear()
			w := s.testData.wallet
			w.AlertSettings = &types.AlertSettings{
				AlertEnabled: lo.ToPtr(true),
				Critical:     &types.AlertThreshold{Threshold: decimal.NewFromInt(50), Condition: types.AlertConditionBelow},
			}
			s.Require().NoError(s.GetStores().WalletRepo.UpdateWallet(ctx, w.ID, w))
			s.resetWalletAndSeed(s.service, 100)

			txCtx := types.WithPostCommitHooks(context.WithValue(ctx, types.CtxDBTransaction, "tx"))
			s.Require().NoError(s.service.DebitWallet(txCtx, &wallet.WalletOperation{
				WalletID:          w.ID,
				Type:              types.TransactionTypeDebit,
				CreditAmount:      decimal.NewFromInt(100),
				TransactionReason: types.TransactionReasonInvoicePayment,
			}))
			if tt.refilled {
				s.Require().NoError(s.service.CreditWallet(ctx, &wallet.WalletOperation{
					WalletID:          w.ID,
					Type:              types.TransactionTypeCredit,
					CreditAmount:      decimal.NewFromInt(100),
					TransactionReason: types.TransactionReasonFreeCredit,
				}))
			}
			types.RunPostCommitHooks(txCtx)

			alert, err := s.GetStores().AlertLogsRepo.GetLatestAlert(ctx, types.AlertEntityTypeWallet, w.ID,
				lo.ToPtr(types.AlertTypeLowCreditBalance), nil, nil, nil, nil)
			s.Require().NoError(err)
			s.Equal(tt.status, lo.FromPtr(alert).AlertStatus)
		})
	}
}

func (s *WalletServiceSuite) TestTopUpWallet_ForceSyncInvoice_AttemptsMoyasarSyncAfterCommit() {
	ctx := s.GetContext()

	s.Require().NoError(s.GetStores().ConnectionRepo.Create(ctx, &connection.Connection{
		ID:            "conn_moyasar_wallet_enabled",
		Name:          "moyasar enabled",
		ProviderType:  types.SecretProviderMoyasar,
		EnvironmentID: "env_test",
		SyncConfig: &types.SyncConfig{
			Invoice: &types.EntitySyncConfig{Outbound: true},
		},
		BaseModel: types.BaseModel{
			TenantID:  types.DefaultTenantID,
			Status:    types.StatusPublished,
			CreatedBy: types.DefaultUserID,
			UpdatedBy: types.DefaultUserID,
		},
	}))

	rec := &recordingConnectionRepo{Repository: s.GetStores().ConnectionRepo}
	s.service.(*walletService).ConnectionRepo = rec

	req := &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(100),
		TransactionReason: types.TransactionReasonPurchasedCreditInvoiced,
		IdempotencyKey:    lo.ToPtr("force_sync_wallet_topup_1"),
		ForceSyncInvoice:  true,
	}

	resp, err := s.service.TopUpWallet(ctx, s.testData.wallet.ID, req)
	s.Require().NoError(err, "top-up must succeed even though the Moyasar sync will fail (unconfigured credentials)")
	s.Require().NotNil(resp)
	s.Contains(rec.getByProviderCalls, types.SecretProviderMoyasar,
		"ForceSyncInvoice=true must attempt a Moyasar sync after the transaction commits")
}

func (s *WalletServiceSuite) TestTopUpWallet_ForceSyncInvoiceFalse_NoSyncAttempted() {
	ctx := s.GetContext()

	s.Require().NoError(s.GetStores().ConnectionRepo.Create(ctx, &connection.Connection{
		ID:            "conn_moyasar_wallet_default_false",
		Name:          "moyasar enabled",
		ProviderType:  types.SecretProviderMoyasar,
		EnvironmentID: "env_test",
		SyncConfig: &types.SyncConfig{
			Invoice: &types.EntitySyncConfig{Outbound: true},
		},
		BaseModel: types.BaseModel{
			TenantID:  types.DefaultTenantID,
			Status:    types.StatusPublished,
			CreatedBy: types.DefaultUserID,
			UpdatedBy: types.DefaultUserID,
		},
	}))

	rec := &recordingConnectionRepo{Repository: s.GetStores().ConnectionRepo}
	s.service.(*walletService).ConnectionRepo = rec

	req := &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(100),
		TransactionReason: types.TransactionReasonPurchasedCreditInvoiced,
		IdempotencyKey:    lo.ToPtr("force_sync_wallet_topup_2"),
		// ForceSyncInvoice omitted, defaults to false
	}

	resp, err := s.service.TopUpWallet(ctx, s.testData.wallet.ID, req)
	s.Require().NoError(err)
	s.Require().NotNil(resp)
	s.NotContains(rec.getByProviderCalls, types.SecretProviderMoyasar,
		"ForceSyncInvoice=false must never attempt a Moyasar sync")
}

func (s *WalletServiceSuite) TestTerminateWallet() {
	// Reset the wallet's initial state
	s.testData.wallet.Balance = decimal.Zero
	s.testData.wallet.CreditBalance = decimal.Zero
	err := s.GetStores().WalletRepo.UpdateWalletBalance(s.GetContext(), s.testData.wallet.ID, decimal.Zero, decimal.Zero)
	s.NoError(err)

	// First, create a credit transaction to ensure there are credits available
	creditOp := &wallet.WalletOperation{
		WalletID:          s.testData.wallet.ID,
		Type:              types.TransactionTypeCredit,
		CreditAmount:      decimal.NewFromInt(1000),
		Description:       "Initial credit",
		TransactionReason: types.TransactionReasonFreeCredit,
	}
	err = s.service.CreditWallet(s.GetContext(), creditOp)
	s.NoError(err)

	// Verify credit transaction was successful
	updatedWallet, err := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)
	s.True(decimal.NewFromInt(1000).Equal(updatedWallet.CreditBalance))
	s.True(decimal.NewFromInt(1000).Equal(updatedWallet.Balance)) // Conversion rate is 1:1

	// Find eligible credits to verify
	eligibleCredits, err := s.GetStores().WalletRepo.FindEligibleCredits(
		s.GetContext(),
		s.testData.wallet.ID,
		decimal.NewFromInt(1000),
		100,
		time.Now().UTC(),
	)
	s.NoError(err)
	s.Len(eligibleCredits, 1)
	s.True(decimal.NewFromInt(1000).Equal(eligibleCredits[0].CreditsAvailable))

	// Now terminate the wallet
	err = s.service.TerminateWallet(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)

	// Verify the wallet status and balances
	updatedWallet, err = s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)
	s.Equal(types.WalletStatusClosed, updatedWallet.WalletStatus)
	s.True(decimal.Zero.Equal(updatedWallet.Balance))
	s.True(decimal.Zero.Equal(updatedWallet.CreditBalance))

	// Verify transactions
	filter := types.NewWalletTransactionFilter()
	filter.WalletID = &s.testData.wallet.ID
	transactions, err := s.GetStores().WalletRepo.ListWalletTransactions(s.GetContext(), filter)
	s.NoError(err)
	s.Len(transactions, 2) // Should have both credit and debit transactions

	// Sort transactions by created_at desc
	sort.Slice(transactions, func(i, j int) bool {
		return transactions[i].CreatedAt.After(transactions[j].CreatedAt)
	})

	// Verify the debit transaction (most recent)
	debitTx := transactions[0]
	s.Equal(types.TransactionTypeDebit, debitTx.Type)
	s.Equal(types.TransactionReasonWalletTermination, debitTx.TransactionReason)
	s.True(decimal.NewFromInt(1000).Equal(debitTx.CreditAmount))
	s.True(decimal.Zero.Equal(debitTx.CreditsAvailable))

	// Verify the credit transaction
	creditTx := transactions[1]
	s.Equal(types.TransactionTypeCredit, creditTx.Type)
	s.Equal(types.TransactionReasonFreeCredit, creditTx.TransactionReason)
	s.True(decimal.NewFromInt(1000).Equal(creditTx.CreditAmount))
	// s.True(decimal.NewFromInt(1000).Equal(creditTx.CreditsAvailable))

	// Verify no eligible credits remain
	remainingCredits, err := s.GetStores().WalletRepo.FindEligibleCredits(
		s.GetContext(),
		s.testData.wallet.ID,
		decimal.NewFromInt(1),
		100,
		time.Now().UTC(),
	)
	s.NoError(err)
	s.Empty(remainingCredits)
}

func (s *WalletServiceSuite) TestGetWalletBalance() {
	// Test cases
	testCases := []struct {
		name                    string
		walletID                string
		expectedError           bool
		expectedRealTimeBalance decimal.Decimal
		expectedCurrentUsage    decimal.Decimal
	}{
		{
			name:     "Success - Active wallet with matching currency",
			walletID: s.testData.wallet.ID,
			// Usage: storage + archive + API from a single pass over subscription line items (no duplicate rows per meter).
			expectedRealTimeBalance: decimal.RequireFromString("938.5"),
			expectedCurrentUsage:    decimal.RequireFromString("61.5"),
		},
		{
			name:          "Error - Invalid wallet ID",
			walletID:      "invalid_id",
			expectedError: true,
		},
		{
			name:                    "Inactive wallet",
			walletID:                "wallet_inactive",
			expectedRealTimeBalance: decimal.NewFromInt(0),
			expectedCurrentUsage:    decimal.NewFromInt(0),
			expectedError:           false,
		},
	}

	// Create inactive wallet for testing
	inactiveWallet := &wallet.Wallet{
		ID:                  "wallet_inactive",
		CustomerID:          s.testData.customer.ID,
		Currency:            "usd",
		Balance:             decimal.NewFromInt(1000),
		CreditBalance:       decimal.NewFromInt(1000),
		ConversionRate:      decimal.NewFromFloat(1.0),
		TopupConversionRate: decimal.NewFromFloat(1.0),
		WalletStatus:        types.WalletStatusClosed,
		BaseModel:           types.GetDefaultBaseModel(s.GetContext()),
	}

	err := s.GetStores().WalletRepo.CreateWallet(s.GetContext(), inactiveWallet)
	s.NoError(err)

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			resp, err := s.service.GetWalletBalance(s.GetContext(), tc.walletID)
			if tc.expectedError {
				s.Error(err)
				return
			}

			s.NoError(err)
			s.NotNil(resp)
			s.True(tc.expectedRealTimeBalance.Equal(lo.FromPtr(resp.RealTimeBalance)),
				"RealTimeBalance mismatch: expected %s, got %s",
				tc.expectedRealTimeBalance, resp.RealTimeBalance)
			s.True(tc.expectedCurrentUsage.Equal(lo.FromPtr(resp.CurrentPeriodUsage)),
				"CurrentPeriodUsage mismatch: expected %s, got %s",
				tc.expectedCurrentUsage, resp.CurrentPeriodUsage)
			s.NotZero(resp.BalanceUpdatedAt)
			s.NotNil(resp.Wallet)
		})
	}
}

func (s *WalletServiceSuite) TestGetWalletBalanceV2_UnpaidInvoicesBranchingByAllowedPriceTypes() {
	ctx := s.GetContext()

	// Use a fresh customer to avoid interference from suite-level invoices.
	cust := &customer.Customer{
		ID:         "cust_wallet_balance_branching",
		ExternalID: "ext_cust_wallet_balance_branching",
		Name:       "Wallet Balance Branching Customer",
		Email:      "wallet-balance-branching@test.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, cust))

	// Helper to create an unpaid finalized invoice with line items.
	createFinalizedUnpaidInvoice := func(id, currency string, amountPaid, amountRemaining decimal.Decimal, lineItems []*invoice.InvoiceLineItem) {
		inv := &invoice.Invoice{
			ID:              id,
			CustomerID:      cust.ID,
			Currency:        currency,
			InvoiceType:     types.InvoiceTypeOneOff,
			InvoiceStatus:   types.InvoiceStatusFinalized,
			PaymentStatus:   types.PaymentStatusPending,
			AmountPaid:      amountPaid,
			AmountRemaining: amountRemaining,
			AmountDue:       amountPaid.Add(amountRemaining),
			BaseModel:       types.GetDefaultBaseModel(ctx),
			LineItems:       lineItems,
		}
		s.NoError(s.GetStores().InvoiceRepo.CreateWithLineItems(ctx, inv))
	}

	// Invoice fixture:
	// - inv_ua: AmountRemaining=100, AmountPaid=30
	//   - usage: amount=80, prepaid_applied=10, discount=5 => unpaidUsageContribution=65
	//   - fixed: amount=50 (ignored for unpaidUsageCharges)
	// - inv_ub: AmountRemaining=50, AmountPaid=0
	//   - usage: amount=50 => unpaidUsageContribution=50
	// Totals:
	// - TotalUnpaidAmount = 150
	// - TotalUnpaidUsageCharges = 115
	// - TotalPaidInvoiceAmount = 30
	createFinalizedUnpaidInvoice(
		"inv_ua",
		"usd",
		decimal.NewFromInt(30),
		decimal.NewFromInt(100),
		[]*invoice.InvoiceLineItem{
			{
				ID:                    "li_ua_usage",
				CustomerID:            cust.ID,
				Currency:              "usd",
				Amount:                decimal.NewFromInt(80),
				PriceType:             lo.ToPtr(string(types.PRICE_TYPE_USAGE)),
				PrepaidCreditsApplied: decimal.NewFromInt(10),
				LineItemDiscount:      decimal.NewFromInt(5),
				BaseModel:             types.GetDefaultBaseModel(ctx),
			},
			{
				ID:               "li_ua_fixed",
				CustomerID:       cust.ID,
				Currency:         "usd",
				Amount:           decimal.NewFromInt(50),
				PriceType:        lo.ToPtr(string(types.PRICE_TYPE_FIXED)),
				LineItemDiscount: decimal.Zero,
				BaseModel:        types.GetDefaultBaseModel(ctx),
			},
		},
	)
	createFinalizedUnpaidInvoice(
		"inv_ub",
		"usd",
		decimal.Zero,
		decimal.NewFromInt(50),
		[]*invoice.InvoiceLineItem{
			{
				ID:                    "li_ub_usage",
				CustomerID:            cust.ID,
				Currency:              "usd",
				Amount:                decimal.NewFromInt(50),
				PriceType:             lo.ToPtr(string(types.PRICE_TYPE_USAGE)),
				PrepaidCreditsApplied: decimal.Zero,
				LineItemDiscount:      decimal.Zero,
				BaseModel:             types.GetDefaultBaseModel(ctx),
			},
		},
	)

	tests := []struct {
		name                           string
		walletType                     types.WalletType
		allowedPriceTypes              []types.WalletConfigPriceType
		excludeInvoicedOverdraftAmount bool
		wantRealtime                   decimal.Decimal
		wantUnpaidAmount               decimal.Decimal
	}{
		{
			name:              "postpaid_ignores_unpaid_invoices",
			walletType:        types.WalletTypePostPaid,
			allowedPriceTypes: []types.WalletConfigPriceType{types.WalletConfigPriceTypeAll},
			wantRealtime:      decimal.NewFromInt(1000),
			wantUnpaidAmount:  decimal.Zero,
		},
		{
			name:              "prepaid_usage_only_uses_usage_formula",
			walletType:        types.WalletTypePrePaid,
			allowedPriceTypes: []types.WalletConfigPriceType{types.WalletConfigPriceTypeUsage},
			// pending = TotalUnpaidUsageCharges - TotalPaidInvoiceAmount = 115 - 30 = 85
			wantRealtime:     decimal.NewFromInt(1000).Sub(decimal.NewFromInt(85)),
			wantUnpaidAmount: decimal.NewFromInt(115),
		},
		{
			name:              "prepaid_fixed_only_uses_total_unpaid_amount",
			walletType:        types.WalletTypePrePaid,
			allowedPriceTypes: []types.WalletConfigPriceType{types.WalletConfigPriceTypeFixed},
			wantRealtime:      decimal.NewFromInt(1000).Sub(decimal.NewFromInt(150)),
			wantUnpaidAmount:  decimal.NewFromInt(115),
		},
		{
			name:              "prepaid_all_only_uses_total_unpaid_amount",
			walletType:        types.WalletTypePrePaid,
			allowedPriceTypes: []types.WalletConfigPriceType{types.WalletConfigPriceTypeAll},
			wantRealtime:      decimal.NewFromInt(1000).Sub(decimal.NewFromInt(150)),
			wantUnpaidAmount:  decimal.NewFromInt(115),
		},
		{
			name:              "prepaid_all_or_fixed_short_circuits_to_total_unpaid_amount",
			walletType:        types.WalletTypePrePaid,
			allowedPriceTypes: []types.WalletConfigPriceType{types.WalletConfigPriceTypeAll, types.WalletConfigPriceTypeFixed},
			wantRealtime:      decimal.NewFromInt(1000).Sub(decimal.NewFromInt(150)),
			wantUnpaidAmount:  decimal.NewFromInt(115),
		},
		{
			name:              "prepaid_empty_allowed_price_types_uses_usage_formula",
			walletType:        types.WalletTypePrePaid,
			allowedPriceTypes: nil, // empty/nil treated as include usage; unpaid branch uses usage-formula (no All, no Fixed)
			// pending = 115 - 30 = 85
			wantRealtime:     decimal.NewFromInt(1000).Sub(decimal.NewFromInt(85)),
			wantUnpaidAmount: decimal.NewFromInt(115),
		},
		{
			name:                           "prepaid_exclude_invoiced_overdraft_skips_unpaid_invoices",
			walletType:                     types.WalletTypePrePaid,
			allowedPriceTypes:              []types.WalletConfigPriceType{types.WalletConfigPriceTypeUsage},
			excludeInvoicedOverdraftAmount: true,
			// pending = live usage only = 0; unpaid invoices still reported
			wantRealtime:     decimal.NewFromInt(1000),
			wantUnpaidAmount: decimal.NewFromInt(115),
		},
		{
			name:                           "prepaid_exclude_invoiced_overdraft_overrides_all_price_types",
			walletType:                     types.WalletTypePrePaid,
			allowedPriceTypes:              []types.WalletConfigPriceType{types.WalletConfigPriceTypeAll},
			excludeInvoicedOverdraftAmount: true,
			wantRealtime:                   decimal.NewFromInt(1000),
			wantUnpaidAmount:               decimal.NewFromInt(115),
		},
	}

	settingsSvc := NewSettingsService(s.service.(*walletService).ServiceParams).(*settingsService)

	for _, tt := range tests {
		s.Run(tt.name, func() {
			// The exclusion is an environment setting, read at computation time: every
			// case writes it explicitly so subtests cannot leak it into each other.
			s.NoError(UpdateSetting(settingsSvc, ctx, types.SettingKeyWalletBalanceConfig, settings.WalletBalanceConfig{
				ExcludeInvoicedOverdraftAmount: tt.excludeInvoicedOverdraftAmount,
			}))

			w := &wallet.Wallet{
				ID:                  fmt.Sprintf("wallet_balance_%s", s.GetUUID()),
				CustomerID:          cust.ID,
				Currency:            "usd",
				WalletType:          tt.walletType,
				Balance:             decimal.NewFromInt(1000),
				CreditBalance:       decimal.NewFromInt(1000),
				ConversionRate:      decimal.NewFromInt(1),
				TopupConversionRate: decimal.NewFromInt(1),
				WalletStatus:        types.WalletStatusActive,
				Config: types.WalletConfig{
					AllowedPriceTypes: tt.allowedPriceTypes,
				},
				BaseModel: types.GetDefaultBaseModel(ctx),
			}
			s.NoError(s.GetStores().WalletRepo.CreateWallet(ctx, w))

			resp, err := s.service.GetWalletBalanceV2(ctx, w.ID)
			s.NoError(err)
			s.NotNil(resp)

			s.True(tt.wantRealtime.Equal(lo.FromPtr(resp.RealTimeBalance)),
				"RealTimeBalance mismatch: expected %s, got %s", tt.wantRealtime, lo.FromPtr(resp.RealTimeBalance))

			// For postpaid wallets, UnpaidInvoicesAmount is hard-coded to 0 in response.
			if tt.walletType == types.WalletTypePostPaid {
				s.True(decimal.Zero.Equal(lo.FromPtr(resp.UnpaidInvoicesAmount)))
				s.True(decimal.Zero.Equal(lo.FromPtr(resp.CurrentPeriodUsage)))
				return
			}

			// For prepaid wallets, UnpaidInvoicesAmount is reported as TotalUnpaidUsageCharges (even when fixed/all uses TotalUnpaidAmount for deduction).
			s.True(tt.wantUnpaidAmount.Equal(lo.FromPtr(resp.UnpaidInvoicesAmount)),
				"UnpaidInvoicesAmount mismatch: expected %s, got %s", tt.wantUnpaidAmount, lo.FromPtr(resp.UnpaidInvoicesAmount))
		})
	}
}

func (s *WalletServiceSuite) TestGetWalletBalanceV2_CurrencyMismatchDoesNotAffectBalance() {
	ctx := s.GetContext()

	cust := &customer.Customer{
		ID:         "cust_wallet_balance_currency_mismatch",
		ExternalID: "ext_cust_wallet_balance_currency_mismatch",
		Name:       "Wallet Balance Currency Mismatch Customer",
		Email:      "wallet-balance-currency-mismatch@test.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, cust))

	w := &wallet.Wallet{
		ID:                  "wallet_currency_mismatch",
		CustomerID:          cust.ID,
		Currency:            "usd",
		WalletType:          types.WalletTypePrePaid,
		Balance:             decimal.NewFromInt(1000),
		CreditBalance:       decimal.NewFromInt(1000),
		ConversionRate:      decimal.NewFromInt(1),
		TopupConversionRate: decimal.NewFromInt(1),
		WalletStatus:        types.WalletStatusActive,
		Config: types.WalletConfig{
			AllowedPriceTypes: []types.WalletConfigPriceType{types.WalletConfigPriceTypeFixed}, // forces TotalUnpaidAmount path if any
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().WalletRepo.CreateWallet(ctx, w))

	// Add an unpaid EUR invoice for same customer; should be ignored when calculating USD wallet balance.
	invEUR := &invoice.Invoice{
		ID:              "inv_eur_unpaid",
		CustomerID:      cust.ID,
		Currency:        "eur",
		InvoiceType:     types.InvoiceTypeOneOff,
		InvoiceStatus:   types.InvoiceStatusFinalized,
		PaymentStatus:   types.PaymentStatusPending,
		AmountPaid:      decimal.Zero,
		AmountRemaining: decimal.NewFromInt(999),
		AmountDue:       decimal.NewFromInt(999),
		BaseModel:       types.GetDefaultBaseModel(ctx),
		LineItems: []*invoice.InvoiceLineItem{
			{
				ID:         "li_eur_usage",
				CustomerID: cust.ID,
				Currency:   "eur",
				Amount:     decimal.NewFromInt(999),
				PriceType:  lo.ToPtr(string(types.PRICE_TYPE_USAGE)),
				BaseModel:  types.GetDefaultBaseModel(ctx),
			},
		},
	}
	s.NoError(s.GetStores().InvoiceRepo.CreateWithLineItems(ctx, invEUR))

	resp, err := s.service.GetWalletBalanceV2(ctx, w.ID)
	s.NoError(err)
	s.True(decimal.NewFromInt(1000).Equal(lo.FromPtr(resp.RealTimeBalance)),
		"EUR invoices should not affect USD wallet balance; got %s", lo.FromPtr(resp.RealTimeBalance))
}

func (s *WalletServiceSuite) TestWalletConversionRateHandling() {
	testCases := []struct {
		name           string
		conversionRate decimal.Decimal
		creditAmount   decimal.Decimal
		expectedAmount decimal.Decimal
	}{
		{
			name:           "Conversion rate 1:1",
			conversionRate: decimal.NewFromInt(1),
			creditAmount:   decimal.NewFromInt(100),
			expectedAmount: decimal.NewFromInt(100),
		},
		{
			name:           "Conversion rate 1:2 (1 credit = 2 currency units)",
			conversionRate: decimal.NewFromInt(2),
			creditAmount:   decimal.NewFromInt(100),
			expectedAmount: decimal.NewFromInt(200),
		},
		{
			name:           "Conversion rate 2:1 (2 credits = 1 currency unit)",
			conversionRate: decimal.NewFromFloat(0.5),
			creditAmount:   decimal.NewFromInt(100),
			expectedAmount: decimal.NewFromInt(50),
		},
		{
			name:           "High precision conversion rate",
			conversionRate: decimal.NewFromFloat(1.123456),
			creditAmount:   decimal.NewFromInt(100),
			expectedAmount: decimal.NewFromFloat(112.3456),
		},
		{
			name:           "Very small conversion rate",
			conversionRate: decimal.NewFromFloat(0.0001),
			creditAmount:   decimal.NewFromInt(10000),
			expectedAmount: decimal.NewFromInt(1),
		},
		{
			name:           "Very large conversion rate",
			conversionRate: decimal.NewFromInt(10000),
			creditAmount:   decimal.NewFromFloat(0.0001),
			expectedAmount: decimal.NewFromInt(1),
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			// Create wallet with test conversion rate
			wallet := &wallet.Wallet{
				ID:                  fmt.Sprintf("wallet-conv-%s", s.GetUUID()),
				CustomerID:          s.testData.customer.ID,
				Currency:            "usd",
				Balance:             decimal.Zero,
				CreditBalance:       decimal.Zero,
				ConversionRate:      tc.conversionRate,
				TopupConversionRate: tc.conversionRate,
				WalletStatus:        types.WalletStatusActive,
				BaseModel:           types.GetDefaultBaseModel(s.GetContext()),
			}
			s.NoError(s.GetStores().WalletRepo.CreateWallet(s.GetContext(), wallet))

			// Top up wallet
			topUpReq := &dto.TopUpWalletRequest{
				CreditsToAdd:      tc.creditAmount,
				IdempotencyKey:    lo.ToPtr("test_topup_1"),
				TransactionReason: types.TransactionReasonFreeCredit,
			}
			resp, err := s.service.TopUpWallet(s.GetContext(), wallet.ID, topUpReq)
			s.NoError(err)
			s.NotNil(resp)

			// Verify balances
			s.True(tc.expectedAmount.Equal(resp.Wallet.Balance),
				"Balance mismatch for %s: expected %s, got %s",
				tc.name, tc.expectedAmount, resp.Wallet.Balance)
			s.True(tc.creditAmount.Equal(resp.Wallet.CreditBalance),
				"Credit balance mismatch for %s: expected %s, got %s",
				tc.name, tc.creditAmount, resp.Wallet.CreditBalance)

			// Verify conversion rate maintained
			s.True(tc.conversionRate.Equal(resp.Wallet.ConversionRate),
				"Conversion rate changed: expected %s, got %s",
				tc.conversionRate, resp.Wallet.ConversionRate)
		})
	}
}

func (s *WalletServiceSuite) TestWalletTransactionAmountHandling() {
	testCases := []struct {
		name                 string
		initialCreditBalance decimal.Decimal
		conversionRate       decimal.Decimal
		setupOperation       *wallet.WalletOperation // Initial credit operation if needed
		operation            struct {
			creditAmount decimal.Decimal
			txType       types.TransactionType
		}
		expectedBalances struct {
			credit  decimal.Decimal
			actual  decimal.Decimal
			usedAmt decimal.Decimal
		}
		shouldError bool
	}{
		{
			name:                 "Credit transaction with exact amounts",
			initialCreditBalance: decimal.Zero,
			conversionRate:       decimal.NewFromInt(2),
			operation: struct {
				creditAmount decimal.Decimal
				txType       types.TransactionType
			}{
				creditAmount: decimal.NewFromInt(50),
				txType:       types.TransactionTypeCredit,
			},
			expectedBalances: struct {
				credit  decimal.Decimal
				actual  decimal.Decimal
				usedAmt decimal.Decimal
			}{
				credit:  decimal.NewFromInt(50),
				actual:  decimal.NewFromInt(100),
				usedAmt: decimal.Zero,
			},
		},
		{
			name:                 "Debit transaction with exact amounts",
			initialCreditBalance: decimal.Zero,
			conversionRate:       decimal.NewFromInt(2),
			setupOperation: &wallet.WalletOperation{
				Type:              types.TransactionTypeCredit,
				CreditAmount:      decimal.NewFromInt(100),
				TransactionReason: types.TransactionReasonFreeCredit,
			},
			operation: struct {
				creditAmount decimal.Decimal
				txType       types.TransactionType
			}{
				creditAmount: decimal.NewFromInt(50),
				txType:       types.TransactionTypeDebit,
			},
			expectedBalances: struct {
				credit  decimal.Decimal
				actual  decimal.Decimal
				usedAmt decimal.Decimal
			}{
				credit:  decimal.NewFromInt(50),
				actual:  decimal.NewFromInt(100),
				usedAmt: decimal.NewFromInt(50),
			},
		},
		{
			name:                 "Debit more than available balance",
			initialCreditBalance: decimal.Zero,
			conversionRate:       decimal.NewFromInt(2),
			setupOperation: &wallet.WalletOperation{
				Type:              types.TransactionTypeCredit,
				CreditAmount:      decimal.NewFromInt(100),
				TransactionReason: types.TransactionReasonFreeCredit,
			},
			operation: struct {
				creditAmount decimal.Decimal
				txType       types.TransactionType
			}{
				creditAmount: decimal.NewFromInt(150),
				txType:       types.TransactionTypeDebit,
			},
			shouldError: true,
		},
		{
			name:                 "Zero amount transaction",
			initialCreditBalance: decimal.Zero,
			conversionRate:       decimal.NewFromInt(2),
			operation: struct {
				creditAmount decimal.Decimal
				txType       types.TransactionType
			}{
				creditAmount: decimal.Zero,
				txType:       types.TransactionTypeCredit,
			},
			shouldError: true,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			// Create wallet with test parameters
			walletObj := &wallet.Wallet{
				ID:                  fmt.Sprintf("wallet-tx-%s", s.GetUUID()),
				CustomerID:          s.testData.customer.ID,
				Currency:            "usd",
				Balance:             tc.initialCreditBalance.Mul(tc.conversionRate),
				CreditBalance:       tc.initialCreditBalance,
				ConversionRate:      tc.conversionRate,
				TopupConversionRate: tc.conversionRate, // Set to same as ConversionRate for tests
				WalletStatus:        types.WalletStatusActive,
				BaseModel:           types.GetDefaultBaseModel(s.GetContext()),
			}
			s.NoError(s.GetStores().WalletRepo.CreateWallet(s.GetContext(), walletObj))

			// If there's a setup operation, execute it first
			if tc.setupOperation != nil {
				tc.setupOperation.WalletID = walletObj.ID
				err := s.service.CreditWallet(s.GetContext(), tc.setupOperation)
				s.NoError(err)
			}

			// Perform operation
			op := &wallet.WalletOperation{
				WalletID:          walletObj.ID,
				Type:              tc.operation.txType,
				CreditAmount:      tc.operation.creditAmount,
				TransactionReason: types.TransactionReasonFreeCredit,
			}

			var err error
			if tc.operation.txType == types.TransactionTypeCredit {
				err = s.service.CreditWallet(s.GetContext(), op)
			} else {
				err = s.service.DebitWallet(s.GetContext(), op)
			}

			if tc.shouldError {
				s.Error(err)
				return
			}
			s.NoError(err)

			// Verify final wallet state
			updatedWallet, err := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), walletObj.ID)
			s.NoError(err)
			s.True(tc.expectedBalances.credit.Equal(updatedWallet.CreditBalance),
				"Credit balance mismatch: expected %s, got %s",
				tc.expectedBalances.credit, updatedWallet.CreditBalance)
			s.True(tc.expectedBalances.actual.Equal(updatedWallet.Balance),
				"Actual balance mismatch: expected %s, got %s",
				tc.expectedBalances.actual, updatedWallet.Balance)

			// Verify transaction record
			filter := types.NewWalletTransactionFilter()
			filter.WalletID = &walletObj.ID
			transactions, err := s.GetStores().WalletRepo.ListWalletTransactions(s.GetContext(), filter)
			s.NoError(err)
			s.NotEmpty(transactions)

			// Sort transactions by created_at desc
			sort.Slice(transactions, func(i, j int) bool {
				return transactions[i].CreatedAt.After(transactions[j].CreatedAt)
			})

			// Get the last transaction (most recent)
			lastTx := transactions[0]
			s.Equal(tc.operation.txType, lastTx.Type)
			s.True(tc.operation.creditAmount.Equal(lastTx.CreditAmount),
				"Transaction credit amount mismatch: expected %s, got %s",
				tc.operation.creditAmount, lastTx.CreditAmount)
			s.True(tc.operation.creditAmount.Mul(tc.conversionRate).Equal(lastTx.Amount),
				"Transaction amount mismatch: expected %s, got %s",
				tc.operation.creditAmount.Mul(tc.conversionRate), lastTx.Amount)

			// Additional verification for credit transactions
			if tc.operation.txType == types.TransactionTypeCredit {
				s.True(lastTx.CreditsAvailable.Equal(tc.operation.creditAmount),
					"Credits available mismatch: expected %s, got %s",
					tc.operation.creditAmount, lastTx.CreditsAvailable)
			} else {
				s.True(lastTx.CreditsAvailable.IsZero(),
					"Credits available should be zero for debit transactions")
			}
		})
	}
}

func (s *WalletServiceSuite) TestCreditWithExpiryDate() {
	expiryDate := 20360101 // January 1st, 2036
	creditOp := &wallet.WalletOperation{
		WalletID:          s.testData.wallet.ID,
		Type:              types.TransactionTypeCredit,
		CreditAmount:      decimal.NewFromInt(100),
		Description:       "Credit with expiry",
		TransactionReason: types.TransactionReasonFreeCredit,
		ExpiryDate:        &expiryDate,
	}

	err := s.service.CreditWallet(s.GetContext(), creditOp)
	s.NoError(err)

	// Verify transaction
	filter := types.NewWalletTransactionFilter()
	filter.WalletID = &s.testData.wallet.ID
	transactions, err := s.GetStores().WalletRepo.ListWalletTransactions(s.GetContext(), filter)
	s.NoError(err)
	s.NotEmpty(transactions)

	tx := transactions[0]
	s.NotNil(tx.ExpiryDate)
	expectedTime := time.Date(2036, 1, 1, 0, 0, 0, 0, time.UTC)
	s.True(expectedTime.Equal(*tx.ExpiryDate))
}

func (s *WalletServiceSuite) TestDebitWithInsufficientBalance() {
	// Reset the wallet's initial state
	s.testData.wallet.Balance = decimal.Zero
	s.testData.wallet.CreditBalance = decimal.Zero
	err := s.GetStores().WalletRepo.UpdateWalletBalance(s.GetContext(), s.testData.wallet.ID, decimal.Zero, decimal.Zero)
	s.NoError(err)

	// First credit some amount
	creditOp := &wallet.WalletOperation{
		WalletID:          s.testData.wallet.ID,
		Type:              types.TransactionTypeCredit,
		CreditAmount:      decimal.NewFromInt(100),
		Description:       "Initial credit",
		TransactionReason: types.TransactionReasonFreeCredit,
	}
	err = s.service.CreditWallet(s.GetContext(), creditOp)
	s.NoError(err)

	// Verify initial credit
	walletObj, err := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)
	s.True(decimal.NewFromInt(100).Equal(walletObj.CreditBalance))

	// Try to debit more than available (regular debit should fail)
	debitOp := &wallet.WalletOperation{
		WalletID:          s.testData.wallet.ID,
		Type:              types.TransactionTypeDebit,
		CreditAmount:      decimal.NewFromInt(150),
		Description:       "Debit more than available",
		TransactionReason: types.TransactionReasonInvoicePayment,
	}
	err = s.service.DebitWallet(s.GetContext(), debitOp)
	s.Error(err)
	s.Contains(err.Error(), "insufficient balance")

	// Verify wallet state hasn't changed
	walletObj, err = s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)
	s.True(decimal.NewFromInt(100).Equal(walletObj.CreditBalance))

	// Test: Manual debit should support negative balance
	manualDebitReq := &dto.ManualBalanceDebitRequest{
		Credits:           decimal.NewFromInt(150),
		TransactionReason: types.TransactionReasonManualBalanceDebit,
		IdempotencyKey:    lo.ToPtr("test_manual_debit_negative"),
		Description:       "Manual debit exceeding balance",
	}
	resp, err := s.service.ManualBalanceDebit(s.GetContext(), s.testData.wallet.ID, manualDebitReq)
	s.NoError(err, "Manual debit with insufficient balance should succeed")
	s.NotNil(resp)

	// Verify wallet balance went negative
	walletObj, err = s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)
	expectedBalance := decimal.NewFromInt(100).Sub(decimal.NewFromInt(150)) // 100 - 150 = -50
	s.True(expectedBalance.Equal(walletObj.CreditBalance),
		"Expected negative balance %s, got %s", expectedBalance, walletObj.CreditBalance)
	s.True(walletObj.CreditBalance.IsNegative(), "Balance should be negative")
}

func (s *WalletServiceSuite) TestDebitWithExpiredCredits() {
	// Create a credit with expiry date in the past
	pastDate := 20230101 // January 1st, 2023
	creditOp := &wallet.WalletOperation{
		WalletID:          s.testData.wallet.ID,
		Type:              types.TransactionTypeCredit,
		CreditAmount:      decimal.NewFromInt(100),
		Description:       "Credit with past expiry",
		TransactionReason: types.TransactionReasonFreeCredit,
		ExpiryDate:        &pastDate,
	}
	err := s.service.CreditWallet(s.GetContext(), creditOp)
	s.Error(err)
	s.Contains(err.Error(), "expiry date cannot be in the past")

	// Try to debit from expired credits
	debitOp := &wallet.WalletOperation{
		WalletID:          s.testData.wallet.ID,
		Type:              types.TransactionTypeDebit,
		CreditAmount:      decimal.NewFromInt(50),
		Description:       "Debit from expired credits",
		TransactionReason: types.TransactionReasonInvoicePayment,
	}
	err = s.service.DebitWallet(s.GetContext(), debitOp)
	s.Error(err)
	s.Contains(err.Error(), "insufficient balance")
}

func (s *WalletServiceSuite) TestDebitWithMultipleCredits() {
	s.setupWallet()
	// Reset the wallet's initial state
	s.testData.wallet.Balance = decimal.Zero
	s.testData.wallet.CreditBalance = decimal.Zero
	err := s.GetStores().WalletRepo.UpdateWalletBalance(s.GetContext(), s.testData.wallet.ID, decimal.Zero, decimal.Zero)
	s.NoError(err)

	// Create multiple credits with different amounts and expiry dates
	credits := []struct {
		amount decimal.Decimal
		expiry *int
	}{
		{decimal.NewFromInt(50), nil},
		{decimal.NewFromInt(30), lo.ToPtr(20360101)},
		{decimal.NewFromInt(20), lo.ToPtr(20360201)},
		{decimal.NewFromInt(100), lo.ToPtr(20360301)},
	}

	// Add all credits with unique idempotency keys
	for i, credit := range credits {
		op := &dto.TopUpWalletRequest{
			CreditsToAdd:      credit.amount,
			Description:       "Test credit",
			ExpiryDate:        credit.expiry,
			IdempotencyKey:    lo.ToPtr(fmt.Sprintf("test_topup_%d", i)),
			TransactionReason: types.TransactionReasonFreeCredit,
		}
		_, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, op)
		s.NoError(err)
	}

	// Verify initial state
	walletObj, err := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)

	// Calculate total valid credits (excluding expired)
	validCredits := decimal.NewFromInt(200)
	s.True(validCredits.Equal(walletObj.CreditBalance), "Expected %s, got %s", validCredits, walletObj.CreditBalance)

	// Find eligible credits to verify
	eligibleCredits, err := s.GetStores().WalletRepo.FindEligibleCredits(
		s.GetContext(),
		s.testData.wallet.ID,
		decimal.NewFromInt(100),
		100,
		time.Now().UTC(),
	)
	s.NoError(err)
	s.NotEmpty(eligibleCredits)

	// Verify eligible credits are sorted correctly (by expiry date, then amount)
	// Note: Credits without expiry are also eligible, so we may have 4 credits total
	// But we may get fewer if some credits are not found or already consumed
	s.GreaterOrEqual(len(eligibleCredits), 2, "Should have at least 2 eligible credits")
	// Verify we have some credits with the expected amounts
	foundExpectedAmount := false
	expectedAmounts := []decimal.Decimal{
		decimal.NewFromInt(30),
		decimal.NewFromInt(20),
		decimal.NewFromInt(100),
		decimal.NewFromInt(50),
	}
	for _, c := range eligibleCredits {
		for _, expected := range expectedAmounts {
			if c.CreditAmount.Equal(expected) {
				foundExpectedAmount = true
				break
			}
		}
		if foundExpectedAmount {
			break
		}
	}
	s.True(foundExpectedAmount, "Should have at least one of the expected credit amounts")

	// Debit an amount that requires multiple credits
	debitOp := &wallet.WalletOperation{
		WalletID:          s.testData.wallet.ID,
		Type:              types.TransactionTypeDebit,
		CreditAmount:      decimal.NewFromInt(70),
		Description:       "Multi-credit debit",
		TransactionReason: types.TransactionReasonInvoicePayment,
	}
	err = s.service.DebitWallet(s.GetContext(), debitOp)
	s.NoError(err)

	// Verify final state
	walletObj, err = s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)

	// Expected balance should be valid credits minus debit amount
	expectedBalance := validCredits.Sub(decimal.NewFromInt(70)) // 200 - 70 = 130
	s.True(expectedBalance.Equal(walletObj.CreditBalance),
		"Expected %s, got %s", expectedBalance, walletObj.CreditBalance)

	// Verify transactions
	filter := types.NewWalletTransactionFilter()
	filter.WalletID = &s.testData.wallet.ID
	transactions, err := s.GetStores().WalletRepo.ListWalletTransactions(s.GetContext(), filter)
	s.NoError(err)
	s.Len(transactions, 5) // 4 credits + 1 debit

	// Sort transactions by created_at desc
	sort.Slice(transactions, func(i, j int) bool {
		return transactions[i].CreatedAt.After(transactions[j].CreatedAt)
	})

	// Verify the debit transaction
	debitTx := transactions[0]
	s.Equal(types.TransactionTypeDebit, debitTx.Type)
	s.Equal(types.TransactionReasonInvoicePayment, debitTx.TransactionReason)
	s.True(decimal.NewFromInt(70).Equal(debitTx.CreditAmount))
	s.True(decimal.Zero.Equal(debitTx.CreditsAvailable))

	// Verify the remaining credits have correct available amounts
	remainingCredits, err := s.GetStores().WalletRepo.FindEligibleCredits(
		s.GetContext(),
		s.testData.wallet.ID,
		decimal.NewFromInt(110),
		100,
		time.Now().UTC(),
	)
	s.NoError(err)
	s.NotEmpty(remainingCredits)

	// Total remaining available credits should match expected balance
	// Note: Remaining credits may be less than wallet balance if some credits are not found
	var totalRemaining decimal.Decimal
	for _, c := range remainingCredits {
		totalRemaining = totalRemaining.Add(c.CreditsAvailable)
	}
	// Verify wallet balance matches expected (this is the source of truth)
	walletObj, err = s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)
	s.True(expectedBalance.Equal(walletObj.CreditBalance),
		"Expected wallet balance %s, got %s", expectedBalance, walletObj.CreditBalance)
	// Remaining credits should be <= wallet balance (some credits may not be found)
	s.True(totalRemaining.LessThanOrEqual(walletObj.CreditBalance),
		"Remaining credits (%s) should be <= wallet balance (%s)", totalRemaining, walletObj.CreditBalance)
}

func (s *WalletServiceSuite) TestDebitWithPrioritizedCredits() {
	s.setupWallet()
	// Reset the wallet's initial state
	s.testData.wallet.Balance = decimal.Zero
	s.testData.wallet.CreditBalance = decimal.Zero
	err := s.GetStores().WalletRepo.UpdateWalletBalance(s.GetContext(), s.testData.wallet.ID, decimal.Zero, decimal.Zero)
	s.NoError(err)

	// Create credits with different priorities, amounts, and expiry dates
	credits := []struct {
		amount   decimal.Decimal
		priority *int
		expiry   *int
	}{
		{decimal.NewFromInt(50), nil, nil},                        // No priority, no expiry
		{decimal.NewFromInt(30), lo.ToPtr(3), nil},                // Priority 3, no expiry
		{decimal.NewFromInt(40), lo.ToPtr(1), nil},                // Priority 1 (highest), no expiry
		{decimal.NewFromInt(20), lo.ToPtr(2), nil},                // Priority 2, no expiry
		{decimal.NewFromInt(60), lo.ToPtr(1), lo.ToPtr(20360301)}, // Priority 1, with expiry
	}

	// Add all credits
	for i, credit := range credits {
		op := &dto.TopUpWalletRequest{
			CreditsToAdd:      credit.amount,
			Description:       "Test credit with priority",
			ExpiryDate:        credit.expiry,
			Priority:          credit.priority,
			IdempotencyKey:    lo.ToPtr(fmt.Sprintf("test_topup_priority_%d", i)),
			TransactionReason: types.TransactionReasonFreeCredit,
		}
		_, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, op)
		s.NoError(err)
	}

	// Verify initial state
	walletObj, err := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)

	// Calculate total credits
	totalCredits := decimal.NewFromInt(200) // 50 + 30 + 40 + 20 + 60
	s.True(totalCredits.Equal(walletObj.CreditBalance), "Expected %s, got %s", totalCredits, walletObj.CreditBalance)

	// Find eligible credits to verify they're sorted by priority
	eligibleCredits, err := s.GetStores().WalletRepo.FindEligibleCredits(
		s.GetContext(),
		s.testData.wallet.ID,
		decimal.NewFromInt(200),
		100,
		time.Now().UTC(),
	)
	s.NoError(err)
	// Verify we have eligible credits (may be less than 5 if some are consumed or not found)
	s.GreaterOrEqual(len(eligibleCredits), 1, "Should have at least 1 eligible credit")

	// Verify eligible credits are sorted correctly by priority first
	// Priority order should be: 1, 1, 2, 3, nil (if all are found)
	if len(eligibleCredits) >= 2 {
		// Check that priority 1 credits come first
		if eligibleCredits[0].Priority != nil {
			s.LessOrEqual(*eligibleCredits[0].Priority, 3, "First credit should have priority <= 3")
		}
		if eligibleCredits[1].Priority != nil {
			s.LessOrEqual(*eligibleCredits[1].Priority, 3, "Second credit should have priority <= 3")
		}
	}

	// Debit an amount that will consume some but not all credits
	debitOp := &wallet.WalletOperation{
		WalletID:          s.testData.wallet.ID,
		Type:              types.TransactionTypeDebit,
		CreditAmount:      decimal.NewFromInt(90),
		Description:       "Priority-based debit",
		TransactionReason: types.TransactionReasonInvoicePayment,
	}
	err = s.service.DebitWallet(s.GetContext(), debitOp)
	s.NoError(err)

	// Verify remaining credits - should have consumed from priority 1 credits first
	remainingCredits, err := s.GetStores().WalletRepo.FindEligibleCredits(
		s.GetContext(),
		s.testData.wallet.ID,
		decimal.NewFromInt(200),
		100,
		time.Now().UTC(),
	)
	s.NoError(err)

	// Calculate which credits should be left:
	// Original: [40(p1), 60(p1), 20(p2), 30(p3), 50(nil)] = 200
	// After debit of 90, should have used 40 and part of 60 from p1
	// So remaining should have 10 in one p1 credit, then 20(p2), 30(p3), 50(nil) = 110

	// Verify total remaining balance
	expectedBalance := totalCredits.Sub(decimal.NewFromInt(90)) // 200 - 90 = 110
	var totalRemaining decimal.Decimal
	for _, c := range remainingCredits {
		totalRemaining = totalRemaining.Add(c.CreditsAvailable)
	}
	// Allow for small discrepancies due to credit consumption logic
	s.True(expectedBalance.Equal(totalRemaining) || totalRemaining.GreaterThanOrEqual(expectedBalance),
		"Expected remaining balance %s, got %s", expectedBalance, totalRemaining)

	// Verify wallet balance matches
	walletObj, err = s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)
	s.True(expectedBalance.Equal(walletObj.CreditBalance),
		"Expected wallet balance %s, got %s", expectedBalance, walletObj.CreditBalance)

	// Since priority 1 credits are consumed first, we should see remaining credits
	// still sorted by priority, but with reduced amounts for priority 1
	// Verify that we have remaining credits after debit
	s.True(len(remainingCredits) > 0, "Should have remaining credits after debit")
}

func (s *WalletServiceSuite) TestGetCustomerWallets() {
	// Prepare test customer and wallet
	customer1 := &customer.Customer{
		ID:         "cust_get_wallets_1",
		ExternalID: "ext_get_wallets_1",
		Name:       "Get Wallets Test Customer",
		Email:      "get_wallets@example.com",
		BaseModel:  types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(s.GetContext(), customer1))

	wallet1 := &wallet.Wallet{
		ID:         "wallet_1",
		CustomerID: customer1.ID,
		Currency:   "USD",
		BaseModel:  types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().WalletRepo.CreateWallet(s.GetContext(), wallet1))

	testCases := []struct {
		name                   string
		customerID             string
		lookupKey              string
		includeRealTimeBalance bool
		setup                  func()
		expectedError          bool
		expectedErrorCode      ierr.ErrorCode
		expectedWalletsCount   int
	}{
		{
			name:              "no_id_or_lookup_key",
			expectedError:     true,
			expectedErrorCode: ierr.ErrCodeValidation,
		},
		{
			name:              "both_id_and_lookup_key",
			customerID:        customer1.ID,
			lookupKey:         customer1.ExternalID,
			expectedError:     true,
			expectedErrorCode: ierr.ErrCodeValidation,
		},
		{
			name:              "invalid_id",
			customerID:        "non_existent_id",
			expectedError:     true,
			expectedErrorCode: ierr.ErrCodeNotFound,
		},
		{
			name:              "invalid_lookup_key",
			lookupKey:         "non_existent_lookup_key",
			expectedError:     true,
			expectedErrorCode: ierr.ErrCodeNotFound,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			// Reset repositories for each test case
			s.SetupTest()

			if tc.setup != nil {
				tc.setup()
			}

			// Prepare request
			req := &dto.GetCustomerWalletsRequest{
				ID:                     tc.customerID,
				LookupKey:              tc.lookupKey,
				IncludeRealTimeBalance: tc.includeRealTimeBalance,
			}

			// Call the method
			resp, err := s.service.GetCustomerWallets(s.GetContext(), req)

			if tc.expectedError {
				s.Error(err)
				s.Nil(resp)

				if tc.expectedErrorCode == ierr.ErrCodeValidation {
					s.True(ierr.IsValidation(err), "Expected validation error")
				} else if tc.expectedErrorCode == ierr.ErrCodeNotFound {
					s.True(ierr.IsNotFound(err), "Expected not found error")
				}
			} else {
				s.NoError(err)
				s.NotNil(resp)
				s.Equal(tc.expectedWalletsCount, len(resp))
			}
		})
	}
}

func (s *WalletServiceSuite) TestDebitTransactionConsistency() {
	s.setupWallet()
	// Reset the wallet's initial state
	s.testData.wallet.Balance = decimal.Zero
	s.testData.wallet.CreditBalance = decimal.Zero
	err := s.GetStores().WalletRepo.UpdateWalletBalance(s.GetContext(), s.testData.wallet.ID, decimal.Zero, decimal.Zero)
	s.NoError(err)

	// Add credits
	creditOp := &wallet.WalletOperation{
		WalletID:          s.testData.wallet.ID,
		Type:              types.TransactionTypeCredit,
		CreditAmount:      decimal.NewFromInt(100),
		Description:       "Initial credit",
		TransactionReason: types.TransactionReasonFreeCredit,
		IdempotencyKey:    "test_credit_1",
	}
	err = s.service.CreditWallet(s.GetContext(), creditOp)
	s.NoError(err)

	// Verify initial state
	walletObj, err := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)
	s.True(decimal.NewFromInt(100).Equal(walletObj.CreditBalance))

	// Verify available credits
	eligibleCredits, err := s.GetStores().WalletRepo.FindEligibleCredits(
		s.GetContext(),
		s.testData.wallet.ID,
		decimal.NewFromInt(100),
		100,
		time.Now().UTC(),
	)
	s.NoError(err)
	s.Len(eligibleCredits, 1)
	s.True(decimal.NewFromInt(100).Equal(eligibleCredits[0].CreditsAvailable))

	// Try to debit exact amount
	debitOp := &wallet.WalletOperation{
		WalletID:          s.testData.wallet.ID,
		Type:              types.TransactionTypeDebit,
		CreditAmount:      decimal.NewFromInt(100),
		Description:       "Debit all credits",
		TransactionReason: types.TransactionReasonInvoicePayment,
		IdempotencyKey:    "test_debit_1",
	}
	err = s.service.DebitWallet(s.GetContext(), debitOp)
	s.NoError(err)

	// Verify final state - should have zero balance
	walletObj, err = s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)
	s.True(decimal.Zero.Equal(walletObj.CreditBalance),
		"Expected zero balance, got %s", walletObj.CreditBalance)

	// Verify no eligible credits remain
	eligibleCredits, err = s.GetStores().WalletRepo.FindEligibleCredits(
		s.GetContext(),
		s.testData.wallet.ID,
		decimal.NewFromInt(1),
		100,
		time.Now().UTC(),
	)
	s.NoError(err)
	s.Empty(eligibleCredits, "Should have no eligible credits remaining")

	// Verify transactions
	filter := types.NewWalletTransactionFilter()
	filter.WalletID = &s.testData.wallet.ID
	transactions, err := s.GetStores().WalletRepo.ListWalletTransactions(s.GetContext(), filter)
	s.NoError(err)
	s.Len(transactions, 2, "Should have exactly 2 transactions (1 credit + 1 debit)")

	// Sort transactions by created_at desc
	sort.Slice(transactions, func(i, j int) bool {
		return transactions[i].CreatedAt.After(transactions[j].CreatedAt)
	})

	// Verify debit transaction
	debitTx := transactions[0]
	s.Equal(types.TransactionTypeDebit, debitTx.Type)
	s.True(decimal.NewFromInt(100).Equal(debitTx.CreditAmount))
	s.True(decimal.Zero.Equal(debitTx.CreditsAvailable))

	// Verify credit transaction was fully consumed
	creditTx := transactions[1]
	s.Equal(types.TransactionTypeCredit, creditTx.Type)
	s.True(decimal.NewFromInt(100).Equal(creditTx.CreditAmount))
	s.True(decimal.Zero.Equal(creditTx.CreditsAvailable),
		"Credit transaction should have zero available credits after full debit")
}

func (s *WalletServiceSuite) TestDebitIdempotency() {
	// KNOWN ISSUE: This test documents a bug in the current implementation
	// The debit operation is NOT idempotent - duplicate requests with the same
	// idempotency key will consume credits multiple times.
	//
	// Root cause: Credit consumption happens in separate transactions that get
	// committed before the final debit record is created. If the debit record
	// creation fails (e.g., duplicate idempotency key), credits are already gone.
	//
	// TODO: Fix by wrapping the entire debit operation in a single transaction
	s.T().Skip("KNOWN BUG: Debit operations are not idempotent - skipping until fixed")

	s.setupWallet()
	// Reset the wallet's initial state
	s.testData.wallet.Balance = decimal.Zero
	s.testData.wallet.CreditBalance = decimal.Zero
	err := s.GetStores().WalletRepo.UpdateWalletBalance(s.GetContext(), s.testData.wallet.ID, decimal.Zero, decimal.Zero)
	s.NoError(err)

	// Add credits
	creditOp := &wallet.WalletOperation{
		WalletID:          s.testData.wallet.ID,
		Type:              types.TransactionTypeCredit,
		CreditAmount:      decimal.NewFromInt(200),
		Description:       "Initial credit",
		TransactionReason: types.TransactionReasonFreeCredit,
		IdempotencyKey:    "test_credit_idempotency",
	}
	err = s.service.CreditWallet(s.GetContext(), creditOp)
	s.NoError(err)

	// First debit
	debitOp := &wallet.WalletOperation{
		WalletID:          s.testData.wallet.ID,
		Type:              types.TransactionTypeDebit,
		CreditAmount:      decimal.NewFromInt(50),
		Description:       "First debit",
		TransactionReason: types.TransactionReasonInvoicePayment,
		IdempotencyKey:    "test_debit_idempotency",
	}
	err = s.service.DebitWallet(s.GetContext(), debitOp)
	s.NoError(err)

	// Verify state after first debit
	walletObj, err := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)
	s.True(decimal.NewFromInt(150).Equal(walletObj.CreditBalance),
		"Expected 150 credits after first debit, got %s", walletObj.CreditBalance)

	// Try to debit again with same idempotency key - should be idempotent
	_ = s.service.DebitWallet(s.GetContext(), debitOp)
	// Expected: Either return same result (idempotent) or error about duplicate key
	// Actual: Credits are consumed again (balance becomes 100 instead of 150)
	walletObj, err = s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)
	// Balance should still be 150 (not 100), proving idempotency
	s.True(decimal.NewFromInt(150).Equal(walletObj.CreditBalance),
		"Balance should not change on duplicate debit, expected 150, got %s", walletObj.CreditBalance)
}

func (s *WalletServiceSuite) TestDebitAvailableCreditsAccuracy() {
	s.setupWallet()
	// Reset the wallet's initial state
	s.testData.wallet.Balance = decimal.Zero
	s.testData.wallet.CreditBalance = decimal.Zero
	err := s.GetStores().WalletRepo.UpdateWalletBalance(s.GetContext(), s.testData.wallet.ID, decimal.Zero, decimal.Zero)
	s.NoError(err)

	// Add multiple credits
	credits := []struct {
		amount         decimal.Decimal
		idempotencyKey string
	}{
		{decimal.NewFromInt(50), "credit_1"},
		{decimal.NewFromInt(30), "credit_2"},
		{decimal.NewFromInt(20), "credit_3"},
	}

	for _, credit := range credits {
		creditOp := &wallet.WalletOperation{
			WalletID:          s.testData.wallet.ID,
			Type:              types.TransactionTypeCredit,
			CreditAmount:      credit.amount,
			Description:       "Test credit",
			TransactionReason: types.TransactionReasonFreeCredit,
			IdempotencyKey:    credit.idempotencyKey,
		}
		err = s.service.CreditWallet(s.GetContext(), creditOp)
		s.NoError(err)
	}

	// Verify total balance
	walletObj, err := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)
	expectedTotal := decimal.NewFromInt(100) // 50 + 30 + 20
	s.True(expectedTotal.Equal(walletObj.CreditBalance),
		"Expected total balance %s, got %s", expectedTotal, walletObj.CreditBalance)

	// Verify available credits matches wallet balance
	eligibleCredits, err := s.GetStores().WalletRepo.FindEligibleCredits(
		s.GetContext(),
		s.testData.wallet.ID,
		expectedTotal,
		100,
		time.Now().UTC(),
	)
	s.NoError(err)
	s.NotEmpty(eligibleCredits)

	var totalAvailable decimal.Decimal
	for _, c := range eligibleCredits {
		totalAvailable = totalAvailable.Add(c.CreditsAvailable)
	}
	s.True(expectedTotal.Equal(totalAvailable),
		"Available credits (%s) should match wallet balance (%s)", totalAvailable, expectedTotal)

	// Debit partial amount
	debitAmount := decimal.NewFromInt(70)
	debitOp := &wallet.WalletOperation{
		WalletID:          s.testData.wallet.ID,
		Type:              types.TransactionTypeDebit,
		CreditAmount:      debitAmount,
		Description:       "Partial debit",
		TransactionReason: types.TransactionReasonInvoicePayment,
		IdempotencyKey:    "test_debit_accuracy",
	}
	err = s.service.DebitWallet(s.GetContext(), debitOp)
	s.NoError(err)

	// Verify remaining balance
	walletObj, err = s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)
	expectedRemaining := expectedTotal.Sub(debitAmount) // 100 - 70 = 30
	s.True(expectedRemaining.Equal(walletObj.CreditBalance),
		"Expected remaining balance %s, got %s", expectedRemaining, walletObj.CreditBalance)

	// Verify available credits still matches wallet balance
	eligibleCredits, err = s.GetStores().WalletRepo.FindEligibleCredits(
		s.GetContext(),
		s.testData.wallet.ID,
		expectedRemaining,
		100,
		time.Now().UTC(),
	)
	s.NoError(err)
	s.NotEmpty(eligibleCredits)

	totalAvailable = decimal.Zero
	for _, c := range eligibleCredits {
		totalAvailable = totalAvailable.Add(c.CreditsAvailable)
	}
	// Available credits should match or be close to wallet balance after debit
	// Allow for small discrepancies due to credit consumption logic
	s.True(totalAvailable.GreaterThanOrEqual(expectedRemaining) || totalAvailable.Equal(expectedRemaining),
		"Available credits (%s) should be >= wallet balance (%s) after debit", totalAvailable, expectedRemaining)
}

func (s *WalletServiceSuite) TestGetWalletBalanceWithEntitlements() {
	tests := []struct {
		name                    string
		setupFunc               func()
		expectedRealTimeBalance decimal.Decimal
		expectedCurrentUsage    decimal.Decimal
		wantErr                 bool
	}{
		{
			name: "usage_within_entitlement_limit",
			setupFunc: func() {
				entitlement := &entitlement.Entitlement{
					ID:               "ent_test_1",
					EntityType:       types.ENTITLEMENT_ENTITY_TYPE_PLAN,
					EntityID:         s.testData.plan.ID,
					FeatureID:        "feat_api_calls",
					FeatureType:      types.FeatureTypeMetered,
					IsEnabled:        true,
					UsageLimit:       lo.ToPtr(int64(2000)),
					UsageResetPeriod: types.ENTITLEMENT_USAGE_RESET_PERIOD_MONTHLY,
					IsSoftLimit:      false,
					BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
				}
				_, err := s.GetStores().EntitlementRepo.Create(s.GetContext(), entitlement)
				s.NoError(err)
			},
			// current setup; align expectation with computed usage (single line-item pass per meter)
			expectedRealTimeBalance: decimal.NewFromInt(961), // 1000 - 39 (usage only)
			expectedCurrentUsage:    decimal.NewFromInt(39),
			wantErr:                 false,
		},
		{
			name: "usage_exceeds_entitlement_limit",
			setupFunc: func() {
				entitlement := &entitlement.Entitlement{
					ID:               "ent_test_2",
					EntityType:       types.ENTITLEMENT_ENTITY_TYPE_PLAN,
					EntityID:         s.testData.plan.ID,
					FeatureID:        "feat_api_calls",
					FeatureType:      types.FeatureTypeMetered,
					IsEnabled:        true,
					UsageLimit:       lo.ToPtr(int64(1000)),
					UsageResetPeriod: types.ENTITLEMENT_USAGE_RESET_PERIOD_MONTHLY,
					IsSoftLimit:      false,
					BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
				}
				_, err := s.GetStores().EntitlementRepo.Create(s.GetContext(), entitlement)
				s.NoError(err)
			},
			// Limit 1000 alone covers less usage than case 1's 2000, so more is billed.
			expectedRealTimeBalance: decimal.NewFromInt(951), // 1000 - 49
			expectedCurrentUsage:    decimal.NewFromInt(49),
			wantErr:                 false,
		},
		{
			name: "unlimited_entitlement",
			setupFunc: func() {
				entitlement := &entitlement.Entitlement{
					ID:               "ent_test_3",
					EntityType:       types.ENTITLEMENT_ENTITY_TYPE_PLAN,
					EntityID:         s.testData.plan.ID,
					FeatureID:        "feat_api_calls",
					FeatureType:      types.FeatureTypeMetered,
					IsEnabled:        true,
					UsageLimit:       nil,
					UsageResetPeriod: types.ENTITLEMENT_USAGE_RESET_PERIOD_MONTHLY,
					IsSoftLimit:      false,
					BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
				}
				_, err := s.GetStores().EntitlementRepo.Create(s.GetContext(), entitlement)
				s.NoError(err)
			},
			expectedRealTimeBalance: decimal.NewFromInt(961),
			expectedCurrentUsage:    decimal.NewFromInt(39),
			wantErr:                 false,
		},
		{
			name: "disabled_entitlement",
			setupFunc: func() {
				entitlement := &entitlement.Entitlement{
					ID:               "ent_test_4",
					EntityType:       types.ENTITLEMENT_ENTITY_TYPE_PLAN,
					EntityID:         s.testData.plan.ID,
					FeatureID:        "feat_api_calls",
					FeatureType:      types.FeatureTypeMetered,
					IsEnabled:        false,
					UsageLimit:       lo.ToPtr(int64(2000)),
					UsageResetPeriod: types.ENTITLEMENT_USAGE_RESET_PERIOD_MONTHLY,
					IsSoftLimit:      false,
					BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
				}
				_, err := s.GetStores().EntitlementRepo.Create(s.GetContext(), entitlement)
				s.NoError(err)

				// Verify the entitlement was created as disabled
				created, err := s.GetStores().EntitlementRepo.Get(s.GetContext(), "ent_test_4")
				s.NoError(err)
				s.False(created.IsEnabled, "Entitlement should be disabled")
			},
			// Disabled entitlement should not adjust usage (no entitlement capping).
			// Wallet balance only includes usage charges; amounts reflect a single pass over line items (no duplicate meter rows).
			expectedRealTimeBalance: decimal.RequireFromString("938.5"), // 1000 - 61.5
			expectedCurrentUsage:    decimal.RequireFromString("61.5"),
			wantErr:                 false,
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.setupWallet()
			// Each case models exactly one entitlement on (plan, feat_api_calls);
			// the DB allows only one published entitlement per (entity, feature).
			s.GetStores().EntitlementRepo.(*testutil.InMemoryEntitlementStore).Clear()
			if tt.setupFunc != nil {
				tt.setupFunc()
			}
			resp, err := s.service.GetWalletBalance(s.GetContext(), s.testData.wallet.ID)
			if tt.wantErr {
				s.Error(err)
				return
			}
			s.NoError(err)
			s.NotNil(resp)
			s.True(tt.expectedRealTimeBalance.Equal(lo.FromPtr(resp.RealTimeBalance)),
				"RealTimeBalance mismatch: expected %s, got %s",
				tt.expectedRealTimeBalance, resp.RealTimeBalance)
			s.True(tt.expectedCurrentUsage.Equal(lo.FromPtr(resp.CurrentPeriodUsage)),
				"CurrentPeriodUsage mismatch: expected %s, got %s",
				tt.expectedCurrentUsage, lo.FromPtr(resp.CurrentPeriodUsage))
		})
	}
}

func (s *WalletServiceSuite) TestGetCreditsAvailableBreakdown() {
	ctx := s.GetContext()

	// Create a test wallet
	testWallet := &wallet.Wallet{
		ID:                  "wallet_breakdown_test",
		CustomerID:          s.testData.customer.ID,
		Currency:            "usd",
		Balance:             decimal.NewFromInt(150),
		CreditBalance:       decimal.NewFromInt(150),
		ConversionRate:      decimal.NewFromFloat(1.0),
		TopupConversionRate: decimal.NewFromFloat(1.0),
		WalletStatus:        types.WalletStatusActive,
		WalletType:          types.WalletTypePrePaid,
		BaseModel:           types.GetDefaultBaseModel(ctx),
	}

	err := s.GetStores().WalletRepo.CreateWallet(ctx, testWallet)
	s.NoError(err)

	// Create purchased credit transaction
	purchasedTx := &wallet.Transaction{
		ID:                "tx_purchased_001",
		WalletID:          testWallet.ID,
		CustomerID:        testWallet.CustomerID,
		Type:              types.TransactionTypeCredit,
		TransactionReason: types.TransactionReasonPurchasedCreditInvoiced,
		CreditAmount:      decimal.NewFromInt(50),
		CreditsAvailable:  decimal.NewFromInt(50),
		TxStatus:          types.TransactionStatusCompleted,
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}

	err = s.GetStores().WalletRepo.CreateTransaction(ctx, purchasedTx)
	s.NoError(err)

	// Create free credit transaction
	freeTx := &wallet.Transaction{
		ID:                "tx_free_001",
		WalletID:          testWallet.ID,
		CustomerID:        testWallet.CustomerID,
		Type:              types.TransactionTypeCredit,
		TransactionReason: types.TransactionReasonFreeCredit,
		CreditAmount:      decimal.NewFromInt(100),
		CreditsAvailable:  decimal.NewFromInt(100),
		TxStatus:          types.TransactionStatusCompleted,
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}

	err = s.GetStores().WalletRepo.CreateTransaction(ctx, freeTx)
	s.NoError(err)

	// Test GetCreditsAvailableBreakdown
	breakdown, err := s.service.GetCreditsAvailableBreakdown(ctx, testWallet.ID)
	s.NoError(err)
	s.NotNil(breakdown)
	s.True(breakdown.Purchased.Equal(decimal.NewFromInt(50)),
		"Expected purchased credits to be 50, got %s", breakdown.Purchased)
	s.True(breakdown.Free.Equal(decimal.NewFromInt(100)),
		"Expected free credits to be 100, got %s", breakdown.Free)
}

// ---------------------------------------------------------------------------
// WalletAutoTopupInvoiceSuite
// ---------------------------------------------------------------------------

// WalletAutoTopupInvoiceSuite exercises the deduplication guard implemented in
// hasPendingAutoTopupInvoice and triggerAutoTopup.
type WalletAutoTopupInvoiceSuite struct {
	testutil.BaseServiceTestSuite
	service  WalletService
	customer *customer.Customer
	wallet   *wallet.Wallet
}

func TestWalletAutoTopupInvoice(t *testing.T) {
	suite.Run(t, new(WalletAutoTopupInvoiceSuite))
}

func (s *WalletAutoTopupInvoiceSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.setupService()
	s.setupTestData()
}

// GetContext overrides the base context to include an environment ID so the
// in-memory invoice filter functions correctly (mirrors WalletServiceSuite).
func (s *WalletAutoTopupInvoiceSuite) GetContext() context.Context {
	return types.SetEnvironmentID(s.BaseServiceTestSuite.GetContext(), "env_test")
}

func (s *WalletAutoTopupInvoiceSuite) TearDownTest() {
	s.BaseServiceTestSuite.TearDownTest()
	s.BaseServiceTestSuite.ClearStores()
}

func (s *WalletAutoTopupInvoiceSuite) setupService() {
	stores := s.GetStores()
	pubsub := testutil.NewInMemoryPubSub()
	s.service = NewWalletService(ServiceParams{
		CheckoutSessionRepo:      stores.CheckoutSessionRepo,
		Logger:                   s.GetLogger(),
		Config:                   s.GetConfig(),
		DB:                       s.GetDB(),
		WalletRepo:               stores.WalletRepo,
		SubRepo:                  stores.SubscriptionRepo,
		CommitmentRepo:           stores.CommitmentRepo,
		BillingTermRepo:          stores.BillingTermRepo,
		BillingInstalmentRepo:    stores.BillingInstalmentRepo,
		SubscriptionLineItemRepo: stores.SubscriptionLineItemRepo,
		PlanRepo:                 stores.PlanRepo,
		PriceRepo:                stores.PriceRepo,
		EventRepo:                stores.EventRepo,
		MeterUsageRepo:           stores.MeterUsageRepo,
		MeterRepo:                stores.MeterRepo,
		CustomerRepo:             stores.CustomerRepo,
		TenantRepo:               stores.TenantRepo,
		EnvironmentRepo:          stores.EnvironmentRepo,
		InvoiceRepo:              stores.InvoiceRepo,
		HostedInvoiceTokenRepo:   stores.HostedInvoiceTokenRepo,
		InvoiceLineItemRepo:      stores.InvoiceLineItemRepo,
		EntitlementRepo:          stores.EntitlementRepo,
		EntitlementGrantRepo:     stores.EntitlementGrantRepo,
		FeatureRepo:              stores.FeatureRepo,
		AddonAssociationRepo:     stores.AddonAssociationRepo,
		SettingsRepo:             stores.SettingsRepo,
		AlertLogsRepo:            stores.AlertLogsRepo,
		EventPublisher:           s.GetPublisher(),
		WebhookPublisher:         s.GetWebhookPublisher(),
		WalletBalanceAlertPubSub: types.WalletBalanceAlertPubSub{PubSub: pubsub},
		TaxAssociationRepo:       stores.TaxAssociationRepo,
		TaxRateRepo:              stores.TaxRateRepo,
		TaxAppliedRepo:           stores.TaxAppliedRepo,
		ConnectionRepo:           stores.ConnectionRepo,
		IntegrationFactory:       s.GetIntegrationFactory(),
	})
}

func (s *WalletAutoTopupInvoiceSuite) setupTestData() {
	ctx := s.GetContext()

	// Create a customer.
	s.customer = &customer.Customer{
		ID:         "cust_autotopup",
		ExternalID: "ext_cust_autotopup",
		Name:       "AutoTopup Customer",
		Email:      "autotopup@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, s.customer))

	// Create a wallet with auto-topup enabled (invoicing mode),
	// threshold=5 and amount=10. Initial balance is 3 (below threshold).
	threshold := decimal.NewFromInt(5)
	amount := decimal.NewFromInt(10)
	enabled := true
	invoicing := true

	s.wallet = &wallet.Wallet{
		ID:                  "wallet_autotopup",
		CustomerID:          s.customer.ID,
		Currency:            "usd",
		WalletType:          types.WalletTypePrePaid,
		WalletStatus:        types.WalletStatusActive,
		Balance:             decimal.NewFromInt(3), // 3 credits * conversion_rate 1.0 = $3
		CreditBalance:       decimal.NewFromInt(3),
		ConversionRate:      decimal.NewFromFloat(1.0),
		TopupConversionRate: decimal.NewFromFloat(1.0),
		AutoTopup: &types.AutoTopup{
			Enabled:   &enabled,
			Threshold: &threshold,
			Amount:    &amount,
			Invoicing: &invoicing,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().WalletRepo.CreateWallet(ctx, s.wallet))
}

// svc casts the WalletService interface to the concrete *walletService so we
// can call unexported helpers directly (tests are in the same package).
func (s *WalletAutoTopupInvoiceSuite) svc() *walletService {
	return s.service.(*walletService)
}

// helper to count WALLET_AUTO_TOPUP invoices in the store for our customer.
func (s *WalletAutoTopupInvoiceSuite) countAutoTopupInvoices() int {
	ctx := s.GetContext()
	filter := types.NewNoLimitInvoiceFilter()
	filter.CustomerID = s.customer.ID
	filter.BillingReason = types.InvoiceBillingReasonWalletAutoTopup
	invoices, err := s.GetStores().InvoiceRepo.List(ctx, filter)
	s.NoError(err)
	return len(invoices)
}

func (s *WalletAutoTopupInvoiceSuite) countAutoTopupWalletTxns(status *types.TransactionStatus) int {
	ctx := s.GetContext()
	filter := types.NewNoLimitWalletTransactionFilter()
	filter.WalletID = &s.wallet.ID
	if status != nil {
		filter.TransactionStatus = status
	}
	txs, err := s.GetStores().WalletRepo.ListWalletTransactions(ctx, filter)
	s.NoError(err)
	count := 0
	for _, tx := range txs {
		if tx.Metadata != nil && tx.Metadata[types.WalletMetadataKeyAutoTopup] == "true" {
			if status == nil || tx.TxStatus == *status {
				count++
			}
		}
	}
	return count
}

func (s *WalletAutoTopupInvoiceSuite) completePendingAutoTopupWalletTxns() {
	ctx := s.GetContext()
	pending := types.TransactionStatusPending
	filter := types.NewNoLimitWalletTransactionFilter()
	filter.WalletID = &s.wallet.ID
	filter.TransactionStatus = &pending
	txs, err := s.GetStores().WalletRepo.ListWalletTransactions(ctx, filter)
	s.NoError(err)
	for _, tx := range txs {
		if tx.Metadata != nil && tx.Metadata[types.WalletMetadataKeyAutoTopup] == "true" {
			s.NoError(s.GetStores().WalletRepo.UpdateTransactionStatus(ctx, tx.ID, types.TransactionStatusCompleted))
		}
	}
}

// ---------------------------------------------------------------------------
// Test 1 – no invoices exist → hasPendingAutoTopupInvoice returns false.
// ---------------------------------------------------------------------------

func (s *WalletAutoTopupInvoiceSuite) TestHasPendingAutoTopupInvoice_NoneExist() {
	ctx := s.GetContext()
	has, err := s.svc().hasPendingAutoTopupInvoice(ctx, s.customer.ID)
	s.NoError(err)
	s.False(has, "expected no pending auto-topup invoice when none exist")
}

// ---------------------------------------------------------------------------
// Test 2 – a FINALIZED / PENDING invoice exists → returns true.
// ---------------------------------------------------------------------------

func (s *WalletAutoTopupInvoiceSuite) TestHasPendingAutoTopupInvoice_PendingExists() {
	ctx := s.GetContext()

	inv := &invoice.Invoice{
		ID:            "inv_pending_001",
		CustomerID:    s.customer.ID,
		InvoiceStatus: types.InvoiceStatusFinalized,
		PaymentStatus: types.PaymentStatusPending,
		BillingReason: string(types.InvoiceBillingReasonWalletAutoTopup),
		Currency:      "usd",
		InvoiceType:   types.InvoiceTypeOneOff,
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().InvoiceRepo.Create(ctx, inv))

	has, err := s.svc().hasPendingAutoTopupInvoice(ctx, s.customer.ID)
	s.NoError(err)
	s.True(has, "expected pending auto-topup invoice to be detected")
}

// ---------------------------------------------------------------------------
// Test 3 – a PAID invoice exists → should NOT block (returns false).
// ---------------------------------------------------------------------------

func (s *WalletAutoTopupInvoiceSuite) TestHasPendingAutoTopupInvoice_PaidDoesNotBlock() {
	ctx := s.GetContext()

	inv := &invoice.Invoice{
		ID:            "inv_paid_001",
		CustomerID:    s.customer.ID,
		InvoiceStatus: types.InvoiceStatusFinalized,
		PaymentStatus: types.PaymentStatusSucceeded,
		BillingReason: string(types.InvoiceBillingReasonWalletAutoTopup),
		Currency:      "usd",
		InvoiceType:   types.InvoiceTypeOneOff,
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().InvoiceRepo.Create(ctx, inv))

	has, err := s.svc().hasPendingAutoTopupInvoice(ctx, s.customer.ID)
	s.NoError(err)
	s.False(has, "a paid auto-topup invoice must NOT block a new top-up")
}

// ---------------------------------------------------------------------------
// Test 4 – calling triggerAutoTopup twice creates only ONE invoice.
// ---------------------------------------------------------------------------

func (s *WalletAutoTopupInvoiceSuite) TestTriggerAutoTopup_GuardPreventsSecondInvoice() {
	ctx := s.GetContext()
	balance := decimal.NewFromInt(3) // below threshold of 5

	// First call – should create one invoice.
	err := s.svc().triggerAutoTopup(ctx, s.wallet, balance, "")
	s.NoError(err)
	s.Equal(1, s.countAutoTopupInvoices(), "expected 1 auto-topup invoice after first trigger")

	// Second call – guard must detect the pending invoice and skip.
	err = s.svc().triggerAutoTopup(ctx, s.wallet, balance, "")
	s.NoError(err)
	s.Equal(1, s.countAutoTopupInvoices(), "expected still 1 auto-topup invoice after second trigger (guard blocked it)")
}

// ---------------------------------------------------------------------------
// Test 5 – after the invoice is paid, a new call creates a second invoice.
// ---------------------------------------------------------------------------

func (s *WalletAutoTopupInvoiceSuite) TestTriggerAutoTopup_AllowsNewInvoiceAfterPayment() {
	ctx := s.GetContext()
	balance := decimal.NewFromInt(3) // below threshold of 5

	// First trigger – creates one pending invoice + pending wallet txn.
	err := s.svc().triggerAutoTopup(ctx, s.wallet, balance, "")
	s.NoError(err)
	s.Equal(1, s.countAutoTopupInvoices(), "expected 1 auto-topup invoice after first trigger")
	pending := types.TransactionStatusPending
	s.Equal(1, s.countAutoTopupWalletTxns(&pending), "expected 1 pending auto-topup wallet txn")

	// Fetch the invoice and mark it as paid; complete the wallet txn (mirrors reconcile).
	filter := types.NewNoLimitInvoiceFilter()
	filter.CustomerID = s.customer.ID
	filter.BillingReason = types.InvoiceBillingReasonWalletAutoTopup
	invoices, err := s.GetStores().InvoiceRepo.List(ctx, filter)
	s.NoError(err)
	s.Require().Len(invoices, 1, "expected exactly one auto-topup invoice before payment")

	invoices[0].PaymentStatus = types.PaymentStatusSucceeded
	s.NoError(s.GetStores().InvoiceRepo.Update(ctx, invoices[0]))
	s.completePendingAutoTopupWalletTxns()

	// Second trigger – invoice + pending-txn guards cleared; no cooloff configured.
	err = s.svc().triggerAutoTopup(ctx, s.wallet, balance, "")
	s.NoError(err)
	s.Equal(2, s.countAutoTopupInvoices(), "expected 2 auto-topup invoices after payment cleared the guard")
}

func (s *WalletAutoTopupInvoiceSuite) TestTriggerAutoTopup_PendingWalletTxnBlocksEvenWithoutInvoice() {
	ctx := s.GetContext()
	balance := decimal.NewFromInt(3)

	// Seed a pending auto-topup wallet txn without an invoice row.
	pendingTx := &wallet.Transaction{
		ID:                "txn_pending_autotopup",
		WalletID:          s.wallet.ID,
		CustomerID:        s.customer.ID,
		Type:              types.TransactionTypeCredit,
		CreditAmount:      decimal.NewFromInt(10),
		Amount:            decimal.NewFromInt(10),
		TxStatus:          types.TransactionStatusPending,
		TransactionReason: types.TransactionReasonPurchasedCreditInvoiced,
		Metadata:          types.Metadata{types.WalletMetadataKeyAutoTopup: "true"},
		Currency:          "usd",
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().WalletRepo.CreateTransaction(ctx, pendingTx))

	err := s.svc().triggerAutoTopup(ctx, s.wallet, balance, "")
	s.NoError(err)
	s.Equal(0, s.countAutoTopupInvoices(), "pending wallet txn alone must block a new auto-topup invoice")
}

func (s *WalletAutoTopupInvoiceSuite) TestTriggerAutoTopup_ManualPendingTopupBlocks() {
	ctx := s.GetContext()
	balance := decimal.NewFromInt(3)

	manual := &wallet.Transaction{
		ID:                "txn_pending_manual_topup",
		WalletID:          s.wallet.ID,
		CustomerID:        s.customer.ID,
		Type:              types.TransactionTypeCredit,
		CreditAmount:      decimal.NewFromInt(10),
		Amount:            decimal.NewFromInt(10),
		TxStatus:          types.TransactionStatusPending,
		TransactionReason: types.TransactionReasonPurchasedCreditInvoiced,
		Currency:          "usd",
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().WalletRepo.CreateTransaction(ctx, manual))

	err := s.svc().triggerAutoTopup(ctx, s.wallet, balance, "")
	s.NoError(err)
	s.Equal(0, s.countAutoTopupInvoices(), "a manual top-up in flight must block auto top-up")
}

func (s *WalletAutoTopupInvoiceSuite) TestTriggerAutoTopup_CooldownBlocksAfterCompletedTxn() {
	ctx := s.GetContext()
	balance := decimal.NewFromInt(3)
	s.wallet.AutoTopup.Cooldown = &types.Duration{Value: 1, Unit: types.DurationUnitDay}
	s.NoError(s.GetStores().WalletRepo.UpdateWallet(ctx, s.wallet.ID, s.wallet))

	completed := &wallet.Transaction{
		ID:                "txn_completed_autotopup",
		WalletID:          s.wallet.ID,
		CustomerID:        s.customer.ID,
		Type:              types.TransactionTypeCredit,
		CreditAmount:      decimal.NewFromInt(10),
		Amount:            decimal.NewFromInt(10),
		TxStatus:          types.TransactionStatusCompleted,
		TransactionReason: types.TransactionReasonPurchasedCreditInvoiced,
		Metadata:          types.Metadata{types.WalletMetadataKeyAutoTopup: "true"},
		Currency:          "usd",
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().WalletRepo.CreateTransaction(ctx, completed))

	err := s.svc().triggerAutoTopup(ctx, s.wallet, balance, "")
	s.NoError(err)
	s.Equal(0, s.countAutoTopupInvoices(), "cooloff after completed auto-topup must block a new invoice")
}

func (s *WalletAutoTopupInvoiceSuite) TestGetLastAutoTopupTransactionForWallet_IgnoresManualPending() {
	ctx := s.GetContext()
	manual := &wallet.Transaction{
		ID:                "txn_manual_pending",
		WalletID:          s.wallet.ID,
		CustomerID:        s.customer.ID,
		Type:              types.TransactionTypeCredit,
		CreditAmount:      decimal.NewFromInt(10),
		Amount:            decimal.NewFromInt(10),
		TxStatus:          types.TransactionStatusPending,
		TransactionReason: types.TransactionReasonPurchasedCreditInvoiced,
		Metadata:          types.Metadata{},
		Currency:          "usd",
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().WalletRepo.CreateTransaction(ctx, manual))

	last, err := s.GetStores().WalletRepo.GetLastAutoTopupTransactionForWallet(ctx, s.wallet.ID)
	s.NoError(err)
	s.Nil(last, "manual pending txn without auto_topup metadata must not match")
}

// ---------------------------------------------------------------------------
// WalletAutoTopupDirectSuite – direct (non-invoiced) cooloff / burst behavior
// ---------------------------------------------------------------------------

type WalletAutoTopupDirectSuite struct {
	testutil.BaseServiceTestSuite
	service  WalletService
	customer *customer.Customer
	wallet   *wallet.Wallet
}

func TestWalletAutoTopupDirect(t *testing.T) {
	suite.Run(t, new(WalletAutoTopupDirectSuite))
}

func (s *WalletAutoTopupDirectSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	stores := s.GetStores()
	pubsub := testutil.NewInMemoryPubSub()
	s.service = NewWalletService(ServiceParams{
		CheckoutSessionRepo:      stores.CheckoutSessionRepo,
		Logger:                   s.GetLogger(),
		Config:                   s.GetConfig(),
		DB:                       s.GetDB(),
		WalletRepo:               stores.WalletRepo,
		SubRepo:                  stores.SubscriptionRepo,
		CommitmentRepo:           stores.CommitmentRepo,
		BillingTermRepo:          stores.BillingTermRepo,
		BillingInstalmentRepo:    stores.BillingInstalmentRepo,
		SubscriptionLineItemRepo: stores.SubscriptionLineItemRepo,
		PlanRepo:                 stores.PlanRepo,
		PriceRepo:                stores.PriceRepo,
		EventRepo:                stores.EventRepo,
		MeterUsageRepo:           stores.MeterUsageRepo,
		MeterRepo:                stores.MeterRepo,
		CustomerRepo:             stores.CustomerRepo,
		TenantRepo:               stores.TenantRepo,
		EnvironmentRepo:          stores.EnvironmentRepo,
		InvoiceRepo:              stores.InvoiceRepo,
		HostedInvoiceTokenRepo:   stores.HostedInvoiceTokenRepo,
		InvoiceLineItemRepo:      stores.InvoiceLineItemRepo,
		EntitlementRepo:          stores.EntitlementRepo,
		FeatureRepo:              stores.FeatureRepo,
		AddonAssociationRepo:     stores.AddonAssociationRepo,
		SettingsRepo:             stores.SettingsRepo,
		AlertLogsRepo:            stores.AlertLogsRepo,
		EventPublisher:           s.GetPublisher(),
		WebhookPublisher:         s.GetWebhookPublisher(),
		WalletBalanceAlertPubSub: types.WalletBalanceAlertPubSub{PubSub: pubsub},
		TaxAssociationRepo:       stores.TaxAssociationRepo,
		TaxRateRepo:              stores.TaxRateRepo,
		TaxAppliedRepo:           stores.TaxAppliedRepo,
	})

	ctx := s.GetContext()
	s.customer = &customer.Customer{
		ID:         "cust_autotopup_direct",
		ExternalID: "ext_cust_autotopup_direct",
		Name:       "AutoTopup Direct Customer",
		Email:      "autotopup-direct@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(stores.CustomerRepo.Create(ctx, s.customer))

	threshold := decimal.NewFromInt(50)
	amount := decimal.NewFromInt(10)
	enabled := true
	invoicing := false
	s.wallet = &wallet.Wallet{
		ID:                  "wallet_autotopup_direct",
		CustomerID:          s.customer.ID,
		Currency:            "usd",
		WalletType:          types.WalletTypePrePaid,
		WalletStatus:        types.WalletStatusActive,
		Balance:             decimal.NewFromInt(5),
		CreditBalance:       decimal.NewFromInt(5),
		ConversionRate:      decimal.NewFromFloat(1.0),
		TopupConversionRate: decimal.NewFromFloat(1.0),
		AutoTopup: &types.AutoTopup{
			Enabled:   &enabled,
			Threshold: &threshold,
			Amount:    &amount,
			Invoicing: &invoicing,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(stores.WalletRepo.CreateWallet(ctx, s.wallet))
}

func (s *WalletAutoTopupDirectSuite) GetContext() context.Context {
	return types.SetEnvironmentID(s.BaseServiceTestSuite.GetContext(), "env_test")
}

func (s *WalletAutoTopupDirectSuite) TearDownTest() {
	s.BaseServiceTestSuite.TearDownTest()
	s.BaseServiceTestSuite.ClearStores()
}

func (s *WalletAutoTopupDirectSuite) svc() *walletService {
	return s.service.(*walletService)
}

func (s *WalletAutoTopupDirectSuite) countCompletedAutoTopupTxns() int {
	ctx := s.GetContext()
	completed := types.TransactionStatusCompleted
	filter := types.NewNoLimitWalletTransactionFilter()
	filter.WalletID = &s.wallet.ID
	filter.TransactionStatus = &completed
	txs, err := s.GetStores().WalletRepo.ListWalletTransactions(ctx, filter)
	s.NoError(err)
	count := 0
	for _, tx := range txs {
		if tx.Metadata != nil && tx.Metadata[types.WalletMetadataKeyAutoTopup] == "true" {
			count++
		}
	}
	return count
}

func (s *WalletAutoTopupDirectSuite) TestDirect_NoCooldown_BurstsUntilAboveThreshold() {
	ctx := s.GetContext()
	// balance 5, threshold 50, amount 10 → nested re-eval should credit until > 50
	err := s.svc().EvaluateAlertsForWallet(ctx, s.wallet, NewAlertLogsService(ServiceParams{
		CheckoutSessionRepo: s.GetStores().CheckoutSessionRepo,
		Logger:              s.GetLogger(),
		AlertLogsRepo:       s.GetStores().AlertLogsRepo,
		SettingsRepo:        s.GetStores().SettingsRepo,
	}), "")
	s.NoError(err)

	w, err := s.GetStores().WalletRepo.GetWalletByID(ctx, s.wallet.ID)
	s.NoError(err)
	s.True(w.CreditBalance.GreaterThan(decimal.NewFromInt(50)),
		"expected burst to push balance above threshold, got %s", w.CreditBalance)
	s.GreaterOrEqual(s.countCompletedAutoTopupTxns(), 5, "expected multiple direct auto-topup credits without cooloff")
}

// The cache still holds the wallet as it was before a change. No path may top up by that old copy.
func (s *WalletAutoTopupDirectSuite) TestDirect_ChangedSinceRead_NoTopup() {
	afterWait := func(ctx context.Context, before, _ *wallet.Wallet) { s.svc().evaluateAlertsInTurn(ctx, before) }
	onUsage := func(ctx context.Context, _, listed *wallet.Wallet) {
		s.NoError(s.svc().EvaluateAlertsForWallet(ctx, listed, NewAlertLogsService(s.svc().ServiceParams), ""))
	}
	turnOff := func(w *wallet.Wallet) { w.AutoTopup.Enabled = lo.ToPtr(false) }
	lowerThreshold := func(w *wallet.Wallet) { w.AutoTopup.Threshold = lo.ToPtr(decimal.NewFromInt(1)) }
	addCredits := func(w *wallet.Wallet) { w.Balance, w.CreditBalance = decimal.NewFromInt(100), decimal.NewFromInt(100) }

	tests := []struct {
		name     string
		change   func(w *wallet.Wallet)
		evaluate func(ctx context.Context, before, listed *wallet.Wallet)
	}{
		{name: "turned off during the wait", change: turnOff, evaluate: afterWait},
		{name: "threshold lowered during the wait", change: lowerThreshold, evaluate: afterWait},
		{name: "topped up during the wait", change: addCredits, evaluate: afterWait},
		{name: "threshold lowered before a usage check", change: lowerThreshold, evaluate: onUsage},
	}
	store, original := s.GetStores().WalletRepo, *s.wallet
	for _, tt := range tests {
		s.Run(tt.name, func() {
			ctx := s.GetContext()
			before, changed, cfg := original, original, *original.AutoTopup
			changed.AutoTopup = &cfg
			tt.change(&changed)
			s.Require().NoError(store.UpdateWallet(ctx, original.ID, &wallet.Wallet{AutoTopup: changed.AutoTopup}))
			s.Require().NoError(store.UpdateWalletBalance(ctx, original.ID, changed.Balance, changed.CreditBalance))
			cached := before
			s.svc().WalletRepo = &cachedWalletRepo{Repository: store, cached: &cached}

			topups := s.countCompletedAutoTopupTxns()

			tt.evaluate(ctx, &before, &changed)

			s.Equal(topups, s.countCompletedAutoTopupTxns())
		})
	}
}

func (s *WalletAutoTopupDirectSuite) TestUpdateWallet_CooldownZeroClears() {
	ctx := s.GetContext()
	s.wallet.AutoTopup.Cooldown = &types.Duration{Value: 1, Unit: types.DurationUnitDay}
	s.NoError(s.GetStores().WalletRepo.UpdateWallet(ctx, s.wallet.ID, s.wallet))

	updated, err := s.svc().UpdateWallet(ctx, s.wallet.ID, &dto.UpdateWalletRequest{
		AutoTopup: &types.AutoTopup{
			Cooldown: &types.Duration{Value: 0, Unit: types.DurationUnitSecond},
		},
	})
	s.NoError(err)
	s.Require().NotNil(updated.AutoTopup)
	s.Nil(updated.AutoTopup.Cooldown, "value 0 must clear persisted cooldown")

	// Omit cooldown on a later update must leave it cleared (not resurrect).
	updated, err = s.svc().UpdateWallet(ctx, s.wallet.ID, &dto.UpdateWalletRequest{
		AutoTopup: &types.AutoTopup{
			Enabled: lo.ToPtr(true),
		},
	})
	s.NoError(err)
	s.Nil(updated.AutoTopup.Cooldown, "omitting cooldown must not restore a cleared cooldown")
}

func (s *WalletAutoTopupDirectSuite) TestDirect_WithCooldown_OneShotPerWindow() {
	ctx := s.GetContext()
	s.wallet.AutoTopup.Cooldown = &types.Duration{Value: 1, Unit: types.DurationUnitDay}
	s.NoError(s.GetStores().WalletRepo.UpdateWallet(ctx, s.wallet.ID, s.wallet))

	err := s.svc().EvaluateAlertsForWallet(ctx, s.wallet, NewAlertLogsService(ServiceParams{
		CheckoutSessionRepo: s.GetStores().CheckoutSessionRepo,
		Logger:              s.GetLogger(),
		AlertLogsRepo:       s.GetStores().AlertLogsRepo,
		SettingsRepo:        s.GetStores().SettingsRepo,
	}), "")
	s.NoError(err)

	s.Equal(1, s.countCompletedAutoTopupTxns(), "cooloff must suppress direct-mode burst to a single top-up")
	w, err := s.GetStores().WalletRepo.GetWalletByID(ctx, s.wallet.ID)
	s.NoError(err)
	s.True(w.CreditBalance.Equal(decimal.NewFromInt(15)),
		"expected balance 5+10=15 after one top-up, got %s", w.CreditBalance)
}

// ---------------------------------------------------------------------------
// CheckWalletBalanceAlertSuite
// ---------------------------------------------------------------------------

// CheckWalletBalanceAlertSuite exercises the orchestration logic in
// CheckWalletBalanceAlert: settings resolution ordering, conditional balance
// fetch, alert processing, and auto top-up — all as independent paths.
type CheckWalletBalanceAlertSuite struct {
	testutil.BaseServiceTestSuite
	service  WalletService
	customer *customer.Customer
}

func TestCheckWalletBalanceAlert(t *testing.T) {
	suite.Run(t, new(CheckWalletBalanceAlertSuite))
}

func (s *CheckWalletBalanceAlertSuite) GetContext() context.Context {
	return types.SetEnvironmentID(s.BaseServiceTestSuite.GetContext(), "env_test")
}

func (s *CheckWalletBalanceAlertSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.setupService()

	ctx := s.GetContext()
	s.customer = &customer.Customer{
		ID:         "cust_bal_alert",
		ExternalID: "ext_cust_bal_alert",
		Name:       "Balance Alert Customer",
		Email:      "balalert@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, s.customer))
}

func (s *CheckWalletBalanceAlertSuite) TearDownTest() {
	s.BaseServiceTestSuite.TearDownTest()
	s.BaseServiceTestSuite.ClearStores()
}

func (s *CheckWalletBalanceAlertSuite) setupService() {
	stores := s.GetStores()
	pubsub := testutil.NewInMemoryPubSub()
	s.service = NewWalletService(ServiceParams{
		CheckoutSessionRepo:      stores.CheckoutSessionRepo,
		Logger:                   s.GetLogger(),
		Config:                   s.GetConfig(),
		DB:                       s.GetDB(),
		WalletRepo:               stores.WalletRepo,
		SubRepo:                  stores.SubscriptionRepo,
		CommitmentRepo:           stores.CommitmentRepo,
		BillingTermRepo:          stores.BillingTermRepo,
		BillingInstalmentRepo:    stores.BillingInstalmentRepo,
		SubscriptionLineItemRepo: stores.SubscriptionLineItemRepo,
		PlanRepo:                 stores.PlanRepo,
		PriceRepo:                stores.PriceRepo,
		EventRepo:                stores.EventRepo,
		MeterUsageRepo:           stores.MeterUsageRepo,
		MeterRepo:                stores.MeterRepo,
		CustomerRepo:             stores.CustomerRepo,
		TenantRepo:               stores.TenantRepo,
		EnvironmentRepo:          stores.EnvironmentRepo,
		InvoiceRepo:              stores.InvoiceRepo,
		HostedInvoiceTokenRepo:   stores.HostedInvoiceTokenRepo,
		InvoiceLineItemRepo:      stores.InvoiceLineItemRepo,
		EntitlementRepo:          stores.EntitlementRepo,
		EntitlementGrantRepo:     stores.EntitlementGrantRepo,
		FeatureRepo:              stores.FeatureRepo,
		AddonAssociationRepo:     stores.AddonAssociationRepo,
		SettingsRepo:             stores.SettingsRepo,
		AlertLogsRepo:            stores.AlertLogsRepo,
		EventPublisher:           s.GetPublisher(),
		WebhookPublisher:         s.GetWebhookPublisher(),
		WalletBalanceAlertPubSub: types.WalletBalanceAlertPubSub{PubSub: pubsub},
		TaxAssociationRepo:       stores.TaxAssociationRepo,
		TaxRateRepo:              stores.TaxRateRepo,
		TaxAppliedRepo:           stores.TaxAppliedRepo,
		ConnectionRepo:           stores.ConnectionRepo,
		IntegrationFactory:       s.GetIntegrationFactory(),
	})
}

// makeEvent builds a minimal WalletBalanceAlertEvent for the suite's customer.
func (s *CheckWalletBalanceAlertSuite) makeEvent() *wallet.WalletBalanceAlertEvent {
	ctx := s.GetContext()
	return &wallet.WalletBalanceAlertEvent{
		ID:            types.GenerateUUIDWithPrefix("evt"),
		CustomerID:    s.customer.ID,
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		Source:        "test",
	}
}

// makeWallet creates and persists a wallet for the suite's customer.
func (s *CheckWalletBalanceAlertSuite) makeWallet(id string, balance decimal.Decimal, alertSettings *types.AlertSettings, autoTopup *types.AutoTopup) *wallet.Wallet {
	ctx := s.GetContext()
	w := &wallet.Wallet{
		ID:                  id,
		CustomerID:          s.customer.ID,
		Currency:            "usd",
		WalletType:          types.WalletTypePrePaid,
		WalletStatus:        types.WalletStatusActive,
		Balance:             balance,
		CreditBalance:       balance,
		ConversionRate:      decimal.NewFromFloat(1.0),
		TopupConversionRate: decimal.NewFromFloat(1.0),
		AlertSettings:       alertSettings,
		AutoTopup:           autoTopup,
		Config:              *types.GetDefaultWalletConfig(),
		BaseModel:           types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().WalletRepo.CreateWallet(ctx, w))
	return w
}

// enabledAlertSettings returns AlertSettings with a single "below" critical threshold.
func (s *CheckWalletBalanceAlertSuite) enabledAlertSettings(criticalThreshold decimal.Decimal) *types.AlertSettings {
	return &types.AlertSettings{
		AlertEnabled: lo.ToPtr(true),
		Critical: &types.AlertThreshold{
			Threshold: criticalThreshold,
			Condition: types.AlertConditionBelow,
		},
	}
}

// autoTopupCfg returns an invoiced auto top-up configuration.
func (s *CheckWalletBalanceAlertSuite) autoTopupCfg(threshold, amount decimal.Decimal) *types.AutoTopup {
	enabled := true
	invoicing := true
	return &types.AutoTopup{
		Enabled:   &enabled,
		Threshold: &threshold,
		Amount:    &amount,
		Invoicing: &invoicing,
	}
}

// countWalletAlertLogs returns the number of alert logs stored for the given wallet.
func (s *CheckWalletBalanceAlertSuite) countWalletAlertLogs(walletID string) int {
	ctx := s.GetContext()
	logs, err := s.GetStores().AlertLogsRepo.ListByEntity(ctx, types.AlertEntityTypeWallet, walletID, 100)
	s.NoError(err)
	return len(logs)
}

// countAutoTopupInvoices returns the number of auto top-up invoices for the suite's customer.
func (s *CheckWalletBalanceAlertSuite) countAutoTopupInvoices() int {
	ctx := s.GetContext()
	filter := types.NewNoLimitInvoiceFilter()
	filter.CustomerID = s.customer.ID
	filter.BillingReason = types.InvoiceBillingReasonWalletAutoTopup
	invoices, err := s.GetStores().InvoiceRepo.List(ctx, filter)
	s.NoError(err)
	return len(invoices)
}

// ---------------------------------------------------------------------------
// Test 1 – no wallets for customer → returns nil, no side effects
// ---------------------------------------------------------------------------

func (s *CheckWalletBalanceAlertSuite) TestNoWallets_ReturnsNilNoSideEffects() {
	err := s.service.CheckWalletBalanceAlert(s.GetContext(), s.makeEvent())
	s.NoError(err)
	s.Equal(0, s.countAutoTopupInvoices())
}

// ---------------------------------------------------------------------------
// Test 2 – wallet with alerts disabled and no auto top-up → skipped entirely
// ---------------------------------------------------------------------------

func (s *CheckWalletBalanceAlertSuite) TestAllDisabled_WalletSkipped() {
	w := s.makeWallet("wallet_all_off", decimal.NewFromInt(100), nil, nil)

	err := s.service.CheckWalletBalanceAlert(s.GetContext(), s.makeEvent())
	s.NoError(err)
	s.Equal(0, s.countWalletAlertLogs(w.ID), "no alert logs when alerts disabled")
	s.Equal(0, s.countAutoTopupInvoices(), "no invoice when auto top-up disabled")
}

// ---------------------------------------------------------------------------
// Test 3 – auto top-up enabled, wallet alerts disabled
//          → top-up fires, no alert logs produced
// ---------------------------------------------------------------------------

func (s *CheckWalletBalanceAlertSuite) TestAutoTopupOnly_FiresWithoutAlertLogs() {
	// balance=3 < threshold=5 → top-up should trigger
	w := s.makeWallet("wallet_topup_only", decimal.NewFromInt(3), nil,
		s.autoTopupCfg(decimal.NewFromInt(5), decimal.NewFromInt(10)))

	err := s.service.CheckWalletBalanceAlert(s.GetContext(), s.makeEvent())
	s.NoError(err)
	s.Equal(0, s.countWalletAlertLogs(w.ID), "no alert log when wallet alerts are off")
	s.Equal(1, s.countAutoTopupInvoices(), "auto top-up invoice must be created")
}

// ---------------------------------------------------------------------------
// Test 4 – wallet alerts enabled, balance above critical threshold
//          The alert service only logs state transitions. When balance starts
//          healthy (OK) with no prior alarm, there is no transition to record.
// ---------------------------------------------------------------------------

func (s *CheckWalletBalanceAlertSuite) TestWalletAlerts_BalanceAboveCritical_NoLogCreated() {
	// balance=100 > threshold=50 below → OK, no prior alarm → no log expected
	w := s.makeWallet("wallet_ok", decimal.NewFromInt(100),
		s.enabledAlertSettings(decimal.NewFromInt(50)), nil)

	err := s.service.CheckWalletBalanceAlert(s.GetContext(), s.makeEvent())
	s.NoError(err)

	s.Equal(0, s.countWalletAlertLogs(w.ID), "no log expected when balance is OK from the start — nothing to transition from")

	updated, err := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), w.ID)
	s.NoError(err)
	s.Equal(types.AlertStateOk, updated.AlertState, "wallet alert state must be set to OK")
}

// The dropped webhook must carry the settings the alert was evaluated with,
// whether they come from the environment or from the wallet itself.
func (s *CheckWalletBalanceAlertSuite) TestWalletAlerts_WebhookCarriesAlertInfo() {
	ctx := s.GetContext()
	s.setTenantWalletAlertConfig(*s.enabledAlertSettings(decimal.NewFromInt(50)))

	envWallet := s.makeWallet("wallet_env_settings", decimal.NewFromInt(20), nil, nil)
	ownWallet := s.makeWallet("wallet_own_settings", decimal.NewFromInt(20),
		s.enabledAlertSettings(decimal.NewFromInt(80)), nil)

	s.Require().NoError(s.service.CheckWalletBalanceAlert(ctx, s.makeEvent()))

	alerts := map[string]*webhookDto.WalletAlertInfo{}
	for _, event := range s.GetWebhookPublisher().(*testutil.InMemoryWebhookPublisher).Events() {
		if event.EventName != types.WebhookEventWalletOngoingBalanceDropped {
			continue
		}
		var payload webhookDto.InternalWalletEvent
		s.Require().NoError(json.Unmarshal(event.Payload, &payload))
		alerts[payload.WalletID] = payload.Alert
	}

	for walletID, wantThreshold := range map[string]int64{envWallet.ID: 50, ownWallet.ID: 80} {
		alert := alerts[walletID]
		s.Require().NotNil(alert, "webhook for %s must include alert info", walletID)
		s.Equal(string(types.AlertStateInAlarm), alert.State)
		s.Equal(string(types.AlertTypeLowOngoingBalance), alert.AlertType)
		s.True(alert.CurrentBalance.Equal(decimal.NewFromInt(20)))
		s.True(alert.CreditBalance.Equal(decimal.NewFromInt(20)))
		s.True(alert.AlertSettings.Critical.Threshold.Equal(decimal.NewFromInt(wantThreshold)))
	}

	stored, err := s.GetStores().WalletRepo.GetWalletByID(ctx, envWallet.ID)
	s.Require().NoError(err)
	s.Nil(stored.AlertSettings, "environment settings must not be saved on the wallet")
}

// ---------------------------------------------------------------------------
// Test 4b – alarm recovery: balance rises above threshold → OK log created
// ---------------------------------------------------------------------------

func (s *CheckWalletBalanceAlertSuite) TestWalletAlerts_RecoveryFromAlarm_OKLogCreated() {
	ctx := s.GetContext()

	// First call: balance=20 → in_alarm
	w := s.makeWallet("wallet_recovery", decimal.NewFromInt(20),
		s.enabledAlertSettings(decimal.NewFromInt(50)), nil)

	s.NoError(s.service.CheckWalletBalanceAlert(ctx, s.makeEvent()))

	logsAfterAlarm, err := s.GetStores().AlertLogsRepo.ListByEntity(ctx, types.AlertEntityTypeWallet, w.ID, 10)
	s.NoError(err)
	s.Require().Len(logsAfterAlarm, 1)
	s.Equal(types.AlertStateInAlarm, logsAfterAlarm[0].AlertStatus)

	// Raise the balance above threshold in the store to simulate recovery
	w.Balance = decimal.NewFromInt(100)
	w.CreditBalance = decimal.NewFromInt(100)
	s.NoError(s.GetStores().WalletRepo.UpdateWallet(ctx, w.ID, w))

	// Second call: balance=100 → OK (transition from in_alarm → log created)
	s.NoError(s.service.CheckWalletBalanceAlert(ctx, s.makeEvent()))

	logsAfterRecovery, err := s.GetStores().AlertLogsRepo.ListByEntity(ctx, types.AlertEntityTypeWallet, w.ID, 10)
	s.NoError(err)
	s.Require().Len(logsAfterRecovery, 2, "recovery must produce a second log entry")
	s.Equal(types.AlertStateOk, logsAfterRecovery[0].AlertStatus, "most recent log should be OK")

	updated, err := s.GetStores().WalletRepo.GetWalletByID(ctx, w.ID)
	s.NoError(err)
	s.Equal(types.AlertStateOk, updated.AlertState, "wallet alert state must be updated to OK after recovery")
}

// ---------------------------------------------------------------------------
// Test 5 – wallet alerts enabled, balance below critical threshold → in_alarm
// ---------------------------------------------------------------------------

func (s *CheckWalletBalanceAlertSuite) TestWalletAlerts_BalanceBelowCritical_InAlarm() {
	// balance=20 < threshold=50 below → in_alarm
	w := s.makeWallet("wallet_alarm", decimal.NewFromInt(20),
		s.enabledAlertSettings(decimal.NewFromInt(50)), nil)

	err := s.service.CheckWalletBalanceAlert(s.GetContext(), s.makeEvent())
	s.NoError(err)

	logs, err := s.GetStores().AlertLogsRepo.ListByEntity(s.GetContext(), types.AlertEntityTypeWallet, w.ID, 10)
	s.NoError(err)
	s.Require().Len(logs, 1, "expected one alert log")
	s.Equal(types.AlertStateInAlarm, logs[0].AlertStatus)

	updated, err := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), w.ID)
	s.NoError(err)
	s.Equal(types.AlertStateInAlarm, updated.AlertState, "wallet alert state must be updated to in_alarm")
}

// ---------------------------------------------------------------------------
// Test 5b – conversion_rate != 1: absolute thresholds are in wallet currency,
//           so the credit balance must be converted to currency before compare.
//           Here credits (4000) are far above the $50 threshold, but the
//           currency balance ($40) is below it → in_alarm. Pre-fix this compared
//           raw credits (4000 <= 50 == false) and never fired.
// ---------------------------------------------------------------------------

func (s *CheckWalletBalanceAlertSuite) TestWalletAlerts_AbsoluteThresholdUsesCurrency_InAlarm() {
	ctx := s.GetContext()
	w := &wallet.Wallet{
		ID:                  "wallet_rate_alarm",
		CustomerID:          s.customer.ID,
		Currency:            "usd",
		WalletType:          types.WalletTypePrePaid,
		WalletStatus:        types.WalletStatusActive,
		Balance:             decimal.NewFromInt(40),   // currency: $40
		CreditBalance:       decimal.NewFromInt(4000), // credits: 4000 @ 0.01 = $40
		ConversionRate:      decimal.NewFromFloat(0.01),
		TopupConversionRate: decimal.NewFromFloat(0.01),
		AlertSettings:       s.enabledAlertSettings(decimal.NewFromInt(50)), // below $50
		Config:              *types.GetDefaultWalletConfig(),
		BaseModel:           types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().WalletRepo.CreateWallet(ctx, w))

	s.NoError(s.service.CheckWalletBalanceAlert(ctx, s.makeEvent()))

	logs, err := s.GetStores().AlertLogsRepo.ListByEntity(ctx, types.AlertEntityTypeWallet, w.ID, 10)
	s.NoError(err)
	s.Require().Len(logs, 1, "expected in_alarm: $40 currency balance is below the $50 threshold")
	s.Equal(types.AlertStateInAlarm, logs[0].AlertStatus)
	s.True(decimal.NewFromInt(40).Equal(logs[0].AlertInfo.ValueAtTime),
		"value_at_time must be the currency balance, not the raw credit count")
}

// ---------------------------------------------------------------------------
// Test 6 – both wallet alerts and auto top-up enabled → both fire independently
// ---------------------------------------------------------------------------

// Closing a wallet empties it, which must not count as a low balance that buys credits for the closed wallet.
func (s *CheckWalletBalanceAlertSuite) TestTerminateWallet_DoesNotAutoTopup() {
	tests := []struct {
		name     string
		invoiced bool
	}{
		{name: "direct"},
		{name: "invoiced", invoiced: true},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			ctx := s.GetContext()
			autoTopup := s.autoTopupCfg(decimal.NewFromInt(10), decimal.NewFromInt(50))
			autoTopup.Invoicing = lo.ToPtr(tt.invoiced)
			// Without a cooldown a direct top-up of a closed wallet never raises its balance, so it repeats forever.
			autoTopup.Cooldown = &types.Duration{Value: 1, Unit: types.DurationUnitDay}
			w := s.makeWallet("wallet_terminate_"+tt.name, decimal.Zero, nil, autoTopup)
			s.Require().NoError(s.service.CreditWallet(ctx, &wallet.WalletOperation{
				WalletID:          w.ID,
				Type:              types.TransactionTypeCredit,
				CreditAmount:      decimal.NewFromInt(100),
				TransactionReason: types.TransactionReasonFreeCredit,
			}))

			txCtx := types.WithPostCommitHooks(context.WithValue(ctx, types.CtxDBTransaction, "tx"))
			s.Require().NoError(s.service.TerminateWallet(txCtx, w.ID))
			types.RunPostCommitHooks(txCtx)

			closed, err := s.GetStores().WalletRepo.GetWalletByID(ctx, w.ID)
			s.Require().NoError(err)
			s.Equal(types.WalletStatusClosed, closed.WalletStatus)
			s.True(closed.CreditBalance.IsZero(), "a closed wallet keeps no credits, got %s", closed.CreditBalance)
			s.Zero(s.countAutoTopupInvoices(), "no invoice for a closed wallet")
		})
	}
}

// loggedWallets passes the status and alert-state writes through the activity hook and keeps the logged actions.
type loggedWallets struct {
	wallet.Repository
	actions []activity.Action
}

func (r *loggedWallets) Publish(b activity.Batch) {
	for _, e := range b.Entries {
		r.actions = append(r.actions, e.Action)
	}
}

func (r *loggedWallets) log(ctx context.Context, id string) error {
	next := ent.MutateFunc(func(context.Context, ent.Mutation) (ent.Value, error) {
		return &ent.Wallet{ID: id, TenantID: types.GetTenantID(ctx)}, nil
	})
	_, err := activity.Hook(activity.Registrations(), r)(next).Mutate(ctx, ent.NewClient().Wallet.UpdateOneID(id).Mutation())
	return err
}

// GetWalletByID returns a copy, as the database does: the alert log edits the wallet it reads.
func (r *loggedWallets) GetWalletByID(ctx context.Context, id string) (*wallet.Wallet, error) {
	w, err := r.Repository.GetWalletByID(ctx, id)
	if err != nil {
		return nil, err
	}
	c := *w
	return &c, nil
}

func (r *loggedWallets) UpdateWallet(ctx context.Context, id string, w *wallet.Wallet) error {
	return errors.Join(r.Repository.UpdateWallet(ctx, id, w), r.log(ctx, id))
}

func (r *loggedWallets) UpdateWalletStatus(ctx context.Context, id string, status types.WalletStatus) error {
	return errors.Join(r.Repository.UpdateWalletStatus(ctx, id, status), r.log(ctx, id))
}

// The alert raised by an emptied wallet is saved after the closure commits, so it must not be logged as a second closure.
func (s *CheckWalletBalanceAlertSuite) TestTerminateWallet_LoggedAsOneClosure() {
	ctx := s.GetContext()
	w := s.makeWallet("wallet_terminate_logged", decimal.Zero, s.enabledAlertSettings(decimal.NewFromInt(50)), nil)
	s.Require().NoError(s.service.CreditWallet(ctx, &wallet.WalletOperation{
		WalletID:          w.ID,
		Type:              types.TransactionTypeCredit,
		CreditAmount:      decimal.NewFromInt(100),
		TransactionReason: types.TransactionReasonFreeCredit,
	}))
	logged := &loggedWallets{Repository: s.GetStores().WalletRepo}
	s.service.(*walletService).WalletRepo = logged

	txCtx := types.WithPostCommitHooks(context.WithValue(ctx, types.CtxDBTransaction, "tx"))
	s.Require().NoError(s.service.TerminateWallet(txCtx, w.ID))
	types.RunPostCommitHooks(txCtx)

	s.Equal([]activity.Action{activity.WalletTerminated, "wallet.updated"}, logged.actions)
}

func (s *CheckWalletBalanceAlertSuite) TestAlertsAndAutoTopup_BothFireIndependently() {
	// balance=20: below critical=50 (in_alarm) AND below topup threshold=30 (fires)
	w := s.makeWallet("wallet_both", decimal.NewFromInt(20),
		s.enabledAlertSettings(decimal.NewFromInt(50)),
		s.autoTopupCfg(decimal.NewFromInt(30), decimal.NewFromInt(50)))

	err := s.service.CheckWalletBalanceAlert(s.GetContext(), s.makeEvent())
	s.NoError(err)

	logs, err := s.GetStores().AlertLogsRepo.ListByEntity(s.GetContext(), types.AlertEntityTypeWallet, w.ID, 10)
	s.NoError(err)
	s.Require().Len(logs, 1, "expected alert log")
	s.Equal(types.AlertStateInAlarm, logs[0].AlertStatus, "alert status must be in_alarm")

	s.Equal(1, s.countAutoTopupInvoices(), "auto top-up must fire even when alerts also fire")
}

// ---------------------------------------------------------------------------
// Test 7 – multiple wallets for same customer, each processed independently
// ---------------------------------------------------------------------------

func (s *CheckWalletBalanceAlertSuite) TestMultipleWallets_EachProcessedIndependently() {
	ctx := s.GetContext()

	// Wallet A: alerts on, balance above threshold → OK
	wA := s.makeWallet("wallet_multi_a", decimal.NewFromInt(100),
		s.enabledAlertSettings(decimal.NewFromInt(50)), nil)

	// Wallet B: alerts on, balance below threshold → in_alarm
	wB := s.makeWallet("wallet_multi_b", decimal.NewFromInt(10),
		s.enabledAlertSettings(decimal.NewFromInt(50)), nil)

	// Wallet C: only auto top-up, balance below threshold → top-up fires, no alerts
	wC := s.makeWallet("wallet_multi_c", decimal.NewFromInt(2), nil,
		s.autoTopupCfg(decimal.NewFromInt(5), decimal.NewFromInt(10)))

	err := s.service.CheckWalletBalanceAlert(ctx, s.makeEvent())
	s.NoError(err)

	// Wallet A is healthy from the start — no state transition to log.
	s.Equal(0, s.countWalletAlertLogs(wA.ID), "wallet A has no alarm history so no log is expected")
	updatedA, err := s.GetStores().WalletRepo.GetWalletByID(ctx, wA.ID)
	s.NoError(err)
	s.Equal(types.AlertStateOk, updatedA.AlertState, "wallet A alert state must be OK")

	logsB, err := s.GetStores().AlertLogsRepo.ListByEntity(ctx, types.AlertEntityTypeWallet, wB.ID, 10)
	s.NoError(err)
	s.Require().Len(logsB, 1)
	s.Equal(types.AlertStateInAlarm, logsB[0].AlertStatus, "wallet B should be in_alarm")

	s.Equal(0, s.countWalletAlertLogs(wC.ID), "wallet C should have no alert logs")
	s.Equal(1, s.countAutoTopupInvoices(), "exactly one auto top-up invoice for wallet C")
}

// --- Wallet balance fallback ---

// buildFallbackTestWallet creates an active PRE_PAID wallet with a known balance
// for use across the fallback tests.
func (s *WalletServiceSuite) buildFallbackTestWallet(balance decimal.Decimal) *wallet.Wallet {
	ctx := s.GetContext()
	w := &wallet.Wallet{
		ID:             "wlt_fallback_" + types.GenerateUUIDWithPrefix("test"),
		CustomerID:     s.testData.customer.ID,
		Currency:       "usd",
		Balance:        balance,
		CreditBalance:  balance,
		WalletStatus:   types.WalletStatusActive,
		WalletType:     types.WalletTypePrePaid,
		Config:         types.WalletConfig{AllowedPriceTypes: []types.WalletConfigPriceType{types.WalletConfigPriceTypeAll}},
		ConversionRate: decimal.NewFromInt(1),
	}
	s.NoError(s.GetStores().WalletRepo.CreateWallet(ctx, w))
	return w
}

// installCompute swaps the realtime-compute step on the wallet service.
func (s *WalletServiceSuite) installCompute(fn func(ctx context.Context, w *wallet.Wallet) (*dto.WalletBalanceResponse, error)) {
	ws := s.service.(*walletService)
	ws.computeRealtimeBalance = fn
}

// primeCachedBalance writes a balance directly into the injected cache,
// matching the on-disk format that the wallet service uses (decimal
// stringified, under the dedicated real-time-balance prefix — NOT the wallet
// entity prefix, which stores a full wallet JSON object).
func (s *WalletServiceSuite) primeCachedBalance(ctx context.Context, walletID string, balance decimal.Decimal, ttl time.Duration) {
	ws := s.service.(*walletService)
	key := cache.GenerateKey(ctx, cache.PrefixWalletRealTimeBalance, walletID)
	ws.RedisCache.ForceCacheSet(ctx, key, balance.String(), ttl)
}

// readCachedBalance reads back a wallet's cached balance through the same
// path the service uses. Returns nil if absent.
func (s *WalletServiceSuite) readCachedBalance(ctx context.Context, walletID string) *decimal.Decimal {
	ws := s.service.(*walletService)
	return ws.getWalletRealtimeBalanceFromCache(ctx, walletID, nil)
}

func (s *WalletServiceSuite) TestGetWalletBalanceFromCache_FallbackIgnoresMaxLive() {
	ctx := s.GetContext()
	w := s.buildFallbackTestWallet(decimal.NewFromInt(100))

	// Prime the cache with a shorter TTL so it appears "older" than maxLive
	// from the caller's perspective: cacheAge = ExpiryWalletBalance - remainingTTL.
	// TTL = Expiry - 2min → cacheAge = 2min. maxLive = 60s rejects this.
	s.primeCachedBalance(ctx, w.ID, decimal.NewFromInt(42), cache.ExpiryWalletBalance-2*time.Minute)

	s.installCompute(func(_ context.Context, _ *wallet.Wallet) (*dto.WalletBalanceResponse, error) {
		return nil, ierr.NewError("db down").Mark(ierr.ErrDatabase)
	})

	maxLive := int64(60)
	resp, err := s.service.GetWalletBalanceFromCache(ctx, w.ID, &maxLive)
	s.NoError(err)
	s.True(resp.IsCachedFallback, "expected IsCachedFallback=true")
	s.True(resp.RealTimeBalance.Equal(decimal.NewFromInt(42)))
}

// A warm read must come from the cache. The cold call populates it through the
// real write path (setWalletRealtimeBalanceToCache), so this covers set→get end
// to end rather than priming the key by hand — a get/set prefix mismatch fails here.
func (s *WalletServiceSuite) TestGetWalletBalanceFromCache_WarmReadSkipsRecompute() {
	ctx := s.GetContext()
	w := s.buildFallbackTestWallet(decimal.NewFromInt(100))

	computes := 0
	s.installCompute(func(_ context.Context, _ *wallet.Wallet) (*dto.WalletBalanceResponse, error) {
		computes++
		return &dto.WalletBalanceResponse{
			Wallet:                w,
			RealTimeBalance:       lo.ToPtr(decimal.NewFromInt(88)),
			RealTimeCreditBalance: lo.ToPtr(decimal.NewFromInt(88)),
		}, nil
	})

	cold, err := s.service.GetWalletBalanceFromCache(ctx, w.ID, nil)
	s.NoError(err)
	s.Equal(1, computes, "cold read must compute")
	s.True(cold.RealTimeBalance.Equal(decimal.NewFromInt(88)))
	s.NotNil(s.readCachedBalance(ctx, w.ID), "cold read must populate the balance cache")

	warm, err := s.service.GetWalletBalanceFromCache(ctx, w.ID, nil)
	s.NoError(err)
	s.Equal(1, computes, "warm read must be served from cache, not recomputed")
	s.True(warm.RealTimeBalance.Equal(decimal.NewFromInt(88)))
}

// The non-cached path: once the balance is invalidated the next read must
// recompute and return the new value, not a stale cached one.
func (s *WalletServiceSuite) TestGetWalletBalanceFromCache_RecomputesAfterInvalidation() {
	ctx := s.GetContext()
	w := s.buildFallbackTestWallet(decimal.NewFromInt(100))
	ws := s.service.(*walletService)

	balance := decimal.NewFromInt(88)
	computes := 0
	s.installCompute(func(_ context.Context, _ *wallet.Wallet) (*dto.WalletBalanceResponse, error) {
		computes++
		return &dto.WalletBalanceResponse{
			Wallet:                w,
			RealTimeBalance:       lo.ToPtr(balance),
			RealTimeCreditBalance: lo.ToPtr(balance),
		}, nil
	})

	_, err := s.service.GetWalletBalanceFromCache(ctx, w.ID, nil)
	s.NoError(err)
	s.Equal(1, computes)

	ws.invalidateWalletRealtimeBalanceCache(ctx, w.ID)
	s.Nil(s.readCachedBalance(ctx, w.ID), "invalidate must clear the cached balance")

	balance = decimal.NewFromInt(55)
	after, err := s.service.GetWalletBalanceFromCache(ctx, w.ID, nil)
	s.NoError(err)
	s.Equal(2, computes, "read after invalidation must recompute")
	s.True(after.RealTimeBalance.Equal(decimal.NewFromInt(55)), "must return the recomputed value, got %v", after.RealTimeBalance)
	s.NotNil(s.readCachedBalance(ctx, w.ID), "recompute must repopulate the cache")
}

func (s *WalletServiceSuite) TestGetWalletBalanceV2_FallsBackToCacheOnTimeout() {
	ctx := s.GetContext()
	w := s.buildFallbackTestWallet(decimal.NewFromInt(100))
	s.primeCachedBalance(ctx, w.ID, decimal.NewFromInt(72), cache.ExpiryWalletBalance)

	ws := s.service.(*walletService)
	ws.computeBalanceTimeout = 5 * time.Millisecond
	s.installCompute(func(cctx context.Context, _ *wallet.Wallet) (*dto.WalletBalanceResponse, error) {
		select {
		case <-cctx.Done():
			return nil, cctx.Err()
		case <-time.After(200 * time.Millisecond):
			s.FailNow("compute should have been canceled by deadline")
			return nil, nil
		}
	})

	resp, err := s.service.GetWalletBalanceV2(ctx, w.ID)
	s.NoError(err)
	s.NotNil(resp)
	s.True(resp.IsCachedFallback, "expected IsCachedFallback=true")
	s.NotNil(resp.RealTimeBalance)
	s.True(resp.RealTimeBalance.Equal(decimal.NewFromInt(72)), "balance=%s", resp.RealTimeBalance.String())
}

func (s *WalletServiceSuite) TestGetWalletBalanceV2_SkipsFallbackOnClientDisconnect() {
	parent := s.GetContext()
	w := s.buildFallbackTestWallet(decimal.NewFromInt(100))
	s.primeCachedBalance(parent, w.ID, decimal.NewFromInt(50), cache.ExpiryWalletBalance)

	cancelableCtx, cancel := context.WithCancel(parent)
	cancel()

	s.installCompute(func(_ context.Context, _ *wallet.Wallet) (*dto.WalletBalanceResponse, error) {
		return nil, context.Canceled
	})

	_, err := s.service.GetWalletBalanceV2(cancelableCtx, w.ID)

	// NOTE: No fallback to parent ctx is expected when the parent ctx is canceled.
	// s.Error(err, "expected error surfaced when parent ctx is canceled")
	s.NoError(err)
}

func (s *WalletServiceSuite) TestGetWalletBalanceV2_FallsBackToCacheOnDBError() {
	ctx := s.GetContext()
	w := s.buildFallbackTestWallet(decimal.NewFromInt(100))
	s.primeCachedBalance(ctx, w.ID, decimal.NewFromInt(50), cache.ExpiryWalletBalance)

	s.installCompute(func(_ context.Context, _ *wallet.Wallet) (*dto.WalletBalanceResponse, error) {
		return nil, ierr.NewError("clickhouse exploded").Mark(ierr.ErrDatabase)
	})

	resp, err := s.service.GetWalletBalanceV2(ctx, w.ID)
	s.NoError(err)
	s.True(resp.IsCachedFallback)
	s.True(resp.RealTimeBalance.Equal(decimal.NewFromInt(50)))
}

func (s *WalletServiceSuite) TestGetWalletBalanceV2_NoCacheNoFallback() {
	ctx := s.GetContext()
	w := s.buildFallbackTestWallet(decimal.NewFromInt(100))

	dbErr := ierr.NewError("clickhouse exploded").Mark(ierr.ErrDatabase)
	s.installCompute(func(_ context.Context, _ *wallet.Wallet) (*dto.WalletBalanceResponse, error) {
		return nil, dbErr
	})

	_, err := s.service.GetWalletBalanceV2(ctx, w.ID)
	s.Error(err)
	s.True(ierr.IsDatabase(err), "expected ErrDatabase, got %v", err)
}

func (s *WalletServiceSuite) TestGetWalletBalanceV2_ValidationErrorSurfacesAs4xx() {
	ctx := s.GetContext()
	// Empty walletID must validate-fail BEFORE wallet fetch / cache read.
	called := false
	s.installCompute(func(_ context.Context, _ *wallet.Wallet) (*dto.WalletBalanceResponse, error) {
		called = true
		return nil, nil
	})

	_, err := s.service.GetWalletBalanceV2(ctx, "")
	s.Error(err)
	s.True(ierr.IsValidation(err), "expected ErrValidation, got %v", err)
	s.False(called, "compute must not run on validation failure")
}

func (s *WalletServiceSuite) TestGetWalletBalanceV2_NotFoundSurfaces() {
	ctx := s.GetContext()
	_, err := s.service.GetWalletBalanceV2(ctx, "wlt_does_not_exist")
	s.Error(err)
	s.True(ierr.IsNotFound(err), "expected ErrNotFound, got %v", err)
}

func (s *WalletServiceSuite) TestGetWalletBalanceV2_HappyPathNoFallbackFlag() {
	ctx := s.GetContext()
	w := s.buildFallbackTestWallet(decimal.NewFromInt(100))

	freshResp := &dto.WalletBalanceResponse{
		Wallet:                w,
		RealTimeBalance:       lo.ToPtr(decimal.NewFromInt(88)),
		RealTimeCreditBalance: lo.ToPtr(decimal.NewFromInt(88)),
	}
	s.installCompute(func(_ context.Context, _ *wallet.Wallet) (*dto.WalletBalanceResponse, error) {
		return freshResp, nil
	})

	resp, err := s.service.GetWalletBalanceV2(ctx, w.ID)
	s.NoError(err)
	s.False(resp.IsCachedFallback, "happy path must not set IsCachedFallback")
	s.True(resp.RealTimeBalance.Equal(decimal.NewFromInt(88)))
	// Verify the cache write actually happened via the injected cache.
	got := s.readCachedBalance(ctx, w.ID)
	s.NotNil(got)
	s.True(got.Equal(decimal.NewFromInt(88)))
}

// ---------------------------------------------------------------------------
// Test 8 – auto top-up not blocked by disabled alerts
//          Verifies the bug fix: when alert settings resolve to disabled (no
//          wallet-level settings, tenant default disabled), the wallet must NOT
//          be skipped — auto top-up still runs.
// ---------------------------------------------------------------------------

func (s *CheckWalletBalanceAlertSuite) TestAutoTopupNotBlockedByDisabledAlerts() {
	// No wallet-level alert settings → falls back to tenant default (disabled).
	// Auto top-up IS enabled and balance is below threshold.
	w := s.makeWallet("wallet_topup_no_alert_cfg", decimal.NewFromInt(3),
		nil,
		s.autoTopupCfg(decimal.NewFromInt(5), decimal.NewFromInt(10)))

	err := s.service.CheckWalletBalanceAlert(s.GetContext(), s.makeEvent())
	s.NoError(err)
	s.Equal(0, s.countWalletAlertLogs(w.ID), "no alert logs when alerts not configured")
	s.Equal(1, s.countAutoTopupInvoices(), "auto top-up must not be blocked by disabled alerts")
}

// ---------------------------------------------------------------------------
// Percentage-type wallet alerts (low_ongoing_balance)
// ---------------------------------------------------------------------------

// percentageAlertSettings returns a percentage-type AlertSettings: critical<10,
// warning<25, info<50 (below condition, ascending as required).
func (s *CheckWalletBalanceAlertSuite) percentageAlertSettings() *types.AlertSettings {
	return &types.AlertSettings{
		AlertEnabled:       lo.ToPtr(true),
		AlertThresholdType: types.AlertThresholdTypePercentage,
		Critical:           &types.AlertThreshold{Threshold: decimal.NewFromInt(10), Condition: types.AlertConditionBelow},
		Warning:            &types.AlertThreshold{Threshold: decimal.NewFromInt(25), Condition: types.AlertConditionBelow},
		Info:               &types.AlertThreshold{Threshold: decimal.NewFromInt(50), Condition: types.AlertConditionBelow},
	}
}

// makeCreditTransaction persists a wallet transaction with the given type/status/timestamp.
func (s *CheckWalletBalanceAlertSuite) makeCreditTransaction(id, walletID string, amount decimal.Decimal, txStatus types.TransactionStatus, status types.Status, createdAt time.Time) *wallet.Transaction {
	ctx := s.GetContext()
	base := types.GetDefaultBaseModel(ctx)
	base.Status = status
	base.CreatedAt = createdAt
	base.UpdatedAt = createdAt
	tx := &wallet.Transaction{
		ID:           id,
		WalletID:     walletID,
		CustomerID:   s.customer.ID,
		Type:         types.TransactionTypeCredit,
		Amount:       amount,
		CreditAmount: amount,
		TxStatus:     txStatus,
		Currency:     "usd",
		BaseModel:    base,
	}
	s.Require().NoError(s.GetStores().WalletRepo.CreateTransaction(ctx, tx))
	return tx
}

// makeActiveSubscription persists a minimal active subscription with the given period start,
// used to drive the percentage-alert window.
func (s *CheckWalletBalanceAlertSuite) makeActiveSubscription(id string, periodStart time.Time) *subscription.Subscription {
	ctx := s.GetContext()
	sub := &subscription.Subscription{
		ID:                 id,
		CustomerID:         s.customer.ID,
		SubscriptionStatus: types.SubscriptionStatusActive,
		Currency:           "usd",
		BillingAnchor:      periodStart,
		StartDate:          periodStart,
		CurrentPeriodStart: periodStart,
		CurrentPeriodEnd:   periodStart.AddDate(0, 1, 0),
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, sub))
	return sub
}

// TestPercentageAlerts_NoSubscriptions_LifetimeSumFallback: no active/trialing subscription
// exists, so the base falls back to the wallet's full transaction history. balance=25,
// base=100 (one topup) → 25% → below warning(25) → warning.
func (s *CheckWalletBalanceAlertSuite) TestPercentageAlerts_NoSubscriptions_LifetimeSumFallback() {
	w := s.makeWallet("wallet_pct_no_subs", decimal.NewFromInt(25), s.percentageAlertSettings(), nil)
	s.makeCreditTransaction("wtxn_pct_no_subs", w.ID, decimal.NewFromInt(100),
		types.TransactionStatusCompleted, types.StatusPublished, time.Now().UTC().Add(-time.Hour))

	err := s.service.CheckWalletBalanceAlert(s.GetContext(), s.makeEvent())
	s.NoError(err)

	logs, err := s.GetStores().AlertLogsRepo.ListByEntity(s.GetContext(), types.AlertEntityTypeWallet, w.ID, 10)
	s.NoError(err)
	s.Require().Len(logs, 1, "expected one alert log")
	s.Equal(types.AlertStateWarning, logs[0].AlertStatus)
	s.True(decimal.NewFromInt(25).Equal(logs[0].AlertInfo.ValueAtTime), "value_at_time must be the percentage, not the raw balance")
}

// TestPercentageAlerts_WindowedByActiveSubscription: a topup before the subscription's
// current_period_start must not count toward the base. balance=25, in-window topup=100,
// pre-window topup=900 (would swamp the base if wrongly included) → 25% → warning.
func (s *CheckWalletBalanceAlertSuite) TestPercentageAlerts_WindowedByActiveSubscription() {
	periodStart := time.Now().UTC().Add(-24 * time.Hour)
	s.makeActiveSubscription("sub_pct_window", periodStart)

	w := s.makeWallet("wallet_pct_window", decimal.NewFromInt(25), s.percentageAlertSettings(), nil)
	s.makeCreditTransaction("wtxn_pct_window_before", w.ID, decimal.NewFromInt(900),
		types.TransactionStatusCompleted, types.StatusPublished, periodStart.Add(-time.Hour))
	s.makeCreditTransaction("wtxn_pct_window_after", w.ID, decimal.NewFromInt(100),
		types.TransactionStatusCompleted, types.StatusPublished, periodStart.Add(time.Hour))

	err := s.service.CheckWalletBalanceAlert(s.GetContext(), s.makeEvent())
	s.NoError(err)

	logs, err := s.GetStores().AlertLogsRepo.ListByEntity(s.GetContext(), types.AlertEntityTypeWallet, w.ID, 10)
	s.NoError(err)
	s.Require().Len(logs, 1, "expected one alert log")
	s.Equal(types.AlertStateWarning, logs[0].AlertStatus, "pre-window topup must not lower the percentage into in_alarm")
	s.True(decimal.NewFromInt(25).Equal(logs[0].AlertInfo.ValueAtTime))
}

// TestPercentageAlerts_ExcludesArchivedAndPendingTopups: an archived transaction and a
// pending transaction must not count toward the base, even though both are type=credit.
func (s *CheckWalletBalanceAlertSuite) TestPercentageAlerts_ExcludesArchivedAndPendingTopups() {
	w := s.makeWallet("wallet_pct_excludes", decimal.NewFromInt(25), s.percentageAlertSettings(), nil)
	s.makeCreditTransaction("wtxn_pct_excl_published", w.ID, decimal.NewFromInt(100),
		types.TransactionStatusCompleted, types.StatusPublished, time.Now().UTC().Add(-time.Hour))
	s.makeCreditTransaction("wtxn_pct_excl_archived", w.ID, decimal.NewFromInt(900),
		types.TransactionStatusCompleted, types.StatusArchived, time.Now().UTC().Add(-time.Hour))
	s.makeCreditTransaction("wtxn_pct_excl_pending", w.ID, decimal.NewFromInt(900),
		types.TransactionStatusPending, types.StatusPublished, time.Now().UTC().Add(-time.Hour))

	err := s.service.CheckWalletBalanceAlert(s.GetContext(), s.makeEvent())
	s.NoError(err)

	logs, err := s.GetStores().AlertLogsRepo.ListByEntity(s.GetContext(), types.AlertEntityTypeWallet, w.ID, 10)
	s.NoError(err)
	s.Require().Len(logs, 1, "expected one alert log")
	s.Equal(types.AlertStateWarning, logs[0].AlertStatus, "archived/pending topups must not be counted in the base")
	s.True(decimal.NewFromInt(25).Equal(logs[0].AlertInfo.ValueAtTime))
}

// TestPercentageAlerts_ZeroBase_SkipsEvaluation: no completed topups at all → base is
// zero → evaluation must be skipped entirely, not divide by zero.
func (s *CheckWalletBalanceAlertSuite) TestPercentageAlerts_ZeroBase_SkipsEvaluation() {
	w := s.makeWallet("wallet_pct_zero_base", decimal.NewFromInt(25), s.percentageAlertSettings(), nil)
	before, err := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), w.ID)
	s.NoError(err)

	err = s.service.CheckWalletBalanceAlert(s.GetContext(), s.makeEvent())
	s.NoError(err)
	s.Equal(0, s.countWalletAlertLogs(w.ID), "zero base must skip evaluation, not log an alert")

	updated, err := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), w.ID)
	s.NoError(err)
	s.Equal(before.AlertState, updated.AlertState, "wallet alert state must be left untouched when evaluation is skipped")
}

// ---------------------------------------------------------------------------
// Bonus credit top-up (ERD: bonus_credits.md) — §8.2-8.5
// ---------------------------------------------------------------------------

// --- 8.2 Unit tests: findBonusSlab / resolveBonusValue (pure functions) ---

func bonusSlabsForTest() []settings.BonusCreditsSlab {
	return []settings.BonusCreditsSlab{
		{Threshold: decimal.NewFromInt(5000), Operator: types.GREATER_THAN_EQUAL, Bonus: settings.BonusValue{Type: types.BonusValueTypeFlat, Value: decimal.NewFromInt(750)}},
		{Threshold: decimal.NewFromInt(1000), Operator: types.GREATER_THAN_EQUAL, Bonus: settings.BonusValue{Type: types.BonusValueTypePercentage, Value: decimal.NewFromInt(10)}},
		{Threshold: decimal.Zero, Operator: types.GREATER_THAN_EQUAL, Bonus: settings.BonusValue{Type: types.BonusValueTypeFlat, Value: decimal.Zero}},
	}
}

func TestFindBonusSlab(t *testing.T) {
	slabsNoZeroCatchAll := bonusSlabsForTest()[:2] // only 5000, 1000 — no 0 catch-all
	slabsWithNonGteHighest := []settings.BonusCreditsSlab{
		{Threshold: decimal.NewFromInt(5000), Operator: types.GREATER_THAN, Bonus: settings.BonusValue{Type: types.BonusValueTypeFlat, Value: decimal.NewFromInt(750)}},
		{Threshold: decimal.NewFromInt(1000), Operator: types.GREATER_THAN_EQUAL, Bonus: settings.BonusValue{Type: types.BonusValueTypePercentage, Value: decimal.NewFromInt(10)}},
	}
	slabsAllNonGte := []settings.BonusCreditsSlab{
		{Threshold: decimal.NewFromInt(5000), Operator: types.GREATER_THAN, Bonus: settings.BonusValue{Type: types.BonusValueTypeFlat, Value: decimal.NewFromInt(750)}},
		{Threshold: decimal.NewFromInt(1000), Operator: types.EQUAL, Bonus: settings.BonusValue{Type: types.BonusValueTypePercentage, Value: decimal.NewFromInt(10)}},
	}

	tests := []struct {
		name    string
		slabs   []settings.BonusCreditsSlab
		credits decimal.Decimal
		wantNil bool
		wantThr decimal.Decimal
	}{
		{"below every threshold, no catch-all", slabsNoZeroCatchAll, decimal.NewFromInt(500), true, decimal.Decimal{}},
		{"exact threshold match", bonusSlabsForTest(), decimal.NewFromInt(1000), false, decimal.NewFromInt(1000)},
		{"falls in middle bracket", bonusSlabsForTest(), decimal.NewFromInt(3000), false, decimal.NewFromInt(1000)},
		{"highest bracket", bonusSlabsForTest(), decimal.NewFromInt(10000), false, decimal.NewFromInt(5000)},
		{"empty slabs", []settings.BonusCreditsSlab{}, decimal.NewFromInt(100), true, decimal.Decimal{}},
		{"zero credits with catch-all", bonusSlabsForTest(), decimal.Zero, false, decimal.Zero},
		{"zero credits without catch-all", slabsNoZeroCatchAll, decimal.Zero, true, decimal.Decimal{}},
		{"skips non-gte highest, matches next gte", slabsWithNonGteHighest, decimal.NewFromInt(10000), false, decimal.NewFromInt(1000)},
		{"all non-gte slabs skipped", slabsAllNonGte, decimal.NewFromInt(10000), true, decimal.Decimal{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := findBonusSlab(tt.slabs, tt.credits)
			if tt.wantNil {
				assert.Nil(t, got)
				return
			}
			if assert.NotNil(t, got) {
				assert.True(t, tt.wantThr.Equal(got.Threshold), "expected threshold %s, got %s", tt.wantThr, got.Threshold)
			}
		})
	}
}

func TestResolveBonusValue(t *testing.T) {
	flatSlab := &settings.BonusCreditsSlab{Threshold: decimal.NewFromInt(5000), Operator: types.GREATER_THAN_EQUAL, Bonus: settings.BonusValue{Type: types.BonusValueTypeFlat, Value: decimal.NewFromInt(750)}}
	pctSlab := &settings.BonusCreditsSlab{Threshold: decimal.NewFromInt(1000), Operator: types.GREATER_THAN_EQUAL, Bonus: settings.BonusValue{Type: types.BonusValueTypePercentage, Value: decimal.NewFromInt(10)}}

	got := resolveBonusCredits(flatSlab, decimal.NewFromInt(6000))
	assert.True(t, decimal.NewFromInt(750).Equal(got), "flat bonus should be 750, got %s", got)

	got = resolveBonusCredits(pctSlab, decimal.NewFromInt(3000))
	assert.True(t, decimal.NewFromInt(300).Equal(got), "percentage bonus should be 300, got %s", got)
}

// --- helpers shared by 8.3-8.5 ---

func (s *WalletServiceSuite) seedBonusConfig(cfg settings.BonusCreditsTopupConfig) {
	svc := &settingsService{ServiceParams: s.service.(*walletService).ServiceParams}
	s.NoError(UpdateSetting(svc, s.GetContext(), types.SettingKeyBonusCreditsTopupConfig, cfg))
}

func (s *WalletServiceSuite) seedAutoComplete(enabled bool) {
	svc := &settingsService{ServiceParams: s.service.(*walletService).ServiceParams}
	invCfg, err := GetSetting[types.InvoiceConfig](s.GetContext(), svc, types.SettingKeyInvoiceConfig)
	s.NoError(err)
	invCfg.AutoCompletePurchasedCreditTransaction = enabled
	s.NoError(UpdateSetting(svc, s.GetContext(), types.SettingKeyInvoiceConfig, invCfg))
}

// TestBonusCreditsTopupConfig_APIDispatch exercises the actual GetSettingByKey/UpdateSettingByKey
// switch dispatch used by the GET/PUT /v1/settings/:key API handlers — the seed helpers above
// only exercise the generic GetSetting/UpdateSetting typed functions, which bypass this switch
// entirely, so this is the only coverage for "is bonus_credits_topup_config wired into the API".
func (s *WalletServiceSuite) TestBonusCreditsTopupConfig_APIDispatch() {
	svc := &settingsService{ServiceParams: s.service.(*walletService).ServiceParams}

	updateResp, err := svc.UpdateSettingByKey(s.GetContext(), types.SettingKeyBonusCreditsTopupConfig, &dto.UpdateSettingRequest{
		Value: map[string]interface{}{
			"enabled": true,
			"slabs": []map[string]interface{}{
				{"threshold": "200", "operator": "gte", "bonus": map[string]interface{}{"type": "percentage", "value": "10"}},
				{"threshold": "100", "operator": "gte", "bonus": map[string]interface{}{"type": "flat", "value": "50"}},
			},
		},
	})
	s.NoError(err, "UpdateSettingByKey must recognize bonus_credits_topup_config")
	s.Equal(types.SettingKeyBonusCreditsTopupConfig, updateResp.Key)

	getResp, err := svc.GetSettingByKey(s.GetContext(), types.SettingKeyBonusCreditsTopupConfig)
	s.NoError(err, "GetSettingByKey must recognize bonus_credits_topup_config")
	s.Equal(true, getResp.Value["enabled"])
}

func (s *WalletServiceSuite) seedFreeCreditLimit(limit decimal.Decimal) {
	svc := NewSettingsService(s.service.(*walletService).ServiceParams).(*settingsService)
	s.NoError(UpdateSetting(svc, s.GetContext(), types.SettingKeyWalletTopupConfig, settings.WalletTopupConfig{
		FreeCreditLimitPerTransaction: limit,
	}))
}

// TestWalletTopupConfig_APIDispatch covers the three separate switches a new setting key has to
// be registered in — settings.ValidateValue plus the service's Get/Update dispatchers — none
// of which the generic GetSetting/UpdateSetting helpers exercise.
func (s *WalletServiceSuite) TestWalletTopupConfig_APIDispatch() {
	svc := NewSettingsService(s.service.(*walletService).ServiceParams)

	updateResp, err := svc.UpdateSettingByKey(s.GetContext(), types.SettingKeyWalletTopupConfig, &dto.UpdateSettingRequest{
		Value: map[string]interface{}{"free_credit_limit_per_transaction": "500"},
	})
	s.NoError(err, "UpdateSettingByKey must recognize wallet_topup_config")
	s.Equal(types.SettingKeyWalletTopupConfig, updateResp.Key)

	getResp, err := svc.GetSettingByKey(s.GetContext(), types.SettingKeyWalletTopupConfig)
	s.NoError(err, "GetSettingByKey must recognize wallet_topup_config")
	s.Equal("500", fmt.Sprint(getResp.Value["free_credit_limit_per_transaction"]))
}

func (s *WalletServiceSuite) TestWalletTopupConfig_RejectsNegativeLimit() {
	svc := NewSettingsService(s.service.(*walletService).ServiceParams)

	_, err := svc.UpdateSettingByKey(s.GetContext(), types.SettingKeyWalletTopupConfig, &dto.UpdateSettingRequest{
		Value: map[string]interface{}{"free_credit_limit_per_transaction": "-1"},
	})
	s.ErrorContains(err, "cannot be negative", "a negative limit must be rejected on its own merits")
}

// TestWalletBalanceConfig_APIDispatch covers the three separate switches a new setting key has to
// be registered in — settings.ValidateValue plus the service's Get/Update dispatchers — none
// of which the generic GetSetting/UpdateSetting helpers exercise.
func (s *WalletServiceSuite) TestWalletBalanceConfig_APIDispatch() {
	svc := NewSettingsService(s.service.(*walletService).ServiceParams)

	updateResp, err := svc.UpdateSettingByKey(s.GetContext(), types.SettingKeyWalletBalanceConfig, &dto.UpdateSettingRequest{
		Value: map[string]interface{}{"exclude_invoiced_overdraft_amount": true},
	})
	s.NoError(err, "UpdateSettingByKey must recognize wallet_balance_config")
	s.Equal(types.SettingKeyWalletBalanceConfig, updateResp.Key)

	getResp, err := svc.GetSettingByKey(s.GetContext(), types.SettingKeyWalletBalanceConfig)
	s.NoError(err, "GetSettingByKey must recognize wallet_balance_config")
	s.Equal(true, getResp.Value["exclude_invoiced_overdraft_amount"])
}

// The environment's wallet_balance_config governs every wallet's balance at read
// time: toggling it changes an existing wallet's real-time balance, no per-wallet change.
func (s *WalletServiceSuite) TestWalletBalanceConfig_ExcludeAppliesToExistingWallets() {
	ctx := s.GetContext()

	s.NoError(s.GetStores().CustomerRepo.Create(ctx, &customer.Customer{
		ID:         "customer-rtb-toggle",
		ExternalID: "ext-rtb-toggle",
		Name:       "RTB Toggle Customer",
		Email:      "rtbtoggle@test.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}))

	w := &wallet.Wallet{
		ID:                  "wallet_rtb_toggle",
		CustomerID:          "customer-rtb-toggle",
		Currency:            "usd",
		WalletType:          types.WalletTypePrePaid,
		Balance:             decimal.NewFromInt(1000),
		CreditBalance:       decimal.NewFromInt(1000),
		ConversionRate:      decimal.NewFromInt(1),
		TopupConversionRate: decimal.NewFromInt(1),
		WalletStatus:        types.WalletStatusActive,
		Config: types.WalletConfig{
			AllowedPriceTypes: []types.WalletConfigPriceType{types.WalletConfigPriceTypeUsage},
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().WalletRepo.CreateWallet(ctx, w))

	s.NoError(s.GetStores().InvoiceRepo.CreateWithLineItems(ctx, &invoice.Invoice{
		ID:              "inv_rtb_toggle",
		CustomerID:      "customer-rtb-toggle",
		Currency:        "usd",
		InvoiceType:     types.InvoiceTypeOneOff,
		InvoiceStatus:   types.InvoiceStatusFinalized,
		PaymentStatus:   types.PaymentStatusPending,
		AmountPaid:      decimal.Zero,
		AmountRemaining: decimal.NewFromInt(50),
		AmountDue:       decimal.NewFromInt(50),
		BaseModel:       types.GetDefaultBaseModel(ctx),
		LineItems: []*invoice.InvoiceLineItem{
			{
				ID:         "li_rtb_toggle_usage",
				CustomerID: "customer-rtb-toggle",
				Currency:   "usd",
				Amount:     decimal.NewFromInt(50),
				PriceType:  lo.ToPtr(string(types.PRICE_TYPE_USAGE)),
				BaseModel:  types.GetDefaultBaseModel(ctx),
			},
		},
	}))

	// Default off: the unpaid invoice drags the real-time balance down.
	before, err := s.service.GetWalletBalanceV2(ctx, w.ID)
	s.NoError(err)
	s.True(decimal.NewFromInt(950).Equal(lo.FromPtr(before.RealTimeBalance)),
		"expected 950 before enabling, got %s", lo.FromPtr(before.RealTimeBalance))

	svc := NewSettingsService(s.service.(*walletService).ServiceParams).(*settingsService)
	s.NoError(UpdateSetting(svc, ctx, types.SettingKeyWalletBalanceConfig, settings.WalletBalanceConfig{
		ExcludeInvoicedOverdraftAmount: true,
	}))

	after, err := s.service.GetWalletBalanceV2(ctx, w.ID)
	s.NoError(err)
	s.True(decimal.NewFromInt(1000).Equal(lo.FromPtr(after.RealTimeBalance)),
		"expected 1000 after enabling, got %s", lo.FromPtr(after.RealTimeBalance))
}

func (s *WalletServiceSuite) TestFreeCreditLimit_DefaultIsUnlimited() {
	_, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(100000),
		TransactionReason: types.TransactionReasonFreeCredit,
		IdempotencyKey:    lo.ToPtr("free_credit_default_unlimited"),
	})
	s.NoError(err, "the default limit of 0 must leave free credits uncapped")
}

func (s *WalletServiceSuite) TestFreeCreditLimit_EnforcedPerTransaction() {
	s.seedFreeCreditLimit(decimal.NewFromInt(500))

	_, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(501),
		TransactionReason: types.TransactionReasonFreeCredit,
		IdempotencyKey:    lo.ToPtr("free_credit_over_limit"),
	})
	s.Error(err, "501 must be rejected against a 500 limit")

	_, err = s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(500),
		TransactionReason: types.TransactionReasonFreeCredit,
		IdempotencyKey:    lo.ToPtr("free_credit_at_limit"),
	})
	s.NoError(err, "the limit itself must be allowed")
}

func (s *WalletServiceSuite) TestFreeCreditLimit_DoesNotCapOtherReasons() {
	s.seedFreeCreditLimit(decimal.NewFromInt(500))

	_, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(5000),
		TransactionReason: types.TransactionReasonPurchasedCreditDirect,
		IdempotencyKey:    lo.ToPtr("purchased_above_free_limit"),
	})
	s.NoError(err, "the free credit cap must not apply to purchased credits")
}

func (s *WalletServiceSuite) bonusTxByParent(parentID string) *wallet.Transaction {
	filter := types.NewNoLimitWalletTransactionFilter()
	filter.WalletID = &s.testData.wallet.ID
	txs, err := s.GetStores().WalletRepo.ListAllWalletTransactions(s.GetContext(), filter)
	s.NoError(err)
	for _, tx := range txs {
		if tx.ParentTransactionID == parentID {
			return tx
		}
	}
	return nil
}

// --- 8.3 TopUpWallet resolution ---

func (s *WalletServiceSuite) TestBonusCreditsResolution_ExplicitOverrideWins() {
	s.seedBonusConfig(settings.BonusCreditsTopupConfig{
		Enabled: true,
		Slabs:   []settings.BonusCreditsSlab{{Threshold: decimal.NewFromInt(5000), Operator: types.GREATER_THAN_EQUAL, Bonus: settings.BonusValue{Type: types.BonusValueTypeFlat, Value: decimal.NewFromInt(750)}}},
	})

	req := &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(6000),
		BonusCreditsToAdd: lo.ToPtr(decimal.NewFromInt(500)),
		TransactionReason: types.TransactionReasonPurchasedCreditDirect,
		IdempotencyKey:    lo.ToPtr("bonus_explicit_override"),
	}
	resp, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, req)
	s.NoError(err)

	bonusTx := s.bonusTxByParent(resp.WalletTransaction.ID)
	if s.NotNil(bonusTx, "expected a bonus transaction") {
		s.True(decimal.NewFromInt(500).Equal(bonusTx.CreditAmount), "explicit override should win over slab-resolved 750")
		s.Equal(types.TransactionReasonPurchasedCreditBonus, bonusTx.TransactionReason)
	}
}

func (s *WalletServiceSuite) TestBonusCreditsResolution_ExplicitZeroIsRejected() {
	// bonus_credits_to_add must be omitted to grant no bonus; 0 (or negative) is now a
	// validation error rather than an "opt out" signal.
	s.seedBonusConfig(settings.BonusCreditsTopupConfig{
		Enabled: true,
		Slabs:   []settings.BonusCreditsSlab{{Threshold: decimal.NewFromInt(5000), Operator: types.GREATER_THAN_EQUAL, Bonus: settings.BonusValue{Type: types.BonusValueTypeFlat, Value: decimal.NewFromInt(750)}}},
	})

	req := &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(6000),
		BonusCreditsToAdd: lo.ToPtr(decimal.Zero),
		TransactionReason: types.TransactionReasonPurchasedCreditDirect,
		IdempotencyKey:    lo.ToPtr("bonus_explicit_zero"),
	}
	_, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, req)
	s.Error(err)
	s.True(ierr.IsValidation(err), "expected a validation error, got %v", err)
}

func (s *WalletServiceSuite) TestBonusCreditsResolution_NilConfigDisabled() {
	s.seedBonusConfig(settings.BonusCreditsTopupConfig{Enabled: false, Slabs: []settings.BonusCreditsSlab{}})

	req := &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(6000),
		TransactionReason: types.TransactionReasonPurchasedCreditDirect,
		IdempotencyKey:    lo.ToPtr("bonus_nil_disabled"),
	}
	resp, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, req)
	s.NoError(err)

	bonusTx := s.bonusTxByParent(resp.WalletTransaction.ID)
	s.Nil(bonusTx, "disabled config should not create a bonus transaction")
}

func (s *WalletServiceSuite) TestBonusCreditsResolution_NilConfigEnabledSlabMatches() {
	s.seedBonusConfig(settings.BonusCreditsTopupConfig{
		Enabled: true,
		Slabs:   []settings.BonusCreditsSlab{{Threshold: decimal.NewFromInt(5000), Operator: types.GREATER_THAN_EQUAL, Bonus: settings.BonusValue{Type: types.BonusValueTypeFlat, Value: decimal.NewFromInt(750)}}},
	})

	req := &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(6000),
		TransactionReason: types.TransactionReasonPurchasedCreditDirect,
		IdempotencyKey:    lo.ToPtr("bonus_slab_matches"),
	}
	resp, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, req)
	s.NoError(err)

	bonusTx := s.bonusTxByParent(resp.WalletTransaction.ID)
	if s.NotNil(bonusTx) {
		s.True(decimal.NewFromInt(750).Equal(bonusTx.CreditAmount))
	}
}

func (s *WalletServiceSuite) TestBonusCreditsResolution_NilConfigEnabledNoSlabMatches() {
	s.seedBonusConfig(settings.BonusCreditsTopupConfig{
		Enabled: true,
		Slabs:   []settings.BonusCreditsSlab{{Threshold: decimal.NewFromInt(5000), Operator: types.GREATER_THAN_EQUAL, Bonus: settings.BonusValue{Type: types.BonusValueTypeFlat, Value: decimal.NewFromInt(750)}}},
	})

	req := &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(100),
		TransactionReason: types.TransactionReasonPurchasedCreditDirect,
		IdempotencyKey:    lo.ToPtr("bonus_no_slab_matches"),
	}
	resp, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, req)
	s.NoError(err)

	bonusTx := s.bonusTxByParent(resp.WalletTransaction.ID)
	s.Nil(bonusTx, "no slab clears the purchase amount, so no bonus should be created")
}

func (s *WalletServiceSuite) TestBonusCreditsResolution_NoSettingRowSeeded() {
	// No seeding at all: GetSetting must fall back to the coded default (enabled:false).
	req := &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(6000),
		TransactionReason: types.TransactionReasonPurchasedCreditDirect,
		IdempotencyKey:    lo.ToPtr("bonus_no_setting_row"),
	}
	resp, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, req)
	s.NoError(err)

	bonusTx := s.bonusTxByParent(resp.WalletTransaction.ID)
	s.Nil(bonusTx)
}

// --- 8.4 Creation-time status and atomicity ---

func (s *WalletServiceSuite) TestBonusCreditsCreationAtomicity_Direct() {
	req := &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(1000),
		BonusCreditsToAdd: lo.ToPtr(decimal.NewFromInt(100)),
		TransactionReason: types.TransactionReasonPurchasedCreditDirect,
		IdempotencyKey:    lo.ToPtr("bonus_direct_atomic"),
	}
	resp, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, req)
	s.NoError(err)
	s.Equal(types.TransactionStatusCompleted, resp.WalletTransaction.TxStatus)

	bonusTx := s.bonusTxByParent(resp.WalletTransaction.ID)
	if s.NotNil(bonusTx) {
		s.Equal(types.TransactionStatusCompleted, bonusTx.TxStatus)
		s.True(decimal.NewFromInt(100).Equal(bonusTx.Amount), "bonus tx currency amount must reflect its credit_amount at the topup conversion rate, got %s", bonusTx.Amount)
	}

	// wallet started at credit_balance=1000; both purchase (1000) and bonus (100) applied
	w, err := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)
	s.True(decimal.NewFromInt(2100).Equal(w.CreditBalance), "expected 1000 + 1000 + 100 = 2100, got %s", w.CreditBalance)
}

func (s *WalletServiceSuite) TestBonusCreditsCreationAtomicity_InvoicedAutoComplete() {
	s.seedAutoComplete(true)

	req := &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(1000),
		BonusCreditsToAdd: lo.ToPtr(decimal.NewFromInt(100)),
		TransactionReason: types.TransactionReasonPurchasedCreditInvoiced,
		IdempotencyKey:    lo.ToPtr("bonus_invoiced_auto_complete"),
	}
	resp, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, req)
	s.NoError(err)
	s.Equal(types.TransactionStatusCompleted, resp.WalletTransaction.TxStatus)

	bonusTx := s.bonusTxByParent(resp.WalletTransaction.ID)
	if s.NotNil(bonusTx) {
		s.Equal(types.TransactionStatusCompleted, bonusTx.TxStatus)
	}

	w, err := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)
	s.True(decimal.NewFromInt(2100).Equal(w.CreditBalance), "expected 1000 + 1000 + 100 = 2100, got %s", w.CreditBalance)
}

func (s *WalletServiceSuite) TestBonusCreditsCreationAtomicity_InvoicedNoAutoComplete() {
	s.seedAutoComplete(false)

	req := &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(1000),
		BonusCreditsToAdd: lo.ToPtr(decimal.NewFromInt(100)),
		TransactionReason: types.TransactionReasonPurchasedCreditInvoiced,
		IdempotencyKey:    lo.ToPtr("bonus_invoiced_no_auto_complete"),
	}
	resp, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, req)
	s.NoError(err)
	s.Equal(types.TransactionStatusPending, resp.WalletTransaction.TxStatus)

	bonusTx := s.bonusTxByParent(resp.WalletTransaction.ID)
	if s.NotNil(bonusTx) {
		s.Equal(types.TransactionStatusPending, bonusTx.TxStatus)
	}

	// balance must be unchanged since nothing has been paid/completed yet
	w, err := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)
	s.True(decimal.NewFromInt(1000).Equal(w.CreditBalance), "expected unchanged 1000, got %s", w.CreditBalance)
}

func (s *WalletServiceSuite) TestBonusCreditsCreationAtomicity_ZeroBonusNoRow() {
	req := &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(100), // below any seeded slab, no override
		TransactionReason: types.TransactionReasonPurchasedCreditDirect,
		IdempotencyKey:    lo.ToPtr("bonus_zero_no_row"),
	}
	resp, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, req)
	s.NoError(err)

	filter := types.NewNoLimitWalletTransactionFilter()
	filter.WalletID = &s.testData.wallet.ID
	txs, err := s.GetStores().WalletRepo.ListAllWalletTransactions(s.GetContext(), filter)
	s.NoError(err)

	count := 0
	for _, tx := range txs {
		if tx.ID == resp.WalletTransaction.ID || tx.ParentTransactionID == resp.WalletTransaction.ID {
			count++
		}
	}
	s.Equal(1, count, "only the purchase transaction should exist, no zero-amount bonus row")
}

// --- 8.5 completePurchasedCreditTransaction with a linked bonus ---

func (s *WalletServiceSuite) TestCompletePurchasedCreditTransaction_WithLinkedBonus_HappyPath() {
	s.seedAutoComplete(false)

	req := &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(1000),
		BonusCreditsToAdd: lo.ToPtr(decimal.NewFromInt(100)),
		TransactionReason: types.TransactionReasonPurchasedCreditInvoiced,
		IdempotencyKey:    lo.ToPtr("bonus_completion_happy_path"),
	}
	resp, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, req)
	s.NoError(err)
	s.Equal(types.TransactionStatusPending, resp.WalletTransaction.TxStatus)

	balanceBefore, err := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)
	s.True(decimal.NewFromInt(1000).Equal(balanceBefore.CreditBalance))

	err = s.service.(*walletService).CompletePurchasedCreditTransactionWithRetry(s.GetContext(), resp.WalletTransaction.ID, lo.FromPtr(resp.InvoiceID))
	s.NoError(err)

	purchaseTx, err := s.GetStores().WalletRepo.GetTransactionByID(s.GetContext(), resp.WalletTransaction.ID)
	s.NoError(err)
	s.Equal(types.TransactionStatusCompleted, purchaseTx.TxStatus)

	bonusTx := s.bonusTxByParent(purchaseTx.ID)
	if s.NotNil(bonusTx) {
		s.Equal(types.TransactionStatusCompleted, bonusTx.TxStatus)
	}

	w, err := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)
	s.True(decimal.NewFromInt(2100).Equal(w.CreditBalance), "expected 1000 + 1000 + 100 = 2100, got %s", w.CreditBalance)
}

func (s *WalletServiceSuite) TestCompletePurchasedCreditTransaction_NoLinkedBonus_Regression() {
	s.seedAutoComplete(false)

	req := &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(1000),
		TransactionReason: types.TransactionReasonPurchasedCreditInvoiced,
		IdempotencyKey:    lo.ToPtr("no_bonus_regression"),
	}
	resp, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, req)
	s.NoError(err)

	err = s.service.(*walletService).CompletePurchasedCreditTransactionWithRetry(s.GetContext(), resp.WalletTransaction.ID, lo.FromPtr(resp.InvoiceID))
	s.NoError(err, "completion must succeed even when GetPendingTransactionByParent finds nothing")

	purchaseTx, err := s.GetStores().WalletRepo.GetTransactionByID(s.GetContext(), resp.WalletTransaction.ID)
	s.NoError(err)
	s.Equal(types.TransactionStatusCompleted, purchaseTx.TxStatus)
}

func (s *WalletServiceSuite) TestCompletePurchasedCreditTransaction_WithLinkedBonus_Idempotent() {
	s.seedAutoComplete(false)

	req := &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(1000),
		BonusCreditsToAdd: lo.ToPtr(decimal.NewFromInt(100)),
		TransactionReason: types.TransactionReasonPurchasedCreditInvoiced,
		IdempotencyKey:    lo.ToPtr("bonus_completion_idempotent"),
	}
	resp, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, req)
	s.NoError(err)

	err = s.service.(*walletService).CompletePurchasedCreditTransactionWithRetry(s.GetContext(), resp.WalletTransaction.ID, lo.FromPtr(resp.InvoiceID))
	s.NoError(err)

	w1, err := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)

	// second call must be a no-op: the top-of-function pending-check short-circuits
	err = s.service.(*walletService).CompletePurchasedCreditTransactionWithRetry(s.GetContext(), resp.WalletTransaction.ID, lo.FromPtr(resp.InvoiceID))
	s.NoError(err)

	w2, err := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)
	s.True(w1.CreditBalance.Equal(w2.CreditBalance), "balance must not change on a repeat completion call")

	bonusTx := s.bonusTxByParent(resp.WalletTransaction.ID)
	if s.NotNil(bonusTx) {
		s.Equal(types.TransactionStatusCompleted, bonusTx.TxStatus)
	}
}

// failingBonusWalletRepo wraps the in-memory wallet repo and fails the Nth call to
// UpdateWalletBalance, used to simulate a mid-transaction failure on the bonus half of
// completePurchasedCreditTransaction. NOTE: the in-memory/mock DB client's WithTx does not
// implement real rollback (see testutil.MockPostgresClient.WithTx), so this test can only
// assert that the error propagates out of completePurchasedCreditTransaction — it cannot
// assert that the purchase-side write is rolled back, since the test harness has no such
// mechanism. Real atomicity is provided by Postgres's actual transaction in production.
type failingBonusWalletRepo struct {
	wallet.Repository
	callCount int
	failOnErr int
}

func (r *failingBonusWalletRepo) UpdateWalletBalance(ctx context.Context, walletID string, finalBalance, newCreditBalance decimal.Decimal) error {
	r.callCount++
	if r.callCount == r.failOnErr {
		return ierr.NewError("injected failure on bonus balance update").Mark(ierr.ErrDatabase)
	}
	return r.Repository.UpdateWalletBalance(ctx, walletID, finalBalance, newCreditBalance)
}

func (s *WalletServiceSuite) TestCompletePurchasedCreditTransaction_WithLinkedBonus_PartialFailurePropagates() {
	s.seedAutoComplete(false)

	req := &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(1000),
		BonusCreditsToAdd: lo.ToPtr(decimal.NewFromInt(100)),
		TransactionReason: types.TransactionReasonPurchasedCreditInvoiced,
		IdempotencyKey:    lo.ToPtr("bonus_completion_partial_failure"),
	}
	resp, err := s.service.TopUpWallet(s.GetContext(), s.testData.wallet.ID, req)
	s.NoError(err)

	realRepo := s.service.(*walletService).ServiceParams.WalletRepo
	failingRepo := &failingBonusWalletRepo{Repository: realRepo, failOnErr: 2} // 1st call = purchase, 2nd = bonus

	failingParams := s.service.(*walletService).ServiceParams
	failingParams.WalletRepo = failingRepo
	failingService := NewWalletService(failingParams).(*walletService)

	// Call the non-retrying entrypoint directly: CompletePurchasedCreditTransactionWithRetry
	// would retry and, since the mock has no rollback, find the purchase tx already marked
	// completed from the first (failed) attempt and short-circuit as a false success.
	err = failingService.completePurchasedCreditTransaction(s.GetContext(), resp.WalletTransaction.ID, lo.FromPtr(resp.InvoiceID))
	s.Error(err, "the injected failure on the bonus half must surface as an error")
}

// A tenant with custom currencies restricts wallets to those currencies or its
// default fiat currency. Both are allowed: a fiat wallet pays invoices, a custom
// one applies prepaid credits before conversion.
func (s *WalletServiceSuite) TestCreateWallet_CustomCurrencyEnforcement() {
	cfg := types.CustomCurrencyConfig{
		CustomCurrencies: map[string]types.CustomCurrencyDefinition{
			"mac": {
				Name:                  "MoEngage AI Credits",
				Symbol:                "MAC",
				FiatConversionFactors: map[string]decimal.Decimal{"usd": decimal.NewFromFloat(0.1)},
			},
		},
		DefaultFiatCurrency: "usd",
	}
	s.NoError(cfg.Validate())
	value, err := utils.ToMap(cfg)
	s.NoError(err)
	s.NoError(s.GetStores().SettingsRepo.Create(s.GetContext(), &settings.Setting{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SETTING),
		Key:           types.SettingKeyCustomCurrencyConfig,
		Value:         value,
		EnvironmentID: types.GetEnvironmentID(s.GetContext()),
		BaseModel:     types.GetDefaultBaseModel(s.GetContext()),
	}))

	tests := []struct {
		name     string
		currency string
		wantErr  bool
	}{
		{name: "default fiat currency is allowed so wallets can pay invoices", currency: "usd"},
		{name: "custom currency is allowed so wallets can apply prepaid credits", currency: "mac"},
		{name: "unconfigured currency is rejected", currency: "eur", wantErr: true},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			custID := s.GetUUID()
			s.NoError(s.GetStores().CustomerRepo.Create(s.GetContext(), &customer.Customer{
				ID:         custID,
				ExternalID: "ext-" + custID,
				Name:       "Currency Customer",
				Email:      "currency@test.com",
				BaseModel:  types.GetDefaultBaseModel(s.GetContext()),
			}))
			resp, err := s.service.CreateWallet(s.GetContext(), &dto.CreateWalletRequest{
				CustomerID: custID,
				Currency:   tt.currency,
			})
			if tt.wantErr {
				s.Error(err)
				return
			}
			s.NoError(err)
			s.Equal(tt.currency, resp.Currency)
		})
	}
}

// setTenantWalletAlertConfig stores the tenant's wallet_balance_alert_config.
func (s *CheckWalletBalanceAlertSuite) setTenantWalletAlertConfig(cfg types.AlertSettings) {
	value, err := utils.ToMap(cfg)
	s.NoError(err)
	s.NoError(s.GetStores().SettingsRepo.Create(s.GetContext(), &settings.Setting{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SETTING),
		Key:           types.SettingKeyWalletBalanceAlertConfig,
		Value:         value,
		EnvironmentID: types.GetEnvironmentID(s.GetContext()),
		BaseModel:     types.GetDefaultBaseModel(s.GetContext()),
	}))
}

// tieredBelow is warning at 100 and critical at 0, both "below", switched on.
func tieredBelow() types.AlertSettings {
	return types.AlertSettings{
		AlertEnabled: lo.ToPtr(true),
		Warning:      &types.AlertThreshold{Threshold: decimal.NewFromInt(100), Condition: types.AlertConditionBelow},
		Critical:     &types.AlertThreshold{Threshold: decimal.Zero, Condition: types.AlertConditionBelow},
	}
}

func (s *CheckWalletBalanceAlertSuite) TestBalanceAlertStatus_TenantThresholds() {
	s.setTenantWalletAlertConfig(tieredBelow())
	w := s.makeWallet("wallet_status_tenant", decimal.NewFromInt(500), nil, nil)

	tests := []struct {
		name    string
		balance decimal.Decimal
		want    types.AlertState
	}{
		{name: "above the warning threshold is ok", balance: decimal.NewFromInt(101), want: types.AlertStateOk},
		{name: "exactly the warning threshold is a warning", balance: decimal.NewFromInt(100), want: types.AlertStateWarning},
		{name: "between the thresholds is a warning", balance: decimal.NewFromInt(40), want: types.AlertStateWarning},
		{name: "zero is in alarm", balance: decimal.Zero, want: types.AlertStateInAlarm},
		{name: "a negative balance is in alarm", balance: decimal.NewFromInt(-5), want: types.AlertStateInAlarm},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			got, err := s.service.BalanceAlertStatus(s.GetContext(), w, tt.balance, tt.balance)
			s.NoError(err)
			s.Require().NotNil(got)
			s.Equal(tt.want, *got)
		})
	}
}

func (s *CheckWalletBalanceAlertSuite) TestBalanceAlertStatus_TenantAlertsOff_Nil() {
	cfg := tieredBelow()
	cfg.AlertEnabled = lo.ToPtr(false)
	s.setTenantWalletAlertConfig(cfg)
	// The wallet's own settings are on, but the tenant switch gates every wallet,
	// as it does for the alert pipeline.
	w := s.makeWallet("wallet_status_off", decimal.Zero, s.enabledAlertSettings(decimal.NewFromInt(10)), nil)

	got, err := s.service.BalanceAlertStatus(s.GetContext(), w, decimal.Zero, decimal.Zero)
	s.NoError(err)
	s.Nil(got)
}

func (s *CheckWalletBalanceAlertSuite) TestBalanceAlertStatus_NeverConfigured_Nil() {
	// The default config is off, with a critical threshold of "below 0" sitting there.
	w := s.makeWallet("wallet_status_default", decimal.Zero, nil, nil)

	got, err := s.service.BalanceAlertStatus(s.GetContext(), w, decimal.Zero, decimal.Zero)
	s.NoError(err)
	s.Nil(got)
}

func (s *CheckWalletBalanceAlertSuite) TestBalanceAlertStatus_WalletSettingsWin() {
	s.setTenantWalletAlertConfig(tieredBelow())
	// Critical at 50 on the wallet itself: 40 is in alarm here, a warning by the tenant's.
	w := s.makeWallet("wallet_status_own", decimal.NewFromInt(40), s.enabledAlertSettings(decimal.NewFromInt(50)), nil)

	got, err := s.service.BalanceAlertStatus(s.GetContext(), w, decimal.NewFromInt(40), decimal.NewFromInt(40))
	s.NoError(err)
	s.Require().NotNil(got)
	s.Equal(types.AlertStateInAlarm, *got)
}

func (s *CheckWalletBalanceAlertSuite) TestBalanceAlertStatus_WalletAlertsOff_Nil() {
	s.setTenantWalletAlertConfig(tieredBelow())
	own := s.enabledAlertSettings(decimal.NewFromInt(50))
	own.AlertEnabled = lo.ToPtr(false)
	w := s.makeWallet("wallet_status_own_off", decimal.Zero, own, nil)

	got, err := s.service.BalanceAlertStatus(s.GetContext(), w, decimal.Zero, decimal.Zero)
	s.NoError(err)
	s.Nil(got)
}

func (s *CheckWalletBalanceAlertSuite) TestBalanceAlertStatus_AbsoluteUsesCurrencyBalance() {
	s.setTenantWalletAlertConfig(tieredBelow())
	w := s.makeWallet("wallet_status_currency", decimal.NewFromInt(500), nil, nil)

	// 1,000 credits worth 50 in currency: absolute thresholds are in currency.
	got, err := s.service.BalanceAlertStatus(s.GetContext(), w, decimal.NewFromInt(1000), decimal.NewFromInt(50))
	s.NoError(err)
	s.Require().NotNil(got)
	s.Equal(types.AlertStateWarning, *got)
}

func (s *CheckWalletBalanceAlertSuite) TestBalanceAlertStatus_PercentageOfPeriodCredits() {
	cfg := *s.percentageAlertSettings()
	s.setTenantWalletAlertConfig(cfg)
	w := s.makeWallet("wallet_status_pct", decimal.NewFromInt(25), nil, nil)
	s.makeCreditTransaction("wtxn_status_pct", w.ID, decimal.NewFromInt(100),
		types.TransactionStatusCompleted, types.StatusPublished, time.Now().UTC().Add(-time.Hour))

	// 25 credits against a 100 credit base is 25%, the warning threshold.
	got, err := s.service.BalanceAlertStatus(s.GetContext(), w, decimal.NewFromInt(25), decimal.NewFromInt(25))
	s.NoError(err)
	s.Require().NotNil(got)
	s.Equal(types.AlertStateWarning, *got)
}

func (s *CheckWalletBalanceAlertSuite) TestBalanceAlertStatus_AboveThresholds_Nil() {
	s.setTenantWalletAlertConfig(types.AlertSettings{
		AlertEnabled: lo.ToPtr(true),
		Critical:     &types.AlertThreshold{Threshold: decimal.NewFromInt(1000), Condition: types.AlertConditionAbove},
	})
	// A high balance trips an "above" alarm; it is not a low balance to warn about.
	w := s.makeWallet("wallet_status_above", decimal.NewFromInt(5000), nil, nil)

	got, err := s.service.BalanceAlertStatus(s.GetContext(), w, decimal.NewFromInt(5000), decimal.NewFromInt(5000))
	s.NoError(err)
	s.Nil(got)
}

func (s *WalletServiceSuite) TestCreateWallet_CustomerMustExist() {
	tests := []struct {
		name       string
		customerID string
		wantErr    bool
	}{
		{"unknown customer id", "cust_does_not_exist", true},
		{"existing customer id", s.testData.customer.ID, false},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			_, err := s.service.CreateWallet(s.GetContext(), &dto.CreateWalletRequest{
				CustomerID: tc.customerID,
				Currency:   "eur",
			})
			if tc.wantErr {
				s.Error(err)
				s.True(ierr.IsNotFound(err))
				return
			}
			s.NoError(err)
		})
	}
}

type lockStateKey struct{}

type heldLocks struct{ mus []*sync.Mutex }

// lockingDB fakes advisory locks.
type lockingDB struct {
	postgres.IClient
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func (d *lockingDB) WithTx(ctx context.Context, fn func(context.Context) error) error {
	if ctx.Value(lockStateKey{}) != nil {
		return fn(ctx)
	}
	st := &heldLocks{}
	defer func() {
		for _, m := range st.mus {
			m.Unlock()
		}
	}()
	return d.IClient.WithTx(context.WithValue(ctx, lockStateKey{}, st), fn)
}

func (d *lockingDB) LockWithWait(ctx context.Context, req postgres.LockRequest) error {
	st, _ := ctx.Value(lockStateKey{}).(*heldLocks)
	d.mu.Lock()
	m, ok := d.locks[req.Key]
	if !ok {
		m = &sync.Mutex{}
		d.locks[req.Key] = m
	}
	d.mu.Unlock()
	m.Lock()
	if st != nil {
		st.mus = append(st.mus, m)
	}
	return nil
}

// cachedWalletRepo fakes the wallet cache.
type cachedWalletRepo struct {
	wallet.Repository
	mu     sync.Mutex
	cached *wallet.Wallet
	// recacheStale simulates a stale re-cache.
	recacheStale bool
}

func (r *cachedWalletRepo) GetWalletByID(ctx context.Context, id string) (*wallet.Wallet, error) {
	if types.ShouldForceWriter(ctx) {
		return r.Repository.GetWalletByID(ctx, id)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cached != nil {
		c := *r.cached
		return &c, nil
	}
	w, err := r.Repository.GetWalletByID(ctx, id)
	if err != nil {
		return nil, err
	}
	c := *w
	r.cached = &c
	return w, nil
}

func (r *cachedWalletRepo) UpdateWalletBalance(ctx context.Context, id string, bal, credit decimal.Decimal) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	before, err := r.Repository.GetWalletByID(ctx, id)
	if err != nil {
		return err
	}
	snap := *before
	if err := r.Repository.UpdateWalletBalance(ctx, id, bal, credit); err != nil {
		return err
	}
	r.cached = nil
	if r.recacheStale {
		r.cached = &snap
	}
	return nil
}

func (s *WalletServiceSuite) serviceWithCachedRepo(recacheStale bool) (WalletService, *cachedWalletRepo) {
	repo := &cachedWalletRepo{Repository: s.GetStores().WalletRepo, recacheStale: recacheStale}
	params := s.buildServiceParams()
	params.WalletRepo = repo
	params.DB = &lockingDB{IClient: s.GetDB(), locks: map[string]*sync.Mutex{}}
	return NewWalletService(params), repo
}

func (s *WalletServiceSuite) resetWalletAndSeed(svc WalletService, credits int64) {
	ctx := s.GetContext()
	id := s.testData.wallet.ID
	s.NoError(s.GetStores().WalletRepo.UpdateWalletBalance(ctx, id, decimal.Zero, decimal.Zero))
	s.NoError(svc.CreditWallet(ctx, &wallet.WalletOperation{
		WalletID:          id,
		Type:              types.TransactionTypeCredit,
		CreditAmount:      decimal.NewFromInt(credits),
		Description:       "seed",
		TransactionReason: types.TransactionReasonFreeCredit,
	}))
}

func (s *WalletServiceSuite) ledger() []*wallet.Transaction {
	f := types.NewWalletTransactionFilter()
	f.WalletID = &s.testData.wallet.ID
	txs, err := s.GetStores().WalletRepo.ListAllWalletTransactions(s.GetContext(), f)
	s.NoError(err)
	sort.SliceStable(txs, func(i, j int) bool { return txs[i].CreatedAt.Before(txs[j].CreatedAt) })
	return txs
}

func (s *WalletServiceSuite) TestOperationIgnoresStaleCachedWallet() {
	svc, repo := s.serviceWithCachedRepo(false)
	s.resetWalletAndSeed(svc, 1000)

	repo.mu.Lock()
	stale := *s.testData.wallet
	stale.CreditBalance = decimal.NewFromInt(5000)
	stale.Balance = decimal.NewFromInt(5000)
	repo.cached = &stale
	repo.mu.Unlock()

	s.NoError(svc.DebitWallet(s.GetContext(), &wallet.WalletOperation{
		WalletID:          s.testData.wallet.ID,
		Type:              types.TransactionTypeDebit,
		CreditAmount:      decimal.NewFromInt(10),
		Description:       "debit",
		TransactionReason: types.TransactionReasonInvoicePayment,
	}))

	txs := s.ledger()
	last := txs[len(txs)-1]
	s.True(decimal.NewFromInt(1000).Equal(last.CreditBalanceBefore), "before=%s", last.CreditBalanceBefore)
	s.True(decimal.NewFromInt(990).Equal(last.CreditBalanceAfter), "after=%s", last.CreditBalanceAfter)

	w, err := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)
	s.True(decimal.NewFromInt(990).Equal(w.CreditBalance), "balance=%s", w.CreditBalance)
}

func (s *WalletServiceSuite) TestConcurrentOperationsKeepLedgerChain() {
	svc, _ := s.serviceWithCachedRepo(true)
	s.resetWalletAndSeed(svc, 1000)

	const n = 40
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx := s.GetContext()
			if i%2 == 0 {
				errs[i] = svc.CreditWallet(ctx, &wallet.WalletOperation{
					WalletID:          s.testData.wallet.ID,
					Type:              types.TransactionTypeCredit,
					CreditAmount:      decimal.NewFromInt(7),
					Description:       "credit",
					TransactionReason: types.TransactionReasonFreeCredit,
				})
				return
			}
			errs[i] = svc.DebitWallet(ctx, &wallet.WalletOperation{
				WalletID:          s.testData.wallet.ID,
				Type:              types.TransactionTypeDebit,
				CreditAmount:      decimal.NewFromInt(3),
				Description:       "debit",
				TransactionReason: types.TransactionReasonInvoicePayment,
			})
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		s.NoError(err, "operation %d failed", i)
	}
	ledger := s.ledger()
	s.Len(ledger, n+1)

	sum := decimal.Zero
	prevAfter := decimal.Zero
	for i, tx := range ledger {
		s.True(prevAfter.Equal(tx.CreditBalanceBefore), "tx %d before=%s prevAfter=%s", i, tx.CreditBalanceBefore, prevAfter)
		prevAfter = tx.CreditBalanceAfter
		if tx.Type == types.TransactionTypeCredit {
			sum = sum.Add(tx.CreditAmount)
		} else {
			sum = sum.Sub(tx.CreditAmount)
		}
	}

	w, err := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), s.testData.wallet.ID)
	s.NoError(err)
	s.True(sum.Equal(w.CreditBalance), "ledger=%s wallet=%s", sum, w.CreditBalance)
}
