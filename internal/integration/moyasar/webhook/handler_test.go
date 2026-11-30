package webhook

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/integration/moyasar"
	"github.com/flexprice/flexprice/internal/integration/payments"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
