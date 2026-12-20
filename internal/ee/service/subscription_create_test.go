package service

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/billingterm"
	domainCheckout "github.com/flexprice/flexprice/internal/domain/checkout"
	"github.com/flexprice/flexprice/internal/domain/commitment"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/fxrate"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/wallet"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// seedFixedPricePlan registers a plan with one FIXED ADVANCE price — the shape that actually
// produces a charge on the opening invoice, unlike the suite's default usage-only plan.
//
// trialDays > 0 puts the trial on the PRICE rather than the request, which is the case the DTO
// allowlist cannot see and the create path resolves later.
func (s *SubscriptionServiceSuite) seedFixedPricePlan(
	planID string,
	amount decimal.Decimal,
	trialDays int,
) *plan.Plan {
	ctx := s.GetContext()

	p := &plan.Plan{
		ID:        planID,
		Name:      "Fixed Price Plan",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PlanRepo.Create(ctx, p))

	s.NoError(s.GetStores().PriceRepo.Create(ctx, &price.Price{
		ID:                 "price_" + planID,
		Amount:             amount,
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           planID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		TrialPeriodDays:    trialDays,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}))

	return p
}

// seedUsageOnlyPlan registers a plan whose only price is metered and billed in arrears, so its
// opening invoice has no charges at all and ComputeInvoice reports it skipped. The suite's default
// plan cannot stand in for this — it carries price_fixed_monthly.
func (s *SubscriptionServiceSuite) seedUsageOnlyPlan(planID string) *plan.Plan {
	ctx := s.GetContext()

	p := &plan.Plan{
		ID:        planID,
		Name:      "Usage Only Plan",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PlanRepo.Create(ctx, p))

	s.NoError(s.GetStores().PriceRepo.Create(ctx, &price.Price{
		ID:                 "price_" + planID,
		Amount:             decimal.NewFromFloat(0.1),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           planID,
		Type:               types.PRICE_TYPE_USAGE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		MeterID:            s.testData.meters.apiCalls.ID,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}))

	return p
}

func (s *SubscriptionServiceSuite) checkoutCreateRequest(planID string) dto.CreateSubscriptionRequest {
	return dto.CreateSubscriptionRequest{
		CustomerID:    s.testData.customer.ID,
		PlanID:        planID,
		Currency:      "usd",
		BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		BillingCycle:  types.BillingCycleAnniversary,
		Checkout:      s.razorpayCheckoutParams(),
	}
}

// invoicesForSubscription lists every invoice regardless of status. The statuses are spelled out
// because an unfiltered list silently drops SKIPPED invoices — which is exactly what a zero-charge
// gated create produces.
func (s *SubscriptionServiceSuite) invoicesForSubscription(subscriptionID string) []*invoice.Invoice {
	filter := types.NewNoLimitInvoiceFilter()
	filter.SubscriptionID = subscriptionID
	filter.InvoiceStatus = []types.InvoiceStatus{
		types.InvoiceStatusDraft,
		types.InvoiceStatusFinalized,
		types.InvoiceStatusVoided,
		types.InvoiceStatusSkipped,
	}
	invoices, err := s.GetStores().InvoiceRepo.List(s.GetContext(), filter)
	s.NoError(err)
	return invoices
}

// ─────────────────────────────────────────────
// Pay-later must be untouched
// ─────────────────────────────────────────────

func (s *SubscriptionServiceSuite) TestCreateSubscription_WithoutCheckoutIsUnchanged() {
	ctx := s.GetContext()
	s.seedFixedPricePlan("plan_paylater_create", decimal.NewFromInt(50), 0)

	req := s.checkoutCreateRequest("plan_paylater_create")
	req.Checkout = nil

	resp, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)

	s.NotEqual(types.SubscriptionStatusDraft, resp.SubscriptionStatus,
		"a create without checkout must not be gated behind payment")
	s.Nil(resp.CheckoutSession, "no session may be opened when checkout is omitted")

	sessions, err := s.GetStores().CheckoutSessionRepo.List(ctx, &types.CheckoutSessionFilter{
		QueryFilter: types.NewNoLimitPublishedQueryFilter(),
	})
	s.Require().NoError(err)
	s.Empty(sessions)
}

// With auto_finalize off the opening invoice stays a draft until the user finalizes it. A checkout with
// nothing due activates the subscription either way and holds only its invoice.
func (s *SubscriptionServiceSuite) TestCreateSubscription_AutoFinalize() {
	tests := []struct {
		name                     string
		autoFinalize             bool
		trialDays                int
		fullDiscountCheckout     bool
		collectionMethod         types.CollectionMethod
		paymentBehavior          types.PaymentBehavior
		wantBillingReason        types.InvoiceBillingReason
		wantStatus               types.InvoiceStatus
		wantPaymentStatus        types.PaymentStatus
		wantPaymentStatusOnFinal types.PaymentStatus
	}{
		{name: "opening invoice, on", autoFinalize: true, collectionMethod: types.CollectionMethodSendInvoice, paymentBehavior: types.PaymentBehaviorDefaultActive, wantBillingReason: types.InvoiceBillingReasonSubscriptionCreate, wantStatus: types.InvoiceStatusFinalized, wantPaymentStatus: types.PaymentStatusPending},
		{name: "opening invoice, off", autoFinalize: false, collectionMethod: types.CollectionMethodSendInvoice, paymentBehavior: types.PaymentBehaviorDefaultActive, wantBillingReason: types.InvoiceBillingReasonSubscriptionCreate, wantStatus: types.InvoiceStatusDraft, wantPaymentStatus: types.PaymentStatusPending, wantPaymentStatusOnFinal: types.PaymentStatusPending},
		{name: "trial start, on", autoFinalize: true, trialDays: 14, collectionMethod: types.CollectionMethodChargeAutomatically, paymentBehavior: types.PaymentBehaviorAllowIncomplete, wantBillingReason: types.InvoiceBillingReasonSubscriptionTrialStart, wantStatus: types.InvoiceStatusFinalized, wantPaymentStatus: types.PaymentStatusSucceeded},
		{name: "trial start, off", autoFinalize: false, trialDays: 14, collectionMethod: types.CollectionMethodChargeAutomatically, paymentBehavior: types.PaymentBehaviorAllowIncomplete, wantBillingReason: types.InvoiceBillingReasonSubscriptionTrialStart, wantStatus: types.InvoiceStatusDraft, wantPaymentStatus: types.PaymentStatusPending, wantPaymentStatusOnFinal: types.PaymentStatusPending},
		{name: "checkout with nothing due, on", autoFinalize: true, fullDiscountCheckout: true, wantBillingReason: types.InvoiceBillingReasonSubscriptionCreate, wantStatus: types.InvoiceStatusFinalized, wantPaymentStatus: types.PaymentStatusSucceeded},
		{name: "checkout with nothing due, off", autoFinalize: false, fullDiscountCheckout: true, wantBillingReason: types.InvoiceBillingReasonSubscriptionCreate, wantStatus: types.InvoiceStatusDraft, wantPaymentStatus: types.PaymentStatusPending, wantPaymentStatusOnFinal: types.PaymentStatusSucceeded},
	}

	for i, tt := range tests {
		s.Run(tt.name, func() {
			ctx := s.GetContext()
			planID := fmt.Sprintf("plan_auto_finalize_%d", i)
			s.seedFixedPricePlan(planID, decimal.NewFromInt(50), tt.trialDays)

			settingsSvc := NewSettingsService(s.service.(*subscriptionService).ServiceParams).(*settingsService)
			cfg, err := GetSetting[types.InvoiceConfig](settingsSvc, ctx, types.SettingKeyInvoiceConfig)
			s.Require().NoError(err)
			cfg.AutoFinalize = tt.autoFinalize
			s.Require().NoError(UpdateSetting(settingsSvc, ctx, types.SettingKeyInvoiceConfig, cfg))

			req := s.checkoutCreateRequest(planID)
			if tt.fullDiscountCheckout {
				code := fmt.Sprintf("FREE_%d", i)
				seedPercentCoupon(ctx, s.Require(), s.GetStores(), code, 100, nil)
				req.SubscriptionCoupons = []dto.SubscriptionCouponInput{{CouponCode: code}}
			} else {
				req.Checkout = nil
				req.CollectionMethod = lo.ToPtr(tt.collectionMethod)
				req.PaymentBehavior = lo.ToPtr(tt.paymentBehavior)
			}

			resp, err := s.service.CreateSubscription(ctx, req)
			s.Require().NoError(err)
			s.Require().NotNil(resp.LatestInvoice)

			if tt.fullDiscountCheckout {
				s.Equal(types.SubscriptionStatusActive, resp.SubscriptionStatus, "nothing due activates without a payment gate")
				s.True(resp.LatestInvoice.AmountDue.IsZero())
			}

			opening := resp.LatestInvoice
			s.Equal(string(tt.wantBillingReason), opening.BillingReason)
			s.Equal(tt.wantStatus, opening.InvoiceStatus)
			s.Equal(tt.wantPaymentStatus, opening.PaymentStatus)

			if tt.wantStatus != types.InvoiceStatusDraft {
				return
			}

			s.Nil(opening.InvoiceNumber, "a held draft is not numbered")

			s.Require().NoError(NewInvoiceService(s.service.(*subscriptionService).ServiceParams).FinalizeInvoice(ctx, opening.ID, dto.FinalizeInvoiceRequest{}))

			finalized, err := s.GetStores().InvoiceRepo.Get(ctx, opening.ID)
			s.Require().NoError(err)
			s.Equal(types.InvoiceStatusFinalized, finalized.InvoiceStatus)
			s.NotNil(finalized.InvoiceNumber)
			s.Equal(tt.wantPaymentStatusOnFinal, finalized.PaymentStatus)
		})
	}
}

// A delegated subscription checks the invoicing customer's billing currency, not the subscriber's.
func (s *SubscriptionServiceSuite) TestCreateSubscription_DelegatedInvoicingCustomerBillingCurrencyIsChecked() {
	ctx := s.GetContext()
	s.seedFixedPricePlan("plan_delegated_fx", decimal.NewFromInt(50), 0)

	payer := &customer.Customer{
		ID:              "cust_payer_inr",
		ExternalID:      "ext_payer_inr",
		Name:            "Payer billed in INR",
		BillingCurrency: lo.ToPtr("inr"),
		EnvironmentID:   types.GetEnvironmentID(ctx),
		BaseModel:       types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, payer))

	req := s.checkoutCreateRequest("plan_delegated_fx")
	req.Checkout = nil
	req.Inheritance = &dto.SubscriptionInheritanceConfig{InvoicingCustomerExternalID: lo.ToPtr(payer.ExternalID)}

	_, err := s.service.CreateSubscription(ctx, req)

	s.Require().Error(err, "the subscriber has no billing currency, but the invoicing customer is billed in INR with no usd→inr rate")
	s.True(ierr.IsValidation(err), "expected a validation error naming the pair, got %v", err)
	s.Contains(err.Error(), "usd", "error must name the pair")
}

// ─────────────────────────────────────────────
// Nothing to collect → activate immediately
// ─────────────────────────────────────────────

// A usage-only plan bills in arrears, so the opening invoice has no charges at all and
// ComputeInvoice reports it skipped.
func (s *SubscriptionServiceSuite) TestCreateSubscriptionWithCheckout_UsageOnlyPlanActivatesImmediately() {
	ctx := s.GetContext()
	s.seedUsageOnlyPlan("plan_usage_only_checkout")

	resp, err := s.service.CreateSubscription(ctx, s.checkoutCreateRequest("plan_usage_only_checkout"))
	s.Require().NoError(err)

	s.Equal(types.SubscriptionStatusActive, resp.SubscriptionStatus,
		"nothing to collect means the subscription activates without a payment gate")
	s.Nil(resp.CheckoutSession, "no session may be opened when there is no charge")

	sessions, err := s.GetStores().CheckoutSessionRepo.List(ctx, &types.CheckoutSessionFilter{
		QueryFilter: types.NewNoLimitPublishedQueryFilter(),
	})
	s.Require().NoError(err)
	s.Empty(sessions, "a zero-charge create must create no checkout session at all")

	s.Nil(resp.LatestInvoice, "a skipped invoice is reported as no invoice, like CreateSubscriptionInvoice does")

	// The SKIPPED row is left alone. It is the period's placeholder, not litter: ComputeInvoice
	// re-opens SKIPPED rows to DRAFT once usage accrues, and the idempotency and period-uniqueness
	// lookups both treat SKIPPED as "reuse this one". Archiving it would strand the period.
	invoices := s.invoicesForSubscription(resp.ID)
	s.Require().Len(invoices, 1, "the checkout path prices a draft before deciding not to gate")
	s.Equal(types.InvoiceStatusSkipped, invoices[0].InvoiceStatus)
	s.Equal(types.StatusPublished, invoices[0].Status,
		"the skipped invoice must stay live so the period keeps its anchor")
}

// ─────────────────────────────────────────────
// Trials fall through instead of being gated
// ─────────────────────────────────────────────

func (s *SubscriptionServiceSuite) TestCreateSubscriptionWithCheckout_ExplicitTrialFallsThrough() {
	ctx := s.GetContext()
	s.seedFixedPricePlan("plan_trial_explicit", decimal.NewFromInt(50), 0)

	req := s.checkoutCreateRequest("plan_trial_explicit")
	req.TrialPeriodDays = lo.ToPtr(14)

	resp, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)

	s.Equal(types.SubscriptionStatusTrialing, resp.SubscriptionStatus,
		"a trial raises no charge, so the create must not be gated")
	s.Nil(resp.CheckoutSession)
	s.NotNil(resp.TrialEnd, "the trial window must survive the checkout path")
}

// The regression that motivates resolving the trial before forcing draft:
// syncTrialingStateFromCreateRequest returns early for draft, so a plan-inherited trial would be
// flattened into a plain draft and later activated as ACTIVE — silently losing the trial.
func (s *SubscriptionServiceSuite) TestCreateSubscriptionWithCheckout_PlanInheritedTrialFallsThrough() {
	ctx := s.GetContext()
	s.seedFixedPricePlan("plan_trial_inherited", decimal.NewFromInt(50), 30)

	// Note: no trial_period_days on the request — it comes from the plan's price.
	resp, err := s.service.CreateSubscription(ctx, s.checkoutCreateRequest("plan_trial_inherited"))
	s.Require().NoError(err)

	s.Equal(types.SubscriptionStatusTrialing, resp.SubscriptionStatus,
		"a trial inherited from the plan's prices must not be flattened into a draft")
	s.Nil(resp.CheckoutSession)
	s.Require().NotNil(resp.TrialEnd)
	s.Equal(30, int(resp.TrialEnd.Sub(lo.FromPtr(resp.TrialStart)).Hours()/24))
}

// ─────────────────────────────────────────────
// Pay-first rollback
// ─────────────────────────────────────────────

// seedCollidingCheckoutSession occupies the partial-unique idempotency key so the next session
// Create for it fails. This is the only way to drive StartPayFirstCheckoutSession's failure paths
// without a live Razorpay connection — integration.Factory is a concrete struct with no seam for a
// fake checkout provider.
func (s *SubscriptionServiceSuite) seedCollidingCheckoutSession(idempKey string) {
	ctx := s.GetContext()
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Create(ctx, &domainCheckout.CheckoutSession{
		ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CHECKOUT_SESSION),
		EnvironmentID:   types.GetEnvironmentID(ctx),
		CustomerID:      s.testData.customer.ID,
		Action:          types.CheckoutActionCreateSubscription,
		CheckoutStatus:  types.CheckoutStatusPending,
		PaymentProvider: types.CheckoutPaymentProviderRazorpay,
		Configuration: domainCheckout.ToJSONBCheckoutConfiguration(types.CheckoutConfiguration{
			CreateSubscriptionParams: &types.CreateSubscriptionParams{
				SubscriptionID: "subs_some_other_subscription",
			},
		}),
		IdempotencyKey: &idempKey,
		ExpiresAt:      time.Now().UTC().Add(time.Hour),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}))
}

// subscriptionForPlan finds the subscription a gated create wrote, including archived ones — the
// rollback path soft deletes, so the row is still there.
func (s *SubscriptionServiceSuite) subscriptionForPlan(planID string) *subscription.Subscription {
	subs, err := s.GetStores().SubscriptionRepo.List(s.GetContext(), types.NewNoLimitSubscriptionFilter())
	s.Require().NoError(err)

	for _, sub := range subs {
		if sub.PlanID == planID {
			return sub
		}
	}
	return nil
}

// draftInvoiceForPlan finds the invoice the gated create priced, by the plan its subscription used.
func (s *SubscriptionServiceSuite) draftInvoiceForPlan(planID string) *invoice.Invoice {
	sub := s.subscriptionForPlan(planID)
	if sub == nil {
		return nil
	}

	invoices := s.invoicesForSubscription(sub.ID)
	if len(invoices) == 0 {
		return nil
	}
	return invoices[0]
}

// The whole point of gating on POST /subscriptions rather than POST /checkout/sessions: the amount
// the customer is asked to pay includes the addons the slim legacy params could not express.
//
// Asserted on the archived draft, because the run cannot get past the provider call.
func (s *SubscriptionServiceSuite) TestCreateSubscriptionWithCheckout_AddonIsPricedIntoTheDraft() {
	ctx := s.GetContext()
	s.seedFixedPricePlan("plan_addon_priced", decimal.NewFromInt(50), 0)
	s.seedFixedPriceAddon("addon_priced_into_draft", decimal.NewFromInt(30), types.InvoiceCadenceAdvance)

	idempKey := "create-subscription-addon-priced-idemp-key"
	s.seedCollidingCheckoutSession(idempKey)

	req := s.checkoutCreateRequest("plan_addon_priced")
	req.Checkout.IdempotencyKey = &idempKey
	req.Addons = []dto.AddAddonToSubscriptionRequest{{
		AddonID: "addon_priced_into_draft",
		Cadence: types.AddonCadenceRecurring,
	}}

	_, err := s.service.CreateSubscription(ctx, req)
	s.Require().Error(err, "expected the seeded idempotency collision to fail session create")

	inv := s.draftInvoiceForPlan("plan_addon_priced")
	s.Require().NotNil(inv, "the gated create must have priced a draft invoice before opening a session")
	s.True(inv.AmountDue.Equal(decimal.NewFromInt(80)),
		"the locked amount must cover plan (50) + addon (30), got %s", inv.AmountDue)
}

// Drives StartPayFirstCheckoutSession's session-create failure by colliding on the partial-unique
// idempotency key, which is reachable without a live Razorpay connection.
func (s *SubscriptionServiceSuite) TestCreateSubscriptionWithCheckout_SessionCreateFailureArchivesDraft() {
	ctx := s.GetContext()
	s.seedFixedPricePlan("plan_payfirst_rollback", decimal.NewFromInt(50), 0)

	idempKey := "create-subscription-orphan-idemp-key"
	s.seedCollidingCheckoutSession(idempKey)

	req := s.checkoutCreateRequest("plan_payfirst_rollback")
	req.Checkout.IdempotencyKey = &idempKey

	resp, err := s.service.CreateSubscription(ctx, req)
	s.Require().Error(err)
	s.True(ierr.IsAlreadyExists(err), "expected the seeded idempotency collision, got %v", err)
	s.Nil(resp)

	// Asserted on status rather than absence: both repositories soft delete, so the rows stay
	// readable and "is it gone" would pass whether or not the rollback ran.
	sub := s.subscriptionForPlan("plan_payfirst_rollback")
	s.Require().NotNil(sub, "the subscription is written before the session, so it must exist")
	s.Equal(types.StatusArchived, sub.Status,
		"the draft subscription must be archived when pay-first setup fails")
	s.Equal(types.SubscriptionStatusDraft, sub.SubscriptionStatus,
		"the soft delete leaves subscription_status untouched, matching the ent repository")

	invoices := s.invoicesForSubscription(sub.ID)
	s.Require().NotEmpty(invoices, "the draft invoice is priced before the session is opened")
	for _, inv := range invoices {
		s.Equal(types.StatusDeleted, inv.Status,
			"the draft invoice must be archived alongside its subscription")
	}
}

// An abandoned checkout must not leave inline commitments published, and their keys must be reusable.
func (s *SubscriptionServiceSuite) TestCreateSubscriptionWithCheckout_SessionFailureArchivesInlineCommitments() {
	ctx := s.GetContext()
	s.seedFixedPricePlan("plan_checkout_commitment", decimal.NewFromInt(50), 0)
	usagePrice := &price.Price{
		ID:                 "price_checkout_commitment_usage",
		Amount:             decimal.RequireFromString("0.05"),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           "plan_checkout_commitment",
		Type:               types.PRICE_TYPE_USAGE,
		MeterID:            s.testData.meters.apiCalls.ID,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, usagePrice))

	idempKey := "create-subscription-commitment-idemp-key"
	s.seedCollidingCheckoutSession(idempKey)

	start := s.testData.now.Truncate(time.Second)
	req := s.checkoutCreateRequest("plan_checkout_commitment")
	req.Checkout.IdempotencyKey = &idempKey
	req.StartDate = lo.ToPtr(start)
	req.Commitments = []dto.CreateCommitmentRequest{{
		IdempotencyKey: lo.ToPtr("contract-checkout"),
		Name:           "API floor",
		Scope:          dto.CommitmentScopeInput{EntityType: types.CommitmentScopePrice, EntityID: usagePrice.ID},
		Type:           types.COMMITMENT_TYPE_AMOUNT,
		Value:          decimal.NewFromInt(100),
		Measurement:    types.CommitmentMeasurementBillingPeriod,
		StartDate:      start,
		EndDate:        lo.ToPtr(start.AddDate(1, 0, 0)),
	}}
	_, err := s.service.CreateSubscription(ctx, req)
	s.Require().Error(err)
	s.Equal(types.StatusArchived, s.subscriptionForPlan("plan_checkout_commitment").Status)

	published, err := s.GetStores().CommitmentRepo.List(ctx, commitment.NewNoLimitFilter())
	s.Require().NoError(err)
	s.Empty(published, "the abandoned subscription's commitments must be archived with it")

	retry := s.inlineCommitmentRequest()
	retry.Commitments[0].IdempotencyKey = lo.ToPtr("contract-checkout")
	resp, err := s.service.CreateSubscription(ctx, retry)
	s.Require().NoError(err, "the archived commitment must release its idempotency key")

	published, err = s.GetStores().CommitmentRepo.List(ctx, commitment.NewNoLimitFilter())
	s.Require().NoError(err)
	s.Require().Len(published, 1)
	s.Equal(resp.ID, published[0].SubscriptionID)
}

// ─────────────────────────────────────────────
// Completion
// ─────────────────────────────────────────────

// seedPayFirstSubscriptionCheckout reproduces the state gateSubscriptionOnCheckout leaves behind —
// DRAFT subscription, DRAFT invoice, INITIATED payment, pending session — without going through the
// provider, which needs a live Razorpay connection.
func (s *SubscriptionServiceSuite) seedPayFirstSubscriptionCheckout(
	planID string,
) (*domainCheckout.CheckoutSession, *subscription.Subscription, *dto.InvoiceResponse) {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)

	// Created without checkout so the seeding stops short of the session, but as draft so the
	// opening invoice is skipped exactly as the gated path leaves it.
	req := s.checkoutCreateRequest(planID)
	req.Checkout = nil
	req.SubscriptionStatus = types.SubscriptionStatusDraft
	subResp, err := subService.CreateSubscription(ctx, req)
	s.Require().NoError(err)

	session, draft := s.seedCheckoutForDraft(subResp)
	return session, subResp.Subscription, draft
}

func (s *SubscriptionServiceSuite) seedCheckoutForDraft(subResp *dto.SubscriptionResponse) (*domainCheckout.CheckoutSession, *dto.InvoiceResponse) {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)
	draft, skipped, err := buildCheckoutDraftInvoice(ctx, subService.ServiceParams, dto.CreateSubscriptionDraftInvoiceRequest{
		SubscriptionID: subResp.ID,
		PeriodStart:    subResp.CurrentPeriodStart,
		PeriodEnd:      subResp.CurrentPeriodEnd,
	})
	s.Require().NoError(err)
	s.Require().False(skipped, "the seeded plan must produce a real charge")
	s.Require().True(draft.AmountDue.GreaterThan(decimal.Zero))

	checkoutSvc := &checkoutSessionService{ServiceParams: subService.ServiceParams}
	payResp, err := checkoutSvc.createCheckoutPayment(ctx, &draft.Invoice, types.CheckoutPaymentProviderRazorpay)
	s.Require().NoError(err)

	session := &domainCheckout.CheckoutSession{
		ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CHECKOUT_SESSION),
		EnvironmentID:   types.GetEnvironmentID(ctx),
		CustomerID:      subResp.CustomerID,
		Action:          types.CheckoutActionCreateSubscription,
		CheckoutStatus:  types.CheckoutStatusPending,
		PaymentProvider: types.CheckoutPaymentProviderRazorpay,
		Configuration: domainCheckout.ToJSONBCheckoutConfiguration(types.CheckoutConfiguration{
			CreateSubscriptionParams: &types.CreateSubscriptionParams{SubscriptionID: subResp.ID},
		}),
		CheckoutInvoiceID: &draft.ID,
		CheckoutPaymentID: &payResp.ID,
		ExpiresAt:         clock.Now().Add(time.Hour),
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Create(ctx, session))

	return session, draft
}

// Cross-currency checkout end to end: completion finalizes without reconverting or applying credits.
func (s *SubscriptionServiceSuite) TestCompleteSubscriptionCheckout_CrossCurrency_LinkAmountIsFinal() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)

	cust := s.testData.customer
	cust.BillingCurrency = lo.ToPtr("inr")
	s.Require().NoError(s.GetStores().CustomerRepo.Update(ctx, cust))
	s.Require().NoError(s.GetStores().FXRateRepo.Create(ctx, &fxrate.FXRate{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_FX_RATE),
		Scope:         types.FXRateScopeTenant,
		ScopeID:       types.FXRateScopeIDTenant,
		FromCurrency:  "usd",
		ToCurrency:    "inr",
		Rate:          decimal.RequireFromString("83"),
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}))
	// An INR prepaid wallet: without the finalize guard it would be drawn down on the converted draft.
	inrWallet := &wallet.Wallet{
		ID:             "wallet_inr_xcur",
		CustomerID:     cust.ID,
		Currency:       "inr",
		Balance:        decimal.NewFromInt(100000),
		CreditBalance:  decimal.NewFromInt(100000),
		WalletStatus:   types.WalletStatusActive,
		Name:           "INR wallet",
		ConversionRate: decimal.NewFromInt(1),
		WalletType:     types.WalletTypePrePaid,
		EnvironmentID:  types.GetEnvironmentID(ctx),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().WalletRepo.CreateWallet(ctx, inrWallet))

	s.seedFixedPricePlan("plan_xcur_payfirst", decimal.NewFromInt(50), 0)
	session, draftSub, draft := s.seedPayFirstSubscriptionCheckout("plan_xcur_payfirst")

	// Session creation: converted draft, payment in INR.
	s.Equal("inr", draft.Currency, "the checkout draft must be converted at session creation")
	s.Require().NotNil(draft.FxConversion)
	s.True(decimal.RequireFromString("4150").Equal(draft.AmountDue), "50 usd × 83, got %s", draft.AmountDue)
	payment, err := s.GetStores().PaymentRepo.Get(ctx, lo.FromPtr(session.CheckoutPaymentID))
	s.Require().NoError(err)
	s.Equal("inr", payment.Currency, "the payment must inherit the billing currency")
	s.True(decimal.RequireFromString("4150").Equal(payment.Amount), "payment amount got %s", payment.Amount)

	checkoutSvc := &checkoutSessionService{ServiceParams: subService.ServiceParams}
	s.Require().NoError(checkoutSvc.CompleteCheckoutSession(ctx, session.ID, &types.CheckoutProviderResult{
		ProviderPaymentIntentID: "pay_xcur_001",
	}))

	final, err := s.GetStores().InvoiceRepo.Get(ctx, draft.ID)
	s.Require().NoError(err)
	s.Equal(types.InvoiceStatusFinalized, final.InvoiceStatus)
	s.Equal("inr", final.Currency)
	s.True(decimal.RequireFromString("83").Equal(final.FxConversion.Rate), "the frozen rate must not change")
	s.True(decimal.RequireFromString("4150").Equal(final.AmountDue), "amount_due must equal the paid link amount, got %s", final.AmountDue)
	s.True(final.TotalPrepaidCreditsApplied.IsZero(), "no credits may be applied after conversion, got %s", final.TotalPrepaidCreditsApplied)

	w, err := s.GetStores().WalletRepo.GetWalletByID(ctx, inrWallet.ID)
	s.Require().NoError(err)
	s.True(decimal.NewFromInt(100000).Equal(w.Balance), "the INR wallet must be untouched, got %s", w.Balance)
	_ = draftSub
}

func (s *SubscriptionServiceSuite) webhookEventNames() []types.WebhookEventName {
	publisher, ok := s.GetWebhookPublisher().(*testutil.InMemoryWebhookPublisher)
	s.Require().True(ok, "expected the capturing webhook publisher")

	return lo.Map(publisher.Events(), func(e *types.WebhookEvent, _ int) types.WebhookEventName {
		return e.EventName
	})
}

func (s *SubscriptionServiceSuite) TestCompleteSubscriptionCheckout_ActivatesAndFinalizes() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)
	s.seedFixedPricePlan("plan_complete_activates", decimal.NewFromInt(50), 0)

	session, draftSub, draft := s.seedPayFirstSubscriptionCheckout("plan_complete_activates")
	invoicesBefore := len(s.invoicesForSubscription(draftSub.ID))

	publisher := s.GetWebhookPublisher().(*testutil.InMemoryWebhookPublisher)
	publisher.Reset()

	checkoutSvc := &checkoutSessionService{ServiceParams: subService.ServiceParams}
	s.Require().NoError(checkoutSvc.CompleteCheckoutSession(ctx, session.ID, &types.CheckoutProviderResult{
		ProviderPaymentIntentID: "pay_subs_complete_001",
	}))

	activated, err := s.GetStores().SubscriptionRepo.Get(ctx, draftSub.ID)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusActive, activated.SubscriptionStatus,
		"payment must activate the draft subscription")

	finalized, err := NewInvoiceService(subService.ServiceParams).GetInvoice(ctx, draft.ID)
	s.Require().NoError(err)
	s.Equal(types.InvoiceStatusFinalized, finalized.InvoiceStatus)

	payment, err := s.GetStores().PaymentRepo.Get(ctx, *session.CheckoutPaymentID)
	s.Require().NoError(err)
	s.Equal(types.PaymentStatusSucceeded, payment.PaymentStatus)

	s.Equal(invoicesBefore, len(s.invoicesForSubscription(draftSub.ID)),
		"completion must finalize the existing draft, never raise a second charge")

	// The gap this work closes: a checkout-created subscription used to emit only
	// subscription.draft_created and never announce that it went live. It announces itself as
	// ACTIVATED rather than created — the create already emitted subscription.draft_created, and
	// this matches how every other draft-to-live transition reports itself.
	s.Contains(s.webhookEventNames(), types.WebhookEventSubscriptionActivated,
		"activation must publish subscription.activated")

	completed, err := s.GetStores().CheckoutSessionRepo.Get(ctx, session.ID)
	s.Require().NoError(err)
	s.Equal(types.CheckoutStatusCompleted, completed.CheckoutStatus)
}

// CompleteCheckoutSession runs the action BEFORE the atomic MarkCompleted claim, so two concurrent
// webhooks can both enter completion. The subscription's own status is the replay fingerprint.
func (s *SubscriptionServiceSuite) TestCompleteSubscriptionCheckout_ReplayIsIdempotent() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)
	s.seedFixedPricePlan("plan_complete_replay", decimal.NewFromInt(50), 0)

	session, draftSub, draft := s.seedPayFirstSubscriptionCheckout("plan_complete_replay")
	invoicesBefore := len(s.invoicesForSubscription(draftSub.ID))

	checkoutSvc := &checkoutSessionService{ServiceParams: subService.ServiceParams}
	providerResult := &types.CheckoutProviderResult{ProviderPaymentIntentID: "pay_subs_replay_001"}

	// Applied directly, twice, so the second call is not short-circuited by the session's own
	// terminal-status guard — this isolates the subscription-level replay guard.
	s.Require().NoError(checkoutSvc.completeSubscriptionCheckout(ctx, session, providerResult))
	s.Require().NoError(checkoutSvc.completeSubscriptionCheckout(ctx, session, providerResult))

	activated, err := s.GetStores().SubscriptionRepo.Get(ctx, draftSub.ID)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusActive, activated.SubscriptionStatus)

	s.Equal(invoicesBefore, len(s.invoicesForSubscription(draftSub.ID)),
		"a replay must not raise another charge")

	finalized, err := NewInvoiceService(subService.ServiceParams).GetInvoice(ctx, draft.ID)
	s.Require().NoError(err)
	s.Equal(types.InvoiceStatusFinalized, finalized.InvoiceStatus)
}

// A session opened by the legacy POST /checkout/sessions carries its ids in session.Result and has
// no subscription id in its configuration. Those must keep completing.
func (s *SubscriptionServiceSuite) TestCompleteSubscriptionCheckout_LegacyResultShape() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)
	s.seedFixedPricePlan("plan_complete_legacy", decimal.NewFromInt(50), 0)

	session, draftSub, draft := s.seedPayFirstSubscriptionCheckout("plan_complete_legacy")

	// Rewrite the session into the legacy shape: slim params, ids in Result.
	session.Configuration = domainCheckout.ToJSONBCheckoutConfiguration(types.CheckoutConfiguration{
		CreateSubscriptionParams: &types.CreateSubscriptionParams{
			PlanID:        "plan_complete_legacy",
			Currency:      "usd",
			BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		},
	})
	session.Result = domainCheckout.ToJSONBCheckoutResult(&types.CheckoutResult{
		CreateSubscriptionResult: &types.CreateSubscriptionResult{
			SubscriptionID: draftSub.ID,
			InvoiceID:      draft.ID,
			PaymentID:      *session.CheckoutPaymentID,
		},
	})
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Update(ctx, session))

	checkoutSvc := &checkoutSessionService{ServiceParams: subService.ServiceParams}
	s.Require().NoError(checkoutSvc.completeSubscriptionCheckout(ctx, session,
		&types.CheckoutProviderResult{ProviderPaymentIntentID: "pay_subs_legacy_001"}))

	activated, err := s.GetStores().SubscriptionRepo.Get(ctx, draftSub.ID)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusActive, activated.SubscriptionStatus)
}

// An expired or failed session must take its draft subscription with it, or the draft outlives the
// session as an orphan the customer can never pay for.
func (s *SubscriptionServiceSuite) TestCreateSubscriptionCheckout_CleanupArchivesDraftSubscription() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)
	s.seedFixedPricePlan("plan_cleanup_draft", decimal.NewFromInt(50), 0)

	session, draftSub, draft := s.seedPayFirstSubscriptionCheckout("plan_cleanup_draft")

	checkoutSvc := &checkoutSessionService{ServiceParams: subService.ServiceParams}
	s.Require().NoError(checkoutSvc.cleanupCheckoutSession(ctx, session, nil, false))

	archived, err := s.GetStores().SubscriptionRepo.Get(ctx, draftSub.ID)
	s.Require().NoError(err)
	s.Equal(types.StatusArchived, archived.Status, "cleanup must archive the draft subscription")
	s.Equal(types.SubscriptionStatusDraft, archived.SubscriptionStatus,
		"the soft delete leaves subscription_status untouched")

	archivedDraft, err := s.GetStores().InvoiceRepo.Get(ctx, draft.ID)
	s.Require().NoError(err)
	s.Equal(types.StatusDeleted, archivedDraft.Status, "cleanup must archive the draft invoice")

	cleaned, err := s.GetStores().CheckoutSessionRepo.Get(ctx, session.ID)
	s.Require().NoError(err)
	s.Equal(types.CheckoutStatusExpired, cleaned.CheckoutStatus)
}

// executeCheckoutAction stores the same payment/invoice/subscription ids on Result and on the
// session columns. Cleanup must use one of those, not delete twice — the second SubRepo.Delete
// is not-found on Postgres and rolls back MarkTerminal.
func (s *SubscriptionServiceSuite) TestCreateSubscriptionCheckout_CleanupWithDuplicatedResultIDs() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)
	s.seedFixedPricePlan("plan_cleanup_result_dup", decimal.NewFromInt(50), 0)

	session, draftSub, draft := s.seedPayFirstSubscriptionCheckout("plan_cleanup_result_dup")
	session.Result = domainCheckout.ToJSONBCheckoutResult(&types.CheckoutResult{
		CreateSubscriptionResult: &types.CreateSubscriptionResult{
			SubscriptionID: draftSub.ID,
			InvoiceID:      draft.ID,
			PaymentID:      *session.CheckoutPaymentID,
		},
	})
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Update(ctx, session))

	checkoutSvc := &checkoutSessionService{ServiceParams: subService.ServiceParams}
	s.Require().NoError(checkoutSvc.cleanupCheckoutSession(ctx, session, nil, false))

	archived, err := s.GetStores().SubscriptionRepo.Get(ctx, draftSub.ID)
	s.Require().NoError(err)
	s.Equal(types.StatusArchived, archived.Status)

	payment, err := s.GetStores().PaymentRepo.Get(ctx, *session.CheckoutPaymentID)
	s.Require().NoError(err)
	s.Equal(types.StatusArchived, payment.Status)

	archivedDraft, err := s.GetStores().InvoiceRepo.Get(ctx, draft.ID)
	s.Require().NoError(err)
	s.Equal(types.StatusDeleted, archivedDraft.Status)

	cleaned, err := s.GetStores().CheckoutSessionRepo.Get(ctx, session.ID)
	s.Require().NoError(err)
	s.Equal(types.CheckoutStatusExpired, cleaned.CheckoutStatus)
}

// Legacy sessions keep ids only in Result; cleanup must still archive the draft.
func (s *SubscriptionServiceSuite) TestCreateSubscriptionCheckout_CleanupLegacyResultShape() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)
	s.seedFixedPricePlan("plan_cleanup_legacy", decimal.NewFromInt(50), 0)

	session, draftSub, draft := s.seedPayFirstSubscriptionCheckout("plan_cleanup_legacy")
	session.Configuration = domainCheckout.ToJSONBCheckoutConfiguration(types.CheckoutConfiguration{
		CreateSubscriptionParams: &types.CreateSubscriptionParams{
			PlanID:        "plan_cleanup_legacy",
			Currency:      "usd",
			BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		},
	})
	session.Result = domainCheckout.ToJSONBCheckoutResult(&types.CheckoutResult{
		CreateSubscriptionResult: &types.CreateSubscriptionResult{
			SubscriptionID: draftSub.ID,
			InvoiceID:      draft.ID,
			PaymentID:      *session.CheckoutPaymentID,
		},
	})
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Update(ctx, session))

	checkoutSvc := &checkoutSessionService{ServiceParams: subService.ServiceParams}
	s.Require().NoError(checkoutSvc.cleanupCheckoutSession(ctx, session, nil, false))

	archived, err := s.GetStores().SubscriptionRepo.Get(ctx, draftSub.ID)
	s.Require().NoError(err)
	s.Equal(types.StatusArchived, archived.Status)

	cleaned, err := s.GetStores().CheckoutSessionRepo.Get(ctx, session.ID)
	s.Require().NoError(err)
	s.Equal(types.CheckoutStatusExpired, cleaned.CheckoutStatus)
}

// Ordering guard. The end state is identical whichever way round these run, so this
// asserts the thing that actually differs: when the invoice step fails, the payment must
// still be unsettled. Settling first would strand a SUCCEEDED payment against an
// unfinalized invoice — the gateway sync skips SUCCEEDED rows and the already-SUCCEEDED
// webhook guard blocks replays, so nothing could repair it.
func (s *SubscriptionServiceSuite) TestCreateSubscriptionCheckout_InvoiceFailureLeavesPaymentUnsettled() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)
	s.seedFixedPricePlan("plan_finalize_guard", decimal.NewFromInt(50), 0)

	session, _, _ := s.seedPayFirstSubscriptionCheckout("plan_finalize_guard")
	paymentID := *session.CheckoutPaymentID

	before, err := s.GetStores().PaymentRepo.Get(ctx, paymentID)
	s.Require().NoError(err)
	s.Require().NotEqual(types.PaymentStatusSucceeded, before.PaymentStatus)

	checkoutSvc := &checkoutSessionService{ServiceParams: subService.ServiceParams}
	err = checkoutSvc.finalizeCheckoutInvoiceAndPayment(ctx, session.ID, "inv_does_not_exist", paymentID,
		&types.CheckoutProviderResult{ProviderPaymentIntentID: "pay_never_collected"})
	s.Require().Error(err, "an unresolvable invoice must abort before the payment is touched")

	after, err := s.GetStores().PaymentRepo.Get(ctx, paymentID)
	s.Require().NoError(err)
	s.Equal(before.PaymentStatus, after.PaymentStatus,
		"the payment must not settle when the invoice step fails")
	s.Nil(after.GatewayPaymentID, "no transaction may be claimed by a failed finalize")

	attempts, err := s.GetStores().PaymentRepo.ListAttempts(ctx, paymentID)
	s.NoError(err)
	s.Empty(attempts, "a payment that never settled must not carry a succeeded attempt")
}

// Happy path: the invoice ends finalized AND reconciled, the payment settled, and the
// collecting transaction is recorded once in the attempt ledger.
func (s *SubscriptionServiceSuite) TestCreateSubscriptionCheckout_FinalizeSettlesAndReconciles() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)
	s.seedFixedPricePlan("plan_finalize_order", decimal.NewFromInt(50), 0)

	session, _, draft := s.seedPayFirstSubscriptionCheckout("plan_finalize_order")
	paymentID := *session.CheckoutPaymentID

	checkoutSvc := &checkoutSessionService{ServiceParams: subService.ServiceParams}
	s.Require().NoError(checkoutSvc.finalizeCheckoutInvoiceAndPayment(ctx, session.ID, draft.ID, paymentID,
		&types.CheckoutProviderResult{ProviderPaymentIntentID: "pay_order_001"}))

	settled, err := s.GetStores().PaymentRepo.Get(ctx, paymentID)
	s.Require().NoError(err)
	s.Equal(types.PaymentStatusSucceeded, settled.PaymentStatus)
	s.Equal("pay_order_001", lo.FromPtr(settled.GatewayPaymentID))

	attempts, err := s.GetStores().PaymentRepo.ListAttempts(ctx, paymentID)
	s.Require().NoError(err)
	s.Require().Len(attempts, 1, "the settling charge must appear in the attempt ledger")
	s.Equal(types.PaymentStatusSucceeded, attempts[0].PaymentStatus)

	inv, err := s.GetStores().InvoiceRepo.Get(ctx, draft.ID)
	s.Require().NoError(err)
	s.Equal(types.InvoiceStatusFinalized, inv.InvoiceStatus)
	s.Equal(types.PaymentStatusSucceeded, inv.PaymentStatus, "the invoice must end reconciled")
}

// Re-delivery must be safe: the checkout reconcile passes a nil amount, which is absolute
// (AmountPaid = AmountDue) rather than additive, so replaying cannot overpay the invoice.
func (s *SubscriptionServiceSuite) TestCreateSubscriptionCheckout_FinalizeIsReplaySafe() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)
	s.seedFixedPricePlan("plan_finalize_replay", decimal.NewFromInt(50), 0)

	session, _, draft := s.seedPayFirstSubscriptionCheckout("plan_finalize_replay")
	paymentID := *session.CheckoutPaymentID
	checkoutSvc := &checkoutSessionService{ServiceParams: subService.ServiceParams}
	res := &types.CheckoutProviderResult{ProviderPaymentIntentID: "pay_replay_001"}

	s.Require().NoError(checkoutSvc.finalizeCheckoutInvoiceAndPayment(ctx, session.ID, draft.ID, paymentID, res))
	first, err := s.GetStores().InvoiceRepo.Get(ctx, draft.ID)
	s.Require().NoError(err)

	s.Require().NoError(checkoutSvc.finalizeCheckoutInvoiceAndPayment(ctx, session.ID, draft.ID, paymentID, res))
	again, err := s.GetStores().InvoiceRepo.Get(ctx, draft.ID)
	s.Require().NoError(err)

	s.True(first.AmountPaid.Equal(again.AmountPaid), "replay must not change amount_paid")
	s.Equal(types.PaymentStatusSucceeded, again.PaymentStatus, "replay must not flip to OVERPAID")
}

// A session that completed and only later expired must leave the live subscription alone.
func (s *SubscriptionServiceSuite) TestCreateSubscriptionCheckout_CleanupSkipsActivatedSubscription() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)
	s.seedFixedPricePlan("plan_cleanup_active", decimal.NewFromInt(50), 0)

	session, draftSub, _ := s.seedPayFirstSubscriptionCheckout("plan_cleanup_active")

	draftSub.SubscriptionStatus = types.SubscriptionStatusActive
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, draftSub))

	checkoutSvc := &checkoutSessionService{ServiceParams: subService.ServiceParams}
	s.Require().NoError(checkoutSvc.cleanupCheckoutSession(ctx, session, nil, false))

	live, err := s.GetStores().SubscriptionRepo.Get(ctx, draftSub.ID)
	s.Require().NoError(err)
	s.Equal(types.StatusPublished, live.Status, "cleanup must not archive an activated subscription")
	s.Equal(types.SubscriptionStatusActive, live.SubscriptionStatus)
}

func (s *SubscriptionServiceSuite) TestCreateSubscriptionCheckout_CleanupArchivesCreditGrants() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)
	s.seedFixedPricePlan("plan_cleanup_grants", decimal.NewFromInt(50), 0)

	session, draftSub, _ := s.seedPayFirstSubscriptionCheckoutWithGrants("plan_cleanup_grants")

	grants, err := s.GetStores().CreditGrantRepo.List(ctx, &types.CreditGrantFilter{
		QueryFilter:     types.NewNoLimitQueryFilter(),
		SubscriptionIDs: []string{draftSub.ID},
	})
	s.Require().NoError(err)
	s.Require().Len(grants, 1)
	grantID := grants[0].ID
	s.Require().NotNil(s.firstApplicationFor(grantID))

	checkoutSvc := &checkoutSessionService{ServiceParams: subService.ServiceParams}
	s.Require().NoError(checkoutSvc.cleanupCheckoutSession(ctx, session, nil, false))

	published := types.NewNoLimitQueryFilter()
	published.Status = lo.ToPtr(types.StatusPublished)
	remaining, err := s.GetStores().CreditGrantRepo.List(ctx, &types.CreditGrantFilter{
		QueryFilter:     published,
		SubscriptionIDs: []string{draftSub.ID},
	})
	s.Require().NoError(err)
	s.Empty(remaining, "cleanup must archive the draft's credit grants")
	s.Nil(s.firstApplicationFor(grantID), "cleanup must not leave a grant application for the cron")
}

// The other gap this work closes: a checkout-created subscription's credit grants stayed pending
// until the cron happened to sweep them, because completion never processed them at activation.
func (s *SubscriptionServiceSuite) TestCompleteSubscriptionCheckout_ProcessesPendingCreditGrants() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)
	s.seedFixedPricePlan("plan_complete_grants", decimal.NewFromInt(50), 0)

	session, draftSub, _ := s.seedPayFirstSubscriptionCheckoutWithGrants("plan_complete_grants")

	grants, err := s.GetStores().CreditGrantRepo.List(ctx, &types.CreditGrantFilter{
		QueryFilter:     types.NewNoLimitQueryFilter(),
		SubscriptionIDs: []string{draftSub.ID},
	})
	s.Require().NoError(err)
	s.Require().Len(grants, 1, "the draft create must have written the grant")

	before := s.firstApplicationFor(grants[0].ID)
	s.Require().NotNil(before)
	s.Require().NotEqual(types.ApplicationStatusApplied, before.ApplicationStatus,
		"the grant must still be unapplied while the subscription is a draft")

	checkoutSvc := &checkoutSessionService{ServiceParams: subService.ServiceParams}
	s.Require().NoError(checkoutSvc.completeSubscriptionCheckout(ctx, session,
		&types.CheckoutProviderResult{ProviderPaymentIntentID: "pay_subs_grants_001"}))

	after := s.firstApplicationFor(grants[0].ID)
	s.Require().NotNil(after)
	s.Equal(types.ApplicationStatusApplied, after.ApplicationStatus,
		"activation must process the pending credit grant instead of leaving it for the cron")
}

// seedPayFirstSubscriptionCheckoutWithGrants is seedPayFirstSubscriptionCheckout with a
// subscription-scoped credit grant attached at create.
func (s *SubscriptionServiceSuite) seedPayFirstSubscriptionCheckoutWithGrants(
	planID string,
) (*domainCheckout.CheckoutSession, *subscription.Subscription, *dto.InvoiceResponse) {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)

	req := s.checkoutCreateRequest(planID)
	req.Checkout = nil
	req.SubscriptionStatus = types.SubscriptionStatusDraft
	req.CreditGrants = []dto.CreateCreditGrantRequest{{
		Name:           "Gated Signup Credits",
		Scope:          types.CreditGrantScopeSubscription,
		Credits:        decimal.NewFromInt(250),
		Cadence:        types.CreditGrantCadenceOneTime,
		ExpirationType: types.CreditGrantExpiryTypeNever,
	}}

	subResp, err := subService.CreateSubscription(ctx, req)
	s.Require().NoError(err)

	draft, skipped, err := buildCheckoutDraftInvoice(ctx, subService.ServiceParams, dto.CreateSubscriptionDraftInvoiceRequest{
		SubscriptionID: subResp.ID,
		PeriodStart:    subResp.CurrentPeriodStart,
		PeriodEnd:      subResp.CurrentPeriodEnd,
	})
	s.Require().NoError(err)
	s.Require().False(skipped)

	checkoutSvc := &checkoutSessionService{ServiceParams: subService.ServiceParams}
	payResp, err := checkoutSvc.createCheckoutPayment(ctx, &draft.Invoice, types.CheckoutPaymentProviderRazorpay)
	s.Require().NoError(err)

	session := &domainCheckout.CheckoutSession{
		ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CHECKOUT_SESSION),
		EnvironmentID:   types.GetEnvironmentID(ctx),
		CustomerID:      subResp.CustomerID,
		Action:          types.CheckoutActionCreateSubscription,
		CheckoutStatus:  types.CheckoutStatusPending,
		PaymentProvider: types.CheckoutPaymentProviderRazorpay,
		Configuration: domainCheckout.ToJSONBCheckoutConfiguration(types.CheckoutConfiguration{
			CreateSubscriptionParams: &types.CreateSubscriptionParams{SubscriptionID: subResp.ID},
		}),
		CheckoutInvoiceID: &draft.ID,
		CheckoutPaymentID: &payResp.ID,
		ExpiresAt:         time.Now().UTC().Add(time.Hour),
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Create(ctx, session))

	return session, subResp.Subscription, draft
}

// activateDraftSubscription is the step both zero-charge creates and paid webhooks share: flip
// DRAFT to ACTIVE and apply the credit grants the draft was holding back. Grants are the part worth
// pinning — they are written at create but stay pending while the subscription is a draft, so an
// activation that forgets them leaves the customer's credits stranded until the cron sweeps.
//
// NOTE: the sibling behaviour — a zero-due invoice being FINALIZED rather than archived, unlike the
// zero-subtotal case — is inlined in CreateSubscription and no longer has a callable seam. Producing
// it needs subtotal > 0 with amount_due == 0, i.e. a real discount, and the in-memory coupon
// machinery applies none at invoice time. That branch is covered by the Postman collection only.
func (s *SubscriptionServiceSuite) TestActivateDraftSubscription_AppliesHeldBackGrants() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)
	s.seedFixedPricePlan("plan_zero_due", decimal.NewFromInt(50), 0)

	req := s.checkoutCreateRequest("plan_zero_due")
	req.Checkout = nil
	req.SubscriptionStatus = types.SubscriptionStatusDraft
	req.CreditGrants = []dto.CreateCreditGrantRequest{{
		Name:           "Discounted Signup Credits",
		Scope:          types.CreditGrantScopeSubscription,
		Credits:        decimal.NewFromInt(100),
		Cadence:        types.CreditGrantCadenceOneTime,
		ExpirationType: types.CreditGrantExpiryTypeNever,
	}}
	subResp, err := subService.CreateSubscription(ctx, req)
	s.Require().NoError(err)
	s.Require().Equal(types.SubscriptionStatusDraft, subResp.SubscriptionStatus)

	grants, err := s.GetStores().CreditGrantRepo.List(ctx, &types.CreditGrantFilter{
		QueryFilter:     types.NewNoLimitQueryFilter(),
		SubscriptionIDs: []string{subResp.ID},
	})
	s.Require().NoError(err)
	s.Require().Len(grants, 1)

	before := s.firstApplicationFor(grants[0].ID)
	s.Require().NotNil(before)
	s.Require().NotEqual(types.ApplicationStatusApplied, before.ApplicationStatus,
		"the grant must still be unapplied while the subscription is a draft")

	s.Require().NoError(subService.activateDraftSubscription(ctx, subResp.Subscription, clock.Now()))

	activated, err := s.GetStores().SubscriptionRepo.Get(ctx, subResp.ID)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusActive, activated.SubscriptionStatus)

	after := s.firstApplicationFor(grants[0].ID)
	s.Require().NotNil(after)
	s.Equal(types.ApplicationStatusApplied, after.ApplicationStatus,
		"activating must apply the grants the draft held back")

	// Replay guard: a second call must be a harmless no-op, not a second application.
	s.Require().NoError(subService.activateDraftSubscription(ctx, activated, clock.Now()))
	s.Equal(types.SubscriptionStatusActive, activated.SubscriptionStatus)
}

// The subscription's collection_method governs FUTURE invoices; the checkout's governs only the
// gated payment. Pinned here because the fallback is easy to lose: without it a link-paid
// subscription takes Validate's own charge_automatically default and would try to auto-charge its
// first renewal against a mandate that was never created. The legacy create-session path stores
// send_invoice, and these two entry points must agree.
//
// Uses the usage-only plan so the create activates immediately — a charging plan would need the
// payment provider, which is unreachable in this suite.
func (s *SubscriptionServiceSuite) TestCreateSubscriptionWithCheckout_CollectionMethodInheritance() {
	tests := []struct {
		name     string
		mutate   func(*dto.CreateSubscriptionRequest)
		expected types.CollectionMethod
	}{
		{
			name:     "checkout with no provider config inherits send_invoice",
			mutate:   func(r *dto.CreateSubscriptionRequest) {},
			expected: types.CollectionMethodSendInvoice,
		},
		{
			name: "checkout config wins over the fallback",
			mutate: func(r *dto.CreateSubscriptionRequest) {
				r.Checkout.PaymentProviderConfig = &types.CheckoutPaymentProviderConfig{
					CollectionMethod: types.CollectionMethodChargeAutomatically,
				}
			},
			expected: types.CollectionMethodChargeAutomatically,
		},
		{
			name: "an explicit subscription-level choice beats both",
			mutate: func(r *dto.CreateSubscriptionRequest) {
				r.CollectionMethod = lo.ToPtr(types.CollectionMethodChargeAutomatically)
				r.Checkout.PaymentProviderConfig = &types.CheckoutPaymentProviderConfig{
					CollectionMethod: types.CollectionMethodSendInvoice,
				}
			},
			expected: types.CollectionMethodChargeAutomatically,
		},
		{
			name:     "without checkout the default is untouched",
			mutate:   func(r *dto.CreateSubscriptionRequest) { r.Checkout = nil },
			expected: types.CollectionMethodChargeAutomatically,
		},
	}

	for i, tt := range tests {
		s.Run(tt.name, func() {
			planID := fmt.Sprintf("plan_cm_inherit_%d", i)
			s.seedUsageOnlyPlan(planID)

			req := s.checkoutCreateRequest(planID)
			tt.mutate(&req)

			resp, err := s.service.CreateSubscription(s.GetContext(), req)
			s.Require().NoError(err)
			s.Equal(string(tt.expected), resp.CollectionMethod)
		})
	}
}

// ─────────────────────────────────────────────
// Child cascade plumbing
//
// A gated parent create materializes these through grouped_invoicing_children_to_create; the
// inherited shapes are still gated off. These seed the state directly through the repo so the
// cascade can be exercised against every child status independently of how it was produced.
// ─────────────────────────────────────────────

func (s *SubscriptionServiceSuite) seedChildSubscription(
	parent *subscription.Subscription,
	subType types.SubscriptionType,
	status types.SubscriptionStatus,
) *subscription.Subscription {
	ctx := s.GetContext()

	child := &subscription.Subscription{
		ID:                   types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
		CustomerID:           parent.CustomerID,
		PlanID:               parent.PlanID,
		Currency:             parent.Currency,
		SubscriptionStatus:   status,
		SubscriptionType:     subType,
		ParentSubscriptionID: lo.ToPtr(parent.ID),
		BillingAnchor:        parent.BillingAnchor,
		BillingCycle:         parent.BillingCycle,
		StartDate:            parent.StartDate,
		CurrentPeriodStart:   parent.CurrentPeriodStart,
		CurrentPeriodEnd:     parent.CurrentPeriodEnd,
		BillingCadence:       parent.BillingCadence,
		BillingPeriod:        parent.BillingPeriod,
		BillingPeriodCount:   parent.BillingPeriodCount,
		Version:              1,
		EnvironmentID:        parent.EnvironmentID,
		BaseModel:            types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, child))
	return child
}

// seedDraftParent creates a draft parent-typed subscription without going through the gated path.
func (s *SubscriptionServiceSuite) seedDraftParent(planID string) *subscription.Subscription {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)

	req := s.checkoutCreateRequest(planID)
	req.Checkout = nil
	req.SubscriptionStatus = types.SubscriptionStatusDraft
	resp, err := subService.CreateSubscription(ctx, req)
	s.Require().NoError(err)

	resp.Subscription.SubscriptionType = types.SubscriptionTypeParent
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, resp.Subscription))
	return resp.Subscription
}

func (s *SubscriptionServiceSuite) TestChildSubscriptions_DraftFilterVsEveryStatus() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)
	s.seedFixedPricePlan("plan_draft_children_lister", decimal.NewFromInt(50), 0)

	parent := s.seedDraftParent("plan_draft_children_lister")
	inheritedDraft := s.seedChildSubscription(parent, types.SubscriptionTypeInherited, types.SubscriptionStatusDraft)
	groupedDraft := s.seedChildSubscription(parent, types.SubscriptionTypeGroupedInvoicing, types.SubscriptionStatusDraft)
	trialingChild := s.seedChildSubscription(parent, types.SubscriptionTypeGroupedInvoicing, types.SubscriptionStatusTrialing)
	activeChild := s.seedChildSubscription(parent, types.SubscriptionTypeGroupedInvoicing, types.SubscriptionStatusActive)

	drafts, err := subService.childSubscriptions(ctx, parent.ID, types.SubscriptionStatusDraft)
	s.Require().NoError(err)
	draftIDs := lo.Map(drafts, func(c *subscription.Subscription, _ int) string { return c.ID })
	s.ElementsMatch([]string{inheritedDraft.ID, groupedDraft.ID}, draftIDs,
		"the activation cascade takes both inheritance shapes, and only while draft")

	all, err := subService.childSubscriptions(ctx, parent.ID)
	s.Require().NoError(err)
	allIDs := lo.Map(all, func(c *subscription.Subscription, _ int) string { return c.ID })
	s.ElementsMatch([]string{inheritedDraft.ID, groupedDraft.ID, trialingChild.ID, activeChild.ID}, allIDs,
		"cleanup takes every child, whatever status it resolved to")
}

func (s *SubscriptionServiceSuite) TestActivateDraftSubscription_CascadesToDraftChildren() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)
	s.seedFixedPricePlan("plan_activate_cascade", decimal.NewFromInt(50), 0)

	parent := s.seedDraftParent("plan_activate_cascade")
	inheritedChild := s.seedChildSubscription(parent, types.SubscriptionTypeInherited, types.SubscriptionStatusDraft)
	groupedChild := s.seedChildSubscription(parent, types.SubscriptionTypeGroupedInvoicing, types.SubscriptionStatusDraft)

	s.Require().NoError(subService.activateDraftSubscription(ctx, parent, clock.Now()))

	for _, id := range []string{parent.ID, inheritedChild.ID, groupedChild.ID} {
		activated, err := s.GetStores().SubscriptionRepo.Get(ctx, id)
		s.Require().NoError(err)
		s.Equal(types.SubscriptionStatusActive, activated.SubscriptionStatus,
			"payment activates the whole group, not just the parent (%s)", id)
	}
}

// A second webhook delivery must not error, and must not un-activate anything.
func (s *SubscriptionServiceSuite) TestActivateDraftSubscription_CascadeIsIdempotent() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)
	s.seedFixedPricePlan("plan_activate_cascade_replay", decimal.NewFromInt(50), 0)

	parent := s.seedDraftParent("plan_activate_cascade_replay")
	child := s.seedChildSubscription(parent, types.SubscriptionTypeGroupedInvoicing, types.SubscriptionStatusDraft)

	s.Require().NoError(subService.activateDraftSubscription(ctx, parent, clock.Now()))
	s.Require().NoError(subService.activateDraftSubscription(ctx, parent, clock.Now()))

	activated, err := s.GetStores().SubscriptionRepo.Get(ctx, child.ID)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusActive, activated.SubscriptionStatus)
}

func (s *SubscriptionServiceSuite) TestArchiveDraftCheckoutSubscription_CascadesToDraftChildren() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)
	s.seedFixedPricePlan("plan_archive_cascade", decimal.NewFromInt(50), 0)

	parent := s.seedDraftParent("plan_archive_cascade")
	inheritedChild := s.seedChildSubscription(parent, types.SubscriptionTypeInherited, types.SubscriptionStatusDraft)
	groupedChild := s.seedChildSubscription(parent, types.SubscriptionTypeGroupedInvoicing, types.SubscriptionStatusDraft)

	s.Require().NoError(subService.archiveDraftCheckoutSubscription(ctx, parent.ID))

	for _, id := range []string{parent.ID, inheritedChild.ID, groupedChild.ID} {
		archived, err := s.GetStores().SubscriptionRepo.Get(ctx, id)
		s.Require().NoError(err)
		s.Equal(types.StatusArchived, archived.Status,
			"an abandoned checkout must not leave the group behind (%s)", id)
	}
}

// Archiving an abandoned checkout's subscription cancels its commitments' scheduled instalments and archives their
// terms, so the separate-invoice run has nothing left to bill for it.
func (s *SubscriptionServiceSuite) TestArchiveDraftCheckoutSubscription_CancelsBillingTerms() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)

	req := s.inlineCommitmentRequest()
	req.SubscriptionStatus = types.SubscriptionStatusDraft
	committed := &req.Commitments[0]
	committed.Type, committed.Value, committed.CommittedPrice = types.COMMITMENT_TYPE_AMOUNT, decimal.NewFromInt(100), nil
	committed.Binding = lo.ToPtr(true)
	committed.CollectionMethod = lo.ToPtr(types.CommitmentCollectionBillingTerms)
	committed.InstalmentInvoicing = lo.ToPtr(types.InstalmentDeliverySeparateInvoice)
	committed.BillingTerms = upfrontPlusRemainder()

	resp, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)
	s.Require().Equal(types.SubscriptionStatusDraft, resp.SubscriptionStatus)

	commitments, err := s.GetStores().CommitmentRepo.List(ctx, commitment.NewNoLimitFilter())
	s.Require().NoError(err)
	s.Require().Len(commitments, 1)
	owner := commitments[0].ID

	ownedBy := &billingterm.InstalmentFilter{OwnerType: types.BillingTermOwnerCommitment, OwnerIDs: []string{owner}}
	scheduled, err := s.GetStores().BillingInstalmentRepo.List(ctx, ownedBy)
	s.Require().NoError(err)
	s.Require().NotEmpty(scheduled)

	publisher := s.GetWebhookPublisher().(*testutil.InMemoryWebhookPublisher)
	publisher.Reset()
	s.Require().NoError(subService.archiveDraftCheckoutSubscription(ctx, resp.ID))

	instalments, err := s.GetStores().BillingInstalmentRepo.List(ctx, ownedBy)
	s.Require().NoError(err)
	s.Len(instalments, len(scheduled))
	for _, inst := range instalments {
		s.Equal(types.InstalmentStatusCancelled, inst.InstalmentStatus, inst.InvoiceLabel)
	}

	terms, err := s.GetStores().BillingTermRepo.List(ctx, types.BillingTermOwnerCommitment, owner)
	s.Require().NoError(err)
	s.Empty(terms, "the archived commitment's terms are archived with it")

	cancelled := lo.FilterMap(publisher.Events(), func(event *types.WebhookEvent, _ int) (string, bool) {
		return event.EntityID, event.EventName == types.WebhookEventBillingInstalmentCancelled
	})
	s.ElementsMatch(lo.Map(scheduled, func(inst *billingterm.Instalment, _ int) string { return inst.ID }), cancelled)
}

// The cascade must stay inert for the standalone subscriptions every existing gated create produces.
func (s *SubscriptionServiceSuite) TestActivateDraftSubscription_StandaloneIsUnchanged() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)
	s.seedFixedPricePlan("plan_activate_standalone", decimal.NewFromInt(50), 0)

	_, draftSub, _ := s.seedPayFirstSubscriptionCheckout("plan_activate_standalone")
	s.Require().NoError(subService.activateDraftSubscription(ctx, draftSub, clock.Now()))

	activated, err := s.GetStores().SubscriptionRepo.Get(ctx, draftSub.ID)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusActive, activated.SubscriptionStatus)
}

// ─────────────────────────────────────────────
// Inline grouped-invoicing children behind the gate
// ─────────────────────────────────────────────

func (s *SubscriptionServiceSuite) seedChildCustomer(externalID string) *customer.Customer {
	ctx := s.GetContext()
	c := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: externalID,
		Name:       externalID,
		Email:      externalID + "@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, c))
	return c
}

func (s *SubscriptionServiceSuite) groupedChildrenOf(parentID string) []*subscription.Subscription {
	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{parentID}
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeGroupedInvoicing}
	children, err := s.GetStores().SubscriptionRepo.List(s.GetContext(), filter)
	s.Require().NoError(err)
	return children
}

// The point of the whole phase: one payment link whose amount covers the parent AND every inline
// seat. Without the draft-aware merge filter the children are invisible and this reads 50.
func (s *SubscriptionServiceSuite) TestCreateSubscriptionWithCheckout_GroupedChildrenArePricedIntoTheDraft() {
	ctx := s.GetContext()
	s.seedFixedPricePlan("plan_grouped_parent", decimal.NewFromInt(50), 0)
	s.seedFixedPricePlan("plan_grouped_seat", decimal.NewFromInt(30), 0)
	s.seedChildCustomer("ext_seat_priced_1")
	s.seedChildCustomer("ext_seat_priced_2")

	idempKey := "create-subscription-grouped-priced-idemp-key"
	s.seedCollidingCheckoutSession(idempKey)

	req := s.checkoutCreateRequest("plan_grouped_parent")
	req.Checkout.IdempotencyKey = &idempKey
	req.Inheritance = &dto.SubscriptionInheritanceConfig{
		GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
			{PlanID: "plan_grouped_seat", ExternalCustomerID: "ext_seat_priced_1"},
			{PlanID: "plan_grouped_seat", ExternalCustomerID: "ext_seat_priced_2"},
		},
	}

	_, err := s.service.CreateSubscription(ctx, req)
	s.Require().Error(err, "expected the seeded idempotency collision to fail session create")

	inv := s.draftInvoiceForPlan("plan_grouped_parent")
	s.Require().NotNil(inv, "the gated create must have priced a draft invoice before opening a session")
	s.True(inv.AmountDue.Equal(decimal.NewFromInt(110)),
		"the locked amount must cover parent (50) + two seats (30 each), got %s", inv.AmountDue)

	full, err := s.GetStores().InvoiceRepo.Get(ctx, inv.ID)
	s.Require().NoError(err)
	s.Equal(string(types.InvoiceBillingReasonSubscriptionCreate), full.BillingReason)
	s.Require().NotNil(full.PeriodStart)
	s.Require().NotNil(full.PeriodEnd)
	s.Require().NotEmpty(full.LineItems)
	for _, li := range full.LineItems {
		s.Require().NotNil(li.PeriodStart)
		s.Require().NotNil(li.PeriodEnd)
		s.True(li.PeriodStart.Equal(*full.PeriodStart),
			"checkout opening line period_start %s must match invoice %s", li.PeriodStart, *full.PeriodStart)
		s.True(li.PeriodEnd.Equal(*full.PeriodEnd),
			"checkout opening line period_end %s must match invoice %s", li.PeriodEnd, *full.PeriodEnd)
	}
}

func (s *SubscriptionServiceSuite) TestCreateSubscriptionWithCheckout_GroupedChildrenAreCreatedDraft() {
	ctx := s.GetContext()
	s.seedFixedPricePlan("plan_grouped_draft_parent", decimal.NewFromInt(50), 0)
	s.seedFixedPricePlan("plan_grouped_draft_seat", decimal.NewFromInt(30), 0)
	s.seedChildCustomer("ext_seat_draft_1")

	idempKey := "create-subscription-grouped-draft-idemp-key"
	s.seedCollidingCheckoutSession(idempKey)

	req := s.checkoutCreateRequest("plan_grouped_draft_parent")
	req.Checkout.IdempotencyKey = &idempKey
	req.Inheritance = &dto.SubscriptionInheritanceConfig{
		GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
			{PlanID: "plan_grouped_draft_seat", ExternalCustomerID: "ext_seat_draft_1"},
		},
	}

	_, err := s.service.CreateSubscription(ctx, req)
	s.Require().Error(err)

	parent := s.subscriptionForPlan("plan_grouped_draft_parent")
	s.Require().NotNil(parent)
	s.Equal(types.SubscriptionTypeParent, parent.SubscriptionType)

	children := s.groupedChildrenOf(parent.ID)
	s.Require().Len(children, 1)
	s.Equal(types.SubscriptionStatusDraft, children[0].SubscriptionStatus,
		"a seat must not go live before the bundle is paid for")
	s.Empty(s.invoicesForSubscription(children[0].ID),
		"the seat's charges belong on the parent's invoice, not its own")
}

// The status relaxation is keyed on the internal grouped_invoicing marker, so the wire-reachable
// inherited shape must still be refused a draft parent.
func (s *SubscriptionServiceSuite) TestPrepareInheritance_InheritedChildUnderDraftParentStillRejected() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)
	s.seedFixedPricePlan("plan_inherited_draft_parent", decimal.NewFromInt(50), 0)

	parent := s.seedDraftParent("plan_inherited_draft_parent")

	req := &dto.CreateSubscriptionRequest{
		Inheritance: &dto.SubscriptionInheritanceConfig{ParentSubscriptionID: parent.ID},
	}
	sub := &subscription.Subscription{CustomerID: s.testData.customer.ID}

	_, _, err := subService.prepareSubscriptionInheritanceForCreate(ctx, req, sub)
	s.Require().Error(err, "an inherited child must not attach to an unpaid draft parent")
	s.Contains(err.Error(), "parent subscription is not active")
}

// A seat whose plan carries a trial resolves to trialing and must not be flattened into a draft
// that would later activate as ACTIVE, destroying the trial.
func (s *SubscriptionServiceSuite) TestCreateSubscriptionWithCheckout_GroupedChildTrialFallsThrough() {
	ctx := s.GetContext()
	s.seedFixedPricePlan("plan_grouped_trial_parent", decimal.NewFromInt(50), 0)
	s.seedFixedPricePlan("plan_grouped_trial_seat", decimal.NewFromInt(30), 14)
	s.seedChildCustomer("ext_seat_trial_1")

	idempKey := "create-subscription-grouped-trial-idemp-key"
	s.seedCollidingCheckoutSession(idempKey)

	req := s.checkoutCreateRequest("plan_grouped_trial_parent")
	req.Checkout.IdempotencyKey = &idempKey
	req.Inheritance = &dto.SubscriptionInheritanceConfig{
		GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
			{PlanID: "plan_grouped_trial_seat", ExternalCustomerID: "ext_seat_trial_1"},
		},
	}

	_, err := s.service.CreateSubscription(ctx, req)
	s.Require().Error(err)

	parent := s.subscriptionForPlan("plan_grouped_trial_parent")
	s.Require().NotNil(parent)
	children := s.groupedChildrenOf(parent.ID)
	s.Require().Len(children, 1)
	s.Equal(types.SubscriptionStatusTrialing, children[0].SubscriptionStatus,
		"a plan-inherited trial on a seat must survive the gate")
}

func (s *SubscriptionServiceSuite) TestCreateSubscriptionWithCheckout_SessionFailureArchivesGroupedChildren() {
	ctx := s.GetContext()
	s.seedFixedPricePlan("plan_grouped_archive_parent", decimal.NewFromInt(50), 0)
	s.seedFixedPricePlan("plan_grouped_archive_seat", decimal.NewFromInt(30), 0)
	s.seedChildCustomer("ext_seat_archive_1")

	idempKey := "create-subscription-grouped-archive-idemp-key"
	s.seedCollidingCheckoutSession(idempKey)

	req := s.checkoutCreateRequest("plan_grouped_archive_parent")
	req.Checkout.IdempotencyKey = &idempKey
	req.Inheritance = &dto.SubscriptionInheritanceConfig{
		GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
			{PlanID: "plan_grouped_archive_seat", ExternalCustomerID: "ext_seat_archive_1"},
		},
	}

	_, err := s.service.CreateSubscription(ctx, req)
	s.Require().Error(err)

	parent := s.subscriptionForPlan("plan_grouped_archive_parent")
	s.Require().NotNil(parent)
	archivedParent, err := s.GetStores().SubscriptionRepo.Get(ctx, parent.ID)
	s.Require().NoError(err)
	s.Equal(types.StatusArchived, archivedParent.Status)

	children := s.groupedChildrenOf(parent.ID)
	s.Require().Len(children, 1, "the seat must exist for its archival to mean anything")
	for _, child := range children {
		archivedChild, err := s.GetStores().SubscriptionRepo.Get(ctx, child.ID)
		s.Require().NoError(err)
		s.Equal(types.StatusArchived, archivedChild.Status,
			"an abandoned checkout must not leave a seat behind")
	}
}

// A seat whose plan carries a trial falls through the gate as trialing rather than draft, so a
// draft-only cleanup would leave it live — entitlements running for a bundle nobody paid for.
func (s *SubscriptionServiceSuite) TestCreateSubscriptionWithCheckout_SessionFailureArchivesTrialingSeat() {
	ctx := s.GetContext()
	s.seedFixedPricePlan("plan_trial_archive_parent", decimal.NewFromInt(50), 0)
	s.seedFixedPricePlan("plan_trial_archive_seat", decimal.NewFromInt(30), 14)
	s.seedChildCustomer("ext_seat_trial_archive")

	idempKey := "create-subscription-trial-archive-idemp-key"
	s.seedCollidingCheckoutSession(idempKey)

	req := s.checkoutCreateRequest("plan_trial_archive_parent")
	req.Checkout.IdempotencyKey = &idempKey
	req.Inheritance = &dto.SubscriptionInheritanceConfig{
		GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
			{PlanID: "plan_trial_archive_seat", ExternalCustomerID: "ext_seat_trial_archive"},
		},
	}

	_, err := s.service.CreateSubscription(ctx, req)
	s.Require().Error(err)

	parent := s.subscriptionForPlan("plan_trial_archive_parent")
	s.Require().NotNil(parent)

	children := s.groupedChildrenOf(parent.ID)
	s.Require().Len(children, 1)
	s.Require().Equal(types.SubscriptionStatusTrialing, children[0].SubscriptionStatus,
		"fixture guard — this test is only meaningful while the seat falls through as trialing")

	archivedChild, err := s.GetStores().SubscriptionRepo.Get(ctx, children[0].ID)
	s.Require().NoError(err)
	s.Equal(types.StatusArchived, archivedChild.Status,
		"a trialing seat must not outlive the abandoned bundle it belongs to")
}

// seedDraftGroupedChild builds a draft grouped_invoicing child that carries real line items, which
// a bare repo insert cannot do — the merge only ever sees a child through its line items.
func (s *SubscriptionServiceSuite) seedDraftGroupedChild(
	parent *subscription.Subscription,
	planID string,
) *subscription.Subscription {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)
	s.seedFixedPricePlan(planID, decimal.NewFromInt(30), 0)

	req := s.checkoutCreateRequest(planID)
	req.Checkout = nil
	req.SubscriptionStatus = types.SubscriptionStatusDraft
	req.StartDate = lo.ToPtr(parent.StartDate)
	resp, err := subService.CreateSubscription(ctx, req)
	s.Require().NoError(err)

	resp.Subscription.SubscriptionType = types.SubscriptionTypeGroupedInvoicing
	resp.Subscription.ParentSubscriptionID = lo.ToPtr(parent.ID)
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, resp.Subscription))
	return resp.Subscription
}

// The merge relaxation is scoped to a draft parent. A live parent's cycle invoice must never pick
// up a draft child left behind by a partial activation — that child was never paid for.
func (s *SubscriptionServiceSuite) TestPrepareSubscriptionInvoiceRequest_ActiveParentIgnoresDraftChildren() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)
	s.seedFixedPricePlan("plan_active_parent_merge", decimal.NewFromInt(50), 0)

	parent := s.seedDraftParent("plan_active_parent_merge")
	draftChild := s.seedDraftGroupedChild(parent, "plan_active_parent_merge_seat")

	billingSvc := NewBillingService(subService.ServiceParams)
	params := &dto.PrepareSubscriptionInvoiceRequestParams{
		Subscription:   parent,
		PeriodStart:    parent.CurrentPeriodStart,
		PeriodEnd:      parent.CurrentPeriodEnd,
		ReferencePoint: types.ReferencePointPeriodStart,
	}

	gated, err := billingSvc.PrepareSubscriptionInvoiceRequest(ctx, params)
	s.Require().NoError(err)
	s.True(lo.SomeBy(gated.LineItems, func(li dto.CreateInvoiceLineItemRequest) bool {
		return lo.FromPtr(li.SubscriptionID) == draftChild.ID
	}), "a draft parent must price its draft children into the checkout amount")

	parent.SubscriptionStatus = types.SubscriptionStatusActive
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, parent))

	live, err := billingSvc.PrepareSubscriptionInvoiceRequest(ctx, params)
	s.Require().NoError(err)
	s.False(lo.SomeBy(live.LineItems, func(li dto.CreateInvoiceLineItemRequest) bool {
		return lo.FromPtr(li.SubscriptionID) == draftChild.ID
	}), "an active parent must not bill an unpaid draft child on its cycle invoice")
}

// A seat's first period was already covered by the parent's checkout invoice, so activating it
// must not raise one of its own.
func (s *SubscriptionServiceSuite) TestActivateDraftSubscription_GroupedChildGetsNoOwnInvoice() {
	ctx := s.GetContext()
	subService := s.service.(*subscriptionService)
	s.seedFixedPricePlan("plan_seat_no_own_invoice_parent", decimal.NewFromInt(50), 0)

	parent := s.seedDraftParent("plan_seat_no_own_invoice_parent")
	child := s.seedDraftGroupedChild(parent, "plan_seat_no_own_invoice_seat")

	s.Require().NoError(subService.activateDraftSubscription(ctx, parent, clock.Now()))

	activated, err := s.GetStores().SubscriptionRepo.Get(ctx, child.ID)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusActive, activated.SubscriptionStatus)
	s.Empty(s.invoicesForSubscription(child.ID),
		"the seat's charges settled on the parent's invoice; a second one would double-charge")
}

// An explicitly-draft parent is not a gated one: nothing would ever activate its seats, and once
// the parent goes live the merge excludes draft children, so the seats would never be billed.
// Only a checkout-gated create may link a child to a draft parent.
func (s *SubscriptionServiceSuite) TestCreateSubscription_ExplicitDraftParentRejectsGroupedChildren() {
	ctx := s.GetContext()
	s.seedFixedPricePlan("plan_explicit_draft_parent", decimal.NewFromInt(50), 0)
	s.seedFixedPricePlan("plan_explicit_draft_seat", decimal.NewFromInt(30), 0)
	s.seedChildCustomer("ext_seat_explicit_draft")

	req := s.checkoutCreateRequest("plan_explicit_draft_parent")
	req.Checkout = nil
	req.SubscriptionStatus = types.SubscriptionStatusDraft
	req.Inheritance = &dto.SubscriptionInheritanceConfig{
		GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
			{PlanID: "plan_explicit_draft_seat", ExternalCustomerID: "ext_seat_explicit_draft"},
		},
	}

	_, err := s.service.CreateSubscription(ctx, req)
	s.Require().Error(err)
	s.Contains(err.Error(), "parent subscription is not active")
}

// seedMonthlyPriceQuarterlyGroupingPlan registers a plan whose only price is a MONTHLY
// FIXED ADVANCE charge, so a QUARTERLY subscription attaching it spans 3 charge periods.
func (s *SubscriptionServiceSuite) seedMonthlyPriceQuarterlyGroupingPlan(planID string) *price.Price {
	ctx := s.GetContext()

	s.NoError(s.GetStores().PlanRepo.Create(ctx, &plan.Plan{
		ID:        planID,
		Name:      "Monthly Charge Plan",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}))

	p := &price.Price{
		ID:                 "price_" + planID,
		Amount:             decimal.NewFromInt(100),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           planID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, p))
	return p
}

// End to end: create a QUARTERLY subscription carrying a MONTHLY $100 charge, then read the
// invoice it raises. per_charge_period bills 3 monthly line items, per_billing_period bills 1
// covering the quarter, and the invoice total is $300 either way.
func (s *SubscriptionServiceSuite) TestCreateSubscription_LineItemGroupingEndToEnd() {
	tests := []struct {
		name          string
		grouping      types.LineItemGrouping
		wantLineItems int
		// Quantity on each emitted row. A merged row carries the sum, so
		// amount / quantity still reads as the $100 monthly unit price.
		wantQuantityEach string
	}{
		{"per charge period bills each month", types.LineItemGroupingPerChargePeriod, 3, "1"},
		{"per billing period bills the quarter once", types.LineItemGroupingPerBillingPeriod, 1, "3"},
		{"omitted keeps the per charge period default", types.LineItemGrouping(""), 3, "1"},
	}

	for i, tt := range tests {
		s.Run(tt.name, func() {
			ctx := s.GetContext()
			planID := fmt.Sprintf("plan_grouping_e2e_%d", i)
			monthlyPrice := s.seedMonthlyPriceQuarterlyGroupingPlan(planID)

			resp, err := s.service.CreateSubscription(ctx, dto.CreateSubscriptionRequest{
				CustomerID:       s.testData.customer.ID,
				PlanID:           planID,
				Currency:         "usd",
				BillingPeriod:    types.BILLING_PERIOD_QUARTER,
				BillingCycle:     types.BillingCycleAnniversary,
				StartDate:        lo.ToPtr(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
				IncludePriceIDs:  lo.ToPtr([]string{monthlyPrice.ID}),
				LineItemGrouping: tt.grouping,
			})
			s.Require().NoError(err)

			invoices := s.invoicesForSubscription(resp.Subscription.ID)
			s.Require().Len(invoices, 1, "subscription create should raise exactly one invoice")

			inv, err := s.GetStores().InvoiceRepo.Get(ctx, invoices[0].ID)
			s.Require().NoError(err)

			s.Require().Len(inv.LineItems, tt.wantLineItems)
			s.True(inv.AmountDue.Equal(decimal.NewFromInt(300)),
				"invoice total = %s, want 300 under either grouping", inv.AmountDue)

			wantQty := decimal.RequireFromString(tt.wantQuantityEach)
			for _, li := range inv.LineItems {
				s.True(li.Quantity.Equal(wantQty), "line item quantity = %s, want %s", li.Quantity, wantQty)
				unitPrice := li.Amount.Div(li.Quantity)
				s.True(unitPrice.Equal(decimal.NewFromInt(100)),
					"amount/quantity = %s, want the 100 monthly unit price", unitPrice)
			}
		})
	}
}

// An empty include list attaches no plan prices, so a plan without prices can carry a subscription made of
// line items alone.
func (s *SubscriptionServiceSuite) TestCreateSubscription_PlanWithoutPricesAndEmptyIncludeList() {
	ctx := s.GetContext()
	planID := "plan_without_prices"
	s.NoError(s.GetStores().PlanRepo.Create(ctx, &plan.Plan{ID: planID, Name: "No prices", BaseModel: types.GetDefaultBaseModel(ctx)}))

	resp, err := s.service.CreateSubscription(ctx, dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             planID,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingCycle:       types.BillingCycleAnniversary,
		StartDate:          lo.ToPtr(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
		SubscriptionStatus: types.SubscriptionStatusDraft,
		IncludePriceIDs:    lo.ToPtr([]string{}),
		LineItems: []dto.CreateSubscriptionLineItemRequest{{
			Price: &dto.SubscriptionPriceCreateRequest{
				Type:               types.PRICE_TYPE_FIXED,
				PriceUnitType:      types.PRICE_UNIT_TYPE_FIAT,
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BillingModel:       types.BILLING_MODEL_FLAT_FEE,
				InvoiceCadence:     types.InvoiceCadenceAdvance,
				Amount:             lo.ToPtr(decimal.NewFromInt(100)),
			},
		}},
	})
	s.Require().NoError(err)

	items, err := s.GetStores().SubscriptionLineItemRepo.ListBySubscription(ctx, resp.Subscription)
	s.Require().NoError(err)
	s.Require().Len(items, 1, "only the inline line item, no plan prices")
	s.Equal(planID, resp.Subscription.PlanID)
	linePrice, err := s.GetStores().PriceRepo.Get(ctx, items[0].PriceID)
	s.Require().NoError(err)
	s.Equal(types.PRICE_ENTITY_TYPE_SUBSCRIPTION, linePrice.EntityType)
	s.True(linePrice.Amount.Equal(decimal.NewFromInt(100)), "price amount = %s, want 100", linePrice.Amount)
}

// A plan price already scheduled to end gives the new line item that end date, so it does not
// stay live next to the price that replaces it. A subscription or phase ending earlier still wins,
// and a price that has ended before the line item would start gets no line item.
func (s *SubscriptionServiceSuite) TestCreateSubscription_LineItemInheritsPriceEndDate() {
	ctx := s.GetContext()
	planID := "plan_price_end_date"
	s.seedFixedPricePlan(planID, decimal.NewFromInt(10), 0)

	cutover := time.Now().UTC().AddDate(0, 0, 7).Truncate(time.Second)
	endingPrice, err := s.GetStores().PriceRepo.Get(ctx, "price_"+planID)
	s.Require().NoError(err)
	endingPrice.EndDate = &cutover
	s.Require().NoError(s.GetStores().PriceRepo.Update(ctx, endingPrice, true))

	s.NoError(s.GetStores().PriceRepo.Create(ctx, &price.Price{
		ID:                 "price_" + planID + "_next",
		Amount:             decimal.NewFromInt(20),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           planID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		StartDate:          &cutover,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}))

	lineItemsFor := func(edit func(req *dto.CreateSubscriptionRequest)) []*subscription.SubscriptionLineItem {
		req := s.checkoutCreateRequest(planID)
		req.Checkout = nil
		edit(&req)
		resp, err := s.service.CreateSubscription(ctx, req)
		s.Require().NoError(err)
		items, err := s.GetStores().SubscriptionLineItemRepo.ListBySubscription(ctx, resp.Subscription)
		s.Require().NoError(err)
		sort.Slice(items, func(i, j int) bool { return items[i].StartDate.Before(items[j].StartDate) })
		return items
	}
	forPrice := func(items []*subscription.SubscriptionLineItem, priceID string) []*subscription.SubscriptionLineItem {
		return lo.Filter(items, func(li *subscription.SubscriptionLineItem, _ int) bool { return li.PriceID == priceID })
	}
	endingPriceID, nextPriceID := "price_"+planID, "price_"+planID+"_next"
	now := time.Now().UTC().Truncate(time.Second)

	s.Run("price ending after the subscription starts ends the line item at the cutover", func() {
		items := lineItemsFor(func(req *dto.CreateSubscriptionRequest) {})
		ending, next := forPrice(items, endingPriceID), forPrice(items, nextPriceID)
		s.Require().Len(ending, 1)
		s.Require().Len(next, 1)
		s.True(ending[0].EndDate.Equal(cutover), "the ending price's line item must end at the price's end date")
		s.True(next[0].EndDate.IsZero(), "the replacement price's line item stays open")
		s.True(next[0].StartDate.Equal(cutover), "the replacement price's line item starts at the cutover")
	})

	s.Run("subscription ending before the price keeps its own end date", func() {
		subEnd := cutover.AddDate(0, 0, -2)
		items := lineItemsFor(func(req *dto.CreateSubscriptionRequest) { req.EndDate = &subEnd })
		ending := forPrice(items, endingPriceID)
		s.Require().Len(ending, 1)
		s.True(ending[0].EndDate.Equal(subEnd))
	})

	s.Run("subscription starting after the price ends gets no line item for it", func() {
		subStart := cutover.AddDate(0, 0, 3)
		items := lineItemsFor(func(req *dto.CreateSubscriptionRequest) { req.StartDate = &subStart })
		s.Empty(forPrice(items, endingPriceID), "a price that ended before the line item would start must not be attached")
		next := forPrice(items, nextPriceID)
		s.Require().Len(next, 1)
		s.True(next[0].StartDate.Equal(subStart))
		s.True(next[0].EndDate.IsZero())
	})

	s.Run("later phases apply the price end date too", func() {
		// P1 ends inside phase 1, phase 2 spans the cutover, phase 3 starts after it
		phase2Start, phase3Start := cutover.AddDate(0, 0, -3), cutover.AddDate(0, 0, 3)
		items := lineItemsFor(func(req *dto.CreateSubscriptionRequest) {
			req.StartDate = &now
			req.Phases = []dto.SubscriptionPhaseCreateRequest{
				{StartDate: now, EndDate: &phase2Start},
				{StartDate: phase2Start, EndDate: &phase3Start},
				{StartDate: phase3Start},
			}
		})
		ending := forPrice(items, endingPriceID)
		s.Require().Len(ending, 2, "phase 3 starts after the price ends, so only phases 1 and 2 get a line item for it")
		s.True(ending[0].EndDate.Equal(phase2Start), "phase 1 ends before the price, so it keeps the phase end")
		s.True(ending[1].StartDate.Equal(phase2Start))
		s.True(ending[1].EndDate.Equal(cutover), "phase 2 spans the cutover, so its line item ends at the price's end date")
	})
}

func (s *SubscriptionServiceSuite) TestLatestMixedPlanBillsWithoutStoredLines() {
	ctx := s.GetContext()
	p := s.seedFixedPricePlan(types.GenerateUUID(), decimal.NewFromInt(100), 0)
	stored := s.GetStores()
	fixed, err := stored.PriceRepo.Get(ctx, "price_"+p.ID)
	s.Require().NoError(err)
	setup := fixed.CopyWith(ctx, nil)
	setup.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE)
	setup.Amount = decimal.NewFromInt(25)
	setup.BillingPeriod = types.BILLING_PERIOD_ONETIME
	s.Require().NoError(stored.PriceRepo.Create(ctx, setup))
	usage := fixed.CopyWith(ctx, nil)
	usage.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE)
	usage.Type = types.PRICE_TYPE_USAGE
	usage.InvoiceCadence = types.InvoiceCadenceArrear
	usage.Amount = decimal.RequireFromString("0.1")
	usage.MeterID = s.testData.meters.apiCalls.ID
	s.Require().NoError(stored.PriceRepo.Create(ctx, usage))
	quarterly := fixed.CopyWith(ctx, nil)
	quarterly.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE)
	quarterly.BillingPeriod = types.BILLING_PERIOD_QUARTER
	s.Require().NoError(stored.PriceRepo.Create(ctx, quarterly))
	req := s.checkoutCreateRequest(p.ID)
	req.Checkout = nil
	req.PricingMode = types.SubscriptionPricingLatest
	resp, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)
	sub, lines, err := stored.SubscriptionRepo.GetWithLineItems(ctx, resp.ID)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionPricingLatest, sub.PricingMode)
	s.Require().Len(lines, 3)
	for _, line := range lines {
		s.NotEqual(quarterly.ID, line.PriceID)
		s.Equal(resp.ID, subscription.PlanLineOwner(line.ID))
		loaded, err := stored.SubscriptionLineItemRepo.Get(ctx, line.ID)
		s.Require().NoError(err)
		s.Equal(line.PriceID, loaded.PriceID)
	}
	repo := stored.SubscriptionLineItemRepo.(*testutil.InMemorySubscriptionLineItemStore)
	rows, err := repo.InMemoryStore.List(ctx, nil, nil, nil)
	s.Require().NoError(err)
	for _, row := range rows {
		s.NotEqual(resp.ID, row.SubscriptionID)
	}
	archived := &subscription.SubscriptionLineItem{
		ID: types.GenerateUUIDWithPrefix("subsli"), SubscriptionID: "subs_archived",
		PriceID: fixed.ID, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	archived = subscription.NewSubscriptionLineItemBuilder(archived).WithStatus(types.StatusArchived).Build()
	s.Require().NoError(repo.Create(ctx, archived))
	search := types.NewNoLimitSubscriptionLineItemFilter()
	search.Status = lo.ToPtr(types.StatusPublished)
	search.SubscriptionIDs = []string{sub.ID, archived.SubscriptionID}
	page, total, err := repo.ListWithCount(ctx, search)
	s.Require().NoError(err)
	s.Len(page, 3)
	s.Equal(len(page), total)

	bills := s.invoicesForSubscription(resp.ID)
	s.Require().Len(bills, 1)
	s.True(bills[0].AmountDue.Equal(decimal.NewFromInt(125)), "got %s", bills[0].AmountDue)
	s.Require().Len(bills[0].LineItems, 2)
	for _, line := range bills[0].LineItems {
		s.Equal(resp.ID, subscription.PlanLineOwner(lo.FromPtr(line.SubscriptionLineItemID)))
	}
	_, err = s.service.AddSubscriptionLineItem(ctx, sub.ID, dto.CreateSubscriptionLineItemRequest{PriceID: fixed.ID})
	s.True(ierr.IsValidation(err), "expected pricing validation, got %v", err)

	renewed := *sub
	renewed.CurrentPeriodStart = sub.CurrentPeriodEnd
	active, err := repo.ListBySubscription(ctx, &renewed)
	s.Require().NoError(err)
	s.Len(active, 2)
	for _, line := range active {
		s.NotEqual(setup.ID, line.PriceID)
	}
}

func (s *SubscriptionServiceSuite) TestLatestCannotBecomeParentThroughTheChild() {
	ctx := s.GetContext()
	plan := s.seedUsageOnlyPlan(types.GenerateUUID())
	req := s.checkoutCreateRequest(plan.ID)
	req.Checkout = nil
	req.PricingMode = types.SubscriptionPricingLatest
	parent, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)
	s.Require().Equal(types.SubscriptionStatusActive, parent.SubscriptionStatus)

	req.PricingMode = types.SubscriptionPricingManual
	child, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)
	req.Inheritance = &dto.SubscriptionInheritanceConfig{ParentSubscriptionID: parent.ID}
	_, _, err = s.service.(*subscriptionService).prepareSubscriptionInheritanceForCreate(ctx, &req, child.Subscription)
	s.ErrorContains(err, "subscription follows plan prices")

	_, err = s.service.UpdateSubscription(ctx, child.ID, dto.UpdateSubscriptionRequest{ParentSubscriptionID: &parent.ID})
	s.ErrorContains(err, "subscription follows plan prices")
	persisted, err := s.GetStores().SubscriptionRepo.Get(ctx, child.ID)
	s.Require().NoError(err)
	s.Nil(persisted.ParentSubscriptionID)
}

func (s *SubscriptionServiceSuite) TestLatestRejectsCommitmentWritesButAllowsBillingReads() {
	ctx := s.GetContext()
	plan := s.seedUsageOnlyPlan(types.GenerateUUID())
	req := s.checkoutCreateRequest(plan.ID)
	req.Checkout = nil
	req.PricingMode = types.SubscriptionPricingLatest
	sub, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)
	params := s.service.(*subscriptionService).ServiceParams
	commitments := newCommitmentService(params)
	cc, err := commitments.loadCommitmentContext(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(cc.Lines, 1)
	term := validReq(sub.ID, cc.Lines[0].PriceID)
	term.StartDate = sub.StartDate
	term.EndDate = lo.ToPtr(sub.StartDate.AddDate(1, 0, 0))
	_, err = commitments.Preview(ctx, term)
	s.Require().ErrorContains(err, "subscription follows plan prices")
	_, err = commitments.Create(ctx, term)
	s.Require().ErrorContains(err, "subscription follows plan prices")
}

func (s *SubscriptionServiceSuite) TestLatestRejectsSeatChangeInPreviewAndExecution() {
	ctx := s.GetContext()
	plan := s.seedFixedPricePlan(types.GenerateUUID(), decimal.NewFromInt(100), 0)
	req := s.checkoutCreateRequest(plan.ID)
	req.Checkout = nil
	req.PricingMode = types.SubscriptionPricingLatest
	sub, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)
	modify := NewSubscriptionModificationService(s.service.(*subscriptionService).ServiceParams)
	s.Require().Len(sub.LineItems, 1)
	lineID := sub.LineItems[0].ID
	change := dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeQuantityChange,
		QuantityChangeParams: &dto.SubModifyQuantityChangeRequest{
			LineItems: []dto.LineItemQuantityChange{{ID: lineID, Quantity: decimal.NewFromInt(3)}},
		},
	}
	_, err = modify.Preview(ctx, sub.ID, change)
	s.Require().ErrorContains(err, "subscription follows plan prices")
	_, err = modify.Execute(ctx, sub.ID, change)
	s.Require().ErrorContains(err, "subscription follows plan prices")
	line, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, lineID)
	s.Require().NoError(err)
	s.True(line.Quantity.Equal(decimal.NewFromInt(1)))
	s.Require().Len(s.invoicesForSubscription(sub.ID), 1)
}

func (s *SubscriptionServiceSuite) TestLatestCanCancelAndRetainInvoiceReferences() {
	ctx := s.GetContext()
	p := s.seedFixedPricePlan(types.GenerateUUID(), decimal.NewFromInt(100), 0)
	req := s.checkoutCreateRequest(p.ID)
	req.Checkout = nil
	req.PricingMode = types.SubscriptionPricingLatest
	req.StartDate = lo.ToPtr(clock.Now().UTC().AddDate(0, 0, -3).Truncate(time.Second))
	resp, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)
	bills := s.invoicesForSubscription(resp.ID)
	s.Require().Len(bills, 1)
	s.Require().Len(bills[0].LineItems, 1)
	ref := lo.FromPtr(bills[0].LineItems[0].SubscriptionLineItemID)
	_, err = s.service.CancelSubscription(ctx, resp.ID, &dto.CancelSubscriptionRequest{
		CancellationType:  types.CancellationTypeImmediate,
		ProrationBehavior: types.ProrationBehaviorCreateProrations,
	})
	s.Require().NoError(err)
	cancelled, err := s.GetStores().SubscriptionRepo.Get(ctx, resp.ID)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusCancelled, cancelled.SubscriptionStatus)
	line, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, ref)
	s.Require().NoError(err)
	s.Require().NotNil(cancelled.EndDate)
	s.True(line.EndDate.Equal(*cancelled.EndDate))
}

func (s *SubscriptionServiceSuite) TestLatestRefusesEarlyPrepayment() {
	ctx := s.GetContext()
	plan := s.seedFixedPricePlan(types.GenerateUUID(), decimal.NewFromInt(100), 0)
	req := s.checkoutCreateRequest(plan.ID)
	req.Checkout = nil
	req.PricingMode = types.SubscriptionPricingLatest
	req.StartDate = lo.ToPtr(clock.Now().AddDate(0, 0, 7))
	_, err := s.service.CreateSubscription(ctx, req)
	s.True(ierr.IsValidation(err), "future prepayment must wait for the opening, got %v", err)

	req.SubscriptionStatus = types.SubscriptionStatusDraft
	draft, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)
	_, err = s.service.ActivateDraftSubscription(ctx, draft.ID, dto.ActivateDraftSubscriptionRequest{StartDate: req.StartDate})
	s.True(ierr.IsValidation(err), "activation must not prepay a future opening, got %v", err)
	s.Empty(s.invoicesForSubscription(draft.ID))
}

func (s *SubscriptionServiceSuite) TestLatestRefusesThresholdOnUsageOnlyPlan() {
	plan := s.seedUsageOnlyPlan(types.GenerateUUID())
	req := s.checkoutCreateRequest(plan.ID)
	req.Checkout = nil
	req.PricingMode = types.SubscriptionPricingLatest
	req.AutoInvoiceThreshold = lo.ToPtr(decimal.NewFromInt(50))
	_, err := s.service.CreateSubscription(s.GetContext(), req)
	s.True(ierr.IsValidation(err), "a later fixed charge would invalidate threshold billing, got %v", err)
}

func (s *SubscriptionServiceSuite) TestLatestRefusesCustomTermsBeforeCreate() {
	p := s.seedFixedPricePlan(types.GenerateUUID(), decimal.NewFromInt(100), 0)
	for _, tc := range []struct {
		name   string
		modify func(*dto.CreateSubscriptionRequest)
	}{
		{"explicit exclusion", func(r *dto.CreateSubscriptionRequest) { r.IncludePriceIDs = &[]string{} }},
		{"quantity", func(r *dto.CreateSubscriptionRequest) {
			r.OverrideLineItems = []dto.OverrideLineItemRequest{{PriceID: "price_" + p.ID, Quantity: lo.ToPtr(decimal.NewFromInt(3))}}
		}},
		{"line coupon", func(r *dto.CreateSubscriptionRequest) {
			r.SubscriptionCoupons = []dto.SubscriptionCouponInput{{CouponCode: "discount", PriceID: lo.ToPtr("price_" + p.ID)}}
		}},
		{"unknown mode", func(r *dto.CreateSubscriptionRequest) { r.PricingMode = "pinned" }},
	} {
		s.Run(tc.name, func() {
			req := s.checkoutCreateRequest(p.ID)
			req.Checkout = nil
			req.PricingMode = types.SubscriptionPricingLatest
			tc.modify(&req)
			_, err := s.service.CreateSubscription(s.GetContext(), req)
			s.True(ierr.IsValidation(err), "expected pricing validation, got %v", err)
		})
	}
}

func (s *SubscriptionServiceSuite) TestLatestCheckoutRechecksPublishedOpening() {
	ctx := s.GetContext()
	p := s.seedUsageOnlyPlan(types.GenerateUUID())
	req := s.checkoutCreateRequest(p.ID)
	req.Checkout = nil
	req.SubscriptionStatus = types.SubscriptionStatusDraft
	req.PricingMode = types.SubscriptionPricingLatest
	req.StartDate = lo.ToPtr(clock.Now().AddDate(0, 0, 7))
	draft, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)

	svc := s.service.(*subscriptionService)
	opening := dto.CreateSubscriptionDraftInvoiceRequest{
		SubscriptionID: draft.ID,
		PeriodStart:    draft.CurrentPeriodStart,
		PeriodEnd:      draft.CurrentPeriodEnd,
	}
	_, skipped, err := buildCheckoutDraftInvoice(ctx, svc.ServiceParams, opening)
	s.Require().NoError(err)
	s.Require().True(skipped)
	invoicesBefore := s.invoicesForSubscription(draft.ID)

	fixedPlan := s.seedFixedPricePlan(types.GenerateUUID(), decimal.NewFromInt(100), 0)
	fixed, err := s.GetStores().PriceRepo.Get(ctx, "price_"+fixedPlan.ID)
	s.Require().NoError(err)
	fixed = fixed.CopyWith(ctx, &price.PriceCloneOverrides{
		ID:       lo.ToPtr(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE)),
		EntityID: &p.ID,
	})
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, fixed))

	inv, _, err := buildCheckoutDraftInvoice(ctx, svc.ServiceParams, opening)
	s.Require().True(ierr.IsValidation(err), "expected future prepayment rejection, got %v", err)
	s.Nil(inv)
	s.Equal(invoicesBefore, s.invoicesForSubscription(draft.ID))

	// The same publication can land after the invoice was skipped but before activation.
	err = svc.activateCheckoutDraft(ctx, draft.Subscription, clock.Now())
	s.Require().True(ierr.IsValidation(err), "expected rejection at activation, got %v", err)
	stored, err := svc.SubRepo.Get(ctx, draft.ID)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusDraft, stored.SubscriptionStatus)
}

func (s *SubscriptionServiceSuite) TestLatestDraftActivationKeepsConcurrentCancellationEdit() {
	ctx := s.GetContext()
	plan := s.seedUsageOnlyPlan(types.GenerateUUID())
	req := s.checkoutCreateRequest(plan.ID)
	req.Checkout = nil
	req.SubscriptionStatus = types.SubscriptionStatusDraft
	req.PricingMode = types.SubscriptionPricingLatest
	draft, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)

	// Activation loaded the draft before the update committed, then waited for its row lock.
	stale, err := s.GetStores().SubscriptionRepo.Get(ctx, draft.ID)
	s.Require().NoError(err)
	cutoff := draft.StartDate.AddDate(0, 0, 10)
	_, err = s.service.UpdateSubscription(ctx, draft.ID, dto.UpdateSubscriptionRequest{CancelAt: &cutoff})
	s.Require().NoError(err)
	start := draft.StartDate.Add(-time.Hour)

	var prepared *subscription.Subscription
	svc := s.service.(*subscriptionService)
	err = svc.DB.WithTx(ctx, func(txCtx context.Context) error {
		prepared, err = svc.prepareLatestDraftActivation(txCtx, stale, start)
		return err
	})
	s.Require().NoError(err)
	s.Equal(&cutoff, prepared.CancelAt)
	s.Equal(&cutoff, prepared.EndDate)
	s.Equal(start, prepared.CurrentPeriodStart)
	s.Equal(cutoff, prepared.CurrentPeriodEnd)

	_, err = s.service.ActivateDraftSubscription(ctx, draft.ID, dto.ActivateDraftSubscriptionRequest{StartDate: &cutoff})
	s.Require().True(ierr.IsValidation(err), "expected rejection at the saved cutoff, got %v", err)
	s.Empty(s.invoicesForSubscription(draft.ID))
}

func (s *SubscriptionServiceSuite) TestCheckoutActivationPreservesDraftTermEdits() {
	ctx := s.GetContext()
	for _, mode := range []types.SubscriptionPricingMode{types.SubscriptionPricingManual, types.SubscriptionPricingLatest} {
		s.Run(string(mode), func() {
			plan := s.seedUsageOnlyPlan(types.GenerateUUID())
			req := s.checkoutCreateRequest(plan.ID)
			req.Checkout = nil
			req.SubscriptionStatus = types.SubscriptionStatusDraft
			req.PricingMode = mode
			draft, err := s.service.CreateSubscription(ctx, req)
			s.Require().NoError(err)

			cutoff := draft.StartDate.AddDate(0, 0, 10)
			_, err = s.service.UpdateSubscription(ctx, draft.ID, dto.UpdateSubscriptionRequest{CancelAt: &cutoff})
			s.Require().NoError(err)

			// Checkout completion still holds the snapshot it used for the opening invoice.
			err = s.service.(*subscriptionService).activateDraftSubscription(ctx, draft.Subscription, clock.Now())
			s.Require().NoError(err)
			stored, err := s.GetStores().SubscriptionRepo.Get(ctx, draft.ID)
			s.Require().NoError(err)
			for _, sub := range []*subscription.Subscription{stored, draft.Subscription} {
				s.Equal(types.SubscriptionStatusActive, sub.SubscriptionStatus)
				s.Equal(&cutoff, sub.CancelAt)
				s.Equal(&cutoff, sub.EndDate)
				s.Equal(cutoff, sub.CurrentPeriodEnd)
			}
		})
	}
}

func (s *SubscriptionServiceSuite) TestLatestDraftActivationKeepsTheSignupInstant() {
	ctx := s.GetContext()
	p := s.seedFixedPricePlan(types.GenerateUUID(), decimal.NewFromInt(100), 0)
	req := s.checkoutCreateRequest(p.ID)
	req.Checkout = nil
	req.SubscriptionStatus = types.SubscriptionStatusDraft
	req.PricingMode = types.SubscriptionPricingLatest
	draft, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)

	edge := clock.Now().Truncate(time.Second).Add(-time.Minute)
	created := edge.Add(-time.Minute)
	earlier := subscription.NewSubscriptionBuilder(draft.Subscription).WithCreatedAt(created).Build()
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, earlier))
	base, err := s.GetStores().PriceRepo.Get(ctx, "price_"+p.ID)
	s.Require().NoError(err)
	for _, offset := range []time.Duration{100 * time.Millisecond, 800 * time.Millisecond} {
		fee := base.CopyWith(ctx, nil)
		fee.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE)
		fee.StartDate = lo.ToPtr(edge.Add(offset))
		fee.BillingPeriod = types.BILLING_PERIOD_ONETIME
		fee.Amount = decimal.NewFromInt(offset.Milliseconds())
		s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, fee))
	}
	_, err = s.service.ActivateDraftSubscription(ctx, draft.ID, dto.ActivateDraftSubscriptionRequest{
		StartDate: lo.ToPtr(edge.Add(500 * time.Millisecond)),
	})
	s.Require().NoError(err)
	reloaded, items, err := s.GetStores().SubscriptionRepo.GetWithLineItems(ctx, draft.ID)
	s.Require().NoError(err)
	s.True(reloaded.CreatedAt.Equal(created))
	s.True(reloaded.StartDate.Equal(edge))
	s.Require().Len(items, 2)
	bills := s.invoicesForSubscription(draft.ID)
	s.Require().Len(bills, 1)
	s.True(bills[0].Total.Equal(decimal.NewFromInt(200)), "got %s", bills[0].Total)
}

func (s *SubscriptionServiceSuite) TestLatestSearchLimitsOnlyEligibleOwners() {
	ctx := s.GetContext()
	match := s.seedUsageOnlyPlan(types.GenerateUUID())
	meterID := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_METER)
	usage, err := s.GetStores().PriceRepo.Get(ctx, "price_"+match.ID)
	s.Require().NoError(err)
	usage = usage.CopyWith(ctx, nil)
	usage.MeterID = meterID
	s.Require().NoError(s.GetStores().PriceRepo.Update(ctx, usage, false))
	other := s.seedFixedPricePlan(types.GenerateUUID(), decimal.NewFromInt(20), 0)
	start := clock.Now().Truncate(time.Second)
	var ids []string
	for _, group := range []struct {
		planID   string
		currency string
		period   types.BillingPeriod
		count    int
		size     int
	}{
		{match.ID, "USD", types.BILLING_PERIOD_MONTHLY, 0, 1},
		{other.ID, "usd", types.BILLING_PERIOD_MONTHLY, 1, types.PlanLineOwnerLimit},
		{match.ID, "eur", types.BILLING_PERIOD_MONTHLY, 1, types.PlanLineOwnerLimit},
		{match.ID, "usd", types.BILLING_PERIOD_QUARTER, 1, types.PlanLineOwnerLimit},
		{match.ID, "usd", types.BILLING_PERIOD_MONTHLY, 2, types.PlanLineOwnerLimit},
	} {
		for range group.size {
			id := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION)
			ids = append(ids, id)
			s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, &subscription.Subscription{
				ID:                 id,
				PlanID:             group.planID,
				SubscriptionStatus: types.SubscriptionStatusActive,
				PricingMode:        types.SubscriptionPricingLatest,
				StartDate:          start,
				BillingAnchor:      start,
				BillingPeriod:      group.period,
				BillingPeriodCount: group.count,
				Currency:           group.currency,
				Timezone:           "UTC",
				BaseModel:          types.GetDefaultBaseModel(ctx),
			}))
		}
	}
	for _, tc := range []struct {
		name   string
		filter types.SubscriptionLineItemFilter
		want   int
	}{
		{"addons", types.SubscriptionLineItemFilter{AddonAssociationIDs: []string{"addon"}}, 0},
		{"entity", types.SubscriptionLineItemFilter{EntityType: lo.ToPtr(types.SubscriptionLineItemEntityTypeAddon)}, 0},
		{"archived", types.SubscriptionLineItemFilter{QueryFilter: &types.QueryFilter{Status: lo.ToPtr(types.StatusArchived)}}, 0},
		{"price", types.SubscriptionLineItemFilter{PriceIDs: []string{"price_" + match.ID}}, 1},
		{"meter", types.SubscriptionLineItemFilter{MeterIDs: []string{meterID}}, 1},
		{"price with explicit subscribers", types.SubscriptionLineItemFilter{SubscriptionIDs: ids, PriceIDs: []string{usage.ID}}, 1},
		{"unmatched price", types.SubscriptionLineItemFilter{PriceIDs: []string{"unknown"}}, 0},
	} {
		s.Run(tc.name, func() {
			page, total, err := s.GetStores().SubscriptionLineItemRepo.ListWithCount(ctx, &tc.filter)
			s.Require().NoError(err)
			s.Equal(tc.want, total)
			s.Len(page, tc.want)
		})
	}
}

func (s *SubscriptionServiceSuite) TestLatestDraftStatusRequiresActivation() {
	ctx := s.GetContext()
	plan := s.seedUsageOnlyPlan(types.GenerateUUID())
	req := s.checkoutCreateRequest(plan.ID)
	req.Checkout = nil
	req.PricingMode = types.SubscriptionPricingLatest
	req.SubscriptionStatus = types.SubscriptionStatusDraft
	draft, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)

	for _, status := range []types.SubscriptionStatus{types.SubscriptionStatusActive, types.SubscriptionStatusIncomplete} {
		_, err := s.service.UpdateSubscription(ctx, draft.ID, dto.UpdateSubscriptionRequest{Status: status})
		s.True(ierr.IsValidation(err), "generic update accepted %s: %v", status, err)
	}
	stored, err := s.GetStores().SubscriptionRepo.Get(ctx, draft.ID)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusDraft, stored.SubscriptionStatus)
	s.Empty(s.invoicesForSubscription(draft.ID))

	_, err = s.service.UpdateSubscription(ctx, draft.ID, dto.UpdateSubscriptionRequest{Status: types.SubscriptionStatusDraft})
	s.Require().NoError(err)
	active, err := s.service.ActivateDraftSubscription(ctx, draft.ID, dto.ActivateDraftSubscriptionRequest{StartDate: &draft.StartDate})
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusActive, active.SubscriptionStatus)
}

func (s *SubscriptionServiceSuite) TestLatestPaidCheckoutMustFitTerm() {
	ctx := s.GetContext()
	for _, tc := range []struct {
		name string
		term time.Duration
		cfg  *types.CheckoutPaymentProviderConfig
	}{
		{"link fits but grace does not", 22 * time.Minute, nil},
		{"custom link", time.Hour, &types.CheckoutPaymentProviderConfig{LinkExpiry: &types.Duration{Value: 2, Unit: types.DurationUnitHour}}},
		{"saved card settlement", 2 * 24 * time.Hour, &types.CheckoutPaymentProviderConfig{CollectionMethod: types.CollectionMethodChargeAutomatically, PaymentMethod: types.PaymentMethodTypeCard}},
		{"automatic method selection", 4 * 24 * time.Hour, &types.CheckoutPaymentProviderConfig{CollectionMethod: types.CollectionMethodChargeAutomatically}},
		{"saved mandate settlement", 4 * 24 * time.Hour, &types.CheckoutPaymentProviderConfig{CollectionMethod: types.CollectionMethodChargeAutomatically, PaymentMethod: types.PaymentMethodTypeENACH}},
	} {
		s.Run(tc.name, func() {
			plan := s.seedFixedPricePlan(types.GenerateUUID(), decimal.NewFromInt(100), 0)
			req := s.checkoutCreateRequest(plan.ID)
			req.PricingMode = types.SubscriptionPricingLatest
			req.Checkout.PaymentProviderConfig = tc.cfg
			req.EndDate = lo.ToPtr(clock.Now().Add(tc.term))

			_, err := s.service.CreateSubscription(ctx, req)
			s.Require().True(ierr.IsValidation(err), "expected term rejection before checkout, got %v", err)
			s.Require().ErrorContains(err, "checkout")
			subs, err := s.GetStores().SubscriptionRepo.List(ctx, &types.SubscriptionFilter{PlanID: plan.ID, QueryFilter: types.NewNoLimitQueryFilter()})
			s.Require().NoError(err)
			s.Require().Len(subs, 1)
			s.Equal(types.StatusArchived, subs[0].Status)
			bills := s.invoicesForSubscription(subs[0].ID)
			s.Require().Len(bills, 1)
			s.Equal(types.StatusDeleted, bills[0].Status)
			sessions, err := s.GetStores().CheckoutSessionRepo.List(ctx, &types.CheckoutSessionFilter{
				QueryFilter:   types.NewNoLimitQueryFilter(),
				Configuration: &types.CheckoutConfigurationFilter{SubscriptionID: subs[0].ID},
			})
			s.Require().NoError(err)
			s.Empty(sessions)
		})
	}

	for _, planID := range []string{
		s.seedUsageOnlyPlan(types.GenerateUUID()).ID,
		s.seedFixedPricePlan(types.GenerateUUID(), decimal.Zero, 0).ID,
	} {
		req := s.checkoutCreateRequest(planID)
		req.PricingMode = types.SubscriptionPricingLatest
		req.EndDate = lo.ToPtr(clock.Now().Add(10 * time.Minute))
		active, err := s.service.CreateSubscription(ctx, req)
		s.Require().NoError(err)
		s.Equal(types.SubscriptionStatusActive, active.SubscriptionStatus)
		s.Nil(active.CheckoutSession)
	}
}

func (s *SubscriptionServiceSuite) TestLatestPendingCheckoutProtectsDraftEnd() {
	ctx := s.GetContext()
	for _, status := range types.ActiveCheckoutStatuses() {
		s.Run(string(status), func() {
			plan := s.seedFixedPricePlan(types.GenerateUUID(), decimal.NewFromInt(100), 0)
			req := s.checkoutCreateRequest(plan.ID)
			req.PricingMode = types.SubscriptionPricingLatest
			req.SubscriptionStatus = types.SubscriptionStatusDraft
			req.Checkout = nil
			sub, err := s.service.CreateSubscription(ctx, req)
			s.Require().NoError(err)

			checkout := dto.PayFirstCheckoutRequest{
				Action:   types.CheckoutActionCreateSubscription,
				Checkout: s.razorpayCheckoutParams(),
				Configuration: types.CheckoutConfiguration{
					CreateSubscriptionParams: &types.CreateSubscriptionParams{SubscriptionID: sub.ID},
				},
			}
			session := checkout.ToCheckoutSession(ctx, sub.CustomerID)
			session.CheckoutStatus = status
			checkoutService := &checkoutSessionService{ServiceParams: s.service.(*subscriptionService).ServiceParams}

			// A term edit can win the row lock before the initiated session is saved.
			_, err = s.service.UpdateSubscription(ctx, sub.ID, dto.UpdateSubscriptionRequest{CancelAt: &session.ExpiresAt})
			s.Require().NoError(err)
			err = checkoutService.createPayFirstSession(ctx, session)
			s.Require().True(ierr.IsValidation(err), "published a session that outlives the edited term: %v", err)

			_, err = s.service.UpdateSubscription(ctx, sub.ID, dto.UpdateSubscriptionRequest{CancelAtPeriodEnd: lo.ToPtr(false)})
			s.Require().NoError(err)
			s.Require().NoError(checkoutService.createPayFirstSession(ctx, session))

			_, err = s.service.UpdateSubscription(ctx, sub.ID, dto.UpdateSubscriptionRequest{CancelAt: &session.ExpiresAt})
			s.True(ierr.IsValidation(err), "accepted cutoff at session expiry: %v", err)
			saved, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
			s.Require().NoError(err)
			s.Nil(saved.EndDate)

			_, err = s.service.UpdateSubscription(ctx, sub.ID, dto.UpdateSubscriptionRequest{CancelAt: lo.ToPtr(session.ExpiresAt.Add(time.Second))})
			s.Require().NoError(err)
		})
	}
}

func (s *SubscriptionServiceSuite) TestLatestCheckoutCompletionRespectsTerm() {
	ctx := s.GetContext()
	service := NewCheckoutSessionService(s.service.(*subscriptionService).ServiceParams)
	for _, tc := range []struct {
		name       string
		endsIn     time.Duration
		expired    bool
		wantStatus types.CheckoutStatus
	}{
		{"valid payment activates the draft", 2 * time.Hour, false, types.CheckoutStatusCompleted},
		{"subscription term ended", -time.Minute, false, types.CheckoutStatusExpired},
		{"session expired during a live term", 2 * time.Hour, true, types.CheckoutStatusExpired},
	} {
		s.Run(tc.name, func() {
			plan := s.seedFixedPricePlan(types.GenerateUUID(), decimal.NewFromInt(100), 0)
			req := s.checkoutCreateRequest(plan.ID)
			req.PricingMode = types.SubscriptionPricingLatest
			req.SubscriptionStatus = types.SubscriptionStatusDraft
			req.Checkout = nil
			req.StartDate = lo.ToPtr(clock.Now().Add(-time.Hour))
			req.EndDate = lo.ToPtr(clock.Now().Add(tc.endsIn))
			draft, err := s.service.CreateSubscription(ctx, req)
			s.Require().NoError(err)
			session, inv := s.seedCheckoutForDraft(draft)
			if tc.expired {
				session.CreatedAt = clock.Now().Add(-time.Hour)
				session.ExpiresAt = clock.Now().Add(-time.Minute)
				s.Require().NoError(s.GetStores().CheckoutSessionRepo.Update(ctx, session))
			}

			completionErr := service.CompleteCheckoutSession(ctx, session.ID, &types.CheckoutProviderResult{ProviderPaymentIntentID: "pay_" + session.ID})
			saved, err := s.GetStores().CheckoutSessionRepo.Get(ctx, session.ID)
			s.Require().NoError(err)
			s.Equal(tc.wantStatus, saved.CheckoutStatus)
			sub, err := s.GetStores().SubscriptionRepo.Get(ctx, draft.ID)
			s.Require().NoError(err)
			bill, err := s.GetStores().InvoiceRepo.Get(ctx, inv.ID)
			s.Require().NoError(err)

			if tc.wantStatus == types.CheckoutStatusExpired {
				s.True(ierr.IsAlreadyExists(completionErr), "expected late capture, got %v", completionErr)
				s.Equal(types.SubscriptionStatusDraft, sub.SubscriptionStatus)
				s.Equal(types.StatusArchived, sub.Status)
				s.Equal(types.StatusDeleted, bill.Status)
				return
			}

			s.Require().NoError(completionErr)
			s.Equal(types.SubscriptionStatusActive, sub.SubscriptionStatus)
			s.Equal(types.InvoiceStatusFinalized, bill.InvoiceStatus)
			payment, err := s.GetStores().PaymentRepo.Get(ctx, *session.CheckoutPaymentID)
			s.Require().NoError(err)
			s.Equal(types.PaymentStatusSucceeded, payment.PaymentStatus)
		})
	}
}

type rejectCheckoutPayment struct{ payment.Repository }

func (r rejectCheckoutPayment) Create(context.Context, *payment.Payment) error {
	return ierr.NewError("injected checkout payment failure").Mark(ierr.ErrDatabase)
}

func (s *SubscriptionServiceSuite) TestCreateSubscriptionCheckout_PaymentFailureCleansUpDraft() {
	ctx := s.GetContext()
	plan := s.seedFixedPricePlan(types.GenerateUUID(), decimal.NewFromInt(85), 0)
	svc := &checkoutSessionService{ServiceParams: s.service.(*subscriptionService).ServiceParams}
	svc.PaymentRepo = rejectCheckoutPayment{svc.PaymentRepo}

	session := &domainCheckout.CheckoutSession{
		ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CHECKOUT_SESSION),
		EnvironmentID:   types.GetEnvironmentID(ctx),
		CustomerID:      s.testData.customer.ID,
		Action:          types.CheckoutActionCreateSubscription,
		CheckoutStatus:  types.CheckoutStatusInitiated,
		PaymentProvider: types.CheckoutPaymentProviderRazorpay,
		Configuration: domainCheckout.ToJSONBCheckoutConfiguration(types.CheckoutConfiguration{
			CreateSubscriptionParams: &types.CreateSubscriptionParams{
				PlanID:        plan.ID,
				Currency:      "usd",
				BillingPeriod: types.BILLING_PERIOD_MONTHLY,
			},
		}),
		ExpiresAt: clock.Now().Add(time.Hour),
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(svc.CheckoutSessionRepo.Create(ctx, session))

	err := svc.executeCheckoutAction(ctx, session)
	s.Require().True(ierr.IsDatabase(err), "expected payment creation failure: %v", err)
	s.Require().NotNil(session.Result)
	s.Require().NotNil(session.Result.CreateSubscriptionResult)
	ids := *session.Result.CreateSubscriptionResult
	s.Require().NotEmpty(ids.SubscriptionID)
	s.Require().NotEmpty(ids.InvoiceID)
	s.Require().Empty(ids.PaymentID)

	done, err := svc.terminateCheckoutSession(ctx, session, err, false)
	s.Require().NoError(err)
	s.Require().True(done)

	saved, err := svc.CheckoutSessionRepo.Get(ctx, session.ID)
	s.Require().NoError(err)
	s.Equal(types.CheckoutStatusFailed, saved.CheckoutStatus)

	sub, err := svc.SubRepo.Get(ctx, ids.SubscriptionID)
	s.Require().NoError(err)
	s.Equal(types.StatusArchived, sub.Status)

	inv, err := svc.InvoiceRepo.Get(ctx, ids.InvoiceID)
	s.Require().NoError(err)
	s.Equal(types.StatusDeleted, inv.Status)
}

func (s *SubscriptionServiceSuite) TestLatestOnlyCheckoutCanOwnADraft() {
	ctx := s.GetContext()
	s.GetIntegrationFactory().SetCheckoutProvider(&fakeCheckoutProvider{})
	seedCheckoutConnections(&s.BaseServiceTestSuite)
	p := s.seedFixedPricePlan(types.GenerateUUID(), decimal.NewFromInt(100), 0)
	req := s.checkoutCreateRequest(p.ID)
	req.PricingMode = types.SubscriptionPricingLatest

	sub, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)
	s.Require().Equal(types.SubscriptionStatusDraft, sub.SubscriptionStatus)
	s.Require().NotNil(sub.CheckoutSession)
	s.Require().NotNil(sub.LatestInvoice)
	s.True(sub.LatestInvoice.AmountDue.Equal(decimal.NewFromInt(100)))
	s.Require().Len(sub.LatestInvoice.LineItems, 1)
	s.Equal(sub.ID, subscription.PlanLineOwner(lo.FromPtr(sub.LatestInvoice.LineItems[0].SubscriptionLineItemID)))

	_, err = s.service.UpdateSubscription(ctx, sub.ID, dto.UpdateSubscriptionRequest{Status: types.SubscriptionStatusActive})
	s.True(ierr.IsValidation(err), "generic update bypassed checkout: %v", err)
	_, err = s.service.UpdateSubscription(ctx, sub.ID, dto.UpdateSubscriptionRequest{CancelAt: lo.ToPtr(sub.CurrentPeriodEnd)})
	s.True(ierr.IsValidation(err), "changed the pending checkout term: %v", err)
	_, err = s.service.ActivateDraftSubscription(ctx, sub.ID, dto.ActivateDraftSubscriptionRequest{StartDate: &sub.StartDate})
	s.Require().True(ierr.IsValidation(err), "manual activation bypassed checkout: %v", err)

	checkout := NewCheckoutSessionService(s.service.(*subscriptionService).ServiceParams)
	s.Require().NoError(checkout.CompleteCheckoutSession(ctx, sub.CheckoutSession.ID, &types.CheckoutProviderResult{ProviderPaymentIntentID: "pay_latest"}))
	active, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusActive, active.SubscriptionStatus)
	s.Len(s.invoicesForSubscription(sub.ID), 1)
	_, err = s.service.UpdateSubscription(ctx, sub.ID, dto.UpdateSubscriptionRequest{Status: types.SubscriptionStatusDraft})
	s.True(ierr.IsValidation(err), "reopened a paid subscription as draft: %v", err)
}

func (s *SubscriptionServiceSuite) TestLatestSignupScope() {
	ctx := s.GetContext()
	p := s.seedUsageOnlyPlan(types.GenerateUUID())
	req := s.checkoutCreateRequest(p.ID)
	req.PricingMode = types.SubscriptionPricingLatest

	future := req
	future.StartDate = lo.ToPtr(clock.Now().AddDate(0, 0, 3))
	_, err := s.service.CreateSubscription(ctx, future)
	s.True(ierr.IsValidation(err), "scheduled checkout accepted: %v", err)
	term := req
	term.EndDate = lo.ToPtr(clock.Now().AddDate(1, 0, 0))
	_, err = s.service.CreateSubscription(ctx, term)
	s.True(ierr.IsValidation(err), "fixed-term checkout accepted: %v", err)
	draft := req
	draft.Checkout = nil
	draft.SubscriptionStatus = types.SubscriptionStatusDraft
	_, err = s.service.CreateSubscription(ctx, draft)
	s.True(ierr.IsValidation(err), "explicit draft accepted: %v", err)

	created, err := s.GetStores().SubscriptionRepo.List(ctx, &types.SubscriptionFilter{PlanID: p.ID, QueryFilter: types.NewNoLimitQueryFilter()})
	s.Require().NoError(err)
	s.Empty(created)
	free, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusActive, free.SubscriptionStatus)
	s.Nil(free.CheckoutSession)
}

func (s *SubscriptionServiceSuite) TestLatestRejectsCustomMonetaryGrants() {
	ctx := s.GetContext()
	s.enableSubscriptionGrants()
	p := s.seedUsageOnlyPlan(types.GenerateUUID())
	req := s.checkoutCreateRequest(p.ID)
	req.PricingMode = types.SubscriptionPricingLatest
	req.Checkout = nil
	grant := dto.CreateSubscriptionEntitlementGrantRequest{
		GrantQuota:        lo.ToPtr(decimal.NewFromInt(50)),
		GrantDurationUnit: types.EntitlementGrantDurationUnitSubscriptionPeriod,
	}
	req.SubscriptionEntitlementGrants = []dto.CreateSubscriptionEntitlementGrantRequest{grant}
	_, err := s.service.CreateSubscription(ctx, req)
	s.True(ierr.IsValidation(err), "inline grant was accepted: %v", err)

	req.SubscriptionEntitlementGrants = nil
	sub, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)
	entitlements := NewEntitlementService(s.service.(*subscriptionService).ServiceParams)
	_, err = entitlements.CreateSubscriptionEntitlementGrant(ctx, grant.ToCreateEntitlementRequest(sub.ID), sub.Subscription)
	s.True(ierr.IsValidation(err), "standalone grant was accepted: %v", err)
	grants, err := s.GetStores().EntitlementRepo.List(ctx, subscriptionEntitlementGrantConfigFilter(sub.ID))
	s.Require().NoError(err)
	s.Empty(grants)
}
