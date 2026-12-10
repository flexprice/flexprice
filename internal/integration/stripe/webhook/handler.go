package webhook

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/metrics"

	stripeapi "github.com/stripe/stripe-go/v82"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/integration/stripe"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
)

// Handler handles Stripe webhook events
type Handler struct {
	client                       *stripe.Client
	customerSvc                  *stripe.CustomerService
	paymentSvc                   *stripe.PaymentService
	invoiceSyncSvc               *stripe.InvoiceSyncService
	planSvc                      stripe.StripePlanService
	subSvc                       stripe.StripeSubscriptionService
	entityIntegrationMappingRepo entityintegrationmapping.Repository
	connectionRepo               connection.Repository
	logger                       *logger.Logger
}

// NewHandler creates a new Stripe webhook handler
func NewHandler(
	client *stripe.Client,
	customerSvc *stripe.CustomerService,
	paymentSvc *stripe.PaymentService,
	invoiceSyncSvc *stripe.InvoiceSyncService,
	planSvc stripe.StripePlanService,
	subSvc stripe.StripeSubscriptionService,
	entityIntegrationMappingRepo entityintegrationmapping.Repository,
	connectionRepo connection.Repository,
	logger *logger.Logger,
) *Handler {
	return &Handler{
		client:                       client,
		customerSvc:                  customerSvc,
		paymentSvc:                   paymentSvc,
		invoiceSyncSvc:               invoiceSyncSvc,
		planSvc:                      planSvc,
		subSvc:                       subSvc,
		entityIntegrationMappingRepo: entityIntegrationMappingRepo,
		connectionRepo:               connectionRepo,
		logger:                       logger,
	}
}

// HandleWebhookEvent processes a Stripe webhook event
func (h *Handler) HandleWebhookEvent(ctx context.Context, event *stripeapi.Event, environmentID string, services *ServiceDependencies) (err error) {
	metricEventType, handled := string(event.Type), true
	defer func() {
		metrics.RecordCounter(ctx, metrics.GatewayWebhooks, 1,
			metrics.L(metrics.KeyProvider, string(types.SecretProviderStripe)),
			metrics.L(metrics.KeyEventType, metricEventType),
			metrics.L(metrics.KeyOutcome, lo.Ternary(err != nil, "failed", lo.Ternary(handled, "processed", "ignored"))),
		)
	}()

	h.logger.Info(ctx, "processing Stripe webhook event",
		"event_id", event.ID,
		"event_type", event.Type,
		"environment_id", environmentID,
	)

	switch string(event.Type) {
	case string(types.WebhookEventTypeCustomerCreated):
		return h.handleCustomerCreated(ctx, event, environmentID, services)
	case string(types.WebhookEventTypeCheckoutSessionCompleted):
		return h.handleCheckoutSessionCompleted(ctx, event, environmentID, services)
	case string(types.WebhookEventTypePaymentIntentSucceeded):
		return h.handlePaymentIntentSucceeded(ctx, event, environmentID, services)
	case string(types.WebhookEventTypePaymentIntentPaymentFailed):
		return h.handlePaymentIntentPaymentFailed(ctx, event, environmentID, services)
	case string(types.WebhookEventTypeSetupIntentSucceeded):
		return h.handleSetupIntentSucceeded(ctx, event, environmentID, services)
	case string(types.WebhookEventTypeInvoicePaymentPaid):
		return h.handleInvoicePaymentPaid(ctx, event, environmentID, services)
	case string(types.WebhookEventTypeInvoicePaymentFailed):
		return h.handleInvoicePaymentFailed(ctx, event, environmentID, services)
	case string(types.WebhookEventTypeInvoicePaid):
		return h.handleInvoicePaid(ctx, event, environmentID, services)
	case string(types.WebhookEventTypeProductCreated):
		return h.handleProductCreated(ctx, event, environmentID, services)
	case string(types.WebhookEventTypeProductUpdated):
		return h.handleProductUpdated(ctx, event, environmentID, services)
	case string(types.WebhookEventTypeProductDeleted):
		return h.handleProductDeleted(ctx, event, environmentID, services)
	case string(types.WebhookEventTypeSubscriptionCreated):
		return h.handleSubscriptionCreated(ctx, event, environmentID, services)
	case string(types.WebhookEventTypeSubscriptionUpdated):
		return h.handleSubscriptionUpdated(ctx, event, environmentID, services)
	case string(types.WebhookEventTypeSubscriptionDeleted):
		return h.handleSubscriptionCancellation(ctx, event, environmentID, services)

	default:
		metricEventType, handled = "other", false
		return nil // Not an error, just unhandled
	}
}

// ServiceDependencies contains all service dependencies needed by webhook handlers

type ServiceDependencies = interfaces.ServiceDependencies

// handleCustomerCreated handles customer.created webhook
func (h *Handler) handleCustomerCreated(ctx context.Context, event *stripeapi.Event, environmentID string, services *ServiceDependencies) error {
	// Check sync config first

	// Parse webhook to get customer data
	var stripeCustomer stripeapi.Customer
	err := json.Unmarshal(event.Data.Raw, &stripeCustomer)
	if err != nil {
		h.logger.Error(ctx, "failed to parse customer from webhook, skipping event", "error", err, "event_id", event.ID)
		return nil
	}

	h.logger.Info(ctx, "received customer.created webhook",
		"stripe_customer_id", stripeCustomer.ID,
		"customer_email", stripeCustomer.Email,
		"environment_id", environmentID,
		"event_id", event.ID,
	)

	// Create customer in our system from Stripe data
	err = h.customerSvc.CreateCustomerFromStripe(ctx, &stripeCustomer, environmentID, services.CustomerService)
	if err != nil {
		h.logger.Error(ctx, "failed to create customer from Stripe webhook, skipping event",
			"error", err,
			"stripe_customer_id", stripeCustomer.ID,
			"event_id", event.ID)
		return nil
	}

	h.logger.Info(ctx, "successfully created customer from Stripe webhook",
		"stripe_customer_id", stripeCustomer.ID,
		"customer_email", stripeCustomer.Email,
		"event_id", event.ID)

	return nil
}

// handlePaymentIntentSucceeded handles payment_intent.succeeded webhook
// stampedForEnvironment reports whether FlexPrice created the payment intent in this environment. A Stripe
// account shared by several environments delivers every event to each of them, so a payment missing here is
// only anomalous when the intent was stamped with this environment.
func stampedForEnvironment(metadata map[string]string, environmentID string) bool {
	return environmentID != "" && metadata["environment_id"] == environmentID
}

func (h *Handler) handlePaymentIntentSucceeded(ctx context.Context, event *stripeapi.Event, environmentID string, services *ServiceDependencies) error {
	// Parse webhook to get payment intent ID
	var webhookPaymentIntent stripeapi.PaymentIntent
	err := json.Unmarshal(event.Data.Raw, &webhookPaymentIntent)
	if err != nil {
		h.logger.Error(ctx, "failed to parse payment intent from webhook, skipping event", "error", err, "event_id", event.ID)
		return nil
	}

	paymentIntentID := webhookPaymentIntent.ID
	h.logger.Info(ctx, "received payment_intent.succeeded webhook",
		"payment_intent_id", paymentIntentID,
		"environment_id", environmentID,
		"event_id", event.ID,
		"event_type", event.Type,
	)

	// Fetch the latest payment intent data from Stripe API instead of relying on webhook data
	paymentIntent, err := h.paymentSvc.GetPaymentIntent(ctx, paymentIntentID)
	if err != nil {
		h.logger.Error(ctx, "failed to fetch payment intent from Stripe API, skipping event",
			"error", err,
			"payment_intent_id", paymentIntentID,
			"event_id", event.ID)
		return nil
	}

	h.logger.Info(ctx, "fetched payment intent from Stripe API",
		"payment_intent_id", paymentIntent.ID,
		"status", paymentIntent.Status,
		"amount", paymentIntent.Amount,
		"currency", paymentIntent.Currency,
		"metadata", paymentIntent.Metadata,
	)

	// Check if this is a FlexPrice-initiated payment by looking for flexprice_payment_id
	flexpricePaymentID := paymentIntent.Metadata["flexprice_payment_id"]

	if flexpricePaymentID != "" {
		// This is a FlexPrice-initiated payment - check its status
		h.logger.Info(ctx, "found FlexPrice payment ID in metadata, checking payment status",
			"payment_intent_id", paymentIntent.ID,
			"flexprice_payment_id", flexpricePaymentID)

		// Off-session charges never raise checkout.session.completed, so this is the only
		// webhook that completes their session, or refunds them if it already ended.
		handled, err := h.handleCheckoutSessionForPayment(ctx, flexpricePaymentID, paymentIntent.ID, services)
		if err != nil || handled {
			return err
		}

		payment, err := services.PaymentService.GetPayment(ctx, dto.GetPaymentRequest{ID: flexpricePaymentID})
		if err != nil {
			if ierr.IsNotFound(err) && !stampedForEnvironment(paymentIntent.Metadata, environmentID) {
				h.logger.Info(ctx, "FlexPrice payment not in this environment, skipping event",
					"flexprice_payment_id", flexpricePaymentID,
					"payment_intent_id", paymentIntent.ID,
					"event_id", event.ID)
				return nil
			}
			h.logger.Error(ctx, "failed to get FlexPrice payment, skipping event",
				"error", err,
				"flexprice_payment_id", flexpricePaymentID,
				"payment_intent_id", paymentIntent.ID,
				"event_id", event.ID)
			return nil
		}

		if payment.PaymentStatus == types.PaymentStatusFailed || payment.PaymentStatus == types.PaymentStatusVoided {
			return h.paymentSvc.RefundLateCapturedPayment(ctx, flexpricePaymentID, paymentIntent.ID, services.PaymentService)
		}

		// Skip card payments - they're handled synchronously by charge API
		if payment.PaymentMethodType == types.PaymentMethodTypeCard || payment.PaymentMethodType == types.PaymentMethodTypePaymentLink {
			h.logger.Info(ctx, "payment is a card payment or payment link, skipping the webhook processing",
				"flexprice_payment_id", flexpricePaymentID,
				"payment_intent_id", paymentIntent.ID)
			return nil
		}

		// If payment is already succeeded, skip processing
		if payment.PaymentStatus == types.PaymentStatusSucceeded {
			h.logger.Info(ctx, "FlexPrice payment already succeeded, skipping webhook processing",
				"flexprice_payment_id", flexpricePaymentID,
				"payment_intent_id", paymentIntent.ID,
				"payment_status", payment.PaymentStatus)
			return nil
		}

		return nil // no need to process further
	}

	// No flexprice_payment_id - this is an external Stripe payment
	err = h.paymentSvc.HandleExternalStripePaymentFromWebhook(ctx, paymentIntent, event.Data.Raw, services.PaymentService, services.InvoiceService)
	if err != nil {
		// A Stripe-native invoice, or an invoice of another environment sharing this Stripe account.
		if ierr.IsNotFound(err) {
			h.logger.Info(ctx, "external Stripe payment is not for an invoice of this environment, skipping event",
				"error", err,
				"payment_intent_id", paymentIntent.ID,
				"event_id", event.ID)
			return nil
		}
		h.logger.Error(ctx, "failed to handle external Stripe payment from webhook, skipping event",
			"error", err,
			"payment_intent_id", paymentIntent.ID,
			"event_id", event.ID)
		return nil
	}
	return nil
}

// handlePaymentIntentPaymentFailed handles payment_intent.payment_failed webhook
func (h *Handler) handlePaymentIntentPaymentFailed(ctx context.Context, event *stripeapi.Event, environmentID string, services *ServiceDependencies) error {
	// Parse webhook to get payment intent data
	var paymentIntent stripeapi.PaymentIntent
	err := json.Unmarshal(event.Data.Raw, &paymentIntent)
	if err != nil {
		h.logger.Error(ctx, "failed to parse payment intent from webhook, skipping event", "error", err, "event_id", event.ID)
		return nil
	}

	paymentIntentID := paymentIntent.ID
	h.logger.Info(ctx, "received payment_intent.payment_failed webhook",
		"payment_intent_id", paymentIntentID,
		"environment_id", environmentID,
		"event_id", event.ID)

	// Get flexprice_payment_id from metadata
	flexpricePaymentID := ""
	if paymentID, exists := paymentIntent.Metadata["flexprice_payment_id"]; exists {
		flexpricePaymentID = paymentID
	}

	if flexpricePaymentID == "" {
		h.logger.Info(ctx, "no flexprice_payment_id found in payment intent metadata",
			"payment_intent_id", paymentIntentID)
		return nil
	}

	h.logger.Info(ctx, "processing FlexPrice payment failure",
		"payment_intent_id", paymentIntentID,
		"flexprice_payment_id", flexpricePaymentID)

	// Get payment record by flexprice_payment_id
	payment, err := services.PaymentService.GetPayment(ctx, dto.GetPaymentRequest{ID: flexpricePaymentID})
	if err != nil {
		if ierr.IsNotFound(err) && !stampedForEnvironment(paymentIntent.Metadata, environmentID) {
			h.logger.Info(ctx, "FlexPrice payment not in this environment, skipping event",
				"flexprice_payment_id", flexpricePaymentID,
				"payment_intent_id", paymentIntentID,
				"event_id", event.ID)
			return nil
		}
		h.logger.Error(ctx, "failed to get payment record, skipping event",
			"error", err,
			"flexprice_payment_id", flexpricePaymentID,
			"payment_intent_id", paymentIntentID,
			"event_id", event.ID)
		return nil
	}

	if payment == nil {
		h.logger.Info(ctx, "no payment record found", "flexprice_payment_id", flexpricePaymentID, "payment_intent_id", paymentIntentID)
		return nil
	}

	errorMsg := "Payment failed"
	if paymentIntent.LastPaymentError != nil && paymentIntent.LastPaymentError.Msg != "" {
		errorMsg = paymentIntent.LastPaymentError.Msg
	}

	// Checkout lets the customer retry on the same PaymentIntent, so a decline is one attempt, not the payment's end.
	if payment.PaymentMethodType == types.PaymentMethodTypePaymentLink {
		h.recordDeclinedAttempt(ctx, event, &paymentIntent, payment, errorMsg, services)
		return nil
	}

	paymentStatus := string(types.PaymentStatusFailed)
	now := clock.Now()
	updateReq := dto.UpdatePaymentRequest{
		PaymentStatus: &paymentStatus,
		FailedAt:      &now,
		ErrorMessage:  &errorMsg,
	}

	_, err = services.PaymentService.UpdatePayment(ctx, payment.ID, updateReq)
	if err != nil {
		h.logger.Error(ctx, "failed to update payment record for failed payment, skipping event",
			"error", err,
			"payment_id", payment.ID,
			"payment_intent_id", paymentIntentID,
			"event_id", event.ID)
		return nil
	}

	h.logger.Info(ctx, "successfully updated payment record for failed payment",
		"payment_id", payment.ID,
		"payment_intent_id", paymentIntentID,
		"new_status", paymentStatus,
		"error_message", errorMsg)

	return nil
}

// recordDeclinedAttempt records a declined charge as a failed attempt, leaving the payment open.
func (h *Handler) recordDeclinedAttempt(
	ctx context.Context,
	event *stripeapi.Event,
	paymentIntent *stripeapi.PaymentIntent,
	payment *dto.PaymentResponse,
	errorMsg string,
	services *ServiceDependencies,
) {
	// Each retry is a new charge on the PaymentIntent; the event id stands in when no charge was made.
	attemptID := event.ID
	if paymentIntent.LatestCharge != nil && paymentIntent.LatestCharge.ID != "" {
		attemptID = paymentIntent.LatestCharge.ID
	}

	if lo.ContainsBy(payment.Attempts, func(a *dto.PaymentAttemptResponse) bool {
		return lo.FromPtr(a.GatewayAttemptID) == attemptID
	}) {
		h.logger.Info(ctx, "ignoring redelivered payment_intent.payment_failed webhook",
			"flexprice_payment_id", payment.ID,
			"gateway_attempt_id", attemptID)
		return
	}

	var metadata types.Metadata
	var details *types.PaymentAttemptDetails
	if lastErr := paymentIntent.LastPaymentError; lastErr != nil {
		metadata = lo.OmitByValues(types.Metadata{
			"error_code":   string(lastErr.Code),
			"decline_code": string(lastErr.DeclineCode),
			"error_type":   string(lastErr.Type),
		}, []string{""})
		details = &types.PaymentAttemptDetails{Error: &types.PaymentAttemptError{
			Code:   string(lastErr.Code),
			Reason: string(lastErr.DeclineCode),
			Source: string(lastErr.Type),
		}}
	}

	if err := services.PaymentService.RecordAttempt(ctx, payment.ID, dto.RecordAttemptRequest{
		PaymentStatus:    types.PaymentStatusFailed,
		ErrorMessage:     errorMsg,
		GatewayAttemptID: attemptID,
		Metadata:         metadata,
		Details:          details,
	}); err != nil {
		h.logger.Error(ctx, "failed to record declined payment attempt",
			"error", err,
			"flexprice_payment_id", payment.ID,
			"payment_intent_id", paymentIntent.ID,
			"gateway_attempt_id", attemptID)
	}
}

// handleSetupIntentSucceeded handles setup_intent.succeeded webhook
func (h *Handler) handleSetupIntentSucceeded(ctx context.Context, event *stripeapi.Event, environmentID string, services *ServiceDependencies) error {
	// Parse webhook to get setup intent data
	var setupIntent stripeapi.SetupIntent
	err := json.Unmarshal(event.Data.Raw, &setupIntent)
	if err != nil {
		h.logger.Error(ctx, "failed to parse setup intent from webhook, skipping event", "error", err, "event_id", event.ID)
		return nil
	}

	h.logger.Info(ctx, "received setup_intent.succeeded webhook",
		"setup_intent_id", setupIntent.ID,
		"status", setupIntent.Status,
		"environment_id", environmentID,
		"event_id", event.ID,
		"event_type", event.Type,
		"has_payment_method", setupIntent.PaymentMethod != nil,
		"payment_method_id", func() string {
			if setupIntent.PaymentMethod != nil {
				return setupIntent.PaymentMethod.ID
			}
			return ""
		}(),
		"metadata", setupIntent.Metadata,
	)

	// Check if setup intent succeeded and has a payment method
	if setupIntent.Status != stripeapi.SetupIntentStatusSucceeded || setupIntent.PaymentMethod == nil {
		h.logger.Info(ctx, "setup intent not in succeeded status or no payment method attached",
			"setup_intent_id", setupIntent.ID,
			"status", setupIntent.Status,
			"has_payment_method", setupIntent.PaymentMethod != nil)
		return nil
	}

	// Check if set_default was requested
	setAsDefault, exists := setupIntent.Metadata["set_default"]
	h.logger.Info(ctx, "checking set_default metadata",
		"setup_intent_id", setupIntent.ID,
		"set_default_exists", exists,
		"set_default_value", setAsDefault,
		"all_metadata", setupIntent.Metadata)

	if !exists || setAsDefault != "true" {
		h.logger.Info(ctx, "set_as_default not requested for this setup intent",
			"setup_intent_id", setupIntent.ID,
			"set_default_exists", exists,
			"set_default_value", setAsDefault)
		return nil
	}

	// Get customer ID from metadata
	customerID, exists := setupIntent.Metadata["customer_id"]
	if !exists {
		h.logger.Info(ctx, "customer_id not found in setup intent metadata, skipping event",
			"setup_intent_id", setupIntent.ID,
			"event_id", event.ID)
		return nil
	}

	// Set the payment method as default
	paymentMethodID := setupIntent.PaymentMethod.ID
	h.logger.Info(ctx, "attempting to set payment method as default",
		"setup_intent_id", setupIntent.ID,
		"customer_id", customerID,
		"payment_method_id", paymentMethodID)

	err = h.paymentSvc.SetDefaultPaymentMethod(ctx, customerID, paymentMethodID, services.CustomerService)
	if err != nil {
		h.logger.Error(ctx, "failed to set payment method as default, skipping event",
			"error", err,
			"error_type", fmt.Sprintf("%T", err),
			"setup_intent_id", setupIntent.ID,
			"customer_id", customerID,
			"payment_method_id", paymentMethodID,
			"event_id", event.ID)
		return nil
	}

	h.logger.Info(ctx, "successfully processed setup intent and set payment method as default",
		"setup_intent_id", setupIntent.ID,
		"customer_id", customerID,
		"payment_method_id", paymentMethodID)

	return nil
}

// Helper methods

// getConnection retrieves the Stripe connection for the given environment
func (h *Handler) getConnection(ctx context.Context) (*connection.Connection, error) {
	conn, err := h.connectionRepo.GetByProvider(ctx, types.SecretProviderStripe)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to get Stripe connection").
			Mark(ierr.ErrDatabase)
	}
	return conn, nil
}

// handleInvoicePaymentPaid handles invoice.paid webhook for external Stripe payments without invoice field in payment_intent
func (h *Handler) handleInvoicePaymentPaid(ctx context.Context, event *stripeapi.Event, environmentID string, services *ServiceDependencies) error {
	// Check sync config first
	conn, err := h.getConnection(ctx)
	if err != nil {
		h.logger.Error(ctx, "failed to get connection for sync config check, skipping event",
			"error", err,
			"environment_id", environmentID,
			"event_id", event.ID)
		return err
	}

	if !conn.IsInvoiceOutboundEnabled() {
		h.logger.Info(ctx, "invoice outbound sync disabled, skipping event",
			"event_id", event.ID,
			"event_type", event.Type,
			"connection_id", conn.ID)
		return nil
	}

	// Parse it manually from the raw JSON since the invoice field is separate from id
	var rawData map[string]interface{}
	if err := json.Unmarshal(event.Data.Raw, &rawData); err != nil {
		h.logger.Error(ctx, "failed to parse raw webhook data, skipping event",
			"error", err,
			"event_id", event.ID)
		return nil
	}

	// Extract invoice ID (the actual invoice ID, not the invoice payment ID)
	stripeInvoiceID := ""
	if invoiceID, exists := rawData["invoice"]; exists {
		if invoiceStr, ok := invoiceID.(string); ok {
			stripeInvoiceID = invoiceStr
		}
	}

	// Extract payment intent ID from nested payment object
	paymentIntentID := ""
	if payment, exists := rawData["payment"]; exists {
		if paymentMap, ok := payment.(map[string]interface{}); ok {
			if piID, exists := paymentMap["payment_intent"]; exists {
				if piStr, ok := piID.(string); ok {
					paymentIntentID = piStr
				}
			}
		}
	}

	h.logger.Info(ctx, "received invoice.paid webhook",
		"event_id", event.ID,
		"stripe_invoice_id", stripeInvoiceID,
		"payment_intent_id", paymentIntentID,
		"environment_id", environmentID)

	if stripeInvoiceID == "" || paymentIntentID == "" {
		h.logger.Info(ctx, "missing invoice ID or payment intent ID in invoice.paid webhook",
			"stripe_invoice_id", stripeInvoiceID,
			"payment_intent_id", paymentIntentID)
		return nil
	}

	h.logger.Info(ctx, "processing invoice.paid webhook",
		"stripe_invoice_id", stripeInvoiceID,
		"payment_intent_id", paymentIntentID,
		"event_id", event.ID)

	// Check if payment already exists with this payment intent ID
	exists, err := h.paymentSvc.PaymentExistsByGatewayPaymentID(ctx, paymentIntentID)
	if err != nil {
		h.logger.Error(ctx, "failed to check if payment exists by gateway payment ID",
			"error", err,
			"payment_intent_id", paymentIntentID)
		// Continue processing on error
	} else if exists {
		h.logger.Info(ctx, "payment already exists for this payment intent, skipping",
			"payment_intent_id", paymentIntentID,
			"stripe_invoice_id", stripeInvoiceID)
		return nil
	}

	// Get payment intent details from Stripe
	paymentIntent, err := h.paymentSvc.GetPaymentIntent(ctx, paymentIntentID)
	if err != nil {
		h.logger.Error(ctx, "failed to get payment intent from Stripe, skipping event",
			"error", err,
			"payment_intent_id", paymentIntentID,
			"event_id", event.ID)
		return err
	}

	// Process external Stripe payment
	h.logger.Info(ctx, "processing external Stripe payment from invoice.paid webhook",
		"payment_intent_id", paymentIntentID,
		"stripe_invoice_id", stripeInvoiceID)

	if err := h.paymentSvc.ProcessExternalStripePayment(ctx, paymentIntent, stripeInvoiceID, services.PaymentService, services.InvoiceService); err != nil {
		if ierr.IsNotFound(err) {
			h.logger.Info(ctx, "external Stripe payment is not for an invoice of this environment, skipping event",
				"error", err,
				"payment_intent_id", paymentIntentID,
				"stripe_invoice_id", stripeInvoiceID,
				"event_id", event.ID)
			return nil
		}
		h.logger.Error(ctx, "failed to process external Stripe payment, skipping event",
			"error", err,
			"payment_intent_id", paymentIntentID,
			"stripe_invoice_id", stripeInvoiceID,
			"event_id", event.ID)
		// Stripe collected on an invoice FlexPrice already settled; a redelivery cannot change that.
		if ierr.IsInvalidOperation(err) {
			return nil
		}
		return err
	}

	h.logger.Info(ctx, "successfully processed invoice.paid webhook",
		"payment_intent_id", paymentIntentID,
		"stripe_invoice_id", stripeInvoiceID)

	return nil
}

// handleInvoicePaymentFailed records a FAILED payment and marks a gated subscription incomplete.
func (h *Handler) handleInvoicePaymentFailed(ctx context.Context, event *stripeapi.Event, environmentID string, services *ServiceDependencies) error {
	stripeInvoice := h.parseOutboundInvoiceEvent(ctx, event, environmentID)
	if stripeInvoice == nil {
		return nil
	}

	flexpriceInvoiceID, err := h.invoiceSyncSvc.GetFlexPriceInvoiceID(ctx, stripeInvoice.ID)
	if ierr.IsNotFound(err) {
		h.logger.Info(ctx, "no FlexPrice invoice for failed Stripe invoice, skipping event",
			"stripe_invoice_id", stripeInvoice.ID,
			"event_id", event.ID)
		return nil
	}
	if err != nil {
		return err
	}

	// A failed Stripe charge on an invoice already paid elsewhere is not a failure of the invoice.
	paid, err := h.paymentSvc.IsFlexPriceInvoicePaid(ctx, flexpriceInvoiceID)
	if err != nil {
		return err
	}
	if paid {
		h.logger.Info(ctx, "Stripe payment failed on an invoice already paid in FlexPrice, skipping event",
			"invoice_id", flexpriceInvoiceID,
			"stripe_invoice_id", stripeInvoice.ID,
			"event_id", event.ID)
		return nil
	}

	// Both steps are idempotent, so errors are returned for Stripe to retry the event.
	if err := services.SubscriptionService.MarkSubscriptionIncomplete(ctx, flexpriceInvoiceID); err != nil {
		h.logger.Error(ctx, "failed to mark subscription incomplete for failed Stripe invoice",
			"error", err,
			"invoice_id", flexpriceInvoiceID,
			"event_id", event.ID)
		return err
	}

	paymentIntentID, err := h.paymentSvc.GetStripeInvoicePaymentIntentID(ctx, stripeInvoice.ID, "open")
	if err != nil {
		h.logger.Error(ctx, "failed to list Stripe invoice payments",
			"error", err,
			"stripe_invoice_id", stripeInvoice.ID,
			"event_id", event.ID)
		return err
	}
	if paymentIntentID == "" {
		h.logger.Info(ctx, "no open payment intent for failed Stripe invoice, skipping payment record",
			"stripe_invoice_id", stripeInvoice.ID,
			"event_id", event.ID)
		return nil
	}

	paymentIntent, err := h.paymentSvc.GetPaymentIntent(ctx, paymentIntentID)
	if err != nil {
		h.logger.Error(ctx, "failed to get payment intent from Stripe",
			"error", err,
			"payment_intent_id", paymentIntentID,
			"event_id", event.ID)
		return err
	}

	if err := h.paymentSvc.CreateExternalPaymentRecord(ctx, paymentIntent, flexpriceInvoiceID, types.PaymentStatusFailed, event.ID, services.PaymentService); err != nil {
		h.logger.Error(ctx, "failed to record failed Stripe invoice payment",
			"error", err,
			"payment_intent_id", paymentIntentID,
			"stripe_invoice_id", stripeInvoice.ID,
			"event_id", event.ID)
		return err
	}

	return nil
}

// handleInvoicePaid reconciles Stripe invoices settled without a payment intent; payment intents are handled by invoice_payment.paid
func (h *Handler) handleInvoicePaid(ctx context.Context, event *stripeapi.Event, environmentID string, services *ServiceDependencies) error {
	stripeInvoice := h.parseOutboundInvoiceEvent(ctx, event, environmentID)
	if stripeInvoice == nil {
		return nil
	}

	if err := h.paymentSvc.ReconcileStripeInvoicePaidWithoutPaymentIntent(ctx, stripeInvoice.ID, services.InvoiceService); err != nil {
		h.logger.Error(ctx, "failed to reconcile Stripe invoice paid without payment intent",
			"error", err,
			"stripe_invoice_id", stripeInvoice.ID,
			"event_id", event.ID)
		return err
	}
	return nil
}

// parseOutboundInvoiceEvent returns the Stripe invoice from the event, or nil when invoice outbound sync is off or the payload is invalid
func (h *Handler) parseOutboundInvoiceEvent(ctx context.Context, event *stripeapi.Event, environmentID string) *stripeapi.Invoice {
	conn, err := h.getConnection(ctx)
	if err != nil {
		h.logger.Error(ctx, "failed to get connection for sync config check, skipping event",
			"error", err,
			"environment_id", environmentID,
			"event_id", event.ID)
		return nil
	}
	if !conn.IsInvoiceOutboundEnabled() {
		return nil
	}

	var stripeInvoice stripeapi.Invoice
	if err := json.Unmarshal(event.Data.Raw, &stripeInvoice); err != nil || stripeInvoice.ID == "" {
		h.logger.Error(ctx, "failed to parse invoice from webhook, skipping event", "error", err, "event_id", event.ID)
		return nil
	}

	h.logger.Info(ctx, "processing Stripe invoice webhook",
		"event_type", event.Type,
		"stripe_invoice_id", stripeInvoice.ID,
		"event_id", event.ID)
	return &stripeInvoice
}

func (h *Handler) handleProductCreated(ctx context.Context, event *stripeapi.Event, environmentID string, services *ServiceDependencies) error {
	// Check sync config first
	conn, err := h.getConnection(ctx)
	if err != nil {
		h.logger.Error(ctx, "failed to get connection for sync config check, skipping event",
			"error", err,
			"environment_id", environmentID,
			"event_id", event.ID)
		return nil
	}

	if !conn.IsPlanInboundEnabled() {
		h.logger.Info(ctx, "plan inbound sync disabled, skipping event",
			"event_id", event.ID,
			"event_type", event.Type,
			"connection_id", conn.ID)
		return nil
	}

	// Parse webhook to get payment intent data
	var product stripeapi.Product
	err = json.Unmarshal(event.Data.Raw, &product)
	if err != nil {
		h.logger.Error(ctx, "failed to parse product from webhook, skipping event", "error", err, "event_id", event.ID)
		return nil
	}

	h.logger.Info(ctx, "received product.created webhook",
		"product_id", product.ID,
		"environment_id", environmentID,
		"event_id", event.ID,
		"event_type", event.Type,
	)

	// Create plan in FlexPrice
	planID := product.ID

	plan, err := h.planSvc.CreatePlan(ctx, planID, services)
	if err != nil {
		h.logger.Error(ctx, "failed to create plan in FlexPrice, skipping event", "error", err, "product_id", product.ID, "event_id", event.ID)
		return nil
	}

	h.logger.Info(ctx, "successfully created plan in FlexPrice", "plan_id", plan)

	return nil

}

func (h *Handler) handleProductUpdated(ctx context.Context, event *stripeapi.Event, environmentID string, services *ServiceDependencies) error {
	// Check sync config first
	conn, err := h.getConnection(ctx)
	if err != nil {
		h.logger.Error(ctx, "failed to get connection for sync config check, skipping event",
			"error", err,
			"environment_id", environmentID,
			"event_id", event.ID)
		return nil
	}

	if !conn.IsPlanInboundEnabled() {
		h.logger.Info(ctx, "plan inbound sync disabled, skipping event",
			"event_id", event.ID,
			"event_type", event.Type,
			"connection_id", conn.ID)
		return nil
	}

	// Parse webhook to get product data
	var product stripeapi.Product
	err = json.Unmarshal(event.Data.Raw, &product)
	if err != nil {
		h.logger.Error(ctx, "failed to parse product from webhook, skipping event", "error", err, "event_id", event.ID)
		return nil
	}

	h.logger.Info(ctx, "received product.updated webhook",
		"product_id", product.ID,
		"environment_id", environmentID,
		"event_id", event.ID,
		"event_type", event.Type,
	)

	// Update plan in FlexPrice
	planID := product.ID
	plan, err := h.planSvc.UpdatePlan(ctx, planID, services)
	if err != nil {
		h.logger.Error(ctx, "failed to update plan in FlexPrice, skipping event", "error", err, "product_id", product.ID, "event_id", event.ID)
		return nil
	}

	h.logger.Info(ctx, "successfully updated plan in FlexPrice", "plan_id", plan.ID)

	return nil
}

func (h *Handler) handleProductDeleted(ctx context.Context, event *stripeapi.Event, environmentID string, services *ServiceDependencies) error {
	// Check sync config first
	conn, err := h.getConnection(ctx)
	if err != nil {
		h.logger.Error(ctx, "failed to get connection for sync config check, skipping event",
			"error", err,
			"environment_id", environmentID,
			"event_id", event.ID)
		return nil
	}

	if !conn.IsPlanInboundEnabled() {
		h.logger.Info(ctx, "plan inbound sync disabled, skipping event",
			"event_id", event.ID,
			"event_type", event.Type,
			"connection_id", conn.ID)
		return nil
	}

	// Parse webhook to get product data
	var product stripeapi.Product
	err = json.Unmarshal(event.Data.Raw, &product)
	if err != nil {
		h.logger.Error(ctx, "failed to parse product from webhook, skipping event", "error", err, "event_id", event.ID)
		return nil
	}

	h.logger.Info(ctx, "received product.deleted webhook", "product_id", product.ID)

	// Delete plan in FlexPrice
	planID := product.ID
	err = h.planSvc.DeletePlan(ctx, planID, services)
	if err != nil {
		h.logger.Error(ctx, "failed to delete plan in FlexPrice, skipping event", "error", err, "product_id", product.ID, "event_id", event.ID)
		return nil
	}

	h.logger.Info(ctx, "successfully deleted plan in FlexPrice", "plan_id", planID)

	return nil
}

func (h *Handler) handleSubscriptionCreated(ctx context.Context, event *stripeapi.Event, environmentID string, services *ServiceDependencies) error {
	// Check sync config first
	conn, err := h.getConnection(ctx)
	if err != nil {
		h.logger.Error(ctx, "failed to get connection for sync config check, skipping event",
			"error", err,
			"environment_id", environmentID,
			"event_id", event.ID)
		return nil
	}

	if !conn.IsSubscriptionInboundEnabled() {
		h.logger.Info(ctx, "subscription inbound sync disabled, skipping event",
			"event_id", event.ID,
			"event_type", event.Type,
			"connection_id", conn.ID)
		return nil
	}

	// Parse webhook to get payment intent data
	var subscription stripeapi.Subscription
	err = json.Unmarshal(event.Data.Raw, &subscription)
	if err != nil {
		h.logger.Error(ctx, "failed to parse subscription from webhook, skipping event", "error", err, "event_id", event.ID)
		return nil
	}

	h.logger.Info(ctx, "received customer.subscription.created webhook",
		"subscription_id", subscription.ID,
		"environment_id", environmentID,
		"event_id", event.ID,
		"event_type", event.Type,
	)

	// Create plan in FlexPrice
	subID := subscription.ID

	sub, err := h.subSvc.CreateSubscription(ctx, subID, services)
	if err != nil {
		h.logger.Error(ctx, "failed to create subscription in FlexPrice, skipping event", "error", err, "subscription_id", subscription.ID, "event_id", event.ID)
		return nil
	}

	h.logger.Info(ctx, "successfully created subscription in FlexPrice", "subscription_id", sub.ID)

	return nil

}

func (h *Handler) handleSubscriptionUpdated(ctx context.Context, event *stripeapi.Event, environmentID string, services *ServiceDependencies) error {
	// Check sync config first
	conn, err := h.getConnection(ctx)
	if err != nil {
		h.logger.Error(ctx, "failed to get connection for sync config check, skipping event",
			"error", err,
			"environment_id", environmentID,
			"event_id", event.ID)
		return nil
	}

	if !conn.IsSubscriptionInboundEnabled() {
		h.logger.Info(ctx, "subscription inbound sync disabled, skipping event",
			"event_id", event.ID,
			"event_type", event.Type,
			"connection_id", conn.ID)
		return nil
	}

	// Parse webhook to get product data
	var subscription stripeapi.Subscription
	err = json.Unmarshal(event.Data.Raw, &subscription)
	if err != nil {
		h.logger.Error(ctx, "failed to parse subscription from webhook, skipping event", "error", err, "event_id", event.ID)
		return nil
	}

	h.logger.Info(ctx, "received customer.subscription.updated webhook",
		"subscription_id", subscription.ID,
		"environment_id", environmentID,
		"event_id", event.ID,
		"event_type", event.Type,
	)

	// Update plan in FlexPrice
	subscriptionID := subscription.ID
	err = h.subSvc.UpdateSubscription(ctx, subscriptionID, services)
	if err != nil {
		h.logger.Error(ctx, "failed to update subscription in FlexPrice, skipping event", "error", err, "subscription_id", subscription.ID, "event_id", event.ID)
		return nil
	}

	h.logger.Info(ctx, "successfully updated subscription in FlexPrice", "subscription_id", subscriptionID)

	return nil
}

func (h *Handler) handleSubscriptionCancellation(ctx context.Context, event *stripeapi.Event, environmentID string, services *ServiceDependencies) error {
	// Check sync config first
	conn, err := h.getConnection(ctx)
	if err != nil {
		h.logger.Error(ctx, "failed to get connection for sync config check, skipping event",
			"error", err,
			"environment_id", environmentID,
			"event_id", event.ID)
		return nil
	}

	if !conn.IsSubscriptionInboundEnabled() {
		h.logger.Info(ctx, "subscription inbound sync disabled, skipping event",
			"event_id", event.ID,
			"event_type", event.Type,
			"connection_id", conn.ID)
		return nil
	}

	// Parse webhook to get product data
	var subscription stripeapi.Subscription
	err = json.Unmarshal(event.Data.Raw, &subscription)
	if err != nil {
		h.logger.Error(ctx, "failed to parse subscription from webhook, skipping event", "error", err, "event_id", event.ID)
		return nil
	}

	h.logger.Info(ctx, "received customer.subscription.deleted webhook", "subscription_id", subscription.ID)

	// Delete plan in FlexPrice
	subID := subscription.ID
	err = h.subSvc.CancelSubscription(ctx, subID, services)
	if err != nil {
		h.logger.Error(ctx, "failed to delete plan in FlexPrice, skipping event", "error", err, "subscription_id", subscription.ID, "event_id", event.ID)
		return nil
	}

	h.logger.Info(ctx, "successfully deleted subscription in FlexPrice", "subscription_id", subID)

	return nil
}

func (h *Handler) handleCheckoutSessionCompleted(ctx context.Context, event *stripeapi.Event, environmentID string, services *ServiceDependencies) error {
	// Parse webhook to get checkout session data
	var checkoutSession stripeapi.CheckoutSession
	err := json.Unmarshal(event.Data.Raw, &checkoutSession)
	if err != nil {
		h.logger.Error(ctx, "failed to parse checkout session from webhook, skipping event", "error", err, "event_id", event.ID)
		return nil
	}

	// get flexprice_payment_id from metadata
	flexpricePaymentID := checkoutSession.Metadata["flexprice_payment_id"]
	if flexpricePaymentID == "" {
		h.logger.Info(ctx, "no flexprice_payment_id found in checkout session metadata", "event_id", event.ID)
		return nil
	}

	piID := ""
	if checkoutSession.PaymentIntent != nil {
		piID = checkoutSession.PaymentIntent.ID
	}

	// A checkout session owns settlement for its own payment, so route to exactly one of
	// it or the standalone path below — running both books the invoice twice.
	handled, err := h.handleCheckoutSessionForPayment(ctx, flexpricePaymentID, piID, services)
	if err != nil || handled {
		return err
	}

	// get payment from database
	payment, err := services.PaymentService.GetPayment(ctx, dto.GetPaymentRequest{ID: flexpricePaymentID})
	if err != nil {
		h.logger.Error(ctx, "failed to get payment from database, skipping event", "error", err, "event_id", event.ID)
		return nil
	}

	// check if payment is already succeeded
	if payment.PaymentStatus == types.PaymentStatusSucceeded {
		h.logger.Info(ctx, "payment already succeeded, skipping event", "event_id", event.ID)
		return nil
	}

	// A delayed method completes the session before the capture; payment_intent.succeeded refunds it then.
	if payment.PaymentStatus == types.PaymentStatusFailed || payment.PaymentStatus == types.PaymentStatusVoided {
		if checkoutSession.PaymentStatus != stripeapi.CheckoutSessionPaymentStatusPaid {
			return nil
		}
		return h.paymentSvc.RefundLateCapturedPayment(ctx, flexpricePaymentID, piID, services.PaymentService)
	}

	// Get payment intent if it exists
	var paymentIntent *stripeapi.PaymentIntent
	if piID != "" {
		paymentIntent, err = h.paymentSvc.GetPaymentIntent(ctx, piID)
		if err != nil {
			h.logger.Error(ctx, "failed to fetch payment intent, continuing without it",
				"error", err,
				"payment_intent_id", piID,
				"event_id", event.ID)
			paymentIntent = nil
		}
	}

	// Call HandleFlexPriceCheckoutPayment with optional payment intent
	err = h.paymentSvc.HandleFlexPriceCheckoutPayment(ctx, &checkoutSession, paymentIntent, payment, services.CustomerService, services.InvoiceService, services.PaymentService)
	if err != nil {
		h.logger.Error(ctx, "failed to handle FlexPrice checkout payment, skipping event",
			"error", err,
			"flexprice_payment_id", flexpricePaymentID,
			"event_id", event.ID)
		return nil
	}

	return nil
}

// refundLateCapturedPayment gives back a payment that landed after its checkout session
// ended — the Stripe Checkout Session outlives the FlexPrice one.
func (h *Handler) refundLateCapturedPayment(
	ctx context.Context,
	session *dto.CheckoutSessionResponse,
	flexpricePaymentID string,
	stripePaymentIntentID string,
	services *ServiceDependencies,
) {
	if stripePaymentIntentID == "" {
		h.logger.Error(ctx, "late-captured payment has no stripe payment intent to refund — manual reconciliation required",
			"error", "missing stripe payment intent id",
			"session_id", session.ID,
			"session_status", session.CheckoutStatus,
			"flexprice_payment_id", flexpricePaymentID)
		return
	}

	if err := h.paymentSvc.RefundLateCapturedPayment(ctx, flexpricePaymentID, stripePaymentIntentID, services.PaymentService); err != nil {
		h.logger.Error(ctx, "failed to refund late-captured payment — manual reconciliation required",
			"error", err,
			"session_id", session.ID,
			"session_status", session.CheckoutStatus,
			"flexprice_payment_id", flexpricePaymentID,
			"stripe_payment_intent_id", stripePaymentIntentID)
	}
}

// handleCheckoutSessionForPayment completes pending checkout sessions and refunds
// expired/failed ones. Returns false when the payment has no checkout session.
func (h *Handler) handleCheckoutSessionForPayment(
	ctx context.Context,
	flexpricePaymentID string,
	stripePaymentIntentID string,
	services *ServiceDependencies,
) (bool, error) {
	if services == nil || services.CheckoutSessionService == nil {
		return false, nil
	}

	session, err := services.CheckoutSessionService.GetByPaymentID(ctx, flexpricePaymentID)
	if err != nil {
		h.logger.Error(ctx, "failed to look up checkout session for payment",
			"error", err,
			"flexprice_payment_id", flexpricePaymentID,
			"stripe_payment_intent_id", stripePaymentIntentID,
		)
		return false, err
	}
	if session == nil {
		return false, nil
	}

	switch session.CheckoutStatus {
	case types.CheckoutStatusInitiated, types.CheckoutStatusPending:
		providerResult := &types.CheckoutProviderResult{
			ProviderPaymentIntentID: stripePaymentIntentID,
		}
		if stripePaymentIntentID != "" {
			providerResult.ProviderMetadata = map[string]string{
				"stripe_payment_intent_id": stripePaymentIntentID,
			}
		}
		if err := services.CheckoutSessionService.CompleteCheckoutSession(ctx, session.ID, providerResult); err != nil {
			if ierr.IsAlreadyExists(err) {
				h.logger.Info(ctx, "checkout session already completed",
					"session_id", session.ID,
					"stripe_payment_intent_id", stripePaymentIntentID)
			} else {
				h.logger.Error(ctx, "failed to complete checkout session",
					"error", err,
					"session_id", session.ID,
					"flexprice_payment_id", flexpricePaymentID,
					"stripe_payment_intent_id", stripePaymentIntentID,
				)
				// The session is still pending, so fail the webhook and let Stripe redeliver.
				return false, err
			}
		} else {
			h.logger.Info(ctx, "completed checkout session from stripe webhook",
				"session_id", session.ID,
				"flexprice_payment_id", flexpricePaymentID,
				"stripe_payment_intent_id", stripePaymentIntentID)
		}
	case types.CheckoutStatusExpired, types.CheckoutStatusFailed:
		h.refundLateCapturedPayment(ctx, session, flexpricePaymentID, stripePaymentIntentID, services)
	default:
		h.logger.Info(ctx, "checkout session in non-actionable status, ignoring webhook",
			"session_id", session.ID,
			"session_status", session.CheckoutStatus,
			"flexprice_payment_id", flexpricePaymentID,
		)
	}

	return true, nil
}
