//go:build pgintegration

package ent_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	_ "github.com/lib/pq"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/types"
)

// Run against the local Postgres only, as the reminder tests are:
//
//	set -a; . ./.env.local; set +a; go test -tags pgintegration ./internal/repository/ent -run EmailThread

type emailThreadFixture struct {
	ctx, other context.Context
	raw        *sql.DB
	repo       emailthread.Repository
	logs       emaillog.Repository
	tenantID   string
	connID     string
}

func newEmailThreadFixture(t *testing.T) *emailThreadFixture {
	t.Helper()
	cfg, err := config.NewConfig()
	require.NoError(t, err)
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	raw, err := sql.Open("postgres", cfg.Postgres.GetDSN())
	require.NoError(t, err)
	require.NoError(t, raw.Ping())
	entClient := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, raw)))
	t.Cleanup(func() { _ = entClient.Close() })
	client := postgres.NewClient(&postgres.EntClients{Writer: entClient, Reader: entClient}, log, nil)

	f := &emailThreadFixture{raw: raw, repo: entrepo.NewEmailThreadRepository(client, log), logs: entrepo.NewEmailLogRepository(client, log),
		tenantID: types.GenerateUUIDWithPrefix("tenant"), connID: types.GenerateUUIDWithPrefix("conn")}
	f.ctx = types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), "env_thread")
	f.other = types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), "env_thread_other")
	_, err = raw.Exec(`INSERT INTO connections (id, tenant_id, environment_id, name, provider_type, created_at, updated_at)
		VALUES ($1, $2, 'env_thread', 'AR mailbox', 'nylas', now(), now())`, f.connID, f.tenantID)
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, table := range []string{"email_threads", "email_logs", "connections"} {
			if _, err := raw.Exec(`DELETE FROM `+table+` WHERE tenant_id = $1 AND environment_id IN ('env_thread', 'env_thread_other')`, f.tenantID); err != nil {
				t.Errorf("cleanup of %s failed: %v", table, err)
			}
		}
	})
	return f
}

func (f *emailThreadFixture) upsert(ctx context.Context, t *testing.T, providerThreadID string, at time.Time) string {
	t.Helper()
	return f.upsertFor(ctx, t, "inv_thread", providerThreadID, at)
}

func (f *emailThreadFixture) upsertFor(ctx context.Context, t *testing.T, invoiceID, providerThreadID string, at time.Time) string {
	t.Helper()
	id, err := f.repo.UpsertForProviderThread(ctx, &emailthread.EmailThread{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_THREAD), EntityType: types.SystemEntityTypeInvoice, EntityID: invoiceID,
		ConnectionID: lo.ToPtr(f.connID), Provider: types.EmailProviderNylas, ProviderThreadID: providerThreadID,
		Subject: lo.ToPtr("Invoice INV-1"), ThreadStatus: types.EmailThreadStatusOpen, LastMessageAt: &at,
	})
	require.NoError(t, err)
	return id
}

func (f *emailThreadFixture) threadStatus(t *testing.T, threadID string) types.EmailThreadStatus {
	t.Helper()
	var status types.EmailThreadStatus
	require.NoError(t, f.raw.QueryRow(`SELECT thread_status FROM email_threads WHERE id = $1`, threadID).Scan(&status))
	return status
}

// message is a provider message of the thread as the webhook stores it: the customer's, or the mailbox's when outbound.
func message(ctx context.Context, threadID, providerID string, direction types.EmailDirection, sentAt time.Time) *emaillog.EmailLog {
	e := &emaillog.EmailLog{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG), EnvironmentID: types.GetEnvironmentID(ctx),
		EntityType: types.SystemEntityTypeInvoice, EntityID: "inv_thread", CustomerID: "cust_1",
		TemplateKey: types.EmailTemplateCustomerReply, Trigger: types.EmailTriggerInbound, Direction: types.EmailDirectionInbound,
		FromAddress: "ap@acme.test", ReplyTo: "ap@acme.test", ToAddresses: []string{"ar@flex.test"}, Subject: "Re: Invoice INV-1",
		Provider: types.EmailProviderNylas, ProviderMessageID: &providerID, DeliveryStatus: types.EmailDeliveryStatusReceived,
		SentAt: &sentAt, EmailThreadID: &threadID, Metadata: types.Metadata{}, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	if direction == types.EmailDirectionOutbound {
		e.TemplateKey, e.Trigger, e.Direction = types.EmailTemplateMailboxMessage, types.EmailTriggerExternal, types.EmailDirectionOutbound
		e.DeliveryStatus, e.ReplyTo = types.EmailDeliveryStatusSent, "ar@flex.test"
	}
	return e
}

func (f *emailThreadFixture) record(ctx context.Context, t *testing.T, threadID, providerID string, direction types.EmailDirection, sentAt time.Time) string {
	t.Helper()
	id, _, err := f.logs.RecordThreadMessage(ctx, message(ctx, threadID, providerID, direction, sentAt))
	require.NoError(t, err)
	require.NoError(t, f.repo.TouchLastMessageAt(ctx, threadID, sentAt))
	return id
}

func (f *emailThreadFixture) replyState(t *testing.T, threadID string) (bool, *time.Time) {
	t.Helper()
	var awaiting bool
	var at sql.NullTime
	require.NoError(t, f.raw.QueryRow(`SELECT awaiting_reply, last_exchange_at FROM email_threads WHERE id = $1`, threadID).Scan(&awaiting, &at))
	if !at.Valid {
		return awaiting, nil
	}
	return awaiting, &at.Time
}

// A second send into the same provider thread reuses its thread and only moves its activity forward, leaving the
// reply state alone; the same provider message is stored once, whatever direction a later copy claims.
func TestEmailThreadUpsertAndRecordAreIdempotent(t *testing.T) {
	f := newEmailThreadFixture(t)
	base := time.Now().UTC().Truncate(time.Second)

	first := f.upsert(f.ctx, t, "pthread-1", base)
	_, err := f.raw.Exec(`UPDATE email_threads SET awaiting_reply = true, last_exchange_at = $2 WHERE id = $1`, first, base)
	require.NoError(t, err)
	again := f.upsert(f.ctx, t, "pthread-1", base.Add(-time.Hour))
	require.Equal(t, first, again)
	later := f.upsert(f.ctx, t, "pthread-1", base.Add(time.Hour))
	require.Equal(t, first, later)

	var lastMessageAt time.Time
	require.NoError(t, f.raw.QueryRow(`SELECT last_message_at FROM email_threads WHERE id = $1`, first).Scan(&lastMessageAt))
	require.True(t, lastMessageAt.Equal(base.Add(time.Hour)), "activity only moves forward")
	replied, _ := f.replyState(t, first)
	require.True(t, replied, "a send does not answer the customer")

	row := message(f.ctx, first, "msg-1", types.EmailDirectionInbound, base)
	row.FromName, row.Attachments = lo.ToPtr("Acme AP"), []string{"INV-1.pdf"}
	msg, recorded, err := f.logs.RecordThreadMessage(f.ctx, row)
	require.NoError(t, err)
	require.True(t, recorded)
	for _, direction := range []types.EmailDirection{types.EmailDirectionInbound, types.EmailDirectionOutbound} {
		dup, recorded, err := f.logs.RecordThreadMessage(f.ctx, message(f.ctx, first, "msg-1", direction, base))
		require.NoError(t, err)
		require.False(t, recorded, direction)
		require.Equal(t, msg, dup, direction)
	}

	threads, err := f.repo.ListByInvoice(f.ctx, "inv_thread")
	require.NoError(t, err)
	require.Len(t, threads, 1)
	require.Len(t, threads[0].Messages, 1, "the copies were not stored")
	listed := threads[0].Messages[0]
	require.Equal(t, msg, listed.ID, "listed by its email log id")
	require.Equal(t, types.EmailDirectionInbound, listed.Direction)
	require.Equal(t, "Acme AP", lo.FromPtr(listed.FromName))
	require.Equal(t, []string{"INV-1.pdf"}, listed.Attachments)
	require.True(t, lo.FromPtr(listed.SentAt).Equal(base))
	stored, err := f.logs.Get(f.ctx, msg)
	require.NoError(t, err)
	require.Equal(t, types.EmailTemplateCustomerReply, stored.TemplateKey)
	require.Equal(t, []string{"INV-1.pdf"}, stored.Attachments)

	threads, err = f.repo.ListByInvoice(f.other, "inv_thread")
	require.NoError(t, err)
	require.Empty(t, threads, "another environment sees none of the tenant's threads")
}

// Closing an invoice's threads closes each of them in its environment only; a later message in a closed thread does not
// reopen it.
func TestEmailThreadCloseForEntityClosesOnlyThatInvoice(t *testing.T) {
	f := newEmailThreadFixture(t)
	base := time.Now().UTC().Truncate(time.Second)
	first := f.upsertFor(f.ctx, t, "inv_paid", "pthread-paid-1", base)
	second := f.upsertFor(f.ctx, t, "inv_paid", "pthread-paid-2", base)
	other := f.upsertFor(f.ctx, t, "inv_owed", "pthread-owed", base)
	otherEnv := f.upsertFor(f.other, t, "inv_paid", "pthread-paid-1", base)

	require.NoError(t, f.repo.CloseForEntity(f.ctx, types.SystemEntityTypeInvoice, "inv_paid"))
	require.NoError(t, f.repo.CloseForEntity(f.ctx, types.SystemEntityTypeInvoice, "inv_paid"), "closing again is a no-op")

	require.Equal(t, types.EmailThreadStatusClosed, f.threadStatus(t, first))
	require.Equal(t, types.EmailThreadStatusClosed, f.threadStatus(t, second))
	require.Equal(t, types.EmailThreadStatusOpen, f.threadStatus(t, other), "another invoice's thread stays open")
	require.Equal(t, types.EmailThreadStatusOpen, f.threadStatus(t, otherEnv), "another environment's thread stays open")

	require.Equal(t, first, f.upsertFor(f.ctx, t, "inv_paid", "pthread-paid-1", base.Add(time.Hour)))
	require.Equal(t, types.EmailThreadStatusClosed, f.threadStatus(t, first), "a later message does not reopen it")
}

// The reply state is recomputed from the thread's messages, so it ends the same whatever order they arrive in: a
// customer message written while a console reply went out reopens the thread and a mailbox answer written after it
// covers it, while an older message, a copy claiming the mailbox and an answer held for a console reply change nothing.
func TestEmailThreadReplyStateConvergesWhateverTheArrivalOrder(t *testing.T) {
	noon := time.Now().UTC().Truncate(time.Hour)
	replyAt := noon.Add(3 * time.Minute)
	inOrder := []string{"first", "reply", "late", "answer", "held", "old", "claim"}
	orders := [][]string{
		inOrder,
		{"claim", "old", "held", "answer", "late", "first", "reply"},
		{"first", "answer", "held", "reply", "claim", "late", "old"},
		{"late", "first", "claim", "reply", "old", "held", "answer"},
	}
	for _, answered := range []bool{true, false} {
		f := newEmailThreadFixture(t)
		for i, order := range orders {
			name := fmt.Sprintf("answered %v, order %v", answered, order)
			threadID := f.upsert(f.ctx, t, fmt.Sprintf("pthread-order-%d", i), noon)
			rows := map[string]*emaillog.EmailLog{
				"first":  message(f.ctx, threadID, types.GenerateUUID(), types.EmailDirectionInbound, noon),
				"late":   message(f.ctx, threadID, types.GenerateUUID(), types.EmailDirectionInbound, noon.Add(time.Minute)),
				"answer": message(f.ctx, threadID, types.GenerateUUID(), types.EmailDirectionOutbound, noon.Add(2*time.Minute)),
				"held":   message(f.ctx, threadID, types.GenerateUUID(), types.EmailDirectionOutbound, noon.Add(4*time.Minute)),
				"old":    message(f.ctx, threadID, types.GenerateUUID(), types.EmailDirectionInbound, noon.Add(-time.Hour)),
				"claim":  message(f.ctx, threadID, types.GenerateUUID(), types.EmailDirectionInbound, noon.Add(5*time.Minute)),
			}
			rows["claim"].FromAddress = "AR@flex.test"
			for _, key := range order {
				switch {
				case key == "reply":
					f.sentConsoleReply(t, threadID, rows["first"].ID, replyAt)
				case key == "answer" && !answered:
				default:
					_, recorded, err := f.logs.RecordThreadMessage(f.ctx, rows[key])
					require.NoError(t, err, name)
					require.True(t, recorded, name)
				}
				if key == "held" {
					require.NoError(t, f.logs.SetAnswerHeld(f.ctx, threadID, rows[key].ID, true), name)
				}
				require.NoError(t, f.repo.RecomputeReplyState(f.ctx, threadID, "ar@flex.test"), name)
			}
			awaiting, at := f.replyState(t, threadID)
			require.Equal(t, !answered, awaiting, name)
			require.True(t, lo.FromPtr(at).Equal(replyAt), "%s: the console reply is the latest exchange, got %v", name, at)
		}

		threadID := f.upsert(f.ctx, t, "pthread-order-0", noon)
		_, err := f.raw.Exec(`UPDATE email_threads SET awaiting_reply = $2 WHERE id = $1`, threadID, answered)
		require.NoError(t, err)
		require.True(t, ierr.IsNotFound(f.repo.RecomputeReplyState(f.other, threadID, "ar@flex.test")))
		awaiting, _ := f.replyState(t, threadID)
		require.Equal(t, answered, awaiting, "another environment cannot change the thread")
	}
}

// sentConsoleReply stores a dunning_reply email log of the thread, sent at sentAt in answer to answeredID.
func (f *emailThreadFixture) sentConsoleReply(t *testing.T, threadID, answeredID string, sentAt time.Time) {
	t.Helper()
	_, err := f.raw.Exec(`INSERT INTO email_logs (id, tenant_id, environment_id, entity_type, entity_id, customer_id, template_key,
		trigger, from_address, reply_to, to_addresses, subject, provider, delivery_status, email_thread_id, answered_email_log_id,
		sent_at, metadata, created_at, updated_at)
		VALUES ($1, $2, 'env_thread', 'invoice', 'inv_thread', 'cust_1', 'dunning_reply', 'manual', 'ar@flex.test', '',
		        '["ap@acme.test"]', 'Re: Invoice INV-1', 'nylas', 'sent', $3, $4, $5, '{}'::jsonb, $5, $5)`,
		types.GenerateUUIDWithPrefix("elog"), f.tenantID, threadID, answeredID, sentAt)
	require.NoError(t, err)
}

// A customer message written before a console reply but delivered after it reopens the thread, and a mailbox answer
// written after that message, still before the console reply, answers it; a message written before the answer that
// arrives later stays covered.
func TestEmailThreadReopenedThreadTakesALaterMailboxAnswer(t *testing.T) {
	f := newEmailThreadFixture(t)
	noon := time.Now().UTC().Truncate(time.Hour)
	threadID := f.upsert(f.ctx, t, "pthread-reopen", noon)
	recompute := func() (bool, time.Time) {
		require.NoError(t, f.repo.RecomputeReplyState(f.ctx, threadID, "ar@flex.test"))
		awaiting, at := f.replyState(t, threadID)
		return awaiting, lo.FromPtr(at)
	}

	first := f.record(f.ctx, t, threadID, "msg-first", types.EmailDirectionInbound, noon)
	awaiting, _ := recompute()
	require.True(t, awaiting)
	f.sentConsoleReply(t, threadID, first, noon.Add(3*time.Minute))
	awaiting, _ = recompute()
	require.False(t, awaiting)

	f.record(f.ctx, t, threadID, "msg-late", types.EmailDirectionInbound, noon.Add(time.Minute))
	awaiting, at := recompute()
	require.True(t, awaiting, "the console reply did not answer the later customer message")
	require.True(t, at.Equal(noon.Add(3*time.Minute)), "the console reply is still the latest exchange")

	f.record(f.ctx, t, threadID, "msg-answer", types.EmailDirectionOutbound, noon.Add(2*time.Minute))
	awaiting, _ = recompute()
	require.False(t, awaiting, "the mailbox answer was written after the reopening message")

	f.record(f.ctx, t, threadID, "msg-early", types.EmailDirectionInbound, noon.Add(30*time.Second))
	awaiting, _ = recompute()
	require.False(t, awaiting, "a message written before the answer stays covered")
}

// consoleReplyLog stores a dunning_reply email log of the thread queued at createdAt and never sent.
func (f *emailThreadFixture) consoleReplyLog(t *testing.T, threadID, status string, createdAt time.Time) {
	t.Helper()
	_, err := f.raw.Exec(`INSERT INTO email_logs (id, tenant_id, environment_id, entity_type, entity_id, customer_id, template_key,
		trigger, from_address, reply_to, to_addresses, subject, provider, delivery_status, email_thread_id, metadata, created_at, updated_at)
		VALUES ($1, $2, 'env_thread', 'invoice', 'inv_thread', 'cust_1', 'dunning_reply', 'manual', 'ar@flex.test', '',
		        '["ap@acme.test"]', 'Re: Invoice INV-1', 'nylas', $3, $4, '{}'::jsonb, $5, $5)`,
		types.GenerateUUIDWithPrefix("elog"), f.tenantID, status, threadID, createdAt)
	require.NoError(t, err)
}

// Settling a held answer reads the newest message that is not a recorded console reply, and whether it was recorded
// once the chain of console replies holding it began: each reply queued within the window of the next.
func TestEmailThreadLatestUnrecordedMessageForSettle(t *testing.T) {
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
			f := newEmailThreadFixture(t)
			var now time.Time
			require.NoError(t, f.raw.QueryRow(`SELECT clock_timestamp()`).Scan(&now))
			queuedAt := now.Add(-time.Minute)
			threadID := f.upsert(f.ctx, t, "pthread-3", now)
			f.record(f.ctx, t, threadID, "msg-in", types.EmailDirectionInbound, now.Add(-time.Hour))
			if tt.chainLog > 0 {
				f.consoleReplyLog(t, threadID, "failed", now.Add(-tt.chainLog))
			}
			latestID := f.record(f.ctx, t, threadID, "msg-latest", types.EmailDirectionOutbound, now)
			_, err := f.raw.Exec(`UPDATE email_logs SET created_at = $2, updated_at = $2 WHERE id = $1`, latestID, now.Add(-3*time.Minute))
			require.NoError(t, err)
			if tt.latestAs != "" {
				// The latest message is a log Flexprice sent from the mailbox, queued at queuedAt.
				_, err = f.raw.Exec(`UPDATE email_logs SET template_key = $3, trigger = 'manual', created_at = $2, updated_at = $2
					WHERE id = $1`, latestID, queuedAt, tt.latestAs)
				require.NoError(t, err)
			}
			if tt.unconfirmedCopy {
				copied := message(f.ctx, threadID, "msg-copy", types.EmailDirectionInbound, now.Add(time.Second))
				copied.FromAddress, copied.ReplyTo = "AR@flex.test", "AR@flex.test"
				_, _, err = f.logs.RecordThreadMessage(f.ctx, copied)
				require.NoError(t, err)
			}

			latest, err := f.repo.LatestUnrecordedMessage(f.ctx, threadID, "ar@flex.test", queuedAt, window)
			require.NoError(t, err)
			require.NotNil(t, latest)
			require.Equal(t, tt.wantDirection, latest.Direction)
			require.Equal(t, tt.wantAfter, latest.AfterChain)

			none, err := f.repo.LatestUnrecordedMessage(f.other, threadID, "ar@flex.test", queuedAt, window)
			require.NoError(t, err)
			require.Nil(t, none, "another environment reads nothing")
		})
	}
}

// A customer message is newer than the answered one by when it was written, and only a same-second tie goes by
// recording order; the mailbox's own messages never count.
func TestEmailThreadInboundSinceOrdersByWhenWritten(t *testing.T) {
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
			f := newEmailThreadFixture(t)
			threadID := f.upsert(f.ctx, t, "pthread-4", base)
			answeredID := f.record(f.ctx, t, threadID, "msg-answered", types.EmailDirectionInbound, base)
			f.record(f.ctx, t, threadID, "msg-other", types.EmailDirectionInbound, tt.sentAt)
			if tt.answered != "msg-answered" {
				answeredID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG)
			}

			got, err := f.repo.InboundSince(f.ctx, threadID, answeredID, "ar@flex.test")
			require.NoError(t, err)
			require.Equal(t, tt.want, got)

			own, err := f.repo.InboundSince(f.ctx, threadID, answeredID, "ap@acme.test")
			require.NoError(t, err)
			require.False(t, own, "messages from the mailbox itself never count")
		})
	}
}

// The email log reads that serve the API, the dispatcher and idempotent replays see one direction: sent emails
// unless the API asks for received ones.
func TestEmailLogReadsKeepInboundRowsOut(t *testing.T) {
	f := newEmailThreadFixture(t)
	threadID := f.upsert(f.ctx, t, "pthread-dir", time.Now())
	ids := map[types.EmailDirection]string{}
	for _, d := range []types.EmailDirection{types.EmailDirectionOutbound, types.EmailDirectionInbound} {
		e := message(f.ctx, threadID, "msg-dir-"+string(d), d, time.Now())
		e.DeliveryStatus, e.IdempotencyKey = types.EmailDeliveryStatusQueued, lo.ToPtr(types.GenerateUUID())
		require.NoError(t, f.logs.Create(f.ctx, e))
		ids[d] = e.ID
	}

	for _, d := range []types.EmailDirection{"", types.EmailDirectionOutbound, types.EmailDirectionInbound} {
		filter := types.NewEmailLogFilter()
		filter.EntityType, filter.EntityIDs, filter.Direction = types.SystemEntityTypeInvoice, []string{"inv_thread"}, d
		listed, err := f.logs.List(f.ctx, filter)
		require.NoError(t, err)
		want := ids[lo.Ternary(d == "", types.EmailDirectionOutbound, d)]
		require.Equal(t, []string{want}, lo.Map(listed, func(e *emaillog.EmailLog, _ int) string { return e.ID }), "direction %q", d)
		n, err := f.logs.Count(f.ctx, filter)
		require.NoError(t, err)
		require.Equal(t, 1, n)
	}

	queued, err := f.logs.ListQueued(f.ctx, 10)
	require.NoError(t, err)
	require.Equal(t, []string{ids[types.EmailDirectionOutbound]}, lo.Map(queued, func(e *emaillog.EmailLog, _ int) string { return e.ID }))
	inbound, err := f.logs.Get(f.ctx, ids[types.EmailDirectionInbound])
	require.NoError(t, err)
	_, err = f.logs.GetByIdempotencyKey(f.ctx, lo.FromPtr(inbound.IdempotencyKey))
	require.Error(t, err, "an inbound row is never replayed")
}

// The database itself keeps one row per provider message, so two concurrent deliveries cannot both land: the
// per-provider unique index from email_logs' creation refuses the second.
func TestEmailLogThreadMessageIsUniqueInTheDatabase(t *testing.T) {
	f := newEmailThreadFixture(t)
	threadID := f.upsert(f.ctx, t, "pthread-dedupe", time.Now())
	insert := func(provider string) error {
		_, err := f.raw.Exec(`INSERT INTO email_logs (id, tenant_id, environment_id, entity_type, entity_id, customer_id, template_key,
			trigger, from_address, reply_to, to_addresses, subject, provider, provider_message_id, delivery_status, direction, email_thread_id,
			sent_at, metadata, created_at, updated_at)
			VALUES ($1, $2, 'env_thread', 'invoice', 'inv_thread', 'cust_1', 'customer_reply', 'inbound', 'ap@acme.test', 'ap@acme.test',
			        '["ar@flex.test"]', 'Re: Invoice INV-1', $4, 'msg-dedupe-' || $3, 'received', 'inbound', $3, now(), '{}', now(), now())`,
			types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG), f.tenantID, threadID, provider)
		return err
	}
	require.NoError(t, insert("nylas"))
	err := insert("nylas")
	require.Error(t, err)
	require.Contains(t, err.Error(), "emaillog_provider_provider_message_id", "refused by the per-provider index")
}

// A write naming one thread or message reports ErrNotFound when it is missing or in another environment, while
// recomputing a thread whose state is already current succeeds without writing.
func TestEmailThreadWritesByIDReportAMissingRow(t *testing.T) {
	f := newEmailThreadFixture(t)
	noon := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	threadID := f.upsert(f.ctx, t, "pthread-missing", noon)
	msgID := f.record(f.ctx, t, threadID, "msg-missing", types.EmailDirectionInbound, noon)
	require.NoError(t, f.repo.RecomputeReplyState(f.ctx, threadID, "ar@flex.test"))
	var updatedAt time.Time
	readUpdatedAt := func() time.Time {
		require.NoError(t, f.raw.QueryRow(`SELECT updated_at FROM email_threads WHERE id = $1`, threadID).Scan(&updatedAt))
		return updatedAt
	}
	before := readUpdatedAt()
	require.NoError(t, f.repo.RecomputeReplyState(f.ctx, threadID, "ar@flex.test"), "an unchanged state is not an error")
	require.True(t, readUpdatedAt().Equal(before), "an unchanged state is not written")

	for name, ctx := range map[string]context.Context{"missing": f.ctx, "other environment": f.other} {
		id := lo.Ternary(name == "missing", "thread_missing", threadID)
		require.True(t, ierr.IsNotFound(f.repo.TouchLastMessageAt(ctx, id, noon)), name)
		require.True(t, ierr.IsNotFound(f.repo.RecomputeReplyState(ctx, id, "ar@flex.test")), name)
		require.True(t, ierr.IsNotFound(f.logs.SetAnswerHeld(ctx, id, msgID, true)), name)
	}
	require.True(t, ierr.IsNotFound(f.logs.SetAnswerHeld(f.ctx, threadID, "log_missing", true)))
	require.NoError(t, f.logs.SetAnswerHeld(f.ctx, threadID, msgID, true))
}
