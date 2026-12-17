package razorpay

import (
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/stretchr/testify/require"
)

func TestValidateExternalPaymentForInvoice(t *testing.T) {
	invoiceResp := &dto.InvoiceResponse{Invoice: invoice.Invoice{ID: "inv_1", Currency: "inr"}}

	tests := []struct {
		name    string
		payment map[string]interface{}
		wantErr bool
	}{
		{name: "matching currency", payment: map[string]interface{}{"amount": float64(50000), "currency": "INR"}},
		{name: "zero amount", payment: map[string]interface{}{"amount": float64(0), "currency": "INR"}, wantErr: true},
		{name: "missing amount", payment: map[string]interface{}{"currency": "INR"}, wantErr: true},
		{name: "different currency", payment: map[string]interface{}{"amount": float64(50000), "currency": "USD"}, wantErr: true},
		{name: "missing currency", payment: map[string]interface{}{"amount": float64(50000)}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateExternalPaymentForInvoice(tt.payment, invoiceResp)

			if !tt.wantErr {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			require.True(t, ierr.IsValidation(err))
		})
	}
}
