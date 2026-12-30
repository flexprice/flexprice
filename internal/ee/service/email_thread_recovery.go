package service

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/nylas"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// matchUnrecordedSend returns a retryable error while a send may be out unrecorded, so Nylas redelivers.
func (s *emailThreadService) matchUnrecordedSend(ctx context.Context, grantID, providerThreadID string) (*grantThreadMatch, error) {
	state, err := s.readUnmatchedGrantThread(ctx, s.EncryptionService.Hash(grantID), providerThreadID)
	if err != nil {
		return nil, err
	}

	switch {
	case state.threadVisible:
		return s.findNylasThread(ctx, grantID, providerThreadID)
	// Two marked emails for one provider thread cannot be placed safely, as in findNylasThread.
	case len(state.marked) == 1:
		u := state.marked[0]

		envCtx := types.SetEnvironmentID(types.SetTenantID(ctx, u.TenantID), u.EnvironmentID)
		if err := s.ReconcileMailboxThread(envCtx, u.ID); err != nil {
			return nil, err
		}

		return s.findNylasThread(ctx, grantID, providerThreadID)
	// The key stamp is committed before each send and cleared by a 429.
	case state.sendActive:
		return nil, ierr.NewError("mailbox send is still being recorded").
			WithHint("The message may answer an email that is still being recorded; deliver it again shortly").
			Mark(ierr.ErrServiceUnavailable)
	}

	return nil, nil
}

const mailboxReconcileBatch = 20

const mailboxReconcileGiveUp = 7 * 24 * time.Hour

// mailboxReconcileBudget leaves the run time for the queued delivery that follows.
const mailboxReconcileBudget = 3 * time.Minute

const mailboxReconcilePages = 20

// ReconcileMailboxThread clears the mark only after the last page, so a failure resumes from the saved cursor.
func (s *emailThreadService) ReconcileMailboxThread(ctx context.Context, logID string) error {
	e, err := s.EmailLogRepo.Get(ctx, logID)
	if err != nil {
		return err
	}

	providerThreadID := lo.FromPtr(e.PendingProviderThreadID)
	if providerThreadID == "" {
		return nil
	}

	connID := lo.FromPtr(e.ConnectionID)

	_, grantID, err := NewMailboxService(s.ServiceParams).Grant(ctx, connID)
	if err != nil {
		return err
	}

	client, err := NewMailboxService(s.ServiceParams).Client()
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

	cursor, recorded := lo.FromPtr(e.PendingProviderThreadCursor), 0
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
		// A page read across a removal or reconnect was skipped by intake, so the cursor stays for the current grant.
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

		if err := s.noteReconcile(ctx, logID, providerThreadID, func(next *emaillog.EmailLog) {
			next.PendingProviderThreadCursor = lo.ToPtr(cursor)
		}); err != nil {
			return err
		}
	}

	s.Logger.Info(ctx, "read part of a sent mailbox email's thread; the next run resumes it", "email_log_id", logID, "messages", recorded)

	return nil
}

// noteReconcile also moves updated_at, which orders the marked queue.
func (s *emailThreadService) noteReconcile(ctx context.Context, logID, providerThreadID string, note func(next *emaillog.EmailLog)) error {
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := s.EmailLogRepo.GetForUpdate(txCtx, logID)
		if err != nil || lo.FromPtr(cur.PendingProviderThreadID) != providerThreadID {
			return err
		}

		next := *cur
		next.Metadata = lo.Assign(types.Metadata{}, cur.Metadata)
		note(&next)

		return s.EmailLogRepo.Update(txCtx, &next)
	})
}

func (s *emailThreadService) recordSentThread(ctx context.Context, logID, grantID string, sent *nylas.Message) error {
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := s.EmailLogRepo.GetForUpdate(txCtx, logID)
		if err != nil {
			return err
		}

		providerThreadID := lo.FromPtr(cur.PendingProviderThreadID)
		if providerThreadID == "" {
			return nil // Another caller finished it first.
		}
		if err := s.mailboxStillHolds(txCtx, lo.FromPtr(cur.ConnectionID), grantID); err != nil {
			return err
		}

		sentAt := lo.FromPtr(cur.SentAt)
		if err := s.LockInvoiceConversation(txCtx, cur.EntityID); err != nil {
			return err
		}

		threadID, err := s.RecordInvoiceThread(txCtx, &emailthread.EmailThread{
			ID:               types.GenerateUUIDWithPrefix(types.UUIDPrefixEmailThread),
			EntityType:       types.SystemEntityTypeInvoice,
			EntityID:         cur.EntityID,
			ConnectionID:     cur.ConnectionID,
			Provider:         types.EmailProviderNylas,
			ProviderThreadID: providerThreadID,
			Subject:          lo.ToPtr(cur.Subject),
			BaseModel:        types.BaseModel{CreatedAt: sentAt},
		})
		if err != nil {
			return err
		}

		if lo.FromPtr(cur.EmailThreadID) == threadID {
			return nil
		}
		// As recordMailboxSend does: a reminder shows the approved text, not its rendered layout.
		if err := s.SupersedeMailboxCopy(txCtx, threadID, lo.FromPtr(cur.ProviderMessageID), types.BareAddress(cur.FromAddress)); err != nil {
			return err
		}

		sentText, _ := nylas.SplitQuoted(nylas.HTMLToText(sent.Body))
		bodyText := lo.CoalesceOrEmpty(lo.FromPtr(cur.BodyText), cur.Metadata[emaillog.MetaReminderBody], sentText)

		fromName := lo.FromPtr(cur.FromName)
		if fromName == "" && len(sent.From) > 0 {
			fromName = sent.From[0].Name
		}

		next := emaillog.NewEmailLogBuilder(cur).WithThreadMessage(threadID, fromName, bodyText, cur.Attachments).Build()
		if err := s.EmailLogRepo.Update(txCtx, next); err != nil {
			return err
		}
		// A copy superseded above may have counted as the merchant's answer; the email replacing it never does.
		return s.RecomputeReplyState(txCtx, threadID, types.BareAddress(cur.FromAddress))
	})
}

// mailboxStillHolds keeps the mailbox's shared lock for the transaction, so it cannot change before commit.
func (s *emailThreadService) mailboxStillHolds(ctx context.Context, connID, grantID string) error {
	live, err := NewMailboxService(s.ServiceParams).HoldsGrant(ctx, connID, s.EncryptionService.Hash(grantID), false)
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

func (s *emailThreadService) clearReconcileMark(ctx context.Context, logID, providerThreadID string) error {
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := s.EmailLogRepo.GetForUpdate(txCtx, logID)
		if err != nil || lo.FromPtr(cur.PendingProviderThreadID) != providerThreadID {
			return err
		}

		next := *cur
		next.PendingProviderThreadID, next.PendingProviderThreadCursor = nil, nil
		next.Metadata = lo.Assign(types.Metadata{}, cur.Metadata)
		delete(next.Metadata, emailMetaReconcileFailedAt)

		return s.EmailLogRepo.Update(txCtx, &next)
	})
}

// markedMailboxEmails reads across tenants; each follow-up runs scoped to the email's tenant and environment.
func (s *emailThreadService) markedMailboxEmails(ctx context.Context, limit int) ([]*emaillog.EmailLog, error) {
	return s.EmailLogRepo.List(types.WithForceWriter(ctx), &types.EmailLogFilter{
		QueryFilter: &types.QueryFilter{
			Limit: lo.ToPtr(limit),
			Sort:  lo.ToPtr("updated_at"),
			Order: lo.ToPtr(types.OrderAsc),
		},
		AcrossTenants:            true,
		AllDirections:            true,
		Provider:                 types.EmailProviderNylas,
		HasPendingProviderThread: true,
	})
}

// SettleStalledConsoleReplies fails replies stuck past the window as possibly sent and applies any answer held for
// them. It reads only the database, so it works without Nylas configured.
func (s *emailThreadService) SettleStalledConsoleReplies(ctx context.Context) {
	logs, err := s.stalledConsoleReplies(ctx)
	if err != nil {
		s.Logger.Error(ctx, "could not list stalled console replies", "error", err)
		return
	}

	for _, l := range logs {
		envCtx := types.SetEnvironmentID(types.SetTenantID(ctx, l.TenantID), l.EnvironmentID)
		if err := s.takeOverStalledReply(envCtx, l.ID); err != nil {
			s.Logger.Error(envCtx, "could not settle a stalled console reply", "error", err, "email_log_id", l.ID)
		}
	}
}

// stalledConsoleReplies reads across tenants; each follow-up runs scoped to the reply's tenant and environment.
func (s *emailThreadService) stalledConsoleReplies(ctx context.Context) ([]*emaillog.EmailLog, error) {
	return s.EmailLogRepo.List(types.WithForceWriter(ctx), &types.EmailLogFilter{
		QueryFilter: &types.QueryFilter{
			Limit: lo.ToPtr(mailboxReconcileBatch),
			Sort:  lo.ToPtr("created_at"),
			Order: lo.ToPtr(types.OrderAsc),
		},
		TimeRangeFilter:  &types.TimeRangeFilter{EndTime: lo.ToPtr(clock.Now().Add(-consoleReplyWindow))},
		AcrossTenants:    true,
		AllDirections:    true,
		TemplateKeys:     []types.EmailTemplateKey{types.EmailTemplateDunningReply},
		DeliveryStatuses: []types.EmailDeliveryStatus{types.EmailDeliveryStatusQueued},
	})
}

// takeOverStalledReply locks the invoice before the log row, as recording a reply does; both writes commit together.
func (s *emailThreadService) takeOverStalledReply(ctx context.Context, logID string) error {
	log, err := s.EmailLogRepo.Get(ctx, logID)
	if err != nil {
		return err
	}

	threadID := lo.FromPtr(log.EmailThreadID)

	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if threadID != "" {
			if err := s.lockThreadInvoice(txCtx, threadID); err != nil {
				return err
			}
		}

		cur, err := s.EmailLogRepo.GetForUpdate(txCtx, logID)
		if err != nil || cur.DeliveryStatus != types.EmailDeliveryStatusQueued {
			return err
		}

		next := failReplyMaybeSent(cur, "its request stopped before recording the outcome")
		if err := s.EmailLogRepo.Update(txCtx, next); err != nil || threadID == "" {
			return err
		}

		return s.settleAnswerHeldForConsoleReply(txCtx, threadID, cur.FromAddress)
	})
}

// ReconcileMarkedMailboxEmails gives up on an email still failing a week after it was sent: the mark is cleared and
// the failure logged.
func (s *emailThreadService) ReconcileMarkedMailboxEmails(ctx context.Context) {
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

	for i, l := range marked {
		if budget.Err() != nil {
			s.Logger.Info(ctx, "stopped reconciling mailbox emails for this run; the rest wait for the next", "left", len(marked)-i)
			return
		}

		envCtx := types.SetEnvironmentID(types.SetTenantID(budget, l.TenantID), l.EnvironmentID)

		err := s.ReconcileMailboxThread(envCtx, l.ID)
		if err == nil {
			continue
		}

		s.Logger.Error(envCtx, "could not reconcile a mailbox email's thread", "error", err, "email_log_id", l.ID)
		s.afterFailedReconcile(envCtx, l.ID)
	}
}

const mailboxReconcileCleanup = 10 * time.Second

// afterFailedReconcile runs past the budget, often why it failed, so the email does not stay first and take every
// run's budget again.
func (s *emailThreadService) afterFailedReconcile(ctx context.Context, logID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mailboxReconcileCleanup)
	defer cancel()

	e, err := s.EmailLogRepo.Get(ctx, logID)
	if err != nil {
		s.Logger.Error(ctx, "could not read a mailbox email that failed to reconcile", "error", err, "email_log_id", logID)
		return
	}

	thread := lo.FromPtr(e.PendingProviderThreadID)
	if e.SentAt != nil && clock.Now().Sub(*e.SentAt) > mailboxReconcileGiveUp {
		if err := s.clearReconcileMark(ctx, logID, thread); err != nil {
			s.Logger.Error(ctx, "could not stop reconciling a mailbox email", "error", err, "email_log_id", logID)
		}

		return
	}

	failedAt := clock.Now().UTC().Format(time.RFC3339)

	if err := s.noteReconcile(ctx, logID, thread, func(next *emaillog.EmailLog) { next.Metadata[emailMetaReconcileFailedAt] = failedAt }); err != nil {
		s.Logger.Error(ctx, "could not note a failed mailbox reconcile", "error", err, "email_log_id", logID)
	}
}
