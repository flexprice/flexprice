package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	collectionsdomain "github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/email/emailtypes"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/nylas"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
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

			p.EmailLogRepo = testutil.NewInMemoryEmailLogStore()
			stored, err := p.EmailThreadRepo.Get(ctx, threadID)
			require.NoError(t, err)
			require.Equal(t, "pthread-1", stored.ProviderThreadID)

			listed, err := p.ListInvoiceThreads(ctx, "inv_1")
			require.NoError(t, err)
			require.Len(t, listed.Threads, 1)
			require.Equal(t, threadID, listed.Threads[0].ID)
			require.Equal(t, string(tt.wantStatus), listed.Threads[0].Status)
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

// Each invoice gets the count and latest sent time of its customer replies across its live threads.
func TestAttachReplies_CountsEachInvoicesCustomerReplies(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_a"), "env_a")
	f := newRepliesFixture(t)
	f.mailbox(ctx, t, "conn_1", "ar@flex.test")
	f.thread(ctx, t, "t1", "inv1", "conn_1", true)
	f.thread(ctx, t, "t1b", "inv1", "", false)
	f.thread(ctx, t, "t2", "inv2", "conn_1", false)
	f.message(ctx, t, "t1", "inv1", "ap@acme.test", f.at(3), f.at(3))
	f.message(ctx, t, "t1b", "inv1", "ap@acme.test", f.at(7), f.at(7))
	f.message(ctx, t, "t1", "inv1", "ar@flex.test", f.at(9), f.at(9))
	f.message(ctx, t, "t2", "inv2", "ap@acme.test", f.at(4), f.at(4), archivedLog)

	other := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_a"), "env_b")
	f.thread(other, t, "t_iso", "inv2", "", true)
	f.message(other, t, "t_iso", "inv2", "ap@acme.test", f.at(5), f.at(5))

	rows := []collectionsdomain.InvoiceWithReminder{{InvoiceID: "inv1"}, {InvoiceID: "inv2"}, {InvoiceID: "inv3"}}
	require.NoError(t, f.p.AttachReplies(ctx, rows))
	require.Equal(t, 2, rows[0].ReplyCount)
	require.Equal(t, f.at(7), lo.FromPtr(rows[0].LastReplyAt))
	require.Zero(t, rows[1].ReplyCount, "an archived reply and another environment's thread do not count")
	require.Nil(t, rows[1].LastReplyAt)
	require.Zero(t, rows[2].ReplyCount)
}

// threadLookupFixture records a dunning thread with the same provider thread id in two mailboxes, each in its own
// tenant and holding its own grant.
func threadLookupFixture(t *testing.T) (*emailThreadService, map[string]string) {
	t.Helper()
	log := logger.NewNoopLogger()
	enc, err := security.NewEncryptionService(&config.Configuration{Secrets: config.SecretsConfig{EncryptionKey: "lookup-test-key"}}, log)
	require.NoError(t, err)

	logs := testutil.NewInMemoryEmailLogStore()
	conns := testutil.NewInMemoryConnectionStore()
	threads := testutil.NewInMemoryEmailThreadStore(logs)
	svc := &emailThreadService{ServiceParams{
		Logger:            log,
		DB:                testutil.NewMockPostgresClient(log),
		EncryptionService: enc,
		ConnectionRepo:    conns,
		EmailLogRepo:      logs,
		EmailThreadRepo:   threads,
	}}
	threadOf := map[string]string{}

	for _, m := range []struct{ tenant, env, conn, grant, thread string }{
		{"tenant_a", "env_a", "conn_a", "grant-a", "thread_a"},
		{"tenant_b", "env_b", "conn_b", "grant-b", "thread_b"},
	} {
		ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), m.tenant), m.env)
		require.NoError(t, conns.Create(ctx, &connection.Connection{
			ID: m.conn, Name: m.conn, ProviderType: types.SecretProviderNylas, EnvironmentID: m.env,
			Metadata:  map[string]interface{}{"grant_hash": svc.EncryptionService.Hash(m.grant), "email_address": m.conn + "@mail.test"},
			BaseModel: types.GetDefaultBaseModel(ctx),
		}))
		require.NoError(t, threads.Create(ctx, &emailthread.EmailThread{
			ID: m.thread, EnvironmentID: m.env, EntityType: types.SystemEntityTypeInvoice, EntityID: "inv_" + m.tenant,
			ConnectionID: lo.ToPtr(m.conn), Provider: types.EmailProviderNylas, ProviderThreadID: "shared-provider-thread",
			ThreadStatus: types.EmailThreadStatusOpen, BaseModel: types.GetDefaultBaseModel(ctx),
		}))
		threadOf[m.grant] = m.thread
	}

	return svc, threadOf
}

func TestFindNylasThreadPicksTheThreadWhoseMailboxHoldsTheGrant(t *testing.T) {
	svc, threadOf := threadLookupFixture(t)
	for _, grant := range []string{"grant-a", "grant-b"} {
		match, err := svc.findNylasThread(context.Background(), grant, "shared-provider-thread")
		require.NoError(t, err)
		require.NotNil(t, match)
		require.Equal(t, threadOf[grant], match.ThreadID, "the thread in the mailbox holding %s", grant)
	}
}

func TestFindNylasThreadRefusesAThreadHeldByNoMailboxWithTheGrant(t *testing.T) {
	svc, _ := threadLookupFixture(t)
	match, err := svc.findNylasThread(context.Background(), "grant-unknown", "shared-provider-thread")
	require.Nil(t, match)
	require.Error(t, err)
	require.True(t, ierr.IsValidation(err), "a thread no mailbox of the grant holds is a validation error, got %v", err)
	require.ErrorIs(t, err, errThreadNotHeld)
}

// listCounting is a connection store that runs beforeList ahead of each List, numbered from 1.
type listCounting struct {
	connection.Repository
	lists      int
	beforeList func(n int)
}

func (r *listCounting) List(ctx context.Context, filter *types.ConnectionFilter) ([]*connection.Connection, error) {
	r.lists++
	if r.beforeList != nil {
		r.beforeList(r.lists)
	}

	return r.Repository.List(ctx, filter)
}

func noGrantThreadWait(t *testing.T) {
	t.Helper()

	wait := grantThreadRetryWait
	grantThreadRetryWait = 0

	t.Cleanup(func() { grantThreadRetryWait = wait })
}

// A thread no mailbox of the grant holds is looked up once more, and then the message is acknowledged and ignored
// rather than failed, so Nylas does not redeliver it for days.
func TestRecordNylasMessage_IgnoresAThreadNotHeldByItsGrantAfterOneRetry(t *testing.T) {
	noGrantThreadWait(t)
	svc, _ := threadLookupFixture(t)
	conns := &listCounting{Repository: svc.ConnectionRepo}
	svc.ConnectionRepo = conns

	msg := &nylas.Message{ID: "msg-1", GrantID: "grant-unknown", ThreadID: "shared-provider-thread"}
	require.NoError(t, svc.recordNylasMessage(context.Background(), msg, false, false))
	require.Equal(t, 2, conns.lists, "looked up once and retried once")
}

// A reconnect installing the grant while the message arrives is caught by the retry.
func TestFindGrantThread_FindsTheThreadOnItsRetry(t *testing.T) {
	noGrantThreadWait(t)
	svc, threadOf := threadLookupFixture(t)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_a"), "env_a")
	conns := &listCounting{Repository: svc.ConnectionRepo}
	conns.beforeList = func(n int) {
		if n != 2 {
			return
		}

		conn, err := conns.Repository.Get(ctx, "conn_a")
		require.NoError(t, err)

		conn.Metadata["grant_hash"] = svc.EncryptionService.Hash("grant-new")
		require.NoError(t, conns.Repository.Update(ctx, conn))
	}
	svc.ConnectionRepo = conns

	match, err := svc.findGrantThread(context.Background(), "grant-new", "shared-provider-thread")
	require.NoError(t, err)
	require.NotNil(t, match)
	require.Equal(t, threadOf["grant-a"], match.ThreadID)
}

func TestFindNylasThreadIgnoresMailOutsideDunningThreads(t *testing.T) {
	svc, _ := threadLookupFixture(t)
	match, err := svc.findNylasThread(context.Background(), "grant-a", "unrelated-provider-thread")
	require.NoError(t, err)
	require.Nil(t, match)
}

func signedNylasHeader(body, secret string) http.Header {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(body))

	return http.Header{"X-Nylas-Signature": []string{hex.EncodeToString(mac.Sum(nil))}}
}

func TestHandleNylasWebhook_AGrantNotificationAsksForTheMailboxToBeReconnected(t *testing.T) {
	log := logger.NewNoopLogger()
	cfg := &config.Configuration{Secrets: config.SecretsConfig{EncryptionKey: "webhook-test-key"}}
	cfg.Email.Nylas.WebhookSecret = "secret"
	enc, err := security.NewEncryptionService(cfg, log)
	require.NoError(t, err)

	conns := testutil.NewInMemoryConnectionStore()
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_a"), "env_a")
	require.NoError(t, conns.Create(ctx, &connection.Connection{
		ID: "conn_1", ProviderType: types.SecretProviderNylas, EnvironmentID: "env_a",
		Metadata:  map[string]interface{}{"grant_hash": enc.Hash("grant-1"), types.MailboxMetaSenderStatus: string(types.MailboxStatusConnected)},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}))

	db := testutil.NewMockPostgresClient(log)
	svc := NewEmailThreadService(ServiceParams{
		Logger:            log,
		Config:            cfg,
		DB:                db,
		EncryptionService: enc,
		ConnectionRepo:    conns,
	})
	status := func() string {
		c, err := conns.Get(ctx, "conn_1")
		require.NoError(t, err)

		return utils.MapString(c.Metadata, types.MailboxMetaSenderStatus)
	}

	body := `{"type":"grant.expired","data":{"object":{"grant_id":"grant-1"}}}`
	err = svc.HandleNylasWebhook(ctx, []byte(body), signedNylasHeader(body, "forged"))
	require.True(t, ierr.IsPermissionDenied(err), "got %v", err)
	require.Equal(t, "connected", status(), "an unsigned notification changes nothing")

	other := `{"type":"thread.replied","data":{"object":{"grant_id":"grant-1"}}}`
	require.NoError(t, svc.HandleNylasWebhook(ctx, []byte(other), signedNylasHeader(other, "secret")))
	require.Equal(t, "connected", status(), "other notification types are ignored")

	require.NoError(t, svc.HandleNylasWebhook(ctx, []byte(body), signedNylasHeader(body, "secret")))
	require.Equal(t, string(types.MailboxStatusReauthRequired), status())
}

// uncertainReply is a console reply that failed after Nylas may have sent it, queued at queuedAt.
func uncertainReply(queuedAt time.Time, text string) *emaillog.EmailLog {
	return &emaillog.EmailLog{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG), TemplateKey: types.EmailTemplateDunningReply,
		Direction: types.EmailDirectionOutbound, DeliveryStatus: types.EmailDeliveryStatusFailed,
		StatusReason: lo.ToPtr(replyMayHaveSentReason + ": timeout"), ToAddresses: []string{"ap@acme.test"},
		BodyText: lo.ToPtr(text), BaseModel: types.BaseModel{Status: types.StatusPublished, CreatedAt: queuedAt},
	}
}

// mailboxCopy is a message filed in the mailbox's Sent folder, sent at sentAt and recorded a second later; replyID is
// the console reply header it carries, if any.
func mailboxCopy(providerID string, sentAt time.Time, text, replyID string) *emaillog.EmailLog {
	m := sentMessage(providerID, types.EmailDirectionOutbound, sentAt)
	m.ToAddresses, m.BodyText, m.CreatedAt = []string{"ap@acme.test"}, lo.ToPtr(text), sentAt.Add(time.Second)

	m.Metadata = types.Metadata{}
	if replyID != "" {
		m.Metadata[emaillog.MetaConsoleReplyID] = replyID
	}

	return m
}

func TestConsoleReplyCopiesPairsAHeaderlessCopyOnlyWhenUnambiguous(t *testing.T) {
	noon := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	const text = "Thanks, noted."

	t.Run("one reply, one copy", func(t *testing.T) {
		r := uncertainReply(noon, text)
		c := mailboxCopy("msg-copy", noon.Add(5*time.Second), text, "")
		copies, ambiguous := consoleReplyCopies([]*emaillog.EmailLog{r}, []*emaillog.EmailLog{r, c}, "ar@flex.test")
		require.Equal(t, c, copies[r.ID])
		require.Empty(t, ambiguous)
	})

	t.Run("one copy, two replies with its text", func(t *testing.T) {
		a, b := uncertainReply(noon, text), uncertainReply(noon.Add(time.Second), text)
		c := mailboxCopy("msg-copy", noon.Add(5*time.Second), text, "")
		copies, ambiguous := consoleReplyCopies([]*emaillog.EmailLog{a, b}, []*emaillog.EmailLog{a, b, c}, "ar@flex.test")
		require.Empty(t, copies, "the copy settles neither reply")
		require.ElementsMatch(t, []string{a.ID, b.ID}, ambiguous[c.ID])
	})

	t.Run("one reply, two copies with its text", func(t *testing.T) {
		r := uncertainReply(noon, text)
		c1 := mailboxCopy("msg-copy-1", noon.Add(5*time.Second), text, "")
		c2 := mailboxCopy("msg-copy-2", noon.Add(time.Minute), text, "")
		copies, ambiguous := consoleReplyCopies([]*emaillog.EmailLog{r}, []*emaillog.EmailLog{r, c1, c2}, "ar@flex.test")
		require.Empty(t, copies, "an independent answer may share the reply's text")
		require.Equal(t, map[string][]string{c1.ID: {r.ID}, c2.ID: {r.ID}}, ambiguous)
	})

	t.Run("copy sent after the reply's window", func(t *testing.T) {
		r := uncertainReply(noon, text)
		c := mailboxCopy("msg-answer", noon.Add(consoleReplyWindow+time.Second), text, "")
		copies, ambiguous := consoleReplyCopies([]*emaillog.EmailLog{r}, []*emaillog.EmailLog{r, c}, "ar@flex.test")
		require.Empty(t, copies, "the mailbox answer is the merchant's own")
		require.Empty(t, ambiguous)
	})

	t.Run("copy sent before the reply was queued", func(t *testing.T) {
		r := uncertainReply(noon, text)
		c := mailboxCopy("msg-answer", noon.Add(-copyClockSkew-time.Second), text, "")
		c.CreatedAt = noon.Add(time.Second) // recorded late
		copies, ambiguous := consoleReplyCopies([]*emaillog.EmailLog{r}, []*emaillog.EmailLog{r, c}, "ar@flex.test")
		require.Empty(t, copies)
		require.Empty(t, ambiguous)
	})

	t.Run("copy once ambiguous, left matching one reply", func(t *testing.T) {
		r, other := uncertainReply(noon, text), uncertainReply(noon.Add(time.Second), text)
		other.DeliveryStatus, other.StatusReason = types.EmailDeliveryStatusSent, nil
		c := mailboxCopy("msg-copy", noon.Add(5*time.Second), text, "")
		c.Metadata[emaillog.MetaAmbiguousReplyCopy] = r.ID + "," + other.ID
		copies, ambiguous := consoleReplyCopies([]*emaillog.EmailLog{r}, []*emaillog.EmailLog{r, other, c}, "ar@flex.test")
		require.Empty(t, copies, "the other reply settling by its own copy does not make this one the reply's")
		require.ElementsMatch(t, []string{r.ID, other.ID}, ambiguous[c.ID])
	})

	t.Run("copy once ambiguous, the other reply rejected", func(t *testing.T) {
		r, other := uncertainReply(noon, text), uncertainReply(noon.Add(time.Second), text)
		other.StatusReason = lo.ToPtr("rejected")
		c := mailboxCopy("msg-copy", noon.Add(5*time.Second), text, "")
		c.Metadata[emaillog.MetaAmbiguousReplyCopy] = r.ID + "," + other.ID
		copies, ambiguous := consoleReplyCopies([]*emaillog.EmailLog{r}, []*emaillog.EmailLog{r, other, c}, "ar@flex.test")
		require.Equal(t, c, copies[r.ID], "a rejected reply sent nothing, so the copy is the one left's")
		require.Empty(t, ambiguous)
	})

	t.Run("copy once one of a reply's several copies", func(t *testing.T) {
		r := uncertainReply(noon, text)
		c := mailboxCopy("msg-copy", noon.Add(5*time.Second), text, "")
		c.Metadata[emaillog.MetaAmbiguousReplyCopy] = r.ID
		copies, ambiguous := consoleReplyCopies([]*emaillog.EmailLog{r}, []*emaillog.EmailLog{r, c}, "ar@flex.test")
		require.Empty(t, copies, "an independent answer may share the reply's text")
		require.Equal(t, []string{r.ID}, ambiguous[c.ID])
	})

	t.Run("header copy among replies with the same text", func(t *testing.T) {
		a, b := uncertainReply(noon, text), uncertainReply(noon.Add(time.Second), text)
		c := mailboxCopy("msg-copy", noon.Add(5*time.Second), text, b.ID)
		copies, ambiguous := consoleReplyCopies([]*emaillog.EmailLog{a, b}, []*emaillog.EmailLog{a, b, c}, "ar@flex.test")
		require.Equal(t, map[string]*emaillog.EmailLog{b.ID: c}, copies, "the header names its reply")
		require.Empty(t, ambiguous)
	})

	t.Run("header copy claimed leaves the headerless one to the other reply", func(t *testing.T) {
		a, b := uncertainReply(noon, text), uncertainReply(noon.Add(time.Second), text)
		withHeader := mailboxCopy("msg-copy-a", noon.Add(5*time.Second), text, a.ID)
		headerless := mailboxCopy("msg-copy-b", noon.Add(6*time.Second), text, "")
		logs := []*emaillog.EmailLog{a, b, withHeader, headerless}
		copies, ambiguous := consoleReplyCopies([]*emaillog.EmailLog{a, b}, logs, "ar@flex.test")
		require.Equal(t, map[string]*emaillog.EmailLog{a.ID: withHeader, b.ID: headerless}, copies)
		require.Empty(t, ambiguous)
	})
}

// A customer's Reply-To is kept on their message, and the console's answer goes there; without one it goes to From.
func TestConsoleReplyGoesToTheCustomersReplyTo(t *testing.T) {
	match := &grantThreadMatch{ThreadID: "thr_1", EntityType: types.SystemEntityTypeInvoice, EntityID: "inv_1", ConnectionID: "conn_1"}
	from := []nylas.Address{{Email: "Notifications@Acme.test", Name: "Acme"}}

	withReplyTo := newMessageLog(match, "cust_1", &nylas.Message{ID: "m1", From: from,
		ReplyTo: []nylas.Address{{Email: " AP@Acme.test "}}})
	require.Equal(t, "notifications@acme.test", withReplyTo.FromAddress)
	require.Equal(t, "ap@acme.test", replyRecipient(withReplyTo))

	without := newMessageLog(match, "cust_1", &nylas.Message{ID: "m2", From: from})
	require.Equal(t, "notifications@acme.test", replyRecipient(without))
}

// The idempotency key's limit is 128 characters, whatever their encoding.
func TestReplyIdempotencyKeyLimitCountsCharacters(t *testing.T) {
	req := &dto.SendEmailThreadReplyRequest{BodyText: "We will pay on Friday."}

	_, _, err := validateThreadReply("thr_1", strings.Repeat("é", 128), req)
	require.NoError(t, err, "128 two-byte characters are within the limit")

	_, _, err = validateThreadReply("thr_1", strings.Repeat("é", 129), req)
	require.True(t, ierr.IsValidation(err), "129 characters are over it: %v", err)
}

// stalledDB never hands out a connection, as a writer pool exhausted by other work. It records the ctx each
// transaction waited with and fails as that ctx's deadline would.
type stalledDB struct {
	postgres.IClient
	waits *[]stalledWait
}

type stalledWait struct {
	err         error
	deadline    time.Time
	hasDeadline bool
}

func (d stalledDB) WithTx(ctx context.Context, _ func(context.Context) error) error {
	deadline, ok := ctx.Deadline()
	*d.waits = append(*d.waits, stalledWait{err: ctx.Err(), deadline: deadline, hasDeadline: ok})

	return context.DeadlineExceeded
}

// Recording a reply's outcome outlives the request, but not an exhausted writer pool: it gives up after its own
// deadline, so the reply slot it holds is freed for the next reply.
func TestReplyOutcomeRecordingGivesUpOnAnExhaustedPool(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel() // the client went away while the reply was sending

	log := &emaillog.EmailLog{ID: "elog_1", FromAddress: "ar@flex.test", AnsweredEmailLogID: lo.ToPtr("elog_0")}
	for name, record := range map[string]func(*emailThreadService){
		"sent":   func(svc *emailThreadService) { _, _ = svc.recordSentReply(cancelled, log, "thr_1", "msg-1") },
		"failed": func(svc *emailThreadService) { svc.abandonThreadReply(cancelled, log, "thr_1", true, context.Canceled) },
	} {
		var waits []stalledWait
		svc := &emailThreadService{ServiceParams{DB: stalledDB{waits: &waits}, Logger: logger.NewNoopLogger()}}

		record(svc)

		require.NotEmpty(t, waits, "%s: the outcome was not recorded", name)
		for _, wait := range waits {
			require.NoError(t, wait.err, "%s: the recording was cancelled with the request", name)
			require.True(t, wait.hasDeadline, "%s: the recording waits on the pool without a deadline", name)
			require.LessOrEqual(t, time.Until(wait.deadline), replyRecordWait, "%s: the recording waits past its deadline", name)
		}
	}
}

// replyFixture is the mailbox fixture with customer emails turned on, and the thread service over it.
func replyFixture(t *testing.T) (*mailboxFixture, *emailThreadService, context.Context) {
	t.Helper()

	f, ctx := newMailboxFixture(t)
	f.svc.Config.Email.Enabled = true
	f.svc.Config.Email.Provider = string(types.EmailProviderLocal)
	require.NoError(t, f.svc.SettingsRepo.Create(ctx, &settings.Setting{
		ID:            types.GenerateUUIDWithPrefix("setting"),
		Key:           types.SettingKeyEmailNotificationConfig,
		Value:         map[string]interface{}{"enabled": true},
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}))

	return f, &emailThreadService{ServiceParams: f.svc.ServiceParams}, ctx
}

// A console reply is fenced like a reminder: it goes out through a live mailbox, and is refused without reaching
// Nylas once the mailbox was removed.
func TestReplyToThread_IsNotSentFromARemovedMailbox(t *testing.T) {
	f, svc, ctx := replyFixture(t)
	client, calls := nylasServer(t, `{"data":{"id":"msg-1","thread_id":"pthread-1"}}`)
	conn := f.connect(ctx, t, "conn_ar", "grant")
	email := emailtypes.OutboundEmail{IdempotencyKey: "reply:1", From: "ar@flex.test", To: []string{"ap@acme.test"}, Text: "Thanks"}

	_, reached, err := svc.sendThreadReply(ctx, client, conn.ID, "grant", email, "msg-0")
	require.NoError(t, err)
	require.True(t, reached)
	require.Equal(t, 1, *calls)

	conn.Status = types.StatusArchived
	require.NoError(t, f.conns.Delete(ctx, conn))
	_, reached, err = svc.sendThreadReply(ctx, client, conn.ID, "grant", email, "msg-0")
	require.True(t, ierr.IsInvalidOperation(err), "refused: %v", err)
	require.False(t, reached, "known to have sent nothing")
	require.Equal(t, 1, *calls, "nothing reaches Nylas from a removed mailbox")
}

// A console reply is sent only from a mailbox of the invoice's billing entity, the scope a reminder picks its mailbox
// in: a thread mailbox owned by another entity is refused before anything is sent.
func TestReplyToThread_MailboxMustBelongToTheInvoicesBillingEntity(t *testing.T) {
	f, svc, ctx := replyFixture(t)
	require.NoError(t, f.svc.SettingsRepo.Create(ctx, &settings.Setting{
		ID:            types.GenerateUUIDWithPrefix("setting"),
		Key:           types.SettingKeyBillingEntityConfig,
		Value:         map[string]interface{}{"mode": string(types.BillingEntityModeEnabled)},
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}))
	require.NoError(t, f.svc.InvoiceRepo.Create(ctx, &invoice.Invoice{
		ID:              "inv_be",
		BillingEntityID: lo.ToPtr("be_1"),
		BaseModel:       types.GetDefaultBaseModel(ctx),
	}))

	grant, err := f.svc.EncryptionService.Encrypt("grant")
	require.NoError(t, err)

	scoped, err := NewBillingEntityService(f.svc.ServiceParams).ScopeToInvoice(ctx, "inv_be")
	require.NoError(t, err)

	for owner, allowed := range map[string]bool{"be_1": true, "be_2": false} {
		conn := &connection.Connection{
			ID:                  "conn_" + owner,
			Name:                "AR mailbox",
			ProviderType:        types.SecretProviderNylas,
			EnvironmentID:       types.GetEnvironmentID(ctx),
			BillingEntityID:     lo.ToPtr(owner),
			EncryptedSecretData: types.ConnectionMetadata{Nylas: &types.NylasConnectionMetadata{GrantID: grant}},
			Metadata:            map[string]interface{}{types.MailboxMetaSenderStatus: string(types.MailboxStatusConnected)},
			BaseModel:           types.GetDefaultBaseModel(ctx),
		}
		require.NoError(t, f.conns.Create(ctx, conn))

		got, grantID, err := svc.replyMailbox(scoped, conn.ID)
		if allowed {
			require.NoError(t, err)
			require.Equal(t, conn.ID, got.ID)
			require.Equal(t, "grant", grantID)

			continue
		}

		require.True(t, ierr.IsInvalidOperation(err), "another entity's mailbox is refused: %v", err)
		require.ErrorContains(t, err, "thread mailbox is unavailable")
	}

	_, _, err = svc.replyMailbox(scoped, "")
	require.True(t, ierr.IsNotFound(err), "a thread without a mailbox is refused: %v", err)
}

// Console replies hold a writer connection while they send, so only a few send at once; one beyond that waits for a
// slot and, if none frees up, is refused before its log exists, so the same key can be sent again.
func TestReplyToThread_SendsAreBoundedPerProcess(t *testing.T) {
	_, svc, ctx := replyFixture(t)
	for range cap(replySendSlots) {
		replySendSlots <- struct{}{} // every slot is taken by a reply already sending

		t.Cleanup(func() { <-replySendSlots })
	}

	// The request gives up waiting for a slot, as it would once replySendWait passed.
	waiting, cancel := context.WithCancel(ctx)
	cancel()

	_, err := svc.ReplyToThread(waiting, "inv_1", "thr_1", "key-1", &dto.SendEmailThreadReplyRequest{BodyText: "We will look into it."})
	require.True(t, ierr.IsServiceUnavailable(err), "refused for a retry: %v", err)

	sum := sha256.Sum256([]byte("key-1"))
	replayed, err := svc.replayThreadReply(ctx, "inv_1", "reply:thr_1:"+hex.EncodeToString(sum[:16]))
	require.NoError(t, err, "no log is left, so the same key can be sent again")
	require.Nil(t, replayed)

	<-replySendSlots // one reply finishes

	release, err := acquireReplySendSlot(ctx)
	require.NoError(t, err, "a freed slot is taken")
	release()

	replySendSlots <- struct{}{} // so cleanup frees exactly the slots this test took
}

// A reply Nylas may have accepted is failed with a reason that says so: a retry with the same key says to check the
// conversation. A rejection or rate limit sent nothing, and its retry is told to send a new reply.
func TestReplyToThread_ReplyThatMayHaveGoneOutIsNotOfferedAgain(t *testing.T) {
	f, svc, ctx := replyFixture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(srv.Close)

	conn := f.connect(ctx, t, "conn_ar", "grant")

	_, reached, sendErr := svc.sendThreadReply(ctx, testNylasClient(t, srv.URL), conn.ID, "grant", emailtypes.OutboundEmail{IdempotencyKey: "reply:1"}, "")
	require.True(t, reached)
	require.True(t, replySendUncertain(sendErr), "a 5xx may have been sent: %v", sendErr)

	key := "reply:thr_1:abc"
	log := &emaillog.EmailLog{
		ID:             "elog_reply",
		EnvironmentID:  types.GetEnvironmentID(ctx),
		EntityType:     types.SystemEntityTypeInvoice,
		EntityID:       "inv_1",
		TemplateKey:    types.EmailTemplateDunningReply,
		Provider:       types.EmailProviderNylas,
		DeliveryStatus: types.EmailDeliveryStatusQueued,
		IdempotencyKey: &key,
		EmailThreadID:  lo.ToPtr("thr_1"),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	log = failReplyMaybeSent(log, sendErr.Error())
	require.NoError(t, f.logs.Create(ctx, log)) // as abandonThreadReply leaves it (TestEchoOfAPossiblySentConsoleReplyRecordsTheAnswer)

	// A concurrent request with the same key, refused at the log's unique key, is answered as a retry.
	dup := *log
	dup.ID = "elog_reply_dup"
	_, err := svc.reserveThreadReply(ctx, "inv_1", &dup)
	require.ErrorContains(t, err, "reply already attempted")

	_, err = svc.replayThreadReply(ctx, "inv_other", key)
	require.True(t, ierr.IsNotFound(err), "not shown under another invoice: %v", err)
	_, err = svc.replayThreadReply(ctx, "inv_1", key)
	require.ErrorContains(t, err, "reply already attempted")
	require.Contains(t, errors.FlattenHints(err), "may already have been sent")

	rejectedKey := "reply:thr_1:def"
	rejected := emaillog.NewEmailLogBuilder(log).WithDeliveryStatus(types.EmailDeliveryStatusFailed).WithStatusReason("rejected").Build()
	rejected.ID, rejected.IdempotencyKey = "elog_reply_rejected", &rejectedKey
	require.NoError(t, f.logs.Create(ctx, rejected))
	_, err = svc.replayThreadReply(ctx, "inv_1", rejectedKey)
	require.ErrorContains(t, err, "reply already attempted")
	require.Contains(t, errors.FlattenHints(err), "did not go through", "a definite failure is not reported as maybe sent")

	require.False(t, replySendUncertain(ierr.NewError("rejected").Mark(ierr.ErrValidation)), "a 4xx sent nothing")
}

// Invoice email keys are chosen by clients and share one key space with console replies: an invoice email under a
// reply's key is not replayed as the reply.
func TestReplyToThread_InvoiceEmailUnderAReplyKeyIsNotReplayed(t *testing.T) {
	f, svc, ctx := replyFixture(t)
	key := "reply:thr_1:taken"
	require.NoError(t, f.logs.Create(ctx, &emaillog.EmailLog{
		ID:             "elog_invoice",
		EnvironmentID:  types.GetEnvironmentID(ctx),
		EntityType:     types.SystemEntityTypeInvoice,
		EntityID:       "inv_1",
		TemplateKey:    types.EmailTemplateInvoiceFinalized,
		Provider:       types.EmailProviderResend,
		DeliveryStatus: types.EmailDeliveryStatusSent,
		SentAt:         lo.ToPtr(time.Now()), // as complete as a sent reply's log
		IdempotencyKey: &key,
		Metadata:       types.Metadata{},
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}))

	_, err := svc.replayThreadReply(ctx, "inv_1", key)
	require.True(t, ierr.IsVersionConflict(err), "an invoice email is not replayed as a reply: %v", err)
}
