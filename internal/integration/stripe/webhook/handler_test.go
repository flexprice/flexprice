package webhook

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/flexprice/flexprice/internal/metrics/metricstest"
	stripeapi "github.com/stripe/stripe-go/v82"

	"github.com/flexprice/flexprice/internal/api/dto"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeCheckoutSessionServiceForStripe struct {
	interfaces.CheckoutSessionService
	session       *dto.CheckoutSessionResponse
	completeCalls []string
	completeErr   error
}

func (s *fakeCheckoutSessionServiceForStripe) GetByPaymentID(_ context.Context, paymentID string) (*dto.CheckoutSessionResponse, error) {
	if s.session == nil || paymentID != "pay_001" {
		return nil, nil
	}
	return s.session, nil
}

func (s *fakeCheckoutSessionServiceForStripe) CompleteCheckoutSession(_ context.Context, sessionID string, _ *types.CheckoutProviderResult) error {
	s.completeCalls = append(s.completeCalls, sessionID)
	return s.completeErr
}

func TestHandler_HandleCheckoutSessionForPayment_CompletesPendingSession(t *testing.T) {
	ctx := context.Background()
	log := logger.NewNoopLogger()
	handler := &Handler{
		logger: log,
	}

	fakeCheckout := &fakeCheckoutSessionServiceForStripe{
		session: &dto.CheckoutSessionResponse{
			ID:             "cs_test_session_1",
			CheckoutStatus: types.CheckoutStatusPending,
		},
	}
	deps := &ServiceDependencies{
		CheckoutSessionService: fakeCheckout,
	}

	found, err := handler.handleCheckoutSessionForPayment(ctx, "pay_001", "pi_test_123", deps)
	require.NoError(t, err)
	assert.True(t, found)
	require.Len(t, fakeCheckout.completeCalls, 1)
	assert.Equal(t, "cs_test_session_1", fakeCheckout.completeCalls[0])
}

func TestHandler_HandleCheckoutSessionForPayment_IdempotentAlreadyExists(t *testing.T) {
	ctx := context.Background()
	log := logger.NewNoopLogger()
	handler := &Handler{
		logger: log,
	}

	fakeCheckout := &fakeCheckoutSessionServiceForStripe{
		session: &dto.CheckoutSessionResponse{
			ID:             "cs_test_session_1",
			CheckoutStatus: types.CheckoutStatusPending,
		},
		completeErr: ierr.NewError("already completed").Mark(ierr.ErrAlreadyExists),
	}
	deps := &ServiceDependencies{
		CheckoutSessionService: fakeCheckout,
	}

	found, err := handler.handleCheckoutSessionForPayment(ctx, "pay_001", "pi_test_123", deps)
	require.NoError(t, err)
	assert.True(t, found)
	require.Len(t, fakeCheckout.completeCalls, 1)
}

func TestHandler_HandleCheckoutSessionForPayment_CompleteFailurePropagates(t *testing.T) {
	ctx := context.Background()
	log := logger.NewNoopLogger()
	handler := &Handler{
		logger: log,
	}

	fakeCheckout := &fakeCheckoutSessionServiceForStripe{
		session: &dto.CheckoutSessionResponse{
			ID:             "cs_test_session_1",
			CheckoutStatus: types.CheckoutStatusPending,
		},
		completeErr: ierr.NewError("transient failure").Mark(ierr.ErrSystem),
	}
	deps := &ServiceDependencies{
		CheckoutSessionService: fakeCheckout,
	}

	// The session is still pending after this failure, so the error must reach the
	// caller and fail the webhook rather than being logged and dropped.
	found, err := handler.handleCheckoutSessionForPayment(ctx, "pay_001", "pi_test_123", deps)
	require.Error(t, err)
	assert.False(t, found)
}

func TestHandler_HandleCheckoutSessionForPayment_NoSession(t *testing.T) {
	ctx := context.Background()
	log := logger.NewNoopLogger()
	handler := &Handler{
		logger: log,
	}

	fakeCheckout := &fakeCheckoutSessionServiceForStripe{
		session: nil,
	}
	deps := &ServiceDependencies{
		CheckoutSessionService: fakeCheckout,
	}

	found, err := handler.handleCheckoutSessionForPayment(ctx, "pay_unknown", "pi_test_123", deps)
	require.NoError(t, err)
	assert.False(t, found)
	assert.Empty(t, fakeCheckout.completeCalls)
}

func TestHandler_HandleCheckoutSessionForPayment_TerminalStatusIgnored(t *testing.T) {
	ctx := context.Background()
	log := logger.NewNoopLogger()
	handler := &Handler{
		logger: log,
	}

	fakeCheckout := &fakeCheckoutSessionServiceForStripe{
		session: &dto.CheckoutSessionResponse{
			ID:             "cs_test_session_1",
			CheckoutStatus: types.CheckoutStatusCompleted,
		},
	}
	deps := &ServiceDependencies{
		CheckoutSessionService: fakeCheckout,
	}

	found, err := handler.handleCheckoutSessionForPayment(ctx, "pay_001", "pi_test_123", deps)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Empty(t, fakeCheckout.completeCalls)
}

func TestHandler_HandleCheckoutSessionForPayment_TerminalSessionIsHandled(t *testing.T) {
	for _, status := range []types.CheckoutStatus{types.CheckoutStatusExpired, types.CheckoutStatusFailed} {
		t.Run(string(status), func(t *testing.T) {
			handler := &Handler{logger: logger.NewNoopLogger()}
			fakeCheckout := &fakeCheckoutSessionServiceForStripe{
				session: &dto.CheckoutSessionResponse{ID: "cs_test_session_1", CheckoutStatus: status},
			}

			// No payment intent, so nothing reaches Stripe; the payment must still be
			// reported as handled so the standalone settlement path never runs.
			found, err := handler.handleCheckoutSessionForPayment(context.Background(), "pay_001", "",
				&ServiceDependencies{CheckoutSessionService: fakeCheckout})

			require.NoError(t, err)
			assert.True(t, found)
			assert.Empty(t, fakeCheckout.completeCalls)
		})
	}
}

func TestHandleWebhookEvent_UnhandledTypeCountedAsOther(t *testing.T) {
	r := metricstest.Install(t)
	h := NewHandler(nil, nil, nil, nil, nil, nil, nil, nil, logger.NewNoopLogger())

	require.NoError(t, h.HandleWebhookEvent(types.SetEnvironmentID(types.SetTenantID(context.Background(), "ten_gw_stripe"), "env_gw"), &stripeapi.Event{Type: "attacker.chosen"}, "env_gw", nil))

	assert.Equal(t, int64(1), r.Sum("gateway.webhooks", map[string]string{"tenant_id": "ten_gw_stripe", "provider": "stripe", "event_type": "other", "outcome": "ignored"}))
}

func TestHandleWebhookEvent_CheckoutSessionSettlesOnlyWhenPaid(t *testing.T) {
	tests := []struct {
		name          string
		eventType     types.WebhookEventType
		status        string
		paymentStatus string
		wantSettled   bool
	}{
		{"completed and unpaid", types.WebhookEventTypeCheckoutSessionCompleted, "complete", "unpaid", false},
		{"completed without payment status", types.WebhookEventTypeCheckoutSessionCompleted, "complete", "", false},
		{"paid but still open", types.WebhookEventTypeCheckoutSessionCompleted, "open", "paid", false},
		{"paid but expired", types.WebhookEventTypeCheckoutSessionCompleted, "expired", "paid", false},
		{"completed and paid", types.WebhookEventTypeCheckoutSessionCompleted, "complete", "paid", true},
		{"completed with nothing to pay", types.WebhookEventTypeCheckoutSessionCompleted, "complete", "no_payment_required", true},
		{"async payment succeeded", types.WebhookEventTypeCheckoutSessionAsyncPaymentSucceeded, "complete", "paid", true},
		{"async payment event still unpaid", types.WebhookEventTypeCheckoutSessionAsyncPaymentSucceeded, "complete", "unpaid", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := NewHandler(nil, nil, nil, nil, nil, nil, nil, nil, logger.NewNoopLogger())
			fakeCheckout := &fakeCheckoutSessionServiceForStripe{
				session: &dto.CheckoutSessionResponse{ID: "cs_test_session_1", CheckoutStatus: types.CheckoutStatusPending},
			}
			raw, err := json.Marshal(map[string]any{
				"id":             "cs_test_stripe_1",
				"object":         "checkout.session",
				"status":         tt.status,
				"payment_status": tt.paymentStatus,
				"payment_intent": "pi_test_123",
				"metadata":       map[string]string{"flexprice_payment_id": "pay_001"},
			})
			require.NoError(t, err)
			event := &stripeapi.Event{
				ID:   "evt_test_1",
				Type: stripeapi.EventType(tt.eventType),
				Data: &stripeapi.EventData{Raw: raw},
			}

			err = handler.HandleWebhookEvent(context.Background(), event, "env_test",
				&ServiceDependencies{CheckoutSessionService: fakeCheckout})

			require.NoError(t, err)
			if tt.wantSettled {
				assert.Equal(t, []string{"cs_test_session_1"}, fakeCheckout.completeCalls)
			} else {
				assert.Empty(t, fakeCheckout.completeCalls)
			}
		})
	}
}
