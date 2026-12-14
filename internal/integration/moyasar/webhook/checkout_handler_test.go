package webhook

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/integration/moyasar"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	checkoutMoyasarInvoiceID = "minv_checkout"
	checkoutPaymentID        = "pay_checkout"
)

// checkoutMappings maps the checkout's Moyasar invoice to its FlexPrice payment, as checkout records it.
type checkoutMappings struct {
	entityintegrationmapping.Repository
}

func (checkoutMappings) List(_ context.Context, f *types.EntityIntegrationMappingFilter) ([]*entityintegrationmapping.EntityIntegrationMapping, error) {
	if f.EntityType != types.IntegrationEntityTypePayment ||
		len(f.ProviderTypes) != 1 || f.ProviderTypes[0] != string(types.CheckoutPaymentProviderMoyasar) {
		return nil, nil
	}
	byInvoice := len(f.ProviderEntityIDs) == 1 && f.ProviderEntityIDs[0] == checkoutMoyasarInvoiceID
	if !byInvoice && f.EntityID != checkoutPaymentID {
		return nil, nil
	}
	return []*entityintegrationmapping.EntityIntegrationMapping{{EntityID: checkoutPaymentID, ProviderEntityID: checkoutMoyasarInvoiceID}}, nil
}

type checkoutClient struct {
	moyasar.MoyasarClient
	payment *moyasar.MoyasarPayment
	refunds []string
}

func (c *checkoutClient) GetPayment(_ context.Context, _ string) (*moyasar.MoyasarPayment, error) {
	return c.payment, nil
}

func (c *checkoutClient) RefundPayment(_ context.Context, paymentID string, _ int) (*moyasar.RefundPaymentResponse, error) {
	c.refunds = append(c.refunds, paymentID)
	return &moyasar.RefundPaymentResponse{ID: "rfnd_1"}, nil
}

type grantedLock struct{}

func (grantedLock) AcquiredSuccessfully() bool    { return true }
func (grantedLock) Release(context.Context) error { return nil }

type grantingLocker struct{}

func (grantingLocker) AcquireLock(context.Context, string, time.Duration) (cache.Lock, error) {
	return grantedLock{}, nil
}

// checkoutPayments is the FlexPrice payment a checkout created; the late refund records onto it.
type checkoutPayments struct {
	interfaces.PaymentService
	status     types.PaymentStatus
	attempts   []dto.RecordAttemptRequest
	attemptErr error
}

func (p *checkoutPayments) GetPayment(context.Context, dto.GetPaymentRequest) (*dto.PaymentResponse, error) {
	return &dto.PaymentResponse{ID: checkoutPaymentID, PaymentStatus: p.status}, nil
}

func (p *checkoutPayments) RecordAttempt(_ context.Context, _ string, req dto.RecordAttemptRequest) error {
	p.attempts = append(p.attempts, req)
	return p.attemptErr
}

func (p *checkoutPayments) UpdatePayment(_ context.Context, _ string, req dto.UpdatePaymentRequest) (*dto.PaymentResponse, error) {
	if req.PaymentStatus != nil {
		p.status = types.PaymentStatus(*req.PaymentStatus)
	}
	return &dto.PaymentResponse{ID: checkoutPaymentID, PaymentStatus: p.status}, nil
}

type checkoutSessions struct {
	interfaces.CheckoutSessionService
	status      types.CheckoutStatus
	archived    bool                 // the session was deleted
	afterStatus types.CheckoutStatus // what Get returns after a failed completion
	completeErr error
	completed   []*types.CheckoutProviderResult
}

func (s *checkoutSessions) List(_ context.Context, f *types.CheckoutSessionFilter) (*dto.ListCheckoutSessionsResponse, error) {
	rowStatus := types.StatusPublished
	if s.archived {
		rowStatus = types.StatusArchived
	}
	if len(f.CheckoutPaymentIDs) != 1 || f.CheckoutPaymentIDs[0] != checkoutPaymentID || f.GetStatus() != string(rowStatus) {
		return &dto.ListCheckoutSessionsResponse{}, nil
	}
	return &dto.ListCheckoutSessionsResponse{Items: []*dto.CheckoutSessionResponse{{ID: "cs_1", CheckoutStatus: s.status}}}, nil
}

func (s *checkoutSessions) Get(_ context.Context, id string) (*dto.CheckoutSessionResponse, error) {
	return &dto.CheckoutSessionResponse{ID: id, CheckoutStatus: s.afterStatus}, nil
}

func (s *checkoutSessions) CompleteCheckoutSession(_ context.Context, _ string, result *types.CheckoutProviderResult) error {
	s.completed = append(s.completed, result)
	return s.completeErr
}

// The handler has no lifecycle or payment service here: reaching the autopay paths
// instead of the checkout path panics the test.
func TestHandleWebhookEvent_CheckoutInvoice(t *testing.T) {
	tests := []struct {
		name          string
		event         MoyasarEventType
		paymentStatus string
		amount        int
		captured      int
		invoiceID     string // defaults to the checkout's invoice
		sessionStatus types.CheckoutStatus
		archived      bool
		completeErr   error
		afterStatus   types.CheckoutStatus
		wantCompleted bool
		wantRefunded  bool
		wantAttempt   *dto.RecordAttemptRequest
	}{
		{
			name:          "paid_completes_pending_session",
			event:         EventPaymentPaid,
			paymentStatus: "paid",
			sessionStatus: types.CheckoutStatusPending,
			wantCompleted: true,
		},
		{
			name:          "paid_after_session_expired_is_refunded",
			event:         EventPaymentPaid,
			paymentStatus: "paid",
			sessionStatus: types.CheckoutStatusExpired,
			wantRefunded:  true,
		},
		{
			name:          "paid_after_session_deleted_is_refunded",
			event:         EventPaymentPaid,
			paymentStatus: "paid",
			sessionStatus: types.CheckoutStatusExpired,
			archived:      true,
			wantRefunded:  true,
		},
		{
			name:          "paid_as_session_expires_is_refunded",
			event:         EventPaymentPaid,
			paymentStatus: "paid",
			sessionStatus: types.CheckoutStatusPending,
			completeErr:   ierr.NewError("checkout session expired").Mark(ierr.ErrAlreadyExists),
			afterStatus:   types.CheckoutStatusExpired,
			wantCompleted: true,
			wantRefunded:  true,
		},
		{
			name:          "captured_in_full_completes_session",
			event:         EventPaymentCaptured,
			paymentStatus: "captured",
			amount:        10000,
			captured:      10000,
			sessionStatus: types.CheckoutStatusPending,
			wantCompleted: true,
		},
		{
			name:          "partial_capture_is_not_recorded",
			event:         EventPaymentCaptured,
			paymentStatus: "captured",
			amount:        10000,
			captured:      1000,
			sessionStatus: types.CheckoutStatusPending,
		},
		{
			name:          "paid_as_session_is_cancelled_is_refunded",
			event:         EventPaymentPaid,
			paymentStatus: "paid",
			sessionStatus: types.CheckoutStatusPending,
			completeErr:   ierr.NewError("invoice version mismatch").Mark(ierr.ErrVersionConflict),
			afterStatus:   types.CheckoutStatusExpired,
			wantCompleted: true,
			wantRefunded:  true,
		},
		{
			name:          "completed_by_a_concurrent_webhook_is_not_refunded",
			event:         EventPaymentPaid,
			paymentStatus: "paid",
			sessionStatus: types.CheckoutStatusPending,
			completeErr:   ierr.NewError("invoice version mismatch").Mark(ierr.ErrVersionConflict),
			afterStatus:   types.CheckoutStatusCompleted,
			wantCompleted: true,
		},
		{
			name:          "paid_event_for_unsettled_payment_is_ignored",
			event:         EventPaymentPaid,
			paymentStatus: "failed",
			sessionStatus: types.CheckoutStatusPending,
		},
		{
			name:          "paid_event_for_unsettled_payment_on_ended_session_is_not_refunded",
			event:         EventPaymentPaid,
			paymentStatus: "initiated",
			sessionStatus: types.CheckoutStatusExpired,
		},
		{
			name:          "duplicate_paid_on_completed_session_is_ignored",
			event:         EventPaymentPaid,
			paymentStatus: "paid",
			sessionStatus: types.CheckoutStatusCompleted,
		},
		{
			name:          "declined_attempt_is_recorded_and_leaves_checkout_open",
			event:         EventPaymentFailed,
			paymentStatus: "failed",
			sessionStatus: types.CheckoutStatusPending,
			wantAttempt: &dto.RecordAttemptRequest{
				PaymentStatus:    types.PaymentStatusFailed,
				GatewayAttemptID: "mpay_1",
				ErrorMessage:     "INSUFFICIENT FUNDS",
				Details:          &types.PaymentAttemptDetails{Error: &types.PaymentAttemptError{Reason: "INSUFFICIENT FUNDS"}},
			},
		},
		{
			name:          "failed_payment_on_another_invoice_is_ignored",
			event:         EventPaymentFailed,
			paymentStatus: "failed",
			invoiceID:     "minv_other",
			sessionStatus: types.CheckoutStatusPending,
		},
		{
			name:          "failed_event_for_a_payment_since_paid_is_ignored",
			event:         EventPaymentFailed,
			paymentStatus: "paid",
			sessionStatus: types.CheckoutStatusPending,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &checkoutClient{payment: &moyasar.MoyasarPayment{
				ID:     "mpay_1",
				Status: tt.paymentStatus,

				Amount:         tt.amount,
				CapturedAmount: tt.captured,
				InvoiceID:      lo.CoalesceOrEmpty(tt.invoiceID, checkoutMoyasarInvoiceID),
				Metadata:       map[string]string{"flexprice_payment_id": checkoutPaymentID},
				Source:         &moyasar.PaymentSource{Message: "INSUFFICIENT FUNDS"},
			}}
			sessions := &checkoutSessions{status: tt.sessionStatus, archived: tt.archived, completeErr: tt.completeErr, afterStatus: tt.afterStatus}
			payments := &checkoutPayments{status: types.PaymentStatusPending}
			paymentSvc := moyasar.NewPaymentService(client, nil, nil, grantingLocker{}, logger.NewNoopLogger())
			h := NewHandler(client, paymentSvc, checkoutMappings{}, nil, nil, logger.NewNoopLogger())

			err := h.HandleWebhookEvent(context.Background(),
				&MoyasarWebhookEvent{ID: "evt_1", Type: tt.event, Data: PaymentEventData{ID: "mpay_1"}},
				"env_1",
				&ServiceDependencies{CheckoutSessionService: sessions, PaymentService: payments},
			)
			require.NoError(t, err)

			if tt.wantCompleted {
				require.Len(t, sessions.completed, 1)
				assert.Equal(t, "mpay_1", sessions.completed[0].ProviderPaymentIntentID)
			} else {
				assert.Empty(t, sessions.completed)
			}
			if tt.wantAttempt != nil {
				assert.Equal(t, []dto.RecordAttemptRequest{*tt.wantAttempt}, payments.attempts)
			} else if !tt.wantRefunded {
				assert.Empty(t, payments.attempts)
			}
			if tt.wantRefunded {
				assert.Equal(t, []string{"mpay_1"}, client.refunds)
				assert.Equal(t, types.PaymentStatusRefunded, payments.status)
			} else {
				assert.Empty(t, client.refunds)
				assert.Equal(t, types.PaymentStatusPending, payments.status)
			}
		})
	}
}
