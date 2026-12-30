package collections

import (
	"context"
	"testing"
	"time"

	collectionsdomain "github.com/flexprice/flexprice/internal/domain/collections"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// An invoice whose customer replied, still unanswered, is in Replies only: its status tab neither lists nor counts it.
func TestRepliedInvoiceLeavesItsStatusTab(t *testing.T) {
	raw, db, log := testutil.RealPostgres(t)
	tenantID, envID := types.GenerateUUIDWithPrefix("tenant"), "env_tabs"
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), envID)

	t.Cleanup(func() {
		for _, table := range []string{"email_threads", "invoice_reminders", "invoices"} {
			_, err := raw.Exec(`DELETE FROM `+table+` WHERE tenant_id = $1 AND environment_id = $2`, tenantID, envID)
			require.NoError(t, err)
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
		_, err := raw.Exec(`INSERT INTO email_threads (id, tenant_id, environment_id, created_at, updated_at, entity_type, entity_id, provider,
			provider_thread_id, awaiting_reply, reply_count, last_reply_at)
			VALUES ($1, $2, $3, $4, $4, 'invoice', $5, 'nylas', $1, $6, 1, $4)`, "thr_"+id, tenantID, envID, now.Add(-time.Hour), id, replied)
		require.NoError(t, err)
	}

	repo := entrepo.NewCollectionsRepository(db, log)
	q := collectionsdomain.Query{AsOf: now}
	list := func(replied bool) []string {
		rows, _, err := repo.ListInvoicesWithReminders(ctx, q, collectionsdomain.InvoiceFilter{
			Column: types.CollectionsColumnOverdue, Statuses: []types.ReminderStatus{types.ReminderStatusApproved}, AwaitingReply: &replied,
		}, 0, 50)
		require.NoError(t, err)

		return lo.Map(rows, func(r collectionsdomain.InvoiceWithReminder, _ int) string { return r.InvoiceID })
	}
	require.ElementsMatch(t, []string{"inv_quiet", "inv_answered"}, list(false), "an answered reply goes back to its status tab")
	require.ElementsMatch(t, []string{"inv_replied"}, list(true))

	summary, err := repo.SummarizeReminders(ctx, q)
	require.NoError(t, err)
	require.Equal(t, 2, summary.Statuses[types.ReminderStatusApproved], "the status tab counts what it lists")
	require.Equal(t, 1, summary.Replies)
	require.Equal(t, 1, summary.RepliesAnswered, "the answered reply counts; the quiet invoice had none")
	require.Equal(t, 3, summary.InvoiceCount, "the overall count still covers every overdue invoice")
}

// A board row counts the customer's replies across the invoice's threads and shows the latest, as the threads keep them.
func TestBoardRowSumsRepliesAcrossThreads(t *testing.T) {
	raw, db, log := testutil.RealPostgres(t)
	tenantID, envID := types.GenerateUUIDWithPrefix("tenant"), "env_tabs_count"
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), envID)

	t.Cleanup(func() {
		for _, table := range []string{"email_threads", "invoices"} {
			_, err := raw.Exec(`DELETE FROM `+table+` WHERE tenant_id = $1 AND environment_id = $2`, tenantID, envID)
			require.NoError(t, err)
		}
	})

	now := time.Now().UTC().Truncate(time.Second)
	_, err := raw.Exec(`INSERT INTO invoices (id, tenant_id, environment_id, status, created_at, updated_at, customer_id, invoice_type,
		currency, amount_due, amount_paid, amount_remaining, invoice_status, payment_status, due_date)
		VALUES ('inv_count', $1, $2, 'published', $3, $3, 'cust_count', 'ONE_OFF', 'usd', 100, 0, 100, 'FINALIZED', 'PENDING', $4)`,
		tenantID, envID, now, now.Add(-5*24*time.Hour))
	require.NoError(t, err)

	for i, th := range []struct {
		id      string
		replies int
		last    time.Time
	}{{"thr_count_a", 2, now.Add(-3 * time.Hour)}, {"thr_count_b", 1, now.Add(-time.Hour)}} {
		_, err := raw.Exec(`INSERT INTO email_threads (id, tenant_id, environment_id, created_at, updated_at, entity_type, entity_id, provider,
			provider_thread_id, awaiting_reply, reply_count, last_reply_at)
			VALUES ($1, $2, $3, $4, $4, 'invoice', 'inv_count', 'nylas', $1, $5, $6, $7)`,
			th.id, tenantID, envID, now, i == 1, th.replies, th.last)
		require.NoError(t, err)
	}

	repo := entrepo.NewCollectionsRepository(db, log)
	rows, _, err := repo.ListInvoicesWithReminders(ctx, collectionsdomain.Query{AsOf: now}, collectionsdomain.InvoiceFilter{
		Column: types.CollectionsColumnOverdue, AwaitingReply: lo.ToPtr(true),
	}, 0, 50)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, 3, rows[0].ReplyCount)
	require.NotNil(t, rows[0].LastReplyAt)
	require.True(t, rows[0].LastReplyAt.Equal(now.Add(-time.Hour)), "the latest reply of either thread")
	rows, _, err = repo.ListInvoicesWithReminders(ctx, collectionsdomain.Query{AsOf: now}, collectionsdomain.InvoiceFilter{Column: types.CollectionsColumnOverdue}, 0, 50)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, 3, rows[0].ReplyCount, "the status tabs read the same counts")
}

// An invoice awaits a reply while any of its threads does, whichever was written in last, and is counted once as
// answered when none does.
func TestInvoiceAwaitsWhileAnyThreadAwaits(t *testing.T) {
	raw, db, log := testutil.RealPostgres(t)
	tenantID, envID := types.GenerateUUIDWithPrefix("tenant"), "env_tie"
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), envID)

	t.Cleanup(func() {
		for _, table := range []string{"email_threads", "invoice_reminders", "invoices"} {
			_, err := raw.Exec(`DELETE FROM `+table+` WHERE tenant_id = $1 AND environment_id = $2`, tenantID, envID)
			require.NoError(t, err)
		}
	})

	now := time.Now().UTC().Truncate(time.Second)
	_, err := raw.Exec(`INSERT INTO invoices (id, tenant_id, environment_id, status, created_at, updated_at, customer_id, invoice_type,
		currency, amount_due, amount_paid, amount_remaining, invoice_status, payment_status, due_date)
		VALUES ('inv_tie', $1, $2, 'published', $3, $3, 'cust_tie', 'ONE_OFF', 'usd', 100, 0, 100, 'FINALIZED', 'PENDING', $4)`,
		tenantID, envID, now, now.Add(-5*24*time.Hour))
	require.NoError(t, err)
	_, err = raw.Exec(`INSERT INTO invoice_reminders (id, tenant_id, environment_id, status, created_at, updated_at, invoice_id, tone,
		subject, body, reminder_status, approved_at)
		VALUES ('rem_tie', $1, $2, 'published', $3, $3, 'inv_tie', 'friendly', 's', 'b', 'approved', $4)`,
		tenantID, envID, now, now.Add(-2*24*time.Hour))
	require.NoError(t, err)
	// The earlier thread still awaits an answer; the customer's later reply, in the other thread, was answered.
	for id, th := range map[string]struct {
		awaiting bool
		reply    time.Time
	}{"thr_tie_a": {true, now.Add(-2 * time.Hour)}, "thr_tie_b": {false, now.Add(-time.Hour)}} {
		_, err := raw.Exec(`INSERT INTO email_threads (id, tenant_id, environment_id, created_at, updated_at, entity_type, entity_id, provider,
			provider_thread_id, awaiting_reply, reply_count, last_reply_at)
			VALUES ($1, $2, $3, $4, $4, 'invoice', 'inv_tie', 'nylas', $1, $5, 1, $6)`, id, tenantID, envID, now, th.awaiting, th.reply)
		require.NoError(t, err)
	}

	repo := entrepo.NewCollectionsRepository(db, log)
	summary, err := repo.SummarizeReminders(ctx, collectionsdomain.Query{AsOf: now})
	require.NoError(t, err)
	require.Equal(t, 1, summary.Replies, "the older thread still awaits")
	require.Equal(t, 0, summary.RepliesAnswered)
	require.Equal(t, 0, summary.Statuses[types.ReminderStatusApproved])

	_, err = raw.Exec(`UPDATE email_threads SET awaiting_reply = false WHERE id = 'thr_tie_a' AND tenant_id = $1 AND environment_id = $2`, tenantID, envID)
	require.NoError(t, err)

	summary, err = repo.SummarizeReminders(ctx, collectionsdomain.Query{AsOf: now})
	require.NoError(t, err)
	require.Equal(t, 0, summary.Replies, "answered in both threads")
	require.Equal(t, 1, summary.RepliesAnswered, "one invoice, counted once")
	require.Equal(t, 1, summary.Statuses[types.ReminderStatusApproved])
}
