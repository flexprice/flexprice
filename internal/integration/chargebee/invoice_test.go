package chargebee

import (
	"testing"

	"github.com/flexprice/flexprice/internal/domain/invoice"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestValidateWebhookPaymentForInvoice(t *testing.T) {
	inv := &invoice.Invoice{ID: "inv_1", Currency: "usd", AmountDue: decimal.NewFromInt(100)}

	tests := []struct {
		name     string
		amount   decimal.Decimal
		currency string
		wantErr  bool
	}{
		{name: "full payment", amount: decimal.NewFromInt(100), currency: "USD"},
		{name: "partial payment", amount: decimal.NewFromInt(40), currency: "USD"},
		{name: "zero amount", amount: decimal.Zero, currency: "USD", wantErr: true},
		{name: "negative amount", amount: decimal.NewFromInt(-5), currency: "USD", wantErr: true},
		{name: "different currency", amount: decimal.NewFromInt(100), currency: "EUR", wantErr: true},
		{name: "missing currency", amount: decimal.NewFromInt(100), currency: "", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateWebhookPaymentForInvoice(ChargebeeWebhookPaymentRequest{Amount: tt.amount, Currency: tt.currency}, inv)

			if !tt.wantErr {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			require.True(t, ierr.IsValidation(err))
		})
	}
}
