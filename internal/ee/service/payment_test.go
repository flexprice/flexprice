package service

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainCheckout "github.com/flexprice/flexprice/internal/domain/checkout"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/domain/wallet"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/metrics/metricstest"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

type PaymentServiceSuite struct {
	testutil.BaseServiceTestSuite
	service  PaymentService
	testData struct {
		customer *customer.Customer
		invoice  *invoice.Invoice
	}
}

func TestPaymentService(t *testing.T) {
	suite.Run(t, new(PaymentServiceSuite))
}

func (s *PaymentServiceSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.setupService()
	s.setupTestData()
}

func (s *PaymentServiceSuite) TearDownTest() {
	s.BaseServiceTestSuite.TearDownTest()
}

func (s *PaymentServiceSuite) setupService() {
	// Create the PaymentService
	s.service = NewPaymentService(ServiceParams{
		CheckoutSessionRepo: s.GetStores().CheckoutSessionRepo,
		Logger:              s.GetLogger(),
		Config:              s.GetConfig(),
		DB:                  s.GetDB(),
		SubRepo:             s.GetStores().SubscriptionRepo,
		PlanRepo:            s.GetStores().PlanRepo,
		PriceRepo:           s.GetStores().PriceRepo,
		EventRepo:           s.GetStores().EventRepo,
		MeterRepo:           s.GetStores().MeterRepo,
		CustomerRepo:        s.GetStores().CustomerRepo,
		InvoiceRepo:         s.GetStores().InvoiceRepo,
		EmailThreadRepo:     s.GetStores().EmailThreadRepo,
		EntitlementRepo:     s.GetStores().EntitlementRepo,
		EnvironmentRepo:     s.GetStores().EnvironmentRepo,
		SettingsRepo:        s.GetStores().SettingsRepo,
		FeatureRepo:         s.GetStores().FeatureRepo,
		TenantRepo:          s.GetStores().TenantRepo,
		UserRepo:            s.GetStores().UserRepo,
		AuthRepo:            s.GetStores().AuthRepo,
		WalletRepo:          s.GetStores().WalletRepo,
		PaymentRepo:         s.GetStores().PaymentRepo,
		ConnectionRepo:      s.GetStores().ConnectionRepo,
		EventPublisher:      s.GetPublisher(),
		WebhookPublisher:    s.GetWebhookPublisher(),
	})
}

func (s *PaymentServiceSuite) setupTestData() {
	// Create test customer
	s.testData.customer = &customer.Customer{
		ID:         "cust_test_payment",
		ExternalID: "ext_cust_test_payment",
		Name:       "Test Customer",
		Email:      "test@example.com",
		BaseModel:  types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(s.GetContext(), s.testData.customer))

	// Create test invoice
	s.testData.invoice = &invoice.Invoice{
		ID:              "inv_test_payment",
		CustomerID:      s.testData.customer.ID,
		InvoiceType:     types.InvoiceTypeOneOff,
		InvoiceStatus:   types.InvoiceStatusFinalized,
		PaymentStatus:   types.PaymentStatusPending,
		Currency:        "usd",
		AmountDue:       decimal.NewFromFloat(100),
		AmountPaid:      decimal.Zero,
		AmountRemaining: decimal.NewFromFloat(100),
		Description:     "Test Invoice for Payment Links",
		BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().InvoiceRepo.Create(s.GetContext(), s.testData.invoice))
}

func (s *PaymentServiceSuite) TestCreatePaymentWithPaymentLink() {
	// Add environment ID to context
	ctx := types.SetEnvironmentID(s.GetContext(), "test-env-id")

	// Test creating a payment with PAYMENT_LINK method type
	req := &dto.CreatePaymentRequest{
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     s.testData.invoice.ID,
		PaymentMethodType: types.PaymentMethodTypePaymentLink,
		PaymentGateway:    lo.ToPtr(types.PaymentGatewayTypeStripe),
		Amount:            decimal.NewNullDecimal(decimal.NewFromFloat(100)),
		Currency:          "usd",
		ProcessPayment:    false, // Don't process immediately
	}

	resp, err := s.service.CreatePayment(ctx, req)
	s.NoError(err)
	s.NotNil(resp)
	s.Equal(types.PaymentMethodTypePaymentLink, resp.PaymentMethodType)
	s.Equal("stripe", *resp.PaymentGateway)
	s.Equal(types.PaymentStatusInitiated, resp.PaymentStatus)
}

func (s *PaymentServiceSuite) TestCreatePaymentLink_InitiatedStatus() {
	// Add environment ID to context
	ctx := types.SetEnvironmentID(s.GetContext(), "test-env-id")

	// Create payment link request
	req := &dto.CreatePaymentRequest{
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     s.testData.invoice.ID,
		PaymentMethodType: types.PaymentMethodTypePaymentLink,
		PaymentGateway:    lo.ToPtr(types.PaymentGatewayTypeStripe),
		Amount:            decimal.NewNullDecimal(decimal.NewFromInt(1000)),
		Currency:          "usd",
		ProcessPayment:    false, // Don't process immediately to avoid Stripe calls
	}

	// Test that payment is created with INITIATED status
	paymentResp, err := s.service.CreatePayment(ctx, req)
	s.NoError(err)
	s.NotNil(paymentResp)
	s.Equal(types.PaymentStatusInitiated, paymentResp.PaymentStatus)

	// Verify payment was created in database
	payment, err := s.GetStores().PaymentRepo.Get(ctx, paymentResp.ID)
	s.NoError(err)
	s.Equal(types.PaymentStatusInitiated, payment.PaymentStatus)
	s.Equal(types.PaymentMethodTypePaymentLink, payment.PaymentMethodType)
	s.Equal(string(types.PaymentGatewayTypeStripe), *payment.PaymentGateway)
}

func (s *PaymentServiceSuite) TestCreatePaymentLink_TaxIDCollection() {
	ctx := types.SetEnvironmentID(s.GetContext(), "test-env-id")

	baseReq := func() *dto.CreatePaymentRequest {
		return &dto.CreatePaymentRequest{
			DestinationType:   types.PaymentDestinationTypeInvoice,
			DestinationID:     s.testData.invoice.ID,
			PaymentMethodType: types.PaymentMethodTypePaymentLink,
			PaymentGateway:    lo.ToPtr(types.PaymentGatewayTypeStripe),
			Amount:            decimal.NewNullDecimal(decimal.NewFromInt(1000)),
			Currency:          "usd",
			ProcessPayment:    false, // Don't process immediately to avoid Stripe calls
		}
	}

	s.Run("enabled_on_stripe_payment_link_persists_to_gateway_metadata", func() {
		req := baseReq()
		req.GatewayOptions = &dto.PaymentGatewayOptions{
			Stripe: &dto.StripePaymentGatewayOptions{TaxIDCollectionEnabled: lo.ToPtr(true)},
		}

		resp, err := s.service.CreatePayment(ctx, req)
		s.Require().NoError(err)

		stored, err := s.GetStores().PaymentRepo.Get(ctx, resp.ID)
		s.Require().NoError(err)
		s.Equal("true", stored.GatewayMetadata["tax_id_collection_enabled"])
	})

	s.Run("rejected_when_not_payment_link", func() {
		req := baseReq()
		req.PaymentMethodType = types.PaymentMethodTypeCard
		req.PaymentMethodID = "pm_test"
		req.GatewayOptions = &dto.PaymentGatewayOptions{
			Stripe: &dto.StripePaymentGatewayOptions{TaxIDCollectionEnabled: lo.ToPtr(true)},
		}

		_, err := s.service.CreatePayment(ctx, req)
		s.Require().Error(err)
		s.True(ierr.IsValidation(err), "expected validation-class error, got: %v", err)
	})

	s.Run("rejected_when_gateway_not_stripe", func() {
		req := baseReq()
		req.PaymentGateway = lo.ToPtr(types.PaymentGatewayTypeRazorpay)
		req.GatewayOptions = &dto.PaymentGatewayOptions{
			Stripe: &dto.StripePaymentGatewayOptions{TaxIDCollectionEnabled: lo.ToPtr(true)},
		}

		_, err := s.service.CreatePayment(ctx, req)
		s.Require().Error(err)
		s.True(ierr.IsValidation(err), "expected validation-class error, got: %v", err)
	})

	s.Run("rejected_with_options_for_another_gateway", func() {
		req := baseReq()
		req.GatewayOptions = &dto.PaymentGatewayOptions{
			Stripe:   &dto.StripePaymentGatewayOptions{TaxIDCollectionEnabled: lo.ToPtr(true)},
			Razorpay: &dto.RazorpayPaymentGatewayOptions{NotifyCustomer: true},
		}

		_, err := s.service.CreatePayment(ctx, req)
		s.Require().Error(err)
		s.True(ierr.IsValidation(err), "expected validation-class error, got: %v", err)
	})
}

func (s *PaymentServiceSuite) TestPaymentProcessor_PaymentLinkFlow() {
	// Add environment ID to context
	ctx := types.SetEnvironmentID(s.GetContext(), "test-env-id")

	// Create payment link request without processing
	req := &dto.CreatePaymentRequest{
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     s.testData.invoice.ID,
		PaymentMethodType: types.PaymentMethodTypePaymentLink,
		PaymentGateway:    lo.ToPtr(types.PaymentGatewayTypeStripe),
		Amount:            decimal.NewNullDecimal(decimal.NewFromInt(1000)),
		Currency:          "usd",
		ProcessPayment:    false, // Don't process immediately
	}

	// Create payment with INITIATED status
	paymentResp, err := s.service.CreatePayment(ctx, req)
	s.NoError(err)
	s.NotNil(paymentResp)
	s.Equal(types.PaymentStatusInitiated, paymentResp.PaymentStatus)

	// Verify payment was created in database with INITIATED status
	payment, err := s.GetStores().PaymentRepo.Get(ctx, paymentResp.ID)
	s.NoError(err)
	s.Equal(types.PaymentStatusInitiated, payment.PaymentStatus)

	// Test that payment processor accepts INITIATED status for payment links
	// We'll just verify that the payment object has the correct status
	// without actually calling the processor (which would require Stripe setup)
	s.Equal(types.PaymentStatusInitiated, payment.PaymentStatus)
	s.Equal(types.PaymentMethodTypePaymentLink, payment.PaymentMethodType)
	s.Equal(string(types.PaymentGatewayTypeStripe), *payment.PaymentGateway)

	// Verify that the payment is in a state that would be accepted by the processor
	s.True(payment.PaymentStatus == types.PaymentStatusInitiated || payment.PaymentStatus == types.PaymentStatusPending)
}

func (s *PaymentServiceSuite) TestSyncPaymentStatusFromGateway_GuardConditions() {
	ctx := types.SetEnvironmentID(s.GetContext(), "test-env-id")

	tests := []struct {
		name   string
		status types.PaymentStatus
		gwID   *string
		gw     *string
	}{
		{
			name:   "terminal FAILED — no sync",
			status: types.PaymentStatusFailed,
			gwID:   lo.ToPtr("pay_xyz"),
			gw:     lo.ToPtr(string(types.PaymentGatewayTypeStripe)),
		},
		{
			name:   "INITIATED — no sync",
			status: types.PaymentStatusInitiated,
			gwID:   lo.ToPtr("pay_xyz"),
			gw:     lo.ToPtr(string(types.PaymentGatewayTypeStripe)),
		},
		{
			name:   "PENDING nil gateway_payment_id — no sync",
			status: types.PaymentStatusPending,
			gwID:   nil,
			gw:     lo.ToPtr(string(types.PaymentGatewayTypeStripe)),
		},
		{
			name:   "PENDING nil gateway — no sync",
			status: types.PaymentStatusPending,
			gwID:   lo.ToPtr("pay_xyz"),
			gw:     nil,
		},
		{
			name:   "PENDING unsupported gateway nomod — no sync",
			status: types.PaymentStatusPending,
			gwID:   lo.ToPtr("nomod_ref"),
			gw:     lo.ToPtr(string(types.PaymentGatewayTypeNomod)),
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			p := &payment.Payment{
				ID:                "pay_guard_" + tt.name,
				DestinationType:   types.PaymentDestinationTypeInvoice,
				DestinationID:     s.testData.invoice.ID,
				PaymentMethodType: types.PaymentMethodTypePaymentLink,
				PaymentStatus:     tt.status,
				Amount:            decimal.NewFromFloat(100),
				Currency:          "usd",
				GatewayPaymentID:  tt.gwID,
				PaymentGateway:    tt.gw,
				BaseModel:         types.GetDefaultBaseModel(ctx),
			}
			s.NoError(s.GetStores().PaymentRepo.Create(ctx, p))

			svc := s.service.(*paymentService)
			result, err := svc.syncPaymentStatusFromGateway(ctx, p)
			s.NoError(err)
			s.Equal(p.ID, result.ID)
			s.Equal(tt.status, result.PaymentStatus)
		})
	}
}

func (s *PaymentServiceSuite) TestGatewayPaymentStatus_ReconcilesCheckoutAndStandaloneInvoices() {
	for _, checkout := range []bool{true, false} {
		for _, status := range []types.PaymentStatus{types.PaymentStatusPending, types.PaymentStatusProcessing} {
			name := string(status)
			if checkout {
				name += "_checkout"
			} else {
				name += "_standalone"
			}
			s.Run(name, func() {
				ctx := s.GetContext()
				inv := *s.testData.invoice
				inv.ID = "inv_sync_" + name
				if checkout {
					inv.InvoiceStatus = types.InvoiceStatusDraft
					inv.SourceType = types.InvoiceSourceTypeCheckout
				}
				s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, &inv))
				p := &payment.Payment{
					ID:              "pay_sync_" + name,
					DestinationType: types.PaymentDestinationTypeInvoice, DestinationID: inv.ID,
					PaymentStatus: status, Amount: inv.AmountDue, Currency: inv.Currency,
					PaymentGateway:    lo.ToPtr(string(types.PaymentGatewayTypeRazorpay)),
					GatewayTrackingID: lo.ToPtr("plink_checkout"),
					TrackAttempts:     true,
					BaseModel:         types.GetDefaultBaseModel(ctx),
				}
				if checkout {
					p.GatewayMetadata = types.Metadata{paymentCheckoutMarker: "true"}
				}
				s.Require().NoError(s.GetStores().PaymentRepo.Create(ctx, p))
				svc := s.service.(*paymentService)
				result, err := svc.applyGatewayPaymentStatus(ctx, p, types.PaymentStatusSucceeded, "pay_captured", "")
				s.Require().NoError(err)
				s.Equal(types.PaymentStatusSucceeded, result.PaymentStatus)
				s.Equal("pay_captured", lo.FromPtr(result.GatewayPaymentID))
				s.NotNil(result.SucceededAt)
				stored, err := s.GetStores().PaymentRepo.Get(ctx, p.ID)
				s.Require().NoError(err)
				s.Equal(types.PaymentStatusSucceeded, stored.PaymentStatus)
				attempts, err := s.GetStores().PaymentRepo.ListAttempts(ctx, p.ID)
				s.Require().NoError(err)
				s.Require().Len(attempts, 1)
				s.Equal(types.PaymentStatusSucceeded, attempts[0].PaymentStatus)
				s.Equal("pay_captured", lo.FromPtr(attempts[0].GatewayAttemptID))
				after, err := s.GetStores().InvoiceRepo.Get(ctx, inv.ID)
				s.Require().NoError(err)
				s.Equal(inv.InvoiceStatus, after.InvoiceStatus)
				s.Equal(types.PaymentStatusSucceeded, after.PaymentStatus)
				s.True(after.AmountPaid.Equal(inv.AmountDue))
				s.True(after.AmountRemaining.IsZero())
			})
		}
	}
}

func (s *PaymentServiceSuite) TestInvoicePaymentFailurePublishesInvoicePaymentFailedOnce() {
	autoCharge := types.Metadata{types.MetadataKeyPaymentTrigger: types.PaymentTriggerInvoiceAutoCharge}
	tests := []struct {
		name            string
		metadata        types.Metadata
		destinationType types.PaymentDestinationType
		wantEvents      int
	}{
		{name: "auto-charge payment", metadata: autoCharge, destinationType: types.PaymentDestinationTypeInvoice, wantEvents: 1},
		{name: "other invoice payment", destinationType: types.PaymentDestinationTypeInvoice, wantEvents: 1},
		{name: "customer payment", destinationType: types.PaymentDestinationTypeCustomer, wantEvents: 0},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			ctx := s.GetContext()
			s.GetWebhookPublisher().(*testutil.InMemoryWebhookPublisher).Reset()
			p := &payment.Payment{
				ID:                "pay_failed_" + lo.SnakeCase(tt.name),
				DestinationType:   tt.destinationType,
				DestinationID:     lo.Ternary(tt.destinationType == types.PaymentDestinationTypeInvoice, s.testData.invoice.ID, s.testData.customer.ID),
				PaymentMethodType: types.PaymentMethodTypeCard,
				PaymentStatus:     types.PaymentStatusProcessing,
				PaymentGateway:    lo.ToPtr(string(types.PaymentGatewayTypeRazorpay)),
				GatewayPaymentID:  lo.ToPtr("pay_rzp_declined"),
				Amount:            decimal.NewFromFloat(100),
				Currency:          "inr",
				Metadata:          tt.metadata,
				BaseModel:         types.GetDefaultBaseModel(ctx),
			}
			s.Require().NoError(s.GetStores().PaymentRepo.Create(ctx, p))

			// Gateway sync marks it FAILED first, then the payment.failed webhook and a redelivery update it again.
			svc := s.service.(*paymentService)
			_, err := svc.applyGatewayPaymentStatus(ctx, p, types.PaymentStatusFailed, "", "predebit notification was not approved")
			s.Require().NoError(err)
			for range 2 {
				_, err = svc.UpdatePayment(ctx, p.ID, dto.UpdatePaymentRequest{
					PaymentStatus: lo.ToPtr(string(types.PaymentStatusFailed)),
					ErrorMessage:  lo.ToPtr("predebit notification was not approved"),
				})
				s.Require().NoError(err)
			}

			events := lo.Filter(s.GetPublishedWebhooks(), func(e *types.WebhookEvent, _ int) bool {
				return e.EventName == types.WebhookEventInvoicePaymentFailed
			})
			s.Require().Len(events, tt.wantEvents)
			if tt.wantEvents == 0 {
				return
			}
			var internal webhookDto.InternalInvoicePaymentFailedEvent
			s.Require().NoError(json.Unmarshal(events[0].Payload, &internal))
			s.Equal(webhookDto.InternalInvoicePaymentFailedEvent{
				InvoiceID:           s.testData.invoice.ID,
				TenantID:            types.GetTenantID(ctx),
				Provider:            types.SecretProviderRazorpay,
				Reason:              types.InvoicePaymentFailureReasonDeclined,
				PaymentID:           p.ID,
				Error:               "predebit notification was not approved",
				IsAutoChargeAttempt: tt.metadata != nil,
			}, internal)
		})
	}
}

func (s *PaymentServiceSuite) TestSyncPaymentStatusFromGateway_CheckoutStillFetchesGateway() {
	ctx := s.GetContext()
	svc := s.service.(*paymentService)
	svc.IntegrationFactory = s.GetIntegrationFactory()
	p := &payment.Payment{
		ID: "pay_checkout", PaymentStatus: types.PaymentStatusPending,
		PaymentGateway:    lo.ToPtr(string(types.PaymentGatewayTypeRazorpay)),
		GatewayTrackingID: lo.ToPtr("plink_checkout"),
		GatewayMetadata:   types.Metadata{paymentCheckoutMarker: "true"},
	}
	_, err := svc.syncPaymentStatusFromGateway(ctx, p)
	s.Error(err, "the missing gateway connection must be consulted even for a checkout payment")
}

func (s *PaymentServiceSuite) TestGetPayment_SkipGatewaySync() {
	ctx := s.GetContext()
	svc := s.service.(*paymentService)
	svc.IntegrationFactory = s.GetIntegrationFactory()
	p := &payment.Payment{
		ID:              "pay_stored",
		DestinationType: types.PaymentDestinationTypeInvoice, DestinationID: s.testData.invoice.ID,
		PaymentMethodType: types.PaymentMethodTypePaymentLink,
		PaymentStatus:     types.PaymentStatusPending,
		Amount:            decimal.NewFromFloat(100), Currency: "usd",
		PaymentGateway:    lo.ToPtr(string(types.PaymentGatewayTypeRazorpay)),
		GatewayTrackingID: lo.ToPtr("plink_stored"),
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	p.Status = types.StatusArchived
	s.Require().NoError(s.GetStores().PaymentRepo.Create(ctx, p))

	_, syncErr := svc.syncPaymentStatusFromGateway(ctx, p)
	s.Require().Error(syncErr, "the sync would consult the missing gateway connection")

	got, err := svc.GetPayment(ctx, dto.GetPaymentRequest{ID: p.ID, SkipGatewaySync: true})
	s.Require().NoError(err)
	s.Equal(types.PaymentStatusPending, got.PaymentStatus)
	s.Equal("plink_stored", lo.FromPtr(got.GatewayTrackingID))
	s.Equal(s.testData.invoice.InvoiceNumber, got.InvoiceNumber)
}

// TestCreatePayment_CustomerDestination_ValidatesCustomer covers the VAPT fix:
// CUSTOMER destination must now verify the customer exists in this tenant/env,
// so bogus/foreign customer_ids fail-fast at CreatePayment rather than producing
// an orphaned payment row (which would go on to fail later in ProcessPayment).
func (s *PaymentServiceSuite) TestCreatePayment_CustomerDestination_ValidatesCustomer() {
	ctx := types.SetEnvironmentID(s.GetContext(), "test-env-id")

	s.Run("missing_customer_rejected", func() {
		req := &dto.CreatePaymentRequest{
			DestinationType:   types.PaymentDestinationTypeCustomer,
			DestinationID:     "cust_does_not_exist",
			PaymentMethodType: types.PaymentMethodTypeCard,
			Amount:            decimal.NewNullDecimal(decimal.NewFromInt(100)),
			Currency:          "usd",
			ProcessPayment:    false,
		}
		_, err := s.service.CreatePayment(ctx, req)
		s.Require().Error(err, "unknown customer_id must be rejected")
		s.True(ierr.IsValidation(err), "expected validation-class error (not 500), got: %v", err)
	})

	s.Run("existing_customer_ok", func() {
		req := &dto.CreatePaymentRequest{
			DestinationType:   types.PaymentDestinationTypeCustomer,
			DestinationID:     s.testData.customer.ID,
			PaymentMethodType: types.PaymentMethodTypeCard,
			Amount:            decimal.NewNullDecimal(decimal.NewFromInt(100)),
			Currency:          "usd",
			ProcessPayment:    false,
		}
		resp, err := s.service.CreatePayment(ctx, req)
		s.Require().NoError(err, "existing customer must be accepted")
		s.Equal(types.PaymentDestinationTypeCustomer, resp.DestinationType)
		s.Equal(s.testData.customer.ID, resp.DestinationID)
	})
}

// The VAPT finding: CreatePayment previously auto-generated its idempotency key
// from time.Now() at second precision, so a client timeout + retry produced a
// different key, bypassed the unique constraint, and inserted a second payment
// row. With process_payment=true that meant a second real gateway charge against
// the customer's card.
//
// The key is now deterministic on the payment intent, and Create surfaces the
// unique-constraint violation as ErrAlreadyExists which CreatePayment catches and
// resolves by returning the existing payment.
func (s *PaymentServiceSuite) TestCreatePayment_RetryIsIdempotent() {
	ctx := types.SetEnvironmentID(s.GetContext(), "test-env-id")

	newReq := func() *dto.CreatePaymentRequest {
		return &dto.CreatePaymentRequest{
			DestinationType:   types.PaymentDestinationTypeInvoice,
			DestinationID:     s.testData.invoice.ID,
			PaymentMethodType: types.PaymentMethodTypeOffline,
			Amount:            decimal.NewNullDecimal(decimal.NewFromInt(100)),
			Currency:          "usd",
			ProcessPayment:    false,
		}
	}

	first, err := s.service.CreatePayment(ctx, newReq())
	s.Require().NoError(err)
	s.Require().NotEmpty(first.IdempotencyKey, "auto-generated key must be set")

	// The retry: identical intent, no caller-supplied key.
	second, err := s.service.CreatePayment(ctx, newReq())
	s.Require().NoError(err, "retry must not error — it must return the existing payment")
	s.Equal(first.ID, second.ID, "retry created a duplicate payment row (the duplicate-charge bug)")
	s.Equal(first.IdempotencyKey, second.IdempotencyKey, "auto-generated key must be deterministic")
}

// Callers that genuinely want a second payment for the same intent (installments,
// partial re-attempts) opt out by supplying their own key. This is the escape
// hatch that makes the deterministic default safe to ship.
func (s *PaymentServiceSuite) TestCreatePayment_DistinctIdempotencyKeysCreateDistinctPayments() {
	ctx := types.SetEnvironmentID(s.GetContext(), "test-env-id")

	newReq := func(key string) *dto.CreatePaymentRequest {
		return &dto.CreatePaymentRequest{
			DestinationType:   types.PaymentDestinationTypeInvoice,
			DestinationID:     s.testData.invoice.ID,
			PaymentMethodType: types.PaymentMethodTypeOffline,
			Amount:            decimal.NewNullDecimal(decimal.NewFromInt(100)),
			Currency:          "usd",
			ProcessPayment:    false,
			IdempotencyKey:    key,
		}
	}

	first, err := s.service.CreatePayment(ctx, newReq("installment-1"))
	s.Require().NoError(err)

	second, err := s.service.CreatePayment(ctx, newReq("installment-2"))
	s.Require().NoError(err)

	s.NotEqual(first.ID, second.ID, "distinct caller-supplied keys must create distinct payments")
}

// The concurrency case CodeRabbit and CodeAnt both flagged. Lookup-then-insert is
// not atomic, so two in-flight requests can both miss and both attempt Create.
// The loser must receive the winner's payment rather than a raw constraint error.
func (s *PaymentServiceSuite) TestCreatePayment_ConcurrentRetriesReturnSamePayment() {
	ctx := types.SetEnvironmentID(s.GetContext(), "test-env-id")

	const concurrent = 8
	var wg sync.WaitGroup
	ids := make([]string, concurrent)
	errs := make([]error, concurrent)

	wg.Add(concurrent)
	for i := 0; i < concurrent; i++ {
		go func(i int) {
			defer wg.Done()
			resp, err := s.service.CreatePayment(ctx, &dto.CreatePaymentRequest{
				DestinationType:   types.PaymentDestinationTypeInvoice,
				DestinationID:     s.testData.invoice.ID,
				PaymentMethodType: types.PaymentMethodTypeOffline,
				Amount:            decimal.NewNullDecimal(decimal.NewFromInt(100)),
				Currency:          "usd",
				ProcessPayment:    false,
			})
			errs[i] = err
			if err == nil {
				ids[i] = resp.ID
			}
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		s.Require().NoError(err, "concurrent request %d failed instead of returning the existing payment", i)
	}

	unique := lo.Uniq(ids)
	s.Len(unique, 1, "concurrent identical requests produced %d distinct payments (duplicate charges)", len(unique))
}

// A constraint violation that is NOT the idempotency-key index (a duplicate
// payment ID, say) is also marked ErrAlreadyExists by the repository. Treating
// every ErrAlreadyExists as an idempotency conflict made CreatePayment re-fetch
// by a key that was never inserted, turning a 409 into a misleading 404.
func (s *PaymentServiceSuite) TestCreatePayment_NonIdempotencyConstraintErrorIsNotMasked() {
	ctx := types.SetEnvironmentID(s.GetContext(), "test-env-id")

	err := s.GetStores().PaymentRepo.Create(ctx, &payment.Payment{
		ID:                "pay_duplicate_id_probe",
		IdempotencyKey:    "key-already-taken",
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     s.testData.invoice.ID,
		PaymentMethodType: types.PaymentMethodTypeOffline,
		Amount:            decimal.NewFromInt(100),
		Currency:          "usd",
		PaymentStatus:     types.PaymentStatusPending,
		BaseModel:         types.GetDefaultBaseModel(ctx),
	})
	s.Require().NoError(err)

	// Same ID, different idempotency key: a non-idempotency constraint failure.
	err = s.GetStores().PaymentRepo.Create(ctx, &payment.Payment{
		ID:                "pay_duplicate_id_probe",
		IdempotencyKey:    "a-different-key",
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     s.testData.invoice.ID,
		PaymentMethodType: types.PaymentMethodTypeOffline,
		Amount:            decimal.NewFromInt(100),
		Currency:          "usd",
		PaymentStatus:     types.PaymentStatusPending,
		BaseModel:         types.GetDefaultBaseModel(ctx),
	})
	s.Require().Error(err)
	s.False(payment.IsIdempotencyKeyConflict(err),
		"a duplicate-ID violation must not be tagged as an idempotency conflict")
	s.False(ierr.IsNotFound(err), "must not surface as ErrNotFound")
}

// Payments created without an explicit TenantID take it from context. The store
// must persist that resolved tenant, otherwise the row is kept with an empty
// TenantID, a later retry compares "" against the context tenant, the duplicate
// goes undetected, and the idempotency guarantee silently disappears.
func (s *PaymentServiceSuite) TestCreatePayment_RetryIsIdempotentWhenTenantComesFromContext() {
	ctx := types.SetEnvironmentID(s.GetContext(), "test-env-id")

	newPayment := func() *payment.Payment {
		return &payment.Payment{
			ID:                types.GenerateUUIDWithPrefix("pay"),
			IdempotencyKey:    "tenant-from-context-key",
			DestinationType:   types.PaymentDestinationTypeInvoice,
			DestinationID:     s.testData.invoice.ID,
			PaymentMethodType: types.PaymentMethodTypeOffline,
			Amount:            decimal.NewFromInt(100),
			Currency:          "usd",
			PaymentStatus:     types.PaymentStatusPending,
			EnvironmentID:     "test-env-id",
			// TenantID deliberately left empty — resolved from ctx.
		}
	}

	s.Require().NoError(s.GetStores().PaymentRepo.Create(ctx, newPayment()))

	// The retry carries the tenant explicitly — as a caller that populated
	// BaseModel would. If the first insert was stored with an empty TenantID,
	// this comparison misses and the duplicate slips through.
	retry := newPayment()
	retry.TenantID = types.GetTenantID(ctx)
	s.Require().NotEmpty(retry.TenantID, "test context must carry a tenant for this to be meaningful")

	err := s.GetStores().PaymentRepo.Create(ctx, retry)
	s.Require().Error(err, "second insert with the same key must be rejected")
	s.True(payment.IsIdempotencyKeyConflict(err),
		"context-resolved tenant must still be matched by the uniqueness check")
}

// A status update is written only while the stored status still matches the
// one the transition was validated against, so a decision made from a stale
// read cannot overwrite a concurrent update.
func (s *PaymentServiceSuite) TestUpdatePaymentRejectsConcurrentStatusChange() {
	ctx := s.GetContext()
	repo := s.GetStores().PaymentRepo

	p := &payment.Payment{
		ID:                "pay_concurrent_status",
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     s.testData.invoice.ID,
		PaymentMethodType: types.PaymentMethodTypePaymentLink,
		PaymentStatus:     types.PaymentStatusPending,
		Amount:            decimal.NewFromFloat(100),
		Currency:          "usd",
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	s.NoError(repo.Create(ctx, p))

	// Another writer settles the payment first.
	concurrent, err := repo.Get(ctx, p.ID)
	s.NoError(err)
	concurrent.PaymentStatus = types.PaymentStatusSucceeded
	s.NoError(repo.Update(ctx, concurrent))

	// This update was validated against PENDING and must not apply on top.
	_, err = s.service.UpdatePayment(ctx, p.ID, dto.UpdatePaymentRequest{
		PaymentStatus: lo.ToPtr(string(types.PaymentStatusFailed)),
	})
	s.Error(err)

	stored, getErr := repo.Get(ctx, p.ID)
	s.NoError(getErr)
	s.Equal(types.PaymentStatusSucceeded, stored.PaymentStatus,
		"the concurrent writer's status must survive")
}

// The guard must not reject an update when nothing else touched the payment.
func (s *PaymentServiceSuite) TestUpdatePaymentAppliesWhenStatusUnchanged() {
	ctx := s.GetContext()
	repo := s.GetStores().PaymentRepo

	p := &payment.Payment{
		ID:                "pay_uncontended_status",
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     s.testData.invoice.ID,
		PaymentMethodType: types.PaymentMethodTypePaymentLink,
		PaymentStatus:     types.PaymentStatusPending,
		Amount:            decimal.NewFromFloat(100),
		Currency:          "usd",
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	s.NoError(repo.Create(ctx, p))

	_, err := s.service.UpdatePayment(ctx, p.ID, dto.UpdatePaymentRequest{
		PaymentStatus: lo.ToPtr(string(types.PaymentStatusSucceeded)),
	})
	s.NoError(err)

	stored, getErr := repo.Get(ctx, p.ID)
	s.NoError(getErr)
	s.Equal(types.PaymentStatusSucceeded, stored.PaymentStatus)
}

func (s *PaymentServiceSuite) TestUpdatePaymentCorrectsAmount() {
	ctx := s.GetContext()
	repo := s.GetStores().PaymentRepo

	p := &payment.Payment{
		ID:                "pay_amount_correction",
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     s.testData.invoice.ID,
		PaymentMethodType: types.PaymentMethodTypePaymentLink,
		PaymentStatus:     types.PaymentStatusPending,
		Amount:            decimal.NewFromFloat(100),
		Currency:          "usd",
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	s.NoError(repo.Create(ctx, p))

	correctedAmount := decimal.NewFromFloat(80)
	_, err := s.service.UpdatePayment(ctx, p.ID, dto.UpdatePaymentRequest{
		Amount: &correctedAmount,
	})
	s.NoError(err)

	stored, getErr := repo.Get(ctx, p.ID)
	s.NoError(getErr)
	s.True(correctedAmount.Equal(stored.Amount))
}

func (s *PaymentServiceSuite) TestUpdatePaymentRejectsAmountCorrectionOnSettledPayment() {
	ctx := s.GetContext()
	repo := s.GetStores().PaymentRepo

	p := &payment.Payment{
		ID:                "pay_amount_correction_settled",
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     s.testData.invoice.ID,
		PaymentMethodType: types.PaymentMethodTypePaymentLink,
		PaymentStatus:     types.PaymentStatusSucceeded,
		Amount:            decimal.NewFromFloat(100),
		Currency:          "usd",
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	s.NoError(repo.Create(ctx, p))

	correctedAmount := decimal.NewFromFloat(80)
	_, err := s.service.UpdatePayment(ctx, p.ID, dto.UpdatePaymentRequest{
		Amount: &correctedAmount,
	})
	s.Error(err)

	stored, getErr := repo.Get(ctx, p.ID)
	s.NoError(getErr)
	s.True(p.Amount.Equal(stored.Amount), "amount must be unchanged once the payment has settled")
}

// The repository reports a conflict rather than silently writing nothing.
func (s *PaymentServiceSuite) TestUpdateWithExpectedStatusReportsConflict() {
	ctx := s.GetContext()
	repo := s.GetStores().PaymentRepo

	p := &payment.Payment{
		ID:                "pay_cas_conflict",
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     s.testData.invoice.ID,
		PaymentMethodType: types.PaymentMethodTypePaymentLink,
		PaymentStatus:     types.PaymentStatusPending,
		Amount:            decimal.NewFromFloat(100),
		Currency:          "usd",
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	s.NoError(repo.Create(ctx, p))

	p.PaymentStatus = types.PaymentStatusSucceeded
	err := repo.UpdateWithExpectedStatus(ctx, p, types.PaymentStatusFailed)
	s.Error(err)
	s.True(ierr.IsVersionConflict(err), "expected a version conflict, got: %v", err)
}

// Deleting is conditioned on the status the deletability check was made
// against, so a payment that settles between the read and the write is not
// deleted on the strength of a stale check.
func (s *PaymentServiceSuite) TestDeletePaymentRejectsConcurrentStatusChange() {
	ctx := s.GetContext()
	repo := s.GetStores().PaymentRepo

	p := &payment.Payment{
		ID:                "pay_delete_raced",
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     s.testData.invoice.ID,
		PaymentMethodType: types.PaymentMethodTypePaymentLink,
		PaymentStatus:     types.PaymentStatusInitiated,
		Amount:            decimal.NewFromFloat(100),
		Currency:          "usd",
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	s.NoError(repo.Create(ctx, p))

	// The payment settles after it was read as deletable.
	settled, err := repo.Get(ctx, p.ID)
	s.NoError(err)
	settled.PaymentStatus = types.PaymentStatusSucceeded
	s.NoError(repo.Update(ctx, settled))

	err = repo.DeleteWithExpectedStatus(ctx, p.ID, types.PaymentStatusInitiated)
	s.Error(err, "a settled payment must not be deleted on a stale deletability check")
	s.True(ierr.IsVersionConflict(err), "expected a version conflict, got: %v", err)
}

func (s *PaymentServiceSuite) newMetricsPayment(id, gateway string, method types.PaymentMethodType, status types.PaymentStatus) *payment.Payment {
	ctx := s.GetContext()
	p := &payment.Payment{
		ID:                id,
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     s.testData.invoice.ID,
		PaymentMethodType: method,
		PaymentStatus:     status,
		TrackAttempts:     true,
		Amount:            decimal.NewFromFloat(100),
		Currency:          "usd",
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	if gateway != "" {
		p.PaymentGateway = lo.ToPtr(gateway)
	}
	s.NoError(s.GetStores().PaymentRepo.Create(ctx, p))
	return p
}

// A status transition counts once; a later update that keeps the status must not count again.
func (s *PaymentServiceSuite) TestPaymentOutcomeCountedOncePerTransition() {
	r := metricstest.Install(s.T())
	ctx := s.GetContext()
	p := s.newMetricsPayment("pay_metrics_outcome", string(types.PaymentGatewayTypeMoyasar), types.PaymentMethodTypePaymentLink, types.PaymentStatusPending)
	succeeded := map[string]string{"provider": string(types.PaymentGatewayTypeMoyasar), "status": string(types.PaymentStatusSucceeded)}
	before := r.Sum("payment.transitions", succeeded)

	_, err := s.service.UpdatePayment(ctx, p.ID, dto.UpdatePaymentRequest{PaymentStatus: lo.ToPtr(string(types.PaymentStatusSucceeded))})
	s.NoError(err)
	s.Equal(before+1, r.Sum("payment.transitions", succeeded))

	_, err = s.service.UpdatePayment(ctx, p.ID, dto.UpdatePaymentRequest{Metadata: &types.Metadata{"note": "resync"}})
	s.NoError(err)
	s.Equal(before+1, r.Sum("payment.transitions", succeeded))
}

func (s *PaymentServiceSuite) TestProcessPaymentCountsOutcome() {
	r := metricstest.Install(s.T())
	p := s.newMetricsPayment("pay_metrics_offline", "", types.PaymentMethodTypeOffline, types.PaymentStatusPending)
	match := map[string]string{"provider": "none", "method_type": string(types.PaymentMethodTypeOffline), "status": string(types.PaymentStatusSucceeded)}
	before := r.Sum("payment.transitions", match)

	processor := NewPaymentProcessorService(ServiceParams{
		Logger:           s.GetLogger(),
		Config:           s.GetConfig(),
		DB:               s.GetDB(),
		PaymentRepo:      s.GetStores().PaymentRepo,
		InvoiceRepo:      s.GetStores().InvoiceRepo,
		EmailThreadRepo:  s.GetStores().EmailThreadRepo,
		CustomerRepo:     s.GetStores().CustomerRepo,
		TenantRepo:       s.GetStores().TenantRepo,
		EnvironmentRepo:  s.GetStores().EnvironmentRepo,
		SettingsRepo:     s.GetStores().SettingsRepo,
		EventPublisher:   s.GetPublisher(),
		WebhookPublisher: s.GetWebhookPublisher(),
	})
	processed, err := processor.ProcessPayment(s.GetContext(), p.ID)
	s.NoError(err)
	s.Equal(types.PaymentStatusSucceeded, processed.PaymentStatus)
	s.Equal(before+1, r.Sum("payment.transitions", match))
}

func (s *PaymentServiceSuite) TestProcessPaymentFailureBeforeGatewaySkipsInvoicePaymentFailed() {
	p := s.newMetricsPayment("pay_processor_failed", string(types.PaymentGatewayTypeStripe), types.PaymentMethodTypeUPI, types.PaymentStatusPending)
	s.GetWebhookPublisher().(*testutil.InMemoryWebhookPublisher).Reset()

	processor := NewPaymentProcessorService(ServiceParams{
		Logger:           s.GetLogger(),
		Config:           s.GetConfig(),
		DB:               s.GetDB(),
		PaymentRepo:      s.GetStores().PaymentRepo,
		InvoiceRepo:      s.GetStores().InvoiceRepo,
		EmailThreadRepo:  s.GetStores().EmailThreadRepo,
		CustomerRepo:     s.GetStores().CustomerRepo,
		TenantRepo:       s.GetStores().TenantRepo,
		EnvironmentRepo:  s.GetStores().EnvironmentRepo,
		SettingsRepo:     s.GetStores().SettingsRepo,
		EventPublisher:   s.GetPublisher(),
		WebhookPublisher: s.GetWebhookPublisher(),
		Locker:           s.GetLocker(),
	})
	processed, _ := processor.ProcessPayment(s.GetContext(), p.ID)
	s.Require().Equal(types.PaymentStatusFailed, processed.PaymentStatus)

	events := lo.Filter(s.GetPublishedWebhooks(), func(e *types.WebhookEvent, _ int) bool {
		return e.EventName == types.WebhookEventInvoicePaymentFailed
	})
	s.Empty(events)
}

// A webhook-settled charge already at the gateway (PENDING) or in flight (PROCESSING) is not charged again.
func (s *PaymentServiceSuite) TestProcessPayment_RejectsSubmittedWebhookCharge() {
	processor := NewPaymentProcessorService(ServiceParams{
		Logger:          s.GetLogger(),
		Config:          s.GetConfig(),
		DB:              s.GetDB(),
		PaymentRepo:     s.GetStores().PaymentRepo,
		InvoiceRepo:     s.GetStores().InvoiceRepo,
		EmailThreadRepo: s.GetStores().EmailThreadRepo,
		CustomerRepo:    s.GetStores().CustomerRepo,
		TenantRepo:      s.GetStores().TenantRepo,
		EnvironmentRepo: s.GetStores().EnvironmentRepo,
		SettingsRepo:    s.GetStores().SettingsRepo,
	})
	for _, status := range []types.PaymentStatus{types.PaymentStatusPending, types.PaymentStatusProcessing} {
		s.Run(string(status), func() {
			p := s.newMetricsPayment("pay_submitted_"+string(status), string(types.PaymentGatewayTypeRazorpay), types.PaymentMethodTypeUPI, status)

			_, err := processor.ProcessPayment(s.GetContext(), p.ID)
			s.True(ierr.IsInvalidOperation(err))

			got, err := s.GetStores().PaymentRepo.Get(s.GetContext(), p.ID)
			s.Require().NoError(err)
			s.Equal(status, got.PaymentStatus)
		})
	}
}

// A Razorpay charge awaiting its webhook cannot be voided; a pending payment link still can.
func (s *PaymentServiceSuite) TestUpdatePayment_VoidRejectedWhileChargeInFlight() {
	razorpay := string(types.PaymentGatewayTypeRazorpay)
	tests := []struct {
		name    string
		method  types.PaymentMethodType
		status  types.PaymentStatus
		allowed bool
	}{
		{name: "pending upi charge", method: types.PaymentMethodTypeUPI, status: types.PaymentStatusPending},
		{name: "pending card charge", method: types.PaymentMethodTypeCard, status: types.PaymentStatusPending},
		{name: "pending payment link", method: types.PaymentMethodTypePaymentLink, status: types.PaymentStatusPending, allowed: true},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			p := s.newMetricsPayment("pay_void_"+string(tt.method), razorpay, tt.method, tt.status)

			_, err := s.service.UpdatePayment(s.GetContext(), p.ID, dto.UpdatePaymentRequest{PaymentStatus: lo.ToPtr(string(types.PaymentStatusVoided))})

			got, getErr := s.GetStores().PaymentRepo.Get(s.GetContext(), p.ID)
			s.Require().NoError(getErr)
			if tt.allowed {
				s.NoError(err)
				s.Equal(types.PaymentStatusVoided, got.PaymentStatus)
				return
			}
			s.True(ierr.IsInvalidOperation(err))
			s.Equal(tt.status, got.PaymentStatus)
		})
	}
}

// Creation counts as the first transition; checkout payments carry the checkout marker.
func (s *PaymentServiceSuite) TestPaymentCreationCountedWithCheckoutLabel() {
	r := metricstest.Install(s.T())
	ctx := s.GetContext()
	count := func(checkout string, status types.PaymentStatus) int64 {
		return r.Sum("payment.transitions", map[string]string{"provider": string(types.PaymentGatewayTypeRazorpay), "checkout": checkout, "status": string(status)})
	}
	checkoutBefore, directBefore := count("true", types.PaymentStatusInitiated), count("false", types.PaymentStatusInitiated)

	_, err := s.service.CreatePaymentForCheckout(ctx, &dto.CreateCheckoutPaymentRequest{Invoice: s.testData.invoice, Gateway: types.PaymentGatewayTypeRazorpay})
	s.NoError(err)
	_, err = s.service.CreatePayment(ctx, &dto.CreatePaymentRequest{
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     s.testData.invoice.ID,
		PaymentMethodType: types.PaymentMethodTypePaymentLink,
		PaymentGateway:    lo.ToPtr(types.PaymentGatewayTypeRazorpay),
		Amount:            decimal.NewNullDecimal(decimal.NewFromInt(10)),
		Currency:          "usd",
	})
	s.NoError(err)

	s.Equal(checkoutBefore+1, count("true", types.PaymentStatusInitiated))
	s.Equal(directBefore+1, count("false", types.PaymentStatusInitiated))
}

// Gateway and method type are not validated on create, so unknown values are labelled other.
func (s *PaymentServiceSuite) TestPaymentLabelsBoundUnknownValues() {
	r := metricstest.Install(s.T())
	p := s.newMetricsPayment("pay_metrics_unknown", "made_up_gateway", types.PaymentMethodType("MADE_UP"), types.PaymentStatusPending)
	match := map[string]string{"provider": "other", "method_type": "other", "status": string(types.PaymentStatusSucceeded)}
	before := r.Sum("payment.transitions", match)

	_, err := s.service.UpdatePayment(s.GetContext(), p.ID, dto.UpdatePaymentRequest{PaymentStatus: lo.ToPtr(string(types.PaymentStatusSucceeded))})
	s.NoError(err)
	s.Equal(before+1, r.Sum("payment.transitions", match))
}

func (s *PaymentServiceSuite) TestRecordAttemptCountsByStatus() {
	r := metricstest.Install(s.T())
	p := s.newMetricsPayment("pay_metrics_attempt", string(types.PaymentGatewayTypePaddle), types.PaymentMethodTypeCard, types.PaymentStatusPending)
	failed := map[string]string{"provider": string(types.PaymentGatewayTypePaddle), "status": string(types.PaymentStatusFailed)}
	before := r.Sum("payment.attempts", failed)

	s.NoError(s.service.RecordAttempt(s.GetContext(), p.ID, dto.RecordAttemptRequest{PaymentStatus: types.PaymentStatusFailed}))
	s.Equal(before+1, r.Sum("payment.attempts", failed))
}

func (s *PaymentServiceSuite) TestRecordAttempt_FailedPublishesAttemptFailed() {
	ctx := s.GetContext()
	publisher := s.GetWebhookPublisher().(*testutil.InMemoryWebhookPublisher)

	p := &payment.Payment{
		ID:                "pay_attempt_failed",
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     s.testData.invoice.ID,
		PaymentMethodType: types.PaymentMethodTypePaymentLink,
		PaymentStatus:     types.PaymentStatusPending,
		TrackAttempts:     true,
		Amount:            decimal.NewFromFloat(100),
		Currency:          "inr",
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PaymentRepo.Create(ctx, p))
	publisher.Reset()

	req := dto.RecordAttemptRequest{
		PaymentStatus:    types.PaymentStatusFailed,
		ErrorMessage:     "card declined",
		GatewayAttemptID: "pay_rzp_001",
		Details:          &types.PaymentAttemptDetails{Error: &types.PaymentAttemptError{Reason: "incorrect_card_details"}},
	}
	s.NoError(s.service.RecordAttempt(ctx, p.ID, req))

	events := publisher.Events()
	s.Require().Len(events, 1)
	s.Equal(types.WebhookEventPaymentAttemptFailed, events[0].EventName)

	var event webhookDto.InternalPaymentEvent
	s.NoError(json.Unmarshal(events[0].Payload, &event))
	s.Equal(p.ID, event.PaymentID)

	stored, err := s.GetStores().PaymentRepo.GetAttempt(ctx, event.AttemptID)
	s.NoError(err)
	s.Equal(1, stored.AttemptNumber)
	s.Equal("pay_rzp_001", lo.FromPtr(stored.GatewayAttemptID))
	s.Equal("incorrect_card_details", stored.Error.Reason)
}

func (s *PaymentServiceSuite) TestRecordAttempt_DedupesByGatewayAttemptID() {
	tests := []struct {
		name          string
		trackAttempts bool
		requests      []dto.RecordAttemptRequest
		wantStatuses  []types.PaymentStatus
		wantErr       bool
	}{
		{
			name:          "new attempt",
			trackAttempts: true,
			requests:      []dto.RecordAttemptRequest{{PaymentStatus: types.PaymentStatusFailed, GatewayAttemptID: "pay_a"}},
			wantStatuses:  []types.PaymentStatus{types.PaymentStatusFailed},
		},
		{
			name:          "duplicate is a no-op",
			trackAttempts: true,
			requests: []dto.RecordAttemptRequest{
				{PaymentStatus: types.PaymentStatusFailed, GatewayAttemptID: "pay_a"},
				{PaymentStatus: types.PaymentStatusFailed, GatewayAttemptID: "pay_a"},
			},
			wantStatuses: []types.PaymentStatus{types.PaymentStatusFailed},
		},
		{
			name:          "status change updates the attempt",
			trackAttempts: true,
			requests: []dto.RecordAttemptRequest{
				{PaymentStatus: types.PaymentStatusFailed, GatewayAttemptID: "pay_a"},
				{PaymentStatus: types.PaymentStatusSucceeded, GatewayAttemptID: "pay_a"},
			},
			wantStatuses: []types.PaymentStatus{types.PaymentStatusSucceeded},
		},
		{
			name:          "a succeeded attempt keeps its status",
			trackAttempts: true,
			requests: []dto.RecordAttemptRequest{
				{PaymentStatus: types.PaymentStatusSucceeded, GatewayAttemptID: "pay_a"},
				{PaymentStatus: types.PaymentStatusFailed, GatewayAttemptID: "pay_a"},
			},
			wantStatuses: []types.PaymentStatus{types.PaymentStatusSucceeded},
			wantErr:      true,
		},
		{
			name:          "distinct gateway ids add attempts",
			trackAttempts: true,
			requests: []dto.RecordAttemptRequest{
				{PaymentStatus: types.PaymentStatusFailed, GatewayAttemptID: "pay_a"},
				{PaymentStatus: types.PaymentStatusSucceeded, GatewayAttemptID: "pay_b"},
			},
			wantStatuses: []types.PaymentStatus{types.PaymentStatusFailed, types.PaymentStatusSucceeded},
		},
		{
			name:          "attempts without gateway id are not deduped",
			trackAttempts: true,
			requests: []dto.RecordAttemptRequest{
				{PaymentStatus: types.PaymentStatusFailed},
				{PaymentStatus: types.PaymentStatusFailed},
			},
			wantStatuses: []types.PaymentStatus{types.PaymentStatusFailed, types.PaymentStatusFailed},
		},
		{
			name:          "track_attempts off records nothing",
			trackAttempts: false,
			requests:      []dto.RecordAttemptRequest{{PaymentStatus: types.PaymentStatusFailed, GatewayAttemptID: "pay_a"}},
			wantStatuses:  []types.PaymentStatus{},
		},
	}

	for i, tt := range tests {
		s.Run(tt.name, func() {
			ctx := s.GetContext()
			p := &payment.Payment{
				ID:                fmt.Sprintf("pay_dedup_%d", i),
				DestinationType:   types.PaymentDestinationTypeInvoice,
				DestinationID:     s.testData.invoice.ID,
				PaymentMethodType: types.PaymentMethodTypePaymentLink,
				PaymentStatus:     types.PaymentStatusPending,
				TrackAttempts:     tt.trackAttempts,
				Amount:            decimal.NewFromFloat(100),
				Currency:          "inr",
				BaseModel:         types.GetDefaultBaseModel(ctx),
			}
			s.NoError(s.GetStores().PaymentRepo.Create(ctx, p))

			for i, req := range tt.requests {
				err := s.service.RecordAttempt(ctx, p.ID, req)
				if tt.wantErr && i == len(tt.requests)-1 {
					s.True(ierr.IsValidation(err))
					continue
				}
				s.NoError(err)
			}

			attempts, err := s.GetStores().PaymentRepo.ListAttempts(ctx, p.ID)
			s.NoError(err)
			sort.Slice(attempts, func(a, b int) bool { return attempts[a].AttemptNumber < attempts[b].AttemptNumber })
			s.Equal(tt.wantStatuses, lo.Map(attempts, func(a *payment.PaymentAttempt, _ int) types.PaymentStatus { return a.PaymentStatus }))
			s.Equal(lo.RangeFrom(1, len(attempts)), lo.Map(attempts, func(a *payment.PaymentAttempt, _ int) int { return a.AttemptNumber }))
		})
	}
}

// A gateway that hangs on the details lookup must not block or fail recording: the attempt is saved without card details.
func (s *PaymentServiceSuite) TestRecordAttempt_HungDetailsLookupStillRecords() {
	ctx := s.GetContext()
	s.GetIntegrationFactory().SetPaymentMethodProvider(&stubPaymentMethodProvider{hangDetails: true})
	p := &payment.Payment{
		ID:                "pay_hung_details",
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     s.testData.invoice.ID,
		PaymentMethodType: types.PaymentMethodTypePaymentLink,
		PaymentStatus:     types.PaymentStatusPending,
		PaymentGateway:    lo.ToPtr(string(types.PaymentGatewayTypeRazorpay)),
		TrackAttempts:     true,
		Amount:            decimal.NewFromFloat(100),
		Currency:          "inr",
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PaymentRepo.Create(ctx, p))
	svc := s.service.(*paymentService)
	svc.IntegrationFactory = s.GetIntegrationFactory()

	start := time.Now()
	s.NoError(svc.RecordAttempt(ctx, p.ID, dto.RecordAttemptRequest{
		PaymentStatus:    types.PaymentStatusFailed,
		GatewayAttemptID: "pay_rzp_hung",
		ErrorMessage:     "card declined",
		Details:          &types.PaymentAttemptDetails{Error: &types.PaymentAttemptError{Reason: "card_declined"}},
	}))
	s.Less(time.Since(start), attemptDetailsTimeout+time.Second)

	attempts, err := s.GetStores().PaymentRepo.ListAttempts(ctx, p.ID)
	s.NoError(err)
	s.Require().Len(attempts, 1)
	resp := dto.NewPaymentAttemptResponse(attempts[0])
	s.Equal("card declined", lo.FromPtr(resp.ErrorMessage))
	s.Equal(&types.PaymentAttemptError{Reason: "card_declined"}, resp.Error)
	s.Nil(resp.PaymentMethod)
}

func (s *PaymentServiceSuite) TestRecordAttempt_PublishesAttemptEventPerStatus() {
	ctx := s.GetContext()
	publisher := s.GetWebhookPublisher().(*testutil.InMemoryWebhookPublisher)
	p := &payment.Payment{
		ID:                "pay_attempt_events",
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     s.testData.invoice.ID,
		PaymentMethodType: types.PaymentMethodTypePaymentLink,
		PaymentStatus:     types.PaymentStatusPending,
		TrackAttempts:     true,
		Amount:            decimal.NewFromFloat(100),
		Currency:          "inr",
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PaymentRepo.Create(ctx, p))
	publisher.Reset()

	s.NoError(s.service.RecordAttempt(ctx, p.ID, dto.RecordAttemptRequest{PaymentStatus: types.PaymentStatusFailed, GatewayAttemptID: "pay_a"}))
	s.NoError(s.service.RecordAttempt(ctx, p.ID, dto.RecordAttemptRequest{PaymentStatus: types.PaymentStatusSucceeded, GatewayAttemptID: "pay_a"}))
	s.NoError(s.service.RecordAttempt(ctx, p.ID, dto.RecordAttemptRequest{PaymentStatus: types.PaymentStatusSucceeded, GatewayAttemptID: "pay_a"}))
	s.NoError(s.service.RecordAttempt(ctx, p.ID, dto.RecordAttemptRequest{PaymentStatus: types.PaymentStatusSucceeded, GatewayAttemptID: "pay_b"}))

	s.Equal([]types.WebhookEventName{
		types.WebhookEventPaymentAttemptFailed,
		types.WebhookEventPaymentAttemptSucceeded,
		types.WebhookEventPaymentAttemptSucceeded,
	}, lo.Map(publisher.Events(), func(e *types.WebhookEvent, _ int) types.WebhookEventName { return e.EventName }))
}

func (s *PaymentServiceSuite) TestRecordAttempt_SavesAttemptDetails() {
	gatewayDetails := &types.PaymentAttemptDetails{
		PaymentMethod: &types.InstrumentDetails{Type: types.PaymentAttemptMethodCard, Card: &types.CardDetails{Brand: "Visa", Last4: "1111"}},
		Error:         &types.PaymentAttemptError{Code: "BAD_REQUEST_ERROR", Reason: "from_gateway"},
	}
	callerDetails := &types.PaymentAttemptDetails{Error: &types.PaymentAttemptError{Reason: "from_webhook"}}

	tests := []struct {
		name    string
		gateway *types.PaymentAttemptDetails
		want    *types.PaymentAttemptDetails
	}{
		{name: "gateway details win", gateway: gatewayDetails, want: gatewayDetails},
		{name: "caller details when the gateway can't say", want: callerDetails},
	}
	for i, tt := range tests {
		s.Run(tt.name, func() {
			ctx := s.GetContext()
			s.GetIntegrationFactory().SetPaymentMethodProvider(&stubPaymentMethodProvider{attemptDetails: tt.gateway})
			p := &payment.Payment{
				ID:                fmt.Sprintf("pay_attempt_details_%d", i),
				DestinationType:   types.PaymentDestinationTypeInvoice,
				DestinationID:     s.testData.invoice.ID,
				PaymentMethodType: types.PaymentMethodTypePaymentLink,
				PaymentStatus:     types.PaymentStatusPending,
				PaymentGateway:    lo.ToPtr(string(types.PaymentGatewayTypeRazorpay)),
				TrackAttempts:     true,
				Amount:            decimal.NewFromFloat(100),
				Currency:          "inr",
				BaseModel:         types.GetDefaultBaseModel(ctx),
			}
			s.NoError(s.GetStores().PaymentRepo.Create(ctx, p))

			svc := s.service.(*paymentService)
			svc.IntegrationFactory = s.GetIntegrationFactory()
			s.NoError(svc.RecordAttempt(ctx, p.ID, dto.RecordAttemptRequest{
				PaymentStatus:    types.PaymentStatusFailed,
				GatewayAttemptID: "pay_rzp_details",
				Metadata:         types.Metadata{"error_reason": "from_webhook"},
				Details:          callerDetails,
			}))

			attempts, err := s.GetStores().PaymentRepo.ListAttempts(ctx, p.ID)
			s.NoError(err)
			s.Require().Len(attempts, 1)
			s.Equal(tt.want, &types.PaymentAttemptDetails{PaymentMethod: attempts[0].PaymentMethod, Error: attempts[0].Error})
			resp := dto.NewPaymentAttemptResponse(attempts[0])
			s.Equal(tt.want.PaymentMethod, resp.PaymentMethod)
			s.Equal(tt.want.Error, resp.Error)
			s.Equal(types.Metadata{"error_reason": "from_webhook"}, resp.Metadata)
			raw, err := json.Marshal(resp)
			s.NoError(err)
			s.NotContains(string(raw), "metadata")
			s.Equal(types.Metadata{"error_reason": "from_webhook"}, webhookDto.NewPaymentAttempt(resp).Metadata)
		})
	}
}

// TestPaymentEvents_PublishedPerPath pins the exact payment webhook sequence of each path.
func (s *PaymentServiceSuite) TestPaymentEvents_PublishedPerPath() {
	ctx := s.GetContext()
	rec := &recordingWebhookPublisher{inner: s.GetWebhookPublisher()}
	svc := s.service.(*paymentService)
	svc.WebhookPublisher = rec

	create := func(amount int64, method types.PaymentMethodType, process bool) string {
		req := &dto.CreatePaymentRequest{
			DestinationType:   types.PaymentDestinationTypeInvoice,
			DestinationID:     s.testData.invoice.ID,
			PaymentMethodType: method,
			Amount:            decimal.NewNullDecimal(decimal.NewFromInt(amount)),
			Currency:          "usd",
			ProcessPayment:    process,
		}
		if method == types.PaymentMethodTypePaymentLink {
			req.PaymentGateway = lo.ToPtr(types.PaymentGatewayTypeStripe)
		}
		resp, err := s.service.CreatePayment(ctx, req)
		s.Require().NoError(err)
		return resp.ID
	}
	update := func(id string, statuses ...types.PaymentStatus) {
		for _, status := range statuses {
			_, err := s.service.UpdatePayment(ctx, id, dto.UpdatePaymentRequest{PaymentStatus: lo.ToPtr(string(status))})
			s.Require().NoError(err)
		}
	}

	tests := []struct {
		name string
		run  func() string
		want []types.WebhookEventName
	}{
		{
			name: "link created without processing",
			run:  func() string { return create(11, types.PaymentMethodTypePaymentLink, false) },
			want: []types.WebhookEventName{types.WebhookEventPaymentCreated},
		},
		{
			name: "link paid at the gateway",
			run: func() string {
				id := create(12, types.PaymentMethodTypePaymentLink, false)
				update(id, types.PaymentStatusSucceeded)
				return id
			},
			want: []types.WebhookEventName{types.WebhookEventPaymentCreated, types.WebhookEventPaymentSuccess, types.WebhookEventPaymentUpdated},
		},
		{
			name: "link declined at the gateway",
			run: func() string {
				id := create(13, types.PaymentMethodTypePaymentLink, false)
				update(id, types.PaymentStatusFailed)
				return id
			},
			want: []types.WebhookEventName{types.WebhookEventPaymentCreated, types.WebhookEventPaymentFailed, types.WebhookEventPaymentUpdated},
		},
		{
			name: "refunded after success",
			run: func() string {
				id := create(14, types.PaymentMethodTypePaymentLink, false)
				update(id, types.PaymentStatusSucceeded, types.PaymentStatusRefunded)
				return id
			},
			want: []types.WebhookEventName{types.WebhookEventPaymentCreated, types.WebhookEventPaymentSuccess, types.WebhookEventPaymentUpdated, types.WebhookEventPaymentUpdated},
		},
		{
			name: "same request twice returns the first payment",
			run: func() string {
				id := create(17, types.PaymentMethodTypePaymentLink, false)
				s.Equal(id, create(17, types.PaymentMethodTypePaymentLink, false))
				return id
			},
			want: []types.WebhookEventName{types.WebhookEventPaymentCreated},
		},
		{
			name: "card recorded without processing",
			run:  func() string { return create(15, types.PaymentMethodTypeCard, false) },
			want: []types.WebhookEventName{types.WebhookEventPaymentCreated},
		},
		{
			name: "offline processed inline",
			run:  func() string { return create(16, types.PaymentMethodTypeOffline, true) },
			want: []types.WebhookEventName{types.WebhookEventPaymentCreated, types.WebhookEventPaymentPending, types.WebhookEventPaymentSuccess},
		},
		{
			name: "checkout payment created",
			run: func() string {
				p := &payment.Payment{ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PAYMENT), PaymentStatus: types.PaymentStatusInitiated,
					GatewayMetadata: types.Metadata{paymentCheckoutMarker: "true"}}
				svc.recordPaymentTransition(ctx, p, "")
				return p.ID
			},
			want: []types.WebhookEventName{types.WebhookEventPaymentCreated},
		},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			id := tt.run()
			got := lo.FilterMap(rec.events, func(ev *types.WebhookEvent, _ int) (types.WebhookEventName, bool) {
				return ev.EventName, ev.EntityID == id
			})
			s.Equal(tt.want, got)
		})
	}
}

// staleReplicaPaymentRepo serves staleStatus to reads that do not force the writer,
// mirroring a lagging read replica while Postgres primary holds the committed status.
type staleReplicaPaymentRepo struct {
	payment.Repository
	staleStatus types.PaymentStatus
	forcedReads []bool
}

func (r *staleReplicaPaymentRepo) Get(ctx context.Context, id string) (*payment.Payment, error) {
	forced := types.ShouldForceWriter(ctx)
	r.forcedReads = append(r.forcedReads, forced)
	p, err := r.Repository.Get(ctx, id)
	if err != nil || forced || r.staleStatus == "" {
		return p, err
	}
	stale := *p
	stale.PaymentStatus = r.staleStatus
	return &stale, nil
}

func (s *PaymentServiceSuite) TestPaymentMutationsForceWriterRead() {
	tests := []struct {
		name        string
		method      types.PaymentMethodType
		status      types.PaymentStatus
		staleStatus types.PaymentStatus
		run         func(ServiceParams, string) error
		verify      func(string)
	}{
		{
			name:        "UpdatePayment ignores stale INITIATED cache and avoids CAS conflict",
			method:      types.PaymentMethodTypePaymentLink,
			status:      types.PaymentStatusPending,
			staleStatus: types.PaymentStatusInitiated,
			run: func(params ServiceParams, id string) error {
				_, err := NewPaymentService(params).UpdatePayment(s.GetContext(), id, dto.UpdatePaymentRequest{
					PaymentStatus: lo.ToPtr(string(types.PaymentStatusSucceeded)),
				})
				return err
			},
			verify: func(id string) {
				got, err := s.GetStores().PaymentRepo.Get(s.GetContext(), id)
				s.Require().NoError(err)
				s.Equal(types.PaymentStatusSucceeded, got.PaymentStatus)
			},
		},
		{
			name:        "DeletePayment ignores stale PENDING cache and avoids CAS conflict",
			method:      types.PaymentMethodTypePaymentLink,
			status:      types.PaymentStatusInitiated,
			staleStatus: types.PaymentStatusPending,
			run: func(params ServiceParams, id string) error {
				return NewPaymentService(params).DeletePayment(s.GetContext(), id)
			},
		},
		{
			name:        "ProcessPayment ignores stale SUCCEEDED cache",
			method:      types.PaymentMethodTypeOffline,
			status:      types.PaymentStatusPending,
			staleStatus: types.PaymentStatusSucceeded,
			run: func(params ServiceParams, id string) error {
				ctx := s.GetContext()
				inv := s.newCappedInvoice(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE))
				p, err := s.GetStores().PaymentRepo.Get(ctx, id)
				s.Require().NoError(err)
				p.DestinationID = inv.ID
				s.Require().NoError(s.GetStores().PaymentRepo.Update(ctx, p))

				_, err = NewPaymentProcessorService(params).ProcessPayment(ctx, id)
				return err
			},
			verify: func(id string) {
				got, err := s.GetStores().PaymentRepo.Get(s.GetContext(), id)
				s.Require().NoError(err)
				s.Equal(types.PaymentStatusSucceeded, got.PaymentStatus)
			},
		},
		{
			name:        "CompleteCheckoutSession settles payment despite stale INITIATED cache",
			method:      types.PaymentMethodTypePaymentLink,
			status:      types.PaymentStatusPending,
			staleStatus: types.PaymentStatusInitiated,
			run: func(params ServiceParams, id string) error {
				ctx := s.GetContext()
				inv := &invoice.Invoice{
					ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE),
					CustomerID:      s.testData.customer.ID,
					InvoiceType:     types.InvoiceTypeOneOff,
					InvoiceStatus:   types.InvoiceStatusFinalized,
					PaymentStatus:   types.PaymentStatusPending,
					Currency:        "usd",
					AmountDue:       decimal.NewFromInt(100),
					AmountPaid:      decimal.Zero,
					AmountRemaining: decimal.NewFromInt(100),
					BaseModel:       types.GetDefaultBaseModel(ctx),
				}
				s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, inv))
				p, err := s.GetStores().PaymentRepo.Get(ctx, id)
				s.Require().NoError(err)
				p.DestinationID = inv.ID
				s.Require().NoError(s.GetStores().PaymentRepo.Update(ctx, p))

				sess := &domainCheckout.CheckoutSession{
					ID:                types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CHECKOUT_SESSION),
					CustomerID:        s.testData.customer.ID,
					Action:            types.CheckoutActionPayInvoice,
					PaymentProvider:   types.CheckoutPaymentProviderStripe,
					CheckoutStatus:    types.CheckoutStatusPending,
					CheckoutInvoiceID: &inv.ID,
					CheckoutPaymentID: &id,
					Configuration: domainCheckout.ToJSONBCheckoutConfiguration(types.CheckoutConfiguration{
						PayInvoiceParams: &types.PayInvoiceParams{InvoiceID: inv.ID},
					}),
					ExpiresAt: time.Now().Add(time.Hour),
					BaseModel: types.GetDefaultBaseModel(ctx),
				}
				s.Require().NoError(s.GetStores().CheckoutSessionRepo.Create(ctx, sess))

				err = NewCheckoutSessionService(params).CompleteCheckoutSession(ctx, sess.ID, &types.CheckoutProviderResult{
					ProviderPaymentIntentID: "pi_stale_cache_repro",
				})
				if err != nil {
					return err
				}
				doneSess, err := s.GetStores().CheckoutSessionRepo.Get(ctx, sess.ID)
				s.Require().NoError(err)
				s.Equal(types.CheckoutStatusCompleted, doneSess.CheckoutStatus)
				doneInv, err := s.GetStores().InvoiceRepo.Get(ctx, inv.ID)
				s.Require().NoError(err)
				s.Equal(types.PaymentStatusSucceeded, doneInv.PaymentStatus)
				return nil
			},
			verify: func(id string) {
				got, err := s.GetStores().PaymentRepo.Get(s.GetContext(), id)
				s.Require().NoError(err)
				s.Equal(types.PaymentStatusSucceeded, got.PaymentStatus)
			},
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			p := s.newMetricsPayment(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PAYMENT), "", tt.method, tt.status)
			repo := &staleReplicaPaymentRepo{Repository: s.GetStores().PaymentRepo, staleStatus: tt.staleStatus}
			params := s.service.(*paymentService).ServiceParams
			params.PaymentRepo = repo
			params.InvoiceLineItemRepo = s.GetStores().InvoiceLineItemRepo
			params.HostedInvoiceTokenRepo = s.GetStores().HostedInvoiceTokenRepo
			params.CreditGrantApplicationRepo = s.GetStores().CreditGrantApplicationRepo
			params.CouponApplicationRepo = s.GetStores().CouponApplicationRepo
			params.TaxAppliedRepo = s.GetStores().TaxAppliedRepo
			params.TaxRateRepo = s.GetStores().TaxRateRepo
			params.TaxAssociationRepo = s.GetStores().TaxAssociationRepo

			s.Require().NoError(tt.run(params, p.ID))
			s.Contains(repo.forcedReads, true)
			if tt.verify != nil {
				tt.verify(p.ID)
			}
		})
	}
}

func (s *PaymentServiceSuite) TestApplyGatewayPaymentStatus_ReconcilesOnce() {
	ctx := s.GetContext()
	svc := s.service.(*paymentService)

	tests := []struct {
		name               string
		storedStatus       types.PaymentStatus
		storedGatewayID    string
		queriedGatewayID   string
		initialPaid        decimal.Decimal
		initialInvStatus   types.PaymentStatus
		repeatWithStale    bool
		wantPaid           decimal.Decimal
		wantInvStatus      types.PaymentStatus
		wantAttemptGateway string
	}{
		{
			name:             "stale PENDING read against already SUCCEEDED payment skips duplicate reconciliation",
			storedStatus:     types.PaymentStatusSucceeded,
			initialPaid:      decimal.NewFromInt(100),
			initialInvStatus: types.PaymentStatusSucceeded,
			wantPaid:         decimal.NewFromInt(100),
			wantInvStatus:    types.PaymentStatusSucceeded,
		},
		{
			name:               "PENDING payment reconciles once and records the queried gateway attempt",
			storedStatus:       types.PaymentStatusPending,
			storedGatewayID:    "pi_newer",
			queriedGatewayID:   "pi_queried",
			initialPaid:        decimal.Zero,
			initialInvStatus:   types.PaymentStatusPending,
			repeatWithStale:    true,
			wantPaid:           decimal.NewFromInt(100),
			wantInvStatus:      types.PaymentStatusSucceeded,
			wantAttemptGateway: "pi_queried",
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			inv := &invoice.Invoice{
				ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE),
				CustomerID:      s.testData.customer.ID,
				InvoiceType:     types.InvoiceTypeOneOff,
				InvoiceStatus:   types.InvoiceStatusFinalized,
				PaymentStatus:   tt.initialInvStatus,
				Currency:        "usd",
				AmountDue:       decimal.NewFromInt(100),
				AmountPaid:      tt.initialPaid,
				AmountRemaining: decimal.NewFromInt(100).Sub(tt.initialPaid),
				BaseModel:       types.GetDefaultBaseModel(ctx),
			}
			s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, inv))

			stored := &payment.Payment{
				ID:                types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PAYMENT),
				DestinationType:   types.PaymentDestinationTypeInvoice,
				DestinationID:     inv.ID,
				PaymentMethodType: types.PaymentMethodTypePaymentLink,
				PaymentGateway:    lo.ToPtr(string(types.PaymentGatewayTypeStripe)),
				GatewayPaymentID:  lo.EmptyableToPtr(tt.storedGatewayID),
				PaymentStatus:     tt.storedStatus,
				TrackAttempts:     tt.wantAttemptGateway != "",
				Amount:            decimal.NewFromInt(100),
				Currency:          "usd",
				BaseModel:         types.GetDefaultBaseModel(ctx),
			}
			s.Require().NoError(s.GetStores().PaymentRepo.Create(ctx, stored))

			stale := *stored
			stale.PaymentStatus = types.PaymentStatusPending
			if tt.queriedGatewayID != "" {
				stale.GatewayPaymentID = lo.ToPtr(tt.queriedGatewayID)
			}

			got, err := svc.applyGatewayPaymentStatus(ctx, &stale, types.PaymentStatusSucceeded, "", "")
			s.Require().NoError(err)
			s.Equal(types.PaymentStatusSucceeded, got.PaymentStatus)

			if tt.repeatWithStale {
				_, err = svc.applyGatewayPaymentStatus(ctx, &stale, types.PaymentStatusSucceeded, "", "")
				s.Require().NoError(err)
			}

			reconciled, err := s.GetStores().InvoiceRepo.Get(ctx, inv.ID)
			s.Require().NoError(err)
			s.True(tt.wantPaid.Equal(reconciled.AmountPaid), "expected amount_paid %s, got %s", tt.wantPaid, reconciled.AmountPaid)
			s.Equal(tt.wantInvStatus, reconciled.PaymentStatus)

			if tt.wantAttemptGateway != "" {
				attempts, err := s.GetStores().PaymentRepo.ListAttempts(ctx, stored.ID)
				s.Require().NoError(err)
				s.Require().Len(attempts, 1)
				s.Equal(tt.wantAttemptGateway, lo.FromPtr(attempts[0].GatewayAttemptID))
			}
		})
	}
}

// A bank line's payment is OFFLINE and keeps its line; processing it marks it succeeded. The list filters by its line.
func (s *PaymentServiceSuite) TestCreatePayment_BankLinePayment() {
	ctx := types.SetEnvironmentID(s.GetContext(), "test-env-id")
	bankLine := func(method types.PaymentMethodType, process bool) *dto.CreatePaymentRequest {
		return &dto.CreatePaymentRequest{
			IdempotencyKey: types.GenerateUUID(), DestinationType: types.PaymentDestinationTypeInvoice,
			DestinationID: s.testData.invoice.ID, PaymentMethodType: method,
			Amount: decimal.NewNullDecimal(decimal.NewFromInt(40)), Currency: "usd", ProcessPayment: process, BankTransactionID: lo.ToPtr("btxn_test"),
		}
	}
	tests := []struct {
		name       string
		req        *dto.CreatePaymentRequest
		wantStatus types.PaymentStatus
		wantErr    bool
	}{
		{"recorded offline", bankLine(types.PaymentMethodTypeOffline, false), types.PaymentStatusPending, false},
		{"processed offline", bankLine(types.PaymentMethodTypeOffline, true), types.PaymentStatusSucceeded, false},
		{"a card is refused", func() *dto.CreatePaymentRequest {
			req := bankLine(types.PaymentMethodTypeCard, false)
			req.PaymentMethodID = "pm_test"
			return req
		}(), "", true},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			resp, err := s.service.CreatePayment(ctx, tt.req)
			if tt.wantErr {
				s.True(ierr.IsValidation(err), "%v", err)
				return
			}
			s.Require().NoError(err)
			s.Equal(tt.wantStatus, resp.PaymentStatus)
			s.Equal(tt.wantStatus == types.PaymentStatusSucceeded, resp.SucceededAt != nil, "succeeded_at is set only once processing succeeds")
			stored, err := s.GetStores().PaymentRepo.Get(ctx, resp.ID)
			s.Require().NoError(err)
			s.Equal("btxn_test", lo.FromPtr(stored.BankTransactionID))
		})
	}

	listed, err := s.service.ListPayments(ctx, &types.PaymentFilter{QueryFilter: types.NewNoLimitQueryFilter(), BankTransactionID: lo.ToPtr("btxn_test")})
	s.Require().NoError(err)
	s.Len(listed.Items, 2, "the payments list filters by bank transaction")
}

// The payments API cannot void a payment a bank line wrote; it can move it forward or refund it, and the usual status
// rule refuses deleting a succeeded one.
func (s *PaymentServiceSuite) TestBankLinePaymentCannotBeVoided() {
	ctx := s.GetContext()
	bankLine := func(id string, status types.PaymentStatus) *payment.Payment {
		p := &payment.Payment{
			ID: id, IdempotencyKey: id, DestinationType: types.PaymentDestinationTypeInvoice,
			DestinationID: s.testData.invoice.ID, PaymentMethodType: types.PaymentMethodTypeOffline,
			PaymentStatus: status, Amount: decimal.NewFromInt(40), Currency: "usd",
			BankTransactionID: lo.ToPtr("btxn_test"), BaseModel: types.GetDefaultBaseModel(ctx),
		}
		s.Require().NoError(s.GetStores().PaymentRepo.Create(ctx, p))
		return p
	}
	setStatus := func(id string, status types.PaymentStatus) error {
		_, err := s.service.UpdatePayment(ctx, id, dto.UpdatePaymentRequest{PaymentStatus: lo.ToPtr(string(status))})
		return err
	}

	pending := bankLine("pay_bank_line_pending", types.PaymentStatusPending)
	err := setStatus(pending.ID, types.PaymentStatusVoided)
	s.True(ierr.IsVersionConflict(err), "%v", err)
	s.Require().NoError(setStatus(pending.ID, types.PaymentStatusProcessing), "a forward move is allowed")

	succeeded := bankLine("pay_bank_line", types.PaymentStatusSucceeded)
	err = setStatus(succeeded.ID, types.PaymentStatusVoided)
	s.True(ierr.IsVersionConflict(err), "%v", err)
	err = s.service.DeletePayment(ctx, succeeded.ID)
	s.True(ierr.IsValidation(err), "a succeeded payment is not deletable: %v", err)
	s.Require().NoError(setStatus(succeeded.ID, types.PaymentStatusRefunded), "a refund is allowed")
	stored, err := s.GetStores().PaymentRepo.Get(ctx, succeeded.ID)
	s.Require().NoError(err)
	s.Equal(types.PaymentStatusRefunded, stored.PaymentStatus)
}

// staleReadPaymentRepo serves the payment as the caller first read it, before a concurrent request claimed it.
type staleReadPaymentRepo struct {
	payment.Repository
	readStatus types.PaymentStatus
}

func (r *staleReadPaymentRepo) Get(ctx context.Context, id string) (*payment.Payment, error) {
	stored, err := r.Repository.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	stale := *stored
	stale.PaymentStatus = r.readStatus
	return &stale, nil
}

// A request that read the payment as PENDING after another request claimed it must not debit the wallet again.
func (s *PaymentServiceSuite) TestProcessPayment_ConcurrentClaimDoesNotDebitWalletTwice() {
	ctx := s.GetContext()
	creditsWallet := &wallet.Wallet{
		ID:             "wallet_concurrent_claim",
		CustomerID:     s.testData.customer.ID,
		Currency:       "usd",
		Balance:        decimal.NewFromFloat(100),
		CreditBalance:  decimal.NewFromFloat(100),
		ConversionRate: decimal.NewFromFloat(1),
		WalletStatus:   types.WalletStatusActive,
		WalletType:     types.WalletTypePostPaid,
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().WalletRepo.CreateWallet(ctx, creditsWallet))

	p := s.newMetricsPayment("pay_concurrent_claim", "", types.PaymentMethodTypeCredits, types.PaymentStatusProcessing)
	p.PaymentMethodID = creditsWallet.ID
	s.Require().NoError(s.GetStores().PaymentRepo.Update(ctx, p))

	processor := NewPaymentProcessorService(ServiceParams{
		Logger:           s.GetLogger(),
		Config:           s.GetConfig(),
		DB:               s.GetDB(),
		PaymentRepo:      &staleReadPaymentRepo{Repository: s.GetStores().PaymentRepo, readStatus: types.PaymentStatusPending},
		InvoiceRepo:      s.GetStores().InvoiceRepo,
		EmailThreadRepo:  s.GetStores().EmailThreadRepo,
		CustomerRepo:     s.GetStores().CustomerRepo,
		WalletRepo:       s.GetStores().WalletRepo,
		TenantRepo:       s.GetStores().TenantRepo,
		EnvironmentRepo:  s.GetStores().EnvironmentRepo,
		SettingsRepo:     s.GetStores().SettingsRepo,
		EventPublisher:   s.GetPublisher(),
		WebhookPublisher: s.GetWebhookPublisher(),
	})

	_, err := processor.ProcessPayment(ctx, p.ID)
	s.True(ierr.IsInvalidOperation(err))

	got, err := s.GetStores().PaymentRepo.Get(ctx, p.ID)
	s.Require().NoError(err)
	s.Equal(types.PaymentStatusProcessing, got.PaymentStatus)

	walletAfter, err := s.GetStores().WalletRepo.GetWalletByID(ctx, creditsWallet.ID)
	s.Require().NoError(err)
	s.True(decimal.NewFromFloat(100).Equal(walletAfter.Balance))
}

func (s *PaymentServiceSuite) newCappedInvoice(id string) *invoice.Invoice {
	inv := &invoice.Invoice{
		ID:              id,
		CustomerID:      s.testData.customer.ID,
		InvoiceType:     types.InvoiceTypeOneOff,
		InvoiceStatus:   types.InvoiceStatusFinalized,
		PaymentStatus:   types.PaymentStatusPending,
		Currency:        "usd",
		AmountDue:       decimal.NewFromInt(100),
		AmountPaid:      decimal.Zero,
		AmountRemaining: decimal.NewFromInt(100),
		BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
	}
	s.Require().NoError(s.GetStores().InvoiceRepo.Create(s.GetContext(), inv))
	return inv
}

func (s *PaymentServiceSuite) storeInvoicePayment(id, invoiceID string, method types.PaymentMethodType, status types.PaymentStatus, amount int64) *payment.Payment {
	ctx := s.GetContext()
	p := &payment.Payment{
		ID:                id,
		IdempotencyKey:    id,
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     invoiceID,
		PaymentMethodType: method,
		PaymentStatus:     status,
		Amount:            decimal.NewFromInt(amount),
		Currency:          "usd",
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().PaymentRepo.Create(ctx, p))
	return p
}

// An omitted amount pays the remaining balance; an explicit amount must be positive and, when processed, fit it.
func (s *PaymentServiceSuite) TestCreatePayment_AmountWithinInvoiceRemaining() {
	ctx := types.SetEnvironmentID(s.GetContext(), "test-env-id")
	tests := []struct {
		name       string
		amount     decimal.NullDecimal
		process    bool
		wantAmount decimal.Decimal
		wantErr    bool
	}{
		{name: "omitted pays the remaining balance", wantAmount: decimal.NewFromInt(100)},
		{name: "explicit zero is refused", amount: decimal.NewNullDecimal(decimal.Zero), wantErr: true},
		{name: "negative is refused", amount: decimal.NewNullDecimal(decimal.NewFromInt(-10)), wantErr: true},
		{name: "processed above the remaining balance is refused", amount: decimal.NewNullDecimal(decimal.NewFromInt(150)), process: true, wantErr: true},
		{name: "processed partial payment succeeds", amount: decimal.NewNullDecimal(decimal.NewFromInt(60)), process: true, wantAmount: decimal.NewFromInt(60)},
		{name: "processed exact remaining balance succeeds", amount: decimal.NewNullDecimal(decimal.NewFromInt(100)), process: true, wantAmount: decimal.NewFromInt(100)},
	}
	for i, tt := range tests {
		s.Run(tt.name, func() {
			inv := s.newCappedInvoice(fmt.Sprintf("inv_capped_create_%d", i))

			created, err := s.service.CreatePayment(ctx, &dto.CreatePaymentRequest{
				DestinationType:   types.PaymentDestinationTypeInvoice,
				DestinationID:     inv.ID,
				PaymentMethodType: types.PaymentMethodTypeOffline,
				Amount:            tt.amount,
				Currency:          "usd",
				ProcessPayment:    tt.process,
			})
			if tt.wantErr {
				s.True(ierr.IsValidation(err), "got %v", err)
				invoiceID := inv.ID
				payments, listErr := s.GetStores().PaymentRepo.List(ctx, &types.PaymentFilter{
					QueryFilter:   types.NewNoLimitQueryFilter(),
					DestinationID: &invoiceID,
				})
				s.Require().NoError(listErr)
				s.Empty(payments)
				return
			}
			s.Require().NoError(err)
			s.True(tt.wantAmount.Equal(created.Amount), "got %s", created.Amount)
		})
	}
}

// Processing re-checks the amount against the invoice balance net of other succeeded and in-flight payments, for
// every method, so no wallet is debited beyond what the invoice owes.
func (s *PaymentServiceSuite) TestProcessPayment_AmountWithinInvoiceRemaining() {
	ctx := s.GetContext()
	tests := []struct {
		name    string
		method  types.PaymentMethodType
		amount  int64
		other   types.PaymentStatus
		otherAt int64
		wantErr bool
	}{
		{name: "offline above the remaining balance", method: types.PaymentMethodTypeOffline, amount: 150, wantErr: true},
		{name: "credits above the remaining balance", method: types.PaymentMethodTypeCredits, amount: 150, wantErr: true},
		{name: "offline beside an in-flight payment", method: types.PaymentMethodTypeOffline, amount: 40, other: types.PaymentStatusProcessing, otherAt: 70, wantErr: true},
		{name: "offline beside a succeeded payment not yet applied", method: types.PaymentMethodTypeOffline, amount: 40, other: types.PaymentStatusSucceeded, otherAt: 70, wantErr: true},
		{name: "offline that fits beside an in-flight payment", method: types.PaymentMethodTypeOffline, amount: 30, other: types.PaymentStatusProcessing, otherAt: 70},
		{name: "offline that fits beside a succeeded payment not yet applied", method: types.PaymentMethodTypeOffline, amount: 30, other: types.PaymentStatusSucceeded, otherAt: 70},
		{name: "offline beside a failed payment", method: types.PaymentMethodTypeOffline, amount: 100, other: types.PaymentStatusFailed, otherAt: 100},
		{name: "offline for the exact remaining balance", method: types.PaymentMethodTypeOffline, amount: 100},
	}
	for i, tt := range tests {
		s.Run(tt.name, func() {
			inv := s.newCappedInvoice(fmt.Sprintf("inv_capped_process_%d", i))
			creditsWallet := &wallet.Wallet{
				ID:             fmt.Sprintf("wallet_capped_process_%d", i),
				CustomerID:     s.testData.customer.ID,
				Currency:       "usd",
				Balance:        decimal.NewFromInt(500),
				CreditBalance:  decimal.NewFromInt(500),
				ConversionRate: decimal.NewFromInt(1),
				WalletStatus:   types.WalletStatusActive,
				WalletType:     types.WalletTypePostPaid,
				BaseModel:      types.GetDefaultBaseModel(ctx),
			}
			s.Require().NoError(s.GetStores().WalletRepo.CreateWallet(ctx, creditsWallet))

			if tt.other != "" {
				s.storeInvoicePayment(fmt.Sprintf("pay_capped_other_%d", i), inv.ID, types.PaymentMethodTypeOffline, tt.other, tt.otherAt)
			}
			p := s.storeInvoicePayment(fmt.Sprintf("pay_capped_process_%d", i), inv.ID, tt.method, types.PaymentStatusPending, tt.amount)
			if tt.method == types.PaymentMethodTypeCredits {
				p.PaymentMethodID = creditsWallet.ID
				s.Require().NoError(s.GetStores().PaymentRepo.Update(ctx, p))
			}

			processor := NewPaymentProcessorService(ServiceParams{
				Logger:           s.GetLogger(),
				Config:           s.GetConfig(),
				DB:               s.GetDB(),
				PaymentRepo:      s.GetStores().PaymentRepo,
				InvoiceRepo:      s.GetStores().InvoiceRepo,
				CustomerRepo:     s.GetStores().CustomerRepo,
				WalletRepo:       s.GetStores().WalletRepo,
				TenantRepo:       s.GetStores().TenantRepo,
				EnvironmentRepo:  s.GetStores().EnvironmentRepo,
				SettingsRepo:     s.GetStores().SettingsRepo,
				EventPublisher:   s.GetPublisher(),
				WebhookPublisher: s.GetWebhookPublisher(),
			})
			_, err := processor.ProcessPayment(ctx, p.ID)

			got, getErr := s.GetStores().PaymentRepo.Get(ctx, p.ID)
			s.Require().NoError(getErr)
			if !tt.wantErr {
				s.Require().NoError(err)
				s.Equal(types.PaymentStatusSucceeded, got.PaymentStatus)
				return
			}

			s.True(ierr.IsValidation(err), "got %v", err)
			s.Equal(types.PaymentStatusPending, got.PaymentStatus)

			walletAfter, walletErr := s.GetStores().WalletRepo.GetWalletByID(ctx, creditsWallet.ID)
			s.Require().NoError(walletErr)
			s.True(decimal.NewFromInt(500).Equal(walletAfter.Balance), "wallet debited: %s", walletAfter.Balance)
		})
	}
}

// A retry of a partial payment that already succeeded returns the original instead of tripping the balance cap.
func (s *PaymentServiceSuite) TestCreatePayment_RetryOfPartialPaymentReturnsOriginal() {
	ctx := types.SetEnvironmentID(s.GetContext(), "test-env-id")
	inv := s.newCappedInvoice("inv_capped_retry")
	req := func() *dto.CreatePaymentRequest {
		return &dto.CreatePaymentRequest{
			DestinationType:   types.PaymentDestinationTypeInvoice,
			DestinationID:     inv.ID,
			PaymentMethodType: types.PaymentMethodTypeOffline,
			Amount:            decimal.NewNullDecimal(decimal.NewFromInt(60)),
			Currency:          "usd",
			ProcessPayment:    true,
		}
	}

	first, err := s.service.CreatePayment(ctx, req())
	s.Require().NoError(err)

	paidInvoice, err := s.GetStores().InvoiceRepo.Get(ctx, inv.ID)
	s.Require().NoError(err)
	s.Require().True(decimal.NewFromInt(40).Equal(paidInvoice.AmountRemaining), "got %s", paidInvoice.AmountRemaining)

	retried, err := s.service.CreatePayment(ctx, req())
	s.Require().NoError(err)
	s.Equal(first.ID, retried.ID)
}
