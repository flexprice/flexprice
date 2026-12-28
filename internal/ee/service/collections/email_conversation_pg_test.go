package collections

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/ee/service"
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
	p          service.ServiceParams
	tenantID   string
	connID     string
}

func newConversationFixture(t *testing.T) *conversationFixture {
	t.Helper()
	raw, db, log := realPostgres(t)
	f := &conversationFixture{
		raw: raw, tenantID: types.GenerateUUIDWithPrefix("tenant"), connID: types.GenerateUUIDWithPrefix("conn"),
		p: service.ServiceParams{DB: db, Logger: log, EmailLogRepo: entrepo.NewEmailLogRepository(db, log), EmailThreadRepo: entrepo.NewEmailThreadRepository(db, log)},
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

	id, err := upsertProviderThread(ctx, f.p, &emailthread.EmailThread{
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

	id, _, err := recordThreadMessage(f.ctx, f.p, threadMessage(f.ctx, threadID, providerID, direction, sentAt))
	require.NoError(t, err)
	require.NoError(t, touchThread(f.ctx, f.p, threadID, sentAt))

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
	msg, recorded, err := recordThreadMessage(f.ctx, f.p, row)
	require.NoError(t, err)
	require.True(t, recorded)

	for _, direction := range []types.EmailDirection{types.EmailDirectionInbound, types.EmailDirectionOutbound} {
		dup, recorded, err := recordThreadMessage(f.ctx, f.p, threadMessage(f.ctx, first, "msg-1", direction, base))
		require.NoError(t, err)
		require.False(t, recorded, direction)
		require.Equal(t, msg, dup, direction)
	}

	threads, err := listInvoiceThreads(f.ctx, f.p, "inv_thread")
	require.NoError(t, err)
	require.Len(t, threads, 1)
	require.Len(t, threads[0].messages, 1, "the copies were not stored")
	listed := threads[0].messages[0]
	require.Equal(t, msg, listed.ID, "listed by its email log id")
	require.Equal(t, types.EmailDirectionInbound, listed.Direction)
	require.Equal(t, "Acme AP", lo.FromPtr(listed.FromName))
	require.Equal(t, []string{"INV-1.pdf"}, listed.Attachments)
	require.True(t, lo.FromPtr(listed.SentAt).Equal(base))

	threads, err = listInvoiceThreads(f.other, f.p, "inv_thread")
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
		return closeEntityThreads(txCtx, f.p, types.SystemEntityTypeInvoice, "inv_paid")
	}))
	require.NoError(t, closeEntityThreads(f.ctx, f.p, types.SystemEntityTypeInvoice, "inv_paid"), "closing again is a no-op")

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
					_, recorded, err := recordThreadMessage(f.ctx, f.p, rows[key])
					require.NoError(t, err, name)
					require.True(t, recorded, name)
				}

				if key == "held" {
					require.NoError(t, setAnswerHeld(f.ctx, f.p, threadID, rows[key].ID, true), name)
				}

				require.NoError(t, recomputeReplyState(f.ctx, f.p, threadID, "ar@flex.test"), name)
			}

			awaiting, at := f.replyState(t, threadID)
			require.Equal(t, !answered, awaiting, name)
			require.True(t, lo.FromPtr(at).Equal(replyAt), "%s: the console reply is the latest exchange, got %v", name, at)
		}

		threadID := f.upsert(f.ctx, t, "inv_thread", "pthread-order-0", noon)
		_, err := f.raw.Exec(`UPDATE email_threads SET awaiting_reply = $2 WHERE id = $1`, threadID, answered)
		require.NoError(t, err)
		require.True(t, ierr.IsNotFound(recomputeReplyState(f.other, f.p, threadID, "ar@flex.test")))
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
		require.NoError(t, recomputeReplyState(f.ctx, f.p, threadID, "ar@flex.test"))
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
	require.True(t, at.Equal(noon.Add(3*time.Minute)), "the console reply is still the latest exchange")

	f.record(t, threadID, "msg-answer", types.EmailDirectionOutbound, noon.Add(2*time.Minute))

	awaiting, _ = recompute()
	require.False(t, awaiting, "the mailbox answer was written after the reopening message")

	f.record(t, threadID, "msg-early", types.EmailDirectionInbound, noon.Add(30*time.Second))

	awaiting, _ = recompute()
	require.False(t, awaiting, "a message written before the answer stays covered")
}

// A merchant follow-up before the customer has written is no exchange: the invoice is neither awaiting nor answered,
// and its newest exchange stays in the thread the customer wrote in.
func TestConversationMerchantFollowUpAloneIsNoExchange(t *testing.T) {
	f := newConversationFixture(t)
	noon := time.Now().UTC().Truncate(time.Hour)
	threadID := f.upsert(f.ctx, t, "inv_thread", "pthread-follow-up", noon)
	f.record(t, threadID, "msg-follow-up", types.EmailDirectionOutbound, noon.Add(time.Minute))
	require.NoError(t, recomputeReplyState(f.ctx, f.p, threadID, "ar@flex.test"))
	awaiting, at := f.replyState(t, threadID)
	require.False(t, awaiting)
	require.Nil(t, at, "a follow-up alone is not counted as an answer")

	f.record(t, threadID, "msg-customer", types.EmailDirectionInbound, noon.Add(2*time.Minute))
	require.NoError(t, recomputeReplyState(f.ctx, f.p, threadID, "ar@flex.test"))
	awaiting, at = f.replyState(t, threadID)
	require.True(t, awaiting, "the customer's message after the follow-up awaits an answer")
	require.True(t, lo.FromPtr(at).Equal(noon.Add(2*time.Minute)))
}

// Settling a held answer reads the newest message that is not a recorded console reply, and whether it was recorded
// once the chain of console replies holding it began: each reply queued within the window of the next.
func TestConversationLatestUnrecordedMessageForSettle(t *testing.T) {
	window := 10 * time.Minute

	tests := []struct {
		name string
		// chainLog is how long before now an earlier console reply was queued; zero for none.
		chainLog time.Duration
		// latestAs relabels the latest message as a log Flexprice sent with this template.
		latestAs types.EmailTemplateKey
		// unconfirmedCopy adds a newer inbound message claiming the mailbox as sender, never confirmed in Sent.
		unconfirmedCopy bool
		wantDirection   types.EmailDirection
		wantAfter       bool
	}{
		{name: "an answer recorded before the reply is not held by it", wantDirection: types.EmailDirectionOutbound},
		{name: "an earlier reply in the chain extends the hold", chainLog: 5 * time.Minute, wantDirection: types.EmailDirectionOutbound, wantAfter: true},
		{name: "a reply outside the window is not in the chain", chainLog: 15 * time.Minute, wantDirection: types.EmailDirectionOutbound},
		{name: "the recorded console reply itself is skipped", latestAs: types.EmailTemplateDunningReply, wantDirection: types.EmailDirectionInbound, wantAfter: true},
		{name: "a reminder sent during the chain is not an answer", latestAs: types.EmailTemplateInvoicePaymentReminder, wantDirection: types.EmailDirectionInbound, wantAfter: true},
		{name: "an unconfirmed copy from the mailbox is skipped", chainLog: 5 * time.Minute, unconfirmedCopy: true, wantDirection: types.EmailDirectionOutbound, wantAfter: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newConversationFixture(t)
			now := time.Now().UTC()
			queuedAt := now.Add(-time.Minute)
			threadID := f.upsert(f.ctx, t, "inv_thread", "pthread-3", now)
			f.record(t, threadID, "msg-in", types.EmailDirectionInbound, now.Add(-time.Hour))

			if tt.chainLog > 0 {
				f.consoleReply(t, threadID, string(types.EmailDeliveryStatusFailed), "", now.Add(-tt.chainLog))
			}

			latestID := f.record(t, threadID, "msg-latest", types.EmailDirectionOutbound, now)
			_, err := f.raw.Exec(`UPDATE email_logs SET created_at = $2, updated_at = $2 WHERE id = $1`, latestID, now.Add(-3*time.Minute))
			require.NoError(t, err)

			if tt.latestAs != "" {
				// The latest message is a log Flexprice sent from the mailbox, queued at queuedAt.
				_, err = f.raw.Exec(`UPDATE email_logs SET template_key = $3, trigger = 'manual', created_at = $2, updated_at = $2
					WHERE id = $1`, latestID, queuedAt, tt.latestAs)
				require.NoError(t, err)
			}

			if tt.unconfirmedCopy {
				copied := threadMessage(f.ctx, threadID, "msg-copy", types.EmailDirectionInbound, now.Add(time.Second))
				copied.FromAddress, copied.ReplyTo = "AR@flex.test", "AR@flex.test"
				_, _, err = recordThreadMessage(f.ctx, f.p, copied)
				require.NoError(t, err)
			}

			latest, err := latestUnrecordedMessage(f.ctx, f.p, threadID, "ar@flex.test", queuedAt, window)
			require.NoError(t, err)
			require.NotNil(t, latest)
			require.Equal(t, tt.wantDirection, latest.direction)
			require.Equal(t, tt.wantAfter, latest.afterChain)

			none, err := latestUnrecordedMessage(f.other, f.p, threadID, "ar@flex.test", queuedAt, window)
			require.NoError(t, err)
			require.Nil(t, none, "another environment reads nothing")
		})
	}
}

// A customer message is newer than the answered one by when it was written, and only a same-second tie goes by
// recording order; the mailbox's own messages never count.
func TestConversationInboundSinceOrdersByWhenWritten(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)

	tests := []struct {
		name     string
		sentAt   time.Time
		answered string
		want     bool
	}{
		{name: "written before the answered message, recorded after it", sentAt: base.Add(-time.Hour), answered: "msg-answered"},
		{name: "written after the answered message", sentAt: base.Add(time.Minute), answered: "msg-answered", want: true},
		{name: "same second, recorded after it", sentAt: base, answered: "msg-answered", want: true},
		{name: "the answered message is not stored", sentAt: base.Add(-time.Hour), answered: "msg-unknown", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newConversationFixture(t)
			threadID := f.upsert(f.ctx, t, "inv_thread", "pthread-4", base)
			answeredID := f.record(t, threadID, "msg-answered", types.EmailDirectionInbound, base)
			f.record(t, threadID, "msg-other", types.EmailDirectionInbound, tt.sentAt)

			if tt.answered != "msg-answered" {
				answeredID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG)
			}

			got, err := inboundSince(f.ctx, f.p, threadID, answeredID, "ar@flex.test")
			require.NoError(t, err)
			require.Equal(t, tt.want, got)

			own, err := inboundSince(f.ctx, f.p, threadID, answeredID, "ap@acme.test")
			require.NoError(t, err)
			require.False(t, own, "messages from the mailbox itself never count")
		})
	}
}

// A write naming one thread or message reports ErrNotFound when it is missing or in another environment, while
// recomputing a thread whose state is already current succeeds without writing.
func TestConversationWritesByIDReportAMissingRow(t *testing.T) {
	f := newConversationFixture(t)
	noon := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	threadID := f.upsert(f.ctx, t, "inv_thread", "pthread-missing", noon)
	msgID := f.record(t, threadID, "msg-missing", types.EmailDirectionInbound, noon)
	require.NoError(t, recomputeReplyState(f.ctx, f.p, threadID, "ar@flex.test"))

	readUpdatedAt := func() time.Time {
		var updatedAt time.Time
		require.NoError(t, f.raw.QueryRow(`SELECT updated_at FROM email_threads WHERE id = $1`, threadID).Scan(&updatedAt))

		return updatedAt
	}
	before := readUpdatedAt()

	require.NoError(t, recomputeReplyState(f.ctx, f.p, threadID, "ar@flex.test"), "an unchanged state is not an error")
	require.True(t, readUpdatedAt().Equal(before), "an unchanged state is not written")

	for name, ctx := range map[string]context.Context{"missing": f.ctx, "other environment": f.other} {
		id := lo.Ternary(name == "missing", "thread_missing", threadID)
		require.True(t, ierr.IsNotFound(touchThread(ctx, f.p, id, noon)), name)
		require.True(t, ierr.IsNotFound(recomputeReplyState(ctx, f.p, id, "ar@flex.test")), name)
		require.True(t, ierr.IsNotFound(setAnswerHeld(ctx, f.p, id, msgID, true)), name)
	}

	require.True(t, ierr.IsNotFound(setAnswerHeld(f.ctx, f.p, threadID, "log_missing", true)))
	require.NoError(t, setAnswerHeld(f.ctx, f.p, threadID, msgID, true))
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
	_, _, err = recordThreadMessage(f.ctx, f.p, copyRow)
	require.NoError(t, err)

	threads, err := listInvoiceThreadRows(f.ctx, f.p, []string{"inv_thread"})
	require.NoError(t, err)
	replies, err := listCustomerReplies(f.ctx, f.p, threads)
	require.NoError(t, err)
	require.Equal(t, []string{customer}, lo.Map(replies, func(e *emaillog.EmailLog, _ int) string { return e.ID }))
}
