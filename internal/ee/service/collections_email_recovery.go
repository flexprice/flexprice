package service

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/email/nylas"

	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// unrecordedSend is a mailbox email that Nylas accepted but whose thread could not be recorded.
type unrecordedSend struct {
	logID, tenantID, environmentID string
}

// matchUnrecordedSend places a message whose provider thread has no dunning thread, from one snapshot: a thread
// recorded since the first lookup is matched, one whose recording failed is rebuilt from its email, and a send that
// may be out unrecorded gets a retryable error so Nylas redelivers. Other mail is ignored.
func (s *reminderService) matchUnrecordedSend(ctx context.Context, grantID, providerThreadID string) (*emailthread.GrantThreadMatch, error) {
	state, err := s.EmailThreadRepo.UnmatchedGrantThread(ctx, s.EncryptionService.Hash(grantID), providerThreadID)
	if err != nil {
		return nil, err
	}
	switch {
	case state.ThreadVisible:
		return s.findNylasThread(ctx, grantID, providerThreadID)
	// Two marked emails for one provider thread cannot be placed safely, as in findNylasThread.
	case len(state.Marked) == 1:
		u := state.Marked[0]
		envCtx := types.SetEnvironmentID(types.SetTenantID(ctx, u.TenantID), u.EnvironmentID)
		if err := s.reconcileMailboxThread(envCtx, u.LogID); err != nil {
			return nil, err
		}
		return s.findNylasThread(ctx, grantID, providerThreadID)
	// A queued email with a stamped key may be out unrecorded: the stamp is committed before each send and cleared by
	// a 429.
	case state.SendActive:
		return nil, ierr.NewError("mailbox send is still being recorded").
			WithHint("The message may answer an email that is still being recorded; deliver it again shortly").
			Mark(ierr.ErrServiceUnavailable)
	}
	return nil, nil
}

// mailboxReconcileBatch is how many marked emails one dispatch run reconciles.
const mailboxReconcileBatch = 20

// mailboxReconcileGiveUp is how long a marked email is retried before it is left for a person.
const mailboxReconcileGiveUp = 7 * 24 * time.Hour

// mailboxReconcileBudget bounds one run's reconciling, so the queued delivery that follows it in the run still happens.
const mailboxReconcileBudget = 3 * time.Minute

// mailboxReconcilePages is how many pages of a thread one reconcile reads; a longer thread resumes on the next run.
const mailboxReconcilePages = 20

// reconcileMailboxThread brings a marked sent email's thread up to date from the mailbox: its thread and sent
// message, then the provider thread's messages page by page, saving the cursor after each page. The mark is cleared
// only after the last page, so a failure or stop resumes from the saved page. Every step is idempotent.
func (s *reminderService) reconcileMailboxThread(ctx context.Context, logID string) error {
	e, err := s.EmailLogRepo.Get(ctx, logID)
	if err != nil {
		return err
	}
	providerThreadID := e.Metadata[emailMetaUnrecordedThread]
	if providerThreadID == "" {
		return nil
	}
	connID := e.Metadata[emailMetaNylasConnectionID]
	_, grantID, err := nylasGrant(ctx, s.ServiceParams, connID)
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
	if err := s.recordSentThread(ctx, logID, grantID, sent); err != nil {
		return err
	}
	cursor, recorded := e.Metadata[emailMetaUnrecordedCursor], 0
	for range mailboxReconcilePages {
		page, err := client.ListThreadMessagesPage(ctx, grantID, providerThreadID, cursor)
		if err != nil {
			return err
		}
		for i := range page.Messages {
			msg := page.Messages[i]
			msg.GrantID, msg.ThreadID = grantID, providerThreadID
			if err := s.recordNylasMessage(ctx, &msg, false, false); err != nil {
				return err
			}
		}
		recorded += len(page.Messages)
		// Intake skips messages of a grant the mailbox no longer holds, so a page read across a removal or
		// reconnect is not counted: the cursor and the mark stay, and the next run reads it with the current grant.
		if err := s.mailboxStillHolds(ctx, connID, grantID); err != nil {
			return err
		}
		if page.NextCursor == "" {
			if err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
				if err := s.mailboxStillHolds(txCtx, connID, grantID); err != nil {
					return err
				}
				return s.clearReconcileMark(txCtx, logID, providerThreadID)
			}); err != nil {
				return err
			}
			s.Logger.Info(ctx, "reconciled the thread of a sent mailbox email from the mailbox", "email_log_id", logID, "messages", recorded)
			return nil
		}
		cursor = page.NextCursor
		if err := s.noteReconcile(ctx, logID, providerThreadID, emailMetaUnrecordedCursor, cursor); err != nil {
			return err
		}
	}
	s.Logger.Info(ctx, "read part of a sent mailbox email's thread; the next run resumes it", "email_log_id", logID, "messages", recorded)
	return nil
}

// noteReconcile sets a reconcile key on a marked email, such as how far its thread has been read, unless the mark was
// cleared or changed. The write also moves the email's updated_at, which orders the marked queue.
func (s *reminderService) noteReconcile(ctx context.Context, logID, providerThreadID, key, value string) error {
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := s.EmailLogRepo.GetForUpdate(txCtx, logID)
		if err != nil || cur.Metadata[emailMetaUnrecordedThread] != providerThreadID {
			return err
		}
		next := *cur
		next.Metadata = lo.Assign(types.Metadata{}, cur.Metadata, types.Metadata{key: value})
		return s.EmailLogRepo.Update(txCtx, &next)
	})
}

// recordSentThread records, under the log's lock, the thread and sent message of a marked mailbox email.
func (s *reminderService) recordSentThread(ctx context.Context, logID, grantID string, sent *nylas.Message) error {
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := s.EmailLogRepo.GetForUpdate(txCtx, logID)
		if err != nil {
			return err
		}
		providerThreadID := cur.Metadata[emailMetaUnrecordedThread]
		if providerThreadID == "" {
			return nil // Another caller finished it first.
		}
		// The sent message was read with grantID; it is recorded only while the mailbox still holds that grant.
		if err := s.mailboxStillHolds(txCtx, cur.Metadata[emailMetaNylasConnectionID], grantID); err != nil {
			return err
		}
		sentAt := lo.FromPtr(cur.SentAt)
		if err := lockInvoiceConversation(txCtx, s.ServiceParams, cur.EntityID); err != nil {
			return err
		}
		threadID, err := s.EmailThreadRepo.UpsertForProviderThread(txCtx, &emailthread.EmailThread{
			ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_THREAD),
			EntityType:       types.SystemEntityTypeInvoice,
			EntityID:         cur.EntityID,
			ConnectionID:     lo.ToPtr(cur.Metadata[emailMetaNylasConnectionID]),
			ProviderThreadID: providerThreadID,
			Subject:          lo.ToPtr(cur.Subject),
			LastMessageAt:    &sentAt,
		})
		if err != nil {
			return err
		}
		row := nylasMessageRow(threadID, sent)
		row.Direction, row.SentAt = emailthread.DirectionOutbound, &sentAt
		// As openMailboxThread records it: a reminder shows the text that was approved, not its rendered layout.
		row.BodyText = lo.CoalesceOrEmpty(cur.Metadata[emailMetaReminderBody], row.BodyText)
		messageID, _, err := s.EmailThreadRepo.RecordMessage(txCtx, row)
		if err != nil {
			return err
		}
		if cur.Metadata["email_thread_id"] == threadID {
			return nil
		}
		next := emaillog.NewEmailLogBuilder(cur).
			WithMetadata("email_thread_id", threadID).
			WithMetadata("email_message_id", messageID).
			Build()
		return s.EmailLogRepo.Update(txCtx, next)
	})
}

// mailboxStillHolds refuses once the mailbox no longer holds the grant its thread is being read with; in a
// transaction it share-locks the mailbox, so it cannot change before the transaction commits.
func (s *reminderService) mailboxStillHolds(ctx context.Context, connID, grantID string) error {
	live, err := s.ConnectionRepo.HoldsGrantForShare(ctx, connID, s.EncryptionService.Hash(grantID))
	if err != nil {
		return err
	}
	if !live {
		return ierr.NewError("mailbox changed while its thread was read").
			WithHint("The thread is read again with the mailbox's current connection").
			Mark(ierr.ErrVersionConflict)
	}
	return nil
}

// clearReconcileMark removes the mark once its thread is fully recorded, unless it was set again for another thread.
func (s *reminderService) clearReconcileMark(ctx context.Context, logID, providerThreadID string) error {
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := s.EmailLogRepo.GetForUpdate(txCtx, logID)
		if err != nil || cur.Metadata[emailMetaUnrecordedThread] != providerThreadID {
			return err
		}
		next := *cur
		next.Metadata = lo.Assign(types.Metadata{}, cur.Metadata)
		delete(next.Metadata, emailMetaUnrecordedThread)
		delete(next.Metadata, emailMetaUnrecordedCursor)
		delete(next.Metadata, emailMetaReconcileFailedAt)
		return s.EmailLogRepo.Update(txCtx, &next)
	})
}

// markedMailboxEmails lists sent mailbox emails whose threads still need reconciling, across tenants, from the small
// partial index on the mark.
func (s *reminderService) markedMailboxEmails(ctx context.Context, limit int) ([]unrecordedSend, error) {
	rows, err := s.DB.Writer(ctx).QueryContext(ctx, `
		SELECT id, tenant_id, environment_id FROM email_logs
		WHERE (metadata ->> 'nylas_unrecorded_thread'::text) IS NOT NULL AND provider = 'nylas' AND status = 'published'
		ORDER BY updated_at
		LIMIT $1`, limit)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to list mailbox emails to reconcile").Mark(ierr.ErrDatabase)
	}
	defer rows.Close()
	var out []unrecordedSend
	for rows.Next() {
		var u unrecordedSend
		if err := rows.Scan(&u.logID, &u.tenantID, &u.environmentID); err != nil {
			return nil, ierr.WithError(err).WithHint("Failed to list mailbox emails to reconcile").Mark(ierr.ErrDatabase)
		}
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to list mailbox emails to reconcile").Mark(ierr.ErrDatabase)
	}
	return out, nil
}

// settleStalledConsoleReplies takes over console replies whose request stopped mid-send and is past the console
// reply window. Each is marked as possibly sent, so it is not offered for sending again, and a mailbox answer held
// for it applies: past the window, outbound messages count as the merchant's own answers.
func (s *reminderService) settleStalledConsoleReplies(ctx context.Context) {
	if s.Config.Email.Nylas.APIKey == "" {
		return // console replies are sent through Nylas, so without it there are none
	}
	rows, err := s.DB.Writer(ctx).QueryContext(ctx, `
		SELECT id, tenant_id, environment_id FROM email_logs
		WHERE delivery_status = 'queued' AND template_key = 'dunning_reply' AND status = 'published'
		  AND created_at < now() - make_interval(secs => $1)
		  AND metadata->>'`+emailMetaSendUncertain+`' IS DISTINCT FROM 'true'
		ORDER BY created_at LIMIT $2`, consoleReplyWindow.Seconds(), mailboxReconcileBatch)
	if err != nil {
		s.Logger.Error(ctx, "could not list stalled console replies", "error", err)
		return
	}
	var stalled []unrecordedSend
	for rows.Next() {
		var u unrecordedSend
		if err := rows.Scan(&u.logID, &u.tenantID, &u.environmentID); err == nil {
			stalled = append(stalled, u)
		}
	}
	if err := rows.Err(); err != nil {
		s.Logger.Error(ctx, "could not list stalled console replies", "error", err)
	}
	rows.Close()
	for _, u := range stalled {
		envCtx := types.SetEnvironmentID(types.SetTenantID(ctx, u.tenantID), u.environmentID)
		if err := s.takeOverStalledReply(envCtx, u.logID); err != nil {
			s.Logger.Error(envCtx, "could not settle a stalled console reply", "error", err, "email_log_id", u.logID)
		}
	}
}

// takeOverStalledReply marks a console reply still queued as possibly sent and applies the answer held for it,
// unless its request finished it meanwhile, another reply still holds that answer, or the customer wrote after the
// message it answered. Both commit together
// under the invoice's lock, taken before the log's row as recording a reply does, so a failure leaves it to retry.
func (s *reminderService) takeOverStalledReply(ctx context.Context, logID string) error {
	log, err := s.EmailLogRepo.Get(ctx, logID)
	if err != nil {
		return err
	}
	threadID := log.Metadata["thread_id"]
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if threadID != "" {
			if err := lockThreadInvoice(txCtx, s.ServiceParams, threadID); err != nil {
				return err
			}
		}
		cur, err := s.EmailLogRepo.GetForUpdate(txCtx, logID)
		if err != nil || cur.DeliveryStatus != types.EmailDeliveryStatusQueued || cur.Metadata[emailMetaSendUncertain] == "true" {
			return err
		}
		next := *cur
		next.Metadata = lo.Assign(types.Metadata{}, cur.Metadata, types.Metadata{emailMetaSendUncertain: "true"})
		if err := s.EmailLogRepo.Update(txCtx, &next); err != nil || threadID == "" {
			return err
		}
		newer, err := s.EmailThreadRepo.InboundSince(txCtx, threadID, cur.Metadata[emailMetaAnsweredMessage], cur.FromAddress)
		if err != nil || newer {
			return err
		}
		return settleAnswerHeldForConsoleReply(txCtx, s.ServiceParams, threadID, cur.FromAddress, cur.CreatedAt)
	})
}

// reconcileMarkedMailboxEmails retries the reconciliation of marked emails; the email dispatcher runs it each run.
// One still failing a week after it was sent is left for a person: the mark is cleared and the failure logged. A long
// thread is not a failure; each run reads further from the saved cursor.
func (s *reminderService) reconcileMarkedMailboxEmails(ctx context.Context) {
	if s.Config.Email.Nylas.APIKey == "" {
		return
	}
	budget, cancel := context.WithTimeout(ctx, mailboxReconcileBudget)
	defer cancel()
	marked, err := s.markedMailboxEmails(budget, mailboxReconcileBatch)
	if err != nil {
		s.Logger.Error(ctx, "could not list mailbox emails to reconcile", "error", err)
		return
	}
	for i, u := range marked {
		if budget.Err() != nil {
			s.Logger.Info(ctx, "stopped reconciling mailbox emails for this run; the rest wait for the next", "left", len(marked)-i)
			return
		}
		envCtx := types.SetEnvironmentID(types.SetTenantID(budget, u.tenantID), u.environmentID)
		err := s.reconcileMailboxThread(envCtx, u.logID)
		if err == nil {
			continue
		}
		s.Logger.Error(envCtx, "could not reconcile a mailbox email's thread", "error", err, "email_log_id", u.logID)
		e, getErr := s.EmailLogRepo.Get(envCtx, u.logID)
		if getErr != nil {
			continue
		}
		thread := e.Metadata[emailMetaUnrecordedThread]
		if e.SentAt != nil && clock.Now().Sub(*e.SentAt) > mailboxReconcileGiveUp {
			if clearErr := s.clearReconcileMark(envCtx, u.logID, thread); clearErr != nil {
				s.Logger.Error(envCtx, "could not stop reconciling a mailbox email", "error", clearErr, "email_log_id", u.logID)
			}
			continue
		}
		// Sent to the back of the queue, so emails that keep failing do not hold the batch from the others.
		if noteErr := s.noteReconcile(envCtx, u.logID, thread, emailMetaReconcileFailedAt, clock.Now().UTC().Format(time.RFC3339)); noteErr != nil {
			s.Logger.Error(envCtx, "could not note a failed mailbox reconcile", "error", noteErr, "email_log_id", u.logID)
		}
	}
}
