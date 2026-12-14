package moyasar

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
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type grantedLock struct{}

func (grantedLock) AcquiredSuccessfully() bool    { return true }
func (grantedLock) Release(context.Context) error { return nil }

type grantingLocker struct{}

func (grantingLocker) AcquireLock(context.Context, string, time.Duration) (cache.Lock, error) {
	return grantedLock{}, nil
}

type heldLock struct{}

func (heldLock) AcquiredSuccessfully() bool    { return false }
func (heldLock) Release(context.Context) error { return nil }

type heldLocker struct{}

func (heldLocker) AcquireLock(context.Context, string, time.Duration) (cache.Lock, error) {
	return heldLock{}, nil
}

type lateCaptureClient struct {
	MoyasarClient
	refunded  []RefundPaymentRequest
	refundErr error
}

func (c *lateCaptureClient) RefundPayment(_ context.Context, paymentID string, amount int) (*RefundPaymentResponse, error) {
	if c.refundErr != nil {
		return nil, c.refundErr
	}
	c.refunded = append(c.refunded, RefundPaymentRequest{PaymentID: paymentID, Amount: amount})
	return &RefundPaymentResponse{ID: "rfnd_1"}, nil
}

type lateCapturePayments struct {
	interfaces.PaymentService
	status   types.PaymentStatus
	updates  []types.PaymentStatus
	metadata types.Metadata
}

func (p *lateCapturePayments) GetPayment(context.Context, dto.GetPaymentRequest) (*dto.PaymentResponse, error) {
	return &dto.PaymentResponse{ID: "pay_fp", PaymentStatus: p.status, Metadata: p.metadata}, nil
}

func (p *lateCapturePayments) UpdatePayment(_ context.Context, _ string, req dto.UpdatePaymentRequest) (*dto.PaymentResponse, error) {
	if req.Metadata != nil {
		p.metadata = *req.Metadata
	}
	if req.PaymentStatus == nil {
		return &dto.PaymentResponse{ID: "pay_fp", PaymentStatus: p.status}, nil
	}
	target := types.PaymentStatus(lo.FromPtr(req.PaymentStatus))
	if err := p.status.ValidateTransitionTo(target); err != nil {
		return nil, err
	}
	p.status = target
	p.updates = append(p.updates, target)
	return &dto.PaymentResponse{ID: "pay_fp", PaymentStatus: target}, nil
}

func (p *lateCapturePayments) RecordAttempt(context.Context, string, dto.RecordAttemptRequest) error {
	return nil
}

func TestRefundLateCapturedPayment(t *testing.T) {
	fullRefund := []RefundPaymentRequest{{PaymentID: "mpay_1"}} // no amount refunds it in full

	tests := []struct {
		name          string
		status        types.PaymentStatus
		gatewayStatus string
		refunded      int
		locker        cache.Locker
		wantRefunded  []RefundPaymentRequest
		wantUpdates   []types.PaymentStatus
		wantStatus    types.PaymentStatus
		wantRefundID  string
	}{
		{
			name:          "pending checkout payment records the capture before the refund",
			status:        types.PaymentStatusPending,
			gatewayStatus: "paid",
			locker:        grantingLocker{},
			wantRefunded:  fullRefund,
			wantUpdates:   []types.PaymentStatus{types.PaymentStatusSucceeded, types.PaymentStatusRefunded},
			wantStatus:    types.PaymentStatusRefunded,
			wantRefundID:  "rfnd_1",
		},
		{
			name:          "payment already succeeded is only refunded",
			status:        types.PaymentStatusSucceeded,
			gatewayStatus: "paid",
			locker:        grantingLocker{},
			wantRefunded:  fullRefund,
			wantUpdates:   []types.PaymentStatus{types.PaymentStatusRefunded},
			wantStatus:    types.PaymentStatusRefunded,
			wantRefundID:  "rfnd_1",
		},
		{
			name:          "failed payment is refunded and stays failed",
			status:        types.PaymentStatusFailed,
			gatewayStatus: "paid",
			locker:        grantingLocker{},
			wantRefunded:  fullRefund,
			wantStatus:    types.PaymentStatusFailed,
			wantRefundID:  "rfnd_1",
		},
		{
			name:          "payment already refunded in FlexPrice is skipped",
			status:        types.PaymentStatusRefunded,
			gatewayStatus: "refunded",
			locker:        grantingLocker{},
			wantStatus:    types.PaymentStatusRefunded,
		},
		{
			name:          "payment refunded at Moyasar is not refunded again",
			status:        types.PaymentStatusPending,
			gatewayStatus: "paid",
			refunded:      18500,
			locker:        grantingLocker{},
			wantUpdates:   []types.PaymentStatus{types.PaymentStatusSucceeded, types.PaymentStatusRefunded},
			wantStatus:    types.PaymentStatusRefunded,
		},
		{
			name:          "concurrent refund holding the lock is skipped",
			status:        types.PaymentStatusPending,
			gatewayStatus: "paid",
			locker:        heldLocker{},
			wantStatus:    types.PaymentStatusPending,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &lateCaptureClient{}
			payments := &lateCapturePayments{status: tt.status}
			svc := NewPaymentService(client, nil, nil, tt.locker, logger.NewNoopLogger())
			payment := &MoyasarPayment{ID: "mpay_1", Status: tt.gatewayStatus, Amount: 18500, RefundedAmount: tt.refunded}

			require.NoError(t, svc.RefundLateCapturedPayment(context.Background(), "pay_fp", payment, payments))

			assert.Equal(t, tt.wantRefunded, client.refunded)
			assert.Equal(t, tt.wantUpdates, payments.updates)
			assert.Equal(t, tt.wantStatus, payments.status)
			assert.Equal(t, tt.wantRefundID, payments.metadata["moyasar_refund_id"])
		})
	}
}

func TestRefundLateCapturedPayment_RefusedByMoyasar(t *testing.T) {
	refused := errors.New("refund refused")
	payments := &lateCapturePayments{status: types.PaymentStatusPending}
	svc := NewPaymentService(&lateCaptureClient{refundErr: refused}, nil, nil, grantingLocker{}, logger.NewNoopLogger())

	err := svc.RefundLateCapturedPayment(context.Background(), "pay_fp", &MoyasarPayment{ID: "mpay_1", Status: "paid", Amount: 18500}, payments)

	require.ErrorIs(t, err, refused)
	assert.Equal(t, types.PaymentStatusPending, payments.status)
}
