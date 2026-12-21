package service

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/domain/emaillog"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// mailboxSendInFlight is how long after its key was stamped a mailbox send counts as still being recorded. A reply
// to it that finds no thread in this window is asked to be redelivered rather than dropped.
const mailboxSendInFlight = 5 * time.Minute

// unrecordedSend is a mailbox email that Nylas accepted but whose thread could not be recorded.
type unrecordedSend struct {
	logID, tenantID, environmentID string
}

// matchUnrecordedSend places a message whose provider thread has no dunning thread yet. When the thread belongs to a
// sent email whose recording failed, the thread is rebuilt from that email and matched. When a send from the same
// mailbox is still being recorded, a retryable error asks Nylas to deliver the message again once it is. Any other
// message is not part of a dunning thread and is ignored.
func (s *reminderService) matchUnrecordedSend(ctx context.Context, grantID, providerThreadID string) (*threadMatch, error) {
	grantHash := s.EncryptionService.Hash(grantID)
	send, err := s.findUnrecordedSend(ctx, grantHash, providerThreadID)
	if err != nil {
		return nil, err
	}
	if send != nil {
		envCtx := types.SetEnvironmentID(types.SetTenantID(ctx, send.tenantID), send.environmentID)
		if err := s.recoverMailboxThread(envCtx, grantID, send.logID); err != nil {
			return nil, err
		}
		return s.findNylasThread(ctx, grantID, providerThreadID)
	}
	inFlight, err := s.mailboxSendRecording(ctx, grantHash)
	if err != nil {
		return nil, err
	}
	if inFlight {
		return nil, ierr.NewError("mailbox send is still being recorded").
			WithHint("The message may answer an email that is still being recorded; deliver it again shortly").
			Mark(ierr.ErrServiceUnavailable)
	}
	return nil, nil
}

// findUnrecordedSend finds the sent email that opened a provider thread whose recording failed, on a live mailbox
// with the grant. Two matches cannot be placed safely, as in findNylasThread.
func (s *reminderService) findUnrecordedSend(ctx context.Context, grantHash, providerThreadID string) (*unrecordedSend, error) {
	rows, err := s.DB.Writer(ctx).QueryContext(ctx, `
		SELECT l.id, l.tenant_id, l.environment_id
		FROM email_logs l
		JOIN connections c ON c.id = l.metadata->>'nylas_connection_id' AND c.tenant_id = l.tenant_id AND c.environment_id = l.environment_id
		WHERE l.provider = 'nylas' AND l.status = 'published' AND l.metadata->>'nylas_unrecorded_thread' = $1
		  AND c.provider_type = 'nylas' AND c.status = 'published' AND c.metadata->>'grant_hash' = $2
		LIMIT 2`,
		providerThreadID, grantHash)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to match the email thread").Mark(ierr.ErrDatabase)
	}
	defer rows.Close()
	var found []unrecordedSend
	for rows.Next() {
		var u unrecordedSend
		if err := rows.Scan(&u.logID, &u.tenantID, &u.environmentID); err != nil {
			return nil, ierr.WithError(err).WithHint("Failed to match the email thread").Mark(ierr.ErrDatabase)
		}
		found = append(found, u)
	}
	if err := rows.Err(); err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to match the email thread").Mark(ierr.ErrDatabase)
	}
	if len(found) != 1 {
		return nil, nil
	}
	return &found[0], nil
}

// mailboxSendRecording reports a mailbox email of the grant whose send started recently and is not yet recorded:
// its key is stamped, which happens just before the send, and it is still queued. One Nylas rate-limited was not
// sent, so nothing can answer it yet.
func (s *reminderService) mailboxSendRecording(ctx context.Context, grantHash string) (bool, error) {
	rows, err := s.DB.Writer(ctx).QueryContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM email_logs l
			JOIN connections c ON c.id = l.metadata->>'nylas_connection_id' AND c.tenant_id = l.tenant_id AND c.environment_id = l.environment_id
			WHERE l.provider = 'nylas' AND l.status = 'published' AND l.delivery_status = $1
			  AND COALESCE(NULLIF(l.metadata->>'nylas_key_first_used_at', ''), '-infinity')::timestamptz > now() - make_interval(secs => $3)
			  AND COALESCE(l.metadata->>'nylas_retry_not_before', '') = ''
			  AND c.provider_type = 'nylas' AND c.status = 'published' AND c.metadata->>'grant_hash' = $2)`,
		string(types.EmailDeliveryStatusQueued), grantHash, mailboxSendInFlight.Seconds())
	if err != nil {
		return false, ierr.WithError(err).WithHint("Failed to check for a mailbox send in progress").Mark(ierr.ErrDatabase)
	}
	defer rows.Close()
	var inFlight bool
	if rows.Next() {
		if err := rows.Scan(&inFlight); err != nil {
			return false, ierr.WithError(err).WithHint("Failed to check for a mailbox send in progress").Mark(ierr.ErrDatabase)
		}
	}
	if err := rows.Err(); err != nil {
		return false, ierr.WithError(err).WithHint("Failed to check for a mailbox send in progress").Mark(ierr.ErrDatabase)
	}
	return inFlight, nil
}

// recoverMailboxThread records the case, thread and first message of a sent mailbox email whose recording failed,
// from the copy of the message in the mailbox. The provider read happens before the transaction; under the log's
// lock the thread is recorded once, and the mark is cleared so later messages match the thread directly.
func (s *reminderService) recoverMailboxThread(ctx context.Context, grantID, logID string) error {
	e, err := s.EmailLogRepo.Get(ctx, logID)
	if err != nil {
		return err
	}
	client, err := nylasClient(s.ServiceParams)
	if err != nil {
		return err
	}
	sent, err := client.GetMessage(ctx, grantID, lo.FromPtr(e.ProviderMessageID))
	if err != nil {
		return err
	}
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := s.EmailLogRepo.GetForUpdate(txCtx, logID)
		if err != nil {
			return err
		}
		providerThreadID := cur.Metadata[emailMetaUnrecordedThread]
		if providerThreadID == "" {
			return nil // Another delivery of the message recovered it first.
		}
		sentAt := lo.FromPtr(cur.SentAt)
		caseID, err := upsertCollectionCase(txCtx, s.ServiceParams, cur.EntityID, sentAt)
		if err != nil {
			return err
		}
		threadID, err := upsertEmailThread(txCtx, s.ServiceParams, caseID, cur.Metadata[emailMetaNylasConnectionID], providerThreadID, cur.Subject, sentAt)
		if err != nil {
			return err
		}
		row := nylasMessageRow(threadID, sent)
		row.Direction, row.SentAt = "outbound", sentAt
		messageID, _, err := insertEmailMessage(txCtx, s.ServiceParams, row)
		if err != nil {
			return err
		}
		next := emaillog.NewEmailLogBuilder(cur).
			WithMetadata("email_thread_id", threadID).
			WithMetadata("email_message_id", messageID).
			Build()
		delete(next.Metadata, emailMetaUnrecordedThread)
		return s.EmailLogRepo.Update(txCtx, next)
	})
	if err == nil {
		s.Logger.Info(ctx, "recorded the thread of a sent mailbox email from a later message", "email_log_id", logID)
	}
	return err
}
