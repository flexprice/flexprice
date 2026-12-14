package integrations

import (
	"testing"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
)

func TestMoyasarPaymentStatus(t *testing.T) {
	tests := []struct {
		status      MoyasarPaymentStatus
		wantSettled bool
		want        types.PaymentStatus
		wantErr     bool
	}{
		{status: MoyasarPaymentStatusPaid, wantSettled: true, want: types.PaymentStatusSucceeded},
		{status: MoyasarPaymentStatusCaptured, wantSettled: true, want: types.PaymentStatusSucceeded},
		{status: MoyasarPaymentStatusFailed, want: types.PaymentStatusFailed},
		{status: MoyasarPaymentStatusAuthorized, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(string(tt.status), func(t *testing.T) {
			assert.Equal(t, tt.wantSettled, tt.status.IsSettled())

			got, err := tt.status.ToFlexpricePaymentStatus()
			assert.Equal(t, tt.wantErr, err != nil)
			assert.Equal(t, tt.want, got)
		})
	}
}
