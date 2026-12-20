package service

import (
	"context"
	"net/mail"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/email/emailtypes"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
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

	var sendErr error
	sent := false
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := s.EmailLogRepo.GetForUpdate(txCtx, e.ID)
		if err != nil {
			return err
		}
		if cur.DeliveryStatus != types.EmailDeliveryStatusQueued {
			return nil
		}
		res, err := client.Send(txCtx, grantID, emailtypes.OutboundEmail{
			IdempotencyKey: e.ID,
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
	if err != nil {
		return err
	}
	if sendErr != nil {
		return s.failIfPermanent(ctx, e, sendErr)
	}
	if sent {
		s.Logger.Info(ctx, "email sent from connected mailbox", "email_log_id", e.ID, "connection_id", conn.ID)
	}
	return nil
}

// bareAddress is the address of "Name <email>", or s unchanged when it does not parse.
func bareAddress(s string) string {
	if a, err := mail.ParseAddress(s); err == nil {
		return a.Address
	}
	return s
}
