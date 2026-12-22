package testutil

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

type emailThreadStoreFixture struct {
	ctx     context.Context
	logs    *InMemoryEmailLogStore
	threads *InMemoryEmailThreadStore
	id      string
}

func newEmailThreadStoreFixture(t *testing.T) *emailThreadStoreFixture {
	t.Helper()
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_thread"), "env_thread")
	logs := NewInMemoryEmailLogStore()
	f := &emailThreadStoreFixture{ctx: ctx, logs: logs, threads: NewInMemoryEmailThreadStore(logs)}
	id, err := f.threads.UpsertForProviderThread(ctx, &emailthread.EmailThread{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_THREAD), TenantID: "tenant_thread",
		EntityType: types.SystemEntityTypeInvoice, EntityID: "inv_thread", ConnectionID: lo.ToPtr("conn_thread"),
		ProviderThreadID: "pthread",
	})
	require.NoError(t, err)
	f.id = id
	return f
}

// record stores a provider message of the thread: the customer's, or the mailbox's when outbound.
func (f *emailThreadStoreFixture) record(t *testing.T, providerID string, direction types.EmailDirection, sentAt time.Time) string {
	t.Helper()
	id, _, err := f.logs.RecordThreadMessage(f.ctx, &emaillog.EmailLog{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG), EntityType: types.SystemEntityTypeInvoice,
		EntityID: "inv_thread", Direction: direction, FromAddress: lo.Ternary(direction == types.EmailDirectionInbound, "ap@acme.test", "ar@flex.test"),
		Provider: types.EmailProviderNylas, ProviderMessageID: lo.ToPtr(providerID), SentAt: &sentAt, EmailThreadID: lo.ToPtr(f.id),
	})
	require.NoError(t, err)
	return id
}

func (f *emailThreadStoreFixture) awaiting(t *testing.T) (bool, time.Time) {
	t.Helper()
	thread := f.threads.threads[f.id]
	return thread.AwaitingReply, lo.FromPtr(thread.LastExchangeAt)
}

// A customer message written before a console reply but delivered after it reopens the thread as of when it was
// written, so a mailbox answer written after it, still before the console reply, answers it.
func TestInMemoryEmailThreadReopenedThreadTakesALaterMailboxAnswer(t *testing.T) {
	f := newEmailThreadStoreFixture(t)
	noon := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	first := f.record(t, "msg-first", types.EmailDirectionInbound, noon)
	require.NoError(t, f.threads.SetReplyState(f.ctx, f.id, true, noon))
	replyAt := noon.Add(3 * time.Minute)
	require.NoError(t, f.logs.Create(f.ctx, &emaillog.EmailLog{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG), EnvironmentID: "env_thread", EntityType: types.SystemEntityTypeInvoice,
		EntityID: "inv_thread", TemplateKey: types.EmailTemplateDunningReply, DeliveryStatus: types.EmailDeliveryStatusSent,
		SentAt: &replyAt, EmailThreadID: lo.ToPtr(f.id), AnsweredEmailLogID: &first, BaseModel: types.GetDefaultBaseModel(f.ctx),
	}))
	require.NoError(t, f.threads.SetReplyState(f.ctx, f.id, false, replyAt))

	late := f.record(t, "msg-late", types.EmailDirectionInbound, noon.Add(time.Minute))
	require.NoError(t, f.threads.SetReplyState(f.ctx, f.id, true, noon.Add(time.Minute)))
	require.NoError(t, f.threads.ReopenAfterConsoleAnswer(f.ctx, f.id, late))
	awaiting, at := f.awaiting(t)
	require.True(t, awaiting, "the console reply did not answer the later customer message")
	require.True(t, at.Equal(noon.Add(time.Minute)), "the reopening message is the latest exchange")

	f.record(t, "msg-answer", types.EmailDirectionOutbound, noon.Add(2*time.Minute))
	require.NoError(t, f.threads.SetReplyState(f.ctx, f.id, false, noon.Add(2*time.Minute)))
	awaiting, _ = f.awaiting(t)
	require.False(t, awaiting, "the mailbox answer was written after the reopening message")
}

// The answered message bounds InboundSince even once archived, while an archived customer message never counts.
func TestInMemoryEmailThreadInboundSinceKeepsAnArchivedAnswerAsTheBoundary(t *testing.T) {
	noon := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name            string
		archiveAnswered bool
		archiveInbound  bool
		inboundAt       time.Time
		want            bool
	}{
		{name: "an archived answered message still bounds", archiveAnswered: true, inboundAt: noon.Add(-time.Minute)},
		{name: "a message after an archived answered one counts", archiveAnswered: true, inboundAt: noon.Add(time.Minute), want: true},
		{name: "an archived customer message never counts", archiveInbound: true, inboundAt: noon.Add(time.Minute)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newEmailThreadStoreFixture(t)
			answered := f.record(t, "msg-answered", types.EmailDirectionInbound, noon)
			inbound := f.record(t, "msg-inbound", types.EmailDirectionInbound, tt.inboundAt)
			archive := func(id string) {
				e, err := f.logs.Get(f.ctx, id)
				require.NoError(t, err)
				next := *e
				next.Status = types.StatusArchived
				require.NoError(t, f.logs.InMemoryStore.Update(f.ctx, id, &next))
			}
			if tt.archiveAnswered {
				archive(answered)
			}
			if tt.archiveInbound {
				archive(inbound)
			}

			got, err := f.threads.InboundSince(f.ctx, f.id, answered, "ar@flex.test")
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}
