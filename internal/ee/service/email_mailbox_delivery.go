package service

import (
	"context"
	"net/mail"
	"strconv"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/email/emailtypes"
	"github.com/flexprice/flexprice/internal/email/nylas"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// mailboxSend is one attempt to send a queued email from a connected mailbox.
type mailboxSend struct {
	conn     *connection.Connection
	email    emailtypes.OutboundEmail
	composed *composedEmail
}

// deliverFromMailbox sends a queued email from the connected mailbox named on its log and records it as the first
// message of a thread on the invoice's collection case, so the customer's reply can be matched to the invoice.
// Like the shared-domain path, the log row stays locked from the final status check until the send is recorded, and
// the log id is the provider idempotency key.
func (s *emailNotificationService) deliverFromMailbox(ctx context.Context, e *emaillog.EmailLog, composed *composedEmail) error {
	if err := s.mailboxUsable(ctx, e); err != nil {
		return s.failIfPermanent(ctx, e, err)
	}
	conn, grantID, err := nylasGrant(ctx, s.ServiceParams, e.Metadata[emailMetaNylasConnectionID])
	if err != nil {
		return s.failIfPermanent(ctx, e, err)
	}
	client, err := nylasClient(s.ServiceParams)
	if err != nil {
		return s.failIfPermanent(ctx, e, err)
	}
	send := &mailboxSend{conn: conn, email: outboundFor(e, composed), composed: composed}

	var sendErr, stopped error
	var res emailtypes.SendResult
	sent := false
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := s.lockForSend(txCtx, e.ID, &stopped)
		if err != nil || cur == nil {
			return err
		}
		if res, sendErr = client.Send(txCtx, grantID, send.email, ""); sendErr != nil {
			return nil
		}
		sent = true
		return s.recordMailboxSend(txCtx, cur, send, res)
	})
	switch {
	case err != nil && sent:
		s.markSentAfterRecordingFailed(ctx, e.ID, res, err)
		return err
	case err != nil:
		return err
	case stopped != nil:
		return s.failIfPermanent(ctx, e, stopped)
	case sendErr != nil:
		return s.mailboxSendFailed(ctx, e, sendErr)
	case sent:
		s.Logger.Info(ctx, "email sent from connected mailbox", "email_log_id", e.ID, "connection_id", conn.ID)
	}
	return nil
}

// mailboxSendKey is the log id, numbered after each 429 because Nylas caches the rejection against the old key.
func mailboxSendKey(e *emaillog.EmailLog) string {
	if n := e.Metadata[emailMetaSendAttempt]; n != "" {
		return e.ID + "-" + n
	}
	return e.ID
}

func outboundFor(e *emaillog.EmailLog, composed *composedEmail) emailtypes.OutboundEmail {
	attachments := make([]emailtypes.Attachment, 0, len(composed.attachments))
	for _, a := range composed.attachments {
		attachments = append(attachments, emailtypes.Attachment{Filename: a.Filename, Content: a.Content})
	}
	return emailtypes.OutboundEmail{
		IdempotencyKey: mailboxSendKey(e),
		From:           e.FromAddress,
		ReplyTo:        e.ReplyTo,
		To:             e.ToAddresses,
		CC:             e.CCAddresses,
		Subject:        e.Subject,
		HTML:           composed.content.HTML,
		Text:           composed.content.Text,
		Attachments:    attachments,
	}
}

// recordMailboxSend marks the log sent and, for an invoice email, opens the dunning thread it started.
func (s *emailNotificationService) recordMailboxSend(ctx context.Context, cur *emaillog.EmailLog, send *mailboxSend, res emailtypes.SendResult) error {
	sentAt := clock.Now()
	b := emaillog.NewEmailLogBuilder(cur).
		WithProviderMessageID(res.ProviderMessageID).
		WithSentAt(sentAt).
		WithDeliveryStatus(types.EmailDeliveryStatusSent)
	for k, v := range send.composed.metadata {
		b = b.WithMetadata(k, v)
	}
	// Only invoice emails open a dunning conversation.
	if cur.EntityType == types.SystemEntityTypeInvoice {
		threadID, messageID, err := s.openMailboxThread(ctx, cur, send, res, sentAt)
		if err != nil {
			return err
		}
		b = b.WithMetadata("email_thread_id", threadID).WithMetadata("email_message_id", messageID)
	}
	return s.EmailLogRepo.Update(ctx, b.Build())
}

func (s *emailNotificationService) openMailboxThread(ctx context.Context, e *emaillog.EmailLog, send *mailboxSend, res emailtypes.SendResult, sentAt time.Time) (string, string, error) {
	caseID, err := upsertCollectionCase(ctx, s.ServiceParams, e.EntityID, sentAt)
	if err != nil {
		return "", "", err
	}
	threadID, err := upsertEmailThread(ctx, s.ServiceParams, caseID, send.conn.ID, res.ProviderThreadID, e.Subject, sentAt)
	if err != nil {
		return "", "", err
	}
	messageID, _, err := insertEmailMessage(ctx, s.ServiceParams, emailMessageRow{
		ThreadID:          threadID,
		Direction:         "outbound",
		ProviderMessageID: res.ProviderMessageID,
		FromAddress:       bareAddress(e.FromAddress),
		FromName:          metadataString(send.conn.Metadata, "display_name"),
		ToAddresses:       e.ToAddresses,
		Subject:           e.Subject,
		BodyText:          send.composed.content.Text,
		SentAt:            sentAt,
	})
	return threadID, messageID, err
}

// markSentAfterRecordingFailed handles Nylas accepting the email when recording it failed: the log is marked sent
// on its own so a retry after the provider's one-hour idempotency window cannot email the customer again. The thread
// is not recorded.
func (s *emailNotificationService) markSentAfterRecordingFailed(ctx context.Context, id string, res emailtypes.SendResult, cause error) {
	s.Logger.Error(ctx, "mailbox email sent but not recorded", "error", cause, "email_log_id", id)
	err := s.transition(ctx, id, func(cur *emaillog.EmailLog) *emaillog.EmailLog {
		if cur.DeliveryStatus != types.EmailDeliveryStatusQueued {
			return nil
		}
		return emaillog.NewEmailLogBuilder(cur).WithProviderMessageID(res.ProviderMessageID).
			WithSentAt(clock.Now()).WithDeliveryStatus(types.EmailDeliveryStatusSent).Build()
	})
	if err != nil {
		s.Logger.Error(ctx, "could not mark the sent mailbox email", "error", err, "email_log_id", id)
	}
}

// mailboxSendFailed records what a failed send means for the next attempt. A 429 sent nothing and gets a new key.
// Any other failure may have reached Nylas, so the email is marked as possibly sent: it is only ever retried from
// this mailbox under the same key, never moved to the shared sender.
func (s *emailNotificationService) mailboxSendFailed(ctx context.Context, e *emaillog.EmailLog, sendErr error) error {
	change := types.Metadata{emailMetaSendUncertain: "true"}
	if nylas.IsRateLimited(sendErr) {
		prev, _ := strconv.Atoi(e.Metadata[emailMetaSendAttempt])
		change = types.Metadata{
			emailMetaSendAttempt:    strconv.Itoa(prev + 1),
			emailMetaRetryNotBefore: clock.Now().Add(mailboxRetryDelay(sendErr, prev+1)).UTC().Format(time.RFC3339),
		}
	}
	if err := s.transition(ctx, e.ID, func(cur *emaillog.EmailLog) *emaillog.EmailLog {
		if cur.DeliveryStatus != types.EmailDeliveryStatusQueued {
			return nil
		}
		next := *cur
		next.Metadata = lo.Assign(types.Metadata{}, cur.Metadata, change)
		return &next
	}); err != nil {
		return err
	}
	return s.failIfPermanent(ctx, e, sendErr)
}

// Without a Retry-After, a rate-limited mailbox send waits 30s, doubling per attempt up to 30 minutes.
const (
	mailboxRetryBase = 30 * time.Second
	mailboxRetryMax  = 30 * time.Minute
)

// mailboxRetryDelay is how long to wait before retrying a rate-limited send: what Nylas asked for, else backoff.
func mailboxRetryDelay(err error, attempt int) time.Duration {
	if d := nylas.RetryAfter(err); d > 0 {
		return min(d, mailboxRetryMax)
	}
	d := mailboxRetryBase
	for i := 1; i < attempt && d < mailboxRetryMax; i++ {
		d *= 2
	}
	return min(d, mailboxRetryMax)
}

// errMailboxBackoff leaves a rate-limited mailbox email queued until Nylas's requested wait has passed.
var errMailboxBackoff = errors.New("mailbox email is waiting out a rate limit")

// mailboxBackingOff reports a mailbox email still inside its rate-limit wait.
func mailboxBackingOff(e *emaillog.EmailLog) bool {
	at, err := time.Parse(time.RFC3339, e.Metadata[emailMetaRetryNotBefore])
	return err == nil && clock.Now().Before(at)
}

// fallBackIfMailboxUnusable checks the queued mailbox before anything is sent. When it is disconnected or Nylas is
// off, the email moves to the shared sending domain so the customer still gets it. An email that an earlier attempt
// may have sent from the mailbox is never moved, since the shared provider cannot deduplicate against Nylas.
// A transient failure is returned for retry.
func (s *emailNotificationService) fallBackIfMailboxUnusable(ctx context.Context, e *emaillog.EmailLog) (*emaillog.EmailLog, error) {
	cause := s.mailboxUsable(ctx, e)
	if cause == nil {
		return e, nil
	}
	if !ierr.IsValidation(cause) && !ierr.IsInvalidOperation(cause) && !ierr.IsNotFound(cause) {
		return e, cause
	}
	sharedReplyTo := e.Metadata[emailMetaSharedReplyTo]
	if !s.Config.Email.IsProviderConfigured() || s.EmailProvider == nil || sharedReplyTo == "" ||
		e.Metadata[emailMetaSendUncertain] != "" {
		return e, s.failIfPermanent(ctx, e, cause)
	}
	name := ""
	if a, err := mail.ParseAddress(e.FromAddress); err == nil {
		name = a.Name
	}
	reason := errors.FlattenHints(cause)
	var moved *emaillog.EmailLog
	switched := false
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := s.EmailLogRepo.GetForUpdate(txCtx, e.ID)
		if err != nil {
			return err
		}
		moved = cur
		if cur.DeliveryStatus != types.EmailDeliveryStatusQueued || cur.Provider != types.EmailProviderNylas ||
			cur.Metadata[emailMetaSendUncertain] != "" {
			return nil
		}
		next := *cur
		next.Provider = s.EmailProvider.Name()
		next.FromAddress = senderAddress(s.Config.Email.SenderLocalPart, s.Config.Email.SenderDomain, cur.TenantID, name)
		next.ReplyTo = sharedReplyTo
		next.Metadata = lo.Assign(types.Metadata{}, cur.Metadata, types.Metadata{emailMetaMailboxFallback: reason})
		delete(next.Metadata, emailMetaNylasConnectionID)
		moved, switched = &next, true
		return s.EmailLogRepo.SwitchSender(txCtx, &next)
	})
	if err != nil {
		return e, err
	}
	if !switched && moved.DeliveryStatus == types.EmailDeliveryStatusQueued && moved.Provider == types.EmailProviderNylas {
		// A concurrent attempt marked it possibly sent: it stays on the mailbox.
		return moved, s.failIfPermanent(ctx, moved, cause)
	}
	if switched {
		s.Logger.Info(ctx, "mailbox unusable, sending from the shared domain", "email_log_id", e.ID, "reason", reason)
	}
	return moved, nil
}

// mailboxUsable reports why the queued mailbox cannot send, before any provider call.
func (s *emailNotificationService) mailboxUsable(ctx context.Context, e *emaillog.EmailLog) error {
	connectionID := e.Metadata[emailMetaNylasConnectionID]
	if connectionID == "" {
		return ierr.NewError("email has no mailbox").
			WithHint("The mailbox this email was queued for is unknown").
			Mark(ierr.ErrValidation)
	}
	// A mailbox send invites replies into the thread; without the webhook secret they would all be rejected.
	if s.Config.Email.Nylas.WebhookSecret == "" {
		return ierr.NewError("mailbox replies cannot be received").
			WithHint("Set the Nylas webhook secret so replies to mailbox emails reach their conversations").
			Mark(ierr.ErrInvalidOperation)
	}
	if _, _, err := nylasGrant(ctx, s.ServiceParams, connectionID); err != nil {
		return err
	}
	_, err := nylasClient(s.ServiceParams)
	return err
}

// bareAddress is the address of "Name <email>", or s unchanged when it does not parse.
func bareAddress(s string) string {
	if a, err := mail.ParseAddress(s); err == nil {
		return a.Address
	}
	return s
}
