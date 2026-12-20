package service

import (
	"context"
	"encoding/json"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/flexprice/flexprice/internal/activity"
	"github.com/flexprice/flexprice/internal/domain/addonassociation"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainCheckout "github.com/flexprice/flexprice/internal/domain/checkout"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/metrics"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

// Checkout charge modes, a metrics label; "none" means the gateway was not contacted yet.
const (
	chargeModeNone        = "none"
	chargeModeAutoCharge  = "auto_charge"
	chargeModeAuthLink    = "auth_link"
	chargeModePaymentLink = "payment_link"
)

type CheckoutSessionService = interfaces.CheckoutSessionService

type checkoutSessionService struct {
	ServiceParams
}

func NewCheckoutSessionService(params ServiceParams) interfaces.CheckoutSessionService {
	return &checkoutSessionService{ServiceParams: params}
}

// pendingCheckoutSessions returns the subscription's payment-gated changes that are still open.
func pendingCheckoutSessions(ctx context.Context, sp ServiceParams, subscriptionID string) ([]*domainCheckout.CheckoutSession, error) {
	return sp.CheckoutSessionRepo.List(ctx, &types.CheckoutSessionFilter{
		QueryFilter:      types.NewNoLimitPublishedQueryFilter(),
		Actions:          []types.CheckoutAction{types.CheckoutActionModifySubscription, types.CheckoutActionAddAddon},
		CheckoutStatuses: []types.CheckoutStatus{types.CheckoutStatusInitiated, types.CheckoutStatusPending},
		Configuration:    &types.CheckoutConfigurationFilter{SubscriptionID: subscriptionID},
	})
}

// ensureNoPendingCheckoutSession rejects a second payment-gated change while one is still open.
func ensureNoPendingCheckoutSession(ctx context.Context, sp ServiceParams, subscriptionID string) error {
	existing, err := pendingCheckoutSessions(ctx, sp, subscriptionID)
	if err != nil {
		return err
	}
	if len(existing) == 0 {
		return nil
	}

	return ierr.NewError("a pending checkout session already exists for this subscription").
		WithHint("Complete or cancel the existing checkout before starting another payment-gated change").
		WithReportableDetails(map[string]any{
			"subscription_id":     subscriptionID,
			"checkout_session_id": existing[0].ID,
		}).
		Mark(ierr.ErrAlreadyExists)
}

// openCheckoutSessionIDs returns the ids of the customer's checkout sessions that are still open.
func openCheckoutSessionIDs(ctx context.Context, sp ServiceParams, customerID string) ([]string, error) {
	sessions, err := sp.CheckoutSessionRepo.List(ctx, &types.CheckoutSessionFilter{
		QueryFilter:      types.NewNoLimitQueryFilter(),
		CustomerIDs:      []string{customerID},
		CheckoutStatuses: types.ActiveCheckoutStatuses(),
	})
	if err != nil {
		return nil, err
	}
	return lo.Map(sessions, func(sess *domainCheckout.CheckoutSession, _ int) string { return sess.ID }), nil
}

func (s *checkoutSessionService) Create(ctx context.Context, req dto.CreateCheckoutSessionRequest) (*dto.CheckoutSessionResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	cfg := &types.CheckoutPaymentProviderConfig{}
	if req.PaymentProviderConfig != nil {
		cfg = req.PaymentProviderConfig
	}
	if cfg.CollectionMethod == "" {
		cfg.CollectionMethod = types.CollectionMethodSendInvoice
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	// Write the normalized config back so ToCheckoutSession persists the resolved defaults.
	req.PaymentProviderConfig = cfg

	customer, err := s.CustomerRepo.GetByLookupKey(ctx, req.CustomerExternalID)
	if err != nil {
		return nil, err
	}

	if customer.Status != types.StatusPublished {
		return nil, ierr.NewError("customer is not active").
			WithHint("The customer must be active to create a checkout session").
			WithReportableDetails(map[string]any{"customer_id": customer.ID, "status": customer.Status}).
			Mark(ierr.ErrValidation)
	}
	ctx, err = s.scopeCheckout(ctx, customer.ID, req.PaymentProvider)
	if err != nil {
		return nil, err
	}

	session := req.ToCheckoutSession(ctx, customer.ID)

	if err := s.CheckoutSessionRepo.Create(ctx, session); err != nil {
		// TODO: on ErrAlreadyExists (idempotency key conflict), consider fetching and returning
		// the existing session transparently (HTTP 200) instead of propagating 409
		return nil, err
	}

	if err := s.executeCheckoutAction(ctx, session); err != nil {
		// Best-effort cleanup: archive entities + mark session failed.
		// Log cleanup errors but return the original fulfillment error.
		if _, cleanupErr := s.terminateCheckoutSession(ctx, session, err, false); cleanupErr != nil {
			s.Logger.Error(ctx, "checkout cleanup failed after fulfillment error",
				"session_id", session.ID,
				"error", cleanupErr,
				"original_err", err,
			)
		}
		return nil, err
	}

	resp := s.toPollableResponse(ctx, session, false)
	metrics.RecordCounter(ctx, metrics.CheckoutSessions, 1, checkoutMetricLabels(session, types.CheckoutStatusInitiated)...)
	s.publishCheckoutEvent(ctx, resp, types.WebhookEventCheckoutSessionInitiated)
	return resp, nil
}

func (s *checkoutSessionService) Get(ctx context.Context, id string) (*dto.CheckoutSessionResponse, error) {
	if id == "" {
		return nil, ierr.NewError("id is required").
			WithHint("checkout session ID cannot be empty").
			Mark(ierr.ErrValidation)
	}

	session, err := s.CheckoutSessionRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	return s.toPollableResponse(ctx, session, false), nil
}

// GetAndReconcile is Get plus read-triggered reconciliation against the payment
// provider, so a lost webhook does not leave a paying customer watching a spinner.
//
// Separate from Get because reconciliation contacts the gateway and can complete a
// session: only a caller acting for the customer should trigger it. Internal readers
// — the outbound webhook payload builder, for one — must use Get.
func (s *checkoutSessionService) GetByPaymentID(ctx context.Context, paymentID string) (*dto.CheckoutSessionResponse, error) {
	// An empty id is "not a checkout payment", not a bad request: webhook handlers
	// pass whatever the gateway sent back and expect nil for anything unrelated.
	if paymentID == "" {
		return nil, nil
	}

	session, err := s.CheckoutSessionRepo.GetSessionByPaymentID(ctx, paymentID)
	if err != nil {
		return nil, err
	}
	if session == nil {
		return nil, nil
	}

	return dto.ToCheckoutSessionResponse(session), nil
}

func (s *checkoutSessionService) GetAndReconcile(ctx context.Context, id string, expand types.Expand) (*dto.CheckoutSessionResponse, error) {
	if id == "" {
		return nil, ierr.NewError("id is required").
			WithHint("checkout session ID cannot be empty").
			Mark(ierr.ErrValidation)
	}

	session, err := s.CheckoutSessionRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	// Never fails the read — see refreshSessionFromGateway.
	reconciled := s.refreshSessionFromGateway(ctx, session)
	if reconciled.completed {
		// Completion mutated the row; the copy above is behind it.
		session, err = s.CheckoutSessionRepo.Get(ctx, id)
		if err != nil {
			return nil, err
		}
	}

	resp := s.toPollableResponse(ctx, session, reconciled.stale)
	if err := s.expandCheckoutSession(ctx, resp, expand); err != nil {
		return nil, err
	}
	return resp, nil
}

// expandCheckoutSession attaches the session's invoice and payment when asked for. Reads by id
// also return a finished session's archived payment and deleted draft invoice.
func (s *checkoutSessionService) expandCheckoutSession(ctx context.Context, resp *dto.CheckoutSessionResponse, expand types.Expand) error {
	var err error
	if expand.Has(types.ExpandInvoice) && resp.CheckoutInvoiceID != nil {
		if resp.CheckoutInvoice, err = NewInvoiceService(s.ServiceParams).GetInvoice(ctx, *resp.CheckoutInvoiceID); err != nil {
			return err
		}
	}
	if expand.Has(types.ExpandPayment) && resp.CheckoutPaymentID != nil {
		if resp.CheckoutPayment, err = NewPaymentService(s.ServiceParams).GetPayment(ctx, dto.GetPaymentRequest{ID: *resp.CheckoutPaymentID, SkipGatewaySync: true}); err != nil {
			return err
		}
	}
	return nil
}

// toPollableResponse adds the fields a client needs to poll: whether the session is
// finished, when to ask again, whether this answer was checked against the provider,
// and the payment being waited on. Every response carries these, not just the read —
// create is where a client gets the URL, so a zero interval there would stop it before
// it began.
func (s *checkoutSessionService) toPollableResponse(
	ctx context.Context,
	session *domainCheckout.CheckoutSession,
	stale bool,
) *dto.CheckoutSessionResponse {
	resp := dto.ToCheckoutSessionResponse(session)
	resp.Stale = stale
	resp.NextPollAfterMs = checkoutPollInterval(session).Milliseconds()
	resp.Payment = s.checkoutPaymentBlock(ctx, session)
	return resp
}

// checkoutPaymentBlock summarises the payment a session is waiting on. Best effort —
// a session is still readable when its payment is not.
func (s *checkoutSessionService) checkoutPaymentBlock(
	ctx context.Context,
	session *domainCheckout.CheckoutSession,
) *dto.CheckoutPaymentBlock {
	if session.CheckoutPaymentID == nil {
		return nil
	}
	p, err := s.PaymentRepo.Get(ctx, *session.CheckoutPaymentID)
	if err != nil {
		s.Logger.Error(ctx, "failed to load checkout payment for response",
			"session_id", session.ID,
			"payment_id", *session.CheckoutPaymentID,
			"error", err)
		return nil
	}
	return &dto.CheckoutPaymentBlock{
		ID:      p.ID,
		Status:  p.PaymentStatus,
		Gateway: lo.FromPtr(p.PaymentGateway),
	}
}

func (s *checkoutSessionService) List(ctx context.Context, filter *types.CheckoutSessionFilter) (*dto.ListCheckoutSessionsResponse, error) {
	if filter == nil {
		filter = types.NewDefaultCheckoutSessionFilter()
	}
	if filter.QueryFilter == nil {
		filter.QueryFilter = types.NewDefaultQueryFilter()
	}

	if err := filter.Validate(); err != nil {
		return nil, err
	}

	sessions, err := s.CheckoutSessionRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	count, err := s.CheckoutSessionRepo.Count(ctx, filter)
	if err != nil {
		return nil, err
	}

	items := make([]*dto.CheckoutSessionResponse, len(sessions))
	for i, sess := range sessions {
		items[i] = dto.ToCheckoutSessionResponse(sess)
	}

	result := types.NewListResponse(items, count, filter.GetLimit(), filter.GetOffset())
	return &result, nil
}

func (s *checkoutSessionService) Delete(ctx context.Context, id string) error {
	if id == "" {
		return ierr.NewError("id is required").
			WithHint("checkout session ID cannot be empty").
			Mark(ierr.ErrValidation)
	}

	session, err := s.CheckoutSessionRepo.Get(ctx, id)
	if err != nil {
		return err
	}

	// Archiving alone leaves checkout_status pending, so the row keeps holding its
	// idempotency key and keeps blocking the per-wallet pending guard while being
	// invisible to every service query. Reach a terminal state first.
	if err := s.cleanupCheckoutSession(ctx, session, nil, false); err != nil {
		return err
	}

	return s.CheckoutSessionRepo.Delete(ctx, id)
}

func (s *checkoutSessionService) Cancel(ctx context.Context, id string) (*dto.CheckoutSessionResponse, error) {
	if id == "" {
		return nil, ierr.NewError("id is required").
			WithHint("checkout session ID cannot be empty").
			Mark(ierr.ErrValidation)
	}

	ctx = types.WithForceWriter(ctx)
	session, err := s.CheckoutSessionRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	switch session.CheckoutStatus {
	case types.CheckoutStatusCompleted:
		return nil, ierr.NewError("checkout session already completed").
			WithHint("A completed session cannot be cancelled").
			Mark(ierr.ErrValidation)
	case types.CheckoutStatusFailed, types.CheckoutStatusExpired:
		return s.toPollableResponse(ctx, session, false), nil
	}

	// Before expiry a paid session cannot be cancelled; after it, the payment is refunded as a late capture.
	if paymentID := lo.FromPtr(session.CheckoutPaymentID); paymentID != "" && clock.Now().Before(session.ExpiresAt) {
		p, err := s.PaymentRepo.Get(ctx, paymentID)
		if err != nil && !ierr.IsNotFound(err) {
			return nil, err
		}
		if p.IsPaymentPaid() {
			return nil, ierr.NewError("checkout payment already succeeded").
				WithHintf("session %s has been paid and cannot be cancelled", session.ID).
				Mark(ierr.ErrInvalidOperation)
		}
	}

	if err := s.cleanupCheckoutSession(ctx, session, nil, true); err != nil {
		return nil, err
	}

	final, err := s.CheckoutSessionRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if final.CheckoutStatus == types.CheckoutStatusCompleted {
		return nil, ierr.NewError("checkout session already completed").
			WithHint("A completed session cannot be cancelled").
			Mark(ierr.ErrValidation)
	}

	return s.toPollableResponse(ctx, final, false), nil
}

func (s *checkoutSessionService) CleanupCheckoutSession(ctx context.Context, sessionID string, reason error) error {
	if sessionID == "" {
		return ierr.NewError("session ID is required").
			WithHint("checkout session ID cannot be empty").
			Mark(ierr.ErrValidation)
	}
	session, err := s.CheckoutSessionRepo.Get(ctx, sessionID)
	if err != nil {
		return err
	}

	return s.cleanupCheckoutSession(ctx, session, reason, false)
}

// Keep the invoice available for recovery if returning prepaid credits fails.
func (s *checkoutSessionService) discardCheckoutInvoice(ctx context.Context, session *domainCheckout.CheckoutSession, invoiceID string) error {
	if err := s.voidCheckoutInvoiceIfPartiallyPaid(ctx, session, invoiceID); err != nil {
		return err
	}

	return archiveDraftInvoice(ctx, s.ServiceParams, invoiceID)
}

func (s *checkoutSessionService) voidCheckoutInvoiceIfPartiallyPaid(ctx context.Context, session *domainCheckout.CheckoutSession, invoiceID string) error {
	inv, err := s.InvoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		return err
	}

	if inv.InvoiceStatus != types.InvoiceStatusDraft && inv.InvoiceStatus != types.InvoiceStatusFinalized {
		return nil
	}

	unreturned := inv.AmountPaid.Add(inv.TotalPrepaidCreditsApplied).Sub(inv.RefundedAmount)
	if !unreturned.IsPositive() {
		return nil
	}

	_, err = NewInvoiceService(s.ServiceParams).VoidInvoice(ctx, invoiceID, dto.InvoiceVoidRequest{
		Metadata: types.Metadata{
			"void_reason":         "checkout_session_expired",
			"checkout_session_id": session.ID,
		},
		InvoiceStateChangeSource: dto.NewCheckoutSessionSource(session.ID),
	})
	return err
}

// cleanupCheckoutSession terminates the session and publishes checkout.session.failed
// (reason set) or checkout.session.expired (no reason). A cancel also sets cancelled_at
// and publishes checkout.session.cancelled.
func (s *checkoutSessionService) cleanupCheckoutSession(ctx context.Context, session *domainCheckout.CheckoutSession, reason error, cancelled bool) error {
	terminated, err := s.terminateCheckoutSession(ctx, session, reason, cancelled)
	if err != nil || !terminated {
		return err
	}

	resp := dto.ToCheckoutSessionResponse(session)
	if reason != nil {
		s.publishCheckoutEvent(ctx, resp, types.WebhookEventCheckoutSessionFailed)
	} else {
		s.publishCheckoutEvent(ctx, resp, types.WebhookEventCheckoutSessionExpired)
	}
	if cancelled {
		s.publishCheckoutEvent(ctx, resp, types.WebhookEventCheckoutSessionCancelled)
	}
	return nil
}

// terminate cleans up a checkout session without webhook publishing.
func (s *checkoutSessionService) terminateCheckoutSession(ctx context.Context, session *domainCheckout.CheckoutSession, reason error, cancelled bool) (bool, error) {
	if session.CheckoutStatus.IsTerminal() {
		return false, nil
	}

	status := types.CheckoutStatusExpired
	var failureReason *string
	if reason != nil {
		status = types.CheckoutStatusFailed
		msg := reason.Error()
		failureReason = &msg
	}

	terminalAction := activity.CheckoutSessionExpired
	if status == types.CheckoutStatusFailed {
		terminalAction = activity.CheckoutSessionFailed
	}

	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.cleanupCheckoutResources(txCtx, session, reason); err != nil {
			return err
		}

		txCtx = activity.WithAction(txCtx, session.ID, terminalAction)
		claimed, err := s.CheckoutSessionRepo.MarkTerminal(txCtx, session.ID, status, failureReason, cancelled)
		if err != nil {
			return err
		}
		if !claimed {
			return ierr.NewError("checkout session already in terminal state").
				WithHintf("session %s was claimed by another process", session.ID).
				Mark(ierr.ErrAlreadyExists)
		}
		return nil
	})
	if err != nil {
		if ierr.IsAlreadyExists(err) {
			return false, nil
		}
		return false, err
	}

	session.CheckoutStatus = status
	session.FailureReason = failureReason
	metrics.RecordCounter(ctx, metrics.CheckoutSessions, 1, checkoutMetricLabels(session, status)...)
	return true, nil
}

func (s *checkoutSessionService) cleanupCheckoutResources(ctx context.Context, session *domainCheckout.CheckoutSession, reason error) error {
	cfg := session.Configuration.ToCheckoutConfiguration()

	if cfg.WalletTopupParams != nil && cfg.WalletTopupParams.WalletTransactionID != "" {
		failReason := "checkout session expired before payment"
		if reason != nil {
			failReason = reason.Error()
		}
		if err := NewWalletService(s.ServiceParams).FailPurchasedCreditTransaction(ctx, cfg.WalletTopupParams.WalletTransactionID, failReason); err != nil {
			if ierr.IsInvalidOperation(err) {
				return ierr.NewError("checkout session already in terminal state").
					WithHintf("session %s was claimed by another process", session.ID).
					Mark(ierr.ErrAlreadyExists)
			}
			return err
		}
	}

	subID := ""
	if cfg.CreateSubscriptionParams != nil {
		subID = cfg.CreateSubscriptionParams.SubscriptionID
	}
	paymentID := lo.FromPtr(session.CheckoutPaymentID)
	invoiceID := lo.FromPtr(session.CheckoutInvoiceID)
	if session.Result != nil && session.Result.CreateSubscriptionResult != nil {
		res := session.Result.CreateSubscriptionResult
		if subID == "" {
			subID = res.SubscriptionID
		}
		if paymentID == "" {
			paymentID = res.PaymentID
		}
		if invoiceID == "" {
			invoiceID = res.InvoiceID
		}
	}

	if subID != "" {
		subSvc := &subscriptionService{ServiceParams: s.ServiceParams}
		if err := subSvc.archiveDraftCheckoutSubscription(ctx, subID); err != nil {
			return err
		}
	}

	// Only the attaches wrote anything: a gated removal leaves its association active and
	// billable until payment lands, so an abandoned checkout has nothing to undo for it.
	var ids []string
	priceIDsByAssociation := map[string][]string{}
	for _, params := range cfg.AddAddonEntries() {
		for _, ref := range params.Addons {
			ids = append(ids, ref.AssociationID)
			priceIDsByAssociation[ref.AssociationID] = ref.OverridePriceIDs()
		}
	}
	if len(ids) > 0 {

		associations, err := s.AddonAssociationRepo.GetByIDs(ctx, ids)
		if err != nil {
			s.Logger.Error(ctx, "failed to load pending addon associations for checkout cleanup",
				"association_ids", ids, "error", err)
			return err
		}

		pending := lo.FilterMap(associations, func(a *addonassociation.AddonAssociation, _ int) (string, bool) {
			return a.ID, a.AddonStatus == types.AddonStatusPending
		})
		if len(pending) > 0 {
			if err := s.AddonAssociationRepo.DeleteBulk(ctx, pending); err != nil {
				s.Logger.Error(ctx, "failed to archive pending addon associations",
					"association_ids", pending, "error", err)
				return err
			}
		}

		// Override prices of attaches that never activated are referenced by nothing.
		priceIDs := lo.FlatMap(pending, func(id string, _ int) []string { return priceIDsByAssociation[id] })
		if len(priceIDs) > 0 {
			if err := s.PriceRepo.DeleteBulk(ctx, priceIDs); err != nil {
				s.Logger.Error(ctx, "failed to delete override prices of pending addon associations",
					"price_ids", priceIDs, "error", err)
				return err
			}
		}
	}

	if paymentID != "" {
		if session.PaymentProvider.ClosesLinkOnSessionEnd() {
			if err := s.closeCheckoutLinkAfterCommit(ctx, paymentID); err != nil {
				return err
			}
		}
		if err := s.PaymentRepo.Delete(ctx, paymentID); err != nil {
			return err
		}
	}

	if invoiceID != "" {
		return s.discardCheckoutInvoice(ctx, session, invoiceID)
	}
	return nil
}

// closeCheckoutLinkAfterCommit closes the session's unpaid gateway link once the session's end is committed.
func (s *checkoutSessionService) closeCheckoutLinkAfterCommit(ctx context.Context, paymentID string) error {
	p, err := s.PaymentRepo.Get(ctx, paymentID)
	if err != nil {
		if ierr.IsNotFound(err) {
			return nil
		}
		return err
	}
	if p.IsPaymentPaid() || lo.FromPtr(p.GatewayTrackingID) == "" {
		return nil
	}

	closeCtx := types.WithoutDBTransaction(ctx)
	closeLink := func() {
		NewPaymentService(s.ServiceParams).(*paymentService).closeProviderLink(closeCtx, p.DestinationID, p)
	}
	if !types.RegisterPostCommit(ctx, closeLink) {
		closeLink()
	}
	return nil
}

// archiveDraftInvoice archives an unpaid checkout draft along with the coupon applications computed onto it.
func archiveDraftInvoice(ctx context.Context, sp ServiceParams, invoiceID string) error {
	filter := types.NewNoLimitCouponApplicationFilter()
	filter.InvoiceIDs = []string{invoiceID}
	applications, err := sp.CouponApplicationRepo.List(ctx, filter)
	if err != nil {
		return err
	}
	for _, application := range applications {
		if err := sp.CouponApplicationRepo.Delete(ctx, application.ID); err != nil {
			return err
		}
	}

	return sp.InvoiceRepo.Delete(ctx, invoiceID)
}

const cleanupExpiredBatchSize = 1000

func (s *checkoutSessionService) CleanupAllExpiredSessions(ctx context.Context, effectiveDate *time.Time) (*types.CheckoutSessionCleanupResult, error) {
	cutoff := clock.Now()
	if effectiveDate != nil {
		cutoff = effectiveDate.UTC()
	}

	result := &types.CheckoutSessionCleanupResult{}

	for {
		// Failed sessions stay listed ahead of unprocessed ones, so skip past them.
		sessions, err := s.CheckoutSessionRepo.ListExpiredCheckoutSessions(ctx, cutoff, cleanupExpiredBatchSize, result.Failed)
		if err != nil {
			return result, err
		}

		for _, sess := range sessions {
			result.Total++
			sessCtx := context.WithValue(ctx, types.CtxTenantID, sess.TenantID)
			sessCtx = context.WithValue(sessCtx, types.CtxEnvironmentID, sess.EnvironmentID)
			if err := s.cleanupCheckoutSession(sessCtx, sess, nil, false); err != nil {
				s.Logger.Error(ctx, "failed to cleanup expired checkout session",
					"session_id", sess.ID, "error", err)
				result.Failed++
				continue
			}
			result.Succeeded++
		}

		if len(sessions) < cleanupExpiredBatchSize {
			break
		}
	}

	return result, nil
}

func (s *checkoutSessionService) CompleteCheckoutSession(ctx context.Context, sessionID string, providerResult *types.CheckoutProviderResult) error {
	if sessionID == "" {
		return ierr.NewError("session ID is required").
			WithHint("checkout session ID cannot be empty").
			Mark(ierr.ErrValidation)
	}

	// Fetch session for completeCheckoutAction context (subscription/invoice/payment IDs).
	session, err := s.CheckoutSessionRepo.Get(ctx, sessionID)
	if err != nil {
		return err
	}

	// Past expiry the session is expired, never completed; a payment it took is a late capture.
	if !session.CheckoutStatus.IsTerminal() && !session.ExpiresAt.IsZero() && clock.Now().After(session.ExpiresAt) {
		if err := s.cleanupCheckoutSession(ctx, session, nil, false); err != nil {
			return err
		}
		return ierr.NewError("checkout session expired").
			WithHintf("session %s expired at %s and cannot be completed", sessionID, session.ExpiresAt).
			Mark(ierr.ErrAlreadyExists)
	}

	// Fast-path guard: already in a terminal state — nothing to do.
	if session.CheckoutStatus.IsTerminal() {
		return ierr.NewError("checkout session already in terminal state").
			WithHintf("session %s is %s", sessionID, session.CheckoutStatus).
			Mark(ierr.ErrAlreadyExists)
	}

	// Callers know only part of the result — the webhook has the payment id but not the
	// redirect action. Merge onto what is stored so the claim does not clobber the rest.
	mergedResult := types.NewCheckoutProviderResultFrom(session.ProviderResult.ToProviderResult()).
		Overlay(providerResult).
		Build()

	// Run sub-steps idempotently before claiming the session.
	// Safe to run in parallel with a duplicate webhook — each step is conditional.
	if err := s.completeCheckoutAction(ctx, session, mergedResult); err != nil {
		return err
	}

	// Atomic claim: only one concurrent caller gets n > 0.
	now := clock.Now()
	ctx = activity.WithAction(ctx, sessionID, activity.CheckoutSessionCompleted)
	claimed, err := s.CheckoutSessionRepo.MarkCompleted(ctx, sessionID, now, mergedResult)
	if err != nil {
		return err
	}
	if !claimed {
		// Another process completed it simultaneously — idempotent no-op.
		return ierr.NewError("checkout session already completed by concurrent request").
			WithHintf("session %s was claimed by another process", sessionID).
			Mark(ierr.ErrAlreadyExists)
	}

	session.CheckoutStatus = types.CheckoutStatusCompleted
	session.CompletedAt = &now
	if mergedResult != nil {
		session.ProviderResult = domainCheckout.ToJSONBCheckoutProviderResult(mergedResult)
	}
	metrics.RecordCounter(ctx, metrics.CheckoutSessions, 1, checkoutMetricLabels(session, types.CheckoutStatusCompleted)...)
	s.publishCheckoutEvent(ctx, dto.ToCheckoutSessionResponse(session), types.WebhookEventCheckoutSessionCompleted)
	return nil
}

func checkoutMetricLabels(session *domainCheckout.CheckoutSession, status types.CheckoutStatus) []metrics.Label {
	return []metrics.Label{
		metrics.L(metrics.KeyProvider, string(session.PaymentProvider)),
		metrics.L(metrics.KeyAction, string(session.Action)),
		metrics.L(metrics.KeyChargeMode, checkoutChargeMode(session)),
		metrics.L(metrics.KeyStatus, string(status)),
	}
}

// checkoutChargeMode relies on auto-charge responses carrying no URL while auth links always do.
func checkoutChargeMode(session *domainCheckout.CheckoutSession) string {
	result := session.ProviderResult.ToProviderResult()
	switch {
	case result == nil:
		return chargeModeNone
	case lo.FromPtr(session.PaymentProviderConfig.ToCheckoutPaymentProviderConfig()).CollectionMethod == types.CollectionMethodSendInvoice:
		return chargeModePaymentLink
	case lo.FromPtr(result.NextAction).URL != "":
		return chargeModeAuthLink
	default:
		return chargeModeAutoCharge
	}
}

func (s *checkoutSessionService) publishCheckoutEvent(ctx context.Context, session *dto.CheckoutSessionResponse, eventName types.WebhookEventName) {
	internal := webhookDto.InternalCheckoutSessionEvent{
		SessionID: session.ID,
		TenantID:  types.GetTenantID(ctx),
	}
	payload, err := json.Marshal(internal)
	if err != nil {
		s.Logger.Error(ctx, "failed to marshal checkout webhook payload", "event_name", eventName, "error", err)
		return
	}
	webhookEvent := &types.WebhookEvent{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SYSTEM_EVENT),
		EventName:     eventName,
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		UserID:        types.GetUserID(ctx),
		Timestamp:     clock.Now(),
		Payload:       json.RawMessage(payload),
		EntityType:    types.SystemEntityTypeCheckoutSession,
		EntityID:      session.ID,
	}
	if err := s.WebhookPublisher.PublishWebhook(ctx, webhookEvent); err != nil {
		s.Logger.Error(ctx, "failed to publish checkout webhook event", "event_name", eventName, "error", err)
	}
}

func (s *checkoutSessionService) createDraftSubscription(ctx context.Context, session *domainCheckout.CheckoutSession) (*dto.SubscriptionResponse, *dto.InvoiceResponse, error) {
	params := session.Configuration.CreateSubscriptionParams
	if params == nil {
		return nil, nil, ierr.NewError("create_subscription_params is required for create_subscription action").
			Mark(ierr.ErrValidation)
	}
	if err := params.Validate(); err != nil {
		return nil, nil, err
	}

	subReq := dto.CreateSubscriptionRequest{
		CustomerID:         session.CustomerID,
		PlanID:             params.PlanID,
		Currency:           params.Currency,
		LookupKey:          params.LookupKey,
		StartDate:          params.StartDate,
		EndDate:            params.EndDate,
		BillingPeriod:      params.BillingPeriod,
		Metadata:           params.Metadata,
		SubscriptionStatus: types.SubscriptionStatusDraft,
	}

	if session.PaymentProviderConfig != nil && session.PaymentProviderConfig.CollectionMethod != "" {
		subReq.CollectionMethod = lo.ToPtr(session.PaymentProviderConfig.CollectionMethod)
	}

	subSvc := NewSubscriptionService(s.ServiceParams)
	subResp, err := subSvc.CreateSubscription(ctx, subReq)
	if err != nil {
		return nil, nil, err
	}

	invResp, skipped, err := buildCheckoutDraftInvoice(ctx, s.ServiceParams, dto.CreateSubscriptionDraftInvoiceRequest{
		SubscriptionID: subResp.ID,
		PeriodStart:    subResp.CurrentPeriodStart,
		PeriodEnd:      subResp.CurrentPeriodEnd,
	})
	if err != nil {
		return nil, nil, err
	}
	if skipped {
		return nil, nil, ierr.NewError("checkout requires a non-zero invoice; plan produced no charges").
			Mark(ierr.ErrValidation)
	}

	return subResp, invResp, nil
}

// buildCheckoutDraftInvoice creates, computes and taxes an in-advance checkout draft for req's period.
func buildCheckoutDraftInvoice(
	ctx context.Context,
	params ServiceParams,
	req dto.CreateSubscriptionDraftInvoiceRequest,
) (*dto.InvoiceResponse, bool, error) {
	invSvc := NewInvoiceService(params)
	req.ReferencePoint = types.ReferencePointPeriodStart
	req.SourceType = types.InvoiceSourceTypeCheckout
	// A catalog change can invalidate an opening between insertion and computation.
	// Commit the draft only after the schedule used for billing has passed validation.
	var invResp *dto.InvoiceResponse
	var inv *invoice.Invoice
	var skipped bool
	err := params.DB.WithTx(ctx, func(txCtx context.Context) error {
		var err error
		invResp, err = invSvc.CreateDraftInvoiceForSubscription(txCtx, req)
		if err != nil {
			return err
		}
		inv, skipped, err = invSvc.ComputeInvoice(txCtx, invResp.ID, nil)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	if skipped {
		return invResp, true, nil
	}

	if _, err := invSvc.RecalculateTaxesOnInvoice(ctx, inv); err != nil {
		return nil, false, err
	}

	invResp, err = invSvc.GetInvoice(ctx, inv.ID)
	if err != nil {
		return nil, false, err
	}

	return invResp, false, nil
}

func (s *checkoutSessionService) createCheckoutPayment(ctx context.Context, inv *invoice.Invoice, provider types.CheckoutPaymentProvider) (*dto.PaymentResponse, error) {
	gateway, ok := provider.ToPaymentGateway()
	if !ok {
		return nil, ierr.NewError("unsupported payment provider for checkout").
			WithHint("No gateway mapping exists for this provider").
			WithReportableDetails(map[string]any{"provider": provider}).
			Mark(ierr.ErrValidation)
	}

	// Every checkout passes here: convert and re-tax before minting the payment, so the link is in
	// the billing currency. A missing rate fails before anything is charged.
	invSvc := NewInvoiceService(s.ServiceParams).(*invoiceService)
	billing, err := invSvc.conversionTarget(ctx, inv)
	if err != nil {
		return nil, err
	}
	if billing != "" {
		if !inv.AmountPaid.IsZero() {
			return nil, ierr.NewError("partly paid invoice cannot be converted for checkout").
				WithHintf("This invoice is already partly paid in %s and the customer is billed in %s.", inv.Currency, billing).
				WithReportableDetails(map[string]any{"invoice_id": inv.ID, "amount_paid": inv.AmountPaid.String()}).
				Mark(ierr.ErrValidation)
		}
		if err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
			return invSvc.convertToBillingCurrency(txCtx, inv)
		}); err != nil {
			return nil, err
		}
	}

	paySvc := NewPaymentService(s.ServiceParams)
	return paySvc.CreatePaymentForCheckout(ctx, &dto.CreateCheckoutPaymentRequest{
		Invoice: inv,
		Gateway: gateway,
	})
}

// scopeCheckout puts the customer's billing entity in ctx and rejects a provider that entity has not connected.
func (s *checkoutSessionService) scopeCheckout(ctx context.Context, customerID string, provider types.CheckoutPaymentProvider) (context.Context, error) {
	ctx, err := NewBillingEntityService(s.ServiceParams).ScopeToCustomer(ctx, customerID)
	if err != nil {
		return ctx, err
	}
	gateway, ok := provider.ToPaymentGateway()
	if !ok {
		return ctx, nil
	}
	return ctx, requireProviderConnected(ctx, s.ServiceParams, types.SecretProvider(gateway))
}

// A draft may have changed while the invoice was computed. Check the actual
// session deadline and publish the initiated session under the same row lock.
func (s *checkoutSessionService) createPayFirstSession(ctx context.Context, session *domainCheckout.CheckoutSession) error {
	params := session.Configuration.CreateSubscriptionParams
	if session.Action != types.CheckoutActionCreateSubscription || params == nil || params.SubscriptionID == "" {
		return s.CheckoutSessionRepo.Create(ctx, session)
	}

	if session.Result != nil && session.Result.SubscriptionPricingMode == types.SubscriptionPricingManual {
		return s.CheckoutSessionRepo.Create(ctx, session)
	}

	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		sub, err := s.SubRepo.GetForUpdate(txCtx, params.SubscriptionID)
		if err != nil {
			return err
		}

		if sub.PricingMode == types.SubscriptionPricingLatest {
			if sub.SubscriptionStatus != types.SubscriptionStatusDraft {
				return ierr.NewError("subscription is no longer a checkout draft").
					WithHint("Reload the subscription before starting checkout.").
					Mark(ierr.ErrValidation)
			}

			// Only payable openings reach this point. Until service starts,
			// publication can still replace the entire opening schedule.
			if sub.StartDate.After(clock.Now()) {
				return ierr.NewError("cannot prepay a future start with latest pricing").
					WithHint("Start checkout when service begins, or use manual pricing.").
					Mark(ierr.ErrValidation)
			}

			if err := validateLatestCheckoutEnd(sub.EndDate, checkoutSettlementDeadline(session)); err != nil {
				return err
			}
		}

		session.Result = &domainCheckout.JSONBCheckoutResult{SubscriptionPricingMode: sub.PricingMode.Default()}
		return s.CheckoutSessionRepo.Create(txCtx, session)
	})
}

// StartPayFirstCheckoutSession creates a checkout session on an existing DRAFT invoice,
// fulfills payment + provider link, and publishes checkout.session.initiated.
// On session create failure the draft is archived. On fulfill failure the session is cleaned up.
func (s *checkoutSessionService) StartPayFirstCheckoutSession(
	ctx context.Context,
	req *dto.PayFirstCheckoutRequest,
) (*dto.CheckoutSessionResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	providerCfg := &types.CheckoutPaymentProviderConfig{}
	if req.Checkout.PaymentProviderConfig != nil {
		providerCfg = req.Checkout.PaymentProviderConfig
	}
	if providerCfg.CollectionMethod == "" {
		providerCfg.CollectionMethod = types.CollectionMethodSendInvoice
	}
	if err := providerCfg.Validate(); err != nil {
		return nil, err
	}
	req.Checkout.PaymentProviderConfig = providerCfg

	draftInvoiceID := req.DraftInvoice.ID
	session := req.ToCheckoutSession(ctx, req.CustomerID)
	session.CheckoutInvoiceID = lo.ToPtr(draftInvoiceID)

	if err := s.createPayFirstSession(ctx, session); err != nil {
		cleanupCtx := types.WithForceWriter(context.WithoutCancel(ctx))
		invoiceErr := s.discardCheckoutInvoice(cleanupCtx, session, draftInvoiceID)
		if invoiceErr != nil {
			s.Logger.Error(cleanupCtx, "failed to clean up invoice after checkout session creation failed",
				"invoice_id", draftInvoiceID,
				"error", invoiceErr,
				"original_err", err,
			)
		}

		// A pending purchase never changed the balance and can block later top-ups.
		if params := req.Configuration.WalletTopupParams; params != nil && params.WalletTransactionID != "" {
			walletSvc := NewWalletService(s.ServiceParams)
			if failErr := walletSvc.FailPurchasedCreditTransaction(cleanupCtx, params.WalletTransactionID, err.Error()); failErr != nil {
				s.Logger.Error(cleanupCtx, "failed to fail wallet top-up transaction after checkout session create failure",
					"wallet_transaction_id", params.WalletTransactionID,
					"error", failErr,
					"original_err", err,
				)
			}
			return nil, err
		}

		if invoiceErr != nil {
			return nil, invoiceErr
		}
		return nil, err
	}

	terminate := func(ctx context.Context, err error) error {
		if _, cleanupErr := s.terminateCheckoutSession(ctx, session, err, false); cleanupErr != nil {
			s.Logger.Error(ctx, "checkout cleanup failed after pay-first fulfillment error",
				"session_id", session.ID,
				"error", cleanupErr,
				"original_err", err,
			)
		}
		return err
	}
	ctx, err := s.scopeCheckout(ctx, req.CustomerID, session.PaymentProvider)
	if err != nil {
		return nil, terminate(ctx, err)
	}
	if err := s.fulfillCheckoutSession(ctx, session, req.DraftInvoice); err != nil {
		return nil, terminate(ctx, err)
	}

	sessionResp := s.toPollableResponse(ctx, session, false)
	metrics.RecordCounter(ctx, metrics.CheckoutSessions, 1, checkoutMetricLabels(session, types.CheckoutStatusInitiated)...)
	s.publishCheckoutEvent(ctx, sessionResp, types.WebhookEventCheckoutSessionInitiated)

	// An off-session order with no payment ID may already be paid. Check once
	// even for unattended checkout, where nobody may poll the session.
	if req.SubscriptionPricingMode == types.SubscriptionPricingLatest &&
		session.PaymentProvider == types.CheckoutPaymentProviderRazorpay && sessionResp.IsAutoCharge() &&
		session.ProviderResult != nil && session.ProviderResult.ProviderPaymentIntentID == "" {
		refreshed, err := s.GetAndReconcile(types.WithForceWriter(ctx), session.ID, types.NewExpand(""))
		if err == nil {
			return refreshed, nil
		}
		s.Logger.Error(ctx, "failed to reconcile saved debit order", "session_id", session.ID, "error", err)
	}

	return sessionResp, nil
}

// fulfillCheckoutSession creates the INITIATED payment, calls the provider for a
// payment link / next action, and marks the session pending.
func (s *checkoutSessionService) fulfillCheckoutSession(
	ctx context.Context,
	session *domainCheckout.CheckoutSession,
	inv *invoice.Invoice,
) error {
	payResp, err := s.createCheckoutPayment(ctx, inv, session.PaymentProvider)
	if err != nil {
		return err
	}
	session.CheckoutInvoiceID = &inv.ID
	session.CheckoutPaymentID = &payResp.ID
	if err := s.CheckoutSessionRepo.Update(ctx, session); err != nil {
		return err
	}

	providerResult, err := s.callCheckoutProvider(ctx, session, payResp)
	if err != nil {
		if s.completedDuringProviderCall(ctx, session) {
			return nil
		}
		return err
	}

	if session.Result != nil && session.Result.SubscriptionPricingMode == types.SubscriptionPricingLatest &&
		providerResult.NextAction == nil {
		ctx = types.WithForceWriter(context.WithoutCancel(ctx))
	}

	s.recordGatewayHandles(ctx, payResp.ID, providerResult)
	session.ProviderResult = (*domainCheckout.JSONBCheckoutProviderResult)(providerResult)
	session.CheckoutStatus = types.CheckoutStatusPending
	return s.savePendingSession(ctx, session)
}
