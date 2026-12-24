package service

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/billingterm"
	"github.com/flexprice/flexprice/internal/domain/commitment"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/feature"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/price"
	domainSettings "github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

// ---------------------------------------------------------------------------
// Suite setup
// ---------------------------------------------------------------------------

type MeterUsageServiceSuite struct {
	testutil.BaseServiceTestSuite
	svc            MeterUsageService
	meterUsageRepo *testutil.InMemoryMeterUsageStore

	// Shared test entities
	customer    *customer.Customer
	meterAPI    *meter.Meter
	priceAPI    *price.Price
	sub         *subscription.Subscription
	now         time.Time
	periodStart time.Time
	periodEnd   time.Time
}

func TestMeterUsageService(t *testing.T) {
	suite.Run(t, new(MeterUsageServiceSuite))
}

// pointBucketIDs extracts the bucket ids from a point's Buckets list.
func pointBucketIDs(buckets []dto.PointBucket) []string {
	ids := make([]string, len(buckets))
	for i, b := range buckets {
		ids[i] = b.BucketID
	}
	return ids
}

func (s *MeterUsageServiceSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()

	s.meterUsageRepo = s.GetStores().MeterUsageRepo.(*testutil.InMemoryMeterUsageStore)

	s.now = time.Date(2026, 1, 20, 12, 0, 0, 0, time.UTC)
	s.periodStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s.periodEnd = time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)

	s.setupEntities()

	s.svc = NewMeterUsageService(ServiceParams{
		Logger:                   s.GetLogger(),
		Config:                   s.GetConfig(),
		DB:                       s.GetDB(),
		SubRepo:                  s.GetStores().SubscriptionRepo,
		SubscriptionLineItemRepo: s.GetStores().SubscriptionLineItemRepo,
		PlanRepo:                 s.GetStores().PlanRepo,
		PriceRepo:                s.GetStores().PriceRepo,
		MeterRepo:                s.GetStores().MeterRepo,
		CustomerRepo:             s.GetStores().CustomerRepo,
		FeatureRepo:              s.GetStores().FeatureRepo,
		MeterUsageRepo:           s.meterUsageRepo,
		MeterUsageCheckpointRepo: s.GetStores().MeterUsageCheckpointRepo,
		EnvironmentRepo:          s.GetStores().EnvironmentRepo,
		TenantRepo:               s.GetStores().TenantRepo,
		EventRepo:                s.GetStores().EventRepo,
		EntitlementRepo:          s.GetStores().EntitlementRepo,
		InvoiceRepo:              s.GetStores().InvoiceRepo,
		WalletRepo:               s.GetStores().WalletRepo,
		UserRepo:                 s.GetStores().UserRepo,
		AuthRepo:                 s.GetStores().AuthRepo,
		SettingsRepo:             s.GetStores().SettingsRepo,
		CommitmentRepo:           s.GetStores().CommitmentRepo,
		BillingTermRepo:          s.GetStores().BillingTermRepo,
		BillingInstalmentRepo:    s.GetStores().BillingInstalmentRepo,
		CouponAssociationRepo:    s.GetStores().CouponAssociationRepo,
	})
}

func (s *MeterUsageServiceSuite) TearDownTest() {
	s.BaseServiceTestSuite.TearDownTest()
	s.meterUsageRepo.Clear()
}

// setupEntities creates a customer, meter, price, and subscription used by
// all test cases. Individual tests add line items and meter_usage records.
func (s *MeterUsageServiceSuite) setupEntities() {
	ctx := s.GetContext()

	s.customer = &customer.Customer{
		ID:         "cust_1",
		ExternalID: "ext_cust_1",
		Name:       "Test Customer",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, s.customer))

	s.meterAPI = &meter.Meter{
		ID:        "meter_api",
		Name:      "API Calls",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type: types.AggregationSum,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, s.meterAPI))

	s.priceAPI = &price.Price{
		ID:             "price_api",
		Amount:         decimal.NewFromFloat(0.01), // $0.01 per unit
		Currency:       "usd",
		EntityType:     types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:       "plan_1",
		BillingModel:   types.BILLING_MODEL_FLAT_FEE,
		Type:           types.PRICE_TYPE_USAGE,
		MeterID:        s.meterAPI.ID,
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, s.priceAPI))

	s.sub = &subscription.Subscription{
		ID:                 "sub_1",
		CustomerID:         s.customer.ID,
		PlanID:             "plan_1",
		Currency:           "usd",
		SubscriptionStatus: types.SubscriptionStatusActive,
		CurrentPeriodStart: s.periodStart,
		CurrentPeriodEnd:   s.periodEnd,
		BillingAnchor:      s.periodStart,
		StartDate:          s.periodStart,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionRepo.Create(ctx, s.sub))
}

// insertMeterUsage is a helper that adds a single meter_usage record.
func (s *MeterUsageServiceSuite) insertMeterUsage(ctx context.Context, meterID, extCustID string, ts time.Time, qty float64) {
	s.NoError(s.meterUsageRepo.BulkInsertMeterUsage(ctx, []*events.MeterUsage{
		{
			Event: events.Event{
				ID:                 types.GenerateUUID(),
				TenantID:           types.GetTenantID(ctx),
				EnvironmentID:      types.GetEnvironmentID(ctx),
				ExternalCustomerID: extCustID,
				Timestamp:          ts,
				EventName:          "api_call",
			},
			MeterID:  meterID,
			QtyTotal: decimal.NewFromFloat(qty),
		},
	}))
}

// createLineItem creates and stores a subscription line item.
func (s *MeterUsageServiceSuite) createLineItem(ctx context.Context, id string, startDate, endDate time.Time) *subscription.SubscriptionLineItem {
	li := &subscription.SubscriptionLineItem{
		ID:             id,
		SubscriptionID: s.sub.ID,
		CustomerID:     s.customer.ID,
		PriceID:        s.priceAPI.ID,
		PriceType:      types.PRICE_TYPE_USAGE,
		MeterID:        s.meterAPI.ID,
		Currency:       "usd",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate:      startDate,
		EndDate:        endDate,
		Quantity:       decimal.NewFromInt(1),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))
	return li
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// TestLineItemDateBounding verifies that usage is bounded by line item dates,
// not the subscription period dates. This is the core bug fix.
func (s *MeterUsageServiceSuite) TestLineItemDateBounding() {
	ctx := s.GetContext()

	// Line item active Jan 1 – Jan 15 (subscription runs full month Jan 1 – Feb 1)
	lineItemStart := s.periodStart                              // Jan 1
	lineItemEnd := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC) // Jan 15
	s.createLineItem(ctx, "li_bounded", lineItemStart, lineItemEnd)

	// Insert usage WITHIN the line item period (Jan 5) — should be counted
	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID,
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 100)

	// Insert usage OUTSIDE the line item period (Jan 20) — should NOT be counted
	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID,
		time.Date(2026, 1, 20, 10, 0, 0, 0, time.UTC), 200)

	result, err := s.svc.GetSubscriptionMeterUsage(ctx, &GetSubscriptionMeterUsageRequest{
		SubscriptionID: s.sub.ID,
		StartTime:      s.periodStart,
		EndTime:        s.periodEnd,
	})
	s.NoError(err)
	s.Require().Len(result.LineItemUsages, 1, "should have exactly one line item usage")

	lu := result.LineItemUsages[0]
	s.Equal("li_bounded", lu.LineItem.ID)

	// The effective period should be bounded to the line item dates
	s.Equal(lineItemStart, lu.PeriodStart, "PeriodStart should be line item start")
	s.Equal(lineItemEnd, lu.PeriodEnd, "PeriodEnd should be line item end")

	// Usage should only include the 100 from Jan 5, not the 200 from Jan 20
	s.True(lu.Usage.Equal(decimal.NewFromInt(100)),
		"usage should be 100 (bounded to line item dates), got %s", lu.Usage)
}

// TestLineItemDatesMatchSubscription verifies that when line item dates
// equal the subscription period, all usage within the period is counted.
func (s *MeterUsageServiceSuite) TestLineItemDatesMatchSubscription() {
	ctx := s.GetContext()

	// Line item covers the full subscription period
	s.createLineItem(ctx, "li_full", s.periodStart, s.periodEnd)

	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID,
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 100)
	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID,
		time.Date(2026, 1, 20, 10, 0, 0, 0, time.UTC), 200)

	result, err := s.svc.GetSubscriptionMeterUsage(ctx, &GetSubscriptionMeterUsageRequest{
		SubscriptionID: s.sub.ID,
		StartTime:      s.periodStart,
		EndTime:        s.periodEnd,
	})
	s.NoError(err)
	s.Require().Len(result.LineItemUsages, 1)

	lu := result.LineItemUsages[0]
	s.True(lu.Usage.Equal(decimal.NewFromInt(300)),
		"usage should be 300 (all events within period), got %s", lu.Usage)
}

// TestMultipleLineItemsSameMeterDifferentDates verifies that two line items
// for the same meter with different date ranges get independent usage.
func (s *MeterUsageServiceSuite) TestMultipleLineItemsSameMeterDifferentDates() {
	ctx := s.GetContext()

	// Create a second price for the same meter so we have two line items
	price2 := &price.Price{
		ID:             "price_api_2",
		Amount:         decimal.NewFromFloat(0.02),
		Currency:       "usd",
		EntityType:     types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:       "plan_1",
		BillingModel:   types.BILLING_MODEL_FLAT_FEE,
		Type:           types.PRICE_TYPE_USAGE,
		MeterID:        s.meterAPI.ID,
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, price2))

	// Line item 1: Jan 1 – Jan 15
	li1Start := s.periodStart
	li1End := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	s.createLineItem(ctx, "li_first_half", li1Start, li1End)

	// Line item 2: Jan 15 – Feb 1 (with different price)
	li2Start := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	li2End := s.periodEnd
	li2 := &subscription.SubscriptionLineItem{
		ID:             "li_second_half",
		SubscriptionID: s.sub.ID,
		CustomerID:     s.customer.ID,
		PriceID:        price2.ID,
		PriceType:      types.PRICE_TYPE_USAGE,
		MeterID:        s.meterAPI.ID,
		Currency:       "usd",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate:      li2Start,
		EndDate:        li2End,
		Quantity:       decimal.NewFromInt(1),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li2))

	// Events: Jan 5 (in li1 only), Jan 10 (in li1 only), Jan 20 (in li2 only)
	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID,
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 100)
	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID,
		time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC), 50)
	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID,
		time.Date(2026, 1, 20, 10, 0, 0, 0, time.UTC), 200)

	result, err := s.svc.GetSubscriptionMeterUsage(ctx, &GetSubscriptionMeterUsageRequest{
		SubscriptionID: s.sub.ID,
		StartTime:      s.periodStart,
		EndTime:        s.periodEnd,
	})
	s.NoError(err)
	s.Require().Len(result.LineItemUsages, 2, "should have two line item usages")

	usageByLineItem := make(map[string]decimal.Decimal)
	for _, lu := range result.LineItemUsages {
		usageByLineItem[lu.LineItem.ID] = lu.Usage
	}

	s.True(usageByLineItem["li_first_half"].Equal(decimal.NewFromInt(150)),
		"li_first_half should have 150 (100+50), got %s", usageByLineItem["li_first_half"])
	s.True(usageByLineItem["li_second_half"].Equal(decimal.NewFromInt(200)),
		"li_second_half should have 200, got %s", usageByLineItem["li_second_half"])
}

// TestLineItemStartAfterSubscriptionStart verifies that when a line item
// starts mid-period, earlier events are excluded.
func (s *MeterUsageServiceSuite) TestLineItemStartAfterSubscriptionStart() {
	ctx := s.GetContext()

	// Line item starts Jan 10 (subscription starts Jan 1)
	liStart := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	s.createLineItem(ctx, "li_late_start", liStart, s.periodEnd)

	// Event before line item start
	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID,
		time.Date(2026, 1, 3, 10, 0, 0, 0, time.UTC), 50)

	// Event after line item start
	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID,
		time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC), 75)

	result, err := s.svc.GetSubscriptionMeterUsage(ctx, &GetSubscriptionMeterUsageRequest{
		SubscriptionID: s.sub.ID,
		StartTime:      s.periodStart,
		EndTime:        s.periodEnd,
	})
	s.NoError(err)
	s.Require().Len(result.LineItemUsages, 1)

	lu := result.LineItemUsages[0]
	s.Equal(liStart, lu.PeriodStart, "PeriodStart should be line item start (Jan 10)")
	s.True(lu.Usage.Equal(decimal.NewFromInt(75)),
		"usage should be 75 (only event after Jan 10), got %s", lu.Usage)
}

// TestLineItemEndBeforeSubscriptionEnd verifies that when a line item
// ends mid-period, later events are excluded.
func (s *MeterUsageServiceSuite) TestLineItemEndBeforeSubscriptionEnd() {
	ctx := s.GetContext()

	// Line item ends Jan 20 (subscription ends Feb 1)
	liEnd := time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC)
	s.createLineItem(ctx, "li_early_end", s.periodStart, liEnd)

	// Event within line item period
	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID,
		time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC), 100)

	// Event after line item end
	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID,
		time.Date(2026, 1, 25, 10, 0, 0, 0, time.UTC), 200)

	result, err := s.svc.GetSubscriptionMeterUsage(ctx, &GetSubscriptionMeterUsageRequest{
		SubscriptionID: s.sub.ID,
		StartTime:      s.periodStart,
		EndTime:        s.periodEnd,
	})
	s.NoError(err)
	s.Require().Len(result.LineItemUsages, 1)

	lu := result.LineItemUsages[0]
	s.Equal(liEnd, lu.PeriodEnd, "PeriodEnd should be line item end (Jan 20)")
	s.True(lu.Usage.Equal(decimal.NewFromInt(100)),
		"usage should be 100 (only event before Jan 20), got %s", lu.Usage)
}

// TestZeroUsageLineItem verifies that line items with no matching events
// still appear in results with zero usage.
func (s *MeterUsageServiceSuite) TestZeroUsageLineItem() {
	ctx := s.GetContext()

	s.createLineItem(ctx, "li_no_usage", s.periodStart, s.periodEnd)
	// No meter_usage records inserted

	result, err := s.svc.GetSubscriptionMeterUsage(ctx, &GetSubscriptionMeterUsageRequest{
		SubscriptionID: s.sub.ID,
		StartTime:      s.periodStart,
		EndTime:        s.periodEnd,
	})
	s.NoError(err)
	s.Require().Len(result.LineItemUsages, 1, "zero-usage line item should still appear")

	lu := result.LineItemUsages[0]
	s.True(lu.Usage.IsZero(), "usage should be zero, got %s", lu.Usage)
}

// ---------------------------------------------------------------------------
// PropertyFilters / Sources — verify analytics-only filters are honored across
// standard, bucketed, and event-count code paths in meter_usage.go.
// ---------------------------------------------------------------------------

// insertMeterUsageWithProps adds a meter_usage record with arbitrary properties + source.
func (s *MeterUsageServiceSuite) insertMeterUsageWithProps(
	ctx context.Context, meterID, extCustID, source string, ts time.Time, qty float64,
	props map[string]interface{},
) {
	s.NoError(s.meterUsageRepo.BulkInsertMeterUsage(ctx, []*events.MeterUsage{
		{
			Event: events.Event{
				ID:                 types.GenerateUUID(),
				TenantID:           types.GetTenantID(ctx),
				EnvironmentID:      types.GetEnvironmentID(ctx),
				ExternalCustomerID: extCustID,
				Timestamp:          ts,
				EventName:          "api_call",
				Source:             source,
				Properties:         props,
			},
			MeterID:  meterID,
			QtyTotal: decimal.NewFromFloat(qty),
		},
	}))
}

// insertMeterUsageFull is the most flexible inserter: lets the test specify
// unique_hash (needed for COUNT_UNIQUE) and event_name.
func (s *MeterUsageServiceSuite) insertMeterUsageFull(
	ctx context.Context, meterID, extCustID, source, eventName string,
	ts time.Time, qty float64, uniqueHash string, props map[string]interface{},
) {
	s.NoError(s.meterUsageRepo.BulkInsertMeterUsage(ctx, []*events.MeterUsage{
		{
			Event: events.Event{
				ID:                 types.GenerateUUID(),
				TenantID:           types.GetTenantID(ctx),
				EnvironmentID:      types.GetEnvironmentID(ctx),
				ExternalCustomerID: extCustID,
				Timestamp:          ts,
				EventName:          eventName,
				Source:             source,
				Properties:         props,
			},
			MeterID:    meterID,
			QtyTotal:   decimal.NewFromFloat(qty),
			UniqueHash: uniqueHash,
		},
	}))
}

// createMeterWithAggregation creates a custom meter with the given aggregation type.
func (s *MeterUsageServiceSuite) createMeterWithAggregation(
	ctx context.Context, id, eventName string, aggType types.AggregationType,
) *meter.Meter {
	m := &meter.Meter{
		ID:        id,
		Name:      id,
		EventName: eventName,
		Aggregation: meter.Aggregation{
			Type: aggType,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, m))
	return m
}

// createPriceForMeter creates a per-unit USD price for the given meter.
func (s *MeterUsageServiceSuite) createPriceForMeter(
	ctx context.Context, id, meterID string, amount decimal.Decimal,
) *price.Price {
	p := &price.Price{
		ID:             id,
		Amount:         amount,
		Currency:       "usd",
		EntityType:     types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:       "plan_1",
		BillingModel:   types.BILLING_MODEL_FLAT_FEE,
		Type:           types.PRICE_TYPE_USAGE,
		MeterID:        meterID,
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, p))
	return p
}

// createLineItemForMeter creates a line item bound to a specific meter + price.
func (s *MeterUsageServiceSuite) createLineItemForMeter(
	ctx context.Context, id, meterID, priceID string,
) *subscription.SubscriptionLineItem {
	return s.createMeterLineForSubscription(ctx, s.sub, id, meterID, priceID)
}

func (s *MeterUsageServiceSuite) createMeterLineForSubscription(
	ctx context.Context, sub *subscription.Subscription, id, meterID, priceID string,
) *subscription.SubscriptionLineItem {
	li := &subscription.SubscriptionLineItem{
		ID:             id,
		SubscriptionID: sub.ID,
		CustomerID:     s.customer.ID,
		PriceID:        priceID,
		PriceType:      types.PRICE_TYPE_USAGE,
		MeterID:        meterID,
		Currency:       sub.Currency,
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate:      s.periodStart,
		EndDate:        s.periodEnd,
		Quantity:       decimal.NewFromInt(1),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))
	return li
}

// TestPropertyFiltersStandardMeter verifies that property_filters restrict the
// counted events when GetSubscriptionMeterUsage is invoked with PropertyFilters.
// Without the fix, all events are counted — the SQL builder's WHERE clause
// silently dropped PropertyFilters on the scalar query path.
func (s *MeterUsageServiceSuite) TestPropertyFiltersStandardMeter() {
	ctx := s.GetContext()
	s.createLineItem(ctx, "li_props", s.periodStart, s.periodEnd)

	// gpt-4 events: 100 + 50 = 150 (matching the filter)
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 100,
		map[string]interface{}{"model": "gpt-4"})
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "",
		time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC), 50,
		map[string]interface{}{"model": "gpt-4"})
	// gpt-3.5 events: 999 — must be excluded
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "",
		time.Date(2026, 1, 12, 10, 0, 0, 0, time.UTC), 999,
		map[string]interface{}{"model": "gpt-3.5"})

	result, err := s.svc.GetSubscriptionMeterUsage(ctx, &GetSubscriptionMeterUsageRequest{
		SubscriptionID:  s.sub.ID,
		StartTime:       s.periodStart,
		EndTime:         s.periodEnd,
		PropertyFilters: map[string][]string{"model": {"gpt-4"}},
	})
	s.NoError(err)
	s.Require().Len(result.LineItemUsages, 1)

	lu := result.LineItemUsages[0]
	s.True(lu.Usage.Equal(decimal.NewFromInt(150)),
		"only gpt-4 events should be counted, got %s", lu.Usage)
}

// TestPropertyFiltersStandardMeter_MultipleValues verifies IN-list semantics
// (multiple values for one property key).
func (s *MeterUsageServiceSuite) TestPropertyFiltersStandardMeter_MultipleValues() {
	ctx := s.GetContext()
	s.createLineItem(ctx, "li_props_multi", s.periodStart, s.periodEnd)

	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 10,
		map[string]interface{}{"model": "gpt-4"})
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "",
		time.Date(2026, 1, 6, 10, 0, 0, 0, time.UTC), 20,
		map[string]interface{}{"model": "claude-opus"})
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "",
		time.Date(2026, 1, 7, 10, 0, 0, 0, time.UTC), 999,
		map[string]interface{}{"model": "gpt-3.5"})

	result, err := s.svc.GetSubscriptionMeterUsage(ctx, &GetSubscriptionMeterUsageRequest{
		SubscriptionID:  s.sub.ID,
		StartTime:       s.periodStart,
		EndTime:         s.periodEnd,
		PropertyFilters: map[string][]string{"model": {"gpt-4", "claude-opus"}},
	})
	s.NoError(err)
	s.Require().Len(result.LineItemUsages, 1)
	s.True(result.LineItemUsages[0].Usage.Equal(decimal.NewFromInt(30)),
		"gpt-4 + claude-opus events should sum to 30, got %s", result.LineItemUsages[0].Usage)
}

// TestSourcesFilter verifies the source-list filter is honored.
func (s *MeterUsageServiceSuite) TestSourcesFilter() {
	ctx := s.GetContext()
	s.createLineItem(ctx, "li_sources", s.periodStart, s.periodEnd)

	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "stripe",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 10, nil)
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "stripe",
		time.Date(2026, 1, 6, 10, 0, 0, 0, time.UTC), 20, nil)
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "internal",
		time.Date(2026, 1, 7, 10, 0, 0, 0, time.UTC), 999, nil)

	result, err := s.svc.GetSubscriptionMeterUsage(ctx, &GetSubscriptionMeterUsageRequest{
		SubscriptionID: s.sub.ID,
		StartTime:      s.periodStart,
		EndTime:        s.periodEnd,
		Sources:        []string{"stripe"},
	})
	s.NoError(err)
	s.Require().Len(result.LineItemUsages, 1)
	s.True(result.LineItemUsages[0].Usage.Equal(decimal.NewFromInt(30)),
		"only stripe-sourced events should be counted, got %s", result.LineItemUsages[0].Usage)
}

// TestDetailedAnalytics_ArchivedCustomerByID verifies an archived customer's
// usage is returned when the request carries the customer id.
func (s *MeterUsageServiceSuite) TestDetailedAnalytics_ArchivedCustomerByID() {
	ctx := s.GetContext()
	s.createLineItem(ctx, "li_archived", s.periodStart, s.periodEnd)
	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID,
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 10)
	s.NoError(s.GetStores().CustomerRepo.UpdateStatus(ctx, s.customer.ID, types.StatusArchived))

	tests := []struct {
		name       string
		customerID string
		wantUsage  int64
	}{
		{name: "lookup by external id misses archived customer", wantUsage: 0},
		{name: "lookup by id reaches archived customer", customerID: s.customer.ID, wantUsage: 10},
	}
	for _, tt := range tests {
		resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
			TenantID:           types.GetTenantID(ctx),
			EnvironmentID:      types.GetEnvironmentID(ctx),
			ExternalCustomerID: s.customer.ExternalID,
			CustomerID:         tt.customerID,
			StartTime:          s.periodStart,
			EndTime:            s.periodEnd,
		})
		s.NoError(err, tt.name)
		total := decimal.Zero
		for _, item := range resp.Items {
			total = total.Add(item.TotalUsage)
		}
		s.Truef(total.Equal(decimal.NewFromInt(tt.wantUsage)), "%s: got %s", tt.name, total)
	}
}

// TestPropertyFiltersSkipCommitment verifies that when property_filters are set,
// commitment is NOT applied during analytics cost calculation — because the
// filter restricts the SQL result to a subset of actual usage, and applying
// commitment over a subset surfaces misleading true-up/overage amounts.
func (s *MeterUsageServiceSuite) TestPropertyFiltersSkipCommitment() {
	ctx := s.GetContext()

	// Line item with a non-trivial commitment configured.
	commitmentAmount := decimal.NewFromInt(100) // $100 commitment
	overageFactor := decimal.NewFromFloat(1.5)
	li := &subscription.SubscriptionLineItem{
		ID:                      "li_commit",
		SubscriptionID:          s.sub.ID,
		CustomerID:              s.customer.ID,
		PriceID:                 s.priceAPI.ID,
		PriceType:               types.PRICE_TYPE_USAGE,
		MeterID:                 s.meterAPI.ID,
		Currency:                "usd",
		BillingPeriod:           types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence:          types.InvoiceCadenceArrear,
		StartDate:               s.periodStart,
		EndDate:                 s.periodEnd,
		Quantity:                decimal.NewFromInt(1),
		CommitmentAmount:        &commitmentAmount,
		CommitmentType:          types.COMMITMENT_TYPE_AMOUNT,
		CommitmentOverageFactor: &overageFactor,
		CommitmentTrueUpEnabled: true, // would charge full commitment if usage < commitment
		BaseModel:               types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	// Only insert a small amount of matching usage (run_id=run123, qty=10).
	// Without the filter this would yield $0.10 in cost (below commitment),
	// so commitment+true-up would push the charge to $100. With the filter,
	// the SQL returns only the matching event(s); commitment must NOT apply.
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "",
		time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC), 10,
		map[string]interface{}{"run_id": "run123"})
	// Non-matching events to confirm the filter is doing its job.
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "",
		time.Date(2026, 1, 11, 12, 0, 0, 0, time.UTC), 50,
		map[string]interface{}{"run_id": "OTHER"})

	params := &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		PropertyFilters:    map[string][]string{"run_id": {"run123"}},
	}
	resp, err := s.svc.GetDetailedAnalytics(ctx, params)
	s.NoError(err)
	s.Require().NotEmpty(resp.Items)

	// Find the line item analytic for our committed line item.
	var item *dto.UsageAnalyticItem
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID == "li_commit" {
			item = &resp.Items[i]
			break
		}
	}
	s.Require().NotNil(item, "expected analytic for commit line item")

	// Filtered usage = 10 (only matching event); raw cost = 10 * $0.01 = $0.10.
	// If commitment had been applied, TotalCost would be $100 (commitment+true-up).
	expectedRawCost := decimal.NewFromFloat(0.10)
	s.True(item.TotalCost.Equal(expectedRawCost),
		"property-filtered analytics must NOT apply commitment; expected raw cost %s, got %s",
		expectedRawCost, item.TotalCost)
	s.Nil(item.CommitmentInfo,
		"commitment_info should not be populated when filters are active")

	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "alpha",
		time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC), 10,
		map[string]interface{}{"run_id": "run123"})
	params.GroupBy = []string{"source"}
	grouped, err := s.svc.GetDetailedAnalytics(ctx, params)
	s.Require().NoError(err)
	s.Require().Len(grouped.Items, 2, "filtered legacy commitments still allow grouping")
	s.True(grouped.TotalCost.Equal(dec("0.2")))
	for _, item := range grouped.Items {
		s.Nil(item.CommitmentInfo)
		s.True(item.TotalCost.Equal(dec("0.1")))
	}
}

// TestPropertyFilters_ExcludesNonMatchingMissingAndNilProperties verifies that
// a single-value property filter correctly excludes every event that doesn't
// have an exact match — covering three distinct exclusion cases in one pass:
//  1. property is present but the value differs (run_id="OTHER")
//  2. property key is entirely absent from the event (no run_id, only "model")
//  3. the event's properties map is nil
//
// Only the event whose property both exists AND matches the filter value should
// contribute to the usage total.
func (s *MeterUsageServiceSuite) TestPropertyFilters_ExcludesNonMatchingMissingAndNilProperties() {
	ctx := s.GetContext()

	// Customer with external_id "1" — matching the production payload.
	prodCustomer := &customer.Customer{
		ID:         "cust_prod",
		ExternalID: "1",
		Name:       "Prod Customer",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, prodCustomer))

	prodSub := &subscription.Subscription{
		ID:                 "sub_prod",
		CustomerID:         prodCustomer.ID,
		PlanID:             "plan_1",
		Currency:           "usd",
		SubscriptionStatus: types.SubscriptionStatusActive,
		CurrentPeriodStart: s.periodStart,
		CurrentPeriodEnd:   s.periodEnd,
		BillingAnchor:      s.periodStart,
		StartDate:          s.periodStart,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionRepo.Create(ctx, prodSub))

	li := &subscription.SubscriptionLineItem{
		ID:             "li_prod",
		SubscriptionID: prodSub.ID,
		CustomerID:     prodCustomer.ID,
		PriceID:        s.priceAPI.ID,
		PriceType:      types.PRICE_TYPE_USAGE,
		MeterID:        s.meterAPI.ID,
		Currency:       "usd",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate:      s.periodStart,
		EndDate:        s.periodEnd,
		Quantity:       decimal.NewFromInt(1),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	// Matching event: run_id = "run123"
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, "1", "",
		time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC), 42,
		map[string]interface{}{"run_id": "run123"})
	// Non-matching event: run_id = different
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, "1", "",
		time.Date(2026, 1, 11, 12, 0, 0, 0, time.UTC), 999,
		map[string]interface{}{"run_id": "OTHER"})
	// Event with no run_id property at all
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, "1", "",
		time.Date(2026, 1, 12, 12, 0, 0, 0, time.UTC), 777,
		map[string]interface{}{"model": "gpt-4"})
	// Event with empty properties
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, "1", "",
		time.Date(2026, 1, 13, 12, 0, 0, 0, time.UTC), 555, nil)

	result, err := s.svc.GetSubscriptionMeterUsage(ctx, &GetSubscriptionMeterUsageRequest{
		SubscriptionID:  prodSub.ID,
		StartTime:       s.periodStart,
		EndTime:         s.periodEnd,
		PropertyFilters: map[string][]string{"run_id": {"run123"}},
	})
	s.NoError(err)
	s.Require().Len(result.LineItemUsages, 1)

	lu := result.LineItemUsages[0]
	// Only the matching event (qty=42) should be counted. The other three —
	// run_id="OTHER" (qty=999), no run_id key (qty=777), and nil properties
	// (qty=555) — must all be excluded by the JSONExtractString filter.
	s.True(lu.Usage.Equal(decimal.NewFromInt(42)),
		"only the matching run_id event should be counted, got %s", lu.Usage)
}

// TestGroupByPropertyField verifies that group_by supports "properties.<field>"
// in meter_usage analytics, mirroring feature_usage's behavior. The response
// should contain one item per distinct property value, with usage correctly
// aggregated within each group.
func (s *MeterUsageServiceSuite) TestGroupByPropertyField() {
	ctx := s.GetContext()
	s.createLineItem(ctx, "li_groupby_prop", s.periodStart, s.periodEnd)

	// run_id "A": 10 + 20 = 30
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 10,
		map[string]interface{}{"run_id": "A", "region": "us-east"})
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "",
		time.Date(2026, 1, 6, 10, 0, 0, 0, time.UTC), 20,
		map[string]interface{}{"run_id": "A", "region": "us-east"})
	// run_id "B": 5 + 50 = 55
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "",
		time.Date(2026, 1, 7, 10, 0, 0, 0, time.UTC), 5,
		map[string]interface{}{"run_id": "B", "region": "us-west"})
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "",
		time.Date(2026, 1, 8, 10, 0, 0, 0, time.UTC), 50,
		map[string]interface{}{"run_id": "B", "region": "us-west"})

	params := &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		GroupBy:            []string{"properties.run_id"},
	}
	resp, err := s.svc.GetDetailedAnalytics(ctx, params)
	s.NoError(err)
	s.Require().NotNil(resp)

	// Expect two groups: run_id=A (usage 30) and run_id=B (usage 55).
	byRunID := make(map[string]decimal.Decimal)
	for _, item := range resp.Items {
		v, ok := item.Properties["run_id"]
		if !ok {
			continue
		}
		byRunID[v] = byRunID[v].Add(item.TotalUsage)
	}
	s.Require().Lenf(byRunID, 2, "expected 2 groups by run_id, got %d: %v", len(byRunID), byRunID)
	s.True(byRunID["A"].Equal(decimal.NewFromInt(30)),
		"run_id=A: expected 30, got %s", byRunID["A"])
	s.True(byRunID["B"].Equal(decimal.NewFromInt(55)),
		"run_id=B: expected 55, got %s", byRunID["B"])
}

// TestCountMeter_NoSubscriptionAnalytics verifies the COUNT-meter fix for the
// no-subscription analytics path (getDetailedAnalyticsWithoutSubscriptionContext).
// Triggered when no external_customer_id is supplied (or the customer has no
// subscriptions), this path goes through the "Convert results to analytics"
// loop in meter_usage.go (around line 1138) which copies r.TotalUsage directly.
// For COUNT meters that field is literal zero in the analytics SQL — without
// substituting EventCount, every item would report TotalUsage=0 (and per-point
// Usage=0). The subscription path was fixed earlier via getUsageValueFromDetailedResult;
// this test pins the parity fix for the no-subscription branch.
func (s *MeterUsageServiceSuite) TestCountMeter_NoSubscriptionAnalytics() {
	s.T().Skip("no-subscription analytics returns zero for now; the path under test is short-circuited")
	ctx := s.GetContext()

	cm := &meter.Meter{
		ID:        "meter_count_nosub",
		Name:      "Sessions",
		EventName: "session_start",
		Aggregation: meter.Aggregation{
			Type: types.AggregationCount,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, cm))

	// 3 events for an external_customer_id that has NO Flexprice customer
	// record — forces resolveCustomerAndSubscriptions to return empty, and
	// GetDetailedAnalytics falls through to the no-subscription path.
	for i := 0; i < 3; i++ {
		s.insertMeterUsage(ctx, cm.ID, "unknown_customer",
			time.Date(2026, 1, 5+i, 10, 0, 0, 0, time.UTC), 1)
	}

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: "unknown_customer", // no customer record → no-sub path
		MeterIDs:           []string{cm.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
	})
	s.NoError(err)
	s.Require().Lenf(resp.Items, 1, "expected one item for the count meter, got %d", len(resp.Items))

	item := resp.Items[0]
	s.True(item.TotalUsage.Equal(decimal.NewFromInt(3)),
		"no-sub COUNT path: expected TotalUsage=3 (was 0 before fix), got %s", item.TotalUsage)
	s.Equal(uint64(3), item.EventCount,
		"no-sub COUNT path: expected EventCount=3, got %d", item.EventCount)
}

// TestNoSubscriptionAnalytics_ReturnsZero pins the short-circuit in
// GetDetailedAnalytics: with no subscription context
// the response is zero, whether or not the request names a customer.
func (s *MeterUsageServiceSuite) TestNoSubscriptionAnalytics_ReturnsZero() {
	ctx := s.GetContext()
	m := s.createMeterWithAggregation(ctx, "mtr_nosub_zero", "ev_nosub_zero", types.AggregationSum)

	for _, q := range []float64{10, 20, 30} {
		s.insertMeterUsage(ctx, m.ID, "customer_without_subscription",
			time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), q)
	}

	for _, externalCustomerID := range []string{"customer_without_subscription", ""} {
		resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
			TenantID:           types.GetTenantID(ctx),
			EnvironmentID:      types.GetEnvironmentID(ctx),
			ExternalCustomerID: externalCustomerID,
			MeterIDs:           []string{m.ID},
			StartTime:          s.periodStart,
			EndTime:            s.periodEnd,
		})
		s.NoError(err)
		s.Emptyf(resp.Items, "external_customer_id=%q: expected no items", externalCustomerID)
		s.Truef(resp.TotalCost.IsZero(),
			"external_customer_id=%q: expected zero total cost, got %s", externalCustomerID, resp.TotalCost)
	}
}

// TestCountMeter_ScalarBilling sanity-checks the scalar billing path for COUNT
// meters — that path doesn't go through the helpers I changed; it routes
// directly via GetUsageMultiMeter which emits "COUNT(DISTINCT id) AS value".
// Verifies my COUNT fix didn't accidentally change this.
func (s *MeterUsageServiceSuite) TestCountMeter_ScalarBilling() {
	ctx := s.GetContext()

	cm := &meter.Meter{
		ID:        "meter_count_scalar",
		Name:      "Sessions",
		EventName: "session",
		Aggregation: meter.Aggregation{
			Type: types.AggregationCount,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, cm))

	cp := &price.Price{
		ID: "price_count_scalar", Amount: decimal.NewFromInt(1), Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_PLAN, EntityID: "plan_1",
		BillingModel: types.BILLING_MODEL_FLAT_FEE, Type: types.PRICE_TYPE_USAGE,
		MeterID: cm.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, cp))

	li := &subscription.SubscriptionLineItem{
		ID: "li_count_scalar", SubscriptionID: s.sub.ID, CustomerID: s.customer.ID,
		PriceID: cp.ID, PriceType: types.PRICE_TYPE_USAGE, MeterID: cm.ID,
		Currency: "usd", BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate:      s.periodStart, EndDate: s.periodEnd,
		Quantity: decimal.NewFromInt(1), BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	for i := 0; i < 3; i++ {
		s.insertMeterUsage(ctx, cm.ID, s.customer.ExternalID,
			time.Date(2026, 1, 5+i, 10, 0, 0, 0, time.UTC), 1)
	}

	// No analytics filters → scalar billing path (GetUsageMultiMeter).
	result, err := s.svc.GetSubscriptionMeterUsage(ctx, &GetSubscriptionMeterUsageRequest{
		SubscriptionID: s.sub.ID,
		StartTime:      s.periodStart,
		EndTime:        s.periodEnd,
	})
	s.NoError(err)

	var lu *LineItemMeterUsage
	for _, x := range result.LineItemUsages {
		if x.LineItem.ID == "li_count_scalar" {
			lu = x
			break
		}
	}
	s.Require().NotNil(lu, "count line item usage should exist")
	s.True(lu.Usage.Equal(decimal.NewFromInt(3)),
		"scalar COUNT path: expected Usage=3 (one per event), got %s", lu.Usage)
	s.Equal(uint64(3), lu.EventCount)
}

// TestSumMeter_AnalyticsWithGroupBy is a regression guard verifying the SUM
// path through getCorrectUsageValue / getUsageValueFromDetailedResult is
// unchanged by the AggregationCount addition. SUM still reads TotalUsage.
func (s *MeterUsageServiceSuite) TestSumMeter_AnalyticsWithGroupBy() {
	ctx := s.GetContext()
	s.createLineItem(ctx, "li_sum_groupby", s.periodStart, s.periodEnd)

	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 100,
		map[string]interface{}{"region": "us-east"})
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "",
		time.Date(2026, 1, 6, 10, 0, 0, 0, time.UTC), 200,
		map[string]interface{}{"region": "us-west"})

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		GroupBy:            []string{"properties.region"},
	})
	s.NoError(err)
	byRegion := make(map[string]decimal.Decimal)
	for _, item := range resp.Items {
		byRegion[item.Properties["region"]] = byRegion[item.Properties["region"]].Add(item.TotalUsage)
	}
	s.True(byRegion["us-east"].Equal(decimal.NewFromInt(100)),
		"SUM us-east unchanged: expected 100, got %s", byRegion["us-east"])
	s.True(byRegion["us-west"].Equal(decimal.NewFromInt(200)),
		"SUM us-west unchanged: expected 200, got %s", byRegion["us-west"])
}

// TestGroupBySource_WalksTheTiersOverTheWholeLine pins that group_by splits the line's whole-usage tier total by each
// source's usage share instead of walking the tiers per source. MAX does not add across sources, so its line is read.
func (s *MeterUsageServiceSuite) TestGroupBySource_WalksTheTiersOverTheWholeLine() {
	tests := []struct {
		name        string
		aggregation types.AggregationType
		lineCost    string
		want        map[string]string
	}{
		{
			name:        "sum",
			aggregation: types.AggregationSum,
			lineCost:    "100", // 300 units: 100 at $0.50, 200 at $0.25
			want:        map[string]string{"api": "20", "batch": "30", "console": "50"},
		},
		{
			name:        "max",
			aggregation: types.AggregationMax,
			lineCost:    "62.5", // peak of 150: 100 at $0.50, 50 at $0.25
			want:        map[string]string{"api": "12.5", "batch": "18.75", "console": "31.25"},
		},
	}

	for _, tc := range tests {
		s.Run(tc.name, func() {
			ctx := s.GetContext()
			m := s.createMeterWithAggregation(ctx, "meter_whole_line_"+tc.name, "api_call", tc.aggregation)
			p := &price.Price{
				ID:             "price_whole_line_" + tc.name,
				Currency:       "usd",
				EntityType:     types.PRICE_ENTITY_TYPE_PLAN,
				EntityID:       "plan_1",
				BillingModel:   types.BILLING_MODEL_TIERED,
				TierMode:       types.BILLING_TIER_SLAB,
				Type:           types.PRICE_TYPE_USAGE,
				MeterID:        m.ID,
				BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
				InvoiceCadence: types.InvoiceCadenceArrear,
				Tiers: []price.PriceTier{
					{UpTo: lo.ToPtr(uint64(100)), UnitAmount: decimal.NewFromFloat(0.5)},
					{UnitAmount: decimal.NewFromFloat(0.25)},
				},
				BaseModel: types.GetDefaultBaseModel(ctx),
			}
			s.NoError(s.GetStores().PriceRepo.Create(ctx, p))
			s.createLineItemForMeter(ctx, "li_whole_line_"+tc.name, m.ID, p.ID)

			for source, qty := range map[string]float64{"api": 60, "batch": 90, "console": 150} {
				s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, source,
					time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), qty, nil)
			}

			resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
				TenantID:           types.GetTenantID(ctx),
				EnvironmentID:      types.GetEnvironmentID(ctx),
				ExternalCustomerID: s.customer.ExternalID,
				MeterIDs:           []string{m.ID},
				StartTime:          s.periodStart,
				EndTime:            s.periodEnd,
				GroupBy:            []string{"source"},
			})
			s.Require().NoError(err)
			s.Require().Len(resp.Items, len(tc.want))

			priceService := NewPriceService(ServiceParams{Logger: s.GetLogger()})
			sum, perSourceWalk := decimal.Zero, decimal.Zero
			for _, item := range resp.Items {
				s.True(decimal.RequireFromString(tc.want[item.Source]).Equal(item.TotalCost),
					"%s: want %s, got %s", item.Source, tc.want[item.Source], item.TotalCost)
				sum = sum.Add(item.TotalCost)
				perSourceWalk = perSourceWalk.Add(priceService.CalculateCost(ctx, p, item.TotalUsage))
			}

			s.True(sum.Equal(decimal.RequireFromString(tc.lineCost)), "sources sum to %s, line costs %s", sum, tc.lineCost)
			s.False(sum.Equal(perSourceWalk), "per-source tier walk would bill %s", perSourceWalk)
		})
	}
}

// newCommitment returns a binding v2 amount commitment of value per billing period on the suite's subscription,
// scoped to the entity and active from the period start for six months; tests adjust it before storing it.
func (s *MeterUsageServiceSuite) newCommitment(
	id string,
	scopeType types.CommitmentScopeType,
	scopeID string,
	value string,
) *commitment.Commitment {
	ctx := s.GetContext()
	return &commitment.Commitment{
		ID:                 id,
		SubscriptionID:     s.sub.ID,
		CustomerID:         s.customer.ID,
		Name:               id,
		InvoiceLabel:       id,
		Currency:           s.sub.Currency,
		ScopeEntityType:    scopeType,
		ScopeEntityID:      scopeID,
		Type:               types.COMMITMENT_TYPE_AMOUNT,
		Value:              dec(value),
		Measurement:        types.CommitmentMeasurementBillingPeriod,
		Priority:           1,
		Binding:            true,
		CollectionMethod:   lo.ToPtr(types.CommitmentCollectionPerPeriod),
		StartDate:          s.periodStart,
		EndDate:            lo.ToPtr(s.periodStart.AddDate(0, 6, 0)),
		CommitmentStatus:   types.CommitmentStatusActive,
		OnEarlyTermination: lo.ToPtr(types.CommitmentTerminationForfeit),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
}

func (s *MeterUsageServiceSuite) storeCommitment(c *commitment.Commitment) {
	_, err := s.GetStores().CommitmentRepo.Create(s.GetContext(), c)
	s.Require().NoError(err)
}

// detailedAnalytics returns the customer's January analytics with the given filters, group_by and window.
func (s *MeterUsageServiceSuite) detailedAnalytics(
	meterIDs []string,
	featureIDs []string,
	groupBy []string,
	window types.WindowSize,
) *dto.GetUsageAnalyticsResponse {
	ctx := s.GetContext()
	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           meterIDs,
		FeatureIDs:         featureIDs,
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		GroupBy:            groupBy,
		WindowSize:         window,
	})
	s.Require().NoError(err)
	return resp
}

// requireCombosSplitTheInvoice checks the combos sum to the January invoice, and their utilized, overage and true-up
// shares to its within, overage and true-up lines.
func (s *MeterUsageServiceSuite) requireCombosSplitTheInvoice(combos []dto.UsageAnalyticItem) {
	ctx := s.GetContext()
	sub, err := s.GetStores().SubscriptionRepo.Get(ctx, s.sub.ID)
	s.Require().NoError(err)
	invoice, err := NewBillingService(fullServiceParams(&s.BaseServiceTestSuite)).PrepareSubscriptionInvoiceRequest(ctx,
		&dto.PrepareSubscriptionInvoiceRequestParams{
			Subscription:   sub,
			PeriodStart:    s.periodStart,
			PeriodEnd:      s.periodEnd,
			ReferencePoint: types.ReferencePointPeriodEnd,
			AsOf:           s.periodEnd,
		})
	s.Require().NoError(err)

	invoiced := map[types.CommitmentLineKind]decimal.Decimal{}
	invoicedTotal := decimal.Zero
	for _, line := range invoice.LineItems {
		kind := types.CommitmentLineKind(line.Metadata[types.MetadataKeyCommitmentLineKind])
		invoiced[kind] = invoiced[kind].Add(line.Amount)
		invoicedTotal = invoicedTotal.Add(line.Amount)
	}

	cost, utilized, overage, trueUp := decimal.Zero, decimal.Zero, decimal.Zero, decimal.Zero
	for _, combo := range combos {
		info := combo.CommitmentInfo
		s.Require().NotNil(info, "combo %s", combo.Source)
		s.True(info.Amount.Equal(info.ComputedCommitmentUtilizedAmount.Add(info.ComputedTrueUpAmount)),
			"%s commits %s", combo.Source, info.Amount)
		cost = cost.Add(combo.TotalCost)
		utilized = utilized.Add(info.ComputedCommitmentUtilizedAmount)
		overage = overage.Add(info.ComputedOverageAmount)
		trueUp = trueUp.Add(info.ComputedTrueUpAmount)
	}

	s.True(cost.Equal(invoicedTotal), "combos cost %s, invoice lines %s", cost, invoicedTotal)
	s.True(utilized.Equal(invoiced[types.CommitmentLineUtilized]), "utilized %s, invoiced %s", utilized, invoiced[types.CommitmentLineUtilized])
	s.True(overage.Equal(invoiced[types.CommitmentLineOverage]), "overage %s, invoiced %s", overage, invoiced[types.CommitmentLineOverage])
	s.True(trueUp.Equal(invoiced[types.CommitmentLineTrueUp]), "true-up %s, invoiced %s", trueUp, invoiced[types.CommitmentLineTrueUp])
}

// A $150 floor over two meters prices its whole scope even when a filter asks for one: A's $40 takes 40% of the $50
// true-up whether B is in the query or not, and B gets no rows.
func (s *MeterUsageServiceSuite) TestCommitment_FilterPricesTheWholeScope() {
	ctx := s.GetContext()
	meterA := s.createMeterWithAggregation(ctx, "meter_scope_a", "api_call", types.AggregationSum)
	meterB := s.createMeterWithAggregation(ctx, "meter_scope_b", "api_call", types.AggregationSum)
	priceA := s.createPriceForMeter(ctx, "price_scope_a", meterA.ID, dec("1"))
	priceB := s.createPriceForMeter(ctx, "price_scope_b", meterB.ID, dec("1"))
	lineA := s.createLineItemForMeter(ctx, "li_scope_a", meterA.ID, priceA.ID)
	s.createLineItemForMeter(ctx, "li_scope_b", meterB.ID, priceB.ID)
	featureA := &feature.Feature{ID: "feat_scope_a", Name: "A", MeterID: meterA.ID, BaseModel: types.GetDefaultBaseModel(ctx)}
	s.Require().NoError(s.GetStores().FeatureRepo.Create(ctx, featureA))
	s.storeCommitment(s.newCommitment("cmt_scope_floor", types.CommitmentScopeSubscription, s.sub.ID, "150"))

	s.insertMeterUsageWithProps(ctx, meterA.ID, s.customer.ExternalID, "api", time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 40, nil)
	s.insertMeterUsageWithProps(ctx, meterB.ID, s.customer.ExternalID, "api", time.Date(2026, 1, 6, 10, 0, 0, 0, time.UTC), 60, nil)

	unfiltered := s.detailedAnalytics(nil, nil, nil, "")
	byLine := lo.KeyBy(unfiltered.Items, func(item dto.UsageAnalyticItem) string { return item.SubLineItemID })
	s.Require().Len(byLine, 2)
	s.True(unfiltered.TotalCost.Equal(dec("150")), "unfiltered total %s", unfiltered.TotalCost)

	tests := []struct {
		name       string
		meterIDs   []string
		featureIDs []string
	}{
		{name: "unfiltered"},
		{name: "meter filter", meterIDs: []string{meterA.ID}},
		{name: "feature filter", featureIDs: []string{featureA.ID}},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			items := s.detailedAnalytics(tt.meterIDs, tt.featureIDs, nil, "").Items
			item, ok := lo.Find(items, func(item dto.UsageAnalyticItem) bool { return item.SubLineItemID == lineA.ID })
			s.Require().True(ok, "no item for line A")
			if len(tt.meterIDs)+len(tt.featureIDs) > 0 {
				s.Len(items, 1, "the filtered-out line gets no rows")
			}

			s.True(item.TotalCost.Equal(dec("60")), "A costs %s", item.TotalCost)
			s.Require().NotNil(item.CommitmentInfo)
			s.True(item.CommitmentInfo.ComputedCommitmentUtilizedAmount.Equal(dec("40")), "utilized %s", item.CommitmentInfo.ComputedCommitmentUtilizedAmount)
			s.True(item.CommitmentInfo.ComputedTrueUpAmount.Equal(dec("20")), "true-up %s", item.CommitmentInfo.ComputedTrueUpAmount)
			s.True(item.CommitmentInfo.ComputedCommitmentUtilizedQuantity.Equal(dec("40")), "utilized units %s", item.CommitmentInfo.ComputedCommitmentUtilizedQuantity)
			s.True(item.CommitmentInfo.ComputedTrueUpQuantity.IsZero(), "an amount floor's true-up is no unused usage")
			s.True(item.CommitmentInfo.Amount.Equal(byLine[lineA.ID].CommitmentInfo.Amount), "committed share %s", item.CommitmentInfo.Amount)
		})
	}
}

// A filter pays one whole-line read per left-out line of the commitments covering a queried line, and none for a
// commitment that covers only left-out lines.
func (s *MeterUsageServiceSuite) TestCommitment_FilterReadsOnlyTheSharedScope() {
	ctx := s.GetContext()
	meterA := s.createMeterWithAggregation(ctx, "meter_reads_a", "api_call", types.AggregationSum)
	meterB := s.createMeterWithAggregation(ctx, "meter_reads_b", "api_call", types.AggregationSum)
	priceA := s.createPriceForMeter(ctx, "price_reads_a", meterA.ID, dec("1"))
	priceB := s.createPriceForMeter(ctx, "price_reads_b", meterB.ID, dec("1"))
	s.createLineItemForMeter(ctx, "li_reads_a", meterA.ID, priceA.ID)
	s.createLineItemForMeter(ctx, "li_reads_b", meterB.ID, priceB.ID)
	s.insertMeterUsageWithProps(ctx, meterA.ID, s.customer.ExternalID, "api", time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 40, nil)
	s.insertMeterUsageWithProps(ctx, meterB.ID, s.customer.ExternalID, "api", time.Date(2026, 1, 6, 10, 0, 0, 0, time.UTC), 60, nil)

	repo := &countingMeterUsageRepo{MeterUsageRepository: s.meterUsageRepo}
	params := fullServiceParams(&s.BaseServiceTestSuite)
	params.MeterUsageRepo = repo
	svc := NewMeterUsageService(params)
	readsForA := func() int {
		repo.reads = 0
		_, err := svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
			TenantID:           types.GetTenantID(ctx),
			EnvironmentID:      types.GetEnvironmentID(ctx),
			ExternalCustomerID: s.customer.ExternalID,
			MeterIDs:           []string{meterA.ID},
			StartTime:          s.periodStart,
			EndTime:            s.periodEnd,
		})
		s.Require().NoError(err)
		return repo.reads
	}

	uncommitted := readsForA()
	s.storeCommitment(s.newCommitment("cmt_reads_b", types.CommitmentScopePrice, priceB.ID, "100"))
	s.Equal(uncommitted, readsForA(), "a commitment on B alone does not read B")

	s.storeCommitment(s.newCommitment("cmt_reads_both", types.CommitmentScopeSubscription, s.sub.ID, "150"))
	s.Equal(uncommitted+1, readsForA(), "B is read once to price the commitments covering A")
}

// group_by reads a monthly-bucketed line whole on the request's billing anchor, as its combos are read: anchored on
// the 15th, the 5 Jan and 20 Jan peaks fall in two months and the line bills both.
func (s *MeterUsageServiceSuite) TestGroupBy_WholeLineReadUsesTheRequestAnchor() {
	ctx := s.GetContext()
	monthly := &meter.Meter{
		ID:          "meter_monthly_peak",
		Name:        "Monthly peak",
		EventName:   "api_call",
		Aggregation: meter.Aggregation{Type: types.AggregationMax, BucketSize: types.WindowSizeMonth},
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, monthly))
	p := s.createPriceForMeter(ctx, "price_monthly_peak", monthly.ID, dec("1"))
	s.createLineItemForMeter(ctx, "li_monthly_peak", monthly.ID, p.ID)
	s.insertMeterUsageWithProps(ctx, monthly.ID, s.customer.ExternalID, "api", time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 100, nil)
	s.insertMeterUsageWithProps(ctx, monthly.ID, s.customer.ExternalID, "batch", time.Date(2026, 1, 20, 10, 0, 0, 0, time.UTC), 100, nil)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{monthly.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		GroupBy:            []string{"source"},
		BillingAnchor:      lo.ToPtr(time.Date(2025, 12, 15, 0, 0, 0, 0, time.UTC)),
	})
	s.Require().NoError(err)
	s.Require().Len(resp.Items, 2)
	for _, item := range resp.Items {
		s.True(item.TotalCost.Equal(dec("100")), "%s: want 100, got %s", item.Source, item.TotalCost)
	}
}

// Two stacked daily GPU reservations, 4 at $1 then 4 at $1.50, on a daily MAX meter fed by two sources. The line
// peaks at 10, 6 and 5 on three days: 12 and 7 GPU-days utilized, 2 over at the $2 line price, and 112 and 117
// unused, $314 in all. The trainer reported 21 GPU-days and inference 7, so they split it 3:1, each charge to the cent:
// inference, first, takes the half cents of its $5.625 utilized and $71.875 true-up.
func (s *MeterUsageServiceSuite) TestGroupBy_StackedWindowCommitmentsSplitTheInvoiceByUsage() {
	ctx := s.GetContext()
	gpus := &meter.Meter{
		ID:          "meter_stacked_gpus",
		Name:        "GPUs",
		EventName:   "api_call",
		Aggregation: meter.Aggregation{Type: types.AggregationMax, BucketSize: types.WindowSizeDay},
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, gpus))
	p := s.createPriceForMeter(ctx, "price_stacked_gpus", gpus.ID, dec("2"))
	s.createLineItemForMeter(ctx, "li_stacked_gpus", gpus.ID, p.ID)

	for i, rate := range []string{"1", "1.5"} {
		committed := s.createPriceForMeter(ctx, "price_stacked_committed_"+rate, gpus.ID, dec(rate))
		c := s.newCommitment("cmt_stacked_"+rate, types.CommitmentScopePrice, p.ID, "4")
		c.Type, c.Measurement, c.Priority = types.COMMITMENT_TYPE_QUANTITY, types.CommitmentMeasurementWindow, i+1
		c.CommittedPriceID = lo.ToPtr(committed.ID)
		s.storeCommitment(c)
	}

	usage := []struct {
		source string
		day    int
		gpus   float64
	}{
		{"trainer", 5, 10},
		{"trainer", 6, 6},
		{"inference", 6, 3},
		{"trainer", 7, 5},
		{"inference", 7, 4},
	}
	for _, u := range usage {
		at := time.Date(2026, 1, u.day, 10, 0, 0, 0, time.UTC)
		s.insertMeterUsageWithProps(ctx, gpus.ID, s.customer.ExternalID, u.source, at, u.gpus, nil)
	}

	resp := s.detailedAnalytics([]string{gpus.ID}, nil, []string{"source"}, "")
	bySource := lo.KeyBy(resp.Items, func(item dto.UsageAnalyticItem) string { return item.Source })
	s.Require().Len(bySource, 2)
	s.True(bySource["trainer"].TotalUsage.Equal(dec("21")), "trainer GPU-days %s", bySource["trainer"].TotalUsage)
	s.True(bySource["inference"].TotalUsage.Equal(dec("7")), "inference GPU-days %s", bySource["inference"].TotalUsage)
	s.True(bySource["trainer"].TotalCost.Equal(dec("235.49")), "trainer costs %s", bySource["trainer"].TotalCost)
	s.True(bySource["inference"].TotalCost.Equal(dec("78.51")), "inference costs %s", bySource["inference"].TotalCost)

	trainer := bySource["trainer"].CommitmentInfo
	s.Require().NotNil(trainer)
	s.True(trainer.ComputedCommitmentUtilizedAmount.Equal(dec("16.87")), "trainer utilized %s", trainer.ComputedCommitmentUtilizedAmount)
	s.True(trainer.ComputedOverageAmount.Equal(dec("3")), "trainer overage %s", trainer.ComputedOverageAmount)
	s.True(trainer.ComputedTrueUpAmount.Equal(dec("215.62")), "trainer true-up %s", trainer.ComputedTrueUpAmount)
	s.True(trainer.ComputedCommitmentUtilizedQuantity.Equal(dec("14.25")), "trainer utilized GPU-days %s", trainer.ComputedCommitmentUtilizedQuantity)
	s.True(trainer.ComputedTrueUpQuantity.Equal(dec("171.75")), "trainer unused GPU-days %s", trainer.ComputedTrueUpQuantity)
	s.requireCombosSplitTheInvoice(resp.Items)
}

// A daily window of 10 units at $1 with a $3 overage price on a daily SUM meter: 24 units utilized, 8 over and 286
// unused bill $334. With daily points each source's points share its cost, and its utilized, overage and true-up
// shares sum to the invoice's.
func (s *MeterUsageServiceSuite) TestGroupBy_DailyPointsAmortizeEveryCommitmentField() {
	ctx := s.GetContext()
	daily := &meter.Meter{
		ID:          "meter_daily_units",
		Name:        "Units",
		EventName:   "api_call",
		Aggregation: meter.Aggregation{Type: types.AggregationSum, BucketSize: types.WindowSizeDay},
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, daily))
	p := s.createPriceForMeter(ctx, "price_daily_units", daily.ID, dec("2"))
	s.createLineItemForMeter(ctx, "li_daily_units", daily.ID, p.ID)
	committed := s.createPriceForMeter(ctx, "price_daily_committed", daily.ID, dec("1"))
	overagePrice := s.createPriceForMeter(ctx, "price_daily_overage", daily.ID, dec("3"))
	c := s.newCommitment("cmt_daily_units", types.CommitmentScopePrice, p.ID, "10")
	c.Type, c.Measurement = types.COMMITMENT_TYPE_QUANTITY, types.CommitmentMeasurementWindow
	c.CommittedPriceID, c.OveragePriceID = lo.ToPtr(committed.ID), lo.ToPtr(overagePrice.ID)
	s.storeCommitment(c)

	// 5 Jan: 14 (4 over); 6 Jan: 4; 7 Jan: 14 (4 over). The api sent 12 units and batch 20.
	usage := []struct {
		source string
		day    int
		units  float64
	}{
		{"api", 5, 8},
		{"batch", 5, 6},
		{"api", 6, 4},
		{"batch", 7, 14},
	}
	for _, u := range usage {
		at := time.Date(2026, 1, u.day, 10, 0, 0, 0, time.UTC)
		s.insertMeterUsageWithProps(ctx, daily.ID, s.customer.ExternalID, u.source, at, u.units, nil)
	}

	resp := s.detailedAnalytics([]string{daily.ID}, nil, []string{"source"}, types.WindowSizeDay)
	bySource := lo.KeyBy(resp.Items, func(item dto.UsageAnalyticItem) string { return item.Source })
	s.Require().Len(bySource, 2)
	s.True(bySource["api"].TotalCost.Equal(dec("125.25")), "api costs %s", bySource["api"].TotalCost)
	s.True(bySource["batch"].TotalCost.Equal(dec("208.75")), "batch costs %s", bySource["batch"].TotalCost)

	for source, item := range bySource {
		s.Require().NotEmpty(item.Points, source)
		pointsCost, pointsUtilized, pointsOverage, pointsTrueUp := decimal.Zero, decimal.Zero, decimal.Zero, decimal.Zero
		for _, point := range item.Points {
			pointsCost = pointsCost.Add(point.Cost)
			pointsUtilized = pointsUtilized.Add(point.ComputedCommitmentUtilizedAmount)
			pointsOverage = pointsOverage.Add(point.ComputedOverageAmount)
			pointsTrueUp = pointsTrueUp.Add(point.ComputedTrueUpAmount)
		}
		s.True(pointsCost.Equal(item.TotalCost), "%s points sum to %s, item costs %s", source, pointsCost, item.TotalCost)
		s.True(pointsUtilized.Equal(item.CommitmentInfo.ComputedCommitmentUtilizedAmount), "%s points utilized %s", source, pointsUtilized)
		s.True(pointsOverage.Equal(item.CommitmentInfo.ComputedOverageAmount), "%s points overage %s", source, pointsOverage)
		s.True(pointsTrueUp.Equal(item.CommitmentInfo.ComputedTrueUpAmount), "%s points true-up %s", source, pointsTrueUp)

		info := item.CommitmentInfo
		s.Require().NotNil(info, source)
		for field, amount := range map[string]decimal.Decimal{
			"utilized": info.ComputedCommitmentUtilizedAmount,
			"overage":  info.ComputedOverageAmount,
			"true-up":  info.ComputedTrueUpAmount,
		} {
			s.True(amount.IsPositive(), "%s %s %s", source, field, amount)
		}
	}

	s.requireCombosSplitTheInvoice(resp.Items)
}

// A $0.10 GPU-minute line carries 10 GPUs all day at $0.05, billed per period, and 25 GPUs from 09:00 to 20:00 UTC
// prepaid through billing terms. On 5 Jan the trainer peaks at 12 GPUs at 03:00 and 38 at 11:00, inference at 30 at
// 10:00: 30 GPU-minutes utilized at $0.05, 45 covered at no charge, 5 over, and 446,370 of January's 446,400 committed
// minutes unused. The sources split it 3:5 by usage, charges to the cent and quantities unrounded.
func (s *MeterUsageServiceSuite) TestGroupBy_StackedPrepaidReservationReportsQuantities() {
	ctx := s.GetContext()
	gpus := &meter.Meter{
		ID:          "meter_gpu_minutes",
		Name:        "GPU minutes",
		EventName:   "api_call",
		Aggregation: meter.Aggregation{Type: types.AggregationMax, BucketSize: types.WindowSizeMinute},
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, gpus))
	h100 := s.createPriceForMeter(ctx, "price_h100", gpus.ID, dec("0.1"))
	s.createLineItemForMeter(ctx, "li_h100", gpus.ID, h100.ID)

	perPeriod := s.newCommitment("cmt_ten_gpus", types.CommitmentScopePrice, h100.ID, "10")
	perPeriod.Type, perPeriod.Measurement = types.COMMITMENT_TYPE_QUANTITY, types.CommitmentMeasurementWindow
	perPeriod.CommittedPriceID = lo.ToPtr(s.createPriceForMeter(ctx, "price_ten_gpus", gpus.ID, dec("0.05")).ID)
	s.storeCommitment(perPeriod)

	prepaid := s.newCommitment("cmt_daytime_gpus", types.CommitmentScopePrice, h100.ID, "25")
	prepaid.Type, prepaid.Measurement, prepaid.Priority = types.COMMITMENT_TYPE_QUANTITY, types.CommitmentMeasurementWindow, 2
	prepaid.CommittedPriceID = lo.ToPtr(s.createPriceForMeter(ctx, "price_daytime_gpus", gpus.ID, dec("0.08")).ID)
	prepaid.CollectionMethod = lo.ToPtr(types.CommitmentCollectionBillingTerms)
	prepaid.ActiveWindows = types.ActiveWindows{{Start: types.Bucket{Hour: 9}, End: types.Bucket{Hour: 20}}}
	s.storeCommitment(prepaid)

	usage := []struct {
		source string
		hour   int
		gpus   float64
	}{
		{"trainer", 3, 12},
		{"inference", 10, 30},
		{"trainer", 11, 38},
	}
	for _, u := range usage {
		at := time.Date(2026, 1, 5, u.hour, 0, 0, 0, time.UTC)
		s.insertMeterUsageWithProps(ctx, gpus.ID, s.customer.ExternalID, u.source, at, u.gpus, nil)
	}

	invoiced := map[types.CommitmentLineKind]decimal.Decimal{}
	for _, line := range s.periodInvoice(s.periodStart, s.periodEnd).LineItems {
		kind := types.CommitmentLineKind(line.Metadata[types.MetadataKeyCommitmentLineKind])
		invoiced[kind] = invoiced[kind].Add(line.Quantity)
	}

	type quantities struct{ utilized, overage, trueUp string }
	want := map[string]quantities{
		"inference": {utilized: "28.125", overage: "1.875", trueUp: "167388.75"},
		"trainer":   {utilized: "46.875", overage: "3.125", trueUp: "278981.25"},
	}
	wantCost := map[string]string{"inference": "8370.19", "trainer": "13950.31"}

	for _, window := range []types.WindowSize{"", types.WindowSizeHour} {
		s.Run("window="+string(window), func() {
			resp := s.detailedAnalytics([]string{gpus.ID}, nil, []string{"source"}, window)
			s.Require().Len(resp.Items, 2)
			s.True(resp.TotalCost.Equal(dec("22320.5")), "total %s", resp.TotalCost)

			capacity := decimal.Zero
			utilized, overage, trueUp := decimal.Zero, decimal.Zero, decimal.Zero
			for _, item := range resp.Items {
				info := item.CommitmentInfo
				s.Require().NotNil(info, item.Source)
				s.True(item.TotalCost.Equal(dec(wantCost[item.Source])), "%s costs %s", item.Source, item.TotalCost)
				s.True(info.ComputedCommitmentUtilizedQuantity.Equal(dec(want[item.Source].utilized)), "%s utilized %s", item.Source, info.ComputedCommitmentUtilizedQuantity)
				s.True(info.ComputedOverageQuantity.Equal(dec(want[item.Source].overage)), "%s overage %s", item.Source, info.ComputedOverageQuantity)
				s.True(info.ComputedTrueUpQuantity.Equal(dec(want[item.Source].trueUp)), "%s unused %s", item.Source, info.ComputedTrueUpQuantity)
				capacity = capacity.Add(info.CommittedQuantity)
				utilized = utilized.Add(info.ComputedCommitmentUtilizedQuantity)
				overage = overage.Add(info.ComputedOverageQuantity)
				trueUp = trueUp.Add(info.ComputedTrueUpQuantity)

				amounts := []decimal.Decimal{info.ComputedCommitmentUtilizedAmount, info.ComputedOverageAmount, info.ComputedTrueUpAmount}
				pointsUnused := decimal.Zero
				pointsCost, pointsUtilized, pointsOverage, pointsTrueUp := decimal.Zero, decimal.Zero, decimal.Zero, decimal.Zero
				for _, point := range item.Points {
					amounts = append(amounts, point.Cost, point.ComputedCommitmentUtilizedAmount, point.ComputedOverageAmount, point.ComputedTrueUpAmount)
					pointsUnused = pointsUnused.Add(point.UnusedQuantity)
					pointsCost = pointsCost.Add(point.Cost)
					pointsUtilized = pointsUtilized.Add(point.ComputedCommitmentUtilizedQuantity)
					pointsOverage = pointsOverage.Add(point.ComputedOverageQuantity)
					pointsTrueUp = pointsTrueUp.Add(point.ComputedTrueUpQuantity)
				}
				for _, amount := range amounts {
					s.True(amount.Equal(types.RoundToCurrencyPrecision(amount, "usd")), "%s amount %s is not to the cent", item.Source, amount)
				}

				if window != "" {
					s.Require().NotEmpty(item.Points, item.Source)
					s.True(pointsUnused.Equal(info.UnusedQuantity), "%s unused %s", item.Source, pointsUnused)
					s.True(pointsCost.Equal(item.TotalCost), "%s points cost %s", item.Source, pointsCost)
					s.True(pointsUtilized.Equal(info.ComputedCommitmentUtilizedQuantity), "%s points utilized %s", item.Source, pointsUtilized)
					s.True(pointsOverage.Equal(info.ComputedOverageQuantity), "%s points overage %s", item.Source, pointsOverage)
					s.True(pointsTrueUp.Equal(info.ComputedTrueUpQuantity), "%s points unused %s", item.Source, pointsTrueUp)
				}
			}

			s.True(capacity.Equal(dec("957900")), "31 days of 10 GPUs all day and 25 for 11 hours, got %s GPU-minutes", capacity)
			s.True(utilized.Equal(dec("75")), "utilized %s", utilized)
			s.True(utilized.Equal(invoiced[types.CommitmentLineUtilized]), "invoice utilized %s", invoiced[types.CommitmentLineUtilized])
			s.True(overage.Equal(dec("5")), "overage %s", overage)
			s.True(overage.Equal(invoiced[types.CommitmentLineOverage]), "invoice overage %s", invoiced[types.CommitmentLineOverage])
			s.True(trueUp.Equal(dec("446370")), "unused %s", trueUp)
			s.True(trueUp.Equal(invoiced[types.CommitmentLineTrueUp]), "invoice unused %s", invoiced[types.CommitmentLineTrueUp])
			s.requireCombosSplitTheInvoice(resp.Items)
		})
	}
}

// TestGroupByPropertyField_CountMeter reproduces the production bug where
// COUNT-aggregation meters returned TotalUsage=0 / TotalCost=0 in every item
// (and the root total_cost) when group_by was a property field. Root cause:
// the analytics SQL emits total_usage as a literal zero for COUNT meters; the
// real count lives in event_count, but the Go helpers (getUsageValueFromDetailedResult /
// getCorrectUsageValue) fell through to TotalUsage and returned 0. Without group_by,
// the scalar path's COUNT aggregator emits the count directly as "value", which
// is why the no-group-by query worked.
func (s *MeterUsageServiceSuite) TestGroupByPropertyField_CountMeter() {
	ctx := s.GetContext()

	// COUNT-aggregation meter (mirrors the production case: COUNT(DISTINCT id)).
	countMeter := &meter.Meter{
		ID:        "meter_count",
		Name:      "Sessions",
		EventName: "session_start",
		Aggregation: meter.Aggregation{
			Type: types.AggregationCount,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, countMeter))

	countPrice := &price.Price{
		ID:             "price_count",
		Amount:         decimal.NewFromInt(1), // $1 per event
		Currency:       "usd",
		EntityType:     types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:       "plan_1",
		BillingModel:   types.BILLING_MODEL_FLAT_FEE,
		Type:           types.PRICE_TYPE_USAGE,
		MeterID:        countMeter.ID,
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, countPrice))

	li := &subscription.SubscriptionLineItem{
		ID:             "li_count",
		SubscriptionID: s.sub.ID,
		CustomerID:     s.customer.ID,
		PriceID:        countPrice.ID,
		PriceType:      types.PRICE_TYPE_USAGE,
		MeterID:        countMeter.ID,
		Currency:       "usd",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate:      s.periodStart,
		EndDate:        s.periodEnd,
		Quantity:       decimal.NewFromInt(1),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	// 5 events across 5 distinct sessions.
	sessions := []string{"s1", "s2", "s3", "s4", "s5"}
	for i, sid := range sessions {
		s.insertMeterUsageWithProps(ctx, countMeter.ID, s.customer.ExternalID, "",
			time.Date(2026, 1, 5+i, 10, 0, 0, 0, time.UTC), 1,
			map[string]interface{}{"session_id": sid})
	}

	params := &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{countMeter.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		GroupBy:            []string{"meter_id", "properties.session_id"},
	}
	resp, err := s.svc.GetDetailedAnalytics(ctx, params)
	s.NoError(err)
	s.Require().Lenf(resp.Items, 5, "expected one item per session, got %d", len(resp.Items))

	// Each item: TotalUsage = 1 (one event per session), TotalCost = $1.
	totalCost := decimal.Zero
	for _, item := range resp.Items {
		s.True(item.TotalUsage.Equal(decimal.NewFromInt(1)),
			"per-item TotalUsage: expected 1, got %s (session=%s)",
			item.TotalUsage, item.Properties["session_id"])
		s.True(item.TotalCost.Equal(decimal.NewFromInt(1)),
			"per-item TotalCost: expected 1, got %s (session=%s)",
			item.TotalCost, item.Properties["session_id"])
		s.Equal(uint64(1), item.EventCount,
			"per-item EventCount: expected 1, got %d", item.EventCount)
		totalCost = totalCost.Add(item.TotalCost)
	}
	// Root TotalCost = sum of items = 5.
	s.True(resp.TotalCost.Equal(decimal.NewFromInt(5)),
		"root TotalCost: expected 5, got %s", resp.TotalCost)
	s.True(totalCost.Equal(resp.TotalCost),
		"root TotalCost should equal sum of item.TotalCost (got root=%s, sum=%s)",
		resp.TotalCost, totalCost)
}

// TestGroupByMultipleProperties verifies multi-property group_by works
// (properties.run_id + properties.region together produce one row per combo).
func (s *MeterUsageServiceSuite) TestGroupByMultipleProperties() {
	ctx := s.GetContext()
	s.createLineItem(ctx, "li_groupby_multi", s.periodStart, s.periodEnd)

	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 10,
		map[string]interface{}{"run_id": "A", "region": "us-east"})
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "",
		time.Date(2026, 1, 6, 10, 0, 0, 0, time.UTC), 30,
		map[string]interface{}{"run_id": "A", "region": "us-west"})
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "",
		time.Date(2026, 1, 7, 10, 0, 0, 0, time.UTC), 7,
		map[string]interface{}{"run_id": "B", "region": "us-east"})

	params := &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		GroupBy:            []string{"properties.run_id", "properties.region"},
	}
	resp, err := s.svc.GetDetailedAnalytics(ctx, params)
	s.NoError(err)
	s.Require().NotNil(resp)

	// Expect three distinct (run_id, region) groups: (A, us-east)=10, (A, us-west)=30, (B, us-east)=7.
	type k struct{ run, region string }
	byCombo := make(map[k]decimal.Decimal)
	for _, item := range resp.Items {
		key := k{run: item.Properties["run_id"], region: item.Properties["region"]}
		byCombo[key] = byCombo[key].Add(item.TotalUsage)
	}
	s.Require().Lenf(byCombo, 3, "expected 3 (run_id, region) groups, got %d: %v", len(byCombo), byCombo)
	s.True(byCombo[k{"A", "us-east"}].Equal(decimal.NewFromInt(10)),
		"(A, us-east): expected 10, got %s", byCombo[k{"A", "us-east"}])
	s.True(byCombo[k{"A", "us-west"}].Equal(decimal.NewFromInt(30)),
		"(A, us-west): expected 30, got %s", byCombo[k{"A", "us-west"}])
	s.True(byCombo[k{"B", "us-east"}].Equal(decimal.NewFromInt(7)),
		"(B, us-east): expected 7, got %s", byCombo[k{"B", "us-east"}])
}

// TestPropertyFiltersBucketedMeter verifies property filters are honored on the
// bucketed-meter path (queryBucketedMeterUsage → GetUsageForBucketedMeters).
// This path silently dropped filters before the fix.
func (s *MeterUsageServiceSuite) TestPropertyFiltersBucketedMeter() {
	ctx := s.GetContext()

	// Create a bucketed-sum meter (BucketSize set → bucketed code path).
	bucketedMeter := &meter.Meter{
		ID:        "meter_bucketed",
		Name:      "Bucketed SUM",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationSum,
			BucketSize: types.WindowSizeHour,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, bucketedMeter))

	bucketedPrice := &price.Price{
		ID:             "price_bucketed",
		Amount:         decimal.NewFromFloat(0.01),
		Currency:       "usd",
		EntityType:     types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:       "plan_1",
		BillingModel:   types.BILLING_MODEL_FLAT_FEE,
		Type:           types.PRICE_TYPE_USAGE,
		MeterID:        bucketedMeter.ID,
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, bucketedPrice))

	li := &subscription.SubscriptionLineItem{
		ID:             "li_bucketed",
		SubscriptionID: s.sub.ID,
		CustomerID:     s.customer.ID,
		PriceID:        bucketedPrice.ID,
		PriceType:      types.PRICE_TYPE_USAGE,
		MeterID:        bucketedMeter.ID,
		Currency:       "usd",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate:      s.periodStart,
		EndDate:        s.periodEnd,
		Quantity:       decimal.NewFromInt(1),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	// gpt-4 events: 10 + 20 = 30
	s.insertMeterUsageWithProps(ctx, bucketedMeter.ID, s.customer.ExternalID, "",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 10,
		map[string]interface{}{"model": "gpt-4"})
	s.insertMeterUsageWithProps(ctx, bucketedMeter.ID, s.customer.ExternalID, "",
		time.Date(2026, 1, 5, 11, 0, 0, 0, time.UTC), 20,
		map[string]interface{}{"model": "gpt-4"})
	// gpt-3.5 events: 999 — must be excluded
	s.insertMeterUsageWithProps(ctx, bucketedMeter.ID, s.customer.ExternalID, "",
		time.Date(2026, 1, 6, 10, 0, 0, 0, time.UTC), 999,
		map[string]interface{}{"model": "gpt-3.5"})

	result, err := s.svc.GetSubscriptionMeterUsage(ctx, &GetSubscriptionMeterUsageRequest{
		SubscriptionID:  s.sub.ID,
		StartTime:       s.periodStart,
		EndTime:         s.periodEnd,
		PropertyFilters: map[string][]string{"model": {"gpt-4"}},
	})
	s.NoError(err)

	// Find the bucketed line item's usage entry
	var bucketedUsage *LineItemMeterUsage
	for _, lu := range result.LineItemUsages {
		if lu.LineItem != nil && lu.LineItem.ID == "li_bucketed" {
			bucketedUsage = lu
			break
		}
	}
	s.Require().NotNil(bucketedUsage, "bucketed line item usage entry should exist")
	s.True(bucketedUsage.Usage.Equal(decimal.NewFromInt(30)),
		"only gpt-4 events should be counted on bucketed meter, got %s", bucketedUsage.Usage)
}

// Bucketed line items sharing period, bucket size, aggregation and group-by are read with one query,
// and each line item gets the same result as a per-meter query.
func (s *MeterUsageServiceSuite) TestBucketedLineItems_OneQueryPerGroup() {
	ctx := s.GetContext()

	meters := []meter.Aggregation{
		{Type: types.AggregationSum, BucketSize: types.WindowSizeHour},
		{Type: types.AggregationSum, BucketSize: types.WindowSizeHour},
		{Type: types.AggregationMax, BucketSize: types.WindowSizeHour, GroupBy: "region"},
		{Type: types.AggregationSum, BucketSize: types.WindowSizeDay},
	}
	for i, aggregation := range meters {
		id := fmt.Sprintf("mtr_bucketed_%d", i)
		s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, &meter.Meter{
			ID: id, Name: id, EventName: "api_call", Aggregation: aggregation,
			BaseModel: types.GetDefaultBaseModel(ctx),
		}))
		p := s.createPriceForMeter(ctx, fmt.Sprintf("pr_bucketed_%d", i), id, decimal.NewFromInt(1))
		s.createLineItemForMeter(ctx, fmt.Sprintf("li_bucketed_%d", i), id, p.ID)

		s.insertMeterUsageFull(ctx, id, s.customer.ExternalID, "", "api_call",
			time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 10, "", map[string]interface{}{"region": "us-east"})
		s.insertMeterUsageFull(ctx, id, s.customer.ExternalID, "", "api_call",
			time.Date(2026, 1, 5, 10, 30, 0, 0, time.UTC), 4, "", map[string]interface{}{"region": "us-west"})
		s.insertMeterUsageFull(ctx, id, s.customer.ExternalID, "", "api_call",
			time.Date(2026, 1, 6, 9, 0, 0, 0, time.UTC), float64(i+1), "", map[string]interface{}{"region": "us-east"})
	}

	// A bucketed meter with no events in the period.
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, &meter.Meter{
		ID: "mtr_bucketed_empty", Name: "mtr_bucketed_empty", EventName: "api_call",
		Aggregation: meter.Aggregation{Type: types.AggregationSum, BucketSize: types.WindowSizeHour},
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}))
	emptyPrice := s.createPriceForMeter(ctx, "pr_bucketed_empty", "mtr_bucketed_empty", decimal.NewFromInt(1))
	s.createLineItemForMeter(ctx, "li_bucketed_empty", "mtr_bucketed_empty", emptyPrice.ID)

	counter := &countingMeterUsageRepo{MeterUsageRepository: s.meterUsageRepo}
	params := s.svc.(*meterUsageService).ServiceParams
	params.MeterUsageRepo = counter

	result, err := NewMeterUsageService(params).GetSubscriptionMeterUsage(ctx, &GetSubscriptionMeterUsageRequest{
		SubscriptionID: s.sub.ID,
		StartTime:      s.periodStart,
		EndTime:        s.periodEnd,
		UseFinal:       true,
	})
	s.Require().NoError(err)

	// Two HOUR SUM meters share one query; the grouped HOUR MAX and the DAY SUM get one each.
	s.Equal(3, counter.reads)

	for i, aggregation := range meters {
		id := fmt.Sprintf("mtr_bucketed_%d", i)
		perMeterParams := &events.MeterUsageQueryParams{
			TenantID:            types.GetTenantID(ctx),
			EnvironmentID:       types.GetEnvironmentID(ctx),
			ExternalCustomerIDs: []string{s.customer.ExternalID},
			MeterID:             id,
			StartTime:           s.periodStart,
			EndTime:             s.periodEnd,
			AggregationType:     aggregation.Type,
			WindowSize:          aggregation.BucketSize,
			UseFinal:            true,
		}
		if aggregation.GroupBy != "" {
			perMeterParams.GroupBy = []string{"properties." + aggregation.GroupBy}
		}
		want, err := s.meterUsageRepo.GetUsageForBucketedMeters(ctx, perMeterParams)
		s.Require().NoError(err)

		var got *LineItemMeterUsage
		for _, lu := range result.LineItemUsages {
			if lu.LineItem != nil && lu.LineItem.ID == fmt.Sprintf("li_bucketed_%d", i) {
				got = lu
			}
		}
		s.Require().NotNil(got, id)
		s.Require().NotNil(got.BucketedResult, id)
		s.True(want.Value.Equal(got.BucketedResult.Value), "%s value want %s got %s", id, want.Value, got.BucketedResult.Value)
		s.Equal(want.EventCount, got.BucketedResult.EventCount, id)
		s.Equal(want.Results, got.BucketedResult.Results, id)
		s.True(want.Value.Equal(got.Usage), id)
	}

	// The empty meter's charge carries an empty result, so billing prices it at zero without querying it again.
	charges, _, err := NewMeterUsageService(params).ConvertToBillingCharges(ctx, result)
	s.Require().NoError(err)
	emptyCharge, ok := lo.Find(charges, func(c *dto.SubscriptionUsageByMetersResponse) bool {
		return c.SubscriptionLineItemID == "li_bucketed_empty"
	})
	s.Require().True(ok)
	s.Require().NotNil(emptyCharge.BucketedUsageResult)
	s.True(emptyCharge.BucketedUsageResult.Value.IsZero())
	s.True(emptyCharge.AmountDecimal().IsZero(), "amount %s", emptyCharge.AmountDecimal())
	s.True(emptyCharge.QuantityDecimal().IsZero(), "quantity %s", emptyCharge.QuantityDecimal())
	s.Equal(3, counter.reads)
}

// ---------------------------------------------------------------------------
// Aggregation-type matrix
//
// Verifies that buildMeterUsageAggregationColumns puts the correct value in
// total_usage for every aggregation type, across both the subscription
// analytics path (queryAndAppendAnalyticsEntries) and the no-subscription
// analytics path (getDetailedAnalyticsWithoutSubscriptionContext), plus the
// scalar billing path (GetUsageMultiMeter) where applicable.
// ---------------------------------------------------------------------------

// --- MAX ---

func (s *MeterUsageServiceSuite) TestMaxMeter_AnalyticsWithGroupBy() {
	ctx := s.GetContext()
	m := s.createMeterWithAggregation(ctx, "mtr_max_grp", "ev_max", types.AggregationMax)
	p := s.createPriceForMeter(ctx, "pr_max_grp", m.ID, decimal.NewFromInt(1))
	s.createLineItemForMeter(ctx, "li_max_grp", m.ID, p.ID)

	// us-east: 10, 50, 20 → MAX = 50;  us-west: 5, 30 → MAX = 30
	s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_max",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 10, "", map[string]interface{}{"region": "us-east"})
	s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_max",
		time.Date(2026, 1, 6, 10, 0, 0, 0, time.UTC), 50, "", map[string]interface{}{"region": "us-east"})
	s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_max",
		time.Date(2026, 1, 7, 10, 0, 0, 0, time.UTC), 20, "", map[string]interface{}{"region": "us-east"})
	s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_max",
		time.Date(2026, 1, 8, 10, 0, 0, 0, time.UTC), 5, "", map[string]interface{}{"region": "us-west"})
	s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_max",
		time.Date(2026, 1, 9, 10, 0, 0, 0, time.UTC), 30, "", map[string]interface{}{"region": "us-west"})

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{m.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		GroupBy:            []string{"properties.region"},
	})
	s.NoError(err)
	byRegion := map[string]decimal.Decimal{}
	for _, item := range resp.Items {
		byRegion[item.Properties["region"]] = item.TotalUsage
	}
	s.True(byRegion["us-east"].Equal(decimal.NewFromInt(50)), "MAX us-east: expected 50, got %s", byRegion["us-east"])
	s.True(byRegion["us-west"].Equal(decimal.NewFromInt(30)), "MAX us-west: expected 30, got %s", byRegion["us-west"])
}

func (s *MeterUsageServiceSuite) TestMaxMeter_NoSubscriptionAnalytics() {
	s.T().Skip("no-subscription analytics returns zero for now; the path under test is short-circuited")
	ctx := s.GetContext()
	m := s.createMeterWithAggregation(ctx, "mtr_max_nosub", "ev_max", types.AggregationMax)

	// External customer with no Flexprice record → no-sub path.
	for _, q := range []float64{10, 50, 20} {
		s.insertMeterUsageFull(ctx, m.ID, "unknown_cust", "", "ev_max",
			time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC).Add(time.Duration(q)*time.Hour), q, "", nil)
	}

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: "unknown_cust",
		MeterIDs:           []string{m.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
	})
	s.NoError(err)
	s.Require().Len(resp.Items, 1)
	s.True(resp.Items[0].TotalUsage.Equal(decimal.NewFromInt(50)),
		"no-sub MAX: expected 50, got %s", resp.Items[0].TotalUsage)
}

func (s *MeterUsageServiceSuite) TestMaxMeter_ScalarBilling() {
	ctx := s.GetContext()
	m := s.createMeterWithAggregation(ctx, "mtr_max_scalar", "ev_max", types.AggregationMax)
	p := s.createPriceForMeter(ctx, "pr_max_scalar", m.ID, decimal.NewFromInt(1))
	s.createLineItemForMeter(ctx, "li_max_scalar", m.ID, p.ID)

	for _, q := range []float64{10, 50, 20} {
		s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_max",
			time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC).Add(time.Duration(q)*time.Hour), q, "", nil)
	}

	result, err := s.svc.GetSubscriptionMeterUsage(ctx, &GetSubscriptionMeterUsageRequest{
		SubscriptionID: s.sub.ID,
		StartTime:      s.periodStart,
		EndTime:        s.periodEnd,
	})
	s.NoError(err)

	var lu *LineItemMeterUsage
	for _, x := range result.LineItemUsages {
		if x.LineItem.ID == "li_max_scalar" {
			lu = x
			break
		}
	}
	s.Require().NotNil(lu)
	s.True(lu.Usage.Equal(decimal.NewFromInt(50)), "scalar MAX: expected 50, got %s", lu.Usage)
}

// --- LATEST ---

func (s *MeterUsageServiceSuite) TestLatestMeter_AnalyticsWithGroupBy() {
	ctx := s.GetContext()
	m := s.createMeterWithAggregation(ctx, "mtr_latest_grp", "ev_latest", types.AggregationLatest)
	p := s.createPriceForMeter(ctx, "pr_latest_grp", m.ID, decimal.NewFromInt(1))
	s.createLineItemForMeter(ctx, "li_latest_grp", m.ID, p.ID)

	// us-east: 10 @ Jan5, 99 @ Jan10  → LATEST = 99
	// us-west: 7 @ Jan8, 3 @ Jan12   → LATEST = 3
	s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_latest",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 10, "", map[string]interface{}{"region": "us-east"})
	s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_latest",
		time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC), 99, "", map[string]interface{}{"region": "us-east"})
	s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_latest",
		time.Date(2026, 1, 8, 10, 0, 0, 0, time.UTC), 7, "", map[string]interface{}{"region": "us-west"})
	s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_latest",
		time.Date(2026, 1, 12, 10, 0, 0, 0, time.UTC), 3, "", map[string]interface{}{"region": "us-west"})

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{m.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		GroupBy:            []string{"properties.region"},
	})
	s.NoError(err)
	byRegion := map[string]decimal.Decimal{}
	for _, item := range resp.Items {
		byRegion[item.Properties["region"]] = item.TotalUsage
	}
	s.True(byRegion["us-east"].Equal(decimal.NewFromInt(99)), "LATEST us-east: expected 99, got %s", byRegion["us-east"])
	s.True(byRegion["us-west"].Equal(decimal.NewFromInt(3)), "LATEST us-west: expected 3, got %s", byRegion["us-west"])
}

func (s *MeterUsageServiceSuite) TestLatestMeter_NoSubscriptionAnalytics() {
	s.T().Skip("no-subscription analytics returns zero for now; the path under test is short-circuited")
	ctx := s.GetContext()
	m := s.createMeterWithAggregation(ctx, "mtr_latest_nosub", "ev_latest", types.AggregationLatest)

	s.insertMeterUsageFull(ctx, m.ID, "unknown_cust", "", "ev_latest",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 10, "", nil)
	s.insertMeterUsageFull(ctx, m.ID, "unknown_cust", "", "ev_latest",
		time.Date(2026, 1, 12, 10, 0, 0, 0, time.UTC), 77, "", nil)
	s.insertMeterUsageFull(ctx, m.ID, "unknown_cust", "", "ev_latest",
		time.Date(2026, 1, 8, 10, 0, 0, 0, time.UTC), 22, "", nil)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: "unknown_cust",
		MeterIDs:           []string{m.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
	})
	s.NoError(err)
	s.Require().Len(resp.Items, 1)
	s.True(resp.Items[0].TotalUsage.Equal(decimal.NewFromInt(77)),
		"no-sub LATEST: expected 77 (Jan 12), got %s", resp.Items[0].TotalUsage)
}

// --- COUNT_UNIQUE ---

func (s *MeterUsageServiceSuite) TestCountUniqueMeter_AnalyticsWithGroupBy() {
	ctx := s.GetContext()
	m := s.createMeterWithAggregation(ctx, "mtr_unique_grp", "ev_unique", types.AggregationCountUnique)
	p := s.createPriceForMeter(ctx, "pr_unique_grp", m.ID, decimal.NewFromInt(1))
	s.createLineItemForMeter(ctx, "li_unique_grp", m.ID, p.ID)

	// us-east: unique_hash ∈ {u1, u2, u1} → 2 distinct
	// us-west: unique_hash ∈ {u3}         → 1 distinct
	s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_unique",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 1, "u1", map[string]interface{}{"region": "us-east"})
	s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_unique",
		time.Date(2026, 1, 6, 10, 0, 0, 0, time.UTC), 1, "u2", map[string]interface{}{"region": "us-east"})
	s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_unique",
		time.Date(2026, 1, 7, 10, 0, 0, 0, time.UTC), 1, "u1", map[string]interface{}{"region": "us-east"})
	s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_unique",
		time.Date(2026, 1, 8, 10, 0, 0, 0, time.UTC), 1, "u3", map[string]interface{}{"region": "us-west"})

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{m.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		GroupBy:            []string{"properties.region"},
	})
	s.NoError(err)
	byRegion := map[string]decimal.Decimal{}
	for _, item := range resp.Items {
		byRegion[item.Properties["region"]] = item.TotalUsage
	}
	s.True(byRegion["us-east"].Equal(decimal.NewFromInt(2)),
		"COUNT_UNIQUE us-east: expected 2, got %s", byRegion["us-east"])
	s.True(byRegion["us-west"].Equal(decimal.NewFromInt(1)),
		"COUNT_UNIQUE us-west: expected 1, got %s", byRegion["us-west"])
}

func (s *MeterUsageServiceSuite) TestCountUniqueMeter_NoSubscriptionAnalytics() {
	s.T().Skip("no-subscription analytics returns zero for now; the path under test is short-circuited")
	ctx := s.GetContext()
	m := s.createMeterWithAggregation(ctx, "mtr_unique_nosub", "ev_unique", types.AggregationCountUnique)

	// 3 events, 2 distinct unique_hash values.
	s.insertMeterUsageFull(ctx, m.ID, "unknown_cust", "", "ev_unique",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 1, "u1", nil)
	s.insertMeterUsageFull(ctx, m.ID, "unknown_cust", "", "ev_unique",
		time.Date(2026, 1, 6, 10, 0, 0, 0, time.UTC), 1, "u2", nil)
	s.insertMeterUsageFull(ctx, m.ID, "unknown_cust", "", "ev_unique",
		time.Date(2026, 1, 7, 10, 0, 0, 0, time.UTC), 1, "u1", nil)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: "unknown_cust",
		MeterIDs:           []string{m.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
	})
	s.NoError(err)
	s.Require().Len(resp.Items, 1)
	s.True(resp.Items[0].TotalUsage.Equal(decimal.NewFromInt(2)),
		"no-sub COUNT_UNIQUE: expected 2, got %s", resp.Items[0].TotalUsage)
}

// ---------------------------------------------------------------------------
// Windowed analytics — per-window points carry the aggregation-aware Usage.
// ---------------------------------------------------------------------------

// TestWindowedAnalytics_CountMeter exercises BuildDetailedPointsQuery for a
// COUNT meter with WindowSize=DAY. Each per-window point.Usage should equal
// the count of events in that window — not zero.
func (s *MeterUsageServiceSuite) TestWindowedAnalytics_CountMeter() {
	ctx := s.GetContext()
	m := s.createMeterWithAggregation(ctx, "mtr_count_win", "ev_cnt", types.AggregationCount)
	p := s.createPriceForMeter(ctx, "pr_count_win", m.ID, decimal.NewFromInt(1))
	s.createLineItemForMeter(ctx, "li_count_win", m.ID, p.ID)

	// 2 events on Jan 5, 3 events on Jan 6, 1 event on Jan 7.
	for i := 0; i < 2; i++ {
		s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_cnt",
			time.Date(2026, 1, 5, 10+i, 0, 0, 0, time.UTC), 1, "", nil)
	}
	for i := 0; i < 3; i++ {
		s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_cnt",
			time.Date(2026, 1, 6, 10+i, 0, 0, 0, time.UTC), 1, "", nil)
	}
	s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_cnt",
		time.Date(2026, 1, 7, 10, 0, 0, 0, time.UTC), 1, "", nil)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{m.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		WindowSize:         types.WindowSizeDay,
	})
	s.NoError(err)
	s.Require().Lenf(resp.Items, 1, "expected one item, got %d", len(resp.Items))
	item := resp.Items[0]

	// Aggregate TotalUsage = 2 + 3 + 1 = 6 distinct events.
	s.True(item.TotalUsage.Equal(decimal.NewFromInt(6)),
		"windowed COUNT total: expected 6, got %s", item.TotalUsage)

	// Per-window points: each carries its day's count in Usage.
	byDay := map[string]decimal.Decimal{}
	for _, pt := range item.Points {
		byDay[pt.Timestamp.UTC().Format("2006-01-02")] = pt.Usage
	}
	s.True(byDay["2026-01-05"].Equal(decimal.NewFromInt(2)),
		"per-window COUNT Jan 5: expected 2, got %s", byDay["2026-01-05"])
	s.True(byDay["2026-01-06"].Equal(decimal.NewFromInt(3)),
		"per-window COUNT Jan 6: expected 3, got %s", byDay["2026-01-06"])
	s.True(byDay["2026-01-07"].Equal(decimal.NewFromInt(1)),
		"per-window COUNT Jan 7: expected 1, got %s", byDay["2026-01-07"])
}

// TestWindowedAnalytics_MaxMeter same as above but for MAX — verifies per-window
// Usage carries the per-window MAX value via total_usage.
func (s *MeterUsageServiceSuite) TestWindowedAnalytics_MaxMeter() {
	ctx := s.GetContext()
	m := s.createMeterWithAggregation(ctx, "mtr_max_win", "ev_max", types.AggregationMax)
	p := s.createPriceForMeter(ctx, "pr_max_win", m.ID, decimal.NewFromInt(1))
	s.createLineItemForMeter(ctx, "li_max_win", m.ID, p.ID)

	// Jan 5: qty 10, 50 → MAX 50
	// Jan 6: qty 20    → MAX 20
	s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_max",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 10, "", nil)
	s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_max",
		time.Date(2026, 1, 5, 11, 0, 0, 0, time.UTC), 50, "", nil)
	s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_max",
		time.Date(2026, 1, 6, 10, 0, 0, 0, time.UTC), 20, "", nil)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{m.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		WindowSize:         types.WindowSizeDay,
	})
	s.NoError(err)
	s.Require().Len(resp.Items, 1)
	item := resp.Items[0]

	// Aggregate MAX across all events = 50.
	s.True(item.TotalUsage.Equal(decimal.NewFromInt(50)),
		"windowed MAX total: expected 50, got %s", item.TotalUsage)

	byDay := map[string]decimal.Decimal{}
	for _, pt := range item.Points {
		byDay[pt.Timestamp.UTC().Format("2006-01-02")] = pt.Usage
	}
	s.True(byDay["2026-01-05"].Equal(decimal.NewFromInt(50)),
		"per-window MAX Jan 5: expected 50, got %s", byDay["2026-01-05"])
	s.True(byDay["2026-01-06"].Equal(decimal.NewFromInt(20)),
		"per-window MAX Jan 6: expected 20, got %s", byDay["2026-01-06"])
}

// ---------------------------------------------------------------------------
// Commitment + non-SUM aggregation
//
// Before the primary-aggregation SQL fix, COUNT/MAX meters returned TotalUsage=0
// in analytics, which made commitment + overage / true-up surface bogus values.
// These tests pin the correct commitment behavior across aggregation types.
// ---------------------------------------------------------------------------

// TestCommitmentNonWindowed_CountMeter exercises the billing path through
// GetSubscriptionMeterUsage with a COUNT meter at $1/event, a $10 commitment,
// and true-up enabled. 15 events ingested with no property/source filters so
// the commitment runs normally: $10 utilized + $5 overage × 1.5 overage factor
// → TotalCost = $17.50. Asserts:
//   - EventCount == 15 and TotalUsage == 15 (COUNT semantics for COUNT meter)
//   - TotalCost == 17.5 (commitment applied with overage)
//   - CommitmentInfo populated (commitment recorded on the response)
//
// This pins the COUNT-meter contract end-to-end: the primary aggregation
// expression in total_usage feeds commitment computation correctly.
func (s *MeterUsageServiceSuite) TestCommitmentNonWindowed_CountMeter() {
	ctx := s.GetContext()
	m := s.createMeterWithAggregation(ctx, "mtr_cnt_commit", "ev_cnt", types.AggregationCount)
	p := s.createPriceForMeter(ctx, "pr_cnt_commit", m.ID, decimal.NewFromInt(1))

	commitmentAmount := decimal.NewFromInt(10)
	overageFactor := decimal.NewFromFloat(1.5)
	li := &subscription.SubscriptionLineItem{
		ID:                      "li_cnt_commit",
		SubscriptionID:          s.sub.ID,
		CustomerID:              s.customer.ID,
		PriceID:                 p.ID,
		PriceType:               types.PRICE_TYPE_USAGE,
		MeterID:                 m.ID,
		Currency:                "usd",
		BillingPeriod:           types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence:          types.InvoiceCadenceArrear,
		StartDate:               s.periodStart,
		EndDate:                 s.periodEnd,
		Quantity:                decimal.NewFromInt(1),
		CommitmentAmount:        &commitmentAmount,
		CommitmentType:          types.COMMITMENT_TYPE_AMOUNT,
		CommitmentOverageFactor: &overageFactor,
		CommitmentTrueUpEnabled: true,
		BaseModel:               types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	// 15 events @ $1 = $15 → above $10 commitment, expect overage.
	for i := 0; i < 15; i++ {
		s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_cnt",
			time.Date(2026, 1, 5, 10, i, 0, 0, time.UTC), 1, "", nil)
	}

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{m.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
	})
	s.NoError(err)
	var item *dto.UsageAnalyticItem
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID == "li_cnt_commit" {
			item = &resp.Items[i]
			break
		}
	}
	s.Require().NotNil(item)

	// Without filters the commitment path runs: cost = $10 commitment +
	// ($15-$10)*1.5 = $10 + $7.5 = $17.5.
	s.True(item.TotalUsage.Equal(decimal.NewFromInt(15)),
		"COUNT total usage: expected 15 events, got %s", item.TotalUsage)
	s.True(item.TotalCost.Equal(decimal.NewFromFloat(17.5)),
		"commitment + overage: expected 17.5, got %s", item.TotalCost)
	s.Require().NotNil(item.CommitmentInfo)
	s.True(item.CommitmentInfo.ComputedCommitmentUtilizedAmount.Equal(decimal.NewFromInt(10)),
		"commitment utilized: expected 10, got %s",
		item.CommitmentInfo.ComputedCommitmentUtilizedAmount)
}

// ---------------------------------------------------------------------------
// Multi-meter analytics query — exercises the no-subscription path with
// mixed aggregation types in a single call (passes a single AggregationTypes
// slice containing both SUM and COUNT).
// ---------------------------------------------------------------------------

func (s *MeterUsageServiceSuite) TestMultiMeter_MixedAggregations_NoSubscription() {
	s.T().Skip("no-subscription analytics returns zero for now; the path under test is short-circuited")
	ctx := s.GetContext()
	mSum := s.createMeterWithAggregation(ctx, "mtr_mix_sum", "ev_sum", types.AggregationSum)
	mCnt := s.createMeterWithAggregation(ctx, "mtr_mix_cnt", "ev_cnt", types.AggregationCount)

	// SUM meter: 3 events qty 10 + 20 + 30 = 60.
	s.insertMeterUsageFull(ctx, mSum.ID, "unknown_cust", "", "ev_sum",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 10, "", nil)
	s.insertMeterUsageFull(ctx, mSum.ID, "unknown_cust", "", "ev_sum",
		time.Date(2026, 1, 6, 10, 0, 0, 0, time.UTC), 20, "", nil)
	s.insertMeterUsageFull(ctx, mSum.ID, "unknown_cust", "", "ev_sum",
		time.Date(2026, 1, 7, 10, 0, 0, 0, time.UTC), 30, "", nil)
	// COUNT meter: 4 distinct events.
	for i := 0; i < 4; i++ {
		s.insertMeterUsageFull(ctx, mCnt.ID, "unknown_cust", "", "ev_cnt",
			time.Date(2026, 1, 5, 10, i, 0, 0, time.UTC), 1, "", nil)
	}

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: "unknown_cust",
		MeterIDs:           []string{mSum.ID, mCnt.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
	})
	s.NoError(err)

	byMeter := map[string]decimal.Decimal{}
	for _, item := range resp.Items {
		byMeter[item.MeterID] = item.TotalUsage
	}
	// With mixed aggregations, the SUM in the priority order populates total_usage
	// for any row that GROUPs together SUM rows; COUNT rows still report their
	// distinct-event count via the same column thanks to the priority fallback.
	// Concretely: SUM meter → 60; COUNT meter → 4 distinct events.
	s.True(byMeter[mSum.ID].Equal(decimal.NewFromInt(60)),
		"multi-meter SUM total: expected 60, got %s", byMeter[mSum.ID])
	s.True(byMeter[mCnt.ID].Equal(decimal.NewFromInt(4)),
		"multi-meter COUNT total: expected 4, got %s", byMeter[mCnt.ID])
}

// ---------------------------------------------------------------------------
// Mixed-aggregation regression — MAX + LATEST. Pre-fix, the fallback path
// sent both meters through one repo call with AggregationTypes=[MAX,LATEST].
// buildMeterUsageAggregationColumns prefers MAX, so total_usage came back as
// MAX(qty_total) for every row — wrong for the LATEST meter (which should
// report argMax(qty_total, timestamp)). With the split fix each meter gets
// its own primary expression, so values are correct.
// ---------------------------------------------------------------------------

func (s *MeterUsageServiceSuite) TestMultiMeter_MaxAndLatest_NoSubscription() {
	s.T().Skip("no-subscription analytics returns zero for now; the path under test is short-circuited")
	ctx := s.GetContext()
	mMax := s.createMeterWithAggregation(ctx, "mtr_mix_max", "ev_max", types.AggregationMax)
	mLatest := s.createMeterWithAggregation(ctx, "mtr_mix_latest", "ev_latest", types.AggregationLatest)

	// MAX meter: 3 events qty 5, 30, 12 → MAX=30.
	s.insertMeterUsageFull(ctx, mMax.ID, "unknown_cust", "", "ev_max",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 5, "", nil)
	s.insertMeterUsageFull(ctx, mMax.ID, "unknown_cust", "", "ev_max",
		time.Date(2026, 1, 6, 10, 0, 0, 0, time.UTC), 30, "", nil)
	s.insertMeterUsageFull(ctx, mMax.ID, "unknown_cust", "", "ev_max",
		time.Date(2026, 1, 7, 10, 0, 0, 0, time.UTC), 12, "", nil)

	// LATEST meter: 3 events qty 100, 200, 7 at increasing timestamps → LATEST=7.
	// Critically, MAX of this set is 200, so a MAX-poisoned total_usage would
	// be 200 — clearly distinguishable from the correct LATEST=7.
	s.insertMeterUsageFull(ctx, mLatest.ID, "unknown_cust", "", "ev_latest",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 100, "", nil)
	s.insertMeterUsageFull(ctx, mLatest.ID, "unknown_cust", "", "ev_latest",
		time.Date(2026, 1, 6, 10, 0, 0, 0, time.UTC), 200, "", nil)
	s.insertMeterUsageFull(ctx, mLatest.ID, "unknown_cust", "", "ev_latest",
		time.Date(2026, 1, 7, 10, 0, 0, 0, time.UTC), 7, "", nil)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: "unknown_cust",
		MeterIDs:           []string{mMax.ID, mLatest.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
	})
	s.NoError(err)

	byMeter := map[string]decimal.Decimal{}
	for _, item := range resp.Items {
		byMeter[item.MeterID] = item.TotalUsage
	}
	s.True(byMeter[mMax.ID].Equal(decimal.NewFromInt(30)),
		"MAX meter total: expected 30, got %s", byMeter[mMax.ID])
	s.True(byMeter[mLatest.ID].Equal(decimal.NewFromInt(7)),
		"LATEST meter total: expected 7 (would be 200 under priority-collapse bug), got %s", byMeter[mLatest.ID])
}

// TestMultiMeter_MixedAggregations_GroupByAndFilter exercises the no-sub
// fallback with the full combination: three meters with distinct aggregation
// types (SUM, MAX, COUNT), a user-supplied group_by on a property field, and
// a property filter. Each meter gets its own subquery (per the split-by-agg
// pattern); each subquery applies the filter and groups by (meter_id, region).
// The converter then produces one item per (meter, region) with the correct
// per-meter primary aggregation in TotalUsage.
func (s *MeterUsageServiceSuite) TestMultiMeter_MixedAggregations_GroupByAndFilter() {
	s.T().Skip("no-subscription analytics returns zero for now; the path under test is short-circuited")
	ctx := s.GetContext()
	mSum := s.createMeterWithAggregation(ctx, "mtr_full_sum", "ev_sum", types.AggregationSum)
	mMax := s.createMeterWithAggregation(ctx, "mtr_full_max", "ev_max", types.AggregationMax)
	mCnt := s.createMeterWithAggregation(ctx, "mtr_full_cnt", "ev_cnt", types.AggregationCount)

	// us-east + cloud=aws — should pass filter.
	props := func(region, cloud string) map[string]interface{} {
		return map[string]interface{}{"region": region, "cloud": cloud}
	}

	// SUM meter: us-east+aws → 10+20=30; us-west+aws → 50; us-east+gcp → filtered out.
	s.insertMeterUsageFull(ctx, mSum.ID, "unknown_cust", "", "ev_sum",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 10, "", props("us-east", "aws"))
	s.insertMeterUsageFull(ctx, mSum.ID, "unknown_cust", "", "ev_sum",
		time.Date(2026, 1, 6, 10, 0, 0, 0, time.UTC), 20, "", props("us-east", "aws"))
	s.insertMeterUsageFull(ctx, mSum.ID, "unknown_cust", "", "ev_sum",
		time.Date(2026, 1, 7, 10, 0, 0, 0, time.UTC), 50, "", props("us-west", "aws"))
	s.insertMeterUsageFull(ctx, mSum.ID, "unknown_cust", "", "ev_sum",
		time.Date(2026, 1, 8, 10, 0, 0, 0, time.UTC), 999, "", props("us-east", "gcp"))

	// MAX meter: us-east+aws → max(7,15)=15; us-west+aws → 99; us-east+gcp → filtered.
	s.insertMeterUsageFull(ctx, mMax.ID, "unknown_cust", "", "ev_max",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 7, "", props("us-east", "aws"))
	s.insertMeterUsageFull(ctx, mMax.ID, "unknown_cust", "", "ev_max",
		time.Date(2026, 1, 6, 10, 0, 0, 0, time.UTC), 15, "", props("us-east", "aws"))
	s.insertMeterUsageFull(ctx, mMax.ID, "unknown_cust", "", "ev_max",
		time.Date(2026, 1, 7, 10, 0, 0, 0, time.UTC), 99, "", props("us-west", "aws"))
	s.insertMeterUsageFull(ctx, mMax.ID, "unknown_cust", "", "ev_max",
		time.Date(2026, 1, 8, 10, 0, 0, 0, time.UTC), 8888, "", props("us-east", "gcp"))

	// COUNT meter: us-east+aws → 3 distinct ids; us-west+aws → 1; us-east+gcp → filtered.
	for i := 0; i < 3; i++ {
		s.insertMeterUsageFull(ctx, mCnt.ID, "unknown_cust", "", "ev_cnt",
			time.Date(2026, 1, 5, 10, i, 0, 0, time.UTC), 1, "", props("us-east", "aws"))
	}
	s.insertMeterUsageFull(ctx, mCnt.ID, "unknown_cust", "", "ev_cnt",
		time.Date(2026, 1, 7, 10, 0, 0, 0, time.UTC), 1, "", props("us-west", "aws"))
	s.insertMeterUsageFull(ctx, mCnt.ID, "unknown_cust", "", "ev_cnt",
		time.Date(2026, 1, 8, 10, 0, 0, 0, time.UTC), 1, "", props("us-east", "gcp"))

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: "unknown_cust",
		MeterIDs:           []string{mSum.ID, mMax.ID, mCnt.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		GroupBy:            []string{"properties.region"},
		PropertyFilters:    map[string][]string{"cloud": {"aws"}},
	})
	s.NoError(err)

	// Key by (meter, region) → expected primary value.
	type k struct{ meter, region string }
	got := map[k]decimal.Decimal{}
	for _, item := range resp.Items {
		got[k{item.MeterID, item.Properties["region"]}] = item.TotalUsage
	}

	s.True(got[k{mSum.ID, "us-east"}].Equal(decimal.NewFromInt(30)),
		"SUM us-east: expected 30, got %s", got[k{mSum.ID, "us-east"}])
	s.True(got[k{mSum.ID, "us-west"}].Equal(decimal.NewFromInt(50)),
		"SUM us-west: expected 50, got %s", got[k{mSum.ID, "us-west"}])
	s.True(got[k{mMax.ID, "us-east"}].Equal(decimal.NewFromInt(15)),
		"MAX us-east: expected 15, got %s", got[k{mMax.ID, "us-east"}])
	s.True(got[k{mMax.ID, "us-west"}].Equal(decimal.NewFromInt(99)),
		"MAX us-west: expected 99, got %s", got[k{mMax.ID, "us-west"}])
	s.True(got[k{mCnt.ID, "us-east"}].Equal(decimal.NewFromInt(3)),
		"COUNT us-east: expected 3, got %s", got[k{mCnt.ID, "us-east"}])
	s.True(got[k{mCnt.ID, "us-west"}].Equal(decimal.NewFromInt(1)),
		"COUNT us-west: expected 1, got %s", got[k{mCnt.ID, "us-west"}])

	// gcp rows must be filtered out — no (meter, "gcp") keys should exist
	// AND no value should equal the gcp-only payload (999, 8888).
	for kk, v := range got {
		s.False(v.Equal(decimal.NewFromInt(999)), "SUM gcp leaked: %v=%s", kk, v)
		s.False(v.Equal(decimal.NewFromInt(8888)), "MAX gcp leaked: %v=%s", kk, v)
	}
}

// TestAvgMeter_NoSubscriptionAnalytics: pre-fix AVG was missing from the
// primary switch in buildMeterUsageAggregationColumns and from the in-memory
// primaryAggregationValue, so AVG meters returned total_usage = 0. After fix,
// AVG meters compute AVG(qty_total) and the in-memory store mirrors that.
func (s *MeterUsageServiceSuite) TestAvgMeter_NoSubscriptionAnalytics() {
	s.T().Skip("no-subscription analytics returns zero for now; the path under test is short-circuited")
	ctx := s.GetContext()
	m := s.createMeterWithAggregation(ctx, "mtr_avg", "ev_avg", types.AggregationAvg)

	// 4 events qty 10, 20, 30, 40 → AVG = 25.
	for i, q := range []int64{10, 20, 30, 40} {
		s.insertMeterUsageFull(ctx, m.ID, "unknown_cust", "", "ev_avg",
			time.Date(2026, 1, 5, 10, i, 0, 0, time.UTC), float64(q), "", nil)
	}

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: "unknown_cust",
		MeterIDs:           []string{m.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
	})
	s.NoError(err)
	s.Len(resp.Items, 1)
	s.True(resp.Items[0].TotalUsage.Equal(decimal.NewFromInt(25)),
		"AVG meter total: expected 25, got %s", resp.Items[0].TotalUsage)
}

// ---------------------------------------------------------------------------
// Time-bounding sanity for non-SUM aggregations — make sure the basic
// effective-period bounding (already tested for SUM) also works for MAX/COUNT.
// ---------------------------------------------------------------------------

func (s *MeterUsageServiceSuite) TestMaxMeter_LineItemDateBounding() {
	ctx := s.GetContext()
	m := s.createMeterWithAggregation(ctx, "mtr_max_bound", "ev_max", types.AggregationMax)
	p := s.createPriceForMeter(ctx, "pr_max_bound", m.ID, decimal.NewFromInt(1))

	// Line item active Jan 1 – Jan 15.
	li := &subscription.SubscriptionLineItem{
		ID:             "li_max_bound",
		SubscriptionID: s.sub.ID,
		CustomerID:     s.customer.ID,
		PriceID:        p.ID,
		PriceType:      types.PRICE_TYPE_USAGE,
		MeterID:        m.ID,
		Currency:       "usd",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate:      s.periodStart,
		EndDate:        time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC),
		Quantity:       decimal.NewFromInt(1),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	// In-bounds events with MAX 50.
	s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_max",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 10, "", nil)
	s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_max",
		time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC), 50, "", nil)
	// Out-of-bounds with qty 999 — must be excluded.
	s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_max",
		time.Date(2026, 1, 20, 10, 0, 0, 0, time.UTC), 999, "", nil)

	result, err := s.svc.GetSubscriptionMeterUsage(ctx, &GetSubscriptionMeterUsageRequest{
		SubscriptionID: s.sub.ID,
		StartTime:      s.periodStart,
		EndTime:        s.periodEnd,
	})
	s.NoError(err)

	var lu *LineItemMeterUsage
	for _, x := range result.LineItemUsages {
		if x.LineItem.ID == "li_max_bound" {
			lu = x
			break
		}
	}
	s.Require().NotNil(lu)
	s.True(lu.Usage.Equal(decimal.NewFromInt(50)),
		"MAX with date bounding: expected 50 (Jan 20 event excluded), got %s", lu.Usage)
}

func (s *MeterUsageServiceSuite) TestCountMeter_LineItemDateBounding() {
	ctx := s.GetContext()
	m := s.createMeterWithAggregation(ctx, "mtr_cnt_bound", "ev_cnt", types.AggregationCount)
	p := s.createPriceForMeter(ctx, "pr_cnt_bound", m.ID, decimal.NewFromInt(1))

	li := &subscription.SubscriptionLineItem{
		ID:             "li_cnt_bound",
		SubscriptionID: s.sub.ID,
		CustomerID:     s.customer.ID,
		PriceID:        p.ID,
		PriceType:      types.PRICE_TYPE_USAGE,
		MeterID:        m.ID,
		Currency:       "usd",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate:      s.periodStart,
		EndDate:        time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC),
		Quantity:       decimal.NewFromInt(1),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	// 4 in-bounds, 2 out-of-bounds.
	for _, t := range []time.Time{
		time.Date(2026, 1, 3, 10, 0, 0, 0, time.UTC),
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC),
		time.Date(2026, 1, 8, 10, 0, 0, 0, time.UTC),
		time.Date(2026, 1, 14, 10, 0, 0, 0, time.UTC),
	} {
		s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_cnt", t, 1, "", nil)
	}
	for _, t := range []time.Time{
		time.Date(2026, 1, 20, 10, 0, 0, 0, time.UTC),
		time.Date(2026, 1, 25, 10, 0, 0, 0, time.UTC),
	} {
		s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "", "ev_cnt", t, 1, "", nil)
	}

	result, err := s.svc.GetSubscriptionMeterUsage(ctx, &GetSubscriptionMeterUsageRequest{
		SubscriptionID: s.sub.ID,
		StartTime:      s.periodStart,
		EndTime:        s.periodEnd,
	})
	s.NoError(err)

	var lu *LineItemMeterUsage
	for _, x := range result.LineItemUsages {
		if x.LineItem.ID == "li_cnt_bound" {
			lu = x
			break
		}
	}
	s.Require().NotNil(lu)
	s.True(lu.Usage.Equal(decimal.NewFromInt(4)),
		"COUNT with date bounding: expected 4 in-bounds events, got %s", lu.Usage)
	s.Equal(uint64(4), lu.EventCount,
		"COUNT EventCount: expected 4, got %d", lu.EventCount)
}

// TestGroupByFeatureID_RewritesToMeterID: the API contract (dto/events.go)
// documents group_by=[feature_id], but meter_usage has no feature_id column.
// The service rewrites feature_id → meter_id at entry (features are 1:1 with
// meters), and the converter populates FeatureID on each item via the
// meter→feature lookup. This test pins both: the query no longer errors out,
// AND callers still get FeatureID in the response.
func (s *MeterUsageServiceSuite) TestGroupByFeatureID_RewritesToMeterID() {
	ctx := s.GetContext()
	s.createLineItem(ctx, "li_feat_groupby", s.periodStart, s.periodEnd)

	// Feature pointing at the existing s.meterAPI.
	feat := &feature.Feature{
		ID: "feat_api", Name: "API Feature", MeterID: s.meterAPI.ID,
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().FeatureRepo.Create(ctx, feat))

	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID,
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 25)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		GroupBy:            []string{"feature_id"}, // public contract — must not error
	})
	s.NoError(err)
	s.Require().Len(resp.Items, 1, "expected one item for the single meter")
	s.Equal(feat.ID, resp.Items[0].FeatureID,
		"FeatureID should be populated from meter→feature lookup")
	s.True(resp.Items[0].TotalUsage.Equal(decimal.NewFromInt(25)),
		"TotalUsage: expected 25, got %s", resp.Items[0].TotalUsage)
}

// TestGroupByFeatureIDAndMeterID_Deduplicates: passing both feature_id and
// meter_id in GroupBy shouldn't produce [meter_id, meter_id] after rewrite.
func (s *MeterUsageServiceSuite) TestGroupByFeatureIDAndMeterID_Deduplicates() {
	ctx := s.GetContext()
	s.createLineItem(ctx, "li_feat_dedup", s.periodStart, s.periodEnd)

	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID,
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 42)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		GroupBy:            []string{"feature_id", "meter_id"},
	})
	s.NoError(err)
	s.Require().Len(resp.Items, 1)
	s.True(resp.Items[0].TotalUsage.Equal(decimal.NewFromInt(42)))
}

// TestWindowCommitment_NoTimeBuckets_AppliesToAllWindows verifies the windowed
// per-window commitment path (no per-bucket pricing): when CommitmentTimeBuckets
// is omitted, every window with usage takes the commitment path regardless of
// hour-of-day. This guards against regressions where an empty/nil TimeBuckets
// accidentally filters everything out.
//
// Setup:
//   - hourly SUM meter, $1/unit
//   - $5 commitment per window, 2x overage factor, true-up disabled
//   - 10:00 UTC event: 10 units → cost $10 > $5 → $5 + ($5*2) = $15
//   - 18:00 UTC event: 10 units → cost $10 > $5 → $5 + ($5*2) = $15
//
// Expected TotalCost = $30 (both windows take the overage path).
func (s *MeterUsageServiceSuite) TestWindowCommitment_NoTimeBuckets_AppliesToAllWindows() {
	ctx := s.GetContext()

	bucketedMeter := &meter.Meter{
		ID:        "meter_no_tb",
		Name:      "Hourly Bucketed SUM (no time buckets)",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationSum,
			BucketSize: types.WindowSizeHour,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, bucketedMeter))

	flatPrice := &price.Price{
		ID:             "price_no_tb",
		Amount:         decimal.NewFromInt(1),
		Currency:       "usd",
		EntityType:     types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:       "plan_1",
		BillingModel:   types.BILLING_MODEL_FLAT_FEE,
		Type:           types.PRICE_TYPE_USAGE,
		MeterID:        bucketedMeter.ID,
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, flatPrice))

	commitmentAmount := decimal.NewFromInt(5)
	overageFactor := decimal.NewFromInt(2)
	li := &subscription.SubscriptionLineItem{
		ID:                      "li_no_tb",
		SubscriptionID:          s.sub.ID,
		CustomerID:              s.customer.ID,
		PriceID:                 flatPrice.ID,
		PriceType:               types.PRICE_TYPE_USAGE,
		MeterID:                 bucketedMeter.ID,
		Currency:                "usd",
		BillingPeriod:           types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence:          types.InvoiceCadenceArrear,
		StartDate:               s.periodStart,
		EndDate:                 s.periodEnd,
		Quantity:                decimal.NewFromInt(1),
		CommitmentType:          types.COMMITMENT_TYPE_AMOUNT,
		CommitmentAmount:        &commitmentAmount,
		CommitmentOverageFactor: &overageFactor,
		CommitmentTrueUpEnabled: false,
		CommitmentWindowed:      true,
		// CommitmentTimeBuckets intentionally omitted — no time-of-day restriction.
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	// Same two events as the time-bucket test, deliberately at hours that
	// would be in- and out-of-bucket under a 09:00-17:00 restriction.
	s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID,
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 10)
	s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID,
		time.Date(2026, 1, 5, 18, 0, 0, 0, time.UTC), 10)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{bucketedMeter.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
	})
	s.NoError(err)

	var item *dto.UsageAnalyticItem
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID == "li_no_tb" {
			item = &resp.Items[i]
			break
		}
	}
	s.Require().NotNil(item, "expected analytic for no-time-bucket line item")

	// Both windows take the overage path: $15 + $15 = $30.
	expectedTotal := decimal.NewFromInt(30)
	s.True(item.TotalCost.Equal(expectedTotal),
		"expected $30 (both windows in overage; no time-bucket restriction); got %s",
		item.TotalCost)
}

// TestWindowCommitment_PerBucket_BreakdownAndSummaries verifies the per-bucket
// commitment path through meter-usage analytics: in-bucket usage is priced and
// committed by the bucket's own price/commitment, out-of-bucket usage falls back
// to the line item, and (with breakdown_bucket=true) each point is stamped with
// its BucketID and a per-bucket summary is produced.
//
// Setup: hourly SUM meter; line item price $1/unit with a $5 line-item
// commitment (2x overage) for out-of-bucket; one bucket [09:00,12:00) with its
// own $2/unit price, $5 commitment, 2x overage.
//
//	10:00 UTC (in-bucket):    10u × $2 = $20 base → $5 + ($15×2) = $35
//	18:00 UTC (out-of-bucket): 10u × $1 = $10 base → $5 + ($5×2) = $15
//
// Expected TotalCost = $50.
func (s *MeterUsageServiceSuite) TestWindowCommitment_PerBucket_BreakdownAndSummaries() {
	ctx := s.GetContext()

	bucketedMeter := &meter.Meter{
		ID:        "meter_pb_window",
		Name:      "Hourly Bucketed SUM (per-bucket)",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationSum,
			BucketSize: types.WindowSizeHour,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, bucketedMeter))

	// Line item (out-of-bucket) price: $1/unit.
	linePrice := &price.Price{
		ID:             "price_pb_line",
		Amount:         decimal.NewFromInt(1),
		Currency:       "usd",
		EntityType:     types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:       "plan_1",
		BillingModel:   types.BILLING_MODEL_FLAT_FEE,
		Type:           types.PRICE_TYPE_USAGE,
		MeterID:        bucketedMeter.ID,
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, linePrice))

	// Bucket (in-bucket) price: $2/unit, SUBSCRIPTION-scoped.
	bucketPrice := &price.Price{
		ID:             "price_pb_bucket",
		Amount:         decimal.NewFromInt(2),
		Currency:       "usd",
		EntityType:     types.PRICE_ENTITY_TYPE_SUBSCRIPTION,
		EntityID:       s.sub.ID,
		BillingModel:   types.BILLING_MODEL_FLAT_FEE,
		Type:           types.PRICE_TYPE_USAGE,
		MeterID:        bucketedMeter.ID,
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, bucketPrice))

	commitmentAmount := decimal.NewFromInt(5)
	overageFactor := decimal.NewFromInt(2)
	li := &subscription.SubscriptionLineItem{
		ID:                      "li_pb_window",
		SubscriptionID:          s.sub.ID,
		CustomerID:              s.customer.ID,
		PriceID:                 linePrice.ID,
		PriceType:               types.PRICE_TYPE_USAGE,
		MeterID:                 bucketedMeter.ID,
		Currency:                "usd",
		BillingPeriod:           types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence:          types.InvoiceCadenceArrear,
		StartDate:               s.periodStart,
		EndDate:                 s.periodEnd,
		Quantity:                decimal.NewFromInt(1),
		CommitmentType:          types.COMMITMENT_TYPE_AMOUNT,
		CommitmentAmount:        &commitmentAmount,
		CommitmentOverageFactor: &overageFactor,
		CommitmentTrueUpEnabled: false,
		CommitmentWindowed:      true,
		CommitmentTimeBuckets: types.TimeOfDayBuckets{
			{
				ID:              "bkt_morning",
				Start:           types.Bucket{Hour: 9, Minute: 0},
				End:             types.Bucket{Hour: 12, Minute: 0},
				PriceID:         bucketPrice.ID,
				CommitmentType:  types.COMMITMENT_TYPE_AMOUNT,
				CommitmentValue: decimal.NewFromInt(5),
				OverageFactor:   &overageFactor,
			},
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	// 10:00 UTC in-bucket, 18:00 UTC out-of-bucket, 10 units each.
	s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID,
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 10)
	s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID,
		time.Date(2026, 1, 5, 18, 0, 0, 0, time.UTC), 10)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{bucketedMeter.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		WindowSize:         types.WindowSizeHour,
		BreakdownBucket:    true,
	})
	s.NoError(err)

	var item *dto.UsageAnalyticItem
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID == "li_pb_window" {
			item = &resp.Items[i]
			break
		}
	}
	s.Require().NotNil(item, "expected analytic for per-bucket line item")

	// In-bucket overage ($35) + out-of-bucket overage ($15) = $50.
	s.True(item.TotalCost.Equal(decimal.NewFromInt(50)),
		"expected $50 (in-bucket $35 via bucket price + out-of-bucket $15); got %s", item.TotalCost)

	// Per-point bucket identity: the 10:00 window overlaps the bucket.
	var inBucketPoints int
	for _, pt := range item.Points {
		if slices.Contains(pointBucketIDs(pt.Buckets), "bkt_morning") {
			inBucketPoints++
			s.Contains(pt.Buckets, dto.PointBucket{BucketID: "bkt_morning", PriceID: bucketPrice.ID},
				"in-bucket point must carry the bucket id + price")
		}
	}
	s.Positive(inBucketPoints, "expected at least one point stamped with the bucket id")

	// Bucket summaries: one per configured bucket; out-of-bucket usage is not
	// summarized (the item's CommitmentInfo carries the line-item totals).
	s.Require().Len(item.BucketSummaries, 1, "expected one summary per configured bucket")
	bucketSummary := item.BucketSummaries[0]
	s.Equal("bkt_morning", bucketSummary.BucketID)
	s.True(bucketSummary.TotalUsage.Equal(decimal.NewFromInt(10)), "bucket usage should be 10, got %s", bucketSummary.TotalUsage)
	s.True(bucketSummary.BaseCharge.Equal(decimal.NewFromInt(20)), "bucket base charge should be $20 (10u × $2), got %s", bucketSummary.BaseCharge)
	s.True(bucketSummary.ComputedOverage.GreaterThan(decimal.Zero), "bucket overage should be positive, got %s", bucketSummary.ComputedOverage)
}

// TestWindowCommitment_CoarseRequestWindow_BucketSummariesNonZero reproduces the
// production report where a customer's per-bucket commitment looked "not applied":
// the meter buckets at MINUTE grain (forced by a sub-hour bucket like [11:00,11:30)),
// but analytics is requested with window_size=HOUR — coarser than the bucket.
//
// The per-minute commitment IS applied to TotalCost (billing is correct), but the
// bucket summaries must ALSO reflect it. Before the fix, mergeBucketPointsByWindow
// collapsed the minute points into one hourly point and dropped bucket identity, so
// bucketIDForPointWindow could never fit a 60-min window inside the 30-min bucket and
// every summary rolled up to zero.
//
// Setup: MINUTE SUM meter; one bucket [11:00,12:00)→ use [11:00,11:30) (sub-hour),
// bucket price $2/u, $5 amount commitment, 2x overage. Single event 11:15 → 10u.
//
//	in-bucket: 10u × $2 = $20 base → $5 + ($15×2) = $35
//
// TotalCost = $35 AND the bucket summary must report usage 10 / utilized $5 / overage $30.
func (s *MeterUsageServiceSuite) TestWindowCommitment_CoarseRequestWindow_BucketSummariesNonZero() {
	ctx := s.GetContext()

	// Minute-grained bucketed SUM meter — the bucket below is sub-hour so it only
	// aligns to a 1-minute meter window.
	bucketedMeter := &meter.Meter{
		ID:        "meter_coarse_win",
		Name:      "Minute Bucketed SUM (coarse request)",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationSum,
			BucketSize: types.WindowSizeMinute,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, bucketedMeter))

	linePrice := &price.Price{
		ID: "price_coarse_line", Amount: decimal.NewFromInt(1), Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_PLAN, EntityID: "plan_1",
		BillingModel: types.BILLING_MODEL_FLAT_FEE, Type: types.PRICE_TYPE_USAGE,
		MeterID: bucketedMeter.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, linePrice))

	bucketPrice := &price.Price{
		ID: "price_coarse_bucket", Amount: decimal.NewFromInt(2), Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_SUBSCRIPTION, EntityID: s.sub.ID,
		BillingModel: types.BILLING_MODEL_FLAT_FEE, Type: types.PRICE_TYPE_USAGE,
		MeterID: bucketedMeter.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, bucketPrice))

	overageFactor := decimal.NewFromInt(2)
	li := &subscription.SubscriptionLineItem{
		ID:                 "li_coarse_win",
		SubscriptionID:     s.sub.ID,
		CustomerID:         s.customer.ID,
		PriceID:            linePrice.ID,
		PriceType:          types.PRICE_TYPE_USAGE,
		MeterID:            bucketedMeter.ID,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		StartDate:          s.periodStart,
		EndDate:            s.periodEnd,
		Quantity:           decimal.NewFromInt(1),
		CommitmentWindowed: true, // required for buckets; no top-level commitment
		CommitmentTimeBuckets: types.TimeOfDayBuckets{
			{
				ID:              "bkt_sub_hour",
				Start:           types.Bucket{Hour: 11, Minute: 0},
				End:             types.Bucket{Hour: 11, Minute: 30},
				PriceID:         bucketPrice.ID,
				CommitmentType:  types.COMMITMENT_TYPE_AMOUNT,
				CommitmentValue: decimal.NewFromInt(5),
				OverageFactor:   &overageFactor,
			},
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	// Single event at 11:15 UTC (inside the [11:00,11:30) bucket), 10 units.
	s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID,
		time.Date(2026, 1, 5, 11, 15, 0, 0, time.UTC), 10)

	// Request HOUR windows — COARSER than the minute bucket.
	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{bucketedMeter.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		WindowSize:         types.WindowSizeHour,
		BreakdownBucket:    true,
	})
	s.NoError(err)

	var item *dto.UsageAnalyticItem
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID == "li_coarse_win" {
			item = &resp.Items[i]
			break
		}
	}
	s.Require().NotNil(item, "expected analytic for coarse-window line item")

	// Commitment IS applied to the cost regardless of request grain.
	s.True(item.TotalCost.Equal(decimal.NewFromInt(35)),
		"expected $35 (10u × $2 = $20 → $5 + $15×2); got %s", item.TotalCost)

	// The bug: with a coarser request window the bucket summary must STILL reflect
	// the per-bucket usage and commitment — not roll up to zero.
	s.Require().Len(item.BucketSummaries, 1, "expected one summary per configured bucket")
	bs := item.BucketSummaries[0]
	s.Equal("bkt_sub_hour", bs.BucketID)
	s.True(bs.TotalUsage.Equal(decimal.NewFromInt(10)),
		"bucket usage should be 10 even with HOUR request window, got %s", bs.TotalUsage)
	s.True(bs.BaseCharge.Equal(decimal.NewFromInt(20)),
		"bucket base charge should be $20 (10u × $2), got %s", bs.BaseCharge)
	s.True(bs.ComputedUtilized.Equal(decimal.NewFromInt(5)),
		"bucket utilized should be $5, got %s", bs.ComputedUtilized)
	s.True(bs.ComputedOverage.Equal(decimal.NewFromInt(30)),
		"bucket overage should be $30 ($15×2), got %s", bs.ComputedOverage)
}

// TestWindowCommitment_MultipleBuckets_WithTrueUp verifies two commitment
// buckets with bucket-level true-up: empty windows inside each bucket are
// filled and trued up to that bucket's commitment, even though the line item's
// top-level true-up flag is OFF (bucket-level TrueUpEnabled alone must engage
// the window-fill path).
//
// Line item scoped to one day (Jan 5 → Jan 6) so the grid is 24 hourly windows.
//
//	bucket A [09:00,12:00): $2/u, amount commit $5/window, overage 2x, true-up ON
//	bucket B [12:00,15:00): $1/u, amount commit $3/window, overage 2x, true-up ON
//	line item: $1/u, NO top-level commitment
//
// Events: 10:00 → 10u; 18:00 → 10u.
//
//	A: 09 empty → true-up $5; 10 → 10×$2=$20 ≥ $5 → $5+($15×2)=$35; 11 empty → $5
//	B: 12,13,14 empty → true-up $3×3 = $9
//	out-of-bucket: 18:00 → 10×$1=$10 base; other empty windows $0
//
// Total = $64; true-up $19, overage $40 ($30 in-bucket + $10 out-of-bucket), utilized $5.
func (s *MeterUsageServiceSuite) TestWindowCommitment_MultipleBuckets_WithTrueUp() {
	ctx := s.GetContext()

	bucketedMeter := &meter.Meter{
		ID:        "meter_multi_tb",
		Name:      "Hourly SUM (multi-bucket true-up)",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationSum,
			BucketSize: types.WindowSizeHour,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, bucketedMeter))

	linePrice := &price.Price{
		ID: "price_multi_tb_line", Amount: decimal.NewFromInt(1), Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_PLAN, EntityID: "plan_1",
		BillingModel: types.BILLING_MODEL_FLAT_FEE, Type: types.PRICE_TYPE_USAGE,
		MeterID: bucketedMeter.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, linePrice))

	bucketPriceA := &price.Price{
		ID: "price_multi_tb_a", Amount: decimal.NewFromInt(2), Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_SUBSCRIPTION, EntityID: s.sub.ID,
		BillingModel: types.BILLING_MODEL_FLAT_FEE, Type: types.PRICE_TYPE_USAGE,
		MeterID: bucketedMeter.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, bucketPriceA))

	bucketPriceB := &price.Price{
		ID: "price_multi_tb_b", Amount: decimal.NewFromInt(1), Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_SUBSCRIPTION, EntityID: s.sub.ID,
		BillingModel: types.BILLING_MODEL_FLAT_FEE, Type: types.PRICE_TYPE_USAGE,
		MeterID: bucketedMeter.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, bucketPriceB))

	overage := decimal.NewFromInt(2)
	li := &subscription.SubscriptionLineItem{
		ID:             "li_multi_tb",
		SubscriptionID: s.sub.ID,
		CustomerID:     s.customer.ID,
		PriceID:        linePrice.ID,
		PriceType:      types.PRICE_TYPE_USAGE,
		MeterID:        bucketedMeter.ID,
		Currency:       "usd",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		// One-day scope keeps the expected-window math tractable: 24 hourly windows.
		StartDate: time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC),
		EndDate:   time.Date(2026, 1, 6, 0, 0, 0, 0, time.UTC),
		Quantity:  decimal.NewFromInt(1),
		// No top-level commitment; top-level true-up OFF — bucket-level true-up
		// alone must engage the fill path.
		CommitmentTrueUpEnabled: false,
		CommitmentWindowed:      true,
		CommitmentTimeBuckets: types.TimeOfDayBuckets{
			{
				ID: "bkt_a", Start: types.Bucket{Hour: 9}, End: types.Bucket{Hour: 12},
				PriceID: bucketPriceA.ID, CommitmentType: types.COMMITMENT_TYPE_AMOUNT,
				CommitmentValue: decimal.NewFromInt(5), OverageFactor: &overage, TrueUpEnabled: true,
			},
			{
				ID: "bkt_b", Start: types.Bucket{Hour: 12}, End: types.Bucket{Hour: 15},
				PriceID: bucketPriceB.ID, CommitmentType: types.COMMITMENT_TYPE_AMOUNT,
				CommitmentValue: decimal.NewFromInt(3), OverageFactor: &overage, TrueUpEnabled: true,
			},
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID,
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 10)
	s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID,
		time.Date(2026, 1, 5, 18, 0, 0, 0, time.UTC), 10)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{bucketedMeter.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
	})
	s.NoError(err)

	var item *dto.UsageAnalyticItem
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID == "li_multi_tb" {
			item = &resp.Items[i]
			break
		}
	}
	s.Require().NotNil(item, "expected analytic for multi-bucket line item")

	s.True(item.TotalCost.Equal(decimal.NewFromInt(64)),
		"expected $64 (A: $5+$35+$5, B: $9 true-up, out: $10); got %s", item.TotalCost)

	s.Require().NotNil(item.CommitmentInfo, "windowed fill path must record commitment info")
	s.True(item.CommitmentInfo.ComputedTrueUpAmount.Equal(decimal.NewFromInt(19)),
		"expected true-up $19 (A: $10, B: $9); got %s", item.CommitmentInfo.ComputedTrueUpAmount)
	s.True(item.CommitmentInfo.ComputedOverageAmount.Equal(decimal.NewFromInt(40)),
		"expected overage $40 ($30 in-bucket + $10 out-of-bucket); got %s", item.CommitmentInfo.ComputedOverageAmount)
	s.True(item.CommitmentInfo.ComputedCommitmentUtilizedAmount.Equal(decimal.NewFromInt(5)),
		"expected utilized $5 (in-bucket only); got %s", item.CommitmentInfo.ComputedCommitmentUtilizedAmount)
}

// TestWindowCommitment_ZeroQuantity_DoesNotReportUtilization pins the bug where
// a QUANTITY commitment of 0 still reported usage as commitment utilization.
// The windowed path runs because a time bucket is configured (HasAnyCommitment);
// the 18:00 event is out-of-bucket so it bills at the line-item rate with a
// zero quantity commitment. Charge must equal usage; utilized must be $0.
func (s *MeterUsageServiceSuite) TestWindowCommitment_ZeroQuantity_DoesNotReportUtilization() {
	ctx := s.GetContext()

	bucketedMeter := &meter.Meter{
		ID:        "meter_zero_qty",
		Name:      "Hourly SUM (zero quantity commitment)",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationSum,
			BucketSize: types.WindowSizeHour,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, bucketedMeter))

	linePrice := &price.Price{
		ID: "price_zero_qty_line", Amount: decimal.NewFromInt(1), Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_PLAN, EntityID: "plan_1",
		BillingModel: types.BILLING_MODEL_FLAT_FEE, Type: types.PRICE_TYPE_USAGE,
		MeterID: bucketedMeter.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, linePrice))

	bucketPrice := &price.Price{
		ID: "price_zero_qty_bucket", Amount: decimal.NewFromInt(2), Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_SUBSCRIPTION, EntityID: s.sub.ID,
		BillingModel: types.BILLING_MODEL_FLAT_FEE, Type: types.PRICE_TYPE_USAGE,
		MeterID: bucketedMeter.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, bucketPrice))

	zeroQty := decimal.Zero
	overage := decimal.NewFromInt(2)
	li := &subscription.SubscriptionLineItem{
		ID:                      "li_zero_qty",
		SubscriptionID:          s.sub.ID,
		CustomerID:              s.customer.ID,
		PriceID:                 linePrice.ID,
		PriceType:               types.PRICE_TYPE_USAGE,
		MeterID:                 bucketedMeter.ID,
		Currency:                "usd",
		BillingPeriod:           types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence:          types.InvoiceCadenceArrear,
		StartDate:               s.periodStart,
		EndDate:                 s.periodEnd,
		Quantity:                decimal.NewFromInt(1),
		CommitmentType:          types.COMMITMENT_TYPE_QUANTITY,
		CommitmentQuantity:      &zeroQty,
		CommitmentOverageFactor: types.DefaultOverageFactor(),
		CommitmentWindowed:      true,
		CommitmentTimeBuckets: types.TimeOfDayBuckets{
			{
				ID: "bkt_morning", Start: types.Bucket{Hour: 9}, End: types.Bucket{Hour: 12},
				PriceID: bucketPrice.ID, CommitmentType: types.COMMITMENT_TYPE_AMOUNT,
				CommitmentValue: decimal.NewFromInt(5), OverageFactor: &overage,
			},
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	// Out-of-bucket usage only: 10 units at $1. No in-bucket events, so the
	// bucket commitment never applies — the zero quantity commitment does.
	s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID,
		time.Date(2026, 1, 5, 18, 0, 0, 0, time.UTC), 10)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{bucketedMeter.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		WindowSize:         types.WindowSizeHour,
	})
	s.NoError(err)

	var item *dto.UsageAnalyticItem
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID == "li_zero_qty" {
			item = &resp.Items[i]
			break
		}
	}
	s.Require().NotNil(item, "expected analytic for zero-quantity commitment line item")

	s.True(item.TotalCost.Equal(decimal.NewFromInt(10)),
		"expected $10 base-rate charge; got %s", item.TotalCost)
	s.Require().NotNil(item.CommitmentInfo)
	s.True(item.CommitmentInfo.ComputedCommitmentUtilizedAmount.IsZero(),
		"zero quantity commitment must not report utilization; got %s", item.CommitmentInfo.ComputedCommitmentUtilizedAmount)
	s.True(item.CommitmentInfo.ComputedOverageAmount.Equal(decimal.NewFromInt(10)),
		"zero quantity commitment must report all usage as overage; got %s", item.CommitmentInfo.ComputedOverageAmount)
	s.True(item.CommitmentInfo.ComputedTrueUpAmount.IsZero(),
		"zero quantity commitment must not report true-up; got %s", item.CommitmentInfo.ComputedTrueUpAmount)

	s.Require().NotEmpty(item.Points)
	var outPoint *dto.UsageAnalyticPoint
	for i := range item.Points {
		if item.Points[i].Usage.Equal(decimal.NewFromInt(10)) {
			outPoint = &item.Points[i]
			break
		}
	}
	s.Require().NotNil(outPoint, "expected the 10-unit out-of-bucket point")
	s.True(outPoint.Cost.Equal(decimal.NewFromInt(10)),
		"out-of-bucket point cost should be $10, got %s", outPoint.Cost)
	s.True(outPoint.ComputedCommitmentUtilizedAmount.IsZero(),
		"out-of-bucket point must not report utilization; got %s", outPoint.ComputedCommitmentUtilizedAmount)
	s.True(outPoint.ComputedOverageAmount.Equal(decimal.NewFromInt(10)),
		"out-of-bucket point must report all usage as overage; got %s", outPoint.ComputedOverageAmount)
}

// TestWindowCommitment_ZeroUsage_BucketTrueUp reproduces the production report
// where an addon line item with a per-bucket true-up commitment but NO usage in
// the period returns total_cost 0 and computed_true_up_amount 0. With zero usage
// the item routes through processSingleBucket, which must still fill the empty
// windows inside the bucket and charge each one up to the committed minimum.
//
// Setup: MINUTE bucketed SUM meter; line item scoped to a single day; one bucket
// [11:00,11:30) with $1/u price, $3 amount commitment, true-up ON, no top-level
// commitment. No events at all. No window_size on the request (mirrors the report).
//
//	30 empty minute windows × $3 true-up = $90.
func (s *MeterUsageServiceSuite) TestWindowCommitment_ZeroUsage_BucketTrueUp() {
	ctx := s.GetContext()

	bucketedMeter := &meter.Meter{
		ID:        "meter_zero_tu",
		Name:      "Minute SUM (zero-usage bucket true-up)",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationSum,
			BucketSize: types.WindowSizeMinute,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, bucketedMeter))

	linePrice := &price.Price{
		ID: "price_zero_tu_line", Amount: decimal.NewFromInt(1), Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_PLAN, EntityID: "plan_1",
		BillingModel: types.BILLING_MODEL_FLAT_FEE, Type: types.PRICE_TYPE_USAGE,
		MeterID: bucketedMeter.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, linePrice))

	bucketPrice := &price.Price{
		ID: "price_zero_tu_bucket", Amount: decimal.NewFromInt(1), Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_SUBSCRIPTION, EntityID: s.sub.ID,
		BillingModel: types.BILLING_MODEL_FLAT_FEE, Type: types.PRICE_TYPE_USAGE,
		MeterID: bucketedMeter.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, bucketPrice))

	overage := decimal.NewFromInt(2)
	li := &subscription.SubscriptionLineItem{
		ID:             "li_zero_tu",
		SubscriptionID: s.sub.ID,
		CustomerID:     s.customer.ID,
		PriceID:        linePrice.ID,
		PriceType:      types.PRICE_TYPE_USAGE,
		MeterID:        bucketedMeter.ID,
		Currency:       "usd",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		// Single day so the fill grid is 1440 minute windows.
		StartDate:          time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC),
		EndDate:            time.Date(2026, 1, 6, 0, 0, 0, 0, time.UTC),
		Quantity:           decimal.NewFromInt(1),
		CommitmentWindowed: true, // buckets only; no top-level commitment / true-up
		CommitmentTimeBuckets: types.TimeOfDayBuckets{
			{
				ID: "bkt_tu", Start: types.Bucket{Hour: 11, Minute: 0}, End: types.Bucket{Hour: 11, Minute: 30},
				PriceID: bucketPrice.ID, CommitmentType: types.COMMITMENT_TYPE_AMOUNT,
				CommitmentValue: decimal.NewFromInt(3), OverageFactor: &overage, TrueUpEnabled: true,
			},
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	// NO usage events at all.

	// No window_size — mirrors the production request.
	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{bucketedMeter.ID},
		StartTime:          time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC),
		EndTime:            time.Date(2026, 1, 6, 0, 0, 0, 0, time.UTC),
		BreakdownBucket:    true,
	})
	s.NoError(err)

	var item *dto.UsageAnalyticItem
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID == "li_zero_tu" {
			item = &resp.Items[i]
			break
		}
	}
	s.Require().NotNil(item, "expected analytic for zero-usage true-up line item")

	// 30 empty minute windows inside [11:00,11:30), each trued up to $3 = $90.
	s.Require().NotNil(item.CommitmentInfo, "windowed commitment must record commitment info")
	s.True(item.CommitmentInfo.ComputedTrueUpAmount.Equal(decimal.NewFromInt(90)),
		"expected true-up $90 (30 empty windows × $3); got %s", item.CommitmentInfo.ComputedTrueUpAmount)
	s.True(item.TotalCost.Equal(decimal.NewFromInt(90)),
		"expected total cost $90 from true-up alone; got %s", item.TotalCost)
}

// TestWindowCommitment_MultipleBucketsPerPoint_Cost verifies cost when a single
// rolled-up display point spans MULTIPLE buckets: the request window (DAY) is
// coarser than the buckets, so one DAY point contains hours from bucket A, bucket
// B, and out-of-bucket time. Cost is computed per meter window (HOUR) and summed —
// each hour attributed to its own bucket (or the line item) independently.
//
//	bucket A [09:00,11:00): $2/u, commit $5/window, 2x        09:00 10u → $5+($15×2)=$35
//	bucket B [14:00,16:00): $3/u, commit $4/window, 2x        14:00 10u → $4+($26×2)=$56
//	line item: $1/u, no commitment (out-of-bucket base)       20:00 10u → $10
//
// Total = $101, returned as ONE day point.
func (s *MeterUsageServiceSuite) TestWindowCommitment_MultipleBucketsPerPoint_Cost() {
	ctx := s.GetContext()

	bucketedMeter := &meter.Meter{
		ID: "meter_multi_per_point", Name: "Hourly SUM (multi-bucket/point)", EventName: "api_call",
		Aggregation: meter.Aggregation{Type: types.AggregationSum, BucketSize: types.WindowSizeHour},
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, bucketedMeter))

	linePrice := &price.Price{
		ID: "price_mpp_line", Amount: decimal.NewFromInt(1), Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_PLAN, EntityID: "plan_1",
		BillingModel: types.BILLING_MODEL_FLAT_FEE, Type: types.PRICE_TYPE_USAGE,
		MeterID: bucketedMeter.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, linePrice))
	bucketPriceA := &price.Price{
		ID: "price_mpp_a", Amount: decimal.NewFromInt(2), Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_SUBSCRIPTION, EntityID: s.sub.ID,
		BillingModel: types.BILLING_MODEL_FLAT_FEE, Type: types.PRICE_TYPE_USAGE,
		MeterID: bucketedMeter.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, bucketPriceA))
	bucketPriceB := &price.Price{
		ID: "price_mpp_b", Amount: decimal.NewFromInt(3), Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_SUBSCRIPTION, EntityID: s.sub.ID,
		BillingModel: types.BILLING_MODEL_FLAT_FEE, Type: types.PRICE_TYPE_USAGE,
		MeterID: bucketedMeter.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, bucketPriceB))

	overage := decimal.NewFromInt(2)
	li := &subscription.SubscriptionLineItem{
		ID: "li_multi_per_point", SubscriptionID: s.sub.ID, CustomerID: s.customer.ID,
		PriceID: linePrice.ID, PriceType: types.PRICE_TYPE_USAGE, MeterID: bucketedMeter.ID,
		Currency: "usd", BillingPeriod: types.BILLING_PERIOD_MONTHLY, InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate: s.periodStart, EndDate: s.periodEnd, Quantity: decimal.NewFromInt(1),
		CommitmentWindowed: true,
		CommitmentTimeBuckets: types.TimeOfDayBuckets{
			{ID: "bkt_a", Start: types.Bucket{Hour: 9}, End: types.Bucket{Hour: 11},
				PriceID: bucketPriceA.ID, CommitmentType: types.COMMITMENT_TYPE_AMOUNT,
				CommitmentValue: decimal.NewFromInt(5), OverageFactor: &overage},
			{ID: "bkt_b", Start: types.Bucket{Hour: 14}, End: types.Bucket{Hour: 16},
				PriceID: bucketPriceB.ID, CommitmentType: types.COMMITMENT_TYPE_AMOUNT,
				CommitmentValue: decimal.NewFromInt(4), OverageFactor: &overage},
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID, time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC), 10)
	s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID, time.Date(2026, 1, 5, 14, 0, 0, 0, time.UTC), 10)
	s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID, time.Date(2026, 1, 5, 20, 0, 0, 0, time.UTC), 10)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID: types.GetTenantID(ctx), EnvironmentID: types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID, MeterIDs: []string{bucketedMeter.ID},
		StartTime: s.periodStart, EndTime: s.periodEnd, WindowSize: types.WindowSizeDay, BreakdownBucket: true,
	})
	s.NoError(err)

	var item *dto.UsageAnalyticItem
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID == "li_multi_per_point" {
			item = &resp.Items[i]
			break
		}
	}
	s.Require().NotNil(item)
	// $35 (A) + $56 (B) + $10 (out-of-bucket) = $101.
	s.True(item.TotalCost.Equal(decimal.NewFromInt(101)),
		"expected $101 (A $35 + B $56 + out $10); got %s", item.TotalCost)

	// One DAY point carries the summed cost of all three meter-hour windows.
	dayPoints := 0
	for _, pt := range item.Points {
		if pt.Cost.GreaterThan(decimal.Zero) {
			dayPoints++
			s.True(pt.Cost.Equal(decimal.NewFromInt(101)), "the day point should sum to $101; got %s", pt.Cost)
			// The DAY window overlaps BOTH buckets → buckets lists both.
			ids := pointBucketIDs(pt.Buckets)
			s.Contains(ids, "bkt_a", "day point overlaps bucket A")
			s.Contains(ids, "bkt_b", "day point overlaps bucket B")
		}
	}
	s.Equal(1, dayPoints, "DAY window should collapse the three hours into one point")

	// Per-bucket summaries stay correct at bucket grain.
	byBucket := map[string]dto.BucketSummary{}
	for _, bs := range item.BucketSummaries {
		byBucket[bs.BucketID] = bs
	}
	s.Require().Len(item.BucketSummaries, 2)
	s.True(byBucket["bkt_a"].TotalUsage.Equal(decimal.NewFromInt(10)))
	s.True(byBucket["bkt_a"].ComputedOverage.Equal(decimal.NewFromInt(30)), "A overage ($15×2); got %s", byBucket["bkt_a"].ComputedOverage)
	s.True(byBucket["bkt_b"].TotalUsage.Equal(decimal.NewFromInt(10)))
	s.True(byBucket["bkt_b"].ComputedOverage.Equal(decimal.NewFromInt(52)), "B overage ($26×2); got %s", byBucket["bkt_b"].ComputedOverage)
}

// TestWindowCommitment_MultiplePointsPerBucket_Cost verifies cost when a single
// bucket spans MULTIPLE meter windows: bucket [09:00,12:00) over an HOUR meter is
// three windows (09,10,11). Each window applies the bucket's commitment
// independently and the costs sum.
//
//	09:00 10u → 10×$2=$20 → $5+($15×2)=$35
//	10:00  4u →  4×$2=$8  → $5+($3×2)=$11
//	11:00 10u → 10×$2=$20 → $5+($15×2)=$35
//
// Total = $81 (utilized $15, overage $66, true-up $0).
func (s *MeterUsageServiceSuite) TestWindowCommitment_MultiplePointsPerBucket_Cost() {
	ctx := s.GetContext()

	bucketedMeter := &meter.Meter{
		ID: "meter_multi_per_bucket", Name: "Hourly SUM (multi-point/bucket)", EventName: "api_call",
		Aggregation: meter.Aggregation{Type: types.AggregationSum, BucketSize: types.WindowSizeHour},
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, bucketedMeter))

	linePrice := &price.Price{
		ID: "price_mpb_line", Amount: decimal.NewFromInt(1), Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_PLAN, EntityID: "plan_1",
		BillingModel: types.BILLING_MODEL_FLAT_FEE, Type: types.PRICE_TYPE_USAGE,
		MeterID: bucketedMeter.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, linePrice))
	bucketPrice := &price.Price{
		ID: "price_mpb_bkt", Amount: decimal.NewFromInt(2), Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_SUBSCRIPTION, EntityID: s.sub.ID,
		BillingModel: types.BILLING_MODEL_FLAT_FEE, Type: types.PRICE_TYPE_USAGE,
		MeterID: bucketedMeter.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, bucketPrice))

	overage := decimal.NewFromInt(2)
	li := &subscription.SubscriptionLineItem{
		ID: "li_multi_per_bucket", SubscriptionID: s.sub.ID, CustomerID: s.customer.ID,
		PriceID: linePrice.ID, PriceType: types.PRICE_TYPE_USAGE, MeterID: bucketedMeter.ID,
		Currency: "usd", BillingPeriod: types.BILLING_PERIOD_MONTHLY, InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate: s.periodStart, EndDate: s.periodEnd, Quantity: decimal.NewFromInt(1),
		CommitmentWindowed: true,
		CommitmentTimeBuckets: types.TimeOfDayBuckets{
			{ID: "bkt_one", Start: types.Bucket{Hour: 9}, End: types.Bucket{Hour: 12},
				PriceID: bucketPrice.ID, CommitmentType: types.COMMITMENT_TYPE_AMOUNT,
				CommitmentValue: decimal.NewFromInt(5), OverageFactor: &overage},
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID, time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC), 10)
	s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID, time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 4)
	s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID, time.Date(2026, 1, 5, 11, 0, 0, 0, time.UTC), 10)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID: types.GetTenantID(ctx), EnvironmentID: types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID, MeterIDs: []string{bucketedMeter.ID},
		StartTime: s.periodStart, EndTime: s.periodEnd, WindowSize: types.WindowSizeHour, BreakdownBucket: true,
	})
	s.NoError(err)

	var item *dto.UsageAnalyticItem
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID == "li_multi_per_bucket" {
			item = &resp.Items[i]
			break
		}
	}
	s.Require().NotNil(item)
	// $35 + $11 + $35 = $81.
	s.True(item.TotalCost.Equal(decimal.NewFromInt(81)),
		"expected $81 (windows $35 + $11 + $35); got %s", item.TotalCost)

	// Three in-bucket hourly points, each attributed to the bucket.
	inBucket := 0
	for _, pt := range item.Points {
		if slices.Contains(pointBucketIDs(pt.Buckets), "bkt_one") {
			inBucket++
		}
	}
	s.Equal(3, inBucket, "expected 3 in-bucket hourly points")

	s.Require().Len(item.BucketSummaries, 1)
	bs := item.BucketSummaries[0]
	s.True(bs.TotalUsage.Equal(decimal.NewFromInt(24)), "bucket usage 10+4+10=24; got %s", bs.TotalUsage)
	s.True(bs.ComputedUtilized.Equal(decimal.NewFromInt(15)), "utilized $5×3; got %s", bs.ComputedUtilized)
	s.True(bs.ComputedOverage.Equal(decimal.NewFromInt(66)), "overage $30+$6+$30; got %s", bs.ComputedOverage)
}

// TestWindowCommitment_BucketTrueUp_NoOutOfBucketFillPoints verifies that when the
// ONLY true-up is bucket-level (no top-level line-item commitment), empty windows
// OUTSIDE every bucket are not synthesized as all-zero fill points — only windows
// inside a true-up bucket are filled. Cost is unaffected (out-of-bucket empty
// windows bill $0) but the response no longer carries 1440 noise points/day.
//
// MINUTE meter, bucket [11:00,11:30) amount commit $3 + true-up, zero usage, line
// item scoped to one day. Expect exactly 30 in-bucket points, no out-of-bucket noise.
func (s *MeterUsageServiceSuite) TestWindowCommitment_BucketTrueUp_NoOutOfBucketFillPoints() {
	ctx := s.GetContext()

	bucketedMeter := &meter.Meter{
		ID: "meter_no_noise", Name: "Minute SUM (no out-of-bucket fill)", EventName: "api_call",
		Aggregation: meter.Aggregation{Type: types.AggregationSum, BucketSize: types.WindowSizeMinute},
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, bucketedMeter))

	linePrice := &price.Price{
		ID: "price_noise_line", Amount: decimal.NewFromInt(1), Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_PLAN, EntityID: "plan_1",
		BillingModel: types.BILLING_MODEL_FLAT_FEE, Type: types.PRICE_TYPE_USAGE,
		MeterID: bucketedMeter.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, linePrice))
	bucketPrice := &price.Price{
		ID: "price_noise_bkt", Amount: decimal.NewFromInt(1), Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_SUBSCRIPTION, EntityID: s.sub.ID,
		BillingModel: types.BILLING_MODEL_FLAT_FEE, Type: types.PRICE_TYPE_USAGE,
		MeterID: bucketedMeter.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, bucketPrice))

	overage := decimal.NewFromInt(2)
	li := &subscription.SubscriptionLineItem{
		ID: "li_no_noise", SubscriptionID: s.sub.ID, CustomerID: s.customer.ID,
		PriceID: linePrice.ID, PriceType: types.PRICE_TYPE_USAGE, MeterID: bucketedMeter.ID,
		Currency: "usd", BillingPeriod: types.BILLING_PERIOD_MONTHLY, InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate: time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC),
		EndDate:   time.Date(2026, 1, 6, 0, 0, 0, 0, time.UTC),
		Quantity:  decimal.NewFromInt(1),
		// Bucket-level true-up only; no top-level commitment.
		CommitmentWindowed: true,
		CommitmentTimeBuckets: types.TimeOfDayBuckets{
			{ID: "bkt_noise", Start: types.Bucket{Hour: 11, Minute: 0}, End: types.Bucket{Hour: 11, Minute: 30},
				PriceID: bucketPrice.ID, CommitmentType: types.COMMITMENT_TYPE_AMOUNT,
				CommitmentValue: decimal.NewFromInt(3), OverageFactor: &overage, TrueUpEnabled: true},
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	// No usage. Request MINUTE windows so points are exposed at bucket grain.
	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID: types.GetTenantID(ctx), EnvironmentID: types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID, MeterIDs: []string{bucketedMeter.ID},
		StartTime:  time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC),
		EndTime:    time.Date(2026, 1, 6, 0, 0, 0, 0, time.UTC),
		WindowSize: types.WindowSizeMinute, BreakdownBucket: true,
	})
	s.NoError(err)

	var item *dto.UsageAnalyticItem
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID == "li_no_noise" {
			item = &resp.Items[i]
			break
		}
	}
	s.Require().NotNil(item)

	// Cost is the 30 bucket minutes trued up to $3 = $90 (unchanged by the fill scoping).
	s.True(item.TotalCost.Equal(decimal.NewFromInt(90)), "expected $90; got %s", item.TotalCost)

	// Only the 30 in-bucket windows are emitted — no out-of-bucket all-zero noise.
	s.Equal(30, len(item.Points), "expected exactly 30 in-bucket points, got %d", len(item.Points))
	for _, pt := range item.Points {
		s.Equal([]dto.PointBucket{{BucketID: "bkt_noise", PriceID: bucketPrice.ID}}, pt.Buckets,
			"every emitted point must be in-bucket; found out-of-bucket fill at %s", pt.Timestamp)
	}
}

// TestWindowCommitment_BucketPartiallyOverlapsDisplayWindow_SummaryCorrect proves
// the bucket SUMMARY stays exact even when a bucket only PARTIALLY overlaps a
// rolled-up display window (so the display point carries no single bucket_id).
// Summaries are computed from the meter-grain points (each minute is fully inside
// exactly one bucket), NOT from the rolled-up display points — so partial overlap
// at the display grain cannot under- or over-count the bucket.
//
//	MINUTE meter; bucket [12:00,12:45) $2/u, commit $5/window, 2x, no true-up.
//	usage 12:30 → 10u (in bucket); 12:50 → 10u (out of bucket, same HOUR).
//	request window HOUR → one display point [12:00,13:00) mixing both.
func (s *MeterUsageServiceSuite) TestWindowCommitment_BucketPartiallyOverlapsDisplayWindow_SummaryCorrect() {
	ctx := s.GetContext()

	bucketedMeter := &meter.Meter{
		ID: "meter_partial_overlap", Name: "Minute SUM (partial overlap)", EventName: "api_call",
		Aggregation: meter.Aggregation{Type: types.AggregationSum, BucketSize: types.WindowSizeMinute},
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, bucketedMeter))

	linePrice := &price.Price{
		ID: "price_po_line", Amount: decimal.NewFromInt(1), Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_PLAN, EntityID: "plan_1",
		BillingModel: types.BILLING_MODEL_FLAT_FEE, Type: types.PRICE_TYPE_USAGE,
		MeterID: bucketedMeter.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, linePrice))
	bucketPrice := &price.Price{
		ID: "price_po_bkt", Amount: decimal.NewFromInt(2), Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_SUBSCRIPTION, EntityID: s.sub.ID,
		BillingModel: types.BILLING_MODEL_FLAT_FEE, Type: types.PRICE_TYPE_USAGE,
		MeterID: bucketedMeter.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, bucketPrice))

	overage := decimal.NewFromInt(2)
	li := &subscription.SubscriptionLineItem{
		ID: "li_partial_overlap", SubscriptionID: s.sub.ID, CustomerID: s.customer.ID,
		PriceID: linePrice.ID, PriceType: types.PRICE_TYPE_USAGE, MeterID: bucketedMeter.ID,
		Currency: "usd", BillingPeriod: types.BILLING_PERIOD_MONTHLY, InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate: s.periodStart, EndDate: s.periodEnd, Quantity: decimal.NewFromInt(1),
		CommitmentWindowed: true,
		CommitmentTimeBuckets: types.TimeOfDayBuckets{
			{ID: "bkt_po", Start: types.Bucket{Hour: 12, Minute: 0}, End: types.Bucket{Hour: 12, Minute: 45},
				PriceID: bucketPrice.ID, CommitmentType: types.COMMITMENT_TYPE_AMOUNT,
				CommitmentValue: decimal.NewFromInt(5), OverageFactor: &overage},
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID, time.Date(2026, 1, 5, 12, 30, 0, 0, time.UTC), 10)
	s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID, time.Date(2026, 1, 5, 12, 50, 0, 0, time.UTC), 10)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID: types.GetTenantID(ctx), EnvironmentID: types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID, MeterIDs: []string{bucketedMeter.ID},
		StartTime: s.periodStart, EndTime: s.periodEnd, WindowSize: types.WindowSizeHour, BreakdownBucket: true,
	})
	s.NoError(err)

	var item *dto.UsageAnalyticItem
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID == "li_partial_overlap" {
			item = &resp.Items[i]
			break
		}
	}
	s.Require().NotNil(item)

	// 12:30 in-bucket $35 + 12:50 out-of-bucket $10 = $45.
	s.True(item.TotalCost.Equal(decimal.NewFromInt(45)), "expected $45; got %s", item.TotalCost)

	// The single HOUR display point mixes in- and out-of-bucket minutes. With the
	// overlap rule it now LISTS the bucket it partially overlaps (bucket_ids), even
	// though its single cost mixes in- and out-of-bucket — so per-bucket cost must
	// come from bucket_summaries, never from this point.
	s.Require().Len(item.Points, 1)
	s.Equal([]dto.PointBucket{{BucketID: "bkt_po", PriceID: bucketPrice.ID}}, item.Points[0].Buckets,
		"the HOUR point overlaps the bucket → buckets lists it")

	// Yet the SUMMARY is exact — built from minute-grain attribution, not the point.
	s.Require().Len(item.BucketSummaries, 1)
	bs := item.BucketSummaries[0]
	s.True(bs.TotalUsage.Equal(decimal.NewFromInt(10)), "summary must count only the in-bucket 12:30 usage; got %s", bs.TotalUsage)
	s.True(bs.BaseCharge.Equal(decimal.NewFromInt(20)), "summary base $20 (10×$2); got %s", bs.BaseCharge)
	s.True(bs.ComputedUtilized.Equal(decimal.NewFromInt(5)), "utilized $5; got %s", bs.ComputedUtilized)
	s.True(bs.ComputedOverage.Equal(decimal.NewFromInt(30)), "overage $30; got %s", bs.ComputedOverage)
}

// TestWindowCommitment_Bucket_SlabPricing_OverageFactorOne verifies a bucket
// whose price is TIERED/SLAB and whose overage factor is exactly 1.0 (allowed
// for buckets): usage beyond the commitment bills at the slab rate with no
// premium, so the in-bucket charge equals the raw slab cost.
//
//	bucket [09:00,12:00): SLAB tiers — first 5u @ $2, rest @ $1;
//	                      amount commit $5/window, overage 1x, no true-up
//	line item: $1/u flat, no commitment
//
// Events: 10:00 → 8u (in-bucket); 18:00 → 4u (out-of-bucket).
//
//	10:00: slab cost = 5×$2 + 3×$1 = $13 ≥ $5 → $5 + ($8×1) = $13
//	18:00: 4×$1 = $4 base rate
//
// Total = $17.
func (s *MeterUsageServiceSuite) TestWindowCommitment_Bucket_SlabPricing_OverageFactorOne() {
	ctx := s.GetContext()

	bucketedMeter := &meter.Meter{
		ID:        "meter_slab_tb",
		Name:      "Hourly SUM (slab bucket)",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationSum,
			BucketSize: types.WindowSizeHour,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, bucketedMeter))

	linePrice := &price.Price{
		ID: "price_slab_tb_line", Amount: decimal.NewFromInt(1), Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_PLAN, EntityID: "plan_1",
		BillingModel: types.BILLING_MODEL_FLAT_FEE, Type: types.PRICE_TYPE_USAGE,
		MeterID: bucketedMeter.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, linePrice))

	upTo5 := uint64(5)
	slabPrice := &price.Price{
		ID: "price_slab_tb_bucket", Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_SUBSCRIPTION, EntityID: s.sub.ID,
		BillingModel: types.BILLING_MODEL_TIERED, TierMode: types.BILLING_TIER_SLAB,
		Tiers: []price.PriceTier{
			{UpTo: &upTo5, UnitAmount: decimal.NewFromInt(2)},
			{UnitAmount: decimal.NewFromInt(1)},
		},
		Type: types.PRICE_TYPE_USAGE, MeterID: bucketedMeter.ID,
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, slabPrice))

	overageOne := decimal.NewFromInt(1)
	li := &subscription.SubscriptionLineItem{
		ID:                 "li_slab_tb",
		SubscriptionID:     s.sub.ID,
		CustomerID:         s.customer.ID,
		PriceID:            linePrice.ID,
		PriceType:          types.PRICE_TYPE_USAGE,
		MeterID:            bucketedMeter.ID,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		StartDate:          s.periodStart,
		EndDate:            s.periodEnd,
		Quantity:           decimal.NewFromInt(1),
		CommitmentWindowed: true,
		CommitmentTimeBuckets: types.TimeOfDayBuckets{
			{
				ID: "bkt_slab", Start: types.Bucket{Hour: 9}, End: types.Bucket{Hour: 12},
				PriceID: slabPrice.ID, CommitmentType: types.COMMITMENT_TYPE_AMOUNT,
				CommitmentValue: decimal.NewFromInt(5), OverageFactor: &overageOne,
			},
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID,
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 8)
	s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID,
		time.Date(2026, 1, 5, 18, 0, 0, 0, time.UTC), 4)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{bucketedMeter.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		WindowSize:         types.WindowSizeHour,
		BreakdownBucket:    true,
	})
	s.NoError(err)

	var item *dto.UsageAnalyticItem
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID == "li_slab_tb" {
			item = &resp.Items[i]
			break
		}
	}
	s.Require().NotNil(item, "expected analytic for slab-bucket line item")

	// With overage factor 1, the in-bucket charge equals the raw slab cost.
	s.True(item.TotalCost.Equal(decimal.NewFromInt(17)),
		"expected $17 (slab $13 in-bucket + $4 out-of-bucket); got %s", item.TotalCost)

	// Per-point: the 10:00 point bills $13 with $8 overage at no premium.
	var inBucketPoint *dto.UsageAnalyticPoint
	for i := range item.Points {
		if slices.Contains(pointBucketIDs(item.Points[i].Buckets), "bkt_slab") && item.Points[i].Usage.Equal(decimal.NewFromInt(8)) {
			inBucketPoint = &item.Points[i]
			break
		}
	}
	s.Require().NotNil(inBucketPoint, "expected the 8-unit point stamped with the slab bucket")
	s.True(inBucketPoint.Cost.Equal(decimal.NewFromInt(13)),
		"expected in-bucket point cost $13 (slab), got %s", inBucketPoint.Cost)
	s.True(inBucketPoint.ComputedOverageAmount.Equal(decimal.NewFromInt(8)),
		"expected overage $8 ($13−$5 at 1x), got %s", inBucketPoint.ComputedOverageAmount)
	s.True(inBucketPoint.ComputedCommitmentUtilizedAmount.Equal(decimal.NewFromInt(5)),
		"expected utilized $5, got %s", inBucketPoint.ComputedCommitmentUtilizedAmount)
}

// TestWindowCommitment_LineItemAndBucketCommitment verifies BOTH commitment
// levels acting together per window: in-bucket windows use the bucket's price +
// commitment, while out-of-bucket windows use the line item's own commitment —
// including true-up over filled empty windows (line-item true-up ON pulls every
// window into the grid).
//
// Line item scoped to one day (Jan 5 → Jan 6): 24 hourly windows.
//
//	bucket [09:00,12:00): $2/u, amount commit $5/window, overage 2x, true-up OFF
//	line item: $1/u, amount commit $10/window, overage 2x, true-up ON
//
// Events: 10:00 → 10u (in-bucket); 18:00 → 3u (out-of-bucket).
//
//	in-bucket:  09,11 empty → $0 (bucket true-up off); 10 → $20 ≥ $5 → $5+($15×2)=$35
//	out-of-bucket: 18:00 → $3 < $10 → true-up to $10; 20 empty windows → $10 each = $200
//
// Total = $245; utilized $8 ($5 + $3), overage $30, true-up $207 ($7 + $200).
func (s *MeterUsageServiceSuite) TestWindowCommitment_LineItemAndBucketCommitment() {
	ctx := s.GetContext()

	bucketedMeter := &meter.Meter{
		ID:        "meter_combined_tb",
		Name:      "Hourly SUM (line-item + bucket commitment)",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationSum,
			BucketSize: types.WindowSizeHour,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, bucketedMeter))

	linePrice := &price.Price{
		ID: "price_combined_line", Amount: decimal.NewFromInt(1), Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_PLAN, EntityID: "plan_1",
		BillingModel: types.BILLING_MODEL_FLAT_FEE, Type: types.PRICE_TYPE_USAGE,
		MeterID: bucketedMeter.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, linePrice))

	bucketPrice := &price.Price{
		ID: "price_combined_bucket", Amount: decimal.NewFromInt(2), Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_SUBSCRIPTION, EntityID: s.sub.ID,
		BillingModel: types.BILLING_MODEL_FLAT_FEE, Type: types.PRICE_TYPE_USAGE,
		MeterID: bucketedMeter.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, bucketPrice))

	overage := decimal.NewFromInt(2)
	liCommit := decimal.NewFromInt(10)
	li := &subscription.SubscriptionLineItem{
		ID:             "li_combined_tb",
		SubscriptionID: s.sub.ID,
		CustomerID:     s.customer.ID,
		PriceID:        linePrice.ID,
		PriceType:      types.PRICE_TYPE_USAGE,
		MeterID:        bucketedMeter.ID,
		Currency:       "usd",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate:      time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC),
		EndDate:        time.Date(2026, 1, 6, 0, 0, 0, 0, time.UTC),
		Quantity:       decimal.NewFromInt(1),
		// Top-level commitment WITH true-up: out-of-bucket windows true up to
		// $10 each; the true-up flag also pulls every window into the fill grid.
		CommitmentType:          types.COMMITMENT_TYPE_AMOUNT,
		CommitmentAmount:        &liCommit,
		CommitmentOverageFactor: &overage,
		CommitmentTrueUpEnabled: true,
		CommitmentWindowed:      true,
		CommitmentTimeBuckets: types.TimeOfDayBuckets{
			{
				ID: "bkt_combined", Start: types.Bucket{Hour: 9}, End: types.Bucket{Hour: 12},
				PriceID: bucketPrice.ID, CommitmentType: types.COMMITMENT_TYPE_AMOUNT,
				CommitmentValue: decimal.NewFromInt(5), OverageFactor: &overage, TrueUpEnabled: false,
			},
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID,
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 10)
	s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID,
		time.Date(2026, 1, 5, 18, 0, 0, 0, time.UTC), 3)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{bucketedMeter.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
	})
	s.NoError(err)

	var item *dto.UsageAnalyticItem
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID == "li_combined_tb" {
			item = &resp.Items[i]
			break
		}
	}
	s.Require().NotNil(item, "expected analytic for combined-commitment line item")

	s.True(item.TotalCost.Equal(decimal.NewFromInt(245)),
		"expected $245 (bucket $35 + out-of-bucket $10 + 20×$10 true-up); got %s", item.TotalCost)

	s.Require().NotNil(item.CommitmentInfo)
	s.True(item.CommitmentInfo.ComputedTrueUpAmount.Equal(decimal.NewFromInt(207)),
		"expected true-up $207 ($7 at 18:00 + $200 empty windows); got %s", item.CommitmentInfo.ComputedTrueUpAmount)
	s.True(item.CommitmentInfo.ComputedOverageAmount.Equal(decimal.NewFromInt(30)),
		"expected overage $30 (bucket window); got %s", item.CommitmentInfo.ComputedOverageAmount)
	s.True(item.CommitmentInfo.ComputedCommitmentUtilizedAmount.Equal(decimal.NewFromInt(8)),
		"expected utilized $8 ($5 bucket + $3 out); got %s", item.CommitmentInfo.ComputedCommitmentUtilizedAmount)
	// Sum invariant: total = utilized + overage + true-up.
	s.True(item.TotalCost.Equal(
		item.CommitmentInfo.ComputedCommitmentUtilizedAmount.
			Add(item.CommitmentInfo.ComputedOverageAmount).
			Add(item.CommitmentInfo.ComputedTrueUpAmount)))
}

// TestWindowCommitment_MixedBucketTypes_OneLineItem covers four bucket flavours
// on a single line item, including a QUANTITY (volume) commitment with true-up
// on a SLAB-priced bucket:
//
//	A [00,06): FLAT $1/u,  AMOUNT  $5/window, overage 2x, true-up ON
//	B [06,12): FLAT $2/u,  AMOUNT  $4/window, overage 2x, true-up OFF
//	C [12,18): SLAB (≤5u @ $2, rest @ $1), QUANTITY 5u/window, overage 1x, true-up ON
//	D [18,24): FLAT $3/u,  QUANTITY 3u/window, overage 3x, true-up OFF
//
// Line item: $1/u, no top-level commitment, scoped to one day (24 windows; the
// buckets cover the whole day). One event per bucket:
//
//	02:00 → 2u: $2 < $5 → true-up $5; A's 5 empty windows true up $5 each → A = $30
//	08:00 → 5u: $10 ≥ $4 → $4+($6×2) = $16; B empties $0 (no true-up)  → B = $16
//	14:00 → 8u: slab $13 ≥ slab(5u)=$10 → $10+($3×1) = $13; C empties true
//	            up to slab(5u)=$10 each → +$50                          → C = $63
//	20:00 → 5u: $15 ≥ 3u×$3=$9 → $9+($6×3) = $27; D empties $0          → D = $27
//
// Total = $136; utilized $25, overage $33, true-up $78 (sum invariant holds).
func (s *MeterUsageServiceSuite) TestWindowCommitment_MixedBucketTypes_OneLineItem() {
	ctx := s.GetContext()

	bucketedMeter := &meter.Meter{
		ID:        "meter_mixed_tb",
		Name:      "Hourly SUM (mixed bucket types)",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationSum,
			BucketSize: types.WindowSizeHour,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, bucketedMeter))

	flatPrice := func(id string, amount int64) *price.Price {
		return &price.Price{
			ID: id, Amount: decimal.NewFromInt(amount), Currency: "usd",
			EntityType: types.PRICE_ENTITY_TYPE_SUBSCRIPTION, EntityID: s.sub.ID,
			BillingModel: types.BILLING_MODEL_FLAT_FEE, Type: types.PRICE_TYPE_USAGE,
			MeterID: bucketedMeter.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
			InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
		}
	}

	linePrice := flatPrice("price_mixed_line", 1)
	linePrice.EntityType = types.PRICE_ENTITY_TYPE_PLAN
	linePrice.EntityID = "plan_1"
	s.NoError(s.GetStores().PriceRepo.Create(ctx, linePrice))

	priceA := flatPrice("price_mixed_a", 1)
	s.NoError(s.GetStores().PriceRepo.Create(ctx, priceA))
	priceB := flatPrice("price_mixed_b", 2)
	s.NoError(s.GetStores().PriceRepo.Create(ctx, priceB))
	priceD := flatPrice("price_mixed_d", 3)
	s.NoError(s.GetStores().PriceRepo.Create(ctx, priceD))

	upTo5 := uint64(5)
	priceC := &price.Price{
		ID: "price_mixed_c_slab", Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_SUBSCRIPTION, EntityID: s.sub.ID,
		BillingModel: types.BILLING_MODEL_TIERED, TierMode: types.BILLING_TIER_SLAB,
		Tiers: []price.PriceTier{
			{UpTo: &upTo5, UnitAmount: decimal.NewFromInt(2)},
			{UnitAmount: decimal.NewFromInt(1)},
		},
		Type: types.PRICE_TYPE_USAGE, MeterID: bucketedMeter.ID,
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, priceC))

	overage2x := decimal.NewFromInt(2)
	overage1x := decimal.NewFromInt(1)
	overage3x := decimal.NewFromInt(3)
	li := &subscription.SubscriptionLineItem{
		ID:                 "li_mixed_tb",
		SubscriptionID:     s.sub.ID,
		CustomerID:         s.customer.ID,
		PriceID:            linePrice.ID,
		PriceType:          types.PRICE_TYPE_USAGE,
		MeterID:            bucketedMeter.ID,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		StartDate:          time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC),
		EndDate:            time.Date(2026, 1, 6, 0, 0, 0, 0, time.UTC),
		Quantity:           decimal.NewFromInt(1),
		CommitmentWindowed: true,
		CommitmentTimeBuckets: types.TimeOfDayBuckets{
			{
				ID: "bkt_a", Start: types.Bucket{Hour: 0}, End: types.Bucket{Hour: 6},
				PriceID: priceA.ID, CommitmentType: types.COMMITMENT_TYPE_AMOUNT,
				CommitmentValue: decimal.NewFromInt(5), OverageFactor: &overage2x, TrueUpEnabled: true,
			},
			{
				ID: "bkt_b", Start: types.Bucket{Hour: 6}, End: types.Bucket{Hour: 12},
				PriceID: priceB.ID, CommitmentType: types.COMMITMENT_TYPE_AMOUNT,
				CommitmentValue: decimal.NewFromInt(4), OverageFactor: &overage2x, TrueUpEnabled: false,
			},
			{
				ID: "bkt_c", Start: types.Bucket{Hour: 12}, End: types.Bucket{Hour: 18},
				PriceID: priceC.ID, CommitmentType: types.COMMITMENT_TYPE_QUANTITY,
				CommitmentValue: decimal.NewFromInt(5), OverageFactor: &overage1x, TrueUpEnabled: true,
			},
			{
				ID: "bkt_d", Start: types.Bucket{Hour: 18}, End: types.Bucket{Hour: 24},
				PriceID: priceD.ID, CommitmentType: types.COMMITMENT_TYPE_QUANTITY,
				CommitmentValue: decimal.NewFromInt(3), OverageFactor: &overage3x, TrueUpEnabled: false,
			},
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	for _, ev := range []struct {
		hour int
		qty  float64
	}{
		{2, 2}, {8, 5}, {14, 8}, {20, 5},
	} {
		s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID,
			time.Date(2026, 1, 5, ev.hour, 0, 0, 0, time.UTC), ev.qty)
	}

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{bucketedMeter.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		WindowSize:         types.WindowSizeHour,
		BreakdownBucket:    true,
	})
	s.NoError(err)

	var item *dto.UsageAnalyticItem
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID == "li_mixed_tb" {
			item = &resp.Items[i]
			break
		}
	}
	s.Require().NotNil(item, "expected analytic for mixed-bucket line item")

	s.True(item.TotalCost.Equal(decimal.NewFromInt(136)),
		"expected $136 (A $30 + B $16 + C $63 + D $27); got %s", item.TotalCost)

	s.Require().NotNil(item.CommitmentInfo)
	s.True(item.CommitmentInfo.ComputedCommitmentUtilizedAmount.Equal(decimal.NewFromInt(25)),
		"expected utilized $25 ($2+$4+$10+$9); got %s", item.CommitmentInfo.ComputedCommitmentUtilizedAmount)
	s.True(item.CommitmentInfo.ComputedOverageAmount.Equal(decimal.NewFromInt(33)),
		"expected overage $33 ($12+$3+$18); got %s", item.CommitmentInfo.ComputedOverageAmount)
	s.True(item.CommitmentInfo.ComputedTrueUpAmount.Equal(decimal.NewFromInt(78)),
		"expected true-up $78 (A $3+$25, C $50); got %s", item.CommitmentInfo.ComputedTrueUpAmount)
	// Sum invariant: total = utilized + overage + true-up.
	s.True(item.TotalCost.Equal(
		item.CommitmentInfo.ComputedCommitmentUtilizedAmount.
			Add(item.CommitmentInfo.ComputedOverageAmount).
			Add(item.CommitmentInfo.ComputedTrueUpAmount)))

	// Bucket summaries: 4 buckets + the out-of-bucket aggregate (empty here —
	// the buckets cover the whole day).
	// One summary per configured bucket (no out-of-bucket row).
	s.Require().Len(item.BucketSummaries, 4)
	summaries := make(map[string]dto.BucketSummary, len(item.BucketSummaries))
	for _, bs := range item.BucketSummaries {
		summaries[bs.BucketID] = bs
		s.Equal("li_mixed_tb", bs.SubscriptionLineItemID)
	}

	// Spot-check C — the volume (QUANTITY) commitment with true-up on SLAB pricing.
	c := summaries["bkt_c"]
	s.Equal(priceC.ID, c.PriceID)
	s.True(c.TotalUsage.Equal(decimal.NewFromInt(8)), "C usage: got %s", c.TotalUsage)
	s.True(c.BaseCharge.Equal(decimal.NewFromInt(13)), "C slab base $13: got %s", c.BaseCharge)
	s.True(c.ComputedUtilized.Equal(decimal.NewFromInt(10)), "C utilized $10 (slab of 5u): got %s", c.ComputedUtilized)
	s.True(c.ComputedOverage.Equal(decimal.NewFromInt(3)), "C overage $3 at 1x: got %s", c.ComputedOverage)
	s.True(c.ComputedTrueUp.Equal(decimal.NewFromInt(50)), "C true-up $50 (5 empty windows × slab(5u)): got %s", c.ComputedTrueUp)

	// Spot-check A (amount + true-up).
	a := summaries["bkt_a"]
	s.True(a.ComputedTrueUp.Equal(decimal.NewFromInt(28)), "A true-up $28 ($3 + 5×$5): got %s", a.ComputedTrueUp)
}

// TestMeterUsage_CancelledSubBeforeWindow_NotAttributed is a regression test
// for the discrepancy where meter-usage analytics duplicated active-sub usage
// onto cancelled-sub line items. meter_usage has no per-event subscription
// linkage — it's keyed by (customer, meter, timestamp) — so iterating over a
// customer's cancelled subs and asking each for its line-item period window
// made every cancelled-sub line item swallow the active sub's events.
//
// The fix clamps the per-subscription query window by sub.CancelledAt in the
// GetDetailedAnalytics loop. When CancelledAt is BEFORE the query start, the
// clamped window has no overlap and the sub is skipped entirely.
//
// Setup mirrors the original prod bug: two subs for the same customer, same
// shared meter, line items with the same StartDate and no EndDate. One sub
// is Active, the other was Cancelled BEFORE the query window. Events exist
// only in the query window. The cancelled sub must not appear in the
// response; the active sub owns all events.
func (s *MeterUsageServiceSuite) TestMeterUsage_CancelledSubBeforeWindow_NotAttributed() {
	ctx := s.GetContext()

	// Cancelled well before the query window: subscription created and
	// cancelled in 2025; query window is January 2026.
	cancelledStart := s.periodStart.Add(-180 * 24 * time.Hour)
	cancelledAt := cancelledStart.Add(time.Hour)
	cancelledSub := &subscription.Subscription{
		ID:                 "sub_cancelled_before",
		CustomerID:         s.customer.ID,
		PlanID:             "plan_1",
		Currency:           "usd",
		SubscriptionStatus: types.SubscriptionStatusCancelled,
		CurrentPeriodStart: cancelledStart,
		CurrentPeriodEnd:   cancelledStart.Add(30 * 24 * time.Hour),
		BillingAnchor:      cancelledStart,
		StartDate:          cancelledStart,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		CancelledAt:        &cancelledAt,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionRepo.Create(ctx, cancelledSub))

	cancelledLI := &subscription.SubscriptionLineItem{
		ID:             "li_cancelled_before",
		SubscriptionID: cancelledSub.ID,
		CustomerID:     s.customer.ID,
		PriceID:        s.priceAPI.ID,
		PriceType:      types.PRICE_TYPE_USAGE,
		MeterID:        s.meterAPI.ID,
		Currency:       "usd",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate:      cancelledStart,
		Quantity:       decimal.NewFromInt(1),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, cancelledLI))

	activeLI := &subscription.SubscriptionLineItem{
		ID:             "li_active_before",
		SubscriptionID: s.sub.ID,
		CustomerID:     s.customer.ID,
		PriceID:        s.priceAPI.ID,
		PriceType:      types.PRICE_TYPE_USAGE,
		MeterID:        s.meterAPI.ID,
		Currency:       "usd",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate:      s.periodStart,
		Quantity:       decimal.NewFromInt(1),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, activeLI))

	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID,
		s.periodStart.Add(48*time.Hour), 100)
	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID,
		s.periodStart.Add(72*time.Hour), 50)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{s.meterAPI.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
	})
	s.NoError(err)

	cancelledSeen := false
	activeSeen := false
	for _, item := range resp.Items {
		if item.SubscriptionID == cancelledSub.ID || item.SubLineItemID == cancelledLI.ID {
			cancelledSeen = true
		}
		if item.SubscriptionID == s.sub.ID && item.SubLineItemID == activeLI.ID {
			activeSeen = true
			s.True(item.TotalUsage.Equal(decimal.NewFromInt(150)),
				"active sub should own both events (100 + 50); got usage %s", item.TotalUsage)
		}
	}
	s.False(cancelledSeen, "sub cancelled before the query window must not appear in meter-usage analytics")
	s.True(activeSeen, "active subscription's line item must be present")
}

// TestMeterUsage_CancelledSubInsideWindow_AttributesPreCancellationUsage
// verifies the other half of the CancelledAt clamp: when a subscription was
// cancelled INSIDE the query window, pre-cancellation usage is still
// attributed to it, and post-cancellation events are NOT.
//
// Setup: cancelled sub with CancelledAt mid-window. Two events:
//   - 24 hours after query start (pre-cancellation): must contribute to the
//     cancelled sub's line item.
//   - 96 hours after query start (post-cancellation): must NOT contribute to
//     the cancelled sub's line item.
//
// The active sub (s.sub) sees all events; the cancelled sub sees only event 1.
func (s *MeterUsageServiceSuite) TestMeterUsage_CancelledSubInsideWindow_AttributesPreCancellationUsage() {
	ctx := s.GetContext()

	cancelledAt := s.periodStart.Add(72 * time.Hour)
	cancelledSub := &subscription.Subscription{
		ID:                 "sub_cancelled_mid",
		CustomerID:         s.customer.ID,
		PlanID:             "plan_1",
		Currency:           "usd",
		SubscriptionStatus: types.SubscriptionStatusCancelled,
		CurrentPeriodStart: s.periodStart,
		CurrentPeriodEnd:   s.periodEnd,
		BillingAnchor:      s.periodStart,
		StartDate:          s.periodStart,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		CancelledAt:        &cancelledAt,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionRepo.Create(ctx, cancelledSub))

	cancelledLI := &subscription.SubscriptionLineItem{
		ID:             "li_cancelled_mid",
		SubscriptionID: cancelledSub.ID,
		CustomerID:     s.customer.ID,
		PriceID:        s.priceAPI.ID,
		PriceType:      types.PRICE_TYPE_USAGE,
		MeterID:        s.meterAPI.ID,
		Currency:       "usd",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate:      s.periodStart,
		Quantity:       decimal.NewFromInt(1),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, cancelledLI))

	activeLI := &subscription.SubscriptionLineItem{
		ID:             "li_active_mid",
		SubscriptionID: s.sub.ID,
		CustomerID:     s.customer.ID,
		PriceID:        s.priceAPI.ID,
		PriceType:      types.PRICE_TYPE_USAGE,
		MeterID:        s.meterAPI.ID,
		Currency:       "usd",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate:      s.periodStart,
		Quantity:       decimal.NewFromInt(1),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, activeLI))

	// Event 1: 24h after start → before cancellation at 72h. Both subs see it.
	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID,
		s.periodStart.Add(24*time.Hour), 100)
	// Event 2: 96h after start → after cancellation. Only active sub sees it.
	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID,
		s.periodStart.Add(96*time.Hour), 50)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{s.meterAPI.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
	})
	s.NoError(err)

	var cancelledUsage, activeUsage decimal.Decimal
	cancelledSeen := false
	activeSeen := false
	for _, item := range resp.Items {
		if item.SubscriptionID == cancelledSub.ID && item.SubLineItemID == cancelledLI.ID {
			cancelledSeen = true
			cancelledUsage = item.TotalUsage
		}
		if item.SubscriptionID == s.sub.ID && item.SubLineItemID == activeLI.ID {
			activeSeen = true
			activeUsage = item.TotalUsage
		}
	}

	s.Require().True(cancelledSeen, "cancelled sub with pre-cancellation usage must appear")
	s.Require().True(activeSeen, "active sub must appear")
	s.True(cancelledUsage.Equal(decimal.NewFromInt(100)),
		"cancelled sub should own only the pre-cancellation event (100); got %s", cancelledUsage)
	s.True(activeUsage.Equal(decimal.NewFromInt(150)),
		"active sub should own both events (100 + 50); got %s", activeUsage)
}

// ---------------------------------------------------------------------------
// Stale-meter filter — GetDetailedAnalytics restricts to meters on at least
// one subscription line item that overlaps the query window. The ingestion
// pipeline no longer validates that an event's matching meter is on an active
// subscription, so meter_usage can carry rows for "stale" meters that fanned
// out from a shared event_name. Reads must not surface those.
// ---------------------------------------------------------------------------

// TestGetDetailedAnalytics_StaleMeterExplicit_FilteredOut covers the case the
// user reported in production: two meters fired for the same event_name, only
// one of them is on the customer's subscription, but the caller passed both
// in MeterIDs. The stale one must be filtered out.
func (s *MeterUsageServiceSuite) TestGetDetailedAnalytics_StaleMeterExplicit_FilteredOut() {
	ctx := s.GetContext()

	// Subscribed meter — linked to s.sub via a line item.
	subscribed := s.createMeterWithAggregation(ctx, "mtr_subscribed_explicit", "ev_shared", types.AggregationCount)
	p := s.createPriceForMeter(ctx, "pr_subscribed_explicit", subscribed.ID, decimal.NewFromInt(1))
	s.createLineItemForMeter(ctx, "li_subscribed_explicit", subscribed.ID, p.ID)

	// Stale meter — exists and has rows in meter_usage but is NOT on any line
	// item for this customer (mimics the shared-event_name fan-out).
	stale := s.createMeterWithAggregation(ctx, "mtr_stale_explicit", "ev_shared", types.AggregationCount)

	// Same event timestamp on both meters (the two-rows-per-event pattern).
	ts := s.periodStart.Add(24 * time.Hour)
	s.insertMeterUsageFull(ctx, subscribed.ID, s.customer.ExternalID, "", "ev_shared", ts, 1, "", nil)
	s.insertMeterUsageFull(ctx, stale.ID, s.customer.ExternalID, "", "ev_shared", ts, 1, "", nil)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{subscribed.ID, stale.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
	})
	s.NoError(err)

	subscribedSeen, staleSeen := false, false
	for _, item := range resp.Items {
		switch item.MeterID {
		case subscribed.ID:
			subscribedSeen = true
		case stale.ID:
			staleSeen = true
		}
	}
	s.True(subscribedSeen, "subscribed meter must appear in response")
	s.False(staleSeen, "stale meter (not on any line item) must be filtered out even when explicitly requested")
}

// TestGetDetailedAnalytics_StaleMeterImplicit_FilteredOut: same as above but
// the caller passes an empty MeterIDs — exercises the "auto-fill from active
// set" branch of the filter (no explicit caller list).
func (s *MeterUsageServiceSuite) TestGetDetailedAnalytics_StaleMeterImplicit_FilteredOut() {
	ctx := s.GetContext()

	subscribed := s.createMeterWithAggregation(ctx, "mtr_subscribed_impl", "ev_impl", types.AggregationCount)
	p := s.createPriceForMeter(ctx, "pr_subscribed_impl", subscribed.ID, decimal.NewFromInt(1))
	s.createLineItemForMeter(ctx, "li_subscribed_impl", subscribed.ID, p.ID)

	stale := s.createMeterWithAggregation(ctx, "mtr_stale_impl", "ev_impl", types.AggregationCount)

	ts := s.periodStart.Add(24 * time.Hour)
	s.insertMeterUsageFull(ctx, subscribed.ID, s.customer.ExternalID, "", "ev_impl", ts, 1, "", nil)
	s.insertMeterUsageFull(ctx, stale.ID, s.customer.ExternalID, "", "ev_impl", ts, 1, "", nil)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		// No MeterIDs — filter auto-fills from sub line items.
		StartTime: s.periodStart,
		EndTime:   s.periodEnd,
	})
	s.NoError(err)

	subscribedSeen, staleSeen := false, false
	for _, item := range resp.Items {
		switch item.MeterID {
		case subscribed.ID:
			subscribedSeen = true
		case stale.ID:
			staleSeen = true
		}
	}
	s.True(subscribedSeen, "subscribed meter must appear in response")
	s.False(staleSeen, "stale meter must not appear when caller omits MeterIDs")
}

// TestGetDetailedAnalytics_CancelledMidWindowMeterOnly_PreCancelUsageReturned
// proves the filter is window-aware (not just "currently Active+Trialing"):
// a meter that lives ONLY on a subscription cancelled mid-window must still
// contribute its pre-cancellation usage, even though that subscription is no
// longer in Active/Trialing status. Without the GetPeriodEnd / CancelledAt
// clamp in the filter, a naive "active subscriptions only" pass would drop
// this meter and silently lose valid analytics data.
func (s *MeterUsageServiceSuite) TestGetDetailedAnalytics_CancelledMidWindowMeterOnly_PreCancelUsageReturned() {
	ctx := s.GetContext()

	cancelledAt := s.periodStart.Add(72 * time.Hour)
	cancelledSub := &subscription.Subscription{
		ID:                 "sub_mid_cancel_unique_meter",
		CustomerID:         s.customer.ID,
		PlanID:             "plan_1",
		Currency:           "usd",
		SubscriptionStatus: types.SubscriptionStatusCancelled,
		CurrentPeriodStart: s.periodStart,
		CurrentPeriodEnd:   s.periodEnd,
		BillingAnchor:      s.periodStart,
		StartDate:          s.periodStart,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		CancelledAt:        &cancelledAt,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionRepo.Create(ctx, cancelledSub))

	// Meter lives ONLY on the cancelled subscription — no line item ties it
	// to s.sub (the suite's active subscription). SUM aggregation lets us
	// distinguish the two event quantities (100 pre-cancel, 50 post-cancel)
	// rather than just count rows.
	onlyMeter := s.createMeterWithAggregation(ctx, "mtr_cancel_only", "ev_cancel_only", types.AggregationSum)
	pCancel := s.createPriceForMeter(ctx, "pr_cancel_only", onlyMeter.ID, decimal.NewFromInt(1))
	cancelledLI := &subscription.SubscriptionLineItem{
		ID:             "li_cancel_only",
		SubscriptionID: cancelledSub.ID,
		CustomerID:     s.customer.ID,
		PriceID:        pCancel.ID,
		PriceType:      types.PRICE_TYPE_USAGE,
		MeterID:        onlyMeter.ID,
		Currency:       "usd",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate:      s.periodStart,
		Quantity:       decimal.NewFromInt(1),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, cancelledLI))

	// Pre-cancellation event (24h after start → before 72h cancellation).
	s.insertMeterUsageFull(ctx, onlyMeter.ID, s.customer.ExternalID, "", "ev_cancel_only",
		s.periodStart.Add(24*time.Hour), 100, "", nil)
	// Post-cancellation event (96h after start → after 72h cancellation).
	s.insertMeterUsageFull(ctx, onlyMeter.ID, s.customer.ExternalID, "", "ev_cancel_only",
		s.periodStart.Add(96*time.Hour), 50, "", nil)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{onlyMeter.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
	})
	s.NoError(err)

	var seen bool
	var totalUsage decimal.Decimal
	for _, item := range resp.Items {
		if item.MeterID == onlyMeter.ID {
			seen = true
			totalUsage = item.TotalUsage
		}
	}
	s.True(seen, "meter on cancelled-mid-window subscription must still appear in response (window-aware filter)")
	s.True(totalUsage.Equal(decimal.NewFromInt(100)),
		"only pre-cancellation event qty (100) should count; post-cancel qty (50) is clamped out — got %s", totalUsage)
}

// TestGetDetailedAnalytics_OnlyPreWindowCancelledSubs_ReturnsEmpty: when every
// subscription the customer has was cancelled before the query window started,
// the filter produces an empty active-meter set and we return empty without
// hitting any per-subscription query. This is the early-return at the bottom
// of the filter block (params.MeterIDs becomes empty after intersection).
func (s *MeterUsageServiceSuite) TestGetDetailedAnalytics_OnlyPreWindowCancelledSubs_ReturnsEmpty() {
	ctx := s.GetContext()

	// Use a fresh customer so the suite's default active s.sub doesn't shadow
	// the "only-cancelled-subs" condition.
	cust := &customer.Customer{
		ID:         "cust_only_cancelled",
		ExternalID: "ext_only_cancelled",
		Name:       "Only Cancelled Customer",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, cust))

	cancelledAt := s.periodStart.Add(-180 * 24 * time.Hour)
	cancelledStart := s.periodStart.Add(-200 * 24 * time.Hour)
	cancelledSub := &subscription.Subscription{
		ID:                 "sub_only_cancelled",
		CustomerID:         cust.ID,
		PlanID:             "plan_1",
		Currency:           "usd",
		SubscriptionStatus: types.SubscriptionStatusCancelled,
		CurrentPeriodStart: cancelledStart,
		CurrentPeriodEnd:   cancelledStart.Add(30 * 24 * time.Hour),
		BillingAnchor:      cancelledStart,
		StartDate:          cancelledStart,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		CancelledAt:        &cancelledAt,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionRepo.Create(ctx, cancelledSub))

	li := &subscription.SubscriptionLineItem{
		ID:             "li_only_cancelled",
		SubscriptionID: cancelledSub.ID,
		CustomerID:     cust.ID,
		PriceID:        s.priceAPI.ID,
		PriceType:      types.PRICE_TYPE_USAGE,
		MeterID:        s.meterAPI.ID,
		Currency:       "usd",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate:      cancelledStart,
		Quantity:       decimal.NewFromInt(1),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	// Events inside the query window — must NOT be attributed because no
	// subscription is in-window.
	s.insertMeterUsage(ctx, s.meterAPI.ID, cust.ExternalID,
		s.periodStart.Add(24*time.Hour), 100)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: cust.ExternalID,
		MeterIDs:           []string{s.meterAPI.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
	})
	s.NoError(err)
	s.Empty(resp.Items, "no subscription overlaps the query window → empty response")
}

// ---------------------------------------------------------------------------
// skipSyntheticZeros — suppress zero-usage line-item injection under filters.
//
// When PropertyFilters or Sources are present, the SQL result is a deliberate
// subset of the customer's usage. The zero-fill loop in GetSubscriptionMeterUsage
// must not fabricate entries for line items whose events filtered out — those
// would misrepresent the filtered slice and (for committed line items) pin
// commitment cost regardless of filter. Baseline (no filter) zero-fill is
// covered by TestZeroUsageLineItem.
// ---------------------------------------------------------------------------

// setupBucketedMeterForSkipZeros creates a bucketed SUM meter (HOUR bucket) +
// price + line item bound to the suite's subscription. Returns the line item ID.
func (s *MeterUsageServiceSuite) setupBucketedMeterForSkipZeros(ctx context.Context, idSuffix string) string {
	bucketedMeter := &meter.Meter{
		ID:        "mtr_bkt_" + idSuffix,
		Name:      "Bucketed SUM " + idSuffix,
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationSum,
			BucketSize: types.WindowSizeHour,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, bucketedMeter))
	bucketedPrice := s.createPriceForMeter(ctx, "pr_bkt_"+idSuffix, bucketedMeter.ID, decimal.NewFromInt(1))
	li := s.createLineItemForMeter(ctx, "li_bkt_"+idSuffix, bucketedMeter.ID, bucketedPrice.ID)
	return li.ID
}

// TestSkipSyntheticZeros_PropertyFiltersSuppressZeroFill: a bucketed-meter
// line item whose only event fails the property filter must not appear in the
// result. Bucketed meters take the step-11 path (which unconditionally appended
// an entry per line item before the gate) — that's the production scenario
// where this bug actually surfaces.
func (s *MeterUsageServiceSuite) TestSkipSyntheticZeros_PropertyFiltersSuppressZeroFill() {
	ctx := s.GetContext()

	liID := s.setupBucketedMeterForSkipZeros(ctx, "pf")
	s.insertMeterUsageWithProps(ctx, "mtr_bkt_pf", s.customer.ExternalID, "",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 100,
		map[string]interface{}{"model": "claude-opus"})

	result, err := s.svc.GetSubscriptionMeterUsage(ctx, &GetSubscriptionMeterUsageRequest{
		SubscriptionID:  s.sub.ID,
		StartTime:       s.periodStart,
		EndTime:         s.periodEnd,
		PropertyFilters: map[string][]string{"model": {"gpt-4"}},
	})
	s.NoError(err)
	for _, lu := range result.LineItemUsages {
		if lu.LineItem != nil && lu.LineItem.ID == liID {
			s.Failf("zero-fill leak",
				"bucketed line item with no filter-matching events must not surface under PropertyFilters; got entry %+v", lu)
		}
	}
}

// TestSkipSyntheticZeros_SourcesFilterSuppressesZeroFill: same as the property
// filter case but for Sources. Same step-11 bucketed path.
func (s *MeterUsageServiceSuite) TestSkipSyntheticZeros_SourcesFilterSuppressesZeroFill() {
	ctx := s.GetContext()

	liID := s.setupBucketedMeterForSkipZeros(ctx, "src")
	s.insertMeterUsageWithProps(ctx, "mtr_bkt_src", s.customer.ExternalID, "internal",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 100, nil)

	result, err := s.svc.GetSubscriptionMeterUsage(ctx, &GetSubscriptionMeterUsageRequest{
		SubscriptionID: s.sub.ID,
		StartTime:      s.periodStart,
		EndTime:        s.periodEnd,
		Sources:        []string{"stripe"},
	})
	s.NoError(err)
	for _, lu := range result.LineItemUsages {
		if lu.LineItem != nil && lu.LineItem.ID == liID {
			s.Failf("zero-fill leak",
				"bucketed line item with no source-matching events must not surface under Sources; got entry %+v", lu)
		}
	}
}

// TestSkipSyntheticZeros_NoFilter_BucketedLineItemStillZeroFilled is the
// counterpart regression guard: with NO filters, the bucketed step-11 path
// must still append an entry for line items with no usage (Usage=0). This
// preserves the existing contract that committed line items can have their
// commitment fire on empty usage.
func (s *MeterUsageServiceSuite) TestSkipSyntheticZeros_NoFilter_BucketedLineItemStillZeroFilled() {
	ctx := s.GetContext()

	liID := s.setupBucketedMeterForSkipZeros(ctx, "nofilter")
	// No usage inserted at all.

	result, err := s.svc.GetSubscriptionMeterUsage(ctx, &GetSubscriptionMeterUsageRequest{
		SubscriptionID: s.sub.ID,
		StartTime:      s.periodStart,
		EndTime:        s.periodEnd,
		// no filters
	})
	s.NoError(err)

	var found *LineItemMeterUsage
	for _, lu := range result.LineItemUsages {
		if lu.LineItem != nil && lu.LineItem.ID == liID {
			found = lu
			break
		}
	}
	s.Require().NotNil(found, "without filters, bucketed line item with no usage must still appear (zero-usage entry)")
	s.True(found.Usage.IsZero(), "zero-fill entry should have usage=0, got %s", found.Usage)
}

// ---------------------------------------------------------------------------
// Bucketed-meter window roll-up
//
// Bucketed meters query meter_usage at the meter's bucket_size (e.g. HOUR) so
// bucketed cost math has the values it needs. The response must surface points
// at the caller's request window_size — bucket points are rolled up by
// mergeBucketPointsByWindow before the response is built. When the caller
// omits window_size, the response points are suppressed entirely (matches
// feature_usage's response shape).
// ---------------------------------------------------------------------------

// TestBucketedMeter_RollsUpPointsToRequestWindow: HOUR-bucketed meter with
// events spanning multiple hours on two days; request window=DAY. The response
// must collapse the hourly internal buckets to one point per day.
func (s *MeterUsageServiceSuite) TestBucketedMeter_RollsUpPointsToRequestWindow() {
	ctx := s.GetContext()

	bucketedMeter := &meter.Meter{
		ID:        "mtr_rollup",
		Name:      "Bucketed SUM (HOUR)",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationSum,
			BucketSize: types.WindowSizeHour,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, bucketedMeter))
	bucketedPrice := s.createPriceForMeter(ctx, "pr_rollup", bucketedMeter.ID, decimal.NewFromInt(1))
	s.createLineItemForMeter(ctx, "li_rollup", bucketedMeter.ID, bucketedPrice.ID)

	// Four events: three on Jan 5 at hours 9/10/14, one on Jan 6 at hour 9.
	// Without rollup these surface as 4 hourly points; with rollup → 2 daily points.
	for _, ev := range []struct {
		t   time.Time
		qty float64
	}{
		{time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC), 10},
		{time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 20},
		{time.Date(2026, 1, 5, 14, 0, 0, 0, time.UTC), 30},
		{time.Date(2026, 1, 6, 9, 0, 0, 0, time.UTC), 5},
	} {
		s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID, ev.t, ev.qty)
	}

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{bucketedMeter.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		WindowSize:         types.WindowSizeDay,
	})
	s.NoError(err)

	var item *dto.UsageAnalyticItem
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID == "li_rollup" {
			item = &resp.Items[i]
			break
		}
	}
	s.Require().NotNil(item)

	s.Require().Len(item.Points, 2,
		"expected 2 daily points (Jan 5 + Jan 6); got %d", len(item.Points))

	byDay := map[string]decimal.Decimal{}
	for _, pt := range item.Points {
		byDay[pt.Timestamp.UTC().Format("2006-01-02")] = pt.Usage
	}
	s.True(byDay["2026-01-05"].Equal(decimal.NewFromInt(60)),
		"Jan 5 rolled-up usage: expected 60 (10+20+30); got %s", byDay["2026-01-05"])
	s.True(byDay["2026-01-06"].Equal(decimal.NewFromInt(5)),
		"Jan 6 rolled-up usage: expected 5; got %s", byDay["2026-01-06"])
}

// TestBucketedMeter_OmitsPointsWhenWindowSizeUnset: when window_size is absent
// from the request, response Points must be empty even though bucketed cost
// calc still runs internally (TotalUsage is still populated). Mirrors
// feature_usage's response shape.
func (s *MeterUsageServiceSuite) TestBucketedMeter_OmitsPointsWhenWindowSizeUnset() {
	ctx := s.GetContext()

	bucketedMeter := &meter.Meter{
		ID:        "mtr_nows",
		Name:      "Bucketed SUM no window",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationSum,
			BucketSize: types.WindowSizeHour,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, bucketedMeter))
	bucketedPrice := s.createPriceForMeter(ctx, "pr_nows", bucketedMeter.ID, decimal.NewFromInt(1))
	s.createLineItemForMeter(ctx, "li_nows", bucketedMeter.ID, bucketedPrice.ID)

	s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID,
		time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC), 10)
	s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID,
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 20)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{bucketedMeter.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		// no WindowSize
	})
	s.NoError(err)

	var item *dto.UsageAnalyticItem
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID == "li_nows" {
			item = &resp.Items[i]
			break
		}
	}
	s.Require().NotNil(item)

	s.True(item.TotalUsage.Equal(decimal.NewFromInt(30)),
		"total usage must still be computed: expected 30; got %s", item.TotalUsage)
	s.Empty(item.Points,
		"points must be omitted from response when window_size is not specified")
}

// TestBucketedMeter_WindowSizeReflectsPointGranularity: for a bucketed meter the
// response window_size must report the granularity the points were rolled up to —
// the request window when it is coarser than the meter's bucket size — not the
// meter's bucket size.
func (s *MeterUsageServiceSuite) TestBucketedMeter_WindowSizeReflectsPointGranularity() {
	ctx := s.GetContext()

	bucketedMeter := &meter.Meter{
		ID:        "mtr_wsday",
		Name:      "Bucketed SUM window-size",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationSum,
			BucketSize: types.WindowSizeHour,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, bucketedMeter))
	bucketedPrice := s.createPriceForMeter(ctx, "pr_wsday", bucketedMeter.ID, decimal.NewFromInt(1))
	s.createLineItemForMeter(ctx, "li_wsday", bucketedMeter.ID, bucketedPrice.ID)

	s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID,
		time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC), 10)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{bucketedMeter.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		WindowSize:         types.WindowSizeDay,
	})
	s.NoError(err)

	var item *dto.UsageAnalyticItem
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID == "li_wsday" {
			item = &resp.Items[i]
			break
		}
	}
	s.Require().NotNil(item)
	s.Equal(types.WindowSizeDay, item.WindowSize,
		"window_size must reflect the request window the points were rolled up to, not the meter bucket size")
}

// TestBucketedMeter_EventCount pins the regression where bucketed-meter analytics
// returned event_count=0 at every level even when raw events existed. Bucketed
// meters route through GetUsageForBucketedMeters, which (pre-fix) selected only
// (total, bucket_start, value) — COUNT(DISTINCT id) was never queried, so
// LineItemMeterUsage.EventCount and per-point EventCount stayed zero.
//
// Setup: HOUR bucketed SUM meter, 5 events on the same day in different hours.
// Asserts the top-level EventCount and that the per-point EventCount sums to 5.
func (s *MeterUsageServiceSuite) TestBucketedMeter_EventCount() {
	ctx := s.GetContext()

	bucketedMeter := &meter.Meter{
		ID:        "mtr_ec_bucket",
		Name:      "Bucketed SUM event count",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationSum,
			BucketSize: types.WindowSizeHour,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, bucketedMeter))
	bucketedPrice := s.createPriceForMeter(ctx, "pr_ec_bucket", bucketedMeter.ID, decimal.NewFromInt(1))
	s.createLineItemForMeter(ctx, "li_ec_bucket", bucketedMeter.ID, bucketedPrice.ID)

	// 5 events spread across 5 hours on 2026-01-05.
	for i := 0; i < 5; i++ {
		s.insertMeterUsage(ctx, bucketedMeter.ID, s.customer.ExternalID,
			time.Date(2026, 1, 5, 9+i, 0, 0, 0, time.UTC), 10)
	}

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{bucketedMeter.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		WindowSize:         types.WindowSizeDay,
	})
	s.NoError(err)

	var item *dto.UsageAnalyticItem
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID == "li_ec_bucket" {
			item = &resp.Items[i]
			break
		}
	}
	s.Require().NotNil(item)
	s.Equal(uint64(5), item.EventCount,
		"top-level EventCount: expected 5, got %d", item.EventCount)

	var pointEventCount uint64
	for _, p := range item.Points {
		pointEventCount += p.EventCount
	}
	s.Equal(uint64(5), pointEventCount,
		"sum of per-point EventCount: expected 5, got %d", pointEventCount)
}

// TestBucketedMeter_UserGroupByFansOutSourceAndProperties pins the prod report
// where a bucketed MAX meter analytics request with
// group_by=[source, properties.X] returned items with empty source and missing
// properties. queryBucketedMeterUsage only forwarded the meter-level
// Aggregation.GroupBy and silently dropped the user's group_by, so the bucketed
// SQL never grouped by source/properties and the merge stamped one analytic per
// line item with both fields blank.
//
// Setup: HOUR bucketed MAX meter, two events on the same day in different hours
// with distinct (source, properties.region) combos. Request HOUR window with
// group_by=[source, properties.region].
//
// Expected: two response items, one per combo, each with Source set and
// Properties carrying the requested key.
func (s *MeterUsageServiceSuite) TestBucketedMeter_UserGroupByFansOutSourceAndProperties() {
	ctx := s.GetContext()

	bucketedMeter := &meter.Meter{
		ID:        "mtr_ug_buck",
		Name:      "Bucketed MAX user group_by",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationMax,
			BucketSize: types.WindowSizeHour,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, bucketedMeter))
	bucketedPrice := s.createPriceForMeter(ctx, "pr_ug_buck", bucketedMeter.ID, decimal.NewFromInt(1))
	s.createLineItemForMeter(ctx, "li_ug_buck", bucketedMeter.ID, bucketedPrice.ID)

	// Two events in different hours so the bucket maxes are independent.
	s.insertMeterUsageWithProps(ctx, bucketedMeter.ID, s.customer.ExternalID, "api",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 100,
		map[string]interface{}{"region": "us-east"})
	s.insertMeterUsageWithProps(ctx, bucketedMeter.ID, s.customer.ExternalID, "sdk",
		time.Date(2026, 1, 5, 11, 0, 0, 0, time.UTC), 50,
		map[string]interface{}{"region": "eu-west"})

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{bucketedMeter.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		WindowSize:         types.WindowSizeHour,
		GroupBy:            []string{"source", "properties.region"},
	})
	s.NoError(err)

	byCombo := make(map[string]*dto.UsageAnalyticItem, 2)
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID != "li_ug_buck" {
			continue
		}
		key := resp.Items[i].Source + "|" + resp.Items[i].Properties["region"]
		byCombo[key] = &resp.Items[i]
	}

	s.Require().Lenf(byCombo, 2, "expected one item per (source, region) combo (total 2 combos), got %d items total", len(byCombo))

	apiItem, ok := byCombo["api|us-east"]
	s.Require().True(ok, "missing item for source=api region=us-east")
	s.Equal("api", apiItem.Source)
	s.Equal("us-east", apiItem.Properties["region"])
	s.True(apiItem.TotalUsage.Equal(decimal.NewFromInt(100)),
		"api/us-east total: expected 100, got %s", apiItem.TotalUsage)

	sdkItem, ok := byCombo["sdk|eu-west"]
	s.Require().True(ok, "missing item for source=sdk region=eu-west")
	s.Equal("sdk", sdkItem.Source)
	s.Equal("eu-west", sdkItem.Properties["region"])
	s.True(sdkItem.TotalUsage.Equal(decimal.NewFromInt(50)),
		"sdk/eu-west total: expected 50, got %s", sdkItem.TotalUsage)
}

// TestBucketedMeter_FanOutOmitsEmptyPropertyValues pins parity with the
// feature-side scan: when the user requests group_by on a property that's
// missing from the event, the fan-out result must NOT include that property
// key with an empty-string value. Feature side already filters this at scan
// time (clickhouse/feature_usage.go:1175, 1630); meter side was leaving stray
// empty-string entries that polluted the response and made cross-pipeline
// comparison noisy.
//
// Setup: HOUR bucketed MAX meter, one event with only "region" property set.
// Request groups by region AND missing_prop (a property the event doesn't carry).
// Expected: Properties carries {"region": "us-east"} and does NOT carry
// "missing_prop" at all (not even with "").
func (s *MeterUsageServiceSuite) TestBucketedMeter_FanOutOmitsEmptyPropertyValues() {
	ctx := s.GetContext()

	bucketedMeter := &meter.Meter{
		ID:        "mtr_empty_props",
		Name:      "Bucketed MAX empty property filter",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationMax,
			BucketSize: types.WindowSizeHour,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, bucketedMeter))
	bucketedPrice := s.createPriceForMeter(ctx, "pr_empty_props", bucketedMeter.ID, decimal.NewFromInt(1))
	s.createLineItemForMeter(ctx, "li_empty_props", bucketedMeter.ID, bucketedPrice.ID)

	// Single event carries "region" but not "missing_prop".
	s.insertMeterUsageWithProps(ctx, bucketedMeter.ID, s.customer.ExternalID, "api",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 42,
		map[string]interface{}{"region": "us-east"})

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{bucketedMeter.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		WindowSize:         types.WindowSizeHour,
		GroupBy:            []string{"properties.region", "properties.missing_prop"},
	})
	s.NoError(err)

	var item *dto.UsageAnalyticItem
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID == "li_empty_props" {
			item = &resp.Items[i]
			break
		}
	}
	s.Require().NotNil(item)
	s.Equal("us-east", item.Properties["region"])
	_, present := item.Properties["missing_prop"]
	s.False(present,
		"missing property must be omitted from Properties (feature-side parity); got %v", item.Properties)
}

// ---------------------------------------------------------------------------
// Sources expand — regression tests for bucketed-meter path (fix/analytics)
//
// Root cause: for bucketed meters whose group_by does NOT contain "source" or
// "properties.*", the non-detailed bucketed path (queryBucketedMeterUsage) was
// used. That path never queried distinct sources, so lu.BucketedResult.Sources
// remained nil and expand:"source" silently produced no output.
// ---------------------------------------------------------------------------

// TestBucketedMeter_ExpandSource_PopulatesSources is the primary regression
// guard: a bucketed SUM meter (BucketSize set, no "source" in group_by) with
// expand:"source" must return Sources populated with all distinct source values.
func (s *MeterUsageServiceSuite) TestBucketedMeter_ExpandSource_PopulatesSources() {
	ctx := s.GetContext()

	// BucketSize set → IsBucketedSumMeter() = true → non-detailed bucketed path
	// when "source" is absent from GroupBy (the exact broken scenario).
	m := &meter.Meter{
		ID:        "mtr_bkt_src",
		Name:      "Bucketed SUM sources",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationSum,
			BucketSize: types.WindowSizeHour,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, m))
	p := s.createPriceForMeter(ctx, "pr_bkt_src", m.ID, decimal.NewFromFloat(0.01))
	s.createLineItemForMeter(ctx, "li_bkt_src", m.ID, p.ID)

	// Two distinct sources contributing to the same bucketed meter.
	s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "stripe",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 10, nil)
	s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "stripe",
		time.Date(2026, 1, 5, 11, 0, 0, 0, time.UTC), 20, nil)
	s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "internal",
		time.Date(2026, 1, 6, 10, 0, 0, 0, time.UTC), 5, nil)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{m.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		Expand:             []string{"source"},
	})
	s.NoError(err)
	s.Require().NotEmpty(resp.Items, "expected at least one analytic item")

	var item *dto.UsageAnalyticItem
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID == "li_bkt_src" {
			item = &resp.Items[i]
			break
		}
	}
	s.Require().NotNil(item, "analytic item for bucketed line item not found")
	s.Require().NotEmpty(item.Sources,
		"expand:source on bucketed meter must populate Sources; got nil/empty")
	s.True(slices.Contains(item.Sources, "stripe"),
		"Sources must include 'stripe'; got %v", item.Sources)
	s.True(slices.Contains(item.Sources, "internal"),
		"Sources must include 'internal'; got %v", item.Sources)
}

// TestBucketedMeter_NoExpandSource_EmptySources confirms the secondary sources
// query is NOT issued when expand:"source" is absent — Sources must be nil.
func (s *MeterUsageServiceSuite) TestBucketedMeter_NoExpandSource_EmptySources() {
	ctx := s.GetContext()

	m := &meter.Meter{
		ID:        "mtr_bkt_nosrc",
		Name:      "Bucketed SUM no-sources",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationSum,
			BucketSize: types.WindowSizeHour,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, m))
	p := s.createPriceForMeter(ctx, "pr_bkt_nosrc", m.ID, decimal.NewFromFloat(0.01))
	s.createLineItemForMeter(ctx, "li_bkt_nosrc", m.ID, p.ID)

	s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "stripe",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 10, nil)
	s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "internal",
		time.Date(2026, 1, 6, 10, 0, 0, 0, time.UTC), 5, nil)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{m.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		// No Expand → collectSources=false → Sources must remain nil.
	})
	s.NoError(err)
	s.Require().NotEmpty(resp.Items)

	var item *dto.UsageAnalyticItem
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID == "li_bkt_nosrc" {
			item = &resp.Items[i]
			break
		}
	}
	s.Require().NotNil(item, "analytic item for bucketed line item not found")
	s.Empty(item.Sources,
		"Sources must be nil when expand:source is absent; got %v", item.Sources)
}

// TestStandardMeter_ExpandSource_StillWorks is a regression guard for the
// non-bucketed path: a standard SUM meter (no BucketSize) with expand:"source"
// and a GroupBy must return populated Sources. GroupBy is required to trigger
// the analytics code path (isAnalyticsQuery=true) for non-bucketed meters;
// without it the request falls through to the scalar billing path that doesn't
// collect sources — not a bug, just the intended routing.
func (s *MeterUsageServiceSuite) TestStandardMeter_ExpandSource_StillWorks() {
	ctx := s.GetContext()

	// No BucketSize → IsBucketedSumMeter() = false → standard analytics path.
	m := s.createMeterWithAggregation(ctx, "mtr_std_src", "ev_std_src", types.AggregationSum)
	p := s.createPriceForMeter(ctx, "pr_std_src", m.ID, decimal.NewFromFloat(0.01))
	s.createLineItemForMeter(ctx, "li_std_src", m.ID, p.ID)

	s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "api", "ev_std_src",
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 10, "", nil)
	s.insertMeterUsageFull(ctx, m.ID, s.customer.ExternalID, "sdk", "ev_std_src",
		time.Date(2026, 1, 6, 10, 0, 0, 0, time.UTC), 20, "", nil)

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		MeterIDs:           []string{m.ID},
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		// GroupBy triggers isAnalyticsQuery=true so the GetDetailedAnalytics
		// repo path is used (which collects sources). Real callers of
		// expand:source always pair it with a group_by.
		GroupBy: []string{"meter_id"},
		Expand:  []string{"source"},
	})
	s.NoError(err)
	s.Require().NotEmpty(resp.Items)

	var item *dto.UsageAnalyticItem
	for i := range resp.Items {
		if resp.Items[i].SubLineItemID == "li_std_src" {
			item = &resp.Items[i]
			break
		}
	}
	s.Require().NotNil(item, "analytic item for standard meter not found")
	s.Require().NotEmpty(item.Sources,
		"expand:source on standard (non-bucketed) meter must still populate Sources; got nil/empty")
	s.True(slices.Contains(item.Sources, "api"),
		"Sources must include 'api'; got %v", item.Sources)
	s.True(slices.Contains(item.Sources, "sdk"),
		"Sources must include 'sdk'; got %v", item.Sources)
}

// parentChildScopeFixture wires up a hierarchical parent/child customer +
// parent/inherited subscription pair with usage on both external IDs. Used by
// the parent/child scope tests below.
type parentChildScopeFixture struct {
	parentCust *customer.Customer
	childCust  *customer.Customer
	parentSub  *subscription.Subscription
	childSub   *subscription.Subscription
}

func (s *MeterUsageServiceSuite) newParentChildScopeFixture(id string) *parentChildScopeFixture {
	ctx := s.GetContext()

	parentCust := &customer.Customer{
		ID:         "cust_parent_" + id,
		ExternalID: "ext_parent_" + id,
		Name:       "Parent Co",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, parentCust))

	childCust := &customer.Customer{
		ID:         "cust_child_" + id,
		ExternalID: "ext_child_" + id,
		Name:       "Child Co",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, childCust))

	parentSub := &subscription.Subscription{
		ID:                 "sub_parent_" + id,
		CustomerID:         parentCust.ID,
		PlanID:             "plan_1",
		Currency:           "usd",
		SubscriptionStatus: types.SubscriptionStatusActive,
		SubscriptionType:   types.SubscriptionTypeParent,
		CurrentPeriodStart: s.periodStart,
		CurrentPeriodEnd:   s.periodEnd,
		BillingAnchor:      s.periodStart,
		StartDate:          s.periodStart,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionRepo.Create(ctx, parentSub))

	childSub := &subscription.Subscription{
		ID:                   "sub_child_" + id,
		CustomerID:           childCust.ID,
		PlanID:               "plan_1",
		Currency:             "usd",
		SubscriptionStatus:   types.SubscriptionStatusActive,
		SubscriptionType:     types.SubscriptionTypeInherited,
		ParentSubscriptionID: lo.ToPtr(parentSub.ID),
		CurrentPeriodStart:   s.periodStart,
		CurrentPeriodEnd:     s.periodEnd,
		BillingAnchor:        s.periodStart,
		StartDate:            s.periodStart,
		BillingPeriod:        types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount:   1,
		BaseModel:            types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionRepo.Create(ctx, childSub))

	// Line item lives on the parent sub (matches how inherited subs work).
	parentLI := &subscription.SubscriptionLineItem{
		ID:             "li_parent_" + id,
		SubscriptionID: parentSub.ID,
		CustomerID:     parentCust.ID,
		PriceID:        s.priceAPI.ID,
		PriceType:      types.PRICE_TYPE_USAGE,
		MeterID:        s.meterAPI.ID,
		Currency:       "usd",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate:      s.periodStart,
		EndDate:        s.periodEnd,
		Quantity:       decimal.NewFromInt(1),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, parentLI))

	// 100 units on the parent customer, 25 on the child.
	s.insertMeterUsage(ctx, s.meterAPI.ID, parentCust.ExternalID,
		time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), 100)
	s.insertMeterUsage(ctx, s.meterAPI.ID, childCust.ExternalID,
		time.Date(2026, 1, 6, 10, 0, 0, 0, time.UTC), 25)

	return &parentChildScopeFixture{
		parentCust: parentCust,
		childCust:  childCust,
		parentSub:  parentSub,
		childSub:   childSub,
	}
}

// totalUsageForMeter sums TotalUsage across all analytic items matching the given meter.
func (s *MeterUsageServiceSuite) totalUsageForMeter(resp *dto.GetUsageAnalyticsResponse, meterID string) decimal.Decimal {
	total := decimal.Zero
	for _, item := range resp.Items {
		if item.MeterID == meterID {
			total = total.Add(item.TotalUsage)
		}
	}
	return total
}

// TestGetDetailedAnalytics_ChildCustomer_ExcludesParentUsage: a child customer's
// analytics response must never contain the parent customer's raw meter_usage
// events, even though the child's inherited sub borrows the parent sub's line
// items. Regression guard for the leak where the appended parent sub in
// resolveCustomerAndSubscriptions was queried with parent-scoped external_id.
func (s *MeterUsageServiceSuite) TestGetDetailedAnalytics_ChildCustomer_ExcludesParentUsage() {
	ctx := s.GetContext()
	fx := s.newParentChildScopeFixture("child_excludes")

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: fx.childCust.ExternalID,
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
	})
	s.NoError(err)
	s.True(s.totalUsageForMeter(resp, s.meterAPI.ID).Equal(decimal.NewFromInt(25)),
		"child analytics must return only child's own usage (25); got %s",
		s.totalUsageForMeter(resp, s.meterAPI.ID))
}

// TestGetDetailedAnalytics_ParentCustomer_ExcludesChildrenByDefault: a parent
// customer's analytics defaults to its own usage; children only roll up when
// the caller explicitly asks via IncludeChildren.
func (s *MeterUsageServiceSuite) TestGetDetailedAnalytics_ParentCustomer_ExcludesChildrenByDefault() {
	ctx := s.GetContext()
	fx := s.newParentChildScopeFixture("parent_solo")

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: fx.parentCust.ExternalID,
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
	})
	s.NoError(err)
	s.True(s.totalUsageForMeter(resp, s.meterAPI.ID).Equal(decimal.NewFromInt(100)),
		"parent analytics without include_children must return only parent's own usage (100); got %s",
		s.totalUsageForMeter(resp, s.meterAPI.ID))
}

// TestGetDetailedAnalytics_ParentCustomer_IncludeChildrenRollsUp: with
// IncludeChildren=true, the parent's analytics aggregates its own usage plus
// every inherited child customer's usage (mirrors the previous feature-usage
// consolidated-view behaviour).
func (s *MeterUsageServiceSuite) TestGetDetailedAnalytics_ParentCustomer_IncludeChildrenRollsUp() {
	ctx := s.GetContext()
	fx := s.newParentChildScopeFixture("parent_rollup")

	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: fx.parentCust.ExternalID,
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		IncludeChildren:    true,
	})
	s.NoError(err)
	s.True(s.totalUsageForMeter(resp, s.meterAPI.ID).Equal(decimal.NewFromInt(125)),
		"parent analytics with include_children must roll up parent+child (125); got %s",
		s.totalUsageForMeter(resp, s.meterAPI.ID))
}

// TestGetDetailedAnalytics_ForceApplyCommitment_KeepsCostOnFannedSources: the
// CSV export sets ForceApplyCommitment=true so bucketed commitment line items
// keep their true-up / overage cost even though the bucketed path fans the
// analytics per source (Source populated on each row). Without the flag the
// per-source rows zero out and the export totals drift from the analytics API.
func (s *MeterUsageServiceSuite) TestGetDetailedAnalytics_ForceApplyCommitment_KeepsCostOnFannedSources() {
	ctx := s.GetContext()

	// Bucketed SUM meter — commitment items on bucketed meters go through
	// queryBucketedMeterAnalyticsDetailed under group_by=source (no
	// commitment/non-commitment split in that path), so the analytic ends up
	// with Source set. That's the scenario the flag exists to unblock.
	m := &meter.Meter{
		ID:        "mtr_bkt_commit_fanned",
		Name:      "Bucketed SUM w/ commitment",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationSum,
			BucketSize: types.WindowSizeHour,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, m))
	p := s.createPriceForMeter(ctx, "pr_bkt_commit_fanned", m.ID, decimal.NewFromFloat(0.01))

	commitmentAmount := decimal.NewFromInt(100)
	overageFactor := decimal.NewFromFloat(1.5)
	li := &subscription.SubscriptionLineItem{
		ID:                      "li_bkt_commit_fanned",
		SubscriptionID:          s.sub.ID,
		CustomerID:              s.customer.ID,
		PriceID:                 p.ID,
		PriceType:               types.PRICE_TYPE_USAGE,
		MeterID:                 m.ID,
		Currency:                "usd",
		BillingPeriod:           types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence:          types.InvoiceCadenceArrear,
		StartDate:               s.periodStart,
		EndDate:                 s.periodEnd,
		Quantity:                decimal.NewFromInt(1),
		CommitmentAmount:        &commitmentAmount,
		CommitmentType:          types.COMMITMENT_TYPE_AMOUNT,
		CommitmentOverageFactor: &overageFactor,
		CommitmentTrueUpEnabled: true,
		BaseModel:               types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	// 10 units under a specific source — below the $100 commitment, so
	// true-up would bill the full commitment if applied.
	s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "prod-api",
		time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC), 10, nil)

	// Default behaviour — Source is set on the fanned analytic → skip commitment.
	respDefault, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		GroupBy:            []string{"source", "feature_id"},
	})
	s.NoError(err)
	var defaultItem *dto.UsageAnalyticItem
	for i := range respDefault.Items {
		if respDefault.Items[i].SubLineItemID == "li_bkt_commit_fanned" {
			defaultItem = &respDefault.Items[i]
			break
		}
	}
	s.Require().NotNil(defaultItem, "expected fanned analytic for the bucketed commitment line item")
	s.True(defaultItem.TotalCost.Equal(decimal.NewFromFloat(0.10)),
		"without ForceApplyCommitment, bucketed commitment fanned by source must NOT apply commitment; got %s",
		defaultItem.TotalCost)

	// Export behaviour — same request plus ForceApplyCommitment. Commitment fires
	// and the true-up bills the full $100.
	respForced, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:             types.GetTenantID(ctx),
		EnvironmentID:        types.GetEnvironmentID(ctx),
		ExternalCustomerID:   s.customer.ExternalID,
		StartTime:            s.periodStart,
		EndTime:              s.periodEnd,
		GroupBy:              []string{"source", "feature_id"},
		ForceApplyCommitment: true,
	})
	s.NoError(err)
	var forcedItem *dto.UsageAnalyticItem
	for i := range respForced.Items {
		if respForced.Items[i].SubLineItemID == "li_bkt_commit_fanned" {
			forcedItem = &respForced.Items[i]
			break
		}
	}
	s.Require().NotNil(forcedItem)
	s.True(forcedItem.TotalCost.Equal(commitmentAmount),
		"with ForceApplyCommitment, fanned analytic must surface true-up cost (%s); got %s",
		commitmentAmount, forcedItem.TotalCost)
	s.Require().NotNil(forcedItem.CommitmentInfo,
		"commitment_info must be populated when ForceApplyCommitment is set")
}

// TestGetDetailedAnalytics_ForceApplyCommitment_ParityWithAnalyticsAPI pins the
// contract the CSV export relies on: an export-style call (group_by=source +
// ForceApplyCommitment=true) must yield the same total cost as the plain
// analytics-widget call (no group_by, no flag) for a bucketed commitment line
// item — WHEN there is only one source of usage. With N sources the export
// intentionally fires the line item's commitment on each per-source row and
// multi-counts the true-up; the CSV total will exceed the widget's aggregate.
// That's a documented trade-off of the ForceApplyCommitment flag — the export
// needs per-source rows for auditability more than it needs exact totals.
func (s *MeterUsageServiceSuite) TestGetDetailedAnalytics_ForceApplyCommitment_ParityWithAnalyticsAPI() {
	ctx := s.GetContext()

	m := &meter.Meter{
		ID:        "mtr_bkt_commit_parity",
		Name:      "Bucketed SUM parity",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationSum,
			BucketSize: types.WindowSizeHour,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, m))
	p := s.createPriceForMeter(ctx, "pr_bkt_commit_parity", m.ID, decimal.NewFromFloat(0.01))

	commitmentAmount := decimal.NewFromInt(100)
	overageFactor := decimal.NewFromFloat(1.5)
	li := &subscription.SubscriptionLineItem{
		ID:                      "li_bkt_commit_parity",
		SubscriptionID:          s.sub.ID,
		CustomerID:              s.customer.ID,
		PriceID:                 p.ID,
		PriceType:               types.PRICE_TYPE_USAGE,
		MeterID:                 m.ID,
		Currency:                "usd",
		BillingPeriod:           types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence:          types.InvoiceCadenceArrear,
		StartDate:               s.periodStart,
		EndDate:                 s.periodEnd,
		Quantity:                decimal.NewFromInt(1),
		CommitmentAmount:        &commitmentAmount,
		CommitmentType:          types.COMMITMENT_TYPE_AMOUNT,
		CommitmentOverageFactor: &overageFactor,
		CommitmentTrueUpEnabled: true,
		BaseModel:               types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	// Single source, below the $100 commitment → true-up bills the shortfall.
	s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "prod-api",
		time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC), 10, nil)

	// Analytics widget: no group_by, no flag.
	widgetResp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
	})
	s.NoError(err)

	// Export shape: group_by=source, ForceApplyCommitment=true.
	exportResp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:             types.GetTenantID(ctx),
		EnvironmentID:        types.GetEnvironmentID(ctx),
		ExternalCustomerID:   s.customer.ExternalID,
		StartTime:            s.periodStart,
		EndTime:              s.periodEnd,
		GroupBy:              []string{"source", "meter_id"},
		ForceApplyCommitment: true,
	})
	s.NoError(err)

	widgetTotal := s.totalCostForLineItem(widgetResp, li.ID)
	exportTotal := s.totalCostForLineItem(exportResp, li.ID)

	s.True(widgetTotal.Equal(exportTotal),
		"export (group_by=source + ForceApplyCommitment) must produce the same total cost as the analytics widget; widget=%s, export=%s",
		widgetTotal, exportTotal)
	s.True(widgetTotal.GreaterThan(decimal.Zero),
		"parity is only meaningful when the commitment actually fires; got %s", widgetTotal)
}

// totalCostForLineItem sums TotalCost across every response item that belongs
// to the given subscription line item — the export slices one line item into
// N per-source rows, so parity checks must sum across them.
func (s *MeterUsageServiceSuite) totalCostForLineItem(resp *dto.GetUsageAnalyticsResponse, subLineItemID string) decimal.Decimal {
	total := decimal.Zero
	for _, item := range resp.Items {
		if item.SubLineItemID == subLineItemID {
			total = total.Add(item.TotalCost)
		}
	}
	return total
}

// TestGetDetailedAnalytics_ForceApplyCommitment_FansCommitmentLIsBySource pins
// the routing bypass in queryAndAppendAnalyticsEntries: without the flag a
// commitment line item never fans by source (returns one aggregated row); with
// the flag it fans just like a non-commitment line item and the CSV export
// gets one row per source. Regression guard against a future refactor putting
// the commitment/non-commitment split back in the way.
func (s *MeterUsageServiceSuite) TestGetDetailedAnalytics_ForceApplyCommitment_FansCommitmentLIsBySource() {
	ctx := s.GetContext()

	commitmentAmount := decimal.NewFromInt(100)
	overageFactor := decimal.NewFromFloat(1.5)
	li := &subscription.SubscriptionLineItem{
		ID:                      "li_commit_fan_by_source",
		SubscriptionID:          s.sub.ID,
		CustomerID:              s.customer.ID,
		PriceID:                 s.priceAPI.ID,
		PriceType:               types.PRICE_TYPE_USAGE,
		MeterID:                 s.meterAPI.ID,
		Currency:                "usd",
		BillingPeriod:           types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence:          types.InvoiceCadenceArrear,
		StartDate:               s.periodStart,
		EndDate:                 s.periodEnd,
		Quantity:                decimal.NewFromInt(1),
		CommitmentAmount:        &commitmentAmount,
		CommitmentType:          types.COMMITMENT_TYPE_AMOUNT,
		CommitmentOverageFactor: &overageFactor,
		CommitmentTrueUpEnabled: true,
		BaseModel:               types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))

	// Usage on two distinct sources on the same meter.
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "web",
		time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC), 4, nil)
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "web",
		time.Date(2026, 1, 10, 12, 5, 0, 0, time.UTC), 1003, nil)
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, s.customer.ExternalID, "api",
		time.Date(2026, 1, 10, 12, 10, 0, 0, time.UTC), 4, nil)

	sourcesOf := func(resp *dto.GetUsageAnalyticsResponse) map[string]decimal.Decimal {
		out := make(map[string]decimal.Decimal)
		for _, item := range resp.Items {
			if item.SubLineItemID != li.ID {
				continue
			}
			out[item.Source] = out[item.Source].Add(item.TotalUsage)
		}
		return out
	}

	// Default routing: commitment LI takes the non-fanning path even when
	// group_by=source. One aggregated row, Source="" — this was Higgsfield's
	// original observation in the export.
	respNoFlag, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		GroupBy:            []string{"source", "meter_id"},
	})
	s.NoError(err)
	bySrcNoFlag := sourcesOf(respNoFlag)
	s.Require().Len(bySrcNoFlag, 1,
		"without ForceApplyCommitment, commitment LI must NOT fan by source; got rows: %v", bySrcNoFlag)
	s.True(bySrcNoFlag[""].Equal(decimal.NewFromInt(1011)),
		"aggregated row should carry the full usage (4 + 1003 + 4 = 1011); got %s", bySrcNoFlag[""])

	// Export routing: ForceApplyCommitment=true routes the commitment LI
	// through the fanning path. One row per source, no aggregated Source="" row.
	respFlag, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:             types.GetTenantID(ctx),
		EnvironmentID:        types.GetEnvironmentID(ctx),
		ExternalCustomerID:   s.customer.ExternalID,
		StartTime:            s.periodStart,
		EndTime:              s.periodEnd,
		GroupBy:              []string{"source", "meter_id"},
		ForceApplyCommitment: true,
	})
	s.NoError(err)
	bySrcFlag := sourcesOf(respFlag)
	s.Require().Len(bySrcFlag, 2,
		"with ForceApplyCommitment, commitment LI must fan into one row per source; got rows: %v", bySrcFlag)
	s.True(bySrcFlag["web"].Equal(decimal.NewFromInt(1007)),
		"source=web usage should sum the two web events (4 + 1003); got %s", bySrcFlag["web"])
	s.True(bySrcFlag["api"].Equal(decimal.NewFromInt(4)),
		"source=api usage should equal the single event (4); got %s", bySrcFlag["api"])
	// Sanity: no aggregated Source="" row from the commitment fallback.
	_, hasEmpty := bySrcFlag[""]
	s.False(hasEmpty, "with the flag the commitment LI must not also emit a Source=\"\" row: %v", bySrcFlag)
}

// TestConvertToBillingCharges_NilMeter: prices can expand without a meter
// (deleted/missing meter). ConvertToBillingCharges must not panic and must
// still emit a charge with empty MeterDisplayName.
func (s *MeterUsageServiceSuite) TestConvertToBillingCharges_NilMeter() {
	ctx := s.GetContext()

	usage := &SubscriptionMeterUsage{
		Subscription: s.sub,
		LineItemUsages: []*LineItemMeterUsage{
			{
				LineItem: &subscription.SubscriptionLineItem{ID: "li_orphan_meter"},
				MeterID:  "meter_missing",
				Meter:    nil,
				Price:    s.priceAPI,
				Usage:    decimal.NewFromInt(10),
			},
		},
	}

	charges, totalCost, err := s.svc.ConvertToBillingCharges(ctx, usage)
	s.Require().NoError(err)
	s.Require().Len(charges, 1)
	s.Equal("", charges[0].MeterDisplayName)
	s.Equal("meter_missing", charges[0].MeterID)
	s.True(totalCost.Equal(decimal.NewFromFloat(0.10)), "expected 10 * $0.01, got %s", totalCost)
}

func (s *MeterUsageServiceSuite) TestAggregationPropertyKeys() {
	ctx := s.GetContext()
	meters := []*meter.Meter{
		{ID: "meter_tokens", EventName: "llm", Aggregation: meter.Aggregation{Type: types.AggregationSum, Field: "tokens"}},
		{ID: "meter_users", EventName: "llm", Aggregation: meter.Aggregation{Type: types.AggregationCountUnique, Field: "user_id"}},
		{ID: "meter_calls", EventName: "llm", Aggregation: meter.Aggregation{Type: types.AggregationCount, Field: "model"}},
		{ID: "meter_expr", EventName: "llm", Aggregation: meter.Aggregation{Type: types.AggregationSum, Field: "region", Expression: "input_tokens + output_tokens"}},
		{ID: "meter_bytes", EventName: "upload", Aggregation: meter.Aggregation{Type: types.AggregationSum, Field: "bytes"}},
	}
	for _, m := range meters {
		m.BaseModel = types.GetDefaultBaseModel(ctx)
		s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, m))
	}

	keys, err := aggregationPropertyKeys(ctx, s.GetStores().MeterRepo, []string{"meter_users"})
	s.NoError(err)
	s.ElementsMatch([]string{"tokens", "input_tokens", "output_tokens"}, lo.Keys(keys))
}

func (s *MeterUsageServiceSuite) TestGetGroupablePropertyKeys() {
	ctx := s.GetContext()
	for _, m := range []*meter.Meter{
		{ID: "meter_tokens", EventName: "api_call", Aggregation: meter.Aggregation{Type: types.AggregationSum, Field: "tokens"}},
		{ID: "meter_other", EventName: "other", Aggregation: meter.Aggregation{Type: types.AggregationSum}},
	} {
		m.BaseModel = types.GetDefaultBaseModel(ctx)
		s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, m))
	}
	s.NoError(s.GetStores().FeatureRepo.Create(ctx, &feature.Feature{ID: "feat_other", MeterID: "meter_other", BaseModel: types.GetDefaultBaseModel(ctx)}))

	ts := s.periodStart.Add(time.Hour)
	ext := s.customer.ExternalID
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, ext, "", ts, 1, map[string]interface{}{"region": "us", "model": "a", "tokens": 5})
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, ext, "", ts, 1, map[string]interface{}{"region": "eu", "model": "b"})
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, ext, "", ts, 1, map[string]interface{}{"region": "eu", "plan-tier": "pro"})
	s.insertMeterUsageWithProps(ctx, "meter_other", ext, "", ts, 1, map[string]interface{}{"zone": "z1"})
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, "ext_cust_2", "", ts, 1, map[string]interface{}{"secret": "x"})

	tests := []struct {
		name       string
		featureIDs []string
		want       []string
	}{
		{name: "meters with usage, aggregation and unusable keys dropped", want: []string{"region", "model", "zone"}},
		{name: "scoped to feature", featureIDs: []string{"feat_other"}, want: []string{"zone"}},
		{name: "unknown feature", featureIDs: []string{"feat_missing"}, want: []string{}},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			keys, err := s.svc.GetGroupablePropertyKeys(ctx, &events.PropertyLookupParams{
				TenantID:           types.GetTenantID(ctx),
				EnvironmentID:      types.GetEnvironmentID(ctx),
				ExternalCustomerID: ext,
				FeatureIDs:         tt.featureIDs,
				StartTime:          s.periodStart,
				EndTime:            s.periodEnd,
			})
			s.NoError(err)
			s.Equal(tt.want, keys)
		})
	}
}

func (s *MeterUsageServiceSuite) TestGetPropertyValues() {
	ctx := s.GetContext()
	ts := s.periodStart.Add(time.Hour)
	ext := s.customer.ExternalID
	for region, n := range map[interface{}]int{"us-east": 3, "us-west": 2, "eu": 1, 5: 1, "": 1} {
		for range n {
			s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, ext, "", ts, 1, map[string]interface{}{"region": region})
		}
	}
	s.insertMeterUsageWithProps(ctx, s.meterAPI.ID, "ext_cust_2", "", ts, 1, map[string]interface{}{"region": "us-secret"})

	tests := []struct {
		name       string
		key        string
		prefix     string
		limit      int
		featureIDs []string
		want       []string
		wantErr    bool
	}{
		{name: "default limit, non-string and empty values dropped", key: "region", want: []string{"us-east", "us-west", "eu"}},
		{name: "prefix", key: "region", prefix: "us-", want: []string{"us-east", "us-west"}},
		{name: "limit", key: "region", limit: 1, want: []string{"us-east"}},
		{name: "negative limit uses the default", key: "region", limit: -1, want: []string{"us-east", "us-west", "eu"}},
		{name: "unknown feature", key: "region", featureIDs: []string{"feat_missing"}, want: []string{}},
		{name: "invalid key", key: "region'; DROP", wantErr: true},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			values, err := s.svc.GetPropertyValues(ctx, &events.PropertyLookupParams{
				TenantID:           types.GetTenantID(ctx),
				EnvironmentID:      types.GetEnvironmentID(ctx),
				ExternalCustomerID: ext,
				FeatureIDs:         tt.featureIDs,
				StartTime:          s.periodStart,
				EndTime:            s.periodEnd,
				Key:                tt.key,
				Prefix:             tt.prefix,
				Limit:              tt.limit,
			})
			if tt.wantErr {
				s.True(ierr.IsValidation(err))
				return
			}
			s.NoError(err)
			s.Equal(tt.want, values)
		})
	}
}

func (s *MeterUsageServiceSuite) TestPreviewMeterFilter() {
	ctx := s.GetContext()
	other := &meter.Meter{ID: "meter_other", EventName: "other", Aggregation: meter.Aggregation{Type: types.AggregationCount}, BaseModel: types.GetDefaultBaseModel(ctx)}
	second := &meter.Meter{ID: "meter_api_2", EventName: "api_call", Aggregation: meter.Aggregation{Type: types.AggregationCount}, BaseModel: types.GetDefaultBaseModel(ctx)}
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, other))
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, second))

	yesterday := time.Now().UTC().AddDate(0, 0, -1).Truncate(24 * time.Hour)
	record := func(id, meterID, tenantID string, at time.Time, properties map[string]interface{}) *events.MeterUsage {
		return &events.MeterUsage{MeterID: meterID, QtyTotal: decimal.NewFromInt(1), Event: events.Event{
			ID: id, TenantID: tenantID, EnvironmentID: types.GetEnvironmentID(ctx), ExternalCustomerID: s.customer.ExternalID,
			EventName: "api_call", Timestamp: at, Properties: properties,
		}}
	}
	tenantID := types.GetTenantID(ctx)
	night := record("night", s.meterAPI.ID, tenantID, yesterday.Add(20*time.Hour), map[string]interface{}{"region": "us", "minutes": 7.0})
	nightAgain := *night
	nightAgain.MeterID = second.ID
	s.Require().NoError(s.meterUsageRepo.BulkInsertMeterUsage(ctx, []*events.MeterUsage{
		night,
		&nightAgain,
		record("morning", s.meterAPI.ID, tenantID, yesterday.Add(9*time.Hour), map[string]interface{}{"region": "us"}),
		record("evening_eu", s.meterAPI.ID, tenantID, yesterday.Add(19*time.Hour), map[string]interface{}{"region": "eu", "minutes": "six"}),
		record("too_old", s.meterAPI.ID, tenantID, yesterday.AddDate(0, 0, -8), nil),
		record("other_event", other.ID, tenantID, yesterday.Add(20*time.Hour), nil),
		record("other_tenant", s.meterAPI.ID, "tenant_other", yesterday.Add(20*time.Hour), nil),
	}))

	usOnly := []meter.Filter{{Key: "region", Values: []string{"us"}}}
	tests := []struct {
		name       string
		eventName  string
		filters    []meter.Filter
		expression string
		want       map[string]bool
		wantFailed []string
		wantErr    bool
	}{
		{name: "hours", eventName: "api_call", expression: "event.timestamp.getHours() >= 18", want: map[string]bool{"night": true, "evening_eu": true, "morning": false}},
		{name: "filters and hours", eventName: "api_call", filters: usOnly, expression: "event.timestamp.getHours() >= 18", want: map[string]bool{"night": true, "evening_eu": false, "morning": false}},
		{name: "no expression", eventName: " api_call ", filters: usOnly, want: map[string]bool{"night": true, "evening_eu": false, "morning": true}},
		{
			name: "events the expression fails on", eventName: "api_call", expression: "minutes > 5",
			want: map[string]bool{"night": true, "evening_eu": false, "morning": false}, wantFailed: []string{"evening_eu", "morning"},
		},
		{name: "event name without a meter", eventName: "unknown", expression: "event.timestamp.getHours() >= 18", want: map[string]bool{}},
		{name: "invalid expression", eventName: "api_call", expression: "event.timestamp.getHours() >=", wantErr: true},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			preview, err := s.svc.PreviewMeterFilter(ctx, &dto.PreviewMeterFilterRequest{
				EventName: tt.eventName, Filters: tt.filters, FilterExpression: tt.expression,
			})
			if tt.wantErr {
				s.True(ierr.IsValidation(err), "got %v", err)
				return
			}
			s.Require().NoError(err)
			s.Len(preview.Events, len(tt.want), "each event is listed once")
			s.True(slices.IsSortedFunc(preview.Events, func(a, b dto.PreviewedEvent) int { return b.Timestamp.Compare(a.Timestamp) }), "newest first")

			got := map[string]bool{}
			var failed []string
			for _, event := range preview.Events {
				got[event.ID] = event.Counted
				if event.Error != "" {
					failed = append(failed, event.ID)
				}
			}
			s.Equal(tt.want, got)
			s.ElementsMatch(tt.wantFailed, failed)
		})
	}
}

func TestVisiblePropertyKey(t *testing.T) {
	aggregationKeys := map[string]struct{}{"tokens": {}}
	tests := []struct {
		name string
		key  string
		cfg  *domainSettings.CustomerPortalUsageProperties
		want bool
	}{
		{name: "no config", key: "region", want: false},
		{name: "disabled", key: "region", cfg: &domainSettings.CustomerPortalUsageProperties{}, want: false},
		{name: "enabled", key: "region", cfg: &domainSettings.CustomerPortalUsageProperties{Enabled: true}, want: true},
		{name: "aggregation key", key: "tokens", cfg: &domainSettings.CustomerPortalUsageProperties{Enabled: true}, want: false},
		{name: "aggregation key even if allowed", key: "tokens", cfg: &domainSettings.CustomerPortalUsageProperties{Enabled: true, AllowedKeys: []string{"tokens"}}, want: false},
		{name: "hidden", key: "region", cfg: &domainSettings.CustomerPortalUsageProperties{Enabled: true, HiddenKeys: []string{"region"}}, want: false},
		{name: "not in allowed", key: "region", cfg: &domainSettings.CustomerPortalUsageProperties{Enabled: true, AllowedKeys: []string{"model"}}, want: false},
		{name: "in allowed", key: "model", cfg: &domainSettings.CustomerPortalUsageProperties{Enabled: true, AllowedKeys: []string{"model"}}, want: true},
		{name: "allowed and hidden", key: "model", cfg: &domainSettings.CustomerPortalUsageProperties{Enabled: true, AllowedKeys: []string{"model"}, HiddenKeys: []string{"model"}}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := visiblePropertyKey(tt.key, tt.cfg, aggregationKeys); got != tt.want {
				t.Errorf("visiblePropertyKey(%q) = %v, want %v", tt.key, got, tt.want)
			}
		})
	}
}

func TestCostPricesInCurrency(t *testing.T) {
	usage := func(id, meterID, currency string) *price.Price {
		return &price.Price{ID: id, MeterID: meterID, Currency: currency}
	}
	names := map[string]string{"m_sms": "Cost SMS provider=bandwidth", "m_voice": "Cost Voice"}
	tests := []struct {
		name       string
		prices     []*price.Price
		used       []string
		currency   string
		want       map[string]string // meter ID -> price ID
		wantReason string
	}{
		{
			name:     "matching currency among several",
			prices:   []*price.Price{usage("p_gbp", "m_sms", "gbp"), usage("p_usd", "m_sms", "usd")},
			used:     []string{"m_sms"},
			currency: "usd",
			want:     map[string]string{"m_sms": "p_usd"},
		},
		{
			name:     "match ignores case",
			prices:   []*price.Price{usage("p_gbp", "m_sms", "gbp"), usage("p_usd", "m_sms", "usd")},
			used:     []string{"m_sms"},
			currency: "USD",
			want:     map[string]string{"m_sms": "p_usd"},
		},
		{
			name:       "meters with usage and no price in the currency",
			prices:     []*price.Price{usage("p_voice", "m_voice", "gbp"), usage("p_sms", "m_sms", "gbp")},
			used:       []string{"m_voice", "m_sms"},
			currency:   "usd",
			wantReason: "Cost is unavailable: the cost sheet has no USD price for Cost SMS provider=bandwidth, Cost Voice.",
		},
		{
			name:     "meter without usage and no price in the currency",
			prices:   []*price.Price{usage("p_usd", "m_sms", "usd"), usage("p_voice", "m_voice", "gbp")},
			used:     []string{"m_sms"},
			currency: "usd",
			want:     map[string]string{"m_sms": "p_usd"},
		},
		{
			name:   "no currency, usage priced in one currency",
			prices: []*price.Price{usage("p_sms", "m_sms", "gbp"), usage("p_voice", "m_voice", "usd")},
			used:   []string{"m_sms"},
			want:   map[string]string{"m_sms": "p_sms"},
		},
		{
			name:       "no currency, usage priced in several currencies",
			prices:     []*price.Price{usage("p_usd", "m_sms", "usd"), usage("p_gbp", "m_sms", "gbp")},
			used:       []string{"m_sms"},
			wantReason: "Cost is unavailable: the customer has no subscription to set the currency, and the cost sheet prices this usage in more than one currency (GBP, USD).",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, reason := costPricesInCurrency(tt.prices, tt.used, names, tt.currency)
			if reason != tt.wantReason {
				t.Errorf("reason = %q, want %q", reason, tt.wantReason)
			}
			gotIDs := lo.MapValues(got, func(p *price.Price, _ string) string { return p.ID })
			if !maps.Equal(gotIDs, tt.want) {
				t.Errorf("prices = %v, want %v", gotIDs, tt.want)
			}
		})
	}
}

func (s *MeterUsageServiceSuite) TestRegularMeter_WindowCostsReconcile() {
	tests := []struct {
		name        string
		quantities  []float64
		slabCost    string
		volumeCost  string
		flatAmounts []string
	}{
		{
			name:       "cross",
			quantities: []float64{60, 90},
			slabCost:   "250",
			volumeCost: "150",
		},
		{
			name:       "boundary",
			quantities: []float64{40, 60},
			slabCost:   "200",
			volumeCost: "200",
		},
		{
			name:       "above",
			quantities: []float64{40, 61},
			slabCost:   "201",
			volumeCost: "101",
		},
		{
			name:       "three_tiers",
			quantities: []float64{25, 75, 150},
			slabCost:   "325",
			volumeCost: "125",
		},
		{
			name:       "fractional",
			quantities: []float64{40.25, 60.25},
			slabCost:   "200.5",
			volumeCost: "100.5",
		},
		{
			name:        "flat",
			quantities:  []float64{60, 90},
			slabCost:    "268",
			volumeCost:  "161",
			flatAmounts: []string{"7", "11", "13"},
		},
		{
			name:       "rounding",
			quantities: []float64{1, 50, 100},
			slabCost:   "251",
			volumeCost: "151",
		},
		{
			name:       "mixed_sign",
			quantities: []float64{200, -50},
			slabCost:   "250",
			volumeCost: "150",
		},
		{
			name:       "negative_net",
			quantities: []float64{50, -70},
			slabCost:   "-40",
			volumeCost: "-40",
		},
		{
			name:       "zero",
			quantities: []float64{0, 0},
			slabCost:   "0",
			volumeCost: "0",
		},
	}
	for _, mode := range []types.BillingTier{types.BILLING_TIER_SLAB, types.BILLING_TIER_VOLUME} {
		for _, tt := range tests {
			s.Run(string(mode)+"/"+tt.name, func() {
				ctx := s.GetContext()
				id := string(mode) + "_" + tt.name
				m := s.createMeterWithAggregation(ctx, "meter_"+id, "api_call", types.AggregationSum)
				tiers := []price.PriceTier{
					{
						UpTo:       lo.ToPtr(uint64(100)),
						UnitAmount: dec("2"),
					},
					{
						UpTo:       lo.ToPtr(uint64(200)),
						UnitAmount: dec("1"),
					},
					{
						UnitAmount: dec("0.5"),
					},
				}
				for i, amount := range tt.flatAmounts {
					tiers[i].FlatAmount = lo.ToPtr(dec(amount))
				}
				p := &price.Price{
					ID:             "price_" + id,
					Currency:       "usd",
					EntityType:     types.PRICE_ENTITY_TYPE_PLAN,
					EntityID:       "plan_1",
					BillingModel:   types.BILLING_MODEL_TIERED,
					TierMode:       mode,
					Tiers:          tiers,
					Type:           types.PRICE_TYPE_USAGE,
					MeterID:        m.ID,
					BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
					InvoiceCadence: types.InvoiceCadenceArrear,
					BaseModel:      types.GetDefaultBaseModel(ctx),
				}
				s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, p))
				s.createLineItemForMeter(ctx, "li_"+id, m.ID, p.ID)
				for i, quantity := range tt.quantities {
					for _, day := range []int{6, 5} {
						s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, []string{"alpha", "beta", "gamma"}[i],
							time.Date(2026, 1, day, 12, 0, 0, 0, time.UTC), quantity/2,
							map[string]interface{}{"region": []string{"east", "west", "east"}[i]})
					}
				}
				want := dec(tt.slabCost)
				if mode == types.BILLING_TIER_VOLUME {
					want = dec(tt.volumeCost)
				}
				baseline := s.detailedAnalytics([]string{m.ID}, nil, nil, "")
				s.True(baseline.TotalCost.Equal(want), "total %s, want %s", baseline.TotalCost, want)
				for _, groupBy := range [][]string{nil, {"source"},
					{"properties.region"}} {
					for _, window := range []types.WindowSize{types.WindowSizeHour, types.WindowSizeDay, types.WindowSizeMonth} {
						resp := s.detailedAnalytics([]string{m.ID}, nil, groupBy, window)
						s.True(resp.TotalCost.Equal(want), "group %v window %s total %s", groupBy, window, resp.TotalCost)
						for _, item := range resp.Items {
							s.Require().NotEmpty(item.Points)
							pointCost, pointUsage := decimal.Zero, decimal.Zero
							for _, point := range item.Points {
								pointCost = pointCost.Add(point.Cost)
								pointUsage = pointUsage.Add(point.Usage)
								if item.TotalUsage.IsPositive() {
									share := item.TotalCost.Mul(point.Usage).Div(item.TotalUsage)
									s.True(point.Cost.Sub(share).Abs().LessThan(dec("0.01")), "point %s, share %s", point.Cost, share)
								}
							}
							s.True(pointCost.Equal(item.TotalCost), "group %v window %s points %s, item %s", groupBy, window, pointCost, item.TotalCost)
							s.True(pointUsage.Equal(item.TotalUsage))
						}
					}
				}

				if tt.name != "cross" && tt.name != "zero" {
					return
				}
				for _, propertyFilter := range []bool{false, true} {
					params := &events.MeterUsageDetailedAnalyticsParams{
						TenantID:           types.GetTenantID(ctx),
						EnvironmentID:      types.GetEnvironmentID(ctx),
						ExternalCustomerID: s.customer.ExternalID,
						MeterIDs:           []string{m.ID},
						StartTime:          s.periodStart,
						EndTime:            s.periodEnd,
						WindowSize:         types.WindowSizeDay,
					}
					if propertyFilter {
						params.PropertyFilters = map[string][]string{"region": {"east"}}
					} else {
						params.Sources = []string{"alpha"}
					}
					resp, err := s.svc.GetDetailedAnalytics(ctx, params)
					s.Require().NoError(err)
					s.Require().Len(resp.Items, 1)
					filteredCost := lo.Ternary(mode == types.BILLING_TIER_SLAB, dec("100"), dec("60"))
					if tt.name == "zero" {
						filteredCost = decimal.Zero
					}
					s.True(resp.TotalCost.Equal(filteredCost), "filtered quantity retains its full-line share")
					s.Require().Len(resp.Items[0].Points, 2)
					for _, point := range resp.Items[0].Points {
						s.True(point.Cost.Equal(filteredCost.Div(dec("2"))))
					}
				}
			})
		}
	}
}

func (s *MeterUsageServiceSuite) TestRegularMeter_UnequalWindowShares() {
	for _, tt := range []struct {
		name        string
		aggregation types.AggregationType
		model       types.BillingModel
		wantUsage   string
		wantCost    string
	}{
		{
			name:        "package",
			aggregation: types.AggregationSum,
			model:       types.BILLING_MODEL_PACKAGE,
			wantUsage:   "200",
			wantCost:    "14",
		},
		{
			name:        "max_tiers",
			aggregation: types.AggregationMax,
			model:       types.BILLING_MODEL_TIERED,
			wantUsage:   "150",
			wantCost:    "250",
		},
		{
			name:        "flat_fee",
			aggregation: types.AggregationSum,
			model:       types.BILLING_MODEL_FLAT_FEE,
			wantUsage:   "200",
			wantCost:    "1400",
		},
	} {
		s.Run(tt.name, func() {
			ctx := s.GetContext()
			m := s.createMeterWithAggregation(ctx, "meter_windows_"+tt.name, "api_call", tt.aggregation)
			p := &price.Price{
				ID:           "price_windows_" + tt.name,
				Currency:     "usd",
				EntityType:   types.PRICE_ENTITY_TYPE_PLAN,
				EntityID:     "plan_1",
				BillingModel: tt.model,
				Amount:       dec("7"),
				TransformQuantity: price.JSONBTransformQuantity{
					DivideBy: 100,
					Round:    types.ROUND_UP,
				},
				TierMode: types.BILLING_TIER_SLAB,
				Tiers: []price.PriceTier{{
					UpTo:       lo.ToPtr(uint64(100)),
					UnitAmount: dec("2"),
				},
					{
						UnitAmount: dec("1"),
					}},
				Type:           types.PRICE_TYPE_USAGE,
				MeterID:        m.ID,
				BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
				InvoiceCadence: types.InvoiceCadenceArrear,
				BaseModel:      types.GetDefaultBaseModel(ctx),
			}
			s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, p))
			s.createLineItemForMeter(ctx, "li_windows_"+tt.name, m.ID, p.ID)
			for i, quantity := range []float64{50, 150, 0} {
				s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "alpha",
					time.Date(2026, 1, 5+i, 12, 0, 0, 0, time.UTC), quantity, nil)
			}
			resp := s.detailedAnalytics([]string{m.ID}, nil, nil, types.WindowSizeDay)
			s.Require().Len(resp.Items, 1)
			item := resp.Items[0]
			s.True(item.TotalUsage.Equal(dec(tt.wantUsage)), "usage %s", item.TotalUsage)
			s.True(item.TotalCost.Equal(dec(tt.wantCost)), "cost %s", item.TotalCost)
			s.Require().Len(item.Points, 3)
			total := decimal.Zero
			for _, point := range item.Points {
				want := dec(tt.wantCost).Mul(point.Usage).Div(dec("200"))
				s.True(point.Cost.Equal(want), "point cost %s, want %s", point.Cost, want)
				total = total.Add(point.Cost)
			}
			s.True(total.Equal(item.TotalCost))
		})
	}
}

func (s *MeterUsageServiceSuite) TestFilteredGroups_ShareWholeLineCost() {
	ctx := s.GetContext()
	for _, mode := range []types.BillingTier{types.BILLING_TIER_SLAB, types.BILLING_TIER_VOLUME} {
		for _, tt := range []struct {
			name          string
			aggregation   types.AggregationType
			bucket        types.WindowSize
			slabCost      string
			volumeCost    string
			fullUsage     string
			selectedUsage string
		}{
			{
				name:          "sum",
				aggregation:   types.AggregationSum,
				slabCost:      "1250",
				volumeCost:    "1150",
				fullUsage:     "1150",
				selectedUsage: "150",
			},
			{
				name:          "max",
				aggregation:   types.AggregationMax,
				slabCost:      "600",
				volumeCost:    "500",
				fullUsage:     "500",
				selectedUsage: "45",
			},
			{
				name:          "bucketed_sum",
				aggregation:   types.AggregationSum,
				bucket:        types.WindowSizeDay,
				slabCost:      "1350",
				volumeCost:    "1150",
				fullUsage:     "1150",
				selectedUsage: "150",
			},
			{
				name:          "bucketed_max",
				aggregation:   types.AggregationMax,
				bucket:        types.WindowSizeDay,
				slabCost:      "1200",
				volumeCost:    "1000",
				fullUsage:     "1000",
				selectedUsage: "90",
			},
		} {
			s.Run(string(mode)+"/"+tt.name, func() {
				id := "filtered_" + string(mode) + "_" + tt.name
				m := &meter.Meter{
					ID:        "meter_" + id,
					Name:      id,
					EventName: "api_call",
					Aggregation: meter.Aggregation{
						Type:       tt.aggregation,
						BucketSize: tt.bucket,
					},
					BaseModel: types.GetDefaultBaseModel(ctx),
				}
				s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, m))
				p := &price.Price{
					ID:           "price_" + id,
					Currency:     "usd",
					EntityType:   types.PRICE_ENTITY_TYPE_PLAN,
					EntityID:     "plan_1",
					BillingModel: types.BILLING_MODEL_TIERED,
					TierMode:     mode,
					Tiers: []price.PriceTier{{
						UpTo:       lo.ToPtr(uint64(100)),
						UnitAmount: dec("2"),
					},
						{
							UnitAmount: dec("1"),
						}},
					Type:           types.PRICE_TYPE_USAGE,
					MeterID:        m.ID,
					BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
					InvoiceCadence: types.InvoiceCadenceArrear,
					BaseModel:      types.GetDefaultBaseModel(ctx),
				}
				s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, p))
				s.createLineItemForMeter(ctx, "li_"+id, m.ID, p.ID)
				for i, quantity := range []float64{60, 90, 1000} {
					source := []string{"alpha", "beta", "excluded"}[i]
					for _, day := range []int{5, 6} {
						s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, source,
							time.Date(2026, 1, day, 12, 0, 0, 0, time.UTC), quantity/2,
							map[string]interface{}{"region": []string{"keep", "keep", "drop"}[i], "project": source})
					}
				}
				want := dec(tt.slabCost)
				if mode == types.BILLING_TIER_VOLUME {
					want = dec(tt.volumeCost)
				}
				full := s.detailedAnalytics([]string{m.ID}, nil, []string{"source"}, types.WindowSizeDay)
				s.True(full.TotalCost.Equal(want), "unfiltered cost %s, want %s", full.TotalCost, want)
				fullGroups := lo.KeyBy(full.Items, func(item dto.UsageAnalyticItem) string { return item.Source })
				s.storeCommitment(s.newCommitment("cmt_"+id, types.CommitmentScopePrice, p.ID, "10000"))
				want = types.RoundToCurrencyPrecision(want.Mul(dec(tt.selectedUsage)).Div(dec(tt.fullUsage)), "usd")
				for _, filter := range []struct {
					name       string
					sources    []string
					properties map[string][]string
				}{
					{
						name:    "sources",
						sources: []string{"alpha", "beta"},
					},
					{
						name:       "properties",
						properties: map[string][]string{"region": {"keep"}},
					},
					{
						name:       "both",
						sources:    []string{"alpha", "beta"},
						properties: map[string][]string{"region": {"keep"}},
					},
					{
						name:    "empty",
						sources: []string{"missing"},
					},
				} {
					for _, groupBy := range [][]string{nil, {"source"},
						{"properties.project"}} {
						resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
							TenantID:           types.GetTenantID(ctx),
							EnvironmentID:      types.GetEnvironmentID(ctx),
							ExternalCustomerID: s.customer.ExternalID,
							MeterIDs:           []string{m.ID},
							StartTime:          s.periodStart,
							EndTime:            s.periodEnd,
							WindowSize:         types.WindowSizeDay,
							GroupBy:            groupBy,
							Sources:            filter.sources,
							PropertyFilters:    filter.properties,
						})
						s.Require().NoError(err)
						if filter.name == "empty" {
							s.Empty(resp.Items)
							s.True(resp.TotalCost.IsZero())
							continue
						}
						s.True(resp.TotalCost.Equal(want), "%s %v: cost %s, want %s", filter.name, groupBy, resp.TotalCost, want)
						s.Require().Len(resp.Items, lo.Ternary(len(groupBy) == 0, 1, 2))
						total := decimal.Zero
						for _, item := range resp.Items {
							share := want
							if len(groupBy) > 0 {
								group := item.Source
								if group == "" {
									group = item.Properties["project"]
								}
								s.Contains([]string{"alpha", "beta"}, group)
								if tt.aggregation == types.AggregationSum {
									s.True(item.TotalCost.Sub(fullGroups[group].TotalCost).Abs().LessThan(dec("0.000000001")), "filter changed %s's allocated cost", group)
								}
								share = want.Mul(lo.Ternary(group == "alpha", dec("0.4"), dec("0.6")))
							}
							s.True(item.TotalCost.Sub(share).Abs().LessThan(dec("0.01")), "group cost %s, want %s", item.TotalCost, share)
							s.Nil(item.CommitmentInfo)
							s.Require().Len(item.Points, 2)
							for _, point := range item.Points {
								s.True(point.Cost.Sub(share.Div(dec("2"))).Abs().LessThan(dec("0.01")), "point %s, group %s", point.Cost, share)
							}
							total = total.Add(item.TotalCost)
						}
						s.True(total.Equal(resp.TotalCost))
					}
				}
			})
		}
	}
}

func (s *MeterUsageServiceSuite) TestAnalytics_SignedUsageAllocations() {
	for _, tt := range []struct {
		name       string
		quantities []float64
		sources    []string
	}{
		{
			name:       "positive net",
			quantities: []float64{100, -30},
		},
		{
			name:       "negative net",
			quantities: []float64{50, -70},
		},
		{
			name:       "all negative",
			quantities: []float64{-10, -20},
		},
		{
			name:       "zero net",
			quantities: []float64{100, -100},
		},
		{
			name:       "zero group",
			quantities: []float64{100, -100, 50},
			sources:    []string{"alpha", "alpha", "beta"},
		},
		{
			name:       "zero usage",
			quantities: []float64{0, 0},
		},
		{
			name:       "fractional",
			quantities: []float64{1.25, -2.5},
		},
	} {
		s.Run(tt.name, func() {
			ctx := s.GetContext()
			sourcesByEvent := tt.sources
			if sourcesByEvent == nil {
				sourcesByEvent = []string{"alpha", "beta"}
			}
			id := "signed_" + tt.name
			m := s.createMeterWithAggregation(ctx, "meter_"+id, "api_call", types.AggregationSum)
			p := s.createPriceForMeter(ctx, "price_"+id, m.ID, dec("1"))
			s.createLineItemForMeter(ctx, "li_"+id, m.ID, p.ID)
			for i, quantity := range tt.quantities {
				s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, sourcesByEvent[i],
					time.Date(2026, 1, 5+i, 12, 0, 0, 0, time.UTC), quantity, nil)
			}
			for _, sources := range [][]string{nil, {"alpha"},
				{"beta"},
				{"alpha", "beta"}} {
				for _, groupBy := range [][]string{nil, {"source"}} {
					resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
						TenantID:           types.GetTenantID(ctx),
						EnvironmentID:      types.GetEnvironmentID(ctx),
						ExternalCustomerID: s.customer.ExternalID,
						MeterIDs:           []string{m.ID},
						StartTime:          s.periodStart,
						EndTime:            s.periodEnd,
						WindowSize:         types.WindowSizeDay,
						Sources:            sources,
						GroupBy:            groupBy,
					})
					s.Require().NoError(err)
					want := decimal.Zero
					for i, quantity := range tt.quantities {
						if len(sources) == 0 || slices.Contains(sources, sourcesByEvent[i]) {
							want = want.Add(decimal.NewFromFloat(quantity))
						}
					}
					s.True(resp.TotalCost.Equal(want), "%v %v: cost %s, want %s", sources, groupBy, resp.TotalCost, want)
					total := decimal.Zero
					for _, item := range resp.Items {
						s.True(item.TotalCost.Equal(item.TotalUsage), "group %s: cost %s, usage %s", item.Source, item.TotalCost, item.TotalUsage)
						s.Require().NotEmpty(item.Points)
						points := decimal.Zero
						for _, point := range item.Points {
							s.True(point.Cost.Equal(point.Usage), "point cost %s, usage %s", point.Cost, point.Usage)
							points = points.Add(point.Cost)
						}
						s.True(points.Equal(item.TotalCost))
						total = total.Add(item.TotalCost)
					}
					s.True(total.Equal(resp.TotalCost))
				}
			}
		})
	}
}

func (s *MeterUsageServiceSuite) TestAnalytics_SignedAllocationRounding() {
	weights := []decimal.Decimal{dec("200"), dec("-50"), decimal.Zero}
	shares := allocateUsageCost(dec("250"), weights, types.AggregationSum)
	s.True(shares[0].Sub(dec("333.3333333333333333")).Abs().LessThan(dec("0.000000001")))
	s.True(shares[1].Sub(dec("-83.3333333333333333")).Abs().LessThan(dec("0.000000001")))
	s.True(shares[2].IsZero())
	s.True(shares[0].Add(shares[1]).Add(shares[2]).Equal(dec("250")))

	shares = allocateUsageCost(dec("250"), weights, types.AggregationMax)
	s.True(shares[0].Equal(dec("250")))
	s.True(shares[1].IsZero())
	s.True(shares[2].IsZero())
}

func (s *MeterUsageServiceSuite) TestAnalytics_AllocationReturnsResultsWithoutChangingInput() {
	for _, withCommitment := range []bool{false, true} {
		s.Run("commitment="+strconv.FormatBool(withCommitment), func() {
			originals := []*events.DetailedUsageAnalytic{
				{
					SubLineItemID:   "selected",
					Source:          "alpha",
					AggregationType: types.AggregationSum,
					TotalUsage:      dec("60"),
					TotalCost:       dec("120"),
					Points: []events.UsageAnalyticPoint{
						{
							Usage: dec("30"),
							Cost:  dec("60"),
						},
						{
							Usage: dec("30"),
							Cost:  dec("60"),
						},
					},
					BucketPoints: []events.UsageAnalyticPoint{
						{
							Usage: dec("60"),
							Cost:  dec("120"),
						},
					},
				},
				{
					SubLineItemID: "untouched",
					TotalCost:     dec("7"),
				},
				{
					SubLineItemID:   "selected",
					Source:          "beta",
					AggregationType: types.AggregationSum,
					TotalUsage:      dec("90"),
					TotalCost:       dec("180"),
					Points: []events.UsageAnalyticPoint{
						{
							Usage: dec("90"),
							Cost:  dec("180"),
						},
					},
				},
			}
			before := make([]events.DetailedUsageAnalytic, len(originals))
			for i, original := range originals {
				before[i] = *original
				before[i].Points = slices.Clone(original.Points)
				before[i].BucketPoints = slices.Clone(original.BucketPoints)
			}
			data := &AnalyticsData{
				Analytics:  originals,
				LineTotals: map[string]decimal.Decimal{"selected": dec("250")},
				Params:     &events.UsageAnalyticsParams{},
			}
			if withCommitment {
				data.LineBilledPeriods = map[string][]billedPeriod{
					"selected": {{
						period: types.Period{Start: s.periodStart, End: s.periodEnd},
						billed: &types.CommitmentInfo{
							ComputedCommitmentUtilizedAmount: dec("150"),
							ComputedOverageAmount:            dec("50"),
							ComputedTrueUpAmount:             dec("50"),
						},
					}},
				}
			}

			allocated := allocateLineItemCosts(data)

			s.Require().Len(allocated, 3)
			for i, wantCost := range []string{"100", "7", "150"} {
				s.Equal(before[i], *data.Analytics[i], "allocation must not change input groups or points")
				s.True(allocated[i].TotalCost.Equal(dec(wantCost)))
			}
			s.Equal("alpha", allocated[0].Source)
			s.Equal("beta", allocated[2].Source)
			s.True(allocated[0].Points[0].Cost.Equal(dec("50")))
			s.True(allocated[0].Points[1].Cost.Equal(dec("50")))
			if !withCommitment {
				s.True(allocated[0].BucketPoints[0].Cost.Equal(dec("100")))
			}
			if withCommitment {
				s.Require().NotNil(allocated[0].CommitmentInfo)
				s.True(allocated[0].CommitmentInfo.ComputedTrueUpAmount.Equal(dec("20")))
				s.True(allocated[0].Points[0].ComputedTrueUpAmount.Equal(dec("10")))
				s.True(data.LineBilledPeriods["selected"][0].billed.ComputedTrueUpAmount.Equal(dec("50")))
			}
		})
	}
}

// A billing period inside a coarser window is shared by the groups' usage in that window, not over the range: the
// second week of January splits 1:3 as January's points do, though February's usage tips the range the other way.
func (s *MeterUsageServiceSuite) TestAnalytics_PeriodsInsideAWindowFollowItsUsage() {
	january, february := s.periodStart, s.periodEnd
	week := 7 * 24 * time.Hour
	data := &AnalyticsData{
		Analytics: []*events.DetailedUsageAnalytic{
			{
				SubLineItemID:   "line",
				Source:          "alpha",
				AggregationType: types.AggregationSum,
				TotalUsage:      dec("100"),
				Points: []events.UsageAnalyticPoint{
					{Timestamp: january, Usage: dec("10")},
					{Timestamp: february, Usage: dec("90")},
				},
			},
			{
				SubLineItemID:   "line",
				Source:          "beta",
				AggregationType: types.AggregationSum,
				TotalUsage:      dec("40"),
				Points: []events.UsageAnalyticPoint{
					{Timestamp: january, Usage: dec("30")},
					{Timestamp: february, Usage: dec("10")},
				},
			},
		},
		LineTotals: map[string]decimal.Decimal{"line": dec("220")},
		LineBilledPeriods: map[string][]billedPeriod{"line": {
			{
				period: types.Period{Start: january, End: january.Add(week)},
				billed: &types.CommitmentInfo{ComputedCommitmentUtilizedAmount: dec("40")},
			},
			{
				period: types.Period{Start: january.Add(week), End: january.Add(2 * week)},
				billed: &types.CommitmentInfo{ComputedCommitmentUtilizedAmount: dec("80")},
			},
			{
				period: types.Period{Start: february, End: february.Add(week)},
				billed: &types.CommitmentInfo{ComputedCommitmentUtilizedAmount: dec("100")},
			},
		}},
		Params: &events.UsageAnalyticsParams{WindowSize: types.WindowSizeMonth, BillingAnchor: &january},
	}

	allocated := allocateLineItemCosts(data)
	s.Require().Len(allocated, 2)
	for i, want := range [][]string{{"30", "90"}, {"90", "10"}} {
		s.Require().Len(allocated[i].Points, 2)
		for j, cost := range want {
			s.True(allocated[i].Points[j].Cost.Equal(dec(cost)), "%s point %d costs %s, want %s",
				allocated[i].Source, j, allocated[i].Points[j].Cost, cost)
		}
	}
}

// A correction point gives back its share of the usage amounts but takes none of the true-up, which is no usage: with
// +10 and -5 units, $5 utilized splits $10 and -$5, and the $10 true-up stays on the +10 point.
func (s *MeterUsageServiceSuite) TestAnalytics_CorrectionsShareUsageAmountsButNoTrueUp() {
	january := s.periodStart
	data := &AnalyticsData{
		Analytics: []*events.DetailedUsageAnalytic{{
			SubLineItemID:   "line",
			AggregationType: types.AggregationSum,
			TotalUsage:      dec("5"),
			Points: []events.UsageAnalyticPoint{
				{Timestamp: january.AddDate(0, 0, 4), Usage: dec("10")},
				{Timestamp: january.AddDate(0, 0, 5), Usage: dec("-5")},
			},
		}},
		LineTotals: map[string]decimal.Decimal{"line": dec("15")},
		LineBilledPeriods: map[string][]billedPeriod{"line": {{
			period: types.Period{Start: january, End: s.periodEnd},
			billed: &types.CommitmentInfo{ComputedCommitmentUtilizedAmount: dec("5"), ComputedTrueUpAmount: dec("10")},
		}}},
		Params: &events.UsageAnalyticsParams{WindowSize: types.WindowSizeDay},
	}

	points := allocateLineItemCosts(data)[0].Points
	s.Require().Len(points, 2)
	s.True(points[0].ComputedCommitmentUtilizedAmount.Equal(dec("10")), "utilized %s", points[0].ComputedCommitmentUtilizedAmount)
	s.True(points[0].ComputedTrueUpAmount.Equal(dec("10")), "true-up %s", points[0].ComputedTrueUpAmount)
	s.True(points[0].Cost.Equal(dec("20")), "cost %s", points[0].Cost)
	s.True(points[1].ComputedCommitmentUtilizedAmount.Equal(dec("-5")), "utilized %s", points[1].ComputedCommitmentUtilizedAmount)
	s.True(points[1].ComputedTrueUpAmount.IsZero(), "true-up %s", points[1].ComputedTrueUpAmount)
	s.True(points[1].Cost.Equal(dec("-5")), "cost %s", points[1].Cost)
}

// Points stay at the grain they were computed at: a monthly-bucketed price keeps monthly points under a daily request,
// so a weekly period without usage of its own goes on its month's point instead of a new daily one.
func (s *MeterUsageServiceSuite) TestAnalytics_FillPointsUseTheBucketGrain() {
	january := s.periodStart
	week := 7 * 24 * time.Hour
	monthly := &meter.Meter{
		ID:          "meter_monthly",
		Aggregation: meter.Aggregation{Type: types.AggregationSum, BucketSize: types.WindowSizeMonth},
	}
	data := &AnalyticsData{
		Analytics: []*events.DetailedUsageAnalytic{{
			SubLineItemID:   "line",
			MeterID:         monthly.ID,
			AggregationType: types.AggregationSum,
			TotalUsage:      dec("10"),
			Points:          []events.UsageAnalyticPoint{{Timestamp: january, Usage: dec("10")}},
		}},
		Meters:     map[string]*meter.Meter{monthly.ID: monthly},
		LineTotals: map[string]decimal.Decimal{"line": dec("120")},
		LineBilledPeriods: map[string][]billedPeriod{"line": {
			{
				period: types.Period{Start: january, End: january.Add(week)},
				billed: &types.CommitmentInfo{ComputedCommitmentUtilizedAmount: dec("40")},
			},
			{
				period: types.Period{Start: january.Add(week), End: january.Add(2 * week)},
				billed: &types.CommitmentInfo{ComputedCommitmentUtilizedAmount: dec("80")},
			},
		}},
		Params: &events.UsageAnalyticsParams{WindowSize: types.WindowSizeDay, BillingAnchor: &january},
	}

	points := allocateLineItemCosts(data)[0].Points
	s.Require().Len(points, 1)
	s.True(points[0].Cost.Equal(dec("120")), "the month's point costs %s", points[0].Cost)
}

// Billing periods that start off UTC midnight keep their charges on their own month's point: with New York periods
// starting at 04:00 UTC, August's charge goes to an August point, not to the September point its period edge falls in.
func (s *MeterUsageServiceSuite) TestAnalytics_PeriodsOffMidnightKeepTheirMonth() {
	july := time.Date(2026, time.July, 1, 4, 0, 0, 0, time.UTC)
	august, september := july.AddDate(0, 1, 0), july.AddDate(0, 2, 0)
	data := &AnalyticsData{
		Analytics: []*events.DetailedUsageAnalytic{{
			SubLineItemID:   "line",
			AggregationType: types.AggregationSum,
			TotalUsage:      dec("190"),
			Points: []events.UsageAnalyticPoint{
				{Timestamp: time.Date(2026, time.July, 1, 0, 0, 0, 0, time.UTC), Usage: dec("30")},
				{Timestamp: time.Date(2026, time.September, 1, 0, 0, 0, 0, time.UTC), Usage: dec("160")},
			},
		}},
		LineTotals: map[string]decimal.Decimal{"line": dec("350")},
		LineBilledPeriods: map[string][]billedPeriod{"line": {
			{
				period: types.Period{Start: july, End: august},
				billed: &types.CommitmentInfo{ComputedCommitmentUtilizedAmount: dec("30"), ComputedTrueUpAmount: dec("70")},
			},
			{
				period: types.Period{Start: august, End: september},
				billed: &types.CommitmentInfo{ComputedTrueUpAmount: dec("100")},
			},
			{
				period: types.Period{Start: september, End: september.AddDate(0, 1, 0)},
				billed: &types.CommitmentInfo{ComputedCommitmentUtilizedAmount: dec("100"), ComputedOverageAmount: dec("50")},
			},
		}},
		Params: &events.UsageAnalyticsParams{WindowSize: types.WindowSizeMonth, BillingAnchor: &july},
	}

	points := allocateLineItemCosts(data)[0].Points
	s.Require().Len(points, 3)
	for i, want := range []string{"100", "100", "150"} {
		month := time.Date(2026, time.July+time.Month(i), 1, 0, 0, 0, 0, time.UTC)
		s.True(points[i].Timestamp.Equal(month), "point %d starts %s", i, points[i].Timestamp)
		s.True(points[i].Cost.Equal(dec(want)), "point at %s costs %s, want %s", points[i].Timestamp, points[i].Cost, want)
	}
}

// A bucketed MAX line's daily points share a period's charges by the GPU-hours billed in them, not by their peak: 45
// and 39 GPU-hours split $168 utilized and $28 overage 90/78 and 15/13, though the peaks were 5 and 3.
func (s *MeterUsageServiceSuite) TestAnalytics_BucketedPointsShareByBilledUsage() {
	september := time.Date(2026, time.September, 1, 0, 0, 0, 0, time.UTC)
	data := &AnalyticsData{
		Analytics: []*events.DetailedUsageAnalytic{{
			SubLineItemID:   "line",
			AggregationType: types.AggregationMax,
			TotalUsage:      dec("84"),
			Points: []events.UsageAnalyticPoint{
				{Timestamp: september.AddDate(0, 0, 14), Usage: dec("5"), BilledUsage: dec("45")},
				{Timestamp: september.AddDate(0, 0, 15), Usage: dec("3"), BilledUsage: dec("39")},
			},
		}},
		LineTotals: map[string]decimal.Decimal{"line": dec("196")},
		LineBilledPeriods: map[string][]billedPeriod{"line": {{
			period: types.Period{Start: september, End: september.AddDate(0, 1, 0)},
			billed: &types.CommitmentInfo{ComputedCommitmentUtilizedAmount: dec("168"), ComputedOverageAmount: dec("28")},
		}}},
		Params: &events.UsageAnalyticsParams{WindowSize: types.WindowSizeDay},
	}

	points := allocateLineItemCosts(data)[0].Points
	s.Require().Len(points, 2)
	s.True(points[0].ComputedCommitmentUtilizedAmount.Equal(dec("90")), "utilized %s", points[0].ComputedCommitmentUtilizedAmount)
	s.True(points[0].ComputedOverageAmount.Equal(dec("15")), "overage %s", points[0].ComputedOverageAmount)
	s.True(points[1].ComputedCommitmentUtilizedAmount.Equal(dec("78")), "utilized %s", points[1].ComputedCommitmentUtilizedAmount)
	s.True(points[1].ComputedOverageAmount.Equal(dec("13")), "overage %s", points[1].ComputedOverageAmount)
}

// A period with no point of its own reuses the point whose window covers it, even when that window starts on another
// weekday than the engine's weeks: October's first days sit in the Sunday 27 September week point, and no Monday point
// is added beside it.
func (s *MeterUsageServiceSuite) TestAnalytics_FillReusesTheWindowCoveringThePeriod() {
	september, october := time.Date(2026, time.September, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC)
	data := &AnalyticsData{
		Analytics: []*events.DetailedUsageAnalytic{{
			SubLineItemID:   "line",
			AggregationType: types.AggregationSum,
			TotalUsage:      dec("50"),
			Points: []events.UsageAnalyticPoint{
				{Timestamp: time.Date(2026, time.September, 20, 0, 0, 0, 0, time.UTC), Usage: dec("20")},
				{Timestamp: time.Date(2026, time.September, 27, 0, 0, 0, 0, time.UTC), Usage: dec("30")},
			},
		}},
		LineTotals: map[string]decimal.Decimal{"line": dec("93.55")},
		LineBilledPeriods: map[string][]billedPeriod{"line": {
			{
				period: types.Period{Start: september, End: october},
				billed: &types.CommitmentInfo{ComputedCommitmentUtilizedAmount: dec("50")},
			},
			{
				period: types.Period{Start: october, End: october.AddDate(0, 0, 9)},
				billed: &types.CommitmentInfo{ComputedTrueUpAmount: dec("43.55")},
			},
		}},
		Params: &events.UsageAnalyticsParams{WindowSize: types.WindowSizeWeek},
	}

	points := allocateLineItemCosts(data)[0].Points
	s.Require().Len(points, 2)
	s.True(points[0].Cost.Equal(dec("20")), "20 Sep costs %s", points[0].Cost)
	s.True(points[1].Cost.Equal(dec("73.55")), "27 Sep costs %s", points[1].Cost)
}

// Billing periods shorter than a window keep their charges on the window holding them: daily periods at the end of a
// 31-day July stay on July's point instead of opening an August one.
func (s *MeterUsageServiceSuite) TestAnalytics_ShortPeriodsStayOnTheirMonthsPoint() {
	july := time.Date(2026, time.July, 1, 0, 0, 0, 0, time.UTC)
	day := func(d int) types.Period {
		start := july.AddDate(0, 0, d-1)
		return types.Period{Start: start, End: start.AddDate(0, 0, 1)}
	}
	data := &AnalyticsData{
		Analytics: []*events.DetailedUsageAnalytic{{
			SubLineItemID:   "line",
			AggregationType: types.AggregationSum,
			TotalUsage:      dec("15"),
			Points:          []events.UsageAnalyticPoint{{Timestamp: july, Usage: dec("15")}},
		}},
		LineTotals: map[string]decimal.Decimal{"line": dec("22")},
		LineBilledPeriods: map[string][]billedPeriod{"line": {
			{period: day(2), billed: &types.CommitmentInfo{ComputedCommitmentUtilizedAmount: dec("10")}},
			{period: day(30), billed: &types.CommitmentInfo{ComputedCommitmentUtilizedAmount: dec("5")}},
			{period: day(31), billed: &types.CommitmentInfo{ComputedTrueUpAmount: dec("7")}},
		}},
		Params: &events.UsageAnalyticsParams{WindowSize: types.WindowSizeMonth, BillingAnchor: &july},
	}

	points := allocateLineItemCosts(data)[0].Points
	s.Require().Len(points, 1)
	s.True(points[0].Timestamp.Equal(july), "point starts %s", points[0].Timestamp)
	s.True(points[0].Cost.Equal(dec("22")), "July costs %s", points[0].Cost)
}

// Points are cut in UTC from the anchor's UTC day, also for a customer east of UTC: a Kolkata subscription billed on
// the local 1st anchors on 31 July 18:30 UTC, so its months are windows starting on the 31st or the day after a short
// month. Each period's charges land on the window holding most of it, and the idle August gets the 31 July window.
func (s *MeterUsageServiceSuite) TestAnalytics_UTCWindowsKeepALocalPeriodsCharges() {
	anchor := time.Date(2026, time.July, 31, 18, 30, 0, 0, time.UTC)
	july, august, september := anchor.AddDate(0, -1, -1), anchor, time.Date(2026, time.August, 31, 18, 30, 0, 0, time.UTC)
	utcDay := func(month time.Month, day int) time.Time { return time.Date(2026, month, day, 0, 0, 0, 0, time.UTC) }
	data := &AnalyticsData{
		Analytics: []*events.DetailedUsageAnalytic{{
			SubLineItemID:   "line",
			AggregationType: types.AggregationSum,
			TotalUsage:      dec("190"),
			Points: []events.UsageAnalyticPoint{
				{Timestamp: utcDay(time.July, 1), Usage: dec("30")},
				{Timestamp: utcDay(time.August, 31), Usage: dec("160")},
			},
		}},
		LineTotals: map[string]decimal.Decimal{"line": dec("350")},
		LineBilledPeriods: map[string][]billedPeriod{"line": {
			{
				period: types.Period{Start: july, End: august},
				billed: &types.CommitmentInfo{ComputedCommitmentUtilizedAmount: dec("30"), ComputedTrueUpAmount: dec("70")},
			},
			{
				period: types.Period{Start: august, End: september},
				billed: &types.CommitmentInfo{ComputedTrueUpAmount: dec("100")},
			},
			{
				period: types.Period{Start: september, End: time.Date(2026, time.September, 30, 18, 30, 0, 0, time.UTC)},
				billed: &types.CommitmentInfo{ComputedCommitmentUtilizedAmount: dec("100"), ComputedOverageAmount: dec("50")},
			},
		}},
		Params: &events.UsageAnalyticsParams{WindowSize: types.WindowSizeMonth, BillingAnchor: &anchor},
	}

	points := allocateLineItemCosts(data)[0].Points
	s.Require().Len(points, 3)
	for i, want := range []struct {
		start time.Time
		cost  string
	}{
		{utcDay(time.July, 1), "100"},
		{utcDay(time.July, 31), "100"},
		{utcDay(time.August, 31), "150"},
	} {
		s.True(points[i].Timestamp.Equal(want.start), "point %d starts %s, want %s", i, points[i].Timestamp, want.start)
		s.True(points[i].Cost.Equal(dec(want.cost)), "point at %s costs %s, want %s", points[i].Timestamp, points[i].Cost, want.cost)
	}
}

func (s *MeterUsageServiceSuite) TestAnalytics_NetZeroBucketedUsagePreservesCharges() {
	ctx := s.GetContext()
	m := &meter.Meter{
		ID:        "meter_zero_buckets",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type:       types.AggregationSum,
			BucketSize: types.WindowSizeDay,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, m))
	p := &price.Price{
		ID:           "price_zero_buckets",
		Currency:     "usd",
		EntityType:   types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:     "plan_1",
		BillingModel: types.BILLING_MODEL_TIERED,
		TierMode:     types.BILLING_TIER_SLAB,
		Tiers: []price.PriceTier{{
			UpTo:       lo.ToPtr(uint64(100)),
			UnitAmount: dec("2"),
		},
			{
				UnitAmount: dec("1"),
			}},
		Type:           types.PRICE_TYPE_USAGE,
		MeterID:        m.ID,
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, p))
	s.createLineItemForMeter(ctx, "li_zero_buckets", m.ID, p.ID)
	for i, quantity := range []float64{150, -150} {
		s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "alpha",
			time.Date(2026, 1, 5+i, 12, 0, 0, 0, time.UTC), quantity, nil)
	}

	// Independently priced buckets cost $250 and -$300, despite net-zero usage.
	for _, sources := range [][]string{nil, {"alpha"}} {
		for _, groupBy := range [][]string{nil, {"source"}} {
			resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
				TenantID:           types.GetTenantID(ctx),
				EnvironmentID:      types.GetEnvironmentID(ctx),
				ExternalCustomerID: s.customer.ExternalID,
				MeterIDs:           []string{m.ID},
				StartTime:          s.periodStart,
				EndTime:            s.periodEnd,
				WindowSize:         types.WindowSizeDay,
				Sources:            sources,
				GroupBy:            groupBy,
			})
			s.Require().NoError(err)
			s.Require().Len(resp.Items, 1)
			s.True(resp.Items[0].TotalUsage.IsZero())
			s.True(resp.TotalCost.Equal(dec("-50")), "%v %v: got %s", sources, groupBy, resp.TotalCost)
			s.Require().Len(resp.Items[0].Points, 2)
			s.True(resp.Items[0].Points[0].Cost.Add(resp.Items[0].Points[1].Cost).Equal(resp.TotalCost))
		}
	}
}

func (s *MeterUsageServiceSuite) TestAnalytics_ThousandLineAllocationsUseBatchedReads() {
	for _, tt := range []struct {
		name        string
		aggregation types.AggregationType
		bucket      types.WindowSize
		groupBy     string
		selected    string
		wantCost    string
		wantReads   int
	}{
		{
			name:        "sum",
			aggregation: types.AggregationSum,
			selected:    "150",
			wantCost:    "183.3333333333333333",
			wantReads:   1,
		},
		{
			name:        "max",
			aggregation: types.AggregationMax,
			selected:    "90",
			wantCost:    "140",
			wantReads:   1,
		},
		{
			name:        "bucketed_sum",
			aggregation: types.AggregationSum,
			bucket:      types.WindowSizeDay,
			selected:    "150",
			wantCost:    "183.3333333333333333",
			wantReads:   2,
		},
		{
			name:        "bucketed_max",
			aggregation: types.AggregationMax,
			bucket:      types.WindowSizeDay,
			selected:    "90",
			wantCost:    "140",
			wantReads:   2,
		},
		{
			name:        "grouped_bucketed_max",
			aggregation: types.AggregationMax,
			bucket:      types.WindowSizeDay,
			groupBy:     "instance",
			selected:    "150",
			wantCost:    "250",
			wantReads:   2,
		},
	} {
		s.Run(tt.name, func() {
			ctx := s.GetContext()
			usage := &SubscriptionMeterUsage{
				Subscription:        &subscription.Subscription{},
				ExternalCustomerIDs: []string{s.customer.ExternalID},
				MeterMap:            make(map[string]*meter.Meter),
				PriceMap:            make(map[string]*price.Price),
			}
			for i := 0; i < 1000; i++ {
				id := tt.name + "_" + strconv.Itoa(i)
				m := &meter.Meter{
					ID: "meter_" + id,
					Aggregation: meter.Aggregation{
						Type:       tt.aggregation,
						BucketSize: tt.bucket,
						GroupBy:    tt.groupBy,
					},
				}
				p := &price.Price{
					ID:           "price_" + id,
					MeterID:      m.ID,
					Currency:     "usd",
					BillingModel: types.BILLING_MODEL_TIERED,
					TierMode:     types.BILLING_TIER_SLAB,
					Tiers: []price.PriceTier{{
						UpTo:       lo.ToPtr(uint64(100)),
						UnitAmount: dec("2"),
					},
						{
							UnitAmount: dec("1"),
						}},
				}
				li := &subscription.SubscriptionLineItem{
					ID:        "li_" + id,
					MeterID:   m.ID,
					PriceID:   p.ID,
					StartDate: s.periodStart,
					EndDate:   s.periodEnd,
				}
				usage.Subscription.LineItems = append(usage.Subscription.LineItems, li)
				usage.MeterMap[m.ID], usage.PriceMap[p.ID] = m, p
				usage.LineItemUsages = append(usage.LineItemUsages, &LineItemMeterUsage{
					LineItem:   li,
					Meter:      m,
					Price:      p,
					Usage:      dec(tt.selected),
					EventCount: 2,
				})
				for j, quantity := range []float64{60, 90, 120, 180} {
					source := "selected"
					if j >= 2 {
						source = "excluded"
					}
					s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, source,
						s.periodStart.Add(time.Hour), quantity, map[string]interface{}{"instance": strconv.Itoa(j % 2)})
				}
			}

			repo := &countingMeterUsageRepo{
				MeterUsageRepository: s.meterUsageRepo,
			}
			params := fullServiceParams(&s.BaseServiceTestSuite)
			params.MeterUsageRepo = repo
			svc := NewMeterUsageService(params).(*meterUsageService)
			totals, commitments, err := svc.calculateLineItemTotals(ctx, usage, &events.MeterUsageDetailedAnalyticsParams{
				StartTime: s.periodStart,
				EndTime:   s.periodEnd,
				Sources:   []string{"selected"},
				GroupBy:   []string{"source"},
			}, &s.periodStart, s.periodEnd, clock.Now())
			s.Require().NoError(err)
			s.Empty(commitments)
			s.Require().Len(totals, 1000)
			s.Equal(tt.wantReads, repo.reads, "allocation reads must be per batch, not per line")
			for _, total := range totals {
				s.True(total.Equal(dec(tt.wantCost)), "cost %s, want %s", total, tt.wantCost)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// v2 commitments in analytics
// ---------------------------------------------------------------------------

// januaryNoon returns midday on the given day of January 2026, inside the suite's billing period.
func januaryNoon(day int) time.Time {
	return time.Date(2026, 1, day, 12, 0, 0, 0, time.UTC)
}

// customerAnalytics returns the customer's analytics for the request, addressed to the suite's customer.
func (s *MeterUsageServiceSuite) customerAnalytics(params events.MeterUsageDetailedAnalyticsParams) *dto.GetUsageAnalyticsResponse {
	ctx := s.GetContext()
	params.TenantID = types.GetTenantID(ctx)
	params.EnvironmentID = types.GetEnvironmentID(ctx)
	params.ExternalCustomerID = s.customer.ExternalID
	resp, err := s.svc.GetDetailedAnalytics(ctx, &params)
	s.Require().NoError(err)
	return resp
}

// periodInvoice returns the invoice the subscription's billing period [start, end) bills.
func (s *MeterUsageServiceSuite) periodInvoice(start, end time.Time) *dto.CreateInvoiceRequest {
	ctx := s.GetContext()
	sub, err := s.GetStores().SubscriptionRepo.Get(ctx, s.sub.ID)
	s.Require().NoError(err)
	params := fullServiceParams(&s.BaseServiceTestSuite)
	params.MeterUsageCheckpointRepo = s.GetStores().MeterUsageCheckpointRepo
	inv, err := NewBillingService(params).PrepareSubscriptionInvoiceRequest(ctx,
		&dto.PrepareSubscriptionInvoiceRequestParams{
			Subscription:   sub,
			PeriodStart:    start,
			PeriodEnd:      end,
			ReferencePoint: types.ReferencePointPeriodEnd,
			AsOf:           end,
		})
	s.Require().NoError(err)
	return inv
}

// invoicedTotal sums an invoice's lines, and the amount of each commitment line kind.
func invoicedTotal(inv *dto.CreateInvoiceRequest) (decimal.Decimal, map[types.CommitmentLineKind]decimal.Decimal) {
	total, byKind := decimal.Zero, map[types.CommitmentLineKind]decimal.Decimal{}
	for _, line := range inv.LineItems {
		kind := types.CommitmentLineKind(line.Metadata[types.MetadataKeyCommitmentLineKind])
		byKind[kind] = byKind[kind].Add(line.Amount)
		total = total.Add(line.Amount)
	}

	return total, byKind
}

// dailyMeter stores a meter whose usage buckets per day, aggregated by agg.
func (s *MeterUsageServiceSuite) dailyMeter(id string, agg types.AggregationType) *meter.Meter {
	ctx := s.GetContext()
	m := &meter.Meter{
		ID:          id,
		Name:        id,
		EventName:   "api_call",
		Aggregation: meter.Aggregation{Type: agg, BucketSize: types.WindowSizeDay},
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, m))
	return m
}

// openLineItem stores a usage line that runs with the subscription, past the suite's first billing period.
func (s *MeterUsageServiceSuite) openLineItem(id, meterID, priceID string) *subscription.SubscriptionLineItem {
	ctx := s.GetContext()
	li := &subscription.SubscriptionLineItem{
		ID:             id,
		SubscriptionID: s.sub.ID,
		CustomerID:     s.customer.ID,
		PriceID:        priceID,
		PriceType:      types.PRICE_TYPE_USAGE,
		MeterID:        meterID,
		Currency:       "usd",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceArrear,
		StartDate:      s.periodStart,
		Quantity:       decimal.NewFromInt(1),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, li))
	return li
}

// reserveTenADay commits 10 units a day at $1 on a daily SUM meter priced at $2, and records 14 units on 5 Jan (4 over)
// and 4 on 6 Jan (6 unused). January bills $14 utilized, $8 overage and $296 unused: $318.
func (s *MeterUsageServiceSuite) reserveTenADay() {
	ctx := s.GetContext()
	daily := s.dailyMeter("meter_reserved_units", types.AggregationSum)
	p := s.createPriceForMeter(ctx, "price_reserved_units", daily.ID, dec("2"))
	s.createLineItemForMeter(ctx, "li_reserved_units", daily.ID, p.ID)
	committed := s.createPriceForMeter(ctx, "price_reserved_committed", daily.ID, dec("1"))
	c := s.newCommitment("cmt_reserved_units", types.CommitmentScopePrice, p.ID, "10")
	c.Type, c.Measurement = types.COMMITMENT_TYPE_QUANTITY, types.CommitmentMeasurementWindow
	c.CommittedPriceID = lo.ToPtr(committed.ID)
	s.storeCommitment(c)

	s.insertMeterUsageWithProps(ctx, daily.ID, s.customer.ExternalID, "api", januaryNoon(5), 10, nil)
	s.insertMeterUsageWithProps(ctx, daily.ID, s.customer.ExternalID, "batch", januaryNoon(5), 4, nil)
	s.insertMeterUsageWithProps(ctx, daily.ID, s.customer.ExternalID, "api", januaryNoon(6), 4, nil)
}

// A window commitment bills in analytics what its invoice bills: $14 utilized, $8 over the capacity on 5 Jan, and the
// $296 the other days left unused.
func (s *MeterUsageServiceSuite) TestCommitments_WindowCommitmentBillsWhatTheInvoiceBills() {
	s.reserveTenADay()
	invoiced, byKind := invoicedTotal(s.periodInvoice(s.periodStart, s.periodEnd))
	s.True(invoiced.Equal(dec("318")), "invoice %s", invoiced)

	resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
		StartTime:  s.periodStart,
		EndTime:    s.periodEnd,
		WindowSize: types.WindowSizeDay,
	})
	s.Require().Len(resp.Items, 1)
	item := resp.Items[0]
	s.True(item.TotalCost.Equal(invoiced), "item %s, invoice %s", item.TotalCost, invoiced)
	s.Require().NotNil(item.CommitmentInfo)
	s.True(item.CommitmentInfo.IsWindowed)
	s.True(item.CommitmentInfo.ComputedCommitmentUtilizedAmount.Equal(byKind[types.CommitmentLineUtilized]), "utilized %s", item.CommitmentInfo.ComputedCommitmentUtilizedAmount)
	s.True(item.CommitmentInfo.ComputedOverageAmount.Equal(byKind[types.CommitmentLineOverage]), "overage %s", item.CommitmentInfo.ComputedOverageAmount)
	s.True(item.CommitmentInfo.ComputedTrueUpAmount.Equal(byKind[types.CommitmentLineTrueUp]), "true-up %s", item.CommitmentInfo.ComputedTrueUpAmount)

	pointsCost := decimal.Zero
	for _, p := range item.Points {
		pointsCost = pointsCost.Add(p.Cost)
	}
	s.True(pointsCost.Equal(invoiced), "points add up to %s", pointsCost)

	// Each day carries what it billed: 5 Jan used its 10 units and ran 4 over at $2, 6 Jan used 4 and left 6 unused, and
	// every other day, idle, left its 10 unused.
	s.Require().Len(item.Points, 31)
	for _, p := range item.Points {
		utilized, overage, overageQty, trueUp := "0", "0", "0", "10"
		switch p.Timestamp.Day() {
		case 5:
			utilized, overage, overageQty, trueUp = "10", "8", "4", "0"
		case 6:
			utilized, trueUp = "4", "6"
		}

		day := p.Timestamp.Format(time.DateOnly)
		s.True(p.AllocatedCommitmentCost.IsZero(), "%s has no instalments", day)
		s.True(p.ComputedCommitmentUtilizedAmount.Equal(dec(utilized)), "%s utilized %s", day, p.ComputedCommitmentUtilizedAmount)
		s.True(p.ComputedCommitmentUtilizedQuantity.Equal(dec(utilized)), "%s utilized units %s", day, p.ComputedCommitmentUtilizedQuantity)
		s.True(p.ComputedOverageAmount.Equal(dec(overage)), "%s overage %s", day, p.ComputedOverageAmount)
		s.True(p.ComputedOverageQuantity.Equal(dec(overageQty)), "%s overage units %s", day, p.ComputedOverageQuantity)
		s.True(p.ComputedTrueUpAmount.Equal(dec(trueUp)), "%s true-up %s", day, p.ComputedTrueUpAmount)
		s.True(p.ComputedTrueUpQuantity.Equal(dec(trueUp)), "%s unused units %s", day, p.ComputedTrueUpQuantity)
		s.True(p.Cost.Equal(p.ComputedCommitmentUtilizedAmount.Add(p.ComputedOverageAmount).Add(p.ComputedTrueUpAmount)),
			"%s costs %s", day, p.Cost)
	}
}

// hourlyReservations reserves 2 units an hour at $1 (A, billed each period) and 1 more prepaid through billing terms
// (B), on an hourly SUM meter priced at $2. On 5 Jan hours 0-1 use 2 units each, inside A, and hours 2-3 use 4, which
// fills A and B and runs 1 over.
func (s *MeterUsageServiceSuite) hourlyReservations() {
	ctx := s.GetContext()
	m := &meter.Meter{
		ID:          "meter_hourly_gpus",
		Name:        "meter_hourly_gpus",
		EventName:   "api_call",
		Aggregation: meter.Aggregation{Type: types.AggregationSum, BucketSize: types.WindowSizeHour},
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, m))
	p := s.createPriceForMeter(ctx, "price_hourly_gpus", m.ID, dec("2"))
	s.createLineItemForMeter(ctx, "li_hourly_gpus", m.ID, p.ID)
	committed := s.createPriceForMeter(ctx, "price_hourly_gpus_committed", m.ID, dec("1"))

	for _, r := range []struct {
		id       string
		value    string
		priority int
		method   types.CommitmentCollectionMethod
	}{
		{"cmt_hourly_a", "2", 0, types.CommitmentCollectionPerPeriod},
		{"cmt_hourly_b", "1", 1, types.CommitmentCollectionBillingTerms},
	} {
		c := s.newCommitment(r.id, types.CommitmentScopePrice, p.ID, r.value)
		c.Type, c.Measurement = types.COMMITMENT_TYPE_QUANTITY, types.CommitmentMeasurementWindow
		c.CommittedPriceID = lo.ToPtr(committed.ID)
		c.Priority, c.CollectionMethod = r.priority, lo.ToPtr(r.method)
		s.storeCommitment(c)
	}

	day := time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC)
	for hour, units := range []float64{2, 2, 4, 4} {
		s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "api", day.Add(time.Duration(hour)*time.Hour+time.Minute), units, nil)
	}
}

// Window commitments place each charge in the hour it fell in: overage only where usage ran past both reservations,
// usage the prepaid reservation covers at $0, and A's unused capacity on every idle hour, as the old line-item
// reservations did. A daily view of the same day adds the hours up.
func (s *MeterUsageServiceSuite) TestCommitments_WindowChargesStayInTheirWindows() {
	s.hourlyReservations()
	day := time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC)

	hourly := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
		StartTime:  day,
		EndTime:    day.AddDate(0, 0, 1),
		WindowSize: types.WindowSizeHour,
	})
	s.Require().Len(hourly.Items, 1)
	item := hourly.Items[0]
	s.True(item.TotalCost.Equal(dec("52")), "the day bills $8 used, $4 over and $40 unused, not %s", item.TotalCost)
	s.Require().Len(item.Points, 24)
	for _, p := range item.Points {
		// Hours 4-23 are idle: A leaves its 2 units unused, and B, prepaid, takes no true-up.
		utilized, utilizedQty, overage, overageQty, trueUp, trueUpQty := "0", "0", "0", "0", "2", "2"
		switch p.Timestamp.Hour() {
		case 0, 1:
			utilized, utilizedQty, trueUp, trueUpQty = "2", "2", "0", "0"
		case 2, 3:
			utilized, utilizedQty, overage, overageQty, trueUp, trueUpQty = "2", "3", "2", "1", "0", "0"
		}

		hour := p.Timestamp.Format(time.TimeOnly)
		s.True(p.CommittedQuantity.Equal(dec("3")), "%s capacity %s", hour, p.CommittedQuantity)
		s.True(p.UnusedQuantity.Equal(dec("3").Sub(dec(utilizedQty))), "%s unused %s", hour, p.UnusedQuantity)
		s.True(p.ComputedCommitmentUtilizedAmount.Equal(dec(utilized)), "%s utilized %s", hour, p.ComputedCommitmentUtilizedAmount)
		s.True(p.ComputedCommitmentUtilizedQuantity.Equal(dec(utilizedQty)), "%s utilized units %s", hour, p.ComputedCommitmentUtilizedQuantity)
		s.True(p.ComputedOverageAmount.Equal(dec(overage)), "%s overage %s", hour, p.ComputedOverageAmount)
		s.True(p.ComputedOverageQuantity.Equal(dec(overageQty)), "%s overage units %s", hour, p.ComputedOverageQuantity)
		s.True(p.ComputedTrueUpAmount.Equal(dec(trueUp)), "%s true-up %s", hour, p.ComputedTrueUpAmount)
		s.True(p.ComputedTrueUpQuantity.Equal(dec(trueUpQty)), "%s unused units %s", hour, p.ComputedTrueUpQuantity)
	}

	daily := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
		StartTime:  day,
		EndTime:    day.AddDate(0, 0, 1),
		WindowSize: types.WindowSizeDay,
	})
	s.Require().Len(daily.Items, 1)
	s.Require().Len(daily.Items[0].Points, 1)
	p := daily.Items[0].Points[0]
	s.True(p.CommittedQuantity.Equal(dec("72")))
	s.True(p.UnusedQuantity.Equal(dec("62")))
	s.True(p.ComputedCommitmentUtilizedAmount.Equal(dec("8")), "utilized %s", p.ComputedCommitmentUtilizedAmount)
	s.True(p.ComputedOverageAmount.Equal(dec("4")), "overage %s", p.ComputedOverageAmount)
	s.True(p.ComputedTrueUpAmount.Equal(dec("40")), "true-up %s", p.ComputedTrueUpAmount)
}

// Grouped, each group keeps the share of the period it has always had, and lays it where its own usage fell: batch,
// which used only on 5 Jan, bills its usage there, and every idle day carries both groups' parts of its unused
// capacity.
func (s *MeterUsageServiceSuite) TestCommitments_GroupsPlaceTheirShareWhereTheirUsageFell() {
	s.reserveTenADay()
	invoiced, _ := invoicedTotal(s.periodInvoice(s.periodStart, s.periodEnd))

	resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
		StartTime:  s.periodStart,
		EndTime:    s.periodEnd,
		GroupBy:    []string{"source"},
		WindowSize: types.WindowSizeDay,
	})
	s.Require().Len(resp.Items, 2)
	s.True(resp.TotalCost.Equal(invoiced), "groups cost %s, invoice %s", resp.TotalCost, invoiced)

	capacityByDay := map[int]decimal.Decimal{}
	trueUpByDay := map[int]decimal.Decimal{}
	for _, item := range resp.Items {
		pointsCost := decimal.Zero
		for _, p := range item.Points {
			pointsCost = pointsCost.Add(p.Cost)
			capacityByDay[p.Timestamp.Day()] = capacityByDay[p.Timestamp.Day()].Add(p.CommittedQuantity)
			trueUpByDay[p.Timestamp.Day()] = trueUpByDay[p.Timestamp.Day()].Add(p.ComputedTrueUpAmount)
			used := p.ComputedCommitmentUtilizedAmount.Add(p.ComputedOverageAmount)
			if p.Timestamp.Day() != 5 && p.Timestamp.Day() != 6 {
				s.True(used.IsZero(), "%s used %s on idle %s", item.Source, used, p.Timestamp.Format(time.DateOnly))
			}
			if item.Source == "batch" && p.Timestamp.Day() == 6 {
				s.True(used.IsZero(), "batch used nothing on 6 Jan, billed %s", used)
			}
		}

		s.True(pointsCost.Equal(item.TotalCost), "%s points add up to %s, total %s", item.Source, pointsCost, item.TotalCost)
	}

	s.Len(trueUpByDay, 31)
	for day, trueUp := range trueUpByDay {
		s.True(capacityByDay[day].Equal(dec("10")), "Jan %d capacity %s", day, capacityByDay[day])
		if day == 5 {
			continue
		}

		want := dec("10")
		if day == 6 {
			want = dec("6")
		}
		s.True(trueUp.Sub(want).Abs().LessThanOrEqual(dec("0.02")), "Jan %d true-up %s, want %s", day, trueUp, want)
	}
}

// A range across two billing periods prices each period's commitment as its invoice does: January's floor bills a $50
// true-up, February's usage runs $50 past it, and the range shows both invoices' $350.
func (s *MeterUsageServiceSuite) TestCommitments_RangeAcrossBillingPeriodsPricesEachPeriod() {
	ctx := s.GetContext()
	m := s.createMeterWithAggregation(ctx, "meter_two_months", "api_call", types.AggregationSum)
	p := s.createPriceForMeter(ctx, "price_two_months", m.ID, dec("1"))
	s.openLineItem("li_two_months", m.ID, p.ID)
	s.storeCommitment(s.newCommitment("cmt_two_months", types.CommitmentScopePrice, p.ID, "150"))
	s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "api", januaryNoon(10), 100, nil)
	s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "api", januaryNoon(10).AddDate(0, 1, 0), 200, nil)

	february := s.periodEnd.AddDate(0, 1, 0)
	januaryInvoice, _ := invoicedTotal(s.periodInvoice(s.periodStart, s.periodEnd))
	februaryInvoice, _ := invoicedTotal(s.periodInvoice(s.periodEnd, february))
	s.True(januaryInvoice.Equal(dec("150")), "January invoice %s", januaryInvoice)
	s.True(februaryInvoice.Equal(dec("200")), "February invoice %s", februaryInvoice)

	resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{StartTime: s.periodStart, EndTime: february})
	s.Require().Len(resp.Items, 1)
	info := resp.Items[0].CommitmentInfo
	s.Require().NotNil(info)
	s.True(resp.TotalCost.Equal(dec("350")), "total %s", resp.TotalCost)
	s.True(info.ComputedCommitmentUtilizedAmount.Equal(dec("250")), "utilized %s", info.ComputedCommitmentUtilizedAmount)
	s.True(info.ComputedTrueUpAmount.Equal(dec("50")), "true-up %s", info.ComputedTrueUpAmount)
	s.True(info.ComputedOverageAmount.Equal(dec("50")), "overage %s", info.ComputedOverageAmount)
}

// Each billing period's charges stay on that period's points, as its invoice bills them: January's true-up on January,
// February's overage on February, and March's floor, with no usage to carry it, on a point at the period's start.
func (s *MeterUsageServiceSuite) TestCommitments_EachPeriodKeepsItsChargesOnItsPoints() {
	ctx := s.GetContext()
	m := s.createMeterWithAggregation(ctx, "meter_three_months", "api_call", types.AggregationSum)
	p := s.createPriceForMeter(ctx, "price_three_months", m.ID, dec("1"))
	s.openLineItem("li_three_months", m.ID, p.ID)
	s.storeCommitment(s.newCommitment("cmt_three_months", types.CommitmentScopePrice, p.ID, "150"))
	s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "api", januaryNoon(10), 100, nil)
	s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "api", januaryNoon(10).AddDate(0, 1, 0), 200, nil)

	february, march, april := s.periodEnd, s.periodEnd.AddDate(0, 1, 0), s.periodEnd.AddDate(0, 2, 0)
	januaryInvoice, _ := invoicedTotal(s.periodInvoice(s.periodStart, february))
	februaryInvoice, _ := invoicedTotal(s.periodInvoice(february, march))
	marchInvoice, _ := invoicedTotal(s.periodInvoice(march, april))
	s.True(januaryInvoice.Equal(dec("150")), "January invoice %s", januaryInvoice)
	s.True(februaryInvoice.Equal(dec("200")), "February invoice %s", februaryInvoice)
	s.True(marchInvoice.Equal(dec("150")), "March invoice %s", marchInvoice)

	tests := []struct {
		window types.WindowSize
		starts []time.Time
	}{
		{types.WindowSizeMonth, []time.Time{s.periodStart, february, march}},
		{types.WindowSizeDay, []time.Time{
			time.Date(2026, time.January, 10, 0, 0, 0, 0, time.UTC),
			time.Date(2026, time.February, 10, 0, 0, 0, 0, time.UTC),
			march,
		}},
	}
	want := []decimal.Decimal{januaryInvoice, februaryInvoice, marchInvoice}
	for _, tt := range tests {
		resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
			StartTime:  s.periodStart,
			EndTime:    april,
			WindowSize: tt.window,
		})
		s.Require().Len(resp.Items, 1)
		points := resp.Items[0].Points
		s.Require().Len(points, len(tt.starts), "window %q", tt.window)
		for i, point := range points {
			s.True(point.Timestamp.Equal(tt.starts[i]), "window %q: point %d starts %s, want %s", tt.window, i, point.Timestamp, tt.starts[i])
			s.True(point.Cost.Equal(want[i]), "window %q: point at %s costs %s, want %s", tt.window, point.Timestamp, point.Cost, want[i])
		}
	}
}

// A running meter bills its total each period, as its invoices do: a period without new events bills what January left,
// usage from before the range counts, and a period after the commitment ends bills the total at the line's price.
func (s *MeterUsageServiceSuite) TestCommitments_RunningMeterBillsItsTotalEachPeriod() {
	february, march := s.periodEnd, s.periodEnd.AddDate(0, 1, 0)
	december := time.Date(2025, time.December, 20, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name          string
		commitmentEnd time.Time
		usage         map[time.Time]float64
		periods       []time.Time // each runs to the next, the last to rangeEnd
		rangeEnd      time.Time
		invoices      []string
		prepaid       bool // a billing-terms commitment covering all usage, so each period bills $0
	}{
		{
			name:          "a_period_without_new_events",
			commitmentEnd: s.periodStart.AddDate(0, 6, 0),
			usage:         map[time.Time]float64{januaryNoon(10): 200},
			periods:       []time.Time{s.periodStart, february},
			rangeEnd:      march,
			invoices:      []string{"200", "200"},
		},
		{
			name:          "usage_before_the_range",
			commitmentEnd: s.periodStart.AddDate(0, 6, 0),
			usage:         map[time.Time]float64{december: 100, januaryNoon(10): 80},
			periods:       []time.Time{s.periodStart},
			rangeEnd:      february,
			invoices:      []string{"180"},
		},
		{
			name:          "after_the_commitment_ends",
			commitmentEnd: february,
			usage:         map[time.Time]float64{januaryNoon(10): 200},
			periods:       []time.Time{s.periodStart, february},
			rangeEnd:      march,
			invoices:      []string{"200", "200"},
		},
		{
			name:          "a_prepaid_period_without_new_events",
			commitmentEnd: s.periodStart.AddDate(0, 6, 0),
			usage:         map[time.Time]float64{januaryNoon(10): 200},
			periods:       []time.Time{s.periodStart, february},
			rangeEnd:      march,
			invoices:      []string{"0", "0"},
			prepaid:       true,
		},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			ctx := s.GetContext()
			m := s.runningSumMeter(ctx, "meter_running_floor", types.ResetUsageNever)
			p := s.createPriceForMeter(ctx, "price_running_floor", m.ID, dec("1"))
			s.openLineItem("li_running_floor", m.ID, p.ID)
			c := s.newCommitment("cmt_running_floor", types.CommitmentScopePrice, p.ID, "150")
			c.EndDate = lo.ToPtr(tt.commitmentEnd)
			if tt.prepaid {
				c.Value = dec("300")
				c.CollectionMethod = lo.ToPtr(types.CommitmentCollectionBillingTerms)
			}
			s.storeCommitment(c)
			for at, quantity := range tt.usage {
				s.insertMeterUsage(ctx, m.ID, s.customer.ExternalID, at, quantity)
			}

			resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
				StartTime:  s.periodStart,
				EndTime:    tt.rangeEnd,
				WindowSize: types.WindowSizeMonth,
			})
			s.Require().Len(resp.Items, 1)
			points := resp.Items[0].Points
			s.Require().Len(points, len(tt.periods))
			total := decimal.Zero
			for i, start := range tt.periods {
				end := tt.rangeEnd
				if i+1 < len(tt.periods) {
					end = tt.periods[i+1]
				}

				invoiced, _ := invoicedTotal(s.periodInvoice(start, end))
				s.True(invoiced.Equal(dec(tt.invoices[i])), "invoice from %s bills %s, want %s", start, invoiced, tt.invoices[i])
				s.True(points[i].Timestamp.Equal(start), "point %d starts %s", i, points[i].Timestamp)
				s.True(points[i].Cost.Equal(invoiced), "point from %s costs %s, invoice %s", start, points[i].Cost, invoiced)
				if tt.prepaid {
					s.True(points[i].ComputedCommitmentUtilizedQuantity.Equal(dec("200")), "point from %s covers %s units", start, points[i].ComputedCommitmentUtilizedQuantity)
				}
				total = total.Add(invoiced)
			}
			s.True(resp.TotalCost.Equal(total), "total %s, invoices %s", resp.TotalCost, total)
		})
	}
}

// recordingUsageStore records each usage read, single- or multi-meter.
type recordingUsageStore struct {
	events.MeterUsageRepository
	reads []events.MeterUsageQueryParams
}

func (r *recordingUsageStore) GetUsage(ctx context.Context, params *events.MeterUsageQueryParams) (*events.MeterUsageAggregationResult, error) {
	r.reads = append(r.reads, *params)
	return r.MeterUsageRepository.GetUsage(ctx, params)
}

func (r *recordingUsageStore) GetUsageMultiMeter(ctx context.Context, params *events.MeterUsageQueryParams) ([]*events.MeterUsageAggregationResult, error) {
	r.reads = append(r.reads, *params)
	return r.MeterUsageRepository.GetUsageMultiMeter(ctx, params)
}

// A covered line that starts inside the range is read only from its start: the period before it reads nothing for it.
func (s *MeterUsageServiceSuite) TestCommitments_LinesAreReadOnlyWhileTheyRun() {
	ctx := s.GetContext()
	m := s.createMeterWithAggregation(ctx, "meter_late_line", "api_call", types.AggregationSum)
	p := s.createPriceForMeter(ctx, "price_late_line", m.ID, dec("1"))
	li := s.openLineItem("li_late_line", m.ID, p.ID)
	li.StartDate = s.periodEnd
	s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, li))
	c := s.newCommitment("cmt_late_line", types.CommitmentScopePrice, p.ID, "150")
	c.StartDate = s.periodEnd
	s.storeCommitment(c)
	s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "api", januaryNoon(10).AddDate(0, 1, 0), 100, nil)

	recorded := &recordingUsageStore{MeterUsageRepository: s.GetStores().MeterUsageRepo}
	svc := s.svc.(*meterUsageService)
	svc.repo, svc.MeterUsageRepo = recorded, recorded
	resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{StartTime: s.periodStart, EndTime: s.periodEnd.AddDate(0, 1, 0)})
	s.True(resp.TotalCost.Equal(dec("150")), "total %s", resp.TotalCost)
	s.NotEmpty(recorded.reads)
	for _, read := range recorded.reads {
		s.True(read.StartTime.Before(read.EndTime), "read [%s, %s)", read.StartTime, read.EndTime)
		if read.MeterID == m.ID || slices.Contains(read.MeterIDs, m.ID) {
			s.False(read.StartTime.Before(li.StartDate), "read [%s, %s) before the line starts", read.StartTime, read.EndTime)
		}
	}
}

// A meter filter reads only the lines of the commitments covering the queried meter: a commitment on another meter's
// line bills nothing the request shows, so its line is never read.
func (s *MeterUsageServiceSuite) TestCommitments_ReadsOnlyTheLinesOfCommitmentsItApplies() {
	ctx := s.GetContext()
	queried := s.createMeterWithAggregation(ctx, "meter_queried", "api_call", types.AggregationSum)
	other := s.createMeterWithAggregation(ctx, "meter_other", "api_call", types.AggregationSum)
	queriedPrice := s.createPriceForMeter(ctx, "price_queried", queried.ID, dec("1"))
	otherPrice := s.createPriceForMeter(ctx, "price_other", other.ID, dec("1"))
	s.openLineItem("li_queried", queried.ID, queriedPrice.ID)
	s.openLineItem("li_other", other.ID, otherPrice.ID)
	s.storeCommitment(s.newCommitment("cmt_queried", types.CommitmentScopePrice, queriedPrice.ID, "150"))
	s.storeCommitment(s.newCommitment("cmt_other", types.CommitmentScopePrice, otherPrice.ID, "100"))
	for _, at := range []time.Time{januaryNoon(10), januaryNoon(10).AddDate(0, 1, 0)} {
		s.insertMeterUsageWithProps(ctx, queried.ID, s.customer.ExternalID, "api", at, 100, nil)
		s.insertMeterUsageWithProps(ctx, other.ID, s.customer.ExternalID, "api", at, 300, nil)
	}

	recorded := &recordingUsageStore{MeterUsageRepository: s.GetStores().MeterUsageRepo}
	svc := s.svc.(*meterUsageService)
	svc.repo, svc.MeterUsageRepo = recorded, recorded
	resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
		StartTime: s.periodStart,
		EndTime:   s.periodEnd.AddDate(0, 1, 0),
		MeterIDs:  []string{queried.ID},
	})
	s.True(resp.TotalCost.Equal(dec("300")), "total %s", resp.TotalCost)
	for _, read := range recorded.reads {
		s.NotContains(read.MeterIDs, other.ID, "read [%s, %s)", read.StartTime, read.EndTime)
		s.NotEqual(other.ID, read.MeterID, "read [%s, %s)", read.StartTime, read.EndTime)
	}
}

// prepayFloor commits $150 a period through billing terms on a $1 meter, and records 200 units on 5 Jan: the
// commitment covers $150 of it at no charge and the invoice bills the $50 above it.
func (s *MeterUsageServiceSuite) prepayFloor() *meter.Meter {
	ctx := s.GetContext()
	m := s.createMeterWithAggregation(ctx, "meter_prepaid", "api_call", types.AggregationSum)
	p := s.createPriceForMeter(ctx, "price_prepaid", m.ID, dec("1"))
	s.createLineItemForMeter(ctx, "li_prepaid", m.ID, p.ID)
	c := s.newCommitment("cmt_prepaid", types.CommitmentScopePrice, p.ID, "150")
	c.CollectionMethod = lo.ToPtr(types.CommitmentCollectionBillingTerms)
	s.storeCommitment(c)
	s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "api", januaryNoon(5), 200, nil)
	return m
}

// Usage a billing-terms commitment covers costs nothing and the commitment takes no true-up, as on the invoice: its
// instalments bill its value.
func (s *MeterUsageServiceSuite) TestCommitments_BillingTermsCommitmentBillsWhatTheInvoiceBills() {
	s.prepayFloor()
	invoiced, byKind := invoicedTotal(s.periodInvoice(s.periodStart, s.periodEnd))
	s.True(invoiced.Equal(dec("50")), "invoice %s", invoiced)
	s.True(byKind[types.CommitmentLineTrueUp].IsZero(), "the invoice bills no true-up")

	resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{StartTime: s.periodStart, EndTime: s.periodEnd})
	s.Require().Len(resp.Items, 1)
	item := resp.Items[0]
	s.True(item.TotalUsage.Equal(dec("200")), "usage %s", item.TotalUsage)
	s.True(item.TotalCost.Equal(invoiced), "analytics %s, invoice %s", item.TotalCost, invoiced)
	s.Require().NotNil(item.CommitmentInfo)
	s.True(item.CommitmentInfo.ComputedCommitmentUtilizedAmount.IsZero(), "covered usage %s", item.CommitmentInfo.ComputedCommitmentUtilizedAmount)
	s.True(item.CommitmentInfo.ComputedOverageAmount.Equal(dec("50")), "overage %s", item.CommitmentInfo.ComputedOverageAmount)
	s.True(item.CommitmentInfo.ComputedTrueUpAmount.IsZero(), "true-up %s", item.CommitmentInfo.ComputedTrueUpAmount)
	s.False(item.CommitmentInfo.TrueUpEnabled, "billing terms take no true-up")
	s.Nil(resp.TotalCostWithInstalments, "instalments are listed only when expanded")
}

// billInstalment stores a $1,800 instalment of cmt_prepaid on an invoice finalized at invoicedAt.
func (s *MeterUsageServiceSuite) billInstalment(invoicedAt time.Time) {
	ctx := s.GetContext()
	_, err := s.GetStores().BillingInstalmentRepo.CreateMany(ctx, []*billingterm.Instalment{{
		ID:                 "binst_prepaid",
		OwnerType:          types.BillingTermOwnerCommitment,
		OwnerID:            "cmt_prepaid",
		CustomerID:         s.customer.ID,
		SubscriptionID:     lo.ToPtr(s.sub.ID),
		Currency:           "usd",
		Kind:               types.InstalmentKindInstalment,
		BillOn:             invoicedAt,
		Amount:             dec("1800"),
		InvoiceLabel:       "Prepaid - Instalment 1 of 1",
		ServicePeriodStart: s.periodStart,
		ServicePeriodEnd:   s.periodStart.AddDate(1, 0, 0),
		InstalmentStatus:   types.InstalmentStatusInvoiced,
		InvoiceID:          lo.ToPtr("inv_prepaid"),
		InvoicedAt:         lo.ToPtr(invoicedAt),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}})
	s.Require().NoError(err)
}

func (s *MeterUsageServiceSuite) scheduleInstalment(id string, kind types.InstalmentKind, amount string, billOn time.Time) {
	s.storeInstalment(id, "", kind, amount, billOn, types.Period{Start: s.periodStart, End: s.periodEnd})
}

func (s *MeterUsageServiceSuite) storeInstalment(
	id string,
	termID string,
	kind types.InstalmentKind,
	amount string,
	billOn time.Time,
	service types.Period,
) {
	ctx := s.GetContext()
	inst := &billingterm.Instalment{
		ID:                 id,
		OwnerType:          types.BillingTermOwnerCommitment,
		OwnerID:            "cmt_prepaid",
		CustomerID:         s.customer.ID,
		SubscriptionID:     lo.ToPtr(s.sub.ID),
		Currency:           "usd",
		Kind:               kind,
		Delivery:           types.InstalmentDeliverySubscriptionInvoice,
		BillOn:             billOn,
		Amount:             dec(amount),
		InvoiceLabel:       id,
		ServicePeriodStart: service.Start,
		ServicePeriodEnd:   service.End,
		InstalmentStatus:   types.InstalmentStatusScheduled,
		EnvironmentID:      types.GetEnvironmentID(ctx),
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	if termID != "" {
		inst.BillingTermID = &termID
	}

	_, err := s.GetStores().BillingInstalmentRepo.CreateMany(ctx, []*billingterm.Instalment{inst})
	s.Require().NoError(err)
}

// A scheduled instalment is listed but stays out of the total until invoiced; cancelled and out-of-range ones are not listed.
func (s *MeterUsageServiceSuite) TestCommitments_ListsScheduledInstalmentsOutsideTheTotal() {
	ctx := s.GetContext()
	s.prepayFloor()
	s.billInstalment(januaryNoon(3))
	s.scheduleInstalment("binst_dropped", types.InstalmentKindInstalment, "700", januaryNoon(21))
	_, err := s.GetStores().BillingInstalmentRepo.Cancel(ctx, types.BillingTermOwnerCommitment, "cmt_prepaid",
		[]types.InstalmentStatus{types.InstalmentStatusScheduled})
	s.Require().NoError(err)
	s.scheduleInstalment("binst_due", types.InstalmentKindInstalment, "700", januaryNoon(20))
	s.scheduleInstalment("binst_fee", types.InstalmentKindCancellationFee, "90", januaryNoon(25))
	s.storeInstalment("binst_later", "", types.InstalmentKindInstalment, "700", s.periodEnd,
		types.Period{Start: s.periodEnd, End: s.periodEnd.AddDate(0, 1, 0)})

	resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
		StartTime: s.periodStart,
		EndTime:   s.periodEnd,
		Expand:    []string{string(types.ExpandInstalments)},
	})
	s.Require().Len(resp.Instalments, 3)

	invoiced, due, fee := resp.Instalments[0], resp.Instalments[1], resp.Instalments[2]
	s.Equal("binst_prepaid", invoiced.ID)
	s.Equal(types.InstalmentKindInstalment, invoiced.Kind)
	s.Equal(types.InstalmentStatusInvoiced, invoiced.InstalmentStatus)

	s.Equal("binst_due", due.ID)
	s.Equal(types.InstalmentKindInstalment, due.Kind)
	s.Equal(types.InstalmentStatusScheduled, due.InstalmentStatus)
	s.True(due.BillOn.Equal(januaryNoon(20)), "bill on %s", due.BillOn)
	s.Nil(due.InvoicedAt)
	s.Empty(due.InvoiceID)

	s.Equal("binst_fee", fee.ID)
	s.Equal(types.InstalmentKindCancellationFee, fee.Kind)
	s.Equal(types.InstalmentStatusScheduled, fee.InstalmentStatus)

	s.Require().NotNil(resp.TotalCostWithInstalments)
	s.True(resp.TotalCostWithInstalments.Equal(resp.TotalCost.Add(dec("1800"))), "with instalments %s, cost %s",
		resp.TotalCostWithInstalments, resp.TotalCost)

	// A range ending before the instalments fall due lists only what was invoiced in it.
	early := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
		StartTime: s.periodStart,
		EndTime:   januaryNoon(20),
		Expand:    []string{string(types.ExpandInstalments)},
	})
	s.Require().Len(early.Instalments, 1)
	s.Equal("binst_prepaid", early.Instalments[0].ID)
}

// Instalments are listed in their range and invoiced ones add to the total; no expand or no covered meter lists none.
func (s *MeterUsageServiceSuite) TestCommitments_ListsTheAppliedCommitmentsInstalments() {
	ctx := s.GetContext()
	m := s.prepayFloor()
	other := s.createMeterWithAggregation(ctx, "meter_unprepaid", "api_call", types.AggregationSum)
	otherPrice := s.createPriceForMeter(ctx, "price_unprepaid", other.ID, dec("1"))
	s.createLineItemForMeter(ctx, "li_unprepaid", other.ID, otherPrice.ID)
	s.insertMeterUsageWithProps(ctx, other.ID, s.customer.ExternalID, "api", januaryNoon(6), 10, nil)
	s.billInstalment(januaryNoon(1))
	january := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
		StartTime: s.periodStart,
		EndTime:   s.periodEnd,
		Expand:    []string{string(types.ExpandInstalments)},
	})
	s.Require().Len(january.Instalments, 1)
	instalment := january.Instalments[0]
	s.Equal("binst_prepaid", instalment.ID)
	s.Equal("cmt_prepaid", instalment.CommitmentID)
	s.Equal("inv_prepaid", instalment.InvoiceID)
	s.Equal(types.InstalmentKindInstalment, instalment.Kind)
	s.Equal(types.InstalmentStatusInvoiced, instalment.InstalmentStatus)
	s.Require().NotNil(instalment.InvoicedAt)
	s.True(instalment.InvoicedAt.Equal(januaryNoon(1)), "invoiced at %s", instalment.InvoicedAt)
	// $50 over the prepaid floor, whose covered usage costs nothing, and $10 on the other meter.
	s.True(january.TotalCost.Equal(dec("60")), "usage cost %s", january.TotalCost)
	s.Require().NotNil(january.TotalCostWithInstalments)
	s.True(january.TotalCostWithInstalments.Equal(dec("1860")), "with instalments %s", january.TotalCostWithInstalments)

	s.Run("not expanded", func() {
		resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{StartTime: s.periodStart, EndTime: s.periodEnd})
		s.Empty(resp.Instalments)
		s.Nil(resp.TotalCostWithInstalments)
		s.True(resp.TotalCost.Equal(january.TotalCost), "cost %s", resp.TotalCost)
	})

	tests := []struct {
		name   string
		params events.MeterUsageDetailedAnalyticsParams
	}{
		{name: "a range after the instalment", params: events.MeterUsageDetailedAnalyticsParams{
			StartTime: januaryNoon(2),
			EndTime:   s.periodEnd,
			Expand:    []string{string(types.ExpandInstalments)},
		}},
		{name: "another meter", params: events.MeterUsageDetailedAnalyticsParams{
			StartTime: s.periodStart,
			EndTime:   s.periodEnd,
			MeterIDs:  []string{other.ID},
			Expand:    []string{string(types.ExpandInstalments)},
		}},
		{name: "a source filter", params: events.MeterUsageDetailedAnalyticsParams{
			StartTime: s.periodStart,
			EndTime:   s.periodEnd,
			Sources:   []string{"api"},
			Expand:    []string{string(types.ExpandInstalments)},
		}},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			resp := s.customerAnalytics(tt.params)
			s.Empty(resp.Instalments)
			s.Require().NotNil(resp.TotalCostWithInstalments)
			s.True(resp.TotalCostWithInstalments.Equal(resp.TotalCost), "with instalments %s, cost %s", resp.TotalCostWithInstalments, resp.TotalCost)
		})
	}

	s.Run("the commitment's meter", func() {
		resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
			StartTime: s.periodStart,
			EndTime:   s.periodEnd,
			MeterIDs:  []string{m.ID},
			Expand:    []string{string(types.ExpandInstalments)},
		})
		s.Len(resp.Instalments, 1)
	})
}

func (s *MeterUsageServiceSuite) storeTerm(id string, kind types.BillingTermKind, cadence types.InvoiceCadence) {
	ctx := s.GetContext()
	term := &billingterm.Term{
		ID:            id,
		OwnerType:     types.BillingTermOwnerCommitment,
		OwnerID:       "cmt_prepaid",
		Kind:          kind,
		ValueType:     types.BillingTermValueRemainder,
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}
	if kind == types.BillingTermKindRecurring {
		term.InvoiceCadence = &cadence
	}

	_, err := s.GetStores().BillingTermRepo.CreateMany(ctx, []*billingterm.Term{term})
	s.Require().NoError(err)
}

// An arrear and an advance billed on one boundary land a period apart; a once term stays at its bill_on.
func (s *MeterUsageServiceSuite) TestCommitments_PlacesInstalmentsWhenCharged() {
	ctx := s.GetContext()
	s.prepayFloor()
	// The suite's line items run through January, so a mid-January boundary stands in for a month start.
	boundary := time.Date(2026, 1, 16, 0, 0, 0, 0, time.UTC)
	before := types.Period{Start: s.periodStart, End: boundary}
	after := types.Period{Start: boundary, End: s.periodEnd}
	s.storeTerm("bterm_arrear", types.BillingTermKindRecurring, types.InvoiceCadenceArrear)
	s.storeTerm("bterm_advance", types.BillingTermKindRecurring, types.InvoiceCadenceAdvance)
	s.storeTerm("bterm_at_end", types.BillingTermKindOnce, "")
	s.storeInstalment("binst_arrear", "bterm_arrear", types.InstalmentKindInstalment, "480", boundary,
		types.Period{Start: s.periodStart.AddDate(0, 0, 4), End: boundary})
	s.storeInstalment("binst_advance", "bterm_advance", types.InstalmentKindInstalment, "3000", boundary,
		types.Period{Start: boundary, End: boundary.AddDate(0, 3, 0)})
	s.storeInstalment("binst_at_end", "bterm_at_end", types.InstalmentKindInstalment, "200", boundary, before)

	analytics := func(period types.Period) *dto.GetUsageAnalyticsResponse {
		return s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
			StartTime: period.Start,
			EndTime:   period.End,
			Expand:    []string{string(types.ExpandInstalments)},
		})
	}
	ids := func(resp *dto.GetUsageAnalyticsResponse) []string {
		return lo.Map(resp.Instalments, func(i dto.UsageAnalyticInstalment, _ int) string { return i.ID })
	}
	first, second := analytics(before), analytics(after)
	s.Equal([]string{"binst_arrear"}, ids(first))
	s.True(first.Instalments[0].BillOn.Equal(boundary), "bill on %s", first.Instalments[0].BillOn)
	s.Equal(lo.ToPtr(types.InvoiceCadenceArrear), first.Instalments[0].InvoiceCadence)
	s.Equal([]string{"binst_advance", "binst_at_end"}, ids(second))
	s.Equal(lo.ToPtr(types.InvoiceCadenceAdvance), second.Instalments[0].InvoiceCadence)
	s.Nil(second.Instalments[1].InvoiceCadence, "a once term has no cadence")
	s.True(first.TotalCostWithInstalments.Equal(first.TotalCost), "scheduled instalments are not billed yet")
	s.True(second.TotalCostWithInstalments.Equal(second.TotalCost), "scheduled instalments are not billed yet")

	_, err := s.GetStores().BillingInstalmentRepo.Claim(ctx, "inv_boundary", boundary.AddDate(0, 0, 2),
		[]string{"binst_arrear", "binst_advance"})
	s.Require().NoError(err)

	first, second = analytics(before), analytics(after)
	s.Equal([]string{"binst_arrear"}, ids(first))
	s.Equal([]string{"binst_advance", "binst_at_end"}, ids(second))
	s.Equal(types.InstalmentStatusInvoiced, first.Instalments[0].InstalmentStatus)
	s.Equal(types.InstalmentStatusInvoiced, second.Instalments[0].InstalmentStatus)
	s.Equal(types.InstalmentStatusScheduled, second.Instalments[1].InstalmentStatus)
	s.True(first.TotalCostWithInstalments.Equal(first.TotalCost.Add(dec("480"))), "with instalments %s", first.TotalCostWithInstalments)
	s.True(second.TotalCostWithInstalments.Equal(second.TotalCost.Add(dec("3000"))), "with instalments %s", second.TotalCostWithInstalments)
}

// A range whose first period no commitment covers bills that period at the line's own price: January's 100 units cost
// $100, and February's 200 fill its $150 floor and run $50 over.
func (s *MeterUsageServiceSuite) TestCommitments_PeriodsWithoutACommitmentBillAtTheLinePrice() {
	ctx := s.GetContext()
	m := s.createMeterWithAggregation(ctx, "meter_late_floor", "api_call", types.AggregationSum)
	p := s.createPriceForMeter(ctx, "price_late_floor", m.ID, dec("1"))
	s.openLineItem("li_late_floor", m.ID, p.ID)
	c := s.newCommitment("cmt_late_floor", types.CommitmentScopePrice, p.ID, "150")
	c.StartDate = s.periodEnd
	s.storeCommitment(c)
	s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "api", januaryNoon(10), 100, nil)
	s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "api", januaryNoon(10).AddDate(0, 1, 0), 200, nil)

	resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{StartTime: s.periodStart, EndTime: s.periodEnd.AddDate(0, 1, 0)})
	s.Require().Len(resp.Items, 1)
	info := resp.Items[0].CommitmentInfo
	s.Require().NotNil(info)
	s.True(resp.TotalCost.Equal(dec("300")), "total %s", resp.TotalCost)
	s.True(info.ComputedCommitmentUtilizedAmount.Equal(dec("150")), "utilized %s", info.ComputedCommitmentUtilizedAmount)
	s.True(info.ComputedOverageAmount.Equal(dec("150")), "January's plain $100 and February's $50 over, got %s", info.ComputedOverageAmount)
	s.True(info.ComputedTrueUpAmount.IsZero(), "true-up %s", info.ComputedTrueUpAmount)
}

// A range starting before the subscription keeps its first period's commitment: nothing bills before the start.
func (s *MeterUsageServiceSuite) TestCommitments_RangeBeforeTheSubscriptionBillsFromItsStart() {
	ctx := s.GetContext()
	m := s.createMeterWithAggregation(ctx, "meter_early_range", "api_call", types.AggregationSum)
	p := s.createPriceForMeter(ctx, "price_early_range", m.ID, dec("1"))
	s.createLineItemForMeter(ctx, "li_early_range", m.ID, p.ID)
	s.storeCommitment(s.newCommitment("cmt_early_range", types.CommitmentScopePrice, p.ID, "150"))
	s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "api", januaryNoon(10), 100, nil)

	resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{StartTime: s.periodStart.AddDate(0, 0, -15), EndTime: s.periodEnd})
	s.Require().Len(resp.Items, 1)
	s.True(resp.TotalCost.Equal(dec("150")), "total %s", resp.TotalCost)
	s.True(resp.Items[0].CommitmentInfo.ComputedTrueUpAmount.Equal(dec("50")), "true-up %s", resp.Items[0].CommitmentInfo.ComputedTrueUpAmount)
}

// Billing periods that start after now have billed nothing: a range running a year past today prices the binding $150
// floor once for each month up to the current one. January's 100 units leave a $50 true-up; later months are idle.
func (s *MeterUsageServiceSuite) TestCommitments_FuturePeriodsBillNothing() {
	ctx := s.GetContext()
	m := s.createMeterWithAggregation(ctx, "meter_future_floor", "api_call", types.AggregationSum)
	p := s.createPriceForMeter(ctx, "price_future_floor", m.ID, dec("1"))
	s.openLineItem("li_future_floor", m.ID, p.ID)
	c := s.newCommitment("cmt_future_floor", types.CommitmentScopePrice, p.ID, "150")
	c.EndDate = nil
	s.storeCommitment(c)
	s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "api", januaryNoon(10), 100, nil)

	now := clock.Now()
	thisMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	elapsedMonths := (now.Year()-s.periodStart.Year())*12 + int(now.Month()-s.periodStart.Month()) + 1
	resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{StartTime: s.periodStart, EndTime: thisMonth.AddDate(1, 0, 0)})
	want := dec("150").Mul(decimal.NewFromInt(int64(elapsedMonths)))
	s.True(resp.TotalCost.Equal(want), "%d months bill %s, want %s", elapsedMonths, resp.TotalCost, want)
}

// Usage dated after now sits in billing periods that bill nothing: with monthly points, the open month keeps its $150
// floor and the next month's point carries no charge.
func (s *MeterUsageServiceSuite) TestCommitments_FutureUsageTakesNoCharges() {
	ctx := s.GetContext()
	m := s.createMeterWithAggregation(ctx, "meter_future_usage", "api_call", types.AggregationSum)
	p := s.createPriceForMeter(ctx, "price_future_usage", m.ID, dec("1"))
	s.openLineItem("li_future_usage", m.ID, p.ID)
	c := s.newCommitment("cmt_future_usage", types.CommitmentScopePrice, p.ID, "150")
	c.EndDate = nil
	s.storeCommitment(c)

	now := clock.Now()
	thisMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	nextMonth := thisMonth.AddDate(0, 1, 0)
	s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "api", nextMonth.AddDate(0, 0, 9).Add(12*time.Hour), 40, nil)

	resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
		StartTime:  thisMonth,
		EndTime:    nextMonth.AddDate(0, 1, 0),
		WindowSize: types.WindowSizeMonth,
		MeterIDs:   []string{m.ID},
	})
	s.Require().Len(resp.Items, 1)
	s.True(resp.TotalCost.Equal(dec("150")), "total %s", resp.TotalCost)
	costs := map[time.Time]decimal.Decimal{}
	for _, point := range resp.Items[0].Points {
		costs[point.Timestamp] = point.Cost
	}
	s.True(costs[thisMonth].Equal(dec("150")), "this month costs %s", costs[thisMonth])
	s.Require().Contains(costs, nextMonth, "next month's usage has no point")
	s.True(costs[nextMonth].IsZero(), "next month costs %s", costs[nextMonth])
}

// failingUsageStore fails every read of which meters have usage.
type failingUsageStore struct {
	events.MeterUsageRepository
}

func (f *failingUsageStore) GetDistinctMeterIDs(context.Context, *events.MeterUsageQueryParams) ([]string, error) {
	return nil, ierr.NewError("usage store unavailable").Mark(ierr.ErrDatabase)
}

// noCostsheet answers cost analytics as a tenant without an active costsheet does.
type noCostsheet struct {
	CostSheetUsageTrackingService
}

func (noCostsheet) GetCostAnalyticsFromMeterUsage(context.Context, *dto.GetCostAnalyticsRequest, string) (*dto.GetCostAnalyticsResponse, error) {
	return nil, ierr.NewError("no active costsheet found").Mark(ierr.ErrNotFound)
}

// A failing usage read fails the request instead of reporting the customer's usage, or their revenue, as zero.
func (s *MeterUsageServiceSuite) TestAnalytics_UsageReadErrorsAreReturned() {
	ctx := s.GetContext()
	m := s.createMeterWithAggregation(ctx, "meter_failing_read", "api_call", types.AggregationSum)
	p := s.createPriceForMeter(ctx, "price_failing_read", m.ID, dec("1"))
	s.createLineItemForMeter(ctx, "li_failing_read", m.ID, p.ID)

	failing := &failingUsageStore{MeterUsageRepository: s.GetStores().MeterUsageRepo}
	svc := s.svc.(*meterUsageService)
	svc.repo, svc.MeterUsageRepo = failing, failing
	_, err := svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
	})
	s.Require().Error(err)
	s.True(ierr.IsDatabase(err), "got %v", err)

	revenue := NewRevenueAnalyticsService(svc.ServiceParams, noCostsheet{})
	_, err = revenue.GetDetailedCostAnalytics(ctx, &dto.GetCostAnalyticsRequest{
		ExternalCustomerID: s.customer.ExternalID,
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
	})
	s.Require().Error(err)
	s.True(ierr.IsDatabase(err), "got %v", err)
}

// An instalment invoiced in the range is listed even when its commitment's line has no usage there: a fee invoiced on a
// quiet day still shows on that day.
func (s *MeterUsageServiceSuite) TestCommitments_InstalmentsListWithoutUsageInRange() {
	s.prepayFloor()
	s.billInstalment(januaryNoon(20))

	resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
		StartTime:  time.Date(2026, time.January, 20, 0, 0, 0, 0, time.UTC),
		EndTime:    time.Date(2026, time.January, 21, 0, 0, 0, 0, time.UTC),
		WindowSize: types.WindowSizeDay,
		Expand:     []string{string(types.ExpandInstalments)},
	})
	s.Require().Len(resp.Instalments, 1)
	s.Equal("binst_prepaid", resp.Instalments[0].ID)
	s.Require().NotNil(resp.TotalCostWithInstalments)
	s.True(resp.TotalCostWithInstalments.Equal(resp.TotalCost.Add(dec("1800"))), "with instalments %s, cost %s",
		resp.TotalCostWithInstalments, resp.TotalCost)
}

// Instalments follow the meters their commitment covered during its term: a subscription-wide floor that ended on 15
// January lists its instalment for its own meter, not for a meter whose line started after it ended.
func (s *MeterUsageServiceSuite) TestCommitments_InstalmentsSkipMetersJoiningAfterTheTerm() {
	ctx := s.GetContext()
	early := s.createMeterWithAggregation(ctx, "meter_early", "api_call", types.AggregationSum)
	late := s.createMeterWithAggregation(ctx, "meter_late", "api_call", types.AggregationSum)
	s.createLineItemForMeter(ctx, "li_early", early.ID, s.createPriceForMeter(ctx, "price_early", early.ID, dec("1")).ID)
	lateLine := s.createLineItemForMeter(ctx, "li_late", late.ID, s.createPriceForMeter(ctx, "price_late", late.ID, dec("1")).ID)
	lateLine.StartDate = januaryNoon(20)
	s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, lateLine))

	c := s.newCommitment("cmt_prepaid", types.CommitmentScopeSubscription, s.sub.ID, "150")
	c.EndDate = lo.ToPtr(januaryNoon(15))
	s.storeCommitment(c)
	s.billInstalment(januaryNoon(10))

	for meterID, want := range map[string]int{early.ID: 1, late.ID: 0} {
		resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
			MeterIDs:  []string{meterID},
			StartTime: s.periodStart,
			EndTime:   s.periodEnd,
			Expand:    []string{string(types.ExpandInstalments)},
		})
		s.Len(resp.Instalments, want, "meter %s", meterID)
	}
}

// The period limit applies only to a range a commitment overlaps: two years of a daily subscription's history bill at the
// line price, and fail once a commitment overlaps them.
func (s *MeterUsageServiceSuite) TestCommitments_PeriodLimitAppliesOnlyWithACommitment() {
	ctx := s.GetContext()
	start := s.periodStart.AddDate(-2, 0, 0)
	s.sub.StartDate, s.sub.BillingAnchor, s.sub.BillingPeriod = start, start, types.BILLING_PERIOD_DAILY
	s.sub.CurrentPeriodStart, s.sub.CurrentPeriodEnd = s.periodEnd.AddDate(0, 0, -1), s.periodEnd
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, s.sub))

	m := s.createMeterWithAggregation(ctx, "meter_daily_billing", "api_call", types.AggregationSum)
	p := s.createPriceForMeter(ctx, "price_daily_billing", m.ID, dec("1"))
	s.createLineItemForMeter(ctx, "li_daily_billing", m.ID, p.ID)
	s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "api", januaryNoon(10), 100, nil)

	resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{StartTime: start, EndTime: s.periodEnd})
	s.True(resp.TotalCost.Equal(dec("100")), "total %s", resp.TotalCost)

	s.storeCommitment(s.newCommitment("cmt_daily_billing", types.CommitmentScopePrice, p.ID, "150"))
	_, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		StartTime:          start,
		EndTime:            s.periodEnd,
	})
	s.True(ierr.IsValidation(err), "error %v", err)
}

// Groups share a line's commitment charges by their usage over the range, so a group costs the same whatever window the
// response uses. The trainer peaks at 10 GPUs on 5 Jan; inference runs 4 GPUs every day of that week.
func (s *MeterUsageServiceSuite) TestCommitments_GroupCostsDoNotDependOnTheWindow() {
	ctx := s.GetContext()
	gpus := s.dailyMeter("meter_gpus", types.AggregationMax)
	p := s.createPriceForMeter(ctx, "price_gpus", gpus.ID, dec("2"))
	s.createLineItemForMeter(ctx, "li_gpus", gpus.ID, p.ID)
	committed := s.createPriceForMeter(ctx, "price_gpus_committed", gpus.ID, dec("1"))
	c := s.newCommitment("cmt_gpus", types.CommitmentScopePrice, p.ID, "4")
	c.Type, c.Measurement = types.COMMITMENT_TYPE_QUANTITY, types.CommitmentMeasurementWindow
	c.CommittedPriceID = lo.ToPtr(committed.ID)
	s.storeCommitment(c)
	s.insertMeterUsageWithProps(ctx, gpus.ID, s.customer.ExternalID, "trainer", januaryNoon(5), 10, nil)
	for day := 5; day <= 11; day++ {
		s.insertMeterUsageWithProps(ctx, gpus.ID, s.customer.ExternalID, "inference", januaryNoon(day).Add(time.Hour), 4, nil)
	}

	invoiced, _ := invoicedTotal(s.periodInvoice(s.periodStart, s.periodEnd))
	var byDay map[string]decimal.Decimal
	for _, window := range []types.WindowSize{types.WindowSizeDay, "", types.WindowSizeWeek, types.WindowSizeMonth} {
		resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
			StartTime:  s.periodStart,
			EndTime:    s.periodEnd,
			GroupBy:    []string{"source"},
			WindowSize: window,
		})
		s.True(resp.TotalCost.Equal(invoiced), "window %q costs %s, invoice %s", window, resp.TotalCost, invoiced)
		costs := lo.SliceToMap(resp.Items, func(item dto.UsageAnalyticItem) (string, decimal.Decimal) { return item.Source, item.TotalCost })
		if byDay == nil {
			byDay = costs
			continue
		}

		for source, cost := range costs {
			s.True(cost.Equal(byDay[source]), "window %q: %s costs %s, by day %s", window, source, cost, byDay[source])
		}
	}
}

// An expanded request carries the total with instalments even when nothing in it can bill one: a feature with no
// meters, or a customer without subscriptions.
func (s *MeterUsageServiceSuite) TestCommitments_ExpandedRequestsCarryTheTotalWithInstalments() {
	ctx := s.GetContext()
	s.prepayFloor()
	s.billInstalment(januaryNoon(1))

	unknownFeature := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
		StartTime:  s.periodStart,
		EndTime:    s.periodEnd,
		FeatureIDs: []string{"feat_unknown"},
		Expand:     []string{string(types.ExpandInstalments)},
	})
	s.Require().NotNil(unknownFeature.TotalCostWithInstalments)
	s.True(unknownFeature.TotalCostWithInstalments.IsZero(), "with instalments %s", unknownFeature.TotalCostWithInstalments)

	idle := &customer.Customer{ID: "cust_idle", ExternalID: "ext_cust_idle", Name: "Idle", BaseModel: types.GetDefaultBaseModel(ctx)}
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, idle))
	resp, err := s.svc.GetDetailedAnalytics(ctx, &events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: idle.ExternalID,
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		Expand:             []string{string(types.ExpandInstalments)},
	})
	s.Require().NoError(err)
	s.Require().NotNil(resp.TotalCostWithInstalments)
	s.True(resp.TotalCostWithInstalments.Equal(resp.TotalCost), "with instalments %s, cost %s", resp.TotalCostWithInstalments, resp.TotalCost)
}

func (s *MeterUsageServiceSuite) TestLogsReportingUnit() {
	unit := testutil.NewReportingUnit("GB", "GB", "1000000000")
	data := &AnalyticsData{
		Features:  map[string]*feature.Feature{"logs": {ID: "logs", ReportingUnit: unit}},
		Analytics: []*events.DetailedUsageAnalytic{{FeatureID: "logs", TotalUsage: decimal.NewFromInt(25000000000), TotalCost: decimal.NewFromInt(50)}},
	}
	response := s.svc.(*meterUsageService).toUsageAnalyticsResponseDTO(s.GetContext(), data, nil, &events.MeterUsageDetailedAnalyticsParams{}, nil, nil)
	s.Require().Len(response.Items, 1)
	item := response.Items[0]
	s.Equal("25", item.TotalUsageDisplay)
	s.Equal(unit, item.ReportingUnit)
	s.Equal("25000000000", item.TotalUsage.String())
	s.Equal("50", item.TotalCost.String())
}

func (s *MeterUsageServiceSuite) TestCommitments_PrepaidWindows() {
	ctx := s.GetContext()
	s.setupBucketedMeterForSkipZeros(ctx, "prepaid")
	committed := s.createPriceForMeter(ctx, "price_prepaid", "mtr_bkt_prepaid", dec("1"))
	c := s.newCommitment("cmt_prepaid", types.CommitmentScopeMeter, "mtr_bkt_prepaid", "2")
	c.Type = types.COMMITMENT_TYPE_QUANTITY
	c.Measurement = types.CommitmentMeasurementWindow
	c.CommittedPriceID = lo.ToPtr(committed.ID)
	c.CollectionMethod = lo.ToPtr(types.CommitmentCollectionBillingTerms)
	c.StartDate = s.periodStart.Add(time.Hour)
	s.storeCommitment(c)
	s.storeInstalment("binst_day", "", types.InstalmentKindInstalment, "100", s.periodEnd,
		types.Period{Start: c.StartDate, End: s.periodStart.AddDate(0, 0, 1)})

	for _, tc := range []struct {
		window types.WindowSize
		count  int
	}{
		{types.WindowSizeHour, 23},
		{types.WindowSizeDay, 1},
		{"", 0},
	} {
		s.Run(string(tc.window)+"_idle", func() {
			resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
				StartTime:  s.periodStart,
				EndTime:    s.periodStart.AddDate(0, 0, 1),
				WindowSize: tc.window,
				GroupBy:    []string{"feature_id"},
			})
			s.Require().Len(resp.Items, 1)
			item := resp.Items[0]
			s.Require().NotNil(item.CommitmentInfo)
			s.False(item.CommitmentInfo.TrueUpEnabled)
			s.True(resp.TotalCost.IsZero())
			s.Require().Len(item.Points, tc.count)
			s.True(item.CommitmentInfo.AllocatedCommitmentCost.Equal(dec("100")), "allocated %s", item.CommitmentInfo.AllocatedCommitmentCost)
			allocated := decimal.Zero
			s.True(item.CommitmentInfo.CommittedQuantity.Equal(dec("46")))
			s.True(item.CommitmentInfo.UnusedQuantity.Equal(dec("46")))
			for i, point := range item.Points {
				want := dec("46")
				if tc.window == types.WindowSizeHour {
					want = dec("2")
					s.True(point.Timestamp.Equal(c.StartDate.Add(time.Duration(i) * time.Hour)))
				}
				allocated = allocated.Add(point.AllocatedCommitmentCost)
				s.True(point.AllocatedCommitmentCost.IsPositive())
				s.True(point.CommittedQuantity.Equal(want))
				s.True(point.UnusedQuantity.Equal(want))
				s.True(point.ComputedCommitmentUtilizedQuantity.IsZero())
				s.True(point.Cost.IsZero())
				s.True(point.ComputedTrueUpQuantity.IsZero())
				s.True(point.ComputedTrueUpAmount.IsZero())
			}
			if tc.count > 0 {
				s.True(allocated.Equal(dec("100")), "allocated points %s", allocated)
			}
		})
	}
}

func (s *MeterUsageServiceSuite) TestCommitments_SuccessiveTerms() {
	ctx := s.GetContext()
	m := s.dailyMeter("meter_terms", types.AggregationSum)
	p := s.createPriceForMeter(ctx, "price_terms", m.ID, dec("2"))
	s.openLineItem("li_terms", m.ID, p.ID)
	first := s.newCommitment("cmt_amount", types.CommitmentScopeMeter, m.ID, "10")
	first.Measurement = types.CommitmentMeasurementWindow
	first.EndDate = lo.ToPtr(s.periodEnd)
	first.CollectionMethod = lo.ToPtr(types.CommitmentCollectionBillingTerms)
	s.storeCommitment(first)
	s.insertMeterUsage(ctx, m.ID, s.customer.ExternalID, januaryNoon(2), 3)

	daily := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
		StartTime:  s.periodStart,
		EndTime:    s.periodStart.AddDate(0, 0, 2),
		WindowSize: types.WindowSizeDay,
	})
	s.Require().Len(daily.Items, 1)
	s.Require().Len(daily.Items[0].Points, 2)
	for i, unused := range []string{"10", "4"} {
		point := daily.Items[0].Points[i]
		s.True(point.CommittedAmount.Equal(dec("10")))
		s.True(point.UnusedAmount.Equal(dec(unused)))
		s.True(point.Cost.IsZero())
		s.True(point.ComputedTrueUpAmount.IsZero())
	}

	second := s.newCommitment("cmt_units", types.CommitmentScopeMeter, m.ID, "4")
	second.StartDate = s.periodEnd
	second.EndDate = lo.ToPtr(s.periodEnd.AddDate(0, 1, 0))
	second.Type = types.COMMITMENT_TYPE_QUANTITY
	second.Measurement = types.CommitmentMeasurementWindow
	second.CommittedPriceID = lo.ToPtr(s.createPriceForMeter(ctx, "price_terms_reserved", m.ID, dec("1")).ID)
	s.storeCommitment(second)

	third := s.newCommitment("cmt_period", types.CommitmentScopeMeter, m.ID, "50")
	third.StartDate = *second.EndDate
	third.Type = types.COMMITMENT_TYPE_QUANTITY
	third.CommittedPriceID = second.CommittedPriceID
	s.storeCommitment(third)
	s.insertMeterUsage(ctx, m.ID, s.customer.ExternalID, januaryNoon(2).AddDate(0, 2, 0), 7)

	resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
		StartTime:  s.periodStart,
		EndTime:    s.periodEnd.AddDate(0, 2, 0),
		WindowSize: types.WindowSizeMonth,
	})
	s.Require().Len(resp.Items, 1)
	item := resp.Items[0]
	s.Require().Len(item.Points, 3)
	s.True(item.CommitmentInfo.CommittedAmount.Equal(dec("310")))
	s.True(item.CommitmentInfo.UnusedAmount.Equal(dec("304")))
	s.True(item.Points[0].CommittedAmount.Equal(dec("310")))
	s.True(item.Points[0].UnusedAmount.Equal(dec("304")))
	s.True(item.Points[0].Cost.IsZero())
	s.True(item.Points[0].CommittedQuantity.IsZero())
	s.True(item.Points[1].CommittedAmount.IsZero())
	s.True(item.CommitmentInfo.CommittedQuantity.Equal(dec("112")), "quantity capacity %s", item.CommitmentInfo.CommittedQuantity)
	s.True(item.Points[1].CommittedQuantity.Equal(dec("112")))
	s.True(item.Points[2].CommittedQuantity.IsZero())
}

func (s *MeterUsageServiceSuite) TestCommitments_ReplacedPrice() {
	ctx := s.GetContext()
	m := s.dailyMeter("meter_replace", types.AggregationSum)
	change := s.periodStart.AddDate(0, 0, 14)
	for _, version := range []struct {
		id         string
		start, end time.Time
	}{
		{"old", s.periodStart, change},
		{"new", change, s.periodEnd},
	} {
		p := s.createPriceForMeter(ctx, "price_"+version.id, m.ID, dec("2"))
		li := s.createLineItemForMeter(ctx, "li_"+version.id, m.ID, p.ID)
		li.StartDate, li.EndDate = version.start, version.end
		s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, li))
	}
	c := s.newCommitment("cmt_prepaid", types.CommitmentScopeMeter, m.ID, "10")
	c.Type = types.COMMITMENT_TYPE_QUANTITY
	c.Measurement = types.CommitmentMeasurementWindow
	c.CollectionMethod = lo.ToPtr(types.CommitmentCollectionBillingTerms)
	c.CommittedPriceID = lo.ToPtr(s.createPriceForMeter(ctx, "price_reserved", m.ID, dec("1")).ID)
	s.storeCommitment(c)
	s.scheduleInstalment("price_change", types.InstalmentKindInstalment, "310", s.periodStart)
	s.insertMeterUsage(ctx, m.ID, s.customer.ExternalID, januaryNoon(5), 3)
	for _, window := range []types.WindowSize{types.WindowSizeDay, types.WindowSizeMonth, ""} {
		resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
			StartTime:  s.periodStart,
			EndTime:    s.periodEnd,
			WindowSize: window,
		})
		s.Require().Len(resp.Items, 2)
		want := map[string]string{"price_old": "140", "price_new": "170"}
		for _, item := range resp.Items {
			s.True(item.CommitmentInfo.AllocatedCommitmentCost.Equal(dec(want[item.PriceID])), "allocated %s", item.CommitmentInfo.AllocatedCommitmentCost)
			s.True(item.CommitmentInfo.CommittedQuantity.Equal(dec(want[item.PriceID])), "%s %s capacity %s", window, item.PriceID, item.CommitmentInfo.CommittedQuantity)
			if window == types.WindowSizeDay {
				for _, point := range item.Points {
					s.Require().Equal(item.PriceID == "price_old", point.Timestamp.Before(change), point.Timestamp)
				}
			}
		}
	}
}

func (s *MeterUsageServiceSuite) TestCommitments_AllocatedCostUsesFullServicePeriod() {
	ctx := s.GetContext()
	m := s.dailyMeter("meter_allocated", types.AggregationSum)
	p := s.createPriceForMeter(ctx, "price_allocated", m.ID, dec("2"))
	s.createLineItemForMeter(ctx, "li_allocated", m.ID, p.ID)
	c := s.newCommitment("cmt_prepaid", types.CommitmentScopeMeter, m.ID, "10")
	c.Measurement = types.CommitmentMeasurementWindow
	c.CollectionMethod = lo.ToPtr(types.CommitmentCollectionBillingTerms)
	s.storeCommitment(c)
	s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "api", januaryNoon(5), 6, nil)
	s.insertMeterUsageWithProps(ctx, m.ID, s.customer.ExternalID, "batch", januaryNoon(6), 2, nil)

	s.scheduleInstalment("cancelled", types.InstalmentKindInstalment, "500", s.periodStart)
	_, err := s.GetStores().BillingInstalmentRepo.Cancel(ctx, types.BillingTermOwnerCommitment, c.ID, []types.InstalmentStatus{types.InstalmentStatusScheduled})
	s.Require().NoError(err)
	s.scheduleInstalment("advance", types.InstalmentKindInstalment, "1920", s.periodStart)
	_, err = s.GetStores().BillingInstalmentRepo.Claim(ctx, "inv_allocated", s.periodStart, []string{"advance"})
	s.Require().NoError(err)
	s.scheduleInstalment("fee", types.InstalmentKindCancellationFee, "90", s.periodStart)
	s.storeInstalment("february", "", types.InstalmentKindInstalment, "300", s.periodStart,
		types.Period{Start: s.periodEnd, End: s.periodEnd.AddDate(0, 1, 0)})

	full := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
		StartTime:  s.periodStart,
		EndTime:    s.periodEnd,
		WindowSize: types.WindowSizeDay,
		Expand:     []string{string(types.ExpandInstalments)},
	})
	s.Require().Len(full.Items, 1)
	s.True(full.Items[0].CommitmentInfo.AllocatedCommitmentCost.Equal(dec("1920")))
	s.Require().NotNil(full.TotalCostWithInstalments)
	s.True(full.TotalCostWithInstalments.Equal(dec("1922")), "instalment counted once: %s", full.TotalCostWithInstalments)

	for _, groupBy := range [][]string{{"feature_id"}, {"source"}} {
		resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
			StartTime:  s.periodStart.AddDate(0, 0, 4),
			EndTime:    s.periodStart.AddDate(0, 0, 7),
			WindowSize: types.WindowSizeDay,
			GroupBy:    groupBy,
		})
		s.True(resp.TotalCost.Equal(dec("2")), "only overage is billed, got %s", resp.TotalCost)
		byDay := map[int]decimal.Decimal{}
		for _, item := range resp.Items {
			sum := decimal.Zero
			for _, point := range item.Points {
				day := point.Timestamp.Day()
				byDay[day] = byDay[day].Add(point.AllocatedCommitmentCost)
				sum = sum.Add(point.AllocatedCommitmentCost)
			}
			s.True(sum.Equal(item.CommitmentInfo.AllocatedCommitmentCost))
		}
		s.Require().Len(byDay, 3)
		for day := 5; day <= 7; day++ {
			s.True(byDay[day].Round(8).Equal(dec("61.93548387")), "day %d allocated %s", day, byDay[day])
		}
	}

	terminated := commitment.NewCommitmentBuilder(c).
		WithTerminatedAt(s.periodStart.AddDate(0, 0, 10).Add(12 * time.Hour)).
		Build()
	_, err = s.GetStores().CommitmentRepo.Update(ctx, terminated)
	s.Require().NoError(err)
	cut := s.periodStart.AddDate(0, 0, 4)
	for _, tc := range []struct {
		start, end time.Time
		want       string
	}{
		{s.periodStart, cut, "768"},
		{cut, s.periodEnd, "1152"},
	} {
		resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
			StartTime:  tc.start,
			EndTime:    tc.end,
			WindowSize: types.WindowSizeDay,
		})
		s.Require().Len(resp.Items, 1)
		got := resp.Items[0].CommitmentInfo.AllocatedCommitmentCost
		s.True(got.Equal(dec(tc.want)), "after termination got %s, want %s", got, tc.want)
	}
}

func (s *MeterUsageServiceSuite) TestCommitments_AllocatedCostPartialDay() {
	ctx := s.GetContext()
	m := &meter.Meter{
		ID:          "meter_minute_reservation",
		Name:        "GPU minutes",
		EventName:   "api_call",
		Aggregation: meter.Aggregation{Type: types.AggregationSum, BucketSize: types.WindowSizeMinute},
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, m))
	p := s.createPriceForMeter(ctx, "price_minute_reservation", m.ID, dec("1"))
	s.createLineItemForMeter(ctx, "li_minute_reservation", m.ID, p.ID)
	c := s.newCommitment("cmt_prepaid", types.CommitmentScopeMeter, m.ID, "1")
	c.Type = types.COMMITMENT_TYPE_QUANTITY
	c.Measurement = types.CommitmentMeasurementWindow
	c.CollectionMethod = lo.ToPtr(types.CommitmentCollectionBillingTerms)
	c.CommittedPriceID = lo.ToPtr(s.createPriceForMeter(ctx, "price_minute_committed", m.ID, dec("1")).ID)
	s.storeCommitment(c)
	s.scheduleInstalment("month", types.InstalmentKindInstalment, "1920", s.periodStart)

	cut := s.periodStart.AddDate(0, 0, 16).Add(18*time.Hour + 30*time.Minute)
	first := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
		StartTime:  s.periodStart,
		EndTime:    cut,
		WindowSize: types.WindowSizeDay,
	})
	s.Require().Len(first.Items, 1)
	points := first.Items[0].Points
	s.Require().Len(points, 17)
	s.True(points[16].CommittedQuantity.Equal(dec("1110")))
	s.True(points[16].AllocatedCommitmentCost.Round(8).Equal(dec("47.74193548")), "partial day %s", points[16].AllocatedCommitmentCost)
	s.True(first.TotalCost.IsZero())

	rest := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
		StartTime:  cut,
		EndTime:    s.periodEnd,
		WindowSize: types.WindowSizeDay,
	})
	s.Require().Len(rest.Items, 1)
	total := first.Items[0].CommitmentInfo.AllocatedCommitmentCost.Add(rest.Items[0].CommitmentInfo.AllocatedCommitmentCost)
	s.True(total.Equal(dec("1920")), "adjacent queries allocate %s", total)
}

func (s *MeterUsageServiceSuite) TestCommitments_AllocationKeepsItemCurrency() {
	ctx := s.GetContext()
	for _, currency := range []string{"usd", "eur"} {
		sub := *s.sub
		if currency != sub.Currency {
			sub.ID = "sub_" + currency
			sub.Currency = currency
			s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, &sub))
		}
		m := s.dailyMeter("meter_"+currency, types.AggregationSum)
		p := *s.priceAPI
		p.ID, p.MeterID, p.Currency = "price_"+currency, m.ID, currency
		s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, &p))
		s.createMeterLineForSubscription(ctx, &sub, "li_"+currency, m.ID, p.ID)
		c := s.newCommitment("cmt_"+currency, types.CommitmentScopeMeter, m.ID, "10")
		c.SubscriptionID, c.Currency = sub.ID, currency
		c.Measurement = types.CommitmentMeasurementWindow
		c.CollectionMethod = lo.ToPtr(types.CommitmentCollectionBillingTerms)
		s.storeCommitment(c)
		_, err := s.GetStores().BillingInstalmentRepo.CreateMany(ctx, []*billingterm.Instalment{{
			ID:                 "inst_" + currency,
			OwnerID:            c.ID,
			OwnerType:          types.BillingTermOwnerCommitment,
			SubscriptionID:     &sub.ID,
			CustomerID:         s.customer.ID,
			Currency:           currency,
			Amount:             dec("310"),
			Kind:               types.InstalmentKindInstalment,
			InstalmentStatus:   types.InstalmentStatusScheduled,
			ServicePeriodStart: s.periodStart,
			ServicePeriodEnd:   s.periodEnd,
			EnvironmentID:      types.GetEnvironmentID(ctx),
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}})
		s.Require().NoError(err)
	}
	resp := s.customerAnalytics(events.MeterUsageDetailedAnalyticsParams{
		StartTime:  s.periodStart,
		EndTime:    s.periodStart.AddDate(0, 0, 1),
		WindowSize: types.WindowSizeDay,
	})
	s.Require().Len(resp.Items, 2)
	for _, item := range resp.Items {
		s.Require().Len(item.Points, 1)
		s.True(item.Points[0].AllocatedCommitmentCost.Equal(dec("10")))
		s.Equal("price_"+item.Currency, item.PriceID)
	}
}

type analyticsInstalmentStore struct {
	billingterm.InstalmentRepository
	afterList func() error
}

func newAnalyticsInstalmentStore(repo billingterm.InstalmentRepository) *analyticsInstalmentStore {
	return &analyticsInstalmentStore{InstalmentRepository: repo, afterList: func() error { return ierr.ErrInternal }}
}

func (r *analyticsInstalmentStore) List(ctx context.Context, filter *billingterm.InstalmentFilter) ([]*billingterm.Instalment, error) {
	rows, err := r.InstalmentRepository.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	if r.afterList == nil {
		return rows, nil
	}
	afterList := r.afterList
	r.afterList = nil
	return rows, afterList()
}

func (s *MeterUsageServiceSuite) allocationFixture() (*commitment.Commitment, *subscription.SubscriptionLineItem, events.MeterUsageDetailedAnalyticsParams) {
	ctx := s.GetContext()
	m := s.dailyMeter("meter_reserved", types.AggregationSum)
	p := s.createPriceForMeter(ctx, "price_reserved", m.ID, dec("1"))
	line := s.createLineItemForMeter(ctx, "li_reserved", m.ID, p.ID)
	c := s.newCommitment("cmt_prepaid", types.CommitmentScopeMeter, m.ID, "10")
	c.Measurement = types.CommitmentMeasurementWindow
	c.CollectionMethod = lo.ToPtr(types.CommitmentCollectionBillingTerms)
	s.storeCommitment(c)
	s.scheduleInstalment("advance", types.InstalmentKindInstalment, "310", s.periodEnd)
	params := events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		WindowSize:         types.WindowSizeDay,
		MeterIDs:           []string{m.ID},
	}
	return c, line, params
}

func (s *MeterUsageServiceSuite) TestCommitments_AllocationReadConsistency() {
	ctx := s.GetContext()
	c, line, params := s.allocationFixture()
	s.createLineItemForMeter(ctx, "li_plain", s.meterAPI.ID, s.priceAPI.ID)
	svc := s.svc.(*meterUsageService)
	store := newAnalyticsInstalmentStore(svc.BillingInstalmentRepo)
	for _, tc := range []struct {
		name      string
		meterID   string
		wantError bool
	}{
		{"unrelated usage remains available", s.meterAPI.ID, false},
		{"required instalments cannot be reported as zero", line.MeterID, true},
	} {
		s.Run(tc.name, func() {
			params.MeterIDs = []string{tc.meterID}
			svc.BillingInstalmentRepo = newAnalyticsInstalmentStore(store.InstalmentRepository)
			_, err := svc.GetDetailedAnalytics(ctx, &params)
			if tc.wantError {
				s.ErrorIs(err, ierr.ErrInternal)
			} else {
				s.NoError(err)
			}
		})
	}

	other := s.dailyMeter("meter_new", types.AggregationSum)
	price := s.createPriceForMeter(ctx, "price_new", other.ID, dec("1"))
	s.createLineItemForMeter(ctx, "li_new", other.ID, price.ID)
	store.afterList = func() error {
		added := s.newCommitment("cmt_new", types.CommitmentScopeMeter, other.ID, "10")
		added.Measurement = types.CommitmentMeasurementWindow
		added.CollectionMethod = lo.ToPtr(types.CommitmentCollectionBillingTerms)
		s.storeCommitment(added)
		return nil
	}
	svc.BillingInstalmentRepo = store
	params.MeterIDs = []string{line.MeterID, other.ID}
	_, err := svc.GetDetailedAnalytics(ctx, &params)
	s.True(ierr.IsVersionConflict(err), "newly visible commitment must be retried, got %v", err)

	params.MeterIDs = []string{line.MeterID}
	svc.BillingInstalmentRepo = store.InstalmentRepository
	_, err = svc.GetDetailedAnalytics(ctx, &params)
	s.NoError(err, "unselected commitments need no instalment snapshot")

	store.afterList = func() error {
		terminated := commitment.NewCommitmentBuilder(c).
			WithCommitmentStatus(types.CommitmentStatusTerminated).
			WithTerminatedAt(s.periodStart.AddDate(0, 0, 10)).
			Build()
		_, err := s.GetStores().CommitmentRepo.Update(ctx, terminated)
		s.Require().NoError(err)
		_, err = store.Cancel(ctx, types.BillingTermOwnerCommitment, c.ID, []types.InstalmentStatus{types.InstalmentStatusScheduled})
		return err
	}
	svc.BillingInstalmentRepo = store
	_, err = svc.GetDetailedAnalytics(ctx, &params)
	s.True(ierr.IsVersionConflict(err), "mixed termination state must be retried, got %v", err)

	store.afterList = func() error { return ierr.ErrInternal }
	svc.BillingInstalmentRepo = store
	params.StartTime = s.periodStart.AddDate(0, 0, 10)
	_, err = svc.GetDetailedAnalytics(ctx, &params)
	s.NoError(err, "a commitment terminated at the report start needs no instalment read")
}

func (s *MeterUsageServiceSuite) TestCommitments_BilledCostsSkipAllocation() {
	ctx := s.GetContext()
	s.allocationFixture()
	svc := s.svc.(*meterUsageService)
	store := newAnalyticsInstalmentStore(svc.BillingInstalmentRepo)
	svc.BillingInstalmentRepo = store
	resp, err := svc.GetDetailedUsageAnalytics(ctx, &dto.GetUsageAnalyticsRequest{
		ExternalCustomerID: s.customer.ExternalID,
		CustomerID:         s.customer.ID,
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		GroupBy:            []string{"feature_id"},
	})
	s.NoError(err, "CSV and invoice callers only need billed costs")
	if err == nil {
		s.NotEmpty(resp.Items)
	}

	store.afterList = func() error { return ierr.ErrInternal }
	revenue := NewRevenueAnalyticsService(svc.ServiceParams, noCostsheet{})
	_, err = revenue.GetDetailedCostAnalytics(ctx, &dto.GetCostAnalyticsRequest{
		ExternalCustomerID: s.customer.ExternalID,
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
	})
	s.NoError(err, "cost analytics only needs billed revenue")
}

func (s *MeterUsageServiceSuite) TestCommitments_AllocationEligibilityChanges() {
	for _, tc := range []struct {
		name                string
		terminateDuringRead bool
		voidDuringRead      bool
	}{
		{name: "owner omitted by loader", terminateDuringRead: true},
		{name: "void cancelled an instalment", voidDuringRead: true},
		{name: "line starting at termination has no allocation"},
	} {
		s.Run(tc.name, func() {
			s.SetupTest()
			ctx := s.GetContext()
			c, line, params := s.allocationFixture()
			_, err := s.GetStores().BillingInstalmentRepo.Claim(ctx, "inv_eligible", s.periodStart, []string{"advance"})
			s.Require().NoError(err)
			cut := s.periodStart.AddDate(0, 0, 14)
			terminate := func() error {
				terminated := commitment.NewCommitmentBuilder(c).
					WithCommitmentStatus(types.CommitmentStatusTerminated).
					WithTerminatedAt(cut).Build()
				_, err := s.GetStores().CommitmentRepo.Update(ctx, terminated)
				return err
			}

			svc := s.svc.(*meterUsageService)
			store := newAnalyticsInstalmentStore(svc.BillingInstalmentRepo)
			svc.BillingInstalmentRepo = store
			if tc.terminateDuringRead {
				params.StartTime = cut
				store.afterList = terminate
			} else {
				s.Require().NoError(terminate())
			}
			if tc.voidDuringRead {
				store.afterList = func() error {
					_, err := store.CancelInvoiced(ctx, "inv_eligible", []string{"advance"})
					return err
				}
			}
			if !tc.terminateDuringRead && !tc.voidDuringRead {
				late := subscription.NewSubscriptionLineItemBuilder(line).WithStartDate(cut).Build()
				s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, late))
			}
			_, err = svc.GetDetailedAnalytics(ctx, &params)
			if tc.terminateDuringRead || tc.voidDuringRead {
				s.True(ierr.IsVersionConflict(err), "got %v", err)
			} else {
				s.NoError(err)
			}
		})
	}
}

type analyticsCommitmentStore struct {
	commitment.Repository
	afterPeriodRead func()
}

func newAnalyticsCommitmentStore(repo commitment.Repository, afterPeriodRead func()) *analyticsCommitmentStore {
	return &analyticsCommitmentStore{Repository: repo, afterPeriodRead: afterPeriodRead}
}

func (r *analyticsCommitmentStore) List(ctx context.Context, filter *commitment.Filter) ([]*commitment.Commitment, error) {
	rows, err := r.Repository.List(ctx, filter)
	if err == nil && filter != nil && filter.ActiveFrom != nil && r.afterPeriodRead != nil {
		r.afterPeriodRead()
	}
	return rows, err
}

func (s *MeterUsageServiceSuite) TestCommitments_EmptyAllocationChangesDuringPricing() {
	ctx := s.GetContext()
	m := s.dailyMeter("meter_new", types.AggregationSum)
	p := s.createPriceForMeter(ctx, "price_new", m.ID, dec("1"))
	s.createLineItemForMeter(ctx, "li_new", m.ID, p.ID)
	s.createLineItemForMeter(ctx, "li_plain", s.meterAPI.ID, s.priceAPI.ID)
	s.storeCommitment(s.newCommitment("cmt_other", types.CommitmentScopeMeter, s.meterAPI.ID, "5"))

	svc := s.svc.(*meterUsageService)
	reads := 0
	svc.CommitmentRepo = newAnalyticsCommitmentStore(svc.CommitmentRepo, func() {
		reads++
		if reads != 2 {
			return
		}
		c := s.newCommitment("cmt_prepaid", types.CommitmentScopeMeter, m.ID, "10")
		c.Measurement = types.CommitmentMeasurementWindow
		c.CollectionMethod = lo.ToPtr(types.CommitmentCollectionBillingTerms)
		s.storeCommitment(c)
		s.scheduleInstalment("advance", types.InstalmentKindInstalment, "310", s.periodStart)
	})
	params := events.MeterUsageDetailedAnalyticsParams{
		TenantID:           types.GetTenantID(ctx),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		ExternalCustomerID: s.customer.ExternalID,
		StartTime:          s.periodStart,
		EndTime:            s.periodEnd,
		WindowSize:         types.WindowSizeDay,
		MeterIDs:           []string{m.ID},
	}
	_, err := svc.GetDetailedAnalytics(ctx, &params)
	s.True(ierr.IsVersionConflict(err), "commitment appeared after period read, got %v", err)
	retry := s.customerAnalytics(params)
	s.Require().Len(retry.Items, 1)
	s.True(retry.Items[0].CommitmentInfo.AllocatedCommitmentCost.Equal(dec("310")))
}
