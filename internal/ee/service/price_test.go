package service

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	cockroachErrors "github.com/cockroachdb/errors"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/feature"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/planversion"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/priceunit"
	"github.com/flexprice/flexprice/internal/domain/product"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

type PriceServiceSuite struct {
	suite.Suite
	ctx              context.Context
	priceService     PriceService
	serviceParams    ServiceParams
	priceRepo        *testutil.InMemoryPriceStore
	meterRepo        *testutil.InMemoryMeterStore
	planRepo         *testutil.InMemoryPlanStore
	priceUnitRepo    *testutil.InMemoryPriceUnitStore
	addonRepo        *testutil.InMemoryAddonStore
	featureRepo      *testutil.InMemoryFeatureStore
	productRepo      *testutil.InMemoryProductStore
	webhookPublisher *testutil.InMemoryWebhookPublisher
	logger           *logger.Logger
}

func TestPriceService(t *testing.T) {
	suite.Run(t, new(PriceServiceSuite))
}

func (s *PriceServiceSuite) SetupTest() {
	s.ctx = testutil.SetupContext()
	s.priceRepo = testutil.NewInMemoryPriceStore()
	s.meterRepo = testutil.NewInMemoryMeterStore()
	s.planRepo = testutil.NewInMemoryPlanStore()
	s.priceUnitRepo = testutil.NewInMemoryPriceUnitStore()
	s.addonRepo = testutil.NewInMemoryAddonStore()
	s.featureRepo = testutil.NewInMemoryFeatureStore()
	s.productRepo = testutil.NewInMemoryProductStore()
	s.webhookPublisher = testutil.NewInMemoryWebhookPublisher()
	s.logger = logger.NewNoopLogger()

	serviceParams := ServiceParams{
		PriceRepo:        s.priceRepo,
		MeterRepo:        s.meterRepo,
		PlanRepo:         s.planRepo,
		PlanVersionRepo:  testutil.NewInMemoryPlanVersionStore(),
		AddonRepo:        s.addonRepo,
		SubRepo:          testutil.NewInMemorySubscriptionStore(),
		PriceUnitRepo:    s.priceUnitRepo,
		FeatureRepo:      s.featureRepo,
		ProductRepo:      s.productRepo,
		SettingsRepo:     testutil.NewInMemorySettingsStore(),
		WebhookPublisher: s.webhookPublisher,
		Logger:           s.logger,
		DB:               testutil.NewMockPostgresClient(s.logger),
	}
	s.serviceParams = serviceParams
	s.priceService = NewPriceService(serviceParams)
}

func (s *PriceServiceSuite) TestCreatePrice() {
	// Create a plan first so that the price can reference it
	plan := &plan.Plan{
		ID:          "plan-1",
		Name:        "Test Plan",
		Description: "A test plan",
		BaseModel:   types.GetDefaultBaseModel(s.ctx),
	}
	_ = s.planRepo.Create(s.ctx, plan)

	// Create a meter so that the USAGE price can reference it (meter validation requires it to exist)
	testMeter := &meter.Meter{
		ID:        "meter-1",
		Name:      "Test Meter",
		EventName: "api_call",
		Aggregation: meter.Aggregation{
			Type: types.AggregationCount,
		},
		BaseModel: types.GetDefaultBaseModel(s.ctx),
	}
	_ = s.meterRepo.CreateMeter(s.ctx, testMeter)

	amount := decimal.RequireFromString("100")
	req := dto.CreatePriceRequest{
		Amount:             &amount,
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           "plan-1",
		Type:               types.PRICE_TYPE_USAGE,
		MeterID:            "meter-1",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_TIERED,
		TierMode:           types.BILLING_TIER_SLAB,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		Description:        "Test Price",
		Metadata:           map[string]string{"key": "value"},
		Tiers: []dto.CreatePriceTier{
			{
				UpTo:       lo.ToPtr(uint64(10)),
				UnitAmount: decimal.RequireFromString("50"),
				FlatAmount: lo.ToPtr(decimal.RequireFromString("10")),
			},
			{
				UpTo:       lo.ToPtr(uint64(20)),
				UnitAmount: decimal.RequireFromString("40"),
				FlatAmount: lo.ToPtr(decimal.RequireFromString("5")),
			},
		},
	}

	resp, err := s.priceService.CreatePrice(s.ctx, req)
	s.NoError(err)
	s.NotNil(resp)

	s.NotNil(req.Amount)
	s.Equal(*req.Amount, resp.Price.Amount) // Compare decimal.Decimal

	// Normalize currency to lowercase for comparison
	s.Equal(strings.ToLower(req.Currency), resp.Price.Currency)
}

func (s *PriceServiceSuite) TestGetPrice() {
	// Create a price
	price := &price.Price{
		ID:         "price-1",
		Amount:     decimal.NewFromInt(100),
		Currency:   "usd",
		EntityType: types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:   "plan-1",
	}
	_ = s.priceRepo.Create(s.ctx, price)

	resp, err := s.priceService.GetPrice(s.ctx, "price-1")
	s.NoError(err)
	s.NotNil(resp)
	s.Equal(price.Amount, resp.Price.Amount)

	// Non-existent price
	resp, err = s.priceService.GetPrice(s.ctx, "nonexistent-id")
	s.Error(err)
	s.Nil(resp)
}

func (s *PriceServiceSuite) TestGetPriceHistory() {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t1, t2 := t0.AddDate(0, 1, 0), t0.AddDate(0, 2, 0)

	newPrice := func(id string, entityType types.PriceEntityType, entityID, parentID string, start time.Time, end *time.Time) *price.Price {
		return &price.Price{
			ID:            id,
			Amount:        decimal.NewFromInt(100),
			Currency:      "usd",
			EntityType:    entityType,
			EntityID:      entityID,
			ParentPriceID: parentID,
			StartDate:     lo.ToPtr(start),
			EndDate:       end,
			BaseModel:     types.GetDefaultBaseModel(s.ctx),
		}
	}

	// Created newest first so the result order comes from the sort, not insertion.
	for _, p := range []*price.Price{
		newPrice("p3", types.PRICE_ENTITY_TYPE_PLAN, "plan-1", "p1", t2, nil),
		newPrice("p2", types.PRICE_ENTITY_TYPE_PLAN, "plan-1", "p1", t1, lo.ToPtr(t2)),
		newPrice("p1", types.PRICE_ENTITY_TYPE_PLAN, "plan-1", "", t0, lo.ToPtr(t1)),
		newPrice("override", types.PRICE_ENTITY_TYPE_SUBSCRIPTION, "sub-1", "p1", t1, nil),
		newPrice("unrelated", types.PRICE_ENTITY_TYPE_PLAN, "plan-1", "", t0, nil),
	} {
		s.Require().NoError(s.priceRepo.Create(s.ctx, p))
	}

	tests := []struct {
		name    string
		id      string
		wantIDs []string
		wantErr bool
	}{
		{name: "from root", id: "p1", wantIDs: []string{"p1", "p2", "p3"}},
		{name: "from latest version", id: "p3", wantIDs: []string{"p1", "p2", "p3"}},
		{name: "never edited", id: "unrelated", wantIDs: []string{"unrelated"}},
		{name: "subscription override rejected", id: "override", wantErr: true},
		{name: "not found", id: "missing", wantErr: true},
		{name: "empty id", id: "", wantErr: true},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			resp, err := s.priceService.GetPriceHistory(s.ctx, tt.id)
			if tt.wantErr {
				s.Error(err)
				s.Nil(resp)
				return
			}
			s.Require().NoError(err)
			s.Equal(tt.wantIDs, lo.Map(resp.Items, func(r *dto.PriceResponse, _ int) string { return r.ID }))
		})
	}
}

func (s *PriceServiceSuite) TestGetPrices() {
	// Prepopulate the repository with prices associated with a plan_id
	_ = s.priceRepo.Create(s.ctx, &price.Price{
		ID:         "price-1",
		Amount:     decimal.NewFromInt(100),
		Currency:   "usd",
		EntityType: types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:   "plan-1",
		BaseModel:  types.GetDefaultBaseModel(s.ctx),
	})
	_ = s.priceRepo.Create(s.ctx, &price.Price{
		ID:         "price-2",
		Amount:     decimal.NewFromInt(200),
		Currency:   "usd",
		EntityType: types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:   "plan-1",
		BaseModel:  types.GetDefaultBaseModel(s.ctx),
	})

	// Retrieve all prices within limit
	priceFilter := types.NewPriceFilter()
	priceFilter.EntityType = lo.ToPtr(types.PRICE_ENTITY_TYPE_PLAN)
	priceFilter.QueryFilter.Offset = lo.ToPtr(0)
	priceFilter.QueryFilter.Limit = lo.ToPtr(10)
	resp, err := s.priceService.GetPrices(s.ctx, priceFilter)
	s.NoError(err)
	s.NotNil(resp)
	s.Equal(2, resp.Pagination.Total) // Ensure all prices are retrieved
	s.Len(resp.Items, 2)

	// Sort the response prices by ID
	sort.Slice(resp.Items, func(i, j int) bool {
		return resp.Items[i].ID < resp.Items[j].ID
	})

	s.Equal("price-1", resp.Items[0].ID)
	s.Equal("price-2", resp.Items[1].ID)

	// Retrieve with offset exceeding available records
	priceFilter.QueryFilter.Offset = lo.ToPtr(10)
	priceFilter.QueryFilter.Limit = lo.ToPtr(10)
	priceFilter.EntityType = lo.ToPtr(types.PRICE_ENTITY_TYPE_PLAN)
	resp, err = s.priceService.GetPrices(s.ctx, priceFilter)
	s.NoError(err)
	s.NotNil(resp)
	s.Equal(2, resp.Pagination.Total)
	s.Len(resp.Items, 0) // Ensure no prices are retrieved
}

// TestGetPrices_ExpandFeatures verifies that expand=features attaches each price's
// metered feature reporting unit (e.g. raw usage in "second" displayed as "minute"),
// resolved via the price's meter_id, and that it is absent when not requested.
func (s *PriceServiceSuite) TestGetPrices_ExpandFeatures() {
	testMeter := &meter.Meter{
		ID:        "meter-reporting",
		Name:      "Test Meter",
		EventName: "call",
		Aggregation: meter.Aggregation{
			Type: types.AggregationSum,
		},
		BaseModel: types.GetDefaultBaseModel(s.ctx),
	}
	_ = s.meterRepo.CreateMeter(s.ctx, testMeter)

	conversionRate := decimal.NewFromInt(60)
	_ = s.featureRepo.Create(s.ctx, &feature.Feature{
		ID:      "feature-reporting",
		Name:    "Call Minutes",
		Type:    types.FeatureTypeMetered,
		MeterID: "meter-reporting",
		ReportingUnit: &types.ReportingUnit{
			UnitSingular:   "minute",
			UnitPlural:     "minutes",
			ConversionRate: &conversionRate,
		},
		EnvironmentID: types.GetEnvironmentID(s.ctx),
		BaseModel:     types.GetDefaultBaseModel(s.ctx),
	})

	_ = s.priceRepo.Create(s.ctx, &price.Price{
		ID:         "price-reporting",
		Amount:     decimal.NewFromInt(1),
		Currency:   "usd",
		EntityType: types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:   "plan-reporting",
		MeterID:    "meter-reporting",
		BaseModel:  types.GetDefaultBaseModel(s.ctx),
	})

	// Without expand=features, reporting unit is not attached
	priceFilter := types.NewPriceFilter()
	priceFilter.EntityType = lo.ToPtr(types.PRICE_ENTITY_TYPE_PLAN)
	resp, err := s.priceService.GetPrices(s.ctx, priceFilter)
	s.NoError(err)
	s.Require().Len(resp.Items, 1)
	s.Nil(resp.Items[0].Feature)

	// With expand=features, reporting unit is attached from the meter's feature
	priceFilter.Expand = lo.ToPtr(string(types.ExpandFeatures))
	resp, err = s.priceService.GetPrices(s.ctx, priceFilter)
	s.NoError(err)
	s.Require().Len(resp.Items, 1)
	s.Require().NotNil(resp.Items[0].Feature)
	s.Require().NotNil(resp.Items[0].Feature.ReportingUnit)
	s.Equal("minute", resp.Items[0].Feature.ReportingUnit.UnitSingular)
	s.Equal("minutes", resp.Items[0].Feature.ReportingUnit.UnitPlural)
	s.True(conversionRate.Equal(*resp.Items[0].Feature.ReportingUnit.ConversionRate))
}

// meterRepoSpy records how GetPrices resolves meters.
type meterRepoSpy struct {
	meter.Repository
	listByIDsRequests [][]string
	listAllCalls      int
	countCalls        int
}

func (m *meterRepoSpy) ListByIDs(ctx context.Context, ids []string) ([]*meter.Meter, error) {
	m.listByIDsRequests = append(m.listByIDsRequests, ids)
	return m.Repository.ListByIDs(ctx, ids)
}

func (m *meterRepoSpy) ListAll(ctx context.Context, filter *types.MeterFilter) ([]*meter.Meter, error) {
	m.listAllCalls++
	return m.Repository.ListAll(ctx, filter)
}

func (m *meterRepoSpy) Count(ctx context.Context, filter *types.MeterFilter) (int, error) {
	m.countCalls++
	return m.Repository.Count(ctx, filter)
}

func (s *PriceServiceSuite) TestGetPrices_ExpandMeters_AttachesOnlyReferencedMeters() {
	for _, id := range []string{"meter-a", "meter-b", "meter-unused"} {
		s.Require().NoError(s.meterRepo.CreateMeter(s.ctx, &meter.Meter{
			ID:          id,
			Name:        id,
			EventName:   id,
			Aggregation: meter.Aggregation{Type: types.AggregationSum},
			BaseModel:   types.GetDefaultBaseModel(s.ctx),
		}))
	}

	prices := []*price.Price{
		{ID: "price-a", MeterID: "meter-a"},
		{ID: "price-b", MeterID: "meter-b"},
		{ID: "price-no-meter"},
	}
	for _, p := range prices {
		p.Amount = decimal.NewFromInt(1)
		p.Currency = "usd"
		p.EntityType = types.PRICE_ENTITY_TYPE_PLAN
		p.EntityID = "plan-expand-meters"
		p.BaseModel = types.GetDefaultBaseModel(s.ctx)
		s.Require().NoError(s.priceRepo.Create(s.ctx, p))
	}

	priceFilter := types.NewPriceFilter()
	priceFilter.EntityType = lo.ToPtr(types.PRICE_ENTITY_TYPE_PLAN)
	priceFilter.Expand = lo.ToPtr(string(types.ExpandMeters))

	spy := &meterRepoSpy{Repository: s.meterRepo}
	params := s.serviceParams
	params.MeterRepo = spy
	resp, err := NewPriceService(params).GetPrices(s.ctx, priceFilter)
	s.Require().NoError(err)

	s.Require().Len(spy.listByIDsRequests, 1)
	s.ElementsMatch([]string{"meter-a", "meter-b"}, spy.listByIDsRequests[0])
	s.Zero(spy.listAllCalls)
	s.Zero(spy.countCalls)

	meterByPrice := make(map[string]*dto.MeterResponse, len(resp.Items))
	for _, item := range resp.Items {
		meterByPrice[item.ID] = item.Meter
	}
	s.Require().Len(meterByPrice, 3)
	s.Require().NotNil(meterByPrice["price-a"])
	s.Equal("meter-a", meterByPrice["price-a"].ID)
	s.Require().NotNil(meterByPrice["price-b"])
	s.Equal("meter-b", meterByPrice["price-b"].ID)
	s.Nil(meterByPrice["price-no-meter"])
}

// TestGetPrices_ExpandFeatures_IgnoresDeletedFeature verifies that a deleted feature
// left pointing at a meter (meter_id has no DB uniqueness constraint) is not picked up
// over the live published feature on the same meter.
func (s *PriceServiceSuite) TestGetPrices_ExpandFeatures_IgnoresDeletedFeature() {
	testMeter := &meter.Meter{
		ID:        "meter-reporting-2",
		Name:      "Test Meter",
		EventName: "call",
		Aggregation: meter.Aggregation{
			Type: types.AggregationSum,
		},
		BaseModel: types.GetDefaultBaseModel(s.ctx),
	}
	_ = s.meterRepo.CreateMeter(s.ctx, testMeter)

	deletedConversionRate := decimal.NewFromInt(1)
	deletedBaseModel := types.GetDefaultBaseModel(s.ctx)
	deletedBaseModel.Status = types.StatusDeleted
	_ = s.featureRepo.Create(s.ctx, &feature.Feature{
		ID:      "feature-deleted",
		Name:    "Old Deleted Feature",
		Type:    types.FeatureTypeMetered,
		MeterID: "meter-reporting-2",
		ReportingUnit: &types.ReportingUnit{
			UnitSingular:   "wrong-unit",
			UnitPlural:     "wrong-units",
			ConversionRate: &deletedConversionRate,
		},
		EnvironmentID: types.GetEnvironmentID(s.ctx),
		BaseModel:     deletedBaseModel,
	})

	liveConversionRate := decimal.NewFromInt(60)
	_ = s.featureRepo.Create(s.ctx, &feature.Feature{
		ID:      "feature-live",
		Name:    "Live Feature",
		Type:    types.FeatureTypeMetered,
		MeterID: "meter-reporting-2",
		ReportingUnit: &types.ReportingUnit{
			UnitSingular:   "minute",
			UnitPlural:     "minutes",
			ConversionRate: &liveConversionRate,
		},
		EnvironmentID: types.GetEnvironmentID(s.ctx),
		BaseModel:     types.GetDefaultBaseModel(s.ctx),
	})

	_ = s.priceRepo.Create(s.ctx, &price.Price{
		ID:         "price-reporting-2",
		Amount:     decimal.NewFromInt(1),
		Currency:   "usd",
		EntityType: types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:   "plan-reporting-2",
		MeterID:    "meter-reporting-2",
		BaseModel:  types.GetDefaultBaseModel(s.ctx),
	})

	priceFilter := types.NewPriceFilter()
	priceFilter.EntityType = lo.ToPtr(types.PRICE_ENTITY_TYPE_PLAN)
	priceFilter.Expand = lo.ToPtr(string(types.ExpandFeatures))
	resp, err := s.priceService.GetPrices(s.ctx, priceFilter)
	s.NoError(err)
	s.Require().Len(resp.Items, 1)
	s.Require().NotNil(resp.Items[0].Feature)
	s.Require().NotNil(resp.Items[0].Feature.ReportingUnit)
	s.Equal("minute", resp.Items[0].Feature.ReportingUnit.UnitSingular)
	s.True(liveConversionRate.Equal(*resp.Items[0].Feature.ReportingUnit.ConversionRate))
}

// TestGetPrices_EmptyEntityIDsDoesNotSuppressResults is a regression test for the bug where
// an empty (non-nil) EntityIDs slice caused the ent query builder to emit
// "WHERE entity_id IN ()" which PostgreSQL evaluates as WHERE FALSE, silently
// returning zero rows regardless of any other filters (e.g. price_ids).
// Root fix: guard changed from `f.EntityIDs != nil` to `len(f.EntityIDs) > 0`
// in internal/repository/ent/price.go (applyEntityQueryOptions).
func (s *PriceServiceSuite) TestGetPrices_EmptyEntityIDsDoesNotSuppressResults() {
	_ = s.priceRepo.Create(s.ctx, &price.Price{
		ID:         "price-reg-1",
		Amount:     decimal.NewFromInt(100),
		Currency:   "usd",
		EntityType: types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:   "plan-1",
		BaseModel:  types.GetDefaultBaseModel(s.ctx),
	})
	_ = s.priceRepo.Create(s.ctx, &price.Price{
		ID:         "price-reg-2",
		Amount:     decimal.NewFromInt(200),
		Currency:   "usd",
		EntityType: types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:   "plan-2",
		BaseModel:  types.GetDefaultBaseModel(s.ctx),
	})

	tests := []struct {
		name      string
		filter    *types.PriceFilter
		wantTotal int
		wantIDs   []string
	}{
		{
			name: "price_ids only - baseline",
			filter: &types.PriceFilter{
				QueryFilter: types.NewDefaultQueryFilter(),
				PriceIDs:    []string{"price-reg-1"},
			},
			wantTotal: 1,
			wantIDs:   []string{"price-reg-1"},
		},
		{
			name: "price_ids with empty entity_ids (the regression case - was WHERE FALSE)",
			filter: &types.PriceFilter{
				QueryFilter: types.NewDefaultQueryFilter(),
				PriceIDs:    []string{"price-reg-1"},
				EntityIDs:   []string{}, // explicitly empty, non-nil - the actual bug trigger
			},
			wantTotal: 1,
			wantIDs:   []string{"price-reg-1"},
		},
		{
			name: "price_ids with matching entity_ids - both filters satisfied",
			filter: &types.PriceFilter{
				QueryFilter: types.NewDefaultQueryFilter(),
				PriceIDs:    []string{"price-reg-1"},
				EntityIDs:   []string{"plan-1"},
			},
			wantTotal: 1,
			wantIDs:   []string{"price-reg-1"},
		},
		{
			name: "price_ids with non-matching entity_ids - AND produces empty result",
			filter: &types.PriceFilter{
				QueryFilter: types.NewDefaultQueryFilter(),
				PriceIDs:    []string{"price-reg-1"},
				EntityIDs:   []string{"plan-2"}, // price-reg-1 belongs to plan-1, not plan-2
			},
			wantTotal: 0,
			wantIDs:   []string{},
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			resp, err := s.priceService.GetPrices(s.ctx, tt.filter)
			s.NoError(err)
			s.NotNil(resp)
			s.Equal(tt.wantTotal, resp.Pagination.Total, "unexpected total count")
			s.Len(resp.Items, len(tt.wantIDs), "unexpected items count")
			if len(tt.wantIDs) > 0 {
				gotIDs := make([]string, len(resp.Items))
				for i, item := range resp.Items {
					gotIDs[i] = item.ID
				}
				s.ElementsMatch(tt.wantIDs, gotIDs)
			}
		})
	}
}

func (s *PriceServiceSuite) TestUpdatePrice() {
	// Create a price
	price := &price.Price{
		ID:         "price-1",
		Amount:     decimal.NewFromInt(100),
		Currency:   "usd",
		EntityType: types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:   "plan-1",
	}
	_ = s.priceRepo.Create(s.ctx, price)

	req := dto.UpdatePriceRequest{
		Description: "Updated Description",
		Metadata:    map[string]string{"updated": "true"},
	}

	resp, err := s.priceService.UpdatePrice(s.ctx, "price-1", req)
	s.NoError(err)
	s.NotNil(resp)
	s.Equal(req.Description, resp.Price.Description)
	s.Equal(req.Metadata, map[string]string(resp.Price.Metadata)) // Convert Metadata for comparison
}

func (s *PriceServiceSuite) TestUpdatePrice_ProductChangedEvent() {
	s.Require().NoError(s.productRepo.Create(s.ctx, product.NewBuilder(nil).
		WithID("prod-1").
		WithName("Product 1").
		WithLookupKey("prod-1").
		WithStatus(types.StatusPublished).
		Build()))

	s.Require().NoError(s.priceRepo.Create(s.ctx, &price.Price{
		ID:            "price-assign",
		Amount:        decimal.NewFromInt(100),
		Currency:      "usd",
		EntityType:    types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:      "plan-1",
		PriceUnitType: types.PRICE_UNIT_TYPE_FIAT,
		BaseModel:     types.GetDefaultBaseModel(s.ctx),
	}))

	_, err := s.priceService.UpdatePrice(s.ctx, "price-assign", dto.UpdatePriceRequest{Description: "no product"})
	s.Require().NoError(err)
	s.Empty(s.webhookPublisher.Events())

	_, err = s.priceService.UpdatePrice(s.ctx, "price-assign", dto.UpdatePriceRequest{ProductID: "prod-1"})
	s.Require().NoError(err)
	emitted := s.webhookPublisher.Events()
	s.Require().Len(emitted, 1)
	s.Equal(types.WebhookEventPriceProductChanged, emitted[0].EventName)
	s.Equal(types.SystemEntityTypePrice, emitted[0].EntityType)
	s.Equal("price-assign", emitted[0].EntityID)
	var payload webhookDto.InternalPriceProductChangedEvent
	s.Require().NoError(json.Unmarshal(emitted[0].Payload, &payload))
	s.Equal(webhookDto.InternalPriceProductChangedEvent{
		PriceID:    "price-assign",
		EntityType: types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:   "plan-1",
		ProductID:  "prod-1",
	}, payload)

	s.webhookPublisher.Reset()
	_, err = s.priceService.UpdatePrice(s.ctx, "price-assign", dto.UpdatePriceRequest{ProductID: "prod-1"})
	s.Require().NoError(err)
	s.Empty(s.webhookPublisher.Events())

	_, err = s.priceService.UpdatePrice(s.ctx, "price-assign", dto.UpdatePriceRequest{Description: "after assign"})
	s.Require().NoError(err)
	s.Empty(s.webhookPublisher.Events())
}

func (s *PriceServiceSuite) TestCreatePrice_Product() {
	for _, id := range []string{"prod-feature", "prod-sent"} {
		s.Require().NoError(s.productRepo.Create(s.ctx, product.NewBuilder(nil).
			WithID(id).WithName(id).WithLookupKey(id).WithStatus(types.StatusPublished).Build()))
	}
	s.Require().NoError(s.planRepo.Create(s.ctx, &plan.Plan{ID: "plan-1", Name: "Plan", BaseModel: types.GetDefaultBaseModel(s.ctx)}))
	for meterID, featureProductID := range map[string]string{"meter-with-product": "prod-feature", "meter-without-product": ""} {
		s.Require().NoError(s.meterRepo.CreateMeter(s.ctx, &meter.Meter{
			ID:          meterID,
			Name:        meterID,
			EventName:   meterID,
			Aggregation: meter.Aggregation{Type: types.AggregationCount},
			BaseModel:   types.GetDefaultBaseModel(s.ctx),
		}))
		s.Require().NoError(s.featureRepo.Create(s.ctx, &feature.Feature{
			ID:        "feature-" + meterID,
			Name:      meterID,
			LookupKey: meterID,
			Type:      types.FeatureTypeMetered,
			MeterID:   meterID,
			ProductID: featureProductID,
			BaseModel: types.GetDefaultBaseModel(s.ctx),
		}))
	}

	tests := []struct {
		name          string
		priceType     types.PriceType
		meterID       string
		productID     string
		parentPriceID string
		want          string
		wantErr       bool
	}{
		{name: "usage price with none sent takes its feature's product", priceType: types.PRICE_TYPE_USAGE, meterID: "meter-with-product", want: "prod-feature"},
		{name: "usage price keeps the product sent", priceType: types.PRICE_TYPE_USAGE, meterID: "meter-with-product", productID: "prod-sent", want: "prod-sent"},
		{name: "usage price on a feature without a product has none", priceType: types.PRICE_TYPE_USAGE, meterID: "meter-without-product"},
		{name: "version or override of an unassigned usage price stays unassigned", priceType: types.PRICE_TYPE_USAGE, meterID: "meter-with-product", parentPriceID: "price-parent"},
		{name: "version or override keeps its parent's product", priceType: types.PRICE_TYPE_USAGE, meterID: "meter-with-product", parentPriceID: "price-parent", productID: "prod-sent", want: "prod-sent"},
		{name: "fixed price with none sent has none", priceType: types.PRICE_TYPE_FIXED},
		{name: "unknown product is a 400", priceType: types.PRICE_TYPE_FIXED, productID: "prod-missing", wantErr: true},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			req := dto.CreatePriceRequest{
				Amount:             lo.ToPtr(decimal.NewFromInt(10)),
				Currency:           "usd",
				EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
				EntityID:           "plan-1",
				Type:               tt.priceType,
				MeterID:            tt.meterID,
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingModel:       types.BILLING_MODEL_FLAT_FEE,
				InvoiceCadence:     types.InvoiceCadenceArrear,
				ProductID:          tt.productID,
				ParentPriceID:      tt.parentPriceID,
			}
			resp, err := s.priceService.CreatePrice(s.ctx, req)
			if tt.wantErr {
				s.True(ierr.IsValidation(err))
				s.Contains(err.Error(), "product not found")
				return
			}
			s.Require().NoError(err)

			stored, err := s.priceRepo.Get(s.ctx, resp.ID)
			s.Require().NoError(err)
			s.Equal(tt.want, stored.ProductID)
		})
	}

	s.Run("a new version of an unassigned usage price stays unassigned", func() {
		priceStart := time.Now().UTC().AddDate(0, 0, -5)
		effectiveFrom := time.Now().UTC().AddDate(0, 0, -3)
		s.Require().NoError(s.priceRepo.Create(s.ctx, &price.Price{
			ID:                 "price-unassigned",
			Amount:             decimal.NewFromInt(100),
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           "plan-1",
			StartDate:          &priceStart,
			Type:               types.PRICE_TYPE_USAGE,
			MeterID:            "meter-with-product",
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:     types.InvoiceCadenceArrear,
			PriceUnitType:      types.PRICE_UNIT_TYPE_FIAT,
			BaseModel:          types.GetDefaultBaseModel(s.ctx),
		}))

		resp, err := s.priceService.UpdatePrice(s.ctx, "price-unassigned", dto.UpdatePriceRequest{
			Amount:        lo.ToPtr(decimal.NewFromInt(250)),
			EffectiveFrom: &effectiveFrom,
		})
		s.Require().NoError(err)
		s.NotEqual("price-unassigned", resp.ID)
		s.Equal("price-unassigned", resp.ParentPriceID)
		s.Empty(resp.ProductID)
	})
}

func (s *PriceServiceSuite) TestUpdatePrice_EffectiveDateValidation() {
	s.Run("EffectiveFrom_before_price_start_date_returns_error", func() {
		priceStart := time.Now().UTC().AddDate(0, 0, -2)           // 2 days ago
		effectiveBeforeStart := time.Now().UTC().AddDate(0, 0, -3) // 3 days ago
		p := &price.Price{
			ID:         "price-eff-before-start",
			Amount:     decimal.NewFromInt(100),
			Currency:   "usd",
			EntityType: types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:   "plan-1",
			StartDate:  &priceStart,
		}
		_ = s.priceRepo.Create(s.ctx, p)

		newAmount := decimal.NewFromInt(200)
		req := dto.UpdatePriceRequest{
			Amount:        &newAmount,
			EffectiveFrom: &effectiveBeforeStart,
		}

		_, err := s.priceService.UpdatePrice(s.ctx, p.ID, req)
		s.Error(err)
		s.Contains(err.Error(), "effective date must be on or after price start date")

		updated, _ := s.priceRepo.Get(s.ctx, p.ID)
		s.NotNil(updated)
		s.Nil(updated.EndDate)
		s.True(updated.Amount.Equal(decimal.NewFromInt(100)))
	})

	s.Run("EffectiveFrom_on_or_after_start_date_backdated_succeeds", func() {
		priceStart := time.Now().UTC().AddDate(0, 0, -5)    // 5 days ago
		effectiveFrom := time.Now().UTC().AddDate(0, 0, -3) // 3 days ago (>= priceStart)
		p := &price.Price{
			ID:                 "price-eff-backdated-ok",
			Amount:             decimal.NewFromInt(100),
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           "plan-1",
			StartDate:          &priceStart,
			Type:               types.PRICE_TYPE_FIXED,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:     types.InvoiceCadenceAdvance,
		}
		_ = s.priceRepo.Create(s.ctx, p)
		oldID := p.ID

		newAmount := decimal.NewFromInt(250)
		req := dto.UpdatePriceRequest{
			Amount:        &newAmount,
			EffectiveFrom: &effectiveFrom,
		}

		resp, err := s.priceService.UpdatePrice(s.ctx, p.ID, req)
		s.NoError(err)
		s.NotNil(resp)
		s.NotEqual(oldID, resp.Price.ID)
		s.True(resp.Price.Amount.Equal(decimal.NewFromInt(250)))
		s.NotNil(resp.Price.StartDate)
		s.Equal(effectiveFrom.Unix(), resp.Price.StartDate.Unix())

		oldPrice, _ := s.priceRepo.Get(s.ctx, oldID)
		s.NotNil(oldPrice.EndDate)
		s.Equal(effectiveFrom.Unix(), oldPrice.EndDate.Unix())
	})

	s.Run("EffectiveFrom_without_critical_field_returns_error", func() {
		p := &price.Price{
			ID:         "price-eff-no-critical",
			Amount:     decimal.NewFromInt(100),
			Currency:   "usd",
			EntityType: types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:   "plan-1",
		}
		_ = s.priceRepo.Create(s.ctx, p)

		effectiveFrom := time.Now().UTC().AddDate(0, 0, 1)
		req := dto.UpdatePriceRequest{
			EffectiveFrom: &effectiveFrom,
		}

		_, err := s.priceService.UpdatePrice(s.ctx, p.ID, req)
		s.Error(err)
		s.Contains(err.Error(), "effective_from requires at least one critical field")
	})

	s.Run("critical_field_without_EffectiveFrom_terminates_at_now", func() {
		p := &price.Price{
			ID:                 "price-critical-no-eff",
			Amount:             decimal.NewFromInt(100),
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           "plan-1",
			Type:               types.PRICE_TYPE_FIXED,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:     types.InvoiceCadenceAdvance,
		}
		_ = s.priceRepo.Create(s.ctx, p)
		oldID := p.ID

		newAmount := decimal.NewFromInt(300)
		req := dto.UpdatePriceRequest{
			Amount: &newAmount,
		}

		before := time.Now().UTC()
		resp, err := s.priceService.UpdatePrice(s.ctx, p.ID, req)
		after := time.Now().UTC()
		s.NoError(err)
		s.NotNil(resp)
		s.NotEqual(oldID, resp.Price.ID)
		s.True(resp.Price.Amount.Equal(decimal.NewFromInt(300)))

		oldPrice, _ := s.priceRepo.Get(s.ctx, oldID)
		s.NotNil(oldPrice.EndDate)
		s.True(oldPrice.EndDate.Unix() >= before.Unix() && oldPrice.EndDate.Unix() <= after.Unix()+1)
	})
}

func (s *PriceServiceSuite) TestDeletePrice() {
	// Create a price
	price := &price.Price{ID: "price-1", Amount: decimal.NewFromInt(100), Currency: "usd"}
	_ = s.priceRepo.Create(s.ctx, price)

	req := dto.DeletePriceRequest{
		EndDate: lo.ToPtr(time.Now().UTC().AddDate(0, 0, 1)),
	}

	err := s.priceService.DeletePrice(s.ctx, "price-1", req)
	s.NoError(err)

	// Ensure the price still exists but has an end date set
	updatedPrice, err := s.priceRepo.Get(s.ctx, "price-1")
	s.NoError(err)
	s.NotNil(updatedPrice.EndDate)
	s.Equal(req.EndDate.Unix(), updatedPrice.EndDate.Unix())
}

func (s *PriceServiceSuite) TestCalculateCostWithBreakup_FlatFee() {
	price := &price.Price{
		ID:           "price-1",
		Amount:       decimal.NewFromInt(100),
		Currency:     "usd",
		BillingModel: types.BILLING_MODEL_FLAT_FEE,
	}

	quantity := decimal.NewFromInt(5)
	result := s.priceService.CalculateCostWithBreakup(s.ctx, price, quantity, false)

	s.Equal(decimal.NewFromInt(500).Equal(result.FinalCost), true, "Final cost is %v", result.FinalCost)
	s.Equal(decimal.NewFromInt(100).Equal(result.EffectiveUnitCost), true)
	s.Equal(decimal.NewFromInt(100).Equal(result.TierUnitAmount), true)
	s.Equal(-1, result.SelectedTierIndex)
}

func (s *PriceServiceSuite) TestCalculateCostWithBreakup_Package() {
	price := &price.Price{
		ID:           "price-2",
		Amount:       decimal.NewFromInt(50),
		Currency:     "usd",
		BillingModel: types.BILLING_MODEL_PACKAGE,
		TransformQuantity: price.JSONBTransformQuantity{
			DivideBy: 10,
			Round:    types.ROUND_UP,
		},
	}

	quantity := decimal.NewFromInt(25)
	result := s.priceService.CalculateCostWithBreakup(s.ctx, price, quantity, false)

	s.Equal(decimal.NewFromInt(150).Equal(result.FinalCost), true) // 25/10 = 2.5, rounded up to 3, 3*50 = 150

	// Effective unit cost should be final cost divided by actual quantity (150/25 = 6)
	expectedUnitCost := decimal.NewFromInt(150).Div(decimal.NewFromInt(25))
	s.Equal(expectedUnitCost.Equal(result.EffectiveUnitCost), true,
		"Expected effective unit cost %s but got %s",
		expectedUnitCost.String(),
		result.EffectiveUnitCost.String())

	// Tier unit amount should be package price divided by package size (50/10 = 5)
	expectedTierAmount := decimal.NewFromInt(50).Div(decimal.NewFromInt(10))
	s.Equal(expectedTierAmount.Equal(result.TierUnitAmount), true,
		"Expected tier unit amount %s but got %s",
		expectedTierAmount.String(),
		result.TierUnitAmount.String())

	s.Equal(-1, result.SelectedTierIndex)
}

func (s *PriceServiceSuite) TestCalculateCostWithBreakup_TieredVolume() {
	upTo10 := uint64(10)
	upTo20 := uint64(20)
	price := &price.Price{
		ID:           "price-3",
		Amount:       decimal.NewFromInt(100),
		Currency:     "usd",
		BillingModel: types.BILLING_MODEL_TIERED,
		TierMode:     types.BILLING_TIER_VOLUME,
		Tiers: []price.PriceTier{
			{
				UpTo:       &upTo10,
				UnitAmount: decimal.NewFromInt(50),
			},
			{
				UpTo:       &upTo20,
				UnitAmount: decimal.NewFromInt(40),
			},
			{
				UnitAmount: decimal.NewFromInt(30),
			},
		},
	}

	// Test within first tier
	quantity := decimal.NewFromInt(5)
	result := s.priceService.CalculateCostWithBreakup(s.ctx, price, quantity, false)
	s.Equal(decimal.NewFromInt(250).Equal(result.FinalCost), true) // 5 * 50 = 250
	s.Equal(decimal.NewFromInt(50).Equal(result.EffectiveUnitCost), true)
	s.Equal(decimal.NewFromInt(50).Equal(result.TierUnitAmount), true)
	s.Equal(0, result.SelectedTierIndex)

	// Test within second tier
	quantity = decimal.NewFromInt(15)
	result = s.priceService.CalculateCostWithBreakup(s.ctx, price, quantity, false)
	s.Equal(decimal.NewFromInt(600).Equal(result.FinalCost), true) // 15 * 40 = 600
	s.Equal(decimal.NewFromInt(40).Equal(result.EffectiveUnitCost), true)
	s.Equal(decimal.NewFromInt(40).Equal(result.TierUnitAmount), true)
	s.Equal(1, result.SelectedTierIndex)

	// Test within third tier (unlimited)
	quantity = decimal.NewFromInt(25)
	result = s.priceService.CalculateCostWithBreakup(s.ctx, price, quantity, false)
	s.Equal(decimal.NewFromInt(750).Equal(result.FinalCost), true) // 25 * 30 = 750
	s.Equal(decimal.NewFromInt(30).Equal(result.EffectiveUnitCost), true)
	s.Equal(decimal.NewFromInt(30).Equal(result.TierUnitAmount), true)
	s.Equal(2, result.SelectedTierIndex)
}

func (s *PriceServiceSuite) TestCalculateCostWithBreakup_TieredSlab() {
	upTo10 := uint64(10)
	upTo20 := uint64(20)
	price := &price.Price{
		ID:           "price-4",
		Amount:       decimal.NewFromInt(100),
		Currency:     "usd",
		BillingModel: types.BILLING_MODEL_TIERED,
		TierMode:     types.BILLING_TIER_SLAB,
		Tiers: []price.PriceTier{
			{
				UpTo:       &upTo10,
				UnitAmount: decimal.NewFromInt(50),
			},
			{
				UpTo:       &upTo20,
				UnitAmount: decimal.NewFromInt(40),
			},
			{
				UnitAmount: decimal.NewFromInt(30),
			},
		},
	}

	// Test within first tier
	quantity := decimal.NewFromInt(5)
	result := s.priceService.CalculateCostWithBreakup(s.ctx, price, quantity, false)
	s.Equal(decimal.NewFromInt(250).Equal(result.FinalCost), true) // 5 * 50 = 250
	s.Equal(decimal.NewFromInt(50).Equal(result.TierUnitAmount), true)
	s.Equal(0, result.SelectedTierIndex)

	// Test spanning first and second tiers
	quantity = decimal.NewFromInt(15)
	result = s.priceService.CalculateCostWithBreakup(s.ctx, price, quantity, false)

	// The implementation calculates: (10 * 50) + (5 * 40) = 500 + 200 = 700
	expectedFinalCost := decimal.NewFromInt(700)
	s.Equal(expectedFinalCost.Equal(result.FinalCost), true)

	expectedUnitCost := decimal.NewFromInt(700).Div(decimal.NewFromInt(15)) // 700/15
	s.Equal(expectedUnitCost.Equal(result.EffectiveUnitCost), true)
	s.Equal(decimal.NewFromInt(40).Equal(result.TierUnitAmount), true)
	s.Equal(1, result.SelectedTierIndex)

	// Test spanning all three tiers
	quantity = decimal.NewFromInt(25)
	result = s.priceService.CalculateCostWithBreakup(s.ctx, price, quantity, false)

	// Corrected calculation:
	// (10 * 50) = 500 (first tier: 0-10)
	// (10 * 40) = 400 (second tier: 10-20)
	// (5 * 30) = 150 (third tier: 20+)
	// Total: 500 + 400 + 150 = 1050
	expectedFinalCost = decimal.NewFromInt(1050)
	s.Equal(expectedFinalCost.Equal(result.FinalCost), true)

	expectedUnitCost = decimal.NewFromInt(1050).Div(decimal.NewFromInt(25)) // 1050/25
	s.Equal(expectedUnitCost.Equal(result.EffectiveUnitCost), true)
	s.Equal(decimal.NewFromInt(30).Equal(result.TierUnitAmount), true) // Third tier is the last one used
	s.Equal(2, result.SelectedTierIndex)                               // Index 2 (third tier)
}

func (s *PriceServiceSuite) TestCalculateCostWithBreakup_ZeroQuantity() {
	price := &price.Price{
		ID:           "price-5",
		Amount:       decimal.NewFromInt(100),
		Currency:     "usd",
		BillingModel: types.BILLING_MODEL_FLAT_FEE,
	}

	quantity := decimal.Zero
	result := s.priceService.CalculateCostWithBreakup(s.ctx, price, quantity, false)

	s.Equal(decimal.Zero, result.FinalCost)
	s.Equal(decimal.Zero, result.EffectiveUnitCost)
	s.Equal(decimal.Zero, result.TierUnitAmount)
	s.Equal(-1, result.SelectedTierIndex)
}

func (s *PriceServiceSuite) TestCalculateCostWithBreakup_PackageScenarios() {
	// Tests the main package pricing scenarios
	// Base case: 100 units for $1.00 package
	// Test cases include:
	// 2 units → $1.00 (1 package)
	// 100 units → $1.00 (1 package, exact)
	// 150 units → $2.00 (2 packages)
	// 300 units → $3.00 (3 packages)
	// 0 units → $0.00 (edge case)
	// 99 units → $1.00 (partial package)
	// 101 units → $2.00 (just over one package)

	// Define a standard package price: 100 units for $1.00
	price := &price.Price{
		ID:           "price-package",
		Amount:       decimal.NewFromInt(1), // $1.00 per package
		Currency:     "usd",
		BillingModel: types.BILLING_MODEL_PACKAGE,
		TransformQuantity: price.JSONBTransformQuantity{
			DivideBy: 100,            // Package size of 100 units
			Round:    types.ROUND_UP, // Always round up to next package
		},
	}

	// Test cases
	testCases := []struct {
		name          string
		quantity      decimal.Decimal
		expectedCost  decimal.Decimal
		expectedUnits int64
	}{
		{
			name:          "Small quantity (2 units) should charge one full package",
			quantity:      decimal.NewFromInt(2),
			expectedCost:  decimal.NewFromInt(1), // $1.00 (1 package)
			expectedUnits: 1,
		},
		{
			name:          "Quantity at package boundary (100 units) should charge one package",
			quantity:      decimal.NewFromInt(100),
			expectedCost:  decimal.NewFromInt(1), // $1.00 (1 package)
			expectedUnits: 1,
		},
		{
			name:          "Mid-range quantity (150 units) should charge two packages",
			quantity:      decimal.NewFromInt(150),
			expectedCost:  decimal.NewFromInt(2), // $2.00 (2 packages)
			expectedUnits: 2,
		},
		{
			name:          "Large quantity (300 units) should charge three packages",
			quantity:      decimal.NewFromInt(300),
			expectedCost:  decimal.NewFromInt(3), // $3.00 (3 packages)
			expectedUnits: 3,
		},
		{
			name:          "Zero quantity should result in zero cost",
			quantity:      decimal.Zero,
			expectedCost:  decimal.Zero,
			expectedUnits: 0,
		},
		{
			name:          "Partial package (99 units) should charge one full package",
			quantity:      decimal.NewFromInt(99),
			expectedCost:  decimal.NewFromInt(1), // $1.00 (1 package)
			expectedUnits: 1,
		},
		{
			name:          "Just over one package (101 units) should charge two packages",
			quantity:      decimal.NewFromInt(101),
			expectedCost:  decimal.NewFromInt(2), // $2.00 (2 packages)
			expectedUnits: 2,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			result := s.priceService.CalculateCostWithBreakup(s.ctx, price, tc.quantity, false)

			// Verify final cost
			s.True(tc.expectedCost.Equal(result.FinalCost),
				"Expected cost %s but got %s for quantity %s",
				tc.expectedCost.String(),
				result.FinalCost.String(),
				tc.quantity.String())

			// Verify effective unit cost (if quantity is not zero)
			if !tc.quantity.IsZero() {
				expectedUnitCost := tc.expectedCost.Div(tc.quantity)
				s.True(expectedUnitCost.Equal(result.EffectiveUnitCost),
					"Expected unit cost %s but got %s for quantity %s",
					expectedUnitCost.String(),
					result.EffectiveUnitCost.String(),
					tc.quantity.String())
			}

			// Verify tier unit amount (should be price per unit in a full package)
			expectedTierUnitAmount := decimal.NewFromInt(1).Div(decimal.NewFromInt(100))
			s.True(expectedTierUnitAmount.Equal(result.TierUnitAmount),
				"Expected tier unit amount %s but got %s",
				expectedTierUnitAmount.String(),
				result.TierUnitAmount.String())
		})
	}
}

func (s *PriceServiceSuite) TestCalculateCostWithBreakup_PackageRoundingModes() {
	basePrice := &price.Price{
		ID:           "price-package-rounding",
		Amount:       decimal.NewFromInt(1), // $1.00 per package
		Currency:     "usd",
		BillingModel: types.BILLING_MODEL_PACKAGE,
		TransformQuantity: price.JSONBTransformQuantity{
			DivideBy: 100, // Package size of 100 units
		},
	}

	testCases := []struct {
		name         string
		roundingMode types.RoundType
		quantity     decimal.Decimal
		expectedCost decimal.Decimal
	}{
		{
			name:         "Round up mode with partial package",
			roundingMode: types.ROUND_UP,
			quantity:     decimal.NewFromInt(50),
			expectedCost: decimal.NewFromInt(1), // Rounds up to 1 package
		},
		{
			name:         "Round down mode with partial package",
			roundingMode: types.ROUND_DOWN,
			quantity:     decimal.NewFromInt(50),
			expectedCost: decimal.Zero, // Rounds down to 0 packages
		},
		{
			name:         "Round up mode with multiple packages",
			roundingMode: types.ROUND_UP,
			quantity:     decimal.NewFromInt(250),
			expectedCost: decimal.NewFromInt(3), // Rounds up to 3 packages
		},
		{
			name:         "Round down mode with multiple packages",
			roundingMode: types.ROUND_DOWN,
			quantity:     decimal.NewFromInt(250),
			expectedCost: decimal.NewFromInt(2), // Rounds down to 2 packages
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			// Create a copy of base price with specific rounding mode
			testPrice := *basePrice
			testPrice.TransformQuantity.Round = tc.roundingMode

			result := s.priceService.CalculateCostWithBreakup(s.ctx, &testPrice, tc.quantity, false)

			s.True(tc.expectedCost.Equal(result.FinalCost),
				"Expected cost %s but got %s for quantity %s with %s rounding",
				tc.expectedCost.String(),
				result.FinalCost.String(),
				tc.quantity.String(),
				tc.roundingMode)
		})
	}
}

func (s *PriceServiceSuite) TestCalculateBucketedCost_FlatFee() {
	price := &price.Price{
		ID:           "price-bucketed-flat",
		Amount:       decimal.NewFromFloat(0.10), // $0.10 per unit
		Currency:     "usd",
		BillingModel: types.BILLING_MODEL_FLAT_FEE,
	}

	// Test with multiple bucket values representing max values per time bucket
	bucketedValues := []decimal.Decimal{
		decimal.NewFromInt(9),  // Bucket 1: max(2,5,6,9) = 9
		decimal.NewFromInt(10), // Bucket 2: max(10) = 10
	}

	result := s.priceService.CalculateBucketedCost(s.ctx, price, bucketedValues)

	// Expected: (9 * 0.10) + (10 * 0.10) = 0.90 + 1.00 = 1.90
	expected := decimal.NewFromFloat(1.9)
	s.True(expected.Equal(result),
		"Expected cost %s but got %s for bucketed values %v",
		expected.String(), result.String(), bucketedValues)
}

func (s *PriceServiceSuite) TestCalculateBucketedCost_Package() {
	price := &price.Price{
		ID:           "price-bucketed-package",
		Amount:       decimal.NewFromInt(1), // $1 per package
		Currency:     "usd",
		BillingModel: types.BILLING_MODEL_PACKAGE,
		TransformQuantity: price.JSONBTransformQuantity{
			DivideBy: 10,             // 10 units per package
			Round:    types.ROUND_UP, // Round up
		},
	}

	// Test with bucket values that require different package allocations
	bucketedValues := []decimal.Decimal{
		decimal.NewFromInt(9),  // Bucket 1: max(2,5,6,9) = 9 → ceil(9/10) = 1 package
		decimal.NewFromInt(10), // Bucket 2: max(10) = 10 → ceil(10/10) = 1 package
	}

	result := s.priceService.CalculateBucketedCost(s.ctx, price, bucketedValues)

	// Expected: 1 package + 1 package = $2
	expected := decimal.NewFromInt(2)
	s.True(expected.Equal(result),
		"Expected cost %s but got %s for bucketed values %v",
		expected.String(), result.String(), bucketedValues)
}

func (s *PriceServiceSuite) TestCalculateBucketedCost_TieredSlab() {
	upTo10 := uint64(10)
	upTo20 := uint64(20)
	price := &price.Price{
		ID:           "price-bucketed-tiered-slab",
		Amount:       decimal.Zero,
		Currency:     "usd",
		BillingModel: types.BILLING_MODEL_TIERED,
		TierMode:     types.BILLING_TIER_SLAB,
		Tiers: []price.PriceTier{
			{UpTo: &upTo10, UnitAmount: decimal.NewFromFloat(0.10), FlatAmount: lo.ToPtr(decimal.NewFromInt(1))},
			{UpTo: &upTo20, UnitAmount: decimal.NewFromFloat(0.05)}, // 11-20: $0.05/unit
			{UpTo: nil, UnitAmount: decimal.NewFromFloat(0.02)},     // 21+: $0.02/unit
		},
	}

	// Test with bucket values that span different tiers
	bucketedValues := []decimal.Decimal{
		decimal.NewFromInt(9),
		decimal.NewFromInt(15),
		decimal.Zero,
	}

	result := s.priceService.CalculateBucketedCost(s.ctx, price, bucketedValues)

	// (0.90+1) + (1.00+1+0.25) + 0
	expected := decimal.NewFromFloat(4.15)
	s.True(expected.Equal(result),
		"Expected cost %s but got %s for bucketed values %v",
		expected.String(), result.String(), bucketedValues)
}

func (s *PriceServiceSuite) TestCalculateBucketedCost_TieredVolume() {
	upTo10 := uint64(10)
	upTo20 := uint64(20)
	price := &price.Price{
		ID:           "price-bucketed-tiered-volume",
		Amount:       decimal.Zero,
		Currency:     "usd",
		BillingModel: types.BILLING_MODEL_TIERED,
		TierMode:     types.BILLING_TIER_VOLUME,
		Tiers: []price.PriceTier{
			{UpTo: &upTo10, UnitAmount: decimal.NewFromFloat(0.10), FlatAmount: lo.ToPtr(decimal.NewFromInt(1))},
			{UpTo: &upTo20, UnitAmount: decimal.NewFromFloat(0.05)}, // 11-20: $0.05/unit
			{UpTo: nil, UnitAmount: decimal.NewFromFloat(0.02)},     // 21+: $0.02/unit
		},
	}

	// Test with bucket values that fall into different volume tiers
	bucketedValues := []decimal.Decimal{
		decimal.NewFromInt(9),
		decimal.NewFromInt(15),
		decimal.Zero,
	}

	result := s.priceService.CalculateBucketedCost(s.ctx, price, bucketedValues)

	// (0.90+1) + 0.75 + 0
	expected := decimal.NewFromFloat(2.65)
	s.True(expected.Equal(result),
		"Expected cost %s but got %s for bucketed values %v",
		expected.String(), result.String(), bucketedValues)
}

func (s *PriceServiceSuite) TestCalculateBucketedCost_EmptyBuckets() {
	price := &price.Price{
		ID:           "price-bucketed-empty",
		Amount:       decimal.NewFromFloat(0.10),
		Currency:     "usd",
		BillingModel: types.BILLING_MODEL_FLAT_FEE,
	}

	// Test with empty bucket array
	bucketedValues := []decimal.Decimal{}

	result := s.priceService.CalculateBucketedCost(s.ctx, price, bucketedValues)

	// Expected: $0.00 (no buckets to process)
	expected := decimal.Zero
	s.True(expected.Equal(result),
		"Expected cost %s but got %s for empty bucketed values",
		expected.String(), result.String())
}

func (s *PriceServiceSuite) TestCalculateBucketedCost_ZeroValues() {
	price := &price.Price{
		ID:           "price-bucketed-zero",
		Amount:       decimal.NewFromFloat(0.10),
		Currency:     "usd",
		BillingModel: types.BILLING_MODEL_FLAT_FEE,
	}

	// Test with zero values in buckets
	bucketedValues := []decimal.Decimal{
		decimal.Zero,          // Bucket 1: no usage
		decimal.NewFromInt(5), // Bucket 2: max = 5
		decimal.Zero,          // Bucket 3: no usage
	}

	result := s.priceService.CalculateBucketedCost(s.ctx, price, bucketedValues)

	// Expected: (0 * 0.10) + (5 * 0.10) + (0 * 0.10) = $0.50
	expected := decimal.NewFromFloat(0.50)
	s.True(expected.Equal(result),
		"Expected cost %s but got %s for bucketed values with zeros %v",
		expected.String(), result.String(), bucketedValues)
}

func (s *PriceServiceSuite) TestCalculateBucketedCost_ComplexScenario() {
	// Test a complex scenario with package billing and multiple buckets
	price := &price.Price{
		ID:           "price-bucketed-complex",
		Amount:       decimal.NewFromInt(5), // $5 per package
		Currency:     "usd",
		BillingModel: types.BILLING_MODEL_PACKAGE,
		TransformQuantity: price.JSONBTransformQuantity{
			DivideBy: 100,            // 100 units per package
			Round:    types.ROUND_UP, // Round up
		},
	}

	// Test with various bucket values
	bucketedValues := []decimal.Decimal{
		decimal.NewFromInt(50),  // Bucket 1: max = 50 → ceil(50/100) = 1 package → $5
		decimal.NewFromInt(150), // Bucket 2: max = 150 → ceil(150/100) = 2 packages → $10
		decimal.NewFromInt(200), // Bucket 3: max = 200 → ceil(200/100) = 2 packages → $10
		decimal.NewFromInt(99),  // Bucket 4: max = 99 → ceil(99/100) = 1 package → $5
	}

	result := s.priceService.CalculateBucketedCost(s.ctx, price, bucketedValues)

	// Expected: $5 + $10 + $10 + $5 = $30
	expected := decimal.NewFromInt(30)
	s.True(expected.Equal(result),
		"Expected cost %s but got %s for complex bucketed scenario %v",
		expected.String(), result.String(), bucketedValues)
}

func (s *PriceServiceSuite) TestCalculateCostFromUsageResults_TieredSlab() {
	// Slab tiered pricing: 0-10 units ₹1/unit, 10-∞ ₹2/unit. Per-group (e.g. per KRN) slab applied individually.
	upTo10 := uint64(10)
	price := &price.Price{
		ID:           "price-group-tiered-slab",
		Amount:       decimal.Zero,
		Currency:     "inr",
		BillingModel: types.BILLING_MODEL_TIERED,
		TierMode:     types.BILLING_TIER_SLAB,
		Tiers: []price.PriceTier{
			{UpTo: &upTo10, UnitAmount: decimal.NewFromInt(1), FlatAmount: lo.ToPtr(decimal.NewFromInt(1))},
			{UpTo: nil, UnitAmount: decimal.NewFromInt(2)},
		},
	}

	// (3+1) + (10+1+4) + 0
	bucketStart := time.Now().Truncate(time.Hour)
	results := []events.UsageResult{
		// Per-group rows: GroupKey no longer carried on UsageResult — the per-row
		// Value is what CalculateCostFromUsageResults consumes.
		{WindowSize: bucketStart, Value: decimal.NewFromInt(3)},
		{WindowSize: bucketStart, Value: decimal.NewFromInt(12)},
		{WindowSize: bucketStart, Value: decimal.Zero},
	}

	result := s.priceService.CalculateCostFromUsageResults(s.ctx, price, results)
	expected := decimal.NewFromInt(19)
	s.True(expected.Equal(result),
		"Expected cost %s but got %s for per-group slab (krn1=3, krn2=12, krn3=0)",
		expected.String(), result.String())
}

func (s *PriceServiceSuite) TestCalculateCostFromUsageResults_TieredVolume() {
	// Volume tiered: 0-10 $0.10/unit, 11-20 $0.05/unit. Per-group volume tier applied individually.
	upTo10 := uint64(10)
	upTo20 := uint64(20)
	price := &price.Price{
		ID:           "price-group-tiered-volume",
		Amount:       decimal.Zero,
		Currency:     "usd",
		BillingModel: types.BILLING_MODEL_TIERED,
		TierMode:     types.BILLING_TIER_VOLUME,
		Tiers: []price.PriceTier{
			{UpTo: &upTo10, UnitAmount: decimal.NewFromFloat(0.10), FlatAmount: lo.ToPtr(decimal.NewFromInt(1))},
			{UpTo: &upTo20, UnitAmount: decimal.NewFromFloat(0.05)},
			{UpTo: nil, UnitAmount: decimal.NewFromFloat(0.02)},
		},
	}

	// (0.50+1) + 0.75 + 0
	bucketStart := time.Now().Truncate(time.Hour)
	results := []events.UsageResult{
		{WindowSize: bucketStart, Value: decimal.NewFromInt(5)},
		{WindowSize: bucketStart, Value: decimal.NewFromInt(15)},
		{WindowSize: bucketStart, Value: decimal.Zero},
	}

	result := s.priceService.CalculateCostFromUsageResults(s.ctx, price, results)
	expected := decimal.NewFromFloat(2.25)
	s.True(expected.Equal(result),
		"Expected cost %s but got %s for per-group volume (A=5, B=15, C=0)",
		expected.String(), result.String())
}

func (s *PriceServiceSuite) TestCalculateCostWithBreakup_TieredSlabCorrected() {
	// Test the corrected slab tier calculation logic
	// Pricing: 0-5 = $0/unit, 5-10 = $2/unit, 10+ = $3/unit
	upTo5 := uint64(5)
	upTo10 := uint64(10)
	price := &price.Price{
		ID:           "price-slab-corrected",
		Amount:       decimal.Zero,
		Currency:     "usd",
		BillingModel: types.BILLING_MODEL_TIERED,
		TierMode:     types.BILLING_TIER_SLAB,
		Tiers: []price.PriceTier{
			{
				UpTo:       &upTo5,
				UnitAmount: decimal.Zero, // $0/unit for 0-5
			},
			{
				UpTo:       &upTo10,
				UnitAmount: decimal.NewFromInt(2), // $2/unit for 5-10
			},
			{
				UnitAmount: decimal.NewFromInt(3), // $3/unit for 10+
			},
		},
	}

	testCases := []struct {
		name         string
		quantity     decimal.Decimal
		expectedCost decimal.Decimal
		description  string
	}{
		{
			name:         "Quantity 3 - only first tier",
			quantity:     decimal.NewFromInt(3),
			expectedCost: decimal.Zero, // 3 * $0 = $0
			description:  "3 units at $0/unit = $0",
		},
		{
			name:         "Quantity 5 - boundary of first tier",
			quantity:     decimal.NewFromInt(5),
			expectedCost: decimal.Zero, // 5 * $0 = $0
			description:  "5 units at $0/unit = $0",
		},
		{
			name:         "Quantity 7 - spans first and second tiers",
			quantity:     decimal.NewFromInt(7),
			expectedCost: decimal.NewFromInt(4), // 5 * $0 + 2 * $2 = $4
			description:  "5 units at $0/unit + 2 units at $2/unit = $4",
		},
		{
			name:         "Quantity 10 - spans first two tiers exactly",
			quantity:     decimal.NewFromInt(10),
			expectedCost: decimal.NewFromInt(10), // 5 * $0 + 5 * $2 = $10
			description:  "5 units at $0/unit + 5 units at $2/unit = $10",
		},
		{
			name:         "Quantity 11 - the example from the problem",
			quantity:     decimal.NewFromInt(11),
			expectedCost: decimal.NewFromInt(13), // 5 * $0 + 5 * $2 + 1 * $3 = $13
			description:  "5 units at $0/unit + 5 units at $2/unit + 1 unit at $3/unit = $13",
		},
		{
			name:         "Quantity 15 - more units in third tier",
			quantity:     decimal.NewFromInt(15),
			expectedCost: decimal.NewFromInt(25), // 5 * $0 + 5 * $2 + 5 * $3 = $25
			description:  "5 units at $0/unit + 5 units at $2/unit + 5 units at $3/unit = $25",
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			result := s.priceService.CalculateCostWithBreakup(s.ctx, price, tc.quantity, false)
			s.True(tc.expectedCost.Equal(result.FinalCost),
				"Expected cost %s but got %s for quantity %s. %s",
				tc.expectedCost.String(),
				result.FinalCost.String(),
				tc.quantity.String(),
				tc.description)

			// Also test the regular CalculateCost method
			regularResult := s.priceService.CalculateCost(s.ctx, price, tc.quantity)
			s.True(tc.expectedCost.Equal(regularResult),
				"Regular CalculateCost: Expected cost %s but got %s for quantity %s. %s",
				tc.expectedCost.String(),
				regularResult.String(),
				tc.quantity.String(),
				tc.description)
		})
	}
}

func (s *PriceServiceSuite) TestCalculateCostWithBreakup_TieredSlabWithFlatAmount() {
	// Test slab tiers with flat amounts
	// Pricing: 0-5 = $1 flat + $0/unit, 5-10 = $2 flat + $1/unit, 10+ = $0 flat + $2/unit
	upTo5 := uint64(5)
	upTo10 := uint64(10)
	flatAmount1 := decimal.NewFromInt(1)
	flatAmount2 := decimal.NewFromInt(2)
	flatAmount3 := decimal.Zero

	price := &price.Price{
		ID:           "price-slab-flat",
		Amount:       decimal.Zero,
		Currency:     "usd",
		BillingModel: types.BILLING_MODEL_TIERED,
		TierMode:     types.BILLING_TIER_SLAB,
		Tiers: []price.PriceTier{
			{
				UpTo:       &upTo5,
				UnitAmount: decimal.Zero,
				FlatAmount: &flatAmount1, // $1 flat + $0/unit for 0-5
			},
			{
				UpTo:       &upTo10,
				UnitAmount: decimal.NewFromInt(1),
				FlatAmount: &flatAmount2, // $2 flat + $1/unit for 5-10
			},
			{
				UnitAmount: decimal.NewFromInt(2),
				FlatAmount: &flatAmount3, // $0 flat + $2/unit for 10+
			},
		},
	}

	testCases := []struct {
		name         string
		quantity     decimal.Decimal
		expectedCost decimal.Decimal
		description  string
	}{
		{
			name:         "Quantity 3 - only first tier",
			quantity:     decimal.NewFromInt(3),
			expectedCost: decimal.NewFromInt(1), // $1 flat + 3 * $0 = $1
			description:  "$1 flat + 3 units at $0/unit = $1",
		},
		{
			name:         "Quantity 7 - spans first and second tiers",
			quantity:     decimal.NewFromInt(7),
			expectedCost: decimal.NewFromInt(5), // $1 flat + 5*$0 + $2 flat + 2*$1 = $5
			description:  "First tier: $1 flat + 5*$0, Second tier: $2 flat + 2*$1 = $5",
		},
		{
			name:         "Quantity 12 - spans all three tiers",
			quantity:     decimal.NewFromInt(12),
			expectedCost: decimal.NewFromInt(12), // $1 + 5*$0 + $2 + 5*$1 + $0 + 2*$2 = $12
			description:  "All tiers: ($1 + 0) + ($2 + $5) + ($0 + $4) = $12",
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			result := s.priceService.CalculateCostWithBreakup(s.ctx, price, tc.quantity, false)
			s.True(tc.expectedCost.Equal(result.FinalCost),
				"Expected cost %s but got %s for quantity %s. %s",
				tc.expectedCost.String(),
				result.FinalCost.String(),
				tc.quantity.String(),
				tc.description)
		})
	}
}

func (s *PriceServiceSuite) TestCalculateCostWithBreakup_TieredSlabEdgeCases() {
	// Test edge cases for slab tier calculation
	upTo1 := uint64(1)
	upTo2 := uint64(2)
	price := &price.Price{
		ID:           "price-slab-edge",
		Amount:       decimal.Zero,
		Currency:     "usd",
		BillingModel: types.BILLING_MODEL_TIERED,
		TierMode:     types.BILLING_TIER_SLAB,
		Tiers: []price.PriceTier{
			{
				UpTo:       &upTo1,
				UnitAmount: decimal.NewFromInt(10), // $10/unit for 0-1
			},
			{
				UpTo:       &upTo2,
				UnitAmount: decimal.NewFromInt(20), // $20/unit for 1-2
			},
			{
				UnitAmount: decimal.NewFromInt(30), // $30/unit for 2+
			},
		},
	}

	testCases := []struct {
		name         string
		quantity     decimal.Decimal
		expectedCost decimal.Decimal
		description  string
	}{
		{
			name:         "Quantity 0 - zero usage",
			quantity:     decimal.Zero,
			expectedCost: decimal.Zero,
			description:  "Zero quantity should result in zero cost",
		},
		{
			name:         "Quantity 1 - exactly at first tier boundary",
			quantity:     decimal.NewFromInt(1),
			expectedCost: decimal.NewFromInt(10), // 1 * $10 = $10
			description:  "1 unit at $10/unit = $10",
		},
		{
			name:         "Quantity 2 - exactly at second tier boundary",
			quantity:     decimal.NewFromInt(2),
			expectedCost: decimal.NewFromInt(30), // 1 * $10 + 1 * $20 = $30
			description:  "1 unit at $10/unit + 1 unit at $20/unit = $30",
		},
		{
			name:         "Quantity 3 - into third tier",
			quantity:     decimal.NewFromInt(3),
			expectedCost: decimal.NewFromInt(60), // 1 * $10 + 1 * $20 + 1 * $30 = $60
			description:  "1 unit at $10/unit + 1 unit at $20/unit + 1 unit at $30/unit = $60",
		},
		{
			name:         "Decimal quantity 2.5",
			quantity:     decimal.NewFromFloat(2.5),
			expectedCost: decimal.NewFromInt(45), // 1 * $10 + 1 * $20 + 0.5 * $30 = $45
			description:  "1 unit at $10 + 1 unit at $20 + 0.5 unit at $30 = $45",
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			result := s.priceService.CalculateCostWithBreakup(s.ctx, price, tc.quantity, false)
			s.True(tc.expectedCost.Equal(result.FinalCost),
				"Expected cost %s but got %s for quantity %s. %s",
				tc.expectedCost.String(),
				result.FinalCost.String(),
				tc.quantity.String(),
				tc.description)
		})
	}
}

func (s *PriceServiceSuite) TestCalculateCost_PackageTiers() {
	d := decimal.RequireFromString
	upTo := func(v uint64) *uint64 { return &v }
	pkg := func(size int, round types.RoundType) *price.TransformQuantity {
		return &price.TransformQuantity{DivideBy: size, Round: round}
	}
	tiered := func(mode types.BillingTier, tiers ...price.PriceTier) func() *price.Price {
		return func() *price.Price {
			return &price.Price{
				ID:           "price-package-tiers",
				Currency:     "inr",
				BillingModel: types.BILLING_MODEL_TIERED,
				TierMode:     mode,
				Tiers:        append([]price.PriceTier(nil), tiers...),
			}
		}
	}

	slabCustomer := tiered(types.BILLING_TIER_SLAB,
		price.PriceTier{UpTo: upTo(200), UnitAmount: d("0"), FlatAmount: lo.ToPtr(d("10000"))},
		price.PriceTier{UpTo: upTo(500), UnitAmount: d("0"), FlatAmount: lo.ToPtr(d("20000"))},
		price.PriceTier{UpTo: upTo(1000), UnitAmount: d("0"), FlatAmount: lo.ToPtr(d("40000"))},
		price.PriceTier{UnitAmount: d("1000"), TransformQuantity: pkg(100, types.ROUND_UP)},
	)
	// API calls: up to 100,000 at ₹50 per 1,000; above that every call at ₹40 per 1,000.
	volumeAPICalls := tiered(types.BILLING_TIER_VOLUME,
		price.PriceTier{UpTo: upTo(100_000), UnitAmount: d("50"), TransformQuantity: pkg(1000, types.ROUND_UP)},
		price.PriceTier{UnitAmount: d("40"), TransformQuantity: pkg(1000, types.ROUND_UP)},
	)

	testCases := []struct {
		name     string
		price    func() *price.Price
		quantity string
		want     string
	}{
		{"slab band 1", slabCustomer, "150", "10000"},
		{"slab bands 1 and 2", slabCustomer, "400", "30000"},
		{"slab at boundary", slabCustomer, "1000", "70000"},
		{"slab just over boundary", slabCustomer, "1001", "71000"},
		{"slab partial package", slabCustomer, "1050", "71000"},
		{"slab exact multiple", slabCustomer, "1500", "75000"},
		{"slab zero usage", slabCustomer, "0", "0"},
		{"volume partial package", volumeAPICalls, "45500", "2300"},
		{"volume at boundary", volumeAPICalls, "100000", "5000"},
		{"volume above boundary prices all units at the next tier", volumeAPICalls, "250000", "10000"},
		{"decimal usage rounds up", tiered(types.BILLING_TIER_SLAB,
			price.PriceTier{UnitAmount: d("7"), TransformQuantity: pkg(100, types.ROUND_UP)},
		), "50.5", "7"},
		{"empty round rounds up", tiered(types.BILLING_TIER_SLAB,
			price.PriceTier{UnitAmount: d("7"), TransformQuantity: pkg(100, "")},
		), "150", "14"},
		{"slab round down drops partial package", tiered(types.BILLING_TIER_SLAB,
			price.PriceTier{UpTo: upTo(1000), UnitAmount: d("0"), FlatAmount: lo.ToPtr(d("40000"))},
			price.PriceTier{UnitAmount: d("1000"), TransformQuantity: pkg(100, types.ROUND_DOWN)},
		), "1250", "42000"},
		{"volume round down", tiered(types.BILLING_TIER_VOLUME,
			price.PriceTier{UnitAmount: d("7"), TransformQuantity: pkg(100, types.ROUND_DOWN)},
		), "250", "14"},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			want := d(tc.want)
			quantity := d(tc.quantity)

			cost := s.priceService.CalculateCost(s.ctx, tc.price(), quantity)
			s.True(want.Equal(cost), "CalculateCost: want %s, got %s", want, cost)

			breakup := s.priceService.CalculateCostWithBreakup(s.ctx, tc.price(), quantity, false)
			s.True(want.Equal(breakup.FinalCost), "CalculateCostWithBreakup: want %s, got %s", want, breakup.FinalCost)
		})
	}

	s.Run("breakup reports per-unit rate of a package tier", func() {
		s.True(d("0.05").Equal(s.priceService.CalculateCostWithBreakup(s.ctx, volumeAPICalls(), d("45500"), false).TierUnitAmount))
		s.True(d("10").Equal(s.priceService.CalculateCostWithBreakup(s.ctx, slabCustomer(), d("1050"), false).TierUnitAmount))
	})
}

func (s *PriceServiceSuite) TestDeletePrice_Comprehensive() {
	// Test data setup for comprehensive delete price tests
	s.Run("TC-DEL-001_Missing_Price_ID", func() {
		// This test would be handled at the HTTP layer, not service layer
		// Service layer expects valid price ID
		s.T().Skip("Test handled at HTTP layer")
	})

	s.Run("TC-DEL-002_Invalid_Price_ID_Format", func() {
		// This test would be handled at the HTTP layer, not service layer
		// Service layer expects valid price ID
		s.T().Skip("Test handled at HTTP layer")
	})

	s.Run("TC-DEL-003_Non_Existent_Price_ID", func() {
		req := dto.DeletePriceRequest{
			EndDate: lo.ToPtr(time.Now().UTC().AddDate(0, 0, 1)),
		}

		err := s.priceService.DeletePrice(s.ctx, "non-existent-id", req)
		s.Error(err)
		s.Contains(err.Error(), "not found")
	})

	s.Run("TC-DEL-004_No_End_Date_Provided", func() {
		// Create a price first
		price := &price.Price{
			ID:         "price-no-end-date",
			Amount:     decimal.NewFromInt(100),
			Currency:   "usd",
			EntityType: types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:   "plan-1",
		}
		_ = s.priceRepo.Create(s.ctx, price)

		// Delete without end date
		req := dto.DeletePriceRequest{}
		err := s.priceService.DeletePrice(s.ctx, price.ID, req)
		s.NoError(err)

		// Verify price still exists but has end date set
		updatedPrice, err := s.priceRepo.Get(s.ctx, price.ID)
		s.NoError(err)
		s.NotNil(updatedPrice.EndDate)

		// End date should be set to current time (within 1 second tolerance)
		timeDiff := time.Since(*updatedPrice.EndDate)
		s.True(timeDiff < time.Second, "End date should be set to current time")
	})

	s.Run("TC-DEL-005_Backdated_End_Date_Allowed", func() {
		// Create a price first (no explicit start date, so default applies)
		price := &price.Price{
			ID:         "price-past-end-date",
			Amount:     decimal.NewFromInt(100),
			Currency:   "usd",
			EntityType: types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:   "plan-1",
		}
		_ = s.priceRepo.Create(s.ctx, price)

		// Delete with backdated end date is allowed
		pastDate := time.Now().UTC().AddDate(0, 0, -1) // 1 day ago
		req := dto.DeletePriceRequest{
			EndDate: lo.ToPtr(pastDate),
		}

		err := s.priceService.DeletePrice(s.ctx, price.ID, req)
		s.NoError(err)
		updatedPrice, err := s.priceRepo.Get(s.ctx, price.ID)
		s.NoError(err)
		s.NotNil(updatedPrice.EndDate)
		s.Equal(pastDate.Unix(), updatedPrice.EndDate.Unix())
	})

	s.Run("TC-DEL-006_Future_End_Date_Provided", func() {
		// Create a price first
		price := &price.Price{
			ID:         "price-future-end-date",
			Amount:     decimal.NewFromInt(100),
			Currency:   "usd",
			EntityType: types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:   "plan-1",
		}
		_ = s.priceRepo.Create(s.ctx, price)

		// Delete with future end date
		futureDate := time.Now().UTC().AddDate(0, 0, 7) // 7 days from now
		req := dto.DeletePriceRequest{
			EndDate: lo.ToPtr(futureDate),
		}

		err := s.priceService.DeletePrice(s.ctx, price.ID, req)
		s.NoError(err)

		// Verify price end date is set to specified future date
		updatedPrice, err := s.priceRepo.Get(s.ctx, price.ID)
		s.NoError(err)
		s.NotNil(updatedPrice.EndDate)
		s.Equal(futureDate.Unix(), updatedPrice.EndDate.Unix())
	})

	s.Run("TC-DEL-007_Current_Time_As_End_Date", func() {
		// Create a price first
		price := &price.Price{
			ID:         "price-current-end-date",
			Amount:     decimal.NewFromInt(100),
			Currency:   "usd",
			EntityType: types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:   "plan-1",
		}
		_ = s.priceRepo.Create(s.ctx, price)

		// Delete with current time as end date (must be in future)
		currentTime := time.Now().UTC().Add(time.Second) // Add 1 second to ensure it's in the future
		req := dto.DeletePriceRequest{
			EndDate: lo.ToPtr(currentTime),
		}

		err := s.priceService.DeletePrice(s.ctx, price.ID, req)
		s.NoError(err)

		// Verify price end date is set to current time
		updatedPrice, err := s.priceRepo.Get(s.ctx, price.ID)
		s.NoError(err)
		s.NotNil(updatedPrice.EndDate)
		s.Equal(currentTime.Unix(), updatedPrice.EndDate.Unix())
	})

	s.Run("TC-DEL-008_Very_Far_Future_End_Date", func() {
		// Create a price first
		price := &price.Price{
			ID:         "price-far-future-end-date",
			Amount:     decimal.NewFromInt(100),
			Currency:   "usd",
			EntityType: types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:   "plan-1",
		}
		_ = s.priceRepo.Create(s.ctx, price)

		// Delete with very far future end date
		farFutureDate := time.Now().UTC().AddDate(10, 0, 0) // 10 years from now
		req := dto.DeletePriceRequest{
			EndDate: lo.ToPtr(farFutureDate),
		}

		err := s.priceService.DeletePrice(s.ctx, price.ID, req)
		s.NoError(err)

		// Verify price end date is set to specified far future date
		updatedPrice, err := s.priceRepo.Get(s.ctx, price.ID)
		s.NoError(err)
		s.NotNil(updatedPrice.EndDate)
		s.Equal(farFutureDate.Unix(), updatedPrice.EndDate.Unix())
	})

	s.Run("TC-DEL-009_Already_Deleted_Terminated_Price", func() {
		// Create a price with existing end date
		existingEndDate := time.Now().UTC().AddDate(0, 0, 5) // 5 days from now
		price := &price.Price{
			ID:         "price-already-ended",
			Amount:     decimal.NewFromInt(100),
			Currency:   "usd",
			EntityType: types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:   "plan-1",
			EndDate:    lo.ToPtr(existingEndDate),
		}
		_ = s.priceRepo.Create(s.ctx, price)

		// Try to update with new end date - should fail because price is already terminated
		newEndDate := time.Now().UTC().AddDate(0, 0, 10) // 10 days from now
		req := dto.DeletePriceRequest{
			EndDate: lo.ToPtr(newEndDate),
		}

		err := s.priceService.DeletePrice(s.ctx, price.ID, req)
		s.Error(err)
		s.Contains(err.Error(), "price is already terminated")

		// Verify price end date remains unchanged
		updatedPrice, err := s.priceRepo.Get(s.ctx, price.ID)
		s.NoError(err)
		s.NotNil(updatedPrice.EndDate)
		s.Equal(existingEndDate.Unix(), updatedPrice.EndDate.Unix())
	})

	s.Run("TC-DEL-010_Price_With_Different_Statuses", func() {
		// Test with published price (normal case)
		publishedPrice := &price.Price{
			ID:         "price-published",
			Amount:     decimal.NewFromInt(100),
			Currency:   "usd",
			EntityType: types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:   "plan-1",
		}
		_ = s.priceRepo.Create(s.ctx, publishedPrice)

		req := dto.DeletePriceRequest{
			EndDate: lo.ToPtr(time.Now().UTC().AddDate(0, 0, 1)),
		}

		err := s.priceService.DeletePrice(s.ctx, publishedPrice.ID, req)
		s.NoError(err)

		// Verify published price can be terminated
		updatedPrice, err := s.priceRepo.Get(s.ctx, publishedPrice.ID)
		s.NoError(err)
		s.NotNil(updatedPrice.EndDate)
	})

	s.Run("TC-DEL-011_Price_Used_In_Active_Subscriptions", func() {
		// This test requires subscription context which is better tested in subscription_test.go
		s.T().Skip("Test better suited for subscription_test.go")
	})

	s.Run("TC-DEL-012_Price_With_Active_Line_Items", func() {
		// This test requires subscription context which is better tested in subscription_test.go
		s.T().Skip("Test better suited for subscription_test.go")
	})

	s.Run("TC-DEL-013_Price_With_Override_Prices", func() {
		// This test requires subscription context which is better tested in subscription_test.go
		s.T().Skip("Test better suited for subscription_test.go")
	})

	s.Run("TC-DEL-014_Price_In_Different_Environments_Tenants", func() {
		// This test requires multi-tenant context which is better tested in integration tests
		s.T().Skip("Test better suited for integration tests")
	})
}

func (s *PriceServiceSuite) TestDeletePrice_EdgeCases() {
	s.Run("TC-DEL-015_Price_With_Complex_Tiers", func() {
		// Create a price with complex tier structure
		upTo10 := uint64(10)
		upTo20 := uint64(20)
		complexPrice := &price.Price{
			ID:           "price-complex-tiers",
			Amount:       decimal.Zero,
			Currency:     "usd",
			EntityType:   types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:     "plan-1",
			BillingModel: types.BILLING_MODEL_TIERED,
			TierMode:     types.BILLING_TIER_SLAB,
			Tiers: []price.PriceTier{
				{UpTo: &upTo10, UnitAmount: decimal.NewFromFloat(0.10)},
				{UpTo: &upTo20, UnitAmount: decimal.NewFromFloat(0.05)},
				{UpTo: nil, UnitAmount: decimal.NewFromFloat(0.02)},
			},
		}
		_ = s.priceRepo.Create(s.ctx, complexPrice)

		// Terminate the complex price
		req := dto.DeletePriceRequest{
			EndDate: lo.ToPtr(time.Now().UTC().AddDate(0, 0, 1)),
		}

		err := s.priceService.DeletePrice(s.ctx, complexPrice.ID, req)
		s.NoError(err)

		// Verify complex price is terminated
		updatedPrice, err := s.priceRepo.Get(s.ctx, complexPrice.ID)
		s.NoError(err)
		s.NotNil(updatedPrice.EndDate)
		s.Len(updatedPrice.Tiers, 3) // Tiers should be preserved
	})

	s.Run("TC-DEL-016_Price_With_Metadata", func() {
		// Create a price with metadata
		metadataPrice := &price.Price{
			ID:         "price-with-metadata",
			Amount:     decimal.NewFromInt(100),
			Currency:   "usd",
			EntityType: types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:   "plan-1",
			Metadata: price.JSONBMetadata{
				"description": "Test price with metadata",
				"category":    "test",
				"version":     "1.0",
			},
		}
		_ = s.priceRepo.Create(s.ctx, metadataPrice)

		// Terminate the price with metadata
		req := dto.DeletePriceRequest{
			EndDate: lo.ToPtr(time.Now().UTC().AddDate(0, 0, 1)),
		}

		err := s.priceService.DeletePrice(s.ctx, metadataPrice.ID, req)
		s.NoError(err)

		// Verify price is terminated and metadata is preserved
		updatedPrice, err := s.priceRepo.Get(s.ctx, metadataPrice.ID)
		s.NoError(err)
		s.NotNil(updatedPrice.EndDate)
		s.Equal("Test price with metadata", updatedPrice.Metadata["description"])
		s.Equal("test", updatedPrice.Metadata["category"])
		s.Equal("1.0", updatedPrice.Metadata["version"])
	})

	s.Run("TC-DEL-017_Price_With_Transform_Quantity", func() {
		// Create a price with transform quantity
		transformPrice := &price.Price{
			ID:           "price-transform",
			Amount:       decimal.NewFromInt(1),
			Currency:     "usd",
			EntityType:   types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:     "plan-1",
			BillingModel: types.BILLING_MODEL_PACKAGE,
			TransformQuantity: price.JSONBTransformQuantity{
				DivideBy: 100,
				Round:    types.ROUND_UP,
			},
		}
		_ = s.priceRepo.Create(s.ctx, transformPrice)

		// Terminate the transform price
		req := dto.DeletePriceRequest{
			EndDate: lo.ToPtr(time.Now().UTC().AddDate(0, 0, 1)),
		}

		err := s.priceService.DeletePrice(s.ctx, transformPrice.ID, req)
		s.NoError(err)

		// Verify price is terminated and transform quantity is preserved
		updatedPrice, err := s.priceRepo.Get(s.ctx, transformPrice.ID)
		s.NoError(err)
		s.NotNil(updatedPrice.EndDate)
		s.Equal(100, updatedPrice.TransformQuantity.DivideBy)
		s.Equal(types.ROUND_UP, updatedPrice.TransformQuantity.Round)
	})
}

func (s *PriceServiceSuite) TestUpdatePrice_CustomPriceUnitValidation() {
	// Test validation for custom price unit fields in UpdatePriceRequest

	s.Run("cannot_use_custom_price_unit_fields_on_fiat_price", func() {
		// Create a FIAT price
		fiatPrice := &price.Price{
			ID:            "price-fiat",
			Amount:        decimal.NewFromInt(100),
			Currency:      "usd",
			Type:          types.PRICE_TYPE_FIXED,
			EntityType:    types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:      "plan-1",
			PriceUnitType: types.PRICE_UNIT_TYPE_FIAT,
		}
		_ = s.priceRepo.Create(s.ctx, fiatPrice)

		// Try to update with custom price unit fields
		req := dto.UpdatePriceRequest{
			PriceUnitAmount: lo.ToPtr(decimal.NewFromInt(50)),
		}

		_, err := s.priceService.UpdatePrice(s.ctx, fiatPrice.ID, req)
		s.Error(err)
		s.Contains(err.Error(), "cannot use custom price unit fields on a FIAT price")
	})

	s.Run("cannot_use_custom_price_unit_tiers_on_fiat_price", func() {
		// Create a FIAT price
		fiatPrice := &price.Price{
			ID:            "price-fiat-2",
			Amount:        decimal.NewFromInt(100),
			Currency:      "usd",
			Type:          types.PRICE_TYPE_FIXED,
			EntityType:    types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:      "plan-1",
			PriceUnitType: types.PRICE_UNIT_TYPE_FIAT,
		}
		_ = s.priceRepo.Create(s.ctx, fiatPrice)

		// Try to update with custom price unit tiers
		req := dto.UpdatePriceRequest{
			PriceUnitTiers: []dto.CreatePriceTier{
				{
					UpTo:       lo.ToPtr(uint64(10)),
					UnitAmount: decimal.NewFromInt(5),
				},
			},
		}

		_, err := s.priceService.UpdatePrice(s.ctx, fiatPrice.ID, req)
		s.Error(err)
		s.Contains(err.Error(), "cannot use custom price unit fields on a FIAT price")
	})

	s.Run("cannot_use_fiat_fields_on_custom_price", func() {
		// Create a meter for USAGE type price
		testMeter := &meter.Meter{
			ID:        "meter-1",
			Name:      "Test Meter",
			EventName: "api_call",
			Aggregation: meter.Aggregation{
				Type: types.AggregationCount,
			},
			BaseModel: types.GetDefaultBaseModel(s.ctx),
		}
		_ = s.meterRepo.CreateMeter(s.ctx, testMeter)

		// Create a CUSTOM price
		priceUnit := "btc"
		customPrice := &price.Price{
			ID:              "price-custom",
			PriceUnitAmount: lo.ToPtr(decimal.NewFromFloat(0.001)),
			Currency:        "usd",
			Type:            types.PRICE_TYPE_USAGE,
			MeterID:         "meter-1",
			EntityType:      types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:        "plan-1",
			PriceUnitType:   types.PRICE_UNIT_TYPE_CUSTOM,
			PriceUnit:       &priceUnit,
			BillingModel:    types.BILLING_MODEL_FLAT_FEE,
		}
		_ = s.priceRepo.Create(s.ctx, customPrice)

		// Try to update with FIAT fields
		req := dto.UpdatePriceRequest{
			Amount: lo.ToPtr(decimal.NewFromInt(50)),
		}

		_, err := s.priceService.UpdatePrice(s.ctx, customPrice.ID, req)
		s.Error(err)
		s.Contains(err.Error(), "cannot use FIAT fields on a CUSTOM price")
	})

	s.Run("cannot_use_fiat_tiers_on_custom_price", func() {
		// Create a meter for USAGE type price
		testMeter := &meter.Meter{
			ID:        "meter-2",
			Name:      "Test Meter 2",
			EventName: "api_call",
			Aggregation: meter.Aggregation{
				Type: types.AggregationCount,
			},
			BaseModel: types.GetDefaultBaseModel(s.ctx),
		}
		_ = s.meterRepo.CreateMeter(s.ctx, testMeter)

		// Create a CUSTOM price with tiers
		priceUnit := "eth"
		upTo10 := uint64(10)
		customPrice := &price.Price{
			ID:            "price-custom-tiered",
			Currency:      "usd",
			Type:          types.PRICE_TYPE_USAGE,
			MeterID:       "meter-2",
			EntityType:    types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:      "plan-1",
			PriceUnitType: types.PRICE_UNIT_TYPE_CUSTOM,
			PriceUnit:     &priceUnit,
			BillingModel:  types.BILLING_MODEL_TIERED,
			PriceUnitTiers: []price.PriceTier{
				{
					UpTo:       &upTo10,
					UnitAmount: decimal.NewFromFloat(0.01),
				},
			},
		}
		_ = s.priceRepo.Create(s.ctx, customPrice)

		// Try to update with FIAT tiers
		req := dto.UpdatePriceRequest{
			Tiers: []dto.CreatePriceTier{
				{
					UpTo:       lo.ToPtr(uint64(10)),
					UnitAmount: decimal.NewFromInt(5),
				},
			},
		}

		_, err := s.priceService.UpdatePrice(s.ctx, customPrice.ID, req)
		s.Error(err)
		s.Contains(err.Error(), "cannot use FIAT fields on a CUSTOM price")
	})

	s.Run("can_update_custom_price_with_price_unit_amount", func() {
		// Create a meter for USAGE type price
		testMeter := &meter.Meter{
			ID:        "meter-3",
			Name:      "Test Meter 3",
			EventName: "api_call",
			Aggregation: meter.Aggregation{
				Type: types.AggregationCount,
			},
			BaseModel: types.GetDefaultBaseModel(s.ctx),
		}
		_ = s.meterRepo.CreateMeter(s.ctx, testMeter)

		// Create a price unit first
		priceUnitCode := "btc"
		priceUnit := &priceunit.PriceUnit{
			ID:             "price-unit-btc",
			Name:           "Bitcoin",
			Code:           priceUnitCode,
			Symbol:         "BTC",
			BaseCurrency:   "usd",
			ConversionRate: decimal.NewFromFloat(50000.0), // 1 BTC = 50000 USD
			BaseModel:      types.GetDefaultBaseModel(s.ctx),
		}
		priceUnit.Status = types.StatusPublished
		_, _ = s.priceUnitRepo.Create(s.ctx, priceUnit)

		// Create a CUSTOM price
		customPrice := &price.Price{
			ID:                 "price-custom-update",
			PriceUnitAmount:    lo.ToPtr(decimal.NewFromFloat(0.001)),
			Currency:           "usd",
			Type:               types.PRICE_TYPE_USAGE,
			MeterID:            "meter-3",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           "plan-1",
			PriceUnitType:      types.PRICE_UNIT_TYPE_CUSTOM,
			PriceUnit:          &priceUnitCode,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			InvoiceCadence:     types.InvoiceCadenceArrear,
		}
		_ = s.priceRepo.Create(s.ctx, customPrice)

		// Update with custom price unit amount
		newAmount := decimal.NewFromFloat(0.002)
		req := dto.UpdatePriceRequest{
			PriceUnitAmount: &newAmount,
		}

		resp, err := s.priceService.UpdatePrice(s.ctx, customPrice.ID, req)
		s.NoError(err)
		s.NotNil(resp)
		// Note: The actual update creates a new price, so we verify the request was accepted
	})

	s.Run("can_update_custom_price_with_price_unit_tiers", func() {
		// Create a meter for USAGE type price
		testMeter := &meter.Meter{
			ID:        "meter-4",
			Name:      "Test Meter 4",
			EventName: "api_call",
			Aggregation: meter.Aggregation{
				Type: types.AggregationCount,
			},
			BaseModel: types.GetDefaultBaseModel(s.ctx),
		}
		_ = s.meterRepo.CreateMeter(s.ctx, testMeter)

		// Create a price unit first
		priceUnitCode := "eth"
		priceUnit := &priceunit.PriceUnit{
			ID:             "price-unit-eth",
			Name:           "Ethereum",
			Code:           priceUnitCode,
			Symbol:         "ETH",
			BaseCurrency:   "usd",
			ConversionRate: decimal.NewFromFloat(3000.0), // 1 ETH = 3000 USD
			BaseModel:      types.GetDefaultBaseModel(s.ctx),
		}
		priceUnit.Status = types.StatusPublished
		_, _ = s.priceUnitRepo.Create(s.ctx, priceUnit)

		// Create a CUSTOM price with tiers
		upTo10 := uint64(10)
		customPrice := &price.Price{
			ID:                 "price-custom-tiers-update",
			Currency:           "usd",
			Type:               types.PRICE_TYPE_USAGE,
			MeterID:            "meter-4",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           "plan-1",
			PriceUnitType:      types.PRICE_UNIT_TYPE_CUSTOM,
			PriceUnit:          &priceUnitCode,
			BillingModel:       types.BILLING_MODEL_TIERED,
			TierMode:           types.BILLING_TIER_SLAB,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			InvoiceCadence:     types.InvoiceCadenceArrear,
			PriceUnitTiers: []price.PriceTier{
				{
					UpTo:       &upTo10,
					UnitAmount: decimal.NewFromFloat(0.01),
				},
			},
		}
		_ = s.priceRepo.Create(s.ctx, customPrice)

		// Update with custom price unit tiers
		req := dto.UpdatePriceRequest{
			PriceUnitTiers: []dto.CreatePriceTier{
				{
					UpTo:       lo.ToPtr(uint64(20)),
					UnitAmount: decimal.NewFromFloat(0.02),
				},
			},
		}

		resp, err := s.priceService.UpdatePrice(s.ctx, customPrice.ID, req)
		s.NoError(err)
		s.NotNil(resp)
		// Note: The actual update creates a new price, so we verify the request was accepted
	})

	s.Run("can_update_fiat_price_with_amount", func() {
		// Create a FIAT price
		fiatPrice := &price.Price{
			ID:                 "price-fiat-update",
			Amount:             decimal.NewFromInt(100),
			Currency:           "usd",
			Type:               types.PRICE_TYPE_FIXED,
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           "plan-1",
			PriceUnitType:      types.PRICE_UNIT_TYPE_FIAT,
			BillingModel:       types.BILLING_MODEL_FLAT_FEE,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			InvoiceCadence:     types.InvoiceCadenceAdvance,
		}
		_ = s.priceRepo.Create(s.ctx, fiatPrice)

		// Update with FIAT amount
		newAmount := decimal.NewFromInt(150)
		req := dto.UpdatePriceRequest{
			Amount: &newAmount,
		}

		resp, err := s.priceService.UpdatePrice(s.ctx, fiatPrice.ID, req)
		s.NoError(err)
		s.NotNil(resp)
		// Note: The actual update creates a new price, so we verify the request was accepted
	})
}

func (s *PriceServiceSuite) TestGetByLookupKey() {
	// Create a plan first so that the price can reference it
	plan := &plan.Plan{
		ID:          "plan-1",
		Name:        "Test Plan",
		Description: "A test plan",
		BaseModel:   types.GetDefaultBaseModel(s.ctx),
	}
	_ = s.planRepo.Create(s.ctx, plan)

	s.Run("successful_lookup", func() {
		// Create a price with a lookup key
		price := &price.Price{
			ID:         "price-lookup-1",
			Amount:     decimal.NewFromInt(100),
			Currency:   "usd",
			EntityType: types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:   "plan-1",
			LookupKey:  "test_lookup_key",
			BaseModel:  types.GetDefaultBaseModel(s.ctx),
		}
		_ = s.priceRepo.Create(s.ctx, price)

		// Retrieve by lookup key
		resp, err := s.priceService.GetByLookupKey(s.ctx, "test_lookup_key")
		s.NoError(err)
		s.NotNil(resp)
		s.Equal(price.ID, resp.Price.ID)
		s.Equal(price.LookupKey, resp.Price.LookupKey)
		s.Equal(price.Amount, resp.Price.Amount)
	})

	s.Run("empty_lookup_key", func() {
		// Try to retrieve with empty lookup key
		resp, err := s.priceService.GetByLookupKey(s.ctx, "")
		s.Error(err)
		s.Nil(resp)
		s.Contains(err.Error(), "lookup key is required")
	})

	s.Run("non_existent_lookup_key", func() {
		// Try to retrieve with non-existent lookup key
		resp, err := s.priceService.GetByLookupKey(s.ctx, "non_existent_key")
		s.Error(err)
		s.Nil(resp)
		s.Contains(err.Error(), "not found")
	})

	s.Run("only_returns_active_prices_without_end_date", func() {
		// Create an inactive price with an end date in the past (terminated price)
		inactivePricePast := &price.Price{
			ID:         "price-lookup-inactive-past",
			Amount:     decimal.NewFromInt(200),
			Currency:   "usd",
			EntityType: types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:   "plan-1",
			LookupKey:  "inactive_lookup_key_past",
			BaseModel:  types.GetDefaultBaseModel(s.ctx),
			EndDate:    lo.ToPtr(time.Now().UTC().AddDate(0, 0, -1)), // End date in the past (inactive)
		}
		_ = s.priceRepo.Create(s.ctx, inactivePricePast)

		// Try to retrieve inactive price by lookup key - should fail
		resp, err := s.priceService.GetByLookupKey(s.ctx, "inactive_lookup_key_past")
		s.Error(err)
		s.Nil(resp)
		s.Contains(err.Error(), "not found")

		// Create an inactive price with an end date in the future (scheduled termination)
		inactivePriceFuture := &price.Price{
			ID:         "price-lookup-inactive-future",
			Amount:     decimal.NewFromInt(300),
			Currency:   "usd",
			EntityType: types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:   "plan-1",
			LookupKey:  "inactive_lookup_key_future",
			BaseModel:  types.GetDefaultBaseModel(s.ctx),
			EndDate:    lo.ToPtr(time.Now().UTC().AddDate(0, 0, 1)), // End date in the future (inactive)
		}
		_ = s.priceRepo.Create(s.ctx, inactivePriceFuture)

		// Try to retrieve inactive price with future end date by lookup key - should fail
		resp, err = s.priceService.GetByLookupKey(s.ctx, "inactive_lookup_key_future")
		s.Error(err)
		s.Nil(resp)
		s.Contains(err.Error(), "not found")
	})

	s.Run("only_returns_published_prices", func() {
		// Create a draft price with a lookup key
		draftPrice := &price.Price{
			ID:         "price-lookup-draft",
			Amount:     decimal.NewFromInt(200),
			Currency:   "usd",
			EntityType: types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:   "plan-1",
			LookupKey:  "draft_lookup_key",
			BaseModel:  types.GetDefaultBaseModel(s.ctx),
		}
		// Change status to archived to test that only published prices are returned
		draftPrice.Status = types.StatusArchived
		_ = s.priceRepo.Create(s.ctx, draftPrice)

		// Try to retrieve archived price by lookup key - should fail
		resp, err := s.priceService.GetByLookupKey(s.ctx, "draft_lookup_key")
		s.Error(err)
		s.Nil(resp)
		s.Contains(err.Error(), "not found")
	})

	s.Run("tenant_isolation", func() {
		// Create a price in the current context
		price := &price.Price{
			ID:         "price-tenant-1",
			Amount:     decimal.NewFromInt(300),
			Currency:   "usd",
			EntityType: types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:   "plan-1",
			LookupKey:  "tenant_lookup_key",
			BaseModel:  types.GetDefaultBaseModel(s.ctx),
		}
		_ = s.priceRepo.Create(s.ctx, price)

		// Verify we can retrieve it in the same tenant
		resp, err := s.priceService.GetByLookupKey(s.ctx, "tenant_lookup_key")
		s.NoError(err)
		s.NotNil(resp)
		s.Equal(price.ID, resp.Price.ID)
	})

	s.Run("environment_isolation", func() {
		// Create a price in the current environment
		price := &price.Price{
			ID:         "price-env-1",
			Amount:     decimal.NewFromInt(400),
			Currency:   "usd",
			EntityType: types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:   "plan-1",
			LookupKey:  "env_lookup_key",
			BaseModel:  types.GetDefaultBaseModel(s.ctx),
		}
		_ = s.priceRepo.Create(s.ctx, price)

		// Verify we can retrieve it in the same environment
		resp, err := s.priceService.GetByLookupKey(s.ctx, "env_lookup_key")
		s.NoError(err)
		s.NotNil(resp)
		s.Equal(price.ID, resp.Price.ID)
	})

	s.Run("lookup_key_with_special_characters", func() {
		// Create a price with special characters in lookup key
		price := &price.Price{
			ID:         "price-special-chars",
			Amount:     decimal.NewFromInt(500),
			Currency:   "usd",
			EntityType: types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:   "plan-1",
			LookupKey:  "test_lookup-key.v2",
			BaseModel:  types.GetDefaultBaseModel(s.ctx),
		}
		_ = s.priceRepo.Create(s.ctx, price)

		// Retrieve by lookup key with special characters
		resp, err := s.priceService.GetByLookupKey(s.ctx, "test_lookup-key.v2")
		s.NoError(err)
		s.NotNil(resp)
		s.Equal(price.ID, resp.Price.ID)
		s.Equal(price.LookupKey, resp.Price.LookupKey)
	})

	s.Run("lookup_key_case_sensitivity", func() {
		// Create a price with lowercase lookup key
		price := &price.Price{
			ID:         "price-case-test",
			Amount:     decimal.NewFromInt(600),
			Currency:   "usd",
			EntityType: types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:   "plan-1",
			LookupKey:  "lowercase_key",
			BaseModel:  types.GetDefaultBaseModel(s.ctx),
		}
		_ = s.priceRepo.Create(s.ctx, price)

		// Try to retrieve with uppercase - should fail (case-sensitive)
		resp, err := s.priceService.GetByLookupKey(s.ctx, "LOWERCASE_KEY")
		s.Error(err)
		s.Nil(resp)
		s.Contains(err.Error(), "not found")

		// Retrieve with exact case - should succeed
		resp, err = s.priceService.GetByLookupKey(s.ctx, "lowercase_key")
		s.NoError(err)
		s.NotNil(resp)
		s.Equal(price.ID, resp.Price.ID)
	})

	s.Run("lookup_key_with_different_price_types", func() {
		// Create a meter for USAGE type price
		testMeter := &meter.Meter{
			ID:        "meter-lookup-1",
			Name:      "Test Meter for Lookup",
			EventName: "api_call",
			Aggregation: meter.Aggregation{
				Type: types.AggregationCount,
			},
			BaseModel: types.GetDefaultBaseModel(s.ctx),
		}
		_ = s.meterRepo.CreateMeter(s.ctx, testMeter)

		// Create a USAGE price with lookup key
		usagePrice := &price.Price{
			ID:           "price-usage-lookup",
			Amount:       decimal.NewFromInt(700),
			Currency:     "usd",
			EntityType:   types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:     "plan-1",
			Type:         types.PRICE_TYPE_USAGE,
			MeterID:      "meter-lookup-1",
			LookupKey:    "usage_price_key",
			BillingModel: types.BILLING_MODEL_FLAT_FEE,
			BaseModel:    types.GetDefaultBaseModel(s.ctx),
		}
		_ = s.priceRepo.Create(s.ctx, usagePrice)

		// Retrieve usage price by lookup key
		resp, err := s.priceService.GetByLookupKey(s.ctx, "usage_price_key")
		s.NoError(err)
		s.NotNil(resp)
		s.Equal(usagePrice.ID, resp.Price.ID)
		s.Equal(types.PRICE_TYPE_USAGE, resp.Price.Type)
	})

	s.Run("lookup_key_with_tiered_pricing", func() {
		// Create a meter for tiered usage pricing
		testMeter := &meter.Meter{
			ID:        "meter-lookup-2",
			Name:      "Test Meter for Tiered Lookup",
			EventName: "data_transfer",
			Aggregation: meter.Aggregation{
				Type: types.AggregationSum,
			},
			BaseModel: types.GetDefaultBaseModel(s.ctx),
		}
		_ = s.meterRepo.CreateMeter(s.ctx, testMeter)

		// Create a tiered price with lookup key
		upTo10 := uint64(10)
		upTo20 := uint64(20)
		tieredPrice := &price.Price{
			ID:           "price-tiered-lookup",
			Amount:       decimal.Zero,
			Currency:     "usd",
			EntityType:   types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:     "plan-1",
			Type:         types.PRICE_TYPE_USAGE,
			MeterID:      "meter-lookup-2",
			LookupKey:    "tiered_price_key",
			BillingModel: types.BILLING_MODEL_TIERED,
			TierMode:     types.BILLING_TIER_SLAB,
			Tiers: []price.PriceTier{
				{
					UpTo:       &upTo10,
					UnitAmount: decimal.NewFromInt(50),
				},
				{
					UpTo:       &upTo20,
					UnitAmount: decimal.NewFromInt(40),
				},
				{
					UnitAmount: decimal.NewFromInt(30),
				},
			},
			BaseModel: types.GetDefaultBaseModel(s.ctx),
		}
		_ = s.priceRepo.Create(s.ctx, tieredPrice)

		// Retrieve tiered price by lookup key
		resp, err := s.priceService.GetByLookupKey(s.ctx, "tiered_price_key")
		s.NoError(err)
		s.NotNil(resp)
		s.Equal(tieredPrice.ID, resp.Price.ID)
		s.Equal(types.BILLING_MODEL_TIERED, resp.Price.BillingModel)
		s.Len(resp.Price.Tiers, 3)
	})

	s.Run("lookup_key_with_metadata", func() {
		// Create a price with metadata and lookup key
		priceWithMeta := &price.Price{
			ID:         "price-meta-lookup",
			Amount:     decimal.NewFromInt(800),
			Currency:   "usd",
			EntityType: types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:   "plan-1",
			LookupKey:  "meta_price_key",
			Metadata: price.JSONBMetadata{
				"category":    "premium",
				"description": "Premium pricing tier",
			},
			BaseModel: types.GetDefaultBaseModel(s.ctx),
		}
		_ = s.priceRepo.Create(s.ctx, priceWithMeta)

		// Retrieve price with metadata by lookup key
		resp, err := s.priceService.GetByLookupKey(s.ctx, "meta_price_key")
		s.NoError(err)
		s.NotNil(resp)
		s.Equal(priceWithMeta.ID, resp.Price.ID)
		s.Equal("premium", resp.Price.Metadata["category"])
		s.Equal("Premium pricing tier", resp.Price.Metadata["description"])
	})
}

func (s *PriceServiceSuite) TestCreateBulkPrice_EntityPriceLimitValidation() {
	// Create a plan first so that prices can reference it
	testPlan := &plan.Plan{
		ID:          "plan-bulk-test",
		Name:        "Test Plan for Bulk",
		Description: "A test plan for bulk price creation",
		BaseModel:   types.GetDefaultBaseModel(s.ctx),
	}
	_ = s.planRepo.Create(s.ctx, testPlan)

	amount := decimal.RequireFromString("100")

	s.Run("successful_bulk_creation_within_limit", func() {
		// Create bulk prices that are well within the limit
		req := dto.CreateBulkPriceRequest{
			Items: []dto.CreatePriceRequest{
				{
					Amount:             &amount,
					Currency:           "usd",
					EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
					EntityID:           "plan-bulk-test",
					Type:               types.PRICE_TYPE_FIXED,
					PriceUnitType:      types.PRICE_UNIT_TYPE_FIAT,
					BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
					BillingPeriodCount: 1,
					BillingModel:       types.BILLING_MODEL_FLAT_FEE,
					InvoiceCadence:     types.InvoiceCadenceAdvance,
				},
				{
					Amount:             &amount,
					Currency:           "usd",
					EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
					EntityID:           "plan-bulk-test",
					Type:               types.PRICE_TYPE_FIXED,
					PriceUnitType:      types.PRICE_UNIT_TYPE_FIAT,
					BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
					BillingPeriodCount: 1,
					BillingModel:       types.BILLING_MODEL_FLAT_FEE,
					InvoiceCadence:     types.InvoiceCadenceAdvance,
				},
			},
		}

		resp, err := s.priceService.CreateBulkPrice(s.ctx, req)
		s.NoError(err)
		s.NotNil(resp)
		s.Len(resp.Items, 2)
	})

	s.Run("bulk_creation_exceeds_limit_for_entity", func() {
		// Clear previous prices for this test to ensure clean state
		s.priceRepo.Clear()

		// Create (MAX_ACTIVE_PRICES-1) existing published prices for the plan (1 less than max)
		for i := 0; i < price.MAX_ACTIVE_PRICES-1; i++ {
			existingPrice := &price.Price{
				ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
				Amount:     decimal.NewFromInt(100),
				Currency:   "usd",
				EntityType: types.PRICE_ENTITY_TYPE_PLAN,
				EntityID:   "plan-bulk-test",
				BaseModel:  types.GetDefaultBaseModel(s.ctx),
			}
			_ = s.priceRepo.Create(s.ctx, existingPrice)
		}

		// Try to create 2 more prices (would exceed the limit)
		req := dto.CreateBulkPriceRequest{
			Items: []dto.CreatePriceRequest{
				{
					Amount:             &amount,
					Currency:           "usd",
					EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
					EntityID:           "plan-bulk-test",
					Type:               types.PRICE_TYPE_FIXED,
					PriceUnitType:      types.PRICE_UNIT_TYPE_FIAT,
					BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
					BillingPeriodCount: 1,
					BillingModel:       types.BILLING_MODEL_FLAT_FEE,
					InvoiceCadence:     types.InvoiceCadenceAdvance,
				},
				{
					Amount:             &amount,
					Currency:           "usd",
					EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
					EntityID:           "plan-bulk-test",
					Type:               types.PRICE_TYPE_FIXED,
					PriceUnitType:      types.PRICE_UNIT_TYPE_FIAT,
					BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
					BillingPeriodCount: 1,
					BillingModel:       types.BILLING_MODEL_FLAT_FEE,
					InvoiceCadence:     types.InvoiceCadenceAdvance,
				},
			},
		}

		resp, err := s.priceService.CreateBulkPrice(s.ctx, req)
		s.Error(err)
		s.Nil(resp)
		s.Contains(err.Error(), "entity has too many active prices")
	})

	s.Run("bulk_creation_at_exact_limit", func() {
		// Clear previous prices for this test
		s.priceRepo = testutil.NewInMemoryPriceStore()
		s.addonRepo.Clear()
		serviceParams := ServiceParams{
			PriceRepo:       s.priceRepo,
			MeterRepo:       s.meterRepo,
			PlanRepo:        s.planRepo,
			PlanVersionRepo: testutil.NewInMemoryPlanVersionStore(),
			AddonRepo:       s.addonRepo,
			SubRepo:         testutil.NewInMemorySubscriptionStore(),
			PriceUnitRepo:   s.priceUnitRepo,
			SettingsRepo:    testutil.NewInMemorySettingsStore(),
			Logger:          s.logger,
			DB:              testutil.NewMockPostgresClient(s.logger),
		}
		s.priceService = NewPriceService(serviceParams)

		// Create (MAX_ACTIVE_PRICES-1) existing published prices (1 less than max)
		for i := 0; i < price.MAX_ACTIVE_PRICES-1; i++ {
			existingPrice := &price.Price{
				ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
				Amount:     decimal.NewFromInt(100),
				Currency:   "usd",
				EntityType: types.PRICE_ENTITY_TYPE_PLAN,
				EntityID:   "plan-bulk-test",
				BaseModel:  types.GetDefaultBaseModel(s.ctx),
			}
			_ = s.priceRepo.Create(s.ctx, existingPrice)
		}

		// Create 1 more price (exactly at the limit)
		req := dto.CreateBulkPriceRequest{
			Items: []dto.CreatePriceRequest{
				{
					Amount:             &amount,
					Currency:           "usd",
					EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
					EntityID:           "plan-bulk-test",
					Type:               types.PRICE_TYPE_FIXED,
					PriceUnitType:      types.PRICE_UNIT_TYPE_FIAT,
					BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
					BillingPeriodCount: 1,
					BillingModel:       types.BILLING_MODEL_FLAT_FEE,
					InvoiceCadence:     types.InvoiceCadenceAdvance,
				},
			},
		}

		resp, err := s.priceService.CreateBulkPrice(s.ctx, req)
		s.NoError(err)
		s.NotNil(resp)
		s.Len(resp.Items, 1)
	})

	s.Run("bulk_creation_multiple_prices_same_entity", func() {
		// Clear previous prices for this test
		s.priceRepo = testutil.NewInMemoryPriceStore()
		s.addonRepo.Clear()
		serviceParams := ServiceParams{
			PriceRepo:       s.priceRepo,
			MeterRepo:       s.meterRepo,
			PlanRepo:        s.planRepo,
			PlanVersionRepo: testutil.NewInMemoryPlanVersionStore(),
			AddonRepo:       s.addonRepo,
			SubRepo:         testutil.NewInMemorySubscriptionStore(),
			PriceUnitRepo:   s.priceUnitRepo,
			SettingsRepo:    testutil.NewInMemorySettingsStore(),
			Logger:          s.logger,
			DB:              testutil.NewMockPostgresClient(s.logger),
		}
		s.priceService = NewPriceService(serviceParams)

		// Create (MAX_ACTIVE_PRICES-2) existing published prices so that adding 3 exceeds limit (1498+3=1501)
		for i := 0; i < price.MAX_ACTIVE_PRICES-2; i++ {
			existingPrice := &price.Price{
				ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
				Amount:     decimal.NewFromInt(100),
				Currency:   "usd",
				EntityType: types.PRICE_ENTITY_TYPE_PLAN,
				EntityID:   "plan-bulk-test",
				BaseModel:  types.GetDefaultBaseModel(s.ctx),
			}
			_ = s.priceRepo.Create(s.ctx, existingPrice)
		}

		// Try to create 3 prices in bulk (exceeding limit)
		req := dto.CreateBulkPriceRequest{
			Items: []dto.CreatePriceRequest{
				{
					Amount:             &amount,
					Currency:           "usd",
					EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
					EntityID:           "plan-bulk-test",
					Type:               types.PRICE_TYPE_FIXED,
					PriceUnitType:      types.PRICE_UNIT_TYPE_FIAT,
					BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
					BillingPeriodCount: 1,
					BillingModel:       types.BILLING_MODEL_FLAT_FEE,
					InvoiceCadence:     types.InvoiceCadenceAdvance,
				},
				{
					Amount:             &amount,
					Currency:           "usd",
					EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
					EntityID:           "plan-bulk-test",
					Type:               types.PRICE_TYPE_FIXED,
					PriceUnitType:      types.PRICE_UNIT_TYPE_FIAT,
					BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
					BillingPeriodCount: 1,
					BillingModel:       types.BILLING_MODEL_FLAT_FEE,
					InvoiceCadence:     types.InvoiceCadenceAdvance,
				},
				{
					Amount:             &amount,
					Currency:           "usd",
					EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
					EntityID:           "plan-bulk-test",
					Type:               types.PRICE_TYPE_FIXED,
					PriceUnitType:      types.PRICE_UNIT_TYPE_FIAT,
					BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
					BillingPeriodCount: 1,
					BillingModel:       types.BILLING_MODEL_FLAT_FEE,
					InvoiceCadence:     types.InvoiceCadenceAdvance,
				},
			},
		}

		resp, err := s.priceService.CreateBulkPrice(s.ctx, req)
		s.Error(err)
		s.Nil(resp)
		s.Contains(err.Error(), "entity has too many active prices")
	})

	s.Run("bulk_creation_multiple_entities_one_exceeds_limit", func() {
		// Create a second plan
		plan2 := &plan.Plan{
			ID:          "plan-bulk-test-2",
			Name:        "Test Plan 2 for Bulk",
			Description: "A second test plan",
			BaseModel:   types.GetDefaultBaseModel(s.ctx),
		}
		_ = s.planRepo.Create(s.ctx, plan2)

		// Clear previous prices for this test
		s.priceRepo = testutil.NewInMemoryPriceStore()
		s.addonRepo.Clear()
		serviceParams := ServiceParams{
			PriceRepo:       s.priceRepo,
			MeterRepo:       s.meterRepo,
			PlanRepo:        s.planRepo,
			PlanVersionRepo: testutil.NewInMemoryPlanVersionStore(),
			AddonRepo:       s.addonRepo,
			SubRepo:         testutil.NewInMemorySubscriptionStore(),
			PriceUnitRepo:   s.priceUnitRepo,
			SettingsRepo:    testutil.NewInMemorySettingsStore(),
			Logger:          s.logger,
			DB:              testutil.NewMockPostgresClient(s.logger),
		}
		s.priceService = NewPriceService(serviceParams)

		// Create MAX_ACTIVE_PRICES existing published prices for plan-bulk-test (at the limit)
		for i := 0; i < price.MAX_ACTIVE_PRICES; i++ {
			existingPrice := &price.Price{
				ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
				Amount:     decimal.NewFromInt(100),
				Currency:   "usd",
				EntityType: types.PRICE_ENTITY_TYPE_PLAN,
				EntityID:   "plan-bulk-test",
				BaseModel:  types.GetDefaultBaseModel(s.ctx),
			}
			_ = s.priceRepo.Create(s.ctx, existingPrice)
		}

		// Try to create prices for both plans - one should fail because plan-bulk-test is at limit
		req := dto.CreateBulkPriceRequest{
			Items: []dto.CreatePriceRequest{
				{
					Amount:             &amount,
					Currency:           "usd",
					EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
					EntityID:           "plan-bulk-test",
					Type:               types.PRICE_TYPE_FIXED,
					PriceUnitType:      types.PRICE_UNIT_TYPE_FIAT,
					BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
					BillingPeriodCount: 1,
					BillingModel:       types.BILLING_MODEL_FLAT_FEE,
					InvoiceCadence:     types.InvoiceCadenceAdvance,
				},
				{
					Amount:             &amount,
					Currency:           "usd",
					EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
					EntityID:           "plan-bulk-test-2",
					Type:               types.PRICE_TYPE_FIXED,
					PriceUnitType:      types.PRICE_UNIT_TYPE_FIAT,
					BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
					BillingPeriodCount: 1,
					BillingModel:       types.BILLING_MODEL_FLAT_FEE,
					InvoiceCadence:     types.InvoiceCadenceAdvance,
				},
			},
		}

		resp, err := s.priceService.CreateBulkPrice(s.ctx, req)
		s.Error(err)
		s.Nil(resp)
		s.Contains(err.Error(), "entity has too many active prices")
		// The error should contain details about the entity that exceeded the limit
		// Check error details if available, or just verify the error type
	})

	s.Run("bulk_creation_with_skip_entity_validation", func() {
		// Clear previous prices for this test
		s.priceRepo = testutil.NewInMemoryPriceStore()
		s.addonRepo.Clear()
		serviceParams := ServiceParams{
			PriceRepo:       s.priceRepo,
			MeterRepo:       s.meterRepo,
			PlanRepo:        s.planRepo,
			PlanVersionRepo: testutil.NewInMemoryPlanVersionStore(),
			AddonRepo:       s.addonRepo,
			SubRepo:         testutil.NewInMemorySubscriptionStore(),
			PriceUnitRepo:   s.priceUnitRepo,
			SettingsRepo:    testutil.NewInMemorySettingsStore(),
			Logger:          s.logger,
			DB:              testutil.NewMockPostgresClient(s.logger),
		}
		s.priceService = NewPriceService(serviceParams)

		// Create (MAX_ACTIVE_PRICES-1) existing published prices
		for i := 0; i < price.MAX_ACTIVE_PRICES-1; i++ {
			existingPrice := &price.Price{
				ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
				Amount:     decimal.NewFromInt(100),
				Currency:   "usd",
				EntityType: types.PRICE_ENTITY_TYPE_PLAN,
				EntityID:   "plan-bulk-test",
				BaseModel:  types.GetDefaultBaseModel(s.ctx),
			}
			_ = s.priceRepo.Create(s.ctx, existingPrice)
		}

		// Create 2 more prices with SkipEntityValidation = true (should bypass limit check)
		req := dto.CreateBulkPriceRequest{
			Items: []dto.CreatePriceRequest{
				{
					Amount:               &amount,
					Currency:             "usd",
					EntityType:           types.PRICE_ENTITY_TYPE_PLAN,
					EntityID:             "plan-bulk-test",
					Type:                 types.PRICE_TYPE_FIXED,
					PriceUnitType:        types.PRICE_UNIT_TYPE_FIAT,
					BillingPeriod:        types.BILLING_PERIOD_MONTHLY,
					BillingPeriodCount:   1,
					BillingModel:         types.BILLING_MODEL_FLAT_FEE,
					InvoiceCadence:       types.InvoiceCadenceAdvance,
					SkipEntityValidation: true,
				},
				{
					Amount:               &amount,
					Currency:             "usd",
					EntityType:           types.PRICE_ENTITY_TYPE_PLAN,
					EntityID:             "plan-bulk-test",
					Type:                 types.PRICE_TYPE_FIXED,
					PriceUnitType:        types.PRICE_UNIT_TYPE_FIAT,
					BillingPeriod:        types.BILLING_PERIOD_MONTHLY,
					BillingPeriodCount:   1,
					BillingModel:         types.BILLING_MODEL_FLAT_FEE,
					InvoiceCadence:       types.InvoiceCadenceAdvance,
					SkipEntityValidation: true,
				},
			},
		}

		resp, err := s.priceService.CreateBulkPrice(s.ctx, req)
		s.NoError(err)
		s.NotNil(resp)
		s.Len(resp.Items, 2)
	})

	s.Run("bulk_creation_mixed_skip_validation", func() {
		// Clear previous prices for this test
		s.priceRepo = testutil.NewInMemoryPriceStore()
		s.addonRepo.Clear()
		serviceParams := ServiceParams{
			PriceRepo:       s.priceRepo,
			MeterRepo:       s.meterRepo,
			PlanRepo:        s.planRepo,
			PlanVersionRepo: testutil.NewInMemoryPlanVersionStore(),
			AddonRepo:       s.addonRepo,
			SubRepo:         testutil.NewInMemorySubscriptionStore(),
			PriceUnitRepo:   s.priceUnitRepo,
			SettingsRepo:    testutil.NewInMemorySettingsStore(),
			Logger:          s.logger,
			DB:              testutil.NewMockPostgresClient(s.logger),
		}
		s.priceService = NewPriceService(serviceParams)

		// Create 999 existing prices
		for i := 0; i < 999; i++ {
			existingPrice := &price.Price{
				ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
				Amount:     decimal.NewFromInt(100),
				Currency:   "usd",
				EntityType: types.PRICE_ENTITY_TYPE_PLAN,
				EntityID:   "plan-bulk-test",
				BaseModel:  types.GetDefaultBaseModel(s.ctx),
			}
			_ = s.priceRepo.Create(s.ctx, existingPrice)
		}

		// Create prices with mixed SkipEntityValidation flags
		// First item skips validation, so all items for this entity should skip validation
		// Even though second item has SkipEntityValidation=false, validation is skipped because first item has it true
		req := dto.CreateBulkPriceRequest{
			Items: []dto.CreatePriceRequest{
				{
					Amount:               &amount,
					Currency:             "usd",
					EntityType:           types.PRICE_ENTITY_TYPE_PLAN,
					EntityID:             "plan-bulk-test",
					Type:                 types.PRICE_TYPE_FIXED,
					PriceUnitType:        types.PRICE_UNIT_TYPE_FIAT,
					BillingPeriod:        types.BILLING_PERIOD_MONTHLY,
					BillingPeriodCount:   1,
					BillingModel:         types.BILLING_MODEL_FLAT_FEE,
					InvoiceCadence:       types.InvoiceCadenceAdvance,
					SkipEntityValidation: true, // First item skips validation
				},
				{
					Amount:               &amount,
					Currency:             "usd",
					EntityType:           types.PRICE_ENTITY_TYPE_PLAN,
					EntityID:             "plan-bulk-test",
					Type:                 types.PRICE_TYPE_FIXED,
					PriceUnitType:        types.PRICE_UNIT_TYPE_FIAT,
					BillingPeriod:        types.BILLING_PERIOD_MONTHLY,
					BillingPeriodCount:   1,
					BillingModel:         types.BILLING_MODEL_FLAT_FEE,
					InvoiceCadence:       types.InvoiceCadenceAdvance,
					SkipEntityValidation: false, // This doesn't matter - first item already skipped validation
				},
			},
		}

		resp, err := s.priceService.CreateBulkPrice(s.ctx, req)
		s.NoError(err)
		s.NotNil(resp)
		s.Len(resp.Items, 2)
	})
}

// TestCreateBulkPrice_EntityExistenceValidation covers the VAPT fix: bulk
// creation must reject items whose entity_id doesn't exist (mirroring the
// single CreatePrice path), except when SkipEntityValidation is set — which
// preserves the escape hatch used by generic-integration and internal callers.
func (s *PriceServiceSuite) TestCreateBulkPrice_EntityExistenceValidation() {
	// Fresh price/plan stores so nothing bleeds in from earlier tests.
	s.priceRepo = testutil.NewInMemoryPriceStore()
	s.planRepo = testutil.NewInMemoryPlanStore()
	s.priceService = NewPriceService(ServiceParams{
		PriceRepo:       s.priceRepo,
		MeterRepo:       s.meterRepo,
		PlanRepo:        s.planRepo,
		PlanVersionRepo: testutil.NewInMemoryPlanVersionStore(),
		AddonRepo:       s.addonRepo,
		SubRepo:         testutil.NewInMemorySubscriptionStore(),
		PriceUnitRepo:   s.priceUnitRepo,
		SettingsRepo:    testutil.NewInMemorySettingsStore(),
		Logger:          s.logger,
		DB:              testutil.NewMockPostgresClient(s.logger),
	})

	// Only plan-existing gets created; plan-missing is intentionally absent.
	planExisting := &plan.Plan{
		ID:        "plan-existing",
		Name:      "Existing Plan",
		BaseModel: types.GetDefaultBaseModel(s.ctx),
	}
	s.NoError(s.planRepo.Create(s.ctx, planExisting))

	amount := decimal.RequireFromString("100")
	mkItem := func(entityID string, skipValidation bool) dto.CreatePriceRequest {
		return dto.CreatePriceRequest{
			Amount:               &amount,
			Currency:             "usd",
			EntityType:           types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:             entityID,
			Type:                 types.PRICE_TYPE_FIXED,
			PriceUnitType:        types.PRICE_UNIT_TYPE_FIAT,
			BillingPeriod:        types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount:   1,
			BillingModel:         types.BILLING_MODEL_FLAT_FEE,
			InvoiceCadence:       types.InvoiceCadenceAdvance,
			SkipEntityValidation: skipValidation,
		}
	}

	s.Run("missing_entity_rejected", func() {
		req := dto.CreateBulkPriceRequest{
			Items: []dto.CreatePriceRequest{mkItem("plan-missing", false)},
		}
		resp, err := s.priceService.CreateBulkPrice(s.ctx, req)
		s.Require().Error(err, "bulk create for non-existent entity must be rejected")
		s.Nil(resp)
		s.Contains(err.Error(), "plan not found")

		// Nothing persisted.
		filter := types.NewNoLimitPriceFilter().WithEntityIDs([]string{"plan-missing"})
		count, cerr := s.priceRepo.Count(s.ctx, filter)
		s.NoError(cerr)
		s.Equal(0, count, "no price row should exist for the missing entity")
	})

	s.Run("mixed_batch_missing_entity_rejects_whole_batch", func() {
		// One existing + one missing. Whole batch must fail (tx wrapping).
		req := dto.CreateBulkPriceRequest{
			Items: []dto.CreatePriceRequest{
				mkItem("plan-existing", false),
				mkItem("plan-missing", false),
			},
		}
		resp, err := s.priceService.CreateBulkPrice(s.ctx, req)
		s.Require().Error(err)
		s.Nil(resp)

		// No prices persisted for either entity — validation runs before tx.
		filter := types.NewNoLimitPriceFilter().WithEntityIDs([]string{"plan-existing", "plan-missing"})
		count, cerr := s.priceRepo.Count(s.ctx, filter)
		s.NoError(cerr)
		s.Equal(0, count)
	})

	s.Run("skip_entity_validation_bypasses_check", func() {
		req := dto.CreateBulkPriceRequest{
			Items: []dto.CreatePriceRequest{mkItem("plan-missing", true)},
		}
		resp, err := s.priceService.CreateBulkPrice(s.ctx, req)
		s.Require().NoError(err, "SkipEntityValidation must still bypass the check for internal callers")
		s.Require().NotNil(resp)
		s.Len(resp.Items, 1)
	})

	s.Run("existing_entity_ok", func() {
		req := dto.CreateBulkPriceRequest{
			Items: []dto.CreatePriceRequest{mkItem("plan-existing", false)},
		}
		resp, err := s.priceService.CreateBulkPrice(s.ctx, req)
		s.Require().NoError(err)
		s.Require().NotNil(resp)
		s.Len(resp.Items, 1)
	})
}

// A tenant with custom currencies restricts prices to those currencies or its
// default fiat currency.
func (s *PriceServiceSuite) TestCreatePrice_CustomCurrencyEnforcement() {
	settingsStore := testutil.NewInMemorySettingsStore()

	cfg := types.CustomCurrencyConfig{
		CustomCurrencies: map[string]types.CustomCurrencyDefinition{
			"mac": {
				Name:   "MoEngage AI Credits",
				Symbol: "MAC",
				FiatConversionFactors: map[string]decimal.Decimal{
					"usd": decimal.NewFromFloat(0.1),
					"inr": decimal.NewFromFloat(8.5),
				},
			},
		},
		DefaultFiatCurrency: "usd",
	}
	s.NoError(cfg.Validate())
	value, err := utils.ToMap(cfg)
	s.NoError(err)
	s.NoError(settingsStore.Create(s.ctx, &settings.Setting{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SETTING),
		Key:           types.SettingKeyCustomCurrencyConfig,
		Value:         value,
		EnvironmentID: types.GetEnvironmentID(s.ctx),
		BaseModel:     types.GetDefaultBaseModel(s.ctx),
	}))

	priceSvc := NewPriceService(ServiceParams{
		PriceRepo:       s.priceRepo,
		MeterRepo:       s.meterRepo,
		PlanRepo:        s.planRepo,
		PlanVersionRepo: testutil.NewInMemoryPlanVersionStore(),
		AddonRepo:       s.addonRepo,
		SubRepo:         testutil.NewInMemorySubscriptionStore(),
		PriceUnitRepo:   s.priceUnitRepo,
		FeatureRepo:     s.featureRepo,
		SettingsRepo:    settingsStore,
		Logger:          s.logger,
		DB:              testutil.NewMockPostgresClient(s.logger),
	})

	testPlan := &plan.Plan{ID: "plan-cc", Name: "Custom Currency Plan", BaseModel: types.GetDefaultBaseModel(s.ctx)}
	s.NoError(s.planRepo.Create(s.ctx, testPlan))

	tests := []struct {
		name     string
		currency string
		wantErr  bool
	}{
		{name: "configured custom currency is allowed", currency: "mac"},
		{name: "default fiat currency is allowed", currency: "usd"},
		{name: "a mapped fiat currency is allowed even though it is not the default", currency: "inr"},
		{name: "unconfigured currency is rejected", currency: "eur", wantErr: true},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			amount := decimal.NewFromInt(100)
			_, err := priceSvc.CreatePrice(s.ctx, dto.CreatePriceRequest{
				Amount:             &amount,
				Currency:           tt.currency,
				EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
				EntityID:           testPlan.ID,
				Type:               types.PRICE_TYPE_FIXED,
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingModel:       types.BILLING_MODEL_FLAT_FEE,
				InvoiceCadence:     types.InvoiceCadenceArrear,
			})
			if tt.wantErr {
				s.Error(err)
				return
			}
			s.NoError(err)
		})
	}
}

// Accepting any mapped fiat is only safe if every custom currency reaches all of them,
// so a factor present in one and missing from another is rejected outright.
func (s *PriceServiceSuite) TestCustomCurrencyConfig_FiatFactorsMustMatchAcrossCurrencies() {
	cfg := types.CustomCurrencyConfig{
		CustomCurrencies: map[string]types.CustomCurrencyDefinition{
			"mac": {
				Name:   "MoEngage AI Credits",
				Symbol: "MAC",
				FiatConversionFactors: map[string]decimal.Decimal{
					"usd": decimal.NewFromFloat(0.1),
					"inr": decimal.NewFromFloat(8.5),
				},
			},
			"fxp": {
				Name:                  "Flexprice Credits",
				Symbol:                "FXP",
				FiatConversionFactors: map[string]decimal.Decimal{"usd": decimal.NewFromFloat(0.2)},
			},
		},
		DefaultFiatCurrency: "usd",
	}

	err := cfg.Validate()
	s.Error(err)
	s.Contains(err.Error(), "inr")
}

// Equal-sized but different factor sets are still a mismatch.
func (s *PriceServiceSuite) TestCustomCurrencyConfig_DisjointFiatSetsRejected() {
	cfg := types.CustomCurrencyConfig{
		CustomCurrencies: map[string]types.CustomCurrencyDefinition{
			"mac": {
				Name:   "MoEngage AI Credits",
				Symbol: "MAC",
				FiatConversionFactors: map[string]decimal.Decimal{
					"usd": decimal.NewFromFloat(0.1),
					"inr": decimal.NewFromFloat(8.5),
				},
			},
			"fxp": {
				Name:   "Flexprice Credits",
				Symbol: "FXP",
				FiatConversionFactors: map[string]decimal.Decimal{
					"usd": decimal.NewFromFloat(0.2),
					"eur": decimal.NewFromFloat(0.9),
				},
			},
		},
		DefaultFiatCurrency: "usd",
	}

	s.Error(cfg.Validate())
}

// Matching sets across currencies are accepted.
func (s *PriceServiceSuite) TestCustomCurrencyConfig_MatchingFiatSetsAccepted() {
	factors := func() map[string]decimal.Decimal {
		return map[string]decimal.Decimal{
			"usd": decimal.NewFromFloat(0.1),
			"inr": decimal.NewFromFloat(8.5),
		}
	}
	cfg := types.CustomCurrencyConfig{
		CustomCurrencies: map[string]types.CustomCurrencyDefinition{
			"mac": {Name: "MoEngage AI Credits", Symbol: "MAC", FiatConversionFactors: factors()},
			"fxp": {Name: "Flexprice Credits", Symbol: "FXP", FiatConversionFactors: factors()},
		},
		DefaultFiatCurrency: "usd",
	}

	s.NoError(cfg.Validate())
}

// The rejection names the supported currencies in two groups, not one merged list.
func (s *PriceServiceSuite) TestEnforceCurrency_ErrorReportsBothGroups() {
	cfg := types.CustomCurrencyConfig{
		CustomCurrencies: map[string]types.CustomCurrencyDefinition{
			"mac": {
				Name:   "MoEngage AI Credits",
				Symbol: "MAC",
				FiatConversionFactors: map[string]decimal.Decimal{
					"usd": decimal.NewFromFloat(0.1),
					"inr": decimal.NewFromFloat(8.5),
				},
			},
		},
		DefaultFiatCurrency: "usd",
	}
	s.NoError(cfg.Validate())

	err := cfg.EnforceCurrency("eur")
	s.Require().Error(err)
	s.Contains(err.Error(), "eur", "the rejected currency is named")

	hint := strings.Join(cockroachErrors.GetAllHints(err), " ")
	s.Contains(hint, "Supported custom currencies: mac")
	s.Contains(hint, "Supported fiat currencies: inr, usd")
}

// An environment with no custom currencies still rejects codes that are not real
// currencies. Length is the only thing every other validator checks, so without this
// a custom code configured in one environment is accepted in a fresh one.
func (s *PriceServiceSuite) TestEnforceCurrency_UnconfiguredEnvironmentAllowsOnlyKnownFiat() {
	var cfg types.CustomCurrencyConfig

	s.NoError(cfg.EnforceCurrency("eur"))
	s.NoError(cfg.EnforceCurrency("USD"), "matching is case-insensitive")

	for _, currency := range []string{"mac", "zzz", "anything"} {
		err := cfg.EnforceCurrency(currency)
		s.Require().Error(err, "%s is not a known fiat currency", currency)
		s.Contains(err.Error(), strings.ToLower(currency))
	}
}

type pricingShape struct {
	model types.BillingModel
	mode  types.BillingTier
}

var pricingShapes = map[string]pricingShape{
	"flat":    {types.BILLING_MODEL_FLAT_FEE, ""},
	"package": {types.BILLING_MODEL_PACKAGE, ""},
	"volume":  {types.BILLING_MODEL_TIERED, types.BILLING_TIER_VOLUME},
	"slab":    {types.BILLING_MODEL_TIERED, types.BILLING_TIER_SLAB},
}

var testTiers = []dto.CreatePriceTier{
	{UpTo: lo.ToPtr(uint64(720)), UnitAmount: decimal.RequireFromString("3.6")},
	{UpTo: nil, UnitAmount: decimal.RequireFromString("4.5")},
}

func shapedPrice(s pricingShape, unit types.PriceUnitType) *price.Price {
	p := &price.Price{
		ID: "price_1", Currency: "usd", Type: types.PRICE_TYPE_USAGE, MeterID: "meter_1",
		BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1, InvoiceCadence: types.InvoiceCadenceArrear,
		EntityType: types.PRICE_ENTITY_TYPE_PLAN, EntityID: "plan_1", PriceUnitType: unit,
		BillingModel: s.model, TierMode: s.mode, Amount: decimal.NewFromInt(3),
		Tiers:             price.JSONBTiers{{UpTo: nil, UnitAmount: decimal.NewFromInt(1)}},
		TransformQuantity: price.JSONBTransformQuantity{DivideBy: 10, Round: types.ROUND_UP},
	}
	if unit == types.PRICE_UNIT_TYPE_CUSTOM {
		p.PriceUnit = lo.ToPtr("crd")
		p.PriceUnitAmount = lo.ToPtr(decimal.NewFromInt(3))
		p.PriceUnitTiers = p.Tiers
		p.Tiers = nil
	}
	return p
}

// shapedOverride is the payload the dashboard sends to move a price to shape s.
func shapedOverride(s pricingShape, unit types.PriceUnitType) dto.OverrideLineItemRequest {
	o := dto.OverrideLineItemRequest{PriceID: "price_1", BillingModel: s.model, TierMode: s.mode}
	custom := unit == types.PRICE_UNIT_TYPE_CUSTOM
	switch {
	case s.model == types.BILLING_MODEL_TIERED && custom:
		o.PriceUnitTiers = testTiers
	case s.model == types.BILLING_MODEL_TIERED:
		o.Tiers = testTiers
	case custom:
		o.PriceUnitAmount = lo.ToPtr(decimal.RequireFromString("3.6"))
	default:
		o.Amount = lo.ToPtr(decimal.RequireFromString("3.6"))
	}
	if s.model == types.BILLING_MODEL_PACKAGE {
		o.TransformQuantity = &price.TransformQuantity{DivideBy: 60, Round: types.ROUND_UP}
	}
	return o
}

func TestBillingModelChange_AnyToAny(t *testing.T) {
	for _, unit := range []types.PriceUnitType{types.PRICE_UNIT_TYPE_FIAT, types.PRICE_UNIT_TYPE_CUSTOM} {
		for fromName, from := range pricingShapes {
			for toName, to := range pricingShapes {
				t.Run(string(unit)+"/"+fromName+"_to_"+toName, func(t *testing.T) {
					existing := shapedPrice(from, unit)
					o := shapedOverride(to, unit)

					priceMap := map[string]*dto.PriceResponse{existing.ID: {Price: existing}}
					lineItems := map[string]*subscription.SubscriptionLineItem{existing.ID: {PriceID: existing.ID}}
					require.NoError(t, o.Validate(priceMap, lineItems, "plan_1"))
					req, err := buildOverridePriceRequest(priceMap[existing.ID], o, "subs_1")
					require.NoError(t, err)
					require.NoError(t, req.Validate())
					require.Equal(t, to.model, req.BillingModel)
					require.Equal(t, to.mode, req.TierMode)

					update := dto.UpdatePriceRequest{
						BillingModel: o.BillingModel, TierMode: o.TierMode, Amount: o.Amount, Tiers: o.Tiers,
						PriceUnitAmount: o.PriceUnitAmount, PriceUnitTiers: o.PriceUnitTiers, TransformQuantity: o.TransformQuantity,
					}
					require.NoError(t, update.ValidateAgainst(existing))
					created := update.ToCreatePriceRequest(existing)
					require.NoError(t, created.Validate())
					require.Equal(t, to.model, created.BillingModel)
					require.Equal(t, to.mode, created.TierMode)
				})
			}
		}
	}
}

func TestBillingModelChange_Rejects(t *testing.T) {
	flat := shapedPrice(pricingShapes["flat"], types.PRICE_UNIT_TYPE_FIAT)

	tests := []struct {
		name     string
		existing *price.Price
		override dto.OverrideLineItemRequest
		wantErr  string
	}{
		// The payload the line item edit dialog sent for "Slab Tiered" on a flat price.
		{"tiers on a flat price", flat, dto.OverrideLineItemRequest{Tiers: testTiers}, "tiers can only be set on a TIERED price"},
		{"tiered without tier mode", flat, dto.OverrideLineItemRequest{BillingModel: types.BILLING_MODEL_TIERED, Tiers: testTiers}, "tier_mode is required"},
		{"amount only on a tiered price", shapedPrice(pricingShapes["slab"], types.PRICE_UNIT_TYPE_FIAT), dto.OverrideLineItemRequest{Amount: lo.ToPtr(decimal.NewFromInt(4))}, "amount cannot be set on a TIERED price"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.override.PriceID = tt.existing.ID
			priceMap := map[string]*dto.PriceResponse{tt.existing.ID: {Price: tt.existing}}
			lineItems := map[string]*subscription.SubscriptionLineItem{tt.existing.ID: {PriceID: tt.existing.ID}}
			require.ErrorContains(t, tt.override.Validate(priceMap, lineItems, "plan_1"), tt.wantErr)
		})
	}

	update := dto.UpdatePriceRequest{BillingModel: types.BILLING_MODEL_FLAT_FEE}
	require.ErrorContains(t, update.ValidateAgainst(shapedPrice(pricingShapes["slab"], types.PRICE_UNIT_TYPE_FIAT)), "amount is required")
}

func (s *PriceServiceSuite) TestCreatePrice_FixedWithoutStartDateReturnsWarning() {
	_ = s.planRepo.Create(s.ctx, &plan.Plan{ID: "plan-warn", Name: "Warn Plan", BaseModel: types.GetDefaultBaseModel(s.ctx)})
	amount := decimal.RequireFromString("8000")
	req := dto.CreatePriceRequest{
		Amount:             &amount,
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           "plan-warn",
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
	}

	resp, err := s.priceService.CreatePrice(s.ctx, req)
	s.Require().NoError(err)
	s.True(resp.Price.StartDate.Equal(price.DefaultFixedPriceStartDate()))
	s.Len(resp.Warnings, 1)

	start := time.Date(2026, time.October, 21, 18, 30, 0, 0, time.UTC)
	req.StartDate = &start
	resp, err = s.priceService.CreatePrice(s.ctx, req)
	s.Require().NoError(err)
	s.True(resp.Price.StartDate.Equal(start))
	s.Empty(resp.Warnings)
}

func (s *PriceServiceSuite) TestLatestPlanPublication() {
	ctx := s.ctx
	p := &plan.Plan{
		ID:            types.GenerateUUIDWithPrefix("plan"),
		Name:          "Growth",
		BaseModel:     types.GetDefaultBaseModel(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
	}
	s.Require().NoError(s.planRepo.Create(ctx, p))
	sub := &subscription.Subscription{
		ID:                 types.GenerateUUIDWithPrefix("subs"),
		PricingMode:        types.SubscriptionPricingLatest,
		Currency:           "USD",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		SubscriptionStatus: types.SubscriptionStatusDraft,
		PlanID:             p.ID,
		BaseModel:          types.GetDefaultBaseModel(ctx),
		EnvironmentID:      p.EnvironmentID,
	}
	now := clock.Now()
	past := now.Add(-time.Hour)
	req := dto.CreatePriceRequest{
		Amount:             lo.ToPtr(decimal.NewFromInt(100)),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           p.ID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		StartDate:          &past,
	}
	existing, err := s.priceService.CreatePrice(ctx, req)
	s.Require().NoError(err)
	s.Require().NoError(s.serviceParams.SubRepo.Create(ctx, sub))
	_, err = s.priceService.CreatePrice(ctx, req)
	s.Require().True(ierr.IsValidation(err), "%v", err)

	// Inside the old rate's interval so only the Latest backdating rule rejects it.
	retroactive := past.Add(30 * time.Minute)
	_, err = s.priceService.UpdatePrice(ctx, existing.ID, dto.UpdatePriceRequest{
		Amount:        lo.ToPtr(decimal.NewFromInt(160)),
		EffectiveFrom: &retroactive,
	})
	s.Require().True(ierr.IsValidation(err), "%v", err)
	err = s.priceService.DeletePrice(ctx, existing.ID, dto.DeletePriceRequest{EndDate: &retroactive})
	s.Require().True(ierr.IsValidation(err), "%v", err)

	req.StartDate = nil
	v1, err := s.priceService.CreatePrice(ctx, req)
	s.Require().NoError(err)
	s.Require().NotNil(v1.StartDate)
	s.False(v1.StartDate.Before(now))
	future := now.AddDate(0, 1, 0)
	params := s.serviceParams
	params.GroupRepo = testutil.NewInMemoryGroupStore()
	change := dto.UpdatePriceRequest{
		Amount:        lo.ToPtr(decimal.NewFromInt(160)),
		EffectiveFrom: &future,
		GroupID:       lo.ToPtr("missing-group"),
	}
	_, err = NewPriceService(params).UpdatePrice(ctx, v1.ID, change)
	s.Require().ErrorContains(err, "groups not found")
	original, err := s.priceRepo.Get(ctx, v1.ID)
	s.Require().NoError(err)
	s.Require().Nil(original.EndDate)
	s.Empty(original.GroupID)

	change.GroupID = nil
	v2, err := s.priceService.UpdatePrice(ctx, v1.ID, change)
	s.Require().NoError(err)
	s.Equal(v1.ID, v2.ParentPriceID)
	s.True(v2.StartDate.Equal(future))
	history, err := s.priceRepo.Get(ctx, v1.ID)
	s.Require().NoError(err)
	s.Require().NotNil(history.EndDate)
	s.True(history.EndDate.Equal(future))
	s.True(history.Amount.Equal(decimal.NewFromInt(100)))
}

func (s *PriceServiceSuite) TestLatestBackdatingMatchesBilledPrices() {
	ctx := s.ctx
	p := &plan.Plan{
		ID: types.GenerateUUIDWithPrefix("plan"), Name: "Regional",
		BaseModel: types.GetDefaultBaseModel(ctx), EnvironmentID: types.GetEnvironmentID(ctx),
	}
	s.Require().NoError(s.planRepo.Create(ctx, p))
	sub := &subscription.Subscription{
		ID: types.GenerateUUIDWithPrefix("subs"), PlanID: p.ID, Currency: "USD",
		PricingMode: types.SubscriptionPricingLatest, SubscriptionStatus: types.SubscriptionStatusDraft,
		BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1,
		BaseModel: types.GetDefaultBaseModel(ctx), EnvironmentID: p.EnvironmentID,
	}
	s.Require().NoError(s.serviceParams.SubRepo.Create(ctx, sub))
	past := clock.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name     string
		currency string
		period   types.BillingPeriod
		count    int
		reject   bool
	}{
		{"matching recurring", "usd", types.BILLING_PERIOD_MONTHLY, 1, true},
		{"different currency", "eur", types.BILLING_PERIOD_MONTHLY, 1, false},
		{"different period", "usd", types.BILLING_PERIOD_QUARTER, 1, false},
		{"different count", "usd", types.BILLING_PERIOD_MONTHLY, 2, false},
		{"same currency setup fee", "usd", types.BILLING_PERIOD_ONETIME, 1, true},
		{"different currency setup fee", "eur", types.BILLING_PERIOD_ONETIME, 1, false},
	} {
		s.Run(tc.name, func() {
			req := dto.CreatePriceRequest{
				EntityID: p.ID, EntityType: types.PRICE_ENTITY_TYPE_PLAN, Type: types.PRICE_TYPE_FIXED,
				BillingPeriod: tc.period, BillingPeriodCount: tc.count, Currency: tc.currency,
				Amount: lo.ToPtr(decimal.NewFromInt(100)), BillingModel: types.BILLING_MODEL_FLAT_FEE,
				InvoiceCadence: types.InvoiceCadenceAdvance, StartDate: &past,
			}
			rate, err := s.priceService.CreatePrice(ctx, req)
			if tc.reject {
				s.Require().True(ierr.IsValidation(err), "%v", err)
				return
			}
			s.Require().NoError(err)
			stale := rate.Price.CopyWith(ctx, nil)
			end := past.Add(30 * time.Minute)
			s.Require().NoError(s.priceService.DeletePrice(ctx, rate.ID, dto.DeletePriceRequest{EndDate: &end}))

			// A second request read the open price before the first one committed.
			err = s.serviceParams.DB.WithTx(ctx, func(txCtx context.Context) error {
				_, err := s.priceService.(*priceService).checkPlanTermination(txCtx, stale, nil)
				return err
			})
			s.Require().ErrorContains(err, "already terminated")
			stored, err := s.priceRepo.Get(ctx, rate.ID)
			s.Require().NoError(err)
			s.Require().NotNil(stored.EndDate)
			s.True(stored.EndDate.Equal(end))
		})
	}
}

// Every plan usage price write puts the plan on the version after its latest published one, so the
// subscriptions created from then on are on the version that will publish the change. Only usage
// prices are published, so a fixed price write keeps the plan on its version.
func (s *PriceServiceSuite) TestPlanPriceWritesMovePlanToNextVersion() {
	ctx := s.ctx
	create := func(req dto.CreatePriceRequest, _ string) error {
		_, err := s.priceService.CreatePrice(ctx, req)
		return err
	}
	update := func(_ dto.CreatePriceRequest, priceID string) error {
		_, err := s.priceService.UpdatePrice(ctx, priceID, dto.UpdatePriceRequest{Amount: lo.ToPtr(decimal.NewFromInt(160))})
		return err
	}
	remove := func(_ dto.CreatePriceRequest, priceID string) error {
		return s.priceService.DeletePrice(ctx, priceID, dto.DeletePriceRequest{})
	}
	tests := []struct {
		name          string
		priceType     types.PriceType
		latestVersion int
		planVersion   int
		write         func(req dto.CreatePriceRequest, priceID string) error
		wantVersion   int
	}{
		{"usage create on a plan never published", types.PRICE_TYPE_USAGE, 0, 0, create, 1},
		{"usage create after version 2 is published", types.PRICE_TYPE_USAGE, 2, 2, create, 3},
		{"usage create while already on the next version", types.PRICE_TYPE_USAGE, 2, 3, create, 3},
		{"usage critical update after version 2 is published", types.PRICE_TYPE_USAGE, 2, 2, update, 3},
		{"usage delete after version 2 is published", types.PRICE_TYPE_USAGE, 2, 2, remove, 3},
		{"fixed create on a plan never published", types.PRICE_TYPE_FIXED, 0, 0, create, 0},
		{"fixed create after version 2 is published", types.PRICE_TYPE_FIXED, 2, 2, create, 2},
		{"fixed critical update after version 2 is published", types.PRICE_TYPE_FIXED, 2, 2, update, 2},
		{"fixed delete after version 2 is published", types.PRICE_TYPE_FIXED, 2, 2, remove, 2},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			s.SetupTest()
			planID := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PLAN)
			s.Require().NoError(s.planRepo.Create(ctx, &plan.Plan{
				ID: planID, Name: "Growth", BaseModel: types.GetDefaultBaseModel(ctx), EnvironmentID: types.GetEnvironmentID(ctx),
			}))
			req := planFlatFeeRequest(planID)
			if tc.priceType == types.PRICE_TYPE_USAGE {
				s.Require().NoError(s.meterRepo.CreateMeter(ctx, &meter.Meter{
					ID: "meter-version", Name: "API calls", EventName: "api_call",
					Aggregation: meter.Aggregation{Type: types.AggregationCount}, BaseModel: types.GetDefaultBaseModel(ctx),
				}))
				req.Type = types.PRICE_TYPE_USAGE
				req.MeterID = "meter-version"
				req.InvoiceCadence = types.InvoiceCadenceArrear
			}
			existing, err := s.priceService.CreatePrice(ctx, req)
			s.Require().NoError(err)
			if tc.latestVersion > 0 {
				s.Require().NoError(s.serviceParams.PlanVersionRepo.Create(ctx, &planversion.PlanVersion{
					ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PLAN_VERSION), PlanID: planID, Version: tc.latestVersion,
					Audience: types.PlanVersionAudienceEveryone, PublishedAt: clock.Now(),
					EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
				}))
			}
			s.Require().NoError(s.planRepo.SetVersion(ctx, planID, tc.planVersion))

			s.Require().NoError(tc.write(req, existing.ID))

			version, err := s.planRepo.GetVersion(ctx, planID)
			s.Require().NoError(err)
			s.Equal(tc.wantVersion, version)
		})
	}
}

func planFlatFeeRequest(planID string) dto.CreatePriceRequest {
	return dto.CreatePriceRequest{
		Amount:             lo.ToPtr(decimal.NewFromInt(100)),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           planID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
	}
}
