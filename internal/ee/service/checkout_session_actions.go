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
	var latestDebit bool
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

		resp, err = s.trySavedMethod(ctx, session, provider, authReq)
		if err != nil {
			return nil, err
		}
		if resp != nil {
			latestDebit = session.Result != nil && session.Result.SubscriptionPricingMode == types.SubscriptionPricingLatest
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
			// Razorpay also echoes the payment ID in the debit notes. A failed
			// secondary mapping must not discard a possibly captured payment.
			if !latestDebit || session.PaymentProvider != types.CheckoutPaymentProviderRazorpay {
				return nil, err
			}
			s.Logger.Error(ctx, "failed to map saved debit order", "payment_id", payResp.ID, "error", err)
		}
	}

	result := &types.CheckoutProviderResult{
		ProviderSessionID:       resp.ProviderSessionID,
		ProviderPaymentIntentID: resp.ProviderPaymentIntentID,
		ExpiresAt:               resp.ExpiresAt,
		ProviderMetadata:        resp.ProviderMetadata,
	}
	if !latestDebit || resp.NextAction.Type != "" {
		result.NextAction = lo.ToPtr(resp.NextAction)
	}

	return result, nil
}

// A saved debit may settle after the link expires. Bound the request to
// leave the grace window available for a notification already in flight.
func (s *checkoutSessionService) trySavedMethod(
	ctx context.Context,
	session *domainCheckout.CheckoutSession,
	provider interfaces.CheckoutProvider,
	req interfaces.AuthorizationLinkRequest,
) (*interfaces.CheckoutProviderResponse, error) {
	latest := session.Result != nil && session.Result.SubscriptionPricingMode == types.SubscriptionPricingLatest
	if latest {
		if !clock.Now().Before(*req.ExpiresAt) {
			return nil, ierr.NewError("checkout expired before charge submission").
				WithHint("Start a new checkout before charging the saved method.").
				Mark(ierr.ErrValidation)
		}

		if session.PaymentProvider == types.CheckoutPaymentProviderRazorpay {
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, *req.ExpiresAt)
			defer cancel()
		}
	}

	resp, charged, err := provider.TryAutoChargingSavedMethod(ctx, req)
	if err != nil {
		if !latest || resp == nil || resp.ProviderSessionID == "" {
			return nil, err
		}

		s.Logger.Info(ctx, "saved debit outcome unknown, keeping checkout open for reconciliation",
			"session_id", session.ID, "payment_id", req.PaymentID, "error", err)
		session.ExpiresAt = checkoutSettlementDeadline(session)
		return resp, nil
	}
	if !charged {
		if err := ctx.Err(); err != nil {
			return nil, ierr.WithError(err).WithHint("Checkout ended while looking up a saved method.").Mark(ierr.ErrInvalidOperation)
		}

		return nil, nil
	}

	settleBy := clock.Now().Add(session.PaymentProvider.SavedMethodSettlement(resp.PaymentMethod))
	if latest {
		// An SDK may deliver a response after cancellation. The locked term
		// covers at most the settlement deadline reserved at session creation.
		settleBy = lo.Earliest(settleBy, checkoutSettlementDeadline(session))
	}

	session.ExpiresAt = lo.Latest(session.ExpiresAt, settleBy)
	return resp, nil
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

func (s *checkoutSessionService) completeCheckoutAction(ctx context.Context, session *domainCheckout.CheckoutSession, providerResult *types.CheckoutProviderResult) error {
	switch session.Action {
	case types.CheckoutActionCreateSubscription:
		err := s.completeSubscriptionCheckout(ctx, session, providerResult)
		if !ierr.IsNotFound(err) {
			return err
		}

		// Cleanup can commit between the term check, invoice settlement and activation.
		current, readErr := s.CheckoutSessionRepo.Get(types.WithForceWriter(ctx), session.ID)
		if readErr != nil {
			return readErr
		}
		if current.CheckoutStatus == types.CheckoutStatusExpired || current.CheckoutStatus == types.CheckoutStatusFailed {
			return ierr.WithError(err).WithHint("Checkout ended before the payment could be applied.").Mark(ierr.ErrAlreadyExists)
		}
		return err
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

func (s *checkoutSessionService) completeSubscriptionCheckout(ctx context.Context, session *domainCheckout.CheckoutSession, providerResult *types.CheckoutProviderResult) error {
	var subscriptionId string
	var invoiceId string
	var paymentId string

	if cfg := session.Configuration.ToCheckoutConfiguration(); cfg.CreateSubscriptionParams != nil {
		subscriptionId = cfg.CreateSubscriptionParams.SubscriptionID
	}
	invoiceId = lo.FromPtr(session.CheckoutInvoiceID)
	paymentId = lo.FromPtr(session.CheckoutPaymentID)

	if session.Result != nil && session.Result.CreateSubscriptionResult != nil {
		legacy := session.Result.CreateSubscriptionResult
		if subscriptionId == "" {
			subscriptionId = legacy.SubscriptionID
		}
		if invoiceId == "" {
			invoiceId = legacy.InvoiceID
		}
		if paymentId == "" {
			paymentId = legacy.PaymentID
		}
	}

	if subscriptionId == "" || invoiceId == "" || paymentId == "" {
		return ierr.NewError("session has no fulfillment result").
			WithHint("checkout session must have been fulfilled before it can be completed").
			WithReportableDetails(map[string]any{
				"session_id":      session.ID,
				"subscription_id": subscriptionId,
				"invoice_id":      invoiceId,
				"payment_id":      paymentId,
			}).
			Mark(ierr.ErrValidation)
	}

	// Older pay-first sessions have no recorded mode. Check their current term
	// just as we do for Latest. Direct checkout always creates a Manual subscription.
	var sub *subscription.Subscription
	var receivedAt time.Time
	if session.Result == nil || session.Result.SubscriptionPricingMode == types.SubscriptionPricingLatest {
		var err error
		sub, receivedAt, err = s.checkoutSubscriptionTerm(ctx, session, subscriptionId)
		if err != nil {
			return err
		}
	}

	if err := s.finalizeCheckoutInvoiceAndPayment(ctx, session.ID, invoiceId, paymentId, providerResult); err != nil {
		return err
	}

	if sub == nil {
		var err error
		sub, err = s.SubRepo.Get(ctx, subscriptionId)
		if err != nil {
			return err
		}
	}

	subSvc := &subscriptionService{ServiceParams: s.ServiceParams}
	return subSvc.activateDraftSubscription(ctx, sub, receivedAt)
}

func (s *checkoutSessionService) checkoutSubscriptionTerm(ctx context.Context, session *domainCheckout.CheckoutSession, subscriptionID string) (*subscription.Subscription, time.Time, error) {
	var receivedAt time.Time
	var sub *subscription.Subscription
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		var err error
		sub, err = s.SubRepo.GetForUpdate(txCtx, subscriptionID)
		if err != nil {
			return err
		}

		receivedAt = clock.Now()
		return nil
	})
	if err != nil {
		return nil, time.Time{}, err
	}

	// A checkout created before term validation may outlive its draft. Use the
	// existing expired-session path so a late capture can be reconciled.
	if sub.PricingMode == types.SubscriptionPricingLatest && sub.SubscriptionStatus == types.SubscriptionStatusDraft &&
		sub.EndDate != nil && !sub.EndDate.After(receivedAt) {
		if err := s.cleanupCheckoutSession(ctx, session, nil, false); err != nil {
			return nil, time.Time{}, err
		}

		return nil, time.Time{}, ierr.NewError("checkout subscription term expired").
			WithHint("The subscription ended before checkout completed.").
			Mark(ierr.ErrAlreadyExists)
	}

	return sub, receivedAt, nil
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
