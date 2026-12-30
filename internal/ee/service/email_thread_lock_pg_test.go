package service

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// A reply whose recording transaction began before the reminder was approved, and so reached the invoice's lock only
// after it, still stops the reminder: its recorded time is taken once the lock is held, not when the transaction began.
func TestCustomerReplyRecordedAfterTheApprovalStopsTheReminder(t *testing.T) {
	raw, db, log := testutil.RealPostgres(t)
	p := &emailThreadService{ServiceParams{DB: db, Logger: log, EmailThreadRepo: entrepo.NewEmailThreadRepository(db, log), EmailLogRepo: entrepo.NewEmailLogRepository(db, log)}}
	tenantID := types.GenerateUUIDWithPrefix("tenant")
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), "env_lockwait")
	threadID, invoiceID := types.GenerateUUIDWithPrefix("thr"), types.GenerateUUIDWithPrefix("inv")
	_, err := raw.Exec(`INSERT INTO email_threads (id, tenant_id, environment_id, entity_type, entity_id, provider, provider_thread_id, created_at, updated_at)
		VALUES ($1, $2, 'env_lockwait', 'invoice', $3, 'nylas', $1, now(), now())`, threadID, tenantID, invoiceID)
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, table := range []string{"email_logs", "email_threads"} {
			_, err := raw.Exec(`DELETE FROM `+table+` WHERE tenant_id = $1 AND environment_id = 'env_lockwait'`, tenantID)
			require.NoError(t, err)
		}
	})

	var approvedAt time.Time

	require.NoError(t, db.WithTx(ctx, func(txCtx context.Context) error {
		if _, err := db.Writer(txCtx).ExecContext(txCtx, `SELECT 1`); err != nil { // the reply's transaction has begun
			return err
		}
		// The reminder is approved, by the app's clock that also stamps the reply, before the reply takes the lock.
		approvedAt = time.Now()

		if err := p.lockThreadInvoice(txCtx, threadID); err != nil {
			return err
		}

		if _, _, err := p.recordThreadMessage(txCtx, customerMessage(txCtx, threadID, invoiceID, "msg-"+threadID, approvedAt)); err != nil {
			return err
		}

		return p.RecomputeReplyState(txCtx, threadID, "ar@flex.test")
	}))

	var replied bool

	require.NoError(t, db.WithTx(ctx, func(txCtx context.Context) error {
		replied, err = p.AwaitingReplySince(txCtx, invoiceID, approvedAt)
		return err
	}))
	require.True(t, replied, "the reply reached the invoice after the approval, though its transaction began before it")
}

// A thread first recorded while a settlement holds the invoice cannot read the invoice as still owed: it waits for
// the settlement (here, until its lock timeout), and once the payment commits it records the thread closed.
func TestThreadRecordedDuringASettlementWaitsForIt(t *testing.T) {
	raw, db, log := testutil.RealPostgres(t)
	p := &emailThreadService{ServiceParams{DB: db, Logger: log, EmailThreadRepo: entrepo.NewEmailThreadRepository(db, log), InvoiceRepo: entrepo.NewInvoiceRepository(db, log)}}
	tenantID, envID := types.GenerateUUIDWithPrefix("tenant"), "env_settle"
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), envID)
	invoiceID := types.GenerateUUIDWithPrefix("inv")
	_, err := raw.Exec(`INSERT INTO invoices (id, tenant_id, environment_id, status, created_at, updated_at, customer_id, invoice_type,
		currency, amount_due, amount_paid, amount_remaining, subtotal, total, adjustment_amount, refunded_amount, total_tax, total_discount,
		total_prepaid_credits_applied, invoice_status, payment_status)
		VALUES ($1, $2, $3, 'published', now(), now(), 'cust_1', 'ONE_OFF', 'usd', 100, 0, 100, 100, 100, 0, 0, 0, 0, 0, 'FINALIZED', 'PENDING')`,
		invoiceID, tenantID, envID)
	require.NoError(t, err)

	connID := types.GenerateUUIDWithPrefix("conn")
	_, err = raw.Exec(`INSERT INTO connections (id, tenant_id, environment_id, name, provider_type, metadata, created_at, updated_at)
		VALUES ($1, $2, $3, 'AR mailbox', 'nylas', '{}', now(), now())`, connID, tenantID, envID)
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, table := range []string{"email_threads", "invoices", "connections"} {
			_, err := raw.Exec(`DELETE FROM `+table+` WHERE tenant_id = $1 AND environment_id = $2`, tenantID, envID)
			require.NoError(t, err)
		}
	})

	record := func(lockTimeout string) error {
		return db.WithTx(ctx, func(txCtx context.Context) error {
			if err := p.LockInvoiceConversation(txCtx, invoiceID); err != nil {
				return err
			}
			// Set after the conversation lock, which sets its own lock_timeout.
			if _, err := db.Writer(txCtx).ExecContext(txCtx, `SET LOCAL lock_timeout = '`+lockTimeout+`'`); err != nil {
				return err
			}

			_, err := p.RecordInvoiceThread(txCtx, &emailthread.EmailThread{
				ID: types.GenerateUUIDWithPrefix(types.UUIDPrefixEmailThread), EntityType: types.SystemEntityTypeInvoice,
				EntityID: invoiceID, ConnectionID: &connID, Provider: types.EmailProviderNylas, ProviderThreadID: "pthread-" + invoiceID,
			})

			return err
		})
	}

	// The settlement has updated the invoice and not committed yet; its thread closure runs before the commit.
	settlement, err := raw.Begin()
	require.NoError(t, err)
	t.Cleanup(func() { _ = settlement.Rollback() }) // runs before the deletes, which would wait on its lock

	_, err = settlement.Exec(`UPDATE invoices SET payment_status = 'SUCCEEDED', amount_remaining = 0, amount_paid = 100
		WHERE id = $1 AND tenant_id = $2`, invoiceID, tenantID)
	require.NoError(t, err)
	require.Error(t, record("200ms"), "the thread waits for the settlement instead of reading the invoice as owed")
	require.NoError(t, settlement.Commit())

	require.NoError(t, record("5s"))

	var status string
	require.NoError(t, raw.QueryRow(`SELECT thread_status FROM email_threads WHERE tenant_id = $1 AND entity_id = $2`, tenantID, invoiceID).Scan(&status))
	require.Equal(t, string(types.EmailThreadStatusClosed), status)
}

// A customer message is stored once per thread: a second delivery to the same thread is dropped. Provider message ids
// are unique across email_logs, so a copy in another tenant's thread is ignored without touching the first.
func TestCustomerMessageIsStoredOncePerThread(t *testing.T) {
	raw, db, log := testutil.RealPostgres(t)
	p := &emailThreadService{ServiceParams{EmailLogRepo: entrepo.NewEmailLogRepository(db, log)}}
	providerMessageID := types.GenerateUUIDWithPrefix("msg")
	record := func(tenantID string) (string, bool, bool) {
		ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), "env_unique")
		threadID := types.GenerateUUIDWithPrefix("thr")
		_, err := raw.Exec(`INSERT INTO email_threads (id, tenant_id, environment_id, entity_type, entity_id, provider, provider_thread_id, created_at, updated_at)
			VALUES ($1, $2, 'env_unique', 'invoice', 'inv_1', 'nylas', 'pthread-shared', now(), now())`, threadID, tenantID)
		require.NoError(t, err)
		t.Cleanup(func() {
			for _, table := range []string{"email_logs", "email_threads"} {
				_, err := raw.Exec(`DELETE FROM `+table+` WHERE tenant_id = $1 AND environment_id = 'env_unique'`, tenantID)
				require.NoError(t, err)
			}
		})

		sentAt := time.Now()
		id, first, err := p.recordThreadMessage(ctx, customerMessage(ctx, threadID, "inv_1", providerMessageID, sentAt))
		require.NoError(t, err)
		againID, again, err := p.recordThreadMessage(ctx, customerMessage(ctx, threadID, "inv_1", providerMessageID, sentAt))
		require.NoError(t, err)
		require.Equal(t, id, againID, "the second delivery resolves to the stored row")

		return id, first, again
	}
	id, first, again := record(types.GenerateUUIDWithPrefix("tenant"))
	require.True(t, first)
	require.NotEmpty(t, id)
	require.False(t, again, "a second delivery to the same thread is dropped")

	var stored int
	require.NoError(t, raw.QueryRow(`SELECT count(*) FROM email_logs WHERE provider_message_id = $1`, providerMessageID).Scan(&stored))
	require.Equal(t, 1, stored)

	id, first, _ = record(types.GenerateUUIDWithPrefix("tenant"))
	require.False(t, first, "another tenant's copy is not stored")
	require.Empty(t, id, "and is reported as stored outside its thread")
}

// customerMessage is a customer's message in the thread, as the webhook stores it.
func customerMessage(ctx context.Context, threadID, invoiceID, providerMessageID string, sentAt time.Time) *emaillog.EmailLog {
	return &emaillog.EmailLog{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG), EnvironmentID: types.GetEnvironmentID(ctx),
		EntityType: types.SystemEntityTypeInvoice, EntityID: invoiceID, CustomerID: "cust_1",
		TemplateKey: types.EmailTemplateCustomerReply, Trigger: types.EmailTriggerInbound, Direction: types.EmailDirectionInbound,
		FromAddress: "ap@acme.test", ReplyTo: "ap@acme.test", ToAddresses: []string{"ar@flex.test"}, Subject: "Re: Invoice",
		Provider: types.EmailProviderNylas, ProviderMessageID: &providerMessageID, DeliveryStatus: types.EmailDeliveryStatusReceived,
		SentAt: &sentAt, EmailThreadID: &threadID, Metadata: types.Metadata{}, BaseModel: types.GetDefaultBaseModel(ctx),
	}
}
