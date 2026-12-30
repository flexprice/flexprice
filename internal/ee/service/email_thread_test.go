package service

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// sentMessage is a stored thread message: the customer's, or the mailbox's when outbound.
func sentMessage(providerID string, direction types.EmailDirection, sentAt time.Time) *emaillog.EmailLog {
	e := &emaillog.EmailLog{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG), Direction: direction, Trigger: types.EmailTriggerInbound,
		FromAddress: "ap@acme.test", ProviderMessageID: lo.ToPtr(providerID), SentAt: &sentAt,
		BaseModel: types.BaseModel{Status: types.StatusPublished},
	}
	if direction == types.EmailDirectionOutbound {
		e.Trigger, e.FromAddress = types.EmailTriggerExternal, "ar@flex.test"
	}

	return e
}

// A customer message and a merchant message sent in the same second leave the customer awaiting an answer whichever
// was recorded first: the merchant's may have been written before it, so only a later message answers.
func TestComputeReplyStateEqualSecondIsIndependentOfRecordingOrder(t *testing.T) {
	noon := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	recorded := noon.Add(time.Hour)

	for _, merchantRecordedLast := range []bool{true, false} {
		customer := sentMessage("msg-customer", types.EmailDirectionInbound, noon)
		merchant := sentMessage("msg-merchant", types.EmailDirectionOutbound, noon)
		customer.CreatedAt, merchant.CreatedAt = recorded, recorded.Add(time.Second)
		if !merchantRecordedLast {
			customer.CreatedAt, merchant.CreatedAt = merchant.CreatedAt, customer.CreatedAt
		}

		state := computeReplyState([]*emaillog.EmailLog{customer, merchant}, "ar@flex.test")
		require.True(t, state.awaiting, "merchant recorded last %v: an equal-second message does not answer", merchantRecordedLast)
		require.Equal(t, 1, state.replies)

		later := sentMessage("msg-answer", types.EmailDirectionOutbound, noon.Add(time.Second))
		state = computeReplyState([]*emaillog.EmailLog{customer, merchant, later}, "ar@flex.test")
		require.False(t, state.awaiting, "merchant recorded last %v: a later message answers", merchantRecordedLast)
	}
}

// The latest of two customer messages sent in the same second is the same row whichever was recorded first.
func TestWrittenAfterEqualSecondIsIndependentOfRecordingOrder(t *testing.T) {
	noon := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	a := sentMessage("msg-a", types.EmailDirectionInbound, noon)
	b := sentMessage("msg-b", types.EmailDirectionInbound, noon)

	a.CreatedAt, b.CreatedAt = noon, noon.Add(time.Second)
	first := latestWritten([]*emaillog.EmailLog{a, b}, isMessage).ID

	a.CreatedAt, b.CreatedAt = b.CreatedAt, a.CreatedAt
	require.Equal(t, first, latestWritten([]*emaillog.EmailLog{a, b}, isMessage).ID)
}

func TestRecordInvoiceThread_ReusesTheProviderThread(t *testing.T) {
	tests := []struct {
		name       string
		payment    types.PaymentStatus
		wantStatus types.EmailThreadStatus
	}{
		{name: "owed invoice opens the thread", payment: types.PaymentStatusPending, wantStatus: types.EmailThreadStatusOpen},
		{name: "paid invoice records the thread closed", payment: types.PaymentStatusSucceeded, wantStatus: types.EmailThreadStatusClosed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_a"), "env_a")
			invoices := testutil.NewInMemoryInvoiceStore()
			require.NoError(t, invoices.Create(ctx, &invoice.Invoice{
				ID: "inv_1", InvoiceStatus: types.InvoiceStatusFinalized, PaymentStatus: tt.payment,
				EnvironmentID: "env_a", BaseModel: types.GetDefaultBaseModel(ctx),
			}))

			threads := testutil.NewInMemoryEmailThreadStore(testutil.NewInMemoryEmailLogStore())
			p := &emailThreadService{ServiceParams{InvoiceRepo: invoices, EmailThreadRepo: threads}}

			record := func() string {
				id, err := p.recordInvoiceThread(ctx, &emailthread.EmailThread{
					ID: types.GenerateUUIDWithPrefix(types.UUIDPrefixEmailThread), EntityType: types.SystemEntityTypeInvoice,
					EntityID: "inv_1", ConnectionID: lo.ToPtr("conn_1"), Provider: types.EmailProviderNylas, ProviderThreadID: "pthread-1",
				})
				require.NoError(t, err)

				return id
			}
			threadID := record()
			require.Equal(t, threadID, record(), "a replay reuses the thread")

			listed, err := p.listThreadsOfInvoices(ctx, []string{"inv_1"})
			require.NoError(t, err)
			require.Len(t, listed, 1)
			require.Equal(t, threadID, listed[0].ID)
			require.Equal(t, "pthread-1", listed[0].ProviderThreadID)
			require.Equal(t, tt.wantStatus, listed[0].ThreadStatus)
		})
	}
}

func TestCloseSettledInvoiceThreads(t *testing.T) {
	tests := []struct {
		name       string
		payment    types.PaymentStatus
		remaining  int64
		wantClosed bool
	}{
		{name: "paid in full closes the thread", payment: types.PaymentStatusSucceeded, wantClosed: true},
		{name: "overpaid closes the thread", payment: types.PaymentStatusOverpaid, wantClosed: true},
		{name: "succeeded with money owed keeps the thread open", payment: types.PaymentStatusSucceeded, remaining: 5},
		{name: "partial payment keeps the thread open", payment: types.PaymentStatusPending, remaining: 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_a"), "env_a")
			log := logger.NewNoopLogger()
			p := &emailThreadService{ServiceParams{
				Logger:          log,
				DB:              testutil.NewMockPostgresClient(log),
				EmailThreadRepo: testutil.NewInMemoryEmailThreadStore(testutil.NewInMemoryEmailLogStore()),
			}}
			thread := func(invoiceID string) string {
				id, err := p.upsertProviderThread(ctx, &emailthread.EmailThread{
					ID: types.GenerateUUIDWithPrefix(types.UUIDPrefixEmailThread), EntityType: types.SystemEntityTypeInvoice, EntityID: invoiceID,
					ConnectionID: lo.ToPtr("conn_1"), Provider: types.EmailProviderNylas, ProviderThreadID: "pthread-" + invoiceID,
					ThreadStatus: types.EmailThreadStatusOpen,
				})
				require.NoError(t, err)

				return id
			}
			paid, other := thread("inv_paid"), thread("inv_other")
			status := func(id string) types.EmailThreadStatus {
				got, err := p.EmailThreadRepo.Get(ctx, id)
				require.NoError(t, err)

				return got.ThreadStatus
			}

			closeSettledInvoiceThreads(ctx, p.ServiceParams, &invoice.Invoice{
				ID:              "inv_paid",
				PaymentStatus:   tt.payment,
				AmountRemaining: decimal.NewFromInt(tt.remaining),
			})

			want := types.EmailThreadStatusOpen
			if tt.wantClosed {
				want = types.EmailThreadStatusClosed
			}

			require.Equal(t, want, status(paid))
			require.Equal(t, types.EmailThreadStatusOpen, status(other), "another invoice's thread stays open")
		})
	}
}

type repliesFixture struct {
	p       *emailThreadService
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
	f.p = &emailThreadService{ServiceParams{Logger: log, DB: testutil.NewMockPostgresClient(log), EmailThreadRepo: f.threads, EmailLogRepo: f.logs, ConnectionRepo: f.conns}}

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
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_a"), "env_a")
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
		got, err := f.p.AwaitingReplySince(ctx, invoiceID, since)
		require.NoError(t, err)
		require.Equal(t, want, got, invoiceID)
	}
}

// Only a customer reply recorded after since counts: by when Flexprice recorded it, not its sender's timestamp. A copy
// claiming the mailbox as sender, an archived message and an outbound one are not customer replies.
func TestAwaitingReplySince_CountsCustomerRepliesRecordedAfterSince(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_a"), "env_a")
	f := newRepliesFixture(t)
	f.mailbox(ctx, t, "conn_1", "ar@flex.test")
	f.thread(ctx, t, "t1", "inv1", "conn_1", true)
	since := f.at(10)
	check := func(want bool, label string) {
		t.Helper()

		got, err := f.p.AwaitingReplySince(ctx, "inv1", since)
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

	other := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_b"), "env_a")
	got, err := f.p.AwaitingReplySince(other, "inv1", since)
	require.NoError(t, err)
	require.False(t, got, "another tenant reads none of it")
}
