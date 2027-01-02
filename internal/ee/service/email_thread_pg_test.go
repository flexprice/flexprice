package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/email/emailtypes"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/nylas"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	_ "github.com/lib/pq"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// conversationFixture is a tenant's mailbox in a real database, with the conversation composed from the thread and
// email log repositories as the services compose it.
type conversationFixture struct {
	ctx, other context.Context
	raw        *sql.DB
	p          *emailThreadService
	tenantID   string
	connID     string
}

func newConversationFixture(t *testing.T) *conversationFixture {
	t.Helper()
	raw, db, log := testutil.RealPostgres(t)
	f := &conversationFixture{
		raw: raw, tenantID: types.GenerateUUIDWithPrefix("tenant"), connID: types.GenerateUUIDWithPrefix("conn"),
		p: &emailThreadService{ServiceParams{DB: db, Logger: log, EmailLogRepo: entrepo.NewEmailLogRepository(db, log), EmailThreadRepo: entrepo.NewEmailThreadRepository(db, log)}},
	}
	f.ctx = types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), "env_thread")
	f.other = types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), "env_thread_other")
	_, err := raw.Exec(`INSERT INTO connections (id, tenant_id, environment_id, name, provider_type, created_at, updated_at)
		VALUES ($1, $2, 'env_thread', 'AR mailbox', 'nylas', now(), now())`, f.connID, f.tenantID)
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, table := range []string{"email_threads", "email_logs", "connections"} {
			_, err := raw.Exec(`DELETE FROM `+table+` WHERE tenant_id = $1 AND environment_id = 'env_thread'`, f.tenantID)
			require.NoError(t, err)
		}
	})

	return f
}

func (f *conversationFixture) upsert(ctx context.Context, t *testing.T, invoiceID, providerThreadID string, at time.Time) string {
	t.Helper()

	id, err := f.p.upsertProviderThread(ctx, &emailthread.EmailThread{
		ID: types.GenerateUUIDWithPrefix(types.UUIDPrefixEmailThread), EntityType: types.SystemEntityTypeInvoice, EntityID: invoiceID,
		ConnectionID: lo.ToPtr(f.connID), Provider: types.EmailProviderNylas, ProviderThreadID: providerThreadID,
		Subject: lo.ToPtr("Invoice INV-1"), ThreadStatus: types.EmailThreadStatusOpen, BaseModel: types.BaseModel{CreatedAt: at},
	})
	require.NoError(t, err)

	return id
}

func (f *conversationFixture) threadStatus(t *testing.T, threadID string) types.EmailThreadStatus {
	t.Helper()

	var status types.EmailThreadStatus
	require.NoError(t, f.raw.QueryRow(`SELECT thread_status FROM email_threads WHERE id = $1`, threadID).Scan(&status))

	return status
}

// threadMessage is a provider message of the thread as the webhook stores it: the customer's, or the mailbox's when
// outbound.
func threadMessage(ctx context.Context, threadID, providerID string, direction types.EmailDirection, sentAt time.Time) *emaillog.EmailLog {
	e := &emaillog.EmailLog{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG), EnvironmentID: types.GetEnvironmentID(ctx),
		EntityType: types.SystemEntityTypeInvoice, EntityID: "inv_thread", CustomerID: "cust_1",
		TemplateKey: types.EmailTemplateCustomerReply, Trigger: types.EmailTriggerInbound, Direction: types.EmailDirectionInbound,
		FromAddress: "ap@acme.test", ReplyTo: "ap@acme.test", ToAddresses: []string{"ar@flex.test"}, Subject: "Re: Invoice INV-1",
		Provider: types.EmailProviderNylas, ProviderMessageID: &providerID, DeliveryStatus: types.EmailDeliveryStatusReceived,
		SentAt: &sentAt, EmailThreadID: &threadID, Metadata: types.Metadata{},
	}
	if direction == types.EmailDirectionOutbound {
		e.TemplateKey, e.Trigger, e.Direction = types.EmailTemplateMailboxMessage, types.EmailTriggerExternal, types.EmailDirectionOutbound
		e.DeliveryStatus, e.ReplyTo = types.EmailDeliveryStatusSent, "ar@flex.test"
	}

	return e
}

func (f *conversationFixture) record(t *testing.T, threadID, providerID string, direction types.EmailDirection, sentAt time.Time) string {
	t.Helper()

	id, _, err := f.p.recordThreadMessage(f.ctx, threadMessage(f.ctx, threadID, providerID, direction, sentAt))
	require.NoError(t, err)

	return id
}

func (f *conversationFixture) replyState(t *testing.T, threadID string) (bool, *time.Time) {
	t.Helper()

	var (
		awaiting bool
		at       sql.NullTime
	)
	require.NoError(t, f.raw.QueryRow(`SELECT awaiting_reply, last_reply_at FROM email_threads WHERE id = $1`, threadID).Scan(&awaiting, &at))

	if !at.Valid {
		return awaiting, nil
	}

	return awaiting, &at.Time
}

// consoleReply stores a dunning_reply email log of the thread with the status, created at createdAt, sent then when
// sent, in answer to answeredID.
func (f *conversationFixture) consoleReply(t *testing.T, threadID, status, answeredID string, createdAt time.Time) {
	t.Helper()

	var sentAt *time.Time
	if status == string(types.EmailDeliveryStatusSent) {
		sentAt = &createdAt
	}

	_, err := f.raw.Exec(`INSERT INTO email_logs (id, tenant_id, environment_id, entity_type, entity_id, customer_id, template_key,
		trigger, from_address, reply_to, to_addresses, subject, provider, delivery_status, email_thread_id, answered_email_log_id,
		sent_at, metadata, created_at, updated_at)
		VALUES ($1, $2, 'env_thread', 'invoice', 'inv_thread', 'cust_1', 'dunning_reply', 'manual', 'ar@flex.test', '',
		        '["ap@acme.test"]', 'Re: Invoice INV-1', 'nylas', $3, $4, NULLIF($5, ''), $6, '{}'::jsonb, $7, $7)`,
		types.GenerateUUIDWithPrefix("elog"), f.tenantID, status, threadID, answeredID, sentAt, createdAt)
	require.NoError(t, err)
}

// A second send into the same provider thread reuses its thread and leaves the row untouched, so the reply state
// stays; the same provider message is stored once, whatever direction a later copy claims.
func TestConversationUpsertAndRecordAreIdempotent(t *testing.T) {
	f := newConversationFixture(t)
	base := time.Now().UTC().Truncate(time.Second)

	first := f.upsert(f.ctx, t, "inv_thread", "pthread-1", base)
	_, err := f.raw.Exec(`UPDATE email_threads SET awaiting_reply = true WHERE id = $1`, first)
	require.NoError(t, err)

	readUpdatedAt := func() time.Time {
		var updatedAt time.Time
		require.NoError(t, f.raw.QueryRow(`SELECT updated_at FROM email_threads WHERE id = $1`, first).Scan(&updatedAt))

		return updatedAt
	}
	before := readUpdatedAt()
	require.Equal(t, first, f.upsert(f.ctx, t, "inv_thread", "pthread-1", base.Add(-time.Hour)))
	require.Equal(t, first, f.upsert(f.ctx, t, "inv_thread", "pthread-1", base.Add(time.Hour)))
	require.True(t, readUpdatedAt().Equal(before), "a send leaves the thread row untouched")
	replied, _ := f.replyState(t, first)
	require.True(t, replied, "a send does not answer the customer")

	row := threadMessage(f.ctx, first, "msg-1", types.EmailDirectionInbound, base)
	row.FromName, row.Attachments = lo.ToPtr("Acme AP"), []string{"INV-1.pdf"}
	msg, recorded, err := f.p.recordThreadMessage(f.ctx, row)
	require.NoError(t, err)
	require.True(t, recorded)

	for _, direction := range []types.EmailDirection{types.EmailDirectionInbound, types.EmailDirectionOutbound} {
		dup, recorded, err := f.p.recordThreadMessage(f.ctx, threadMessage(f.ctx, first, "msg-1", direction, base))
		require.NoError(t, err)
		require.False(t, recorded, direction)
		require.Equal(t, msg, dup, direction)
	}

	threads, err := f.p.ListInvoiceThreads(f.ctx, "inv_thread")
	require.NoError(t, err)
	require.Len(t, threads.Threads, 1)
	require.Len(t, threads.Threads[0].Messages, 1, "the copies were not stored")
	listed := threads.Threads[0].Messages[0]
	require.Equal(t, msg, listed.ID, "listed by its email log id")
	require.Equal(t, string(types.EmailDirectionInbound), listed.Direction)
	require.Equal(t, "Acme AP", listed.FromName)
	require.Equal(t, []string{"INV-1.pdf"}, listed.Attachments)
	require.True(t, lo.FromPtr(listed.SentAt).Equal(base))

	threads, err = f.p.ListInvoiceThreads(f.other, "inv_thread")
	require.NoError(t, err)
	require.Empty(t, threads.Threads, "another environment sees none of the tenant's threads")
}

// Closing an invoice's threads closes each of them in its environment only; a later message in a closed thread does not
// reopen it.
func TestConversationCloseInvoiceThreadsClosesOnlyThatInvoice(t *testing.T) {
	f := newConversationFixture(t)
	base := time.Now().UTC().Truncate(time.Second)
	first := f.upsert(f.ctx, t, "inv_paid", "pthread-paid-1", base)
	second := f.upsert(f.ctx, t, "inv_paid", "pthread-paid-2", base)
	other := f.upsert(f.ctx, t, "inv_owed", "pthread-owed", base)
	otherEnv := f.upsert(f.other, t, "inv_paid", "pthread-paid-1", base)

	require.NoError(t, f.p.DB.WithTx(f.ctx, func(txCtx context.Context) error {
		return f.p.CloseInvoiceThreads(txCtx, "inv_paid")
	}))
	require.NoError(t, f.p.CloseInvoiceThreads(f.ctx, "inv_paid"), "closing again is a no-op")

	require.Equal(t, types.EmailThreadStatusClosed, f.threadStatus(t, first))
	require.Equal(t, types.EmailThreadStatusClosed, f.threadStatus(t, second))
	require.Equal(t, types.EmailThreadStatusOpen, f.threadStatus(t, other), "another invoice's thread stays open")
	require.Equal(t, types.EmailThreadStatusOpen, f.threadStatus(t, otherEnv), "another environment's thread stays open")

	require.Equal(t, first, f.upsert(f.ctx, t, "inv_paid", "pthread-paid-1", base.Add(time.Hour)))
	require.Equal(t, types.EmailThreadStatusClosed, f.threadStatus(t, first), "a later message does not reopen it")
}

// The reply state is recomputed from the thread's messages, so it ends the same whatever order they arrive in: a
// customer message written while a console reply went out reopens the thread and a mailbox answer written after it
// covers it, while an older message, a copy claiming the mailbox and an answer held for a console reply change nothing.
func TestConversationReplyStateConvergesWhateverTheArrivalOrder(t *testing.T) {
	noon := time.Now().UTC().Truncate(time.Hour)
	replyAt := noon.Add(3 * time.Minute)
	orders := [][]string{
		{"first", "reply", "late", "answer", "held", "old", "claim"},
		{"claim", "old", "held", "answer", "late", "first", "reply"},
		{"first", "answer", "held", "reply", "claim", "late", "old"},
		{"late", "first", "claim", "reply", "old", "held", "answer"},
	}

	for _, answered := range []bool{true, false} {
		f := newConversationFixture(t)

		for i, order := range orders {
			name := fmt.Sprintf("answered %v, order %v", answered, order)
			threadID := f.upsert(f.ctx, t, "inv_thread", fmt.Sprintf("pthread-order-%d", i), noon)
			rows := map[string]*emaillog.EmailLog{
				"first":  threadMessage(f.ctx, threadID, types.GenerateUUID(), types.EmailDirectionInbound, noon),
				"late":   threadMessage(f.ctx, threadID, types.GenerateUUID(), types.EmailDirectionInbound, noon.Add(time.Minute)),
				"answer": threadMessage(f.ctx, threadID, types.GenerateUUID(), types.EmailDirectionOutbound, noon.Add(2*time.Minute)),
				"held":   threadMessage(f.ctx, threadID, types.GenerateUUID(), types.EmailDirectionOutbound, noon.Add(4*time.Minute)),
				"old":    threadMessage(f.ctx, threadID, types.GenerateUUID(), types.EmailDirectionInbound, noon.Add(-time.Hour)),
				"claim":  threadMessage(f.ctx, threadID, types.GenerateUUID(), types.EmailDirectionInbound, noon.Add(5*time.Minute)),
			}
			rows["claim"].FromAddress = "AR@flex.test"

			for _, key := range order {
				switch {
				case key == "reply":
					f.consoleReply(t, threadID, string(types.EmailDeliveryStatusSent), rows["first"].ID, replyAt)
				case key == "answer" && !answered:
				default:
					_, recorded, err := f.p.recordThreadMessage(f.ctx, rows[key])
					require.NoError(t, err, name)
					require.True(t, recorded, name)
				}

				if key == "held" {
					require.NoError(t, f.p.holdAnswer(f.ctx, rows[key].ID, nil), name)
				}

				require.NoError(t, f.p.recomputeReplyState(f.ctx, threadID, "ar@flex.test"), name)
			}

			awaiting, at := f.replyState(t, threadID)
			require.Equal(t, !answered, awaiting, name)
			require.True(t, lo.FromPtr(at).Equal(noon.Add(time.Minute)), "%s: a message claiming the mailbox is not a customer reply, got %v", name, at)
		}

		threadID := f.upsert(f.ctx, t, "inv_thread", "pthread-order-0", noon)
		_, err := f.raw.Exec(`UPDATE email_threads SET awaiting_reply = $2 WHERE id = $1`, threadID, answered)
		require.NoError(t, err)
		require.True(t, ierr.IsNotFound(f.p.recomputeReplyState(f.other, threadID, "ar@flex.test")))
		awaiting, _ := f.replyState(t, threadID)
		require.Equal(t, answered, awaiting, "another environment cannot change the thread")
	}
}

// A customer message written before a console reply but delivered after it reopens the thread, and a mailbox answer
// written after that message, still before the console reply, answers it; a message written before the answer that
// arrives later stays covered.
func TestConversationReopenedThreadTakesALaterMailboxAnswer(t *testing.T) {
	f := newConversationFixture(t)
	noon := time.Now().UTC().Truncate(time.Hour)
	threadID := f.upsert(f.ctx, t, "inv_thread", "pthread-reopen", noon)
	recompute := func() (bool, time.Time) {
		require.NoError(t, f.p.recomputeReplyState(f.ctx, threadID, "ar@flex.test"))
		awaiting, at := f.replyState(t, threadID)

		return awaiting, lo.FromPtr(at)
	}

	first := f.record(t, threadID, "msg-first", types.EmailDirectionInbound, noon)
	awaiting, _ := recompute()
	require.True(t, awaiting)
	f.consoleReply(t, threadID, string(types.EmailDeliveryStatusSent), first, noon.Add(3*time.Minute))

	awaiting, _ = recompute()
	require.False(t, awaiting)

	f.record(t, threadID, "msg-late", types.EmailDirectionInbound, noon.Add(time.Minute))

	awaiting, at := recompute()
	require.True(t, awaiting, "the console reply did not answer the later customer message")
	require.True(t, at.Equal(noon.Add(time.Minute)), "the late message is the latest customer reply")

	f.record(t, threadID, "msg-answer", types.EmailDirectionOutbound, noon.Add(2*time.Minute))

	awaiting, _ = recompute()
	require.False(t, awaiting, "the mailbox answer was written after the reopening message")

	f.record(t, threadID, "msg-early", types.EmailDirectionInbound, noon.Add(30*time.Second))

	awaiting, _ = recompute()
	require.False(t, awaiting, "a message written before the answer stays covered")
}

// A merchant follow-up before the customer has written is no exchange: the invoice is neither awaiting nor answered
// until the customer writes.
func TestConversationMerchantFollowUpAloneIsNoExchange(t *testing.T) {
	f := newConversationFixture(t)
	noon := time.Now().UTC().Truncate(time.Hour)
	threadID := f.upsert(f.ctx, t, "inv_thread", "pthread-follow-up", noon)
	f.record(t, threadID, "msg-follow-up", types.EmailDirectionOutbound, noon.Add(time.Minute))
	require.NoError(t, f.p.recomputeReplyState(f.ctx, threadID, "ar@flex.test"))
	awaiting, at := f.replyState(t, threadID)
	require.False(t, awaiting)
	require.Nil(t, at, "a follow-up alone is not a customer reply")

	f.record(t, threadID, "msg-customer", types.EmailDirectionInbound, noon.Add(2*time.Minute))
	require.NoError(t, f.p.recomputeReplyState(f.ctx, threadID, "ar@flex.test"))
	awaiting, at = f.replyState(t, threadID)
	require.True(t, awaiting, "the customer's message after the follow-up awaits an answer")
	require.True(t, lo.FromPtr(at).Equal(noon.Add(2*time.Minute)))
}

// A write naming one thread or message reports ErrNotFound when it is missing or in another environment, while
// recomputing a thread whose state is already current succeeds without writing.
func TestConversationWritesByIDReportAMissingRow(t *testing.T) {
	f := newConversationFixture(t)
	noon := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	threadID := f.upsert(f.ctx, t, "inv_thread", "pthread-missing", noon)
	msgID := f.record(t, threadID, "msg-missing", types.EmailDirectionInbound, noon)
	require.NoError(t, f.p.recomputeReplyState(f.ctx, threadID, "ar@flex.test"))

	readUpdatedAt := func() time.Time {
		var updatedAt time.Time
		require.NoError(t, f.raw.QueryRow(`SELECT updated_at FROM email_threads WHERE id = $1`, threadID).Scan(&updatedAt))

		return updatedAt
	}
	before := readUpdatedAt()

	require.NoError(t, f.p.recomputeReplyState(f.ctx, threadID, "ar@flex.test"), "an unchanged state is not an error")
	require.True(t, readUpdatedAt().Equal(before), "an unchanged state is not written")

	for name, ctx := range map[string]context.Context{"missing": f.ctx, "other environment": f.other} {
		id := lo.Ternary(name == "missing", "thread_missing", threadID)
		require.True(t, ierr.IsNotFound(f.p.recomputeReplyState(ctx, id, "ar@flex.test")), name)
	}

	require.True(t, ierr.IsNotFound(f.p.holdAnswer(f.other, msgID, nil)), "another environment's email")
	require.True(t, ierr.IsNotFound(f.p.holdAnswer(f.ctx, "log_missing", nil)))
	require.NoError(t, f.p.holdAnswer(f.ctx, msgID, nil))
}

// A removed mailbox's copies of its own messages still are not customer replies: its address is read from the
// archived connection.
func TestConversationRemovedMailboxCopiesAreNotCustomerReplies(t *testing.T) {
	f := newConversationFixture(t)
	f.p.ConnectionRepo = entrepo.NewConnectionRepository(f.p.DB, f.p.Logger, nil)
	_, err := f.raw.Exec(`UPDATE connections SET metadata = '{"email_address":"ar@flex.test"}', status = 'archived' WHERE id = $1`, f.connID)
	require.NoError(t, err)

	noon := time.Now().UTC().Truncate(time.Hour)
	threadID := f.upsert(f.ctx, t, "inv_thread", "pthread-removed", noon)
	customer := f.record(t, threadID, "msg-customer", types.EmailDirectionInbound, noon)
	copyRow := threadMessage(f.ctx, threadID, "msg-copy", types.EmailDirectionInbound, noon.Add(time.Minute))
	copyRow.FromAddress = "AR@flex.test"
	_, _, err = f.p.recordThreadMessage(f.ctx, copyRow)
	require.NoError(t, err)

	threads, err := f.p.listThreadsOfInvoices(f.ctx, []string{"inv_thread"})
	require.NoError(t, err)
	replies, err := f.p.listCustomerReplies(f.ctx, threads)
	require.NoError(t, err)
	require.Equal(t, []string{customer}, lo.Map(replies, func(e *emaillog.EmailLog, _ int) string { return e.ID }))
}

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

		return p.recomputeReplyState(txCtx, threadID, "ar@flex.test")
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
			if err := p.lockInvoiceConversation(txCtx, invoiceID); err != nil {
				return err
			}
			// Set after the conversation lock, which sets its own lock_timeout.
			if _, err := db.Writer(txCtx).ExecContext(txCtx, `SET LOCAL lock_timeout = '`+lockTimeout+`'`); err != nil {
				return err
			}

			_, err := p.recordInvoiceThread(txCtx, &emailthread.EmailThread{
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

// recoveryFixture is a tenant with one connected mailbox in a real database, and a fake Nylas that serves the
// mailbox's sent message.
type recoveryFixture struct {
	raw      *sql.DB
	svc      *emailThreadService
	tenantID string
	connID   string
	// thread is what the fake Nylas lists for a provider thread; listFails makes the list call fail.
	thread    []nylas.Message
	listFails bool
	// pages, when set, is the thread served a page at a time; tokens records each page token asked for.
	pages  [][]nylas.Message
	tokens []string
	// revokes counts the grant revocations Nylas received.
	revokes int
	// messages are what the fake Nylas serves when a message is fetched, found by their current id, with the headers
	// set for that id.
	messages []*nylas.Message
	headers  map[string][]nylas.Header
	engine   ServiceParams
	client   nylas.Client
}

const (
	recoveryEnv   = "env_recover"
	recoveryGrant = "grant-recover"
)

// mailboxes is the fixture's mailbox service reading connections from repo.
func (f *recoveryFixture) mailboxes(repo connection.Repository) MailboxService {
	params := f.engine
	params.ConnectionRepo = repo

	return NewMailboxService(params)
}

func newRecoveryFixture(t *testing.T) *recoveryFixture {
	t.Helper()
	raw, db, log := testutil.RealPostgres(t)
	f := &recoveryFixture{
		raw: raw, tenantID: types.GenerateUUIDWithPrefix("tenant"), connID: types.GenerateUUIDWithPrefix("conn"),
		headers: map[string][]nylas.Header{},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v3/grants/" + recoveryGrant + "/messages/msg-out":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": nylas.Message{
				ID: "msg-out", GrantID: recoveryGrant, ThreadID: "pthread-lost", Subject: "Invoice INV-1 is past due",
				From: []nylas.Address{{Email: "ar@flex.test"}}, To: []nylas.Address{{Email: "ap@acme.test"}},
				Body: "Please let us know when to expect payment.", Date: time.Now().Add(-time.Hour).Unix(),
			}})
		case "/v3/grants/" + recoveryGrant + "/messages":
			if f.listFails {
				http.Error(w, `{"error":{"type":"internal","message":"down"}}`, http.StatusInternalServerError)
				return
			}

			if f.pages == nil {
				_ = json.NewEncoder(w).Encode(map[string]any{"data": f.thread})
				return
			}

			token := r.URL.Query().Get("page_token")
			f.tokens = append(f.tokens, token)

			page := 0
			if token != "" {
				page, _ = strconv.Atoi(strings.TrimPrefix(token, "p"))
			}

			next := ""
			if page+1 < len(f.pages) {
				next = "p" + strconv.Itoa(page+1)
			}

			_ = json.NewEncoder(w).Encode(map[string]any{"data": f.pages[page], "next_cursor": next})
		case "/v3/connect/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"grant_id": recoveryGrant})
		case "/v3/grants/" + recoveryGrant:
			if r.Method == http.MethodDelete {
				f.revokes++
				return
			}

			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"email": "ar@flex.test", "name": "AR"}})
		default:
			id, _ := strings.CutPrefix(r.URL.Path, "/v3/grants/"+recoveryGrant+"/messages/")
			msg, ok := lo.Find(f.messages, func(m *nylas.Message) bool { return m.ID == id })
			if !ok {
				http.NotFound(w, r)
				return
			}

			served := *msg
			served.Headers = append([]nylas.Header{}, f.headers[id]...)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": served})
		}
	}))
	t.Cleanup(srv.Close)

	cfg := &config.Configuration{}
	cfg.Secrets.EncryptionKey = "recovery-test-key"
	cfg.Email.Nylas.APIKey, cfg.Email.Nylas.BaseURL = "key", srv.URL
	enc, err := security.NewEncryptionService(cfg, log)
	require.NoError(t, err)
	encGrant, err := enc.Encrypt(recoveryGrant)
	require.NoError(t, err)
	// The mailbox as the services load it, and its row in the database for the tests' own queries.
	conns := testutil.NewInMemoryConnectionStore()
	tenantCtx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	require.NoError(t, conns.Create(tenantCtx, &connection.Connection{
		ID: f.connID, Name: "AR mailbox", ProviderType: types.SecretProviderNylas, EnvironmentID: recoveryEnv,
		EncryptedSecretData: types.ConnectionMetadata{Nylas: &types.NylasConnectionMetadata{GrantID: encGrant}},
		Metadata: map[string]interface{}{
			types.MailboxMetaSenderStatus: string(types.MailboxStatusConnected), "grant_hash": enc.Hash(recoveryGrant), "email_address": "ar@flex.test",
		},
		BaseModel: types.GetDefaultBaseModel(tenantCtx),
	}))

	invoices := testutil.NewInMemoryInvoiceStore()
	require.NoError(t, invoices.Create(tenantCtx, &invoice.Invoice{ID: "inv_recover", CustomerID: "cust_1", BaseModel: types.GetDefaultBaseModel(tenantCtx)}))
	f.client = testNylasClient(t, srv.URL)
	f.engine = ServiceParams{
		DB:                db,
		Logger:            log,
		Config:            cfg,
		EncryptionService: enc,
		ConnectionRepo:    conns,
		EmailLogRepo:      entrepo.NewEmailLogRepository(db, log),
		EmailThreadRepo:   entrepo.NewEmailThreadRepository(db, log),
		InvoiceRepo:       invoices,
		SettingsRepo:      testutil.NewInMemorySettingsStore(),
		NylasClient:       f.client,
	}
	f.svc = &emailThreadService{ServiceParams: f.engine}
	meta, err := json.Marshal(map[string]string{"grant_hash": enc.Hash(recoveryGrant), "email_address": "ar@flex.test"})
	require.NoError(t, err)
	_, err = raw.Exec(`INSERT INTO connections (id, tenant_id, environment_id, name, provider_type, metadata, created_at, updated_at)
		VALUES ($1, $2, $3, 'AR mailbox', 'nylas', $4, now(), now())`, f.connID, f.tenantID, recoveryEnv, string(meta))
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, table := range []string{"email_threads", "email_logs", "connections"} {
			_, err := raw.Exec(`DELETE FROM `+table+` WHERE tenant_id = $1 AND environment_id = $2`, f.tenantID, recoveryEnv)
			require.NoError(t, err)
		}
	})

	return f
}

// Keys emailLog stores in their columns rather than in the metadata.
const (
	pendingThreadColumn = "pending_provider_thread_id"
	nextAttemptColumn   = "next_attempt_at"
)

// emailLog inserts a mailbox email of the fixture's mailbox with the given status and extra metadata.
func (f *recoveryFixture) emailLog(t *testing.T, status types.EmailDeliveryStatus, extra map[string]string) string {
	t.Helper()

	id := types.GenerateUUIDWithPrefix("elog")

	meta := map[string]string{}
	for k, v := range extra {
		meta[k] = v
	}

	pending, nextAttempt := meta[pendingThreadColumn], meta[nextAttemptColumn]
	delete(meta, pendingThreadColumn)
	delete(meta, nextAttemptColumn)
	raw, err := json.Marshal(meta)
	require.NoError(t, err)
	_, err = f.raw.Exec(`INSERT INTO email_logs (id, tenant_id, environment_id, entity_type, entity_id, customer_id, template_key, trigger,
		from_address, reply_to, to_addresses, subject, provider, provider_message_id, delivery_status, sent_at, metadata, connection_id,
		pending_provider_thread_id, next_attempt_at, created_at, updated_at)
		VALUES ($1, $2, $3, 'invoice', 'inv_recover', 'cust_1', 'invoice_payment_reminder', 'manual',
		'ar@flex.test', 'ar@flex.test', '["ap@acme.test"]', 'Invoice INV-1 is past due', 'nylas', 'msg-out', $4, now() - interval '1 hour', $5, $6,
		NULLIF($7, ''), NULLIF($8, '')::timestamptz, now(), now())`,
		id, f.tenantID, recoveryEnv, string(status), string(raw), f.connID, pending, nextAttempt)
	require.NoError(t, err)

	return id
}

func (f *recoveryFixture) reply(threadID string) *nylas.Message {
	m := &nylas.Message{
		ID: types.GenerateUUIDWithPrefix("msg"), GrantID: recoveryGrant, ThreadID: threadID, Subject: "Re: Invoice INV-1 is past due",
		From: []nylas.Address{{Email: "ap@acme.test"}}, To: []nylas.Address{{Email: "ar@flex.test"}},
		Body: "We will pay on Friday.", Date: time.Now().Unix(),
	}
	f.messages = append(f.messages, m)

	return m
}

// A reply to a sent mailbox email whose thread could not be recorded records the thread, the sent email and the
// reply, and pauses the case, so the customer's answer is not lost.
func TestReplyToASentEmailWithoutARecordedThreadRecordsTheThread(t *testing.T) {
	f := newRecoveryFixture(t)
	logID := f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{
		pendingThreadColumn: "pthread-lost", emaillog.MetaReminderBody: "Hi Acme, please pay INV-1.",
	})

	require.NoError(t, f.svc.recordNylasMessage(context.Background(), f.reply("pthread-lost"), false, false))

	var directions []string

	rows, err := f.raw.Query(`SELECT m.direction FROM email_logs m JOIN email_threads t ON t.id = m.email_thread_id
		WHERE t.tenant_id = $1 AND t.provider_thread_id = 'pthread-lost' AND m.sent_at IS NOT NULL ORDER BY m.sent_at`, f.tenantID)
	require.NoError(t, err)

	for rows.Next() {
		var d string
		require.NoError(t, rows.Scan(&d))
		directions = append(directions, d)
	}

	require.NoError(t, rows.Err())
	require.Equal(t, []string{"outbound", "inbound"}, directions, "the sent email, then the customer's reply")

	var sentText string
	require.NoError(t, f.raw.QueryRow(`SELECT m.body_text FROM email_logs m WHERE m.tenant_id = $1 AND m.direction = 'outbound'`,
		f.tenantID).Scan(&sentText))
	require.Equal(t, "Hi Acme, please pay INV-1.", sentText, "the approved text, as a normal send records it")

	var mark, threadID sql.NullString
	require.NoError(t, f.raw.QueryRow(`SELECT pending_provider_thread_id, email_thread_id FROM email_logs WHERE id = $1`,
		logID).Scan(&mark, &threadID))
	require.False(t, mark.Valid, "recovered once; later messages match the thread directly")
	require.True(t, threadID.Valid)

	var replied bool
	require.NoError(t, f.raw.QueryRow(`SELECT bool_or(awaiting_reply) FROM email_threads WHERE tenant_id = $1 AND entity_id = 'inv_recover'`,
		f.tenantID).Scan(&replied))
	require.True(t, replied, "the reply puts the invoice in Replies")

	// A second message in the thread matches it without another recovery.
	require.NoError(t, f.svc.recordNylasMessage(context.Background(), f.reply("pthread-lost"), false, false))

	var n int
	require.NoError(t, f.raw.QueryRow(`SELECT count(*) FROM email_threads WHERE tenant_id = $1`, f.tenantID).Scan(&n))
	require.Equal(t, 1, n)

	var providerThreadID, connID string
	require.NoError(t, f.raw.QueryRow(`SELECT provider_thread_id, connection_id FROM email_threads WHERE id = $1`,
		threadID.String).Scan(&providerThreadID, &connID))
	require.Equal(t, "pthread-lost", providerThreadID, "the recorded thread keeps its provider thread")
	require.Equal(t, f.connID, connID)
}

// A message in an unknown thread while a send from the same mailbox may be out and is not recorded is redelivered by
// Nylas, however long ago the key was first used; once Nylas rate-limits the send (the stamp is cleared) or the send
// is recorded, such messages are ignored again.
func TestMessageInAnUnknownThreadWaitsOnlyForASendThatMayBeOut(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-other"), false, false), "unrelated mail is ignored")

	logID := f.emailLog(t, types.EmailDeliveryStatusQueued, map[string]string{
		types.EmailMetaKeyFirstUsed: time.Now().Add(-30 * time.Minute).UTC().Format(time.RFC3339),
		// An earlier 429 left its wait behind; this retry stamped a new key, so it may be out.
		nextAttemptColumn: time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
	})
	err := f.svc.recordNylasMessage(ctx, f.reply("pthread-other"), false, false)
	require.True(t, ierr.IsServiceUnavailable(err), "asks Nylas to deliver it again: %v", err)

	// Rate-limited: Nylas did not take it, and the stamp is cleared for the next key.
	_, err = f.raw.Exec(`UPDATE email_logs SET metadata = jsonb_set(metadata, '{nylas_key_first_used_at}', '""') WHERE id = $1`, logID)
	require.NoError(t, err)
	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-other"), false, false))

	// Recorded: the email is sent and no longer holds anything back.
	_, err = f.raw.Exec(`UPDATE email_logs SET delivery_status = 'sent', metadata = jsonb_set(metadata, '{nylas_key_first_used_at}', '"2026-01-01T00:00:00Z"') WHERE id = $1`, logID)
	require.NoError(t, err)
	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-other"), false, false))
}

// The send commits between the first thread lookup and the snapshot: the snapshot sees its thread, so the reply is
// matched to it rather than acknowledged unrecorded.
func TestReplyMatchesAThreadRecordedAfterTheFirstLookup(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	match, err := f.svc.findNylasThread(ctx, recoveryGrant, "pthread-late")
	require.NoError(t, err)
	require.Nil(t, match, "not recorded yet when the webhook first looks")

	// The send's recording commits now.
	_, err = f.raw.Exec(`INSERT INTO email_threads (id, tenant_id, environment_id, entity_type, entity_id, connection_id, provider,
		provider_thread_id, created_at, updated_at) VALUES ($1, $2, $3, 'invoice', 'inv_late', $4, 'nylas', 'pthread-late', now(), now())`, types.GenerateUUIDWithPrefix("ethr"), f.tenantID, recoveryEnv, f.connID)
	require.NoError(t, err)

	match, err = f.svc.matchUnrecordedSend(ctx, recoveryGrant, "pthread-late")
	require.NoError(t, err)
	require.NotNil(t, match, "the snapshot sees the thread the send just recorded")
	require.Equal(t, f.connID, match.ConnectionID)
}

// recordedSend records a mailbox send as the email engine does (its side is TestMailboxSendOpensTheInvoiceThreadAsWritten
// and its neighbours).
func (f *recoveryFixture) recordedSend(ctx context.Context, t *testing.T, logID string, res emailtypes.SendResult, resumed bool, bodyText string, attachments []string) {
	t.Helper()

	p := f.engine
	require.NoError(t, p.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := p.EmailLogRepo.GetForUpdate(txCtx, logID)
		if err != nil {
			return err
		}

		b := emaillog.NewEmailLogBuilder(cur).
			WithProviderMessageID(res.ProviderMessageID).
			WithSentAt(time.Now()).
			WithDeliveryStatus(types.EmailDeliveryStatusSent).
			WithThreadMessage("", bodyText, attachments)
		if resumed {
			b = b.WithPendingProviderThread(res.ProviderThreadID)
		}

		return NewEmailThreadService(p).RecordMailboxSend(txCtx, b.Build(), res.ProviderThreadID)
	}))
}

// A send recorded only on a later attempt is marked with its sent status, and its thread is read from the mailbox
// until that succeeds: a failed read is retried by the dispatcher, and a reply Nylas stopped redelivering while the
// send was unrecorded is still recorded and pauses the case.
func TestResumedMailboxSendKeepsReadingItsThreadUntilItSucceeds(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	logID := f.emailLog(t, types.EmailDeliveryStatusQueued, nil)
	f.recordedSend(ctx, t, logID, emailtypes.SendResult{ProviderMessageID: "msg-out", ProviderThreadID: "pthread-lost"}, true, "", nil)

	mark := func() string {
		var m sql.NullString
		require.NoError(t, f.raw.QueryRow(`SELECT pending_provider_thread_id FROM email_logs WHERE id = $1`, logID).Scan(&m))

		return m.String
	}
	require.Equal(t, "pthread-lost", mark(), "marked with the sent status")

	f.thread = []nylas.Message{*f.reply("pthread-lost")}
	f.listFails = true
	f.svc.ReconcileMarkedMailboxEmails(ctx)
	require.Equal(t, "pthread-lost", mark(), "a failed read keeps the mark for the next run")

	var failedAt sql.NullString
	require.NoError(t, f.raw.QueryRow(`SELECT metadata->>'nylas_reconcile_failed_at' FROM email_logs WHERE id = $1`, logID).Scan(&failedAt))
	require.True(t, failedAt.Valid, "the failure is noted, which moves the email behind the others waiting")

	f.listFails = false
	f.svc.ReconcileMarkedMailboxEmails(ctx)
	require.Empty(t, mark(), "cleared once the thread is read")

	var inbound int
	require.NoError(t, f.raw.QueryRow(`SELECT count(*) FROM email_logs WHERE tenant_id = $1 AND direction = 'inbound'`, f.tenantID).Scan(&inbound))
	require.Equal(t, 1, inbound, "the reply in the mailbox is recorded")

	var paused bool
	require.NoError(t, f.raw.QueryRow(`SELECT bool_or(awaiting_reply) FROM email_threads WHERE tenant_id = $1`, f.tenantID).Scan(&paused))
	require.True(t, paused)
}

// A reconcile that failed because the run's budget ran out still sends its email behind the others waiting, so it
// cannot take every later run's budget again.
func TestReconcileFailedAtTheBudgetStillMovesBehindTheOthers(t *testing.T) {
	f := newRecoveryFixture(t)
	logID := f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	budget, cancel := context.WithCancel(types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv))
	cancel()

	f.svc.afterFailedReconcile(budget, logID)

	var failedAt sql.NullString
	require.NoError(t, f.raw.QueryRow(`SELECT metadata->>'nylas_reconcile_failed_at' FROM email_logs WHERE id = $1`, logID).Scan(&failedAt))
	require.True(t, failedAt.Valid, "noted though the run's context is done")
}

// A reminder sent from the mailbox shows in its thread as the person wrote it, with the files it carried; the layout
// around the text stays only in the stored HTML.
func TestMailboxReminderShowsInItsThreadAsWritten(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	logID := f.emailLog(t, types.EmailDeliveryStatusQueued, map[string]string{emaillog.MetaReminderBody: "Hi Acme,\n\nPlease pay INV-1."})
	f.recordedSend(ctx, t, logID, emailtypes.SendResult{ProviderMessageID: "msg-out", ProviderThreadID: "pthread-1"}, false,
		"Hi Acme,\n\nPlease pay INV-1.", []string{"INV-1.pdf"})

	threads, err := f.svc.ListInvoiceThreads(ctx, "inv_recover")
	require.NoError(t, err)
	require.Len(t, threads.Threads, 1)
	require.Len(t, threads.Threads[0].Messages, 1)
	msg := threads.Threads[0].Messages[0]
	require.Equal(t, "Hi Acme,\n\nPlease pay INV-1.", msg.BodyText, "the text written, without the email's layout")
	require.Equal(t, []string{"INV-1.pdf"}, msg.Attachments)
}

// A thread longer than one run's pages is recorded across runs: each run resumes from the saved page, and the mark
// stays until the last page is recorded, so no reply past the first run is lost.
func TestReconcileReadsALongThreadAcrossRuns(t *testing.T) {
	f := newRecoveryFixture(t)

	logID := f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	for range mailboxReconcilePages + 1 {
		f.pages = append(f.pages, []nylas.Message{*f.reply("pthread-lost")})
	}

	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	mark := func() (sql.NullString, sql.NullString) {
		var thread, cursor sql.NullString
		require.NoError(t, f.raw.QueryRow(`SELECT pending_provider_thread_id, pending_provider_thread_cursor FROM email_logs WHERE id = $1`,
			logID).Scan(&thread, &cursor))

		return thread, cursor
	}
	inbound := func() int {
		var n int
		require.NoError(t, f.raw.QueryRow(`SELECT count(*) FROM email_logs WHERE tenant_id = $1 AND direction = 'inbound'`, f.tenantID).Scan(&n))

		return n
	}

	require.NoError(t, f.svc.ReconcileMailboxThread(ctx, logID))

	thread, cursor := mark()
	require.True(t, thread.Valid, "the last page is unread, so the email stays marked")
	require.Equal(t, "p"+strconv.Itoa(mailboxReconcilePages), cursor.String, "the page to resume from")
	require.Equal(t, mailboxReconcilePages, inbound())

	require.NoError(t, f.svc.ReconcileMailboxThread(ctx, logID))
	require.Equal(t, "p"+strconv.Itoa(mailboxReconcilePages), f.tokens[len(f.tokens)-1], "the second run starts at the saved page")
	require.Len(t, f.tokens, mailboxReconcilePages+1, "no page is read twice")

	thread, cursor = mark()
	require.False(t, thread.Valid, "cleared once the whole thread is recorded")
	require.False(t, cursor.Valid)
	require.Equal(t, mailboxReconcilePages+1, inbound())
}

// A reply dated in the future by its sender is ordered at the time it arrives, so the merchant's later answer still
// moves the thread out of Replies.
func TestReplyDatedInTheFutureDoesNotPinTheThread(t *testing.T) {
	f := newRecoveryFixture(t)
	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})

	ctx := context.Background()
	replied := func() bool {
		var r bool
		require.NoError(t, f.raw.QueryRow(`SELECT bool_or(awaiting_reply) FROM email_threads WHERE tenant_id = $1 AND entity_id = 'inv_recover'`,
			f.tenantID).Scan(&r))

		return r
	}

	future := f.reply("pthread-lost")
	future.Date = time.Now().AddDate(1, 0, 0).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, future, false, false))
	require.True(t, replied())

	answer := f.reply("pthread-lost")
	answer.From, answer.To = []nylas.Address{{Email: "ar@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}
	answer.Folders, answer.Body = []string{"SENT"}, "Thanks, noted."
	// Dated a second ahead, so it is also taken at its recording time: after the clamped reply, not before it.
	answer.Date = time.Now().Add(time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, answer, false, false))
	require.False(t, replied(), "the merchant's answer clears the reply despite the earlier future date")
}

// While a reply sent from the console is being recorded, its echo from the mailbox leaves the reply state to that
// recording, which knows the message it answered; once nothing is in flight, a sent message clears it as before.
func TestSentEchoLeavesTheReplyStateToAConsoleReplyInFlight(t *testing.T) {
	f := newRecoveryFixture(t)
	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	require.NoError(t, f.svc.recordNylasMessage(context.Background(), f.reply("pthread-lost"), false, false))

	var threadID string
	require.NoError(t, f.raw.QueryRow(`SELECT id FROM email_threads WHERE tenant_id = $1`, f.tenantID).Scan(&threadID))

	replied := func() bool {
		var r bool
		require.NoError(t, f.raw.QueryRow(`SELECT awaiting_reply FROM email_threads WHERE id = $1`, threadID).Scan(&r))

		return r
	}
	echo := func(id string) *nylas.Message {
		m := f.reply("pthread-lost")
		m.ID = id
		m.From, m.To, m.Folders = []nylas.Address{{Email: "ar@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}, []string{"SENT"}
		m.Date = time.Now().Add(time.Second).Unix()

		return m
	}

	require.True(t, replied())

	inFlight := types.GenerateUUIDWithPrefix("elog")
	_, err := f.raw.Exec(`INSERT INTO email_logs (id, tenant_id, environment_id, entity_type, entity_id, customer_id, template_key, trigger,
		from_address, reply_to, to_addresses, subject, provider, delivery_status, email_thread_id, metadata, created_at, updated_at)
		VALUES ($1, $2, $3, 'invoice', 'inv_recover', 'cust_1', 'dunning_reply', 'manual', 'ar@flex.test', 'ar@flex.test',
		'["ap@acme.test"]', 'Re: Invoice INV-1', 'nylas', 'queued', $4, '{}'::jsonb, now(), now())`,
		inFlight, f.tenantID, recoveryEnv, threadID)
	require.NoError(t, err)
	require.NoError(t, f.svc.recordNylasMessage(context.Background(), echo("msg-echo-1"), false, false))
	require.True(t, replied(), "the console's own recording decides, against the message it answered")

	_, err = f.raw.Exec(`UPDATE email_logs SET delivery_status = 'sent' WHERE id = $1`, inFlight)
	require.NoError(t, err)
	require.NoError(t, f.svc.recordNylasMessage(context.Background(), echo("msg-echo-2"), false, false))
	require.False(t, replied(), "an answer from the mailbox itself still clears the reply")
}

// A reminder's copy from the mailbox, recorded before the send itself, answers the customer only until the send
// replaces it: a reminder is not the merchant's answer, so the thread goes back to awaiting one.
func TestReminderRecordedAfterItsMailboxCopyKeepsTheThreadAwaiting(t *testing.T) {
	f := newRecoveryFixture(t)
	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	require.NoError(t, f.svc.recordNylasMessage(context.Background(), f.reply("pthread-lost"), false, false))

	var threadID string
	require.NoError(t, f.raw.QueryRow(`SELECT id FROM email_threads WHERE tenant_id = $1`, f.tenantID).Scan(&threadID))

	awaiting := func() bool {
		var r bool
		require.NoError(t, f.raw.QueryRow(`SELECT awaiting_reply FROM email_threads WHERE id = $1`, threadID).Scan(&r))

		return r
	}
	require.True(t, awaiting())

	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	_, err := f.raw.Exec(`UPDATE email_logs SET provider_message_id = NULL WHERE tenant_id = $1`, f.tenantID)
	require.NoError(t, err)
	logID := f.emailLog(t, types.EmailDeliveryStatusQueued, nil)
	copyOf := f.reply("pthread-lost")
	copyOf.ID = "msg-reminder"
	copyOf.From, copyOf.To, copyOf.Folders = []nylas.Address{{Email: "ar@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}, []string{"SENT"}
	copyOf.Date = time.Now().Add(time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(context.Background(), copyOf, false, false))
	require.False(t, awaiting(), "the copy alone reads as a mailbox answer")

	f.recordedSend(ctx, t, logID, emailtypes.SendResult{ProviderMessageID: "msg-reminder", ProviderThreadID: "pthread-lost"}, false, "", nil)
	require.True(t, awaiting(), "the reminder replacing its copy leaves the customer's message unanswered")
}

// A mailbox answer held back for a console reply applies once that reply fails, unless the customer wrote after it.
func TestAnswerHeldForAFailedConsoleReplyApplies(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-lost"), false, false))

	var threadID string
	require.NoError(t, f.raw.QueryRow(`SELECT id FROM email_threads WHERE tenant_id = $1`, f.tenantID).Scan(&threadID))

	replied := func() bool {
		var r bool
		require.NoError(t, f.raw.QueryRow(`SELECT awaiting_reply FROM email_threads WHERE id = $1`, threadID).Scan(&r))

		return r
	}
	logID := types.GenerateUUIDWithPrefix("elog")
	_, err := f.raw.Exec(`INSERT INTO email_logs (id, tenant_id, environment_id, entity_type, entity_id, customer_id, template_key, trigger,
		from_address, reply_to, to_addresses, subject, provider, delivery_status, email_thread_id, metadata, created_at, updated_at)
		VALUES ($1, $2, $3, 'invoice', 'inv_recover', 'cust_1', 'dunning_reply', 'manual', 'ar@flex.test', 'ar@flex.test',
		'["ap@acme.test"]', 'Re: Invoice INV-1', 'nylas', 'queued', $4, '{}'::jsonb, now(), now())`,
		logID, f.tenantID, recoveryEnv, threadID)
	require.NoError(t, err)

	answer := f.reply("pthread-lost")
	answer.From, answer.To, answer.Folders = []nylas.Address{{Email: "ar@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}, []string{"SENT"}
	answer.Date = time.Now().Add(time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, answer, false, false))
	require.True(t, replied(), "held while the console reply is queued")

	_, err = f.raw.Exec(`UPDATE email_logs SET delivery_status = 'failed' WHERE id = $1`, logID)
	require.NoError(t, err)
	// A second reply, queued after the answer was held, still sends: it takes the answer over.
	otherID := types.GenerateUUIDWithPrefix("elog")
	_, err = f.raw.Exec(`INSERT INTO email_logs (id, tenant_id, environment_id, entity_type, entity_id, customer_id, template_key, trigger,
		from_address, reply_to, to_addresses, subject, provider, delivery_status, email_thread_id, metadata, created_at, updated_at)
		VALUES ($1, $2, $3, 'invoice', 'inv_recover', 'cust_1', 'dunning_reply', 'manual', 'ar@flex.test', 'ar@flex.test',
		'["ap@acme.test"]', 'Re: Invoice INV-1', 'nylas', 'queued', $4, '{}'::jsonb, now(), now())`,
		otherID, f.tenantID, recoveryEnv, threadID)
	require.NoError(t, err)
	sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	require.NoError(t, f.svc.settleAnswerHeldForConsoleReply(sctx, threadID, "ar@flex.test"))
	require.True(t, replied(), "another console reply still sending holds the answer")

	_, err = f.raw.Exec(`UPDATE email_logs SET delivery_status = 'failed' WHERE id = $1`, otherID)
	require.NoError(t, err)
	require.NoError(t, f.svc.settleAnswerHeldForConsoleReply(sctx, threadID, "ar@flex.test"))
	require.False(t, replied(), "both console replies failed, so the answer held by the first stands")

	again := f.reply("pthread-lost")
	again.Date = time.Now().Add(2 * time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, again, false, false))
	require.NoError(t, f.svc.settleAnswerHeldForConsoleReply(sctx, threadID, "ar@flex.test"))
	require.True(t, replied(), "a customer message after the answer keeps the invoice in Replies")
}

// An answer held across several console replies, each queued while the one before could still be sending, applies
// when the last of them fails, even when the first was queued longer than the console reply window before it.
func TestAnswerHeldAcrossAChainOfConsoleRepliesApplies(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-lost"), false, false))
	threadID, replied := f.threadState(t)
	consoleReply := func(ago time.Duration) {
		_, err := f.raw.Exec(`INSERT INTO email_logs (id, tenant_id, environment_id, entity_type, entity_id, customer_id, template_key, trigger,
			from_address, reply_to, to_addresses, subject, provider, delivery_status, email_thread_id, metadata, created_at, updated_at)
			VALUES ($1, $2, $3, 'invoice', 'inv_recover', 'cust_1', 'dunning_reply', 'manual', 'ar@flex.test', 'ar@flex.test',
			'["ap@acme.test"]', 'Re: Invoice INV-1', 'nylas', 'queued', $4, '{}'::jsonb,
			now() - make_interval(secs => $5), now() - make_interval(secs => $5))`,
			types.GenerateUUIDWithPrefix("elog"), f.tenantID, recoveryEnv, threadID, ago.Seconds())
		require.NoError(t, err)
	}
	consoleReply(0) // the first reply, queued when the answer arrives

	answer := f.reply("pthread-lost")
	answer.From, answer.To, answer.Folders = []nylas.Address{{Email: "ar@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}, []string{"SENT"}
	answer.Date = time.Now().Add(time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, answer, false, false))
	require.True(t, replied(), "held while the first reply is sending")

	// Shift the first reply and the answer back, then queue two more, each within the window of the one before.
	_, err := f.raw.Exec(`UPDATE email_logs SET created_at = created_at - interval '18 minutes' WHERE template_key = 'dunning_reply' AND tenant_id = $1`, f.tenantID)
	require.NoError(t, err)
	_, err = f.raw.Exec(`UPDATE email_logs SET created_at = now() - interval '17 minutes', updated_at = now() - interval '17 minutes'
		WHERE provider_message_id = $1`, answer.ID)
	require.NoError(t, err)
	consoleReply(9 * time.Minute)
	consoleReply(0)
	_, err = f.raw.Exec(`UPDATE email_logs SET delivery_status = 'failed' WHERE template_key = 'dunning_reply' AND tenant_id = $1`, f.tenantID)
	require.NoError(t, err)

	sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	require.NoError(t, f.svc.settleAnswerHeldForConsoleReply(sctx, threadID, "ar@flex.test"))
	require.False(t, replied(), "the answer the first reply held applies once the last one fails")
}

// A console reply that was sent while a later one still held the answer does not release it: when the later one fails,
// the answer recorded between the two applies.
func TestAnswerHeldAcrossASentConsoleReplyApplies(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-lost"), false, false))
	threadID, replied := f.threadState(t)
	insert := func() (string, time.Time) {
		id := types.GenerateUUIDWithPrefix("elog")

		var at time.Time
		require.NoError(t, f.raw.QueryRow(`INSERT INTO email_logs (id, tenant_id, environment_id, entity_type, entity_id, customer_id, template_key, trigger,
			from_address, reply_to, to_addresses, subject, provider, delivery_status, email_thread_id, metadata, created_at, updated_at)
			VALUES ($1, $2, $3, 'invoice', 'inv_recover', 'cust_1', 'dunning_reply', 'manual', 'ar@flex.test', 'ar@flex.test',
			'["ap@acme.test"]', 'Re: Invoice INV-1', 'nylas', 'queued', $4, '{}'::jsonb,
			$5, $5) RETURNING created_at`, id, f.tenantID, recoveryEnv, threadID, time.Now()).Scan(&at))

		return id, at
	}
	first, _ := insert()
	answer := f.reply("pthread-lost")
	answer.From, answer.To, answer.Folders = []nylas.Address{{Email: "ar@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}, []string{"SENT"}
	answer.Date = time.Now().Add(time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, answer, false, false))

	second, _ := insert()

	require.True(t, replied(), "held while the replies are sending")

	_, err := f.raw.Exec(`UPDATE email_logs SET delivery_status = 'sent' WHERE id = $1`, first)
	require.NoError(t, err)
	_, err = f.raw.Exec(`UPDATE email_logs SET delivery_status = 'failed' WHERE id = $1`, second)
	require.NoError(t, err)

	sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	require.NoError(t, f.svc.settleAnswerHeldForConsoleReply(sctx, threadID, "ar@flex.test"))
	require.False(t, replied(), "the answer recorded after the sent reply was queued applies")
}

// An answer held by a console reply queued long before the next one stays held while that next reply sends, and
// applies once it fails too: no reply is left sending, however far apart the two were queued.
func TestAnswerHeldByAReplyQueuedLongBeforeTheNextAppliesWhenBothFail(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-lost"), false, false))
	threadID, replied := f.threadState(t)
	consoleReply := func(ago time.Duration) string {
		id := types.GenerateUUIDWithPrefix("elog")
		_, err := f.raw.Exec(`INSERT INTO email_logs (id, tenant_id, environment_id, entity_type, entity_id, customer_id, template_key, trigger,
			from_address, reply_to, to_addresses, subject, provider, delivery_status, email_thread_id, metadata, created_at, updated_at)
			VALUES ($1, $2, $3, 'invoice', 'inv_recover', 'cust_1', 'dunning_reply', 'manual', 'ar@flex.test', 'ar@flex.test',
			'["ap@acme.test"]', 'Re: Invoice INV-1', 'nylas', 'queued', $4, '{}'::jsonb,
			now() - make_interval(secs => $5), now() - make_interval(secs => $5))`,
			id, f.tenantID, recoveryEnv, threadID, ago.Seconds())
		require.NoError(t, err)

		return id
	}
	first := consoleReply(15 * time.Minute) // still queued, longer ago than the console reply window

	answer := f.reply("pthread-lost")
	answer.From, answer.To, answer.Folders = []nylas.Address{{Email: "ar@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}, []string{"SENT"}
	answer.Date = time.Now().Add(time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, answer, false, false))
	require.True(t, replied(), "held while the first reply is sending")

	second := consoleReply(0)
	sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)

	_, err := f.raw.Exec(`UPDATE email_logs SET delivery_status = 'failed' WHERE id = $1`, first)
	require.NoError(t, err)
	require.NoError(t, f.svc.settleAnswerHeldForConsoleReply(sctx, threadID, "ar@flex.test"))
	require.True(t, replied(), "the second reply still sending keeps the answer held")

	_, err = f.raw.Exec(`UPDATE email_logs SET delivery_status = 'failed' WHERE id = $1`, second)
	require.NoError(t, err)
	require.NoError(t, f.svc.settleAnswerHeldForConsoleReply(sctx, threadID, "ar@flex.test"))
	require.False(t, replied(), "no reply is sending, so the answer the first reply held applies")

	var held int
	require.NoError(t, f.raw.QueryRow(`SELECT count(*) FROM email_logs WHERE email_thread_id = $1 AND metadata ? 'held_for_console_reply'`, threadID).Scan(&held))
	require.Zero(t, held, "nothing is left held")
}

// consoleAnswered records a console reply to the thread as ReplyToThread leaves it when the mailbox echo was recorded
// first: the echo's row, with its provider date, is archived, and the log carries the console's send time.
func (f *recoveryFixture) consoleAnswered(t *testing.T, threadID, answeredProviderID string) time.Time {
	t.Helper()

	sentAt := time.Now()
	_, err := f.raw.Exec(`INSERT INTO email_logs (id, tenant_id, environment_id, status, entity_type, entity_id, customer_id, template_key,
		trigger, from_address, reply_to, to_addresses, subject, provider, delivery_status, direction, email_thread_id, sent_at, metadata,
		created_at, updated_at)
		SELECT $1, $2, $3, 'archived', 'invoice', entity_id, 'cust_1', 'mailbox_message', 'external', 'ar@flex.test', 'ar@flex.test',
		'["ap@acme.test"]', 'Re: Invoice INV-1', 'nylas', 'sent', 'outbound', id, $5, '{}'::jsonb, now(), now()
		FROM email_threads WHERE id = $4`,
		types.GenerateUUIDWithPrefix("elog"), f.tenantID, recoveryEnv, threadID, sentAt.Add(-3*time.Second).Truncate(time.Second))
	require.NoError(t, err)
	_, err = f.raw.Exec(`INSERT INTO email_logs (id, tenant_id, environment_id, entity_type, entity_id, customer_id, template_key, trigger,
		from_address, reply_to, to_addresses, subject, provider, provider_message_id, delivery_status, email_thread_id, answered_email_log_id,
		sent_at, metadata, created_at, updated_at)
		SELECT $1, $2, $3, 'invoice', entity_id, 'cust_1', 'dunning_reply', 'manual', 'ar@flex.test', 'ar@flex.test',
		'["ap@acme.test"]', 'Re: Invoice INV-1', 'nylas', 'msg-console', 'sent', t.id,
		(SELECT l.id FROM email_logs l WHERE l.email_thread_id = t.id AND l.provider_message_id = $5), $6, '{}'::jsonb, now(), now()
		FROM email_threads t WHERE t.id = $4`,
		types.GenerateUUIDWithPrefix("elog"), f.tenantID, recoveryEnv, threadID, answeredProviderID, sentAt)
	require.NoError(t, err)
	_, err = f.raw.Exec(`UPDATE email_threads SET awaiting_reply = false WHERE id = $1`, threadID)
	require.NoError(t, err)

	return sentAt
}

// messageID is the email log id of the provider message in the thread.
func (f *recoveryFixture) messageID(t *testing.T, threadID, providerMessageID string) string {
	t.Helper()

	var id string
	require.NoError(t, f.raw.QueryRow(`SELECT id FROM email_logs WHERE email_thread_id = $1 AND provider_message_id = $2`,
		threadID, providerMessageID).Scan(&id))

	return id
}

func (f *recoveryFixture) threadState(t *testing.T) (string, func() bool) {
	t.Helper()

	var threadID string
	require.NoError(t, f.raw.QueryRow(`SELECT id FROM email_threads WHERE tenant_id = $1`, f.tenantID).Scan(&threadID))

	return threadID, func() bool {
		var r bool
		require.NoError(t, f.raw.QueryRow(`SELECT awaiting_reply FROM email_threads WHERE id = $1`, threadID).Scan(&r))

		return r
	}
}

// The thread keeps its customer reply count and latest reply time, which the board reads: the merchant's answers and
// a copy claiming the mailbox outside Sent are not the customer's.
func TestThreadCountsTheCustomersReplies(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	first := f.reply("pthread-lost")
	first.Date = time.Now().Add(-time.Hour).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, first, false, false))
	threadID, _ := f.threadState(t)
	counts := func() (int, time.Time) {
		var (
			n  int
			at time.Time
		)
		require.NoError(t, f.raw.QueryRow(`SELECT reply_count, last_reply_at FROM email_threads WHERE id = $1 AND tenant_id = $2 AND environment_id = $3`,
			threadID, f.tenantID, recoveryEnv).Scan(&n, &at))

		return n, at
	}
	n, at := counts()
	require.Equal(t, 1, n)
	require.WithinDuration(t, time.Unix(first.Date, 0), at, time.Second)

	answer := f.reply("pthread-lost")
	answer.From, answer.To, answer.Folders = []nylas.Address{{Email: "ar@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}, []string{"SENT"}
	require.NoError(t, f.svc.recordNylasMessage(ctx, answer, false, false))
	claim := f.reply("pthread-lost")
	claim.From = []nylas.Address{{Email: "ar@flex.test"}}
	require.NoError(t, f.svc.recordNylasMessage(ctx, claim, false, false))

	n, _ = counts()
	require.Equal(t, 1, n, "neither the answer nor the claim is the customer's")

	second := f.reply("pthread-lost")
	require.NoError(t, f.svc.recordNylasMessage(ctx, second, false, false))

	n, at = counts()
	require.Equal(t, 2, n)
	require.WithinDuration(t, time.Unix(second.Date, 0), at, time.Second)
}

// A customer message written while a console reply went out, and recorded after it, puts the invoice back in Replies;
// one written before the message the reply answered does not.
func TestCustomerMessageRecordedAfterAConsoleReplyReopensTheThread(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	answered := f.reply("pthread-lost")
	answered.Date = time.Now().Add(-time.Hour).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, answered, false, false))
	threadID, replied := f.threadState(t)
	sentAt := f.consoleAnswered(t, threadID, answered.ID)

	older := f.reply("pthread-lost")
	older.Date = time.Now().Add(-2 * time.Hour).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, older, false, false))
	require.False(t, replied(), "a message from before the answered one was covered by the reply")

	during := f.reply("pthread-lost")
	during.Date = sentAt.Add(-time.Minute).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, during, false, false))
	require.True(t, replied(), "the customer wrote after the answered message, while the reply went out")
}

// The reply may answer our own last message, and a customer message in the same second as the answered one was
// written after it when it was recorded after it.
func TestConsoleReplyToOurOwnMessageReopensForASameSecondCustomerMessage(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	// Provider dates are whole seconds; the reminder's is made one too, so the two can tie.
	reminderSentAt := time.Now().Add(-time.Hour).Truncate(time.Second)
	// The customer's first message predates the reminder, so the reply covers it: only the same-second one can reopen.
	first := f.reply("pthread-lost")
	first.Date = reminderSentAt.Add(-time.Minute).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, first, false, false))
	threadID, replied := f.threadState(t)
	res, err := f.raw.Exec(`UPDATE email_logs SET sent_at = $2 WHERE email_thread_id = $1 AND provider_message_id = 'msg-out'
		AND direction = 'outbound'`, threadID, reminderSentAt)
	require.NoError(t, err)
	n, err := res.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	f.consoleAnswered(t, threadID, "msg-out")
	require.NoError(t, f.svc.recomputeReplyState(
		types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv), threadID, "ar@flex.test"))
	require.False(t, replied(), "the reply covers every message up to the reminder it answered")

	same := f.reply("pthread-lost")
	same.Date = reminderSentAt.Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, same, false, false))
	require.True(t, replied(), "written in the answered message's second, recorded after it")
}

// A mailbox answer first seen outside Sent and filed there while a console reply was queued was held for it; when
// that reply fails, the answer applies though the row was created before the reply was queued.
func TestAnswerFiledInSentWhileAConsoleReplyWasQueuedAppliesWhenItFails(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-lost"), false, false))
	threadID, replied := f.threadState(t)
	answer := f.reply("pthread-lost")
	answer.From, answer.To = []nylas.Address{{Email: "ar@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}
	answer.Date = time.Now().Add(time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, answer, false, false)) // not yet in Sent: stored, state unmoved
	require.True(t, replied())

	logID := types.GenerateUUIDWithPrefix("elog")
	_, err := f.raw.Exec(`INSERT INTO email_logs (id, tenant_id, environment_id, entity_type, entity_id, customer_id, template_key, trigger,
		from_address, reply_to, to_addresses, subject, provider, delivery_status, email_thread_id, metadata, created_at, updated_at)
		VALUES ($1, $2, $3, 'invoice', 'inv_recover', 'cust_1', 'dunning_reply', 'manual', 'ar@flex.test', 'ar@flex.test',
		'["ap@acme.test"]', 'Re: Invoice INV-1', 'nylas', 'queued', $4, '{}'::jsonb, $5, $5)`,
		logID, f.tenantID, recoveryEnv, threadID, time.Now())
	require.NoError(t, err)

	answer.Folders = []string{"SENT"}
	require.NoError(t, f.svc.recordNylasMessage(ctx, answer, false, false))
	require.True(t, replied(), "held while the console reply is queued")

	_, err = f.raw.Exec(`UPDATE email_logs SET delivery_status = 'failed' WHERE id = $1`, logID)
	require.NoError(t, err)

	sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	require.NoError(t, f.svc.settleAnswerHeldForConsoleReply(sctx, threadID, "ar@flex.test"))
	require.False(t, replied(), "filed in Sent after the reply was queued, so it was held and now applies")
}

// The reminder worker counts the same replies intake does: a message claiming the mailbox as sender, not confirmed
// in Sent, does not stop a reminder approved while the invoice was in Replies.
func TestMessageClaimingTheMailboxDoesNotStopAnApprovedReminder(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-lost"), false, false))
	threadID, replied := f.threadState(t)
	require.True(t, replied())

	// Approved by the app's clock, which also stamps when a reply was recorded.
	var invoiceID string
	require.NoError(t, f.raw.QueryRow(`SELECT entity_id FROM email_threads WHERE id = $1`, threadID).Scan(&invoiceID))
	approvedAt := time.Now()

	claim := f.reply("pthread-lost")
	claim.From, claim.To = []nylas.Address{{Email: "AR@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}
	require.NoError(t, f.svc.recordNylasMessage(ctx, claim, false, false))
	sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	got, err := f.svc.AwaitingReplySince(sctx, invoiceID, approvedAt)
	require.NoError(t, err)
	require.False(t, got, "not a reply at intake, so not one here")

	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-lost"), false, false))
	got, err = f.svc.AwaitingReplySince(sctx, invoiceID, approvedAt)
	require.NoError(t, err)
	require.True(t, got, "the customer wrote after the approval")
}

// A merchant answering as a send-as alias is the merchant: the provider's Sent folder, not the From address, decides.
// Updates are ignored until the alias's message reaches Sent, then it answers the customer like the mailbox's own.
func TestAnswerSentAsAMailboxAliasAnswersTheCustomer(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-lost"), false, false))
	_, replied := f.threadState(t)
	require.True(t, replied())

	alias := f.reply("pthread-lost")
	alias.From, alias.To = []nylas.Address{{Email: "billing@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}
	alias.Date = time.Now().Add(time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, alias, false, true), "an update outside Sent is ignored")
	require.True(t, replied())

	alias.Folders = []string{"SENT"}
	require.NoError(t, f.svc.recordNylasMessage(ctx, alias, false, true))
	require.False(t, replied(), "filed in Sent, the alias's message answers the customer")

	later := f.reply("pthread-lost")
	later.Date = time.Now().Add(2 * time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, later, false, false))
	require.True(t, replied())

	sent := f.reply("pthread-lost")
	sent.From, sent.To, sent.Folders = []nylas.Address{{Email: "billing@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}, []string{"SENT"}
	sent.Date = time.Now().Add(3 * time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, sent, false, false))
	require.False(t, replied(), "created in Sent, the alias's message answers the customer")
}

// The locked send reads the live mailbox: it holds only while published with the grant the send uses.
func TestConnectionHoldsGrantOnlyWhilePublishedWithIt(t *testing.T) {
	f := newRecoveryFixture(t)
	mailboxes := f.mailboxes(entrepo.NewConnectionRepository(f.svc.DB, f.svc.Logger, nil))
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	hash := f.svc.EncryptionService.Hash(recoveryGrant)
	holds := func(h string) bool {
		var got bool

		require.NoError(t, f.svc.DB.WithTx(ctx, func(txCtx context.Context) error {
			held, err := mailboxes.holdsGrant(txCtx, f.connID, h, false)
			got = held != nil

			return err
		}))

		return got
	}
	require.True(t, holds(hash))
	require.False(t, holds(f.svc.EncryptionService.Hash("another-grant")), "reconnected with another grant")

	// While a send holds the lock, another send goes ahead, and a change to the mailbox waits for both.
	wait := mailboxLockWait
	mailboxLockWait = 200 * time.Millisecond

	t.Cleanup(func() { mailboxLockWait = wait })

	other := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv) // its own transaction
	require.NoError(t, f.svc.DB.WithTx(ctx, func(txCtx context.Context) error {
		if _, err := mailboxes.holdsGrant(txCtx, f.connID, hash, false); err != nil {
			return err
		}

		require.NoError(t, f.svc.DB.WithTx(other, func(otherCtx context.Context) error {
			held, err := mailboxes.holdsGrant(otherCtx, f.connID, hash, false)
			require.NotNil(t, held)

			return err
		}), "sends do not wait for each other")
		err := f.svc.DB.WithTx(other, func(otherCtx context.Context) error {
			_, err := mailboxes.holdsGrant(otherCtx, f.connID, hash, true)
			return err
		})
		require.ErrorContains(t, err, "lock", "the change waits for the send")

		return nil
	}))
	_, err := f.raw.Exec(`UPDATE connections SET status = 'archived' WHERE id = $1`, f.connID)
	require.NoError(t, err)
	require.False(t, holds(hash), "archived")
}

// A grant notification finds its mailboxes across tenants by the grant alone, and each is locked only while it still
// holds that grant, in its own tenant and environment.
func TestGrantHoldersAreFoundAcrossTenantsAndLockedWhileHeld(t *testing.T) {
	f := newRecoveryFixture(t)
	mailboxes := f.mailboxes(entrepo.NewConnectionRepository(f.svc.DB, f.svc.Logger, testutil.NewInMemoryRedis()))
	hash := f.svc.EncryptionService.Hash(recoveryGrant)

	holders, err := mailboxes.grantHolders(context.Background(), hash)
	require.NoError(t, err)
	require.Len(t, holders, 1)
	require.Equal(t, f.tenantID, holders[f.connID].TenantID)
	require.Equal(t, recoveryEnv, holders[f.connID].EnvironmentID)
	none, err := mailboxes.grantHolders(context.Background(), f.svc.EncryptionService.Hash("another-grant"))
	require.NoError(t, err)
	require.Empty(t, none)

	locked := func(ctx context.Context, h string) bool {
		var got bool

		require.NoError(t, f.svc.DB.WithTx(ctx, func(txCtx context.Context) error {
			held, err := mailboxes.holdsGrant(txCtx, f.connID, h, true)
			got = held != nil

			return err
		}))

		return got
	}
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	require.True(t, locked(ctx, hash))
	require.False(t, locked(ctx, f.svc.EncryptionService.Hash("another-grant")), "reconnected with another grant")
	require.False(t, locked(types.SetEnvironmentID(ctx, "env_other"), hash), "another environment cannot lock it")

	require.NoError(t, mailboxes.markGrantDisconnected(context.Background(), recoveryGrant, time.Now()))

	var status string

	require.NoError(t, f.raw.QueryRow(`SELECT COALESCE(metadata->>$1, '') FROM connections WHERE id = $2`, types.MailboxMetaSenderStatus, f.connID).Scan(&status))
	require.Equal(t, string(types.MailboxStatusReauthRequired), status, "persisted on the mailbox")
}

// Removing a mailbox archives it only while the grant it read is still the stored one, so the grant it revokes is the
// one it retired; a reconnect that swapped the grant in meanwhile leaves the mailbox in place for another try.
func TestRemovingAMailboxRetiresTheGrantItRead(t *testing.T) {
	for _, tc := range []struct {
		name       string
		storedHash string
		archived   bool
	}{
		{"the grant read is the stored one", recoveryGrant, true},
		{"a reconnect swapped the grant in meanwhile", "newer-grant", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecoveryFixture(t)
			ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
			conns := f.svc.ConnectionRepo
			conn, err := conns.Get(ctx, f.connID)
			require.NoError(t, err)
			require.NoError(t, patchMailbox(ctx, conns, conn, map[string]interface{}{"grant_hash": f.svc.EncryptionService.Hash(tc.storedHash)}))

			err = NewMailboxService(f.svc.ServiceParams).Delete(ctx, f.connID)
			_, getErr := conns.Get(ctx, f.connID)

			if tc.archived {
				require.NoError(t, err)
				require.True(t, ierr.IsNotFound(getErr), "archived")
				require.Equal(t, 1, f.revokes, "no other mailbox holds the grant")

				return
			}

			require.True(t, ierr.IsVersionConflict(err), "refused for another try: %v", err)
			require.NoError(t, getErr, "still connected")
		})
	}
}

// A console reply's log is its request's to finish: the dispatcher never lists it, so a reply that may have gone out
// is not failed by it and offered for sending again.
func TestQueuedConsoleReplyIsNotListedForDispatch(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	reminderID := f.emailLog(t, types.EmailDeliveryStatusQueued, nil)
	replyID := types.GenerateUUIDWithPrefix("elog")
	_, err := f.raw.Exec(`INSERT INTO email_logs (id, tenant_id, environment_id, entity_type, entity_id, customer_id, template_key, trigger,
		from_address, reply_to, to_addresses, subject, provider, delivery_status, email_thread_id, metadata, created_at, updated_at)
		VALUES ($1, $2, $3, 'invoice', 'inv_recover', 'cust_1', 'dunning_reply', 'manual', 'ar@flex.test', 'ar@flex.test',
		'["ap@acme.test"]', 'Re: Invoice INV-1', 'nylas', 'queued', 'thr_1', '{}'::jsonb, now(), now())`,
		replyID, f.tenantID, recoveryEnv)
	require.NoError(t, err)

	queued, err := f.svc.EmailLogRepo.ListQueued(ctx, 10)
	require.NoError(t, err)

	var ids []string
	for _, e := range queued {
		ids = append(ids, e.ID)
	}

	require.Contains(t, ids, reminderID)
	require.NotContains(t, ids, replyID)
}

// staleGrantMatch finds the mailbox by the grant it held before a reconnect, as a match read before it would.
type staleGrantMatch struct {
	connection.Repository
	oldHash, newHash string
}

// List returns the thread lookup's mailboxes (listed by id, outside a transaction) as they were read before the
// reconnect committed newHash: still holding oldHash.
func (r staleGrantMatch) List(ctx context.Context, filter *types.ConnectionFilter) ([]*connection.Connection, error) {
	conns, err := r.Repository.List(ctx, filter)
	if err != nil || filter == nil || len(filter.ConnectionIDs) == 0 || !filter.AcrossTenants {
		return conns, err
	}

	out := make([]*connection.Connection, 0, len(conns))
	for _, c := range conns {
		if c.Metadata["grant_hash"] == r.newHash {
			cp := *c
			cp.Metadata = lo.Assign(map[string]interface{}{}, c.Metadata, map[string]interface{}{"grant_hash": r.oldHash})
			c = &cp
		}

		out = append(out, c)
	}

	return out, nil
}

// staleConnections returns the connection as it was read before a reconnect committed a new grant.
type staleConnections struct {
	connection.Repository
	hash, encryptedGrant string
}

func (r staleConnections) Get(ctx context.Context, id string) (*connection.Connection, error) {
	conn, err := r.Repository.Get(ctx, id)
	if err == nil {
		conn.Metadata["grant_hash"] = r.hash
		conn.EncryptedSecretData.Nylas = &types.NylasConnectionMetadata{GrantID: r.encryptedGrant}
	}

	return conn, err
}

// A mailbox awaiting reconnection is still removed under the grant fence: the grant read with the row must still be
// the stored one, so a reconnect committed meanwhile is not archived with its new grant left live at Nylas.
func TestRemovingAMailboxAwaitingReconnectionIsStillFenced(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	conns := f.svc.ConnectionRepo
	conn, err := conns.Get(ctx, f.connID)
	require.NoError(t, err)

	encryptedOld := conn.EncryptedSecretData.Nylas.GrantID
	encryptedNewer, err := f.svc.EncryptionService.Encrypt("newer-grant")
	require.NoError(t, err)

	secret := conn.EncryptedSecretData
	secret.Nylas = &types.NylasConnectionMetadata{GrantID: encryptedNewer}
	conn.EncryptedSecretData = secret
	require.NoError(t, patchMailbox(ctx, conns, conn, map[string]interface{}{
		types.MailboxMetaSenderStatus: string(types.MailboxStatusReauthRequired), "grant_hash": f.svc.EncryptionService.Hash("newer-grant"),
	}))
	_, _, grantErr := NewMailboxService(f.svc.ServiceParams).grant(ctx, f.connID)
	require.Error(t, grantErr, "the mailbox cannot send")

	stale := f.mailboxes(staleConnections{Repository: conns, hash: f.svc.EncryptionService.Hash(recoveryGrant), encryptedGrant: encryptedOld})
	err = stale.Delete(ctx, f.connID)
	require.True(t, ierr.IsVersionConflict(err), "refused for another try: %v", err)
	_, err = conns.Get(ctx, f.connID)
	require.NoError(t, err, "still connected")

	require.NoError(t, f.mailboxes(conns).Delete(ctx, f.connID), "removed once the read is current")
}

// A console reply Nylas may have accepted no longer holds the reply state once its send is over: its SENT copy,
// whether it arrived during the send or after it, records the reply as sent, which answers the message it answered
// and not one the customer wrote after it.
func TestEchoOfAPossiblySentConsoleReplyRecordsTheAnswer(t *testing.T) {
	for _, tc := range []struct {
		echoDuringSend, customerWroteAgain bool
	}{{true, false}, {false, false}, {true, true}, {false, true}} {
		t.Run(fmt.Sprintf("echo during send %v, customer wrote again %v", tc.echoDuringSend, tc.customerWroteAgain), func(t *testing.T) {
			f := newRecoveryFixture(t)
			ctx := context.Background()

			f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
			answered := f.reply("pthread-lost")
			require.NoError(t, f.svc.recordNylasMessage(ctx, answered, false, false))
			threadID, replied := f.threadState(t)
			require.True(t, replied())

			sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
			key := "reply:" + threadID + ":k"
			log := &emaillog.EmailLog{
				ID: types.GenerateUUIDWithPrefix("elog"), EntityType: types.SystemEntityTypeInvoice, EntityID: "inv_recover",
				CustomerID: "cust_1", TemplateKey: types.EmailTemplateDunningReply, Trigger: "manual", FromAddress: "ar@flex.test", ReplyTo: "ar@flex.test",
				ToAddresses: []string{"ap@acme.test"}, Subject: "Re: Invoice INV-1", Provider: types.EmailProviderNylas,
				DeliveryStatus: types.EmailDeliveryStatusQueued, IdempotencyKey: &key,
				EmailThreadID: &threadID, AnsweredEmailLogID: lo.ToPtr(f.messageID(t, threadID, answered.ID)), Metadata: types.Metadata{},
				BodyText: lo.ToPtr("Thanks, noted."), EnvironmentID: recoveryEnv, BaseModel: types.GetDefaultBaseModel(sctx),
			}
			require.NoError(t, f.svc.EmailLogRepo.Create(sctx, log))

			if tc.customerWroteAgain {
				require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-lost"), false, false))
			}

			echo := f.reply("pthread-lost")
			echo.ID = "msg-console-reply"
			echo.From, echo.To, echo.Body = []nylas.Address{{Email: "ar@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}, "<div>Thanks, noted.</div>"
			echo.Date = time.Now().Add(time.Second).Unix()

			echo.Folders = []string{"SENT"}
			if tc.echoDuringSend {
				require.NoError(t, f.svc.recordNylasMessage(ctx, echo, false, false))
				require.True(t, replied(), "held while the reply is sending")
			}

			cancelled, cancel := context.WithCancel(sctx)
			cancel() // the request gave up waiting on the send
			f.svc.abandonThreadReply(cancelled, log, threadID, true, context.Canceled)

			if !tc.echoDuringSend {
				require.NoError(t, f.svc.recordNylasMessage(ctx, echo, false, false))
			}

			require.Equal(t, tc.customerWroteAgain, replied(), "answered unless the customer wrote after the answered message")

			got, err := f.svc.EmailLogRepo.Get(sctx, log.ID)
			require.NoError(t, err)
			require.Equal(t, types.EmailDeliveryStatusSent, got.DeliveryStatus, "its copy confirms it went out")
			require.Equal(t, "msg-console-reply", lo.FromPtr(got.ProviderMessageID))
		})
	}
}

// A console reply that failed is recorded failed together with the answer it held: when that cannot be applied, the
// log stays queued, and the dispatcher's stalled reply sweep settles it once past the window.
func TestFailedConsoleReplyThatCannotSettleIsLeftToTheSweep(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	answered := f.reply("pthread-lost")
	require.NoError(t, f.svc.recordNylasMessage(ctx, answered, false, false))
	threadID, replied := f.threadState(t)

	sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	key := "reply:" + threadID + ":k"
	log := &emaillog.EmailLog{
		ID: types.GenerateUUIDWithPrefix("elog"), EntityType: types.SystemEntityTypeInvoice, EntityID: "inv_recover",
		CustomerID: "cust_1", TemplateKey: types.EmailTemplateDunningReply, Trigger: "manual", FromAddress: "ar@flex.test", ReplyTo: "ar@flex.test",
		ToAddresses: []string{"ap@acme.test"}, Subject: "Re: Invoice INV-1", Provider: types.EmailProviderNylas,
		DeliveryStatus: types.EmailDeliveryStatusQueued, IdempotencyKey: &key,
		EmailThreadID: &threadID, AnsweredEmailLogID: lo.ToPtr(f.messageID(t, threadID, answered.ID)), Metadata: types.Metadata{},
		EnvironmentID: recoveryEnv, BaseModel: types.GetDefaultBaseModel(sctx),
	}
	require.NoError(t, f.svc.EmailLogRepo.Create(sctx, log))
	answer := f.reply("pthread-lost")
	answer.From, answer.To = []nylas.Address{{Email: "ar@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}
	answer.Date = time.Now().Add(time.Second).Unix()
	answer.Folders = []string{"SENT"}
	require.NoError(t, f.svc.recordNylasMessage(ctx, answer, false, false))
	require.True(t, replied(), "held while the reply is sending")

	_, err := f.raw.Exec(fmt.Sprintf(`CREATE FUNCTION refuse_thread_update() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.id = '%s' THEN RAISE EXCEPTION 'thread update refused'; END IF; RETURN NEW; END $$;
		CREATE TRIGGER refuse_thread_update BEFORE UPDATE ON email_threads FOR EACH ROW EXECUTE FUNCTION refuse_thread_update()`, threadID))
	require.NoError(t, err)

	dropped := false
	drop := func() {
		if !dropped {
			_, err := f.raw.Exec(`DROP TRIGGER refuse_thread_update ON email_threads; DROP FUNCTION refuse_thread_update()`)
			require.NoError(t, err)

			dropped = true
		}
	}
	t.Cleanup(drop)
	f.svc.abandonThreadReply(sctx, log, threadID, false, ierr.NewError("rejected").Mark(ierr.ErrValidation))
	got, err := f.svc.EmailLogRepo.Get(sctx, log.ID)
	require.NoError(t, err)
	require.Equal(t, types.EmailDeliveryStatusQueued, got.DeliveryStatus, "the failure rolled back with the settlement")
	require.True(t, replied())

	drop()

	_, err = f.raw.Exec(`UPDATE email_logs SET created_at = created_at - interval '11 minutes' WHERE id = $1`, log.ID)
	require.NoError(t, err)
	// Settling reads only the database, so it runs even after the Nylas key was removed.
	apiKey := f.svc.Config.Email.Nylas.APIKey
	f.svc.Config.Email.Nylas.APIKey = ""

	t.Cleanup(func() { f.svc.Config.Email.Nylas.APIKey = apiKey })
	f.svc.SettleStalledConsoleReplies(ctx)
	require.False(t, replied(), "the sweep applied the held answer")
}

// Removing a mailbox revokes its grant, and connecting a mailbox stores its grant, under one lock per grant, so a
// reconnect is either seen as a holder before the revoke or reads the grant at Nylas after it. A removal that cannot
// take the lock keeps the mailbox, so it can be removed again.
func TestGrantRevokeAndMailboxConnectTakeTheGrantLock(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	wait := mailboxLockWait
	mailboxLockWait = 50 * time.Millisecond

	t.Cleanup(func() { mailboxLockWait = wait })

	conn, err := f.svc.ConnectionRepo.Get(ctx, f.connID)
	require.NoError(t, err)
	require.NoError(t, patchMailbox(ctx, f.svc.ConnectionRepo, conn, map[string]interface{}{"grant_hash": f.svc.EncryptionService.Hash(recoveryGrant)}))
	holder, err := f.raw.Begin()
	require.NoError(t, err)

	defer func() { _ = holder.Rollback() }()

	_, err = holder.Exec(`SELECT pg_advisory_xact_lock(hashtext($1))`, "nylas_grant:"+f.svc.EncryptionService.Hash(recoveryGrant))
	require.NoError(t, err)

	err = NewMailboxService(f.svc.ServiceParams).Delete(ctx, f.connID)
	require.True(t, ierr.IsServiceUnavailable(err), "the removal waits for the grant's lock: %v", err)
	require.Zero(t, f.revokes, "nothing is revoked while another holds the grant's lock")
	_, err = f.svc.ConnectionRepo.Get(ctx, f.connID)
	require.NoError(t, err, "the mailbox is kept to remove again")

	require.NoError(t, holder.Rollback())
	require.NoError(t, NewMailboxService(f.svc.ServiceParams).Delete(ctx, f.connID), "the mailbox is removed once the lock is free")
	require.Equal(t, 1, f.revokes)
}

// A mailbox removed or reconnected while its thread is read keeps the email marked: intake skipped what was read
// with the old grant, so the next run reads the thread again with the mailbox's current connection.
func TestThreadReadAcrossAMailboxChangeIsReadAgain(t *testing.T) {
	f := newRecoveryFixture(t)
	logID := f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	f.thread = []nylas.Message{*f.reply("pthread-lost")}
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	conn, err := f.svc.ConnectionRepo.Get(ctx, f.connID)
	require.NoError(t, err)
	require.NoError(t, patchMailbox(ctx, f.svc.ConnectionRepo, conn, map[string]interface{}{"grant_hash": f.svc.EncryptionService.Hash("newer-grant")}))

	require.True(t, ierr.IsVersionConflict(f.svc.ReconcileMailboxThread(ctx, logID)))

	var mark sql.NullString
	require.NoError(t, f.raw.QueryRow(`SELECT pending_provider_thread_id FROM email_logs WHERE id = $1`, logID).Scan(&mark))
	require.True(t, mark.Valid, "still marked, so the thread is read again")

	var threads int
	require.NoError(t, f.raw.QueryRow(`SELECT count(*) FROM email_threads WHERE tenant_id = $1`, f.tenantID).Scan(&threads))
	require.Zero(t, threads, "the sent message read with the old grant is not recorded either")
}

// A message matched by a grant the mailbox gave up before the message was stored is not recorded: the grant is
// re-checked under the mailbox's lock in the transaction that stores it.
func TestMessageOfAGrantTheMailboxNoLongerHoldsIsNotStored(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-lost"), false, false))
	threadID, _ := f.threadState(t)
	countMessages := func() int {
		var n int
		require.NoError(t, f.raw.QueryRow(`SELECT count(*) FROM email_logs WHERE email_thread_id = $1`, threadID).Scan(&n))

		return n
	}
	before := countMessages()

	// The match was read before the reconnect; the lock reads the mailbox as it is now, reconnected.
	tenantCtx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	conn, err := f.svc.ConnectionRepo.Get(tenantCtx, f.connID)
	require.NoError(t, err)

	newHash := f.svc.EncryptionService.Hash("newer-grant")
	require.NoError(t, patchMailbox(tenantCtx, f.svc.ConnectionRepo, conn, map[string]interface{}{"grant_hash": newHash}))
	svc := *f.svc
	svc.ConnectionRepo = staleGrantMatch{Repository: f.svc.ConnectionRepo, oldHash: f.svc.EncryptionService.Hash(recoveryGrant), newHash: newHash}
	require.NoError(t, svc.recordNylasMessage(ctx, f.reply("pthread-lost"), false, false))
	require.Equal(t, before, countMessages(), "the message read with the old grant was skipped")
}

// A reply Nylas accepted but that could not be recorded tells the caller it went out, and its log stays queued, so
// a retry with the same key also says to check the conversation rather than send again.
func TestSentReplyThatCannotBeRecordedSaysItWasSent(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	key := "reply:ethr_missing:k"
	log := &emaillog.EmailLog{
		ID: types.GenerateUUIDWithPrefix("elog"), EntityType: types.SystemEntityTypeInvoice, EntityID: "inv_recover",
		CustomerID: "cust_1", TemplateKey: types.EmailTemplateDunningReply, Trigger: "manual", FromAddress: "ar@flex.test", ReplyTo: "ar@flex.test",
		ToAddresses: []string{"ap@acme.test"}, Subject: "Re: Invoice INV-1", Provider: types.EmailProviderNylas,
		DeliveryStatus: types.EmailDeliveryStatusQueued, IdempotencyKey: &key, Metadata: types.Metadata{},
		EmailThreadID: lo.ToPtr("ethr_missing"),
		EnvironmentID: recoveryEnv, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	require.NoError(t, f.svc.EmailLogRepo.Create(ctx, log))

	_, err := f.svc.recordSentReply(ctx, log, "ethr_missing", "msg-sent")
	require.Error(t, err, "the thread is gone, so the reply cannot be stored")
	require.Equal(t, "The reply was sent but could not be recorded. Check the conversation before sending it again.", ierr.Hint(err), "the hint shown to the caller")
	got, err := f.svc.EmailLogRepo.Get(ctx, log.ID)
	require.NoError(t, err)
	require.Equal(t, types.EmailDeliveryStatusQueued, got.DeliveryStatus)
}

// consoleReplyLog creates a console reply's log, queued, answering the given customer message.
func (f *recoveryFixture) consoleReplyLog(ctx context.Context, t *testing.T, threadID, answeredID string) *emaillog.EmailLog {
	t.Helper()

	key := "reply:" + threadID + ":" + types.GenerateUUID()
	log := &emaillog.EmailLog{
		ID: types.GenerateUUIDWithPrefix("elog"), EntityType: types.SystemEntityTypeInvoice, EntityID: "inv_recover",
		CustomerID: "cust_1", TemplateKey: types.EmailTemplateDunningReply, Trigger: "manual", FromAddress: "ar@flex.test", ReplyTo: "ar@flex.test",
		ToAddresses: []string{"ap@acme.test"}, Subject: "Re: Invoice INV-1", Provider: types.EmailProviderNylas,
		DeliveryStatus: types.EmailDeliveryStatusQueued, IdempotencyKey: &key,
		EmailThreadID: &threadID, AnsweredEmailLogID: lo.ToPtr(f.messageID(t, threadID, answeredID)), Metadata: types.Metadata{},
		BodyText: lo.ToPtr("Thanks, we will look into it.\nThe finance team"), EnvironmentID: recoveryEnv, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	require.NoError(t, f.svc.EmailLogRepo.Create(ctx, log))

	return log
}

// copyOf is the mailbox's Sent copy of a console reply, as the provider files the body Flexprice sent: fetched, it
// carries the reply's header; the notification of it carries no headers.
func (f *recoveryFixture) copyOf(log *emaillog.EmailLog) *nylas.Message {
	m := f.reply("pthread-lost")
	m.ID = types.GenerateUUIDWithPrefix("msg-copy")
	m.From, m.To, m.Folders = []nylas.Address{{Email: "ar@flex.test"}}, []nylas.Address{{Email: log.ToAddresses[0]}}, []string{"SENT"}
	m.Body = nylas.TextToHTML(lo.FromPtr(log.BodyText))
	f.headers[m.ID] = []nylas.Header{{Name: "Received", Value: "by mail"}, {Name: consoleReplyHeader, Value: log.ID}}

	return m
}

// A customer message written before a console reply but recorded after it reopens the thread; the next reply answers
// that message, at its sender's Reply-To, not the earlier reply's recipient.
func TestReplyAfterALateCustomerMessageAnswersThatMessage(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	alice := f.reply("pthread-lost")
	alice.Date = time.Now().Add(-time.Hour).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, alice, false, false))
	threadID, awaiting := f.threadState(t)
	_, err := f.svc.recordSentReply(sctx, f.consoleReplyLog(sctx, t, threadID, alice.ID), threadID, "msg-console-1")
	require.NoError(t, err)
	require.False(t, awaiting())

	bob := f.reply("pthread-lost") // written while the reply went out, recorded after it
	bob.From, bob.ReplyTo = []nylas.Address{{Email: "bob@acme.test"}}, []nylas.Address{{Email: "billing@acme.test"}}
	bob.Date = time.Now().Add(-time.Minute).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, bob, false, false))
	require.True(t, awaiting(), "reopened")

	target, err := f.svc.loadReplyThread(sctx, "inv_recover", threadID)
	require.NoError(t, err)
	require.Equal(t, "billing@acme.test", target.recipient)
	require.Equal(t, f.messageID(t, threadID, bob.ID), target.answeredID, "the reply covers the message it answers")
	require.Equal(t, bob.ID, target.replyToMessageID)
}

// After a console reply that may have been sent, a mailbox answer that is not that reply's copy is the merchant's
// own: it answers the customer's newer message.
func TestMailboxAnswerAfterAnUncertainConsoleReplyAnswersTheCustomer(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	answered := f.reply("pthread-lost")
	answered.Date = time.Now().Add(-time.Hour).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, answered, false, false))
	threadID, awaiting := f.threadState(t)
	log := f.consoleReplyLog(sctx, t, threadID, answered.ID)
	f.svc.abandonThreadReply(sctx, log, threadID, true, context.DeadlineExceeded)

	again := f.reply("pthread-lost")
	again.Date = time.Now().Add(-time.Minute).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, again, false, false))
	require.True(t, awaiting())

	answer := f.copyOf(log)
	answer.Body = "<div>Friday works, thank you.</div>"
	delete(f.headers, answer.ID) // written in the mailbox, so it carries no console reply's header
	require.NoError(t, f.svc.recordNylasMessage(ctx, answer, false, false))
	require.False(t, awaiting(), "the merchant answered the newer message from the mailbox")
}

// A mailbox answer that starts with the words of a console reply that may have been sent is not that reply's copy:
// it answers the customer's newer message, and the console reply stays unconfirmed.
func TestMailboxAnswerStartingWithAnUncertainConsoleReplyIsNotItsCopy(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	answered := f.reply("pthread-lost")
	answered.Date = time.Now().Add(-time.Hour).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, answered, false, false))
	threadID, awaiting := f.threadState(t)
	log := f.consoleReplyLog(sctx, t, threadID, answered.ID)
	f.svc.abandonThreadReply(sctx, log, threadID, true, context.DeadlineExceeded)

	again := f.reply("pthread-lost")
	again.Date = time.Now().Add(-time.Minute).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, again, false, false))
	require.True(t, awaiting())

	answer := f.copyOf(log)
	answer.Body = nylas.TextToHTML(lo.FromPtr(log.BodyText) + "\nPlease pay the revised amount.")
	delete(f.headers, answer.ID) // written in the mailbox, so it carries no console reply's header
	require.NoError(t, f.svc.recordNylasMessage(ctx, answer, false, false))
	require.False(t, awaiting(), "the merchant answered the newer message from the mailbox")

	got, err := f.svc.EmailLogRepo.Get(sctx, log.ID)
	require.NoError(t, err)
	require.Equal(t, types.EmailDeliveryStatusFailed, got.DeliveryStatus, "the answer does not confirm the console reply")
	require.Empty(t, lo.FromPtr(got.ProviderMessageID))
}

// The copy of a console reply that quoted the customer is still that reply's copy, though its stored text leaves the
// quoted lines out: it answers only the message the reply answered. The reply's header identifies the copy even with
// a signature the provider added; a mailbox that returns no custom headers is matched by the reply's text without its
// quoted lines.
func TestCopyOfAnUncertainConsoleReplyWithQuotedLinesIsItsCopy(t *testing.T) {
	for _, headersReturned := range []bool{true, false} {
		t.Run(fmt.Sprintf("headers returned %v", headersReturned), func(t *testing.T) {
			f := newRecoveryFixture(t)
			ctx := context.Background()
			sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
			f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
			answered := f.reply("pthread-lost")
			answered.Date = time.Now().Add(-time.Hour).Unix()
			require.NoError(t, f.svc.recordNylasMessage(ctx, answered, false, false))
			threadID, awaiting := f.threadState(t)
			log := f.consoleReplyLog(sctx, t, threadID, answered.ID)
			log.BodyText = lo.ToPtr("Yes.\n> Can we pay on Friday?\nFriday works for us.")
			require.NoError(t, f.svc.EmailLogRepo.Update(sctx, log))
			f.svc.abandonThreadReply(sctx, log, threadID, true, context.DeadlineExceeded)

			next := f.reply("pthread-lost") // written after the answered message, before the copy
			next.Date = time.Now().Add(-30 * time.Second).Unix()
			require.NoError(t, f.svc.recordNylasMessage(ctx, next, false, false))

			copied := f.copyOf(log)
			if headersReturned {
				copied.Body = nylas.TextToHTML(lo.FromPtr(log.BodyText) + "\n--\nAR team, Flex")
			} else {
				delete(f.headers, copied.ID)
			}

			require.NoError(t, f.svc.recordNylasMessage(ctx, copied, false, false))
			require.True(t, awaiting(), "the customer's next message is unanswered")

			got, err := f.svc.EmailLogRepo.Get(sctx, log.ID)
			require.NoError(t, err)
			require.Equal(t, types.EmailDeliveryStatusSent, got.DeliveryStatus, "the copy confirms the reply went out")
			require.Equal(t, copied.ID, lo.FromPtr(got.ProviderMessageID))
		})
	}
}

// The copy of a console reply that may have been sent records the reply, which answers only the message it answered:
// a customer message written after that one stays unanswered whether it is recorded before the copy or after it.
func TestCopyOfAnUncertainConsoleReplyAnswersOnlyItsMessage(t *testing.T) {
	for _, customerFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("customer message recorded first %v", customerFirst), func(t *testing.T) {
			f := newRecoveryFixture(t)
			ctx := context.Background()
			sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
			f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
			answered := f.reply("pthread-lost")
			answered.Date = time.Now().Add(-time.Hour).Unix()
			require.NoError(t, f.svc.recordNylasMessage(ctx, answered, false, false))
			threadID, awaiting := f.threadState(t)
			log := f.consoleReplyLog(sctx, t, threadID, answered.ID)
			f.svc.abandonThreadReply(sctx, log, threadID, true, context.DeadlineExceeded)

			copied := f.copyOf(log)
			next := f.reply("pthread-lost") // written after the answered message, before the copy
			next.Date = time.Now().Add(-30 * time.Second).Unix()

			first, second := next, copied
			if !customerFirst {
				first, second = copied, next
			}

			require.NoError(t, f.svc.recordNylasMessage(ctx, first, false, false))
			require.NoError(t, f.svc.recordNylasMessage(ctx, second, false, false))
			require.True(t, awaiting(), "the customer's next message is unanswered")

			got, err := f.svc.EmailLogRepo.Get(sctx, log.ID)
			require.NoError(t, err)
			require.Equal(t, types.EmailDeliveryStatusSent, got.DeliveryStatus, "the copy confirms the reply went out")
			require.Equal(t, copied.ID, lo.FromPtr(got.ProviderMessageID))
		})
	}
}

// A console reply the stalled reply sweep marked as possibly sent is still recorded by its copy, however long after
// it was queued the copy arrives, and answers only the message it answered.
func TestCopyOfAStalledConsoleReplyAnswersOnlyItsMessage(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	answered := f.reply("pthread-lost")
	answered.Date = time.Now().Add(-time.Hour).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, answered, false, false))
	threadID, awaiting := f.threadState(t)
	log := f.consoleReplyLog(sctx, t, threadID, answered.ID)
	_, err := f.raw.Exec(`UPDATE email_logs SET created_at = created_at - interval '11 minutes' WHERE id = $1`, log.ID)
	require.NoError(t, err)
	f.svc.SettleStalledConsoleReplies(ctx)

	next := f.reply("pthread-lost")
	next.Date = time.Now().Add(-30 * time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, next, false, false))
	require.NoError(t, f.svc.recordNylasMessage(ctx, f.copyOf(log), false, false))
	require.True(t, awaiting(), "the copy answers the message the reply answered, not the newer one")
}

// A console reply still queued past the window, before the sweep takes it over, holds its copy: the copy cannot say
// which message the reply answered, so a customer message written before the copy stays unanswered.
func TestCopyOfAConsoleReplyQueuedPastTheWindowIsHeld(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	answered := f.reply("pthread-lost")
	answered.Date = time.Now().Add(-time.Hour).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, answered, false, false))
	threadID, awaiting := f.threadState(t)
	log := f.consoleReplyLog(sctx, t, threadID, answered.ID)
	_, err := f.raw.Exec(`UPDATE email_logs SET created_at = created_at - interval '11 minutes' WHERE id = $1`, log.ID)
	require.NoError(t, err)

	next := f.reply("pthread-lost")
	next.Date = time.Now().Add(-30 * time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, next, false, false))
	require.NoError(t, f.svc.recordNylasMessage(ctx, f.copyOf(log), false, false))
	require.True(t, awaiting(), "held until the reply is settled")

	f.svc.SettleStalledConsoleReplies(ctx)
	require.True(t, awaiting(), "the copy answers the message the reply answered, not the newer one")

	got, err := f.svc.EmailLogRepo.Get(sctx, log.ID)
	require.NoError(t, err)
	require.Equal(t, types.EmailDeliveryStatusSent, got.DeliveryStatus, "its copy confirms it went out")
}

// One headerless copy matching two console replies that may have been sent settles neither: either may be the one
// that went out. The copy is held, so it does not answer the customer as the merchant's own message either, even once
// the reply sending as it arrived fails.
func TestHeaderlessCopyOfTwoUncertainConsoleRepliesSettlesNeither(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	answered := f.reply("pthread-lost")
	answered.Date = time.Now().Add(-time.Hour).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, answered, false, false))
	threadID, awaiting := f.threadState(t)
	first := f.consoleReplyLog(sctx, t, threadID, answered.ID)
	f.svc.abandonThreadReply(sctx, first, threadID, true, context.DeadlineExceeded)
	second := f.consoleReplyLog(sctx, t, threadID, answered.ID)

	copied := f.copyOf(second)
	delete(f.headers, copied.ID) // the mailbox returns no custom headers
	require.NoError(t, f.svc.recordNylasMessage(ctx, copied, false, false))
	require.True(t, awaiting(), "held while the second reply is sending")

	f.svc.abandonThreadReply(sctx, second, threadID, true, context.DeadlineExceeded)
	require.True(t, awaiting(), "the copy may be either reply's, so it answers nothing")

	for _, l := range []*emaillog.EmailLog{first, second} {
		got, err := f.svc.EmailLogRepo.Get(sctx, l.ID)
		require.NoError(t, err)
		require.Equal(t, types.EmailDeliveryStatusFailed, got.DeliveryStatus, "neither reply is confirmed")
		require.True(t, replyMayHaveSent(got))
		require.Empty(t, lo.FromPtr(got.ProviderMessageID))
	}
}

// A headerless copy matching a timed-out console reply and its retry is the first reply's once the retry is rejected,
// which sends nothing: the reply is confirmed and answers the customer, whether the copy arrives before the rejection
// or after it.
func TestHeaderlessCopySettlesTheReplyLeftOnceItsRetryIsRejected(t *testing.T) {
	for name, copyFirst := range map[string]bool{"copy before the rejection": true, "copy after the rejection": false} {
		t.Run(name, func(t *testing.T) {
			f := newRecoveryFixture(t)
			ctx := context.Background()
			sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
			f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
			answered := f.reply("pthread-lost")
			answered.Date = time.Now().Add(-time.Hour).Unix()
			require.NoError(t, f.svc.recordNylasMessage(ctx, answered, false, false))
			threadID, awaiting := f.threadState(t)
			first := f.consoleReplyLog(sctx, t, threadID, answered.ID)
			f.svc.abandonThreadReply(sctx, first, threadID, true, context.DeadlineExceeded)
			retry := f.consoleReplyLog(sctx, t, threadID, answered.ID)

			copied := f.copyOf(first)
			delete(f.headers, copied.ID) // the mailbox returns no custom headers
			reject := func() {
				f.svc.abandonThreadReply(sctx, retry, threadID, true, ierr.NewError("rejected").Mark(ierr.ErrValidation))
			}

			if copyFirst {
				require.NoError(t, f.svc.recordNylasMessage(ctx, copied, false, false))
				require.True(t, awaiting(), "the copy may be the retry's while it is sending")
				reject()
			} else {
				reject()
				require.NoError(t, f.svc.recordNylasMessage(ctx, copied, false, false))
			}

			got, err := f.svc.EmailLogRepo.Get(sctx, first.ID)
			require.NoError(t, err)
			require.Equal(t, types.EmailDeliveryStatusSent, got.DeliveryStatus, "its copy confirms it went out")
			require.Equal(t, copied.ID, lo.FromPtr(got.ProviderMessageID))
			require.False(t, awaiting(), "the confirmed reply answered the customer")
		})
	}
}

// A copy held because it may be either of two console replies' does not hide the merchant's own earlier answer: once
// the reply sending as it arrived fails, the mailbox answer to the customer's newer message is released.
func TestAmbiguousCopyLeavesAnEarlierMailboxAnswerToAnswer(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	answered := f.reply("pthread-lost")
	answered.Date = time.Now().Add(-time.Hour).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, answered, false, false))
	threadID, awaiting := f.threadState(t)
	first := f.consoleReplyLog(sctx, t, threadID, answered.ID)
	f.svc.abandonThreadReply(sctx, first, threadID, true, context.DeadlineExceeded)
	second := f.consoleReplyLog(sctx, t, threadID, answered.ID)

	again := f.reply("pthread-lost")
	again.Date = time.Now().Add(-40 * time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, again, false, false))

	answer := f.copyOf(second)
	answer.Body, answer.Date = nylas.TextToHTML("We received your note and will reply shortly."), time.Now().Add(-20*time.Second).Unix()
	delete(f.headers, answer.ID) // written in the mailbox
	require.NoError(t, f.svc.recordNylasMessage(ctx, answer, false, false))

	copied := f.copyOf(second)
	delete(f.headers, copied.ID) // the mailbox returns no custom headers
	require.NoError(t, f.svc.recordNylasMessage(ctx, copied, false, false))
	require.True(t, awaiting(), "held while the second reply is sending")

	f.svc.abandonThreadReply(sctx, second, threadID, true, context.DeadlineExceeded)
	require.False(t, awaiting(), "the merchant answered the newer message from the mailbox")

	var held bool
	require.NoError(t, f.raw.QueryRow(`SELECT metadata->>$2 = 'true' FROM email_logs WHERE id = $1`,
		f.messageID(t, threadID, copied.ID), emaillog.MetaHeldForConsoleReply).Scan(&held))
	require.True(t, held, "the copy may be either reply's, so it still answers nothing")
}

// A mailbox answer held because it may be either of two console replies' copies is the merchant's own once both
// replies' copies arrive carrying their headers: it answers the customer's newer message.
func TestMailboxAnswerHeldAsAmbiguousAnswersOnceTheRepliesCopiesArrive(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	answered := f.reply("pthread-lost")
	answered.Date = time.Now().Add(-time.Hour).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, answered, false, false))
	threadID, awaiting := f.threadState(t)
	first := f.consoleReplyLog(sctx, t, threadID, answered.ID)
	f.svc.abandonThreadReply(sctx, first, threadID, true, context.DeadlineExceeded)
	second := f.consoleReplyLog(sctx, t, threadID, answered.ID)
	f.svc.abandonThreadReply(sctx, second, threadID, true, context.DeadlineExceeded)

	again := f.reply("pthread-lost")
	again.Date = time.Now().Add(-40 * time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, again, false, false))

	answer := f.copyOf(second)
	delete(f.headers, answer.ID) // written in the mailbox with the replies' text
	require.NoError(t, f.svc.recordNylasMessage(ctx, answer, false, false))
	require.True(t, awaiting(), "the answer may be either reply's copy")

	for _, l := range []*emaillog.EmailLog{first, second} {
		c := f.copyOf(l)
		c.Date = time.Now().Add(-time.Minute).Unix()
		require.NoError(t, f.svc.recordNylasMessage(ctx, c, false, false))

		got, err := f.svc.EmailLogRepo.Get(sctx, l.ID)
		require.NoError(t, err)
		require.Equal(t, types.EmailDeliveryStatusSent, got.DeliveryStatus, "its copy confirms it went out")
		require.Equal(t, c.ID, lo.FromPtr(got.ProviderMessageID))
	}

	require.False(t, awaiting(), "neither reply's copy is the answer, so the merchant answered the newer message")
}

// A mailbox answer with a console reply's text and recipient, sent after the window the reply could have gone out in,
// is the merchant's own answer: it answers the customer's newer message and leaves the reply unconfirmed.
func TestMailboxAnswerWithAnUncertainConsoleReplysTextAfterItsWindowIsNotItsCopy(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	answered := f.reply("pthread-lost")
	answered.Date = time.Now().Add(-time.Hour).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, answered, false, false))
	threadID, awaiting := f.threadState(t)
	log := f.consoleReplyLog(sctx, t, threadID, answered.ID)
	_, err := f.raw.Exec(`UPDATE email_logs SET created_at = created_at - interval '20 minutes' WHERE id = $1`, log.ID)
	require.NoError(t, err)
	f.svc.SettleStalledConsoleReplies(ctx)

	again := f.reply("pthread-lost")
	again.Date = time.Now().Add(-time.Minute).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, again, false, false))
	require.True(t, awaiting())

	answer := f.copyOf(log)
	delete(f.headers, answer.ID) // written in the mailbox, so it carries no console reply's header
	require.NoError(t, f.svc.recordNylasMessage(ctx, answer, false, false))
	require.False(t, awaiting(), "the merchant answered the newer message from the mailbox")

	got, err := f.svc.EmailLogRepo.Get(sctx, log.ID)
	require.NoError(t, err)
	require.Equal(t, types.EmailDeliveryStatusFailed, got.DeliveryStatus, "the answer does not confirm the console reply")
	require.Empty(t, lo.FromPtr(got.ProviderMessageID))
}

// A reply whose request outlived the window is taken over by the sweep and confirmed by its copy; the request's late
// send error then leaves that recorded outcome alone rather than writing the queued snapshot it started from.
func TestLateSendErrorLeavesASettledConsoleReplyAlone(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	answered := f.reply("pthread-lost")
	answered.Date = time.Now().Add(-time.Hour).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, answered, false, false))
	threadID, awaiting := f.threadState(t)
	log := f.consoleReplyLog(sctx, t, threadID, answered.ID)
	_, err := f.raw.Exec(`UPDATE email_logs SET created_at = created_at - interval '11 minutes' WHERE id = $1`, log.ID)
	require.NoError(t, err)
	f.svc.SettleStalledConsoleReplies(ctx)

	copied := f.copyOf(log)
	require.NoError(t, f.svc.recordNylasMessage(ctx, copied, false, false))
	require.False(t, awaiting(), "the copy recorded the reply")

	f.svc.abandonThreadReply(sctx, log, threadID, true, ierr.NewError("nylas returned HTTP 502").Mark(ierr.ErrServiceUnavailable))

	got, err := f.svc.EmailLogRepo.Get(sctx, log.ID)
	require.NoError(t, err)
	require.Equal(t, types.EmailDeliveryStatusSent, got.DeliveryStatus, "the recorded outcome stands")
	require.Equal(t, copied.ID, lo.FromPtr(got.ProviderMessageID))
	require.NotNil(t, got.SentAt)
	require.False(t, awaiting())
}

// A console reply to an older message leaves a newer customer message unanswered, but a mailbox answer to that
// newer message, held while the console reply was sending, applies when it is recorded.
func TestSentConsoleReplyAppliesTheMailboxAnswerItHeld(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	answered := f.reply("pthread-lost")
	require.NoError(t, f.svc.recordNylasMessage(ctx, answered, false, false))
	threadID, replied := f.threadState(t)
	log := f.consoleReplyLog(sctx, t, threadID, answered.ID)

	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-lost"), false, false)) // the customer writes again
	answer := f.reply("pthread-lost")
	answer.From, answer.To, answer.Folders = []nylas.Address{{Email: "ar@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}, []string{"SENT"}
	answer.Date = time.Now().Add(time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, answer, false, false))
	require.True(t, replied(), "held while the console reply is sending")

	_, err := f.svc.recordSentReply(sctx, log, threadID, "msg-console")
	require.NoError(t, err)
	require.False(t, replied(), "the mailbox answered the newer message")
}

// A mailbox answer held while a console reply was sending is released when the reply is recorded, even with no newer
// customer message yet: one written before that answer but delivered after the reply is covered by it.
func TestSentConsoleReplyReleasesItsHeldAnswerForALateCustomerMessage(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	answered := f.reply("pthread-lost")
	answered.Date = time.Now().Add(-time.Hour).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, answered, false, false))
	threadID, replied := f.threadState(t)
	log := f.consoleReplyLog(sctx, t, threadID, answered.ID)

	answer := f.reply("pthread-lost")
	answer.From, answer.To, answer.Folders = []nylas.Address{{Email: "ar@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}, []string{"SENT"}
	answer.Date = time.Now().Add(-10 * time.Minute).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, answer, false, false))
	require.True(t, replied(), "held while the console reply is sending")

	var held bool
	require.NoError(t, f.raw.QueryRow(`SELECT metadata ? $2 FROM email_logs WHERE email_thread_id = $1 AND provider_message_id = $3`,
		threadID, emaillog.MetaHeldForConsoleReply, answer.ID).Scan(&held))
	require.True(t, held)

	_, err := f.svc.recordSentReply(sctx, log, threadID, "msg-console")
	require.NoError(t, err)
	require.False(t, replied(), "the console reply answered the customer")

	late := f.reply("pthread-lost") // written before the mailbox answer, delivered after the console reply was recorded
	late.Date = time.Now().Add(-30 * time.Minute).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, late, false, false))
	require.False(t, replied(), "the mailbox answer, written after it, covers the late message")
}

// Messages arrive out of order: a reply to the customer's latest message, by when it was written, covers an earlier
// message recorded after it.
func TestReplyToTheLatestMessageCoversAnEarlierOneRecordedLater(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	latest := f.reply("pthread-lost")
	latest.Date = time.Now().Add(-time.Hour).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, latest, false, false))
	earlier := f.reply("pthread-lost")
	earlier.Date = time.Now().Add(-2 * time.Hour).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, earlier, false, false))
	threadID, awaiting := f.threadState(t)
	require.True(t, awaiting())
	log := f.consoleReplyLog(sctx, t, threadID, latest.ID)

	_, err := f.svc.recordSentReply(sctx, log, threadID, "msg-console")
	require.NoError(t, err)
	require.False(t, awaiting(), "the reply answered the latest message, so the earlier one is covered")
}

// A failed console reply's settlement leaves alone a console reply already recorded: a late customer message that
// reopened the thread after it stays in Replies.
func TestFailedConsoleReplyDoesNotUndoAReopen(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	answered := f.reply("pthread-lost")
	answered.Date = time.Now().Add(-10 * time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, answered, false, false))
	threadID, replied := f.threadState(t)
	failed := f.consoleReplyLog(sctx, t, threadID, answered.ID)
	sent := f.consoleReplyLog(sctx, t, threadID, answered.ID)

	_, err := f.svc.recordSentReply(sctx, sent, threadID, "msg-console")
	require.NoError(t, err)
	require.False(t, replied(), "the console reply answered the customer")

	late := f.reply("pthread-lost") // written after the answered message, before the console reply, recorded late
	late.Date = time.Now().Add(-5 * time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, late, false, false))
	require.True(t, replied(), "reopened")

	f.svc.abandonThreadReply(sctx, failed, threadID, false, ierr.NewError("rejected").Mark(ierr.ErrValidation))
	require.True(t, replied(), "the failed reply's settlement does not reapply the recorded console reply")
}

// A console reply whose request stopped mid-send is taken over once past the window: it is marked possibly sent, so
// it is not offered again. The merchant's own mailbox answer held for it moves the invoice out of Replies; the
// reply's copy records it as sent, answering only the message it answered.
func TestStalledConsoleReplyReleasesTheAnswerItHeld(t *testing.T) {
	for _, tc := range []struct{ customerWroteAgain, anotherReplySending, answerIsItsCopy bool }{
		{false, false, false}, {true, false, false}, {false, true, false}, {false, false, true}, {true, false, true},
	} {
		customerWroteAgain := tc.customerWroteAgain
		t.Run(fmt.Sprintf("customer wrote again %v, another reply sending %v, answer is its copy %v",
			customerWroteAgain, tc.anotherReplySending, tc.answerIsItsCopy), func(t *testing.T) {
			f := newRecoveryFixture(t)
			ctx := context.Background()

			f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
			answered := f.reply("pthread-lost")
			require.NoError(t, f.svc.recordNylasMessage(ctx, answered, false, false))
			threadID, replied := f.threadState(t)

			logID := types.GenerateUUIDWithPrefix("elog")
			_, err := f.raw.Exec(`INSERT INTO email_logs (id, tenant_id, environment_id, entity_type, entity_id, customer_id, template_key, trigger,
				from_address, reply_to, to_addresses, subject, provider, delivery_status, email_thread_id, answered_email_log_id, metadata,
				body_text, created_at, updated_at)
				VALUES ($1, $2, $3, 'invoice', 'inv_recover', 'cust_1', 'dunning_reply', 'manual', 'ar@flex.test', 'ar@flex.test',
				'["ap@acme.test"]', 'Re: Invoice INV-1', 'nylas', 'queued', $4::text,
				(SELECT id FROM email_logs WHERE email_thread_id = $4::text AND provider_message_id = $5), '{}'::jsonb,
				'Thanks, noted.', now(), now())`,
				logID, f.tenantID, recoveryEnv, threadID, answered.ID)
			require.NoError(t, err)

			if customerWroteAgain {
				require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-lost"), false, false))
			}

			answer := f.reply("pthread-lost")
			answer.From, answer.To = []nylas.Address{{Email: "ar@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}
			answer.Date = time.Now().Add(time.Second).Unix()
			answer.Folders = []string{"SENT"}

			if tc.answerIsItsCopy {
				answer.Body = "<div>Thanks, noted.</div>"
			}

			require.NoError(t, f.svc.recordNylasMessage(ctx, answer, false, false))
			require.True(t, replied(), "held while the console reply is sending")

			f.svc.SettleStalledConsoleReplies(ctx)
			require.True(t, replied(), "within the window the request may still finish it")

			// The reply was queued 11 minutes ago, and every message in the thread came then too.
			_, err = f.raw.Exec(`UPDATE email_logs SET created_at = created_at - interval '11 minutes',
				sent_at = sent_at - interval '11 minutes' WHERE email_thread_id = $1`, threadID)
			require.NoError(t, err)

			if tc.anotherReplySending {
				_, err = f.raw.Exec(`INSERT INTO email_logs (id, tenant_id, environment_id, entity_type, entity_id, customer_id, template_key, trigger,
					from_address, reply_to, to_addresses, subject, provider, delivery_status, email_thread_id, metadata, created_at, updated_at)
					VALUES ($1, $2, $3, 'invoice', 'inv_recover', 'cust_1', 'dunning_reply', 'manual', 'ar@flex.test', 'ar@flex.test',
					'["ap@acme.test"]', 'Re: Invoice INV-1', 'nylas', 'queued', $4, '{}'::jsonb, now(), now())`,
					types.GenerateUUIDWithPrefix("elog"), f.tenantID, recoveryEnv, threadID)
				require.NoError(t, err)
			}

			f.svc.SettleStalledConsoleReplies(ctx)
			require.Equal(t, tc.anotherReplySending || (customerWroteAgain && tc.answerIsItsCopy), replied(),
				"the held answer applies unless another reply still holds it; the reply's copy answers only its message")

			var (
				status string
				reason sql.NullString
			)
			require.NoError(t, f.raw.QueryRow(`SELECT delivery_status, status_reason FROM email_logs WHERE id = $1`, logID).
				Scan(&status, &reason))
			if tc.answerIsItsCopy {
				require.Equal(t, "sent", status, "its copy confirms it went out")
			} else {
				require.Equal(t, "failed", status, "taken over once, so it is not listed again")
				require.True(t, replyMayHaveSent(&emaillog.EmailLog{StatusReason: &reason.String}), "so a retry says to check the conversation: %v", reason.String)
			}
		})
	}
}

// patchMailbox writes patch over the stored mailbox's metadata, as a reconnect or removal would.
func patchMailbox(ctx context.Context, repo connection.Repository, conn *connection.Connection, patch map[string]interface{}) error {
	conn.Metadata = lo.Assign(map[string]interface{}{}, conn.Metadata, patch)

	return repo.Update(ctx, conn)
}
