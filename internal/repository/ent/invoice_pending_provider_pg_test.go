//go:build pgintegration

package ent_test

import (
	"context"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	domaininvoice "github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/logger"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/types"
)

func TestListPendingInvoicesByProvider_OnlyMappedInvoices(t *testing.T) {
	f := newReminderFixture(t)
	ctx := f.ctx
	tenant, env := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	writer := f.client.Writer(ctx)

	t.Cleanup(func() {
		for _, table := range []string{"entity_integration_mappings", "connections"} {
			_, err := writer.ExecContext(context.Background(), "DELETE FROM "+table+" WHERE tenant_id = $1", tenant)
			require.NoError(t, err)
		}
	})

	f.insertCustomer(t, ctx, customerSpec{id: "cust_" + f.run, name: "c", email: "c@example.com"})

	connections := []struct{ id, status string }{
		{"conn_live_" + f.run, string(types.StatusPublished)},
		{"conn_gone_" + f.run, string(types.StatusArchived)},
	}
	for _, c := range connections {
		_, err := writer.ExecContext(ctx,
			`INSERT INTO connections (id, tenant_id, environment_id, status, created_at, updated_at, name, provider_type)
			 VALUES ($1,$2,$3,$4,now(),now(),'paddle',$5)`,
			c.id, tenant, env, c.status, string(types.SecretProviderPaddle))
		require.NoError(t, err)
	}

	// Empty connectionID on a mapped invoice is a legacy NULL.
	invoices := []struct {
		id, paymentStatus, connectionID string
		mapped                          bool
	}{
		{"inv_mapped_" + f.run, string(types.PaymentStatusPending), "conn_live_" + f.run, true},
		{"inv_legacy_" + f.run, string(types.PaymentStatusPending), "", true},
		{"inv_unmapped_" + f.run, string(types.PaymentStatusPending), "", false},
		{"inv_old_conn_" + f.run, string(types.PaymentStatusPending), "conn_gone_" + f.run, true},
		{"inv_paid_" + f.run, string(types.PaymentStatusSucceeded), "conn_live_" + f.run, true},
	}
	for _, inv := range invoices {
		f.insertInvoice(t, ctx, invSpec{
			id: inv.id, customer: "cust_" + f.run, currency: "usd", number: inv.id,
			invoiceStatus: string(types.InvoiceStatusFinalized), paymentStatus: inv.paymentStatus,
			total: 100, remaining: 100,
		})
		if !inv.mapped {
			continue
		}
		var connectionID *string
		if inv.connectionID != "" {
			connectionID = &inv.connectionID
		}
		_, err := writer.ExecContext(ctx,
			`INSERT INTO entity_integration_mappings (id, tenant_id, environment_id, status, created_at, updated_at,
			   entity_id, entity_type, provider_type, provider_entity_id, connection_id)
			 VALUES ($1,$2,$3,'published',now(),now(),$4,$5,$6,$7,$8)`,
			"map_"+inv.id, tenant, env, inv.id, string(types.IntegrationEntityTypeInvoice),
			string(types.SecretProviderPaddle), "txn_"+inv.id, connectionID)
		require.NoError(t, err)
	}

	repo := entrepo.NewInvoiceRepository(f.client, nil)
	pending, err := repo.ListPendingInvoicesByProvider(ctx, types.SecretProviderPaddle)
	require.NoError(t, err)

	var got []string
	for _, p := range pending {
		if p.TenantID != tenant {
			continue
		}
		require.Equal(t, env, p.EnvironmentID)
		got = append(got, p.InvoiceID)
	}
	require.ElementsMatch(t, []string{"inv_mapped_" + f.run, "inv_legacy_" + f.run}, got)
}

func TestInvoiceLineItem_EveryWritePathStoresProduct(t *testing.T) {
	f := newReminderFixture(t)
	ctx := f.ctx
	t.Cleanup(func() {
		_, err := f.client.Writer(context.Background()).ExecContext(context.Background(),
			"DELETE FROM invoice_line_items WHERE tenant_id = $1", types.GetTenantID(ctx))
		require.NoError(t, err)
	})

	f.insertCustomer(t, ctx, customerSpec{id: "cust_" + f.run, name: "c", email: "c@example.com"})
	f.insertInvoice(t, ctx, invSpec{
		id: "inv_" + f.run, customer: "cust_" + f.run, currency: "usd", number: "inv_" + f.run,
		invoiceStatus: string(types.InvoiceStatusDraft), paymentStatus: string(types.PaymentStatusPending),
	})

	line := func(name string) *domaininvoice.InvoiceLineItem {
		return &domaininvoice.InvoiceLineItem{
			ID:            name + "_" + f.run,
			InvoiceID:     "inv_" + f.run,
			CustomerID:    "cust_" + f.run,
			Currency:      "usd",
			ProductID:     lo.ToPtr("prod_" + name),
			EnvironmentID: types.GetEnvironmentID(ctx),
			BaseModel:     types.GetDefaultBaseModel(ctx),
		}
	}
	invoices := entrepo.NewInvoiceRepository(f.client, logger.NewNoopLogger())
	lines := entrepo.NewInvoiceLineItemRepository(f.client, logger.NewNoopLogger())

	require.NoError(t, lines.Create(ctx, line("create")))
	require.NoError(t, lines.CreateBulk(ctx, []*domaininvoice.InvoiceLineItem{line("bulk")}))
	require.NoError(t, invoices.AddLineItems(ctx, "inv_"+f.run, []*domaininvoice.InvoiceLineItem{line("add")}))
	require.NoError(t, invoices.CreateWithLineItems(ctx, &domaininvoice.Invoice{
		ID:            "inv_with_lines_" + f.run,
		CustomerID:    "cust_" + f.run,
		InvoiceType:   types.InvoiceTypeOneOff,
		InvoiceStatus: types.InvoiceStatusDraft,
		PaymentStatus: types.PaymentStatusPending,
		Currency:      "usd",
		LineItems:     []*domaininvoice.InvoiceLineItem{line("with_invoice")},
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}))

	for _, name := range []string{"create", "bulk", "add", "with_invoice"} {
		got, err := lines.Get(ctx, name+"_"+f.run)
		require.NoError(t, err)
		require.Equal(t, lo.ToPtr("prod_"+name), got.ProductID, name)
	}

	updated := line("create")
	updated.ProductID = lo.ToPtr("prod_updated")
	require.NoError(t, lines.Update(ctx, updated))

	got, err := lines.Get(ctx, updated.ID)
	require.NoError(t, err)
	require.Equal(t, lo.ToPtr("prod_updated"), got.ProductID, "update")
}
