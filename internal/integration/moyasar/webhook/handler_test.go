package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/integration/moyasar"
	"github.com/flexprice/flexprice/internal/integration/payments"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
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
	payment      *dto.PaymentResponse
	updateCalls  []dto.UpdatePaymentRequest
	updateErr    error
	existsChecks []string
}

func (s *fakePaymentService) GetPayment(_ context.Context, _ dto.GetPaymentRequest) (*dto.PaymentResponse, error) {
	return s.payment, nil
}

func (s *fakePaymentService) RecordAttempt(_ context.Context, _ string, _ dto.RecordAttemptRequest) error {
	return nil
}

func (s *fakePaymentService) UpdatePayment(_ context.Context, _ string, req dto.UpdatePaymentRequest) (*dto.PaymentResponse, error) {
	s.updateCalls = append(s.updateCalls, req)
	return s.payment, s.updateErr
}

type fakeInvoiceService struct {
	interfaces.InvoiceService
	reconciled []decimal.Decimal
}

func (s *fakeInvoiceService) ReconcilePaymentStatus(_ context.Context, req dto.ReconcilePaymentStatusRequest) error {
	amount := req.Amount
	s.reconciled = append(s.reconciled, *amount)
	return nil
}

func (s *fakeInvoiceService) GetInvoice(_ context.Context, id string) (*dto.InvoiceResponse, error) {
	return &dto.InvoiceResponse{Invoice: invoice.Invoice{ID: id}}, nil
}

func (s *fakeInvoiceService) UpdateInvoice(_ context.Context, _ string, _ dto.UpdateInvoiceRequest) (*dto.InvoiceResponse, error) {
	return &dto.InvoiceResponse{}, nil
}

type fakeMoyasarClient struct {
	moyasar.MoyasarClient
	voidErr   error
	refundErr error
	voided    []string
	refunded  []string
	conn      *connection.Connection
}

func (c *fakeMoyasarClient) VoidPayment(_ context.Context, paymentID string) (*moyasar.MoyasarPayment, error) {
	if c.voidErr != nil {
		return nil, c.voidErr
	}
	c.voided = append(c.voided, paymentID)
	return &moyasar.MoyasarPayment{ID: paymentID, Status: "voided"}, nil
}

func (c *fakeMoyasarClient) RefundPayment(_ context.Context, paymentID string, _ int) (*moyasar.RefundPaymentResponse, error) {
	c.refunded = append(c.refunded, paymentID)
	if c.refundErr != nil {
		return nil, c.refundErr
	}
	return &moyasar.RefundPaymentResponse{}, nil
}

func TestHandlePaymentPaid_RetryAfterUpdateFailure(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_test"), "env_test")
	paymentSvc := &fakePaymentService{payment: &dto.PaymentResponse{
		ID:              "pay_flex_001",
		Amount:          decimal.NewFromInt(1),
		Currency:        "SAR",
		PaymentStatus:   types.PaymentStatusPending,
		DestinationType: types.PaymentDestinationTypeCustomer,
	}}
	client := &fakeMoyasarClient{}
	lifecycle := payments.NewPaymentLifecycle(paymentSvc, nil, logger.NewNoopLogger())
	h := NewHandler(client, nil, nil, nil, lifecycle, logger.NewNoopLogger())
	payment := &moyasar.MoyasarPayment{
		ID:       "moy_001",
		Status:   "paid",
		Amount:   100,
		Currency: "SAR",
		Metadata: map[string]string{"flexprice_payment_id": paymentSvc.payment.ID},
	}
	deliver := func() error {
		return h.handlePaymentPaid(ctx, payment, "env_test", &ServiceDependencies{PaymentService: paymentSvc})
	}

	paymentSvc.updateErr = errors.New("lock timeout")
	require.Error(t, deliver())
	require.Empty(t, client.voided)
	require.Empty(t, client.refunded)

	paymentSvc.updateErr = nil
	require.NoError(t, deliver())
	require.Equal(t, []string{payment.ID}, client.voided)

	paymentSvc.payment.PaymentStatus = types.PaymentStatusVoided
	require.NoError(t, deliver())
	require.Equal(t, []string{payment.ID}, client.voided)
}

func TestHandlePaymentPaid_AmountCheck(t *testing.T) {
	tests := []struct {
		name          string
		destination   types.PaymentDestinationType
		expected      decimal.Decimal
		amount        int
		currency      string
		voidErr       error
		refundErr     error
		wantSettled   bool
		wantReconcile []decimal.Decimal
		wantVoided    []string
		wantRefunded  []string
	}{
		{name: "short invoice payment", destination: types.PaymentDestinationTypeInvoice, expected: decimal.NewFromInt(500), amount: 100, currency: "SAR", wantVoided: []string{"moy_001"}},
		{name: "wrong currency invoice payment", destination: types.PaymentDestinationTypeInvoice, expected: decimal.NewFromInt(500), amount: 50000, currency: "USD", wantVoided: []string{"moy_001"}},
		{name: "short tokenization payment", destination: types.PaymentDestinationTypeCustomer, expected: decimal.NewFromInt(1), amount: 1, currency: "SAR", wantVoided: []string{"moy_001"}},
		{
			name: "short payment refunded when void fails", destination: types.PaymentDestinationTypeInvoice, expected: decimal.NewFromInt(500), amount: 100, currency: "SAR",
			voidErr: errors.New("payment already settled"), wantRefunded: []string{"moy_001"},
		},
		{
			name: "short payment left unsettled when void and refund fail", destination: types.PaymentDestinationTypeInvoice, expected: decimal.NewFromInt(500), amount: 100, currency: "SAR",
			voidErr: errors.New("payment already settled"), refundErr: errors.New("moyasar unavailable"), wantRefunded: []string{"moy_001"},
		},
		{
			name: "matching invoice payment", destination: types.PaymentDestinationTypeInvoice, expected: decimal.NewFromInt(500), amount: 50000, currency: "SAR",
			wantSettled: true, wantReconcile: []decimal.Decimal{decimal.NewFromInt(500)},
		},
		{
			name: "matching tokenization payment", destination: types.PaymentDestinationTypeCustomer, expected: decimal.NewFromInt(1), amount: 100, currency: "SAR",
			wantSettled: true, wantVoided: []string{"moy_001"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_test"), "env_test")
			paymentSvc := &fakePaymentService{payment: &dto.PaymentResponse{
				ID:              "pay_flex_001",
				Amount:          tt.expected,
				Currency:        "SAR",
				PaymentStatus:   types.PaymentStatusPending,
				DestinationType: tt.destination,
				DestinationID:   "dest_001",
			}}
			invoiceSvc := &fakeInvoiceService{}
			client := &fakeMoyasarClient{voidErr: tt.voidErr, refundErr: tt.refundErr}
			lifecycle := payments.NewPaymentLifecycle(paymentSvc, invoiceSvc, logger.NewNoopLogger())
			h := NewHandler(client, nil, nil, nil, lifecycle, logger.NewNoopLogger())

			payment := &moyasar.MoyasarPayment{
				ID:       "moy_001",
				Status:   "paid",
				Amount:   tt.amount,
				Currency: tt.currency,
				Metadata: map[string]string{"flexprice_payment_id": "pay_flex_001"},
			}

			err := h.handlePaymentPaid(ctx, payment, "env_test", &ServiceDependencies{PaymentService: paymentSvc, InvoiceService: invoiceSvc})
			require.NoError(t, err)

			assert.Equal(t, tt.wantReconcile, invoiceSvc.reconciled)
			assert.Equal(t, tt.wantVoided, client.voided)
			assert.Equal(t, tt.wantRefunded, client.refunded)
			if !tt.wantSettled {
				assert.Empty(t, paymentSvc.updateCalls)
				return
			}
			require.NotEmpty(t, paymentSvc.updateCalls)
			assert.Equal(t, string(types.PaymentStatusSucceeded), *paymentSvc.updateCalls[0].PaymentStatus)
			assert.Equal(t, "moy_001", *paymentSvc.updateCalls[0].GatewayPaymentID)
		})
	}
}

// fakeMappingRepo returns the stored mappings that match the filter's provider entity, entity type and connection.
type fakeMappingRepo struct {
	entityintegrationmapping.Repository
	mappings []*entityintegrationmapping.EntityIntegrationMapping
}

func (r *fakeMappingRepo) List(_ context.Context, f *types.EntityIntegrationMappingFilter) ([]*entityintegrationmapping.EntityIntegrationMapping, error) {
	var out []*entityintegrationmapping.EntityIntegrationMapping
	for _, m := range r.mappings {
		if m.EntityType != f.EntityType || m.ProviderEntityID != f.ProviderEntityIDs[0] || *m.ConnectionID != f.ConnectionID {
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

type fakeCheckoutSessionService struct {
	interfaces.CheckoutSessionService
	session     *dto.CheckoutSessionResponse
	completeErr error
	completed   []string
	// statusOnWriter is the status the session has on the writer once completing it was refused.
	statusOnWriter types.CheckoutStatus
}

func (s *fakeCheckoutSessionService) GetByPaymentID(_ context.Context, paymentID string) (*dto.CheckoutSessionResponse, error) {
	if lo.FromPtr(s.session.CheckoutPaymentID) != paymentID {
		return nil, nil
	}
	return s.session, nil
}

func (s *fakeCheckoutSessionService) CompleteCheckoutSession(_ context.Context, sessionID string, result *types.CheckoutProviderResult) error {
	if s.completeErr != nil {
		return s.completeErr
	}
	s.completed = append(s.completed, sessionID+":"+result.ProviderPaymentIntentID)
	return nil
}

func TestHandlePaymentPaid_HostedInvoice(t *testing.T) {
	tests := []struct {
		name            string
		mappedEntity    types.IntegrationEntityType
		mappedEntityID  string
		sessionStatus   types.CheckoutStatus
		completeErr     error
		wantCompleted   []string
		wantVoided      []string
		wantInvoicePath bool
		statusOnWriter  types.CheckoutStatus
		moyasarStatus   moyasar.MoyasarPaymentStatus
		voidErr         error
		refundErr       error
		wantRefunded    []string
		wantErr         bool
		refundedAmount  int
	}{
		{
			name: "invoice opened by a checkout completes the pending session", mappedEntity: types.IntegrationEntityTypePayment, mappedEntityID: "pay_flex_001",
			sessionStatus: types.CheckoutStatusPending, wantCompleted: []string{"cs_001:moy_001"},
		},
		{
			name: "session the poll completed first is left as it is", mappedEntity: types.IntegrationEntityTypePayment, mappedEntityID: "pay_flex_001",
			sessionStatus: types.CheckoutStatusPending, completeErr: ierr.NewError("session already completed").Mark(ierr.ErrAlreadyExists),
			statusOnWriter: types.CheckoutStatusCompleted,
		},
		{
			name: "late payment on an expired session is returned", mappedEntity: types.IntegrationEntityTypePayment, mappedEntityID: "pay_flex_001",
			sessionStatus: types.CheckoutStatusExpired, wantVoided: []string{"moy_001"},
		},
		{
			name: "redelivery on a completed session changes nothing", mappedEntity: types.IntegrationEntityTypePayment, mappedEntityID: "pay_flex_001",
			sessionStatus: types.CheckoutStatusCompleted,
		},
		{
			name: "invoice opened by invoice sync takes the invoice path", mappedEntity: types.IntegrationEntityTypeInvoice, mappedEntityID: "inv_flex_001",
			sessionStatus: types.CheckoutStatusPending, wantInvoicePath: true,
		},
		{
			name: "late payment on a pending session past its deadline is returned", mappedEntity: types.IntegrationEntityTypePayment, mappedEntityID: "pay_flex_001",
			sessionStatus: types.CheckoutStatusPending, completeErr: ierr.NewError("checkout session expired").Mark(ierr.ErrAlreadyExists),
			wantVoided: []string{"moy_001"}, statusOnWriter: types.CheckoutStatusExpired,
		},
		{
			name: "late payment that cannot be returned fails the webhook", mappedEntity: types.IntegrationEntityTypePayment, mappedEntityID: "pay_flex_001",
			sessionStatus: types.CheckoutStatusExpired, voidErr: errors.New("payment already settled"), refundErr: errors.New("moyasar unavailable"),
			wantRefunded: []string{"moy_001"}, wantErr: true,
		},
		{
			name: "late payment already voided is not returned twice", mappedEntity: types.IntegrationEntityTypePayment, mappedEntityID: "pay_flex_001",
			sessionStatus: types.CheckoutStatusExpired, moyasarStatus: moyasar.MoyasarPaymentStatusVoided,
		},
		{
			name: "late payment already refunded is not returned twice", mappedEntity: types.IntegrationEntityTypePayment, mappedEntityID: "pay_flex_001",
			sessionStatus: types.CheckoutStatusExpired, moyasarStatus: moyasar.MoyasarPaymentStatusRefunded, refundedAmount: 10000,
		},
		{
			name: "late payment only partly refunded fails the webhook", mappedEntity: types.IntegrationEntityTypePayment, mappedEntityID: "pay_flex_001",
			sessionStatus: types.CheckoutStatusExpired, moyasarStatus: moyasar.MoyasarPaymentStatusRefunded, refundedAmount: 2000,
			voidErr: errors.New("only paid or authorized payments may be voided"), refundErr: errors.New("payment is already refunded"),
			wantRefunded: []string{"moy_001"}, wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_test"), "env_test")
			client := &fakeMoyasarClient{conn: &connection.Connection{ID: "conn_001"}, voidErr: tt.voidErr, refundErr: tt.refundErr}
			repo := &fakeMappingRepo{mappings: []*entityintegrationmapping.EntityIntegrationMapping{{
				EntityID:         tt.mappedEntityID,
				EntityType:       tt.mappedEntity,
				ProviderType:     string(types.CheckoutPaymentProviderMoyasar),
				ProviderEntityID: "moy_inv_001",
				ConnectionID:     lo.ToPtr("conn_001"),
			}}}
			sessions := &fakeCheckoutSessionService{
				session: &dto.CheckoutSessionResponse{
					ID:                "cs_001",
					CheckoutStatus:    tt.sessionStatus,
					CheckoutPaymentID: lo.ToPtr("pay_flex_001"),
				},
				completeErr:    tt.completeErr,
				statusOnWriter: tt.statusOnWriter,
			}
			paymentSvc := &fakePaymentService{}
			moyasarPaymentSvc := moyasar.NewPaymentService(client, nil, nil, logger.NewNoopLogger())
			h := NewHandler(client, moyasarPaymentSvc, repo, nil, nil, logger.NewNoopLogger())
			payment := &moyasar.MoyasarPayment{
				ID:             "moy_001",
				Status:         string(lo.CoalesceOrEmpty(tt.moyasarStatus, moyasar.MoyasarPaymentStatusPaid)),
				Amount:         10000,
				RefundedAmount: tt.refundedAmount,
				InvoiceID:      "moy_inv_001",
			}

			err := h.handlePaymentPaid(ctx, payment, "env_test", &ServiceDependencies{CheckoutSessionService: sessions, PaymentService: paymentSvc})

			require.Equal(t, tt.wantErr, err != nil, "error: %v", err)
			assert.Equal(t, tt.wantCompleted, sessions.completed)
			assert.Equal(t, tt.wantVoided, client.voided)
			assert.Equal(t, tt.wantRefunded, client.refunded)
			assert.Equal(t, tt.wantInvoicePath, len(paymentSvc.existsChecks) > 0)
		})
	}
}

// PaymentExistsByGatewayPaymentID reports every payment as already recorded, so the invoice path stops at its idempotency check.
func (s *fakePaymentService) PaymentExistsByGatewayPaymentID(_ context.Context, gatewayPaymentID string) (bool, error) {
	s.existsChecks = append(s.existsChecks, gatewayPaymentID)
	return true, nil
}

func (c *fakeMoyasarClient) GetConnection(_ context.Context) (*connection.Connection, error) {
	return c.conn, nil
}

// Get returns the session as the reader still sees it, unless the caller asks for the writer.
func (s *fakeCheckoutSessionService) Get(ctx context.Context, _ string) (*dto.CheckoutSessionResponse, error) {
	session := *s.session
	if types.ShouldForceWriter(ctx) {
		session.CheckoutStatus = s.statusOnWriter
	}
	return &session, nil
}
