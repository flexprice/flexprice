package webhook

import (
	"context"

	"github.com/cockroachdb/errors"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"

	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	"github.com/flexprice/flexprice/internal/domain/paymentmethod"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/integration/moyasar"
	"github.com/flexprice/flexprice/internal/integration/payments"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
)

// Handler handles Moyasar webhook events
type Handler struct {
	client                       moyasar.MoyasarClient
	paymentSvc                   *moyasar.PaymentService
	entityIntegrationMappingRepo entityintegrationmapping.Repository
	paymentMethodRepo            paymentmethod.Repository
	lifecycle                    *payments.PaymentLifecycle
	logger                       *logger.Logger
}

// NewHandler creates a new Moyasar webhook handler
func NewHandler(
	client moyasar.MoyasarClient,
	paymentSvc *moyasar.PaymentService,
	entityIntegrationMappingRepo entityintegrationmapping.Repository,
	paymentMethodRepo paymentmethod.Repository,
	lifecycle *payments.PaymentLifecycle,
	logger *logger.Logger,
) *Handler {
	return &Handler{
		client:                       client,
		paymentSvc:                   paymentSvc,
		entityIntegrationMappingRepo: entityIntegrationMappingRepo,
		paymentMethodRepo:            paymentMethodRepo,
		lifecycle:                    lifecycle,
		logger:                       logger,
	}
}

// ServiceDependencies contains all service dependencies needed by webhook handlers
type ServiceDependencies = interfaces.ServiceDependencies

// HandleWebhookEvent processes a Moyasar webhook event.
// Returns an error only for transient failures that Moyasar should redeliver;
// everything else is logged internally.
func (h *Handler) HandleWebhookEvent(ctx context.Context, event *MoyasarWebhookEvent, environmentID string, services *ServiceDependencies) error {
	h.logger.Info(ctx, "processing Moyasar webhook event",
		"event_type", event.Type,
		"event_id", event.ID,
		"environment_id", environmentID,
		"created_at", event.CreatedAt,
	)

	if event.Type == EventWebhookVerification {
		h.handleWebhookVerification(ctx, event)
		return nil
	}

	// Use the webhook payload only as a trigger — fetch the authoritative payment
	// state from Moyasar before acting so we are never misled by tampered payloads.
	paymentID := event.Data.ID
	if paymentID == "" {
		h.logger.Info(ctx, "webhook event has no payment ID, skipping", "event_id", event.ID)
		return nil
	}

	fetchedMoyasarPayment, err := h.client.GetPayment(ctx, paymentID)
	if err != nil {
		if ierr.IsNotFound(err) {
			// Payment genuinely absent in Moyasar — safe to skip.
			h.logger.Info(ctx, "payment not found in Moyasar, skipping",
				"moyasar_payment_id", paymentID,
			)
			return nil
		}
		// Transient failure (network, 5xx) — return error so Moyasar retries the webhook.
		h.logger.Error(ctx, "failed to fetch payment from Moyasar for verification",
			"moyasar_payment_id", paymentID,
			"error", err,
		)
		return err
	}
	if fetchedMoyasarPayment == nil {
		h.logger.Info(ctx, "Moyasar returned nil payment, skipping", "moyasar_payment_id", paymentID)
		return nil
	}

	payment := &moyasar.MoyasarPayment{
		ID:             fetchedMoyasarPayment.ID,
		Status:         fetchedMoyasarPayment.Status,
		Amount:         fetchedMoyasarPayment.Amount,
		Fee:            fetchedMoyasarPayment.Fee,
		Currency:       fetchedMoyasarPayment.Currency,
		RefundedAmount: fetchedMoyasarPayment.RefundedAmount,
		RefundedAt:     fetchedMoyasarPayment.RefundedAt,
		CapturedAmount: fetchedMoyasarPayment.CapturedAmount,
		CapturedAt:     fetchedMoyasarPayment.CapturedAt,
		VoidedAt:       fetchedMoyasarPayment.VoidedAt,
		Description:    fetchedMoyasarPayment.Description,
		InvoiceID:      fetchedMoyasarPayment.InvoiceID,
		CreatedAt:      fetchedMoyasarPayment.CreatedAt,
		UpdatedAt:      fetchedMoyasarPayment.UpdatedAt,
		Metadata:       fetchedMoyasarPayment.Metadata,
	}

	if fetchedMoyasarPayment.Source != nil {
		payment.Source = &moyasar.PaymentSource{
			Type:      fetchedMoyasarPayment.Source.Type,
			Company:   fetchedMoyasarPayment.Source.Company,
			Name:      fetchedMoyasarPayment.Source.Name,
			Number:    fetchedMoyasarPayment.Source.Number,
			Token:     fetchedMoyasarPayment.Source.Token,
			GatewayID: fetchedMoyasarPayment.Source.GatewayID,
			Message:   fetchedMoyasarPayment.Source.Message,
		}
	}

	switch event.Type {
	case EventPaymentPaid, EventPaymentCaptured:
		return h.handlePaymentPaid(ctx, payment, environmentID, services)
	case EventPaymentFailed:
		return h.handlePaymentFailed(ctx, payment, services)
	}

	h.logger.Info(ctx, "ignoring unhandled event type", "type", event.Type)
	return nil
}

// handleWebhookVerification posts the code back; the caller has already checked secret_token.
// Moyasar never retries this event, so a failure is only logged and the code is resent from its dashboard.
func (h *Handler) handleWebhookVerification(ctx context.Context, event *MoyasarWebhookEvent) {
	webhookID := event.Data.WebhookID
	code := event.Data.VerificationCode
	if webhookID == "" || code == "" {
		h.logger.Info(ctx, "webhook_verification event missing webhook_id or verification_code, skipping",
			"event_id", event.ID,
		)
		return
	}

	if _, err := h.client.VerifyWebhook(ctx, webhookID, code); err != nil {
		h.logger.Error(ctx, "failed to verify Moyasar webhook - resend the code from the Moyasar dashboard",
			"webhook_id", webhookID,
			"event_id", event.ID,
			"reason", errors.FlattenHints(err),
			"error", err,
		)
		return
	}

	h.logger.Info(ctx, "Moyasar webhook verified",
		"webhook_id", webhookID,
		"event_id", event.ID,
	)
}

// handlePaymentPaid dispatches payment_paid / payment_captured events.
//
// Priority:
//  1. flexprice_payment_id in metadata → lifecycle-managed payment (CUSTOMER or INVOICE autopay)
//  2. invoice_id in payment body      → Moyasar hosted invoice, opened by a checkout session or by invoice sync
func (h *Handler) handlePaymentPaid(ctx context.Context, payment *moyasar.MoyasarPayment, environmentID string, services *ServiceDependencies) error {
	h.logger.Info(ctx, "received payment_paid webhook",
		"moyasar_payment_id", payment.ID,
		"amount", payment.Amount,
		"currency", payment.Currency,
		"status", payment.Status,
		"environment_id", environmentID,
	)

	// Path 1: lifecycle-managed payment — flexprice_payment_id is the anchor
	if payment.Metadata != nil {
		if flexpricePaymentID := payment.Metadata["flexprice_payment_id"]; flexpricePaymentID != "" {
			return h.handlePaymentLifecycle(ctx, payment, flexpricePaymentID, services)
		}
	}

	// Path 2: Moyasar hosted invoice. Our mapping records what opened it.
	if payment.InvoiceID != "" {
		checkoutPaymentID, err := h.findCheckoutPaymentID(ctx, payment.InvoiceID)
		if err != nil {
			return err
		}
		if checkoutPaymentID != "" {
			return h.handleCheckoutPayment(ctx, payment, checkoutPaymentID, services)
		}
		return h.handleInvoicePayment(ctx, payment, services)
	}

	h.logger.Info(ctx, "webhook payment has no known anchor, skipping",
		"moyasar_payment_id", payment.ID)
	return nil
}

// handlePaymentLifecycle handles payments that Flexprice initiated (CUSTOMER tokenization or INVOICE autopay).
// The flexprice_payment_id in metadata is the cross-system anchor.
func (h *Handler) handlePaymentLifecycle(ctx context.Context, payment *moyasar.MoyasarPayment, flexpricePaymentID string, services *ServiceDependencies) error {
	h.logger.Info(ctx, "handling lifecycle-managed payment",
		"flexprice_payment_id", flexpricePaymentID,
		"moyasar_payment_id", payment.ID,
	)

	flexpricePayment, err := services.PaymentService.GetPayment(ctx, dto.GetPaymentRequest{ID: flexpricePaymentID, SkipGatewaySync: true})
	if err != nil {
		h.logger.Error(ctx, "failed to fetch flexprice payment",
			"flexprice_payment_id", flexpricePaymentID,
			"error", err,
		)
		if ierr.IsNotFound(err) {
			return nil
		}
		return err
	}

	if !types.GatewayAmountMatches(int64(payment.Amount), payment.Currency, flexpricePayment.Amount, flexpricePayment.Currency) {
		h.logger.Error(ctx, "moyasar payment does not match flexprice payment, not recording success",
			"error", "amount or currency mismatch",
			"flexprice_payment_id", flexpricePaymentID,
			"moyasar_payment_id", payment.ID,
			"moyasar_amount", payment.Amount,
			"moyasar_currency", payment.Currency,
			"expected_amount", flexpricePayment.Amount.String(),
			"expected_currency", flexpricePayment.Currency,
		)
		h.returnMismatchedPayment(ctx, flexpricePaymentID, payment.ID)
		return nil
	}

	// A paid charge on a card-setup payment a decline marked FAILED (before this fix) is
	// recorded on a new payment keyed by the Moyasar ID; the FAILED row stays as history.
	if h.isChargeOnFailedSetup(payment, flexpricePayment) {
		replacementID, err := h.initiateReplacementSetupPayment(ctx, payment, flexpricePayment)
		if err != nil {
			return err
		}
		flexpricePayment, err = services.PaymentService.GetPayment(ctx, dto.GetPaymentRequest{ID: replacementID, SkipGatewaySync: true})
		if err != nil {
			return err
		}
		flexpricePaymentID = replacementID
	}

	if err := h.lifecycle.RecordPaymentSuccess(ctx, payments.RecordPaymentSuccessParams{
		FlexpricePaymentID: flexpricePaymentID,
		GatewayPaymentID:   payment.ID,
		SucceededAt:        clock.Now(),
	}); err != nil {
		h.logger.Error(ctx, "failed to record payment success",
			"flexprice_payment_id", flexpricePaymentID,
			"moyasar_payment_id", payment.ID,
			"error", err,
		)
		// A terminal payment cannot transition to SUCCEEDED on redelivery.
		if ierr.IsValidation(err) {
			return nil
		}
		return err
	}

	// Only the webhook that moved the payment to SUCCEEDED records the attempt.
	if flexpricePayment.PaymentStatus != types.PaymentStatusSucceeded {
		if err := h.lifecycle.RecordSucceededAttempt(ctx, payments.RecordSucceededAttemptParams{
			FlexpricePaymentID: flexpricePaymentID,
			GatewayPaymentID:   payment.ID,
		}); err != nil {
			h.logger.Error(ctx, "failed to record succeeded attempt",
				"flexprice_payment_id", flexpricePaymentID,
				"moyasar_payment_id", payment.ID,
				"error", err,
			)
		}
	}

	switch flexpricePayment.DestinationType {
	case types.PaymentDestinationTypeCustomer:
		h.activatePaymentMethod(ctx, payment, flexpricePayment.DestinationID)
		h.voidOrRefundAuthPayment(ctx, flexpricePaymentID, payment.ID)
	case types.PaymentDestinationTypeInvoice:
		// Invoice reconciliation is handled inside RecordPaymentSuccess via InvoiceService.
		// Sync the Moyasar payment status into the Flexprice invoice metadata so the UI reflects the current state.
		if syncErr := h.paymentSvc.SyncMoyasarInvoiceStatus(ctx, flexpricePayment.DestinationID, payment.Status, services.InvoiceService); syncErr != nil {
			h.logger.Error(ctx, "failed to sync Moyasar invoice status to invoice metadata",
				"flexprice_invoice_id", flexpricePayment.DestinationID,
				"moyasar_payment_id", payment.ID,
				"error", syncErr,
			)
		}
	default:
		h.logger.Info(ctx, "unhandled destination type in lifecycle payment",
			"destination_type", flexpricePayment.DestinationType,
			"flexprice_payment_id", flexpricePaymentID,
		)
	}

	return nil
}

// isChargeOnFailedSetup reports whether a successful Moyasar charge resolved to a
// card-setup payment that an earlier decline already marked FAILED.
func (h *Handler) isChargeOnFailedSetup(payment *moyasar.MoyasarPayment, flexpricePayment *dto.PaymentResponse) bool {
	if flexpricePayment.DestinationType != types.PaymentDestinationTypeCustomer ||
		flexpricePayment.PaymentStatus != types.PaymentStatusFailed {
		return false
	}
	return payment.Status == string(moyasar.MoyasarPaymentStatusPaid) ||
		payment.Status == string(moyasar.MoyasarPaymentStatusCaptured)
}

// initiateReplacementSetupPayment creates the payment that records a charge which landed
// on a FAILED card-setup payment, leaving the failed row as history. It is keyed by the
// Moyasar payment ID, so a redelivered webhook resolves to the same payment.
func (h *Handler) initiateReplacementSetupPayment(ctx context.Context, payment *moyasar.MoyasarPayment, failedPayment *dto.PaymentResponse) (string, error) {
	replacementID, err := h.lifecycle.InitiatePayment(ctx, payments.InitiatePaymentParams{
		DestinationType:   types.PaymentDestinationTypeCustomer,
		DestinationID:     failedPayment.DestinationID,
		PaymentMethodType: types.PaymentMethodTypeCard,
		Gateway:           string(types.PaymentGatewayTypeMoyasar),
		Amount:            failedPayment.Amount,
		Currency:          failedPayment.Currency,
		IdempotencyKey:    payment.ID,
	})
	if err != nil {
		h.logger.Error(ctx, "failed to create replacement payment for charge on failed setup payment",
			"failed_flexprice_payment_id", failedPayment.ID,
			"moyasar_payment_id", payment.ID,
			"error", err,
		)
		return "", err
	}

	h.logger.Info(ctx, "recording charge on failed setup payment against replacement payment",
		"failed_flexprice_payment_id", failedPayment.ID,
		"flexprice_payment_id", replacementID,
		"moyasar_payment_id", payment.ID,
	)
	return replacementID, nil
}

// activatePaymentMethod saves the Moyasar token from the payment source as an ACTIVE PaymentMethod.
// Idempotent: skips if a method with the same token already exists for the customer.
func (h *Handler) activatePaymentMethod(ctx context.Context, payment *moyasar.MoyasarPayment, customerID string) {
	if payment.Source == nil || payment.Source.Token == "" {
		h.logger.Error(ctx, "no token in payment source, cannot activate payment method",
			"moyasar_payment_id", payment.ID,
			"customer_id", customerID,
			"error", "missing token in payment source",
		)
		return
	}

	token := payment.Source.Token

	// Idempotency: skip if this exact token is already saved for this customer
	count, err := h.paymentMethodRepo.Count(ctx, &types.PaymentMethodFilter{
		GatewayMethodID: &token,
		CustomerID:      &customerID,
	})
	if err != nil {
		h.logger.Error(ctx, "failed to check existing payment methods",
			"customer_id", customerID,
			"error", err,
		)
		return
	}
	if count > 0 {
		h.logger.Info(ctx, "payment method already exists for token, skipping",
			"customer_id", customerID,
		)
		return
	}

	paymentMethod := &paymentmethod.PaymentMethod{
		ID:                  types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PAYMENT_METHOD),
		CustomerID:          customerID,
		Type:                types.PaymentMethodTypeCard,
		Gateway:             types.PaymentGatewayTypeMoyasar,
		GatewayMethodID:     token,
		PaymentMethodStatus: types.PaymentMethodStatusActive,
		IsDefault:           false,
		MethodDetails: map[string]interface{}{
			"company": payment.Source.Company,
			"name":    payment.Source.Name,
			"number":  payment.Source.Number,
		},
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}

	if err := h.paymentMethodRepo.Create(ctx, paymentMethod); err != nil {
		h.logger.Error(ctx, "failed to create payment method",
			"customer_id", customerID,
			"error", err,
		)
		return
	}

	h.logger.Info(ctx, "payment method activated",
		"customer_id", customerID,
		"payment_method_id", paymentMethod.ID,
	)
}

// VoidOrRefund voids a Moyasar payment, falling back to a full refund.
func (h *Handler) VoidOrRefund(ctx context.Context, gatewayPaymentID string) (voided bool, err error) {
	_, voidErr := h.client.VoidPayment(ctx, gatewayPaymentID)
	if voidErr == nil {
		return true, nil
	}
	h.logger.Info(ctx, "void attempt failed, falling back to refund",
		"gateway_payment_id", gatewayPaymentID,
		"error", voidErr,
	)

	if _, err := h.client.RefundPayment(ctx, gatewayPaymentID, 0); err != nil {
		return false, err
	}
	return false, nil
}

// returnMismatchedPayment gives back a payment Flexprice did not accept, leaving the Flexprice payment untouched.
func (h *Handler) returnMismatchedPayment(ctx context.Context, flexpricePaymentID string, gatewayPaymentID string) {
	voided, err := h.VoidOrRefund(ctx, gatewayPaymentID)
	if err != nil {
		h.logger.Error(ctx, "void and refund both failed for mismatched moyasar payment",
			"flexprice_payment_id", flexpricePaymentID,
			"gateway_payment_id", gatewayPaymentID,
			"error", err,
		)
		return
	}
	h.logger.Info(ctx, "mismatched moyasar payment returned",
		"flexprice_payment_id", flexpricePaymentID,
		"gateway_payment_id", gatewayPaymentID,
		"voided", voided,
	)
}

// voidOrRefundAuthPayment voids or refunds an AUTH payment and records it on the Flexprice payment.
// Errors are logged but not returned so the webhook always returns 200.
func (h *Handler) voidOrRefundAuthPayment(ctx context.Context, flexpricePaymentID string, gatewayPaymentID string) {
	h.logger.Info(ctx, "attempting to void AUTH payment",
		"flexprice_payment_id", flexpricePaymentID,
		"gateway_payment_id", gatewayPaymentID,
	)

	voided, err := h.VoidOrRefund(ctx, gatewayPaymentID)
	if err != nil {
		h.logger.Error(ctx, "void and refund both failed for AUTH payment",
			"flexprice_payment_id", flexpricePaymentID,
			"gateway_payment_id", gatewayPaymentID,
			"error", err,
		)
		return
	}

	if voided {
		if lifecycleErr := h.lifecycle.RecordPaymentVoided(ctx, payments.RecordPaymentVoidedParams{
			FlexpricePaymentID: flexpricePaymentID,
			GatewayPaymentID:   gatewayPaymentID,
			VoidedAt:           clock.Now(),
		}); lifecycleErr != nil {
			h.logger.Error(ctx, "failed to record payment voided",
				"flexprice_payment_id", flexpricePaymentID,
				"gateway_payment_id", gatewayPaymentID,
				"error", lifecycleErr,
			)
			return
		}
		h.logger.Info(ctx, "AUTH payment voided successfully",
			"flexprice_payment_id", flexpricePaymentID,
			"gateway_payment_id", gatewayPaymentID,
		)
		return
	}

	if lifecycleErr := h.lifecycle.RecordPaymentRefunded(ctx, payments.RecordPaymentRefundedParams{
		FlexpricePaymentID: flexpricePaymentID,
		GatewayPaymentID:   gatewayPaymentID,
		RefundedAt:         clock.Now(),
	}); lifecycleErr != nil {
		h.logger.Error(ctx, "failed to record payment refunded",
			"flexprice_payment_id", flexpricePaymentID,
			"gateway_payment_id", gatewayPaymentID,
			"error", lifecycleErr,
		)
		return
	}

	h.logger.Info(ctx, "AUTH payment refunded successfully",
		"flexprice_payment_id", flexpricePaymentID,
		"gateway_payment_id", gatewayPaymentID,
	)
}

// handleInvoicePayment handles payments made via Moyasar-hosted invoice page (external flow).
func (h *Handler) handleInvoicePayment(ctx context.Context, payment *moyasar.MoyasarPayment, services *ServiceDependencies) error {
	h.logger.Info(ctx, "processing Moyasar invoice payment",
		"moyasar_payment_id", payment.ID,
		"moyasar_invoice_id", payment.InvoiceID)

	flexpriceInvoiceID, err := h.findFlexPriceInvoiceID(ctx, payment.InvoiceID)
	if err != nil {
		return err
	}
	if flexpriceInvoiceID == "" {
		return nil
	}

	if err := h.paymentSvc.ProcessExternalMoyasarPayment(ctx, payment, flexpriceInvoiceID, services.PaymentService, services.InvoiceService); err != nil {
		h.logger.Error(ctx, "failed to process external Moyasar payment",
			"error", err,
			"flexprice_invoice_id", flexpriceInvoiceID,
			"moyasar_payment_id", payment.ID)
		return nil
	}

	h.logger.Info(ctx, "successfully processed invoice payment",
		"flexprice_invoice_id", flexpriceInvoiceID,
		"moyasar_payment_id", payment.ID)

	return nil
}

// findFlexPriceInvoiceID returns the FlexPrice invoice synced to a Moyasar invoice, or "" when none is mapped.
func (h *Handler) findFlexPriceInvoiceID(ctx context.Context, moyasarInvoiceID string) (string, error) {
	conn, err := h.client.GetConnection(ctx)
	if err != nil {
		return "", err
	}

	filter := &types.EntityIntegrationMappingFilter{
		ProviderTypes:     []string{string(types.SecretProviderMoyasar)},
		ProviderEntityIDs: []string{moyasarInvoiceID},
		EntityType:        types.IntegrationEntityTypeInvoice,
		ConnectionID:      conn.ID,
	}

	mappings, err := h.entityIntegrationMappingRepo.List(ctx, filter)
	if err != nil {
		h.logger.Error(ctx, "failed to find mapping for Moyasar invoice",
			"error", err,
			"moyasar_invoice_id", moyasarInvoiceID)
		return "", nil
	}

	if len(mappings) == 0 {
		// A mapping on another connection means this environment synced the invoice through a
		// connection that has since been removed, so the payment is not applied here.
		filter.ConnectionID = ""
		removedConnectionMappings, err := h.entityIntegrationMappingRepo.List(ctx, filter)
		if err == nil && len(removedConnectionMappings) > 0 {
			h.logger.Error(ctx, "Moyasar invoice was synced through a removed connection, payment not applied",
				"error", ierr.NewError("moyasar invoice not mapped to current connection").Mark(ierr.ErrNotFound),
				"flexprice_invoice_id", removedConnectionMappings[0].EntityID,
				"moyasar_invoice_id", moyasarInvoiceID)
			return "", nil
		}

		h.logger.Info(ctx, "no FlexPrice invoice found for Moyasar invoice, skipping",
			"moyasar_invoice_id", moyasarInvoiceID)
		return "", nil
	}

	flexpriceInvoiceID := mappings[0].EntityID
	h.logger.Info(ctx, "found FlexPrice invoice for Moyasar invoice",
		"flexprice_invoice_id", flexpriceInvoiceID,
		"moyasar_invoice_id", moyasarInvoiceID)

	return flexpriceInvoiceID, nil
}

// handleInvoicePaymentFailed records a declined payment made via Moyasar-hosted invoice page (external flow).
func (h *Handler) handleInvoicePaymentFailed(ctx context.Context, payment *moyasar.MoyasarPayment, services *ServiceDependencies) error {
	flexpriceInvoiceID, err := h.findFlexPriceInvoiceID(ctx, payment.InvoiceID)
	if err != nil {
		return err
	}
	if flexpriceInvoiceID == "" {
		return nil
	}

	exists, err := h.paymentSvc.PaymentExistsByGatewayPaymentID(ctx, payment.ID, services.PaymentService)
	if err != nil {
		return nil
	}
	if exists {
		h.logger.Info(ctx, "payment already exists for this Moyasar payment, skipping",
			"moyasar_payment_id", payment.ID,
			"flexprice_invoice_id", flexpriceInvoiceID)
		return nil
	}

	// A decline on an invoice already paid elsewhere is not a failure of the invoice.
	inv, err := services.InvoiceService.GetInvoice(ctx, flexpriceInvoiceID)
	if err != nil {
		h.logger.Error(ctx, "failed to get FlexPrice invoice for failed Moyasar payment",
			"error", err,
			"flexprice_invoice_id", flexpriceInvoiceID,
			"moyasar_payment_id", payment.ID)
		return nil
	}
	if inv.PaymentStatus == types.PaymentStatusSucceeded || inv.PaymentStatus == types.PaymentStatusOverpaid {
		h.logger.Info(ctx, "Moyasar payment failed on an invoice already paid in FlexPrice, skipping",
			"moyasar_payment_id", payment.ID,
			"flexprice_invoice_id", flexpriceInvoiceID)
		return nil
	}

	if err := h.paymentSvc.CreateExternalPaymentRecord(ctx, payment, flexpriceInvoiceID, types.PaymentStatusFailed, services.PaymentService); err != nil {
		h.logger.Error(ctx, "failed to record failed external Moyasar payment",
			"error", err,
			"flexprice_invoice_id", flexpriceInvoiceID,
			"moyasar_payment_id", payment.ID)
		return nil
	}

	h.logger.Info(ctx, "recorded failed invoice payment",
		"flexprice_invoice_id", flexpriceInvoiceID,
		"moyasar_payment_id", payment.ID)

	return nil
}

// Card setup retries share a Flexprice payment, so a decline fails only the attempt.
// Invoice declines fail the payment and leave the invoice unpaid for retry.
func (h *Handler) handlePaymentFailed(ctx context.Context, payment *moyasar.MoyasarPayment, services *ServiceDependencies) error {
	h.logger.Info(ctx, "received payment_failed webhook",
		"moyasar_payment_id", payment.ID,
		"status", payment.Status,
	)

	flexpricePaymentID := payment.Metadata["flexprice_payment_id"]
	if flexpricePaymentID == "" {
		if payment.InvoiceID != "" {
			return h.handleInvoicePaymentFailed(ctx, payment, services)
		}

		h.logger.Info(ctx, "payment_failed has no known anchor, skipping", "moyasar_payment_id", payment.ID)
		return nil
	}
	errorMessage := "payment failed"
	if payment.Source != nil && payment.Source.Message != "" {
		errorMessage = payment.Source.Message
	}

	flexpricePayment, err := services.PaymentService.GetPayment(ctx, dto.GetPaymentRequest{ID: flexpricePaymentID})
	if err != nil {
		if ierr.IsNotFound(err) {
			h.logger.Info(ctx, "payment_failed references unknown flexprice payment, skipping",
				"flexprice_payment_id", flexpricePaymentID,
				"moyasar_payment_id", payment.ID,
			)
			return nil
		}
		h.logger.Error(ctx, "failed to fetch flexprice payment for payment_failed",
			"flexprice_payment_id", flexpricePaymentID,
			"moyasar_payment_id", payment.ID,
			"error", err,
		)
		return err
	}

	if flexpricePayment.DestinationType == types.PaymentDestinationTypeCustomer {
		if err := h.lifecycle.RecordFailedAttempt(ctx, payments.RecordFailedAttemptParams{
			FlexpricePaymentID: flexpricePaymentID,
			GatewayPaymentID:   payment.ID,
			ErrorMessage:       errorMessage,
		}); err != nil {
			h.logger.Error(ctx, "failed to record failed card-setup attempt",
				"flexprice_payment_id", flexpricePaymentID,
				"moyasar_payment_id", payment.ID,
				"error", err,
			)
		}
		return nil
	}

	if err := h.lifecycle.RecordPaymentFailure(ctx, payments.RecordPaymentFailureParams{
		FlexpricePaymentID: flexpricePaymentID,
		GatewayPaymentID:   payment.ID,
		FailedAt:           clock.Now(),
		ErrorMessage:       errorMessage,
	}); err != nil {
		h.logger.Error(ctx, "failed to record payment failure",
			"flexprice_payment_id", flexpricePaymentID,
			"moyasar_payment_id", payment.ID,
			"error", err,
		)
		return nil
	}

	h.logger.Info(ctx, "payment failure recorded",
		"flexprice_payment_id", flexpricePaymentID,
		"moyasar_payment_id", payment.ID,
	)
	return nil
}

// findCheckoutPaymentID returns the Flexprice payment a checkout opened this Moyasar invoice for, or "" when no checkout did.
func (h *Handler) findCheckoutPaymentID(ctx context.Context, moyasarInvoiceID string) (string, error) {
	conn, err := h.client.GetConnection(ctx)
	if err != nil {
		return "", err
	}

	mappings, err := h.entityIntegrationMappingRepo.List(ctx, &types.EntityIntegrationMappingFilter{
		ProviderTypes:     []string{string(types.CheckoutPaymentProviderMoyasar)},
		ProviderEntityIDs: []string{moyasarInvoiceID},
		EntityType:        types.IntegrationEntityTypePayment,
		ConnectionID:      conn.ID,
	})
	if err != nil {
		h.logger.Error(ctx, "failed to find checkout mapping for Moyasar invoice",
			"error", err,
			"moyasar_invoice_id", moyasarInvoiceID)
		return "", err
	}
	if len(mappings) == 0 {
		return "", nil
	}
	return mappings[0].EntityID, nil
}

// handleCheckoutPayment completes the pending checkout session the payment belongs to, and returns a payment
// that lands on an expired or failed one.
func (h *Handler) handleCheckoutPayment(
	ctx context.Context,
	payment *moyasar.MoyasarPayment,
	flexpricePaymentID string,
	services *ServiceDependencies,
) error {
	session, err := services.CheckoutSessionService.GetByPaymentID(ctx, flexpricePaymentID)
	if err != nil {
		h.logger.Error(ctx, "failed to look up checkout session for payment",
			"error", err,
			"flexprice_payment_id", flexpricePaymentID,
			"moyasar_payment_id", payment.ID)
		return err
	}
	if session == nil {
		h.logger.Info(ctx, "no checkout session found for Moyasar checkout invoice, skipping",
			"flexprice_payment_id", flexpricePaymentID,
			"moyasar_invoice_id", payment.InvoiceID)
		return nil
	}

	if session.CheckoutStatus == types.CheckoutStatusInitiated || session.CheckoutStatus == types.CheckoutStatusPending {
		err := services.CheckoutSessionService.CompleteCheckoutSession(ctx, session.ID, &types.CheckoutProviderResult{
			ProviderPaymentIntentID: payment.ID,
			ProviderMetadata: map[string]string{
				"moyasar_payment_id": payment.ID,
			},
		})
		if err == nil {
			h.logger.Info(ctx, "completed checkout session from moyasar webhook",
				"session_id", session.ID,
				"flexprice_payment_id", flexpricePaymentID,
				"moyasar_payment_id", payment.ID)
			return nil
		}
		if !ierr.IsAlreadyExists(err) {
			h.logger.Error(ctx, "failed to complete checkout session",
				"error", err,
				"session_id", session.ID,
				"flexprice_payment_id", flexpricePaymentID,
				"moyasar_payment_id", payment.ID)
			// The session is still pending, so fail the webhook and leave it for redelivery or the poll.
			return err
		}
		// The session already ended: completed by the poll, or past expiry, which makes this payment late.
		if session, err = services.CheckoutSessionService.Get(types.WithForceWriter(ctx), session.ID); err != nil {
			return err
		}
	}

	switch session.CheckoutStatus {
	case types.CheckoutStatusExpired, types.CheckoutStatusFailed:
		// A redelivery after the return went through: a second void or refund would only fail.
		// Moyasar also reports a partial refund as "refunded", so the amount decides.
		fullyRefunded := payment.Status == string(moyasar.MoyasarPaymentStatusRefunded) && payment.RefundedAmount >= payment.Amount
		if payment.Status == string(moyasar.MoyasarPaymentStatusVoided) || fullyRefunded {
			h.logger.Info(ctx, "late Moyasar checkout payment already returned",
				"session_id", session.ID,
				"moyasar_payment_id", payment.ID)
			return nil
		}
		voided, err := h.VoidOrRefund(ctx, payment.ID)
		if err != nil {
			h.logger.Error(ctx, "failed to return late Moyasar checkout payment, manual reconciliation required",
				"error", err,
				"session_id", session.ID,
				"flexprice_payment_id", flexpricePaymentID,
				"moyasar_payment_id", payment.ID)
			return err
		}
		h.logger.Info(ctx, "late Moyasar checkout payment returned",
			"session_id", session.ID,
			"flexprice_payment_id", flexpricePaymentID,
			"moyasar_payment_id", payment.ID,
			"voided", voided)
	default:
		h.logger.Info(ctx, "checkout session in non-actionable status, ignoring webhook",
			"session_id", session.ID,
			"session_status", session.CheckoutStatus,
			"flexprice_payment_id", flexpricePaymentID,
			"moyasar_payment_id", payment.ID)
	}
	return nil
}
