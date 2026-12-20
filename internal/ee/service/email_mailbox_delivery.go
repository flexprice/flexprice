package service

import (
	"context"
	"net/mail"
	"strconv"

	"github.com/cockroachdb/errors"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/email/emailtypes"
	"github.com/flexprice/flexprice/internal/email/nylas"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// deliverFromMailbox sends a queued email from the connected mailbox named on its log and records it as the first
// message of a thread on the invoice's collection case, so the customer's reply can be matched to the invoice.
// Like the shared-domain path, the log row stays locked from the final status check until the send is recorded, and
// the log id is the provider idempotency key.
func (s *emailNotificationService) deliverFromMailbox(ctx context.Context, e *emaillog.EmailLog, composed *composedEmail) error {
	connectionID := e.Metadata[emailMetaNylasConnectionID]
	if connectionID == "" {
		return s.failIfPermanent(ctx, e, ierr.NewError("email has no mailbox").
			WithHint("The mailbox this email was queued for is unknown").
			Mark(ierr.ErrValidation))
	}
	conn, grantID, err := nylasGrant(ctx, s.ServiceParams, connectionID)
	if err != nil {
		return s.failIfPermanent(ctx, e, err)
	}
	client, err := nylasClient(s.ServiceParams)
	if err != nil {
		return s.failIfPermanent(ctx, e, err)
	}

	attachments := make([]emailtypes.Attachment, 0, len(composed.attachments))
	for _, a := range composed.attachments {
		attachments = append(attachments, emailtypes.Attachment{Filename: a.Filename, Content: a.Content})
	}

	// After a 429 the log carries a new attempt number: Nylas caches the rejection against the old key.
	key := e.ID
	if n := e.Metadata[emailMetaSendAttempt]; n != "" {
		key = e.ID + "-" + n
	}

	var sendErr error
	var res emailtypes.SendResult
	sent := false
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := s.EmailLogRepo.GetForUpdate(txCtx, e.ID)
		if err != nil {
			return err
		}
		if cur.DeliveryStatus != types.EmailDeliveryStatusQueued {
			return nil
		}
		res, err = client.Send(txCtx, grantID, emailtypes.OutboundEmail{
			IdempotencyKey: key,
			From:           e.FromAddress,
			ReplyTo:        e.ReplyTo,
			To:             e.ToAddresses,
			CC:             e.CCAddresses,
			Subject:        e.Subject,
			HTML:           composed.content.HTML,
			Text:           composed.content.Text,
			Attachments:    attachments,
		}, "")
		if err != nil {
			sendErr = err
			return nil
		}
		sent = true
		sentAt := clock.Now()

		b := emaillog.NewEmailLogBuilder(cur).
			WithProviderMessageID(res.ProviderMessageID).
			WithSentAt(sentAt).
			WithDeliveryStatus(types.EmailDeliveryStatusSent)
		for k, v := range composed.metadata {
			b = b.WithMetadata(k, v)
		}

		// Only invoice emails open a dunning conversation.
		if e.EntityType == types.SystemEntityTypeInvoice {
			caseID, err := upsertCollectionCase(txCtx, s.ServiceParams, e.EntityID, sentAt)
			if err != nil {
				return err
			}
			threadID, err := upsertEmailThread(txCtx, s.ServiceParams, caseID, conn.ID, res.ProviderThreadID, e.Subject, sentAt)
			if err != nil {
				return err
			}
			messageID, _, err := insertEmailMessage(txCtx, s.ServiceParams, emailMessageRow{
				ThreadID:          threadID,
				Direction:         "outbound",
				ProviderMessageID: res.ProviderMessageID,
				FromAddress:       bareAddress(e.FromAddress),
				FromName:          metadataString(conn.Metadata, "display_name"),
				ToAddresses:       e.ToAddresses,
				Subject:           e.Subject,
				BodyText:          composed.content.Text,
				SentAt:            sentAt,
			})
			if err != nil {
				return err
			}
			b = b.WithMetadata("email_thread_id", threadID).WithMetadata("email_message_id", messageID)
		}
		return s.EmailLogRepo.Update(txCtx, b.Build())
	})
	if err != nil && sent {
		// Nylas accepted the email but recording it failed. Mark the log sent on its own so a retry after the
		// provider's one-hour idempotency window cannot email the customer again; the thread is not recorded.
		s.Logger.Error(ctx, "mailbox email sent but not recorded", "error", err, "email_log_id", e.ID)
		if markErr := s.transition(ctx, e.ID, func(cur *emaillog.EmailLog) *emaillog.EmailLog {
			if cur.DeliveryStatus != types.EmailDeliveryStatusQueued {
				return nil
			}
			return emaillog.NewEmailLogBuilder(cur).WithProviderMessageID(res.ProviderMessageID).
				WithSentAt(clock.Now()).WithDeliveryStatus(types.EmailDeliveryStatusSent).Build()
		}); markErr != nil {
			s.Logger.Error(ctx, "could not mark the sent mailbox email", "error", markErr, "email_log_id", e.ID)
		}
		return err
	}
	if err != nil {
		return err
	}
	if sendErr != nil && nylas.IsRateLimited(sendErr) {
		// Nothing was sent; the next attempt needs a new key.
		prev, _ := strconv.Atoi(e.Metadata[emailMetaSendAttempt])
		attempt := strconv.Itoa(prev + 1)
		if markErr := s.transition(ctx, e.ID, func(cur *emaillog.EmailLog) *emaillog.EmailLog {
			if cur.DeliveryStatus != types.EmailDeliveryStatusQueued {
				return nil
			}
			return emaillog.NewEmailLogBuilder(cur).WithMetadata(emailMetaSendAttempt, attempt).Build()
		}); markErr != nil {
			return markErr
		}
		return sendErr
	}
	if sendErr != nil {
		return s.failIfPermanent(ctx, e, sendErr)
	}
	if sent {
		s.Logger.Info(ctx, "email sent from connected mailbox", "email_log_id", e.ID, "connection_id", conn.ID)
	}
	return nil
}

// fallBackIfMailboxUnusable checks the queued mailbox before anything is sent. When it is disconnected or Nylas is
// off, the email moves to the shared sending domain so the customer still gets it; nothing has reached a provider
// yet, so this cannot send twice. A transient failure is returned for retry.
func (s *emailNotificationService) fallBackIfMailboxUnusable(ctx context.Context, e *emaillog.EmailLog) (*emaillog.EmailLog, error) {
	cause := s.mailboxUsable(ctx, e)
	if cause == nil {
		return e, nil
	}
	if !ierr.IsValidation(cause) && !ierr.IsInvalidOperation(cause) && !ierr.IsNotFound(cause) {
		return e, cause
	}
	sharedReplyTo := e.Metadata[emailMetaSharedReplyTo]
	if !s.Config.Email.IsProviderConfigured() || s.EmailProvider == nil || sharedReplyTo == "" {
		return e, s.failIfPermanent(ctx, e, cause)
	}
	name := ""
	if a, err := mail.ParseAddress(e.FromAddress); err == nil {
		name = a.Name
	}
	reason := errors.FlattenHints(cause)
	var moved *emaillog.EmailLog
	err := s.transition(ctx, e.ID, func(cur *emaillog.EmailLog) *emaillog.EmailLog {
		if cur.DeliveryStatus != types.EmailDeliveryStatusQueued || cur.Provider != types.EmailProviderNylas {
			moved = cur
			return nil
		}
		next := *cur
		next.Provider = s.EmailProvider.Name()
		next.FromAddress = senderAddress(s.Config.Email.SenderLocalPart, s.Config.Email.SenderDomain, cur.TenantID, name)
		next.ReplyTo = sharedReplyTo
		next.Metadata = lo.Assign(types.Metadata{}, cur.Metadata, types.Metadata{emailMetaMailboxFallback: reason})
		delete(next.Metadata, emailMetaNylasConnectionID)
		moved = &next
		return moved
	})
	if err != nil {
		return e, err
	}
	s.Logger.Info(ctx, "mailbox unusable, sending from the shared domain", "email_log_id", e.ID, "reason", reason)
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
