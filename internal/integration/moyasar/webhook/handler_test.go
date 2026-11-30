package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/integration/moyasar"
	"github.com/flexprice/flexprice/internal/integration/payments"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mustTestLogger(t *testing.T) *logger.Logger {
	t.Helper()
	log, err := logger.NewLogger(&config.Configuration{
		Logging: config.LoggingConfig{Level: types.LogLevelInfo},
	})
	require.NoError(t, err)
	return log
}

// stubMoyasarClient records VerifyWebhook calls. Any other method panics through the
// nil embedded interface, which proves verification events never touch payments.
type stubMoyasarClient struct {
	moyasar.MoyasarClient
	verifyErr   error
	verifyCalls []string
}

func (s *stubMoyasarClient) VerifyWebhook(ctx context.Context, webhookID, code string) (*moyasar.MoyasarWebhook, error) {
	s.verifyCalls = append(s.verifyCalls, webhookID+":"+code)
	if s.verifyErr != nil {
		return nil, s.verifyErr
	}
	return &moyasar.MoyasarWebhook{ID: webhookID, Verified: true}, nil
}

const verificationPayload = `{
	"id": "7a1f0e3c-0000-0000-0000-000000000000",
	"type": "webhook_verification",
	"created_at": "2026-11-29T10:05:12Z",
	"secret_token": "123",
	"account_name": "My Store",
	"data": {"webhook_id": "c4bc247d-0000-0000-0000-000000000000", "verification_code": "482913"}
}`

func TestHandleWebhookEvent_WebhookVerification(t *testing.T) {
	var event MoyasarWebhookEvent
	require.NoError(t, json.Unmarshal([]byte(verificationPayload), &event))

	tests := []struct {
		name      string
		mutate    func(*MoyasarWebhookEvent)
		verifyErr error
		wantCalls []string
	}{
		{
			name:      "PostsCodeBack",
			wantCalls: []string{"c4bc247d-0000-0000-0000-000000000000:482913"},
		},
		{
			name:      "VerifyFailure_StillAcknowledged",
			verifyErr: errors.New("webhook_verification_expired"),
			wantCalls: []string{"c4bc247d-0000-0000-0000-000000000000:482913"},
		},
		{
			name:   "MissingCode_Skipped",
			mutate: func(e *MoyasarWebhookEvent) { e.Data.VerificationCode = "" },
		},
		{
			name:   "MissingWebhookID_Skipped",
			mutate: func(e *MoyasarWebhookEvent) { e.Data.WebhookID = "" },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ev := event
			if tt.mutate != nil {
				tt.mutate(&ev)
			}
			client := &stubMoyasarClient{verifyErr: tt.verifyErr}
			h := &Handler{client: client, logger: mustTestLogger(t)}

			err := h.HandleWebhookEvent(context.Background(), &ev, "env_1", nil)

			assert.NoError(t, err)
			assert.Equal(t, tt.wantCalls, client.verifyCalls)
		})
	}
}

type fakePaymentService struct {
	interfaces.PaymentService
	payment     *dto.PaymentResponse
	updateCalls []dto.UpdatePaymentRequest
}

func (s *fakePaymentService) GetPayment(_ context.Context, _ dto.GetPaymentRequest) (*dto.PaymentResponse, error) {
	return s.payment, nil
}

func (s *fakePaymentService) UpdatePayment(_ context.Context, _ string, req dto.UpdatePaymentRequest) (*dto.PaymentResponse, error) {
	s.updateCalls = append(s.updateCalls, req)
	return s.payment, nil
}

type fakeInvoiceService struct {
	interfaces.InvoiceService
	reconciled []decimal.Decimal
}

func (s *fakeInvoiceService) ReconcilePaymentStatus(_ context.Context, _ string, _ types.PaymentStatus, amount *decimal.Decimal) error {
	s.reconciled = append(s.reconciled, *amount)
	return nil
}

func TestHandlePaymentPaid_AmountCheck(t *testing.T) {
	tests := []struct {
		name        string
		destination types.PaymentDestinationType
		amount      int
		currency    string
		wantSettled bool
	}{
		{name: "short invoice payment", destination: types.PaymentDestinationTypeInvoice, amount: 100, currency: "SAR"},
		{name: "wrong currency invoice payment", destination: types.PaymentDestinationTypeInvoice, amount: 50000, currency: "USD"},
		{name: "short tokenization payment", destination: types.PaymentDestinationTypeCustomer, amount: 1, currency: "SAR"},
		{name: "matching payment", amount: 50000, currency: "SAR", wantSettled: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_test"), "env_test")
			paymentSvc := &fakePaymentService{payment: &dto.PaymentResponse{
				ID:              "pay_flex_001",
				Amount:          decimal.NewFromInt(500),
				Currency:        "SAR",
				PaymentStatus:   types.PaymentStatusPending,
				DestinationType: tt.destination,
				DestinationID:   "inv_001",
			}}
			invoiceSvc := &fakeInvoiceService{}
			lifecycle := payments.NewPaymentLifecycle(paymentSvc, invoiceSvc, logger.NewNoopLogger())
			h := NewHandler(nil, nil, nil, nil, lifecycle, logger.NewNoopLogger())

			payment := &moyasar.MoyasarPayment{
				ID:       "moy_001",
				Status:   "paid",
				Amount:   tt.amount,
				Currency: tt.currency,
				Metadata: map[string]string{"flexprice_payment_id": "pay_flex_001"},
			}

			err := h.handlePaymentPaid(ctx, payment, "env_test", &ServiceDependencies{PaymentService: paymentSvc, InvoiceService: invoiceSvc})
			require.NoError(t, err)

			if !tt.wantSettled {
				assert.Empty(t, paymentSvc.updateCalls)
				assert.Empty(t, invoiceSvc.reconciled)
				return
			}
			require.Len(t, paymentSvc.updateCalls, 1)
			assert.Equal(t, string(types.PaymentStatusSucceeded), *paymentSvc.updateCalls[0].PaymentStatus)
			assert.Equal(t, "moy_001", *paymentSvc.updateCalls[0].GatewayPaymentID)
		})
	}
}
