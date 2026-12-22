//go:build pgintegration

package ent_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	_ "github.com/lib/pq"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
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

	f := &emailThreadFixture{raw: raw, repo: entrepo.NewEmailThreadRepository(client, log),
		tenantID: types.GenerateUUIDWithPrefix("tenant"), connID: types.GenerateUUIDWithPrefix("conn")}
	f.ctx = types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), "env_thread")
	f.other = types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), "env_thread_other")
	_, err = raw.Exec(`INSERT INTO connections (id, tenant_id, environment_id, name, provider_type, created_at, updated_at)
		VALUES ($1, $2, 'env_thread', 'AR mailbox', 'nylas', now(), now())`, f.connID, f.tenantID)
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, table := range []string{"email_messages", "email_threads", "email_logs", "connections"} {
			_, _ = raw.Exec(`DELETE FROM `+table+` WHERE tenant_id = $1`, f.tenantID)
		}
	})
	return f
}

func (f *emailThreadFixture) upsert(ctx context.Context, t *testing.T, providerThreadID string, at time.Time) string {
	t.Helper()
	id, err := f.repo.UpsertForProviderThread(ctx, &emailthread.EmailThread{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_THREAD), EntityType: types.SystemEntityTypeInvoice, EntityID: "inv_thread",
		ConnectionID: lo.ToPtr(f.connID), ProviderThreadID: providerThreadID, Subject: lo.ToPtr("Invoice INV-1"), LastMessageAt: &at,
	})
	require.NoError(t, err)
	return id
}

func (f *emailThreadFixture) record(ctx context.Context, t *testing.T, threadID, providerID, direction string, sentAt time.Time) string {
	t.Helper()
	id, _, err := f.repo.RecordMessage(ctx, &emailthread.EmailMessage{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_MESSAGE), ThreadID: threadID, Direction: direction,
		ProviderMessageID: providerID, FromAddress: "ap@acme.test", ToAddresses: []string{"ar@flex.test"}, SentAt: sentAt,
	})
	require.NoError(t, err)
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
	require.NoError(t, f.repo.SetReplyState(f.ctx, first, true, base))
	again := f.upsert(f.ctx, t, "pthread-1", base.Add(-time.Hour))
	require.Equal(t, first, again)
	later := f.upsert(f.ctx, t, "pthread-1", base.Add(time.Hour))
	require.Equal(t, first, later)

	var lastMessageAt time.Time
	require.NoError(t, f.raw.QueryRow(`SELECT last_message_at FROM email_threads WHERE id = $1`, first).Scan(&lastMessageAt))
	require.True(t, lastMessageAt.Equal(base.Add(time.Hour)), "activity only moves forward")
	replied, _ := f.replyState(t, first)
	require.True(t, replied, "a send does not answer the customer")

	msg, recorded, err := f.repo.RecordMessage(f.ctx, &emailthread.EmailMessage{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_MESSAGE), ThreadID: first, Direction: emailthread.DirectionInbound,
		ProviderMessageID: "msg-1", FromAddress: "ap@acme.test", FromName: "Acme AP", ToAddresses: []string{"ar@flex.test"},
		Attachments: []string{"INV-1.pdf"}, SentAt: base,
	})
	require.NoError(t, err)
	require.True(t, recorded)
	for _, direction := range []string{emailthread.DirectionInbound, emailthread.DirectionOutbound} {
		dup, recorded, err := f.repo.RecordMessage(f.ctx, &emailthread.EmailMessage{
			ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_MESSAGE), ThreadID: first, Direction: direction,
			ProviderMessageID: "msg-1", FromAddress: "ar@flex.test", SentAt: base,
		})
		require.NoError(t, err)
		require.False(t, recorded, direction)
		require.Equal(t, msg, dup, direction)
	}

	threads, err := f.repo.ListByInvoice(f.ctx, "inv_thread")
	require.NoError(t, err)
	require.Len(t, threads, 1)
	require.Len(t, threads[0].Messages, 1, "the copies were not stored")
	listed := threads[0].Messages[0]
	require.Equal(t, emailthread.DirectionInbound, listed.Direction)
	require.Equal(t, "Acme AP", listed.FromName)
	require.Equal(t, []string{"INV-1.pdf"}, listed.Attachments)
	require.True(t, listed.SentAt.Equal(base))
	stored, err := f.repo.GetMessage(f.ctx, msg)
	require.NoError(t, err)
	require.Equal(t, "Acme AP", stored.FromName)
	require.Equal(t, []string{"INV-1.pdf"}, stored.Attachments)

	threads, err = f.repo.ListByInvoice(f.other, "inv_thread")
	require.NoError(t, err)
	require.Empty(t, threads, "another environment sees none of the tenant's threads")
}

// The reply state follows the newest exchange: an older one arriving late is ignored, and of two at the same instant
// the later call wins.
func TestEmailThreadReplyStateIgnoresOlderExchanges(t *testing.T) {
	f := newEmailThreadFixture(t)
	base := time.Now().UTC().Truncate(time.Second)
	threadID := f.upsert(f.ctx, t, "pthread-2", base)

	tests := []struct {
		name        string
		replied     bool
		at          time.Time
		wantReplied bool
		wantAt      time.Time
	}{
		{name: "the first exchange sets it", replied: true, at: base, wantReplied: true, wantAt: base},
		{name: "an older exchange is late and ignored", replied: false, at: base.Add(-time.Minute), wantReplied: true, wantAt: base},
		{name: "a tie goes to the later call", replied: false, at: base, wantReplied: false, wantAt: base},
		{name: "a newer exchange applies", replied: true, at: base.Add(time.Minute), wantReplied: true, wantAt: base.Add(time.Minute)},
	}
	for _, tt := range tests {
		require.NoError(t, f.repo.SetReplyState(f.ctx, threadID, tt.replied, tt.at), tt.name)
		replied, at := f.replyState(t, threadID)
		require.Equal(t, tt.wantReplied, replied, tt.name)
		require.NotNil(t, at, tt.name)
		require.True(t, at.Equal(tt.wantAt), tt.name)
	}

	require.NoError(t, f.repo.SetReplyState(f.other, threadID, false, base.Add(time.Hour)))
	replied, _ := f.replyState(t, threadID)
	require.True(t, replied, "another environment cannot change the thread")
}

// consoleReplyLog stores a dunning_reply email log of the thread queued at createdAt.
func (f *emailThreadFixture) consoleReplyLog(t *testing.T, threadID, status, messageID string, createdAt time.Time) {
	t.Helper()
	_, err := f.raw.Exec(`INSERT INTO email_logs (id, tenant_id, environment_id, entity_type, entity_id, customer_id, template_key,
		trigger, from_address, reply_to, to_addresses, subject, provider, delivery_status, metadata, created_at, updated_at)
		VALUES ($1, $2, 'env_thread', 'invoice', 'inv_thread', 'cust_1', 'dunning_reply', 'manual', 'ar@flex.test', '',
		        '["ap@acme.test"]', 'Re: Invoice INV-1', 'nylas', $3,
		        jsonb_strip_nulls(jsonb_build_object('thread_id', $4::text, 'email_message_id', NULLIF($5, ''))), $6, $6)`,
		types.GenerateUUIDWithPrefix("elog"), f.tenantID, status, threadID, messageID, createdAt)
	require.NoError(t, err)
}

// Settling a held answer reads the newest message that is not a recorded console reply, and whether it was recorded
// once the chain of console replies holding it began: each reply queued within the window of the next.
func TestEmailThreadLatestUnrecordedMessageForSettle(t *testing.T) {
	window := 10 * time.Minute
	tests := []struct {
		name string
		// chainLog is how long before now an earlier console reply was queued; zero for none.
		chainLog      time.Duration
		recordReply   bool
		wantDirection string
		wantAfter     bool
	}{
		{name: "an answer recorded before the reply is not held by it", wantDirection: emailthread.DirectionOutbound},
		{name: "an earlier reply in the chain extends the hold", chainLog: 5 * time.Minute, wantDirection: emailthread.DirectionOutbound, wantAfter: true},
		{name: "a reply outside the window is not in the chain", chainLog: 15 * time.Minute, wantDirection: emailthread.DirectionOutbound},
		{name: "the recorded console reply itself is skipped", recordReply: true, wantDirection: emailthread.DirectionInbound, wantAfter: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newEmailThreadFixture(t)
			var now time.Time
			require.NoError(t, f.raw.QueryRow(`SELECT clock_timestamp()`).Scan(&now))
			queuedAt := now.Add(-time.Minute)
			threadID := f.upsert(f.ctx, t, "pthread-3", now)
			f.record(f.ctx, t, threadID, "msg-in", emailthread.DirectionInbound, now.Add(-time.Hour))
			if tt.chainLog > 0 {
				f.consoleReplyLog(t, threadID, "failed", "", now.Add(-tt.chainLog))
			}
			latestID := f.record(f.ctx, t, threadID, "msg-latest", emailthread.DirectionOutbound, now)
			_, err := f.raw.Exec(`UPDATE email_messages SET created_at = $2, updated_at = $2 WHERE id = $1`, latestID, now.Add(-3*time.Minute))
			require.NoError(t, err)
			if tt.recordReply {
				f.consoleReplyLog(t, threadID, "sent", latestID, queuedAt)
			}

			latest, err := f.repo.LatestUnrecordedMessage(f.ctx, threadID, queuedAt, window)
			require.NoError(t, err)
			require.NotNil(t, latest)
			require.Equal(t, tt.wantDirection, latest.Direction)
			require.Equal(t, tt.wantAfter, latest.AfterChain)

			none, err := f.repo.LatestUnrecordedMessage(f.other, threadID, queuedAt, window)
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
			f.record(f.ctx, t, threadID, "msg-answered", emailthread.DirectionInbound, base)
			f.record(f.ctx, t, threadID, "msg-other", emailthread.DirectionInbound, tt.sentAt)

			got, err := f.repo.InboundSince(f.ctx, threadID, tt.answered, "ar@flex.test")
			require.NoError(t, err)
			require.Equal(t, tt.want, got)

			own, err := f.repo.InboundSince(f.ctx, threadID, tt.answered, "ap@acme.test")
			require.NoError(t, err)
			require.False(t, own, "messages from the mailbox itself never count")
		})
	}
}
