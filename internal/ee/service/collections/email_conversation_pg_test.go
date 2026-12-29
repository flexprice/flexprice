package collections

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	ierr "github.com/flexprice/flexprice/internal/errors"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// conversationFixture is a tenant's mailbox in a real database, with the conversation composed from the thread and
// email log repositories as the services compose it.
type conversationFixture struct {
	ctx, other context.Context
	raw        *sql.DB
	p          *conversationService
	tenantID   string
	connID     string
}

func newConversationFixture(t *testing.T) *conversationFixture {
	t.Helper()
	raw, db, log := realPostgres(t)
	f := &conversationFixture{
		raw: raw, tenantID: types.GenerateUUIDWithPrefix("tenant"), connID: types.GenerateUUIDWithPrefix("conn"),
		p: &conversationService{Params{DB: db, Logger: log, EmailLogRepo: entrepo.NewEmailLogRepository(db, log), EmailThreadRepo: entrepo.NewEmailThreadRepository(db, log)}},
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
		Subject: lo.ToPtr("Invoice INV-1"), ThreadStatus: types.EmailThreadStatusOpen, LastMessageAt: &at,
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
	require.NoError(t, f.p.touchThread(f.ctx, threadID, sentAt))

	return id
}

func (f *conversationFixture) replyState(t *testing.T, threadID string) (bool, *time.Time) {
	t.Helper()

	var (
		awaiting bool
		at       sql.NullTime
	)
	require.NoError(t, f.raw.QueryRow(`SELECT awaiting_reply, last_exchange_at FROM email_threads WHERE id = $1`, threadID).Scan(&awaiting, &at))

	if !at.Valid {
		return awaiting, nil
	}

	return awaiting, &at.Time
}

// A second send into the same provider thread reuses its thread and only moves its activity forward, leaving the
// reply state alone; the same provider message is stored once, whatever direction a later copy claims.
func TestConversationUpsertAndRecordAreIdempotent(t *testing.T) {
	f := newConversationFixture(t)
	base := time.Now().UTC().Truncate(time.Second)

	first := f.upsert(f.ctx, t, "inv_thread", "pthread-1", base)
	_, err := f.raw.Exec(`UPDATE email_threads SET awaiting_reply = true, last_exchange_at = $2 WHERE id = $1`, first, base)
	require.NoError(t, err)
	require.Equal(t, first, f.upsert(f.ctx, t, "inv_thread", "pthread-1", base.Add(-time.Hour)))
	require.Equal(t, first, f.upsert(f.ctx, t, "inv_thread", "pthread-1", base.Add(time.Hour)))

	var lastMessageAt time.Time
	require.NoError(t, f.raw.QueryRow(`SELECT last_message_at FROM email_threads WHERE id = $1`, first).Scan(&lastMessageAt))
	require.True(t, lastMessageAt.Equal(base.Add(time.Hour)), "activity only moves forward")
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

	threads, err := f.p.listInvoiceThreadRows(f.ctx, []string{"inv_thread"})
	require.NoError(t, err)
	require.Len(t, threads, 1)
	messages, err := f.p.threadLogs(f.ctx, threads[0].ID)
	require.NoError(t, err)
	require.Len(t, messages, 1, "the copies were not stored")
	listed := messages[0]
	require.Equal(t, msg, listed.ID, "listed by its email log id")
	require.Equal(t, types.EmailDirectionInbound, listed.Direction)
	require.Equal(t, "Acme AP", lo.FromPtr(listed.FromName))
	require.Equal(t, []string{"INV-1.pdf"}, listed.Attachments)
	require.True(t, lo.FromPtr(listed.SentAt).Equal(base))

	threads, err = f.p.listInvoiceThreadRows(f.other, []string{"inv_thread"})
	require.NoError(t, err)
	require.Empty(t, threads, "another environment sees none of the tenant's threads")
}

// Closing an invoice's threads closes each of them in its environment only; a later message in a closed thread does not
// reopen it.
func TestConversationCloseEntityThreadsClosesOnlyThatInvoice(t *testing.T) {
	f := newConversationFixture(t)
	base := time.Now().UTC().Truncate(time.Second)
	first := f.upsert(f.ctx, t, "inv_paid", "pthread-paid-1", base)
	second := f.upsert(f.ctx, t, "inv_paid", "pthread-paid-2", base)
	other := f.upsert(f.ctx, t, "inv_owed", "pthread-owed", base)
	otherEnv := f.upsert(f.other, t, "inv_paid", "pthread-paid-1", base)

	require.NoError(t, f.p.DB.WithTx(f.ctx, func(txCtx context.Context) error {
		return f.p.closeEntityThreads(txCtx, types.SystemEntityTypeInvoice, "inv_paid")
	}))
	require.NoError(t, f.p.closeEntityThreads(f.ctx, types.SystemEntityTypeInvoice, "inv_paid"), "closing again is a no-op")

	require.Equal(t, types.EmailThreadStatusClosed, f.threadStatus(t, first))
	require.Equal(t, types.EmailThreadStatusClosed, f.threadStatus(t, second))
	require.Equal(t, types.EmailThreadStatusOpen, f.threadStatus(t, other), "another invoice's thread stays open")
	require.Equal(t, types.EmailThreadStatusOpen, f.threadStatus(t, otherEnv), "another environment's thread stays open")

	require.Equal(t, first, f.upsert(f.ctx, t, "inv_paid", "pthread-paid-1", base.Add(time.Hour)))
	require.Equal(t, types.EmailThreadStatusClosed, f.threadStatus(t, first), "a later message does not reopen it")
}

// A merchant follow-up before the customer has written is no exchange: the invoice is neither awaiting nor answered,
// and its newest exchange stays in the thread the customer wrote in.
func TestConversationMerchantFollowUpAloneIsNoExchange(t *testing.T) {
	f := newConversationFixture(t)
	noon := time.Now().UTC().Truncate(time.Hour)
	threadID := f.upsert(f.ctx, t, "inv_thread", "pthread-follow-up", noon)
	f.record(t, threadID, "msg-follow-up", types.EmailDirectionOutbound, noon.Add(time.Minute))
	require.NoError(t, f.p.recomputeReplyState(f.ctx, threadID, "ar@flex.test"))
	awaiting, at := f.replyState(t, threadID)
	require.False(t, awaiting)
	require.Nil(t, at, "a follow-up alone is not counted as an answer")

	f.record(t, threadID, "msg-customer", types.EmailDirectionInbound, noon.Add(2*time.Minute))
	require.NoError(t, f.p.recomputeReplyState(f.ctx, threadID, "ar@flex.test"))
	awaiting, at = f.replyState(t, threadID)
	require.True(t, awaiting, "the customer's message after the follow-up awaits an answer")
	require.True(t, lo.FromPtr(at).Equal(noon.Add(2*time.Minute)))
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

	threads, err := f.p.listInvoiceThreadRows(f.ctx, []string{"inv_thread"})
	require.NoError(t, err)
	replies, err := f.p.listCustomerReplies(f.ctx, threads)
	require.NoError(t, err)
	require.Equal(t, []string{customer}, lo.Map(replies, func(e *emaillog.EmailLog, _ int) string { return e.ID }))
}

func TestConversationReplyStateConvergesWhateverTheArrivalOrder(t *testing.T) {
	noon := time.Now().UTC().Truncate(time.Hour)
	orders := [][]string{
		{"first", "late", "answer", "old", "claim"},
		{"claim", "old", "answer", "late", "first"},
		{"first", "answer", "claim", "late", "old"},
		{"late", "first", "claim", "old", "answer"},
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
				"old":    threadMessage(f.ctx, threadID, types.GenerateUUID(), types.EmailDirectionInbound, noon.Add(-time.Hour)),
				"claim":  threadMessage(f.ctx, threadID, types.GenerateUUID(), types.EmailDirectionInbound, noon.Add(5*time.Minute)),
			}
			rows["claim"].FromAddress = "AR@flex.test"

			for _, key := range order {
				if key == "answer" && !answered {
					continue
				}

				_, recorded, err := f.p.recordThreadMessage(f.ctx, rows[key])
				require.NoError(t, err, name)
				require.True(t, recorded, name)
				require.NoError(t, f.p.recomputeReplyState(f.ctx, threadID, "ar@flex.test"), name)
			}

			awaiting, at := f.replyState(t, threadID)
			require.Equal(t, !answered, awaiting, name)

			want := lo.Ternary(answered, noon.Add(2*time.Minute), noon.Add(time.Minute))
			require.True(t, lo.FromPtr(at).Equal(want), "%s: a message claiming the mailbox is not an exchange, got %v", name, at)
		}

		threadID := f.upsert(f.ctx, t, "inv_thread", "pthread-order-0", noon)
		_, err := f.raw.Exec(`UPDATE email_threads SET awaiting_reply = $2 WHERE id = $1`, threadID, answered)
		require.NoError(t, err)
		require.True(t, ierr.IsNotFound(f.p.recomputeReplyState(f.other, threadID, "ar@flex.test")))
		awaiting, _ := f.replyState(t, threadID)
		require.Equal(t, answered, awaiting, "another environment cannot change the thread")
	}
}

func TestConversationWritesByIDReportAMissingRow(t *testing.T) {
	f := newConversationFixture(t)
	noon := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	threadID := f.upsert(f.ctx, t, "inv_thread", "pthread-missing", noon)
	f.record(t, threadID, "msg-missing", types.EmailDirectionInbound, noon)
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
		require.True(t, ierr.IsNotFound(f.p.touchThread(ctx, id, noon)), name)
		require.True(t, ierr.IsNotFound(f.p.recomputeReplyState(ctx, id, "ar@flex.test")), name)
	}
}
