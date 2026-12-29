package collections

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	collectionsdomain "github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

type repliesFixture struct {
	p       *conversationService
	threads *testutil.InMemoryEmailThreadStore
	logs    *testutil.InMemoryEmailLogStore
	conns   *testutil.InMemoryConnectionStore
	base    time.Time
}

func newRepliesFixture(t *testing.T) *repliesFixture {
	t.Helper()

	log := logger.NewNoopLogger()
	f := &repliesFixture{
		threads: testutil.NewInMemoryEmailThreadStore(nil), logs: testutil.NewInMemoryEmailLogStore(),
		conns: testutil.NewInMemoryConnectionStore(), base: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
	}
	f.p = &conversationService{ServiceParams{Logger: log, DB: testutil.NewMockPostgresClient(log), EmailThreadRepo: f.threads, EmailLogRepo: f.logs, ConnectionRepo: f.conns}}

	return f
}

func (f *repliesFixture) at(minutes int) time.Time {
	return f.base.Add(time.Duration(minutes) * time.Minute)
}

// mailbox records a live mailbox connection of the scope in ctx sending as address.
func (f *repliesFixture) mailbox(ctx context.Context, t *testing.T, id, address string) {
	t.Helper()
	require.NoError(t, f.conns.Create(ctx, &connection.Connection{
		ID: id, Name: "AR", ProviderType: types.SecretProviderNylas, EnvironmentID: types.GetEnvironmentID(ctx),
		Metadata: map[string]interface{}{"email_address": address}, BaseModel: types.GetDefaultBaseModel(ctx),
	}))
}

// thread records a live invoice thread of the scope in ctx.
func (f *repliesFixture) thread(ctx context.Context, t *testing.T, id, invoiceID, connID string, awaiting bool) {
	t.Helper()
	require.NoError(t, f.threads.Create(ctx, &emailthread.EmailThread{
		ID: id, EntityType: types.SystemEntityTypeInvoice, EntityID: invoiceID, ConnectionID: lo.EmptyableToPtr(connID),
		Provider: types.EmailProviderNylas, ProviderThreadID: "p-" + id, AwaitingReply: awaiting,
		BaseModel: types.GetDefaultBaseModel(ctx),
	}))
}

// message records an inbound message in the thread from sender, written at sentAt and recorded at recordedAt.
func (f *repliesFixture) message(ctx context.Context, t *testing.T, threadID, invoiceID, from string, sentAt, recordedAt time.Time, edits ...func(*emaillog.EmailLog)) {
	t.Helper()

	m := customerMessage(ctx, threadID, invoiceID, types.GenerateUUID(), sentAt)

	m.FromAddress, m.CreatedAt, m.UpdatedAt = from, recordedAt, recordedAt
	for _, edit := range edits {
		edit(m)
	}

	require.NoError(t, f.logs.Create(ctx, m))
}

func archivedLog(m *emaillog.EmailLog) { m.Status = types.StatusArchived }

func outboundLog(m *emaillog.EmailLog) {
	m.Direction, m.Trigger, m.DeliveryStatus = types.EmailDirectionOutbound, types.EmailTriggerExternal, types.EmailDeliveryStatusSent
}

// Any live thread still awaiting an answer decides the reply state, when a customer reply after since is in it; an
// answered thread and an archived one are not read.
func TestAwaitingReplySince_AnyAwaitingThreadDecides(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newRepliesFixture(t)
	reply := func(threadID, invoiceID string) {
		f.message(ctx, t, threadID, invoiceID, "ap@acme.test", f.at(5), f.at(5))
	}
	archive := func(threadID string) {
		gone, err := f.threads.Get(ctx, threadID)
		require.NoError(t, err)

		gone.Status = types.StatusArchived
		require.NoError(t, f.threads.Update(ctx, gone))
	}
	since := f.at(0)

	f.thread(ctx, t, "t1_old", "inv1", "", true)
	f.thread(ctx, t, "t1_new", "inv1", "", false)
	reply("t1_old", "inv1")

	f.thread(ctx, t, "t2_a", "inv2", "", false)
	f.thread(ctx, t, "t2_b", "inv2", "", true)
	reply("t2_b", "inv2")

	f.thread(ctx, t, "t3_a", "inv3", "", false)
	f.thread(ctx, t, "t3_b", "inv3", "", true)
	reply("t3_b", "inv3")

	f.thread(ctx, t, "t4_live", "inv4", "", true)
	f.thread(ctx, t, "t4_gone", "inv4", "", false)
	archive("t4_gone")
	reply("t4_live", "inv4")

	// A thread awaits, but the only reply after since is in an answered thread, as when recovery imports an older
	// conversation: the approval stands.
	f.thread(ctx, t, "t5_waiting", "inv5", "", true)
	f.thread(ctx, t, "t5_answered", "inv5", "", false)
	reply("t5_answered", "inv5")

	// The only awaiting thread, with the reply, is archived.
	f.thread(ctx, t, "t6_live", "inv6", "", false)
	f.thread(ctx, t, "t6_gone", "inv6", "", true)
	reply("t6_gone", "inv6")
	archive("t6_gone")

	for invoiceID, want := range map[string]bool{"inv1": true, "inv2": true, "inv3": true, "inv4": true, "inv5": false, "inv6": false} {
		got, err := f.p.awaitingReplySince(ctx, invoiceID, since)
		require.NoError(t, err)
		require.Equal(t, want, got, invoiceID)
	}
}

// Only a customer reply recorded after since counts: by when Flexprice recorded it, not its sender's timestamp. A copy
// claiming the mailbox as sender, an archived message and an outbound one are not customer replies.
func TestAwaitingReplySince_CountsCustomerRepliesRecordedAfterSince(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newRepliesFixture(t)
	f.mailbox(ctx, t, "conn_1", "ar@flex.test")
	f.thread(ctx, t, "t1", "inv1", "conn_1", true)
	since := f.at(10)
	check := func(want bool, label string) {
		t.Helper()

		got, err := f.p.awaitingReplySince(ctx, "inv1", since)
		require.NoError(t, err)
		require.Equal(t, want, got, label)
	}

	f.message(ctx, t, "t1", "inv1", "ap@acme.test", f.at(1), f.at(9))
	check(false, "recorded before since")
	f.message(ctx, t, "t1", "inv1", "AR@Flex.test", f.at(11), f.at(11))
	check(false, "a copy claiming the mailbox is not the customer's")
	f.message(ctx, t, "t1", "inv1", "ap@acme.test", f.at(11), f.at(11), archivedLog)
	check(false, "an archived message")
	f.message(ctx, t, "t1", "inv1", "ap@acme.test", f.at(11), f.at(11), outboundLog)
	check(false, "an outbound message")
	f.message(ctx, t, "t1", "inv1", "ap@acme.test", f.at(2), f.at(11))
	check(true, "written before since but recorded after it")

	other := reminderCtxFor("tenant_b", "env_a")
	got, err := f.p.awaitingReplySince(other, "inv1", since)
	require.NoError(t, err)
	require.False(t, got, "another tenant reads none of it")
}

// Each row gets the count and latest sent time of its own invoice's customer replies across its live threads.
func TestAttachReplies_CountsEachInvoicesCustomerReplies(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newRepliesFixture(t)
	f.mailbox(ctx, t, "conn_1", "ar@flex.test")
	f.thread(ctx, t, "t1", "inv1", "conn_1", true)
	f.thread(ctx, t, "t1b", "inv1", "", false)
	f.thread(ctx, t, "t2", "inv2", "conn_1", false)
	f.message(ctx, t, "t1", "inv1", "ap@acme.test", f.at(3), f.at(3))
	f.message(ctx, t, "t1b", "inv1", "ap@acme.test", f.at(7), f.at(7))
	f.message(ctx, t, "t1", "inv1", "ar@flex.test", f.at(9), f.at(9))
	f.message(ctx, t, "t2", "inv2", "ap@acme.test", f.at(4), f.at(4), archivedLog)

	other := reminderCtxFor("tenant_a", "env_b")
	f.thread(other, t, "t_iso", "inv2", "", true)
	f.message(other, t, "t_iso", "inv2", "ap@acme.test", f.at(5), f.at(5))

	rows := []collectionsdomain.InvoiceWithReminder{{InvoiceID: "inv1"}, {InvoiceID: "inv2"}, {InvoiceID: "inv3"}}
	require.NoError(t, f.p.attachReplies(ctx, rows))
	require.Equal(t, 2, rows[0].ReplyCount)
	require.Equal(t, f.at(7), lo.FromPtr(rows[0].LastReplyAt))
	require.Zero(t, rows[1].ReplyCount, "an archived reply and another environment's thread do not count")
	require.Nil(t, rows[1].LastReplyAt)
	require.Zero(t, rows[2].ReplyCount)
}

// A single reminder read carries its invoice's customer replies, as the list does.
func TestReminder_GetCarriesTheCustomersReplies(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	repliedAt := clock.Now().Add(-time.Hour).UTC()
	f.customerReplied(ctx, t, "a1", repliedAt)

	got, err := f.svc.Get(ctx, "a1")
	require.NoError(t, err)
	require.Equal(t, 1, got.ReplyCount)
	require.True(t, repliedAt.Equal(lo.FromPtr(got.LastReplyAt)))
}
