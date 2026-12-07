//go:build pgintegration

package ent_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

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

	invoices := []struct {
		id, paymentStatus, connectionID string
	}{
		{"inv_mapped_" + f.run, string(types.PaymentStatusPending), "conn_live_" + f.run},
		{"inv_unmapped_" + f.run, string(types.PaymentStatusPending), ""},
		{"inv_old_conn_" + f.run, string(types.PaymentStatusPending), "conn_gone_" + f.run},
		{"inv_paid_" + f.run, string(types.PaymentStatusSucceeded), "conn_live_" + f.run},
	}
	for _, inv := range invoices {
		f.insertInvoice(t, ctx, invSpec{
			id: inv.id, customer: "cust_" + f.run, currency: "usd", number: inv.id,
			invoiceStatus: string(types.InvoiceStatusFinalized), paymentStatus: inv.paymentStatus,
			total: 100, remaining: 100,
		})
		if inv.connectionID == "" {
			continue
		}
		_, err := writer.ExecContext(ctx,
			`INSERT INTO entity_integration_mappings (id, tenant_id, environment_id, status, created_at, updated_at,
			   entity_id, entity_type, provider_type, provider_entity_id, connection_id)
			 VALUES ($1,$2,$3,'published',now(),now(),$4,$5,$6,$7,$8)`,
			"map_"+inv.id, tenant, env, inv.id, string(types.IntegrationEntityTypeInvoice),
			string(types.SecretProviderPaddle), "txn_"+inv.id, inv.connectionID)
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
	require.Equal(t, []string{"inv_mapped_" + f.run}, got)
}
