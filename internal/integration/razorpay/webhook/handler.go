package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/flexprice/flexprice/internal/metrics"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/integration/payments"
	"github.com/flexprice/flexprice/internal/integration/razorpay"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

// Handler handles Razorpay webhook events
type Handler struct {
	client                       razorpay.RazorpayClient
	paymentSvc                   *razorpay.PaymentService
	entityIntegrationMappingRepo entityintegrationmapping.Repository
	lifecycle                    *payments.PaymentLifecycle
	logger                       *logger.Logger
}

// NewHandler creates a new Razorpay webhook handler
func NewHandler(
	client razorpay.RazorpayClient,
	paymentSvc *razorpay.PaymentService,
	entityIntegrationMappingRepo entityintegrationmapping.Repository,
	lifecycle *payments.PaymentLifecycle,
	logger *logger.Logger,
) *Handler {
	return &Handler{
		client:                       client,
		paymentSvc:                   paymentSvc,
		entityIntegrationMappingRepo: entityIntegrationMappingRepo,
		lifecycle:                    lifecycle,
		logger:                       logger,
	}
}

// ServiceDependencies contains all service dependencies needed by webhook handlers
type ServiceDependencies = interfaces.ServiceDependencies

// getPaymentMethodID extracts the payment method ID based on the payment method type
func getPaymentMethodID(payment Payment) string {
	switch RazorpayPaymentMethod(payment.Method) {
	case RazorpayPaymentMethodCard:
		return payment.CardID
	case RazorpayPaymentMethodUPI:
		return payment.VPA
	case RazorpayPaymentMethodWallet:
		return payment.Wallet
	case RazorpayPaymentMethodNetbanking:
		return payment.Bank
	default:
		return ""
	}
}

// HandleWebhookEvent processes a Razorpay webhook event
// This function never returns errors to ensure webhooks always return 200 OK
// All errors are logged internally to prevent Razorpay from retrying
func (h *Handler) HandleWebhookEvent(ctx context.Context, event *RazorpayWebhookEvent, environmentID string, services *ServiceDependencies) (err error) {
	metricEventType, handled := event.Event, true
	defer func() {
		metrics.RecordCounter(ctx, metrics.GatewayWebhooks, 1,
			metrics.L(metrics.KeyProvider, string(types.SecretProviderRazorpay)),
			metrics.L(metrics.KeyEventType, metricEventType),
			metrics.L(metrics.KeyOutcome, lo.Ternary(err != nil, "failed", lo.Ternary(handled, "processed", "ignored"))),
		)
	}()

	h.logger.Info(ctx, "processing Razorpay webhook event",
		"event_type", event.Event,
		"account_id", event.AccountID,
		"environment_id", environmentID,
		"created_at", event.CreatedAt,
	)

	eventType := RazorpayEventType(event.Event)

	switch eventType {
	case EventPaymentCaptured:
		return h.handlePaymentCaptured(ctx, event, services)
	case EventPaymentFailed:
		return h.handlePaymentFailed(ctx, event, services)
	case EventPaymentLinkPaid:
		return h.handlePaymentLinkPaid(ctx, event, services)
	case EventPaymentLinkCancelled:
		return h.handlePaymentLinkFailed(ctx, event, services)
	case EventPaymentLinkExpired:
		// The link closes before the session on purpose; the sweeper expires the session.
		h.logger.Info(ctx, "ignoring payment_link.expired webhook", "payment_link_id", event.Payload.PaymentLink.Entity.ID)
		return nil
	case EventRefundProcessed:
		return h.handleRefundProcessed(ctx, event, services)
	case EventRefundFailed:
		return h.handleRefundFailed(ctx, event, services)
	case EventTokenConfirmed, EventTokenRejected, EventTokenCancelled:
		return h.handleTokenEvent(ctx, event, services)
	case EventInvoiceExpired:
		return h.handleSetupLinkExpired(ctx, event, services)
	case EventRefundCreated:
		// The refund row is already PROCESSING from the API call that created it.
		h.logger.Info(ctx, "received refund.created webhook", "razorpay_refund_id", event.Payload.Refund.Entity.ID)
		return nil
	default:
		h.logger.Info(ctx, "unhandled Razorpay webhook event type", "type", event.Event)
		metricEventType, handled = "other", false
		return nil // Not an error, just unhandled
	}
}

// handlePaymentCaptured handles payment.captured webhook
func (h *Handler) handlePaymentCaptured(ctx context.Context, event *RazorpayWebhookEvent, services *ServiceDependencies) error {
	payment := event.Payload.Payment.Entity

	h.logger.Info(ctx, "received payment.captured webhook",
		"razorpay_payment_id", payment.ID,
		"amount", payment.Amount,
		"currency", payment.Currency,
		"status", payment.Status,
	)

	// A ₹0 capture is a mandate registration, not a charge.
	if payment.Amount == 0 {
		return nil
	}

	// Get FlexPrice payment ID from notes
	flexpricePaymentID, ok := payment.Notes["flexprice_payment_id"].(string)
	if !ok || flexpricePaymentID == "" {
		h.logger.Info(ctx, "no flexprice_payment_id found in payment notes, checking for external payment",
			"razorpay_payment_id", payment.ID,
			"razorpay_invoice_id", payment.InvoiceID,
			"notes", payment.Notes)

		// No flexprice_payment_id - this might be an external Razorpay payment
		// Convert Payment struct to map for processing
		paymentMap := convertPaymentToMap(payment)
		err := h.paymentSvc.HandleExternalRazorpayPaymentFromWebhook(ctx, paymentMap, services.PaymentService, services.InvoiceService)
		if err != nil {
			h.logger.Error(ctx, "failed to handle external Razorpay payment from webhook, skipping event",
				"error", err,
				"razorpay_payment_id", payment.ID,
				"razorpay_invoice_id", payment.InvoiceID)
			return nil // Don't fail webhook processing
		}
		return nil
	}

	h.logger.Info(ctx, "processing FlexPrice payment capture",
		"razorpay_payment_id", payment.ID,
		"flexprice_payment_id", flexpricePaymentID)

	// Get payment record
	paymentRecord, err := services.PaymentService.GetPayment(ctx, dto.GetPaymentRequest{ID: flexpricePaymentID, SkipGatewaySync: true})
	if err != nil {
		h.logger.Error(ctx, "failed to get payment record",
			"error", err,
			"flexprice_payment_id", flexpricePaymentID,
			"razorpay_payment_id", payment.ID)
		return nil // Don't fail webhook processing
	}

	if paymentRecord == nil {
		h.logger.Info(ctx, "no payment record found",
			"flexprice_payment_id", flexpricePaymentID,
			"razorpay_payment_id", payment.ID)
		return nil
	}

	if !types.GatewayAmountMatches(payment.Amount, payment.Currency, paymentRecord.Amount, paymentRecord.Currency) {
		h.logger.Error(ctx, "razorpay capture does not match flexprice payment, not recording success",
			"error", "amount or currency mismatch",
			"flexprice_payment_id", flexpricePaymentID,
			"razorpay_payment_id", payment.ID,
			"razorpay_amount", payment.Amount,
			"razorpay_currency", payment.Currency,
			"expected_amount", paymentRecord.Amount.String(),
			"expected_currency", paymentRecord.Currency)
		if _, err := h.paymentSvc.EnsureRefunded(ctx, payment.ID, payment.Amount); err != nil {
			h.logger.Error(ctx, "failed to refund mismatched razorpay capture",
				"error", err,
				"flexprice_payment_id", flexpricePaymentID,
				"razorpay_payment_id", payment.ID)
			return err
		}
		return nil
	}

	handled, err := h.handleCheckoutSessionForPayment(ctx, flexpricePaymentID, payment.ID, event.CreatedAt, services)
	if err != nil {
		return err
	}
	if handled {
		return nil
	}

	// Check if payment is already processed
	if paymentRecord.PaymentStatus == types.PaymentStatusSucceeded {
		h.logger.Info(ctx, "payment already processed",
			"flexprice_payment_id", flexpricePaymentID,
			"razorpay_payment_id", payment.ID,
			"status", paymentRecord.PaymentStatus)
		return nil
	}

	// We already gave up on this payment, so the late capture is refunded rather than applied.
	if paymentRecord.PaymentStatus == types.PaymentStatusFailed || paymentRecord.PaymentStatus == types.PaymentStatusVoided {
		if err := h.paymentSvc.RefundLateCapturedPayment(ctx, flexpricePaymentID, payment.ID, services.PaymentService); err != nil {
			h.logger.Error(ctx, "failed to refund payment captured after it failed",
				"error", err,
				"flexprice_payment_id", flexpricePaymentID,
				"razorpay_payment_id", payment.ID)
			return err
		}
		return nil
	}

	// Standalone payment (no checkout session) — update status and reconcile directly.
	paymentStatus := string(types.PaymentStatusSucceeded)
	now := clock.Now()

	// Convert amount from smallest currency unit (paise) to standard unit
	amount := decimal.NewFromInt(payment.Amount).Div(decimal.NewFromInt(100))

	// Determine payment method ID based on payment method type
	paymentMethodID := getPaymentMethodID(payment)

	updateReq := dto.UpdatePaymentRequest{
		PaymentStatus:    &paymentStatus,
		SucceededAt:      &now,
		GatewayPaymentID: &payment.ID, // Set Razorpay payment ID (e.g., pay_ReLTtNd9exrNsW)
	}

	// Set payment_method_id if available (could be card_id, VPA, wallet, or bank)
	if paymentMethodID != "" {
		updateReq.PaymentMethodID = &paymentMethodID
	}

	h.logger.Info(ctx, "updating payment with gateway details",
		"flexprice_payment_id", flexpricePaymentID,
		"razorpay_payment_id", payment.ID,
		"payment_method", payment.Method,
		"payment_method_id", paymentMethodID,
		"amount", amount.String())

	if err := h.lifecycle.RecordSucceededAttempt(ctx, payments.RecordSucceededAttemptParams{
		FlexpricePaymentID: flexpricePaymentID,
		GatewayPaymentID:   payment.ID,
	}); err != nil {
		h.logger.Error(ctx, "failed to record succeeded attempt",
			"error", err,
			"flexprice_payment_id", flexpricePaymentID,
			"razorpay_payment_id", payment.ID)
	}

	_, err = services.PaymentService.UpdatePayment(ctx, flexpricePaymentID, updateReq)
	if err != nil {
		h.logger.Error(ctx, "failed to update payment",
			"error", err,
			"flexprice_payment_id", flexpricePaymentID,
			"razorpay_payment_id", payment.ID)
		if ierr.IsValidation(err) {
			return nil
		}
		return err
	}

	h.logger.Info(ctx, "updated payment to succeeded",
		"flexprice_payment_id", flexpricePaymentID,
		"razorpay_payment_id", payment.ID,
		"amount", amount.String(),
		"currency", payment.Currency)

	// Reconcile payment with invoice (update invoice payment status and amounts)
	h.logger.Info(ctx, "reconciling payment with invoice",
		"flexprice_payment_id", flexpricePaymentID,
		"invoice_id", paymentRecord.DestinationID,
		"payment_amount", amount.String())

	err = h.paymentSvc.ReconcilePaymentWithInvoice(ctx, flexpricePaymentID, amount, services.PaymentService, services.InvoiceService)
	if err != nil {
		h.logger.Error(ctx, "failed to reconcile payment with invoice",
			"error", err,
			"flexprice_payment_id", flexpricePaymentID,
			"invoice_id", paymentRecord.DestinationID,
			"payment_amount", amount.String())
		// Don't fail - invoice reconciliation is not critical for webhook success
	} else {
		h.logger.Info(ctx, "successfully reconciled payment with invoice",
			"flexprice_payment_id", flexpricePaymentID,
			"invoice_id", paymentRecord.DestinationID,
			"payment_amount", amount.String())
	}

	return nil
}

// handlePaymentFailed handles payment.failed webhook
func (h *Handler) handlePaymentFailed(ctx context.Context, event *RazorpayWebhookEvent, services *ServiceDependencies) error {
	payment := event.Payload.Payment.Entity

	h.logger.Info(ctx, "received payment.failed webhook",
		"razorpay_payment_id", payment.ID,
		"amount", payment.Amount,
		"currency", payment.Currency,
		"status", payment.Status,
		"error_code", payment.ErrorCode,
		"error_description", payment.ErrorDescription,
	)

	// Get FlexPrice payment ID from notes
	flexpricePaymentID, ok := payment.Notes["flexprice_payment_id"].(string)
	if !ok || flexpricePaymentID == "" {
		if customerID := enachSetupCustomerID(payment); customerID != "" {
			return h.handleSetupAttemptFailed(ctx, payment, customerID, services)
		}

		h.logger.Info(ctx, "no flexprice_payment_id found in payment notes",
			"razorpay_payment_id", payment.ID,
			"notes", payment.Notes)
		return nil // Not a FlexPrice-initiated payment
	}

	h.logger.Info(ctx, "processing FlexPrice payment failure",
		"razorpay_payment_id", payment.ID,
		"flexprice_payment_id", flexpricePaymentID)

	// Get payment record
	paymentRecord, err := services.PaymentService.GetPayment(ctx, dto.GetPaymentRequest{ID: flexpricePaymentID})
	if err != nil {
		h.logger.Error(ctx, "failed to get payment record",
			"error", err,
			"flexprice_payment_id", flexpricePaymentID,
			"razorpay_payment_id", payment.ID)
		return nil // Don't fail webhook processing
	}

	if paymentRecord == nil {
		h.logger.Info(ctx, "no payment record found",
			"flexprice_payment_id", flexpricePaymentID,
			"razorpay_payment_id", payment.ID)
		return nil
	}

	// Check if payment is already processed
	if paymentRecord.PaymentStatus == types.PaymentStatusSucceeded {
		h.logger.Info(ctx, "Ignoring payment.failed webhook for succeeded payment",
			"flexprice_payment_id", flexpricePaymentID,
			"razorpay_payment_id", payment.ID)
		return nil
	}

	// Razorpay issues a new pay_ id per attempt, so a known one is a redelivered webhook.
	if lo.ContainsBy(paymentRecord.Attempts, func(a *dto.PaymentAttemptResponse) bool {
		return lo.FromPtr(a.GatewayAttemptID) == payment.ID
	}) {
		h.logger.Info(ctx, "ignoring redelivered payment.failed webhook",
			"flexprice_payment_id", flexpricePaymentID,
			"razorpay_payment_id", payment.ID)
		return nil
	}

	errorMsg := lo.CoalesceOrEmpty(payment.ErrorDescription, "Payment failed")
	if err := h.lifecycle.RecordFailedAttempt(ctx, payments.RecordFailedAttemptParams{
		FlexpricePaymentID: flexpricePaymentID,
		GatewayPaymentID:   payment.ID,
		ErrorMessage:       errorMsg,
		Metadata: lo.OmitByValues(types.Metadata{
			"error_code":   payment.ErrorCode,
			"error_reason": payment.ErrorReason,
			"error_source": payment.ErrorSource,
			"error_step":   payment.ErrorStep,
			"method":       string(payment.Method),
		}, []string{""}),
		Details: &types.PaymentAttemptDetails{
			PaymentMethod: razorpay.AttemptMethod(string(payment.Method)),
			Error:         &types.PaymentAttemptError{Code: payment.ErrorCode, Source: payment.ErrorSource, Step: payment.ErrorStep, Reason: payment.ErrorReason},
		},
	}); err != nil {
		h.logger.Error(ctx, "failed to record failed attempt",
			"error", err,
			"flexprice_payment_id", flexpricePaymentID,
			"razorpay_payment_id", payment.ID)
	}

	if paymentRecord.PaymentMethodType == types.PaymentMethodTypePaymentLink {
		session, err := h.findCheckoutSessionForPayment(ctx, flexpricePaymentID, services)
		if err != nil {
			h.logger.Error(ctx, "failed to look up checkout session, leaving payment open",
				"error", err,
				"flexprice_payment_id", flexpricePaymentID,
				"razorpay_payment_id", payment.ID)
			return nil
		}

		// A session that is no longer pending has already been cleaned up, so nothing
		// can settle this payment now and the decline is final.
		if session == nil || session.CheckoutStatus == types.CheckoutStatusPending {
			// An auto-charge has no link to retry on, so its decline ends the session.
			if session.IsAutoCharge() {
				if err := services.CheckoutSessionService.CleanupCheckoutSession(ctx, session.ID, errors.New(errorMsg)); err != nil {
					h.logger.Error(ctx, "failed to fail checkout session after auto-charge decline",
						"error", err,
						"session_id", session.ID,
						"flexprice_payment_id", flexpricePaymentID,
						"razorpay_payment_id", payment.ID)
					return err
				}
			}
			return nil
		}
	}

	if err := h.paymentSvc.MarkPaymentFailed(ctx, paymentRecord, razorpay.PaymentFailure{
		RazorpayPaymentID: payment.ID,
		PaymentMethodID:   getPaymentMethodID(payment),
		Message:           payment.ErrorDescription,
	}, services.PaymentService); err != nil {
		h.logger.Error(ctx, "failed to update payment to failed",
			"error", err,
			"flexprice_payment_id", flexpricePaymentID,
			"razorpay_payment_id", payment.ID)
	}
	return nil
}

// handlePaymentLinkPaid processes Razorpay payment_link.paid webhook events for
// FlexPrice-initiated checkout sessions.
func (h *Handler) handlePaymentLinkPaid(ctx context.Context, event *RazorpayWebhookEvent, services *ServiceDependencies) error {
	paymentLinkID := event.Payload.PaymentLink.Entity.ID
	if paymentLinkID == "" {
		h.logger.Info(ctx, "payment_link.paid webhook missing payment_link ID", "event_type", event.Event, "payment_link_id", paymentLinkID)
		return nil
	}

	conn, err := h.client.GetConnection(ctx)
	if err != nil {
		return err
	}

	mappings, err := services.EntityIntegrationMappingService.GetEntityIntegrationMappings(
		ctx,
		&types.EntityIntegrationMappingFilter{
			ProviderEntityIDs: []string{paymentLinkID},
			ProviderTypes:     []string{string(types.CheckoutPaymentProviderRazorpay)},
			EntityType:        types.IntegrationEntityTypePayment,
			ConnectionID:      conn.ID,
		},
	)
	if err != nil {
		h.logger.Error(ctx, "failed to get EntityIntegrationMapping for Razorpay payment link",
			"error", err,
			"payment_link_id", paymentLinkID)
		return nil
	}
	if mappings == nil || len(mappings.Items) == 0 {
		h.logger.Info(ctx, "no EntityIntegrationMapping found for Razorpay payment link", "payment_link_id", paymentLinkID)
		return nil
	}

	_, err = h.handleCheckoutSessionForPayment(ctx, mappings.Items[0].EntityID, event.Payload.Payment.Entity.ID, event.CreatedAt, services)
	return err
}

// handlePaymentLinkFailed fails the pending checkout session of a cancelled payment link.
func (h *Handler) handlePaymentLinkFailed(ctx context.Context, event *RazorpayWebhookEvent, services *ServiceDependencies) error {
	paymentLinkID := event.Payload.PaymentLink.Entity.ID
	if paymentLinkID == "" {
		h.logger.Info(ctx, "payment link webhook missing payment_link ID", "event_type", event.Event)
		return nil
	}

	conn, err := h.client.GetConnection(ctx)
	if err != nil {
		return err
	}

	mappings, err := services.EntityIntegrationMappingService.GetEntityIntegrationMappings(
		ctx,
		&types.EntityIntegrationMappingFilter{
			ProviderEntityIDs: []string{paymentLinkID},
			ProviderTypes:     []string{string(types.CheckoutPaymentProviderRazorpay)},
			EntityType:        types.IntegrationEntityTypePayment,
			ConnectionID:      conn.ID,
		},
	)
	if err != nil {
		h.logger.Error(ctx, "failed to get EntityIntegrationMapping for Razorpay payment link",
			"error", err,
			"payment_link_id", paymentLinkID)
		return nil
	}
	if mappings == nil || len(mappings.Items) == 0 {
		h.logger.Info(ctx, "no EntityIntegrationMapping found for Razorpay payment link", "payment_link_id", paymentLinkID)
		return nil
	}

	filter := types.NewDefaultCheckoutSessionFilter()
	filter.CheckoutPaymentIDs = []string{mappings.Items[0].EntityID}
	filter.CheckoutStatuses = []types.CheckoutStatus{types.CheckoutStatusPending}
	filter.Limit = lo.ToPtr(1)
	filter.Status = lo.ToPtr(types.StatusPublished)

	sessions, err := services.CheckoutSessionService.List(ctx, filter)
	if err != nil || sessions == nil || len(sessions.Items) == 0 {
		return nil
	}

	sessionID := sessions.Items[0].ID
	reason := fmt.Errorf("payment link %s by provider", event.Event)
	if err := services.CheckoutSessionService.CleanupCheckoutSession(ctx, sessionID, reason); err != nil {
		h.logger.Error(ctx, "failed to cleanup checkout session on payment link failure",
			"error", err,
			"session_id", sessionID,
			"payment_link_id", paymentLinkID,
			"event_type", event.Event)
		return nil
	}

	return nil
}

// handleCheckoutSessionForPayment completes pending checkout sessions and refunds
// expired/failed ones (the session ended without delivering the product). Returns
// false if this payment has no checkout session (i.e. it's a standalone payment).
func (h *Handler) handleCheckoutSessionForPayment(
	ctx context.Context,
	flexpricePaymentID string,
	razorpayPaymentID string,
	eventUnix int64,
	services *ServiceDependencies,
) (bool, error) {
	session, err := h.findCheckoutSessionForPayment(ctx, flexpricePaymentID, services)
	if err != nil {
		h.logger.Error(ctx, "failed to look up checkout session for payment",
			"error", err,
			"flexprice_payment_id", flexpricePaymentID,
			"razorpay_payment_id", razorpayPaymentID,
		)
		return false, err
	}
	if session == nil {
		return false, nil
	}

	if session.CheckoutStatus == types.CheckoutStatusInitiated || session.CheckoutStatus == types.CheckoutStatusPending {
		result := types.NewCheckoutPaymentResult(razorpayPaymentID, eventUnix)
		err := services.CheckoutSessionService.CompleteCheckoutSession(ctx, session.ID, result)
		if err == nil {
			return true, nil
		}
		h.logger.Error(ctx, "failed to complete checkout session",
			"error", err,
			"session_id", session.ID,
			"flexprice_payment_id", flexpricePaymentID,
			"razorpay_payment_id", razorpayPaymentID,
		)
		if !ierr.IsAlreadyExists(err) {
			return false, err
		}
		// The session ended instead, e.g. it was past expiry: this capture is late and is refunded below.
		if session, err = services.CheckoutSessionService.Get(types.WithForceWriter(ctx), session.ID); err != nil {
			return false, err
		}
	}

	switch session.CheckoutStatus {
	case types.CheckoutStatusExpired, types.CheckoutStatusFailed:
		if err := h.paymentSvc.RefundLateCapturedPayment(ctx, flexpricePaymentID, razorpayPaymentID, services.PaymentService); err != nil {
			h.logger.Error(ctx, "failed to refund late-captured payment — manual reconciliation required",
				"error", err,
				"flexprice_payment_id", flexpricePaymentID,
				"razorpay_payment_id", razorpayPaymentID,
			)
		}
	default:
		h.logger.Info(ctx, "checkout session in non-actionable status, ignoring webhook",
			"session_id", session.ID,
			"session_status", session.CheckoutStatus,
			"flexprice_payment_id", flexpricePaymentID,
			"razorpay_payment_id", razorpayPaymentID,
		)
	}

	return true, nil
}

// Checkout session for this payment ID, any status. Nil if not a checkout.
func (h *Handler) findCheckoutSessionForPayment(
	ctx context.Context,
	flexpricePaymentID string,
	services *ServiceDependencies,
) (*dto.CheckoutSessionResponse, error) {
	filter := types.NewDefaultCheckoutSessionFilter()
	filter.CheckoutPaymentIDs = []string{flexpricePaymentID}
	filter.Limit = lo.ToPtr(1)
	filter.Status = lo.ToPtr(types.StatusPublished)

	sessions, err := services.CheckoutSessionService.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	if sessions == nil || len(sessions.Items) == 0 {
		return nil, nil
	}

	return sessions.Items[0], nil
}

// convertPaymentToMap converts a Payment struct to a map using JSON marshaling
func convertPaymentToMap(payment Payment) map[string]interface{} {
	// Use JSON marshal/unmarshal to convert struct to map (leverages existing struct tags)
	var paymentMap map[string]interface{}

	// Marshal to JSON bytes
	jsonBytes, err := json.Marshal(payment)
	if err != nil {
		// Fallback to empty map if marshaling fails (should never happen)
		return make(map[string]interface{})
	}

	// Unmarshal to map
	if err := json.Unmarshal(jsonBytes, &paymentMap); err != nil {
		// Fallback to empty map if unmarshaling fails (should never happen)
		return make(map[string]interface{})
	}

	return paymentMap
}

// handleRefundProcessed settles the refund row Razorpay has now paid out. Razorpay
// redelivers this event; the settle transition guard is what makes it a no-op the
// second time.
func (h *Handler) handleRefundProcessed(ctx context.Context, event *RazorpayWebhookEvent, services *ServiceDependencies) error {
	entity := event.Payload.Refund.Entity

	row := h.resolveRefund(ctx, entity.ID, services)
	if row == nil {
		return nil
	}

	err := services.RefundService.Settle(ctx, &dto.SettleRefundRequest{
		RefundID:      row.ID,
		SettledAmount: decimal.NewFromInt(entity.Amount).Div(decimal.NewFromInt(100)),
		DestinationID: lo.ToPtr(entity.ID),
		GatewayMetadata: map[string]interface{}{
			"status":              entity.Status,
			"razorpay_payment_id": entity.PaymentID,
		},
	})
	if err != nil {
		h.logger.Error(ctx, "failed to settle refund from webhook",
			"error", err,
			"refund_id", row.ID,
			"razorpay_refund_id", entity.ID)
	}
	return nil
}

func (h *Handler) handleRefundFailed(ctx context.Context, event *RazorpayWebhookEvent, services *ServiceDependencies) error {
	entity := event.Payload.Refund.Entity

	row := h.resolveRefund(ctx, entity.ID, services)
	if row == nil {
		return nil
	}

	if err := services.RefundService.Fail(ctx, row.ID, "razorpay reported the refund as failed"); err != nil {
		h.logger.Error(ctx, "failed to record refund failure from webhook",
			"error", err,
			"refund_id", row.ID,
			"razorpay_refund_id", entity.ID)
	}
	return nil
}

func (h *Handler) resolveRefund(ctx context.Context, razorpayRefundID string, services *ServiceDependencies) *dto.RefundResponse {
	if razorpayRefundID == "" {
		h.logger.Info(ctx, "refund webhook carried no refund id")
		return nil
	}

	row, err := services.RefundService.GetRefundByGatewayRefundID(ctx, string(types.PaymentGatewayTypeRazorpay), razorpayRefundID)
	if err != nil {
		h.logger.Info(ctx, "no refund row for razorpay refund, skipping event",
			"razorpay_refund_id", razorpayRefundID,
			"error", err)
		return nil
	}
	return row
}

var mandateEvents = map[RazorpayEventType]types.WebhookEventName{
	EventTokenConfirmed: types.WebhookEventMandateConfirmed,
	EventTokenRejected:  types.WebhookEventMandateRejected,
	EventTokenCancelled: types.WebhookEventMandateCancelled,
}

// handleTokenEvent forwards a mandate status change as a mandate.* webhook; nothing is stored.
func (h *Handler) handleTokenEvent(ctx context.Context, event *RazorpayWebhookEvent, services *ServiceDependencies) error {
	raw := event.Payload.Token.Entity
	token, err := razorpay.NormalizeRazorpayToken(raw)
	if err != nil || token == nil {
		h.logger.Info(ctx, "skipping unsupported Razorpay token event", "event_type", event.Event, "error", err)
		return nil
	}

	customerID := h.tokenCustomerID(ctx, raw)
	if customerID == "" {
		h.logger.Info(ctx, "no Flexprice customer for Razorpay token, skipping", "token_id", token.GatewayMethodID)
		return nil
	}

	mandate := toMandate(token, customerID)
	if token.Method == types.PaymentMethodTypeENACH && event.Event != string(EventTokenCancelled) {
		mandate.SetupIntentID = h.currentSetupIntentID(ctx, customerID)
	}

	h.publishMandateEvent(ctx, mandateEvents[RazorpayEventType(event.Event)], mandate, services)
	return nil
}

// enachSetupCustomerID returns our customer for a ₹0 eNACH registration payment on a setup link, or "".
func enachSetupCustomerID(payment Payment) string {
	if payment.Amount != 0 || RazorpayPaymentMethod(payment.Method) != RazorpayPaymentMethodEmandate {
		return ""
	}

	customerID, _ := payment.Notes["flexprice_customer_id"].(string)
	return customerID
}

// currentSetupIntentID returns the customer's latest eNACH setup link, the only one that can still be authorised.
func (h *Handler) currentSetupIntentID(ctx context.Context, customerID string) string {
	mappings, err := h.entityIntegrationMappingRepo.List(ctx, &types.EntityIntegrationMappingFilter{
		EntityID:      customerID,
		EntityType:    types.IntegrationEntityTypePaymentMethodSetup,
		ProviderTypes: []string{string(types.SecretProviderRazorpay)},
	})
	if err != nil || len(mappings) == 0 {
		return ""
	}

	return mappings[0].ProviderEntityID
}

// handleSetupAttemptFailed reports a failed mandate authorisation; the customer can retry the same link.
func (h *Handler) handleSetupAttemptFailed(ctx context.Context, payment Payment, customerID string, services *ServiceDependencies) error {
	h.publishMandateEvent(ctx, types.WebhookEventMandateSetupAttemptFailed, webhookDto.Mandate{
		ID:            payment.TokenID,
		SetupIntentID: payment.InvoiceID,
		CustomerID:    customerID,
		Provider:      types.PaymentGatewayTypeRazorpay,
		Type:          types.PaymentMethodTypeENACH,
		FailureReason: lo.EmptyableToPtr(lo.CoalesceOrEmpty(payment.ErrorDescription, payment.ErrorReason)),
		Currency:      "INR",
	}, services)

	return nil
}

// handleSetupLinkExpired reports a customer's eNACH setup link that expired before it was authorised.
func (h *Handler) handleSetupLinkExpired(ctx context.Context, event *RazorpayWebhookEvent, services *ServiceDependencies) error {
	linkID := event.Payload.Invoice.Entity.ID
	if linkID == "" {
		return nil
	}

	mappings, err := h.entityIntegrationMappingRepo.List(ctx, &types.EntityIntegrationMappingFilter{
		EntityType:        types.IntegrationEntityTypePaymentMethodSetup,
		ProviderTypes:     []string{string(types.SecretProviderRazorpay)},
		ProviderEntityIDs: []string{linkID},
	})
	if err != nil {
		return err
	}
	// Other Razorpay invoices, and setup links already replaced by a newer one, have no mapping.
	if len(mappings) == 0 {
		h.logger.Info(ctx, "expired Razorpay invoice is not a current setup link, skipping", "razorpay_invoice_id", linkID)
		return nil
	}

	h.publishMandateEvent(ctx, types.WebhookEventMandateSetupExpired, webhookDto.Mandate{
		SetupIntentID: linkID,
		CustomerID:    mappings[0].EntityID,
		Provider:      types.PaymentGatewayTypeRazorpay,
		Type:          types.PaymentMethodTypeENACH,
		Currency:      "INR",
	}, services)
	return nil
}

// publishMandateEvent publishes a mandate.* webhook, skipping a customer outside this environment.
func (h *Handler) publishMandateEvent(ctx context.Context, eventName types.WebhookEventName, mandate webhookDto.Mandate, services *ServiceDependencies) {
	cust, err := services.CustomerService.GetCustomer(ctx, mandate.CustomerID)
	if err != nil {
		h.logger.Info(ctx, "Flexprice customer for Razorpay mandate not found, skipping", "event_type", eventName, "customer_id", mandate.CustomerID, "error", err)
		return
	}

	mandate.ExternalCustomerID = cust.ExternalID
	mandate.Status = strings.TrimPrefix(string(eventName), "mandate.")
	payload, err := json.Marshal(webhookDto.InternalMandateEvent{Mandate: mandate})
	if err != nil {
		h.logger.Error(ctx, "failed to marshal mandate webhook payload", "error", err, "event_type", eventName, "customer_id", mandate.CustomerID)
		return
	}

	if err := services.WebhookPublisher.PublishWebhook(ctx, &types.WebhookEvent{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SYSTEM_EVENT),
		EventName:     eventName,
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		UserID:        types.GetUserID(ctx),
		Timestamp:     clock.Now(),
		Payload:       payload,
		EntityType:    types.SystemEntityTypeCustomer,
		EntityID:      mandate.CustomerID,
	}); err != nil {
		h.logger.Error(ctx, "failed to publish mandate webhook", "error", err, "event_type", eventName, "customer_id", mandate.CustomerID)
	}
}

// tokenCustomerID maps the event's Razorpay customer to ours, falling back to the link notes.
func (h *Handler) tokenCustomerID(ctx context.Context, raw map[string]interface{}) string {
	if razorpayCustomerID, _ := raw["customer_id"].(string); razorpayCustomerID != "" {
		mappings, err := h.entityIntegrationMappingRepo.List(ctx, &types.EntityIntegrationMappingFilter{
			EntityType:        types.IntegrationEntityTypeCustomer,
			ProviderTypes:     []string{string(types.SecretProviderRazorpay)},
			ProviderEntityIDs: []string{razorpayCustomerID},
		})
		if err == nil && len(mappings) > 0 {
			return mappings[0].EntityID
		}
	}

	notes, _ := raw["notes"].(map[string]interface{})
	customerID, _ := notes["flexprice_customer_id"].(string)
	return customerID
}

func toMandate(token *interfaces.ProviderPaymentMethod, customerID string) webhookDto.Mandate {
	mandate := webhookDto.Mandate{
		ID:         token.GatewayMethodID,
		CustomerID: customerID,
		Provider:   types.PaymentGatewayTypeRazorpay,
		Type:       token.Method,
		Currency:   "INR",
	}
	if token.Recurring != nil {
		mandate.MaxAmount = token.Recurring.MaxAmount
		mandate.ExpiresAt = token.Recurring.AutoChargeableTill
		mandate.FailureReason = lo.EmptyableToPtr(token.Recurring.FailureReason)
	}
	mandate.BankAccount, mandate.Card, mandate.UPI = token.BankAccount, token.Card, token.UPI
	return mandate
}
