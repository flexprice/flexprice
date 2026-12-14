package payments

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/clock"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

const refundLockTTL = 15 * time.Minute

// LateRefundParams is one gateway payment that settled after its checkout session ended.
type LateRefundParams struct {
	Gateway            types.PaymentGatewayType
	FlexpricePaymentID string
	GatewayPaymentID   string

	// LockPrefix is the cache prefix that keeps concurrent deliveries from refunding twice.
	LockPrefix string
	// RefundIDKey is the payment metadata key the gateway's refund id is saved under.
	RefundIDKey string

	// Refund returns the gateway's refund id, or "" when the payment was already refunded there.
	Refund func(ctx context.Context, payment *dto.PaymentResponse) (string, error)
}

// LateRefunder refunds payments that settled after their checkout session ended.
type LateRefunder struct {
	locker cache.Locker
	logger *logger.Logger
}

// NewLateRefunder creates a LateRefunder.
func NewLateRefunder(locker cache.Locker, logger *logger.Logger) *LateRefunder {
	return &LateRefunder{locker: locker, logger: logger}
}

// Refund refunds the payment at the gateway and records the refund on the FlexPrice payment.
func (r *LateRefunder) Refund(ctx context.Context, params LateRefundParams, paymentService interfaces.PaymentService) error {
	details := map[string]interface{}{
		"gateway":            params.Gateway,
		"payment_id":         params.FlexpricePaymentID,
		"gateway_payment_id": params.GatewayPaymentID,
	}

	lockKey := cache.GenerateKey(ctx, params.LockPrefix, params.FlexpricePaymentID)
	lock, err := r.locker.AcquireLock(ctx, lockKey, refundLockTTL)
	if err != nil {
		return ierr.WithError(err).
			WithMessage("failed to acquire refund lock").
			WithReportableDetails(details).
			Mark(ierr.ErrInternal)
	}
	if !lock.AcquiredSuccessfully() {
		r.logger.Info(ctx, "refund already in progress for this payment, skipping", "payment_id", params.FlexpricePaymentID)
		return nil
	}
	defer func() {
		if releaseErr := lock.Release(ctx); releaseErr != nil {
			r.logger.Error(ctx, "failed to release refund lock", "payment_id", params.FlexpricePaymentID, "error", releaseErr)
		}
	}()

	payment, err := paymentService.GetPayment(ctx, dto.GetPaymentRequest{ID: params.FlexpricePaymentID})
	if err != nil {
		return ierr.WithError(err).
			WithMessage("failed to get payment record for refund").
			WithReportableDetails(details).
			Mark(ierr.ErrInternal)
	}
	if payment.PaymentStatus == types.PaymentStatusRefunded || payment.PaymentStatus == types.PaymentStatusPartiallyRefunded {
		r.logger.Info(ctx, "payment already refunded, skipping", "payment_id", params.FlexpricePaymentID, "status", payment.PaymentStatus)
		return nil
	}

	if err := paymentService.RecordAttempt(ctx, params.FlexpricePaymentID, dto.RecordAttemptRequest{
		PaymentStatus:    types.PaymentStatusSucceeded,
		GatewayAttemptID: params.GatewayPaymentID,
	}); err != nil {
		r.logger.Error(ctx, "failed to record late-captured payment attempt",
			"error", err,
			"gateway", params.Gateway,
			"payment_id", params.FlexpricePaymentID,
			"gateway_payment_id", params.GatewayPaymentID)
	}

	refundID, err := params.Refund(ctx, payment)
	if err != nil {
		return ierr.WithError(err).
			WithMessage("failed to refund late-captured payment at the gateway").
			WithReportableDetails(details).
			Mark(ierr.ErrInternal)
	}

	if err := r.recordRefund(ctx, params, payment, refundID, paymentService); err != nil {
		details["refund_id"] = refundID
		return ierr.WithError(err).
			WithMessage("refund confirmed at the gateway but failed to record it on the FlexPrice payment").
			WithReportableDetails(details).
			Mark(ierr.ErrInternal)
	}
	return nil
}

// recordRefund marks the payment refunded, settling it first when it is still open.
func (r *LateRefunder) recordRefund(
	ctx context.Context,
	params LateRefundParams,
	payment *dto.PaymentResponse,
	refundID string,
	paymentService interfaces.PaymentService,
) error {
	var metadata *types.Metadata
	if refundID != "" {
		metadata = lo.ToPtr(lo.Assign(payment.Metadata, types.Metadata{params.RefundIDKey: refundID}))
	}

	switch payment.PaymentStatus {
	case types.PaymentStatusFailed, types.PaymentStatusVoided:
		// These can't move again, so only the refund is recorded.
		if metadata == nil {
			return nil
		}
		_, err := paymentService.UpdatePayment(ctx, params.FlexpricePaymentID, dto.UpdatePaymentRequest{Metadata: metadata})
		return err

	case types.PaymentStatusSucceeded, types.PaymentStatusOverpaid:

	default:
		if _, err := paymentService.UpdatePayment(ctx, params.FlexpricePaymentID, dto.UpdatePaymentRequest{
			PaymentStatus:    lo.ToPtr(string(types.PaymentStatusSucceeded)),
			SucceededAt:      lo.ToPtr(clock.Now()),
			GatewayPaymentID: lo.ToPtr(params.GatewayPaymentID),
		}); err != nil {
			return err
		}
	}

	_, err := paymentService.UpdatePayment(ctx, params.FlexpricePaymentID, dto.UpdatePaymentRequest{
		PaymentStatus:    lo.ToPtr(string(types.PaymentStatusRefunded)),
		RefundedAt:       lo.ToPtr(clock.Now()),
		GatewayPaymentID: lo.ToPtr(params.GatewayPaymentID),
		Metadata:         metadata,
	})
	return err
}
