package payments

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/shopspring/decimal"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/api/dto"
	apidto "github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/domain/payment"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
)

// PaymentLifecycle maintains cross-system traceability for Flexprice-initiated payments.
// It creates an internal payment record before any gateway call, threads its ID through
// the gateway's metadata, and records the outcome when the webhook resolves it back.
type PaymentLifecycle struct {
	paymentService interfaces.PaymentService
	invoiceService interfaces.InvoiceService
	logger         *logger.Logger
}

// NewPaymentLifecycle returns a PaymentLifecycle wired with the given payment and invoice services.
func NewPaymentLifecycle(
	paymentService interfaces.PaymentService,
	invoiceService interfaces.InvoiceService,
	logger *logger.Logger,
) *PaymentLifecycle {
	return &PaymentLifecycle{
		paymentService: paymentService,
		invoiceService: invoiceService,
		logger:         logger,
	}
}

// InitiatePayment creates a payment record in INITIATED state and returns its ID.
// The caller must pass this ID as `flexprice_payment_id` in the gateway's
// metadata so that the webhook can resolve it back.
//
// Idempotent: if a payment with the given IdempotencyKey already exists,
// the existing ID is returned without creating a duplicate.
func (l *PaymentLifecycle) InitiatePayment(ctx context.Context, params InitiatePaymentParams) (string, error) {
	l.logger.Info(ctx, "initiating payment",
		"destination_type", params.DestinationType,
		"destination_id", params.DestinationID,
		"gateway", params.Gateway,
		"amount", params.Amount.String(),
		"currency", params.Currency,
	)

	if err := l.validateInitiateParams(params); err != nil {
		return "", err
	}

	gatewayType := types.PaymentGatewayType(params.Gateway)
	req := &apidto.CreatePaymentRequest{
		IdempotencyKey:    params.IdempotencyKey,
		DestinationType:   params.DestinationType,
		DestinationID:     params.DestinationID,
		PaymentMethodType: params.PaymentMethodType,
		PaymentGateway:    &gatewayType,
		Amount:            params.Amount,
		Currency:          strings.ToUpper(params.Currency),
		ProcessPayment:    false,
	}

	payment, err := l.paymentService.CreatePayment(ctx, req)
	if err != nil {
		l.logger.Error(ctx, "failed to create payment record",
			"destination_type", params.DestinationType,
			"destination_id", params.DestinationID,
			"gateway", params.Gateway,
			"error", err,
		)
		return "", ierr.WithError(err).
			WithHint("Failed to initiate payment").
			WithReportableDetails(map[string]any{
				"destination_type": params.DestinationType,
				"destination_id":   params.DestinationID,
				"gateway":          params.Gateway,
			}).
			Mark(ierr.ErrSystem)
	}

	l.logger.Info(ctx, "payment initiated",
		"flexprice_payment_id", payment.ID,
		"destination_type", params.DestinationType,
		"destination_id", params.DestinationID,
		"gateway", params.Gateway,
		"status", payment.PaymentStatus,
	)

	return payment.ID, nil
}

// ConfirmGatewayPayment transitions the payment from INITIATED to PENDING.
// Call this immediately after the gateway accepts the charge request and
// returns a gateway_payment_id. This proves the charge is in-flight.
func (l *PaymentLifecycle) ConfirmGatewayPayment(ctx context.Context, flexpricePaymentID, gatewayPaymentID string) error {
	l.logger.Info(ctx, "confirming gateway payment",
		"flexprice_payment_id", flexpricePaymentID,
		"gateway_payment_id", gatewayPaymentID,
	)

	if flexpricePaymentID == "" {
		return ierr.NewError("flexprice_payment_id is required").Mark(ierr.ErrValidation)
	}
	if gatewayPaymentID == "" {
		return ierr.NewError("gateway_payment_id is required").Mark(ierr.ErrValidation)
	}

	existing, err := l.paymentService.GetPayment(ctx, dto.GetPaymentRequest{ID: flexpricePaymentID})
	if err != nil {
		return ierr.WithError(err).
			WithHint("Payment not found").
			Mark(ierr.ErrNotFound)
	}
	if existing.PaymentStatus != types.PaymentStatusInitiated {
		return ierr.NewError("payment is not in INITIATED state").
			WithHint("ConfirmGatewayPayment requires an INITIATED payment").
			WithReportableDetails(map[string]any{
				"flexprice_payment_id": flexpricePaymentID,
				"current_status":       existing.PaymentStatus,
			}).
			Mark(ierr.ErrInvalidOperation)
	}

	updateReq := apidto.UpdatePaymentRequest{
		PaymentStatus:    lo.ToPtr(string(types.PaymentStatusPending)),
		GatewayPaymentID: lo.ToPtr(gatewayPaymentID),
	}

	_, err = l.paymentService.UpdatePayment(ctx, flexpricePaymentID, updateReq)
	if err != nil {
		l.logger.Error(ctx, "failed to confirm gateway payment",
			"flexprice_payment_id", flexpricePaymentID,
			"gateway_payment_id", gatewayPaymentID,
			"error", err,
		)
		return ierr.WithError(err).
			WithHint("Failed to confirm gateway payment").
			WithReportableDetails(map[string]any{
				"flexprice_payment_id": flexpricePaymentID,
				"gateway_payment_id":   gatewayPaymentID,
			}).
			Mark(ierr.ErrSystem)
	}

	l.logger.Info(ctx, "gateway payment confirmed, status now PENDING",
		"flexprice_payment_id", flexpricePaymentID,
		"gateway_payment_id", gatewayPaymentID,
	)

	return nil
}

// RecordPaymentSuccess transitions the payment to SUCCEEDED and, for INVOICE
// destination payments, reconciles the invoice. Called from the webhook handler.
//
// Idempotent: if the payment is already SUCCEEDED, logs and returns nil.
func (l *PaymentLifecycle) RecordPaymentSuccess(ctx context.Context, params RecordPaymentSuccessParams) error {
	l.logger.Info(ctx, "recording payment success",
		"flexprice_payment_id", params.FlexpricePaymentID,
		"gateway_payment_id", params.GatewayPaymentID,
		"succeeded_at", params.SucceededAt,
	)

	if params.FlexpricePaymentID == "" {
		return ierr.NewError("flexprice_payment_id is required").Mark(ierr.ErrValidation)
	}

	existing, err := l.paymentService.GetPayment(ctx, dto.GetPaymentRequest{ID: params.FlexpricePaymentID})
	if err != nil {
		l.logger.Error(ctx, "failed to get payment for success recording",
			"flexprice_payment_id", params.FlexpricePaymentID,
			"error", err,
		)
		return ierr.WithError(err).
			WithHint("Failed to retrieve payment").
			WithReportableDetails(map[string]any{
				"flexprice_payment_id": params.FlexpricePaymentID,
			}).
			Mark(ierr.ErrSystem)
	}

	if existing.PaymentStatus == types.PaymentStatusSucceeded {
		l.logger.Info(ctx, "payment already succeeded, skipping",
			"flexprice_payment_id", params.FlexpricePaymentID,
			"gateway_payment_id", params.GatewayPaymentID,
		)
		return nil
	}
	if existing.PaymentStatus.IsTerminal() {
		return ierr.NewError("payment is in a terminal state").
			WithHint("Cannot transition to succeeded from current state").
			WithReportableDetails(map[string]any{
				"flexprice_payment_id": params.FlexpricePaymentID,
				"current_status":       existing.PaymentStatus,
				"destination_type":     existing.DestinationType,
			}).
			Mark(ierr.ErrValidation)
	}

	succeededAt := params.SucceededAt
	if succeededAt.IsZero() {
		succeededAt = clock.Now()
	}

	creditedAmount := existing.Amount
	if params.CollectedAmount != nil && params.CollectedAmount.LessThan(existing.Amount) {
		creditedAmount = *params.CollectedAmount
	}

	updateReq := apidto.UpdatePaymentRequest{
		PaymentStatus:    lo.ToPtr(string(types.PaymentStatusSucceeded)),
		GatewayPaymentID: lo.ToPtr(params.GatewayPaymentID),
		SucceededAt:      lo.ToPtr(succeededAt),
	}
	if !creditedAmount.Equal(existing.Amount) {
		updateReq.Amount = &creditedAmount
	}

	_, err = l.paymentService.UpdatePayment(ctx, params.FlexpricePaymentID, updateReq)
	if err != nil {
		l.logger.Error(ctx, "failed to update payment to succeeded",
			"flexprice_payment_id", params.FlexpricePaymentID,
			"gateway_payment_id", params.GatewayPaymentID,
			"error", err,
		)
		return ierr.WithError(err).
			WithHint("Failed to record payment success").
			WithReportableDetails(map[string]any{
				"flexprice_payment_id": params.FlexpricePaymentID,
				"gateway_payment_id":   params.GatewayPaymentID,
			}).
			Mark(ierr.ErrSystem)
	}

	l.logger.Info(ctx, "payment marked as succeeded",
		"flexprice_payment_id", params.FlexpricePaymentID,
		"gateway_payment_id", params.GatewayPaymentID,
		"destination_type", existing.DestinationType,
		"destination_id", existing.DestinationID,
	)

	// For INVOICE destination, reconcile invoice payment status.
	if existing.DestinationType == types.PaymentDestinationTypeInvoice {
		invoiceID := existing.DestinationID
		l.logger.Info(ctx, "reconciling invoice after payment success",
			"flexprice_payment_id", params.FlexpricePaymentID,
			"invoice_id", invoiceID,
			"amount", creditedAmount.String(),
		)

		invoicePaymentStatus, err := l.invoicePaymentStatusAfterCredit(ctx, invoiceID, existing.Amount, creditedAmount)
		if err != nil {
			return err
		}

		if err := l.invoiceService.ReconcilePaymentStatus(ctx, dto.ReconcilePaymentStatusRequest{InvoiceID: invoiceID, PaymentStatus: invoicePaymentStatus, Amount: &creditedAmount}); err != nil {
			l.logger.Error(ctx, "failed to reconcile invoice after payment success",
				"flexprice_payment_id", params.FlexpricePaymentID,
				"invoice_id", invoiceID,
				"amount", creditedAmount.String(),
				"error", err,
			)
			return ierr.WithError(err).
				WithHint("Payment succeeded but invoice reconciliation failed").
				WithReportableDetails(map[string]any{
					"flexprice_payment_id": params.FlexpricePaymentID,
					"invoice_id":           invoiceID,
				}).
				Mark(ierr.ErrSystem)
		}

		l.logger.Info(ctx, "invoice reconciled after payment success",
			"flexprice_payment_id", params.FlexpricePaymentID,
			"invoice_id", invoiceID,
		)
	}

	return nil
}

// RecordSucceededAttempt records the charge attempt that settled the payment. It only
// appends the attempt; moving the parent to SUCCEEDED is RecordPaymentSuccess's job.
func (l *PaymentLifecycle) RecordSucceededAttempt(ctx context.Context, params RecordSucceededAttemptParams) error {
	if params.FlexpricePaymentID == "" {
		return ierr.NewError("flexprice_payment_id is required").Mark(ierr.ErrValidation)
	}

	if err := l.paymentService.RecordAttempt(ctx, params.FlexpricePaymentID, apidto.RecordAttemptRequest{
		PaymentStatus:    types.PaymentStatusSucceeded,
		GatewayAttemptID: params.GatewayPaymentID,
	}); err != nil {
		l.logger.Error(ctx, "failed to record succeeded payment attempt",
			"flexprice_payment_id", params.FlexpricePaymentID,
			"gateway_payment_id", params.GatewayPaymentID,
			"error", err,
		)
		return ierr.WithError(err).
			WithHint("Failed to record succeeded payment attempt").
			WithReportableDetails(map[string]any{
				"flexprice_payment_id": params.FlexpricePaymentID,
			}).
			Mark(ierr.ErrSystem)
	}

	return nil
}

func (l *PaymentLifecycle) RecordFailedAttempt(ctx context.Context, params RecordFailedAttemptParams) error {
	if params.FlexpricePaymentID == "" {
		return ierr.NewError("flexprice_payment_id is required").Mark(ierr.ErrValidation)
	}

	if err := l.paymentService.RecordAttempt(ctx, params.FlexpricePaymentID, apidto.RecordAttemptRequest{
		PaymentStatus:    types.PaymentStatusFailed,
		ErrorMessage:     params.ErrorMessage,
		GatewayAttemptID: params.GatewayPaymentID,
		Metadata:         params.Metadata,
		Details:          params.Details,
	}); err != nil {
		l.logger.Error(ctx, "failed to record failed payment attempt",
			"flexprice_payment_id", params.FlexpricePaymentID,
			"gateway_payment_id", params.GatewayPaymentID,
			"error", err,
		)
		return ierr.WithError(err).
			WithHint("Failed to record failed payment attempt").
			WithReportableDetails(map[string]any{
				"flexprice_payment_id": params.FlexpricePaymentID,
			}).
			Mark(ierr.ErrSystem)
	}

	l.logger.Info(ctx, "payment attempt failed, payment left open for retry",
		"flexprice_payment_id", params.FlexpricePaymentID,
		"gateway_payment_id", params.GatewayPaymentID,
		"error_message", params.ErrorMessage,
	)

	return nil
}

// Idempotent: if the payment is already FAILED, logs and returns nil.
func (l *PaymentLifecycle) RecordPaymentFailure(ctx context.Context, params RecordPaymentFailureParams) error {
	l.logger.Info(ctx, "recording payment failure",
		"flexprice_payment_id", params.FlexpricePaymentID,
		"gateway_payment_id", params.GatewayPaymentID,
		"error_message", params.ErrorMessage,
	)

	if params.FlexpricePaymentID == "" {
		return ierr.NewError("flexprice_payment_id is required").Mark(ierr.ErrValidation)
	}

	existing, err := l.paymentService.GetPayment(ctx, dto.GetPaymentRequest{ID: params.FlexpricePaymentID})
	if err != nil {
		l.logger.Error(ctx, "failed to get payment for failure recording",
			"flexprice_payment_id", params.FlexpricePaymentID,
			"error", err,
		)
		return ierr.WithError(err).
			WithHint("Failed to retrieve payment").
			WithReportableDetails(map[string]any{
				"flexprice_payment_id": params.FlexpricePaymentID,
			}).
			Mark(ierr.ErrSystem)
	}

	if existing.PaymentStatus == types.PaymentStatusFailed {
		l.logger.Info(ctx, "payment already failed, skipping",
			"flexprice_payment_id", params.FlexpricePaymentID,
			"gateway_payment_id", params.GatewayPaymentID,
		)
		return nil
	}
	if existing.PaymentStatus.IsTerminal() {
		return ierr.NewError("payment is in a terminal state").
			WithHint("Cannot transition to failed from current state").
			WithReportableDetails(map[string]any{
				"flexprice_payment_id": params.FlexpricePaymentID,
				"current_status":       existing.PaymentStatus,
				"destination_type":     existing.DestinationType,
			}).
			Mark(ierr.ErrValidation)
	}

	failedAt := params.FailedAt
	if failedAt.IsZero() {
		failedAt = clock.Now()
	}
	updateReq := apidto.UpdatePaymentRequest{
		PaymentStatus: lo.ToPtr(string(types.PaymentStatusFailed)),
		FailedAt:      lo.ToPtr(failedAt),
		ErrorMessage:  lo.ToPtr(params.ErrorMessage),
	}

	if params.GatewayPaymentID != "" {
		updateReq.GatewayPaymentID = lo.ToPtr(params.GatewayPaymentID)
	}

	_, err = l.paymentService.UpdatePayment(ctx, params.FlexpricePaymentID, updateReq)
	if err != nil {
		l.logger.Error(ctx, "failed to update payment to failed",
			"flexprice_payment_id", params.FlexpricePaymentID,
			"gateway_payment_id", params.GatewayPaymentID,
			"error", err,
		)
		return ierr.WithError(err).
			WithHint("Failed to record payment failure").
			WithReportableDetails(map[string]any{
				"flexprice_payment_id": params.FlexpricePaymentID,
				"gateway_payment_id":   params.GatewayPaymentID,
			}).
			Mark(ierr.ErrSystem)
	}

	l.logger.Info(ctx, "payment failed",
		"flexprice_payment_id", params.FlexpricePaymentID,
		"gateway_payment_id", params.GatewayPaymentID,
		"destination_type", existing.DestinationType,
		"destination_id", existing.DestinationID,
		"amount", existing.Amount.String(),
		"currency", existing.Currency,
		"error_message", params.ErrorMessage,
	)

	return nil
}

// RecordPaymentVoided transitions a SUCCEEDED payment to VOIDED — the charge
// was reversed at the gateway after the token was saved.
//
// Idempotent: if the payment is already VOIDED, logs and returns nil.
func (l *PaymentLifecycle) RecordPaymentVoided(ctx context.Context, params RecordPaymentVoidedParams) error {
	l.logger.Info(ctx, "recording payment voided",
		"flexprice_payment_id", params.FlexpricePaymentID,
		"gateway_payment_id", params.GatewayPaymentID,
	)

	if params.FlexpricePaymentID == "" {
		return ierr.NewError("flexprice_payment_id is required").Mark(ierr.ErrValidation)
	}

	existing, err := l.paymentService.GetPayment(ctx, dto.GetPaymentRequest{ID: params.FlexpricePaymentID})
	if err != nil {
		l.logger.Error(ctx, "failed to get payment for void recording",
			"flexprice_payment_id", params.FlexpricePaymentID,
			"error", err,
		)
		return ierr.WithError(err).
			WithHint("Failed to retrieve payment").
			WithReportableDetails(map[string]any{
				"flexprice_payment_id": params.FlexpricePaymentID,
			}).
			Mark(ierr.ErrSystem)
	}

	if existing.PaymentStatus == types.PaymentStatusVoided {
		l.logger.Info(ctx, "payment already voided, skipping",
			"flexprice_payment_id", params.FlexpricePaymentID,
		)
		return nil
	}
	if existing.PaymentStatus != types.PaymentStatusSucceeded {
		return ierr.NewError("payment must be in SUCCEEDED state to be voided").
			WithHint("Only a succeeded AUTH payment can be voided").
			WithReportableDetails(map[string]any{
				"flexprice_payment_id": params.FlexpricePaymentID,
				"current_status":       existing.PaymentStatus,
			}).
			Mark(ierr.ErrValidation)
	}

	voidedAt := params.VoidedAt
	if voidedAt.IsZero() {
		voidedAt = clock.Now()
	}
	updateReq := apidto.UpdatePaymentRequest{
		PaymentStatus:    lo.ToPtr(string(types.PaymentStatusVoided)),
		GatewayPaymentID: lo.ToPtr(params.GatewayPaymentID),
		VoidedAt:         lo.ToPtr(voidedAt),
	}

	_, err = l.paymentService.UpdatePayment(ctx, params.FlexpricePaymentID, updateReq)
	if err != nil {
		l.logger.Error(ctx, "failed to update payment to voided",
			"flexprice_payment_id", params.FlexpricePaymentID,
			"gateway_payment_id", params.GatewayPaymentID,
			"error", err,
		)
		return ierr.WithError(err).
			WithHint("Failed to record payment void").
			WithReportableDetails(map[string]any{
				"flexprice_payment_id": params.FlexpricePaymentID,
				"gateway_payment_id":   params.GatewayPaymentID,
			}).
			Mark(ierr.ErrSystem)
	}

	l.logger.Info(ctx, "payment voided",
		"flexprice_payment_id", params.FlexpricePaymentID,
		"gateway_payment_id", params.GatewayPaymentID,
		"destination_type", existing.DestinationType,
		"destination_id", existing.DestinationID,
	)

	return nil
}

// RecordPaymentRefunded transitions a SUCCEEDED payment to REFUNDED — the charge
// was refunded at the gateway after the token was saved.
//
// Idempotent: if the payment is already REFUNDED, logs and returns nil.
func (l *PaymentLifecycle) RecordPaymentRefunded(ctx context.Context, params RecordPaymentRefundedParams) error {
	l.logger.Info(ctx, "recording payment refunded",
		"flexprice_payment_id", params.FlexpricePaymentID,
		"gateway_payment_id", params.GatewayPaymentID,
		"refunded_at", params.RefundedAt,
	)

	if params.FlexpricePaymentID == "" {
		return ierr.NewError("flexprice_payment_id is required").Mark(ierr.ErrValidation)
	}

	existing, err := l.paymentService.GetPayment(ctx, dto.GetPaymentRequest{ID: params.FlexpricePaymentID})
	if err != nil {
		l.logger.Error(ctx, "failed to get payment for refund recording",
			"flexprice_payment_id", params.FlexpricePaymentID,
			"error", err,
		)
		return ierr.WithError(err).
			WithHint("Failed to retrieve payment").
			WithReportableDetails(map[string]any{
				"flexprice_payment_id": params.FlexpricePaymentID,
			}).
			Mark(ierr.ErrSystem)
	}

	if existing.PaymentStatus == types.PaymentStatusRefunded {
		l.logger.Info(ctx, "payment already refunded, skipping",
			"flexprice_payment_id", params.FlexpricePaymentID,
		)
		return nil
	}
	if existing.PaymentStatus != types.PaymentStatusSucceeded {
		return ierr.NewError("payment must be in SUCCEEDED state to be refunded").
			WithHint("Only a succeeded AUTH payment can be refunded").
			WithReportableDetails(map[string]any{
				"flexprice_payment_id": params.FlexpricePaymentID,
				"current_status":       existing.PaymentStatus,
			}).
			Mark(ierr.ErrValidation)
	}

	refundedAt := params.RefundedAt
	if refundedAt.IsZero() {
		refundedAt = clock.Now()
	}

	updateReq := apidto.UpdatePaymentRequest{
		PaymentStatus:    lo.ToPtr(string(types.PaymentStatusRefunded)),
		GatewayPaymentID: lo.ToPtr(params.GatewayPaymentID),
		RefundedAt:       lo.ToPtr(refundedAt),
	}

	_, err = l.paymentService.UpdatePayment(ctx, params.FlexpricePaymentID, updateReq)
	if err != nil {
		l.logger.Error(ctx, "failed to update payment to refunded",
			"flexprice_payment_id", params.FlexpricePaymentID,
			"gateway_payment_id", params.GatewayPaymentID,
			"error", err,
		)
		return ierr.WithError(err).
			WithHint("Failed to record payment refund").
			WithReportableDetails(map[string]any{
				"flexprice_payment_id": params.FlexpricePaymentID,
				"gateway_payment_id":   params.GatewayPaymentID,
			}).
			Mark(ierr.ErrSystem)
	}

	l.logger.Info(ctx, "payment refunded",
		"flexprice_payment_id", params.FlexpricePaymentID,
		"gateway_payment_id", params.GatewayPaymentID,
		"destination_type", existing.DestinationType,
		"destination_id", existing.DestinationID,
		"amount", existing.Amount.String(),
		"refunded_at", refundedAt,
	)

	return nil
}

// validateInitiateParams checks all required fields before creating a payment record.
func (l *PaymentLifecycle) validateInitiateParams(params InitiatePaymentParams) error {
	if err := params.DestinationType.Validate(); err != nil {
		return ierr.NewError("invalid destination_type").Mark(ierr.ErrValidation)
	}
	if params.DestinationID == "" {
		return ierr.NewError("destination_id is required").Mark(ierr.ErrValidation)
	}
	if params.Gateway == "" {
		return ierr.NewError("gateway is required").Mark(ierr.ErrValidation)
	}
	if params.Amount.IsZero() || params.Amount.IsNegative() {
		return ierr.NewError("amount must be positive").Mark(ierr.ErrValidation)
	}
	if params.Currency == "" {
		return ierr.NewError("currency is required").Mark(ierr.ErrValidation)
	}
	return nil
}

const invoiceChargeLockTTL = 15 * time.Minute

// LockInvoiceCharge takes the per-invoice charge lock and returns an ErrAlreadyExists error
// when a charge other than paymentID is in flight. Hold it until the charge is submitted.
func LockInvoiceCharge(ctx context.Context, locker cache.Locker, paymentRepo payment.Repository, environmentID, invoiceID, paymentID string) (cache.Lock, error) {
	key := fmt.Sprintf("razorpay:autocharge:%s:%s:%s", types.GetTenantID(ctx), environmentID, invoiceID)
	lock, err := locker.AcquireLock(ctx, key, invoiceChargeLockTTL)
	if err != nil {
		return nil, err
	}
	if !lock.AcquiredSuccessfully() {
		return nil, ErrChargeInFlight(invoiceID)
	}

	inFlight, err := ChargeInFlight(ctx, paymentRepo, invoiceID, paymentID)
	if err == nil && inFlight {
		err = ErrChargeInFlight(invoiceID)
	}
	if err != nil {
		_ = lock.Release(ctx)
		return nil, err
	}
	return lock, nil
}

// ChargeInFlight reports whether a charge other than excludeID is in flight on the invoice.
func ChargeInFlight(ctx context.Context, paymentRepo payment.Repository, invoiceID, excludeID string) (bool, error) {
	filter := types.NewNoLimitPaymentFilter()
	filter.DestinationType = lo.ToPtr(string(types.PaymentDestinationTypeInvoice))
	filter.DestinationID = lo.ToPtr(invoiceID)
	filter.PaymentStatuses = []types.PaymentStatus{types.PaymentStatusPending, types.PaymentStatusProcessing}
	pymnts, err := paymentRepo.List(ctx, filter)
	if err != nil {
		return false, err
	}

	return lo.ContainsBy(pymnts, func(p *payment.Payment) bool {
		return p.ID != excludeID && p.IsChargeInFlight()
	}), nil
}

// ErrChargeInFlight refuses an action on an invoice while a charge on it may still settle.
func ErrChargeInFlight(invoiceID string) error {
	return ierr.NewError("a charge is already in progress for this invoice").
		WithHint("A charge for this invoice is in progress. Wait for it to settle (up to 2 working days) and try again.").
		WithReportableDetails(map[string]interface{}{"invoice_id": invoiceID}).
		Mark(ierr.ErrAlreadyExists)
}

// invoicePaymentStatusAfterCredit keeps the invoice open when a short capture leaves part
// of its balance unpaid, so the rest can still be collected.
func (l *PaymentLifecycle) invoicePaymentStatusAfterCredit(ctx context.Context, invoiceID string, paymentAmount, creditedAmount decimal.Decimal) (types.PaymentStatus, error) {
	if !creditedAmount.LessThan(paymentAmount) {
		return types.PaymentStatusSucceeded, nil
	}

	inv, err := l.invoiceService.GetInvoiceWithoutLineItems(ctx, invoiceID)
	if err != nil {
		return "", err
	}

	if creditedAmount.LessThan(inv.AmountRemaining) {
		return types.PaymentStatusPending, nil
	}
	return types.PaymentStatusSucceeded, nil
}
