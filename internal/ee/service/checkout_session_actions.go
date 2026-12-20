package service

import (
	"context"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainCheckout "github.com/flexprice/flexprice/internal/domain/checkout"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/types"
)

func (s *checkoutSessionService) executeCheckoutAction(ctx context.Context, session *domainCheckout.CheckoutSession) error {
	switch session.Action {
	case types.CheckoutActionCreateSubscription:
		subResp, invResp, err := s.createDraftSubscription(ctx, session)
		if err != nil {
			return err
		}

		result := types.CheckoutResult{
			CreateSubscriptionResult: &types.CreateSubscriptionResult{
				SubscriptionID: subResp.ID,
				InvoiceID:      invResp.ID,
			},
		}
		session.Result = (*domainCheckout.JSONBCheckoutResult)(&result)

		payResp, err := s.createCheckoutPayment(ctx, &invResp.Invoice, session.PaymentProvider)
		if err != nil {
			return err
		}
		result.CreateSubscriptionResult.PaymentID = payResp.ID
		session.CheckoutInvoiceID = &invResp.ID
		session.CheckoutPaymentID = &payResp.ID
		// A gateway that charges inside the call can webhook before it returns.
		if err := s.CheckoutSessionRepo.Update(ctx, session); err != nil {
			return err
		}

		// Contact the payment gateway and get the hosted checkout URL.
		providerResult, err := s.callCheckoutProvider(ctx, session, payResp)
		if err != nil {
			if s.completedDuringProviderCall(ctx, session) {
				return nil
			}
			return err
		}
		s.recordGatewayHandles(ctx, payResp.ID, providerResult)
		session.ProviderResult = (*domainCheckout.JSONBCheckoutProviderResult)(providerResult)
		session.CheckoutStatus = types.CheckoutStatusPending

	default:
		return ierr.NewError("unsupported checkout action").
			WithHint("No fulfillment handler for this action type").
			WithReportableDetails(map[string]any{"action": session.Action}).
			Mark(ierr.ErrValidation)
	}

	return s.savePendingSession(ctx, session)
}

// savePendingSession keeps a session the webhook already finished instead of failing on it.
func (s *checkoutSessionService) savePendingSession(ctx context.Context, session *domainCheckout.CheckoutSession) error {
	if session.Action == types.CheckoutActionCreateSubscription {
		return s.DB.WithTx(ctx, func(txCtx context.Context) error {
			current, err := s.CheckoutSessionRepo.GetForUpdate(txCtx, session.ID)
			if err != nil {
				return err
			}
			if current.CheckoutStatus.IsTerminal() {
				*session = *current
				return nil
			}

			// A poll can observe payment as soon as the gateway handles are recorded.
			merged := types.NewCheckoutProviderResultFrom(session.ProviderResult.ToProviderResult()).
				Overlay(current.ProviderResult.ToProviderResult()).
				Build()
			if current.ProviderResult != nil {
				merged.SettlementStarted = current.ProviderResult.SettlementStarted
				merged.CapturePending = current.ProviderResult.CapturePending
			}
			session.ProviderResult = domainCheckout.ToJSONBCheckoutProviderResult(merged)
			return s.CheckoutSessionRepo.Update(txCtx, session)
		})
	}

	err := s.CheckoutSessionRepo.Update(ctx, session)
	if !ierr.IsNotFound(err) {
		return err
	}
	current, getErr := s.CheckoutSessionRepo.Get(ctx, session.ID)
	if getErr != nil || !current.CheckoutStatus.IsTerminal() {
		return err
	}
	*session = *current
	return nil
}

// completedDuringProviderCall loads a session the webhook completed although the provider
// call failed, such as a charge that went through before the call timed out.
func (s *checkoutSessionService) completedDuringProviderCall(ctx context.Context, session *domainCheckout.CheckoutSession) bool {
	current, err := s.CheckoutSessionRepo.Get(ctx, session.ID)
	if err != nil || current.CheckoutStatus != types.CheckoutStatusCompleted {
		return false
	}
	*session = *current
	return true
}

// callCheckoutProvider contacts the payment gateway, tightens ExpiresAt if the provider URL
// expires sooner, and records an EntityIntegrationMapping (ProviderSessionID → FlexPrice PaymentID).
func (s *checkoutSessionService) callCheckoutProvider(
	ctx context.Context,
	session *domainCheckout.CheckoutSession,
	payResp *dto.PaymentResponse,
) (*types.CheckoutProviderResult, error) {
	provider, err := s.resolveCheckoutProvider(ctx, session.PaymentProvider)
	if err != nil {
		return nil, err
	}

	// The link must close before the session does, so the grace window only covers a
	// payment already in flight. See SessionGrace.
	//
	// Derived from the session's own deadline rather than from now: ExpiresAt was set
	// when the request was parsed, so starting a fresh LinkExpiry window here would let
	// the link outlive the session whenever fulfilment took longer than the grace.
	linkExpiresAt := session.ExpiresAt.Add(-session.PaymentProvider.SessionGrace())

	inv, err := s.InvoiceRepo.Get(ctx, *session.CheckoutInvoiceID)
	if err != nil {
		return nil, err
	}

	cfg := lo.FromPtr(session.PaymentProviderConfig.ToCheckoutPaymentProviderConfig())

	req := interfaces.CheckoutProviderRequest{
		InvoiceID:      *session.CheckoutInvoiceID,
		CustomerID:     session.CustomerID,
		Amount:         payResp.Amount,
		Currency:       payResp.Currency,
		PaymentID:      payResp.ID,
		SuccessURL:     lo.FromPtr(session.SuccessURL),
		FailureURL:     lo.FromPtr(session.FailureURL),
		CancelURL:      lo.FromPtr(session.CancelURL),
		Metadata:       session.Metadata,
		ExpiresAt:      &linkExpiresAt,
		LineItems:      checkoutLineItemsFor(inv),
		NotifyCustomer: cfg.NotifyCustomer,
	}

	var resp *interfaces.CheckoutProviderResponse

	var maxAmount *decimal.Decimal

	switch cfg.CollectionMethod {

	case types.CollectionMethodChargeAutomatically:
		maxAmount, err = s.resolveMaxMandateLimit(ctx, cfg, req.Currency)
		if err != nil {
			return nil, err
		}

		authReq := interfaces.AuthorizationLinkRequest{
			CustomerPresent: !cfg.CustomerNotPresent,
			InvoiceID:       req.InvoiceID,
			CustomerID:      req.CustomerID,
			PaymentID:       req.PaymentID,
			Amount:          req.Amount,
			Currency:        req.Currency,
			MaxAmount:       maxAmount,
			ExpiresAt:       req.ExpiresAt,
			PreferredMethod: cfg.PaymentMethod,
			SuccessURL:      req.SuccessURL,
			CancelURL:       req.CancelURL,
			Metadata:        req.Metadata,
			LineItems:       req.LineItems,
			NotifyCustomer:  req.NotifyCustomer,
		}

		// Prefer an existing confirmed token (off-session). If none / amount above
		// mandate max, fall back to registration+charge auth link.
		if chargedResp, charged, chargeErr := provider.TryAutoChargingSavedMethod(ctx, authReq); chargeErr != nil {
			return nil, chargeErr
		} else if charged {
			resp = chargedResp
			// A subscription checkout must keep the same time origin used to validate the term.
			start := clock.Now()
			if session.Action == types.CheckoutActionCreateSubscription {
				start = session.CreatedAt
			}
			settleBy := start.Add(session.PaymentProvider.SavedMethodSettlement(chargedResp.PaymentMethod))
			session.ExpiresAt = lo.Latest(session.ExpiresAt, settleBy)
			break
		}

		// A link is only worth issuing to someone who can click it. Unattended, it
		// would leave a session pending until expiry with nobody to act on it, so the
		// caller is told the charge did not happen and can fall back its own way.
		if cfg.CustomerNotPresent {
			return nil, ierr.NewError("no saved payment method could be charged").
				WithHint("The customer has no payment method that can be charged automatically").
				WithReportableDetails(map[string]any{
					"customer_id": req.CustomerID,
					"invoice_id":  req.InvoiceID,
				}).
				Mark(ierr.ErrInvalidOperation)
		}

		// eNACH mandates are set up through setup intents, never at checkout.
		if cfg.PaymentMethod == types.PaymentMethodTypeENACH {
			return nil, ierr.NewError("no active eNACH mandate covers this amount").
				WithHint("No active eNACH mandate covers this amount. Set one up first.").
				WithReportableDetails(map[string]any{
					"customer_id": req.CustomerID,
					"invoice_id":  req.InvoiceID,
				}).
				Mark(ierr.ErrInvalidOperation)
		}

		resp, err = provider.CreateAuthorizationLink(ctx, authReq)

	case types.CollectionMethodSendInvoice:
		resp, err = provider.CreatePaymentLink(ctx, req)

	default:
		return nil, ierr.NewError("unsupported collection method").
			WithHint("Unsupported collection method").
			WithReportableDetails(map[string]any{"collection_method": cfg.CollectionMethod}).
			Mark(ierr.ErrValidation)
	}

	if err != nil {
		return nil, err
	}

	// If the provider closed the link sooner than asked, tighten to match — keeping the
	// grace on top so the session still outlives it.
	if resp.ExpiresAt != nil {
		if tightened := resp.ExpiresAt.Add(session.PaymentProvider.SessionGrace()); tightened.Before(session.ExpiresAt) {
			session.ExpiresAt = tightened
		}
	}

	// Record ProviderSessionID → FlexPrice PaymentID so incoming webhooks can route back.
	if resp.ProviderSessionID != "" {
		mappingSvc := NewEntityIntegrationMappingService(s.ServiceParams)
		if _, err := mappingSvc.CreateEntityIntegrationMapping(ctx, dto.CreateEntityIntegrationMappingRequest{
			EntityID:         payResp.ID,
			EntityType:       types.IntegrationEntityTypePayment,
			ProviderType:     session.PaymentProvider.String(),
			ProviderEntityID: resp.ProviderSessionID,
		}); err != nil {
			return nil, err
		}
	}

	result := &types.CheckoutProviderResult{
		ProviderSessionID:       resp.ProviderSessionID,
		ProviderPaymentIntentID: resp.ProviderPaymentIntentID,
		ExpiresAt:               resp.ExpiresAt,
		ProviderMetadata:        resp.ProviderMetadata,
		NextAction:              lo.ToPtr(resp.NextAction),
	}
	return result, nil
}

// recordGatewayHandles writes the provider's identifiers onto the payment. Without it
// the row carries no gateway ids for the life of a pending checkout —
// CreatePaymentForCheckout runs before the provider is contacted and nothing backfilled
// it — so no caller could reconcile it against the gateway.
// It is best effort. The provider has already been called by this point, and on the
// auto-charge path the card may already be captured — failing the checkout here would
// archive the drafts and destroy a subscription the customer has paid for. A missing
// handle only costs reconciliation, which the webhook still covers.
func (s *checkoutSessionService) recordGatewayHandles(
	ctx context.Context,
	paymentID string,
	providerResult *types.CheckoutProviderResult,
) {
	if providerResult == nil {
		return
	}

	updateReq := dto.UpdatePaymentRequest{}
	if providerResult.ProviderSessionID != "" {
		updateReq.GatewayTrackingID = lo.ToPtr(providerResult.ProviderSessionID)
	}
	if providerResult.ProviderPaymentIntentID != "" {
		updateReq.GatewayPaymentID = lo.ToPtr(providerResult.ProviderPaymentIntentID)
	}
	if updateReq.GatewayTrackingID == nil && updateReq.GatewayPaymentID == nil {
		return
	}

	paySvc := NewPaymentService(s.ServiceParams)
	if _, err := paySvc.UpdatePayment(ctx, paymentID, updateReq); err != nil {
		s.Logger.Error(ctx, "failed to record gateway handles on checkout payment",
			"payment_id", paymentID, "error", err)
	}
}

// resolveMaxMandateLimit caps MaxMandateLimit against the tenant's
// PaymentMandateLimits ceiling. UPI only — Card has no ceiling.
func (s *checkoutSessionService) resolveMaxMandateLimit(
	ctx context.Context,
	cfg types.CheckoutPaymentProviderConfig,
	currency string,
) (*decimal.Decimal, error) {
	settingsSvc := NewSettingsService(s.ServiceParams).(*settingsService)
	limits, err := GetSetting[types.PaymentMandateLimits](settingsSvc, ctx, types.SettingKeyPaymentMandateLimits)
	if err != nil {
		return nil, err
	}

	return capMandateLimit(cfg.PaymentMethod, cfg.MaxMandateLimit, currency, limits), nil
}

func capMandateLimit(
	method types.PaymentMethodType,
	callerLimit *decimal.Decimal,
	currency string,
	limits types.PaymentMandateLimits,
) *decimal.Decimal {
	if method == "" {
		method = types.PaymentMethodTypeUPI
	}
	if method != types.PaymentMethodTypeUPI {
		return callerLimit
	}

	limit, ok := limits.MandateLimits[method]
	if !ok || (limit.Currency != "" && !strings.EqualFold(limit.Currency, currency)) {
		return callerLimit
	}

	if callerLimit == nil || callerLimit.GreaterThan(limit.MaxAmount) {
		return &limit.MaxAmount
	}
	return callerLimit
}

func (s *checkoutSessionService) expireLateCheckout(ctx context.Context, session *domainCheckout.CheckoutSession) error {
	if err := s.cleanupCheckoutSession(ctx, session, nil, false); err != nil {
		return err
	}

	return ierr.NewError("checkout session expired").
		WithHint("The payment missed the checkout or subscription deadline.").
		Mark(ierr.ErrAlreadyExists)
}

func (s *checkoutSessionService) completeCheckoutAction(ctx context.Context, session *domainCheckout.CheckoutSession, observedAt time.Time, providerResult *types.CheckoutProviderResult) error {
	// Latest subscriptions also check the service term, using the same payment instant for both deadlines.
	if session.Action == types.CheckoutActionCreateSubscription {
		err := s.completeSubscriptionCheckout(ctx, session, observedAt, providerResult)
		if !ierr.IsNotFound(err) {
			return err
		}

		// Cleanup archives the draft and claims the session in one transaction.
		// Only a confirmed terminal failure should route a capture to reconciliation.
		current, readErr := s.CheckoutSessionRepo.Get(types.WithForceWriter(ctx), session.ID)
		if readErr != nil {
			return readErr
		}
		if current.CheckoutStatus == types.CheckoutStatusExpired || current.CheckoutStatus == types.CheckoutStatusFailed {
			return ierr.NewError("checkout session ended during payment completion").Mark(ierr.ErrAlreadyExists)
		}
		return err
	}

	if !session.ExpiresAt.IsZero() && observedAt.After(session.ExpiresAt) {
		return s.expireLateCheckout(ctx, session)
	}

	switch session.Action {
	case types.CheckoutActionModifySubscription:
		return s.completeModifySubscriptionCheckout(ctx, session, providerResult)
	case types.CheckoutActionWalletTopup:
		return s.completeWalletTopupCheckout(ctx, session, providerResult)
	case types.CheckoutActionAddAddon:
		return s.completeAddAddonCheckout(ctx, session, providerResult)
	case types.CheckoutActionPayInvoice:
		return s.completePayInvoiceCheckout(ctx, session, providerResult)
	default:
		return ierr.NewError("unsupported checkout action for completion").
			WithHint("No completion handler for this action type").
			WithReportableDetails(map[string]any{"action": session.Action}).
			Mark(ierr.ErrValidation)
	}
}

// completePayInvoiceCheckout finalizes the gated one-off invoice and settles its payment.
// Nothing to replay — everything was computed at creation.
func (s *checkoutSessionService) completePayInvoiceCheckout(
	ctx context.Context,
	session *domainCheckout.CheckoutSession,
	providerResult *types.CheckoutProviderResult,
) error {
	if err := dto.ValidateCheckoutSessionForCompletion(session); err != nil {
		return err
	}

	return s.finalizeCheckoutInvoiceAndPayment(
		ctx,
		session.ID,
		*session.CheckoutInvoiceID,
		*session.CheckoutPaymentID,
		providerResult,
	)
}

// completeModifySubscriptionCheckout applies the saved quantity-change request (C), then
// finalizes the existing DRAFT proration invoice and reconciles payment.
// Does not recompute proration — amount is locked on the draft from pay-first execute.
func (s *checkoutSessionService) completeModifySubscriptionCheckout(
	ctx context.Context,
	session *domainCheckout.CheckoutSession,
	providerResult *types.CheckoutProviderResult,
) error {
	if err := dto.ValidateCheckoutSessionForCompletion(session); err != nil {
		return err
	}

	cfg := session.Configuration.ToCheckoutConfiguration()
	params := cfg.ModifySubscriptionParams
	invoiceID := *session.CheckoutInvoiceID
	paymentID := *session.CheckoutPaymentID

	modSvc := NewSubscriptionModificationService(s.ServiceParams).(*subscriptionModificationService)
	// TODO: pay-first flows don't handle a sub cancelled mid-checkout or finalize failing until expiry; handle generically.
	if err := modSvc.applyModifySubscriptionParams(ctx, params); err != nil {
		return err
	}

	if err := s.finalizeCheckoutInvoiceAndPayment(ctx, session.ID, invoiceID, paymentID, providerResult); err != nil {
		return err
	}

	modSvc.publishSystemEvent(ctx, types.WebhookEventSubscriptionUpdated, params.SubscriptionID)
	triggerHubSpotDealSync(ctx, s.ServiceParams, params.SubscriptionID)
	return nil
}

// completeAddAddonCheckout activates the pending addon associations the session gated, then
// finalizes the existing DRAFT proration invoice and reconciles payment.
func (s *checkoutSessionService) completeAddAddonCheckout(
	ctx context.Context,
	session *domainCheckout.CheckoutSession,
	providerResult *types.CheckoutProviderResult,
) error {
	if err := dto.ValidateCheckoutSessionForCompletion(session); err != nil {
		return err
	}

	cfg := session.Configuration.ToCheckoutConfiguration()
	entries := cfg.AddAddonEntries()
	invoiceID := *session.CheckoutInvoiceID
	paymentID := *session.CheckoutPaymentID

	subSvc := &subscriptionService{ServiceParams: s.ServiceParams}
	err := s.DB.WithTx(ctx, func(ctx context.Context) error {
		for _, params := range entries {
			if err := subSvc.applyAddAddonCheckoutParams(ctx, params); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	if err := s.finalizeCheckoutInvoiceAndPayment(ctx, session.ID, invoiceID, paymentID, providerResult); err != nil {
		return err
	}

	for _, params := range entries {
		subSvc.publishSystemEvent(ctx, types.WebhookEventSubscriptionUpdated, params.SubscriptionID)
		triggerHubSpotDealSync(ctx, s.ServiceParams, params.SubscriptionID)
	}
	return nil
}

// completeWalletTopupCheckout finalizes the DRAFT credit-purchase invoice and reconciles
// payment. Wallet credits are applied by the existing ReconcilePaymentStatus hook via
// invoice metadata.wallet_transaction_id.
func (s *checkoutSessionService) completeWalletTopupCheckout(
	ctx context.Context,
	session *domainCheckout.CheckoutSession,
	providerResult *types.CheckoutProviderResult,
) error {
	if err := dto.ValidateCheckoutSessionForCompletion(session); err != nil {
		return err
	}

	cfg := session.Configuration.ToCheckoutConfiguration()
	params := cfg.WalletTopupParams

	w, err := s.WalletRepo.GetWalletByID(ctx, params.WalletID)
	if err != nil {
		return err
	}
	if w.WalletStatus != types.WalletStatusActive {
		return ierr.NewError("wallet is not active").
			WithHint("The wallet must be active to complete a payment-gated top-up").
			WithReportableDetails(map[string]any{
				"wallet_id":     params.WalletID,
				"wallet_status": w.WalletStatus,
				"status":        w.Status,
			}).
			Mark(ierr.ErrValidation)
	}

	return s.finalizeCheckoutInvoiceAndPayment(
		ctx,
		session.ID,
		*session.CheckoutInvoiceID,
		*session.CheckoutPaymentID,
		providerResult,
	)
}

func (s *checkoutSessionService) completeSubscriptionCheckout(ctx context.Context, session *domainCheckout.CheckoutSession, observedAt time.Time, providerResult *types.CheckoutProviderResult) error {
	ids := checkoutResourceIDs(session)
	if ids.SubscriptionID == "" || ids.InvoiceID == "" || ids.PaymentID == "" {
		return ierr.NewError("session has no fulfillment result").
			WithHint("checkout session must have been fulfilled before it can be completed").
			WithReportableDetails(map[string]any{
				"session_id":      session.ID,
				"subscription_id": ids.SubscriptionID,
				"invoice_id":      ids.InvoiceID,
				"payment_id":      ids.PaymentID,
			}).
			Mark(ierr.ErrValidation)
	}

	// Cleanup takes the same checkout lock before touching the draft. Commit the
	// acceptance decision before finalization, which can call external providers.
	var sub *subscription.Subscription
	var paymentAt time.Time
	var late bool
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		current, err := s.CheckoutSessionRepo.GetForUpdate(txCtx, session.ID)
		if err != nil {
			return err
		}
		if current.CheckoutStatus.IsTerminal() {
			return ierr.NewError("checkout session already ended").Mark(ierr.ErrAlreadyExists)
		}

		sub, err = s.SubRepo.GetForUpdate(txCtx, ids.SubscriptionID)
		if err != nil {
			return err
		}

		stored := current.ProviderResult.ToProviderResult()
		if stored != nil && (stored.SettlementStarted || stored.CapturePending) && stored.ProviderPaymentIntentID != "" &&
			providerResult.ProviderPaymentIntentID != "" && stored.ProviderPaymentIntentID != providerResult.ProviderPaymentIntentID {
			return ierr.NewError("checkout is settling another payment").Mark(ierr.ErrInvalidOperation)
		}
		if stored != nil && stored.SettlementStarted {
			if stored.PaymentEventAt == nil {
				return ierr.NewError("accepted checkout payment is missing its timestamp").Mark(ierr.ErrInvalidOperation)
			}
			*providerResult = *stored
			paymentAt = *stored.PaymentEventAt
			return nil
		}

		paymentAt, late = subscriptionCheckoutPaymentTime(current, sub, observedAt, providerResult.PaymentEventAt)
		if late {
			return nil
		}

		merged := types.NewCheckoutProviderResultFrom(stored).Overlay(providerResult).Build()
		merged.PaymentEventAt = &paymentAt
		merged.SettlementStarted = true
		*providerResult = *merged
		return s.CheckoutSessionRepo.UpdateProviderResult(txCtx, session.ID, merged)
	})
	if err != nil {
		return err
	}
	if late {
		return s.expireLateCheckout(ctx, session)
	}

	if err := s.finalizeCheckoutInvoiceAndPayment(ctx, session.ID, ids.InvoiceID, ids.PaymentID, providerResult); err != nil {
		return err
	}

	subSvc := &subscriptionService{ServiceParams: s.ServiceParams}
	return subSvc.activateDraftSubscription(ctx, sub, paymentAt)
}

func subscriptionCheckoutPaymentTime(
	session *domainCheckout.CheckoutSession,
	sub *subscription.Subscription,
	observedAt time.Time,
	eventAt *time.Time,
) (paymentAt time.Time, late bool) {
	paymentAt = observedAt
	if sub.PricingMode == types.SubscriptionPricingLatest {
		// Providers report seconds. A timestamp outside this checkout cannot qualify the payment.
		if eventAt != nil && !eventAt.Before(session.CreatedAt.Truncate(time.Second)) && !eventAt.After(observedAt) {
			paymentAt = *eventAt
		}

		if sub.SubscriptionStatus == types.SubscriptionStatusDraft && sub.EndDate != nil && !paymentAt.Before(*sub.EndDate) {
			return paymentAt, true
		}
	}

	return paymentAt, !session.ExpiresAt.IsZero() && paymentAt.After(session.ExpiresAt)
}

// finalizeCheckoutInvoiceAndPayment finalizes a DRAFT checkout invoice (idempotent),
// marks the checkout payment SUCCEEDED, and reconciles invoice payment status.
func (s *checkoutSessionService) finalizeCheckoutInvoiceAndPayment(
	ctx context.Context,
	sessionID string,
	invoiceID string,
	paymentID string,
	providerResult *types.CheckoutProviderResult,
) error {
	invSvc := NewInvoiceService(s.ServiceParams)
	invResp, err := invSvc.GetInvoice(ctx, invoiceID)
	if err != nil {
		return err
	}

	// Activation can retry after the payment and invoice both settled.
	if providerResult != nil && providerResult.SettlementStarted && invResp.InvoiceStatus == types.InvoiceStatusFinalized && invResp.PaymentStatus == types.PaymentStatusSucceeded {
		paid, err := s.PaymentRepo.Get(types.WithForceWriter(ctx), paymentID)
		if err != nil {
			return err
		}
		if paid.IsPaymentPaid() {
			return nil
		}
	}

	if invResp.InvoiceStatus != types.InvoiceStatusFinalized {
		if err := invSvc.FinalizeInvoice(ctx, invoiceID, dto.FinalizeInvoiceRequest{
			InvoiceStateChangeSource: dto.NewCheckoutSessionSource(sessionID),
		}); err != nil {
			return err
		}
	}

	statusStr := string(types.PaymentStatusSucceeded)
	now := clock.Now()
	updateReq := dto.UpdatePaymentRequest{
		PaymentStatus: &statusStr,
		SucceededAt:   &now,
	}
	attemptReq := dto.RecordAttemptRequest{PaymentStatus: types.PaymentStatusSucceeded}
	if providerResult != nil && providerResult.ProviderPaymentIntentID != "" {
		id := providerResult.ProviderPaymentIntentID
		updateReq.GatewayPaymentID = &id
		attemptReq.GatewayAttemptID = id
	}

	paySvc := NewPaymentService(s.ServiceParams)
	if _, err := paySvc.UpdatePayment(ctx, paymentID, updateReq); err != nil {
		return err
	}

	// After the settle, so a payment that never succeeded leaves no succeeded attempt.
	if err := paySvc.RecordAttempt(ctx, paymentID, attemptReq); err != nil {
		s.Logger.Error(ctx, "failed to record succeeded attempt",
			"payment_id", paymentID, "error", err)
	}

	return invSvc.ReconcilePaymentStatus(ctx, dto.ReconcilePaymentStatusRequest{InvoiceID: invoiceID, PaymentStatus: types.PaymentStatusSucceeded})
}
