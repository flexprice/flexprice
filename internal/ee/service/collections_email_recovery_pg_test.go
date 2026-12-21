package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/email/emailtypes"
	"github.com/flexprice/flexprice/internal/email/nylas"
	ierr "github.com/flexprice/flexprice/internal/errors"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

// recoveryFixture is a tenant with one connected mailbox in a real database, and a fake Nylas that serves the
// mailbox's sent message.
type recoveryFixture struct {
	raw      *sql.DB
	svc      *reminderService
	tenantID string
	connID   string
}

const (
	recoveryEnv   = "env_recover"
	recoveryGrant = "grant-recover"
)

func newRecoveryFixture(t *testing.T) *recoveryFixture {
	t.Helper()
	raw, db, log := realPostgres(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v3/grants/"+recoveryGrant+"/messages/msg-out" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": nylas.Message{
			ID: "msg-out", GrantID: recoveryGrant, ThreadID: "pthread-lost", Subject: "Invoice INV-1 is past due",
			From: []nylas.Address{{Email: "ar@flex.test"}}, To: []nylas.Address{{Email: "ap@acme.test"}},
			Body: "Please let us know when to expect payment.", Date: time.Now().Add(-time.Hour).Unix(),
		}})
	}))
	t.Cleanup(srv.Close)

	cfg := &config.Configuration{}
	cfg.Secrets.EncryptionKey = "recovery-test-key"
	cfg.Email.Nylas.APIKey, cfg.Email.Nylas.BaseURL = "key", srv.URL
	enc, err := security.NewEncryptionService(cfg, log)
	require.NoError(t, err)
	f := &recoveryFixture{
		raw: raw, tenantID: types.GenerateUUIDWithPrefix("tenant"), connID: types.GenerateUUIDWithPrefix("conn"),
		svc: &reminderService{ServiceParams: ServiceParams{
			DB: db, Logger: log, Config: cfg, EncryptionService: enc, EmailLogRepo: entrepo.NewEmailLogRepository(db, log),
		}},
	}
	meta, err := json.Marshal(map[string]string{"grant_hash": enc.Hash(recoveryGrant), "email_address": "ar@flex.test"})
	require.NoError(t, err)
	_, err = raw.Exec(`INSERT INTO connections (id, tenant_id, environment_id, name, provider_type, metadata, created_at, updated_at)
		VALUES ($1, $2, $3, 'AR mailbox', 'nylas', $4, now(), now())`, f.connID, f.tenantID, recoveryEnv, string(meta))
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, table := range []string{"email_messages", "email_threads", "collection_cases", "email_logs", "connections"} {
			_, _ = raw.Exec(`DELETE FROM `+table+` WHERE tenant_id = $1`, f.tenantID)
		}
	})
	return f
}

// emailLog inserts a mailbox email of the fixture's mailbox with the given status and extra metadata.
func (f *recoveryFixture) emailLog(t *testing.T, status types.EmailDeliveryStatus, extra map[string]string) string {
	t.Helper()
	id := types.GenerateUUIDWithPrefix("elog")
	meta := map[string]string{emailMetaNylasConnectionID: f.connID}
	for k, v := range extra {
		meta[k] = v
	}
	raw, err := json.Marshal(meta)
	require.NoError(t, err)
	_, err = f.raw.Exec(`INSERT INTO email_logs (id, tenant_id, environment_id, entity_type, entity_id, customer_id, template_key, trigger,
		from_address, reply_to, to_addresses, subject, provider, provider_message_id, delivery_status, sent_at, metadata, created_at, updated_at)
		VALUES ($1, $2, $3, 'invoice', 'inv_recover', 'cust_1', 'invoice_payment_reminder', 'manual',
		'ar@flex.test', 'ar@flex.test', '["ap@acme.test"]', 'Invoice INV-1 is past due', 'nylas', 'msg-out', $4, now() - interval '1 hour', $5, now(), now())`,
		id, f.tenantID, recoveryEnv, string(status), string(raw))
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
	logID := f.emailLog(t, types.EmailDeliveryStatusSent, map[string]string{emailMetaUnrecordedThread: "pthread-lost"})

	require.NoError(t, f.svc.recordNylasMessage(context.Background(), f.reply("pthread-lost"), false, false))

	var directions []string
	rows, err := f.raw.Query(`SELECT m.direction FROM email_messages m JOIN email_threads t ON t.id = m.thread_id
		WHERE t.tenant_id = $1 AND t.provider_thread_id = 'pthread-lost' ORDER BY m.sent_at`, f.tenantID)
	require.NoError(t, err)
	for rows.Next() {
		var d string
		require.NoError(t, rows.Scan(&d))
		directions = append(directions, d)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []string{"outbound", "inbound"}, directions, "the sent email, then the customer's reply")

	var mark, threadID sql.NullString
	require.NoError(t, f.raw.QueryRow(`SELECT metadata->>'nylas_unrecorded_thread', metadata->>'email_thread_id' FROM email_logs WHERE id = $1`,
		logID).Scan(&mark, &threadID))
	require.False(t, mark.Valid, "recovered once; later messages match the thread directly")
	require.True(t, threadID.Valid)

	var replied bool
	require.NoError(t, f.raw.QueryRow(`SELECT case_status = 'paused' FROM collection_cases WHERE tenant_id = $1 AND invoice_id = 'inv_recover'`,
		f.tenantID).Scan(&replied))
	require.True(t, replied, "the reply pauses the case")

	// A second message in the thread matches it without another recovery.
	require.NoError(t, f.svc.recordNylasMessage(context.Background(), f.reply("pthread-lost"), false, false))
	var n int
	require.NoError(t, f.raw.QueryRow(`SELECT count(*) FROM email_threads WHERE tenant_id = $1`, f.tenantID).Scan(&n))
	require.Equal(t, 1, n)
}

// A message in an unknown thread while a send from the same mailbox is still being recorded is redelivered by
// Nylas, not dropped; once that send is old, or with none in flight, such messages are ignored.
func TestMessageInAnUnknownThreadWaitsOnlyForASendBeingRecorded(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()

	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-other"), false, false), "unrelated mail is ignored")

	logID := f.emailLog(t, types.EmailDeliveryStatusQueued, map[string]string{emailMetaKeyFirstUsed: time.Now().UTC().Format(time.RFC3339)})
	err := f.svc.recordNylasMessage(ctx, f.reply("pthread-other"), false, false)
	require.True(t, ierr.IsServiceUnavailable(err), "asks Nylas to deliver it again: %v", err)

	_, err = f.raw.Exec(`UPDATE email_logs SET metadata = jsonb_set(metadata, '{nylas_key_first_used_at}', to_jsonb($2::text)) WHERE id = $1`,
		logID, time.Now().Add(-2*mailboxSendInFlight).UTC().Format(time.RFC3339))
	require.NoError(t, err)
	require.NoError(t, f.svc.recordNylasMessage(ctx, f.reply("pthread-other"), false, false), "a send stuck that long is not waited on")
}

// A mailbox email Nylas accepted whose thread cannot be recorded, even on the retry, is marked sent with its provider
// thread, and the customer's reply then records the thread instead of being dropped.
func TestSentEmailWhoseThreadCannotBeRecordedIsRecoveredByTheReply(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), f.tenantID), recoveryEnv)
	logID := f.emailLog(t, types.EmailDeliveryStatusQueued, nil)
	p := f.svc.ServiceParams
	p.EmailLogRepo = entrepo.NewEmailLogRepository(p.DB, p.Logger)
	notify := NewEmailNotificationService(p).(*emailNotificationService)

	// Recording fails on both attempts: the thread names a mailbox row that does not exist.
	send := &mailboxSend{conn: &connection.Connection{ID: "conn_missing"}, composed: &composedEmail{}}
	res := emailtypes.SendResult{ProviderMessageID: "msg-out", ProviderThreadID: "pthread-lost"}
	notify.recordAfterFailedRecording(ctx, logID, send, res, errors.New("first recording failed"))

	var status string
	var mark sql.NullString
	require.NoError(t, f.raw.QueryRow(`SELECT delivery_status, metadata->>'nylas_unrecorded_thread' FROM email_logs WHERE id = $1`, logID).
		Scan(&status, &mark))
	require.Equal(t, string(types.EmailDeliveryStatusSent), status, "never sent twice")
	require.Equal(t, "pthread-lost", mark.String, "the thread is remembered for the reply")

	require.NoError(t, f.svc.recordNylasMessage(context.Background(), f.reply("pthread-lost"), false, false))
	var n int
	require.NoError(t, f.raw.QueryRow(`SELECT count(*) FROM email_messages WHERE tenant_id = $1`, f.tenantID).Scan(&n))
	require.Equal(t, 2, n, "the sent email and the reply are both in the recovered thread")
}
