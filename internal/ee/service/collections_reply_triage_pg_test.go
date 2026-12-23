package service

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/email/nylas"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

// boardRow seeds the fixture's invoice and an approved reminder in the database, so the board reads can see them.
func (f *recoveryFixture) boardRow(t *testing.T) {
	t.Helper()
	now := time.Now().UTC()
	_, err := f.raw.Exec(`INSERT INTO invoices (id, tenant_id, environment_id, status, created_at, updated_at, customer_id, invoice_type,
		currency, amount_due, amount_paid, amount_remaining, invoice_status, payment_status, due_date)
		VALUES ('inv_recover', $1, $2, 'published', $3, $3, 'cust_1', 'ONE_OFF', 'usd', 100, 0, 100, 'FINALIZED', 'PENDING', $4)`,
		f.tenantID, recoveryEnv, now, now.Add(-5*24*time.Hour))
	require.NoError(t, err)
	_, err = f.raw.Exec(`INSERT INTO invoice_reminders (id, tenant_id, environment_id, status, created_at, updated_at, invoice_id, tone,
		subject, body, reminder_status, approved_at)
		VALUES ('rem_recover', $1, $2, 'published', $3, $3, 'inv_recover', 'friendly', 's', 'b', 'approved', $4)`,
		f.tenantID, recoveryEnv, now, now.Add(-2*24*time.Hour))
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, table := range []string{"invoice_reminders", "invoices"} {
			_, _ = f.raw.Exec(`DELETE FROM `+table+` WHERE tenant_id = $1`, f.tenantID)
		}
	})
}

type boardView struct {
	awaiting     bool
	lastExchange time.Time
	replyCount   int
	replies      int
}

func (f *recoveryFixture) board(ctx context.Context, t *testing.T) boardView {
	t.Helper()
	var v boardView
	require.NoError(t, f.raw.QueryRow(`SELECT awaiting_reply, last_exchange_at FROM email_threads WHERE tenant_id = $1`, f.tenantID).
		Scan(&v.awaiting, &v.lastExchange))
	repo := entrepo.NewCollectionsRepository(f.svc.DB, f.svc.Logger)
	q := collections.Query{AsOf: time.Now().UTC()}
	rows, _, err := repo.ListInvoicesWithReminders(ctx, q, collections.InvoiceFilter{Column: types.CollectionsColumnOverdue}, 0, 50)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	v.replyCount = rows[0].ReplyCount
	summary, err := repo.SummarizeReminders(ctx, q)
	require.NoError(t, err)
	v.replies = summary.Replies
	return v
}

// An out-of-office answer, read from a webhook that carries no headers, is fetched once with its headers, shown in the
// thread, and settled by one rules suggestion even when redelivered; the invoice's reply state and counts stay put.
func TestAutoReplyIsShownButLeavesTheReplyStateAlone(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{emailMetaUnrecordedThread: "pthread-lost"})
	f.boardRow(t)
	human := f.reply("pthread-lost")
	human.Date = time.Now().Add(-time.Hour).Unix()
	require.NoError(t, f.svc.recordNylasMessage(context.Background(), human, false, false))
	answer := f.reply("pthread-lost")
	answer.From, answer.To = []nylas.Address{{Email: "ar@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}
	answer.Folders, answer.Body, answer.Date = []string{"SENT"}, "Thanks, noted.", time.Now().Add(-30*time.Minute).Unix()
	require.NoError(t, f.svc.recordNylasMessage(context.Background(), answer, false, false))
	before := f.board(ctx, t)
	require.False(t, before.awaiting, "the merchant answered the customer")
	require.Equal(t, 1, before.replyCount)

	ooo := f.reply("pthread-lost")
	ooo.Subject, ooo.Body = "Re: Invoice INV-1 is past due", "I am out of the office until Monday."
	ooo.Headers = []nylas.Header{{Name: "Auto-Submitted", Value: "auto-replied"}}
	f.served[ooo.ID] = *ooo
	webhook := *ooo
	webhook.Headers = nil
	for range 2 {
		require.NoError(t, f.svc.recordNylasMessage(context.Background(), &webhook, false, false))
	}

	after := f.board(ctx, t)
	require.Equal(t, before, after, "awaiting, last exchange, reply count and the Replies count are unchanged")
	var autoReply string
	require.NoError(t, f.raw.QueryRow(`SELECT metadata->>'auto_reply' FROM email_logs WHERE tenant_id = $1 AND provider_message_id = $2`,
		f.tenantID, ooo.ID).Scan(&autoReply))
	require.Equal(t, "true", autoReply, "the message is stored and marked, not dropped")
	threads, err := f.svc.EmailThreadRepo.ListByInvoice(ctx, "inv_recover")
	require.NoError(t, err)
	require.Len(t, threads, 1)
	flagged := map[string]bool{}
	for _, m := range threads[0].Messages {
		flagged[messageResponse(m).BodyText] = messageResponse(m).AutoReply
	}
	require.Equal(t, map[string]bool{"Please let us know when to expect payment.": false, "We will pay on Friday.": false,
		"Thanks, noted.": false, "I am out of the office until Monday.": true}, flagged, "the thread shows the auto-reply, flagged")
	var count int
	var intent, status, source string
	require.NoError(t, f.raw.QueryRow(`SELECT count(*), min(payload->>'intent'), min(review_status), min(source) FROM suggestions s
		JOIN email_logs m ON m.id = s.source_email_log_id WHERE s.tenant_id = $1 AND m.provider_message_id = $2`,
		f.tenantID, ooo.ID).Scan(&count, &intent, &status, &source))
	require.Equal(t, 1, count, "a redelivery adds no second suggestion")
	require.Equal(t, []string{"auto_reply", "auto_applied", "rules"}, []string{intent, status, source})

	later := f.reply("pthread-lost")
	require.NoError(t, f.svc.recordNylasMessage(context.Background(), later, false, false))
	require.True(t, f.board(ctx, t).awaiting, "a person's reply after the auto-reply still counts")
}
