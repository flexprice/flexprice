package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/email"
	"github.com/flexprice/flexprice/internal/email/emailtypes"
	"github.com/flexprice/flexprice/internal/email/render"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/nylas"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// threadCreateFails is a thread store that cannot record a new thread.
type threadCreateFails struct {
	*testutil.InMemoryEmailThreadStore
}

func (threadCreateFails) Create(context.Context, *emailthread.EmailThread) error {
	return errors.New("thread too long for its column")
}

// mailboxFixture is an invoice email queued for the connected mailbox conn_gone, which is not stored until a test
// connects it. Its invoice inv_1 is still owed.
type mailboxFixture struct {
	logs    *testutil.InMemoryEmailLogStore
	conns   *testutil.InMemoryConnectionStore
	threads *testutil.InMemoryEmailThreadStore
	svc     *emailNotificationService
	email   *emaillog.EmailLog
}

func newMailboxFixture(t *testing.T) (*mailboxFixture, context.Context) {
	t.Helper()

	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_mbx"), "env_mbx")
	log := logger.NewNoopLogger()
	cfg := &config.Configuration{Secrets: config.SecretsConfig{EncryptionKey: "mailbox-test-key"}}
	cfg.Email.Nylas.APIKey = "key"
	cfg.Email.Nylas.WebhookSecret = "secret"
	enc, err := security.NewEncryptionService(cfg, log)
	require.NoError(t, err)

	logs := testutil.NewInMemoryEmailLogStore()
	f := &mailboxFixture{
		logs:    logs,
		conns:   testutil.NewInMemoryConnectionStore(),
		threads: testutil.NewInMemoryEmailThreadStore(logs),
	}
	invoices := testutil.NewInMemoryInvoiceStore()
	require.NoError(t, invoices.Create(ctx, &invoice.Invoice{
		ID:              "inv_1",
		InvoiceStatus:   types.InvoiceStatusFinalized,
		PaymentStatus:   types.PaymentStatusPending,
		AmountRemaining: decimal.NewFromInt(100),
		BaseModel:       types.GetDefaultBaseModel(ctx),
	}))
	f.svc = &emailNotificationService{ServiceParams: ServiceParams{
		Logger:            log,
		Config:            cfg,
		DB:                testutil.NewMockPostgresClient(log),
		EncryptionService: enc,
		EmailLogRepo:      f.logs,
		ConnectionRepo:    f.conns,
		EmailThreadRepo:   f.threads,
		InvoiceRepo:       invoices,
		SettingsRepo:      testutil.NewInMemorySettingsStore(),
	}}
	f.useNylas(nil)
	f.email = &emaillog.EmailLog{
		ID:             types.GenerateUUIDWithPrefix("elog"),
		EnvironmentID:  "env_mbx",
		EntityType:     types.SystemEntityTypeInvoice,
		EntityID:       "inv_1",
		TemplateKey:    types.EmailTemplateInvoicePaymentReminder,
		Trigger:        types.EmailTriggerManual,
		Provider:       types.EmailProviderNylas,
		FromAddress:    "Flex AR <ar@flex.test>",
		ReplyTo:        "ar@flex.test",
		ToAddresses:    []string{"ap@acme.test"},
		Subject:        "Invoice INV-1 is past due",
		ConnectionID:   lo.ToPtr("conn_gone"),
		DeliveryStatus: types.EmailDeliveryStatusQueued,
		Metadata:       types.Metadata{},
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	require.NoError(t, f.logs.Create(ctx, f.email))

	return f, ctx
}

// invoiceThreads lists the threads stored for inv_1.
func (f *mailboxFixture) invoiceThreads(ctx context.Context, t *testing.T) []*emailthread.EmailThread {
	t.Helper()

	threads, err := f.threads.List(ctx, &types.EmailThreadFilter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		EntityType:  types.SystemEntityTypeInvoice,
		EntityIDs:   []string{"inv_1"},
	})
	require.NoError(t, err)

	return threads
}

// threadMessage stores a message in the thread as the provider reported it.
func (f *mailboxFixture) threadMessage(ctx context.Context, t *testing.T, threadID, from string, trigger types.EmailTrigger, direction types.EmailDirection, providerMessageID string, sentAt time.Time) *emaillog.EmailLog {
	t.Helper()

	m := &emaillog.EmailLog{
		ID:                types.GenerateUUIDWithPrefix("elog"),
		EnvironmentID:     "env_mbx",
		EntityType:        types.SystemEntityTypeInvoice,
		EntityID:          "inv_1",
		Trigger:           trigger,
		Direction:         direction,
		Provider:          types.EmailProviderNylas,
		FromAddress:       from,
		ToAddresses:       []string{"ap@acme.test"},
		Subject:           "Re: Invoice INV-1 is past due",
		ConnectionID:      lo.ToPtr("conn_gone"),
		EmailThreadID:     lo.ToPtr(threadID),
		ProviderMessageID: lo.ToPtr(providerMessageID),
		DeliveryStatus:    types.EmailDeliveryStatusSent,
		SentAt:            lo.ToPtr(sentAt),
		Metadata:          types.Metadata{},
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	require.NoError(t, f.logs.Create(ctx, m))

	return m
}

// openThread stores the mailbox's provider thread pthread-1 for inv_1.
func (f *mailboxFixture) openThread(ctx context.Context, t *testing.T, awaitingReply bool) *emailthread.EmailThread {
	t.Helper()

	thread := &emailthread.EmailThread{
		ID:               types.GenerateUUIDWithPrefix(types.UUIDPrefixEmailThread),
		EntityType:       types.SystemEntityTypeInvoice,
		EntityID:         "inv_1",
		ConnectionID:     lo.ToPtr("conn_gone"),
		Provider:         types.EmailProviderNylas,
		ProviderThreadID: "pthread-1",
		ThreadStatus:     types.EmailThreadStatusOpen,
		AwaitingReply:    awaitingReply,
		BaseModel:        types.GetDefaultBaseModel(ctx),
	}
	require.NoError(t, f.threads.Create(ctx, thread))

	return thread
}

// useNylas points the fixture's mailboxes at client.
func (f *mailboxFixture) useNylas(client nylas.Client) {
	f.svc.NylasClient = client
}

// connect stores the mailbox as connected with the grant, as the locked send reads it.
func (f *mailboxFixture) connect(ctx context.Context, t *testing.T, id, grant string) *connection.Connection {
	t.Helper()

	encGrant, err := f.svc.EncryptionService.Encrypt(grant)
	require.NoError(t, err)

	conn := &connection.Connection{
		ID: id, Name: "AR mailbox", ProviderType: types.SecretProviderNylas, EnvironmentID: "env_mbx",
		EncryptedSecretData: types.ConnectionMetadata{Nylas: &types.NylasConnectionMetadata{GrantID: encGrant}},
		Metadata: map[string]interface{}{
			types.MailboxMetaSenderStatus: string(types.MailboxStatusConnected), "grant_hash": f.svc.EncryptionService.Hash(grant),
			"display_name": "Flex AR",
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	require.NoError(t, f.conns.Create(ctx, conn))

	return conn
}

func (f *mailboxFixture) stored(ctx context.Context, t *testing.T) *emaillog.EmailLog {
	t.Helper()

	got, err := f.logs.Get(ctx, f.email.ID)
	require.NoError(t, err)

	return got
}

// nylasServer counts the calls Nylas receives and answers each with reply.
func nylasServer(t *testing.T, reply string) (nylas.Client, *int) {
	t.Helper()

	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(srv.Close)
	client := testNylasClient(t, srv.URL)

	return client, &calls
}

func TestUsableMailbox_NeedsAWebhookSecretToReceiveReplies(t *testing.T) {
	f, ctx := newMailboxFixture(t)
	f.svc.Config.Email.Nylas.WebhookSecret = ""
	_, _, _, err := f.svc.usableMailbox(ctx, f.email)
	require.True(t, ierr.IsInvalidOperation(err), "a mailbox email cannot invite replies nobody receives: %v", err)

	f.svc.Config.Email.Nylas.WebhookSecret = "secret"
	_, _, _, err = f.svc.usableMailbox(ctx, f.email)
	require.True(t, ierr.IsNotFound(err), "with the secret, the mailbox itself is checked next")
}

func TestMailboxLostAfterComposingFailsTheEmail(t *testing.T) {
	f, ctx := newMailboxFixture(t)

	// As if the mailbox passed the first check, then disconnected while the email was composed for it.
	err := f.svc.deliverFromMailbox(ctx, f.email, &composedEmail{})
	require.Equal(t, deliveryFailed, classifyDelivery(err))
	got := f.stored(ctx, t)
	require.Equal(t, types.EmailDeliveryStatusFailed, got.DeliveryStatus)
	require.Equal(t, types.EmailProviderNylas, got.Provider, "it keeps the sender it was queued with")
	require.Equal(t, "conn_gone", lo.FromPtr(got.ConnectionID))
}

func TestMailboxSendWaitsForItsKeyToBeStamped(t *testing.T) {
	f, ctx := newMailboxFixture(t)
	client, calls := nylasServer(t, `{"data":{"id":"msg-out","thread_id":"pthread-1"}}`)
	send := &mailboxSend{conn: &connection.Connection{ID: "conn_gone"}, composed: &composedEmail{}}

	// Another worker's 429 rotated the key after this attempt stamped the old one: the new key has no first-use time.
	var a mailboxAttempt

	require.NoError(t, f.svc.DB.WithTx(ctx, func(txCtx context.Context) error {
		return f.svc.sendFromMailboxLocked(txCtx, f.email.ID, client, "grant", send, &a)
	}))
	require.True(t, a.backingOff, "left for the next dispatch, which stamps the key first")
	require.Zero(t, *calls, "never sent under a key with no committed first-use time")

	// Once the dispatch has committed the stamp, the locked send goes ahead through the mailbox, still connected.
	f.connect(ctx, t, "conn_gone", "grant")
	_, err := f.svc.noteMailboxKeyUse(ctx, f.email.ID, "conn_gone", "grant")
	require.NoError(t, err)

	a = mailboxAttempt{}

	require.NoError(t, f.svc.DB.WithTx(ctx, func(txCtx context.Context) error {
		return f.svc.sendFromMailboxLocked(txCtx, f.email.ID, client, "grant", send, &a)
	}))
	require.False(t, a.backingOff)
	require.True(t, a.sent)
	require.Equal(t, 1, *calls, "a stamped key is sent")
}

// A worker holding the email as read before another worker stamped its key, which may then have sent it, learns of
// that attempt from the locked row, so its own send is treated as resumed and the thread is read from the mailbox.
func TestMailboxKeyStampedByAnotherWorkerMeansTheSendMayBeOut(t *testing.T) {
	f, ctx := newMailboxFixture(t)

	mayHaveSent, err := f.svc.noteMailboxKeyUse(ctx, f.email.ID, "conn_gone", "grant")
	require.NoError(t, err)
	require.False(t, mayHaveSent, "the first attempt under the key")

	require.Empty(t, f.email.Metadata[types.EmailMetaKeyFirstUsed], "this worker's copy predates the stamp")
	mayHaveSent, err = f.svc.noteMailboxKeyUse(ctx, f.email.ID, "conn_gone", "grant")
	require.NoError(t, err)
	require.True(t, mayHaveSent, "the other worker's attempt may already be out")
}

// A mailbox archived after the email was prepared for it is not sent through; the email stays queued for the next
// dispatch, which fails it.
func TestMailboxSendStopsWhenTheMailboxWasArchived(t *testing.T) {
	f, ctx := newMailboxFixture(t)
	client, calls := nylasServer(t, `{"data":{"id":"msg-out","thread_id":"pthread-1"}}`)
	conn := f.connect(ctx, t, "conn_gone", "grant")
	_, err := f.svc.noteMailboxKeyUse(ctx, f.email.ID, "conn_gone", "grant")
	require.NoError(t, err)

	send := &mailboxSend{conn: conn, composed: &composedEmail{}}

	conn.Status = types.StatusArchived
	require.NoError(t, f.conns.Delete(ctx, conn))

	var a mailboxAttempt

	err = f.svc.DB.WithTx(ctx, func(txCtx context.Context) error {
		return f.svc.sendFromMailboxLocked(txCtx, f.email.ID, client, "grant", send, &a)
	})
	require.ErrorIs(t, err, errMailboxChanged)
	require.Zero(t, *calls, "nothing is sent through a mailbox that is gone")
	require.Equal(t, types.EmailDeliveryStatusQueued, f.stored(ctx, t).DeliveryStatus)
}

// A key first sent through one grant is not retried through another: the mailbox was reconnected meanwhile, and Nylas
// would not know the key under the new grant, so the customer could get the email twice.
func TestMailboxSendIsNotRetriedThroughAReconnectedGrant(t *testing.T) {
	f, ctx := newMailboxFixture(t)
	client, calls := nylasServer(t, `{"data":{"id":"msg-out","thread_id":"pthread-1"}}`)
	send := &mailboxSend{conn: &connection.Connection{ID: "conn_gone"}, composed: &composedEmail{}}

	_, err := f.svc.noteMailboxKeyUse(ctx, f.email.ID, "conn_gone", "grant-before")
	require.NoError(t, err)

	var a mailboxAttempt

	require.NoError(t, f.svc.DB.WithTx(ctx, func(txCtx context.Context) error {
		return f.svc.sendFromMailboxLocked(txCtx, f.email.ID, client, "grant-after", send, &a)
	}))
	require.Error(t, a.stopped, "stopped as possibly sent")
	require.Zero(t, *calls, "never sent again through the new grant")
}

// A mailbox email waiting out a rate limit is listed for the dispatcher as soon as its mailbox is lost, so it fails
// at once instead of after the wait.
func TestRateLimitedMailboxEmailIsListedOnceItsMailboxIsLost(t *testing.T) {
	f, ctx := newMailboxFixture(t)
	conn := f.connect(ctx, t, "conn_gone", "grant")
	f.email.NextAttemptAt = lo.ToPtr(time.Now().Add(2 * time.Hour).UTC())
	require.NoError(t, f.logs.Update(ctx, f.email))

	listed := func() bool {
		queued, err := f.svc.queuedForDispatch(ctx, 10)
		require.NoError(t, err)

		return lo.ContainsBy(queued, func(e *emaillog.EmailLog) bool { return e.ID == f.email.ID })
	}
	require.False(t, listed(), "waiting out the rate limit on a usable mailbox")

	require.NoError(t, NewMailboxService(f.svc.ServiceParams).(*mailboxService).patchMetadata(ctx, conn,
		map[string]interface{}{types.MailboxMetaSenderStatus: string(types.MailboxStatusReauthRequired)}, nil))
	require.True(t, listed(), "the mailbox is lost, so the wait no longer applies")
}

// A sent reminder opens its invoice's thread and shows in it as the person wrote it, with the
// files it carried; the layout around the text stays only in the stored HTML.
func TestMailboxSendOpensTheInvoiceThreadAsWritten(t *testing.T) {
	f, ctx := newMailboxFixture(t)
	f.email.Metadata[emaillog.MetaReminderBody] = "Hi Acme,\n\nPlease pay INV-1."
	require.NoError(t, f.logs.Update(ctx, f.email))
	conn := f.connect(ctx, t, "conn_gone", "grant")
	send := &mailboxSend{conn: conn, composed: &composedEmail{
		content:     render.Content{Text: "Acme\n\nHi Acme,\n\nPlease pay INV-1.\n\nView invoice: https://pay.test/x", HTML: "<p>Hi Acme,</p>"},
		attachments: []email.Attachment{{Filename: "INV-1.pdf", Content: []byte("%PDF")}},
		metadata:    map[string]string{EmailMetaPDF: EmailPDFAttached},
	}}

	require.NoError(t, f.svc.recordMailboxSend(ctx, f.stored(ctx, t), send, emailtypes.SendResult{ProviderMessageID: "msg-out", ProviderThreadID: "pthread-1"}))
	threads := f.invoiceThreads(ctx, t)
	require.Len(t, threads, 1)
	opened := threads[0]
	require.Equal(t, "pthread-1", opened.ProviderThreadID)
	require.Equal(t, "conn_gone", lo.FromPtr(opened.ConnectionID))
	require.Equal(t, types.EmailThreadStatusOpen, opened.ThreadStatus, "the invoice is still owed")

	got := f.stored(ctx, t)
	require.Equal(t, types.EmailDeliveryStatusSent, got.DeliveryStatus)
	require.Equal(t, "msg-out", lo.FromPtr(got.ProviderMessageID))
	require.Equal(t, opened.ID, lo.FromPtr(got.EmailThreadID))
	require.Equal(t, "Hi Acme,\n\nPlease pay INV-1.", lo.FromPtr(got.BodyText), "the text written, without the email's layout")
	require.Equal(t, []string{"INV-1.pdf"}, got.Attachments)
	require.Equal(t, "Flex AR", lo.FromPtr(got.FromName))
	require.Equal(t, EmailPDFAttached, got.Metadata[EmailMetaPDF])
	require.Nil(t, got.PendingProviderThreadID, "a first send has no replies to read back")
}

// The send joins the thread its copy from the mailbox opened and replaces that copy, and the thread's reply state is
// recomputed: the copy counted as the merchant's answer to the customer, the email replacing it never does.
func TestMailboxSendSupersedesItsCopyAndRecomputesTheReplyState(t *testing.T) {
	f, ctx := newMailboxFixture(t)
	send := &mailboxSend{conn: f.connect(ctx, t, "conn_gone", "grant"), composed: &composedEmail{}}
	thread := f.openThread(ctx, t, false)
	f.threadMessage(ctx, t, thread.ID, "ap@acme.test", types.EmailTriggerInbound, types.EmailDirectionInbound, "msg-customer", time.Now().Add(-2*time.Hour).UTC())
	copyLog := f.threadMessage(ctx, t, thread.ID, "ar@flex.test", types.EmailTriggerExternal, types.EmailDirectionOutbound, "msg-reminder", time.Now().Add(-time.Hour).UTC())

	require.NoError(t, f.svc.recordMailboxSend(ctx, f.stored(ctx, t), send, emailtypes.SendResult{ProviderMessageID: "msg-reminder", ProviderThreadID: "pthread-1"}))
	require.Equal(t, thread.ID, lo.FromPtr(f.stored(ctx, t).EmailThreadID), "joined the thread already recorded")
	require.Len(t, f.invoiceThreads(ctx, t), 1)

	superseded, err := f.logs.Get(ctx, copyLog.ID)
	require.NoError(t, err)
	require.Equal(t, types.StatusArchived, superseded.Status)
	require.Nil(t, superseded.ProviderMessageID, "its provider id is freed for the send")

	recomputed, err := f.threads.Get(ctx, thread.ID)
	require.NoError(t, err)
	require.True(t, recomputed.AwaitingReply, "the reminder does not answer the customer")
	require.Equal(t, 1, recomputed.ReplyCount)
}

// A send recorded only on a later attempt is marked with its sent status, so its thread is read from the mailbox
// until that succeeds, and is read at once.
func TestResumedMailboxSendIsMarkedForItsThreadToBeRead(t *testing.T) {
	f, ctx := newMailboxFixture(t)
	send := &mailboxSend{conn: f.connect(ctx, t, "conn_gone", "grant"), composed: &composedEmail{}, resumed: true}

	require.NoError(t, f.svc.recordMailboxSend(ctx, f.stored(ctx, t), send, emailtypes.SendResult{ProviderMessageID: "msg-out", ProviderThreadID: "pthread-lost"}))
	got := f.stored(ctx, t)
	require.Equal(t, types.EmailDeliveryStatusSent, got.DeliveryStatus)
	require.Equal(t, "pthread-lost", lo.FromPtr(got.PendingProviderThreadID), "marked with the sent status")

	// Through the whole send, the resumed email's thread is read once it is recorded.
	f2, ctx2 := newMailboxFixture(t)
	f2.connect(ctx2, t, "conn_gone", "grant")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("thread_id") != "" {
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}

		_, _ = w.Write([]byte(`{"data":{"id":"msg-out","thread_id":"pthread-lost"}}`))
	}))
	t.Cleanup(srv.Close)
	f2.useNylas(testNylasClient(t, srv.URL))
	f2.email.Metadata[types.EmailMetaKeyFirstUsed] = time.Now().UTC().Format(time.RFC3339) // an earlier attempt's stamp
	f2.email.Metadata[types.EmailMetaKeyGrant] = f2.svc.EncryptionService.Hash("grant")
	require.NoError(t, f2.logs.Update(ctx2, f2.email))
	require.NoError(t, f2.svc.deliverFromMailbox(ctx2, f2.email, &composedEmail{}))
	read := f2.stored(ctx2, t)
	require.Nil(t, read.PendingProviderThreadID, "the thread was read from the mailbox")
	require.Len(t, f2.invoiceThreads(ctx2, t), 1)
	require.Equal(t, "pthread-lost", f2.invoiceThreads(ctx2, t)[0].ProviderThreadID)
}

// A send Nylas accepted whose thread cannot be recorded is still marked sent, never to be sent twice, with its
// provider thread, so the customer's reply records the thread; this runs past a cancelled dispatch.
func TestSentEmailWhoseThreadCannotBeRecordedIsMarkedSentWithItsThread(t *testing.T) {
	f, ctx := newMailboxFixture(t)
	f.svc.EmailThreadRepo = threadCreateFails{f.threads}
	send := &mailboxSend{conn: f.connect(ctx, t, "conn_gone", "grant"), composed: &composedEmail{
		attachments: []email.Attachment{{Filename: "INV-1.pdf", Content: []byte("%PDF")}},
	}}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()

	res := emailtypes.SendResult{ProviderMessageID: "msg-out", ProviderThreadID: "pthread-lost"}
	require.NoError(t, f.svc.recordAfterFailedRecording(cancelled, f.email.ID, send, res, errors.New("first recording failed")))
	got := f.stored(ctx, t)
	require.Equal(t, types.EmailDeliveryStatusSent, got.DeliveryStatus, "never sent twice")
	require.Equal(t, "msg-out", lo.FromPtr(got.ProviderMessageID))
	require.Equal(t, "pthread-lost", lo.FromPtr(got.PendingProviderThreadID), "the thread is remembered for the reply")
	require.Equal(t, []string{"INV-1.pdf"}, got.Attachments, "the files it carried, for when the thread is recorded")
	require.Nil(t, got.EmailThreadID)
}

// A Nylas 429 saves its retry time and then waits like any backoff: twenty of them must not read as the provider
// being down, which would stop the whole dispatch batch.
func TestRateLimitedMailboxSendWaitsOutItsRetryTime(t *testing.T) {
	f, ctx := newMailboxFixture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"type":"rate_limit","message":"slow down"}}`))
	}))
	t.Cleanup(srv.Close)
	client := testNylasClient(t, srv.URL)
	f.useNylas(client)
	f.connect(ctx, t, "conn_gone", "grant")

	err := f.svc.deliverFromMailbox(ctx, f.email, &composedEmail{})
	require.ErrorIs(t, err, errMailboxBackoff)
	require.Equal(t, deliveryDeferred, classifyDelivery(err))

	got := f.stored(ctx, t)
	require.Equal(t, types.EmailDeliveryStatusQueued, got.DeliveryStatus)
	require.NotNil(t, got.NextAttemptAt, "the retry time is saved")
}

// Removal marks a mailbox disconnected, still published with its grant, before archiving it: no send starts from it.
func TestMailboxSendStopsWhenTheMailboxIsBeingRemoved(t *testing.T) {
	f, ctx := newMailboxFixture(t)
	client, calls := nylasServer(t, `{"data":{"id":"msg-out","thread_id":"pthread-1"}}`)
	conn := f.connect(ctx, t, "conn_gone", "grant")
	_, err := f.svc.noteMailboxKeyUse(ctx, f.email.ID, "conn_gone", "grant")
	require.NoError(t, err)
	require.NoError(t, NewMailboxService(f.svc.ServiceParams).(*mailboxService).patchMetadata(ctx, conn,
		map[string]interface{}{types.MailboxMetaSenderStatus: string(types.MailboxStatusDisconnected)}, nil))

	var a mailboxAttempt

	err = f.svc.DB.WithTx(ctx, func(txCtx context.Context) error {
		return f.svc.sendFromMailboxLocked(txCtx, f.email.ID, client, "grant", &mailboxSend{conn: conn, composed: &composedEmail{}}, &a)
	})
	require.ErrorIs(t, err, errMailboxChanged)
	require.Zero(t, *calls, "nothing is sent from a mailbox being removed")
}

// A reply after approval stops a first send, but not one finishing under a key an earlier attempt may have sent.
func TestResumedMailboxSendIsNotStoppedByALaterReply(t *testing.T) {
	f, ctx := newMailboxFixture(t)
	f.connect(ctx, t, "conn_gone", "grant")
	thread := f.openThread(ctx, t, true)
	reply := f.threadMessage(ctx, t, thread.ID, "ap@acme.test", types.EmailTriggerInbound, types.EmailDirectionInbound, "msg-customer", time.Now().UTC())
	reply.CreatedAt = f.email.CreatedAt.Add(time.Minute) // recorded after the approval
	require.NoError(t, f.logs.Update(ctx, reply))

	var stopped error

	cur, err := f.svc.lockForSend(ctx, f.email.ID, false, &stopped)
	require.NoError(t, err)
	require.Nil(t, cur)
	require.True(t, ierr.IsInvalidOperation(stopped), "a first send is stopped by the reply: %v", stopped)

	stopped = nil
	cur, err = f.svc.lockForSend(ctx, f.email.ID, true, &stopped)
	require.NoError(t, err)
	require.NoError(t, stopped)
	require.Equal(t, f.email.ID, cur.ID, "the resumed send goes ahead under its key")
}

// The presigned PDF link is saved before the key is used, and a retry under that key sends the same link, so Nylas
// sees the same payload and does not reject the retry.
func TestMailboxRetryKeepsThePDFLinkItsKeyWasUsedWith(t *testing.T) {
	f, ctx := newMailboxFixture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway) // the send may or may not have gone out
	}))
	t.Cleanup(srv.Close)
	client := testNylasClient(t, srv.URL)
	f.useNylas(client)
	f.connect(ctx, t, "conn_gone", "grant")

	composed := &composedEmail{metadata: map[string]string{EmailMetaPDF: EmailPDFTooLarge, EmailMetaPDFLink: "https://pdf.test/first"}}
	require.Error(t, f.svc.deliverFromMailbox(ctx, f.email, composed))
	pinned := f.stored(ctx, t)
	require.Equal(t, types.EmailDeliveryStatusQueued, pinned.DeliveryStatus)
	require.NotEmpty(t, pinned.Metadata[types.EmailMetaKeyFirstUsed], "the key was used")
	require.Equal(t, "https://pdf.test/first", pinned.Metadata[EmailMetaPDFLink], "the link sent under it is saved")
	delete(pinned.Metadata, types.EmailMetaKeyFirstUsed)

	retry := func(e *emaillog.EmailLog) string {
		view := &render.Invoice{PDFURL: "https://pdf.test/presigned-again"}
		composed := &composedEmail{metadata: map[string]string{}}
		if restoreMailboxPDFLink(e, view, composed) {
			require.Equal(t, view.PDFURL, composed.metadata[EmailMetaPDFLink], "the link sent is the one saved")
		}

		return view.PDFURL
	}
	require.Equal(t, "https://pdf.test/presigned-again", retry(pinned), "no attempt used the key yet")

	pinned.Metadata[types.EmailMetaKeyFirstUsed] = time.Now().UTC().Format(time.RFC3339)
	require.Equal(t, "https://pdf.test/first", retry(pinned), "an attempt under the key may be out")
}

// A retry whose key may have sent restores the saved PDF link before the PDF is sourced again, so the retry carries
// the link even when the PDF cannot be produced now.
func TestMailboxRetryRestoresThePDFLinkBeforeSourcingThePDF(t *testing.T) {
	f, ctx := newMailboxFixture(t)
	e := f.email
	e.Metadata[EmailMetaPDFLink] = "https://pdf.test/first"
	e.Metadata[types.EmailMetaKeyFirstUsed] = time.Now().UTC().Format(time.RFC3339)

	inv := &dto.InvoiceResponse{Invoice: invoice.Invoice{ID: "inv_1"}}
	view := &render.Invoice{}
	composed := &composedEmail{metadata: map[string]string{}}
	require.NotPanics(t, func() {
		require.NoError(t, f.svc.attachInvoiceFile(ctx, e, nil, inv, view, composed, true, false))
	}, "the PDF is not sourced again")
	require.Equal(t, "https://pdf.test/first", view.PDFURL, "the retry sends the link its key was used with")
	require.Equal(t, EmailPDFTooLarge, composed.metadata[EmailMetaPDF])
	require.Equal(t, "https://pdf.test/first", composed.metadata[EmailMetaPDFLink])
	require.Empty(t, composed.attachments)
}
