package service

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

type InvoiceEventDeletionGateSuite struct {
	testutil.BaseServiceTestSuite
	svc         *invoiceService
	paymentSvc  *paymentService
	requestRepo *testutil.InMemoryEventDeletionRequestStore
	periodStart time.Time
	periodEnd   time.Time
}

func TestInvoiceEventDeletionGate(t *testing.T) {
	suite.Run(t, new(InvoiceEventDeletionGateSuite))
}

func (s *InvoiceEventDeletionGateSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.periodStart = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	s.periodEnd = time.Date(2026, 3, 28, 0, 0, 0, 0, time.UTC)
	s.requestRepo = testutil.NewInMemoryEventDeletionRequestStore()

	s.svc = NewInvoiceService(ServiceParams{
		Logger:                   s.GetLogger(),
		Config:                   s.GetConfig(),
		DB:                       s.GetDB(),
		Locker:                   s.GetLocker(),
		CustomerRepo:             s.GetStores().CustomerRepo,
		InvoiceRepo:              s.GetStores().InvoiceRepo,
		EmailThreadRepo:          s.GetStores().EmailThreadRepo,
		InvoiceLineItemRepo:      s.GetStores().InvoiceLineItemRepo,
		SubRepo:                  s.GetStores().SubscriptionRepo,
		SubscriptionLineItemRepo: s.GetStores().SubscriptionLineItemRepo,
		PlanRepo:                 s.GetStores().PlanRepo,
		PriceRepo:                s.GetStores().PriceRepo,
		MeterRepo:                s.GetStores().MeterRepo,
		FeatureRepo:              s.GetStores().FeatureRepo,
		WalletRepo:               s.GetStores().WalletRepo,
		SettingsRepo:             s.GetStores().SettingsRepo,
		CheckoutSessionRepo:      s.GetStores().CheckoutSessionRepo,
		EnvironmentRepo:          s.GetStores().EnvironmentRepo,
		TenantRepo:               s.GetStores().TenantRepo,
		PaymentRepo:              s.GetStores().PaymentRepo,
		EventDeletionRequestRepo: s.requestRepo,
	}).(*invoiceService)
	s.paymentSvc = NewPaymentService(s.svc.ServiceParams).(*paymentService)
}

func (s *InvoiceEventDeletionGateSuite) TearDownTest() {
	s.BaseServiceTestSuite.TearDownTest()
	s.requestRepo.Clear()
}

func (s *InvoiceEventDeletionGateSuite) seedCustomer(id, externalID string) {
	s.NoError(s.GetStores().CustomerRepo.Create(s.GetContext(), &customer.Customer{
		ID:         id,
		ExternalID: externalID,
		Name:       id,
		BaseModel:  types.GetDefaultBaseModel(s.GetContext()),
	}))
}

func (s *InvoiceEventDeletionGateSuite) seedDeleting(externalCustomerID string, start, end time.Time) {
	s.NoError(s.requestRepo.CreateBulk(s.GetContext(), []*events.DeletionRequest{{
		ID:                 "evtdel_" + externalCustomerID,
		RequestID:          "req_live",
		ExternalCustomerID: externalCustomerID,
		PeriodStart:        start,
		PeriodEnd:          end,
		DeletionStatus:     types.EventDeletionStatusDeleting,
		StartedAt:          time.Now().UTC(),
	}}))
}

func (s *InvoiceEventDeletionGateSuite) draftInvoice(
	id, customerID string,
	subscriptionCustomerID *string,
	periodStart, periodEnd time.Time,
) *invoice.Invoice {
	computed := periodEnd.AddDate(0, 0, 1)
	inv := &invoice.Invoice{
		ID:                     id,
		CustomerID:             customerID,
		SubscriptionCustomerID: subscriptionCustomerID,
		InvoiceType:            types.InvoiceTypeOneOff,
		InvoiceStatus:          types.InvoiceStatusDraft,
		PaymentStatus:          types.PaymentStatusPending,
		BillingReason:          string(types.InvoiceBillingReasonManual),
		Currency:               "usd",
		AmountDue:              decimal.NewFromInt(10),
		AmountRemaining:        decimal.NewFromInt(10),
		Total:                  decimal.NewFromInt(10),
		Subtotal:               decimal.NewFromInt(10),
		PeriodStart:            &periodStart,
		PeriodEnd:              &periodEnd,
		LastComputedAt:         &computed,
		BaseModel:              types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().InvoiceRepo.Create(s.GetContext(), inv))
	return inv
}

func (s *InvoiceEventDeletionGateSuite) TestGate_HoldsAnInvoiceOverTheDeletedPeriod() {
	s.seedCustomer("cust_1", "ext_1")
	s.seedDeleting("ext_1", s.periodStart, s.periodEnd)
	inv := s.draftInvoice("inv_1", "cust_1", nil, s.periodStart, s.periodEnd)

	gated, err := s.svc.isInvoiceGatedOnEventDeletion(s.GetContext(), inv)

	s.NoError(err)
	s.Require().NotNil(gated)
	s.Equal("req_live", gated.RequestID)
}

func (s *InvoiceEventDeletionGateSuite) TestGate_OverlapShapes() {
	tests := []struct {
		name        string
		periodStart time.Time
		periodEnd   time.Time
		gated       bool
	}{
		{
			name:        "invoice period identical",
			periodStart: s.periodStart,
			periodEnd:   s.periodEnd,
			gated:       true,
		},
		{
			name:        "invoice starts before and ends inside",
			periodStart: s.periodStart.AddDate(0, 0, -10),
			periodEnd:   s.periodStart.AddDate(0, 0, 5),
			gated:       true,
		},
		{
			name:        "invoice starts inside and ends after",
			periodStart: s.periodEnd.AddDate(0, 0, -5),
			periodEnd:   s.periodEnd.AddDate(0, 0, 10),
			gated:       true,
		},
		{
			name:        "invoice contains the deleted period",
			periodStart: s.periodStart.AddDate(0, 0, -10),
			periodEnd:   s.periodEnd.AddDate(0, 0, 10),
			gated:       true,
		},
		{
			name:        "invoice entirely before",
			periodStart: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			periodEnd:   time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
			gated:       false,
		},
		{
			name:        "invoice entirely after",
			periodStart: s.periodEnd.AddDate(0, 0, 1),
			periodEnd:   s.periodEnd.AddDate(0, 0, 20),
			gated:       false,
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			s.seedCustomer("cust_1", "ext_1")
			s.seedDeleting("ext_1", s.periodStart, s.periodEnd)
			inv := s.draftInvoice("inv_1", "cust_1", nil, tt.periodStart, tt.periodEnd)

			gated, err := s.svc.isInvoiceGatedOnEventDeletion(s.GetContext(), inv)

			s.NoError(err)
			if tt.gated {
				s.NotNil(gated)
				return
			}
			s.Nil(gated)
		})
	}
}

func (s *InvoiceEventDeletionGateSuite) TestGate_MatchesOnSubscriptionCustomer() {
	s.seedCustomer("cust_payer", "ext_payer")
	s.seedCustomer("cust_usage", "ext_usage")
	s.seedDeleting("ext_usage", s.periodStart, s.periodEnd)

	inv := s.draftInvoice("inv_1", "cust_payer", lo.ToPtr("cust_usage"), s.periodStart, s.periodEnd)

	gated, err := s.svc.isInvoiceGatedOnEventDeletion(s.GetContext(), inv)

	s.NoError(err)
	s.Require().NotNil(gated)
	s.Equal("ext_usage", gated.ExternalCustomerID)
}

func (s *InvoiceEventDeletionGateSuite) seedSubscription(id, customerID string, subType types.SubscriptionType, parentID *string) *subscription.Subscription {
	sub := &subscription.Subscription{
		ID:                   id,
		CustomerID:           customerID,
		PlanID:               "plan_1",
		Currency:             "usd",
		SubscriptionStatus:   types.SubscriptionStatusActive,
		SubscriptionType:     subType,
		ParentSubscriptionID: parentID,
		CurrentPeriodStart:   s.periodStart,
		CurrentPeriodEnd:     s.periodEnd,
		BillingAnchor:        s.periodStart,
		StartDate:            s.periodStart,
		BillingCadence:       types.BILLING_CADENCE_RECURRING,
		BillingPeriod:        types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount:   1,
		BaseModel:            types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().SubscriptionRepo.Create(s.GetContext(), sub))
	return sub
}

func (s *InvoiceEventDeletionGateSuite) TestGate_ParentInvoiceHeldByInheritedChildDeletion() {
	s.seedCustomer("cust_parent", "ext_parent")
	s.seedCustomer("cust_child", "ext_child")
	parent := s.seedSubscription("sub_parent", "cust_parent", types.SubscriptionTypeParent, nil)
	s.seedSubscription("sub_child", "cust_child", types.SubscriptionTypeInherited, lo.ToPtr(parent.ID))
	s.seedDeleting("ext_child", s.periodStart, s.periodEnd)

	inv := s.draftInvoice("inv_parent", "cust_parent", nil, s.periodStart, s.periodEnd)
	inv.SubscriptionID = lo.ToPtr(parent.ID)

	externalIDs, err := s.svc.invoiceExternalCustomerIDs(s.GetContext(), inv)
	s.NoError(err)
	s.ElementsMatch([]string{"ext_parent", "ext_child"}, externalIDs)

	gated, err := s.svc.isInvoiceGatedOnEventDeletion(s.GetContext(), inv)
	s.NoError(err)
	s.Require().NotNil(gated)
	s.Equal("ext_child", gated.ExternalCustomerID)

	err = s.svc.rejectIfGatedOnEventDeletion(s.GetContext(), inv)
	s.Error(err)
	s.True(ierr.IsAlreadyExists(err))
}

func (s *InvoiceEventDeletionGateSuite) TestGate_IgnoresAnotherCustomersDeletion() {
	s.seedCustomer("cust_1", "ext_1")
	s.seedCustomer("cust_2", "ext_2")
	s.seedDeleting("ext_2", s.periodStart, s.periodEnd)

	inv := s.draftInvoice("inv_1", "cust_1", nil, s.periodStart, s.periodEnd)

	gated, err := s.svc.isInvoiceGatedOnEventDeletion(s.GetContext(), inv)

	s.NoError(err)
	s.Nil(gated)
}

func (s *InvoiceEventDeletionGateSuite) TestGate_ReleasesOnceTheDeletionIsTerminal() {
	s.seedCustomer("cust_1", "ext_1")
	s.seedDeleting("ext_1", s.periodStart, s.periodEnd)
	inv := s.draftInvoice("inv_1", "cust_1", nil, s.periodStart, s.periodEnd)

	gated, err := s.svc.isInvoiceGatedOnEventDeletion(s.GetContext(), inv)
	s.NoError(err)
	s.NotNil(gated)

	for _, status := range []types.EventDeletionStatus{
		types.EventDeletionStatusCompleted,
		types.EventDeletionStatusFailed,
	} {
		s.Run(string(status), func() {
			s.SetupTest()
			s.seedCustomer("cust_1", "ext_1")
			s.seedDeleting("ext_1", s.periodStart, s.periodEnd)
			inv := s.draftInvoice("inv_1", "cust_1", nil, s.periodStart, s.periodEnd)

			s.NoError(s.requestRepo.MarkTerminal(s.GetContext(), []string{"evtdel_ext_1"}, status,
				types.EventDeletionReasonTooManyEvents))

			gated, err := s.svc.isInvoiceGatedOnEventDeletion(s.GetContext(), inv)
			s.NoError(err)
			s.Nil(gated, "a terminal deletion must not hold invoicing")
		})
	}
}

func (s *InvoiceEventDeletionGateSuite) TestGate_IgnoresAnInvoiceWithNoPeriod() {
	s.seedCustomer("cust_1", "ext_1")
	s.seedDeleting("ext_1", s.periodStart, s.periodEnd)

	inv := s.draftInvoice("inv_1", "cust_1", nil, s.periodStart, s.periodEnd)
	inv.PeriodStart = nil
	inv.PeriodEnd = nil

	gated, err := s.svc.isInvoiceGatedOnEventDeletion(s.GetContext(), inv)

	s.NoError(err)
	s.Nil(gated)
}

func (s *InvoiceEventDeletionGateSuite) TestIsFinalizationDue_FalseWhileADeletionIsInProgress() {
	s.seedCustomer("cust_1", "ext_1")
	s.seedDeleting("ext_1", s.periodStart, s.periodEnd)
	inv := s.draftInvoice("inv_1", "cust_1", nil, s.periodStart, s.periodEnd)

	due, err := s.svc.IsFinalizationDue(s.GetContext(), inv.ID)

	s.NoError(err, "the cron must not see an error, only a deferral")
	s.False(due)
}

func (s *InvoiceEventDeletionGateSuite) TestLockInvoiceCustomersForEventDeletion_TakesTheSharedKey() {
	s.seedCustomer("cust_payer", "ext_payer")
	s.seedCustomer("cust_usage", "ext_usage")
	inv := s.draftInvoice("inv_1", "cust_payer", lo.ToPtr("cust_usage"), s.periodStart, s.periodEnd)

	s.NoError(s.svc.lockInvoiceCustomersForEventDeletion(s.GetContext(), inv))

	externalIDs, err := s.svc.invoiceExternalCustomerIDs(s.GetContext(), inv)
	s.NoError(err)
	s.ElementsMatch([]string{"ext_payer", "ext_usage"}, externalIDs)
}

func (s *InvoiceEventDeletionGateSuite) TestPayment_RefusedWhileADeletionCoversTheInvoicePeriod() {
	s.seedCustomer("cust_1", "ext_1")
	s.seedDeleting("ext_1", s.periodStart, s.periodEnd)
	inv := s.draftInvoice("inv_1", "cust_1", nil, s.periodStart, s.periodEnd)

	err := s.paymentSvc.validateInvoicePaymentEligibility(s.GetContext(), inv, &dto.CreatePaymentRequest{
		DestinationType: types.PaymentDestinationTypeInvoice,
		DestinationID:   inv.ID,
		Amount:          decimal.NewNullDecimal(inv.AmountDue),
		Currency:        inv.Currency,
		ProcessPayment:  true,
	})

	s.Error(err)
	s.True(ierr.IsAlreadyExists(err))
}

func (s *InvoiceEventDeletionGateSuite) TestPayment_GatewayCollectedPaymentStillRecorded() {
	s.seedCustomer("cust_1", "ext_1")
	s.seedDeleting("ext_1", s.periodStart, s.periodEnd)
	inv := s.draftInvoice("inv_1", "cust_1", nil, s.periodStart, s.periodEnd)

	err := s.paymentSvc.validateInvoicePaymentEligibility(s.GetContext(), inv, &dto.CreatePaymentRequest{
		DestinationType: types.PaymentDestinationTypeInvoice,
		DestinationID:   inv.ID,
		Amount:          decimal.NewNullDecimal(inv.AmountDue),
		Currency:        inv.Currency,
		ProcessPayment:  false,
	})

	s.NoError(err)
}

func (s *InvoiceEventDeletionGateSuite) TestProcessPayment_RefusedWhileGatedAndNeverReachesGateway() {
	s.seedCustomer("cust_1", "ext_1")
	s.seedDeleting("ext_1", s.periodStart, s.periodEnd)
	inv := s.draftInvoice("inv_1", "cust_1", nil, s.periodStart, s.periodEnd)

	pending := &payment.Payment{
		ID:                types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PAYMENT),
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     inv.ID,
		PaymentMethodType: types.PaymentMethodTypeOffline,
		Amount:            inv.AmountDue,
		Currency:          inv.Currency,
		PaymentStatus:     types.PaymentStatusPending,
		BaseModel:         types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().PaymentRepo.Create(s.GetContext(), pending))

	processor := NewPaymentProcessorService(s.svc.ServiceParams).(*paymentProcessor)
	_, err := processor.ProcessPayment(s.GetContext(), pending.ID)

	s.Error(err)
	s.True(ierr.IsAlreadyExists(err))
	got, err := s.GetStores().PaymentRepo.Get(s.GetContext(), pending.ID)
	s.NoError(err)
	s.Equal(types.PaymentStatusPending, got.PaymentStatus, "the payment never moved to processing")
}

func (s *InvoiceEventDeletionGateSuite) TestPostProcessing_PaidDraftStaysDraftWhileGated() {
	s.seedCustomer("cust_1", "ext_1")
	s.seedDeleting("ext_1", s.periodStart, s.periodEnd)
	inv := s.draftInvoice("inv_1", "cust_1", nil, s.periodStart, s.periodEnd)

	paid := &payment.Payment{
		ID:                types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PAYMENT),
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     inv.ID,
		PaymentMethodType: types.PaymentMethodTypeOffline,
		Amount:            inv.AmountDue,
		Currency:          inv.Currency,
		PaymentStatus:     types.PaymentStatusSucceeded,
		BaseModel:         types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().PaymentRepo.Create(s.GetContext(), paid))

	processor := NewPaymentProcessorService(s.svc.ServiceParams).(*paymentProcessor)
	s.NoError(processor.handleInvoicePostProcessing(s.GetContext(), paid))

	got, err := s.GetStores().InvoiceRepo.Get(s.GetContext(), inv.ID)
	s.NoError(err)
	s.Equal(types.InvoiceStatusDraft, got.InvoiceStatus)
	s.Equal(types.PaymentStatusSucceeded, got.PaymentStatus)
}

func (s *InvoiceEventDeletionGateSuite) TestPayment_AllowedForAnInvoiceOutsideTheDeletedPeriod() {
	s.seedCustomer("cust_1", "ext_1")
	s.seedDeleting("ext_1", s.periodStart, s.periodEnd)
	inv := s.draftInvoice("inv_later", "cust_1", nil, s.periodEnd, s.periodEnd.AddDate(0, 0, 20))

	err := s.paymentSvc.validateInvoicePaymentEligibility(s.GetContext(), inv, &dto.CreatePaymentRequest{
		DestinationType: types.PaymentDestinationTypeInvoice,
		DestinationID:   inv.ID,
		Amount:          decimal.NewNullDecimal(inv.AmountDue),
		Currency:        inv.Currency,
	})

	s.NoError(err)
}

// Queued rows hold the fence.
func (s *InvoiceEventDeletionGateSuite) TestGate_HoldsForAQueuedDeletionOfAnyAge() {
	s.seedCustomer("cust_1", "ext_1")
	s.NoError(s.requestRepo.CreateBulk(s.GetContext(), []*events.DeletionRequest{{
		ID:                 "evtdel_queued",
		RequestID:          "req_queued",
		ExternalCustomerID: "ext_1",
		PeriodStart:        s.periodStart,
		PeriodEnd:          s.periodEnd,
		DeletionStatus:     types.EventDeletionStatusDeleting,
		StartedAt:          time.Now().UTC().Add(-3 * time.Hour),
		Step:               types.EventDeletionStepWaiting,
	}}))
	inv := s.draftInvoice("inv_1", "cust_1", nil, s.periodStart, s.periodEnd)

	gated, err := s.svc.isInvoiceGatedOnEventDeletion(s.GetContext(), inv)

	s.NoError(err)
	s.Require().NotNil(gated)
	s.Equal("req_queued", gated.RequestID)
}

func (s *InvoiceEventDeletionGateSuite) TestLineItemEdits_RefusedWhileADeletionCoversTheInvoicePeriod() {
	s.seedCustomer("cust_1", "ext_1")
	s.seedDeleting("ext_1", s.periodStart, s.periodEnd)
	ctx := s.GetContext()

	tests := []struct {
		name      string
		status    types.InvoiceStatus
		invoiceID string
		call      func(id string) error
	}{
		{
			name:      "update_line_item",
			status:    types.InvoiceStatusDraft,
			invoiceID: "inv_update",
			call: func(id string) error {
				_, err := s.svc.UpdateLineItem(ctx, id, "li_1", dto.UpdateLineItemRequest{DisplayName: lo.ToPtr("x")})
				return err
			},
		},
		{
			name:      "add_line_items",
			status:    types.InvoiceStatusDraft,
			invoiceID: "inv_add",
			call: func(id string) error {
				_, err := s.svc.AddBulkLineItem(ctx, id, dto.AddBulkLineItemRequest{Items: []dto.AddLineItemRequest{{
					DisplayName: "extra",
					Amount:      decimal.NewFromInt(5),
					Quantity:    decimal.NewFromInt(1),
				}}})
				return err
			},
		},
		{
			name:      "remove_line_items",
			status:    types.InvoiceStatusDraft,
			invoiceID: "inv_remove",
			call: func(id string) error {
				_, err := s.svc.RemoveBulkLineItem(ctx, id, dto.RemoveBulkLineItemRequest{LineItemIDs: []string{"li_1"}})
				return err
			},
		},
		{
			name:      "modify_invoice",
			status:    types.InvoiceStatusFinalized,
			invoiceID: "inv_modify",
			call: func(id string) error {
				_, err := s.svc.ModifyInvoice(ctx, id, dto.ExecuteInvoiceModifyRequest{
					Type: dto.InvoiceModifyTypeLineItem,
					LineItemParams: &dto.InvoiceModifyLineItemParams{
						Action:      dto.InvoiceModifyLineItemActionRemove,
						LineItemIDs: []string{"li_1"},
					},
				})
				return err
			},
		},
		{
			name:      "apply_discount_on_finalized",
			status:    types.InvoiceStatusFinalized,
			invoiceID: "inv_discount",
			call: func(id string) error {
				_, err := s.svc.UpdateInvoice(ctx, id, dto.UpdateInvoiceRequest{ApplyDiscount: true})
				return err
			},
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			inv := s.draftInvoice(tt.invoiceID, "cust_1", nil, s.periodStart, s.periodEnd)
			inv.InvoiceStatus = tt.status
			s.NoError(s.GetStores().InvoiceRepo.Update(ctx, inv))

			err := tt.call(tt.invoiceID)

			s.Require().Error(err)
			s.True(ierr.IsAlreadyExists(err))

			stored, getErr := s.GetStores().InvoiceRepo.Get(ctx, tt.invoiceID)
			s.NoError(getErr)
			s.False(stored.IsManuallyEdited)
			s.Equal(tt.status, stored.InvoiceStatus)
		})
	}
}
