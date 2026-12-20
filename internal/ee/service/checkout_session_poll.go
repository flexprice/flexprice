package service

import (
	"context"
	"errors"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/clock"
	domainCheckout "github.com/flexprice/flexprice/internal/domain/checkout"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// Poll backoff. Told to the client as next_poll_after_ms and reused as the debounce
// TTL, so the advertised cadence and the gateway-call window cannot drift apart. A
// payment settles within seconds of the customer acting, so a fresh session is worth
// asking about often and an old one is not.
var checkoutPollBackoff = []struct {
	upTo     time.Duration // session age below which this interval applies
	interval time.Duration
}{
	{upTo: 30 * time.Second, interval: 2 * time.Second},
	{upTo: 2 * time.Minute, interval: 5 * time.Second},
}

// checkoutPollBackoffFloor is used once a session is older than every band above.
const checkoutPollBackoffFloor = 10 * time.Second

// checkoutPollInterval returns how long a client should wait before reading the
// session again, and how long a gateway call is debounced for. Zero means stop.
func checkoutPollInterval(session *domainCheckout.CheckoutSession) time.Duration {
	if session == nil || session.CheckoutStatus.IsTerminal() {
		return 0
	}
	age := time.Since(session.CreatedAt)
	for _, band := range checkoutPollBackoff {
		if age < band.upTo {
			return band.interval
		}
	}
	return checkoutPollBackoffFloor
}

// refreshSessionFromGateway reconciles a non-terminal session against the provider and
// completes it if the customer has paid — the recovery path for a webhook that was
// late, dropped, or errored. The client asserts nothing; every transition runs through
// CompleteCheckoutSession, and MarkCompleted's conditional UPDATE is what makes a third
// caller safe.
//
// stale=true means this response is stored state that was not checked against the
// provider — debounced, or the gateway did not answer. Errors are never returned: a
// customer who paid and sees an error is worse off than one who sees "processing".
// reconcileResult reports what a reconciliation attempt did. stale means the response
// about to be served was not checked against the provider — debounced, or the gateway
// did not answer, or this provider has no read API. completed means the session was
// claimed and the caller must re-read it.
type reconcileResult struct {
	stale     bool
	completed bool
}

func (s *checkoutSessionService) refreshSessionFromGateway(
	ctx context.Context,
	session *domainCheckout.CheckoutSession,
) reconcileResult {
	if session == nil || session.CheckoutStatus.IsTerminal() {
		// A finished session is final, not unchecked.
		return reconcileResult{}
	}
	if session.CheckoutPaymentID == nil {
		// Fulfilment never reached payment creation, so the provider has nothing to
		// say about this session yet — but it was not consulted either.
		return reconcileResult{stale: true}
	}

	// Debounce. Acquired and never released — TTL expiry is the window, which is why
	// this uses single-shot AcquireLock: a caller inside the window is turned away, not
	// queued. Fails open, since losing it costs one extra gateway call whereas failing
	// closed would silently stop all reconciliation. Safe only while the outbound rate
	// limiter provides a second ceiling.
	if s.Locker != nil {
		lockKey := cache.GenerateKey(ctx, cache.PrefixCheckoutPollLock, *session.CheckoutPaymentID)
		lock, err := s.Locker.AcquireLock(ctx, lockKey, checkoutPollInterval(session))
		if err != nil {
			s.Logger.Info(ctx, "checkout poll debounce unavailable, calling gateway anyway",
				"session_id", session.ID, "error", err)
		} else if lock != nil && !lock.AcquiredSuccessfully() {
			return reconcileResult{stale: true}
		}
	}

	state, err := s.fetchProviderPaymentState(ctx, session)
	if err != nil {
		s.Logger.Error(ctx, "checkout poll gateway fetch failed",
			"session_id", session.ID,
			"payment_id", *session.CheckoutPaymentID,
			"error", err)
		return reconcileResult{stale: true}
	}
	if state == nil {
		// No handles recorded, or this provider has no read API: the session was not
		// checked against the gateway, so the answer is stored state.
		return reconcileResult{stale: true}
	}

	paid := state.Status == types.PaymentStatusSucceeded || state.Status == types.PaymentStatusOverpaid
	result := &types.CheckoutProviderResult{
		ProviderPaymentIntentID: state.GatewayPaymentID,
		PaymentEventAt:          state.PaymentEventAt,
	}
	if result.PaymentEventAt == nil {
		result.PaymentEventAt = lo.ToPtr(clock.Now())
	}

	if paid && session.Action == types.CheckoutActionCreateSubscription {
		if err := s.recordCheckoutPaymentObservation(ctx, session.ID, result); err != nil {
			s.Logger.Error(ctx, "failed to record checkout payment observation", "session_id", session.ID, "error", err)
			return reconcileResult{stale: true}
		}
	}

	failedIDs := state.FailedGatewayPaymentIDs
	if state.Status == types.PaymentStatusFailed && state.GatewayPaymentID != "" {
		failedIDs = append(failedIDs, state.GatewayPaymentID)
	}
	for _, id := range failedIDs {
		if err := NewPaymentService(s.ServiceParams).RecordAttempt(ctx, *session.CheckoutPaymentID, dto.RecordAttemptRequest{
			PaymentStatus:    types.PaymentStatusFailed,
			GatewayAttemptID: id,
		}); err != nil {
			s.Logger.Error(ctx, "failed to record polled failed attempt",
				"error", err,
				"session_id", session.ID,
				"gateway_attempt_id", id)
		}
	}

	// An auto-charge has no link to retry on, so its decline ends the session, as the payment.failed webhook does.
	if state.Status == types.PaymentStatusFailed && dto.ToCheckoutSessionResponse(session).IsAutoCharge() {
		if err := s.CleanupCheckoutSession(ctx, session.ID, errors.New("Payment failed")); err != nil {
			s.Logger.Error(ctx, "failed to end checkout session after polled auto-charge decline",
				"error", err,
				"session_id", session.ID)
			return reconcileResult{stale: true}
		}
		return reconcileResult{completed: true}
	}

	// Success transitions only. A declined payment is deliberately left PENDING — the
	// link is still live and the customer may retry, and writing FAILED would close
	// that window and then block the retry from reaching SUCCEEDED. Abandonment is the
	// sweeper's job.
	if !paid {
		return reconcileResult{}
	}

	if err := s.CompleteCheckoutSession(ctx, session.ID, result); err != nil {
		if ierr.IsAlreadyExists(err) {
			if err := s.refundExpiredSubscriptionPayment(ctx, session); err != nil {
				s.Logger.Error(ctx, "late checkout payment requires reconciliation",
					"session_id", session.ID, "payment_id", *session.CheckoutPaymentID, "error", err)
			}

			return reconcileResult{completed: true}
		}

		s.Logger.Error(ctx, "checkout poll completion failed",
			"session_id", session.ID, "error", err)
		return reconcileResult{stale: true}
	}

	return reconcileResult{completed: true}
}

// Commit the first confirmed time separately so a failed completion can retry after expiry.
func (s *checkoutSessionService) recordCheckoutPaymentObservation(ctx context.Context, id string, result *types.CheckoutProviderResult) error {
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		current, err := s.CheckoutSessionRepo.GetForUpdate(txCtx, id)
		if err != nil {
			return err
		}
		if current.CheckoutStatus == types.CheckoutStatusCompleted {
			return nil
		}

		stored := current.ProviderResult.ToProviderResult()
		if stored != nil && (stored.SettlementStarted || stored.CapturePending) {
			if stored.ProviderPaymentIntentID != "" && result.ProviderPaymentIntentID != "" && stored.ProviderPaymentIntentID != result.ProviderPaymentIntentID {
				return ierr.NewError("checkout already has a different capture").Mark(ierr.ErrInvalidOperation)
			}
			result.PaymentEventAt = stored.PaymentEventAt
			if stored.ProviderPaymentIntentID == "" && result.ProviderPaymentIntentID != "" {
				stored.ProviderPaymentIntentID = result.ProviderPaymentIntentID
				return s.CheckoutSessionRepo.UpdateProviderResult(txCtx, id, stored)
			}
			return nil
		}

		merged := types.NewCheckoutProviderResultFrom(stored).Overlay(result).Build()
		merged.CapturePending = true
		return s.CheckoutSessionRepo.UpdateProviderResult(txCtx, id, merged)
	})
}

// Polling and webhook retries must share the provider's late-capture refund path.
type lateCaptureRefunder interface {
	RefundLateCapturedPayment(ctx context.Context, paymentID, providerPaymentID string, payments interfaces.PaymentService) error
}

func (s *checkoutSessionService) refundExpiredSubscriptionPayment(ctx context.Context, session *domainCheckout.CheckoutSession) error {
	if session.Action != types.CheckoutActionCreateSubscription {
		return nil
	}

	// Another poll may have completed the checkout. Refund only a confirmed terminal failure.
	current, err := s.CheckoutSessionRepo.Get(types.WithForceWriter(ctx), session.ID)
	if err != nil {
		return err
	}
	if current.CheckoutStatus != types.CheckoutStatusExpired && current.CheckoutStatus != types.CheckoutStatusFailed {
		return nil
	}
	if current.ProviderResult == nil || !current.ProviderResult.CapturePending {
		return nil
	}
	gatewayID := current.ProviderResult.ProviderPaymentIntentID
	if current.CheckoutPaymentID == nil {
		return ierr.NewError("missing payment for late checkout").Mark(ierr.ErrValidation)
	}

	ctx, err = s.scopeCheckout(ctx, current.CustomerID, current.PaymentProvider)
	if err != nil {
		return err
	}
	provider, err := s.resolveCheckoutProvider(ctx, current.PaymentProvider)
	if err != nil {
		return err
	}
	refunder, ok := provider.(lateCaptureRefunder)
	if !ok {
		return ierr.NewError("checkout provider cannot refund a late capture").Mark(ierr.ErrNotImplemented)
	}

	// A paid link can precede the gateway's assignment of its charge ID.
	if gatewayID == "" {
		state, err := s.fetchProviderPaymentState(ctx, current)
		if err != nil {
			return err
		}
		if state == nil || state.GatewayPaymentID == "" || (state.Status != types.PaymentStatusSucceeded && state.Status != types.PaymentStatusOverpaid) {
			return ierr.NewError("late checkout capture has no confirmed gateway payment ID").Mark(ierr.ErrInvalidOperation)
		}
		gatewayID = state.GatewayPaymentID
	}

	if err := refunder.RefundLateCapturedPayment(ctx, *current.CheckoutPaymentID, gatewayID, NewPaymentService(s.ServiceParams)); err != nil {
		return err
	}

	// A crash before this write replays the same idempotent provider refund.
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		locked, err := s.CheckoutSessionRepo.GetForUpdate(txCtx, current.ID)
		if err != nil {
			return err
		}
		if locked.ProviderResult == nil || !locked.ProviderResult.CapturePending {
			return nil
		}
		if id := locked.ProviderResult.ProviderPaymentIntentID; id != "" && id != gatewayID {
			return nil
		}

		locked.ProviderResult.ProviderPaymentIntentID = gatewayID
		locked.ProviderResult.CapturePending = false
		return s.CheckoutSessionRepo.UpdateProviderResult(txCtx, locked.ID, locked.ProviderResult.ToProviderResult())
	})
}

// fetchProviderPaymentState asks the session's provider what happened to its payment.
// Provider-agnostic: the handles come off the payment row (written at creation by
// recordGatewayHandles) and go back to the adapter that produced them, which is the
// only thing that knows what kind of object each id is.
//
// Returns (nil, nil) when there is nothing to ask — no handles, or no read API.
func (s *checkoutSessionService) fetchProviderPaymentState(
	ctx context.Context,
	session *domainCheckout.CheckoutSession,
) (*interfaces.PaymentState, error) {
	p, err := s.PaymentRepo.Get(ctx, *session.CheckoutPaymentID)
	if err != nil {
		return nil, err
	}

	req := interfaces.PaymentStateRequest{
		GatewayPaymentID:  lo.FromPtr(p.GatewayPaymentID),
		GatewayTrackingID: lo.FromPtr(p.GatewayTrackingID),
		InvoiceID:         p.DestinationID,
	}

	// recordGatewayHandles is best effort — it must not fail a checkout whose money may
	// already be taken — so the payment can be missing handles the provider did return.
	// The session kept its own copy, and without this fallback such a checkout could
	// never be reconciled and would expire unpaid-looking after a lost webhook.
	if req.GatewayPaymentID == "" && req.GatewayTrackingID == "" {
		if pr := session.ProviderResult.ToProviderResult(); pr != nil {
			req.GatewayPaymentID = pr.ProviderPaymentIntentID
			req.GatewayTrackingID = pr.ProviderSessionID
		}
	}

	if req.GatewayPaymentID == "" && req.GatewayTrackingID == "" {
		// The provider was never reached, or the session predates handle recording.
		return nil, nil
	}

	provider, err := s.resolveCheckoutProvider(ctx, session.PaymentProvider)
	if err != nil {
		return nil, err
	}

	state, err := provider.FetchPaymentState(ctx, req)
	if err != nil {
		if ierr.IsNotImplemented(err) {
			// This provider reconciles by webhook only. Not a failure.
			s.Logger.Debug(ctx, "checkout provider has no payment state read, skipping poll",
				"session_id", session.ID, "provider", session.PaymentProvider)
			return nil, nil
		}
		return nil, err
	}
	return state, nil
}

func (s *checkoutSessionService) resolveCheckoutProvider(
	ctx context.Context,
	provider types.CheckoutPaymentProvider,
) (interfaces.CheckoutProvider, error) {
	return s.IntegrationFactory.GetCheckoutProvider(
		ctx,
		provider,
		NewCustomerService(s.ServiceParams),
		NewInvoiceService(s.ServiceParams),
	)
}
