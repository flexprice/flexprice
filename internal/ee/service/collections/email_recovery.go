package collections

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/email/nylas"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// unrecordedSend is a mailbox email that Nylas accepted but whose thread could not be recorded.
type unrecordedSend struct {
	logID, tenantID, environmentID string
}

// matchUnrecordedSend places a message whose provider thread has no dunning thread (readUnmatchedGrantThread): a thread
// recorded since the first lookup is matched, one whose recording failed is rebuilt from its email, and a send that
// may be out unrecorded gets a retryable error so Nylas redelivers. Other mail is ignored.
func (s *reminderService) matchUnrecordedSend(ctx context.Context, grantID, providerThreadID string) (*grantThreadMatch, error) {
	state, err := readUnmatchedGrantThread(ctx, s.ServiceParams, s.EncryptionService.Hash(grantID), providerThreadID)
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
		if err := s.reconcileMailboxThread(envCtx, u.ID); err != nil {
			return nil, err
		}

		return s.findNylasThread(ctx, grantID, providerThreadID)
	// A queued email with a stamped key may be out unrecorded: the stamp is committed before each send and cleared by
	// a 429.
	case state.sendActive:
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

	providerThreadID := lo.FromPtr(e.PendingProviderThreadID)
	if providerThreadID == "" {
		return nil
	}

	connID := lo.FromPtr(e.ConnectionID)

	_, grantID, err := service.NylasGrant(ctx, s.ServiceParams, connID)
	if err != nil {
		return err
	}

	client, err := service.RequireNylasClient(s.ServiceParams)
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

		if err := s.noteReconcile(ctx, logID, providerThreadID, func(next *emaillog.EmailLog) {
			next.PendingProviderThreadCursor = lo.ToPtr(cursor)
		}); err != nil {
			return err
		}
	}

	s.Logger.Info(ctx, "read part of a sent mailbox email's thread; the next run resumes it", "email_log_id", logID, "messages", recorded)

	return nil
}

// noteReconcile notes progress on a marked email, such as how far its thread has been read, unless the mark was
// cleared or changed. The write also moves the email's updated_at, which orders the marked queue.
func (s *reminderService) noteReconcile(ctx context.Context, logID, providerThreadID string, note func(next *emaillog.EmailLog)) error {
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

// recordSentThread records, under the log's lock, the thread and sent message of a marked mailbox email.
func (s *reminderService) recordSentThread(ctx context.Context, logID, grantID string, sent *nylas.Message) error {
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := s.EmailLogRepo.GetForUpdate(txCtx, logID)
		if err != nil {
			return err
		}

		providerThreadID := lo.FromPtr(cur.PendingProviderThreadID)
		if providerThreadID == "" {
			return nil // Another caller finished it first.
		}
		// The sent message was read with grantID; it is recorded only while the mailbox still holds that grant.
		if err := s.mailboxStillHolds(txCtx, lo.FromPtr(cur.ConnectionID), grantID); err != nil {
			return err
		}

		sentAt := lo.FromPtr(cur.SentAt)
		if err := lockInvoiceConversation(txCtx, s.ServiceParams, cur.EntityID); err != nil {
			return err
		}

		threadID, err := recordInvoiceThread(txCtx, s.ServiceParams, &emailthread.EmailThread{
			ID:               types.GenerateUUIDWithPrefix(types.UUIDPrefixEmailThread),
			EntityType:       types.SystemEntityTypeInvoice,
			EntityID:         cur.EntityID,
			ConnectionID:     cur.ConnectionID,
			Provider:         types.EmailProviderNylas,
			ProviderThreadID: providerThreadID,
			Subject:          lo.ToPtr(cur.Subject),
			LastMessageAt:    &sentAt,
		})
		if err != nil {
			return err
		}

		if lo.FromPtr(cur.EmailThreadID) == threadID {
			return nil
		}
		// The log is the thread's first message. As recordMailboxSend places it: a reminder shows the text that was
		// approved, not its rendered layout.
		if err := supersedeMailboxCopy(txCtx, s.ServiceParams, threadID, lo.FromPtr(cur.ProviderMessageID), service.BareAddress(cur.FromAddress)); err != nil {
			return err
		}

		sentText, _ := nylas.SplitQuoted(nylas.HTMLToText(sent.Body))
		bodyText := lo.CoalesceOrEmpty(lo.FromPtr(cur.BodyText), cur.Metadata[service.EmailMetaReminderBody], sentText)

		fromName := lo.FromPtr(cur.FromName)
		if fromName == "" && len(sent.From) > 0 {
			fromName = sent.From[0].Name
		}

		next := emaillog.NewEmailLogBuilder(cur).WithThreadMessage(threadID, fromName, bodyText, cur.Attachments).Build()
		if err := s.EmailLogRepo.Update(txCtx, next); err != nil {
			return err
		}
		// A copy superseded above may have counted as the merchant's answer; the email replacing it never does.
		return recomputeReplyState(txCtx, s.ServiceParams, threadID, service.BareAddress(cur.FromAddress))
	})
}

// mailboxStillHolds refuses once the mailbox no longer holds the grant its thread is being read with; in a
// transaction it holds the mailbox's shared lock, so the mailbox cannot change before the transaction commits.
func (s *reminderService) mailboxStillHolds(ctx context.Context, connID, grantID string) error {
	live, err := service.MailboxHoldsGrant(ctx, s.ServiceParams, connID, s.EncryptionService.Hash(grantID), false)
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

// markedMailboxEmails lists sent mailbox emails whose threads still need reconciling, least recently updated first,
// across tenants (EmailLogFilter.AcrossTenants), from the small partial index on the mark. Each follow-up runs scoped
// to the email's own tenant and environment.
func (s *reminderService) markedMailboxEmails(ctx context.Context, limit int) ([]unrecordedSend, error) {
	logs, err := s.EmailLogRepo.List(types.WithForceWriter(ctx), &types.EmailLogFilter{
		QueryFilter:   &types.QueryFilter{Limit: lo.ToPtr(limit), Sort: lo.ToPtr("updated_at"), Order: lo.ToPtr(types.OrderAsc)},
		AcrossTenants: true, AllDirections: true, Provider: types.EmailProviderNylas, HasPendingProviderThread: true,
	})
	if err != nil {
		return nil, err
	}

	return unrecordedSends(logs), nil
}

func unrecordedSends(logs []*emaillog.EmailLog) []unrecordedSend {
	out := make([]unrecordedSend, 0, len(logs))
	for _, l := range logs {
		out = append(out, unrecordedSend{logID: l.ID, tenantID: l.TenantID, environmentID: l.EnvironmentID})
	}

	return out
}

// settleStalledConsoleReplies takes over console replies whose request stopped mid-send and is past the console
// reply window. Each is marked failed with a reason saying it may have been sent, and a mailbox answer held
// for it applies: past the window, outbound messages count as the merchant's own answers.
// It reads only the database, so it runs without Nylas: a reply stopped before the key was removed still settles.
func (s *reminderService) settleStalledConsoleReplies(ctx context.Context) {
	logs, err := s.stalledConsoleReplies(ctx)
	if err != nil {
		s.Logger.Error(ctx, "could not list stalled console replies", "error", err)
		return
	}

	for _, u := range unrecordedSends(logs) {
		envCtx := types.SetEnvironmentID(types.SetTenantID(ctx, u.tenantID), u.environmentID)
		if err := s.takeOverStalledReply(envCtx, u.logID); err != nil {
			s.Logger.Error(envCtx, "could not settle a stalled console reply", "error", err, "email_log_id", u.logID)
		}
	}
}

// stalledConsoleReplies lists, across tenants (EmailLogFilter.AcrossTenants), console replies still queued past the
// console reply window, oldest first. Taking one over fails it, so it is listed once. Each follow-up runs scoped to the reply's own tenant
// and environment.
func (s *reminderService) stalledConsoleReplies(ctx context.Context) ([]*emaillog.EmailLog, error) {
	return s.EmailLogRepo.List(types.WithForceWriter(ctx), &types.EmailLogFilter{
		QueryFilter:     &types.QueryFilter{Limit: lo.ToPtr(mailboxReconcileBatch), Sort: lo.ToPtr("created_at"), Order: lo.ToPtr(types.OrderAsc)},
		TimeRangeFilter: &types.TimeRangeFilter{EndTime: lo.ToPtr(clock.Now().Add(-consoleReplyWindow))},
		AcrossTenants:   true, AllDirections: true,
		TemplateKeys:     []types.EmailTemplateKey{types.EmailTemplateDunningReply},
		DeliveryStatuses: []types.EmailDeliveryStatus{types.EmailDeliveryStatusQueued},
	})
}

// takeOverStalledReply marks a console reply still queued failed, as possibly sent, and applies the answer held for
// it, unless its request finished it meanwhile, another reply still holds that answer, or the customer wrote after the
// message it answered. Both commit together under the invoice's lock, taken before the log's row as recording a reply
// does, so a failure leaves it to retry.
func (s *reminderService) takeOverStalledReply(ctx context.Context, logID string) error {
	log, err := s.EmailLogRepo.Get(ctx, logID)
	if err != nil {
		return err
	}

	threadID := lo.FromPtr(log.EmailThreadID)

	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if threadID != "" {
			if err := lockThreadInvoice(txCtx, s.ServiceParams, threadID); err != nil {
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

		newer, err := inboundSince(txCtx, s.ServiceParams, threadID, lo.FromPtr(cur.AnsweredEmailLogID), cur.FromAddress)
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
		s.afterFailedReconcile(envCtx, u.logID)
	}
}

// mailboxReconcileCleanup bounds the writes after a failed reconcile, which run past the run's budget.
const mailboxReconcileCleanup = 10 * time.Second

// afterFailedReconcile sends a marked email that failed to reconcile to the back of the queue, or gives it up once a
// week old. It runs even when the run's budget ran out, often why it failed: otherwise the email would stay first
// in the queue and take every run's budget again.
func (s *reminderService) afterFailedReconcile(ctx context.Context, logID string) {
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
