package service

import (
	"testing"

	"github.com/flexprice/flexprice/internal/domain/invoice"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
)

func TestRejectFundedInvoiceReplacement(t *testing.T) {
	tests := []struct {
		name          string
		total         decimal.Decimal
		amountPaid    decimal.Decimal
		paymentStatus types.PaymentStatus
		wantRejected  bool
	}{
		{name: "unpaid", total: decimal.NewFromInt(10), paymentStatus: types.PaymentStatusPending},
		{name: "failed", total: decimal.NewFromInt(10), paymentStatus: types.PaymentStatusFailed},
		{name: "zero total marked succeeded at finalize", total: decimal.Zero, paymentStatus: types.PaymentStatusSucceeded},
		{name: "partial payment still pending", total: decimal.NewFromInt(10), amountPaid: decimal.NewFromInt(2), paymentStatus: types.PaymentStatusPending, wantRejected: true},
		{name: "succeeded", total: decimal.NewFromInt(10), amountPaid: decimal.NewFromInt(10), paymentStatus: types.PaymentStatusSucceeded, wantRejected: true},
		{name: "succeeded with nothing recorded paid", total: decimal.NewFromInt(10), paymentStatus: types.PaymentStatusSucceeded, wantRejected: true},
		{name: "overpaid", total: decimal.NewFromInt(10), amountPaid: decimal.NewFromInt(12), paymentStatus: types.PaymentStatusOverpaid, wantRejected: true},
		{name: "refunded", total: decimal.NewFromInt(10), amountPaid: decimal.NewFromInt(10), paymentStatus: types.PaymentStatusRefunded, wantRejected: true},
		{name: "partially refunded", total: decimal.NewFromInt(10), amountPaid: decimal.NewFromInt(10), paymentStatus: types.PaymentStatusPartiallyRefunded, wantRejected: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inv := &invoice.Invoice{
				ID:            "inv_guard",
				Total:         tt.total,
				AmountPaid:    tt.amountPaid,
				PaymentStatus: tt.paymentStatus,
			}

			err := rejectFundedInvoiceReplacement(inv)
			if !tt.wantRejected {
				assert.NoError(t, err)
				return
			}
			assert.True(t, ierr.IsInvalidOperation(err), "want invalid operation, got %v", err)
		})
	}
}
