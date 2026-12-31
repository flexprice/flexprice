package moyasar

import (
	"context"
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

type fakeCheckoutClient struct {
	MoyasarClient
	created   *CreateInvoiceRequest
	invoice   *CreateInvoiceResponse
	getErr    error
	cancelErr error
	canceled  string
}

func (c *fakeCheckoutClient) CreateInvoice(_ context.Context, req *CreateInvoiceRequest) (*CreateInvoiceResponse, error) {
	c.created = req
	return &CreateInvoiceResponse{ID: "moy_inv_001", URL: "https://checkout.moyasar.com/invoices/moy_inv_001", Status: "initiated"}, nil
}

func (c *fakeCheckoutClient) GetInvoice(_ context.Context, _ string) (*CreateInvoiceResponse, error) {
	return c.invoice, c.getErr
}

func TestCheckoutAdapter_CreatePaymentLink(t *testing.T) {
	expiresAt := time.Date(2026, 12, 25, 10, 30, 0, 0, time.FixedZone("AST", 3*60*60))

	tests := []struct {
		name         string
		amount       decimal.Decimal
		currency     string
		cancelURL    string
		wantAmount   int
		wantCurrency string
	}{
		{name: "sar amount is sent in halalah", amount: decimal.RequireFromString("99.99"), currency: "sar", wantAmount: 9999, wantCurrency: "SAR"},
		{name: "three-decimal currency uses its own precision", amount: decimal.RequireFromString("1.234"), currency: "KWD", wantAmount: 1234, wantCurrency: "KWD"},
		{name: "cancel url becomes the back button", amount: decimal.NewFromInt(10), currency: "SAR", cancelURL: "https://app.flexprice.io/cancel", wantAmount: 1000, wantCurrency: "SAR"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeCheckoutClient{}
			adapter := &CheckoutAdapter{
				Client:     client,
				PaymentSvc: NewPaymentService(client, nil, nil, logger.NewNoopLogger()),
			}

			resp, err := adapter.CreatePaymentLink(context.Background(), interfaces.CheckoutProviderRequest{
				InvoiceID:  "inv_001",
				CustomerID: "cust_001",
				PaymentID:  "pay_001",
				Amount:     tt.amount,
				Currency:   tt.currency,
				SuccessURL: "https://app.flexprice.io/success",
				FailureURL: "https://app.flexprice.io/failure",
				CancelURL:  tt.cancelURL,
				ExpiresAt:  &expiresAt,
			})
			require.NoError(t, err)

			assert.Equal(t, tt.wantAmount, client.created.Amount)
			assert.Equal(t, tt.wantCurrency, client.created.Currency)
			assert.Equal(t, "https://app.flexprice.io/success", client.created.SuccessURL)
			assert.Equal(t, tt.cancelURL, client.created.BackURL)
			assert.Equal(t, "2026-12-25T07:30:00Z", client.created.ExpiredAt)
			assert.Equal(t, "inv_001", client.created.Metadata["flexprice_invoice_id"])
			assert.Equal(t, "pay_001", client.created.Metadata["flexprice_payment_id"])

			assert.Equal(t, "moy_inv_001", resp.ProviderSessionID)
			assert.Equal(t, types.PaymentActionTypePaymentLink, resp.NextAction.Type)
			assert.Equal(t, "https://checkout.moyasar.com/invoices/moy_inv_001", resp.NextAction.URL)
			assert.Equal(t, &expiresAt, resp.ExpiresAt)
		})
	}
}

func TestCheckoutAdapter_FetchPaymentState(t *testing.T) {
	tests := []struct {
		name       string
		trackingID string
		invoice    *CreateInvoiceResponse
		wantState  *interfaces.PaymentState
	}{
		{
			name:       "paid invoice reports the payment that settled it",
			trackingID: "moy_inv_001",
			invoice: &CreateInvoiceResponse{Status: "paid", Payments: []MoyasarPayment{
				{ID: "moy_pay_1", Status: "failed"},
				{ID: "moy_pay_2", Status: "paid"},
			}},
			wantState: &interfaces.PaymentState{
				Status:                  types.PaymentStatusSucceeded,
				GatewayPaymentID:        "moy_pay_2",
				FailedGatewayPaymentIDs: []string{"moy_pay_1"},
			},
		},
		{
			name:       "declined attempt leaves the invoice payable",
			trackingID: "moy_inv_001",
			invoice:    &CreateInvoiceResponse{Status: "failed", Payments: []MoyasarPayment{{ID: "moy_pay_1", Status: "failed"}}},
			wantState:  &interfaces.PaymentState{FailedGatewayPaymentIDs: []string{"moy_pay_1"}},
		},
		{
			name:       "unfinished attempt is still pending",
			trackingID: "moy_inv_001",
			invoice:    &CreateInvoiceResponse{Status: "initiated", Payments: []MoyasarPayment{{ID: "moy_pay_1", Status: "initiated"}}},
			wantState:  &interfaces.PaymentState{},
		},
		{
			name:      "checkout with no hosted invoice recorded is not checked",
			wantState: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			adapter := &CheckoutAdapter{Client: &fakeCheckoutClient{invoice: tt.invoice}}

			state, err := adapter.FetchPaymentState(context.Background(), interfaces.PaymentStateRequest{GatewayTrackingID: tt.trackingID})
			require.NoError(t, err)

			assert.Equal(t, tt.wantState, state)
		})
	}
}

func (c *fakeCheckoutClient) CancelInvoice(_ context.Context, invoiceID string) (*CreateInvoiceResponse, error) {
	c.canceled = invoiceID
	if c.cancelErr != nil {
		return nil, c.cancelErr
	}
	return &CreateInvoiceResponse{ID: invoiceID, Status: "canceled"}, nil
}

func TestCheckoutAdapter_ExpirePaymentLink(t *testing.T) {
	cancelErr := ierr.NewError("Cancel failed. The Invoice is already canceled.").Mark(ierr.ErrInternal)
	getErr := ierr.NewError("failed to get invoice from Moyasar").Mark(ierr.ErrInternal)

	tests := []struct {
		name      string
		cancelErr error
		invoice   *CreateInvoiceResponse
		getErr    error
		wantResp  *interfaces.ExpirePaymentLinkResponse
		wantErr   error
	}{
		{
			name:     "open hosted invoice is canceled",
			wantResp: &interfaces.ExpirePaymentLinkResponse{},
		},
		{
			name:      "already canceled invoice counts as closed",
			cancelErr: cancelErr,
			invoice:   &CreateInvoiceResponse{Status: "canceled"},
			wantResp:  &interfaces.ExpirePaymentLinkResponse{},
		},
		{
			name:      "expired invoice counts as closed",
			cancelErr: cancelErr,
			invoice:   &CreateInvoiceResponse{Status: "expired"},
			wantResp:  &interfaces.ExpirePaymentLinkResponse{},
		},
		{
			name:      "invoice paid before the cancel is reported as paid",
			cancelErr: cancelErr,
			invoice:   &CreateInvoiceResponse{Status: "paid"},
			wantResp:  &interfaces.ExpirePaymentLinkResponse{AlreadyPaid: true},
		},
		{
			name:      "invoice still payable after a failed cancel returns the cancel error",
			cancelErr: cancelErr,
			invoice:   &CreateInvoiceResponse{Status: "initiated"},
			wantErr:   cancelErr,
		},
		{
			name:      "failed read back returns the cancel error",
			cancelErr: cancelErr,
			getErr:    getErr,
			wantErr:   cancelErr,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeCheckoutClient{invoice: tt.invoice, getErr: tt.getErr, cancelErr: tt.cancelErr}
			adapter := &CheckoutAdapter{Client: client}

			resp, err := adapter.ExpirePaymentLink(context.Background(), interfaces.ExpirePaymentLinkRequest{
				GatewayTrackingID: "moy_inv_001",
				InvoiceID:         "inv_001",
			})

			assert.Equal(t, "moy_inv_001", client.canceled)
			assert.Equal(t, tt.wantErr, err)
			assert.Equal(t, tt.wantResp, resp)
		})
	}
}
