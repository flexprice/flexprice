package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/integration/moyasar"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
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

func cardCheck(status types.PaymentStatus, gatewayPaymentID string) *dto.PaymentResponse {
	return &dto.PaymentResponse{
		ID:               "pay_card_check",
		DestinationType:  types.PaymentDestinationTypeCustomer,
		DestinationID:    "cust_1",
		PaymentStatus:    status,
		GatewayPaymentID: lo.EmptyableToPtr(gatewayPaymentID),
	}
}

func TestIsOrphanedCardCheck(t *testing.T) {
	tests := []struct {
		name          string
		flexprice     *dto.PaymentResponse
		moyasarStatus moyasar.MoyasarPaymentStatus
		want          bool
	}{
		{
			name:          "paid retry on a failed attempt",
			flexprice:     cardCheck(types.PaymentStatusFailed, "moy_declined"),
			moyasarStatus: moyasar.MoyasarPaymentStatusPaid,
			want:          true,
		},
		{
			name:          "captured retry on a voided attempt",
			flexprice:     cardCheck(types.PaymentStatusVoided, "moy_first"),
			moyasarStatus: moyasar.MoyasarPaymentStatusCaptured,
			want:          true,
		},
		{
			name:          "open card check is recorded normally",
			flexprice:     cardCheck(types.PaymentStatusInitiated, ""),
			moyasarStatus: moyasar.MoyasarPaymentStatusPaid,
			want:          false,
		},
		{
			name:          "redelivery for the payment that closed the record",
			flexprice:     cardCheck(types.PaymentStatusVoided, "moy_retry"),
			moyasarStatus: moyasar.MoyasarPaymentStatusPaid,
			want:          false,
		},
		{
			name:          "charge already released at Moyasar",
			flexprice:     cardCheck(types.PaymentStatusFailed, "moy_declined"),
			moyasarStatus: moyasar.MoyasarPaymentStatusVoided,
			want:          false,
		},
		{
			name: "invoice payments are out of scope",
			flexprice: &dto.PaymentResponse{
				DestinationType:  types.PaymentDestinationTypeInvoice,
				PaymentStatus:    types.PaymentStatusFailed,
				GatewayPaymentID: lo.ToPtr("moy_declined"),
			},
			moyasarStatus: moyasar.MoyasarPaymentStatusPaid,
			want:          false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payment := &moyasar.MoyasarPayment{ID: "moy_retry", Status: string(tt.moyasarStatus)}
			assert.Equal(t, tt.want, isOrphanedCardCheck(tt.flexprice, payment))
		})
	}
}
