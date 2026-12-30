package collections

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	domainsettings "github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/email/emailtypes"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/nylas"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// recoveryFixture is a tenant with one connected mailbox in a real database, and a fake Nylas that serves the
// mailbox's sent message.
type recoveryFixture struct {
	raw      *sql.DB
	svc      *reminderService
	tenantID string
	connID   string
	// thread is what the fake Nylas lists for a provider thread; listFails makes the list call fail.
	thread    []nylas.Message
	listFails bool
	// pages, when set, is the thread served a page at a time; tokens records each page token asked for.
	pages  [][]nylas.Message
	tokens []string
	// revokes counts the grant revocations Nylas received.
	revokes int
	engine  service.ServiceParams
	client  nylas.Client
}

const (
	recoveryEnv   = "env_recover"
	recoveryGrant = "grant-recover"
)

// mailboxes is the fixture's mailbox service reading connections from repo.
func (f *recoveryFixture) mailboxes(repo connection.Repository) service.MailboxService {
	params := f.engine
	params.ConnectionRepo = repo

	return service.NewMailboxService(params, f.client, f.engine.EncryptionService)
}

func newRecoveryFixture(t *testing.T) *recoveryFixture {
	t.Helper()
	raw, db, log := realPostgres(t)
	f := &recoveryFixture{raw: raw, tenantID: types.GenerateUUIDWithPrefix("tenant"), connID: types.GenerateUUIDWithPrefix("conn")}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v3/grants/" + recoveryGrant + "/messages/msg-out":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": nylas.Message{
				ID: "msg-out", GrantID: recoveryGrant, ThreadID: "pthread-lost", Subject: "Invoice INV-1 is past due",
				From: []nylas.Address{{Email: "ar@flex.test"}}, To: []nylas.Address{{Email: "ap@acme.test"}},
				Body: "Please let us know when to expect payment.", Date: time.Now().Add(-time.Hour).Unix(),
			}})
		case "/v3/grants/" + recoveryGrant + "/messages":
			if f.listFails {
				http.Error(w, `{"error":{"type":"internal","message":"down"}}`, http.StatusInternalServerError)
				return
			}

			if f.pages == nil {
				_ = json.NewEncoder(w).Encode(map[string]any{"data": f.thread})
				return
			}

			token := r.URL.Query().Get("page_token")
			f.tokens = append(f.tokens, token)

			page := 0
			if token != "" {
				page, _ = strconv.Atoi(strings.TrimPrefix(token, "p"))
			}

			next := ""
			if page+1 < len(f.pages) {
				next = "p" + strconv.Itoa(page+1)
			}

			_ = json.NewEncoder(w).Encode(map[string]any{"data": f.pages[page], "next_cursor": next})
		case "/v3/connect/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"grant_id": recoveryGrant})
		case "/v3/grants/" + recoveryGrant:
			if r.Method == http.MethodDelete {
				f.revokes++
				return
			}

			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"email": "ar@flex.test", "name": "AR"}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	cfg := &config.Configuration{}
	cfg.Secrets.EncryptionKey = "recovery-test-key"
	cfg.Email.Nylas.APIKey, cfg.Email.Nylas.BaseURL = "key", srv.URL
	enc, err := security.NewEncryptionService(cfg, log)
	require.NoError(t, err)
	encGrant, err := enc.Encrypt(recoveryGrant)
	require.NoError(t, err)
	// The mailbox as the services load it, and its row in the database for the tests' own queries.
	conns := testutil.NewInMemoryConnectionStore()
	tenantCtx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	require.NoError(t, conns.Create(tenantCtx, &connection.Connection{
		ID: f.connID, Name: "AR mailbox", ProviderType: types.SecretProviderNylas, EnvironmentID: recoveryEnv,
		EncryptedSecretData: types.ConnectionMetadata{Nylas: &types.NylasConnectionMetadata{GrantID: encGrant}},
		Metadata: map[string]interface{}{
			types.MailboxMetaSenderStatus: string(types.MailboxStatusConnected), "grant_hash": enc.Hash(recoveryGrant), "email_address": "ar@flex.test",
		},
		BaseModel: types.GetDefaultBaseModel(tenantCtx),
	}))

	invoices := testutil.NewInMemoryInvoiceStore()
	require.NoError(t, invoices.Create(tenantCtx, &invoice.Invoice{ID: "inv_recover", CustomerID: "cust_1", BaseModel: types.GetDefaultBaseModel(tenantCtx)}))
	f.client = testNylasClient(t, srv.URL)
	f.engine = wire(service.ServiceParams{
		DB: db, Logger: log, Config: cfg, EncryptionService: enc, ConnectionRepo: conns, EmailLogRepo: entrepo.NewEmailLogRepository(db, log),
		EmailThreadRepo: entrepo.NewEmailThreadRepository(db, log), InvoiceRepo: invoices,
		SettingsRepo: testutil.NewInMemorySettingsStore(),
	}, f.client)
	f.svc = newReminderService(NewServiceParams(f.engine, service.NewSettingsService(f.engine), service.NewEmailNotificationService(f.engine)))
	meta, err := json.Marshal(map[string]string{"grant_hash": enc.Hash(recoveryGrant), "email_address": "ar@flex.test"})
	require.NoError(t, err)
	_, err = raw.Exec(`INSERT INTO connections (id, tenant_id, environment_id, name, provider_type, metadata, created_at, updated_at)
		VALUES ($1, $2, $3, 'AR mailbox', 'nylas', $4, now(), now())`, f.connID, f.tenantID, recoveryEnv, string(meta))
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, table := range []string{"email_threads", "email_logs", "connections"} {
			_, err := raw.Exec(`DELETE FROM `+table+` WHERE tenant_id = $1 AND environment_id = $2`, f.tenantID, recoveryEnv)
			require.NoError(t, err)
		}
	})

	return f
}

// Keys emailLog stores in their columns rather than in the metadata.
const (
	pendingThreadColumn = "pending_provider_thread_id"
	nextAttemptColumn   = "next_attempt_at"
)

// emailLog inserts a mailbox email of the fixture's mailbox with the given status and extra metadata.
func (f *recoveryFixture) emailLog(t *testing.T, status types.EmailDeliveryStatus, extra map[string]string) string {
	t.Helper()

	id := types.GenerateUUIDWithPrefix("elog")

	meta := map[string]string{}
	for k, v := range extra {
		meta[k] = v
	}

	pending, nextAttempt := meta[pendingThreadColumn], meta[nextAttemptColumn]
	delete(meta, pendingThreadColumn)
	delete(meta, nextAttemptColumn)
	raw, err := json.Marshal(meta)
	require.NoError(t, err)
	_, err = f.raw.Exec(`INSERT INTO email_logs (id, tenant_id, environment_id, entity_type, entity_id, customer_id, template_key, trigger,
		from_address, reply_to, to_addresses, subject, provider, provider_message_id, delivery_status, sent_at, metadata, connection_id,
		pending_provider_thread_id, next_attempt_at, created_at, updated_at)
		VALUES ($1, $2, $3, 'invoice', 'inv_recover', 'cust_1', 'invoice_payment_reminder', 'manual',
		'ar@flex.test', 'ar@flex.test', '["ap@acme.test"]', 'Invoice INV-1 is past due', 'nylas', 'msg-out', $4, now() - interval '1 hour', $5, $6,
		NULLIF($7, ''), NULLIF($8, '')::timestamptz, now(), now())`,
		id, f.tenantID, recoveryEnv, string(status), string(raw), f.connID, pending, nextAttempt)
	require.NoError(t, err)

	return id
}

func (f *recoveryFixture) reply(threadID string) *nylas.Message {
	return &nylas.Message{
		ID: types.GenerateUUIDWithPrefix("msg"), GrantID: recoveryGrant, ThreadID: threadID, Subject: "Re: Invoice INV-1 is past due",
		From: []nylas.Address{{Email: "ap@acme.test"}}, To: []nylas.Address{{Email: "ar@flex.test"}},
		Body: "We will pay on Friday.", Date: time.Now().Unix(),
	}
}

// A reply to a sent mailbox email whose thread could not be recorded records the thread, the sent email and the
// reply, and pauses the case, so the customer's answer is not lost.
func TestReplyToASentEmailWithoutARecordedThreadRecordsTheThread(t *testing.T) {
	f := newRecoveryFixture(t)
	logID := f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{
		pendingThreadColumn: "pthread-lost", emaillog.MetaReminderBody: "Hi Acme, please pay INV-1.",
	})

	require.NoError(t, f.svc.recordNylasMessage(context.Background(), f.reply("pthread-lost"), false, false))

	var directions []string

	rows, err := f.raw.Query(`SELECT m.direction FROM email_logs m JOIN email_threads t ON t.id = m.email_thread_id
		WHERE t.tenant_id = $1 AND t.provider_thread_id = 'pthread-lost' AND m.sent_at IS NOT NULL ORDER BY m.sent_at`, f.tenantID)
	require.NoError(t, err)

	for rows.Next() {
		var d string
		require.NoError(t, rows.Scan(&d))
		directions = append(directions, d)
	}

	require.NoError(t, rows.Err())
	require.Equal(t, []string{"outbound", "inbound"}, directions, "the sent email, then the customer's reply")

	var sentText string
	require.NoError(t, f.raw.QueryRow(`SELECT m.body_text FROM email_logs m WHERE m.tenant_id = $1 AND m.direction = 'outbound'`,
		f.tenantID).Scan(&sentText))
	require.Equal(t, "Hi Acme, please pay INV-1.", sentText, "the approved text, as a normal send records it")

	var mark, threadID sql.NullString
	require.NoError(t, f.raw.QueryRow(`SELECT pending_provider_thread_id, email_thread_id FROM email_logs WHERE id = $1`,
		logID).Scan(&mark, &threadID))
	require.False(t, mark.Valid, "recovered once; later messages match the thread directly")
	require.True(t, threadID.Valid)

	var replied bool
	require.NoError(t, f.raw.QueryRow(`SELECT bool_or(awaiting_reply) FROM email_threads WHERE tenant_id = $1 AND entity_id = 'inv_recover'`,
		f.tenantID).Scan(&replied))
	require.True(t, replied, "the reply puts the invoice in Replies")

	// A second message in the thread matches it without another recovery.
	require.NoError(t, f.svc.recordNylasMessage(context.Background(), f.reply("pthread-lost"), false, false))

	var n int
	require.NoError(t, f.raw.QueryRow(`SELECT count(*) FROM email_threads WHERE tenant_id = $1`, f.tenantID).Scan(&n))
	require.Equal(t, 1, n)

	var providerThreadID, connID string
	require.NoError(t, f.raw.QueryRow(`SELECT provider_thread_id, connection_id FROM email_threads WHERE id = $1`,
		threadID.String).Scan(&providerThreadID, &connID))
	require.Equal(t, "pthread-lost", providerThreadID, "the recorded thread keeps its provider thread")
	require.Equal(t, f.connID, connID)
}

// A message in an unknown thread while a send from the same mailbox may be out and is not recorded is redelivered by
// Nylas, however long ago the key was first used; once Nylas rate-limits the send (the stamp is cleared) or the send
// is recorded, such messages are ignored again.
func TestMessageInAnUnknownThreadWaitsOnlyForASendThatMayBeOut(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-other"), false, false), "unrelated mail is ignored")

	logID := f.emailLog(t, types.EmailDeliveryStatusQueued, map[string]string{
		types.EmailMetaKeyFirstUsed: time.Now().Add(-30 * time.Minute).UTC().Format(time.RFC3339),
		// An earlier 429 left its wait behind; this retry stamped a new key, so it may be out.
		nextAttemptColumn: time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
	})
	err := f.svc.recordNylasMessage(ctx, f.reply("pthread-other"), false, false)
	require.True(t, ierr.IsServiceUnavailable(err), "asks Nylas to deliver it again: %v", err)

	// Rate-limited: Nylas did not take it, and the stamp is cleared for the next key.
	_, err = f.raw.Exec(`UPDATE email_logs SET metadata = jsonb_set(metadata, '{nylas_key_first_used_at}', '""') WHERE id = $1`, logID)
	require.NoError(t, err)
	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-other"), false, false))

	// Recorded: the email is sent and no longer holds anything back.
	_, err = f.raw.Exec(`UPDATE email_logs SET delivery_status = 'sent', metadata = jsonb_set(metadata, '{nylas_key_first_used_at}', '"2026-01-01T00:00:00Z"') WHERE id = $1`, logID)
	require.NoError(t, err)
	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-other"), false, false))
}

// The send commits between the first thread lookup and the snapshot: the snapshot sees its thread, so the reply is
// matched to it rather than acknowledged unrecorded.
func TestReplyMatchesAThreadRecordedAfterTheFirstLookup(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	match, err := f.svc.findNylasThread(ctx, recoveryGrant, "pthread-late")
	require.NoError(t, err)
	require.Nil(t, match, "not recorded yet when the webhook first looks")

	// The send's recording commits now.
	_, err = f.raw.Exec(`INSERT INTO email_threads (id, tenant_id, environment_id, entity_type, entity_id, connection_id, provider,
		provider_thread_id, created_at, updated_at) VALUES ($1, $2, $3, 'invoice', 'inv_late', $4, 'nylas', 'pthread-late', now(), now())`, types.GenerateUUIDWithPrefix("ethr"), f.tenantID, recoveryEnv, f.connID)
	require.NoError(t, err)

	match, err = f.svc.matchUnrecordedSend(ctx, recoveryGrant, "pthread-late")
	require.NoError(t, err)
	require.NotNil(t, match, "the snapshot sees the thread the send just recorded")
	require.Equal(t, f.connID, match.ConnectionID)
}

// recordedSend is how the email engine records a mailbox send it made: it opens the invoice's thread through
// collections, replaces the mailbox's copy of the message, marks the log sent in the thread, and recomputes the
// thread's reply state (the engine's side is TestMailboxSendOpensTheInvoiceThreadAsWritten and its neighbours).
func (f *recoveryFixture) recordedSend(ctx context.Context, t *testing.T, logID string, res emailtypes.SendResult, resumed bool, bodyText string, attachments []string) {
	t.Helper()

	p := f.engine
	require.NoError(t, p.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := p.EmailLogRepo.GetForUpdate(txCtx, logID)
		if err != nil {
			return err
		}

		now := time.Now()

		threadID, err := p.Collections.OpenMailboxThread(txCtx, &emailthread.EmailThread{
			ID: types.GenerateUUIDWithPrefix(types.UUIDPrefixEmailThread), EntityType: types.SystemEntityTypeInvoice, EntityID: cur.EntityID,
			ConnectionID: lo.ToPtr(f.connID), Provider: types.EmailProviderNylas, ProviderThreadID: res.ProviderThreadID,
			Subject: lo.ToPtr(cur.Subject), BaseModel: types.BaseModel{CreatedAt: now},
		})
		if err != nil {
			return err
		}

		if err := p.Collections.SupersedeMailboxCopy(txCtx, threadID, res.ProviderMessageID, "ar@flex.test"); err != nil {
			return err
		}

		b := emaillog.NewEmailLogBuilder(cur).WithProviderMessageID(res.ProviderMessageID).WithSentAt(now).
			WithDeliveryStatus(types.EmailDeliveryStatusSent).WithThreadMessage(threadID, "", bodyText, attachments)
		if resumed {
			b = b.WithPendingProviderThread(res.ProviderThreadID)
		}

		if err := p.EmailLogRepo.Update(txCtx, b.Build()); err != nil {
			return err
		}

		return p.Collections.RecomputeReplyState(txCtx, threadID, "ar@flex.test")
	}))
}

// A send recorded only on a later attempt is marked with its sent status, and its thread is read from the mailbox
// until that succeeds: a failed read is retried by the dispatcher, and a reply Nylas stopped redelivering while the
// send was unrecorded is still recorded and pauses the case.
func TestResumedMailboxSendKeepsReadingItsThreadUntilItSucceeds(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	logID := f.emailLog(t, types.EmailDeliveryStatusQueued, nil)
	f.recordedSend(ctx, t, logID, emailtypes.SendResult{ProviderMessageID: "msg-out", ProviderThreadID: "pthread-lost"}, true, "", nil)

	mark := func() string {
		var m sql.NullString
		require.NoError(t, f.raw.QueryRow(`SELECT pending_provider_thread_id FROM email_logs WHERE id = $1`, logID).Scan(&m))

		return m.String
	}
	require.Equal(t, "pthread-lost", mark(), "marked with the sent status")

	f.thread = []nylas.Message{*f.reply("pthread-lost")}
	f.listFails = true
	f.svc.reconcileMarkedMailboxEmails(ctx)
	require.Equal(t, "pthread-lost", mark(), "a failed read keeps the mark for the next run")

	var failedAt sql.NullString
	require.NoError(t, f.raw.QueryRow(`SELECT metadata->>'nylas_reconcile_failed_at' FROM email_logs WHERE id = $1`, logID).Scan(&failedAt))
	require.True(t, failedAt.Valid, "the failure is noted, which moves the email behind the others waiting")

	f.listFails = false
	f.svc.reconcileMarkedMailboxEmails(ctx)
	require.Empty(t, mark(), "cleared once the thread is read")

	var inbound int
	require.NoError(t, f.raw.QueryRow(`SELECT count(*) FROM email_logs WHERE tenant_id = $1 AND direction = 'inbound'`, f.tenantID).Scan(&inbound))
	require.Equal(t, 1, inbound, "the reply in the mailbox is recorded")

	var paused bool
	require.NoError(t, f.raw.QueryRow(`SELECT bool_or(awaiting_reply) FROM email_threads WHERE tenant_id = $1`, f.tenantID).Scan(&paused))
	require.True(t, paused)
}

// A reconcile that failed because the run's budget ran out still sends its email behind the others waiting, so it
// cannot take every later run's budget again.
func TestReconcileFailedAtTheBudgetStillMovesBehindTheOthers(t *testing.T) {
	f := newRecoveryFixture(t)
	logID := f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	budget, cancel := context.WithCancel(types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv))
	cancel()

	f.svc.afterFailedReconcile(budget, logID)

	var failedAt sql.NullString
	require.NoError(t, f.raw.QueryRow(`SELECT metadata->>'nylas_reconcile_failed_at' FROM email_logs WHERE id = $1`, logID).Scan(&failedAt))
	require.True(t, failedAt.Valid, "noted though the run's context is done")
}

// A reminder sent from the mailbox shows in its thread as the person wrote it, with the files it carried; the layout
// around the text stays only in the stored HTML.
func TestMailboxReminderShowsInItsThreadAsWritten(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	logID := f.emailLog(t, types.EmailDeliveryStatusQueued, map[string]string{emaillog.MetaReminderBody: "Hi Acme,\n\nPlease pay INV-1."})
	f.recordedSend(ctx, t, logID, emailtypes.SendResult{ProviderMessageID: "msg-out", ProviderThreadID: "pthread-1"}, false,
		"Hi Acme,\n\nPlease pay INV-1.", []string{"INV-1.pdf"})

	require.NoError(t, f.engine.SettingsRepo.Create(ctx, &domainsettings.Setting{
		ID: types.GenerateUUIDWithPrefix("setting"), Key: types.SettingKeyCollectionsConfig, Value: map[string]interface{}{"enabled": true},
		EnvironmentID: recoveryEnv, BaseModel: types.GetDefaultBaseModel(ctx),
	}))
	_, err := f.svc.ListThreads(ctx, "inv_not_in_scope")
	require.True(t, ierr.IsNotFound(err), "an invoice the caller cannot see is not found, got %v", err)

	threads, err := f.svc.ListThreads(ctx, "inv_recover")
	require.NoError(t, err)
	require.Len(t, threads.Threads, 1)
	require.Len(t, threads.Threads[0].Messages, 1)
	msg := threads.Threads[0].Messages[0]
	require.Equal(t, "Hi Acme,\n\nPlease pay INV-1.", msg.BodyText, "the text written, without the email's layout")
	require.Equal(t, []string{"INV-1.pdf"}, msg.Attachments)
}

// A thread longer than one run's pages is recorded across runs: each run resumes from the saved page, and the mark
// stays until the last page is recorded, so no reply past the first run is lost.
func TestReconcileReadsALongThreadAcrossRuns(t *testing.T) {
	f := newRecoveryFixture(t)

	logID := f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	for range mailboxReconcilePages + 1 {
		f.pages = append(f.pages, []nylas.Message{*f.reply("pthread-lost")})
	}

	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	mark := func() (sql.NullString, sql.NullString) {
		var thread, cursor sql.NullString
		require.NoError(t, f.raw.QueryRow(`SELECT pending_provider_thread_id, pending_provider_thread_cursor FROM email_logs WHERE id = $1`,
			logID).Scan(&thread, &cursor))

		return thread, cursor
	}
	inbound := func() int {
		var n int
		require.NoError(t, f.raw.QueryRow(`SELECT count(*) FROM email_logs WHERE tenant_id = $1 AND direction = 'inbound'`, f.tenantID).Scan(&n))

		return n
	}

	require.NoError(t, f.svc.reconcileMailboxThread(ctx, logID))

	thread, cursor := mark()
	require.True(t, thread.Valid, "the last page is unread, so the email stays marked")
	require.Equal(t, "p"+strconv.Itoa(mailboxReconcilePages), cursor.String, "the page to resume from")
	require.Equal(t, mailboxReconcilePages, inbound())

	require.NoError(t, f.svc.reconcileMailboxThread(ctx, logID))
	require.Equal(t, "p"+strconv.Itoa(mailboxReconcilePages), f.tokens[len(f.tokens)-1], "the second run starts at the saved page")
	require.Len(t, f.tokens, mailboxReconcilePages+1, "no page is read twice")

	thread, cursor = mark()
	require.False(t, thread.Valid, "cleared once the whole thread is recorded")
	require.False(t, cursor.Valid)
	require.Equal(t, mailboxReconcilePages+1, inbound())
}

// A reply dated in the future by its sender is ordered at the time it arrives, so the merchant's later answer still
// moves the thread out of Replies.
func TestReplyDatedInTheFutureDoesNotPinTheThread(t *testing.T) {
	f := newRecoveryFixture(t)
	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})

	ctx := context.Background()
	replied := func() bool {
		var r bool
		require.NoError(t, f.raw.QueryRow(`SELECT bool_or(awaiting_reply) FROM email_threads WHERE tenant_id = $1 AND entity_id = 'inv_recover'`,
			f.tenantID).Scan(&r))

		return r
	}

	future := f.reply("pthread-lost")
	future.Date = time.Now().AddDate(1, 0, 0).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, future, false, false))
	require.True(t, replied())

	answer := f.reply("pthread-lost")
	answer.From, answer.To = []nylas.Address{{Email: "ar@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}
	answer.Folders, answer.Body = []string{"SENT"}, "Thanks, noted."
	// Dated a second ahead, so it is also taken at its recording time: after the clamped reply, not before it.
	answer.Date = time.Now().Add(time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, answer, false, false))
	require.False(t, replied(), "the merchant's answer clears the reply despite the earlier future date")
}

// A reminder's copy from the mailbox, recorded before the send itself, answers the customer only until the send
// replaces it: a reminder is not the merchant's answer, so the thread goes back to awaiting one.
func TestReminderRecordedAfterItsMailboxCopyKeepsTheThreadAwaiting(t *testing.T) {
	f := newRecoveryFixture(t)
	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	require.NoError(t, f.svc.recordNylasMessage(context.Background(), f.reply("pthread-lost"), false, false))

	var threadID string
	require.NoError(t, f.raw.QueryRow(`SELECT id FROM email_threads WHERE tenant_id = $1`, f.tenantID).Scan(&threadID))

	awaiting := func() bool {
		var r bool
		require.NoError(t, f.raw.QueryRow(`SELECT awaiting_reply FROM email_threads WHERE id = $1`, threadID).Scan(&r))

		return r
	}
	require.True(t, awaiting())

	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	_, err := f.raw.Exec(`UPDATE email_logs SET provider_message_id = NULL WHERE tenant_id = $1`, f.tenantID)
	require.NoError(t, err)
	logID := f.emailLog(t, types.EmailDeliveryStatusQueued, nil)
	copyOf := f.reply("pthread-lost")
	copyOf.ID = "msg-reminder"
	copyOf.From, copyOf.To, copyOf.Folders = []nylas.Address{{Email: "ar@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}, []string{"SENT"}
	copyOf.Date = time.Now().Add(time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(context.Background(), copyOf, false, false))
	require.False(t, awaiting(), "the copy alone reads as a mailbox answer")

	f.recordedSend(ctx, t, logID, emailtypes.SendResult{ProviderMessageID: "msg-reminder", ProviderThreadID: "pthread-lost"}, false, "", nil)
	require.True(t, awaiting(), "the reminder replacing its copy leaves the customer's message unanswered")
}

// messageID is the email log id of the provider message in the thread.
func (f *recoveryFixture) messageID(t *testing.T, threadID, providerMessageID string) string {
	t.Helper()

	var id string
	require.NoError(t, f.raw.QueryRow(`SELECT id FROM email_logs WHERE email_thread_id = $1 AND provider_message_id = $2`,
		threadID, providerMessageID).Scan(&id))

	return id
}

func (f *recoveryFixture) threadState(t *testing.T) (string, func() bool) {
	t.Helper()

	var threadID string
	require.NoError(t, f.raw.QueryRow(`SELECT id FROM email_threads WHERE tenant_id = $1`, f.tenantID).Scan(&threadID))

	return threadID, func() bool {
		var r bool
		require.NoError(t, f.raw.QueryRow(`SELECT awaiting_reply FROM email_threads WHERE id = $1`, threadID).Scan(&r))

		return r
	}
}

// The thread keeps its customer reply count and latest reply time, which the board reads: the merchant's answers and
// a copy claiming the mailbox outside Sent are not the customer's.
func TestThreadCountsTheCustomersReplies(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	first := f.reply("pthread-lost")
	first.Date = time.Now().Add(-time.Hour).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, first, false, false))
	threadID, _ := f.threadState(t)
	counts := func() (int, time.Time) {
		var (
			n  int
			at time.Time
		)
		require.NoError(t, f.raw.QueryRow(`SELECT reply_count, last_reply_at FROM email_threads WHERE id = $1 AND tenant_id = $2 AND environment_id = $3`,
			threadID, f.tenantID, recoveryEnv).Scan(&n, &at))

		return n, at
	}
	n, at := counts()
	require.Equal(t, 1, n)
	require.WithinDuration(t, time.Unix(first.Date, 0), at, time.Second)

	answer := f.reply("pthread-lost")
	answer.From, answer.To, answer.Folders = []nylas.Address{{Email: "ar@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}, []string{"SENT"}
	require.NoError(t, f.svc.recordNylasMessage(ctx, answer, false, false))
	claim := f.reply("pthread-lost")
	claim.From = []nylas.Address{{Email: "ar@flex.test"}}
	require.NoError(t, f.svc.recordNylasMessage(ctx, claim, false, false))

	n, _ = counts()
	require.Equal(t, 1, n, "neither the answer nor the claim is the customer's")

	second := f.reply("pthread-lost")
	require.NoError(t, f.svc.recordNylasMessage(ctx, second, false, false))

	n, at = counts()
	require.Equal(t, 2, n)
	require.WithinDuration(t, time.Unix(second.Date, 0), at, time.Second)
}

// The reminder worker counts the same replies intake does: a message claiming the mailbox as sender, not confirmed
// in Sent, does not stop a reminder approved while the invoice was in Replies.
func TestMessageClaimingTheMailboxDoesNotStopAnApprovedReminder(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-lost"), false, false))
	threadID, replied := f.threadState(t)
	require.True(t, replied())

	// Approved by the app's clock, which also stamps when a reply was recorded.
	var invoiceID string
	require.NoError(t, f.raw.QueryRow(`SELECT entity_id FROM email_threads WHERE id = $1`, threadID).Scan(&invoiceID))
	approvedAt := time.Now()

	claim := f.reply("pthread-lost")
	claim.From, claim.To = []nylas.Address{{Email: "AR@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}
	require.NoError(t, f.svc.recordNylasMessage(ctx, claim, false, false))
	sctx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	got, err := f.svc.awaitingReplySince(sctx, invoiceID, approvedAt)
	require.NoError(t, err)
	require.False(t, got, "not a reply at intake, so not one here")

	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-lost"), false, false))
	got, err = f.svc.awaitingReplySince(sctx, invoiceID, approvedAt)
	require.NoError(t, err)
	require.True(t, got, "the customer wrote after the approval")
}

// A merchant answering as a send-as alias is the merchant: the provider's Sent folder, not the From address, decides.
// Updates are ignored until the alias's message reaches Sent, then it answers the customer like the mailbox's own.
func TestAnswerSentAsAMailboxAliasAnswersTheCustomer(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-lost"), false, false))
	_, replied := f.threadState(t)
	require.True(t, replied())

	alias := f.reply("pthread-lost")
	alias.From, alias.To = []nylas.Address{{Email: "billing@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}
	alias.Date = time.Now().Add(time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, alias, false, true), "an update outside Sent is ignored")
	require.True(t, replied())

	alias.Folders = []string{"SENT"}
	require.NoError(t, f.svc.recordNylasMessage(ctx, alias, false, true))
	require.False(t, replied(), "filed in Sent, the alias's message answers the customer")

	later := f.reply("pthread-lost")
	later.Date = time.Now().Add(2 * time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, later, false, false))
	require.True(t, replied())

	sent := f.reply("pthread-lost")
	sent.From, sent.To, sent.Folders = []nylas.Address{{Email: "billing@flex.test"}}, []nylas.Address{{Email: "ap@acme.test"}}, []string{"SENT"}
	sent.Date = time.Now().Add(3 * time.Second).Unix()
	require.NoError(t, f.svc.recordNylasMessage(ctx, sent, false, false))
	require.False(t, replied(), "created in Sent, the alias's message answers the customer")
}

// The locked send reads the live mailbox: it holds only while published with the grant the send uses.
func TestConnectionHoldsGrantOnlyWhilePublishedWithIt(t *testing.T) {
	f := newRecoveryFixture(t)
	mailboxes := f.mailboxes(entrepo.NewConnectionRepository(f.svc.DB, f.svc.Logger, nil))
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	hash := f.svc.EncryptionService.Hash(recoveryGrant)
	holds := func(h string) bool {
		var got bool

		require.NoError(t, f.svc.DB.WithTx(ctx, func(txCtx context.Context) error {
			var err error

			got, err = mailboxes.HoldsGrant(txCtx, f.connID, h, false)

			return err
		}))

		return got
	}
	require.True(t, holds(hash))
	require.False(t, holds(f.svc.EncryptionService.Hash("another-grant")), "reconnected with another grant")

	// While a send holds the lock, another send goes ahead, and a change to the mailbox waits for both.
	wait := service.MailboxLockWait
	service.MailboxLockWait = 200 * time.Millisecond

	t.Cleanup(func() { service.MailboxLockWait = wait })

	other := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv) // its own transaction
	require.NoError(t, f.svc.DB.WithTx(ctx, func(txCtx context.Context) error {
		if _, err := mailboxes.HoldsGrant(txCtx, f.connID, hash, false); err != nil {
			return err
		}

		require.NoError(t, f.svc.DB.WithTx(other, func(otherCtx context.Context) error {
			held, err := mailboxes.HoldsGrant(otherCtx, f.connID, hash, false)
			require.True(t, held)

			return err
		}), "sends do not wait for each other")
		err := f.svc.DB.WithTx(other, func(otherCtx context.Context) error {
			_, err := mailboxes.HoldsGrant(otherCtx, f.connID, hash, true)
			return err
		})
		require.ErrorContains(t, err, "lock", "the change waits for the send")

		return nil
	}))
	_, err := f.raw.Exec(`UPDATE connections SET status = 'archived' WHERE id = $1`, f.connID)
	require.NoError(t, err)
	require.False(t, holds(hash), "archived")
}

// A grant notification finds its mailboxes across tenants by the grant alone, and each is locked only while it still
// holds that grant, in its own tenant and environment.
func TestGrantHoldersAreFoundAcrossTenantsAndLockedWhileHeld(t *testing.T) {
	f := newRecoveryFixture(t)
	mailboxes := f.mailboxes(entrepo.NewConnectionRepository(f.svc.DB, f.svc.Logger, testutil.NewInMemoryRedis()))
	hash := f.svc.EncryptionService.Hash(recoveryGrant)

	holders, err := mailboxes.GrantHolders(context.Background(), hash)
	require.NoError(t, err)
	require.Len(t, holders, 1)
	require.Equal(t, f.tenantID, holders[f.connID].TenantID)
	require.Equal(t, recoveryEnv, holders[f.connID].EnvironmentID)
	none, err := mailboxes.GrantHolders(context.Background(), f.svc.EncryptionService.Hash("another-grant"))
	require.NoError(t, err)
	require.Empty(t, none)

	locked := func(ctx context.Context, h string) bool {
		var got bool

		require.NoError(t, f.svc.DB.WithTx(ctx, func(txCtx context.Context) error {
			var err error

			got, err = mailboxes.HoldsGrant(txCtx, f.connID, h, true)

			return err
		}))

		return got
	}
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	require.True(t, locked(ctx, hash))
	require.False(t, locked(ctx, f.svc.EncryptionService.Hash("another-grant")), "reconnected with another grant")
	require.False(t, locked(types.SetEnvironmentID(ctx, "env_other"), hash), "another environment cannot lock it")

	require.NoError(t, mailboxes.MarkGrantDisconnected(context.Background(), recoveryGrant, time.Now()))

	var status string

	require.NoError(t, f.raw.QueryRow(`SELECT COALESCE(metadata->>$1, '') FROM connections WHERE id = $2`, types.MailboxMetaSenderStatus, f.connID).Scan(&status))
	require.Equal(t, string(types.MailboxStatusReauthRequired), status, "persisted on the mailbox row")
}

// Removing a mailbox archives it only while the grant it read is still the stored one, so the grant it revokes is the
// one it retired; a reconnect that swapped the grant in meanwhile leaves the mailbox in place for another try.
func TestRemovingAMailboxRetiresTheGrantItRead(t *testing.T) {
	for _, tc := range []struct {
		name       string
		storedHash string
		archived   bool
	}{
		{"the grant read is the stored one", recoveryGrant, true},
		{"a reconnect swapped the grant in meanwhile", "newer-grant", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecoveryFixture(t)
			ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
			conns := f.svc.ConnectionRepo
			conn, err := conns.Get(ctx, f.connID)
			require.NoError(t, err)
			require.NoError(t, patchMailbox(ctx, conns, conn, map[string]interface{}{"grant_hash": f.svc.EncryptionService.Hash(tc.storedHash)}))

			err = f.svc.Mailboxes.Delete(ctx, f.connID)
			_, getErr := conns.Get(ctx, f.connID)

			if tc.archived {
				require.NoError(t, err)
				require.True(t, ierr.IsNotFound(getErr), "archived")
				require.Equal(t, 1, f.revokes, "no other mailbox holds the grant")

				return
			}

			require.True(t, ierr.IsVersionConflict(err), "refused for another try: %v", err)
			require.NoError(t, getErr, "still connected")
		})
	}
}

// A console reply's log is its request's to finish: the dispatcher never lists it, so a reply that may have gone out
// is not failed by it and offered for sending again.
func TestQueuedConsoleReplyIsNotListedForDispatch(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	reminderID := f.emailLog(t, types.EmailDeliveryStatusQueued, nil)
	replyID := types.GenerateUUIDWithPrefix("elog")
	_, err := f.raw.Exec(`INSERT INTO email_logs (id, tenant_id, environment_id, entity_type, entity_id, customer_id, template_key, trigger,
		from_address, reply_to, to_addresses, subject, provider, delivery_status, email_thread_id, metadata, created_at, updated_at)
		VALUES ($1, $2, $3, 'invoice', 'inv_recover', 'cust_1', 'dunning_reply', 'manual', 'ar@flex.test', 'ar@flex.test',
		'["ap@acme.test"]', 'Re: Invoice INV-1', 'nylas', 'queued', 'thr_1', '{}'::jsonb, now(), now())`,
		replyID, f.tenantID, recoveryEnv)
	require.NoError(t, err)

	queued, err := f.svc.EmailLogRepo.ListQueued(ctx, 10)
	require.NoError(t, err)

	var ids []string
	for _, e := range queued {
		ids = append(ids, e.ID)
	}

	require.Contains(t, ids, reminderID)
	require.NotContains(t, ids, replyID)
}

// staleGrantMatch finds the mailbox by the grant it held before a reconnect, as a match read before it would.
type staleGrantMatch struct {
	connection.Repository
	oldHash, newHash string
}

// List returns the thread lookup's mailboxes (listed by id, outside a transaction) as they were read before the
// reconnect committed newHash: still holding oldHash.
func (r staleGrantMatch) List(ctx context.Context, filter *types.ConnectionFilter) ([]*connection.Connection, error) {
	conns, err := r.Repository.List(ctx, filter)
	if err != nil || filter == nil || len(filter.ConnectionIDs) == 0 || !filter.AcrossTenants {
		return conns, err
	}

	out := make([]*connection.Connection, 0, len(conns))
	for _, c := range conns {
		if c.Metadata["grant_hash"] == r.newHash {
			cp := *c
			cp.Metadata = lo.Assign(map[string]interface{}{}, c.Metadata, map[string]interface{}{"grant_hash": r.oldHash})
			c = &cp
		}

		out = append(out, c)
	}

	return out, nil
}

// staleConnections returns the connection as it was read before a reconnect committed a new grant.
type staleConnections struct {
	connection.Repository
	hash, encryptedGrant string
}

func (r staleConnections) Get(ctx context.Context, id string) (*connection.Connection, error) {
	conn, err := r.Repository.Get(ctx, id)
	if err == nil {
		conn.Metadata["grant_hash"] = r.hash
		conn.EncryptedSecretData.Nylas = &types.NylasConnectionMetadata{GrantID: r.encryptedGrant}
	}

	return conn, err
}

// A mailbox awaiting reconnection is still removed under the grant fence: the grant read with the row must still be
// the stored one, so a reconnect committed meanwhile is not archived with its new grant left live at Nylas.
func TestRemovingAMailboxAwaitingReconnectionIsStillFenced(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	conns := f.svc.ConnectionRepo
	conn, err := conns.Get(ctx, f.connID)
	require.NoError(t, err)

	encryptedOld := conn.EncryptedSecretData.Nylas.GrantID
	encryptedNewer, err := f.svc.EncryptionService.Encrypt("newer-grant")
	require.NoError(t, err)

	secret := conn.EncryptedSecretData
	secret.Nylas = &types.NylasConnectionMetadata{GrantID: encryptedNewer}
	conn.EncryptedSecretData = secret
	require.NoError(t, patchMailbox(ctx, conns, conn, map[string]interface{}{
		types.MailboxMetaSenderStatus: string(types.MailboxStatusReauthRequired), "grant_hash": f.svc.EncryptionService.Hash("newer-grant"),
	}))
	_, _, grantErr := f.svc.Mailboxes.Grant(ctx, f.connID)
	require.Error(t, grantErr, "the mailbox cannot send")

	stale := f.mailboxes(staleConnections{Repository: conns, hash: f.svc.EncryptionService.Hash(recoveryGrant), encryptedGrant: encryptedOld})
	err = stale.Delete(ctx, f.connID)
	require.True(t, ierr.IsVersionConflict(err), "refused for another try: %v", err)
	_, err = conns.Get(ctx, f.connID)
	require.NoError(t, err, "still connected")

	require.NoError(t, f.mailboxes(conns).Delete(ctx, f.connID), "removed once the read is current")
}

// Removing a mailbox revokes its grant, and connecting a mailbox stores its grant, under one lock per grant, so a
// reconnect is either seen as a holder before the revoke or reads the grant at Nylas after it. A removal that cannot
// take the lock keeps the mailbox, so it can be removed again.
func TestGrantRevokeAndMailboxConnectTakeTheGrantLock(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	wait := service.MailboxLockWait
	service.MailboxLockWait = 50 * time.Millisecond

	t.Cleanup(func() { service.MailboxLockWait = wait })

	conn, err := f.svc.ConnectionRepo.Get(ctx, f.connID)
	require.NoError(t, err)
	require.NoError(t, patchMailbox(ctx, f.svc.ConnectionRepo, conn, map[string]interface{}{"grant_hash": f.svc.EncryptionService.Hash(recoveryGrant)}))
	holder, err := f.raw.Begin()
	require.NoError(t, err)

	defer func() { _ = holder.Rollback() }()

	_, err = holder.Exec(`SELECT pg_advisory_xact_lock(hashtext($1))`, "nylas_grant:"+f.svc.EncryptionService.Hash(recoveryGrant))
	require.NoError(t, err)

	err = f.svc.Mailboxes.Delete(ctx, f.connID)
	require.True(t, ierr.IsServiceUnavailable(err), "the removal waits for the grant's lock: %v", err)
	require.Zero(t, f.revokes, "nothing is revoked while another holds the grant's lock")
	_, err = f.svc.ConnectionRepo.Get(ctx, f.connID)
	require.NoError(t, err, "the mailbox is kept to remove again")

	require.NoError(t, holder.Rollback())
	require.NoError(t, f.svc.Mailboxes.Delete(ctx, f.connID), "the mailbox is removed once the lock is free")
	require.Equal(t, 1, f.revokes)
}

// A mailbox removed or reconnected while its thread is read keeps the email marked: intake skipped what was read
// with the old grant, so the next run reads the thread again with the mailbox's current connection.
func TestThreadReadAcrossAMailboxChangeIsReadAgain(t *testing.T) {
	f := newRecoveryFixture(t)
	logID := f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	f.thread = []nylas.Message{*f.reply("pthread-lost")}
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	conn, err := f.svc.ConnectionRepo.Get(ctx, f.connID)
	require.NoError(t, err)
	require.NoError(t, patchMailbox(ctx, f.svc.ConnectionRepo, conn, map[string]interface{}{"grant_hash": f.svc.EncryptionService.Hash("newer-grant")}))

	require.True(t, ierr.IsVersionConflict(f.svc.reconcileMailboxThread(ctx, logID)))

	var mark sql.NullString
	require.NoError(t, f.raw.QueryRow(`SELECT pending_provider_thread_id FROM email_logs WHERE id = $1`, logID).Scan(&mark))
	require.True(t, mark.Valid, "still marked, so the thread is read again")

	var threads int
	require.NoError(t, f.raw.QueryRow(`SELECT count(*) FROM email_threads WHERE tenant_id = $1`, f.tenantID).Scan(&threads))
	require.Zero(t, threads, "the sent message read with the old grant is not recorded either")
}

// A message matched by a grant the mailbox gave up before the message was stored is not recorded: the grant is
// re-checked under the mailbox's lock in the transaction that stores it.
func TestMessageOfAGrantTheMailboxNoLongerHoldsIsNotStored(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{pendingThreadColumn: "pthread-lost"})
	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-lost"), false, false))
	threadID, _ := f.threadState(t)
	countMessages := func() int {
		var n int
		require.NoError(t, f.raw.QueryRow(`SELECT count(*) FROM email_logs WHERE email_thread_id = $1`, threadID).Scan(&n))

		return n
	}
	before := countMessages()

	// The match was read before the reconnect; the lock reads the mailbox as it is now, reconnected.
	tenantCtx := types.SetEnvironmentID(types.SetTenantID(ctx, f.tenantID), recoveryEnv)
	conn, err := f.svc.ConnectionRepo.Get(tenantCtx, f.connID)
	require.NoError(t, err)

	newHash := f.svc.EncryptionService.Hash("newer-grant")
	require.NoError(t, patchMailbox(tenantCtx, f.svc.ConnectionRepo, conn, map[string]interface{}{"grant_hash": newHash}))
	svc := *f.svc
	svc.ConnectionRepo = staleGrantMatch{Repository: f.svc.ConnectionRepo, oldHash: f.svc.EncryptionService.Hash(recoveryGrant), newHash: newHash}
	require.NoError(t, svc.recordNylasMessage(ctx, f.reply("pthread-lost"), false, false))
	require.Equal(t, before, countMessages(), "the message read with the old grant was skipped")
}

// patchMailbox writes patch over the stored mailbox's metadata, as a reconnect or removal would.
func patchMailbox(ctx context.Context, repo connection.Repository, conn *connection.Connection, patch map[string]interface{}) error {
	conn.Metadata = lo.Assign(map[string]interface{}{}, conn.Metadata, patch)

	return repo.Update(ctx, conn)
}
