//go:build pgintegration

package ent_test

import (
	"context"
	"database/sql"
	"os"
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

// Run against the local Postgres only, naming the database explicitly:
//
//	FLEXPRICE_TEST_POSTGRES_PORT=5432 FLEXPRICE_TEST_POSTGRES_DBNAME=flexprice_local \
//	  go test -tags pgintegration ./internal/repository/ent -run EmailThread

type emailThreadFixture struct {
	ctx, other context.Context
	raw        *sql.DB
	repo       emailthread.Repository
	tenantID   string
	connID     string
}

func newEmailThreadFixture(t *testing.T) *emailThreadFixture {
	t.Helper()
	env := func(k, def string) string { return lo.CoalesceOrEmpty(os.Getenv(k), def) }
	dsn := "host=" + env("FLEXPRICE_TEST_POSTGRES_HOST", "localhost") + " port=" + env("FLEXPRICE_TEST_POSTGRES_PORT", "55432") +
		" user=" + env("FLEXPRICE_TEST_POSTGRES_USER", "flexprice") + " password=" + env("FLEXPRICE_TEST_POSTGRES_PASSWORD", "flexprice123") +
		" dbname=" + env("FLEXPRICE_TEST_POSTGRES_DBNAME", "flexprice") + " sslmode=disable"
	raw, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	require.NoError(t, raw.Ping())
	entClient := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, raw)))
	t.Cleanup(func() { _ = entClient.Close() })
	log, err := logger.NewLogger(&config.Configuration{Logging: config.LoggingConfig{Level: types.LogLevelInfo}})
	require.NoError(t, err)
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
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_THREAD), InvoiceID: "inv_thread",
		ConnectionID: lo.ToPtr(f.connID), ProviderThreadID: providerThreadID, Subject: lo.ToPtr("Invoice INV-1"), LastMessageAt: &at,
	})
	require.NoError(t, err)
	return id
}

func (f *emailThreadFixture) record(ctx context.Context, t *testing.T, threadID, providerID, direction string, sentAt time.Time) string {
	t.Helper()
	id, _, err := f.repo.RecordMessage(ctx, &emailthread.EmailMessage{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_MESSAGE), ThreadID: threadID, Direction: direction,
		ProviderMessageID: providerID, FromAddress: "ap@acme.test", ToAddresses: []string{"ar@flex.test"}, SentAt: &sentAt,
	})
	require.NoError(t, err)
	return id
}

func (f *emailThreadFixture) replyState(t *testing.T, threadID string) (bool, *time.Time) {
	t.Helper()
	var replied bool
	var at sql.NullTime
	require.NoError(t, f.raw.QueryRow(`SELECT customer_replied, last_exchange_at FROM email_threads WHERE id = $1`, threadID).Scan(&replied, &at))
	if !at.Valid {
		return replied, nil
	}
	return replied, &at.Time
}

// A second send into the same provider thread reuses its thread and only moves its activity forward, leaving the
// reply state alone; the same provider message is stored once.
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

	msg := f.record(f.ctx, t, first, "msg-1", emailthread.DirectionInbound, base)
	dup, recorded, err := f.repo.RecordMessage(f.ctx, &emailthread.EmailMessage{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_MESSAGE), ThreadID: first, Direction: emailthread.DirectionInbound,
		ProviderMessageID: "msg-1", FromAddress: "ap@acme.test", SentAt: &base,
	})
	require.NoError(t, err)
	require.False(t, recorded)
	require.Equal(t, msg, dup)

	threads, err := f.repo.ListByInvoice(f.other, "inv_thread")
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
