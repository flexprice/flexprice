package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/email/emailtypes"
	"github.com/flexprice/flexprice/internal/email/nylas"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

func (s *reminderService) ReplyToThread(ctx context.Context, invoiceID, threadID, idempotencyKey string, req *dto.SendEmailThreadReplyRequest) (*dto.EmailMessageResponse, error) {
	if err := requireCollectionsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}
	bodyText, idempotencyKey, err := validateThreadReply(threadID, idempotencyKey, req)
	if err != nil {
		return nil, err
	}
	if replayed, err := s.replayThreadReply(ctx, invoiceID, idempotencyKey); replayed != nil || err != nil {
		return replayed, err
	}
	// Checked after the replay, so retrying a reply that already went out still returns it.
	if err := requireCustomerEmailsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}
	// As for reminders: without the webhook secret the customer's answer to this reply could not be received.
	if s.Config.Email.Nylas.WebhookSecret == "" {
		return nil, ierr.NewError("mailbox replies cannot be received").
			WithHint("Set the Nylas webhook secret so the customer's answer reaches this conversation").
			Mark(ierr.ErrInvalidOperation)
	}
	// Each send holds a writer connection for the provider call, so only a few run at once in a process. Taken
	// before the log exists, so a reply refused here leaves nothing behind and can be retried with the same key.
	release, err := acquireReplySendSlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	thread, err := s.loadReplyThread(ctx, invoiceID, threadID)
	if err != nil {
		return nil, err
	}
	if thread.connectionID == "" {
		return nil, ierr.NewError("thread mailbox is unavailable").WithHint("Reconnect the mailbox used by this conversation").Mark(ierr.ErrInvalidOperation)
	}
	conn, grantID, err := nylasGrant(ctx, s.ServiceParams, thread.connectionID)
	if err != nil {
		return nil, err
	}
	client, err := nylasClient(s.ServiceParams)
	if err != nil {
		return nil, err
	}
	inv, err := s.InvoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		return nil, err
	}
	log := &emaillog.EmailLog{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG), EnvironmentID: types.GetEnvironmentID(ctx),
		EntityType: types.SystemEntityTypeInvoice, EntityID: invoiceID, CustomerID: inv.CustomerID,
		TemplateKey: types.EmailTemplateDunningReply, Trigger: types.EmailTriggerManual,
		FromAddress: metadataString(conn.Metadata, "email_address"), ReplyTo: metadataString(conn.Metadata, "email_address"),
		ToAddresses: []string{thread.recipient}, Subject: thread.subject, Provider: types.EmailProviderNylas,
		DeliveryStatus: types.EmailDeliveryStatusQueued, IdempotencyKey: &idempotencyKey,
		Metadata: types.Metadata{"thread_id": threadID, emailMetaAnsweredMessage: thread.replyToMessageID}, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	if replayed, err := s.reserveThreadReply(ctx, invoiceID, log); replayed != nil || err != nil {
		return replayed, err
	}
	result, reached, sendErr := s.sendThreadReply(ctx, client, conn.ID, grantID, emailtypes.OutboundEmail{
		IdempotencyKey: idempotencyKey, From: log.FromAddress, ReplyTo: log.ReplyTo,
		To: []string{thread.recipient}, Subject: thread.subject, Text: bodyText,
	}, thread.replyToMessageID)
	if sendErr != nil {
		s.abandonThreadReply(ctx, log, threadID, reached, sendErr)
		return nil, sendErr
	}
	return s.recordSentReply(ctx, log, thread, conn, threadID, bodyText, result.ProviderMessageID)
}

// recordSentReply stores a reply Nylas accepted and marks its log sent, taking the invoice out of Replies unless the
// customer wrote again after the message it answered.
func (s *reminderService) recordSentReply(ctx context.Context, log *emaillog.EmailLog, thread *replyThread, conn *connection.Connection, threadID, bodyText, providerMessageID string) (*dto.EmailMessageResponse, error) {
	ctx = context.WithoutCancel(ctx) // Nylas accepted the reply; its record must land even if the request is cancelled
	sentAt := clock.Now()
	log.ProviderMessageID = &providerMessageID
	log.SentAt = &sentAt
	log.DeliveryStatus = types.EmailDeliveryStatusSent
	var messageID string
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := lockThreadInvoice(txCtx, s.ServiceParams, threadID); err != nil {
			return err
		}
		var err error
		messageID, _, err = insertEmailMessage(txCtx, s.ServiceParams, emailMessageRow{
			ThreadID: threadID, Direction: "outbound", ProviderMessageID: providerMessageID,
			FromAddress: log.FromAddress, FromName: metadataString(conn.Metadata, "display_name"),
			ToAddresses: []string{thread.recipient}, Subject: thread.subject,
			BodyText: bodyText, SentAt: sentAt,
		})
		if err != nil {
			return err
		}
		// Answering the customer takes the invoice out of Replies, unless they wrote again after the message answered.
		newer, err := inboundSince(txCtx, s.ServiceParams, threadID, thread.replyToMessageID, metadataString(conn.Metadata, "email_address"))
		if err != nil {
			return err
		}
		if !newer {
			if err := setThreadReplyState(txCtx, s.ServiceParams, threadID, false, sentAt); err != nil {
				return err
			}
		}
		log.Metadata["email_message_id"] = messageID
		return s.EmailLogRepo.Update(txCtx, log)
	})
	if err != nil {
		// The log stays queued, so a retry with the same key also says to check the conversation. The cause is
		// logged, not returned, so its own hint cannot take the place of this one.
		s.Logger.Error(ctx, "reply accepted by Nylas but not recorded", "thread_id", threadID, "email_log_id", log.ID, "error", err)
		return nil, ierr.NewError("reply sent but not recorded").
			WithHint("The reply was sent but could not be recorded. Check the conversation before sending it again.").
			Mark(ierr.ErrInternal)
	}
	return &dto.EmailMessageResponse{ID: messageID, Direction: "outbound", FromAddress: log.FromAddress, FromName: metadataString(conn.Metadata, "display_name"), ToAddresses: []string{thread.recipient}, Subject: thread.subject, BodyText: bodyText, SentAt: &sentAt}, nil
}

// reserveThreadReply creates the reply's log before it is sent. When a concurrent request with the same key created
// it first, the reply is answered as that request's retry would be, so it is never sent twice.
func (s *reminderService) reserveThreadReply(ctx context.Context, invoiceID string, log *emaillog.EmailLog) (*dto.EmailMessageResponse, error) {
	err := s.EmailLogRepo.Create(ctx, log)
	if ierr.IsAlreadyExists(err) {
		return s.replayThreadReply(ctx, invoiceID, *log.IdempotencyKey)
	}
	return nil, err
}

// replayThreadReply answers a retried reply with the message its first attempt sent, or nil when the key is new.
// A first attempt that failed or is still in flight is refused rather than sent twice.
func (s *reminderService) replayThreadReply(ctx context.Context, invoiceID, key string) (*dto.EmailMessageResponse, error) {
	existing, err := s.EmailLogRepo.GetByIdempotencyKey(types.WithForceWriter(ctx), key)
	if ierr.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Keys share one space with invoice emails, whose keys clients choose; only this thread's reply is replayed.
	if existing.TemplateKey != types.EmailTemplateDunningReply {
		return nil, ierr.NewError("idempotency key used for another email").
			WithHint("This idempotency key was already used for a different email; send with a new key").
			Mark(ierr.ErrVersionConflict)
	}
	// The key is scoped to the thread; a retry naming another invoice is not shown this thread's reply.
	if existing.EntityID != invoiceID {
		return nil, ierr.NewError("email thread not found").WithHint("The conversation was not found for this invoice").Mark(ierr.ErrNotFound)
	}
	if existing.DeliveryStatus != types.EmailDeliveryStatusSent || existing.Metadata["email_message_id"] == "" {
		hint := "This reply was already attempted and did not go through. Send it again as a new reply."
		if existing.DeliveryStatus == types.EmailDeliveryStatusQueued {
			hint = "This reply may already have been sent. Check the conversation before sending it again."
		}
		return nil, ierr.NewError("reply already attempted").WithHint(hint).Mark(ierr.ErrVersionConflict)
	}
	// Describe the message the first attempt sent, even if the retry carried a different body.
	messageID := existing.Metadata["email_message_id"]
	rows, err := s.DB.Writer(ctx).QueryContext(ctx, `
		SELECT body_text, COALESCE(headers->>'from_name', '') FROM email_messages
		WHERE id = $1 AND tenant_id = $2 AND environment_id = $3`,
		messageID, types.GetTenantID(ctx), types.GetEnvironmentID(ctx))
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to read the sent reply").Mark(ierr.ErrDatabase)
	}
	defer rows.Close()
	var storedBody, fromName string
	if rows.Next() {
		if err := rows.Scan(&storedBody, &fromName); err != nil {
			return nil, ierr.WithError(err).WithHint("Failed to read the sent reply").Mark(ierr.ErrDatabase)
		}
	} else if err := rows.Err(); err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to read the sent reply").Mark(ierr.ErrDatabase)
	} else {
		return nil, ierr.NewError("sent reply not found").WithHint("The reply sent with this key could not be found").Mark(ierr.ErrNotFound)
	}
	return &dto.EmailMessageResponse{
		ID: messageID, Direction: "outbound", FromAddress: existing.FromAddress, FromName: fromName,
		ToAddresses: existing.ToAddresses, Subject: existing.Subject, BodyText: storedBody, SentAt: existing.SentAt,
	}, nil
}

type replyThread struct {
	connectionID     string
	providerThreadID string
	subject          string
	replyToMessageID string
	recipient        string
}

func (s *reminderService) loadReplyThread(ctx context.Context, invoiceID, threadID string) (*replyThread, error) {
	var result replyThread
	var subject sql.NullString
	var connectionID sql.NullString
	var providerMessageID, direction, fromAddress sql.NullString
	var toRaw []byte
	rows, err := s.DB.Reader(ctx).QueryContext(ctx, `
		SELECT t.connection_id, t.provider_thread_id, t.subject, m.provider_message_id, m.direction, m.from_address, m.to_addresses
		FROM email_threads t
		LEFT JOIN connections mb ON mb.id = t.connection_id AND mb.tenant_id = t.tenant_id AND mb.environment_id = t.environment_id
		-- The reply answers the latest message, skipping one that claims the mailbox as sender without having been
		-- sent by it: its recipients were chosen by whoever forged it.
		JOIN LATERAL (SELECT provider_message_id, direction, from_address, to_addresses FROM email_messages
		             WHERE thread_id = t.id AND status = 'published'
		               AND NOT (direction = 'inbound' AND lower(from_address) = lower(coalesce(mb.metadata->>'email_address', '')))
		             ORDER BY sent_at DESC NULLS LAST, created_at DESC LIMIT 1) m ON TRUE
		WHERE t.invoice_id = $1 AND t.id = $2 AND t.tenant_id = $3 AND t.environment_id = $4
		  AND t.status = 'published'`,
		invoiceID, threadID, types.GetTenantID(ctx), types.GetEnvironmentID(ctx))
	if err == nil {
		defer rows.Close()
		if rows.Next() {
			err = rows.Scan(&connectionID, &result.providerThreadID, &subject, &providerMessageID, &direction, &fromAddress, &toRaw)
		} else if rows.Err() != nil {
			err = rows.Err()
		} else {
			err = sql.ErrNoRows
		}
	}
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, ierr.NewError("email thread not found").WithHint("This invoice has no matching email thread").Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).WithHint("Could not load the email thread").Mark(ierr.ErrDatabase)
	}
	result.connectionID = connectionID.String
	result.subject = subject.String
	if result.subject != "" && !strings.HasPrefix(strings.ToLower(result.subject), "re:") {
		result.subject = "Re: " + result.subject
	}
	result.replyToMessageID = providerMessageID.String
	var recipients []string
	if json.Unmarshal(toRaw, &recipients) == nil && direction.String == "outbound" && len(recipients) > 0 {
		result.recipient = recipients[0]
	} else {
		result.recipient = fromAddress.String
	}
	return &result, nil
}

// inboundSince reports whether the customer's message was recorded in the thread after the answered one. Messages
// claiming the mailbox as sender are not the customer's. Run under the invoice's lock, which recording also takes.
func inboundSince(ctx context.Context, p ServiceParams, threadID, answeredProviderID, mailbox string) (bool, error) {
	rows, err := p.DB.Writer(ctx).QueryContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM email_messages n
			WHERE n.tenant_id = $1 AND n.environment_id = $2 AND n.thread_id = $3 AND n.status = 'published'
			  AND n.direction = 'inbound' AND lower(n.from_address) <> lower($5)
			  AND n.created_at > COALESCE((
				SELECT a.created_at FROM email_messages a
				WHERE a.tenant_id = $1 AND a.environment_id = $2 AND a.thread_id = $3 AND a.provider_message_id = $4
				LIMIT 1), '-infinity'))`,
		types.GetTenantID(ctx), types.GetEnvironmentID(ctx), threadID, answeredProviderID, mailbox)
	if err != nil {
		return false, ierr.WithError(err).WithHint("Failed to check the email thread for newer replies").Mark(ierr.ErrDatabase)
	}
	defer rows.Close()
	var newer bool
	if rows.Next() {
		if err := rows.Scan(&newer); err != nil {
			return false, ierr.WithError(err).WithHint("Failed to check the email thread for newer replies").Mark(ierr.ErrDatabase)
		}
	}
	if err := rows.Err(); err != nil {
		return false, ierr.WithError(err).WithHint("Failed to check the email thread for newer replies").Mark(ierr.ErrDatabase)
	}
	return newer, nil
}

// validateThreadReply returns the trimmed reply text and the stored idempotency key: scoped to the thread so a
// client key cannot collide with another email's key, and hashed to fit the column.
func validateThreadReply(threadID, idempotencyKey string, req *dto.SendEmailThreadReplyRequest) (string, string, error) {
	bodyText := strings.TrimSpace(req.BodyText)
	if bodyText == "" || len([]rune(bodyText)) > 50000 {
		return "", "", ierr.NewError("invalid reply body").WithHint("body_text must contain 1 to 50000 characters").Mark(ierr.ErrValidation)
	}
	if idempotencyKey == "" || len(idempotencyKey) > 128 {
		return "", "", ierr.NewError("idempotency key required").WithHint("Send an idempotency_key (or Idempotency-Key header) of up to 128 characters").Mark(ierr.ErrValidation)
	}
	sum := sha256.Sum256([]byte(idempotencyKey))
	return bodyText, "reply:" + threadID + ":" + hex.EncodeToString(sum[:16]), nil
}

// abandonThreadReply records a console reply that did not go through. One Nylas may have accepted stays queued and
// marked uncertain, so it is not offered for sending again; a definite failure is marked failed. Either way a mailbox
// answer recorded while it was queued, which waited on it, applies.
func (s *reminderService) abandonThreadReply(ctx context.Context, log *emaillog.EmailLog, threadID string, reached bool, sendErr error) {
	ctx = context.WithoutCancel(ctx) // the send often failed because the request was cancelled; these writes must land
	if reached && replySendUncertain(sendErr) {
		uncertain := *log
		uncertain.Metadata = lo.Assign(types.Metadata{}, log.Metadata, types.Metadata{emailMetaSendUncertain: "true"})
		if err := s.EmailLogRepo.Update(ctx, &uncertain); err != nil {
			s.Logger.Error(ctx, "failed to mark a console reply as possibly sent", "thread_id", threadID, "error", err)
			return
		}
		// Its echo, if it arrived while the send was running, was held for it; with the send over it applies now,
		// unless the customer wrote after the message it answered.
		if err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
			if err := lockThreadInvoice(txCtx, s.ServiceParams, threadID); err != nil {
				return err
			}
			newer, err := inboundSince(txCtx, s.ServiceParams, threadID, log.Metadata[emailMetaAnsweredMessage], log.FromAddress)
			if err != nil || newer {
				return err
			}
			return settleAnswerHeldForConsoleReply(txCtx, s.ServiceParams, threadID, log.FromAddress, log.CreatedAt)
		}); err != nil {
			s.Logger.Error(ctx, "failed to settle the reply state after an uncertain reply", "thread_id", threadID, "error", err)
		}
		return
	}
	failed := emaillog.NewEmailLogBuilder(log).WithDeliveryStatus(types.EmailDeliveryStatusFailed).WithStatusReason(sendErr.Error()).Build()
	if err := s.EmailLogRepo.Update(ctx, failed); err != nil {
		return
	}
	if err := settleAnswerHeldForConsoleReply(ctx, s.ServiceParams, threadID, log.FromAddress, log.CreatedAt); err != nil {
		s.Logger.Error(ctx, "failed to settle the reply state after a failed reply", "thread_id", threadID, "error", err)
	}
}

// replySendUncertain reports a send error after which Nylas may still have sent the reply: anything but a rejection
// (4xx) or a rate limit, which send nothing.
func replySendUncertain(err error) bool {
	return !(nylas.IsRateLimited(err) || ierr.IsNotFound(err) || ierr.IsInvalidOperation(err) || ierr.IsValidation(err))
}

// sendThreadReply sends while share-locking the mailbox, as the reminder worker does: removing the mailbox waits for
// a reply already going out, and a reply after the removal is refused rather than sent from a mailbox that is gone.
// reached reports whether Nylas was called, so a failure before that is known to have sent nothing.
func (s *reminderService) sendThreadReply(ctx context.Context, client *nylas.Client, connectionID, grantID string, email emailtypes.OutboundEmail, replyTo string) (result emailtypes.SendResult, reached bool, err error) {
	var sendErr error
	sent := false
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		live, err := s.ConnectionRepo.HoldsGrantForShare(txCtx, connectionID, s.EncryptionService.Hash(grantID))
		if err != nil {
			return err
		}
		if !live {
			sendErr = ierr.NewError("thread mailbox is unavailable").
				WithHint("The mailbox used by this conversation was removed or reconnected; reconnect it to reply").
				Mark(ierr.ErrInvalidOperation)
			return nil
		}
		reached = true
		result, sendErr = client.Send(ctx, grantID, email, replyTo)
		sent = sendErr == nil
		return nil
	})
	switch {
	case sent:
		// Out already: a failed commit of this read-only lock does not undo it.
		return result, true, nil
	case sendErr != nil && !replySendUncertain(sendErr):
		return result, reached, sendErr
	case sendErr != nil:
		return result, reached, ierr.WithError(sendErr).
			WithHint("The reply may have been sent. Check the conversation before sending it again.").
			Mark(ierr.ErrServiceUnavailable)
	default:
		return result, reached, err
	}
}

// replySendSlots bounds the console replies sending at once in this process, leaving the rest of the writer pool to
// other work; replySendWait is how long a reply waits for a slot before it is refused for a retry.
var (
	replySendSlots = make(chan struct{}, 3)
	replySendWait  = 10 * time.Second
)

func acquireReplySendSlot(ctx context.Context) (func(), error) {
	timer := time.NewTimer(replySendWait)
	defer timer.Stop()
	select {
	case replySendSlots <- struct{}{}:
		return func() { <-replySendSlots }, nil
	case <-ctx.Done():
		return nil, ierr.WithError(ctx.Err()).WithHint("The reply was not sent").Mark(ierr.ErrServiceUnavailable)
	case <-timer.C:
		return nil, ierr.NewError("too many replies being sent").
			WithHint("Other replies are being sent right now; try again in a moment").
			Mark(ierr.ErrServiceUnavailable)
	}
}
