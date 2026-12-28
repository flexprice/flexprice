package service

import (
	"context"
	"time"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/activity"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	domainCheckout "github.com/flexprice/flexprice/internal/domain/checkout"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

type planChangeCheckoutResult struct {
	change          *dto.SubscriptionChangeV2Response
	checkoutSession *dto.CheckoutSessionResponse
}

// expectedFromPlanID is the plan the caller observed when it chose the request's
// policies; when set, a subscription that moved off it since is rejected rather
// than applying rules resolved for a different source plan.
func (s *subscriptionService) executePlanChangePayFirst(
	ctx context.Context,
	subscriptionID string,
	req dto.SubscriptionChangeV2Request,
	checkout *dto.CheckoutParams,
	expectedFromPlanID string,
) (*planChangeCheckoutResult, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	var (
		sub            *subscription.Subscription
		r              *planChangeRequest
		settled        *SettleProrationResult
		pendingSession *domainCheckout.CheckoutSession
	)
	effectiveAt := clock.Now()
	checkoutSvc := NewCheckoutSessionService(s.ServiceParams).(*checkoutSessionService)
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		var err error
		sub, err = s.loadSubscriptionForChange(txCtx, subscriptionID, true)
		if err != nil {
			return err
		}

		if err := checkPreparedPlanChangeSource(sub, expectedFromPlanID); err != nil {
			return err
		}

		if err := ensureNoPendingCheckoutSession(txCtx, s.ServiceParams, subscriptionID); err != nil {
			return err
		}

		if req.IsDeferred() {
			return nil
		}

		if _, err := s.planChangeScheduleToSupersede(txCtx, subscriptionID, req, ""); err != nil {
			return err
		}

		r, err = s.resolvePlanChange(txCtx, sub, req, effectiveAt)
		if err != nil {
			return err
		}

		if !planChangeNeedsPayment(r) {
			return nil
		}

		if checkout == nil {
			return errPlanChangeNeedsPayment(subscriptionID, req.TargetPlanID)
		}
		if req.AnchorAtEffect() {
			return ierr.NewError("plan-change checkout does not support anchor_at_effect yet").
				WithHint("Use billing_period_behaviour 'unchanged', or apply the change without checkout").
				Mark(ierr.ErrValidation)
		}
		if sub.GetInvoicingCustomerID() != sub.CustomerID {
			return ierr.NewError("plan-change checkout does not support a different invoice payer").
				WithHint("Apply the plan change without checkout, or invoice the subscription owner directly").
				Mark(ierr.ErrInvalidOperation)
		}

		settled, err = NewLineItemProrationService(s.ServiceParams).Settle(txCtx, planChangeSettleRequest(r, SettleModeDraft))
		if err != nil {
			return err
		}

		params := planChangeCheckoutParams(ctx, r, req)

		pendingSession, err = checkoutSvc.createPayFirstCheckoutSession(txCtx, &dto.PayFirstCheckoutRequest{
			CustomerID:    sub.CustomerID,
			Action:        types.CheckoutActionChangePlan,
			Configuration: types.CheckoutConfiguration{ChangePlanParams: params},
			DraftInvoice:  &settled.Draft.Invoice,
			Checkout:      checkout,
		})
		return err
	})
	if err != nil {
		return nil, err
	}

	if settled == nil {
		return s.executePlanChangeWithoutCheckout(ctx, subscriptionID, req, effectiveAt, expectedFromPlanID)
	}

	return s.holdPlanChangeForCheckout(ctx, checkoutSvc, pendingSession, settled, r, sub, req)
}

func planChangeCheckoutParams(ctx context.Context, r *planChangeRequest, req dto.SubscriptionChangeV2Request) *types.ChangePlanParams {
	params := &types.ChangePlanParams{
		SubscriptionID:    r.currentSub.ID,
		FromPlanID:        r.fromPlan.ID,
		TargetPlanID:      r.toPlan.ID,
		ProrationBehavior: req.ProrationBehavior,
		AddonBehaviour:    planChangeAddonBehaviour(req),
		AddonOverrides:    planChangeAddonOverrides(req),
		OnPendingSchedule: planChangeOnPendingSchedule(req),
		EffectiveAt:       r.effectiveAt,
		QuotedCharge:      r.settlementQuote.TotalChargeAmount,
		IdempotencyKey:    req.IdempotencyKey,
	}
	params.WithActorFromContext(ctx)
	params.OpeningLineItemIDs = make(map[string]string, len(r.openingLineItems))
	for _, entry := range r.openingLineItems {
		params.OpeningLineItemIDs[entry.LineItem.PriceID] = entry.LineItem.ID
	}
	return params
}

func (s *subscriptionService) executePlanChangeWithoutCheckout(
	ctx context.Context,
	subscriptionID string,
	req dto.SubscriptionChangeV2Request,
	effectiveAt time.Time,
	expectedFromPlanID string,
) (*planChangeCheckoutResult, error) {
	var (
		change *dto.SubscriptionChangeV2Response
		err    error
	)
	if req.IsDeferred() {
		change, err = s.schedulePlanChangeForPeriodEnd(ctx, subscriptionID, req, expectedFromPlanID)
	} else {
		// Re-resolve under the apply lock. A quote that became payable since the
		// first pass must not apply without checkout.
		change, err = s.executePlanChangeAt(ctx, subscriptionID, req, effectiveAt, "", true, expectedFromPlanID)
	}
	if err != nil {
		return nil, err
	}
	return &planChangeCheckoutResult{change: change}, nil
}

func (s *subscriptionService) holdPlanChangeForCheckout(
	ctx context.Context,
	checkoutSvc *checkoutSessionService,
	pendingSession *domainCheckout.CheckoutSession,
	settled *SettleProrationResult,
	r *planChangeRequest,
	sub *subscription.Subscription,
	req dto.SubscriptionChangeV2Request,
) (*planChangeCheckoutResult, error) {
	session, err := checkoutSvc.fulfillPayFirstCheckoutSession(ctx, pendingSession, &settled.Draft.Invoice)
	if err != nil {
		return nil, err
	}

	s.Logger.Info(ctx, "plan change held for checkout",
		"subscription_id", sub.ID,
		"target_plan_id", req.TargetPlanID,
		"checkout_session_id", session.ID,
		"invoice_id", settled.Draft.ID)

	change := buildPlanChangeResponse(r, sub, req)
	change.ChangedResources.LineItems = planChangeChangedLineItems(r)
	change.ChangedResources.Invoices = []dto.ChangedInvoice{{
		ID:      settled.Draft.ID,
		Action:  dto.ChangedInvoiceActionCreated,
		Status:  dto.ChangedInvoiceStatusFromPaymentStatus(settled.Draft.PaymentStatus),
		Invoice: settled.Draft,
	}}

	return &planChangeCheckoutResult{change: change, checkoutSession: session}, nil
}

func checkPreparedPlanChangeSource(sub *subscription.Subscription, expectedFromPlanID string) error {
	if expectedFromPlanID == "" || sub.PlanID == expectedFromPlanID {
		return nil
	}
	return ierr.NewError("the subscription moved to a different plan since this change was prepared").
		WithHint("Review the subscription's current plan and prepare the change again").
		WithReportableDetails(map[string]any{
			"subscription_id":       sub.ID,
			"plan_id":               sub.PlanID,
			"prepared_from_plan_id": expectedFromPlanID,
		}).
		Mark(ierr.ErrInvalidOperation)
}

func errPlanChangeNeedsPayment(subscriptionID, targetPlanID string) error {
	return ierr.NewError("this plan change needs a payment").
		WithHint("Provide checkout details to pay for the plan change").
		WithReportableDetails(map[string]any{
			"subscription_id": subscriptionID,
			"target_plan_id":  targetPlanID,
		}).
		Mark(ierr.ErrValidation)
}

func planChangeNeedsPayment(r *planChangeRequest) bool {
	return r.settlementQuote != nil && r.settlementQuote.NetAmount().IsPositive()
}

func (s *subscriptionService) applyPaidPlanChange(ctx context.Context, session *domainCheckout.CheckoutSession) error {
	subscriptionID := session.Configuration.ToCheckoutConfiguration().ChangePlanParams.SubscriptionID

	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		txCtx = activity.WithAction(txCtx, subscriptionID, activity.SubscriptionPlanChanged)
		sub, err := s.loadSubscriptionForChange(txCtx, subscriptionID, true)
		if err != nil {
			return err
		}

		current, err := s.CheckoutSessionRepo.Get(txCtx, session.ID)
		if err != nil {
			return err
		}
		cfg := current.Configuration.ToCheckoutConfiguration()
		params := cfg.ChangePlanParams
		txCtx = params.ActorContext(txCtx)
		if current.CheckoutStatus.IsTerminal() {
			return ierr.NewError("checkout session already in terminal state").Mark(ierr.ErrAlreadyExists)
		}
		if params.AppliedAt != nil {
			return nil
		}

		if err := checkPaidPlanChangeSource(sub, params); err != nil {
			return err
		}

		req := changePlanParamsToRequest(params)
		if _, err := s.resolvePendingPlanChangeSchedule(txCtx, subscriptionID, req, ""); err != nil {
			return err
		}

		r, err := s.resolvePlanChange(txCtx, sub, req, params.EffectiveAt)
		if err != nil {
			return err
		}

		if r.settlementQuote == nil || !r.settlementQuote.TotalChargeAmount.Equal(params.QuotedCharge) {
			return errPaidPlanChangeStale(sub, params, "the plan change no longer costs what the customer paid")
		}

		if err := s.checkQuotedCreditsStillApply(txCtx, current, r); err != nil {
			return err
		}

		if err := s.restoreQuotedPlanChangeLineItemIDs(txCtx, current, r); err != nil {
			return err
		}
		if err := s.applyResolvedPlanChange(txCtx, r); err != nil {
			return err
		}

		params.Events, err = s.paidPlanChangeEvents(txCtx, subscriptionID)
		if err != nil {
			return err
		}
		params.AppliedAt = lo.ToPtr(clock.Now())
		current.Configuration = domainCheckout.ToJSONBCheckoutConfiguration(cfg)
		if err := s.CheckoutSessionRepo.UpdateConfiguration(txCtx, current); err != nil {
			return err
		}

		s.Logger.Info(txCtx, "paid subscription plan change applied",
			"subscription_id", subscriptionID,
			"checkout_session_id", session.ID,
			"from_plan_id", r.fromPlan.ID,
			"to_plan_id", r.toPlan.ID)
		return nil
	})
}

func (s *subscriptionService) paidPlanChangeEvents(ctx context.Context, subscriptionID string) ([]*types.WebhookEvent, error) {
	snapshot, err := s.GetSubscription(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}
	payload := webhookDto.InternalSubscriptionEvent{
		SubscriptionID: subscriptionID,
		TenantID:       types.GetTenantID(ctx),
		EnvironmentID:  types.GetEnvironmentID(ctx),
		Subscription:   snapshot,
	}
	payload.Actor, payload.Source = webhookDto.EventActorFromContext(ctx)
	events := make([]*types.WebhookEvent, 0, 2)
	for _, name := range []types.WebhookEventName{types.WebhookEventSubscriptionPlanChanged, types.WebhookEventSubscriptionUpdated} {
		event, err := types.NewWebhookEvent(name).WithIdentityFromContext(ctx).
			WithEntity(types.SystemEntityTypeSubscription, subscriptionID).WithPayload(payload).Build()
		if err != nil {
			return nil, ierr.WithError(err).WithHint("Unable to serialize plan-change event").Mark(ierr.ErrInternal)
		}
		events = append(events, event)
	}
	return events, nil
}

func (s *subscriptionService) checkQuotedCreditsStillApply(ctx context.Context, session *domainCheckout.CheckoutSession, r *planChangeRequest) error {
	invoiceLines, err := s.InvoiceLineItemRepo.ListByInvoiceID(ctx, lo.FromPtr(session.CheckoutInvoiceID))
	if err != nil {
		return err
	}

	now := clock.Now()
	stillRunning := make(map[string]bool, len(r.closingLineItems))
	for _, entry := range r.closingLineItems {
		endDate := entry.LineItem.EndDate
		stillRunning[entry.LineItem.ID] = endDate.IsZero() || endDate.After(now)
	}

	for _, line := range invoiceLines {
		if line.Amount.IsNegative() && !stillRunning[lo.FromPtr(line.SubscriptionLineItemID)] {
			params := session.Configuration.ToCheckoutConfiguration().ChangePlanParams
			return errPaidPlanChangeStale(r.currentSub, params, "a charge credited in the quote ended while the checkout was open")
		}
	}
	return nil
}

func (s *subscriptionService) restoreQuotedPlanChangeLineItemIDs(ctx context.Context, session *domainCheckout.CheckoutSession, r *planChangeRequest) error {
	params := session.Configuration.ToCheckoutConfiguration().ChangePlanParams
	quotedIDs := params.OpeningLineItemIDs
	if quotedIDs == nil {
		quotedIDs = make(map[string]string)
		items, err := s.InvoiceLineItemRepo.ListByInvoiceID(ctx, lo.FromPtr(session.CheckoutInvoiceID))
		if err != nil {
			return err
		}
		for _, item := range items {
			if item.Amount.IsPositive() && item.SubscriptionLineItemID != nil {
				quotedIDs[lo.FromPtr(item.PriceID)] = *item.SubscriptionLineItemID
			}
		}
	}
	if params.OpeningLineItemIDs != nil && len(quotedIDs) != len(r.openingLineItems) {
		return errPaidPlanChangeStale(r.currentSub, params, "the target plan's prices changed while checkout was open")
	}
	for _, entry := range r.openingLineItems {
		id, ok := quotedIDs[entry.LineItem.PriceID]
		if !ok {
			if params.OpeningLineItemIDs != nil {
				return errPaidPlanChangeStale(r.currentSub, params, "the target plan's prices changed while checkout was open")
			}
			continue
		}
		entry.LineItem.ID = id
	}
	return nil
}

func checkPaidPlanChangeSource(sub *subscription.Subscription, params *types.ChangePlanParams) error {
	if sub.PlanID != params.FromPlanID {
		return errPaidPlanChangeStale(sub, params, "the subscription moved to a different plan while the checkout was open")
	}
	if sub.CurrentPeriodStart.After(params.EffectiveAt) {
		return errPaidPlanChangeStale(sub, params, "the billing period renewed while the checkout was open")
	}
	if sub.SubscriptionStatus == types.SubscriptionStatusPaused {
		return checkSubscriptionCanChangePlan(sub)
	}
	if (sub.SubscriptionStatus != types.SubscriptionStatusActive && sub.SubscriptionStatus != types.SubscriptionStatusTrialing) || sub.CancelAt != nil || sub.CancelAtPeriodEnd {
		return errPaidPlanChangeStale(sub, params, "the subscription is no longer eligible for the quoted plan change")
	}
	return nil
}

func errPaidPlanChangeStale(sub *subscription.Subscription, params *types.ChangePlanParams, reason string) error {
	return ierr.NewError("the paid plan change no longer applies to this subscription").
		WithHint(reason).
		WithReportableDetails(map[string]any{
			"subscription_id":    sub.ID,
			"plan_id":            sub.PlanID,
			"quoted_from_plan":   params.FromPlanID,
			"quoted_target_plan": params.TargetPlanID,
			"quoted_charge":      params.QuotedCharge,
		}).
		Mark(ierr.ErrInvalidOperation)
}

func changePlanParamsToRequest(params *types.ChangePlanParams) dto.SubscriptionChangeV2Request {
	return dto.SubscriptionChangeV2Request{
		TargetPlanID:      params.TargetPlanID,
		ProrationBehavior: params.ProrationBehavior,
		IdempotencyKey:    params.IdempotencyKey,
		ChangeAt:          lo.ToPtr(types.ScheduleTypeImmediate),
		EntityPolicies: &dto.SubscriptionChangeEntityPolicies{
			Addons: &dto.EntityChangePolicy{DefaultBehaviour: params.AddonBehaviour, Overrides: params.AddonOverrides},
		},
		OnConflictPolicies: &dto.SubscriptionChangeConflictPolicies{
			OnPendingSchedule: params.OnPendingSchedule,
		},
		BillingPeriodBehaviour: types.BillingPeriodBehaviourUnchanged,
	}
}

func planChangeAddonBehaviour(req dto.SubscriptionChangeV2Request) types.EntityChangeBehaviour {
	if req.EntityPolicies == nil || req.EntityPolicies.Addons == nil || req.EntityPolicies.Addons.DefaultBehaviour == "" {
		return types.EntityChangeBehaviourCarry
	}
	return req.EntityPolicies.Addons.DefaultBehaviour
}

func planChangeAddonOverrides(req dto.SubscriptionChangeV2Request) map[string]types.EntityChangeBehaviour {
	if req.EntityPolicies == nil || req.EntityPolicies.Addons == nil {
		return nil
	}
	return req.EntityPolicies.Addons.Overrides
}

func planChangeOnPendingSchedule(req dto.SubscriptionChangeV2Request) types.OnPendingSchedulePolicy {
	if req.SupersedesPendingSchedule() {
		return types.OnPendingSchedulePolicySupersede
	}
	return types.OnPendingSchedulePolicyReject
}
