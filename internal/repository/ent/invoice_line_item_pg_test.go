//go:build pgintegration

package ent

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestGetBilledAmountsBySubscriptionLineItem_ExcludesInvoices(t *testing.T) {
	cfg, err := config.NewConfig()
	require.NoError(t, err)
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	clients, err := postgres.NewEntClients(cfg, log)
	require.NoError(t, err)
	client := postgres.NewClient(clients, log, nil)

	runID := types.GenerateUUIDWithPrefix("billed")
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_"+runID)
	tenantID, envID := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	lineID := "subs_line_" + runID
	paidID, unpaidID := "inv_paid_"+runID, "inv_unpaid_"+runID
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

	db := client.Writer(ctx)
	exec := func(query string, args ...any) {
		_, err := db.ExecContext(ctx, query, args...)
		require.NoError(t, err)
	}
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM invoice_line_items WHERE environment_id = $1`, envID)
		_, _ = db.ExecContext(ctx, `DELETE FROM invoices WHERE environment_id = $1`, envID)
	})

	rows := []struct {
		invoiceID string
		status    types.InvoiceStatus
		amount    int64
	}{
		{paidID, types.InvoiceStatusFinalized, 249},
		{unpaidID, types.InvoiceStatusDraft, -168},
	}
	for _, row := range rows {
		exec(`INSERT INTO invoices (id, tenant_id, environment_id, status, created_at, updated_at, customer_id, invoice_type,
		        invoice_status, payment_status, currency, amount_due, amount_paid, amount_remaining)
		      VALUES ($1, $2, $3, 'published', now(), now(), 'cust_x', 'SUBSCRIPTION', $4, 'PENDING', 'usd', 0, 0, 0)`,
			row.invoiceID, tenantID, envID, string(row.status))
		exec(`INSERT INTO invoice_line_items (id, tenant_id, environment_id, status, created_at, updated_at, invoice_id,
		        customer_id, subscription_line_item_id, amount, quantity, currency, period_start, period_end)
		      VALUES ($1, $2, $3, 'published', now(), now(), $4, 'cust_x', $5, $6, 1, 'usd', $7, $8)`,
			"line_"+row.invoiceID, tenantID, envID, row.invoiceID, lineID, row.amount, start, end)
	}

	repo := NewInvoiceLineItemRepository(client, log)
	tests := []struct {
		name     string
		exclude  []string
		credited int64
	}{
		{"nil exclusion counts every invoice", nil, 168},
		{"empty exclusion counts every invoice", []string{}, 168},
		{"excluded invoice is not counted", []string{unpaidID}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			billed, err := repo.GetBilledAmountsBySubscriptionLineItem(ctx, []string{lineID}, start.AddDate(0, 0, 10), tt.exclude)
			require.NoError(t, err)
			require.NotNil(t, billed[lineID])
			require.True(t, billed[lineID].Charged().Equal(decimal.NewFromInt(249)))
			require.True(t, billed[lineID].Credited().Equal(decimal.NewFromInt(tt.credited)), "credited %s", billed[lineID].Credited())
		})
	}
}
