package dto

import (
	"strings"
	"testing"

	cerrors "github.com/cockroachdb/errors"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

// A refused bank-transaction request says in plain words what to send, never the validator's field text.
func TestBankTransactionRequestsExplainWhatToSend(t *testing.T) {
	tests := []struct {
		name     string
		validate func() error
		wantHint string
	}{
		{"an ignore without a reason", (&BankTransactionReasonRequest{Reason: "  "}).Validate, "Give a reason"},
		{"a reason over 500 characters", (&BankTransactionReasonRequest{Reason: strings.Repeat("x", 501)}).Validate, "Keep the reason to 500 characters"},
		{"an unknown date order", (&PaymentImportRequest{DateOrder: types.StatementDateOrder("MDY")}).Validate, "date_order is DAY_FIRST or MONTH_FIRST"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.validate()
			require.True(t, ierr.IsValidation(err), "%v", err)
			require.Equal(t, tt.wantHint, cerrors.GetAllHints(err)[0])
		})
	}
}
