//go:build pgintegration

package ent

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	domaininvoice "github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestPG_GetRoundingDifferences(t *testing.T) {
	cfg, err := config.NewConfig()
	require.NoError(t, err)
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	clients, err := postgres.NewEntClients(cfg, log)
	require.NoError(t, err)
	client := postgres.NewClient(clients, log, nil)
	ctx := newBillingTermFixture(t).ctx
	t.Cleanup(func() {
		for _, table := range []string{"invoice_line_items", "invoices"} {
			_, err := client.Writer(ctx).ExecContext(ctx, "DELETE FROM "+table+" WHERE environment_id LIKE $1 || '%'", types.GetEnvironmentID(ctx))
			require.NoError(t, err)
		}
		_ = client.Close()
	})
	invoices, lines := NewInvoiceRepository(client, log), NewInvoiceLineItemRepository(client, log)

	month := func(n int) time.Time { return time.Date(2026, time.Month(n), 1, 0, 0, 0, 0, time.UTC) }
	tests := []struct {
		name     string
		month    int
		status   types.InvoiceStatus
		env      string
		sub      string
		deleted  bool
		excluded bool
		counts   bool
	}{
		{name: "an earlier invoice", month: 1, counts: true},
		{name: "a later invoice", month: 5, counts: true},
		{name: "a draft", month: 1, status: types.InvoiceStatusDraft, counts: true},
		{name: "a skipped invoice", month: 1, status: types.InvoiceStatusSkipped, counts: true},
		{name: "a voided invoice", month: 1, status: types.InvoiceStatusVoided},
		{name: "a deleted line", month: 1, deleted: true},
		{name: "the period billed now", month: 3},
		{name: "the invoice being computed", month: 1, excluded: true},
		{name: "another environment", month: 1, env: "_other"},
		{name: "a subscription that is not asked for", month: 1, sub: "sub_other"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lineCtx := types.SetEnvironmentID(ctx, types.GetEnvironmentID(ctx)+tt.env)
			charge := types.GenerateUUIDWithPrefix("sli")
			inv := &domaininvoice.Invoice{
				ID: types.GenerateUUIDWithPrefix("inv"), IdempotencyKey: &charge, CustomerID: "cust", Currency: "usd",
				InvoiceType: types.InvoiceTypeSubscription, InvoiceStatus: lo.CoalesceOrEmpty(tt.status, types.InvoiceStatusFinalized),
				PaymentStatus: types.PaymentStatusPending, EnvironmentID: types.GetEnvironmentID(lineCtx), BaseModel: types.GetDefaultBaseModel(lineCtx),
			}
			require.NoError(t, invoices.Create(lineCtx, inv))
			for _, difference := range []*decimal.Decimal{lo.ToPtr(decimal.RequireFromString("0.003333333333333")), lo.ToPtr(decimal.RequireFromString("0.001")), nil} {
				line := &domaininvoice.InvoiceLineItem{
					ID: types.GenerateUUIDWithPrefix("line"), InvoiceID: inv.ID, CustomerID: "cust", SubscriptionLineItemID: &charge,
					SubscriptionID: lo.ToPtr(lo.CoalesceOrEmpty(tt.sub, "sub")), Currency: "usd",
					PeriodStart: lo.ToPtr(month(tt.month)), PeriodEnd: lo.ToPtr(month(tt.month + 1)), RoundingDifference: difference,
					EnvironmentID: types.GetEnvironmentID(lineCtx), BaseModel: types.GetDefaultBaseModel(lineCtx),
				}
				if tt.deleted {
					line.Status = types.StatusDeleted
				}
				require.NoError(t, lines.Create(lineCtx, line))
			}

			differences, err := lines.GetRoundingDifferences(ctx, domaininvoice.RoundingDifferencesRequest{
				SubscriptionIDs:          []string{"sub", "sub_child"},
				PeriodStartsByLineItemID: map[string][]time.Time{charge: {month(3)}, charge + "_no": {month(3)}},
				ExcludeInvoiceID:         lo.Ternary(tt.excluded, inv.ID, ""),
			})
			require.NoError(t, err)
			require.NotContains(t, differences, charge+"_no")
			require.Equal(t, lo.Ternary(tt.counts, "0.004333333333333", "0"), differences[charge].String())
		})
	}
}
