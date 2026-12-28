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

// thread creates a live thread of the fixture's mailbox about invoiceID.
func (f *emailThreadFixture) thread(ctx context.Context, t *testing.T, invoiceID, providerThreadID string) *emailthread.EmailThread {
	t.Helper()
	at := time.Now().UTC().Truncate(time.Microsecond)
	thr := &emailthread.EmailThread{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_THREAD), EntityType: types.SystemEntityTypeInvoice, EntityID: invoiceID,
		ConnectionID: lo.ToPtr(f.connID), Provider: types.EmailProviderNylas, ProviderThreadID: providerThreadID,
		Subject: lo.ToPtr("Invoice INV-1"), ThreadStatus: types.EmailThreadStatusOpen, LastMessageAt: &at,
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	require.NoError(t, f.repo.Create(ctx, thr))
	return thr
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

func logIDs(logs []*emaillog.EmailLog) []string {
	return lo.Map(logs, func(e *emaillog.EmailLog, _ int) string { return e.ID })
}

func noLimit() *types.QueryFilter { return types.NewNoLimitQueryFilter() }

// A connection's provider thread has one live thread; reads and writes by id see only the tenant and environment in
// ctx, and Update saves and clears the conversation fields.
func TestEmailThreadCreateGetUpdate(t *testing.T) {
	f := newEmailThreadFixture(t)
	thr := f.thread(f.ctx, t, "inv_thread", "pthread-crud")
	dup := *thr
	dup.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_THREAD)
	require.True(t, ierr.IsAlreadyExists(f.repo.Create(f.ctx, &dup)), "one live thread per provider thread")

	_, err := f.repo.Get(f.other, thr.ID)
	require.True(t, ierr.IsNotFound(err))
	_, err = f.repo.Get(f.ctx, "thread_missing")
	require.True(t, ierr.IsNotFound(err))
	require.True(t, ierr.IsNotFound(f.repo.Update(f.other, thr)))

	exchange := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	thr.ThreadStatus, thr.AwaitingReply, thr.LastExchangeAt, thr.Subject = types.EmailThreadStatusClosed, true, &exchange, nil
	require.NoError(t, f.repo.Update(f.ctx, thr))
	got, err := f.repo.Get(f.ctx, thr.ID)
	require.NoError(t, err)
	require.Equal(t, types.EmailThreadStatusClosed, got.ThreadStatus)
	require.True(t, got.AwaitingReply)
	require.True(t, exchange.Equal(lo.FromPtr(got.LastExchangeAt)))
	require.Nil(t, got.Subject, "a nil subject is cleared")

	got.LastExchangeAt, got.Status = nil, types.StatusArchived
	require.NoError(t, f.repo.Update(f.ctx, got))
	locked, err := f.repo.GetForUpdate(f.ctx, thr.ID)
	require.NoError(t, err, "an archived thread is still read by id")
	require.Nil(t, locked.LastExchangeAt)
	require.NoError(t, f.repo.Create(f.ctx, &dup), "an archived thread frees its provider thread")
	_, err = f.repo.GetForUpdate(f.other, thr.ID)
	require.True(t, ierr.IsNotFound(err))

	got.Status = types.StatusPublished
	require.True(t, ierr.IsAlreadyExists(f.repo.Update(f.ctx, got)), "restoring it while another live thread holds the provider thread")
	sameID := dup
	sameID.ProviderThreadID = "pthread-other"
	require.True(t, ierr.IsAlreadyExists(f.repo.Create(f.ctx, &sameID)), "a second thread with the same id")
}

// List and Count select by entity, connection, provider thread and thread status, published only, within the tenant
// and environment in ctx unless the filter reads across tenants.
func TestEmailThreadListFilters(t *testing.T) {
	f := newEmailThreadFixture(t)
	open := f.thread(f.ctx, t, "inv_thread", "pthread-a")
	closed := f.thread(f.ctx, t, "inv_thread", "pthread-b")
	closed.ThreadStatus = types.EmailThreadStatusClosed
	require.NoError(t, f.repo.Update(f.ctx, closed))
	f.thread(f.ctx, t, "inv_other", "pthread-c")
	archived := f.thread(f.ctx, t, "inv_thread", "pthread-d")
	archived.Status = types.StatusArchived
	require.NoError(t, f.repo.Update(f.ctx, archived))

	ids := func(ctx context.Context, filter *types.EmailThreadFilter) []string {
		list, err := f.repo.List(ctx, filter)
		require.NoError(t, err)
		n, err := f.repo.Count(ctx, filter)
		require.NoError(t, err)
		require.Len(t, list, n)
		return lo.Map(list, func(t *emailthread.EmailThread, _ int) string { return t.ID })
	}
	byInvoice := &types.EmailThreadFilter{QueryFilter: noLimit(), EntityType: types.SystemEntityTypeInvoice, EntityIDs: []string{"inv_thread"}}
	require.ElementsMatch(t, []string{open.ID, closed.ID}, ids(f.ctx, byInvoice))
	byInvoice.ThreadStatuses = []types.EmailThreadStatus{types.EmailThreadStatusOpen}
	require.Equal(t, []string{open.ID}, ids(f.ctx, byInvoice))

	byProvider := &types.EmailThreadFilter{QueryFilter: noLimit(), ConnectionIDs: []string{f.connID}, Provider: types.EmailProviderNylas,
		ProviderThreadIDs: []string{"pthread-b"}}
	require.Equal(t, []string{closed.ID}, ids(f.ctx, byProvider))
	require.Empty(t, ids(f.other, byProvider), "another environment sees nothing")
	byProvider.AcrossTenants = true
	require.Equal(t, []string{closed.ID}, ids(types.SetTenantID(context.Background(), "tenant_other"), byProvider))
}

// Update saves every mutable field as given, so the sender move, retry wait and pending provider thread can be set
// and cleared, and leaves what was fixed at creation (template, trigger, sender, direction, mailbox) as created; it sees only the tenant and environment.
func TestEmailLogUpdateSavesAndClears(t *testing.T) {
	f := newEmailThreadFixture(t)
	thr := f.thread(f.ctx, t, "inv_thread", "pthread-update")
	e := message(f.ctx, thr.ID, "msg-update", types.EmailDirectionInbound, time.Now())
	e.ConnectionID = lo.ToPtr(f.connID)
	require.NoError(t, f.logs.Create(f.ctx, e))

	next := *e
	wait := time.Now().UTC().Truncate(time.Microsecond).Add(time.Minute)
	next.NextAttemptAt, next.PendingProviderThreadID, next.PendingProviderThreadCursor = &wait, lo.ToPtr("pt-1"), lo.ToPtr("cursor-1")
	next.Direction, next.TemplateKey, next.Trigger = types.EmailDirectionOutbound, types.EmailTemplateMailboxMessage, types.EmailTriggerExternal
	next.FromAddress, next.ReplyTo, next.Provider = "other@example.com", "other@example.com", types.EmailProviderResend
	next.ConnectionID, next.BodyText = nil, lo.ToPtr("as the thread shows it")
	require.True(t, ierr.IsNotFound(f.logs.Update(f.other, &next)))
	require.NoError(t, f.logs.Update(f.ctx, &next))
	got, err := f.logs.Get(f.ctx, e.ID)
	require.NoError(t, err)
	require.True(t, wait.Equal(lo.FromPtr(got.NextAttemptAt)))
	require.Equal(t, "pt-1", lo.FromPtr(got.PendingProviderThreadID))
	require.Equal(t, "cursor-1", lo.FromPtr(got.PendingProviderThreadCursor))
	require.Equal(t, types.EmailTemplateCustomerReply, got.TemplateKey, "template_key is immutable")
	require.Equal(t, types.EmailTriggerInbound, got.Trigger, "trigger is immutable")
	require.Equal(t, types.EmailDirectionInbound, got.Direction, "direction is immutable")
	require.Equal(t, e.FromAddress, got.FromAddress, "the sender is immutable")
	require.Equal(t, e.ReplyTo, got.ReplyTo)
	require.Equal(t, e.Provider, got.Provider)
	require.Equal(t, f.connID, lo.FromPtr(got.ConnectionID), "the mailbox is immutable")
	require.Equal(t, "as the thread shows it", lo.FromPtr(got.BodyText), "the thread's text is filled in once placed")

	got.NextAttemptAt, got.PendingProviderThreadID, got.PendingProviderThreadCursor = nil, nil, nil
	got.ProviderMessageID, got.Status = nil, types.StatusArchived
	require.NoError(t, f.logs.Update(f.ctx, got))
	got, err = f.logs.Get(f.ctx, e.ID)
	require.NoError(t, err, "an archived email is still read by id")
	require.Nil(t, got.NextAttemptAt)
	require.Nil(t, got.PendingProviderThreadID)
	require.Nil(t, got.PendingProviderThreadCursor)
	require.Nil(t, got.ProviderMessageID)
	require.Equal(t, types.StatusArchived, got.Status)
	require.NoError(t, f.logs.Create(f.ctx, message(f.ctx, thr.ID, "msg-update", types.EmailDirectionInbound, time.Now())),
		"a cleared provider message id is free again")
}

// A provider message is stored once whatever its direction: the per-provider unique index refuses a second copy.
func TestEmailLogCreateRefusesAStoredProviderMessage(t *testing.T) {
	f := newEmailThreadFixture(t)
	thr := f.thread(f.ctx, t, "inv_thread", "pthread-dedupe")
	require.NoError(t, f.logs.Create(f.ctx, message(f.ctx, thr.ID, "msg-dedupe", types.EmailDirectionInbound, time.Now())))
	err := f.logs.Create(f.ctx, message(f.ctx, thr.ID, "msg-dedupe", types.EmailDirectionOutbound, time.Now()))
	require.True(t, ierr.IsAlreadyExists(err), "got %v", err)
}

// The conversation filters read a thread's messages in both directions and any status, pending provider threads,
// metadata flags (a missing key is not true) and, with the cross-tenant flag, every tenant.
func TestEmailLogConversationFilters(t *testing.T) {
	f := newEmailThreadFixture(t)
	thr := f.thread(f.ctx, t, "inv_thread", "pthread-filters")
	in := message(f.ctx, thr.ID, "msg-f-in", types.EmailDirectionInbound, time.Now())
	out := message(f.ctx, thr.ID, "msg-f-out", types.EmailDirectionOutbound, time.Now())
	out.Metadata = types.Metadata{"flag": "true"}
	archived := message(f.ctx, thr.ID, "msg-f-archived", types.EmailDirectionOutbound, time.Now())
	archived.Status = types.StatusArchived
	queued := message(f.ctx, thr.ID, "", types.EmailDirectionOutbound, time.Now())
	queued.ProviderMessageID, queued.SentAt, queued.TemplateKey = nil, nil, types.EmailTemplateDunningReply
	queued.DeliveryStatus, queued.ConnectionID, queued.PendingProviderThreadID = types.EmailDeliveryStatusQueued, lo.ToPtr(f.connID), lo.ToPtr("pt-f")
	for _, e := range []*emaillog.EmailLog{in, out, archived, queued} {
		require.NoError(t, f.logs.Create(f.ctx, e))
	}

	ids := func(ctx context.Context, filter *types.EmailLogFilter) []string {
		list, err := f.logs.List(ctx, filter)
		require.NoError(t, err)
		n, err := f.logs.Count(ctx, filter)
		require.NoError(t, err)
		require.Len(t, list, n)
		return logIDs(list)
	}
	thread := func() *types.EmailLogFilter {
		return &types.EmailLogFilter{QueryFilter: noLimit(), EmailThreadIDs: []string{thr.ID}, AllDirections: true}
	}
	require.ElementsMatch(t, []string{in.ID, out.ID, queued.ID}, ids(f.ctx, thread()))
	sent := thread()
	sent.SentOnly = true
	require.ElementsMatch(t, []string{in.ID, out.ID}, ids(f.ctx, sent))
	all := thread()
	all.AnyStatus, all.ProviderMessageIDs, all.Provider = true, []string{"msg-f-archived", "msg-f-in"}, types.EmailProviderNylas
	require.ElementsMatch(t, []string{in.ID, archived.ID}, ids(f.ctx, all))
	flagged, unflagged := thread(), thread()
	flagged.MetadataTrue, unflagged.MetadataNotTrue = []string{"flag"}, []string{"flag"}
	require.Equal(t, []string{out.ID}, ids(f.ctx, flagged))
	require.ElementsMatch(t, []string{in.ID, queued.ID}, ids(f.ctx, unflagged))
	replies := thread()
	replies.TemplateKeys, replies.ConnectionIDs = []types.EmailTemplateKey{types.EmailTemplateDunningReply}, []string{f.connID}
	replies.DeliveryStatuses = []types.EmailDeliveryStatus{types.EmailDeliveryStatusQueued}
	require.Equal(t, []string{queued.ID}, ids(f.ctx, replies))

	pending := &types.EmailLogFilter{QueryFilter: noLimit(), HasPendingProviderThread: true, PendingProviderThreadIDs: []string{"pt-f"}}
	require.Empty(t, ids(f.other, pending), "another environment sees nothing")
	pending.AcrossTenants = true
	require.Equal(t, []string{queued.ID}, ids(types.SetTenantID(context.Background(), "tenant_other"), pending))
}

// The dispatcher's queue leaves out console replies, inbound rows and emails waiting out a retry, until the wait
// ends or the email is a day old; manual sends come first.
func TestEmailLogListQueuedHonoursTheRetryWait(t *testing.T) {
	f := newEmailThreadFixture(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	queue := func(key types.EmailTemplateKey, wait *time.Time, created time.Time) string {
		e := message(f.ctx, "", "", types.EmailDirectionOutbound, now)
		e.EmailThreadID, e.ProviderMessageID, e.SentAt, e.TemplateKey, e.Trigger = nil, nil, nil, key, types.EmailTriggerAuto
		e.EntityID, e.DeliveryStatus, e.NextAttemptAt, e.CreatedAt = types.GenerateUUID(), types.EmailDeliveryStatusQueued, wait, created
		require.NoError(t, f.logs.Create(f.ctx, e))
		return e.ID
	}
	ready := queue(types.EmailTemplateInvoicePaymentReminder, nil, now.Add(-time.Hour))
	waitOver := queue(types.EmailTemplateInvoicePaymentReminder, lo.ToPtr(now.Add(-time.Minute)), now.Add(-2*time.Hour))
	queue(types.EmailTemplateInvoicePaymentReminder, lo.ToPtr(now.Add(time.Hour)), now.Add(-3*time.Hour))
	dayOld := queue(types.EmailTemplateInvoicePaymentReminder, lo.ToPtr(now.Add(time.Hour)), now.Add(-25*time.Hour))
	queue(types.EmailTemplateDunningReply, nil, now.Add(-4*time.Hour))

	queued, err := f.logs.ListQueued(f.ctx, 10)
	require.NoError(t, err)
	require.Equal(t, []string{dayOld, waitOver, ready}, logIDs(queued))
}

// The email log reads that serve the API, the dispatcher and idempotent replays see one direction: sent emails
// unless the API asks for received ones.
func TestEmailLogReadsKeepInboundRowsOut(t *testing.T) {
	f := newEmailThreadFixture(t)
	threadID := f.thread(f.ctx, t, "inv_thread", "pthread-dir").ID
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
