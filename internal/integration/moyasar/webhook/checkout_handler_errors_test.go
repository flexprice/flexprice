package webhook

import (
	"context"
	"errors"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/integration/moyasar"
	"github.com/flexprice/flexprice/internal/integration/payments"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// failingMappings fails lookups by Moyasar invoice, by FlexPrice payment, or neither.
type failingMappings struct {
	checkoutMappings
	byInvoiceErr error
	byPaymentErr error
}

func (m failingMappings) List(ctx context.Context, f *types.EntityIntegrationMappingFilter) ([]*entityintegrationmapping.EntityIntegrationMapping, error) {
	if len(f.ProviderEntityIDs) > 0 && m.byInvoiceErr != nil {
		return nil, m.byInvoiceErr
	}
	if f.EntityID != "" && m.byPaymentErr != nil {
		return nil, m.byPaymentErr
	}
	return m.checkoutMappings.List(ctx, f)
}

type failingSessions struct {
	checkoutSessions
	listErr error
	getErr  error
	none    bool
}

func (s *failingSessions) List(ctx context.Context, f *types.CheckoutSessionFilter) (*dto.ListCheckoutSessionsResponse, error) {
	if s.listErr != nil || s.none {
		return nil, s.listErr
	}
	return s.checkoutSessions.List(ctx, f)
}

func (s *failingSessions) Get(ctx context.Context, id string) (*dto.CheckoutSessionResponse, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	return s.checkoutSessions.Get(ctx, id)
}

type failingRefundClient struct {
	checkoutClient
	refundErr error
}

func (c *failingRefundClient) RefundPayment(ctx context.Context, id string, amount int) (*moyasar.RefundPaymentResponse, error) {
	if c.refundErr != nil {
		return nil, c.refundErr
	}
	return c.checkoutClient.RefundPayment(ctx, id, amount)
}

func TestHandleWebhookEvent_CheckoutErrors(t *testing.T) {
	down := errors.New("database unavailable")
	expired := ierr.NewError("checkout session expired").Mark(ierr.ErrAlreadyExists)

	tests := []struct {
		name      string
		event     MoyasarEventType
		status    string
		invoiceID string // defaults to the checkout's invoice
		mappings  failingMappings
		sessions  failingSessions
		refundErr error
		wantErr   error
	}{
		{name: "paid_checkout_lookup_fails", event: EventPaymentPaid, status: "paid", mappings: failingMappings{byInvoiceErr: down}, wantErr: down},
		{name: "failed_checkout_lookup_fails", event: EventPaymentFailed, status: "failed", mappings: failingMappings{byInvoiceErr: down}, wantErr: down},
		{name: "failed_checkout_invoice_lookup_fails", event: EventPaymentFailed, status: "failed", invoiceID: "minv_other", mappings: failingMappings{byPaymentErr: down}, wantErr: down},
		{name: "session_lookup_fails", event: EventPaymentPaid, status: "paid", sessions: failingSessions{listErr: down}, wantErr: down},
		{
			name: "completion_fails", event: EventPaymentPaid, status: "paid", wantErr: down,
			sessions: failingSessions{checkoutSessions: checkoutSessions{status: types.CheckoutStatusPending, completeErr: down, afterStatus: types.CheckoutStatusPending}},
		},
		{
			name: "session_reload_fails", event: EventPaymentPaid, status: "paid", wantErr: down,
			sessions: failingSessions{checkoutSessions: checkoutSessions{status: types.CheckoutStatusPending, completeErr: expired}, getErr: down},
		},
		{
			name: "refund_failure_is_logged_for_manual_follow_up", event: EventPaymentPaid, status: "paid", refundErr: errors.New("moyasar unavailable"),
			sessions: failingSessions{checkoutSessions: checkoutSessions{status: types.CheckoutStatusExpired}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &failingRefundClient{refundErr: tt.refundErr, checkoutClient: checkoutClient{payment: &moyasar.MoyasarPayment{
				ID:        "mpay_1",
				Status:    tt.status,
				InvoiceID: lo.CoalesceOrEmpty(tt.invoiceID, checkoutMoyasarInvoiceID),
				Metadata:  map[string]string{"flexprice_payment_id": checkoutPaymentID},
			}}}
			flexPayments := &checkoutPayments{status: types.PaymentStatusPending}
			h := NewHandler(client, moyasar.NewPaymentService(client, nil, nil, grantingLocker{}, logger.NewNoopLogger()), tt.mappings, nil, nil, logger.NewNoopLogger())

			err := h.HandleWebhookEvent(context.Background(),
				&MoyasarWebhookEvent{ID: "evt_1", Type: tt.event, Data: PaymentEventData{ID: "mpay_1"}},
				"env_1",
				&ServiceDependencies{CheckoutSessionService: &tt.sessions, PaymentService: flexPayments},
			)

			assert.ErrorIs(t, err, tt.wantErr)
			assert.Equal(t, types.PaymentStatusPending, flexPayments.status, "nothing is settled on an error")
			assert.Empty(t, client.refunds)
		})
	}
}

// A lookup failure must not record success or return the money: the payment may be legitimate.
func TestHandlePaymentLifecycle_CheckoutInvoiceLookupFails(t *testing.T) {
	down := errors.New("database unavailable")
	client := &fakeMoyasarClient{}
	flexPayments := &fakePaymentService{payment: &dto.PaymentResponse{ID: "pay_flex_001", Currency: "SAR", PaymentStatus: types.PaymentStatusPending}}
	h := NewHandler(client, nil, failingMappings{byPaymentErr: down}, nil, nil, logger.NewNoopLogger())

	err := h.handlePaymentPaid(context.Background(), &moyasar.MoyasarPayment{
		ID: "mpay_1", Status: "paid", Currency: "SAR", Metadata: map[string]string{"flexprice_payment_id": "pay_flex_001"},
	}, "env_1", &ServiceDependencies{PaymentService: flexPayments})

	require.ErrorIs(t, err, down)
	assert.Empty(t, flexPayments.updateCalls)
	assert.Empty(t, client.voided)
	assert.Empty(t, client.refunded)
}

// The metadata route still settles a checkout payment whose session cannot be found.
func TestHandlePaymentPaid_CheckoutWithoutSessionSettlesByMetadata(t *testing.T) {
	client := &fakeMoyasarClient{}
	invoices := &fakeInvoiceService{}
	flexPayments := &fakePaymentService{payment: &dto.PaymentResponse{
		ID: checkoutPaymentID, Currency: "SAR", PaymentStatus: types.PaymentStatusPending, DestinationType: types.PaymentDestinationTypeInvoice, DestinationID: "inv_1",
	}}
	h := NewHandler(client, nil, checkoutMappings{}, nil, payments.NewPaymentLifecycle(flexPayments, invoices, logger.NewNoopLogger()), logger.NewNoopLogger())

	err := h.handlePaymentPaid(context.Background(), &moyasar.MoyasarPayment{
		ID: "mpay_1", Status: "paid", Currency: "SAR", InvoiceID: checkoutMoyasarInvoiceID, Metadata: map[string]string{"flexprice_payment_id": checkoutPaymentID},
	}, "env_1", &ServiceDependencies{PaymentService: flexPayments, InvoiceService: invoices, CheckoutSessionService: &failingSessions{none: true}})

	require.NoError(t, err)
	require.NotEmpty(t, flexPayments.updateCalls)
	assert.Equal(t, string(types.PaymentStatusSucceeded), *flexPayments.updateCalls[0].PaymentStatus)
	assert.Empty(t, client.voided)
}

// Outside a checkout a decline still fails the payment, as before.
func TestHandlePaymentFailed_NonCheckoutPaymentFails(t *testing.T) {
	flexPayments := &fakePaymentService{payment: &dto.PaymentResponse{ID: "pay_flex_001", PaymentStatus: types.PaymentStatusPending, DestinationType: types.PaymentDestinationTypeInvoice}}
	h := NewHandler(&fakeMoyasarClient{}, nil, checkoutMappings{}, nil, payments.NewPaymentLifecycle(flexPayments, &fakeInvoiceService{}, logger.NewNoopLogger()), logger.NewNoopLogger())

	require.NoError(t, h.handlePaymentFailed(context.Background(), &moyasar.MoyasarPayment{
		ID: "mpay_1", Status: "failed", Metadata: map[string]string{"flexprice_payment_id": "pay_flex_001"},
	}, &ServiceDependencies{PaymentService: flexPayments}))

	require.NotEmpty(t, flexPayments.updateCalls)
	assert.Equal(t, string(types.PaymentStatusFailed), *flexPayments.updateCalls[0].PaymentStatus)
}

func TestRecordDeclinedCheckoutAttempt_RecordingErrorDoesNotFailWebhook(t *testing.T) {
	flexPayments := &checkoutPayments{status: types.PaymentStatusPending, attemptErr: errors.New("database unavailable")}
	h := NewHandler(&checkoutClient{}, nil, checkoutMappings{}, nil, nil, logger.NewNoopLogger())

	require.NoError(t, h.handlePaymentFailed(context.Background(), &moyasar.MoyasarPayment{
		ID: "mpay_1", Status: "failed", InvoiceID: checkoutMoyasarInvoiceID,
	}, &ServiceDependencies{PaymentService: flexPayments}))

	require.Len(t, flexPayments.attempts, 1)
	assert.Empty(t, flexPayments.attempts[0].ErrorMessage)
	assert.Nil(t, flexPayments.attempts[0].Details)
}
