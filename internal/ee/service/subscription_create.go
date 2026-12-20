package service

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/activity"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/billingterm"
	"github.com/flexprice/flexprice/internal/domain/commitment"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// A usage-only opening activates immediately, without a link or a payment session.
func validateLatestCheckoutOpening(sub *subscription.Subscription, checkout *dto.CheckoutParams) error {
	now := clock.Now()
	deadline := now
	for _, line := range sub.LineItems {
		if line.InvoiceCadence == types.InvoiceCadenceAdvance && line.IsActive(sub.StartDate) {
			deadline = now.Add(checkout.PaymentProvider.ResolveSessionExpiry(checkout.PaymentProviderConfig))
			deadline = checkoutSettlementDeadline(deadline, checkout.PaymentProvider, checkout.PaymentProviderConfig)
			break
		}
	}

	return validateLatestCheckoutEnd(sub.EndDate, deadline)
}

// A saved debit can extend the session beyond the hosted link and its grace window.
func checkoutSettlementDeadline(expiry time.Time, provider types.CheckoutPaymentProvider, cfg *types.CheckoutPaymentProviderConfig) time.Time {
	if cfg == nil || cfg.CollectionMethod != types.CollectionMethodChargeAutomatically {
		return expiry
	}

	method := cfg.PaymentMethod
	if method == "" {
		// The provider may select an eNACH mandate when no method was specified.
		method = types.PaymentMethodTypeENACH
	}

	return lo.Latest(expiry, clock.Now().Add(provider.SavedMethodSettlement(method)))
}

func validateLatestCheckoutEnd(end *time.Time, deadline time.Time) error {
	if end != nil && !end.After(deadline) {
		return ierr.NewError("subscription ends before checkout can complete").
			WithHint("Choose an end date after the checkout deadline, including payment settlement time.").
			WithReportableDetails(map[string]any{"checkout_deadline": deadline, "end_date": *end}).
			Mark(ierr.ErrValidation)
	}

	return nil
}

// Called with the draft row locked, in the same order as checkout session creation.
func (s *subscriptionService) validateDraftCheckoutCutoff(ctx context.Context, sub *subscription.Subscription) error {
	sessions, err := s.CheckoutSessionRepo.List(ctx, &types.CheckoutSessionFilter{
		QueryFilter:      types.NewNoLimitPublishedQueryFilter(),
		CustomerIDs:      []string{sub.CustomerID},
		Actions:          []types.CheckoutAction{types.CheckoutActionCreateSubscription},
		CheckoutStatuses: types.ActiveCheckoutStatuses(),
		Configuration:    &types.CheckoutConfigurationFilter{SubscriptionID: sub.ID},
	})
	if err != nil {
		return err
	}

	for _, session := range sessions {
		deadline := session.ExpiresAt
		if session.CheckoutStatus == types.CheckoutStatusInitiated {
			deadline = checkoutSettlementDeadline(deadline, session.PaymentProvider, session.PaymentProviderConfig.ToCheckoutPaymentProviderConfig())
		}

		if err := validateLatestCheckoutEnd(sub.EndDate, deadline); err != nil {
			return err
		}
	}

	return nil
}

// startCreateSubscriptionCheckout opens the checkout session that gates activation. The amount is
// already locked on the draft invoice, so completion never re-prices.
func (s *subscriptionService) startCreateSubscriptionCheckout(
	ctx context.Context,
	response *dto.SubscriptionResponse,
	invResp *dto.InvoiceResponse,
	checkout *dto.CheckoutParams,
) error {
	sub := response.Subscription

	checkoutParams := &types.CreateSubscriptionParams{SubscriptionID: sub.ID}
	if err := checkoutParams.Validate(); err != nil {
		if archErr := s.archiveDraftCheckoutSubscription(ctx, sub.ID); archErr != nil {
			s.Logger.Error(ctx, "failed to archive draft checkout subscription", "error", archErr, "subscription_id", sub.ID)
		}
		return err
	}

	checkoutSvc := NewCheckoutSessionService(s.ServiceParams)
	sessionResp, err := checkoutSvc.StartPayFirstCheckoutSession(ctx, &dto.PayFirstCheckoutRequest{
		CustomerID: sub.CustomerID,
		Action:     types.CheckoutActionCreateSubscription,
		Configuration: types.CheckoutConfiguration{
			CreateSubscriptionParams: checkoutParams,
		},
		DraftInvoice: &invResp.Invoice,
		Checkout:     checkout,
	})
	if err != nil {
		if archErr := s.archiveDraftCheckoutSubscription(ctx, sub.ID); archErr != nil {
			s.Logger.Error(ctx, "failed to archive draft checkout subscription", "error", archErr, "subscription_id", sub.ID)
		}
		return err
	}

	latestInvoice, invErr := NewInvoiceService(s.ServiceParams).GetInvoice(ctx, invResp.ID)
	if invErr != nil {
		latestInvoice = invResp
	}

	response.LatestInvoice = latestInvoice
	response.CheckoutSession = sessionResp
	return nil
}

func (s *subscriptionService) childSubscriptions(ctx context.Context, parentID string, statuses ...types.SubscriptionStatus) ([]*subscription.Subscription, error) {
	filter := types.NewNoLimitSubscriptionFilter()
	filter.QueryFilter.Status = lo.ToPtr(types.StatusPublished)
	filter.ParentSubscriptionIDs = []string{parentID}
	filter.SubscriptionTypes = []types.SubscriptionType{
		types.SubscriptionTypeInherited,
		types.SubscriptionTypeGroupedInvoicing,
	}
	filter.SubscriptionStatus = statuses

	return s.SubRepo.List(ctx, filter)
}

func (s *subscriptionService) activateDraftSubscription(ctx context.Context, sub *subscription.Subscription, receivedAt time.Time) error {
	if sub == nil {
		return ierr.NewError("subscription is required to activate a draft create").
			Mark(ierr.ErrValidation)
	}

	if sub.SubscriptionType == types.SubscriptionTypeParent {
		children, err := s.childSubscriptions(ctx, sub.ID, types.SubscriptionStatusDraft)
		if err != nil {
			return err
		}

		for _, child := range children {
			if err := s.activateDraftSubscription(ctx, child, receivedAt); err != nil {
				return err
			}
		}
	}

	if sub.SubscriptionStatus == types.SubscriptionStatusDraft {
		activateCtx := activity.WithAction(ctx, sub.ID, activity.SubscriptionActivated)
		var err error
		if sub.PricingMode == types.SubscriptionPricingLatest {
			err = s.activateLatestCheckoutDraft(activateCtx, sub, receivedAt)
		} else {
			sub.SubscriptionStatus = types.SubscriptionStatusActive
			err = s.SubRepo.Update(activateCtx, sub)
		}
		if err != nil {
			return err
		}
	}

	if err := s.processPendingCreditGrantsForSubscription(ctx, sub); err != nil {
		s.Logger.Error(ctx, "failed to process pending credit grants for checkout-activated subscription",
			"error", err,
			"subscription_id", sub.ID,
		)
	}

	s.publishSystemEvent(ctx, types.WebhookEventSubscriptionActivated, sub.ID)
	NotifySubscriptionChanged(ctx, s.ServiceParams, sub.ID)
	return nil
}

// Checkout has already priced the invoice. Only the status changes on the current term.
func (s *subscriptionService) activateLatestCheckoutDraft(ctx context.Context, draft *subscription.Subscription, receivedAt time.Time) error {
	var current *subscription.Subscription
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		locked, err := lockSubscriptionForPricing(txCtx, s.ServiceParams, draft)
		if err != nil {
			return err
		}

		current = locked
		switch locked.SubscriptionStatus {
		case types.SubscriptionStatusActive:
			return nil
		case types.SubscriptionStatusDraft:
			if err := validateLatestCheckoutEnd(locked.EndDate, receivedAt); err != nil {
				return err
			}

			locked.SubscriptionStatus = types.SubscriptionStatusActive
			return s.SubRepo.Update(txCtx, locked)
		default:
			return ierr.NewError("subscription is no longer a checkout draft").
				WithHint("Reload the subscription before retrying checkout.").
				Mark(ierr.ErrValidation)
		}
	})
	if err != nil {
		return err
	}

	*draft = *subscription.NewSubscriptionBuilder(current).WithLineItems(draft.LineItems).Build()
	return nil
}

func (s *subscriptionService) archiveDraftCheckoutSubscription(ctx context.Context, subscriptionID string) error {
	if subscriptionID == "" {
		return nil
	}

	sub, err := s.SubRepo.Get(ctx, subscriptionID)
	if ierr.IsNotFound(err) {
		// Checkout cleanup already archived it.
		return nil
	}
	if err != nil {
		return err
	}

	if sub.SubscriptionStatus != types.SubscriptionStatusDraft {
		return ierr.NewError("checkout subscription is no longer draft").
			WithHint("subscription was already activated").
			Mark(ierr.ErrAlreadyExists)
	}

	children, err := s.childSubscriptions(ctx, subscriptionID, types.SubscriptionStatusDraft, types.SubscriptionStatusActive, types.SubscriptionStatusTrialing)
	if err != nil {
		return err
	}

	for _, child := range children {
		if err := s.archiveDraftSubscriptionDependencies(ctx, child.ID); err != nil {
			return err
		}
		if err := s.SubRepo.Delete(ctx, child.ID); err != nil {
			return err
		}
	}

	if err := s.archiveDraftSubscriptionDependencies(ctx, subscriptionID); err != nil {
		return err
	}
	return s.SubRepo.Delete(ctx, subscriptionID)
}

func (s *subscriptionService) archiveDraftSubscriptionDependencies(ctx context.Context, subscriptionID string) error {
	notifySubscriptionArchived(ctx, s.ServiceParams, subscriptionID)

	addonFilter := types.NewNoLimitAddonAssociationFilter()
	addonFilter.EntityType = lo.ToPtr(types.AddonAssociationEntityTypeSubscription)
	addonFilter.EntityIDs = []string{subscriptionID}
	associations, err := s.AddonAssociationRepo.List(ctx, addonFilter)
	if err != nil {
		return err
	}
	for _, association := range associations {
		if err := s.AddonAssociationRepo.Delete(ctx, association.ID); err != nil {
			return err
		}
	}

	couponFilter := &types.CouponAssociationFilter{
		QueryFilter:     types.NewNoLimitQueryFilter(),
		SubscriptionIDs: []string{subscriptionID},
	}
	couponAssociations, err := s.CouponAssociationRepo.List(ctx, couponFilter)
	if err != nil {
		return err
	}
	for _, association := range couponAssociations {
		if err := s.CouponAssociationRepo.Delete(ctx, association.ID); err != nil {
			return err
		}
	}

	// Applications first: the credit-grant cron reads applications, so leaving them behind after
	// archiving their grant is the one ordering that could still credit a wallet.
	applicationFilter := types.NewNoLimitCreditGrantApplicationFilter()
	applicationFilter.SubscriptionIDs = []string{subscriptionID}
	applications, err := s.CreditGrantApplicationRepo.List(ctx, applicationFilter)
	if err != nil {
		return err
	}
	for _, application := range applications {
		if err := s.CreditGrantApplicationRepo.Delete(ctx, application); err != nil {
			return err
		}
	}

	grantFilter := types.NewNoLimitCreditGrantFilter()
	grantFilter.SubscriptionIDs = []string{subscriptionID}
	grants, err := s.CreditGrantRepo.List(ctx, grantFilter)
	if err != nil {
		return err
	}
	for _, grant := range grants {
		if err := s.CreditGrantRepo.Delete(ctx, grant.ID); err != nil {
			return err
		}
	}

	commitments, err := s.CommitmentRepo.List(ctx, commitment.NewSubscriptionFilter(subscriptionID))
	if err != nil {
		return err
	}
	for _, c := range commitments {
		// An archived commitment collects nothing, so its terms and scheduled instalments go with it.
		var cancelled []*billingterm.Instalment
		err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
			if err := s.CommitmentRepo.Delete(txCtx, c.ID); err != nil {
				return err
			}

			if _, err := s.BillingTermRepo.Archive(txCtx, types.BillingTermOwnerCommitment, c.ID); err != nil {
				return err
			}

			var err error
			scheduled := []types.InstalmentStatus{types.InstalmentStatusScheduled}
			cancelled, err = s.BillingInstalmentRepo.Cancel(txCtx, types.BillingTermOwnerCommitment, c.ID, scheduled)
			return err
		})
		if err != nil {
			return err
		}

		publishInstalmentEvents(ctx, s.ServiceParams, types.WebhookEventBillingInstalmentCancelled, cancelled)
	}

	taxFilter := &types.TaxAssociationFilter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		EntityType:  types.TaxRateEntityTypeSubscription,
		EntityID:    subscriptionID,
	}
	taxAssociations, err := s.TaxAssociationRepo.List(ctx, taxFilter)
	if err != nil {
		return err
	}
	for _, association := range taxAssociations {
		if err := s.TaxAssociationRepo.Delete(ctx, association); err != nil {
			return err
		}
	}
	return nil
}
