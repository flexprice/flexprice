package service

import (
	"context"
	"net/mail"
	"sort"
	"strconv"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/email"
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
	// resumed: an earlier attempt may already be out, so replies may have arrived while it was unrecorded.
	resumed bool
}

// deliverFromMailbox sends a queued email from the connected mailbox named on its log and records it as the first
// message of a thread on the invoice, so the customer's reply can be matched to the invoice.
// Like the shared-domain path, the log row stays locked from the final status check until the send is recorded, and
// the log id is the provider idempotency key.
func (s *emailNotificationService) deliverFromMailbox(ctx context.Context, e *emaillog.EmailLog, composed *composedEmail) error {
	// One read of the mailbox serves both the check and the send, so it cannot pass one and fail the other.
	conn, grantID, client, err := s.usableMailbox(ctx, e)
	if err != nil {
		// The mailbox was lost after the first check: the same locked fallback applies. A switched email goes on its
		// next dispatch, composed for the shared sender.
		return s.fallBackAfterComposing(ctx, e, err)
	}
	// Saved before the send so it survives a crash mid-send: see mailboxKeyExpired.
	mayHaveSent, err := s.noteMailboxKeyUse(ctx, e.ID, conn.ID, grantID)
	if err != nil {
		return err
	}
	send := &mailboxSend{conn: conn, email: outboundFor(e, composed), composed: composed, resumed: mayHaveSent}
	var attempt mailboxAttempt
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		return s.sendFromMailboxLocked(txCtx, e.ID, client, grantID, send, &attempt)
	})
	switch {
	case err != nil && attempt.sent:
		s.recordAfterFailedRecording(ctx, e.ID, send, attempt.res, err)
		return err
	case err != nil:
		return err
	case attempt.backingOff:
		return errMailboxBackoff
	case attempt.stopped != nil:
		return s.failIfPermanent(ctx, e, attempt.stopped)
	case attempt.sendErr != nil:
		return s.failIfPermanent(ctx, e, attempt.sendErr)
	case attempt.sent:
		s.Logger.Info(ctx, "email sent from connected mailbox", "email_log_id", e.ID, "connection_id", conn.ID)
		if send.resumed {
			// Read at once; the mark saved with the sent status has the dispatcher retry until it succeeds.
			if err := (&reminderService{ServiceParams: s.ServiceParams}).reconcileMailboxThread(ctx, e.ID); err != nil {
				s.Logger.Error(ctx, "could not read the thread of a resumed mailbox send yet", "error", err, "email_log_id", e.ID)
			}
		}
	}
	return nil
}

// mailboxAttempt is what one locked send attempt did.
type mailboxAttempt struct {
	sent       bool
	res        emailtypes.SendResult
	sendErr    error
	stopped    error
	backingOff bool
}

// sendFromMailboxLocked sends under the log's row lock. The rate-limit wait and the idempotency key come from the
// locked row, and a failure's marks are saved before the lock is released, so a concurrent dispatcher holding an
// older copy of the log can neither retry early nor reuse a rejected key.
func (s *emailNotificationService) sendFromMailboxLocked(ctx context.Context, id string, client *nylas.Client, grantID string, send *mailboxSend, a *mailboxAttempt) error {
	cur, err := s.lockForSend(ctx, id, &a.stopped)
	if err != nil || cur == nil {
		return err
	}
	if !sameMailbox(cur, send.conn.ID) {
		// Another worker moved it to the shared sender while this one was preparing; that send owns it now, so this
		// attempt is deferred rather than counted as sent.
		return errSenderSwitched
	}
	// The current key must have a committed first-use time before it is sent. One rotated by another worker's 429
	// after this attempt stamped the old key has none yet, so this attempt waits for the next dispatch to stamp it.
	if mailboxBackingOff(cur) || cur.Metadata[emailMetaKeyFirstUsed] == "" {
		a.backingOff = true
		return nil
	}
	// Nylas remembers a key per grant: a reconnected mailbox has a new grant that would send the email again.
	if stamped := cur.Metadata[emailMetaKeyGrant]; stamped != "" && stamped != s.EncryptionService.Hash(grantID) {
		a.stopped = ierr.NewError("mailbox send may have gone out").
			WithHint("The mailbox was reconnected after an attempt that may have sent this email, so it was not sent again").
			Mark(ierr.ErrInvalidOperation)
		return nil
	}
	if mailboxKeyExpired(cur) {
		a.stopped = ierr.NewError("mailbox send may have gone out").
			WithHint("An earlier attempt may have sent this email, and it is too late to retry it safely, so it was not sent again").
			Mark(ierr.ErrInvalidOperation)
		return nil
	}
	// Archiving the mailbox waits for this share lock, so a send that starts after an archive or reconnect is deferred;
	// the next dispatch falls back or uses the new grant.
	live, err := mailboxHoldsGrant(ctx, s.ServiceParams, send.conn.ID, s.EncryptionService.Hash(grantID), false)
	if err != nil {
		return err
	}
	if !live {
		return errSenderSwitched
	}
	send.email.IdempotencyKey = mailboxSendKey(cur)
	if a.res, a.sendErr = client.Send(ctx, grantID, send.email, ""); a.sendErr != nil {
		next := *cur
		marks, retryAt := mailboxFailureMarks(cur, a.sendErr)
		next.Metadata = lo.Assign(types.Metadata{}, cur.Metadata, marks)
		if retryAt != nil {
			next.NextAttemptAt = retryAt
		}
		return s.EmailLogRepo.Update(ctx, &next)
	}
	a.sent = true
	return s.recordMailboxSend(ctx, cur, send, a.res)
}

// sameMailbox reports whether the locked log is still routed to the mailbox a send was prepared for.
func sameMailbox(e *emaillog.EmailLog, connectionID string) bool {
	return e.Provider == types.EmailProviderNylas && lo.FromPtr(e.ConnectionID) == connectionID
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
	// Only invoice emails open a dunning conversation; the log is its first message.
	threadID := ""
	if cur.EntityType == types.SystemEntityTypeInvoice {
		var err error
		if threadID, err = s.openMailboxThread(ctx, cur, send, res, sentAt); err != nil {
			return err
		}
		// Its copy from the mailbox may have been recorded first, when the send joined a thread already recorded.
		if err := supersedeMailboxCopy(ctx, s.ServiceParams, threadID, res.ProviderMessageID, bareAddress(cur.FromAddress)); err != nil {
			return err
		}
		attachments := lo.Map(send.composed.attachments, func(a email.Attachment, _ int) string { return a.Filename })
		// The thread shows what the person wrote, not the layout around it.
		bodyText := lo.CoalesceOrEmpty(cur.Metadata[emailMetaReminderBody], send.composed.content.Text)
		b = b.WithThreadMessage(threadID, metadataString(send.conn.Metadata, "display_name"), bodyText, attachments)
		if send.resumed && res.ProviderThreadID != "" {
			// Saved with the sent status: replies may already be in the thread, and are read from the mailbox until
			// that succeeds (reconcileMailboxThread).
			b = b.WithPendingProviderThread(res.ProviderThreadID)
		}
	}
	if err := s.EmailLogRepo.Update(ctx, b.Build()); err != nil || threadID == "" {
		return err
	}
	// A copy superseded above may have counted as the merchant's answer; the email replacing it never does.
	return recomputeReplyState(ctx, s.ServiceParams, threadID, bareAddress(cur.FromAddress))
}

// openMailboxThread records the dunning thread a mailbox email started, or moves on the one it was sent into.
func (s *emailNotificationService) openMailboxThread(ctx context.Context, e *emaillog.EmailLog, send *mailboxSend, res emailtypes.SendResult, sentAt time.Time) (string, error) {
	if err := lockInvoiceConversation(ctx, s.ServiceParams, e.EntityID); err != nil {
		return "", err
	}
	return recordInvoiceThread(ctx, s.ServiceParams, &emailthread.EmailThread{
		ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_THREAD),
		EntityType:       types.SystemEntityTypeInvoice,
		EntityID:         e.EntityID,
		ConnectionID:     lo.ToPtr(send.conn.ID),
		Provider:         types.EmailProviderNylas,
		ProviderThreadID: res.ProviderThreadID,
		Subject:          lo.ToPtr(e.Subject),
		LastMessageAt:    &sentAt,
	})
}

// recordAfterFailedRecording handles a send Nylas accepted whose recording failed. It tries the recording once more,
// so the thread that will receive the customer's reply still exists. Failing that, it marks the email sent, so it is
// never sent again, with its provider thread, so the first message in that thread records it (matchUnrecordedSend).
func (s *emailNotificationService) recordAfterFailedRecording(ctx context.Context, id string, send *mailboxSend, res emailtypes.SendResult, cause error) {
	s.Logger.Error(ctx, "mailbox email sent but not recorded, retrying the recording", "error", cause, "email_log_id", id)
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := s.EmailLogRepo.GetForUpdate(txCtx, id)
		if err != nil || cur.DeliveryStatus != types.EmailDeliveryStatusQueued {
			return err
		}
		return s.recordMailboxSend(txCtx, cur, send, res)
	})
	if err == nil {
		return
	}
	s.Logger.Error(ctx, "mailbox email sent but its thread could not be recorded", "error", err, "email_log_id", id)
	err = s.transition(ctx, id, func(cur *emaillog.EmailLog) *emaillog.EmailLog {
		if cur.DeliveryStatus != types.EmailDeliveryStatusQueued {
			return nil
		}
		b := emaillog.NewEmailLogBuilder(cur).WithProviderMessageID(res.ProviderMessageID).
			WithSentAt(clock.Now()).WithDeliveryStatus(types.EmailDeliveryStatusSent)
		if cur.EntityType == types.SystemEntityTypeInvoice && res.ProviderThreadID != "" {
			// The customer's reply lands in this provider thread; the webhook records the thread from it.
			b = b.WithPendingProviderThread(res.ProviderThreadID)
		}
		return b.Build()
	})
	if err != nil {
		s.Logger.Error(ctx, "could not mark the sent mailbox email", "error", err, "email_log_id", id)
	}
}

// mailboxKeyWindow is how long a retry may reuse an idempotency key. Nylas remembers a key for an hour; past that a
// retry of a send that may have gone out could send it twice, so it is not retried.
const mailboxKeyWindow = 50 * time.Minute

// noteMailboxKeyUse records when the email's current idempotency key is first sent, committed before the send. It
// reports whether the locked row already showed an attempt that may have sent, as another worker's can after this
// one read the email.
func (s *emailNotificationService) noteMailboxKeyUse(ctx context.Context, id, connectionID, grantID string) (bool, error) {
	mayHaveSent := false
	err := s.transition(ctx, id, func(cur *emaillog.EmailLog) *emaillog.EmailLog {
		mayHaveSent = mailboxMayHaveSent(cur)
		// Not while waiting out a rate limit: the key's window starts with its first real send.
		if cur.DeliveryStatus != types.EmailDeliveryStatusQueued || !sameMailbox(cur, connectionID) ||
			cur.Metadata[emailMetaKeyFirstUsed] != "" || mailboxBackingOff(cur) {
			return nil
		}
		next := *cur
		next.Metadata = lo.Assign(types.Metadata{}, cur.Metadata, types.Metadata{
			emailMetaKeyFirstUsed: clock.Now().UTC().Format(time.RFC3339),
			emailMetaKeyGrant:     s.EncryptionService.Hash(grantID),
		})
		return &next
	})
	return mayHaveSent, err
}

// mailboxKeyExpired reports an email whose current key was first sent longer ago than Nylas deduplicates.
func mailboxKeyExpired(e *emaillog.EmailLog) bool {
	at, err := time.Parse(time.RFC3339, e.Metadata[emailMetaKeyFirstUsed])
	return err == nil && clock.Now().Sub(at) > mailboxKeyWindow
}

// mailboxFailureMarks records what a failed send means for the next attempt. A 429 sent nothing: the next attempt
// gets a new key, after the wait Nylas asked for. Any other failure may have reached Nylas, so the email is marked as
// possibly sent: it is only ever retried from this mailbox under the same key, never moved to the shared sender.
// It returns the metadata to merge and, after a 429, when the next attempt may run.
func mailboxFailureMarks(cur *emaillog.EmailLog, sendErr error) (types.Metadata, *time.Time) {
	if !nylas.IsRateLimited(sendErr) {
		return types.Metadata{emailMetaSendUncertain: "true"}, nil
	}
	prev, _ := strconv.Atoi(cur.Metadata[emailMetaSendAttempt])
	retryAt := clock.Now().Add(mailboxRetryDelay(sendErr, prev+1))
	return types.Metadata{
		emailMetaSendAttempt:  strconv.Itoa(prev + 1),
		emailMetaKeyFirstUsed: "", // the next attempt uses a new key
		emailMetaKeyGrant:     "",
	}, &retryAt
}

// Without a Retry-After, a rate-limited mailbox send waits 30s, doubling per attempt up to 30 minutes.
const (
	mailboxRetryBase = 30 * time.Second
	mailboxRetryMax  = 30 * time.Minute
)

// mailboxRetryDelay is how long to wait before retrying a rate-limited send: what Nylas asked for, in full, else
// backoff. The 24-hour send deadline still applies to a very long wait.
func mailboxRetryDelay(err error, attempt int) time.Duration {
	if d := nylas.RetryAfter(err); d > 0 {
		return d
	}
	d := mailboxRetryBase
	for i := 1; i < attempt && d < mailboxRetryMax; i++ {
		d *= 2
	}
	return min(d, mailboxRetryMax)
}

// errMailboxBackoff leaves a rate-limited mailbox email queued until Nylas's requested wait has passed.
var errMailboxBackoff = errors.New("mailbox email is waiting out a rate limit")

// errSenderSwitched leaves an email queued that moved to the shared sender after it was composed for the mailbox.
var errSenderSwitched = errors.New("email moved to the shared sender")

// mailboxBackingOff reports a mailbox email still inside its rate-limit wait.
func mailboxBackingOff(e *emaillog.EmailLog) bool {
	return e.NextAttemptAt != nil && clock.Now().Before(*e.NextAttemptAt)
}

// queuedForDispatch returns up to limit queued emails of the environment in ctx, manual sends first, then oldest first:
// ListQueued's batch, plus mailbox emails waiting out a rate limit whose mailbox is no longer usable, so they fall
// back to the shared sender at once rather than after the wait.
func (s *emailNotificationService) queuedForDispatch(ctx context.Context, limit int) ([]*emaillog.EmailLog, error) {
	ready, err := s.EmailLogRepo.ListQueued(ctx, limit)
	if err != nil {
		return nil, err
	}
	mailboxes, err := s.ConnectionRepo.List(ctx, &types.ConnectionFilter{ProviderType: types.SecretProviderNylas})
	if err != nil {
		return nil, err
	}
	usable := lo.FilterMap(mailboxes, func(c *connection.Connection, _ int) (string, bool) {
		return c.ID, metadataString(c.Metadata, "sender_status") != "reauth_required"
	})
	now := clock.Now()
	stranded, err := s.EmailLogRepo.List(ctx, &types.EmailLogFilter{
		QueryFilter:      &types.QueryFilter{Limit: lo.ToPtr(limit), Sort: lo.ToPtr("created_at"), Order: lo.ToPtr(types.OrderAsc)},
		TimeRangeFilter:  &types.TimeRangeFilter{StartTime: lo.ToPtr(now.Add(-24 * time.Hour))},
		DeliveryStatuses: []types.EmailDeliveryStatus{types.EmailDeliveryStatusQueued},
		RetryWaitingAt:   &now, ExcludeConnectionIDs: usable,
	})
	if err != nil {
		return nil, err
	}
	queued := lo.UniqBy(append(ready, stranded...), func(e *emaillog.EmailLog) string { return e.ID })
	queued = lo.Reject(queued, func(e *emaillog.EmailLog, _ int) bool { return e.TemplateKey == types.EmailTemplateDunningReply })
	sort.SliceStable(queued, func(i, j int) bool {
		mi, mj := queued[i].Trigger == types.EmailTriggerManual, queued[j].Trigger == types.EmailTriggerManual
		if mi != mj {
			return mi
		}
		return queued[i].CreatedAt.Before(queued[j].CreatedAt)
	})
	return lo.Slice(queued, 0, limit), nil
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
	if !s.Config.Email.IsProviderConfigured() || s.EmailProvider == nil || sharedReplyTo == "" || mailboxMayHaveSent(e) {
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
		if cur.DeliveryStatus != types.EmailDeliveryStatusQueued || cur.Provider != types.EmailProviderNylas || mailboxMayHaveSent(cur) {
			return nil
		}
		next := *cur
		next.Provider = s.EmailProvider.Name()
		next.FromAddress = senderAddress(s.Config.Email.SenderLocalPart, s.Config.Email.SenderDomain, cur.TenantID, name)
		next.ReplyTo = sharedReplyTo
		next.Metadata = lo.Assign(types.Metadata{}, cur.Metadata, types.Metadata{emailMetaMailboxFallback: reason})
		next.ConnectionID = nil
		moved, switched = &next, true
		return s.EmailLogRepo.Update(txCtx, &next)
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

// mailboxMayHaveSent reports an email an earlier mailbox attempt may have sent: one whose send failed without a clear
// rejection, or whose key was stamped for a send that never recorded an outcome, as when the process stopped mid-send.
// Such an email stays on the mailbox, where a retry under the same key cannot send it twice.
func mailboxMayHaveSent(e *emaillog.EmailLog) bool {
	return e.Metadata[emailMetaSendUncertain] != "" || e.Metadata[emailMetaKeyFirstUsed] != ""
}

// mailboxUsable reports why the queued mailbox cannot send, before any provider call.
func (s *emailNotificationService) mailboxUsable(ctx context.Context, e *emaillog.EmailLog) error {
	_, _, _, err := s.usableMailbox(ctx, e)
	return err
}

// usableMailbox loads the queued mailbox, its grant id and the Nylas client, or says why the mailbox cannot send.
func (s *emailNotificationService) usableMailbox(ctx context.Context, e *emaillog.EmailLog) (*connection.Connection, string, *nylas.Client, error) {
	connectionID := lo.FromPtr(e.ConnectionID)
	if connectionID == "" {
		return nil, "", nil, ierr.NewError("email has no mailbox").
			WithHint("The mailbox this email was queued for is unknown").
			Mark(ierr.ErrValidation)
	}
	// A mailbox send invites replies into the thread; without the webhook secret they would all be rejected.
	if s.Config.Email.Nylas.WebhookSecret == "" {
		return nil, "", nil, ierr.NewError("mailbox replies cannot be received").
			WithHint("Set the Nylas webhook secret so replies to mailbox emails reach their conversations").
			Mark(ierr.ErrInvalidOperation)
	}
	conn, grantID, err := nylasGrant(ctx, s.ServiceParams, connectionID)
	if err != nil {
		return nil, "", nil, err
	}
	client, err := nylasClient(s.ServiceParams)
	if err != nil {
		return nil, "", nil, err
	}
	return conn, grantID, client, nil
}

// fallBackAfterComposing handles a mailbox that became unusable after the email was composed for it. The locked
// fallback moves it to the shared sender when that is safe, and the switched email is left queued to be composed
// again; otherwise the fallback has failed it permanently or returned a transient error for retry. A mailbox that is
// usable again by the time the fallback looks keeps the email queued for the next dispatch.
func (s *emailNotificationService) fallBackAfterComposing(ctx context.Context, e *emaillog.EmailLog, cause error) error {
	moved, err := s.fallBackIfMailboxUnusable(ctx, e)
	switch {
	case err != nil:
		return err
	case moved.DeliveryStatus != types.EmailDeliveryStatusQueued:
		return nil
	case moved.Provider != types.EmailProviderNylas:
		return errSenderSwitched
	default:
		return cause
	}
}

// bareAddress is the address of "Name <email>", or s unchanged when it does not parse.
func bareAddress(s string) string {
	if a, err := mail.ParseAddress(s); err == nil {
		return a.Address
	}
	return s
}
