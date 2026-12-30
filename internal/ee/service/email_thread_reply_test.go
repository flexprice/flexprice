package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/errors"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/email/emailtypes"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/nylas"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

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

// stalledDB never hands out a connection, as a writer pool exhausted by other work; it gives up only when ctx does.
type stalledDB struct {
	postgres.IClient
}

func (stalledDB) WithTx(ctx context.Context, _ func(context.Context) error) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(5 * time.Second):
		return errors.New("still waiting for a connection")
	}
}

// Recording a reply's outcome outlives the request, but not an exhausted writer pool: it gives up after its own
// deadline, so the reply slot it holds is freed for the next reply.
func TestReplyOutcomeRecordingGivesUpOnAnExhaustedPool(t *testing.T) {
	wait := replyRecordWait
	replyRecordWait = 50 * time.Millisecond

	t.Cleanup(func() { replyRecordWait = wait })

	svc := &emailThreadService{ServiceParams{DB: stalledDB{}, Logger: logger.NewNoopLogger()}}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel() // the client went away while the reply was sending

	log := &emaillog.EmailLog{ID: "elog_1", FromAddress: "ar@flex.test", AnsweredEmailLogID: lo.ToPtr("elog_0")}
	for name, record := range map[string]func(){
		"sent":   func() { _, _ = svc.recordSentReply(cancelled, log, "thr_1", "msg-1") },
		"failed": func() { svc.abandonThreadReply(cancelled, log, "thr_1", true, context.Canceled) },
	} {
		start := time.Now()
		record()
		require.Less(t, time.Since(start), 2*time.Second, "%s: the recording waited on the pool past its deadline", name)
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
	require.True(t, ierr.IsInvalidOperation(err), "a thread without a mailbox is refused: %v", err)
}

// Console replies hold a writer connection while they send, so only a few send at once; one beyond that waits for a
// slot and, if none frees up, is refused before its log exists, so the same key can be sent again.
func TestReplyToThread_SendsAreBoundedPerProcess(t *testing.T) {
	_, svc, ctx := replyFixture(t)
	wait := replySendWait
	replySendWait = time.Millisecond

	t.Cleanup(func() { replySendWait = wait })

	for range cap(replySendSlots) {
		replySendSlots <- struct{}{} // every slot is taken by a reply already sending

		t.Cleanup(func() { <-replySendSlots })
	}

	_, err := svc.ReplyToThread(ctx, "inv_1", "thr_1", "key-1", &dto.SendEmailThreadReplyRequest{BodyText: "We will look into it."})
	require.True(t, ierr.IsServiceUnavailable(err), "refused for a retry: %v", err)

	sum := sha256.Sum256([]byte("key-1"))
	replayed, err := svc.replayThreadReply(ctx, "inv_1", "reply:thr_1:"+hex.EncodeToString(sum[:16]))
	require.NoError(t, err, "no log is left, so the same key can be sent again")
	require.Nil(t, replayed)

	<-replySendSlots // one reply finishes

	replySendWait = wait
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
