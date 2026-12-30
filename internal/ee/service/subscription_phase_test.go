package service

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/suite"
)

type SubscriptionPhaseServiceSuite struct {
	testutil.BaseServiceTestSuite
	service  SubscriptionPhaseService
	testData struct {
		subscription *subscription.Subscription
	}
}

func TestSubscriptionPhaseService(t *testing.T) {
	suite.Run(t, new(SubscriptionPhaseServiceSuite))
}

func (s *SubscriptionPhaseServiceSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.setupService()
	s.setupTestData()
}

func (s *SubscriptionPhaseServiceSuite) TearDownTest() {
	s.BaseServiceTestSuite.TearDownTest()
}

func (s *SubscriptionPhaseServiceSuite) setupService() {
	s.service = NewSubscriptionPhaseService(ServiceParams{
		Logger:                s.GetLogger(),
		Config:                s.GetConfig(),
		DB:                    s.GetDB(),
		SubRepo:               s.GetStores().SubscriptionRepo,
		SubscriptionPhaseRepo: s.GetStores().SubscriptionPhaseRepo,
		WebhookPublisher:      s.GetWebhookPublisher(),
	})
}

func (s *SubscriptionPhaseServiceSuite) setupTestData() {
	ctx := s.GetContext()
	ctx = types.SetEnvironmentID(ctx, "test-env-id")

	// Create a test subscription with published status
	s.testData.subscription = &subscription.Subscription{
		ID:                 "sub_test_phase",
		CustomerID:         "cust_test",
		PlanID:             "plan_test",
		SubscriptionStatus: types.SubscriptionStatusActive,
		Currency:           "usd",
		StartDate:          time.Now().UTC(),
		BillingAnchor:      time.Now().UTC(),
		BillingCycle:       types.BillingCycleAnniversary,
		CurrentPeriodStart: time.Now().UTC(),
		CurrentPeriodEnd:   time.Now().UTC().Add(30 * 24 * time.Hour),
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		Version:            1,
		EnvironmentID:      "test-env-id",
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.testData.subscription.Status = types.StatusPublished
	s.NoError(s.GetStores().SubscriptionRepo.Create(ctx, s.testData.subscription))
}

func (s *SubscriptionPhaseServiceSuite) TestGetSubscriptionPhase_Success() {
	ctx := s.GetContext()
	ctx = types.SetEnvironmentID(ctx, "test-env-id")

	// Create a phase first
	phase := &subscription.SubscriptionPhase{
		ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_PHASE),
		SubscriptionID: s.testData.subscription.ID,
		StartDate:      time.Now().UTC(),
		EndDate:        lo.ToPtr(time.Now().UTC().Add(30 * 24 * time.Hour)),
		Metadata:       types.Metadata{"key": "value"},
		EnvironmentID:  "test-env-id",
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionPhaseRepo.Create(ctx, phase))

	resp, err := s.service.GetSubscriptionPhase(ctx, phase.ID)
	s.NoError(err)
	s.NotNil(resp)
	s.Equal(phase.ID, resp.ID)
	s.Equal(phase.SubscriptionID, resp.SubscriptionID)
	s.Equal(phase.StartDate.Truncate(time.Second), resp.StartDate.Truncate(time.Second))
	s.Equal(phase.Metadata, resp.Metadata)
}

func (s *SubscriptionPhaseServiceSuite) TestGetSubscriptionPhase_EmptyID() {
	ctx := s.GetContext()
	ctx = types.SetEnvironmentID(ctx, "test-env-id")

	resp, err := s.service.GetSubscriptionPhase(ctx, "")
	s.Error(err)
	s.Nil(resp)
	s.True(ierr.IsValidation(err))
}

func (s *SubscriptionPhaseServiceSuite) TestGetSubscriptionPhase_NotFound() {
	ctx := s.GetContext()
	ctx = types.SetEnvironmentID(ctx, "test-env-id")

	resp, err := s.service.GetSubscriptionPhase(ctx, "non-existent-phase-id")
	s.Error(err)
	s.Nil(resp)
	s.True(ierr.IsNotFound(err))
}

func (s *SubscriptionPhaseServiceSuite) TestGetSubscriptionPhases_Success() {
	ctx := s.GetContext()
	ctx = types.SetEnvironmentID(ctx, "test-env-id")

	// Create multiple phases
	now := time.Now().UTC()
	for i := 0; i < 5; i++ {
		phase := &subscription.SubscriptionPhase{
			ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_PHASE),
			SubscriptionID: s.testData.subscription.ID,
			StartDate:      now.Add(time.Duration(i) * 24 * time.Hour),
			EndDate:        lo.ToPtr(now.Add(time.Duration(i+1) * 24 * time.Hour)),
			EnvironmentID:  "test-env-id",
			BaseModel:      types.GetDefaultBaseModel(ctx),
		}
		s.NoError(s.GetStores().SubscriptionPhaseRepo.Create(ctx, phase))
	}

	filter := types.NewSubscriptionPhaseFilter()
	filter.SubscriptionIDs = []string{s.testData.subscription.ID}

	resp, err := s.service.GetSubscriptionPhases(ctx, filter)
	s.NoError(err)
	s.NotNil(resp)
	s.NotNil(resp.Items)
	s.Len(resp.Items, 5)
	s.NotNil(resp.Pagination)
	s.Equal(5, resp.Pagination.Total)
}

func (s *SubscriptionPhaseServiceSuite) TestGetSubscriptionPhases_WithPagination() {
	ctx := s.GetContext()
	ctx = types.SetEnvironmentID(ctx, "test-env-id")

	// Create multiple phases
	now := time.Now().UTC()
	for i := 0; i < 10; i++ {
		phase := &subscription.SubscriptionPhase{
			ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_PHASE),
			SubscriptionID: s.testData.subscription.ID,
			StartDate:      now.Add(time.Duration(i) * 24 * time.Hour),
			EnvironmentID:  "test-env-id",
			BaseModel:      types.GetDefaultBaseModel(ctx),
		}
		s.NoError(s.GetStores().SubscriptionPhaseRepo.Create(ctx, phase))
	}

	filter := types.NewSubscriptionPhaseFilter()
	filter.SubscriptionIDs = []string{s.testData.subscription.ID}
	filter.Limit = lo.ToPtr(5)
	filter.Offset = lo.ToPtr(0)

	resp, err := s.service.GetSubscriptionPhases(ctx, filter)
	s.NoError(err)
	s.NotNil(resp)
	s.NotNil(resp.Items)
	s.Len(resp.Items, 5)
	s.NotNil(resp.Pagination)
	s.Equal(10, resp.Pagination.Total)
	s.Equal(5, resp.Pagination.Limit)
}

func (s *SubscriptionPhaseServiceSuite) TestGetSubscriptionPhases_NilFilter() {
	ctx := s.GetContext()
	ctx = types.SetEnvironmentID(ctx, "test-env-id")

	// Create a phase
	phase := &subscription.SubscriptionPhase{
		ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_PHASE),
		SubscriptionID: s.testData.subscription.ID,
		StartDate:      time.Now().UTC(),
		EnvironmentID:  "test-env-id",
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionPhaseRepo.Create(ctx, phase))

	resp, err := s.service.GetSubscriptionPhases(ctx, nil)
	s.NoError(err)
	s.NotNil(resp)
	s.NotNil(resp.Items)
}
