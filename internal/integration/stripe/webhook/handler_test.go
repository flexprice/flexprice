package webhook

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/flexprice/flexprice/internal/metrics/metricstest"
	stripeapi "github.com/stripe/stripe-go/v82"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/connection"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/integration/stripe"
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

type customerSyncConnectionRepo struct {
	connection.Repository
	config *types.EntitySyncConfig
}

func (r customerSyncConnectionRepo) GetByProvider(_ context.Context, provider types.SecretProvider) (*connection.Connection, error) {
	return &connection.Connection{ID: "conn_001", ProviderType: provider, SyncConfig: &types.SyncConfig{Customer: r.config}}, nil
}

type fakeCustomerServiceForStripe struct {
	interfaces.CustomerService
	created []string
}

func (s *fakeCustomerServiceForStripe) CreateCustomer(_ context.Context, req dto.CreateCustomerRequest) (*dto.CustomerResponse, error) {
	s.created = append(s.created, req.ExternalID)
	return dto.EmptyCustomerResponse(), nil
}

func (s *fakeCustomerServiceForStripe) GetCustomerByLookupKey(_ context.Context, key string) (*dto.CustomerResponse, error) {
	return nil, ierr.NewError("customer not found").Mark(ierr.ErrNotFound)
}

func TestHandleCustomerCreated_FollowsCustomerInbound(t *testing.T) {
	tests := []struct {
		name        string
		config      *types.EntitySyncConfig
		wantCreated []string
	}{
		{name: "inbound on imports", config: &types.EntitySyncConfig{Inbound: true}, wantCreated: []string{"cus_001"}},
		{name: "inbound off skips", config: &types.EntitySyncConfig{Outbound: true}},
		{name: "customer sync never configured skips"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := customerSyncConnectionRepo{config: tt.config}
			log := logger.NewNoopLogger()
			customers := &fakeCustomerServiceForStripe{}
			h := &Handler{
				connectionRepo: repo,
				customerSvc:    stripe.NewCustomerService(stripe.NewClient(repo, nil, log), nil, nil, nil, log),
				logger:         log,
			}

			err := h.HandleWebhookEvent(context.Background(), &stripeapi.Event{
				Type: "customer.created",
				Data: &stripeapi.EventData{Raw: json.RawMessage(`{"id":"cus_001","email":"billing@acme.test"}`)},
			}, "env_001", &ServiceDependencies{CustomerService: customers})

			require.NoError(t, err)
			assert.Equal(t, tt.wantCreated, customers.created)
		})
	}
}
