package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cockroachdb/errors"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/email/emailtypes"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/nylas"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
)

func (s *emailThreadService) ReplyToThread(ctx context.Context, invoiceID, threadID, idempotencyKey string, req *dto.SendEmailThreadReplyRequest) (*dto.EmailMessageResponse, error) {
	bodyText, idempotencyKey, err := validateThreadReply(threadID, idempotencyKey, req)
	if err != nil {
		return nil, err
	}

	if replayed, err := s.replayThreadReply(ctx, invoiceID, idempotencyKey); replayed != nil || err != nil {
		return replayed, err
	}
	// Checked after the replay, so retrying a reply that already went out still returns it.
	if err := NewEmailNotificationService(s.ServiceParams).RequireCustomerEmailsEnabled(ctx); err != nil {
		return nil, err
	}
	// As for reminders: without the webhook secret the customer's answer to this reply could not be received.
	if s.Config.Email.Nylas.WebhookSecret == "" {
		return nil, ierr.NewError("mailbox replies cannot be received").
			WithHint("Set the Nylas webhook secret so the customer's answer reaches this conversation").
			Mark(ierr.ErrInvalidOperation)
	}
	// Each send holds a writer connection; taken before the log exists so a refusal can be retried with the same key.
	release, err := acquireReplySendSlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	thread, err := s.loadReplyThread(ctx, invoiceID, threadID)
	if err != nil {
		return nil, err
	}

	// The send and everything after it run in the invoice's billing entity scope, as a reminder's do.
	ctx, err = NewBillingEntityService(s.ServiceParams).ScopeToInvoice(ctx, invoiceID)
	if err != nil {
		return nil, err
	}

	conn, grantID, err := s.replyMailbox(ctx, thread.connectionID)
	if err != nil {
		return nil, err
	}

	client, err := requireNylasClient(s.NylasClient)
	if err != nil {
		return nil, err
	}

	inv, err := s.InvoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		return nil, err
	}

	log := &emaillog.EmailLog{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG),
		EnvironmentID:      types.GetEnvironmentID(ctx),
		EntityType:         types.SystemEntityTypeInvoice,
		EntityID:           invoiceID,
		CustomerID:         inv.CustomerID,
		TemplateKey:        types.EmailTemplateDunningReply,
		Trigger:            types.EmailTriggerManual,
		FromAddress:        utils.MapString(conn.Metadata, types.MailboxMetaEmailAddress),
		ReplyTo:            utils.MapString(conn.Metadata, types.MailboxMetaEmailAddress),
		ToAddresses:        []string{thread.recipient},
		Subject:            thread.subject,
		Provider:           types.EmailProviderNylas,
		DeliveryStatus:     types.EmailDeliveryStatusQueued,
		IdempotencyKey:     &idempotencyKey,
		Metadata:           types.Metadata{},
		Direction:          types.EmailDirectionOutbound,
		EmailThreadID:      &threadID,
		ConnectionID:       &conn.ID,
		FromName:           lo.EmptyableToPtr(utils.MapString(conn.Metadata, types.MailboxMetaDisplayName)),
		BodyText:           &bodyText,
		AnsweredEmailLogID: lo.EmptyableToPtr(thread.answeredID),
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	if replayed, err := s.reserveThreadReply(ctx, invoiceID, log); replayed != nil || err != nil {
		return replayed, err
	}

	result, reached, sendErr := s.sendThreadReply(ctx, client, conn.ID, grantID, emailtypes.OutboundEmail{
		IdempotencyKey: idempotencyKey,
		From:           log.FromAddress,
		ReplyTo:        log.ReplyTo,
		To:             []string{thread.recipient},
		Subject:        thread.subject,
		Text:           bodyText,
		Headers:        map[string]string{consoleReplyHeader: log.ID},
	}, thread.replyToMessageID)
	if sendErr != nil {
		s.abandonThreadReply(ctx, log, threadID, reached, sendErr)
		return nil, sendErr
	}

	return s.recordSentReply(ctx, log, threadID, result.ProviderMessageID)
}

func (s *emailThreadService) recordSentReply(ctx context.Context, log *emaillog.EmailLog, threadID, providerMessageID string) (*dto.EmailMessageResponse, error) {
	// Nylas accepted the reply; its record must land even if the request is cancelled.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), replyRecordWait)
	defer cancel()

	sentAt := clock.Now()
	sent := emaillog.NewEmailLogBuilder(log).
		WithProviderMessageID(providerMessageID).
		WithSentAt(sentAt).
		WithDeliveryStatus(types.EmailDeliveryStatusSent).
		Build()

	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.lockThreadInvoice(txCtx, threadID); err != nil {
			return err
		}
		if err := s.supersedeMailboxCopy(txCtx, threadID, providerMessageID, log.FromAddress); err != nil {
			return err
		}

		if err := s.EmailLogRepo.Update(txCtx, sent); err != nil {
			return err
		}
		// A mailbox answer held while this was sending is the merchant's now that its own copy is superseded.
		return s.settleAnswerHeldForConsoleReply(txCtx, threadID, log.FromAddress)
	})
	if err != nil {
		// Logged, not returned, so the cause's hint cannot replace "check the conversation".
		s.Logger.Error(ctx, "reply accepted by Nylas but not recorded", "thread_id", threadID, "email_log_id", log.ID, "error", err)

		return nil, ierr.NewError("reply sent but not recorded").
			WithHint("The reply was sent but could not be recorded. Check the conversation before sending it again.").
			Mark(ierr.ErrInternal)
	}

	return replyResponse(sent), nil
}

// replyMailbox is the thread's mailbox and its grant, refused unless the mailbox is in the billing entity scope of ctx,
// the invoice's, where a reminder picks its mailbox.
func (s *emailThreadService) replyMailbox(ctx context.Context, connectionID string) (*connection.Connection, string, error) {
	if connectionID == "" {
		return nil, "", ierr.NewError("thread mailbox is unavailable").
			WithHint("Reconnect the mailbox used by this conversation").
			Mark(ierr.ErrInvalidOperation)
	}

	conn, grantID, err := NewMailboxService(s.ServiceParams).grant(ctx, connectionID)
	if err != nil {
		return nil, "", err
	}

	if len(connection.InScope(ctx, []*connection.Connection{conn})) == 0 {
		return nil, "", ierr.NewError("thread mailbox is unavailable").
			WithHint("The mailbox used by this conversation no longer belongs to the invoice's billing entity").
			Mark(ierr.ErrInvalidOperation)
	}

	return conn, grantID, nil
}

func replyResponse(log *emaillog.EmailLog) *dto.EmailMessageResponse {
	return &dto.EmailMessageResponse{
		ID:          log.ID,
		Direction:   string(types.EmailDirectionOutbound),
		FromAddress: log.FromAddress,
		FromName:    lo.FromPtr(log.FromName),
		ToAddresses: log.ToAddresses,
		Subject:     log.Subject,
		BodyText:    lo.FromPtr(log.BodyText),
		SentAt:      log.SentAt,
	}
}

func (s *emailThreadService) reserveThreadReply(ctx context.Context, invoiceID string, log *emaillog.EmailLog) (*dto.EmailMessageResponse, error) {
	err := s.EmailLogRepo.Create(ctx, log)
	if ierr.IsAlreadyExists(err) {
		return s.replayThreadReply(ctx, invoiceID, *log.IdempotencyKey)
	}

	return nil, err
}

func (s *emailThreadService) replayThreadReply(ctx context.Context, invoiceID, key string) (*dto.EmailMessageResponse, error) {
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
		return nil, ierr.NewError("email thread not found").
			WithHint("The conversation was not found for this invoice").
			Mark(ierr.ErrNotFound)
	}

	if existing.DeliveryStatus != types.EmailDeliveryStatusSent || existing.SentAt == nil {
		hint := "This reply was already attempted and did not go through. Send it again as a new reply."
		if existing.DeliveryStatus == types.EmailDeliveryStatusQueued || replyMayHaveSent(existing) {
			hint = "This reply may already have been sent. Check the conversation before sending it again."
		}

		return nil, ierr.NewError("reply already attempted").
			WithHint(hint).
			Mark(ierr.ErrVersionConflict)
	}

	return replyResponse(existing), nil
}

type replyThread struct {
	connectionID     string
	subject          string
	answeredID       string
	replyToMessageID string
	recipient        string
}

// loadReplyThread answers the customer's unanswered message while the thread awaits a reply, even when a reply
// recorded after it was written later; otherwise the latest message. It skips an inbound message claiming the thread's
// mailbox as sender: whoever forged it chose its recipients.
func (s *emailThreadService) loadReplyThread(ctx context.Context, invoiceID, threadID string) (*replyThread, error) {
	notFound := ierr.NewError("email thread not found").
		WithHint("This invoice has no matching email thread").
		Mark(ierr.ErrNotFound)

	thread, err := s.EmailThreadRepo.Get(ctx, threadID)
	if ierr.IsNotFound(err) {
		return nil, notFound
	}

	if err != nil {
		return nil, err
	}

	if thread.EntityType != types.SystemEntityTypeInvoice || thread.EntityID != invoiceID || thread.Status != types.StatusPublished {
		return nil, notFound
	}

	mailbox := ""

	if id := lo.FromPtr(thread.ConnectionID); id != "" {
		conn, err := s.ConnectionRepo.Get(ctx, id)
		if err != nil && !ierr.IsNotFound(err) {
			return nil, err
		}

		if conn != nil {
			mailbox = utils.MapString(conn.Metadata, types.MailboxMetaEmailAddress)
		}
	}

	logs, err := s.EmailLogRepo.List(ctx, threadLogFilter(threadID))
	if err != nil {
		return nil, err
	}

	// An inbound copy claiming the mailbox as sender is skipped: only the provider's Sent folder makes it the merchant's.
	latest := latestWritten(logs, func(e *emaillog.EmailLog) bool {
		claimsMailbox := e.Direction == types.EmailDirectionInbound && strings.EqualFold(e.FromAddress, mailbox)
		return isMessage(e) && !claimsMailbox
	})
	if computeReplyState(logs, mailbox).awaiting {
		latest = latestWritten(logs, func(e *emaillog.EmailLog) bool { return fromTheCustomer(e, mailbox) })
	}

	if latest == nil {
		return nil, notFound
	}

	result := replyThread{
		connectionID:     lo.FromPtr(thread.ConnectionID),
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

func replyRecipient(latest *emaillog.EmailLog) string {
	if latest.Direction == types.EmailDirectionOutbound && len(latest.ToAddresses) > 0 {
		return latest.ToAddresses[0]
	}

	return lo.CoalesceOrEmpty(latest.ReplyTo, latest.FromAddress)
}

// validateThreadReply scopes the key to the thread so a client key cannot collide with another email's.
func validateThreadReply(threadID, idempotencyKey string, req *dto.SendEmailThreadReplyRequest) (string, string, error) {
	bodyText := strings.TrimSpace(req.BodyText)
	if bodyText == "" || utf8.RuneCountInString(bodyText) > 50000 {
		return "", "", ierr.NewError("invalid reply body").
			WithHint("body_text must contain 1 to 50000 characters").
			Mark(ierr.ErrValidation)
	}

	if idempotencyKey == "" || utf8.RuneCountInString(idempotencyKey) > 128 {
		return "", "", ierr.NewError("idempotency key required").
			WithHint("Send an idempotency_key (or Idempotency-Key header) of up to 128 characters").
			Mark(ierr.ErrValidation)
	}

	sum := sha256.Sum256([]byte(idempotencyKey))

	return bodyText, "reply:" + threadID + ":" + hex.EncodeToString(sum[:16]), nil
}

// consoleReplyHeader carries a console reply's email log id, so its Sent copy is known by it rather than by its text.
const consoleReplyHeader = "X-Flexprice-Reply-Id"

const replyMayHaveSentReason = "the reply may have been sent"

func replyMayHaveSent(l *emaillog.EmailLog) bool {
	return strings.HasPrefix(lo.FromPtr(l.StatusReason), replyMayHaveSentReason)
}

func failReplyMaybeSent(log *emaillog.EmailLog, cause string) *emaillog.EmailLog {
	return emaillog.NewEmailLogBuilder(log).
		WithDeliveryStatus(types.EmailDeliveryStatusFailed).
		WithStatusReason(replyMayHaveSentReason + ": " + cause).
		Build()
}

// abandonThreadReply applies a held mailbox answer in the same transaction; if that fails the log stays queued for
// the stalled reply sweep. A log the sweep or its copy already settled is left as it is.
func (s *emailThreadService) abandonThreadReply(ctx context.Context, log *emaillog.EmailLog, threadID string, reached bool, sendErr error) {
	// The send often failed because the request was cancelled; these writes must land.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), replyRecordWait)
	defer cancel()

	uncertain := reached && replySendUncertain(sendErr)

	// The reason is shown with the email, so it carries the error's hints, never its message.
	reason := errors.FlattenHints(sendErr)
	if reason == "" {
		reason = "The reply could not be sent"
	}

	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.lockThreadInvoice(txCtx, threadID); err != nil {
			return err
		}

		cur, err := s.EmailLogRepo.GetForUpdate(txCtx, log.ID)
		if err != nil || cur.DeliveryStatus != types.EmailDeliveryStatusQueued {
			return err
		}

		next := emaillog.NewEmailLogBuilder(cur).
			WithDeliveryStatus(types.EmailDeliveryStatusFailed).
			WithStatusReason(reason).
			Build()
		if uncertain {
			next = failReplyMaybeSent(cur, reason)
		}

		if err := s.EmailLogRepo.Update(txCtx, next); err != nil {
			return err
		}

		return s.settleAnswerHeldForConsoleReply(txCtx, threadID, log.FromAddress)
	})
	if err != nil {
		s.Logger.Error(ctx, "failed to record a console reply that did not go through", "thread_id", threadID, "email_log_id", log.ID, "uncertain", uncertain, "error", err)
	}
}

// replySendUncertain: only a 4xx or a rate limit is known to have sent nothing.
func replySendUncertain(err error) bool {
	return !(nylas.IsRateLimited(err) || ierr.IsNotFound(err) || ierr.IsInvalidOperation(err) || ierr.IsValidation(err))
}

// sendThreadReply holds the mailbox's shared lock so a removal waits for a reply going out. reached reports whether
// Nylas was called.
func (s *emailThreadService) sendThreadReply(ctx context.Context, client nylas.Client, connectionID, grantID string, email emailtypes.OutboundEmail, replyTo string) (result emailtypes.SendResult, reached bool, err error) {
	var sendErr error

	sent := false
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		held, err := NewMailboxService(s.ServiceParams).holdsGrant(txCtx, connectionID, s.EncryptionService.Hash(grantID), false)
		if err != nil {
			return err
		}

		if held == nil {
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

// replySendSlots leaves the rest of the writer pool to other work. replyRecordWait bounds recording an outcome after
// the request has gone, so a cleanup waiting on an exhausted pool still frees its slot.
var (
	replySendSlots  = make(chan struct{}, 3)
	replySendWait   = 10 * time.Second
	replyRecordWait = 30 * time.Second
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
