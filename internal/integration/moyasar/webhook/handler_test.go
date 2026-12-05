package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/integration/moyasar"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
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
