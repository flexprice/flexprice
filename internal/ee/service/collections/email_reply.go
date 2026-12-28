package collections

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/email/emailtypes"
	"github.com/flexprice/flexprice/internal/email/nylas"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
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
	if err := service.RequireCustomerEmailsEnabled(ctx, s.ServiceParams); err != nil {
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

	conn, grantID, err := service.NylasGrant(ctx, s.ServiceParams, thread.connectionID)
	if err != nil {
		return nil, err
	}

	client, err := service.RequireNylasClient(s.ServiceParams)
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
		FromAddress: utils.MapString(conn.Metadata, "email_address"), ReplyTo: utils.MapString(conn.Metadata, "email_address"),
		ToAddresses: []string{thread.recipient}, Subject: thread.subject, Provider: types.EmailProviderNylas,
		DeliveryStatus: types.EmailDeliveryStatusQueued, IdempotencyKey: &idempotencyKey, Metadata: types.Metadata{},
		Direction: types.EmailDirectionOutbound, EmailThreadID: &threadID, ConnectionID: &conn.ID,
		FromName: lo.EmptyableToPtr(utils.MapString(conn.Metadata, "display_name")), BodyText: &bodyText,
		AnsweredEmailLogID: lo.EmptyableToPtr(thread.answeredID), BaseModel: types.GetDefaultBaseModel(ctx),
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

	return s.recordSentReply(ctx, log, threadID, result.ProviderMessageID)
}

// recordSentReply marks a reply Nylas accepted sent, which makes its log a message of the thread, and takes the
// invoice out of Replies unless the customer wrote again after the message it answered.
func (s *reminderService) recordSentReply(ctx context.Context, log *emaillog.EmailLog, threadID, providerMessageID string) (*dto.EmailMessageResponse, error) {
	ctx = context.WithoutCancel(ctx) // Nylas accepted the reply; its record must land even if the request is cancelled
	sentAt := clock.Now()
	sent := emaillog.NewEmailLogBuilder(log).
		WithProviderMessageID(providerMessageID).
		WithSentAt(sentAt).
		WithDeliveryStatus(types.EmailDeliveryStatusSent).
		Build()

	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := lockThreadInvoice(txCtx, s.ServiceParams, threadID); err != nil {
			return err
		}
		// Its copy from the mailbox may have been recorded first; this log is the message now.
		if err := supersedeMailboxCopy(txCtx, s.ServiceParams, threadID, providerMessageID, log.FromAddress); err != nil {
			return err
		}

		if err := s.EmailLogRepo.Update(txCtx, sent); err != nil {
			return err
		}

		if err := touchThread(txCtx, s.ServiceParams, threadID, sentAt); err != nil {
			return err
		}
		// Its own copy is superseded above, so a mailbox answer held while it was sending is the merchant's and applies
		// now, also to customer messages written before it but delivered later. Settling recomputes the state.
		return settleAnswerHeldForConsoleReply(txCtx, s.ServiceParams, threadID, log.FromAddress, log.CreatedAt)
	})
	if err != nil {
		// The log stays queued, so a retry with the same key also says to check the conversation. The cause is
		// logged, not returned, so its own hint cannot take the place of this one.
		s.Logger.Error(ctx, "reply accepted by Nylas but not recorded", "thread_id", threadID, "email_log_id", log.ID, "error", err)

		return nil, ierr.NewError("reply sent but not recorded").
			WithHint("The reply was sent but could not be recorded. Check the conversation before sending it again.").
			Mark(ierr.ErrInternal)
	}

	return replyResponse(sent), nil
}

// replyResponse shows a sent console reply as the thread lists it.
func replyResponse(log *emaillog.EmailLog) *dto.EmailMessageResponse {
	return &dto.EmailMessageResponse{
		ID: log.ID, Direction: string(types.EmailDirectionOutbound), FromAddress: log.FromAddress, FromName: lo.FromPtr(log.FromName),
		ToAddresses: log.ToAddresses, Subject: log.Subject, BodyText: lo.FromPtr(log.BodyText), SentAt: log.SentAt,
	}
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

	if existing.DeliveryStatus != types.EmailDeliveryStatusSent || existing.SentAt == nil {
		hint := "This reply was already attempted and did not go through. Send it again as a new reply."
		if existing.DeliveryStatus == types.EmailDeliveryStatusQueued || replyMayHaveSent(existing) {
			hint = "This reply may already have been sent. Check the conversation before sending it again."
		}

		return nil, ierr.NewError("reply already attempted").WithHint(hint).Mark(ierr.ErrVersionConflict)
	}
	// The sent reply's log is its thread message: it describes what the first attempt sent, even if the retry carried
	// a different body.
	return replyResponse(existing), nil
}

type replyThread struct {
	connectionID     string
	providerThreadID string
	subject          string
	// answeredID is the thread message the reply answers, and replyToMessageID its provider id.
	answeredID       string
	replyToMessageID string
	recipient        string
}

func (s *reminderService) loadReplyThread(ctx context.Context, invoiceID, threadID string) (*replyThread, error) {
	thread, latest, err := replyTarget(ctx, s.ServiceParams, invoiceID, threadID)
	if err != nil {
		return nil, err
	}

	result := replyThread{
		connectionID:     lo.FromPtr(thread.ConnectionID),
		providerThreadID: thread.ProviderThreadID,
		subject:          lo.FromPtr(thread.Subject),
		answeredID:       latest.ID,
		replyToMessageID: lo.FromPtr(latest.ProviderMessageID),
		recipient:        replyRecipient(latest),
	}
	if result.subject != "" && !strings.HasPrefix(strings.ToLower(result.subject), "re:") {
		result.subject = "Re: " + result.subject
	}

	return &result, nil
}

// replyRecipient is where an answer to the thread's latest message goes: for the customer's message, the address they
// asked answers to go to (Reply-To), else who wrote; for the merchant's, whom it was sent to.
func replyRecipient(latest *emaillog.EmailLog) string {
	if latest.Direction == types.EmailDirectionOutbound && len(latest.ToAddresses) > 0 {
		return latest.ToAddresses[0]
	}

	return lo.CoalesceOrEmpty(latest.ReplyTo, latest.FromAddress)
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

// replyMayHaveSentReason starts the status reason of a failed console reply that Nylas may still have sent.
const replyMayHaveSentReason = "the reply may have been sent"

// replyMayHaveSent reports a failed console reply that Nylas may still have sent.
func replyMayHaveSent(l *emaillog.EmailLog) bool {
	return strings.HasPrefix(lo.FromPtr(l.StatusReason), replyMayHaveSentReason)
}

// failReplyMaybeSent marks a console reply failed with a reason saying it may have been sent, cause explaining why.
func failReplyMaybeSent(log *emaillog.EmailLog, cause string) *emaillog.EmailLog {
	return emaillog.NewEmailLogBuilder(log).
		WithDeliveryStatus(types.EmailDeliveryStatusFailed).
		WithStatusReason(replyMayHaveSentReason + ": " + cause).
		Build()
}

// abandonThreadReply records a console reply that did not go through as failed. One Nylas may have accepted says so
// in its reason, so a retry is told to check the conversation first. Either way a mailbox answer recorded while it
// was queued, which waited on it, applies in the same transaction, so if that fails the log stays queued and the
// dispatcher's stalled reply sweep settles it.
func (s *reminderService) abandonThreadReply(ctx context.Context, log *emaillog.EmailLog, threadID string, reached bool, sendErr error) {
	ctx = context.WithoutCancel(ctx) // the send often failed because the request was cancelled; these writes must land
	uncertain := reached && replySendUncertain(sendErr)

	next := emaillog.NewEmailLogBuilder(log).WithDeliveryStatus(types.EmailDeliveryStatusFailed).WithStatusReason(sendErr.Error()).Build()
	if uncertain {
		next = failReplyMaybeSent(log, sendErr.Error())
	}

	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := lockThreadInvoice(txCtx, s.ServiceParams, threadID); err != nil {
			return err
		}

		if err := s.EmailLogRepo.Update(txCtx, next); err != nil {
			return err
		}
		// Its echo, if it arrived while an uncertain send was running, was held for it and applies now, unless the
		// customer wrote after the message it answered.
		if uncertain {
			newer, err := inboundSince(txCtx, s.ServiceParams, threadID, lo.FromPtr(log.AnsweredEmailLogID), log.FromAddress)
			if err != nil || newer {
				return err
			}
		}

		return settleAnswerHeldForConsoleReply(txCtx, s.ServiceParams, threadID, log.FromAddress, log.CreatedAt)
	})
	if err != nil {
		s.Logger.Error(ctx, "failed to record a console reply that did not go through", "thread_id", threadID, "email_log_id", log.ID, "uncertain", uncertain, "error", err)
	}
}

// replySendUncertain reports a send error after which Nylas may still have sent the reply: anything but a rejection
// (4xx) or a rate limit, which send nothing.
func replySendUncertain(err error) bool {
	return !(nylas.IsRateLimited(err) || ierr.IsNotFound(err) || ierr.IsInvalidOperation(err) || ierr.IsValidation(err))
}

// sendThreadReply sends holding the mailbox's shared lock, as the reminder worker does: removing the mailbox waits for
// a reply already going out, and a reply after the removal is refused rather than sent from a mailbox that is gone.
// reached reports whether Nylas was called, so a failure before that is known to have sent nothing.
func (s *reminderService) sendThreadReply(ctx context.Context, client *nylas.Client, connectionID, grantID string, email emailtypes.OutboundEmail, replyTo string) (result emailtypes.SendResult, reached bool, err error) {
	var sendErr error

	sent := false
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		live, err := service.MailboxHoldsGrant(txCtx, s.ServiceParams, connectionID, s.EncryptionService.Hash(grantID), false)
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
