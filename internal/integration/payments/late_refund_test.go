package payments

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type refundLock struct {
	held       bool
	acquireErr error
	releaseErr error
	locked     bool
	key        string
}

func (l *refundLock) AcquireLock(_ context.Context, key string, _ time.Duration) (cache.Lock, error) {
	l.key = key
	l.locked = l.acquireErr == nil && !l.held
	return l, l.acquireErr
}
func (l *refundLock) AcquiredSuccessfully() bool { return !l.held }
func (l *refundLock) Release(context.Context) error {
	l.locked = false
	return l.releaseErr
}

// refundPayments applies the real status transitions; updateErrAt fails that UpdatePayment call (1-based).
type refundPayments struct {
	interfaces.PaymentService
	status      types.PaymentStatus
	metadata    types.Metadata
	getErr      error
	attemptErr  error
	updateErrAt int
	updateCalls int
	attempts    []dto.RecordAttemptRequest
}

func (p *refundPayments) GetPayment(context.Context, dto.GetPaymentRequest) (*dto.PaymentResponse, error) {
	if p.getErr != nil {
		return nil, p.getErr
	}
	return &dto.PaymentResponse{ID: "pay_1", PaymentStatus: p.status, Metadata: p.metadata}, nil
}

func (p *refundPayments) RecordAttempt(_ context.Context, _ string, req dto.RecordAttemptRequest) error {
	p.attempts = append(p.attempts, req)
	return p.attemptErr
}

func (p *refundPayments) UpdatePayment(_ context.Context, _ string, req dto.UpdatePaymentRequest) (*dto.PaymentResponse, error) {
	p.updateCalls++
	if p.updateCalls == p.updateErrAt {
		return nil, errors.New("database unavailable")
	}
	if req.PaymentStatus != nil {
		target := types.PaymentStatus(*req.PaymentStatus)
		if err := p.status.ValidateTransitionTo(target); err != nil {
			return nil, err
		}
		p.status = target
	}
	if req.Metadata != nil {
		p.metadata = *req.Metadata
	}
	return &dto.PaymentResponse{ID: "pay_1", PaymentStatus: p.status}, nil
}

func TestLateRefunder_Refund(t *testing.T) {
	tests := []struct {
		name         string
		payments     refundPayments
		lock         refundLock
		refundID     string
		refundErr    error
		wantErr      bool
		wantRefunded []string
		wantAttempt  bool
		wantStatus   types.PaymentStatus
		wantRefundID string
	}{
		{name: "pending_is_settled_then_refunded", payments: refundPayments{status: types.PaymentStatusPending}, refundID: "rf_1", wantRefunded: []string{"pay_1:rf_1"}, wantAttempt: true, wantStatus: types.PaymentStatusRefunded, wantRefundID: "rf_1"},
		{name: "succeeded_is_refunded", payments: refundPayments{status: types.PaymentStatusSucceeded}, refundID: "rf_1", wantRefunded: []string{"pay_1:rf_1"}, wantAttempt: true, wantStatus: types.PaymentStatusRefunded, wantRefundID: "rf_1"},
		{name: "failed_keeps_its_status", payments: refundPayments{status: types.PaymentStatusFailed}, refundID: "rf_1", wantRefunded: []string{"pay_1:rf_1"}, wantAttempt: true, wantStatus: types.PaymentStatusFailed, wantRefundID: "rf_1"},
		{name: "voided_keeps_its_status", payments: refundPayments{status: types.PaymentStatusVoided}, refundID: "rf_1", wantRefunded: []string{"pay_1:rf_1"}, wantAttempt: true, wantStatus: types.PaymentStatusVoided, wantRefundID: "rf_1"},
		{name: "failed_already_refunded_at_gateway", payments: refundPayments{status: types.PaymentStatusFailed}, wantAttempt: true, wantStatus: types.PaymentStatusFailed},
		{name: "already_refunded_is_skipped", payments: refundPayments{status: types.PaymentStatusRefunded}, wantStatus: types.PaymentStatusRefunded},
		{name: "partially_refunded_is_skipped", payments: refundPayments{status: types.PaymentStatusPartiallyRefunded}, wantStatus: types.PaymentStatusPartiallyRefunded},
		{name: "concurrent_refund_is_skipped", payments: refundPayments{status: types.PaymentStatusPending}, lock: refundLock{held: true}, wantStatus: types.PaymentStatusPending},
		{name: "lock_unavailable_refunds_nothing", payments: refundPayments{status: types.PaymentStatusPending}, lock: refundLock{acquireErr: errors.New("redis down")}, wantErr: true, wantStatus: types.PaymentStatusPending},
		{name: "payment_unreadable_refunds_nothing", payments: refundPayments{status: types.PaymentStatusPending, getErr: errors.New("database unavailable")}, wantErr: true, wantStatus: types.PaymentStatusPending},
		{name: "gateway_refusal_leaves_payment_unrefunded", payments: refundPayments{status: types.PaymentStatusPending}, refundErr: errors.New("gateway unavailable"), wantErr: true, wantAttempt: true, wantStatus: types.PaymentStatusPending},
		{name: "attempt_not_recorded_still_refunds", payments: refundPayments{status: types.PaymentStatusPending, attemptErr: errors.New("database unavailable")}, refundID: "rf_1", wantRefunded: []string{"pay_1:rf_1"}, wantAttempt: true, wantStatus: types.PaymentStatusRefunded, wantRefundID: "rf_1"},
		{name: "lock_release_failure_is_not_an_error", payments: refundPayments{status: types.PaymentStatusPending}, lock: refundLock{releaseErr: errors.New("redis down")}, refundID: "rf_1", wantRefunded: []string{"pay_1:rf_1"}, wantAttempt: true, wantStatus: types.PaymentStatusRefunded, wantRefundID: "rf_1"},
		{name: "settling_not_recorded_is_returned", payments: refundPayments{status: types.PaymentStatusPending, updateErrAt: 1}, refundID: "rf_1", wantErr: true, wantRefunded: []string{"pay_1:rf_1"}, wantAttempt: true, wantStatus: types.PaymentStatusPending},
		{name: "refund_not_recorded_is_returned", payments: refundPayments{status: types.PaymentStatusPending, updateErrAt: 2}, refundID: "rf_1", wantErr: true, wantRefunded: []string{"pay_1:rf_1"}, wantAttempt: true, wantStatus: types.PaymentStatusSucceeded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var refunded []string
			tt.payments.metadata = types.Metadata{"kept": "yes"}

			err := NewLateRefunder(&tt.lock, logger.NewNoopLogger()).Refund(context.Background(), LateRefundParams{
				Gateway:            types.PaymentGatewayTypeMoyasar,
				FlexpricePaymentID: "pay_1",
				GatewayPaymentID:   "gw_1",
				LockPrefix:         "refund_lock",
				RefundIDKey:        "gw_refund_id",
				Refund: func(_ context.Context, p *dto.PaymentResponse) (string, error) {
					if tt.refundID != "" {
						refunded = append(refunded, p.ID+":"+tt.refundID)
					}
					return tt.refundID, tt.refundErr
				},
			}, &tt.payments)

			assert.Equal(t, tt.wantErr, err != nil, "err: %v", err)
			assert.Equal(t, tt.wantRefunded, refunded)
			assert.Equal(t, tt.wantStatus, tt.payments.status)
			assert.Equal(t, tt.wantRefundID, tt.payments.metadata["gw_refund_id"])
			assert.Equal(t, "yes", tt.payments.metadata["kept"])
			assert.Contains(t, tt.lock.key, "pay_1")
			assert.False(t, tt.lock.locked, "the lock is always released")
			if tt.wantAttempt {
				require.Len(t, tt.payments.attempts, 1)
				assert.Equal(t, "gw_1", tt.payments.attempts[0].GatewayAttemptID)
				assert.Equal(t, types.PaymentStatusSucceeded, tt.payments.attempts[0].PaymentStatus)
			}
		})
	}
}

// A redelivery after the refund was issued but not recorded must finish the record, not refund twice.
func TestLateRefunder_RetryAfterUnrecordedRefund(t *testing.T) {
	payments := &refundPayments{status: types.PaymentStatusPending, updateErrAt: 2}
	issued := 0
	params := LateRefundParams{
		Gateway: types.PaymentGatewayTypeMoyasar, FlexpricePaymentID: "pay_1", GatewayPaymentID: "gw_1",
		LockPrefix: "refund_lock", RefundIDKey: "gw_refund_id",
		Refund: func(context.Context, *dto.PaymentResponse) (string, error) {
			if issued > 0 {
				return "", nil // the gateway reports it refunded
			}
			issued++
			return "rf_1", nil
		},
	}
	refunder := NewLateRefunder(&refundLock{}, logger.NewNoopLogger())

	require.Error(t, refunder.Refund(context.Background(), params, payments))
	require.NoError(t, refunder.Refund(context.Background(), params, payments))
	assert.Equal(t, 1, issued)
	assert.Equal(t, types.PaymentStatusRefunded, payments.status)
}
