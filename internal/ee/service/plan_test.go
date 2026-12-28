package service

import (
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/feature"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

type PlanServiceSuite struct {
	testutil.BaseServiceTestSuite
	service PlanService
	params  ServiceParams
}

func TestPlanService(t *testing.T) {
	suite.Run(t, new(PlanServiceSuite))
}

func (s *PlanServiceSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.params = ServiceParams{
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
		CreditGrantRepo:          s.GetStores().CreditGrantRepo,
		EventPublisher:           s.GetPublisher(),
		WebhookPublisher:         s.GetWebhookPublisher(),
		IntegrationFactory:       s.GetIntegrationFactory(),
		ConnectionRepo:           s.GetStores().ConnectionRepo,
		PlanPriceSyncRepo:        s.GetStores().PlanPriceSyncRepo,
		AddonPriceSyncRepo:       s.GetStores().AddonPriceSyncRepo,
	}
	s.service = NewPlanService(s.params)
}

func (s *PlanServiceSuite) TestCreatePlan() {
	// Test case: Valid plan
	s.Run("Valid Plan", func() {
		req := dto.CreatePlanRequest{
			Name:        "Test Plan",
			Description: "A test plan",
		}

		resp, err := s.service.CreatePlan(s.GetContext(), req)
		s.NoError(err)
		s.NotNil(resp)
		s.Equal(req.Name, resp.Plan.Name)
		s.Equal(req.Description, resp.Plan.Description)
	})
}

// TestCreatePlanWithEntitlements is removed - entitlements should be created separately via entitlement APIs

// TestCreatePlanWithCreditGrants is removed - credit grants should be created separately via credit grant APIs

// TestUpdatePlanWithCreditGrants is removed - credit grants should be updated separately via credit grant APIs

func ConvertToCreatePriceTier(tiers []price.PriceTier) []dto.CreatePriceTier {
	var converted []dto.CreatePriceTier
	for _, tier := range tiers {
		converted = append(converted, dto.CreatePriceTier{
			UpTo:       tier.UpTo,
			UnitAmount: tier.UnitAmount,
			FlatAmount: tier.FlatAmount,
		})
	}
	return converted
}

func (s *PlanServiceSuite) TestGetPlan() {
	// Create a plan
	plan := &plan.Plan{
		ID:          "plan-1",
		Name:        "Test Plan",
		Description: "Description",
	}
	_ = s.GetStores().PlanRepo.Create(s.GetContext(), plan)

	resp, err := s.service.GetPlan(s.GetContext(), "plan-1")
	s.NoError(err)
	s.NotNil(resp)
	s.Equal(plan.Name, resp.Plan.Name)

	// Non-existent plan
	resp, err = s.service.GetPlan(s.GetContext(), "nonexistent-id")
	s.Error(err)
	s.Nil(resp)
}

func (s *PlanServiceSuite) TestGetPlans() {
	// Prepopulate the repository with plans
	_ = s.GetStores().PlanRepo.Create(s.GetContext(), &plan.Plan{
		ID:        "plan-1",
		Name:      "Plan One",
		BaseModel: types.GetDefaultBaseModel(s.GetContext()),
	})
	_ = s.GetStores().PlanRepo.Create(s.GetContext(), &plan.Plan{
		ID:        "plan-2",
		Name:      "Plan Two",
		BaseModel: types.GetDefaultBaseModel(s.GetContext()),
	})

	planFilter := types.NewPlanFilter()
	planFilter.QueryFilter.Offset = lo.ToPtr(0)
	planFilter.QueryFilter.Limit = lo.ToPtr(10)
	resp, err := s.service.GetPlans(s.GetContext(), planFilter)
	s.NoError(err)
	s.NotNil(resp)
	s.Equal(2, resp.Pagination.Total)

	planFilter.QueryFilter.Offset = lo.ToPtr(10)
	planFilter.QueryFilter.Limit = lo.ToPtr(10)
	resp, err = s.service.GetPlans(s.GetContext(), planFilter)
	s.NoError(err)
	s.NotNil(resp)
	s.Equal(0, len(resp.Items))
}

// TestGetPlans_ExpandPricesFeatures verifies that POST /plans/search style filters
// (expand="prices,features") propagate the "features" expand into the nested price
// fetch, so each price carries its metered feature's reporting unit.
func (s *PlanServiceSuite) TestGetPlans_ExpandPricesFeatures() {
	_ = s.GetStores().PlanRepo.Create(s.GetContext(), &plan.Plan{
		ID:        "plan-reporting",
		Name:      "Plan With Reporting Unit",
		BaseModel: types.GetDefaultBaseModel(s.GetContext()),
	})

	testMeter := &meter.Meter{
		ID:        "meter-reporting",
		Name:      "Test Meter",
		EventName: "call",
		Aggregation: meter.Aggregation{
			Type: types.AggregationSum,
		},
		BaseModel: types.GetDefaultBaseModel(s.GetContext()),
	}
	_ = s.GetStores().MeterRepo.CreateMeter(s.GetContext(), testMeter)

	conversionRate := decimal.NewFromInt(60)
	_ = s.GetStores().FeatureRepo.Create(s.GetContext(), &feature.Feature{
		ID:      "feature-reporting",
		Name:    "Call Minutes",
		Type:    types.FeatureTypeMetered,
		MeterID: "meter-reporting",
		ReportingUnit: &types.ReportingUnit{
			UnitSingular:   "minute",
			UnitPlural:     "minutes",
			ConversionRate: &conversionRate,
		},
		EnvironmentID: types.GetEnvironmentID(s.GetContext()),
		BaseModel:     types.GetDefaultBaseModel(s.GetContext()),
	})

	_ = s.GetStores().PriceRepo.Create(s.GetContext(), &price.Price{
		ID:         "price-reporting",
		Amount:     decimal.NewFromInt(1),
		Currency:   "usd",
		EntityType: types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:   "plan-reporting",
		MeterID:    "meter-reporting",
		BaseModel:  types.GetDefaultBaseModel(s.GetContext()),
	})

	planFilter := types.NewPlanFilter()
	planFilter.PlanIDs = []string{"plan-reporting"}
	planFilter.Expand = lo.ToPtr("prices,features")

	resp, err := s.service.GetPlans(s.GetContext(), planFilter)
	s.NoError(err)
	s.Require().Len(resp.Items, 1)
	s.Require().Len(resp.Items[0].Prices, 1)

	s.Require().NotNil(resp.Items[0].Prices[0].Feature)
	reportingUnit := resp.Items[0].Prices[0].Feature.ReportingUnit
	s.Require().NotNil(reportingUnit)
	s.Equal("minute", reportingUnit.UnitSingular)
	s.Equal("minutes", reportingUnit.UnitPlural)
	s.True(conversionRate.Equal(*reportingUnit.ConversionRate))
}

func (s *PlanServiceSuite) TestUpdatePlan() {
	// Create a plan
	plan := &plan.Plan{
		ID:          "plan-1",
		Name:        "Old Plan",
		Description: "Old Description",
	}
	_ = s.GetStores().PlanRepo.Create(s.GetContext(), plan)

	req := dto.UpdatePlanRequest{
		Name:        lo.ToPtr("New Plan"),
		Description: lo.ToPtr("New Description"),
	}

	resp, err := s.service.UpdatePlan(s.GetContext(), "plan-1", req)
	s.NoError(err)
	s.NotNil(resp)
	s.Equal(*req.Name, resp.Plan.Name)
}

func (s *PlanServiceSuite) TestDeletePlan() {
	// Create a plan
	plan := &plan.Plan{ID: "plan-1", Name: "Plan to Delete"}
	_ = s.GetStores().PlanRepo.Create(s.GetContext(), plan)

	err := s.service.DeletePlan(s.GetContext(), "plan-1")
	s.NoError(err)

	// Ensure the plan no longer exists
	_, err = s.GetStores().PlanRepo.Get(s.GetContext(), "plan-1")
	s.Error(err)
}
