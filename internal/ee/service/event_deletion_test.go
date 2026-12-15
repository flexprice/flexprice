package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	cockroachErrors "github.com/cockroachdb/errors"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/feature"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/meterusagecheckpoint"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

type EventDeletionServiceSuite struct {
	testutil.BaseServiceTestSuite
	svc          *eventDeletionService
	requestRepo  *testutil.InMemoryEventDeletionRequestStore
	logRepo      *testutil.InMemoryDeletedEventsLogStore
	subRepo      *recordingSubRepo
	periodStart  time.Time
	periodEnd    time.Time
	insidePeriod time.Time
}

type recordingSubRepo struct {
	subscription.Repository
	filters []*types.SubscriptionFilter
}

func (r *recordingSubRepo) ListAll(ctx context.Context, filter *types.SubscriptionFilter) ([]*subscription.Subscription, error) {
	r.filters = append(r.filters, filter)
	return r.Repository.ListAll(ctx, filter)
}

type strandedLogRepo struct {
	events.DeletedEventsLogRepository
	stranded *events.StrandedMeters
	calls    int
}

func (r *strandedLogRepo) CountStrandedMeters(ctx context.Context, scope *events.MeterUsageQueryParams) (*events.StrandedMeters, error) {
	r.calls++
	return r.stranded, nil
}

func TestEventDeletionService(t *testing.T) {
	suite.Run(t, new(EventDeletionServiceSuite))
}

func (s *EventDeletionServiceSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()

	s.periodStart = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	s.periodEnd = time.Date(2026, 3, 28, 0, 0, 0, 0, time.UTC)
	s.insidePeriod = time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC)

	s.requestRepo = testutil.NewInMemoryEventDeletionRequestStore()
	s.logRepo = testutil.NewInMemoryDeletedEventsLogStore()
	s.subRepo = &recordingSubRepo{Repository: s.GetStores().SubscriptionRepo}
	s.svc = s.newService()
}

func (s *EventDeletionServiceSuite) TearDownTest() {
	s.BaseServiceTestSuite.TearDownTest()
	s.requestRepo.Clear()
	s.logRepo.Clear()
}

func (s *EventDeletionServiceSuite) params() ServiceParams {
	return ServiceParams{
		Logger:                       s.GetLogger(),
		Config:                       s.GetConfig(),
		DB:                           s.GetDB(),
		Locker:                       s.GetLocker(),
		CustomerRepo:                 s.GetStores().CustomerRepo,
		FeatureRepo:                  s.GetStores().FeatureRepo,
		MeterRepo:                    s.GetStores().MeterRepo,
		SubRepo:                      s.subRepo,
		SubscriptionLineItemRepo:     s.GetStores().SubscriptionLineItemRepo,
		InvoiceRepo:                  s.GetStores().InvoiceRepo,
		InvoiceLineItemRepo:          s.GetStores().InvoiceLineItemRepo,
		EntityIntegrationMappingRepo: s.GetStores().EntityIntegrationMappingRepo,
		PlanRepo:                     s.GetStores().PlanRepo,
		PriceRepo:                    s.GetStores().PriceRepo,
		SettingsRepo:                 s.GetStores().SettingsRepo,
		EnvironmentRepo:              s.GetStores().EnvironmentRepo,
		TenantRepo:                   s.GetStores().TenantRepo,
		EventDeletionRequestRepo:     s.requestRepo,
		EventDeletionLogRepo:         s.logRepo,
		MeterUsageCheckpointRepo:     s.GetStores().MeterUsageCheckpointRepo,
	}
}

func (s *EventDeletionServiceSuite) newService() *eventDeletionService {
	svc := NewEventDeletionService(s.params()).(*eventDeletionService)
	svc.temporalUp = func() bool { return true }
	return svc
}

// ---------- fixtures ----------

func (s *EventDeletionServiceSuite) seedCustomer(id, externalID string) *customer.Customer {
	cust := &customer.Customer{
		ID:         id,
		ExternalID: externalID,
		Name:       id,
		BaseModel:  types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(s.GetContext(), cust))
	return cust
}

func (s *EventDeletionServiceSuite) seedMeteredFeature(featureID, meterID, eventName string) *feature.Feature {
	s.NoError(s.GetStores().MeterRepo.CreateMeter(s.GetContext(), &meter.Meter{
		ID:        meterID,
		Name:      meterID,
		EventName: eventName,
		BaseModel: types.GetDefaultBaseModel(s.GetContext()),
	}))
	feat := &feature.Feature{
		ID:        featureID,
		Name:      featureID,
		MeterID:   meterID,
		Type:      types.FeatureTypeMetered,
		BaseModel: types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().FeatureRepo.Create(s.GetContext(), feat))
	return feat
}

func (s *EventDeletionServiceSuite) seedSubscription(subID, customerID string, meterIDs ...string) *subscription.Subscription {
	sub := &subscription.Subscription{
		ID:                 subID,
		CustomerID:         customerID,
		SubscriptionStatus: types.SubscriptionStatusActive,
		Currency:           "usd",
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		StartDate:          s.periodStart,
		BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
	}

	items := make([]*subscription.SubscriptionLineItem, 0, len(meterIDs))
	for i, meterID := range meterIDs {
		items = append(items, &subscription.SubscriptionLineItem{
			ID:             subID + "_li_" + meterID,
			SubscriptionID: subID,
			CustomerID:     customerID,
			MeterID:        meterID,
			PriceType:      types.PRICE_TYPE_USAGE,
			Currency:       "usd",
			BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
			Quantity:       decimal.NewFromInt(int64(i + 1)),
			BaseModel:      types.GetDefaultBaseModel(s.GetContext()),
		})
	}

	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), sub, items))
	return sub
}

func (s *EventDeletionServiceSuite) seedInvoice(
	id, customerID string,
	subID *string,
	status types.InvoiceStatus,
	periodStart, periodEnd time.Time,
) *invoice.Invoice {
	inv := &invoice.Invoice{
		ID:              id,
		CustomerID:      customerID,
		SubscriptionID:  subID,
		InvoiceType:     types.InvoiceTypeSubscription,
		InvoiceStatus:   status,
		PaymentStatus:   types.PaymentStatusPending,
		Currency:        "usd",
		AmountDue:       decimal.NewFromInt(10),
		AmountRemaining: decimal.NewFromInt(10),
		Total:           decimal.NewFromInt(10),
		Subtotal:        decimal.NewFromInt(10),
		PeriodStart:     &periodStart,
		PeriodEnd:       &periodEnd,
		BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().InvoiceRepo.Create(s.GetContext(), inv))
	return inv
}

func (s *EventDeletionServiceSuite) seedMarketplaceMapping(customerID string, provider types.IntegrationProviderType) {
	s.NoError(s.GetStores().EntityIntegrationMappingRepo.Create(s.GetContext(), &entityintegrationmapping.EntityIntegrationMapping{
		ID:               "eim_" + customerID,
		EntityID:         customerID,
		EntityType:       types.IntegrationEntityTypeCustomer,
		ProviderType:     string(provider),
		ProviderEntityID: "provider_" + customerID,
		BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
	}))
}

func (s *EventDeletionServiceSuite) request() *dto.DeleteEventsRequest {
	return &dto.DeleteEventsRequest{
		ExternalCustomerIDs: []string{"ext_1"},
		PeriodStart:         s.periodStart,
		PeriodEnd:           s.periodEnd,
	}
}

func (s *EventDeletionServiceSuite) stateRows() []*events.DeletionRequest {
	rows, err := s.requestRepo.ListAll(s.GetContext(), types.NewNoLimitEventDeletionRequestFilter())
	s.NoError(err)
	return rows
}

func (s *EventDeletionServiceSuite) assertNoStateRow() {
	s.Empty(s.stateRows(), "a refused request must leave no state row behind")
}

func (s *EventDeletionServiceSuite) assertRowOpened() {
	rows := s.stateRows()
	s.Len(rows, 1)
	s.Equal(types.EventDeletionStatusDeleting, rows[0].DeletionStatus)
}

func (s *EventDeletionServiceSuite) assertNothingDeleted() {
	s.Empty(s.logRepo.Logs(), "no audit row may be written when the request is refused")
	s.Zero(s.logRepo.MeterUsageMutations)
	s.Zero(s.logRepo.EventMutations)
}

// ---------- validation and resolution ----------

func (s *EventDeletionServiceSuite) TestDelete_RejectsUnknownCustomer() {
	_, err := s.svc.Delete(s.GetContext(), s.request())

	s.Error(err)
	s.True(ierr.IsValidation(err))
	s.assertNoStateRow()
	s.assertNothingDeleted()
}

func (s *EventDeletionServiceSuite) TestDelete_RejectsUnknownFeature() {
	s.seedCustomer("cust_1", "ext_1")

	req := s.request()
	req.FeatureIDs = []string{"feat_missing"}

	_, err := s.svc.Delete(s.GetContext(), req)

	s.Error(err)
	s.True(ierr.IsValidation(err))
	s.assertNoStateRow()
}

func (s *EventDeletionServiceSuite) TestDelete_RejectsFeatureWithNoMeter() {
	s.seedCustomer("cust_1", "ext_1")
	s.NoError(s.GetStores().FeatureRepo.Create(s.GetContext(), &feature.Feature{
		ID:        "feat_static",
		Name:      "static",
		Type:      types.FeatureTypeStatic,
		BaseModel: types.GetDefaultBaseModel(s.GetContext()),
	}))

	req := s.request()
	req.FeatureIDs = []string{"feat_static"}

	_, err := s.svc.Delete(s.GetContext(), req)

	s.Error(err)
	s.True(ierr.IsValidation(err), "a request narrowing to no meter must be refused, not widened")
	s.assertNoStateRow()
}

// ---------- marketplace guard ----------

func (s *EventDeletionServiceSuite) TestDelete_RefusesMarketplaceCustomer() {
	for _, provider := range []types.IntegrationProviderType{
		types.IntegrationProviderTypeAWSMarketplace,
		types.IntegrationProviderTypeGCPMarketplace,
		types.IntegrationProviderTypeAzureMarketplace,
	} {
		s.Run(string(provider), func() {
			s.SetupTest()
			s.seedCustomer("cust_1", "ext_1")
			s.seedMarketplaceMapping("cust_1", provider)
			s.logRepo.SeedUsage(testutil.SeededUsage{
				EventID: "evt_1", MeterID: "meter_a", ExternalCustomerID: "ext_1",
				Timestamp: s.insidePeriod, QtyTotal: decimal.NewFromInt(5),
			})

			_, err := s.svc.Delete(s.GetContext(), s.request())

			s.Error(err)
			s.True(ierr.IsInvalidOperation(err))
			s.assertNoStateRow()
			s.assertNothingDeleted()
		})
	}
}

func (s *EventDeletionServiceSuite) TestDelete_AllowsNonMarketplaceMapping() {
	s.seedCustomer("cust_1", "ext_1")
	s.seedMarketplaceMapping("cust_1", types.IntegrationProviderTypeStripe)
	s.logRepo.SeedUsage(testutil.SeededUsage{
		EventID: "evt_1", MeterID: "meter_a", ExternalCustomerID: "ext_1",
		Timestamp: s.insidePeriod, QtyTotal: decimal.NewFromInt(5),
	})

	resp, err := s.svc.Delete(s.GetContext(), s.request())

	s.NoError(err)
	s.NotEmpty(resp.RequestID)
}

// ---------- finalized invoice guard ----------

func (s *EventDeletionServiceSuite) TestDelete_FinalizedInvoiceOverlapShapes() {
	tests := []struct {
		name        string
		periodStart time.Time
		periodEnd   time.Time
		blocks      bool
	}{
		{
			name:        "invoice period identical to the request",
			periodStart: s.periodStart,
			periodEnd:   s.periodEnd,
			blocks:      true,
		},
		{
			name:        "invoice starts before and ends inside",
			periodStart: s.periodStart.AddDate(0, 0, -10),
			periodEnd:   s.periodStart.AddDate(0, 0, 5),
			blocks:      true,
		},
		{
			name:        "invoice starts inside and ends after",
			periodStart: s.periodEnd.AddDate(0, 0, -5),
			periodEnd:   s.periodEnd.AddDate(0, 0, 10),
			blocks:      true,
		},
		{
			name:        "invoice contains the request period",
			periodStart: s.periodStart.AddDate(0, 0, -10),
			periodEnd:   s.periodEnd.AddDate(0, 0, 10),
			blocks:      true,
		},
		{
			name:        "invoice ends exactly at period_start",
			periodStart: s.periodStart.AddDate(0, 0, -10),
			periodEnd:   s.periodStart,
			blocks:      false,
		},
		{
			name:        "invoice starts exactly at period_end",
			periodStart: s.periodEnd,
			periodEnd:   s.periodEnd.AddDate(0, 0, 10),
			blocks:      false,
		},
		{
			name:        "invoice ends one instant after period_start",
			periodStart: s.periodStart.AddDate(0, 0, -10),
			periodEnd:   s.periodStart.Add(time.Nanosecond),
			blocks:      true,
		},
		{
			name:        "invoice entirely before the request period",
			periodStart: s.periodStart.AddDate(0, 0, -20),
			periodEnd:   s.periodStart.AddDate(0, 0, -1),
			blocks:      false,
		},
		{
			name:        "invoice entirely after the request period",
			periodStart: s.periodEnd.AddDate(0, 0, 1),
			periodEnd:   s.periodEnd.AddDate(0, 0, 20),
			blocks:      false,
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			s.seedCustomer("cust_1", "ext_1")
			s.seedInvoice("inv_1", "cust_1", nil, types.InvoiceStatusFinalized, tt.periodStart, tt.periodEnd)
			s.logRepo.SeedUsage(testutil.SeededUsage{
				EventID: "evt_1", MeterID: "meter_a", ExternalCustomerID: "ext_1",
				Timestamp: s.insidePeriod, QtyTotal: decimal.NewFromInt(5),
			})

			_, err := s.svc.Delete(s.GetContext(), s.request())

			if tt.blocks {
				s.Error(err)
				s.True(ierr.IsInvalidOperation(err))
				s.assertNoStateRow()
				s.assertNothingDeleted()
				return
			}
			s.NoError(err)
			s.assertRowOpened()
		})
	}
}

func (s *EventDeletionServiceSuite) TestDelete_RefusesManuallyEditedDraft() {
	s.seedCustomer("cust_1", "ext_1")
	s.seedMeteredFeature("feat_a", "meter_a", "event_a")
	s.seedSubscription("subs_1", "cust_1", "meter_a")
	edited := s.seedInvoice("inv_edited", "cust_1", lo.ToPtr("subs_1"), types.InvoiceStatusDraft, s.periodStart, s.periodEnd)
	edited.IsManuallyEdited = true
	s.NoError(s.GetStores().InvoiceRepo.Update(s.GetContext(), edited))

	_, err := s.svc.Delete(s.GetContext(), s.request())

	s.Error(err)
	s.True(ierr.IsValidation(err))
	s.Equal("inv_edited", s.errorDetails(err)["invoice_id"])
	s.Equal(string(types.EventDeletionReasonManuallyEditedDraft), s.errorDetails(err)["reason"])
	s.assertNoStateRow()
}

func (s *EventDeletionServiceSuite) TestDelete_AllowsUneditedDraftOnAffectedSubscription() {
	s.seedCustomer("cust_1", "ext_1")
	s.seedMeteredFeature("feat_a", "meter_a", "event_a")
	s.seedSubscription("subs_1", "cust_1", "meter_a")
	s.seedInvoice("inv_plain", "cust_1", lo.ToPtr("subs_1"), types.InvoiceStatusDraft, s.periodStart, s.periodEnd)

	_, err := s.svc.Delete(s.GetContext(), s.request())

	s.NoError(err)
	s.assertRowOpened()
}

func (s *EventDeletionServiceSuite) TestDelete_NonFinalizedInvoiceDoesNotBlock() {
	for _, status := range []types.InvoiceStatus{
		types.InvoiceStatusDraft,
		types.InvoiceStatusVoided,
	} {
		s.Run(string(status), func() {
			s.SetupTest()
			s.seedCustomer("cust_1", "ext_1")
			s.seedInvoice("inv_1", "cust_1", nil, status, s.periodStart, s.periodEnd)
			s.logRepo.SeedUsage(testutil.SeededUsage{
				EventID: "evt_1", MeterID: "meter_a", ExternalCustomerID: "ext_1",
				Timestamp: s.insidePeriod, QtyTotal: decimal.NewFromInt(5),
			})

			_, err := s.svc.Delete(s.GetContext(), s.request())

			s.NoError(err)
			s.assertRowOpened()
		})
	}
}

func (s *EventDeletionServiceSuite) TestDelete_FeatureNarrowedGuardIgnoresUnrelatedSubscription() {
	s.seedCustomer("cust_1", "ext_1")
	s.seedMeteredFeature("feat_a", "meter_a", "event_a")
	s.seedMeteredFeature("feat_b", "meter_b", "event_b")
	s.seedSubscription("subs_a", "cust_1", "meter_a")
	s.seedSubscription("subs_b", "cust_1", "meter_b")
	s.seedInvoice("inv_b", "cust_1", lo.ToPtr("subs_b"), types.InvoiceStatusFinalized, s.periodStart, s.periodEnd)

	s.logRepo.SeedUsage(testutil.SeededUsage{
		EventID: "evt_1", MeterID: "meter_a", ExternalCustomerID: "ext_1",
		Timestamp: s.insidePeriod, QtyTotal: decimal.NewFromInt(5),
	})

	req := s.request()
	req.FeatureIDs = []string{"feat_a"}

	resp, err := s.svc.Delete(s.GetContext(), req)

	s.NoError(err, "only subs_a carries meter_a, so inv_b must not block")
	s.NotEmpty(resp.RequestID)
}

func (s *EventDeletionServiceSuite) TestDelete_FeatureNarrowedGuardBlocksOnOwnSubscription() {
	s.seedCustomer("cust_1", "ext_1")
	s.seedMeteredFeature("feat_a", "meter_a", "event_a")
	s.seedSubscription("subs_a", "cust_1", "meter_a")
	s.seedInvoice("inv_a", "cust_1", lo.ToPtr("subs_a"), types.InvoiceStatusFinalized, s.periodStart, s.periodEnd)

	req := s.request()
	req.FeatureIDs = []string{"feat_a"}

	_, err := s.svc.Delete(s.GetContext(), req)

	s.Error(err)
	s.True(ierr.IsInvalidOperation(err))
	s.assertNoStateRow()
}

func (s *EventDeletionServiceSuite) TestDelete_ParentSubscriptionInvoiceBlocks() {
	s.seedCustomer("cust_1", "ext_1")
	s.seedMeteredFeature("feat_a", "meter_a", "event_a")

	parent := s.seedSubscription("subs_parent", "cust_1", "meter_a")
	child := s.seedSubscription("subs_child", "cust_1")
	child.ParentSubscriptionID = lo.ToPtr(parent.ID)
	s.NoError(s.GetStores().SubscriptionRepo.Update(s.GetContext(), child))

	s.seedInvoice("inv_parent", "cust_1", lo.ToPtr(parent.ID), types.InvoiceStatusFinalized, s.periodStart, s.periodEnd)

	req := s.request()
	req.FeatureIDs = []string{"feat_a"}

	_, err := s.svc.Delete(s.GetContext(), req)

	s.Error(err)
	s.True(ierr.IsInvalidOperation(err))
}

func (s *EventDeletionServiceSuite) TestDelete_ChildDeletionBlockedByParentFinalizedInvoice() {
	s.seedCustomer("cust_parent", "ext_parent")
	s.seedCustomer("cust_child", "ext_child")
	s.seedCustomer("cust_payer", "ext_payer")

	parent := s.seedSubscription("subs_parent", "cust_parent", "meter_a")
	child := s.seedSubscription("subs_child", "cust_child")
	child.ParentSubscriptionID = lo.ToPtr(parent.ID)
	s.NoError(s.GetStores().SubscriptionRepo.Update(s.GetContext(), child))

	s.seedInvoice("inv_parent", "cust_payer", lo.ToPtr(parent.ID), types.InvoiceStatusFinalized, s.periodStart, s.periodEnd)

	req := s.request()
	req.ExternalCustomerIDs = []string{"ext_child"}

	_, err := s.svc.Delete(s.GetContext(), req)

	s.Error(err)
	s.True(ierr.IsInvalidOperation(err))
	s.Equal("inv_parent", s.errorDetails(err)["invoice_id"])
	s.assertNoStateRow()
}

func (s *EventDeletionServiceSuite) TestDelete_CancelledSubscriptionInvoiceBlocks() {
	s.seedCustomer("cust_1", "ext_1")
	s.seedMeteredFeature("feat_a", "meter_a", "event_a")

	sub := s.seedSubscription("subs_a", "cust_1", "meter_a")
	sub.SubscriptionStatus = types.SubscriptionStatusCancelled
	s.NoError(s.GetStores().SubscriptionRepo.Update(s.GetContext(), sub))

	s.seedInvoice("inv_a", "cust_1", lo.ToPtr("subs_a"), types.InvoiceStatusFinalized, s.periodStart, s.periodEnd)

	req := s.request()
	req.FeatureIDs = []string{"feat_a"}

	_, err := s.svc.Delete(s.GetContext(), req)

	s.Error(err, "a churned customer's cancelled subscription still holds finalized invoices")
	s.True(ierr.IsInvalidOperation(err))
}

// ---------- one deletion per customer ----------

func (s *EventDeletionServiceSuite) TestDelete_RefusesWhenAnotherDeletionIsInProgress() {
	s.seedCustomer("cust_1", "ext_1")
	s.NoError(s.requestRepo.CreateBulk(s.GetContext(), []*events.DeletionRequest{{
		ID:                 "evtdel_existing",
		RequestID:          "req_existing",
		ExternalCustomerID: "ext_1",
		PeriodStart:        s.periodStart,
		PeriodEnd:          s.periodEnd,
		DeletionStatus:     types.EventDeletionStatusDeleting,
		StartedAt:          time.Now().UTC(),
		Step:               types.EventDeletionStepRecording,
	}}))

	_, err := s.svc.Delete(s.GetContext(), s.request())

	s.Error(err)
	s.True(ierr.IsAlreadyExists(err))
	s.Equal("req_existing", s.errorDetails(err)["request_id"])
	s.Equal(string(types.EventDeletionStepRecording), s.errorDetails(err)["step"])
	s.assertNothingDeleted()
	s.Len(s.stateRows(), 1, "the loser must not add a row")
}

// DELETING always holds the fence.
func (s *EventDeletionServiceSuite) TestDelete_RefusesWhileAnyDeletingRowHoldsTheFence() {
	tests := []struct {
		name string
		age  time.Duration
		step types.EventDeletionStep
	}{
		{name: "just queued", age: time.Minute, step: types.EventDeletionStepWaiting},
		{name: "queued for hours", age: 3 * time.Hour, step: types.EventDeletionStepWaiting},
		{name: "running for hours", age: 3 * time.Hour, step: types.EventDeletionStepDeletingEvents},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			s.seedCustomer("cust_1", "ext_1")
			s.NoError(s.requestRepo.CreateBulk(s.GetContext(), []*events.DeletionRequest{{
				ID:                 "evtdel_old",
				RequestID:          "req_old",
				ExternalCustomerID: "ext_1",
				PeriodStart:        s.periodStart,
				PeriodEnd:          s.periodEnd,
				DeletionStatus:     types.EventDeletionStatusDeleting,
				StartedAt:          time.Now().UTC().Add(-tt.age),
				Step:               tt.step,
			}}))

			_, err := s.svc.Delete(s.GetContext(), s.request())

			s.Error(err)
			s.True(ierr.IsAlreadyExists(err))
			s.Equal("req_old", s.errorDetails(err)["request_id"])
			s.assertNothingDeleted()
			s.Len(s.stateRows(), 1)
		})
	}
}

func (s *EventDeletionServiceSuite) TestDelete_AllowsAfterAPreviousDeletionCompleted() {
	s.seedCustomer("cust_1", "ext_1")
	s.NoError(s.requestRepo.CreateBulk(s.GetContext(), []*events.DeletionRequest{{
		ID:                 "evtdel_done",
		RequestID:          "req_done",
		ExternalCustomerID: "ext_1",
		PeriodStart:        s.periodStart,
		PeriodEnd:          s.periodEnd,
		DeletionStatus:     types.EventDeletionStatusDeleting,
		StartedAt:          time.Now().UTC(),
	}}))
	s.NoError(s.requestRepo.MarkTerminal(s.GetContext(), []string{"evtdel_done"}, types.EventDeletionStatusCompleted, ""))

	_, err := s.svc.Delete(s.GetContext(), s.request())

	s.NoError(err)
	s.Len(s.stateRows(), 2)
}

// Gate keys on both customer columns.
func (s *EventDeletionServiceSuite) TestDelete_BlockedByAFinalizedDelegatedInvoice() {
	s.seedCustomer("cust_1", "ext_1")
	s.seedCustomer("cust_payer", "ext_payer")

	inv := s.seedInvoice("inv_1", "cust_payer", nil, types.InvoiceStatusFinalized, s.periodStart, s.periodEnd)
	inv.SubscriptionCustomerID = lo.ToPtr("cust_1")
	s.NoError(s.GetStores().InvoiceRepo.Update(s.GetContext(), inv))

	s.logRepo.SeedUsage(testutil.SeededUsage{EventID: "evt_1", MeterID: "meter_a",
		ExternalCustomerID: "ext_1", Timestamp: s.insidePeriod, QtyTotal: decimal.NewFromInt(5)})

	_, err := s.svc.Delete(s.GetContext(), s.request())

	s.Error(err)
	s.True(ierr.IsInvalidOperation(err))
	s.assertNoStateRow()
	s.assertNothingDeleted()
}

// ---------- multi-customer ----------

func (s *EventDeletionServiceSuite) TestDelete_WritesOneStateRowPerCustomer() {
	s.seedCustomer("cust_1", "ext_1")
	s.seedCustomer("cust_2", "ext_2")
	s.logRepo.SeedUsage(
		testutil.SeededUsage{EventID: "evt_1", MeterID: "meter_a", ExternalCustomerID: "ext_1",
			Timestamp: s.insidePeriod, QtyTotal: decimal.NewFromInt(1)},
		testutil.SeededUsage{EventID: "evt_2", MeterID: "meter_a", ExternalCustomerID: "ext_2",
			Timestamp: s.insidePeriod, QtyTotal: decimal.NewFromInt(2)},
	)

	req := s.request()
	req.ExternalCustomerIDs = []string{"ext_1", "ext_2"}

	resp, err := s.svc.Delete(s.GetContext(), req)
	s.NoError(err)

	rows := s.stateRows()
	s.Len(rows, 2)

	s.Equal(resp.RequestID, rows[0].RequestID)
	s.Equal(rows[0].RequestID, rows[1].RequestID)
	s.NotEqual(rows[0].ID, rows[1].ID)
	s.ElementsMatch([]string{"ext_1", "ext_2"},
		lo.Map(rows, func(r *events.DeletionRequest, _ int) string { return r.ExternalCustomerID }))
	for _, row := range rows {
		s.Equal(types.EventDeletionStatusDeleting, row.DeletionStatus)
		s.Equal(types.EventDeletionStepWaiting, row.Step)
		s.Equal([]string{"ext_1", "ext_2"}, row.ExternalCustomerIDs)
	}
}

func (s *EventDeletionServiceSuite) TestDelete_RefusesWholeRequestWhenOneCustomerIsBusy() {
	s.seedCustomer("cust_1", "ext_1")
	s.seedCustomer("cust_2", "ext_2")
	s.NoError(s.requestRepo.CreateBulk(s.GetContext(), []*events.DeletionRequest{{
		ID:                 "evtdel_existing",
		RequestID:          "req_existing",
		ExternalCustomerID: "ext_2",
		PeriodStart:        s.periodStart,
		PeriodEnd:          s.periodEnd,
		DeletionStatus:     types.EventDeletionStatusDeleting,
		StartedAt:          time.Now().UTC(),
	}}))

	req := s.request()
	req.ExternalCustomerIDs = []string{"ext_1", "ext_2"}

	_, err := s.svc.Delete(s.GetContext(), req)

	s.Error(err)
	s.True(ierr.IsAlreadyExists(err))
	s.Len(s.stateRows(), 1, "nothing is started for any customer in the request")
}

// Parent-hop customers must be fenced too.
func (s *EventDeletionServiceSuite) TestDelete_FencesSubscriptionOwnersFromTheParentHop() {
	s.seedCustomer("cust_child", "ext_child")
	s.seedCustomer("cust_parent", "ext_parent")
	s.seedMeteredFeature("feat_a", "meter_a", "event_a")

	parent := s.seedSubscription("subs_parent", "cust_parent", "meter_a")
	child := s.seedSubscription("subs_child", "cust_child")
	child.ParentSubscriptionID = lo.ToPtr(parent.ID)
	s.NoError(s.GetStores().SubscriptionRepo.Update(s.GetContext(), child))

	req := s.request()
	req.ExternalCustomerIDs = []string{"ext_child"}

	_, err := s.svc.Delete(s.GetContext(), req)
	s.NoError(err)

	s.ElementsMatch([]string{"ext_child", "ext_parent"},
		lo.Map(s.stateRows(), func(r *events.DeletionRequest, _ int) string { return r.ExternalCustomerID }),
		"the guard checks the parent's customer, so the fence must cover it too")
}

// Closing one request spares others.
func (s *EventDeletionServiceSuite) TestMarkTerminal_ClosesOnlyTheGivenRows() {
	ctx := s.GetContext()
	open := func(id, externalCustomerID string) {
		s.NoError(s.requestRepo.CreateBulk(ctx, []*events.DeletionRequest{{
			ID:                 id,
			RequestID:          "shared-http-request-id",
			ExternalCustomerID: externalCustomerID,
			PeriodStart:        s.periodStart,
			PeriodEnd:          s.periodEnd,
			DeletionStatus:     types.EventDeletionStatusDeleting,
			StartedAt:          time.Now().UTC(),
		}}))
	}
	open("evtdel_a", "ext_a")
	open("evtdel_b", "ext_b")

	s.NoError(s.requestRepo.MarkTerminal(ctx, []string{"evtdel_a"}, types.EventDeletionStatusCompleted, ""))

	byID := lo.SliceToMap(s.stateRows(), func(r *events.DeletionRequest) (string, *events.DeletionRequest) {
		return r.ID, r
	})
	s.Equal(types.EventDeletionStatusCompleted, byID["evtdel_a"].DeletionStatus)
	s.Equal(types.EventDeletionStatusDeleting, byID["evtdel_b"].DeletionStatus,
		"a shared request id must not let one deletion close another's row")
}

// Memory store applies no status default.
func (s *EventDeletionServiceSuite) TestDelete_AsksForEverySubscriptionStatus() {
	s.seedCustomer("cust_1", "ext_1")
	_, err := s.svc.Delete(s.GetContext(), s.request())
	s.NoError(err)

	s.NotEmpty(s.subRepo.filters, "the deletion must read subscriptions")
	for _, filter := range s.subRepo.filters {
		s.ElementsMatch(types.AllSubscriptionStatuses(), filter.SubscriptionStatus,
			"every subscription read must opt out of the active-only default")
	}
}

func (s *EventDeletionServiceSuite) TestInProgressFilter_HoldsEveryDeletingRow() {
	ids := map[types.EventDeletionStatus]string{
		types.EventDeletionStatusDeleting:  "ext_deleting",
		types.EventDeletionStatusCompleted: "ext_completed",
		types.EventDeletionStatusFailed:    "ext_failed",
	}
	for status, externalID := range ids {
		s.NoError(s.requestRepo.CreateBulk(s.GetContext(), []*events.DeletionRequest{{
			ID:                 "evtdel_" + externalID,
			RequestID:          "req_" + externalID,
			ExternalCustomerID: externalID,
			PeriodStart:        s.periodStart,
			PeriodEnd:          s.periodEnd,
			DeletionStatus:     types.EventDeletionStatusDeleting,
			StartedAt:          time.Now().UTC().Add(-3 * time.Hour),
			Step:               types.EventDeletionStepWaiting,
		}}))
		if status != types.EventDeletionStatusDeleting {
			s.NoError(s.requestRepo.MarkTerminal(s.GetContext(), []string{"evtdel_" + externalID}, status, ""))
		}
	}

	rows, err := s.requestRepo.ListAll(s.GetContext(), inProgressDeletionFilter(lo.Values(ids)))

	s.NoError(err)
	s.Require().Len(rows, 1)
	s.Equal("ext_deleting", rows[0].ExternalCustomerID)
}

// ---------- async delete, status, retry ----------

func (s *EventDeletionServiceSuite) TestDelete_RefusesWithoutTemporal() {
	s.seedCustomer("cust_1", "ext_1")
	s.svc.temporalUp = func() bool { return false }

	_, err := s.svc.Delete(s.GetContext(), s.request())

	s.True(ierr.IsInvalidOperation(err))
	s.assertNoStateRow()
}

func (s *EventDeletionServiceSuite) TestDelete_QueuesWaitingRows() {
	s.seedCustomer("cust_1", "ext_1")

	resp, err := s.svc.Delete(s.GetContext(), s.request())

	s.NoError(err)
	s.True(strings.HasPrefix(resp.RequestID, "evdrun_"))

	rows, err := s.requestRepo.ListByRequestID(s.GetContext(), resp.RequestID)
	s.NoError(err)
	s.Require().Len(rows, 1)
	s.Equal(types.EventDeletionStatusDeleting, rows[0].DeletionStatus)
	s.Equal(types.EventDeletionStepWaiting, rows[0].Step)
	s.Nil(rows[0].LastError)
	s.False(rows[0].StartedAt.IsZero())
}

func (s *EventDeletionServiceSuite) TestDelete_StoresNamedScopeOnEveryRow() {
	s.seedCustomer("cust_child", "ext_child")
	s.seedCustomer("cust_parent", "ext_parent")
	s.seedMeteredFeature("feat_a", "meter_a", "event_a")

	parent := s.seedSubscription("subs_parent", "cust_parent", "meter_a")
	child := s.seedSubscription("subs_child", "cust_child")
	child.ParentSubscriptionID = lo.ToPtr(parent.ID)
	s.NoError(s.GetStores().SubscriptionRepo.Update(s.GetContext(), child))

	req := s.request()
	req.ExternalCustomerIDs = []string{"ext_child"}
	req.FeatureIDs = []string{"feat_a"}

	_, err := s.svc.Delete(s.GetContext(), req)
	s.NoError(err)

	rows := s.stateRows()
	s.Len(rows, 2, "the parent is fenced")
	for _, row := range rows {
		s.Equal([]string{"ext_child"}, row.ExternalCustomerIDs, "the fenced parent is never a delete target")
		s.Equal([]string{"feat_a"}, row.FeatureIDs)
	}
}

func (s *EventDeletionServiceSuite) TestDelete_OverlappingRequestConflicts() {
	s.seedCustomer("cust_1", "ext_1")

	first, err := s.svc.Delete(s.GetContext(), s.request())
	s.NoError(err)

	_, err = s.svc.Delete(s.GetContext(), s.request())

	s.True(ierr.IsAlreadyExists(err))
	s.Equal(first.RequestID, s.errorDetails(err)["request_id"])
}

// errorDetails reads reportable details.
func (s *EventDeletionServiceSuite) errorDetails(err error) map[string]any {
	const jsonDetailsPrefix = "__json__:"
	for _, sdp := range cockroachErrors.GetAllSafeDetails(err) {
		for _, payload := range sdp.SafeDetails {
			if !strings.HasPrefix(payload, jsonDetailsPrefix) {
				continue
			}
			var details map[string]any
			if json.Unmarshal([]byte(payload[len(jsonDetailsPrefix):]), &details) == nil {
				return details
			}
		}
	}
	s.Failf("no reportable details", "error carried no JSON details: %v", err)
	return nil
}

func (s *EventDeletionServiceSuite) TestGet_UnknownIs404() {
	_, err := s.svc.Get(s.GetContext(), "evdrun_missing")

	s.True(ierr.IsNotFound(err))
}

func (s *EventDeletionServiceSuite) TestGet_ReportsProgress() {
	s.seedRequest("r1", []string{"ext_1"}, nil, "ext_1")
	ctx := s.GetContext()
	deleted := uint64(7)
	meterUsageRows := uint64(9)
	s.NoError(s.requestRepo.UpdateProgress(ctx, "r1", &events.DeletionProgress{
		ManifestRows:          lo.ToPtr(uint64(11)),
		ManifestEvents:        &deleted,
		DeletedMeterUsageRows: &meterUsageRows,
	}))

	tests := []struct {
		step    types.EventDeletionStep
		counted bool
	}{
		{types.EventDeletionStepDeletingMeterUsage, false},
		{types.EventDeletionStepDeletingEvents, false},
		{types.EventDeletionStepVerifying, true},
		{types.EventDeletionStepDone, true},
	}
	for _, tt := range tests {
		step := tt.step
		s.NoError(s.requestRepo.UpdateProgress(ctx, "r1", &events.DeletionProgress{Step: &step}))

		resp, err := s.svc.Get(ctx, "r1")

		s.NoError(err)
		s.Equal("r1", resp.RequestID)
		s.Equal(types.EventDeletionStatusDeleting, resp.Status)
		s.Equal(step, resp.Step)
		if !tt.counted {
			s.Nil(resp.DeletedEvents, step)
			s.Nil(resp.DeletedMeterUsageRows, step)
			continue
		}
		s.Equal(deleted, lo.FromPtr(resp.DeletedEvents), "distinct events, not manifest rows")
		s.Equal(meterUsageRows, lo.FromPtr(resp.DeletedMeterUsageRows))
	}
}

func (s *EventDeletionServiceSuite) seedLegs(ctx context.Context, reqID string, startedAt time.Time, named []string, eventIDs []string, fenced ...string) {
	s.seedLegsWithFeatures(ctx, reqID, startedAt, named, eventIDs, []string{"feat_1"}, fenced...)
}

func (s *EventDeletionServiceSuite) seedLegsWithFeatures(ctx context.Context, reqID string, startedAt time.Time, named []string, eventIDs []string, features []string, fenced ...string) {
	rows := make([]*events.DeletionRequest, 0, len(fenced))
	for _, ext := range fenced {
		rows = append(rows, &events.DeletionRequest{
			ID:                  types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EVENT_DELETION_REQUEST),
			RequestID:           reqID,
			ExternalCustomerID:  ext,
			PeriodStart:         s.periodStart,
			PeriodEnd:           s.periodEnd,
			DeletionStatus:      types.EventDeletionStatusDeleting,
			StartedAt:           startedAt,
			Step:                types.EventDeletionStepWaiting,
			SkipPayload:         true,
			ExternalCustomerIDs: named,
			EventIDs:            eventIDs,
			FeatureIDs:          features,
			BaseModel:           types.BaseModel{CreatedBy: "user_1", CreatedAt: startedAt},
		})
	}
	s.NoError(s.requestRepo.CreateBulk(ctx, rows))
}

func (s *EventDeletionServiceSuite) closeRequest(reqID string, status types.EventDeletionStatus) {
	ctx := s.GetContext()
	rows, err := s.requestRepo.ListByRequestID(ctx, reqID)
	s.NoError(err)
	ids := lo.Map(rows, func(r *events.DeletionRequest, _ int) string { return r.ID })
	s.NoError(s.requestRepo.MarkTerminal(ctx, ids, status, types.EventDeletionReasonTooManyEvents))
}

func (s *EventDeletionServiceSuite) listRequestIDs(resp *types.ListResponse[*dto.EventDeletionStatusResponse]) []string {
	return lo.Map(resp.Items, func(item *dto.EventDeletionStatusResponse, _ int) string { return item.RequestID })
}

func (s *EventDeletionServiceSuite) TestList_AggregatesLegsNewestFirstAndPagesByRequest() {
	ctx := s.GetContext()
	base := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	s.seedLegs(ctx, "oldest", base, []string{"a"}, nil, "a")
	s.seedLegs(ctx, "bulk", base.Add(time.Hour), []string{"b", "c", "d"}, nil, "b", "c", "d")
	s.seedLegs(ctx, "newest", base.Add(2*time.Hour), []string{"e"}, []string{"ev_1", "ev_2"}, "e")

	resp, err := s.svc.List(ctx, &dto.ListEventDeletionsRequest{})

	s.NoError(err)
	s.Equal([]string{"newest", "bulk", "oldest"}, s.listRequestIDs(resp))
	s.Equal(3, resp.Pagination.Total)

	newest := resp.Items[0]
	s.Equal(2, newest.EventIDsCount)
	s.Equal([]string{"e"}, newest.ExternalCustomerIDs)
	s.Equal([]string{"feat_1"}, newest.FeatureIDs)
	s.Equal(s.periodStart, newest.PeriodStart)
	s.Equal(s.periodEnd, newest.PeriodEnd)
	s.True(newest.SkipPayload)
	s.Equal("user_1", newest.CreatedBy)
	s.Equal(base.Add(2*time.Hour), newest.StartedAt)
	s.Equal(types.EventDeletionStepWaiting, newest.Step)

	bulk := resp.Items[1]
	s.Equal([]string{"b", "c", "d"}, bulk.ExternalCustomerIDs, "three legs surface as one item")

	page, err := s.svc.List(ctx, &dto.ListEventDeletionsRequest{Limit: lo.ToPtr(1), Offset: lo.ToPtr(1)})

	s.NoError(err)
	s.Equal([]string{"bulk"}, s.listRequestIDs(page), "paging counts requests, not legs")
	s.Equal(3, page.Pagination.Total)
	s.Equal(1, page.Pagination.Limit)
	s.Equal(1, page.Pagination.Offset)

	past, err := s.svc.List(ctx, &dto.ListEventDeletionsRequest{Limit: lo.ToPtr(5), Offset: lo.ToPtr(3)})

	s.NoError(err)
	s.Empty(past.Items)
	s.Equal(3, past.Pagination.Total)
}

func (s *EventDeletionServiceSuite) TestList_FiltersByStatus() {
	ctx := s.GetContext()
	base := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	s.seedLegs(ctx, "running", base, []string{"a"}, nil, "a")
	s.seedLegs(ctx, "done", base.Add(time.Hour), []string{"b", "c"}, nil, "b", "c")
	s.seedLegs(ctx, "broken", base.Add(2*time.Hour), []string{"d"}, nil, "d")
	s.closeRequest("done", types.EventDeletionStatusCompleted)
	s.closeRequest("broken", types.EventDeletionStatusFailed)
	s.seedLegs(ctx, "mixed", base.Add(3*time.Hour), nil, nil, "x", "y", "z")
	mixedLegs, err := s.requestRepo.ListByRequestID(ctx, "mixed")
	s.NoError(err)
	s.NoError(s.requestRepo.MarkTerminal(ctx, []string{mixedLegs[0].ID, mixedLegs[1].ID}, types.EventDeletionStatusCompleted, ""))

	tests := []struct {
		status types.EventDeletionStatus
		want   []string
	}{
		{types.EventDeletionStatusDeleting, []string{"mixed", "running"}},
		{types.EventDeletionStatusCompleted, []string{"mixed", "done"}},
		{types.EventDeletionStatusFailed, []string{"broken"}},
		{"", []string{"mixed", "broken", "done", "running"}},
	}
	for _, tt := range tests {
		resp, err := s.svc.List(ctx, &dto.ListEventDeletionsRequest{Status: tt.status})

		s.NoError(err, tt.status)
		s.Equal(tt.want, s.listRequestIDs(resp), tt.status)
		s.Equal(len(tt.want), resp.Pagination.Total, tt.status)
	}

	deleting, err := s.svc.List(ctx, &dto.ListEventDeletionsRequest{Status: types.EventDeletionStatusDeleting})
	s.NoError(err)
	s.ElementsMatch([]string{"x", "y", "z"}, deleting.Items[0].ExternalCustomerIDs, "mixed-status legs all present")

	failed, err := s.svc.List(ctx, &dto.ListEventDeletionsRequest{Status: types.EventDeletionStatusFailed})
	s.NoError(err)
	s.Equal(lo.ToPtr(types.EventDeletionReasonTooManyEvents.String()), failed.Items[0].FailureReason)
	s.NotNil(failed.Items[0].FailedAt)

	_, err = s.svc.List(ctx, &dto.ListEventDeletionsRequest{Status: "BOGUS"})
	s.True(ierr.IsValidation(err))
}

func (s *EventDeletionServiceSuite) TestList_FiltersByCustomerFeatureAndTime() {
	ctx := s.GetContext()
	base := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	s.seedLegsWithFeatures(ctx, "r1", base, []string{"a"}, nil, []string{"f1"}, "a")
	s.seedLegsWithFeatures(ctx, "r2", base.Add(time.Hour), []string{"b", "c"}, nil, []string{"f2", "f3"}, "b", "c")
	s.seedLegsWithFeatures(ctx, "r3", base.Add(2*time.Hour), nil, nil, []string{"f1", "f3"}, "d")
	s.closeRequest("r3", types.EventDeletionStatusCompleted)

	tests := []struct {
		name string
		req  dto.ListEventDeletionsRequest
		want []string
	}{
		{"customer in scope", dto.ListEventDeletionsRequest{ExternalCustomerID: "c"}, []string{"r2"}},
		{"customer on leg only", dto.ListEventDeletionsRequest{ExternalCustomerID: "d"}, []string{"r3"}},
		{"unknown customer", dto.ListEventDeletionsRequest{ExternalCustomerID: "zzz"}, []string{}},
		{"any feature", dto.ListEventDeletionsRequest{FeatureIDs: []string{"f1", "f2"}}, []string{"r3", "r2", "r1"}},
		{"single feature", dto.ListEventDeletionsRequest{FeatureIDs: []string{"f3"}}, []string{"r3", "r2"}},
		{"unknown feature", dto.ListEventDeletionsRequest{FeatureIDs: []string{"nope"}}, []string{}},
		{"start inclusive", dto.ListEventDeletionsRequest{StartTime: lo.ToPtr(base.Add(time.Hour))}, []string{"r3", "r2"}},
		{"end exclusive", dto.ListEventDeletionsRequest{EndTime: lo.ToPtr(base.Add(time.Hour))}, []string{"r1"}},
		{"window", dto.ListEventDeletionsRequest{StartTime: lo.ToPtr(base.Add(time.Hour)), EndTime: lo.ToPtr(base.Add(2 * time.Hour))}, []string{"r2"}},
		{"feature and status", dto.ListEventDeletionsRequest{FeatureIDs: []string{"f3"}, Status: types.EventDeletionStatusCompleted}, []string{"r3"}},
		{"customer and feature", dto.ListEventDeletionsRequest{ExternalCustomerID: "a", FeatureIDs: []string{"f3"}}, []string{}},
		{"all filters", dto.ListEventDeletionsRequest{
			ExternalCustomerID: "d", FeatureIDs: []string{"f1"}, Status: types.EventDeletionStatusCompleted,
			StartTime: lo.ToPtr(base), EndTime: lo.ToPtr(base.Add(3 * time.Hour)),
		}, []string{"r3"}},
	}
	for _, tt := range tests {
		req := tt.req
		resp, err := s.svc.List(ctx, &req)

		s.NoError(err, tt.name)
		s.Equal(tt.want, s.listRequestIDs(resp), tt.name)
		s.Equal(len(tt.want), resp.Pagination.Total, tt.name)
	}

	bulk, err := s.svc.List(ctx, &dto.ListEventDeletionsRequest{ExternalCustomerID: "b"})
	s.NoError(err)
	s.ElementsMatch([]string{"b", "c"}, bulk.Items[0].ExternalCustomerIDs, "all legs of a matching request")

	otherTenant := types.SetTenantID(ctx, "tenant_other")
	isolated, err := s.svc.List(otherTenant, &dto.ListEventDeletionsRequest{ExternalCustomerID: "a", FeatureIDs: []string{"f1"}})
	s.NoError(err)
	s.Empty(isolated.Items)

	_, err = s.svc.List(ctx, &dto.ListEventDeletionsRequest{StartTime: lo.ToPtr(base), EndTime: lo.ToPtr(base)})
	s.True(ierr.IsValidation(err))

	_, err = s.svc.List(ctx, &dto.ListEventDeletionsRequest{FeatureIDs: make([]string, 101)})
	s.True(ierr.IsValidation(err))
}

func (s *EventDeletionServiceSuite) TestList_LegacyRowsFallBackToLegCustomers() {
	ctx := s.GetContext()
	base := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	s.seedLegs(ctx, "legacy", base, nil, nil, "p", "q")

	resp, err := s.svc.List(ctx, &dto.ListEventDeletionsRequest{})

	s.NoError(err)
	s.ElementsMatch([]string{"p", "q"}, resp.Items[0].ExternalCustomerIDs)
}

func (s *EventDeletionServiceSuite) TestList_IsolatedByTenantAndEnvironment() {
	ctx := types.SetEnvironmentID(s.GetContext(), "env_mine")
	base := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	s.seedLegs(ctx, "mine", base, []string{"a"}, nil, "a")

	otherTenant := types.SetTenantID(ctx, "tenant_other")
	s.seedLegs(otherTenant, "other_tenant", base.Add(time.Hour), []string{"b"}, nil, "b")
	otherEnv := types.SetEnvironmentID(ctx, "env_other")
	s.seedLegs(otherEnv, "other_env", base.Add(2*time.Hour), []string{"c"}, nil, "c")

	resp, err := s.svc.List(ctx, &dto.ListEventDeletionsRequest{})

	s.NoError(err)
	s.Equal([]string{"mine"}, s.listRequestIDs(resp))
	s.Equal(1, resp.Pagination.Total)

	theirs, err := s.svc.List(otherTenant, &dto.ListEventDeletionsRequest{})
	s.NoError(err)
	s.Equal([]string{"other_tenant"}, s.listRequestIDs(theirs))
}

func (s *EventDeletionServiceSuite) TestRetry_RefusesCompletedFailedAndQueued() {
	ctx := s.GetContext()
	s.seedRequest("queued", []string{"ext_1"}, nil, "ext_1")
	s.seedRequest("completed", []string{"ext_2"}, nil, "ext_2")
	s.seedRequest("failed", []string{"ext_3"}, nil, "ext_3")

	completedRows, err := s.requestRepo.ListByRequestID(ctx, "completed")
	s.NoError(err)
	s.NoError(s.requestRepo.MarkTerminal(ctx, []string{completedRows[0].ID}, types.EventDeletionStatusCompleted, ""))
	failedRows, err := s.requestRepo.ListByRequestID(ctx, "failed")
	s.NoError(err)
	s.NoError(s.requestRepo.MarkTerminal(ctx, []string{failedRows[0].ID}, types.EventDeletionStatusFailed, types.EventDeletionReasonTooManyEvents))

	for _, id := range []string{"completed", "failed"} {
		_, err := s.svc.Retry(ctx, id)
		s.True(ierr.IsInvalidOperation(err), id)
	}

	_, err = s.svc.Retry(ctx, "queued")
	s.True(ierr.IsAlreadyExists(err), "no recorded failure is a 409")
}

func (s *EventDeletionServiceSuite) TestRetry_ClearsLastErrorAndKeepsStep() {
	ctx := s.GetContext()
	s.seedRequest("r1", []string{"ext_1"}, nil, "ext_1")
	s.NoError(s.svc.NoteFailure(ctx, "r1", types.EventDeletionStepRecomputing, "VALIDATION_ERROR"))
	s.NotNil(s.firstRow("r1").LastError)

	resp, err := s.svc.Retry(ctx, "r1")

	s.NoError(err)
	s.Equal("r1", resp.RequestID)
	s.Nil(s.firstRow("r1").LastError)
	s.Equal(types.EventDeletionStepRecomputing, s.firstRow("r1").Step)

	_, err = s.svc.Retry(ctx, "r1")
	s.True(ierr.IsAlreadyExists(err), "a second retry finds the request already queued")
}

func (s *EventDeletionServiceSuite) TestRetry_UnknownIs404() {
	_, err := s.svc.Retry(s.GetContext(), "evdrun_missing")

	s.True(ierr.IsNotFound(err))
}

func (s *EventDeletionServiceSuite) seedPending(reqID, externalID string, startedAgo time.Duration) {
	s.NoError(s.requestRepo.CreateBulk(s.GetContext(), []*events.DeletionRequest{{
		ID:                  "evtdel_" + reqID,
		RequestID:           reqID,
		ExternalCustomerID:  externalID,
		PeriodStart:         s.periodStart,
		PeriodEnd:           s.periodEnd,
		DeletionStatus:      types.EventDeletionStatusDeleting,
		StartedAt:           clock.Now().Add(-startedAgo),
		Step:                types.EventDeletionStepWaiting,
		ExternalCustomerIDs: []string{externalID},
	}}))
}

func (s *EventDeletionServiceSuite) completeAt(reqID string, completedAgo time.Duration) {
	ctx := s.GetContext()
	rows, err := s.requestRepo.ListByRequestID(ctx, reqID)
	s.NoError(err)
	s.NoError(s.requestRepo.MarkTerminal(ctx, []string{rows[0].ID}, types.EventDeletionStatusCompleted, ""))

	completedAt := clock.Now().Add(-completedAgo)
	s.firstRow(reqID).CompletedAt = &completedAt
}

func (s *EventDeletionServiceSuite) TestListPending_SelectsDueDeletionsOldestFirst() {
	s.seedPending("fresh", "ext_fresh", 10*time.Second)
	s.seedPending("newer", "ext_newer", time.Minute)
	s.seedPending("older", "ext_older", time.Hour)
	s.seedPending("failed_step", "ext_failed_step", time.Hour)
	s.NoError(s.svc.NoteFailure(s.GetContext(), "failed_step", types.EventDeletionStepRecording, "INTERNAL_ERROR"))
	s.seedRequest("legacy", []string{"ext_legacy"}, nil, "ext_legacy")
	s.firstRow("legacy").Step = ""
	s.firstRow("legacy").StartedAt = clock.Now().Add(-2 * time.Hour)

	pending, err := s.svc.ListPending(s.GetContext())

	s.NoError(err)
	s.Equal([]string{"older", "newer"}, lo.Map(pending.Deletions, func(row *events.DeletionRequest, _ int) string {
		return row.RequestID
	}), "under 30s old, with a recorded failure, or without a step are all skipped")
	s.Empty(pending.Rechecks)
}

func (s *EventDeletionServiceSuite) TestListPending_ReturnsOneRowPerMultiCustomerRequest() {
	s.seedRequest("multi", []string{"ext_1"}, nil, "ext_1", "ext_parent")
	for _, row := range s.stateRows() {
		row.StartedAt = clock.Now().Add(-time.Hour)
		row.Step = types.EventDeletionStepWaiting
	}

	pending, err := s.svc.ListPending(s.GetContext())

	s.NoError(err)
	s.Require().Len(pending.Deletions, 1)
	s.Equal("multi", pending.Deletions[0].RequestID)
}

func (s *EventDeletionServiceSuite) TestListPending_SelectsDueRechecks() {
	ctx := s.GetContext()
	s.seedPending("due", "ext_due", time.Hour)
	s.seedPending("not_due", "ext_not_due", time.Hour)
	s.seedPending("rechecked", "ext_rechecked", time.Hour)
	s.seedPending("running", "ext_running", time.Hour)
	s.seedPending("recheck_failed", "ext_recheck_failed", time.Hour)
	s.completeAt("due", 2*time.Hour)
	s.completeAt("not_due", 10*time.Minute)
	s.completeAt("rechecked", 3*time.Hour)
	s.completeAt("recheck_failed", 3*time.Hour)
	s.NoError(s.requestRepo.UpdateProgress(ctx, "rechecked", &events.DeletionProgress{
		Recheck: &types.EventDeletionRecheck{CheckedAt: clock.Now()},
	}))
	s.NoError(s.svc.NoteFailure(ctx, "recheck_failed", types.EventDeletionStepRechecking, "INTERNAL_ERROR"))

	pending, err := s.svc.ListPending(ctx)

	s.NoError(err)
	s.Equal([]string{"running"}, lo.Map(pending.Deletions, func(row *events.DeletionRequest, _ int) string {
		return row.RequestID
	}))
	s.Equal([]string{"due"}, lo.Map(pending.Rechecks, func(row *events.DeletionRequest, _ int) string {
		return row.RequestID
	}), "a recheck waits one hour and runs once")
}

func (s *EventDeletionServiceSuite) TestListPending_StaysInsideTenantAndEnvironment() {
	s.WithEnvironment("env_main")
	s.seedPending("mine", "ext_mine", time.Hour)
	s.NoError(s.requestRepo.CreateBulk(s.GetContext(), []*events.DeletionRequest{{
		ID:                 "evtdel_other_tenant",
		RequestID:          "other_tenant",
		ExternalCustomerID: "ext_x",
		PeriodStart:        s.periodStart,
		PeriodEnd:          s.periodEnd,
		DeletionStatus:     types.EventDeletionStatusDeleting,
		StartedAt:          clock.Now().Add(-time.Hour),
		Step:               types.EventDeletionStepWaiting,
		BaseModel:          types.BaseModel{TenantID: "tenant_other", Status: types.StatusPublished},
	}}))
	s.NoError(s.requestRepo.CreateBulk(s.GetContext(), []*events.DeletionRequest{{
		ID:                 "evtdel_other_env",
		RequestID:          "other_env",
		EnvironmentID:      "env_other",
		ExternalCustomerID: "ext_y",
		PeriodStart:        s.periodStart,
		PeriodEnd:          s.periodEnd,
		DeletionStatus:     types.EventDeletionStatusDeleting,
		StartedAt:          clock.Now().Add(-time.Hour),
		Step:               types.EventDeletionStepWaiting,
	}}))

	pending, err := s.svc.ListPending(s.GetContext())

	s.NoError(err)
	s.Require().Len(pending.Deletions, 1)
	s.Equal("mine", pending.Deletions[0].RequestID)
}

// ---------- phase 2 steps ----------

func (s *EventDeletionServiceSuite) seedRequest(reqID string, named []string, featureIDs []string, fenced ...string) {
	rows := make([]*events.DeletionRequest, 0, len(fenced))
	for _, ext := range fenced {
		rows = append(rows, &events.DeletionRequest{
			ID:                  types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EVENT_DELETION_REQUEST),
			RequestID:           reqID,
			ExternalCustomerID:  ext,
			PeriodStart:         s.periodStart,
			PeriodEnd:           s.periodEnd,
			DeletionStatus:      types.EventDeletionStatusDeleting,
			StartedAt:           clock.Now(),
			Step:                types.EventDeletionStepWaiting,
			SkipPayload:         true,
			ExternalCustomerIDs: named,
			FeatureIDs:          featureIDs,
		})
	}
	s.NoError(s.requestRepo.CreateBulk(s.GetContext(), rows))
}

func (s *EventDeletionServiceSuite) firstRow(reqID string) *events.DeletionRequest {
	rows, err := s.requestRepo.ListByRequestID(s.GetContext(), reqID)
	s.NoError(err)
	s.Require().NotEmpty(rows)
	return rows[0]
}

func (s *EventDeletionServiceSuite) usage(eventID, meterID, customer string) testutil.SeededUsage {
	return testutil.SeededUsage{
		EventID:            eventID,
		MeterID:            meterID,
		ExternalCustomerID: customer,
		Timestamp:          s.insidePeriod,
		QtyTotal:           decimal.NewFromInt(1),
		IngestedAt:         s.periodStart,
	}
}

func (s *EventDeletionServiceSuite) recordedRequest(reqID string) {
	s.seedMeteredFeature("feat_m1", "m1", "ev_m1")
	s.seedRequest(reqID, []string{"c1"}, []string{"feat_m1"}, "c1")
	s.logRepo.SeedUsage(s.usage("e1", "m1", "c1"), s.usage("e2", "m1", "c1"))
	refused, err := s.svc.Record(s.GetContext(), reqID)
	s.NoError(err)
	s.False(refused)
}

func (s *EventDeletionServiceSuite) TestRecord_StoresCounts() {
	s.seedMeteredFeature("feat_m1", "m1", "ev_m1")
	s.seedMeteredFeature("feat_m2", "m2", "ev_m2")
	s.seedRequest("r1", []string{"c1"}, []string{"feat_m1", "feat_m2"}, "c1")
	s.logRepo.SeedUsage(
		s.usage("e1", "m1", "c1"), s.usage("e1", "m2", "c1"),
		s.usage("e2", "m1", "c1"), s.usage("e3", "m2", "c1"),
	)

	refused, err := s.svc.Record(s.GetContext(), "r1")

	s.NoError(err)
	s.False(refused)
	row := s.firstRow("r1")
	s.EqualValues(3, row.ManifestEvents, "e1 on two meters is one event")
	s.EqualValues(4, row.ManifestRows)
	s.EqualValues(4, row.DeletedMeterUsageRows)
	s.True(row.Step.Recorded())
	s.Equal(types.EventDeletionStepDeletingMeterUsage, row.Step)
}

func (s *EventDeletionServiceSuite) TestRecord_ScopeIsNamedCustomersOnly() {
	s.seedMeteredFeature("feat_m1", "m1", "ev_m1")
	s.seedRequest("r1", []string{"child_1"}, []string{"feat_m1"}, "child_1", "parent_1")
	s.logRepo.SeedUsage(s.usage("e1", "m1", "child_1"), s.usage("e2", "m1", "parent_1"))

	refused, err := s.svc.Record(s.GetContext(), "r1")

	s.NoError(err)
	s.False(refused)
	logs := s.logRepo.Logs()
	s.Require().Len(logs, 1)
	s.Equal("child_1", logs[0].ExternalCustomerID)
}

func (s *EventDeletionServiceSuite) TestRecord_StrandedMeterRefusesAndClearsManifest() {
	s.seedMeteredFeature("feat_m1", "m1", "ev_m1")
	s.seedRequest("r1", []string{"c1"}, []string{"feat_m1"}, "c1", "parent_1")
	s.logRepo.SeedUsage(s.usage("e1", "m1", "c1"), s.usage("e1", "m2", "c1"))
	s.logRepo.SeedLogs(
		testutil.DeletedEventLog{EventID: "partial", MeterID: "m1", ExternalCustomerID: "c1", RequestID: "r1"},
		testutil.DeletedEventLog{EventID: "other", MeterID: "m1", ExternalCustomerID: "c9", RequestID: "r2"},
	)
	s.logRepo.FailOn = "record_manifest"

	refused, err := s.svc.Record(s.GetContext(), "r1")

	s.NoError(err)
	s.True(refused)
	rows, _ := s.requestRepo.ListByRequestID(s.GetContext(), "r1")
	s.Require().Len(rows, 2)
	for _, row := range rows {
		s.Equal(types.EventDeletionStatusFailed, row.DeletionStatus)
		s.Equal(string(types.EventDeletionReasonMultipleMetersPerEvent), *row.FailureReason)
	}
	logs := s.logRepo.Logs()
	s.Require().Len(logs, 1, "refusal removes only this request's partial manifest")
	s.Equal("r2", logs[0].RequestID)
}

func (s *EventDeletionServiceSuite) TestRecord_ManifestTopology() {
	replicated := func(replicas uint64) events.TableReplication {
		return events.TableReplication{Replicated: true, Replicas: replicas}
	}

	tests := []struct {
		name         string
		topology     map[string]events.TableReplication
		wantQuorums  []uint64
		wantNoted    bool
		wantManifest bool
	}{
		{name: "single node", wantManifest: true},
		{
			name:         "replicated manifest uses quorum",
			topology:     map[string]events.TableReplication{"events": replicated(2), "meter_usage": replicated(2), "deleted_events_logs": replicated(2)},
			wantQuorums:  []uint64{2},
			wantManifest: true,
		},
		{
			name:      "replicated data with local manifest",
			topology:  map[string]events.TableReplication{"events": replicated(2), "meter_usage": replicated(2)},
			wantNoted: true,
		},
	}

	s.seedMeteredFeature("feat_m1", "m1", "ev_m1")

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.logRepo.Clear()
			s.requestRepo.Clear()
			s.seedRequest("r1", []string{"c1"}, []string{"feat_m1"}, "c1")
			s.logRepo.SeedUsage(s.usage("e1", "m1", "c1"))
			s.logRepo.Topology = tt.topology

			refused, err := s.svc.Record(s.GetContext(), "r1")

			s.False(refused)
			s.Equal(tt.wantQuorums, s.logRepo.InsertQuorums())
			s.Equal(tt.wantManifest, len(s.logRepo.Logs()) > 0)
			if tt.wantNoted {
				s.ErrorIs(err, types.ErrEventDeletionFailureNoted)
				s.Equal("MANIFEST_NOT_REPLICATED", lo.FromPtr(s.firstRow("r1").LastError))
				s.Empty(s.logRepo.Submitted())
				return
			}
			s.NoError(err)
			s.True(s.firstRow("r1").Step.Recorded())
		})
	}
}

func (s *EventDeletionServiceSuite) TestRecord_SkipsWhenManifestRecorded() {
	s.recordedRequest("r1")
	logsBefore := len(s.logRepo.Logs())
	s.logRepo.SeedUsage(s.usage("e9", "m1", "c1"))

	refused, err := s.svc.Record(s.GetContext(), "r1")

	s.NoError(err)
	s.False(refused)
	s.Len(s.logRepo.Logs(), logsBefore)
	s.EqualValues(2, s.firstRow("r1").ManifestRows)
}

func (s *EventDeletionServiceSuite) TestRecord_UnknownRequest() {
	_, err := s.svc.Record(s.GetContext(), "missing")

	s.True(ierr.IsNotFound(err))
}

func (s *EventDeletionServiceSuite) TestDeleteFrom_DeletesAndSubmitsFirstMarker() {
	s.recordedRequest("r1")
	s.svc.mutationPoll = 0

	err := s.svc.DeleteFrom(s.GetContext(), "r1", events.DeletionTableMeterUsage)

	s.NoError(err)
	s.Equal([]string{"r1:meter_usage:0"}, s.logRepo.Submitted())
	s.Empty(s.logRepo.RemainingUsage())
	s.Equal(types.EventDeletionStepDeletingMeterUsage, s.firstRow("r1").Step)
}

func (s *EventDeletionServiceSuite) TestDeleteFrom_ReattachesRunningMutation() {
	s.recordedRequest("r1")
	s.svc.mutationPoll = 0
	s.logRepo.QueueMutationStatus("r1:meter_usage:0", events.MutationStatus{State: events.MutationRunning}, events.MutationStatus{State: events.MutationDone})

	err := s.svc.DeleteFrom(s.GetContext(), "r1", events.DeletionTableMeterUsage)

	s.NoError(err)
	s.Empty(s.logRepo.Submitted())
	s.Zero(s.firstRow("r1").MutationAttempts["meter_usage"])
}

func (s *EventDeletionServiceSuite) TestDeleteFrom_ResubmitsAfterFailingGrace() {
	s.recordedRequest("r1")
	s.svc.mutationPoll = 0
	s.svc.mutationPoll = 2 * time.Millisecond
	s.svc.failingGrace = 20 * time.Millisecond
	failing := make([]events.MutationStatus, 500)
	for i := range failing {
		failing[i] = events.MutationStatus{State: events.MutationFailing}
	}
	s.logRepo.QueueMutationStatus("r1:meter_usage:0", failing...)

	err := s.svc.DeleteFrom(s.GetContext(), "r1", events.DeletionTableMeterUsage)

	s.NoError(err)
	s.Equal([]string{"r1:meter_usage:0"}, s.logRepo.Killed())
	s.Equal([]string{"r1:meter_usage:1"}, s.logRepo.Submitted())
	row := s.firstRow("r1")
	s.Equal(1, row.MutationAttempts["meter_usage"])
	s.Equal("MUTATION_FAILING", lo.FromPtr(row.LastError))
}

func (s *EventDeletionServiceSuite) TestDeleteFrom_WaitsAfterSubmitBeforeReadingStatus() {
	s.recordedRequest("r1")
	s.svc.mutationPoll = 40 * time.Millisecond
	started := time.Now()

	err := s.svc.DeleteFrom(s.GetContext(), "r1", events.DeletionTableMeterUsage)

	s.NoError(err)
	s.GreaterOrEqual(time.Since(started), 40*time.Millisecond)
}

func (s *EventDeletionServiceSuite) TestDeleteFrom_KeepsPollingWhileFailingInsideGrace() {
	s.recordedRequest("r1")
	s.svc.mutationPoll = 0
	s.logRepo.QueueMutationStatus("r1:meter_usage:0",
		events.MutationStatus{State: events.MutationFailing},
		events.MutationStatus{State: events.MutationDone},
	)

	err := s.svc.DeleteFrom(s.GetContext(), "r1", events.DeletionTableMeterUsage)

	s.NoError(err)
	s.Empty(s.logRepo.Killed())
	s.Empty(s.logRepo.Submitted())
}

func (s *EventDeletionServiceSuite) TestDeleteFrom_WaitsWhileOtherDeletionRunning() {
	s.recordedRequest("r1")
	s.svc.mutationPoll = time.Millisecond
	s.logRepo.OtherRunning = true
	ctx, cancel := context.WithTimeout(s.GetContext(), 50*time.Millisecond)
	defer cancel()

	err := s.svc.DeleteFrom(ctx, "r1", events.DeletionTableEvents)

	s.ErrorIs(err, context.DeadlineExceeded)
	s.Empty(s.logRepo.Submitted())
}

func (s *EventDeletionServiceSuite) TestDeleteFrom_RefusesBeforeManifest() {
	s.seedRequest("r1", []string{"c1"}, nil, "c1")

	err := s.svc.DeleteFrom(s.GetContext(), "r1", events.DeletionTableMeterUsage)

	s.Error(err)
	s.Empty(s.logRepo.Submitted())
}

func (s *EventDeletionServiceSuite) TestDeleteFrom_ManifestCountMismatchIsRetryable() {
	s.recordedRequest("r1")
	five := uint64(5)
	s.NoError(s.requestRepo.UpdateProgress(s.GetContext(), "r1", &events.DeletionProgress{ManifestRows: &five}))

	err := s.svc.DeleteFrom(s.GetContext(), "r1", events.DeletionTableMeterUsage)

	s.Error(err)
	s.True(ierr.IsDatabase(err))
	s.Empty(s.logRepo.Submitted())
}

func (s *EventDeletionServiceSuite) TestDeleteFrom_EmptyManifestSubmitsNothing() {
	s.seedMeteredFeature("feat_m1", "m1", "ev_m1")
	s.seedRequest("r1", []string{"c1"}, []string{"feat_m1"}, "c1")
	refused, err := s.svc.Record(s.GetContext(), "r1")
	s.NoError(err)
	s.False(refused)

	s.NoError(s.svc.DeleteFrom(s.GetContext(), "r1", events.DeletionTableEvents))

	s.Empty(s.logRepo.Submitted())
}

func (s *EventDeletionServiceSuite) TestNoteFailure_RecordsCode() {
	s.seedRequest("r1", []string{"c1"}, nil, "c1")

	s.NoError(s.svc.NoteFailure(s.GetContext(), "r1", types.EventDeletionStepRecording, "CH_TIMEOUT"))

	row := s.firstRow("r1")
	s.Equal(types.EventDeletionStepRecording, row.Step)
	s.Equal("CH_TIMEOUT", *row.LastError)
}

func (s *EventDeletionServiceSuite) TestRecord_TooManyEventsRefusesAndClearsManifest() {
	s.seedMeteredFeature("feat_m1", "m1", "ev_m1")
	s.seedRequest("r1", []string{"c1"}, []string{"feat_m1"}, "c1")
	s.logRepo.SeedUsage(s.usage("e1", "m1", "c1"))
	s.logRepo.CountTargetsOverride = &events.DeletionCounts{Events: events.MaxEventsPerRequest + 1}
	s.logRepo.FailOn = "record_manifest"

	refused, err := s.svc.Record(s.GetContext(), "r1")

	s.NoError(err)
	s.True(refused)
	row := s.firstRow("r1")
	s.Equal(types.EventDeletionStatusFailed, row.DeletionStatus)
	s.Equal(string(types.EventDeletionReasonTooManyEvents), *row.FailureReason)
	s.False(row.Step.Recorded())
}

func (s *EventDeletionServiceSuite) TestRecord_ResumeKeepsSavedStepAndManifest() {
	ctx := s.GetContext()
	s.seedRequest("r1", []string{"c1"}, nil, "c1")
	progress := &events.DeletionProgress{
		Step:                  lo.ToPtr(types.EventDeletionStepDeletingEvents),
		ManifestRows:          lo.ToPtr(uint64(7)),
		DeletedMeterUsageRows: lo.ToPtr(uint64(3)),
	}
	s.NoError(s.requestRepo.UpdateProgress(ctx, "r1", progress))

	refused, err := s.svc.Record(ctx, "r1")

	s.NoError(err)
	s.False(refused)
	row := s.firstRow("r1")
	s.Equal(uint64(7), row.ManifestRows)
	s.Equal(uint64(3), row.DeletedMeterUsageRows)
	s.Equal(types.EventDeletionStepDeletingEvents, row.Step)
}

// ---------- phase 2 verify, recompute, complete, recheck ----------

func (s *EventDeletionServiceSuite) deletedRequest(reqID string) {
	s.recordedRequest(reqID)
	s.svc.mutationPoll = 0
	s.NoError(s.svc.DeleteFrom(s.GetContext(), reqID, events.DeletionTableMeterUsage))
	s.NoError(s.svc.DeleteFrom(s.GetContext(), reqID, events.DeletionTableEvents))
}

func (s *EventDeletionServiceSuite) verifiedRequest(reqID string) {
	s.deletedRequest(reqID)
	passed, _, err := s.svc.Verify(s.GetContext(), reqID)
	s.NoError(err)
	s.True(passed)
	s.NoError(s.svc.RecomputeDrafts(s.GetContext(), reqID))
}

func (s *EventDeletionServiceSuite) TestVerify_PassesWhenNothingRemains() {
	s.deletedRequest("r1")

	passed, appended, err := s.svc.Verify(s.GetContext(), "r1")

	s.NoError(err)
	s.True(passed)
	s.Zero(appended)
	s.Equal(types.EventDeletionStepVerifying, s.firstRow("r1").Step)
}

func (s *EventDeletionServiceSuite) TestVerify_RechecksStrandedMetersBeforePassing() {
	tests := []struct {
		name     string
		stranded *events.StrandedMeters
		passes   bool
	}{
		{name: "nothing stranded", stranded: &events.StrandedMeters{}, passes: true},
		{name: "late row stranded a meter", stranded: &events.StrandedMeters{EventCount: 1, MetersInvolved: []string{"m2"}}},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			s.deletedRequest("r1")
			logRepo := &strandedLogRepo{DeletedEventsLogRepository: s.logRepo, stranded: tt.stranded}
			s.svc.EventDeletionLogRepo = logRepo

			passed, _, err := s.svc.Verify(s.GetContext(), "r1")

			s.Equal(1, logRepo.calls)
			s.Equal(tt.passes, passed)
			if tt.passes {
				s.NoError(err)
				return
			}
			s.ErrorIs(err, types.ErrEventDeletionFailureNoted)
			s.Equal("STRANDED_METER", lo.FromPtr(s.firstRow("r1").LastError))
		})
	}
}

func (s *EventDeletionServiceSuite) TestVerify_PartialAppendRecountsFromClickHouse() {
	s.deletedRequest("r1")
	s.logRepo.SeedUsage(s.usage("e3", "m1", "c1"))

	scope, ref, err := s.svc.scopeFor(s.GetContext(), []*events.DeletionRequest{s.firstRow("r1")})
	s.NoError(err)
	_, err = s.logRepo.RecordManifest(s.GetContext(), scope, events.DeletionStamp{RequestID: "r1", DeletedAt: clock.Now()})
	s.NoError(err)
	s.EqualValues(2, s.firstRow("r1").ManifestRows, "the append crashed before storing counts")

	passed, appended, err := s.svc.Verify(s.GetContext(), "r1")

	s.NoError(err)
	s.False(passed)
	s.Zero(appended, "the rows were already appended")
	counts, err := s.logRepo.CountManifest(s.GetContext(), ref)
	s.NoError(err)
	s.Equal(counts.Rows, s.firstRow("r1").ManifestRows)
	s.Equal(counts.Events, s.firstRow("r1").ManifestEvents)
	s.EqualValues(3, counts.Rows)

	s.NoError(s.svc.DeleteFrom(s.GetContext(), "r1", events.DeletionTableMeterUsage))
	s.Empty(s.logRepo.RemainingUsage())
}

func (s *EventDeletionServiceSuite) TestDeleteFrom_StaleZeroManifestStillDeletes() {
	s.seedMeteredFeature("feat_m1", "m1", "ev_m1")
	s.seedRequest("r1", []string{"c1"}, []string{"feat_m1"}, "c1")
	s.svc.mutationPoll = 0
	refused, err := s.svc.Record(s.GetContext(), "r1")
	s.NoError(err)
	s.False(refused)
	s.Zero(s.firstRow("r1").ManifestRows)

	s.logRepo.SeedUsage(s.usage("e1", "m1", "c1"))
	scope, _, err := s.svc.scopeFor(s.GetContext(), []*events.DeletionRequest{s.firstRow("r1")})
	s.NoError(err)
	_, err = s.logRepo.RecordManifest(s.GetContext(), scope, events.DeletionStamp{RequestID: "r1", DeletedAt: clock.Now()})
	s.NoError(err)

	s.NoError(s.svc.DeleteFrom(s.GetContext(), "r1", events.DeletionTableMeterUsage))

	s.Empty(s.logRepo.RemainingUsage())
}

func (s *EventDeletionServiceSuite) TestVerify_PastVerifyingShortCircuits() {
	s.deletedRequest("r1")
	s.NoError(s.requestRepo.UpdateProgress(s.GetContext(), "r1", &events.DeletionProgress{Step: lo.ToPtr(types.EventDeletionStepRecomputing)}))
	s.logRepo.SeedUsage(s.usage("e3", "m1", "c1"))

	passed, appended, err := s.svc.Verify(s.GetContext(), "r1")

	s.NoError(err)
	s.True(passed)
	s.Zero(appended)
	s.Equal(types.EventDeletionStepRecomputing, s.firstRow("r1").Step)
}

func (s *EventDeletionServiceSuite) TestVerify_AppendsLateScopeRow() {
	s.deletedRequest("r1")
	prevManifestRows := s.firstRow("r1").ManifestRows
	s.logRepo.SeedUsage(s.usage("e3", "m1", "c1"))

	passed, appended, err := s.svc.Verify(s.GetContext(), "r1")

	s.NoError(err)
	s.False(passed)
	s.EqualValues(1, appended)
	s.EqualValues(prevManifestRows+1, s.firstRow("r1").ManifestRows)
	s.False(s.firstRow("r1").Step.Verified())
	s.Equal(map[string]int{"meter_usage": 1, "events": 1}, s.firstRow("r1").MutationAttempts)
}

func (s *EventDeletionServiceSuite) TestVerify_StrandedLateRowIsNotAppended() {
	s.deletedRequest("r1")
	manifestRows := s.firstRow("r1").ManifestRows
	s.logRepo.SeedUsage(s.usage("e3", "m1", "c1"), s.usage("e3", "m2", "c1"))

	passed, appended, err := s.svc.Verify(s.GetContext(), "r1")

	s.Error(err)
	s.ErrorIs(err, types.ErrEventDeletionFailureNoted)
	s.False(passed)
	s.Zero(appended)
	row := s.firstRow("r1")
	s.Equal("STRANDED_METER", lo.FromPtr(row.LastError))
	s.Equal(manifestRows, row.ManifestRows)
	s.Len(s.logRepo.Logs(), int(manifestRows), "the stranded row never joins the manifest")
}

func (s *EventDeletionServiceSuite) TestVerify_NotPassedRearmsDeletes() {
	s.deletedRequest("r1")
	s.logRepo.SeedUsage(s.usage("e3", "m1", "c1"))

	passed, _, err := s.svc.Verify(s.GetContext(), "r1")
	s.NoError(err)
	s.False(passed)

	s.NoError(s.svc.DeleteFrom(s.GetContext(), "r1", events.DeletionTableMeterUsage))

	submitted := s.logRepo.Submitted()
	s.Equal("r1:meter_usage:1", submitted[len(submitted)-1])
	s.Empty(s.logRepo.RemainingUsage())
}

func (s *EventDeletionServiceSuite) TestVerify_RequiresVisibleManifest() {
	s.recordedRequest("r1")
	s.NoError(s.requestRepo.UpdateProgress(s.GetContext(), "r1", &events.DeletionProgress{ManifestRows: lo.ToPtr(uint64(9))}))

	_, _, err := s.svc.Verify(s.GetContext(), "r1")

	s.Error(err)
	s.False(s.firstRow("r1").Step.Verified())
}

func (s *EventDeletionServiceSuite) TestVerify_EmptyScopeCompletesWithZero() {
	s.seedMeteredFeature("feat_m1", "m1", "ev_m1")
	s.seedRequest("r1", []string{"c1"}, []string{"feat_m1"}, "c1")
	s.svc.mutationPoll = 0
	ctx := s.GetContext()

	refused, err := s.svc.Record(ctx, "r1")
	s.NoError(err)
	s.False(refused)
	s.NoError(s.svc.DeleteFrom(ctx, "r1", events.DeletionTableMeterUsage))
	s.NoError(s.svc.DeleteFrom(ctx, "r1", events.DeletionTableEvents))

	passed, _, err := s.svc.Verify(ctx, "r1")
	s.NoError(err)
	s.True(passed)
	s.NoError(s.svc.RecomputeDrafts(ctx, "r1"))
	s.NoError(s.svc.Complete(ctx, "r1"))

	s.Equal(types.EventDeletionStatusCompleted, s.firstRow("r1").DeletionStatus)
	s.Zero(s.firstRow("r1").ManifestRows)
}

func (s *EventDeletionServiceSuite) TestRecomputeDrafts_ErrorIsReturned() {
	s.seedCustomer("cust_1", "c1")
	s.seedMeteredFeature("feat_1", "m1", "api_call")
	s.seedSubscription("sub_1", "cust_1", "m1")
	edited := s.seedInvoice("inv_edited", "cust_1", lo.ToPtr("sub_1"), types.InvoiceStatusDraft, s.periodStart, s.periodEnd)
	edited.IsManuallyEdited = true
	s.NoError(s.GetStores().InvoiceRepo.Update(s.GetContext(), edited))
	s.seedRequest("r1", []string{"c1"}, []string{"feat_1"}, "c1")
	s.NoError(s.requestRepo.UpdateProgress(s.GetContext(), "r1", &events.DeletionProgress{ManifestRows: lo.ToPtr(uint64(2))}))

	err := s.svc.RecomputeDrafts(s.GetContext(), "r1")

	s.Error(err)
	s.NotErrorIs(err, types.ErrEventDeletionRetryable, "an edited draft refusal is permanent")
	s.Equal(types.EventDeletionStepRecomputing, s.firstRow("r1").Step)
}

func (s *EventDeletionServiceSuite) TestComputeDrafts_ComputeFailureStaysRetryable() {
	s.seedCustomer("cust_1", "c1")
	s.seedInvoice("inv_draft", "cust_1", lo.ToPtr("sub_gone"), types.InvoiceStatusDraft, s.periodStart, s.periodEnd)

	scope := &events.MeterUsageQueryParams{StartTime: s.periodStart, EndTime: s.periodEnd}
	err := s.svc.computeDrafts(s.GetContext(), NewInvoiceService(s.params()), "sub_gone", scope)

	s.Require().Error(err)
	s.ErrorIs(err, types.ErrEventDeletionRetryable)
	s.True(ierr.IsNotFound(err), "the underlying cause stays visible")
}

func (s *EventDeletionServiceSuite) TestRecomputeDrafts_EmptyManifestStillRepairsDrafts() {
	s.seedCustomer("cust_1", "c1")
	s.seedMeteredFeature("feat_1", "m1", "api_call")
	s.seedSubscription("sub_1", "cust_1", "m1")
	edited := s.seedInvoice("inv_edited", "cust_1", lo.ToPtr("sub_1"), types.InvoiceStatusDraft, s.periodStart, s.periodEnd)
	edited.IsManuallyEdited = true
	s.NoError(s.GetStores().InvoiceRepo.Update(s.GetContext(), edited))
	s.seedRequest("r1", []string{"c1"}, []string{"feat_1"}, "c1")

	err := s.svc.RecomputeDrafts(s.GetContext(), "r1")

	s.Error(err, "a resubmitted request with an empty manifest still visits the drafts")
	s.Equal(types.EventDeletionStepRecomputing, s.firstRow("r1").Step)
}

func (s *EventDeletionServiceSuite) TestRecomputeDrafts_DropsCheckpointsSpanningTheWindow() {
	s.seedCustomer("cust_1", "c1")
	s.seedCustomer("cust_2", "c2")
	s.seedMeteredFeature("feat_1", "m1", "api_call")
	s.seedRequest("r1", []string{"c1"}, []string{"feat_1"}, "c1")

	seed := func(id, customerID, meterID string, until time.Time) {
		_, err := s.GetStores().MeterUsageCheckpointRepo.Upsert(s.GetContext(), &meterusagecheckpoint.MeterUsageCheckpoint{
			ID:              id,
			CustomerID:      customerID,
			MeterID:         meterID,
			AggregationType: types.AggregationSum,
			Total:           decimal.NewFromInt(5),
			AggregatedUntil: until,
			EnvironmentID:   types.GetEnvironmentID(s.GetContext()),
			BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
		})
		s.NoError(err)
	}
	seed("ck_before", "cust_1", "m1", s.periodStart)
	seed("ck_inside", "cust_1", "m1", s.periodEnd)
	seed("ck_other_meter", "cust_1", "m2", s.periodEnd)
	seed("ck_other_customer", "cust_2", "m1", s.periodEnd)

	s.NoError(s.svc.RecomputeDrafts(s.GetContext(), "r1"))

	latest := func(customerID, meterID string) *meterusagecheckpoint.MeterUsageCheckpoint {
		got, err := s.GetStores().MeterUsageCheckpointRepo.GetLatestBefore(s.GetContext(), meterusagecheckpoint.GetLatestBeforeParams{
			CustomerID:      customerID,
			MeterID:         meterID,
			AggregationType: types.AggregationSum,
			Before:          s.periodEnd.AddDate(1, 0, 0),
		})
		s.NoError(err)
		return got
	}

	s.Require().NotNil(latest("cust_1", "m1"))
	s.Equal("ck_before", latest("cust_1", "m1").ID, "a checkpoint at the window start is kept; the one after is removed")
	s.NotNil(latest("cust_1", "m2"), "another meter is untouched")
	s.NotNil(latest("cust_2", "m1"), "another customer is untouched")
}

func (s *EventDeletionServiceSuite) TestComputeDrafts_RefusesManuallyEditedDraft() {
	s.seedCustomer("cust_1", "c1")
	s.seedSubscription("sub_1", "cust_1")
	edited := s.seedInvoice("inv_edited", "cust_1", lo.ToPtr("sub_1"), types.InvoiceStatusDraft, s.periodStart, s.periodEnd)
	edited.IsManuallyEdited = true
	s.NoError(s.GetStores().InvoiceRepo.Update(s.GetContext(), edited))

	scope := &events.MeterUsageQueryParams{StartTime: s.periodStart, EndTime: s.periodEnd}
	err := s.svc.computeDrafts(s.GetContext(), NewInvoiceService(s.params()), "sub_1", scope)

	s.Error(err)
	s.True(ierr.IsValidation(err))
	s.NotErrorIs(err, types.ErrEventDeletionRetryable)
	s.Equal(string(types.EventDeletionReasonManuallyEditedDraft), s.errorDetails(err)["reason"])
	s.Equal("inv_edited", s.errorDetails(err)["invoice_id"])
}

func (s *EventDeletionServiceSuite) TestRecomputeDrafts_NoAffectedSubscriptionsIsNoop() {
	s.seedCustomer("cust_1", "c1")
	s.seedMeteredFeature("feat_m1", "m1", "ev_m1")
	s.seedRequest("r1", []string{"c1"}, []string{"feat_m1"}, "c1")

	s.NoError(s.svc.RecomputeDrafts(s.GetContext(), "r1"))
}

func (s *EventDeletionServiceSuite) TestComplete_RequiresVerified() {
	s.deletedRequest("r1")

	s.Error(s.svc.Complete(s.GetContext(), "r1"))

	s.Equal(types.EventDeletionStatusDeleting, s.firstRow("r1").DeletionStatus)
}

func (s *EventDeletionServiceSuite) TestComplete_ReleasesLocksAndMovesToRechecking() {
	s.verifiedRequest("r1")
	ctx := s.GetContext()
	s.NoError(s.svc.NoteFailure(ctx, "r1", types.EventDeletionStepRecomputing, "CH_TIMEOUT"))
	key := cache.GenerateKey(ctx, cache.PrefixEvent, "e1")
	held, err := s.GetLocker().AcquireLock(ctx, key, time.Hour)
	s.NoError(err)
	s.True(held.AcquiredSuccessfully())

	s.NoError(s.svc.Complete(ctx, "r1"))

	row := s.firstRow("r1")
	s.Equal(types.EventDeletionStatusCompleted, row.DeletionStatus)
	s.Equal(types.EventDeletionStepRechecking, row.Step)
	s.Nil(row.LastError, "completed rows carry no last_error")
	reacquired, err := s.GetLocker().AcquireLock(ctx, key, time.Hour)
	s.NoError(err)
	s.True(reacquired.AcquiredSuccessfully())
}

type failingReleaseLocker struct {
	cache.Locker
}

func (failingReleaseLocker) ReleaseKeys(context.Context, ...string) error {
	return errors.New("redis unavailable")
}

func (s *EventDeletionServiceSuite) TestComplete_ReleaseErrorFailsAndLeavesRequestOpen() {
	s.verifiedRequest("r1")
	s.svc.Locker = failingReleaseLocker{Locker: s.GetLocker()}

	err := s.svc.Complete(s.GetContext(), "r1")

	s.Error(err)
	s.Equal(types.EventDeletionStatusDeleting, s.firstRow("r1").DeletionStatus)
}

func (s *EventDeletionServiceSuite) TestComplete_RetryAfterCompletedKeepsFreshLocks() {
	s.verifiedRequest("r1")
	ctx := s.GetContext()
	s.NoError(s.svc.Complete(ctx, "r1"))
	s.NoError(s.requestRepo.UpdateProgress(ctx, "r1", &events.DeletionProgress{Step: lo.ToPtr(types.EventDeletionStepCompleting)}))
	key := cache.GenerateKey(ctx, cache.PrefixEvent, "e1")
	fresh, err := s.GetLocker().AcquireLock(ctx, key, time.Hour)
	s.NoError(err)
	s.True(fresh.AcquiredSuccessfully())

	s.NoError(s.svc.Complete(ctx, "r1"))

	s.Equal(types.EventDeletionStepRechecking, s.firstRow("r1").Step)
	contender, err := s.GetLocker().AcquireLock(ctx, key, time.Hour)
	s.NoError(err)
	s.False(contender.AcquiredSuccessfully(), "the re-ingest's lock must not be released by a retry")
}

func (s *EventDeletionServiceSuite) TestRecheck_CountsReingestSeparately() {
	s.verifiedRequest("r1")
	s.NoError(s.svc.Complete(s.GetContext(), "r1"))
	completedAt := *s.firstRow("r1").CompletedAt
	s.logRepo.SeedEvents(testutil.SeededEvent{
		EventID:            "e1",
		ExternalCustomerID: "c1",
		Timestamp:          s.insidePeriod,
		IngestedAt:         completedAt.Add(time.Minute),
	})

	s.NoError(s.svc.Recheck(s.GetContext(), "r1"))

	row := s.firstRow("r1")
	s.EqualValues(0, row.Recheck.Survivors)
	s.EqualValues(1, row.Recheck.Reingested)
	s.False(row.Recheck.CheckedAt.IsZero())
	s.Equal(types.EventDeletionStepDone, row.Step)
}

func (s *EventDeletionServiceSuite) TestRecheck_SurvivorsAreCounted() {
	s.verifiedRequest("r1")
	s.NoError(s.svc.Complete(s.GetContext(), "r1"))
	completedAt := *s.firstRow("r1").CompletedAt
	late := s.usage("e1", "m1", "c1")
	late.IngestedAt = completedAt.Add(-time.Minute)
	s.logRepo.SeedUsage(late)

	s.NoError(s.svc.Recheck(s.GetContext(), "r1"))

	s.EqualValues(2, s.firstRow("r1").Recheck.Survivors)
}

func (s *EventDeletionServiceSuite) TestScopeFor_ResolvesMeterIDsFromFeatureIDs() {
	s.seedMeteredFeature("feat_m1", "m1", "ev_m1")
	s.seedRequest("r1", []string{"c1"}, []string{"feat_m1"}, "c1")
	row := s.firstRow("r1")
	s.Equal([]string{"feat_m1"}, row.FeatureIDs)

	scope, _, err := s.svc.scopeFor(s.GetContext(), []*events.DeletionRequest{row})

	s.NoError(err)
	s.Equal([]string{"m1"}, scope.MeterIDs)
	s.Equal([]string{"c1"}, scope.ExternalCustomerIDs)
}

func (s *EventDeletionServiceSuite) TestDriveMutation_StopsReplacingAfterCap() {
	s.recordedRequest("r1")
	s.svc.mutationPoll = 0
	s.svc.failingGrace = 0
	failing := make([]events.MutationStatus, 10)
	for i := range failing {
		failing[i] = events.MutationStatus{State: events.MutationFailing}
	}
	for attempt := 0; attempt <= maxMutationAttempts+1; attempt++ {
		s.logRepo.QueueMutationStatus(deletionMarker("r1", events.DeletionTableMeterUsage, attempt), failing...)
	}

	err := s.svc.DeleteFrom(s.GetContext(), "r1", events.DeletionTableMeterUsage)

	s.Require().Error(err)
	s.True(errors.Is(err, types.ErrEventDeletionFailureNoted))
	s.True(ierr.IsInvalidOperation(err))
	s.Len(s.logRepo.Killed(), maxMutationAttempts+1)
	s.Len(s.logRepo.Submitted(), maxMutationAttempts)
	s.Equal("MUTATION_FAILING", lo.FromPtr(s.firstRow("r1").LastError))
}

func (s *EventDeletionServiceSuite) TestComplete_RetryAfterCompletedClearsLastError() {
	s.verifiedRequest("r1")
	ctx := s.GetContext()
	s.NoError(s.svc.Complete(ctx, "r1"))
	s.NoError(s.svc.NoteFailure(ctx, "r1", types.EventDeletionStepCompleting, "INTERNAL_ERROR"))

	s.NoError(s.svc.Complete(ctx, "r1"))

	row := s.firstRow("r1")
	s.Equal(types.EventDeletionStepRechecking, row.Step)
	s.Nil(row.LastError, "a retried completion must stay eligible for its recheck")
}

func (s *EventDeletionServiceSuite) TestRecheck_DropsCheckpointsSavedAfterTheDelete() {
	s.seedCustomer("cust_1", "c1")
	s.verifiedRequest("r1")
	s.NoError(s.svc.Complete(s.GetContext(), "r1"))
	_, err := s.GetStores().MeterUsageCheckpointRepo.Upsert(s.GetContext(), &meterusagecheckpoint.MeterUsageCheckpoint{
		ID:              "ck_late",
		CustomerID:      "cust_1",
		MeterID:         "m1",
		AggregationType: types.AggregationSum,
		Total:           decimal.NewFromInt(5),
		AggregatedUntil: s.periodEnd,
		EnvironmentID:   types.GetEnvironmentID(s.GetContext()),
		BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
	})
	s.NoError(err)

	s.NoError(s.svc.Recheck(s.GetContext(), "r1"))

	got, err := s.GetStores().MeterUsageCheckpointRepo.GetLatestBefore(s.GetContext(), meterusagecheckpoint.GetLatestBeforeParams{
		CustomerID:      "cust_1",
		MeterID:         "m1",
		AggregationType: types.AggregationSum,
		Before:          s.periodEnd.AddDate(1, 0, 0),
	})
	s.NoError(err)
	s.Nil(got)
}

func (s *EventDeletionServiceSuite) seedLegacy(reqID, externalID string, startedAgo time.Duration) {
	s.seedRequest(reqID, []string{externalID}, nil, externalID)
	s.firstRow(reqID).Step = ""
	s.firstRow(reqID).StartedAt = clock.Now().Add(-startedAgo)
}

func (s *EventDeletionServiceSuite) TestListPending_ClosesAbandonedLegacyRowsOnly() {
	s.seedLegacy("old_legacy", "ext_old", 2*time.Hour)
	s.seedLegacy("young_legacy", "ext_young", 10*time.Minute)

	pending, err := s.svc.ListPending(s.GetContext())

	s.NoError(err)
	s.Empty(pending.Deletions)
	old := s.firstRow("old_legacy")
	s.Equal(types.EventDeletionStatusFailed, old.DeletionStatus)
	s.Equal(types.EventDeletionReasonAbandoned.String(), lo.FromPtr(old.FailureReason))
	s.Equal(types.EventDeletionStatusDeleting, s.firstRow("young_legacy").DeletionStatus, "an old pod may still run it")
}

func (s *EventDeletionServiceSuite) TestListPending_SkipsLegacyCompletedRechecks() {
	s.seedLegacy("legacy_done", "ext_legacy", 5*time.Hour)
	s.completeAt("legacy_done", 3*time.Hour)

	pending, err := s.svc.ListPending(s.GetContext())

	s.NoError(err)
	s.Empty(pending.Rechecks)
}

func (s *EventDeletionServiceSuite) TestListPending_CapsEachListOldestFirst() {
	total := MaxPendingDeletions + 5
	for i := 0; i < total; i++ {
		ext := fmt.Sprintf("ext_%d", i)
		s.seedPending(fmt.Sprintf("d%d", i), ext, time.Hour+time.Duration(total-i)*time.Second)
		s.seedPending(fmt.Sprintf("c%d", i), ext+"_c", 5*time.Hour)
		s.completeAt(fmt.Sprintf("c%d", i), 2*time.Hour+time.Duration(total-i)*time.Second)
	}

	pending, err := s.svc.ListPending(s.GetContext())

	s.NoError(err)
	s.Len(pending.Deletions, MaxPendingDeletions)
	s.Len(pending.Rechecks, MaxPendingDeletions)
	s.Equal("d0", pending.Deletions[0].RequestID, "oldest first")
	s.Equal("c0", pending.Rechecks[0].RequestID, "oldest first")
}

func (s *EventDeletionServiceSuite) TestRetry_LegacyRowIsInvalidNotConflict() {
	s.seedLegacy("legacy", "ext_legacy", 10*time.Minute)

	_, err := s.svc.Retry(s.GetContext(), "legacy")

	s.True(ierr.IsInvalidOperation(err))
	s.False(ierr.IsAlreadyExists(err))
}
