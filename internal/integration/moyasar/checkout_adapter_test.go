package moyasar

import (
	"context"
	"errors"
	"testing"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeCheckoutClient records the invoice calls the checkout adapter makes.
type fakeCheckoutClient struct {
	MoyasarClient
	created   []*CreateInvoiceRequest
	invoice   *CreateInvoiceResponse
	payment   *MoyasarPayment
	createErr error
	getErr    error
	cancelErr error
	cancelled []string
}

func (f *fakeCheckoutClient) CreateInvoice(ctx context.Context, req *CreateInvoiceRequest) (*CreateInvoiceResponse, error) {
	f.created = append(f.created, req)
	if f.createErr != nil {
		return nil, f.createErr
	}
	return &CreateInvoiceResponse{ID: "minv_1", URL: "https://checkout.moyasar.test/minv_1"}, nil
}

func (f *fakeCheckoutClient) GetInvoice(ctx context.Context, invoiceID string) (*CreateInvoiceResponse, error) {
	return f.invoice, f.getErr
}

func (f *fakeCheckoutClient) CancelInvoice(ctx context.Context, invoiceID string) (*CreateInvoiceResponse, error) {
	f.cancelled = append(f.cancelled, invoiceID)
	return f.invoice, f.cancelErr
}

func (f *fakeCheckoutClient) GetPayment(ctx context.Context, paymentID string) (*MoyasarPayment, error) {
	return f.payment, f.getErr
}

func TestCheckoutAdapter_CreatePaymentLink(t *testing.T) {
	expires := time.Date(2026, 11, 25, 10, 30, 0, 0, time.FixedZone("AST", 3*60*60))
	base := interfaces.CheckoutProviderRequest{
		InvoiceID:  "inv_1",
		CustomerID: "cust_1",
		PaymentID:  "pay_1",
		Amount:     decimal.RequireFromString("49.5"),
		Currency:   "sar",
		SuccessURL: "https://app.test/ok",
		FailureURL: "https://app.test/fail",
		Metadata:   map[string]string{"ext_id": "in:t1"},
		ExpiresAt:  &expires,
	}

	tests := []struct {
		name        string
		mutate      func(r *interfaces.CheckoutProviderRequest)
		wantAmount  int
		wantCurr    string
		wantBackURL string
		wantExpiry  string
		wantErr     bool
	}{
		{
			name:        "sar_invoice_in_halalah_with_ids_stamped",
			wantAmount:  4950,
			wantCurr:    "SAR",
			wantBackURL: "https://app.test/fail",
			wantExpiry:  "2026-11-25T07:30:00Z",
		},
		{
			name:        "cancel_url_preferred_as_back_url",
			mutate:      func(r *interfaces.CheckoutProviderRequest) { r.CancelURL = "https://app.test/cancel" },
			wantAmount:  4950,
			wantCurr:    "SAR",
			wantBackURL: "https://app.test/cancel",
			wantExpiry:  "2026-11-25T07:30:00Z",
		},
		{
			name: "missing_currency_defaults_to_sar_and_no_expiry",
			mutate: func(r *interfaces.CheckoutProviderRequest) {
				r.Currency = ""
				r.ExpiresAt = nil
			},
			wantAmount:  4950,
			wantCurr:    "SAR",
			wantBackURL: "https://app.test/fail",
		},
		{
			name:    "zero_amount_rejected",
			mutate:  func(r *interfaces.CheckoutProviderRequest) { r.Amount = decimal.Zero },
			wantErr: true,
		},
		{
			name: "three_decimal_currency_uses_its_own_unit",
			mutate: func(r *interfaces.CheckoutProviderRequest) {
				r.Currency = "kwd"
			},
			wantAmount:  49500,
			wantCurr:    "KWD",
			wantBackURL: "https://app.test/fail",
			wantExpiry:  "2026-11-25T07:30:00Z",
		},
		{
			name:    "missing_payment_id_rejected",
			mutate:  func(r *interfaces.CheckoutProviderRequest) { r.PaymentID = "" },
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := base
			req.Metadata = map[string]string{"ext_id": "in:t1"}
			if tt.mutate != nil {
				tt.mutate(&req)
			}
			client := &fakeCheckoutClient{}
			adapter := &CheckoutAdapter{Client: client, Logger: logger.NewNoopLogger()}

			resp, err := adapter.CreatePaymentLink(context.Background(), req)
			if tt.wantErr {
				require.Error(t, err)
				assert.True(t, ierr.IsValidation(err), "got %v", err)
				assert.Empty(t, client.created)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, "minv_1", resp.ProviderSessionID)
			assert.Equal(t, types.PaymentActionTypePaymentLink, resp.NextAction.Type)
			assert.Equal(t, "https://checkout.moyasar.test/minv_1", resp.NextAction.URL)

			require.Len(t, client.created, 1)
			got := client.created[0]
			assert.Equal(t, tt.wantAmount, got.Amount)
			assert.Equal(t, tt.wantCurr, got.Currency)
			assert.Equal(t, "https://app.test/ok", got.SuccessURL)
			assert.Equal(t, tt.wantBackURL, got.BackURL)
			assert.Equal(t, tt.wantExpiry, got.ExpiredAt)
			assert.Equal(t, map[string]string{
				"ext_id":                "in:t1",
				"flexprice_payment_id":  "pay_1",
				"flexprice_invoice_id":  "inv_1",
				"flexprice_customer_id": "cust_1",
			}, got.Metadata)
		})
	}
}

func TestCheckoutAdapter_GatewayErrorsReturned(t *testing.T) {
	ctx := context.Background()
	down := errors.New("moyasar unavailable")
	adapter := &CheckoutAdapter{Client: &fakeCheckoutClient{createErr: down, getErr: down}, Logger: logger.NewNoopLogger()}

	_, err := adapter.CreatePaymentLink(ctx, interfaces.CheckoutProviderRequest{InvoiceID: "inv_1", PaymentID: "pay_1", Amount: decimal.NewFromInt(1), Currency: "SAR"})
	require.ErrorIs(t, err, down)
	_, err = adapter.FetchPaymentState(ctx, interfaces.PaymentStateRequest{GatewayPaymentID: "mpay_1"})
	require.ErrorIs(t, err, down)
	_, err = adapter.FetchPaymentState(ctx, interfaces.PaymentStateRequest{GatewayTrackingID: "minv_1"})
	require.ErrorIs(t, err, down)
	_, err = adapter.FetchPaymentState(ctx, interfaces.PaymentStateRequest{})
	assert.True(t, ierr.IsValidation(err), "got %v", err)
}

func TestCheckoutAdapter_NotConfigured(t *testing.T) {
	ctx := context.Background()
	adapter := &CheckoutAdapter{}

	_, err := adapter.CreatePaymentLink(ctx, interfaces.CheckoutProviderRequest{})
	assert.True(t, ierr.IsNotImplemented(err), "got %v", err)
	_, err = adapter.FetchPaymentState(ctx, interfaces.PaymentStateRequest{})
	assert.True(t, ierr.IsNotImplemented(err), "got %v", err)
	_, err = adapter.ExpirePaymentLink(ctx, interfaces.ExpirePaymentLinkRequest{})
	assert.True(t, ierr.IsNotImplemented(err), "got %v", err)
}

func TestCheckoutAdapter_FetchPaymentState(t *testing.T) {
	tests := []struct {
		name          string
		req           interfaces.PaymentStateRequest
		invoice       *CreateInvoiceResponse
		payment       *MoyasarPayment
		wantStatus    types.PaymentStatus
		wantPaymentID string
		wantFailedIDs []string
		wantErr       bool
	}{
		{
			name: "declined_attempt_is_reported_and_stays_pending",
			req:  interfaces.PaymentStateRequest{GatewayTrackingID: "minv_1"},
			invoice: &CreateInvoiceResponse{ID: "minv_1", Status: "initiated", Payments: []MoyasarPayment{
				{ID: "mpay_declined", Status: "failed"},
				{ID: "mpay_started", Status: "initiated"},
			}},
			wantFailedIDs: []string{"mpay_declined"},
		},
		{
			name:       "open_invoice_is_pending",
			req:        interfaces.PaymentStateRequest{GatewayTrackingID: "minv_1"},
			invoice:    &CreateInvoiceResponse{ID: "minv_1", Status: "initiated"},
			wantStatus: "",
		},
		{
			name: "paid_invoice_reports_the_paid_attempt",
			req:  interfaces.PaymentStateRequest{GatewayTrackingID: "minv_1"},
			invoice: &CreateInvoiceResponse{ID: "minv_1", Status: "paid", Payments: []MoyasarPayment{
				{ID: "mpay_declined", Status: "failed"},
				{ID: "mpay_ok", Status: "paid"},
			}},
			wantStatus:    types.PaymentStatusSucceeded,
			wantPaymentID: "mpay_ok",
			wantFailedIDs: []string{"mpay_declined"},
		},
		{
			name:       "expired_invoice_fails",
			req:        interfaces.PaymentStateRequest{GatewayTrackingID: "minv_1"},
			invoice:    &CreateInvoiceResponse{ID: "minv_1", Status: "expired"},
			wantStatus: types.PaymentStatusFailed,
		},
		{
			name:       "refunded_invoice_fails",
			req:        interfaces.PaymentStateRequest{GatewayTrackingID: "minv_1"},
			invoice:    &CreateInvoiceResponse{ID: "minv_1", Status: "refunded"},
			wantStatus: types.PaymentStatusFailed,
		},
		{
			name:       "voided_invoice_fails",
			req:        interfaces.PaymentStateRequest{GatewayTrackingID: "minv_1"},
			invoice:    &CreateInvoiceResponse{ID: "minv_1", Status: "voided"},
			wantStatus: types.PaymentStatusFailed,
		},
		{
			name:    "unknown_invoice_status_errors",
			req:     interfaces.PaymentStateRequest{GatewayTrackingID: "minv_1"},
			invoice: &CreateInvoiceResponse{ID: "minv_1", Status: "mystery"},
			wantErr: true,
		},
		{
			name:          "known_payment_is_read_directly",
			req:           interfaces.PaymentStateRequest{GatewayPaymentID: "mpay_ok", GatewayTrackingID: "minv_1"},
			payment:       &MoyasarPayment{ID: "mpay_ok", InvoiceID: "minv_1", Status: "captured", Amount: 10000, CapturedAmount: 10000},
			wantStatus:    types.PaymentStatusSucceeded,
			wantPaymentID: "mpay_ok",
		},
		{
			name:          "partial_capture_is_pending",
			req:           interfaces.PaymentStateRequest{GatewayPaymentID: "mpay_1", GatewayTrackingID: "minv_1"},
			payment:       &MoyasarPayment{ID: "mpay_1", InvoiceID: "minv_1", Status: "captured", Amount: 10000, CapturedAmount: 1000},
			wantPaymentID: "mpay_1",
		},
		{
			name:    "payment_of_another_checkout_does_not_settle_this_one",
			req:     interfaces.PaymentStateRequest{GatewayPaymentID: "mpay_other", GatewayTrackingID: "minv_1"},
			payment: &MoyasarPayment{ID: "mpay_other", InvoiceID: "minv_2", Status: "paid"},
			invoice: &CreateInvoiceResponse{ID: "minv_1", Status: "initiated"},
		},
		{
			name:    "own_paid_invoice_settles_despite_a_foreign_payment_id",
			req:     interfaces.PaymentStateRequest{GatewayPaymentID: "mpay_other", GatewayTrackingID: "minv_1"},
			payment: &MoyasarPayment{ID: "mpay_other", Status: "paid"},
			invoice: &CreateInvoiceResponse{ID: "minv_1", Status: "paid", Payments: []MoyasarPayment{
				{ID: "mpay_ok", Status: "paid"},
			}},
			wantStatus:    types.PaymentStatusSucceeded,
			wantPaymentID: "mpay_ok",
		},
		{
			name:          "authorized_payment_is_pending",
			req:           interfaces.PaymentStateRequest{GatewayPaymentID: "mpay_1"},
			payment:       &MoyasarPayment{ID: "mpay_1", Status: "authorized"},
			wantStatus:    "",
			wantPaymentID: "mpay_1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			adapter := &CheckoutAdapter{
				Client: &fakeCheckoutClient{invoice: tt.invoice, payment: tt.payment},
				Logger: logger.NewNoopLogger(),
			}

			got, err := adapter.FetchPaymentState(context.Background(), tt.req)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantStatus, got.Status)
			assert.Equal(t, tt.wantPaymentID, got.GatewayPaymentID)
			assert.Equal(t, tt.wantFailedIDs, got.FailedGatewayPaymentIDs)
		})
	}
}

func TestCheckoutAdapter_ExpirePaymentLink(t *testing.T) {
	refused := errors.New("invoice cannot be canceled")

	tests := []struct {
		name            string
		cancelErr       error
		getErr          error
		invoiceStatus   string
		wantAlreadyPaid bool
		wantErr         bool
	}{
		{name: "cancelled"},
		{name: "already_paid", cancelErr: refused, invoiceStatus: "paid", wantAlreadyPaid: true},
		{name: "already_closed", cancelErr: refused, invoiceStatus: "canceled"},
		{name: "already_refunded", cancelErr: refused, invoiceStatus: "refunded"},
		{name: "already_voided", cancelErr: refused, invoiceStatus: "voided"},
		{name: "state_unknown_after_refusal", cancelErr: refused, getErr: errors.New("moyasar unavailable"), wantErr: true},
		{name: "still_open_after_refusal", cancelErr: refused, invoiceStatus: "initiated", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeCheckoutClient{
				cancelErr: tt.cancelErr,
				getErr:    tt.getErr,
				invoice:   &CreateInvoiceResponse{ID: "minv_1", Status: tt.invoiceStatus},
			}
			adapter := &CheckoutAdapter{Client: client, Logger: logger.NewNoopLogger()}

			got, err := adapter.ExpirePaymentLink(context.Background(), interfaces.ExpirePaymentLinkRequest{GatewayTrackingID: "minv_1"})
			assert.Equal(t, []string{"minv_1"}, client.cancelled)
			if tt.wantErr {
				require.ErrorIs(t, err, refused)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantAlreadyPaid, got.AlreadyPaid)
		})
	}
}

func TestCheckoutAdapter_SavedCardsNotSupported(t *testing.T) {
	adapter := &CheckoutAdapter{Client: &fakeCheckoutClient{}, Logger: logger.NewNoopLogger()}

	_, err := adapter.CreateAuthorizationLink(context.Background(), interfaces.AuthorizationLinkRequest{})
	assert.True(t, ierr.IsNotImplemented(err), "got %v", err)

	_, charged, err := adapter.TryAutoChargingSavedMethod(context.Background(), interfaces.AuthorizationLinkRequest{})
	assert.False(t, charged)
	assert.True(t, ierr.IsNotImplemented(err), "got %v", err)

	has, err := adapter.HasAutoChargeableMethod(context.Background(), interfaces.HasAutoChargeableMethodRequest{})
	require.NoError(t, err)
	assert.False(t, has)
}
