package service

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// A provider mark-paid queued after a commit reads the invoice again: one an undo reopened meanwhile is not paid.
func TestStillPaidReadsTheStoredStatus(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_still_paid"), "env_still_paid")
	repo := testutil.NewInMemoryInvoiceStore()
	s := &invoiceService{ServiceParams: ServiceParams{InvoiceRepo: repo, Logger: logger.NewNoopLogger()}}
	inv := &invoice.Invoice{
		ID: "inv_still_paid", CustomerID: "cust_1", Currency: "usd", InvoiceStatus: types.InvoiceStatusFinalized,
		PaymentStatus: types.PaymentStatusSucceeded, AmountDue: decimal.NewFromInt(50), AmountPaid: decimal.NewFromInt(50),
		EnvironmentID: "env_still_paid", BaseModel: types.GetDefaultBaseModel(ctx),
	}
	require.NoError(t, repo.Create(ctx, inv))
	require.True(t, s.stillPaid(ctx, inv.ID))

	inv.PaymentStatus, inv.AmountPaid, inv.AmountRemaining = types.PaymentStatusPending, decimal.Zero, decimal.NewFromInt(50)
	require.NoError(t, repo.Update(ctx, inv))
	require.False(t, s.stillPaid(ctx, inv.ID), "reopened by an undo")
	require.False(t, s.stillPaid(ctx, "inv_missing"), "an invoice that cannot be read dispatches nothing")
}
