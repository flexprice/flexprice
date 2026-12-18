package selfbilling

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/tenant"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

const (
	checkoutSuccessPath = "/billing/checkout/success"
	checkoutFailurePath = "/billing/checkout/failure"
)

// StartCheckout buys a plan with one checkout that creates its subscription, during the trial and after it ends. A
// negotiated (enterprise) trial pays its own plan at trial end; an active one activates; an incomplete one pays in the portal.
func (s *selfBillingService) StartCheckout(ctx context.Context, tenantID string, req dto.SelfBillingCheckoutRequest) (_ *dto.SelfBillingCheckoutResponse, err error) {
	defer func() { s.logRemoteFailure(ctx, "start_checkout", tenantID, err) }()

	if !s.enabled() {
		return nil, errDisabled
	}

	t, err := s.TenantRepo.GetByID(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if !s.billsTenant(t) {
		return nil, errDisabled
	}

	if err := req.Validate(); err != nil {
		return nil, err
	}
	planIDs := s.Config.Billing.PlanIDs
	planID := lo.CoalesceOrEmpty(req.PlanID, s.Config.Billing.DefaultPlanID)
	if !lo.Contains(planIDs, planID) {
		return nil, ierr.NewError("plan is not offered for self-serve checkout").
			WithHint("Choose one of the plans offered on the upgrade page").
			WithReportableDetails(map[string]any{"plan_id": planID}).
			Mark(ierr.ErrValidation)
	}

	extID := s.extID(tenantID)
	if err := s.provision(ctx, tenantID, t.Name, req.Email); err != nil {
		return nil, err
	}

	if err := s.client.UpdateBillingDetails(ctx, extID, toBillingDetails(req)); err != nil {
		return nil, err
	}

	// The tenant keeps the address too, so a later tenant update pushes it back rather than an older one.
	if err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		fresh, err := s.TenantRepo.GetForUpdate(txCtx, tenantID)
		if err != nil {
			return err
		}
		t = tenant.NewBuilder(fresh).WithBillingAddress(tenant.TenantAddress{
			Line1:      req.Line1,
			Line2:      req.Line2,
			City:       req.City,
			State:      req.State,
			PostalCode: req.PostalCode,
			Country:    req.Country,
		}).Build()
		return s.TenantRepo.Update(txCtx, t)
	}); err != nil {
		return nil, err
	}

	sub, err := s.client.LatestSubscription(ctx, extID)
	if err != nil {
		return nil, err
	}
	if sub == nil {
		return nil, ierr.NewError("flexprice cloud subscription not found").
			WithHint("Your billing subscription could not be found; contact support").
			Mark(ierr.ErrNotFound)
	}

	in := checkoutInput{
		extID:          extID,
		subscriptionID: sub.id,
		planID:         planID,
		successURL:     s.Config.Billing.DashboardURL + checkoutSuccessPath,
		failureURL:     s.Config.Billing.DashboardURL + checkoutFailurePath,
	}

	// A paid or unpaid subscription is not changed here: the plans are offered only while one can be bought.
	if (sub.status == types.SubscriptionStatusActive || sub.status == types.SubscriptionStatusIncomplete) &&
		req.PlanID != "" && req.PlanID != sub.planID {
		return nil, ierr.NewErrorf("flexprice cloud subscription %s is %s; its plan cannot change at checkout", sub.id, sub.status).
			WithHint("Your plan cannot be changed here; contact support").
			WithReportableDetails(map[string]any{"subscription_id": sub.id, "status": sub.status, "plan_id": req.PlanID}).
			Mark(ierr.ErrInvalidOperation)
	}

	var co *remoteCheckout
	switch sub.status {
	case types.SubscriptionStatusActive:
		status, err := s.updateTenantStatus(ctx, t, sub)
		if err != nil {
			return nil, err
		}
		return &dto.SelfBillingCheckoutResponse{
			Status:   types.CheckoutStatusCompleted,
			Terminal: true,
			Tenant:   status,
		}, nil

	case types.SubscriptionStatusIncomplete:
		// The trial ended unpaid, so its invoice is paid from the customer portal.
		p, err := s.client.PortalSession(ctx, extID)
		if err != nil {
			return nil, err
		}
		return &dto.SelfBillingCheckoutResponse{
			URL:    p.url,
			Status: types.CheckoutStatusPending,
			Tenant: t.InternalStatus,
		}, nil

	case types.SubscriptionStatusTrialing:
		if lo.Contains(planIDs, sub.planID) {
			co, err = s.client.StartPlanCheckout(ctx, in)
			break
		}
		// A negotiated trial keeps its plan, so it cannot buy another here.
		if req.PlanID != "" && req.PlanID != sub.planID {
			return nil, ierr.NewErrorf("flexprice cloud subscription %s is on a negotiated plan", sub.id).
				WithHint("Your plan cannot be changed here; contact support").
				WithReportableDetails(map[string]any{"subscription_id": sub.id, "plan_id": req.PlanID}).
				Mark(ierr.ErrInvalidOperation)
		}
		co, err = s.client.StartTrialEndCheckout(ctx, in)

	case types.SubscriptionStatusCancelled:
		co, err = s.client.StartPlanCheckout(ctx, in)

	default:
		return nil, ierr.NewErrorf("flexprice cloud subscription %s is %s", sub.id, sub.status).
			WithHint("Your billing subscription cannot be paid for here; contact support").
			WithReportableDetails(map[string]any{
				"subscription_id": sub.id,
				"status":          sub.status,
			}).
			Mark(ierr.ErrInvalidOperation)
	}
	if err != nil {
		return nil, err
	}

	s.Logger.Info(ctx, "self-billing checkout started", "tenant_id", tenantID, "checkout_id", co.id, "subscription_id", sub.id)
	return s.checkoutResponse(ctx, t, co)
}

// PollCheckout reports a checkout's state and applies the Flexprice Cloud subscription once it completes.
func (s *selfBillingService) PollCheckout(ctx context.Context, tenantID, checkoutID string) (_ *dto.SelfBillingCheckoutResponse, err error) {
	defer func() { s.logRemoteFailure(ctx, "poll_checkout", tenantID, err) }()

	if !s.enabled() {
		return nil, errDisabled
	}

	t, err := s.TenantRepo.GetByID(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if !s.billsTenant(t) {
		return nil, errDisabled
	}

	co, err := s.getCheckout(ctx, tenantID, checkoutID)
	if err != nil {
		return nil, err
	}

	return s.checkoutResponse(ctx, t, co)
}

func (s *selfBillingService) CancelCheckout(ctx context.Context, tenantID, checkoutID string) (err error) {
	defer func() { s.logRemoteFailure(ctx, "cancel_checkout", tenantID, err) }()

	if !s.enabled() {
		return errDisabled
	}

	t, err := s.TenantRepo.GetByID(ctx, tenantID)
	if err != nil {
		return err
	}
	if !s.billsTenant(t) {
		return errDisabled
	}

	if _, err := s.getCheckout(ctx, tenantID, checkoutID); err != nil {
		return err
	}
	return s.client.CancelCheckout(ctx, checkoutID)
}

// getCheckout loads a checkout session and hides one that belongs to another tenant.
func (s *selfBillingService) getCheckout(ctx context.Context, tenantID, checkoutID string) (*remoteCheckout, error) {
	co, err := s.client.GetCheckout(ctx, checkoutID)
	if err != nil {
		return nil, err
	}

	if co.extID != s.extID(tenantID) {
		return nil, ierr.NewError("checkout session not found").
			WithHint("Checkout session not found").
			Mark(ierr.ErrNotFound)
	}
	return co, nil
}

// checkoutResponse applies the Flexprice Cloud subscription to the tenant once the checkout has completed.
func (s *selfBillingService) checkoutResponse(ctx context.Context, t *tenant.Tenant, co *remoteCheckout) (*dto.SelfBillingCheckoutResponse, error) {
	status := t.InternalStatus
	if co.status == types.CheckoutStatusCompleted {
		sub, err := s.client.LatestSubscription(ctx, s.extID(t.ID))
		if err != nil {
			return nil, err
		}

		// A paid checkout whose subscription still reads trialing is mid-conversion, not an expired trial.
		if sub == nil || sub.status != types.SubscriptionStatusTrialing {
			status, err = s.updateTenantStatus(ctx, t, sub)
			if err != nil {
				return nil, err
			}
		}
	}

	return &dto.SelfBillingCheckoutResponse{
		CheckoutID: co.id,
		URL:        co.url,
		Status:     co.status,
		Terminal:   co.terminal,
		Tenant:     status,
	}, nil
}

func toBillingDetails(req dto.SelfBillingCheckoutRequest) billingDetails {
	return billingDetails{
		name:       req.Name,
		email:      req.Email,
		line1:      req.Line1,
		line2:      req.Line2,
		city:       req.City,
		state:      req.State,
		country:    req.Country,
		postalCode: req.PostalCode,
		taxID:      req.TaxID,
	}
}
