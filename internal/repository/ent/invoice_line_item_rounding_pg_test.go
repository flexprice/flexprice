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

func TestPG_GetRoundingBalances(t *testing.T) {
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
		name       string
		from, to   time.Time
		status     types.InvoiceStatus
		difference string
		env        string
		sub        string
		deleted    bool
		excluded   bool
		want       string
	}{
		{name: "earlier", from: month(1), to: month(2), difference: "0.003333333333333", want: "0.003333333333333"},
		{name: "later", from: month(4), to: month(5), difference: "-0.006666666666667", want: "-0.006666666666667"},
		{name: "ends as the billed one starts", from: month(2), to: month(3), difference: "0.001", want: "0.001"},
		{name: "a draft", from: month(1), to: month(2), status: types.InvoiceStatusDraft, difference: "0.002", want: "0.002"},
		{name: "a skipped invoice", from: month(1), to: month(2), status: types.InvoiceStatusSkipped, difference: "0.004", want: "0.004"},
		{name: "voided", from: month(1), to: month(2), status: types.InvoiceStatusVoided, difference: "0.005", want: "0"},
		{name: "deleted line", from: month(1), to: month(2), difference: "0.005", deleted: true, want: "0"},
		{name: "the billed period", from: month(3), to: month(4), difference: "0.005", want: "0"},
		{name: "inside the billed period", from: month(3).AddDate(0, 0, 5), to: month(3).AddDate(0, 0, 9), difference: "0.005", want: "0"},
		{name: "one-time, on the billed start", from: month(3), to: month(3), difference: "0.005", want: "0"},
		{name: "the invoice being computed", from: month(1), to: month(2), difference: "0.005", excluded: true, want: "0"},
		{name: "another environment", from: month(1), to: month(2), difference: "0.005", env: "_other", want: "0"},
		{name: "a subscription that is not asked for", from: month(1), to: month(2), difference: "0.005", sub: "sub_other", want: "0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lineCtx := types.SetEnvironmentID(ctx, types.GetEnvironmentID(ctx)+tt.env)
			charge := types.GenerateUUIDWithPrefix("sli")
			inv := &domaininvoice.Invoice{
				ID: types.GenerateUUIDWithPrefix("inv"), IdempotencyKey: &charge, CustomerID: "cust", Currency: "usd", InvoiceType: types.InvoiceTypeSubscription,
				InvoiceStatus: lo.CoalesceOrEmpty(tt.status, types.InvoiceStatusFinalized), PaymentStatus: types.PaymentStatusPending,
				EnvironmentID: types.GetEnvironmentID(lineCtx), BaseModel: types.GetDefaultBaseModel(lineCtx),
			}
			require.NoError(t, invoices.Create(lineCtx, inv))
			line := &domaininvoice.InvoiceLineItem{
				ID: types.GenerateUUIDWithPrefix("line"), InvoiceID: inv.ID, CustomerID: "cust", SubscriptionLineItemID: &charge,
				SubscriptionID: lo.ToPtr(lo.CoalesceOrEmpty(tt.sub, "sub")), Currency: "usd",
				PeriodStart: &tt.from, PeriodEnd: &tt.to, RoundingDifference: decimal.RequireFromString(tt.difference),
				EnvironmentID: types.GetEnvironmentID(lineCtx), BaseModel: types.GetDefaultBaseModel(lineCtx),
			}
			if tt.deleted {
				line.Status = types.StatusDeleted
			}
			require.NoError(t, lines.Create(lineCtx, line))

			balances, err := lines.GetRoundingBalances(ctx, []string{"sub", "sub_child"}, map[string][]types.Period{
				charge:         {{Start: month(3), End: month(4)}},
				charge + "_no": {{Start: month(1), End: month(2)}},
			}, lo.Ternary(tt.excluded, inv.ID, ""))
			require.NoError(t, err)
			require.Equal(t, tt.want, balances[charge].String())
			require.NotContains(t, balances, charge+"_no")
		})
	}
}
