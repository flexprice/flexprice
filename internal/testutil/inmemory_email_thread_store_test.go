package testutil

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	ierr "github.com/flexprice/flexprice/internal/errors"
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

// record stores a provider message of the thread, the customer's or the mailbox's when outbound, and recomputes the
// thread's reply state as the webhook does.
func (f *emailThreadStoreFixture) record(t *testing.T, providerID string, direction types.EmailDirection, sentAt time.Time) string {
	t.Helper()
	inbound := direction == types.EmailDirectionInbound
	id, _, err := f.logs.RecordThreadMessage(f.ctx, &emaillog.EmailLog{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG), EntityType: types.SystemEntityTypeInvoice,
		EntityID: "inv_thread", Direction: direction, FromAddress: lo.Ternary(inbound, "ap@acme.test", "ar@flex.test"),
		Trigger:  lo.Ternary(inbound, types.EmailTriggerInbound, types.EmailTriggerExternal),
		Provider: types.EmailProviderNylas, ProviderMessageID: lo.ToPtr(providerID), SentAt: &sentAt, EmailThreadID: lo.ToPtr(f.id),
	})
	require.NoError(t, err)
	require.NoError(t, f.threads.RecomputeReplyState(f.ctx, f.id, "ar@flex.test"))
	return id
}

func (f *emailThreadStoreFixture) awaiting(t *testing.T) (bool, time.Time) {
	t.Helper()
	thread := f.threads.threads[f.id]
	return thread.AwaitingReply, lo.FromPtr(thread.LastExchangeAt)
}

// A customer message written before a console reply but delivered after it reopens the thread as of when it was
// written, so a mailbox answer written after it, still before the console reply, answers it; a mailbox answer held
// for a console reply answers nothing until released.
func TestInMemoryEmailThreadReopenedThreadTakesALaterMailboxAnswer(t *testing.T) {
	f := newEmailThreadStoreFixture(t)
	noon := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	first := f.record(t, "msg-first", types.EmailDirectionInbound, noon)
	awaiting, at := f.awaiting(t)
	require.True(t, awaiting)
	require.True(t, at.Equal(noon))
	replyAt := noon.Add(3 * time.Minute)
	require.NoError(t, f.logs.Create(f.ctx, &emaillog.EmailLog{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG), EnvironmentID: "env_thread", EntityType: types.SystemEntityTypeInvoice,
		EntityID: "inv_thread", TemplateKey: types.EmailTemplateDunningReply, DeliveryStatus: types.EmailDeliveryStatusSent,
		SentAt: &replyAt, EmailThreadID: lo.ToPtr(f.id), AnsweredEmailLogID: &first, BaseModel: types.GetDefaultBaseModel(f.ctx),
	}))
	require.NoError(t, f.threads.RecomputeReplyState(f.ctx, f.id, "ar@flex.test"))
	awaiting, at = f.awaiting(t)
	require.False(t, awaiting, "the console reply answered the customer")
	require.True(t, at.Equal(replyAt))

	f.record(t, "msg-late", types.EmailDirectionInbound, noon.Add(time.Minute))
	awaiting, at = f.awaiting(t)
	require.True(t, awaiting, "the console reply did not answer the later customer message")
	require.True(t, at.Equal(replyAt), "the console reply is still the latest exchange")

	held := f.record(t, "msg-held", types.EmailDirectionOutbound, noon.Add(90*time.Second))
	require.NoError(t, f.logs.SetAnswerHeld(f.ctx, f.id, held, true))
	require.NoError(t, f.threads.RecomputeReplyState(f.ctx, f.id, "ar@flex.test"))
	awaiting, _ = f.awaiting(t)
	require.True(t, awaiting, "an answer held for a console reply does not answer yet")

	f.record(t, "msg-answer", types.EmailDirectionOutbound, noon.Add(2*time.Minute))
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

// A write naming one thread or message reports ErrNotFound when it is missing or in another environment, as the
// repository does; recomputing a current state succeeds without writing.
func TestInMemoryEmailThreadWritesByIDReportAMissingRow(t *testing.T) {
	f := newEmailThreadStoreFixture(t)
	noon := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	msgID := f.record(t, "msg-missing", types.EmailDirectionInbound, noon)
	before := f.threads.threads[f.id].UpdatedAt
	require.NoError(t, f.threads.RecomputeReplyState(f.ctx, f.id, "ar@flex.test"))
	require.True(t, f.threads.threads[f.id].UpdatedAt.Equal(before), "an unchanged state is not written")

	other := types.SetEnvironmentID(f.ctx, "env_other")
	for name, ctx := range map[string]context.Context{"missing": f.ctx, "other environment": other} {
		id := lo.Ternary(name == "missing", "thread_missing", f.id)
		require.True(t, ierr.IsNotFound(f.threads.TouchLastMessageAt(ctx, id, noon)), name)
		require.True(t, ierr.IsNotFound(f.threads.RecomputeReplyState(ctx, id, "ar@flex.test")), name)
		require.True(t, ierr.IsNotFound(f.logs.SetAnswerHeld(ctx, id, msgID, true)), name)
	}
	require.NoError(t, f.threads.TouchLastMessageAt(f.ctx, f.id, noon))
}
