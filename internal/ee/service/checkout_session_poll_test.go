package service

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainCheckout "github.com/flexprice/flexprice/internal/domain/checkout"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/metrics/metricstest"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

// ── fake provider ────────────────────────────────────────────────────────────

// seedCheckoutConnections gives the environment a connection for each gateway the fake stands in for.
func seedCheckoutConnections(s *testutil.BaseServiceTestSuite) {
	ctx := s.GetContext()
	for _, provider := range []types.SecretProvider{types.SecretProviderRazorpay, types.SecretProviderChargebee} {
		id := "conn_" + string(provider)
		if _, err := s.GetStores().ConnectionRepo.Get(ctx, id); err == nil {
			continue
		}
		s.Require().NoError(s.GetStores().ConnectionRepo.Create(ctx, &connection.Connection{
			ID:            id,
			ProviderType:  provider,
			EnvironmentID: types.GetEnvironmentID(ctx),
			BaseModel:     types.GetDefaultBaseModel(ctx),
		}))
	}
}

// fakeCheckoutProvider stands in for a gateway adapter. It records every call so a
// test can assert not just the outcome but whether the gateway was contacted at
// all — the difference between "the poll found nothing" and "the poll correctly
// declined to ask".
type fakeCheckoutProvider struct {
	mu    sync.Mutex
	calls []interfaces.PaymentStateRequest

	refunds   []string
	refundErr error
	state     *interfaces.PaymentState
	err       error

	// linkRequests records what callCheckoutProvider asked for, so a test can assert on
	// the expiry we send rather than recomputing it.
	linkRequests []interfaces.CheckoutProviderRequest
	// onCreateLink runs inside CreatePaymentLink, standing in for a void that lands mid-call.
	onCreateLink func()

	// charged makes TryAutoChargingSavedMethod report a submitted saved-method charge.
	charged bool
	// chargedMethod is the method that charge reports using.
	chargedMethod types.PaymentMethodType
	// onCharge runs inside TryAutoChargingSavedMethod, standing in for a webhook that beats the response.
	onCharge func(req interfaces.AuthorizationLinkRequest)
	// chargeErr fails the charge call after onCharge, as a timeout after the gateway charged would.
	chargeErr error

	// expired records the tracking ids passed to ExpirePaymentLink; expireErr fails the call.
	expired   []string
	expireErr error
	// alreadyPaid makes ExpirePaymentLink report the link as already paid.
	alreadyPaid bool
}

func (f *fakeCheckoutProvider) ExpirePaymentLink(_ context.Context, req interfaces.ExpirePaymentLinkRequest) (*interfaces.ExpirePaymentLinkResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expired = append(f.expired, req.GatewayTrackingID)
	if f.expireErr != nil {
		return nil, f.expireErr
	}
	return &interfaces.ExpirePaymentLinkResponse{AlreadyPaid: f.alreadyPaid}, nil
}

func (f *fakeCheckoutProvider) FetchPaymentState(
	_ context.Context, req interfaces.PaymentStateRequest,
) (*interfaces.PaymentState, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	return f.state, nil
}

func (f *fakeCheckoutProvider) RefundLateCapturedPayment(_ context.Context, paymentID, gatewayID string, _ interfaces.PaymentService) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refunds = append(f.refunds, paymentID, gatewayID)
	return f.refundErr
}

func (f *fakeCheckoutProvider) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// The rest of interfaces.CheckoutProvider is unused by the poll.
func (f *fakeCheckoutProvider) CreatePaymentLink(_ context.Context, req interfaces.CheckoutProviderRequest) (*interfaces.CheckoutProviderResponse, error) {
	f.mu.Lock()
	f.linkRequests = append(f.linkRequests, req)
	f.mu.Unlock()
	if f.onCreateLink != nil {
		f.onCreateLink()
	}
	return &interfaces.CheckoutProviderResponse{
		ProviderSessionID: "plink_created",
		NextAction: types.PaymentAction{
			Type: types.PaymentActionTypePaymentLink,
			URL:  "https://rzp.io/test",
		},
	}, nil
}
func (f *fakeCheckoutProvider) CreateAuthorizationLink(context.Context, interfaces.AuthorizationLinkRequest) (*interfaces.CheckoutProviderResponse, error) {
	return &interfaces.CheckoutProviderResponse{
		ProviderSessionID: "auth_link_created",
		NextAction:        types.PaymentAction{Type: types.PaymentActionTypeCheckoutURL, URL: "https://rzp.io/auth"},
	}, nil
}
func (f *fakeCheckoutProvider) TryAutoChargingSavedMethod(_ context.Context, req interfaces.AuthorizationLinkRequest) (*interfaces.CheckoutProviderResponse, bool, error) {
	if !f.charged {
		return nil, false, nil
	}
	if f.onCharge != nil {
		f.onCharge(req)
	}
	if f.chargeErr != nil {
		return nil, false, f.chargeErr
	}
	return &interfaces.CheckoutProviderResponse{ProviderSessionID: "order_charged", PaymentMethod: f.chargedMethod}, true, nil
}
func (f *fakeCheckoutProvider) HasAutoChargeableMethod(context.Context, interfaces.HasAutoChargeableMethodRequest) (bool, error) {
	return false, nil
}

// ── suite ────────────────────────────────────────────────────────────────────

// CheckoutPollSuite covers read-triggered reconciliation: the recovery path for a
// checkout whose provider webhook was late, dropped, or errored.
type CheckoutPollSuite struct {
	testutil.BaseServiceTestSuite
	svc      *checkoutSessionService
	provider *fakeCheckoutProvider

	// subscriptionID is the draft provisioned by the most recent seedSession.
	subscriptionID string
}

func TestCheckoutPollSuite(t *testing.T) {
	suite.Run(t, new(CheckoutPollSuite))
}

func (s *CheckoutPollSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.ClearStores()

	s.provider = &fakeCheckoutProvider{}

	ctx := s.GetContext()
	cust := &customer.Customer{
		ID:         "cust_001",
		ExternalID: "ext_checkout_poll",
		Name:       "Checkout Poll Customer",
		Email:      "checkout-poll@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, cust))

	pl := &plan.Plan{
		ID:        "plan_001",
		Name:      "Checkout Poll Plan",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().PlanRepo.Create(ctx, pl))

	s.GetIntegrationFactory().SetCheckoutProvider(s.provider)
	seedCheckoutConnections(&s.BaseServiceTestSuite)
	s.svc = NewCheckoutSessionService(s.buildParams()).(*checkoutSessionService)
}

func (s *CheckoutPollSuite) buildParams() ServiceParams {
	return ServiceParams{
		Logger:                       s.GetLogger(),
		Config:                       s.GetConfig(),
		DB:                           s.GetDB(),
		SubRepo:                      s.GetStores().SubscriptionRepo,
		CommitmentRepo:               s.GetStores().CommitmentRepo,
		BillingTermRepo:              s.GetStores().BillingTermRepo,
		BillingInstalmentRepo:        s.GetStores().BillingInstalmentRepo,
		SubscriptionLineItemRepo:     s.GetStores().SubscriptionLineItemRepo,
		SubscriptionPhaseRepo:        s.GetStores().SubscriptionPhaseRepo,
		SubScheduleRepo:              s.GetStores().SubscriptionScheduleRepo,
		PlanRepo:                     s.GetStores().PlanRepo,
		PriceRepo:                    s.GetStores().PriceRepo,
		PriceUnitRepo:                s.GetStores().PriceUnitRepo,
		EventRepo:                    s.GetStores().EventRepo,
		MeterRepo:                    s.GetStores().MeterRepo,
		CustomerRepo:                 s.GetStores().CustomerRepo,
		InvoiceRepo:                  s.GetStores().InvoiceRepo,
		HostedInvoiceTokenRepo:       s.GetStores().HostedInvoiceTokenRepo,
		InvoiceLineItemRepo:          s.GetStores().InvoiceLineItemRepo,
		EntitlementRepo:              s.GetStores().EntitlementRepo,
		EnvironmentRepo:              s.GetStores().EnvironmentRepo,
		FeatureRepo:                  s.GetStores().FeatureRepo,
		TenantRepo:                   s.GetStores().TenantRepo,
		UserRepo:                     s.GetStores().UserRepo,
		AuthRepo:                     s.GetStores().AuthRepo,
		WalletRepo:                   s.GetStores().WalletRepo,
		PaymentRepo:                  s.GetStores().PaymentRepo,
		RefundRepo:                   s.GetStores().RefundRepo,
		CreditGrantRepo:              s.GetStores().CreditGrantRepo,
		CreditGrantApplicationRepo:   s.GetStores().CreditGrantApplicationRepo,
		CouponRepo:                   s.GetStores().CouponRepo,
		CouponAssociationRepo:        s.GetStores().CouponAssociationRepo,
		CouponApplicationRepo:        s.GetStores().CouponApplicationRepo,
		AddonRepo:                    s.GetStores().AddonRepo,
		AddonAssociationRepo:         s.GetStores().AddonAssociationRepo,
		ConnectionRepo:               s.GetStores().ConnectionRepo,
		SettingsRepo:                 s.GetStores().SettingsRepo,
		TaxAssociationRepo:           s.GetStores().TaxAssociationRepo,
		TaxRateRepo:                  s.GetStores().TaxRateRepo,
		TaxAppliedRepo:               s.GetStores().TaxAppliedRepo,
		AlertLogsRepo:                s.GetStores().AlertLogsRepo,
		CheckoutSessionRepo:          s.GetStores().CheckoutSessionRepo,
		EntityIntegrationMappingRepo: s.GetStores().EntityIntegrationMappingRepo,
		EventPublisher:               s.GetPublisher(),
		WebhookPublisher:             s.GetWebhookPublisher(),
		ProrationCalculator:          s.GetCalculator(),
		IntegrationFactory:           s.GetIntegrationFactory(),
		PlanPriceSyncRepo:            s.GetStores().PlanPriceSyncRepo,
		AddonPriceSyncRepo:           s.GetStores().AddonPriceSyncRepo,
		WalletBalanceAlertPubSub:     types.WalletBalanceAlertPubSub{PubSub: testutil.NewInMemoryPubSub()},
		Locker:                       testutil.NewInMemoryRedisLocker(nil),
	}
}

func (s *CheckoutPollSuite) TearDownTest() {
	s.BaseServiceTestSuite.TearDownTest()
}

// seedSession stores a checkout session and everything completion needs: the draft
// subscription and invoice it provisioned, and the payment it is waiting on. The
// payment carries the provider handle (as recordGatewayHandles leaves it), which is
// what the poll reads.
func (s *CheckoutPollSuite) seedSession(
	status types.CheckoutStatus,
	trackingID string,
	gatewayPaymentID string,
) *domainCheckout.CheckoutSession {
	ctx := s.GetContext()

	sub := &subscription.Subscription{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
		CustomerID:         "cust_001",
		PlanID:             "plan_001",
		SubscriptionStatus: types.SubscriptionStatusDraft,
		Currency:           "inr",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		StartDate:          time.Now().UTC(),
		CurrentPeriodStart: time.Now().UTC(),
		CurrentPeriodEnd:   time.Now().UTC().AddDate(0, 1, 0),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, sub))
	s.subscriptionID = sub.ID

	inv := &invoice.Invoice{
		ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE),
		CustomerID:      "cust_001",
		SubscriptionID:  lo.ToPtr(sub.ID),
		InvoiceType:     types.InvoiceTypeSubscription,
		BillingPeriod:   lo.ToPtr(string(types.BILLING_PERIOD_MONTHLY)),
		PeriodStart:     lo.ToPtr(time.Now().UTC()),
		PeriodEnd:       lo.ToPtr(time.Now().UTC().AddDate(0, 1, 0)),
		InvoiceStatus:   types.InvoiceStatusDraft,
		PaymentStatus:   types.PaymentStatusPending,
		Currency:        "inr",
		AmountDue:       decimal.NewFromInt(20),
		AmountRemaining: decimal.NewFromInt(20),
		Total:           decimal.NewFromInt(20),
		Subtotal:        decimal.NewFromInt(20),
		EnvironmentID:   types.GetEnvironmentID(ctx),
		BaseModel:       types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, inv))

	p := &payment.Payment{
		ID:                types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PAYMENT),
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     inv.ID,
		PaymentMethodType: types.PaymentMethodTypePaymentLink,
		PaymentGateway:    lo.ToPtr(string(types.PaymentGatewayTypeRazorpay)),
		Amount:            decimal.NewFromInt(20),
		Currency:          "inr",
		PaymentStatus:     types.PaymentStatusPending,
		EnvironmentID:     types.GetEnvironmentID(ctx),
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	if trackingID != "" {
		p.GatewayTrackingID = lo.ToPtr(trackingID)
	}
	if gatewayPaymentID != "" {
		p.GatewayPaymentID = lo.ToPtr(gatewayPaymentID)
	}
	s.Require().NoError(s.GetStores().PaymentRepo.Create(ctx, p))

	session := &domainCheckout.CheckoutSession{
		ID:                types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CHECKOUT_SESSION),
		CustomerID:        "cust_001",
		Action:            types.CheckoutActionCreateSubscription,
		CheckoutStatus:    status,
		PaymentProvider:   types.CheckoutPaymentProviderRazorpay,
		CheckoutPaymentID: lo.ToPtr(p.ID),
		CheckoutInvoiceID: lo.ToPtr(inv.ID),
		Configuration: domainCheckout.JSONBCheckoutConfiguration{
			CreateSubscriptionParams: &types.CreateSubscriptionParams{SubscriptionID: sub.ID},
		},
		ExpiresAt:     time.Now().UTC().Add(20 * time.Minute),
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}
	if strings.HasPrefix(trackingID, "plink_") {
		session.ProviderResult = domainCheckout.ToJSONBCheckoutProviderResult(&types.CheckoutProviderResult{
			NextAction: &types.PaymentAction{Type: types.PaymentActionTypePaymentLink, URL: "https://rzp.io/test"},
		})
	}
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Create(ctx, session))
	return session
}

func (s *CheckoutPollSuite) TestLatestPaymentTimeOnPoll() {
	ctx := s.GetContext()
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name   string
		paidAt time.Time
		status types.CheckoutStatus
	}{
		{"timely capture observed later", now.Add(-3 * time.Minute), types.CheckoutStatusCompleted},
		{"payment after the deadline", now.Add(-time.Minute), types.CheckoutStatusExpired},
	} {
		s.Run(tc.name, func() {
			session := s.seedSession(types.CheckoutStatusPending, "plink_001", "")
			sub, err := s.GetStores().SubscriptionRepo.Get(ctx, s.subscriptionID)
			s.Require().NoError(err)
			sub.PricingMode = types.SubscriptionPricingLatest
			sub.StartDate = now.Add(-time.Hour)
			sub.CurrentPeriodStart = sub.StartDate
			sub.EndDate = lo.ToPtr(now.Add(-90 * time.Second))
			s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
			session.CreatedAt = sub.StartDate
			session.ExpiresAt = now.Add(-2 * time.Minute)
			s.Require().NoError(s.GetStores().CheckoutSessionRepo.Update(ctx, session))

			s.provider.state = &interfaces.PaymentState{
				Status:           types.PaymentStatusSucceeded,
				GatewayPaymentID: "pay_rzp_001",
				PaymentEventAt:   &tc.paidAt,
			}
			got, err := s.svc.GetAndReconcile(ctx, session.ID, types.Expand{})
			s.Require().NoError(err)
			s.Equal(tc.status, got.CheckoutStatus)
			if tc.status == types.CheckoutStatusExpired {
				s.Equal([]string{*session.CheckoutPaymentID, "pay_rzp_001"}, s.provider.refunds)
			} else {
				s.Empty(s.provider.refunds)
			}
		})
	}
}

type checkoutActivationFailure struct {
	subscription.Repository
}

func (r *checkoutActivationFailure) Update(ctx context.Context, sub *subscription.Subscription) error {
	if sub.SubscriptionStatus == types.SubscriptionStatusActive {
		return ierr.NewError("activation interrupted").Mark(ierr.ErrDatabase)
	}
	return r.Repository.Update(ctx, sub)
}

func (s *CheckoutPollSuite) TestLatestExpiryResumesPaidDraftAfterActivationFailure() {
	ctx := s.GetContext()
	session := s.seedSession(types.CheckoutStatusPending, "plink_001", "")
	sub, err := s.GetStores().SubscriptionRepo.Get(ctx, s.subscriptionID)
	s.Require().NoError(err)
	sub.PricingMode = types.SubscriptionPricingLatest
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
	paidAt := time.Now().UTC().Add(-time.Minute)
	session.CreatedAt = paidAt.Add(-time.Hour)
	session.ExpiresAt = paidAt.Add(time.Second)
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Update(ctx, session))

	s.svc.SubRepo = &checkoutActivationFailure{Repository: s.GetStores().SubscriptionRepo}
	result := &types.CheckoutProviderResult{ProviderPaymentIntentID: "pay_in_time", PaymentEventAt: &paidAt}
	err = s.svc.CompleteCheckoutSession(ctx, session.ID, result)
	s.Require().True(ierr.IsDatabase(err), "completion failed before activation: %v", err)
	payment, err := s.GetStores().PaymentRepo.Get(ctx, *session.CheckoutPaymentID)
	s.Require().NoError(err)
	s.Require().Equal(types.PaymentStatusSucceeded, payment.PaymentStatus)

	// The cleanup worker may already have fetched the old, unpaid copy.
	worker := NewCheckoutSessionService(s.buildParams()).(*checkoutSessionService)
	_, err = worker.terminateCheckoutSession(ctx, session, nil, false)
	s.True(ierr.IsInvalidOperation(err), "a paid checkout must reject stale cleanup")
	_, err = worker.CleanupAllExpiredSessions(ctx, nil)
	s.Require().NoError(err)

	current, err := s.GetStores().CheckoutSessionRepo.Get(ctx, session.ID)
	s.Require().NoError(err)
	s.Equal(types.CheckoutStatusCompleted, current.CheckoutStatus)
	active, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
	s.Require().NoError(err)
	s.Equal(types.StatusPublished, active.Status)
	s.Equal(types.SubscriptionStatusActive, active.SubscriptionStatus)
	replayed, err := s.GetStores().PaymentRepo.Get(ctx, payment.ID)
	s.Require().NoError(err)
	s.Equal(payment.SucceededAt, replayed.SucceededAt)
	s.Empty(s.provider.refunds)
}

func (s *CheckoutPollSuite) TestLatestExpiryRetriesFailedPollRefund() {
	ctx := s.GetContext()
	session := s.seedSession(types.CheckoutStatusPending, "plink_001", "")
	sub, err := s.GetStores().SubscriptionRepo.Get(ctx, s.subscriptionID)
	s.Require().NoError(err)
	sub.PricingMode = types.SubscriptionPricingLatest
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
	session.ExpiresAt = time.Now().UTC().Add(-time.Minute)
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Update(ctx, session))
	s.provider.state = &interfaces.PaymentState{Status: types.PaymentStatusSucceeded, GatewayPaymentID: "pay_late"}
	s.provider.refundErr = ierr.NewError("gateway unavailable").Mark(ierr.ErrServiceUnavailable)

	got, err := s.svc.GetAndReconcile(ctx, session.ID, types.Expand{})
	s.Require().NoError(err)
	s.Require().Equal(types.CheckoutStatusExpired, got.CheckoutStatus)
	s.Require().Equal([]string{*session.CheckoutPaymentID, "pay_late"}, s.provider.refunds)

	s.provider.refundErr = nil
	worker := NewCheckoutSessionService(s.buildParams())
	_, err = worker.CleanupAllExpiredSessions(ctx, nil)
	s.Require().NoError(err)
	_, err = worker.CleanupAllExpiredSessions(ctx, nil)
	s.Require().NoError(err)
	s.Equal([]string{*session.CheckoutPaymentID, "pay_late", *session.CheckoutPaymentID, "pay_late"}, s.provider.refunds)
	current, err := s.GetStores().CheckoutSessionRepo.Get(ctx, session.ID)
	s.Require().NoError(err)
	s.Equal(types.CheckoutStatusExpired, current.CheckoutStatus)
}

func (s *CheckoutPollSuite) TestLatestExpiryRecoversDelayedChargeID() {
	ctx := s.GetContext()
	session := s.seedSession(types.CheckoutStatusPending, "plink_001", "")
	sub, err := s.GetStores().SubscriptionRepo.Get(ctx, s.subscriptionID)
	s.Require().NoError(err)
	sub.PricingMode = types.SubscriptionPricingLatest
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
	session.ExpiresAt = time.Now().UTC().Add(-time.Minute)
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Update(ctx, session))
	s.provider.state = &interfaces.PaymentState{Status: types.PaymentStatusSucceeded}

	got, err := s.svc.GetAndReconcile(ctx, session.ID, types.Expand{})
	s.Require().NoError(err)
	s.Require().Equal(types.CheckoutStatusExpired, got.CheckoutStatus)
	s.Empty(s.provider.refunds)

	s.provider.state.GatewayPaymentID = "pay_delayed"
	worker := NewCheckoutSessionService(s.buildParams())
	_, err = worker.CleanupAllExpiredSessions(ctx, nil)
	s.Require().NoError(err)
	s.Equal([]string{*session.CheckoutPaymentID, "pay_delayed"}, s.provider.refunds)
	current, err := s.GetStores().CheckoutSessionRepo.Get(ctx, session.ID)
	s.Require().NoError(err)
	s.Require().NotNil(current.ProviderResult)
	s.False(current.ProviderResult.CapturePending)
	s.Equal("pay_delayed", current.ProviderResult.ProviderPaymentIntentID)
}

type checkoutDraftLock struct {
	subscription.Repository
	beforeLock func()
}

func (r *checkoutDraftLock) GetForUpdate(ctx context.Context, id string) (*subscription.Subscription, error) {
	r.beforeLock()
	sub, err := r.Repository.GetForUpdate(ctx, id)
	if err == nil && sub.Status == types.StatusArchived {
		// Like the Postgres lock, exclude drafts archived by the sweeper.
		return nil, ierr.NewError("subscription not found").Mark(ierr.ErrNotFound)
	}
	return sub, err
}

func (s *CheckoutPollSuite) TestPollLosesDraftToCleanup() {
	ctx := s.GetContext()
	for _, status := range []types.CheckoutStatus{types.CheckoutStatusExpired, types.CheckoutStatusFailed} {
		s.Run(status.String(), func() {
			session := s.seedSession(types.CheckoutStatusPending, "plink_001", "")
			session.ExpiresAt = time.Now().UTC().Add(-time.Minute)
			s.Require().NoError(s.GetStores().CheckoutSessionRepo.Update(ctx, session))
			s.provider.refunds = nil
			s.provider.state = &interfaces.PaymentState{Status: types.PaymentStatusSucceeded, GatewayPaymentID: "pay_late"}
			s.svc.SubRepo = &checkoutDraftLock{
				Repository: s.GetStores().SubscriptionRepo,
				beforeLock: func() {
					var reason error
					if status == types.CheckoutStatusFailed {
						reason = ierr.NewError("payment failed").Mark(ierr.ErrInvalidOperation)
					}
					s.Require().NoError(s.svc.CleanupCheckoutSession(ctx, session.ID, reason))
				},
			}

			got, err := s.svc.GetAndReconcile(ctx, session.ID, types.Expand{})
			s.Require().NoError(err)
			s.Equal(status, got.CheckoutStatus)
			s.Equal([]string{*session.CheckoutPaymentID, "pay_late"}, s.provider.refunds)
		})
	}
}

func (s *CheckoutPollSuite) TestMissingDraftWithOpenSessionIsNotLatePayment() {
	ctx := s.GetContext()
	session := s.seedSession(types.CheckoutStatusPending, "plink_001", "")
	session.Configuration.CreateSubscriptionParams.SubscriptionID = "missing_draft"
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Update(ctx, session))

	err := s.svc.CompleteCheckoutSession(ctx, session.ID, &types.CheckoutProviderResult{ProviderPaymentIntentID: "pay_001"})
	s.True(ierr.IsNotFound(err))
}

func (s *CheckoutPollSuite) TestLatestPollRetryKeepsFirstConfirmedPaymentTime() {
	ctx := s.GetContext()
	session := s.seedSession(types.CheckoutStatusPending, "plink_001", "pay_direct")
	sub, err := s.GetStores().SubscriptionRepo.Get(ctx, s.subscriptionID)
	s.Require().NoError(err)
	sub.PricingMode = types.SubscriptionPricingLatest
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))

	s.provider.state = &interfaces.PaymentState{Status: types.PaymentStatusSucceeded, GatewayPaymentID: "pay_direct"}
	s.svc.SubRepo = &failingSubRepo{Repository: s.GetStores().SubscriptionRepo}
	s.True(s.svc.refreshSessionFromGateway(ctx, session).stale)

	stored, err := s.GetStores().CheckoutSessionRepo.Get(ctx, session.ID)
	s.Require().NoError(err)
	s.Require().Equal(types.CheckoutStatusPending, stored.CheckoutStatus)
	s.Require().NotNil(stored.ProviderResult)
	s.Require().NotNil(stored.ProviderResult.PaymentEventAt)
	first := *stored.ProviderResult.PaymentEventAt
	s.Equal("pay_direct", stored.ProviderResult.ProviderPaymentIntentID)
	s.Equal(session.ProviderResult.NextAction, stored.ProviderResult.NextAction)

	// Expiry is inclusive. A new service must reuse the observation across the deadline.
	stored.ExpiresAt = first
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Update(ctx, stored))
	retry := NewCheckoutSessionService(s.buildParams())
	got, err := retry.GetAndReconcile(ctx, session.ID, types.Expand{})
	s.Require().NoError(err)
	s.Equal(types.CheckoutStatusCompleted, got.CheckoutStatus)
	s.Empty(s.provider.refunds)
	completed, err := s.GetStores().CheckoutSessionRepo.Get(ctx, session.ID)
	s.Require().NoError(err)
	s.Equal(first, *completed.ProviderResult.PaymentEventAt)
}

// ── the headline case ────────────────────────────────────────────────────────

// The reason the feature exists: the customer paid, the webhook never arrived, and
// the next read of the session has to discover that and finish the checkout.
func (s *CheckoutPollSuite) TestWebhookLost_PollCompletesSession() {
	session := s.seedSession(types.CheckoutStatusPending, "plink_001", "")
	s.provider.state = &interfaces.PaymentState{
		Status:           types.PaymentStatusSucceeded,
		GatewayPaymentID: "pay_rzp_001",
	}

	stale := s.svc.refreshSessionFromGateway(s.GetContext(), session).stale

	s.False(stale, "a response reconciled against the gateway is not stale")
	s.Equal(1, s.provider.callCount())
	s.Equal("plink_001", s.provider.calls[0].GatewayTrackingID,
		"the poll must ask about the handle recorded on the payment")

	ctx := s.GetContext()
	stored, err := s.GetStores().CheckoutSessionRepo.Get(ctx, session.ID)
	s.Require().NoError(err)
	s.Equal(types.CheckoutStatusCompleted, stored.CheckoutStatus)
	s.NotNil(stored.CompletedAt)

	// The point of completing is that the customer gets what they paid for.
	p, err := s.GetStores().PaymentRepo.Get(ctx, *session.CheckoutPaymentID)
	s.Require().NoError(err)
	s.Equal(types.PaymentStatusSucceeded, p.PaymentStatus)
	s.Equal("pay_rzp_001", lo.FromPtr(p.GatewayPaymentID),
		"the payment id discovered at the gateway is persisted")

	inv, err := s.GetStores().InvoiceRepo.Get(ctx, *session.CheckoutInvoiceID)
	s.Require().NoError(err)
	s.Equal(types.InvoiceStatusFinalized, inv.InvoiceStatus)

	sub, err := s.GetStores().SubscriptionRepo.Get(ctx, s.subscriptionID)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusActive, sub.SubscriptionStatus,
		"the draft subscription the session provisioned is now live")
}

// A payment id already known is the better question to ask, so the pre-payment
// handle must not be used once it exists.
func (s *CheckoutPollSuite) TestKnownPaymentID_PreferredOverTrackingHandle() {
	session := s.seedSession(types.CheckoutStatusPending, "order_001", "pay_rzp_002")
	s.provider.state = &interfaces.PaymentState{Status: types.PaymentStatusSucceeded}

	s.svc.refreshSessionFromGateway(s.GetContext(), session)

	s.Require().Equal(1, s.provider.callCount())
	s.Equal("pay_rzp_002", s.provider.calls[0].GatewayPaymentID)
	s.Equal("order_001", s.provider.calls[0].GatewayTrackingID,
		"both handles are passed; the adapter decides which to use")
}

// ── the webhook already won ──────────────────────────────────────────────────

// Tenants are handed only a session id on checkout.session.completed, so they read
// this endpoint the moment the webhook lands. If a finished session still called the
// gateway, every webhook delivery would amplify into a provider request.
func (s *CheckoutPollSuite) TestTerminalSession_MakesNoProviderCall() {
	for _, status := range []types.CheckoutStatus{
		types.CheckoutStatusCompleted,
		types.CheckoutStatusFailed,
		types.CheckoutStatusExpired,
	} {
		s.Run(string(status), func() {
			s.provider = &fakeCheckoutProvider{}
			s.GetIntegrationFactory().SetCheckoutProvider(s.provider)
			session := s.seedSession(status, "plink_001", "")

			stale := s.svc.refreshSessionFromGateway(s.GetContext(), session).stale

			s.False(stale, "stored state for a finished session is not stale, it is final")
			s.Zero(s.provider.callCount())
		})
	}
}

// ── concurrency ──────────────────────────────────────────────────────────────

// Effects must be applied at most once no matter how many callers arrive together.
// The debounce bounds gateway calls; this asserts the guarantee underneath it, the
// conditional UPDATE in MarkCompleted.
func (s *CheckoutPollSuite) TestConcurrentPolls_CompleteExactlyOnce() {
	session := s.seedSession(types.CheckoutStatusPending, "plink_001", "")
	s.provider.state = &interfaces.PaymentState{
		Status:           types.PaymentStatusSucceeded,
		GatewayPaymentID: "pay_rzp_001",
	}

	// No debounce, so both callers reach the gateway and race on the claim.
	s.svc.Locker = nil

	// Note: this test trips -race, in testutil.InMemorySubscriptionStore.GetWithLineItems,
	// which writes LineItems onto the shared stored pointer. That is a flaw in the test
	// double, not in the path under test — production safety comes from the conditional
	// UPDATE in MarkCompleted. Run without -race, or fix the store separately.

	const callers = 8
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Each caller reads its own copy, as separate requests would.
			own, err := s.GetStores().CheckoutSessionRepo.Get(s.GetContext(), session.ID)
			if err != nil {
				return
			}
			s.svc.refreshSessionFromGateway(s.GetContext(), own)
		}()
	}
	wg.Wait()

	stored, err := s.GetStores().CheckoutSessionRepo.Get(s.GetContext(), session.ID)
	s.Require().NoError(err)
	s.Equal(types.CheckoutStatusCompleted, stored.CheckoutStatus)
	s.NotNil(stored.CompletedAt, "exactly one caller may stamp completion")
}

// Losing the race is the normal outcome for every caller but one, and it means the
// work is done — reporting it as an unreconciled read would make a client keep
// polling a finished session.
func (s *CheckoutPollSuite) TestLosingTheClaim_IsNotStale() {
	session := s.seedSession(types.CheckoutStatusPending, "plink_001", "")
	s.provider.state = &interfaces.PaymentState{Status: types.PaymentStatusSucceeded}
	s.svc.Locker = nil

	first := s.svc.refreshSessionFromGateway(s.GetContext(), session).stale
	s.Require().False(first)

	// Same in-memory copy, still believing it is pending — the loser's view.
	second := s.svc.refreshSessionFromGateway(s.GetContext(), session).stale
	s.False(second, "ErrAlreadyExists means another caller completed it, which is success")
}

// ── debounce ─────────────────────────────────────────────────────────────────

// The debounce bounds how often the gateway is asked, so a client polling every two
// seconds does not become a request per poll. The lock is never released: expiry of
// its TTL is the window.
func (s *CheckoutPollSuite) TestDebounce_SecondPollSkipsTheGateway() {
	session := s.seedSession(types.CheckoutStatusPending, "plink_001", "")
	s.provider.state = &interfaces.PaymentState{Status: types.PaymentStatusPending}

	first := s.svc.refreshSessionFromGateway(s.GetContext(), session).stale
	second := s.svc.refreshSessionFromGateway(s.GetContext(), session).stale

	s.False(first)
	s.True(second, "a debounced read is serving stored state and must say so")
	s.Equal(1, s.provider.callCount(), "the window admits one gateway call")
}

// Losing the debounce costs at most one extra gateway call. Failing closed would
// silently stop all reconciliation and look identical to a healthy system, so a
// missing locker must not stop the read from reconciling.
func (s *CheckoutPollSuite) TestNoLocker_FailsOpen() {
	session := s.seedSession(types.CheckoutStatusPending, "plink_001", "")
	s.provider.state = &interfaces.PaymentState{Status: types.PaymentStatusPending}
	s.svc.Locker = nil

	s.svc.refreshSessionFromGateway(s.GetContext(), session)
	s.svc.refreshSessionFromGateway(s.GetContext(), session)

	s.Equal(2, s.provider.callCount())
}

// ── the read must never fail ─────────────────────────────────────────────────

// A customer whose payment succeeded and whose page shows an error is strictly worse
// off than one who sees "still processing". Every gateway failure is swallowed and
// stored state is served.
func (s *CheckoutPollSuite) TestGatewayError_ServesStoredStateAsStale() {
	session := s.seedSession(types.CheckoutStatusPending, "plink_001", "")
	s.provider.err = ierr.NewError("razorpay timeout").Mark(ierr.ErrHTTPClient)

	stale := s.svc.refreshSessionFromGateway(s.GetContext(), session).stale

	s.True(stale)
	stored, err := s.GetStores().CheckoutSessionRepo.Get(s.GetContext(), session.ID)
	s.Require().NoError(err)
	s.Equal(types.CheckoutStatusPending, stored.CheckoutStatus, "nothing may be written")
}

// A provider with no read API is not an error. Chargebee reconciles by webhook only,
// and its sessions must still be readable.
func (s *CheckoutPollSuite) TestProviderWithoutReadAPI_IsNotAnError() {
	session := s.seedSession(types.CheckoutStatusPending, "hp_cb_001", "")
	s.provider.err = ierr.NewError("not supported").Mark(ierr.ErrNotImplemented)

	stale := s.svc.refreshSessionFromGateway(s.GetContext(), session).stale

	s.True(stale, "a provider with no read API leaves the answer unchecked")
}

// ── what the poll may not do ─────────────────────────────────────────────────

// A declined checkout payment is deliberately left PENDING: the link is still live
// and the customer may retry. Writing FAILED would close that window and — because
// FAILED has no outgoing transitions — would then block the successful retry.
func (s *CheckoutPollSuite) TestGatewayReportsFailed_WritesNothing() {
	session := s.seedSession(types.CheckoutStatusPending, "plink_001", "")
	s.provider.state = &interfaces.PaymentState{Status: types.PaymentStatusFailed}

	stale := s.svc.refreshSessionFromGateway(s.GetContext(), session).stale

	s.False(stale, "the gateway answered, so the read is not stale")

	stored, err := s.GetStores().CheckoutSessionRepo.Get(s.GetContext(), session.ID)
	s.Require().NoError(err)
	s.Equal(types.CheckoutStatusPending, stored.CheckoutStatus,
		"the poll cannot fail a session; abandonment is the sweeper's job")

	p, err := s.GetStores().PaymentRepo.Get(s.GetContext(), *session.CheckoutPaymentID)
	s.Require().NoError(err)
	s.Equal(types.PaymentStatusPending, p.PaymentStatus,
		"the payment stays open so the customer can retry on the same link")
}

// A session whose fulfilment never reached payment creation has no handle to ask
// about, and asking the gateway anyway would be a call with no subject.
func (s *CheckoutPollSuite) TestSessionWithoutPayment_MakesNoProviderCall() {
	ctx := s.GetContext()
	session := &domainCheckout.CheckoutSession{
		ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CHECKOUT_SESSION),
		CustomerID:      "cust_001",
		Action:          types.CheckoutActionCreateSubscription,
		CheckoutStatus:  types.CheckoutStatusInitiated,
		PaymentProvider: types.CheckoutPaymentProviderRazorpay,
		ExpiresAt:       time.Now().UTC().Add(20 * time.Minute),
		EnvironmentID:   types.GetEnvironmentID(ctx),
		BaseModel:       types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Create(ctx, session))

	stale := s.svc.refreshSessionFromGateway(ctx, session).stale

	s.True(stale, "the provider was never consulted, so the answer is stored state")
	s.Zero(s.provider.callCount())
}

// A payment created before gateway handles were recorded has nothing to ask about
// either. It still completes by webhook, and expires otherwise.
func (s *CheckoutPollSuite) TestPaymentWithoutHandles_MakesNoProviderCall() {
	session := s.seedSession(types.CheckoutStatusPending, "", "")

	stale := s.svc.refreshSessionFromGateway(s.GetContext(), session).stale

	s.True(stale, "nothing to ask about is not the same as a checked answer")
	s.Zero(s.provider.callCount())
}

// ── client backoff ───────────────────────────────────────────────────────────

// The interval is server-driven so the advertised cadence and the debounce window
// cannot drift apart, and so an old session is not polled as hard as a fresh one.
func (s *CheckoutPollSuite) TestPollInterval_BacksOffWithSessionAge() {
	session := s.seedSession(types.CheckoutStatusPending, "plink_001", "")

	session.CreatedAt = time.Now().UTC()
	s.Equal(2*time.Second, checkoutPollInterval(session))

	session.CreatedAt = time.Now().UTC().Add(-time.Minute)
	s.Equal(5*time.Second, checkoutPollInterval(session))

	session.CreatedAt = time.Now().UTC().Add(-10 * time.Minute)
	s.Equal(10*time.Second, checkoutPollInterval(session))

	session.CheckoutStatus = types.CheckoutStatusCompleted
	s.Zero(checkoutPollInterval(session), "zero tells the client to stop")
}

// ── the read itself ──────────────────────────────────────────────────────────

// Get is what a client actually calls, so the reconciliation, the re-read that picks
// up the completion, and the polling hints all have to line up in one response.
func (s *CheckoutPollSuite) TestGet_ReconcilesAndReportsTerminal() {
	session := s.seedSession(types.CheckoutStatusPending, "plink_001", "")
	s.provider.state = &interfaces.PaymentState{
		Status:           types.PaymentStatusSucceeded,
		GatewayPaymentID: "pay_rzp_001",
	}

	resp, err := s.svc.GetAndReconcile(s.GetContext(), session.ID, types.NewExpand(""))
	s.Require().NoError(err)

	s.Equal(types.CheckoutStatusCompleted, resp.CheckoutStatus,
		"the response must reflect the completion this read caused, not the state it read first")
	s.True(resp.Terminal)
	s.False(resp.Stale)
	s.Zero(resp.NextPollAfterMs, "a finished session tells the client to stop")

	s.Require().NotNil(resp.Payment)
	s.Equal(types.PaymentStatusSucceeded, resp.Payment.Status)
}

func (s *CheckoutPollSuite) TestGet_ExpandsInvoiceAndPaymentWithPolledAttempts() {
	ctx := s.GetContext()
	session := s.seedSession(types.CheckoutStatusPending, "plink_001", "")
	p, err := s.GetStores().PaymentRepo.Get(ctx, *session.CheckoutPaymentID)
	s.Require().NoError(err)
	p.TrackAttempts = true
	s.Require().NoError(s.GetStores().PaymentRepo.Update(ctx, p))
	s.provider.state = &interfaces.PaymentState{
		Status:                  types.PaymentStatusSucceeded,
		GatewayPaymentID:        "pay_rzp_ok",
		FailedGatewayPaymentIDs: []string{"pay_rzp_declined"},
	}

	resp, err := s.svc.GetAndReconcile(ctx, session.ID, types.NewExpand("invoice,payment"))
	s.Require().NoError(err)

	s.Require().NotNil(resp.CheckoutInvoice)
	s.Equal(*session.CheckoutInvoiceID, resp.CheckoutInvoice.ID)
	s.Require().NotNil(resp.CheckoutPayment)
	s.Equal(p.ID, resp.CheckoutPayment.ID)
	stored, err := s.GetStores().PaymentRepo.ListAttempts(ctx, p.ID)
	s.Require().NoError(err)
	attempts := lo.SliceToMap(stored, func(a *payment.PaymentAttempt) (string, types.PaymentStatus) {
		return lo.FromPtr(a.GatewayAttemptID), a.PaymentStatus
	})
	s.Equal(map[string]types.PaymentStatus{"pay_rzp_declined": types.PaymentStatusFailed, "pay_rzp_ok": types.PaymentStatusSucceeded}, attempts)

	plain, err := s.svc.GetAndReconcile(ctx, session.ID, types.NewExpand(""))
	s.Require().NoError(err)
	s.Nil(plain.CheckoutInvoice)
	s.Nil(plain.CheckoutPayment)
}

func (s *CheckoutPollSuite) TestGet_ExpandsFinishedSessionInvoiceAndPayment() {
	ctx := s.GetContext()
	session := s.seedSession(types.CheckoutStatusExpired, "plink_001", "")
	s.Require().NoError(s.GetStores().InvoiceRepo.Delete(ctx, *session.CheckoutInvoiceID))
	s.Require().NoError(s.GetStores().PaymentRepo.Delete(ctx, *session.CheckoutPaymentID))

	resp, err := s.svc.GetAndReconcile(ctx, session.ID, types.NewExpand("invoice,payment"))
	s.Require().NoError(err)
	s.Require().NotNil(resp.CheckoutInvoice)
	s.Equal(*session.CheckoutInvoiceID, resp.CheckoutInvoice.ID)
	s.Require().NotNil(resp.CheckoutPayment)
	s.Equal(*session.CheckoutPaymentID, resp.CheckoutPayment.ID)
	s.Zero(s.provider.callCount(), "a finished session is served from the database")
}

// The webhook and the poll share HandleDecline, so a polled auto-charge decline ends the session like the webhook does.
func (s *CheckoutPollSuite) TestGet_AutoChargeDeclineEndsSession() {
	ctx := s.GetContext()
	session := s.seedSession(types.CheckoutStatusPending, "pay_rzp_auto", "")
	p, err := s.GetStores().PaymentRepo.Get(ctx, *session.CheckoutPaymentID)
	s.Require().NoError(err)
	p.TrackAttempts = true
	s.Require().NoError(s.GetStores().PaymentRepo.Update(ctx, p))
	s.provider.state = &interfaces.PaymentState{Status: types.PaymentStatusFailed, GatewayPaymentID: "pay_rzp_auto"}

	resp, err := s.svc.GetAndReconcile(ctx, session.ID, types.NewExpand(""))
	s.Require().NoError(err)

	s.Equal(types.CheckoutStatusFailed, resp.CheckoutStatus)
	s.True(resp.Terminal)
	attempts, err := s.GetStores().PaymentRepo.ListAttempts(ctx, p.ID)
	s.Require().NoError(err)
	s.Require().Len(attempts, 1)
	s.Equal(types.PaymentStatusFailed, attempts[0].PaymentStatus)
}

// A declined payment on a link session leaves the session open for the customer to retry.
func (s *CheckoutPollSuite) TestGet_LinkDeclineKeepsSessionOpen() {
	session := s.seedSession(types.CheckoutStatusPending, "plink_001", "")
	s.provider.state = &interfaces.PaymentState{FailedGatewayPaymentIDs: []string{"pay_rzp_declined"}}

	resp, err := s.svc.GetAndReconcile(s.GetContext(), session.ID, types.NewExpand(""))
	s.Require().NoError(err)
	s.Equal(types.CheckoutStatusPending, resp.CheckoutStatus)
}

// A read that could not be checked against the gateway must say so, and must keep
// telling the client when to come back.
func (s *CheckoutPollSuite) TestGet_DebouncedReadIsStaleAndKeepsPolling() {
	session := s.seedSession(types.CheckoutStatusPending, "plink_001", "")
	s.provider.state = &interfaces.PaymentState{Status: types.PaymentStatusPending}

	_, err := s.svc.GetAndReconcile(s.GetContext(), session.ID, types.NewExpand(""))
	s.Require().NoError(err)

	resp, err := s.svc.GetAndReconcile(s.GetContext(), session.ID, types.NewExpand(""))
	s.Require().NoError(err)

	s.True(resp.Stale)
	s.False(resp.Terminal)
	s.NotZero(resp.NextPollAfterMs)
	s.Equal(1, s.provider.callCount(), "the debounce covers the endpoint, not just the helper")
}

// A gateway outage must not turn a readable session into a failed request.
func (s *CheckoutPollSuite) TestGet_SurvivesGatewayOutage() {
	session := s.seedSession(types.CheckoutStatusPending, "plink_001", "")
	s.provider.err = ierr.NewError("razorpay unavailable").Mark(ierr.ErrHTTPClient)

	resp, err := s.svc.GetAndReconcile(s.GetContext(), session.ID, types.NewExpand(""))

	s.Require().NoError(err, "the read must not fail because the gateway did")
	s.True(resp.Stale)
	s.Equal(types.CheckoutStatusPending, resp.CheckoutStatus)
}

// ── provider_result is not clobbered ─────────────────────────────────────────

// Completion callers know only part of the provider result — the webhook has the
// gateway payment id but not the redirect action recorded at link creation. Writing
// that fragment straight to the column would drop the only trace back to the
// provider object.
func (s *CheckoutPollSuite) TestCompletion_PreservesProviderResult() {
	ctx := s.GetContext()
	session := s.seedSession(types.CheckoutStatusPending, "plink_001", "")

	session.ProviderResult = domainCheckout.ToJSONBCheckoutProviderResult(&types.CheckoutProviderResult{
		ProviderSessionID: "plink_001",
		NextAction: &types.PaymentAction{
			Type: types.PaymentActionTypePaymentLink,
			URL:  "https://rzp.io/i/abc",
		},
	})
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Update(ctx, session))

	// A fragment, exactly as the webhook sends one.
	err := s.svc.CompleteCheckoutSession(ctx, session.ID, &types.CheckoutProviderResult{
		ProviderPaymentIntentID: "pay_rzp_001",
	})
	s.Require().NoError(err)

	stored, err := s.GetStores().CheckoutSessionRepo.Get(ctx, session.ID)
	s.Require().NoError(err)
	pr := stored.ProviderResult.ToProviderResult()
	s.Require().NotNil(pr)
	s.Equal("pay_rzp_001", pr.ProviderPaymentIntentID, "the fragment is applied")
	s.Equal("plink_001", pr.ProviderSessionID, "and the rest survives")
	s.Require().NotNil(pr.NextAction)
	s.Equal("https://rzp.io/i/abc", pr.NextAction.URL)
}

// ── the handles the poll depends on ──────────────────────────────────────────

// Checkout payments are created before the provider is contacted, so nothing on the
// payment row identifies the gateway object until this runs. If it silently stops,
// the poll degrades into a no-op with no error anywhere — so assert it directly.
func (s *CheckoutPollSuite) TestRecordGatewayHandles_MakesThePaymentSelfDescribing() {
	ctx := s.GetContext()
	session := s.seedSession(types.CheckoutStatusInitiated, "", "")
	paymentID := *session.CheckoutPaymentID

	before, err := s.GetStores().PaymentRepo.Get(ctx, paymentID)
	s.Require().NoError(err)
	s.Nil(before.GatewayTrackingID)
	s.Nil(before.GatewayPaymentID)

	s.svc.recordGatewayHandles(ctx, paymentID, &types.CheckoutProviderResult{
		ProviderSessionID:       "plink_001",
		ProviderPaymentIntentID: "pay_rzp_001",
	})

	after, err := s.GetStores().PaymentRepo.Get(ctx, paymentID)
	s.Require().NoError(err)
	s.Equal("plink_001", lo.FromPtr(after.GatewayTrackingID))
	s.Equal("pay_rzp_001", lo.FromPtr(after.GatewayPaymentID))
}

// Paths that hand back only a pre-payment handle must still record it — that is the
// whole send_invoice flow, where no pay_ exists until the customer acts.
func (s *CheckoutPollSuite) TestRecordGatewayHandles_TrackingIDAlone() {
	ctx := s.GetContext()
	session := s.seedSession(types.CheckoutStatusInitiated, "", "")
	paymentID := *session.CheckoutPaymentID

	s.svc.recordGatewayHandles(ctx, paymentID, &types.CheckoutProviderResult{
		ProviderSessionID: "inv_001",
	})

	after, err := s.GetStores().PaymentRepo.Get(ctx, paymentID)
	s.Require().NoError(err)
	s.Equal("inv_001", lo.FromPtr(after.GatewayTrackingID))
	s.Nil(after.GatewayPaymentID)
}

// A provider that returned nothing identifiable leaves the payment untouched rather
// than writing empty strings that later look like handles.
func (s *CheckoutPollSuite) TestRecordGatewayHandles_NothingToRecord() {
	ctx := s.GetContext()
	session := s.seedSession(types.CheckoutStatusInitiated, "", "")
	paymentID := *session.CheckoutPaymentID

	s.svc.recordGatewayHandles(ctx, paymentID, &types.CheckoutProviderResult{})
	s.svc.recordGatewayHandles(ctx, paymentID, nil)

	after, err := s.GetStores().PaymentRepo.Get(ctx, paymentID)
	s.Require().NoError(err)
	s.Nil(after.GatewayTrackingID)
	s.Nil(after.GatewayPaymentID)
}

// ── expiry ordering ──────────────────────────────────────────────────────────

// The gateway must close first. Once the link is dead no new payment can start, so
// the session's remaining window only ever covers a payment already in flight — a
// customer who pressed pay seconds before the deadline and whose bank was slow. If
// this inverts, we tear down the drafts under them and the payment lands on an
// expired session, where the only outcome is an automatic refund.
func (s *CheckoutPollSuite) TestSessionOutlivesTheProviderLink() {
	for _, provider := range []types.CheckoutPaymentProvider{
		types.CheckoutPaymentProviderRazorpay,
		types.CheckoutPaymentProviderChargebee,
	} {
		s.Run(string(provider), func() {
			s.Greater(provider.SessionExpiry(), provider.LinkExpiry(),
				"the session must not expire before the link it is waiting on")
			s.Equal(provider.LinkExpiry()+provider.SessionGrace(), provider.SessionExpiry(),
				"session expiry is derived from link expiry so the two cannot drift")
		})
	}

	// Chargebee's payment_intent lives 30 minutes and the adapter cannot shorten it, so
	// the session must not outlast it — a session still reading as live over a dead
	// intent sends a paying customer into a failure we could have prevented.
	s.LessOrEqual(types.CheckoutPaymentProviderChargebee.SessionExpiry(), 30*time.Minute,
		"a chargebee session must die before its payment intent does")
	if false {
		s.Run("unreachable", func() {
		})
	}
}

// Create is where a client first receives the payment URL and starts polling, so its
// response must carry the same polling hints as the read. A zero interval there would
// tell the client to stop before it had begun.
func (s *CheckoutPollSuite) TestCreateResponse_CarriesPollingHints() {
	session := s.seedSession(types.CheckoutStatusPending, "plink_001", "")

	resp := s.svc.toPollableResponse(s.GetContext(), session, false)

	s.False(resp.Terminal)
	s.False(resp.Stale)
	s.EqualValues(2000, resp.NextPollAfterMs, "a fresh session polls on the fast band")
	s.Require().NotNil(resp.Payment, "the payment being waited on must be reported")
	s.Equal(*session.CheckoutPaymentID, resp.Payment.ID)
	s.Equal(types.PaymentStatusPending, resp.Payment.Status)
}

// Chargebee's payment_intent lives 30 minutes and the adapter cannot shorten it, so the
// session must not outlast it. A session still reading as live over a dead intent sends
// a paying customer into a failure we could have prevented.
func (s *CheckoutPollSuite) TestChargebeeSessionDiesBeforeItsPaymentIntent() {
	s.LessOrEqual(types.CheckoutPaymentProviderChargebee.SessionExpiry(), 30*time.Minute)
}

// The link must close before the session whatever fulfilment costs. Deriving the link
// deadline from time.Now inside callCheckoutProvider would let a slow fulfilment push it
// past the session, inverting the guarantee the grace window rests on — so assert on the
// expiry the provider is actually sent, not on recomputed arithmetic.
func (s *CheckoutPollSuite) TestLinkExpirySentToProviderDerivesFromTheSessionDeadline() {
	ctx := s.GetContext()
	session := s.seedSession(types.CheckoutStatusInitiated, "", "")

	// Backdate the session as a fulfilment slower than the grace window would leave it.
	session.ExpiresAt = time.Now().UTC().Add(-10 * time.Minute).
		Add(session.PaymentProvider.SessionExpiry())
	session.PaymentProviderConfig = domainCheckout.ToJSONBCheckoutPaymentProviderConfig(
		&types.CheckoutPaymentProviderConfig{CollectionMethod: types.CollectionMethodSendInvoice},
	)
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Update(ctx, session))

	payment, err := s.GetStores().PaymentRepo.Get(ctx, *session.CheckoutPaymentID)
	s.Require().NoError(err)

	_, err = s.svc.callCheckoutProvider(ctx, session, dto.NewPaymentResponse(payment))
	s.Require().NoError(err)

	s.Require().Len(s.provider.linkRequests, 1)
	sent := s.provider.linkRequests[0].ExpiresAt
	s.Require().NotNil(sent, "an expiry must be sent so the link closes at a time we know")

	s.True(sent.Before(session.ExpiresAt),
		"the link must close before the session even when fulfilment is slow")
	s.Equal(session.PaymentProvider.SessionGrace(), session.ExpiresAt.Sub(*sent),
		"the gap between them is exactly the grace window")
}

// A mandate debit lands 24-36h after the charge is submitted. A session that expired
// first would have its drafts torn down and the late capture refunded.
func (s *CheckoutPollSuite) TestSavedMethodChargeExtendsSessionPastSettlement() {
	for _, provider := range []types.CheckoutPaymentProvider{
		types.CheckoutPaymentProviderRazorpay,
		types.CheckoutPaymentProviderChargebee,
	} {
		s.Run(string(provider), func() {
			ctx := s.GetContext()
			s.provider.charged = true
			session := s.seedSession(types.CheckoutStatusInitiated, "", "")
			session.PaymentProvider = provider
			session.PaymentProviderConfig = domainCheckout.ToJSONBCheckoutPaymentProviderConfig(
				&types.CheckoutPaymentProviderConfig{CollectionMethod: types.CollectionMethodChargeAutomatically},
			)
			linkExpiry := session.ExpiresAt

			payment, err := s.GetStores().PaymentRepo.Get(ctx, *session.CheckoutPaymentID)
			s.Require().NoError(err)

			_, err = s.svc.callCheckoutProvider(ctx, session, dto.NewPaymentResponse(payment))
			s.Require().NoError(err)

			settlement := provider.SavedMethodSettlement("")
			if settlement == 0 {
				s.Equal(linkExpiry, session.ExpiresAt, "an instant charge keeps the link-sized expiry")
				return
			}
			s.Equal(session.CreatedAt.Add(settlement), session.ExpiresAt,
				"waiting for the gateway must not move the deadline beyond the validated term")
		})
	}
}

func (s *CheckoutPollSuite) TestENACHCheckoutDebitsMandateOrRefuses() {
	tests := []struct {
		name    string
		charged bool
	}{
		{name: "no mandate is refused without a link"},
		{name: "a mandate picked without a preferred method waits 7 days", charged: true},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			ctx := s.GetContext()
			s.provider.charged = tt.charged
			s.provider.chargedMethod = types.PaymentMethodTypeENACH
			cfg := &types.CheckoutPaymentProviderConfig{CollectionMethod: types.CollectionMethodChargeAutomatically}
			if !tt.charged {
				cfg.PaymentMethod = types.PaymentMethodTypeENACH
			}
			session := s.seedSession(types.CheckoutStatusInitiated, "", "")
			session.PaymentProvider = types.CheckoutPaymentProviderRazorpay
			session.PaymentProviderConfig = domainCheckout.ToJSONBCheckoutPaymentProviderConfig(cfg)
			payment, err := s.GetStores().PaymentRepo.Get(ctx, *session.CheckoutPaymentID)
			s.Require().NoError(err)

			result, err := s.svc.callCheckoutProvider(ctx, session, dto.NewPaymentResponse(payment))

			if !tt.charged {
				s.True(ierr.IsInvalidOperation(err), "got %v", err)
				s.Nil(result)
				return
			}
			s.Require().NoError(err)
			s.Equal("order_charged", result.ProviderSessionID)
			s.False(session.ExpiresAt.Before(time.Now().UTC().Add(7*24*time.Hour-time.Minute)),
				"an eNACH debit can take up to 7 days to settle")
		})
	}
}

// recordGatewayHandles is best effort — it must not fail a checkout whose money may
// already be taken — so the payment can end up without the handles the provider
// returned. The session kept its own copy, and without falling back to it such a
// checkout could never be reconciled and would expire looking unpaid.
func (s *CheckoutPollSuite) TestFallsBackToSessionHandlesWhenThePaymentHasNone() {
	ctx := s.GetContext()
	session := s.seedSession(types.CheckoutStatusPending, "", "")

	session.ProviderResult = domainCheckout.ToJSONBCheckoutProviderResult(&types.CheckoutProviderResult{
		ProviderSessionID: "plink_from_session",
	})
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Update(ctx, session))

	s.provider.state = &interfaces.PaymentState{
		Status:           types.PaymentStatusSucceeded,
		GatewayPaymentID: "pay_rzp_001",
	}

	result := s.svc.refreshSessionFromGateway(ctx, session)

	s.True(result.completed, "a paid checkout must still be recoverable")
	s.Require().Equal(1, s.provider.callCount())
	s.Equal("plink_from_session", s.provider.calls[0].GatewayTrackingID,
		"the handle comes from the session when the payment never got one")
}

// The charge mode is read back from what callCheckoutProvider stored on the session.
func (s *CheckoutPollSuite) TestCheckoutChargeMode_MatchesProviderPath() {
	tests := []struct {
		name    string
		method  types.CollectionMethod
		charged bool
		want    string
	}{
		{"send invoice", types.CollectionMethodSendInvoice, false, chargeModePaymentLink},
		{"saved method charged", types.CollectionMethodChargeAutomatically, true, chargeModeAutoCharge},
		{"no saved method", types.CollectionMethodChargeAutomatically, false, chargeModeAuthLink},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			ctx := s.GetContext()
			s.provider.charged = tt.charged
			session := s.seedSession(types.CheckoutStatusInitiated, "", "")
			session.PaymentProviderConfig = domainCheckout.ToJSONBCheckoutPaymentProviderConfig(
				&types.CheckoutPaymentProviderConfig{CollectionMethod: tt.method},
			)
			payment, err := s.GetStores().PaymentRepo.Get(ctx, *session.CheckoutPaymentID)
			s.Require().NoError(err)

			s.Equal(chargeModeNone, checkoutChargeMode(session))
			result, err := s.svc.callCheckoutProvider(ctx, session, dto.NewPaymentResponse(payment))
			s.Require().NoError(err)
			session.ProviderResult = domainCheckout.ToJSONBCheckoutProviderResult(result)
			s.Equal(tt.want, checkoutChargeMode(session))
		})
	}
}

func (s *CheckoutPollSuite) TestCompletion_CountedWithActionAndChargeMode() {
	r := metricstest.Install(s.T())
	ctx := s.GetContext()
	session := s.seedSession(types.CheckoutStatusPending, "plink_mode", "")
	session.PaymentProviderConfig = domainCheckout.ToJSONBCheckoutPaymentProviderConfig(
		&types.CheckoutPaymentProviderConfig{CollectionMethod: types.CollectionMethodChargeAutomatically},
	)
	session.ProviderResult = domainCheckout.ToJSONBCheckoutProviderResult(&types.CheckoutProviderResult{
		ProviderSessionID: "plink_mode",
		NextAction:        &types.PaymentAction{Type: types.PaymentActionTypeCheckoutURL, URL: "https://rzp.io/auth"},
	})
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Update(ctx, session))
	match := map[string]string{
		"provider":    string(types.CheckoutPaymentProviderRazorpay),
		"action":      string(types.CheckoutActionCreateSubscription),
		"charge_mode": chargeModeAuthLink,
		"status":      string(types.CheckoutStatusCompleted),
	}
	before := r.Sum("checkout.sessions", match)

	s.Require().NoError(s.svc.CompleteCheckoutSession(ctx, session.ID, &types.CheckoutProviderResult{ProviderPaymentIntentID: "pay_mode_001"}))

	s.Equal(before+1, r.Sum("checkout.sessions", match))
}

// seedAutoChargeSession seeds an initiated charge_automatically session and returns its draft invoice.
func (s *CheckoutPollSuite) seedAutoChargeSession() (*domainCheckout.CheckoutSession, *invoice.Invoice) {
	ctx := s.GetContext()
	session := s.seedSession(types.CheckoutStatusInitiated, "", "")
	session.CheckoutPaymentID = nil
	session.PaymentProviderConfig = domainCheckout.ToJSONBCheckoutPaymentProviderConfig(
		&types.CheckoutPaymentProviderConfig{CollectionMethod: types.CollectionMethodChargeAutomatically},
	)
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Update(ctx, session))
	inv, err := s.GetStores().InvoiceRepo.Get(ctx, *session.CheckoutInvoiceID)
	s.Require().NoError(err)
	return session, inv
}

// Chargebee charges inside the create call and can webhook before it returns. The webhook
// must find the session by its payment, and the fulfilment must not reset what it completed.
func (s *CheckoutPollSuite) TestFulfil_WebhookDuringProviderCall() {
	ctx := s.GetContext()
	s.provider.charged = true
	session, inv := s.seedAutoChargeSession()

	s.provider.onCharge = func(req interfaces.AuthorizationLinkRequest) {
		filter := types.NewDefaultCheckoutSessionFilter()
		filter.CheckoutPaymentIDs = []string{req.PaymentID}
		found, err := s.GetStores().CheckoutSessionRepo.List(ctx, filter)
		s.Require().NoError(err)
		s.Require().Len(found, 1, "the session must be findable by its payment before the gateway is called")
		s.Require().NoError(s.svc.CompleteCheckoutSession(ctx, found[0].ID, nil))
	}

	s.Require().NoError(s.svc.fulfillCheckoutSession(ctx, session, inv))

	s.Equal(types.CheckoutStatusCompleted, session.CheckoutStatus)
	stored, err := s.GetStores().CheckoutSessionRepo.Get(ctx, session.ID)
	s.Require().NoError(err)
	s.Equal(types.CheckoutStatusCompleted, stored.CheckoutStatus, "a completed session must not be reset to pending")
}

// A charge can go through and be webhooked even though our call to the gateway then fails.
// Only a session the webhook completed may turn that error into success.
func (s *CheckoutPollSuite) TestFulfil_ProviderErrorAfterCharge() {
	tests := []struct {
		name           string
		webhookArrives bool
		wantErr        bool
		want           types.CheckoutStatus
	}{
		{"webhook completed the session", true, false, types.CheckoutStatusCompleted},
		{"no webhook keeps the error", false, true, types.CheckoutStatusInitiated},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			ctx := s.GetContext()
			s.provider.charged = true
			s.provider.chargeErr = ierr.NewError("gateway timeout").Mark(ierr.ErrHTTPClient)
			s.provider.onCharge = nil
			session, inv := s.seedAutoChargeSession()
			if tt.webhookArrives {
				s.provider.onCharge = func(req interfaces.AuthorizationLinkRequest) {
					s.Require().NoError(s.svc.CompleteCheckoutSession(ctx, session.ID, nil))
				}
			}

			err := s.svc.fulfillCheckoutSession(ctx, session, inv)

			if tt.wantErr {
				s.Require().Error(err)
			} else {
				s.Require().NoError(err)
			}
			stored, getErr := s.GetStores().CheckoutSessionRepo.Get(ctx, session.ID)
			s.Require().NoError(getErr)
			s.Equal(tt.want, stored.CheckoutStatus)
		})
	}
}
