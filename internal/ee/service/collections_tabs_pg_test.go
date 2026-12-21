package service

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/collections"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// An invoice whose customer replied, still unanswered, is in Replies only: its status tab neither lists nor counts it.
func TestRepliedInvoiceLeavesItsStatusTab(t *testing.T) {
	raw, db, log := realPostgres(t)
	tenantID, envID := types.GenerateUUIDWithPrefix("tenant"), "env_tabs"
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), envID)
	t.Cleanup(func() {
		for _, table := range []string{"email_threads", "invoice_reminders", "invoices"} {
			_, _ = raw.Exec(`DELETE FROM `+table+` WHERE tenant_id = $1`, tenantID)
		}
	})
	now := time.Now().UTC()
	for _, id := range []string{"inv_replied", "inv_quiet", "inv_answered"} {
		_, err := raw.Exec(`INSERT INTO invoices (id, tenant_id, environment_id, status, created_at, updated_at, customer_id, invoice_type,
			currency, amount_due, amount_paid, amount_remaining, invoice_status, payment_status, due_date)
			VALUES ($1, $2, $3, 'published', $4, $4, 'cust_tabs', 'ONE_OFF', 'usd', 100, 0, 100, 'FINALIZED', 'PENDING', $5)`,
			id, tenantID, envID, now, now.Add(-5*24*time.Hour))
		require.NoError(t, err)
		_, err = raw.Exec(`INSERT INTO invoice_reminders (id, tenant_id, environment_id, status, created_at, updated_at, invoice_id, tone,
			subject, body, reminder_status, approved_at)
			VALUES ($1, $2, $3, 'published', $4, $4, $5, 'friendly', 's', 'b', 'approved', $6)`,
			"rem_"+id, tenantID, envID, now, id, now.Add(-2*24*time.Hour))
		require.NoError(t, err)
	}
	// One unanswered reply, and one the merchant answered.
	for id, replied := range map[string]bool{"inv_replied": true, "inv_answered": false} {
		_, err := raw.Exec(`INSERT INTO email_threads (id, tenant_id, environment_id, created_at, updated_at, invoice_id, provider,
			provider_thread_id, customer_replied, last_exchange_at)
			VALUES ($1, $2, $3, $4, $4, $5, 'nylas', $1, $6, $4)`, "thr_"+id, tenantID, envID, now.Add(-time.Hour), id, replied)
		require.NoError(t, err)
	}

	repo := entrepo.NewCollectionsRepository(db, log)
	q := collections.Query{AsOf: now}
	list := func(replied bool) []string {
		rows, _, err := repo.ListInvoicesWithReminders(ctx, q, collections.InvoiceFilter{
			Column: types.CollectionsColumnOverdue, Statuses: []types.ReminderStatus{types.ReminderStatusApproved}, Replied: &replied,
		}, 0, 50)
		require.NoError(t, err)
		return lo.Map(rows, func(r collections.InvoiceWithReminder, _ int) string { return r.InvoiceID })
	}
	require.ElementsMatch(t, []string{"inv_quiet", "inv_answered"}, list(false), "an answered reply goes back to its status tab")
	require.ElementsMatch(t, []string{"inv_replied"}, list(true))

	summary, err := repo.SummarizeReminders(ctx, q)
	require.NoError(t, err)
	require.Equal(t, 2, summary.Statuses[types.ReminderStatusApproved], "the status tab counts what it lists")
	require.Equal(t, 1, summary.Replies)
	require.Equal(t, 3, summary.InvoiceCount, "the overall count still covers every overdue invoice")
}
