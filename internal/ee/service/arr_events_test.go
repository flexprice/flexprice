package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
)

type countingSettingsRepo struct {
	settings.Repository
	reads int
}

func (r *countingSettingsRepo) GetByKey(ctx context.Context, key types.SettingKey) (*settings.Setting, error) {
	r.reads++
	return r.Repository.GetByKey(ctx, key)
}

type ARREventsSuite struct {
	testutil.BaseServiceTestSuite
	svc          *arrService
	settingsRepo *countingSettingsRepo
	temporalSvc  *arrStubTemporalService
	origGetter   func() temporalservice.TemporalService
}

func TestARREventsSuite(t *testing.T) {
	suite.Run(t, new(ARREventsSuite))
}

func (s *ARREventsSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.settingsRepo = &countingSettingsRepo{Repository: s.GetStores().SettingsRepo}
	s.temporalSvc = &arrStubTemporalService{}
	s.origGetter = arrTemporalService
	arrTemporalService = func() temporalservice.TemporalService { return s.temporalSvc }

	s.svc = NewARRService(ServiceParams{
		Logger:                   s.GetLogger(),
		Config:                   s.GetConfig(),
		DB:                       s.GetDB(),
		SubRepo:                  s.GetStores().SubscriptionRepo,
		SubscriptionLineItemRepo: s.GetStores().SubscriptionLineItemRepo,
		SubscriptionPhaseRepo:    s.GetStores().SubscriptionPhaseRepo,
		PriceRepo:                s.GetStores().PriceRepo,
		MeterRepo:                s.GetStores().MeterRepo,
		CommitmentRepo:           s.GetStores().CommitmentRepo,
		CouponRepo:               s.GetStores().CouponRepo,
		CouponAssociationRepo:    s.GetStores().CouponAssociationRepo,
		SettingsRepo:             s.settingsRepo,
		ARRFactRepo:              s.GetStores().ARRFactRepo,
	}).(*arrService)
}

func (s *ARREventsSuite) TearDownTest() {
	arrTemporalService = s.origGetter
	s.BaseServiceTestSuite.TearDownTest()
}

func (s *ARREventsSuite) enableARR(calcVersion int) {
	ctx := s.GetContext()
	val := map[string]interface{}{"enabled": true}
	if calcVersion > 0 {
		val["calc_version"] = calcVersion
	}
	s.Require().NoError(s.GetStores().SettingsRepo.Create(ctx, &settings.Setting{
		ID:            "set_arr",
		Key:           types.SettingKeyARRConfig,
		Value:         val,
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}))
}

func (s *ARREventsSuite) seedActiveSub(subID string) {
	ctx := s.GetContext()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	priceID := "price_" + subID
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, &price.Price{
		ID:                 priceID,
		ProductID:          "prod_1",
		Type:               types.PRICE_TYPE_FIXED,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		Amount:             decimal.NewFromInt(100),
		Currency:           "usd",
		EnvironmentID:      types.GetEnvironmentID(ctx),
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}))
	sub := &subscription.Subscription{
		ID:                 subID,
		CustomerID:         "cust_1",
		PlanID:             "plan_1",
		SubscriptionStatus: types.SubscriptionStatusActive,
		SubscriptionType:   types.SubscriptionTypeStandalone,
		Currency:           "usd",
		Timezone:           "UTC",
		BillingAnchor:      start,
		StartDate:          start,
		CurrentPeriodStart: start,
		CurrentPeriodEnd:   start.AddDate(0, 1, 0),
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		EnvironmentID:      types.GetEnvironmentID(ctx),
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	line := &subscription.SubscriptionLineItem{
		ID:             "li_" + subID,
		SubscriptionID: subID,
		CustomerID:     "cust_1",
		PriceID:        priceID,
		PriceType:      types.PRICE_TYPE_FIXED,
		Quantity:       decimal.NewFromInt(1),
		Currency:       "usd",
		StartDate:      start,
		EnvironmentID:  types.GetEnvironmentID(ctx),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, []*subscription.SubscriptionLineItem{line}))
}

func (s *ARREventsSuite) buildMsg(eventID string, name types.WebhookEventName, payload any) *message.Message {
	ctx := s.GetContext()
	rawPayload, err := json.Marshal(payload)
	s.Require().NoError(err)
	rawEvent, err := json.Marshal(types.WebhookEvent{
		ID:            eventID,
		EventName:     name,
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		UserID:        types.GetUserID(ctx),
		Timestamp:     time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		Payload:       rawPayload,
	})
	s.Require().NoError(err)
	return message.NewMessage(eventID, rawEvent)
}

func (s *ARREventsSuite) TestUnrelatedEventsSkipFlagAndDB() {
	unrelated := []types.WebhookEventName{
		types.WebhookEventInvoiceUpdateFinalized,
		types.WebhookEventPaymentSuccess,
		types.WebhookEventWalletCreated,
		types.WebhookEventCreditNoteCreated,
		types.WebhookEventSubscriptionDraftCreated,
		types.WebhookEventCustomerUpdated,
	}
	for _, name := range unrelated {
		s.Run(name, func() {
			s.settingsRepo.reads = 0
			err := s.svc.processARREvent(context.Background(), s.buildMsg("sev_"+name, name, map[string]string{"id": "1"}))
			s.Require().NoError(err)
			s.Zero(s.settingsRepo.reads)
			s.Empty(s.temporalSvc.calls)
		})
	}
}

func (s *ARREventsSuite) TestFlagOffSkipsComputeAndWorkflow() {
	s.seedActiveSub("sub_off")

	err := s.svc.processARREvent(context.Background(), s.buildMsg("sev_sub", types.WebhookEventSubscriptionUpdated, webhookDto.InternalSubscriptionEvent{SubscriptionID: "sub_off"}))
	s.Require().NoError(err)
	facts, err := s.GetStores().ARRFactRepo.ListBySubscription(s.GetContext(), "sub_off")
	s.Require().NoError(err)
	s.Empty(facts)

	err = s.svc.processARREvent(context.Background(), s.buildMsg("sev_sync", types.WebhookEventPriceSyncCompleted, webhookDto.InternalPriceSyncEvent{EntityType: types.SystemEntityTypePlan, EntityID: "plan_1"}))
	s.Require().NoError(err)
	s.Empty(s.temporalSvc.calls)
}

func (s *ARREventsSuite) TestInlineTriggerEventsComputeSubscription() {
	s.enableARR(1)
	ctx := s.GetContext()

	tests := []struct {
		name    string
		event   types.WebhookEventName
		payload func(subID, phaseID string) any
	}{
		{name: "subscription.created", event: types.WebhookEventSubscriptionCreated, payload: func(subID, _ string) any { return webhookDto.InternalSubscriptionEvent{SubscriptionID: subID} }},
		{name: "subscription.activated", event: types.WebhookEventSubscriptionActivated, payload: func(subID, _ string) any { return webhookDto.InternalSubscriptionEvent{SubscriptionID: subID} }},
		{name: "subscription.updated", event: types.WebhookEventSubscriptionUpdated, payload: func(subID, _ string) any { return webhookDto.InternalSubscriptionEvent{SubscriptionID: subID} }},
		{name: "subscription.paused", event: types.WebhookEventSubscriptionPaused, payload: func(subID, _ string) any { return webhookDto.InternalSubscriptionEvent{SubscriptionID: subID} }},
		{name: "subscription.cancelled", event: types.WebhookEventSubscriptionCancelled, payload: func(subID, _ string) any { return webhookDto.InternalSubscriptionEvent{SubscriptionID: subID} }},
		{name: "subscription.resumed", event: types.WebhookEventSubscriptionResumed, payload: func(subID, _ string) any { return webhookDto.InternalSubscriptionEvent{SubscriptionID: subID} }},
		{name: "subscription.plan_changed", event: types.WebhookEventSubscriptionPlanChanged, payload: func(subID, _ string) any { return webhookDto.InternalSubscriptionEvent{SubscriptionID: subID} }},
		{name: "subscription.phase.created", event: types.WebhookEventSubscriptionPhaseCreated, payload: func(_, phaseID string) any { return webhookDto.InternalSubscriptionPhaseEvent{PhaseID: phaseID} }},
		{name: "subscription.phase.updated", event: types.WebhookEventSubscriptionPhaseUpdated, payload: func(_, phaseID string) any { return webhookDto.InternalSubscriptionPhaseEvent{PhaseID: phaseID} }},
		{name: "subscription.phase.deleted", event: types.WebhookEventSubscriptionPhaseDeleted, payload: func(_, phaseID string) any { return webhookDto.InternalSubscriptionPhaseEvent{PhaseID: phaseID} }},
		{name: "commitment.created", event: types.WebhookEventCommitmentCreated, payload: func(subID, _ string) any { return webhookDto.InternalCommitmentEvent{SubscriptionID: subID} }},
		{name: "commitment.updated", event: types.WebhookEventCommitmentUpdated, payload: func(subID, _ string) any { return webhookDto.InternalCommitmentEvent{SubscriptionID: subID} }},
		{name: "commitment.terminated", event: types.WebhookEventCommitmentTerminated, payload: func(subID, _ string) any { return webhookDto.InternalCommitmentEvent{SubscriptionID: subID} }},
		{name: "price.product_changed sub", event: types.WebhookEventPriceProductChanged, payload: func(subID, _ string) any {
			return webhookDto.InternalPriceProductChangedEvent{PriceID: "p1", EntityType: types.PRICE_ENTITY_TYPE_SUBSCRIPTION, EntityID: subID, ProductID: "prod_1"}
		}},
	}

	for i, tc := range tests {
		s.Run(tc.name, func() {
			subID := "sub_" + string(rune('a'+i))
			phaseID := "phase_" + string(rune('a'+i))
			s.seedActiveSub(subID)
			s.Require().NoError(s.GetStores().SubscriptionPhaseRepo.Create(ctx, &subscription.SubscriptionPhase{
				ID:             phaseID,
				SubscriptionID: subID,
				StartDate:      time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				EnvironmentID:  types.GetEnvironmentID(ctx),
				BaseModel:      types.GetDefaultBaseModel(ctx),
			}))

			err := s.svc.processARREvent(context.Background(), s.buildMsg("sev_"+subID, tc.event, tc.payload(subID, phaseID)))
			s.Require().NoError(err)

			facts, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, subID)
			s.Require().NoError(err)
			s.NotEmpty(facts)
			s.Empty(s.temporalSvc.calls)
		})
	}
}

func (s *ARREventsSuite) TestBulkEventsStartWorkflow() {
	s.enableARR(3)
	ctx := s.GetContext()

	tests := []struct {
		name      string
		eventID   string
		eventName types.WebhookEventName
		payload   any
		wantScope types.ARRComputeScope
		wantID    string
	}{
		{
			name:      "price_sync plan",
			eventID:   "sev_1",
			eventName: types.WebhookEventPriceSyncCompleted,
			payload:   webhookDto.InternalPriceSyncEvent{EntityType: types.SystemEntityTypePlan, EntityID: "plan_1"},
			wantScope: types.ARRComputeScopePlan,
			wantID:    "plan_1",
		},
		{
			name:      "price_sync addon",
			eventID:   "sev_2",
			eventName: types.WebhookEventPriceSyncCompleted,
			payload:   webhookDto.InternalPriceSyncEvent{EntityType: types.SystemEntityTypeAddon, EntityID: "addon_1"},
			wantScope: types.ARRComputeScopeAddon,
			wantID:    "addon_1",
		},
		{
			name:      "product_changed plan",
			eventID:   "sev_3",
			eventName: types.WebhookEventPriceProductChanged,
			payload:   webhookDto.InternalPriceProductChangedEvent{PriceID: "p1", EntityType: types.PRICE_ENTITY_TYPE_PLAN, EntityID: "plan_2", ProductID: "prod_1"},
			wantScope: types.ARRComputeScopePrice,
			wantID:    "p1",
		},
		{
			name:      "product_changed addon",
			eventID:   "sev_4",
			eventName: types.WebhookEventPriceProductChanged,
			payload:   webhookDto.InternalPriceProductChangedEvent{PriceID: "p2", EntityType: types.PRICE_ENTITY_TYPE_ADDON, EntityID: "addon_2", ProductID: "prod_1"},
			wantScope: types.ARRComputeScopePrice,
			wantID:    "p2",
		},
	}

	for _, tc := range tests {
		s.Run(tc.name, func() {
			s.temporalSvc.calls = nil
			err := s.svc.processARREvent(context.Background(), s.buildMsg(tc.eventID, tc.eventName, tc.payload))
			s.Require().NoError(err)
			s.Require().Len(s.temporalSvc.calls, 1)
			call := s.temporalSvc.calls[0]
			s.Equal("arr-compute-"+tc.eventID, call.opts.ID)
			s.Equal(types.TemporalTaskQueueARR.String(), call.opts.TaskQueue)
			s.Equal(enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY, call.opts.WorkflowIDReusePolicy)
			s.Equal(types.TemporalARRComputeWorkflow, call.wfType)
			s.Equal(models.ARRComputeInput{
				TenantID:       types.GetTenantID(ctx),
				EnvironmentID:  types.GetEnvironmentID(ctx),
				Scope:          tc.wantScope,
				ScopeID:        tc.wantID,
				ARRCalcVersion: 3,
			}, call.input)
		})
	}
}

func (s *ARREventsSuite) TestStartProductCompute() {
	s.Require().NoError(s.svc.StartProductCompute(s.GetContext(), "prod_1", "run_1"))
	s.Empty(s.temporalSvc.calls, "ARR is off")

	s.enableARR(3)
	s.Require().NoError(s.svc.StartProductCompute(s.GetContext(), "prod_1", "run_1"))
	s.Require().Len(s.temporalSvc.calls, 1)
	s.Equal("arr-compute-run_1", s.temporalSvc.calls[0].opts.ID)
	s.Equal(models.ARRComputeInput{
		TenantID:       types.GetTenantID(s.GetContext()),
		EnvironmentID:  types.GetEnvironmentID(s.GetContext()),
		Scope:          types.ARRComputeScopeProduct,
		ScopeID:        "prod_1",
		ARRCalcVersion: 3,
	}, s.temporalSvc.calls[0].input)
}

func (s *ARREventsSuite) TestErrorHandlingAndIdempotency() {
	s.enableARR(1)

	// Missing subscription and missing phase ack cleanly.
	s.NoError(s.svc.processARREvent(context.Background(), s.buildMsg("sev_nf_sub", types.WebhookEventSubscriptionUpdated, webhookDto.InternalSubscriptionEvent{SubscriptionID: "missing"})))
	s.NoError(s.svc.processARREvent(context.Background(), s.buildMsg("sev_nf_phase", types.WebhookEventSubscriptionPhaseDeleted, webhookDto.InternalSubscriptionPhaseEvent{PhaseID: "missing"})))

	// Unrelated price entity type (costsheet) is ignored.
	s.NoError(s.svc.processARREvent(context.Background(), s.buildMsg("sev_cs", types.WebhookEventPriceProductChanged, webhookDto.InternalPriceProductChangedEvent{PriceID: "p", EntityType: types.PRICE_ENTITY_TYPE_COSTSHEET, EntityID: "cs_1", ProductID: "prod_1"})))
	s.Empty(s.temporalSvc.calls)

	// AlreadyStarted and ErrAlreadyExists are idempotent no-ops.
	s.temporalSvc.startErr = &serviceerror.WorkflowExecutionAlreadyStarted{Message: "dup"}
	s.NoError(s.svc.processARREvent(context.Background(), s.buildMsg("sev_dup1", types.WebhookEventPriceSyncCompleted, webhookDto.InternalPriceSyncEvent{EntityType: types.SystemEntityTypePlan, EntityID: "plan_1"})))

	s.temporalSvc.startErr = ierr.NewError("dup").Mark(ierr.ErrAlreadyExists)
	s.NoError(s.svc.processARREvent(context.Background(), s.buildMsg("sev_dup2", types.WebhookEventPriceSyncCompleted, webhookDto.InternalPriceSyncEvent{EntityType: types.SystemEntityTypePlan, EntityID: "plan_1"})))

	// Transient error is returned for router retry + DLQ.
	transient := errors.New("temporal unavailable")
	s.temporalSvc.startErr = transient
	err := s.svc.processARREvent(context.Background(), s.buildMsg("sev_err", types.WebhookEventPriceSyncCompleted, webhookDto.InternalPriceSyncEvent{EntityType: types.SystemEntityTypePlan, EntityID: "plan_1"}))
	s.ErrorIs(err, transient)

	// Malformed JSON and missing IDs are dropped cleanly.
	s.NoError(s.svc.processARREvent(context.Background(), message.NewMessage("bad", []byte("{"))))
	s.NoError(s.svc.processARREvent(context.Background(), s.buildMsg("empty", types.WebhookEventSubscriptionUpdated, webhookDto.InternalSubscriptionEvent{})))
}
