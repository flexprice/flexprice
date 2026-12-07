//go:build pgintegration

package ent_test

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/logger"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/types"
)

// paid_at follows the payment status on update: an invoice no longer paid (a bank line's confirmation undone) loses it,
// while a paid invoice written from a struct without it keeps the stored one.
func TestInvoiceUpdatePaidAtFollowsThePaymentStatus(t *testing.T) {
	f := newReminderFixture(t)
	repo := entrepo.NewInvoiceRepository(f.client, logger.NewNoopLogger())
	customerID, invoiceID := "cust_pg_"+f.run, "inv_pg_"+f.run
	f.insertCustomer(t, f.ctx, customerSpec{id: customerID, name: "Paid At Co", email: "paid@example.com"})
	f.insertInvoice(t, f.ctx, invSpec{id: invoiceID, customer: customerID, currency: "usd", invoiceStatus: "FINALIZED",
		paymentStatus: string(types.PaymentStatusSucceeded), number: "PG-PAID-1", paidAt: f.at(-time.Hour), total: 50})
	_, err := f.client.Writer(f.ctx).ExecContext(f.ctx, `UPDATE invoices SET subtotal = 50, total = 50, total_tax = 0, total_discount = 0,
		adjustment_amount = 0, refunded_amount = 0, total_prepaid_credits_applied = 0 WHERE id = $1`, invoiceID)
	require.NoError(t, err)

	inv, err := repo.Get(f.ctx, invoiceID)
	require.NoError(t, err)
	inv.PaidAt = nil
	require.NoError(t, repo.Update(f.ctx, inv))
	stored, err := repo.Get(f.ctx, invoiceID)
	require.NoError(t, err)
	require.NotNil(t, stored.PaidAt, "a paid invoice keeps paid_at")

	stored.PaymentStatus, stored.PaidAt = types.PaymentStatusPending, nil
	stored.AmountPaid, stored.AmountRemaining = decimal.Zero, decimal.NewFromInt(50)
	require.NoError(t, repo.Update(f.ctx, stored))
	reopened, err := repo.Get(f.ctx, invoiceID)
	require.NoError(t, err)
	require.Nil(t, reopened.PaidAt, "an invoice no longer paid loses paid_at")
}
