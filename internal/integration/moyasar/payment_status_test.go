package moyasar

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetPaymentStatus_ToFlexprice(t *testing.T) {
	tests := []struct {
		name     string
		status   string
		captured int
		want     types.PaymentStatus
		wantErr  bool
	}{
		{name: "paid", status: "paid", want: types.PaymentStatusSucceeded},
		{name: "captured_in_full", status: "captured", captured: 10000, want: types.PaymentStatusSucceeded},
		{name: "partial_capture_is_still_pending", status: "captured", captured: 1000},
		{name: "failed", status: "failed", want: types.PaymentStatusFailed},
		{name: "unmapped", status: "authorized", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeCheckoutClient{payment: &MoyasarPayment{
				ID: "mpay_1", Status: tt.status, Amount: 10000, CapturedAmount: tt.captured, Currency: "SAR",
			}}
			svc := NewPaymentService(client, nil, nil, nil, logger.NewNoopLogger())

			resp, err := svc.GetPaymentStatus(context.Background(), "mpay_1")
			require.NoError(t, err)

			got, err := resp.ToFlexpricePaymentStatus()
			assert.Equal(t, tt.wantErr, err != nil, "err: %v", err)
			assert.Equal(t, tt.want, got)
		})
	}
}
