package service

import (
	"context"
	"encoding/json"
	"errors"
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
	}
}

// newService stubs the workflow start.
func (s *EventDeletionServiceSuite) newService() *eventDeletionService {
	svc := NewEventDeletionService(s.params()).(*eventDeletionService)
	svc.startWorkflow = func(context.Context, string) error { return nil }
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
	s.Equal(types.EventDeletionStatusDeleting, resp.Status)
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
	s.Equal(types.EventDeletionStatusDeleting, resp.Status)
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

// Abandoned rows must not refuse.
func (s *EventDeletionServiceSuite) TestDelete_ClosesAnAbandonedRowAndProceeds() {
	s.seedCustomer("cust_1", "ext_1")
	s.logRepo.SeedUsage(testutil.SeededUsage{EventID: "evt_1", MeterID: "meter_a",
		ExternalCustomerID: "ext_1", Timestamp: s.insidePeriod, QtyTotal: decimal.NewFromInt(5)})
	s.NoError(s.requestRepo.CreateBulk(s.GetContext(), []*events.DeletionRequest{{
		ID:                 "evtdel_abandoned",
		RequestID:          "req_abandoned",
		ExternalCustomerID: "ext_1",
		PeriodStart:        s.periodStart,
		PeriodEnd:          s.periodEnd,
		DeletionStatus:     types.EventDeletionStatusDeleting,
		StartedAt:          time.Now().UTC().Add(-2 * abandonAge),
	}}))

	_, err := s.svc.Delete(s.GetContext(), s.request())
	s.NoError(err)

	rows := s.stateRows()
	s.Len(rows, 2, "the abandoned row is closed, the retry adds its own")

	byID := lo.SliceToMap(rows, func(r *events.DeletionRequest) (string, *events.DeletionRequest) { return r.ID, r })
	abandoned := byID["evtdel_abandoned"]
	s.Equal(types.EventDeletionStatusFailed, abandoned.DeletionStatus)
	s.Require().NotNil(abandoned.FailureReason)
	s.Equal(types.EventDeletionReasonAbandoned.String(), *abandoned.FailureReason)
}

// Slow deletions still refuse.
func (s *EventDeletionServiceSuite) TestDelete_RefusesWhileAnotherIsStillWithinItsDeadline() {
	s.seedCustomer("cust_1", "ext_1")
	s.NoError(s.requestRepo.CreateBulk(s.GetContext(), []*events.DeletionRequest{{
		ID:                 "evtdel_slow",
		RequestID:          "req_slow",
		ExternalCustomerID: "ext_1",
		PeriodStart:        s.periodStart,
		PeriodEnd:          s.periodEnd,
		DeletionStatus:     types.EventDeletionStatusDeleting,
		StartedAt:          time.Now().UTC().Add(-abandonAge / 2),
	}}))

	_, err := s.svc.Delete(s.GetContext(), s.request())

	s.Error(err)
	s.True(ierr.IsAlreadyExists(err))
	s.assertNothingDeleted()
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

func (s *EventDeletionServiceSuite) TestInProgressFilter_ClaimedRowNeverStale() {
	claimedAt := time.Now().UTC().Add(-3 * time.Hour)
	s.NoError(s.requestRepo.CreateBulk(s.GetContext(), []*events.DeletionRequest{
		{
			ID:                 "evtdel_claimed",
			RequestID:          "req_claimed",
			ExternalCustomerID: "cust_1",
			PeriodStart:        s.periodStart,
			PeriodEnd:          s.periodEnd,
			DeletionStatus:     types.EventDeletionStatusDeleting,
			StartedAt:          time.Now().UTC().Add(-3 * time.Hour),
			ClaimedAt:          &claimedAt,
		},
	}))

	rows, err := s.requestRepo.ListAll(s.GetContext(), inProgressDeletionFilter([]string{"cust_1"}))

	s.NoError(err)
	s.Len(rows, 1)
}

func (s *EventDeletionServiceSuite) TestAbandonedFilter_SkipsClaimedRows() {
	claimedAt := time.Now().UTC().Add(-3 * time.Hour)
	s.NoError(s.requestRepo.CreateBulk(s.GetContext(), []*events.DeletionRequest{
		{
			ID:                 "evtdel_claimed",
			RequestID:          "req_claimed",
			ExternalCustomerID: "cust_1",
			PeriodStart:        s.periodStart,
			PeriodEnd:          s.periodEnd,
			DeletionStatus:     types.EventDeletionStatusDeleting,
			StartedAt:          time.Now().UTC().Add(-3 * time.Hour),
			ClaimedAt:          &claimedAt,
		},
		{
			ID:                 "evtdel_unclaimed",
			RequestID:          "req_unclaimed",
			ExternalCustomerID: "cust_2",
			PeriodStart:        s.periodStart,
			PeriodEnd:          s.periodEnd,
			DeletionStatus:     types.EventDeletionStatusDeleting,
			StartedAt:          time.Now().UTC().Add(-3 * time.Hour),
		},
	}))

	rows, err := s.requestRepo.ListAll(s.GetContext(), abandonedDeletionFilter([]string{"cust_1", "cust_2"}))

	s.NoError(err)
	s.Require().Len(rows, 1)
	s.Equal("cust_2", rows[0].ExternalCustomerID)
}

// ---------- async delete, status, resume ----------

func (s *EventDeletionServiceSuite) TestDelete_StartsWorkflowThenCommits() {
	s.seedCustomer("cust_1", "ext_1")
	ctx := s.GetContext()

	var started string
	s.svc.startWorkflow = func(_ context.Context, id string) error {
		started = id

		fenced, listErr := s.requestRepo.ListByRequestID(ctx, id)
		s.NoError(listErr)
		s.Empty(fenced, "the workflow must start before the fence exists")

		return nil
	}

	resp, err := s.svc.Delete(ctx, s.request())

	s.NoError(err)
	s.True(strings.HasPrefix(resp.RequestID, "evdrun_"))
	s.Equal(started, resp.RequestID)
	s.Equal(types.EventDeletionStatusDeleting, resp.Status)

	rows, err := s.requestRepo.ListByRequestID(ctx, resp.RequestID)
	s.NoError(err)
	s.Len(rows, 1)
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

func (s *EventDeletionServiceSuite) TestDelete_StartFailureWritesNothing() {
	s.seedCustomer("cust_1", "ext_1")
	s.svc.startWorkflow = func(context.Context, string) error { return errors.New("unavailable") }

	_, err := s.svc.Delete(s.GetContext(), s.request())

	s.Error(err)
	s.assertNoStateRow()
}

func (s *EventDeletionServiceSuite) TestDelete_RefusesReplicatedClickHouse() {
	s.seedCustomer("cust_1", "ext_1")
	s.logRepo.Replicated = true

	_, err := s.svc.Delete(s.GetContext(), s.request())

	s.Error(err)
	s.True(ierr.IsInvalidOperation(err))
	s.assertNoStateRow()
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
	step := types.EventDeletionStepVerifying
	s.NoError(s.requestRepo.UpdateProgress(ctx, "r1", &events.DeletionProgress{
		Step:         &step,
		ManifestRows: &deleted,
	}))

	resp, err := s.svc.Get(ctx, "r1")

	s.NoError(err)
	s.Equal("r1", resp.RequestID)
	s.Equal(types.EventDeletionStatusDeleting, resp.Status)
	s.Equal(step, resp.Step)
	s.Equal(deleted, resp.DeletedEvents)
}

func (s *EventDeletionServiceSuite) TestResume_RefusesCompletedFailedAndUnclaimed() {
	ctx := s.GetContext()
	s.seedRequest("unclaimed", []string{"ext_1"}, nil, "ext_1")
	s.seedRequest("completed", []string{"ext_2"}, nil, "ext_2")
	s.seedRequest("failed", []string{"ext_3"}, nil, "ext_3")

	for _, id := range []string{"completed", "failed"} {
		claimed, err := s.requestRepo.Claim(ctx, id, clock.Now().Add(-abandonAge))
		s.NoError(err)
		s.True(claimed)
	}
	completedRows, err := s.requestRepo.ListByRequestID(ctx, "completed")
	s.NoError(err)
	s.NoError(s.requestRepo.MarkTerminal(ctx, []string{completedRows[0].ID}, types.EventDeletionStatusCompleted, ""))
	failedRows, err := s.requestRepo.ListByRequestID(ctx, "failed")
	s.NoError(err)
	s.NoError(s.requestRepo.MarkTerminal(ctx, []string{failedRows[0].ID}, types.EventDeletionStatusFailed, types.EventDeletionReasonAbandoned))

	calls := 0
	s.svc.startWorkflow = func(context.Context, string) error {
		calls++
		return nil
	}

	for _, id := range []string{"completed", "failed"} {
		_, err := s.svc.Resume(ctx, id)
		s.True(ierr.IsInvalidOperation(err), id)
	}

	_, err = s.svc.Resume(ctx, "unclaimed")
	s.True(ierr.IsAlreadyExists(err), "unclaimed is a 409")
	s.Zero(calls)
}

func (s *EventDeletionServiceSuite) TestResume_StartsClaimedRequest() {
	ctx := s.GetContext()
	s.seedRequest("r1", []string{"ext_1"}, nil, "ext_1")
	claimed, err := s.requestRepo.Claim(ctx, "r1", clock.Now().Add(-abandonAge))
	s.NoError(err)
	s.True(claimed)

	var started string
	s.svc.startWorkflow = func(_ context.Context, id string) error {
		started = id
		return nil
	}

	resp, err := s.svc.Resume(ctx, "r1")

	s.NoError(err)
	s.Equal("r1", started)
	s.Equal("r1", resp.RequestID)
	s.Equal(types.EventDeletionStatusDeleting, resp.Status)
}

func (s *EventDeletionServiceSuite) TestResume_AlreadyRunningIsNoop() {
	ctx := s.GetContext()
	s.seedRequest("r1", []string{"ext_1"}, nil, "ext_1")
	claimed, err := s.requestRepo.Claim(ctx, "r1", clock.Now().Add(-abandonAge))
	s.NoError(err)
	s.True(claimed)

	s.svc.startWorkflow = func(context.Context, string) error {
		return ierr.NewError("running").Mark(ierr.ErrAlreadyExists)
	}

	resp, err := s.svc.Resume(ctx, "r1")

	s.NoError(err)
	s.Equal("r1", resp.RequestID)
}

func (s *EventDeletionServiceSuite) TestResume_ClearsLastErrorOnStart() {
	ctx := s.GetContext()
	s.seedRequest("r1", []string{"ext_1"}, nil, "ext_1")
	claimed, err := s.requestRepo.Claim(ctx, "r1", clock.Now().Add(-abandonAge))
	s.NoError(err)
	s.True(claimed)
	s.NoError(s.svc.NoteFailure(ctx, "r1", types.EventDeletionStepRecomputing, "VALIDATION_ERROR"))
	s.NotNil(s.firstRow("r1").LastError)

	_, err = s.svc.Resume(ctx, "r1")

	s.NoError(err)
	s.Nil(s.firstRow("r1").LastError)
	s.Equal(types.EventDeletionStepRecomputing, s.firstRow("r1").Step)
}

func (s *EventDeletionServiceSuite) TestResume_AlreadyRunningKeepsLastError() {
	ctx := s.GetContext()
	s.seedRequest("r1", []string{"ext_1"}, nil, "ext_1")
	claimed, err := s.requestRepo.Claim(ctx, "r1", clock.Now().Add(-abandonAge))
	s.NoError(err)
	s.True(claimed)
	s.NoError(s.svc.NoteFailure(ctx, "r1", types.EventDeletionStepRecomputing, "VALIDATION_ERROR"))
	s.svc.startWorkflow = func(context.Context, string) error {
		return ierr.NewError("running").Mark(ierr.ErrAlreadyExists)
	}

	_, err = s.svc.Resume(ctx, "r1")

	s.NoError(err)
	s.NotNil(s.firstRow("r1").LastError)
}

func (s *EventDeletionServiceSuite) TestResume_UnknownIs404() {
	_, err := s.svc.Resume(s.GetContext(), "evdrun_missing")

	s.True(ierr.IsNotFound(err))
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

func (s *EventDeletionServiceSuite) TestClaim_MultiCustomerRequest() {
	s.seedRequest("r1", []string{"cust_1"}, nil, "cust_1", "parent_1")

	ok, err := s.svc.Claim(s.GetContext(), "r1")

	s.NoError(err)
	s.True(ok)
	rows, _ := s.requestRepo.ListByRequestID(s.GetContext(), "r1")
	s.Require().Len(rows, 2)
	s.NotNil(rows[0].ClaimedAt)
	s.NotNil(rows[1].ClaimedAt)
	s.Equal(types.EventDeletionStepClaiming, rows[0].Step)
}

func (s *EventDeletionServiceSuite) TestFailUnclaimed_ClosesUnclaimedOnly() {
	ctx := s.GetContext()
	s.seedRequest("unclaimed", []string{"ext_1"}, nil, "ext_1")
	s.seedRequest("claimed", []string{"ext_2"}, nil, "ext_2")
	claimed, err := s.requestRepo.Claim(ctx, "claimed", clock.Now().Add(-abandonAge))
	s.NoError(err)
	s.True(claimed)

	s.NoError(s.svc.FailUnclaimed(ctx, "unclaimed"))
	s.NoError(s.svc.FailUnclaimed(ctx, "claimed"))

	failed := s.firstRow("unclaimed")
	s.Equal(types.EventDeletionStatusFailed, failed.DeletionStatus)
	s.Equal(string(types.EventDeletionReasonClaimTimeout), lo.FromPtr(failed.FailureReason))
	s.Equal(types.EventDeletionStatusDeleting, s.firstRow("claimed").DeletionStatus,
		"a row claimed in the meantime must survive")
}

func (s *EventDeletionServiceSuite) TestClaim_UnknownRequest() {
	ok, err := s.svc.Claim(s.GetContext(), "missing")

	s.NoError(err)
	s.False(ok)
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

func (s *EventDeletionServiceSuite) TestClaim_LoserLeavesStepUnchanged() {
	s.seedRequest("r1", []string{"c1"}, nil, "c1")
	old := clock.Now().Add(-2 * abandonAge)
	rows, _ := s.requestRepo.ListByRequestID(s.GetContext(), "r1")
	rows[0].StartedAt = old
	s.NoError(s.requestRepo.UpdateProgress(s.GetContext(), "r1", &events.DeletionProgress{Step: lo.ToPtr(types.EventDeletionStepRecording)}))

	ok, err := s.svc.Claim(s.GetContext(), "r1")

	s.NoError(err)
	s.False(ok)
	s.Equal(types.EventDeletionStepRecording, s.firstRow("r1").Step)
}

func (s *EventDeletionServiceSuite) TestClaim_ResumeKeepsSavedStepAndManifest() {
	ctx := s.GetContext()
	s.seedRequest("r1", []string{"c1"}, nil, "c1")
	progress := &events.DeletionProgress{
		Step:                  lo.ToPtr(types.EventDeletionStepDeletingEvents),
		ManifestRows:          lo.ToPtr(uint64(7)),
		DeletedMeterUsageRows: lo.ToPtr(uint64(3)),
	}
	s.NoError(s.requestRepo.UpdateProgress(ctx, "r1", progress))
	claimed, err := s.requestRepo.Claim(ctx, "r1", clock.Now().Add(-abandonAge))
	s.NoError(err)
	s.True(claimed)

	ok, err := s.svc.Claim(ctx, "r1")

	s.NoError(err)
	s.True(ok)
	s.Equal(types.EventDeletionStepDeletingEvents, s.firstRow("r1").Step)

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

func (s *EventDeletionServiceSuite) TestRecomputeDrafts_EmptyManifestDoesNothing() {
	s.seedCustomer("cust_1", "c1")
	s.seedMeteredFeature("feat_1", "m1", "api_call")
	s.seedSubscription("sub_1", "cust_1", "m1")
	s.seedRequest("r1", []string{"c1"}, []string{"feat_1"}, "c1")

	err := s.svc.RecomputeDrafts(s.GetContext(), "r1")

	s.NoError(err, "a deletion that removed nothing must not recompute")
	s.Equal(types.EventDeletionStepRecomputing, s.firstRow("r1").Step)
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
