package razorpay

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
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

type lateCaptureClient struct {
	RazorpayClient
	refunds        int
	refundStatus   string
	amountRefunded float64
	refundAmounts  []int64
}

func (c *lateCaptureClient) FetchPayment(context.Context, string) (map[string]interface{}, error) {
	return map[string]interface{}{"status": "captured", "refund_status": c.refundStatus, "amount_refunded": c.amountRefunded}, nil
}

func (c *lateCaptureClient) RefundPayment(_ context.Context, _ string, amountPaise int64, _ string) (map[string]interface{}, error) {
	c.refunds++
	c.refundAmounts = append(c.refundAmounts, amountPaise)
	return map[string]interface{}{"id": "rfnd_1"}, nil
}

type lateCapturePayments struct {
	interfaces.PaymentService
	status   types.PaymentStatus
	updates  []types.PaymentStatus
	metadata types.Metadata
}

func (p *lateCapturePayments) GetPayment(context.Context, dto.GetPaymentRequest) (*dto.PaymentResponse, error) {
	return &dto.PaymentResponse{ID: "pay_fp", PaymentStatus: p.status, Amount: decimal.NewFromInt(136)}, nil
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
	tests := []struct {
		name        string
		status      types.PaymentStatus
		wantUpdates []types.PaymentStatus
		wantStatus  types.PaymentStatus
	}{
		{
			name:        "pending checkout payment records the capture before the refund",
			status:      types.PaymentStatusPending,
			wantUpdates: []types.PaymentStatus{types.PaymentStatusSucceeded, types.PaymentStatusRefunded},
			wantStatus:  types.PaymentStatusRefunded,
		},
		{
			name:        "payment already synced to succeeded is only refunded",
			status:      types.PaymentStatusSucceeded,
			wantUpdates: []types.PaymentStatus{types.PaymentStatusRefunded},
			wantStatus:  types.PaymentStatusRefunded,
		},
		{
			name:       "failed payment is refunded and stays failed",
			status:     types.PaymentStatusFailed,
			wantStatus: types.PaymentStatusFailed,
		},
		{
			name:       "voided payment is refunded and stays voided",
			status:     types.PaymentStatusVoided,
			wantStatus: types.PaymentStatusVoided,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &lateCaptureClient{}
			payments := &lateCapturePayments{status: tt.status}
			svc := &PaymentService{client: client, locker: grantingLocker{}, logger: logger.NewNoopLogger()}

			err := svc.RefundLateCapturedPayment(context.Background(), "pay_fp", "pay_rzp", payments)
			require.NoError(t, err)

			assert.Equal(t, 1, client.refunds)
			assert.Equal(t, tt.wantUpdates, payments.updates)
			assert.Equal(t, tt.wantStatus, payments.status)
			assert.Equal(t, "rfnd_1", payments.metadata["razorpay_refund_id"])
		})
	}
}

func TestRefundLateCapturedPayment_RepeatKeepsRefundID(t *testing.T) {
	client := &lateCaptureClient{refundStatus: "full"}
	payments := &lateCapturePayments{status: types.PaymentStatusFailed, metadata: types.Metadata{"razorpay_refund_id": "rfnd_1"}}
	svc := &PaymentService{client: client, locker: grantingLocker{}, logger: logger.NewNoopLogger()}

	require.NoError(t, svc.RefundLateCapturedPayment(context.Background(), "pay_fp", "pay_rzp", payments))

	assert.Zero(t, client.refunds)
	assert.Equal(t, "rfnd_1", payments.metadata["razorpay_refund_id"])
}

func TestEnsureRefunded(t *testing.T) {
	tests := []struct {
		name           string
		refundStatus   string
		amountRefunded float64
		wantAmounts    []int64
	}{
		{name: "not refunded refunds full amount", wantAmounts: []int64{10000}},
		{name: "partially refunded refunds the rest", refundStatus: "partial", amountRefunded: 2500, wantAmounts: []int64{7500}},
		{name: "partial covering the amount refunds nothing", refundStatus: "partial", amountRefunded: 10000},
		{name: "fully refunded refunds nothing", refundStatus: "full", amountRefunded: 10000},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &lateCaptureClient{refundStatus: tt.refundStatus, amountRefunded: tt.amountRefunded}
			svc := &PaymentService{client: client, logger: logger.NewNoopLogger()}

			_, err := svc.EnsureRefunded(context.Background(), "pay_rzp", 10000)
			require.NoError(t, err)

			assert.Equal(t, tt.wantAmounts, client.refundAmounts)
		})
	}
}
