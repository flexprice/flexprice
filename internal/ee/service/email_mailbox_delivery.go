package service

import (
	"context"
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
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/nylas"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
)

type mailboxSend struct {
	conn     *connection.Connection
	email    emailtypes.OutboundEmail
	composed *composedEmail
	// resumed: an earlier attempt may already be out, so replies may have arrived while it was unrecorded.
	resumed bool
}

// deliverFromMailbox keeps the log row locked from the final status check until the send is recorded, like the
// shared-domain path.
func (s *emailNotificationService) deliverFromMailbox(ctx context.Context, e *emaillog.EmailLog, composed *composedEmail) error {
	// One read of the mailbox serves both the check and the send, so it cannot pass one and fail the other.
	conn, grantID, client, err := s.usableMailbox(ctx, e)
	if err != nil {
		// The email keeps the sender it was queued with, so a lost mailbox fails it.
		return s.failIfPermanent(ctx, e, err)
	}
	if err := s.pinMailboxPDFLink(ctx, e, composed); err != nil {
		return err
	}
	// Saved before the send so it survives a crash mid-send: see mailboxKeyExpired.
	mayHaveSent, err := s.noteMailboxKeyUse(ctx, e.ID, conn.ID, grantID)
	if err != nil {
		return err
	}

	send := &mailboxSend{
		conn:     conn,
		email:    outboundFor(e, composed),
		composed: composed,
		resumed:  mayHaveSent,
	}

	var attempt mailboxAttempt

	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		return s.sendFromMailboxLocked(txCtx, e.ID, client, grantID, send, &attempt)
	})
	switch {
	case err != nil && attempt.sent:
		// Recorded on the second try, the email is sent; only a send left unrecorded is returned as a failure.
		return s.recordAfterFailedRecording(ctx, e.ID, send, attempt.res, err)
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
			if err := NewEmailThreadService(s.ServiceParams).ReconcileMailboxThread(ctx, e.ID); err != nil {
				s.Logger.Error(ctx, "could not read the thread of a resumed mailbox send yet", "error", err, "email_log_id", e.ID)
			}
		}
	}

	return nil
}

type mailboxAttempt struct {
	sent       bool
	res        emailtypes.SendResult
	sendErr    error
	stopped    error
	backingOff bool
}

// sendFromMailboxLocked saves a failure's marks before releasing the row lock, so a dispatcher holding an older
// copy can neither retry early nor reuse a rejected key.
func (s *emailNotificationService) sendFromMailboxLocked(ctx context.Context, id string, client nylas.Client, grantID string, send *mailboxSend, a *mailboxAttempt) error {
	cur, err := s.lockForSend(ctx, id, send.resumed, &a.stopped)
	if err != nil || cur == nil {
		return err
	}
	// A key rotated by another worker's 429 has no committed first-use time yet; the next dispatch stamps it.
	if mailboxBackingOff(cur) || cur.Metadata[types.EmailMetaKeyFirstUsed] == "" {
		a.backingOff = true
		return nil
	}
	// Nylas remembers a key per grant: a reconnected mailbox has a new grant that would send the email again.
	if stamped := cur.Metadata[types.EmailMetaKeyGrant]; stamped != "" && stamped != s.EncryptionService.Hash(grantID) {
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
	mailboxes := NewMailboxService(s.ServiceParams)
	// Archiving waits for the shared lock, so a send after an archive or reconnect is deferred to the next dispatch.
	live, err := mailboxes.HoldsGrant(ctx, send.conn.ID, s.EncryptionService.Hash(grantID), false)
	if err != nil {
		return err
	}

	if !live {
		return errMailboxChanged
	}
	// Removal marks the mailbox disconnected before archiving it; the shared lock just taken keeps it so until commit.
	current, err := mailboxes.current(ctx, send.conn.ID)
	if err != nil {
		return err
	}

	if !current.MailboxSendable() {
		return errMailboxChanged
	}

	send.email.IdempotencyKey = mailboxSendKey(cur)
	if a.res, a.sendErr = client.Send(ctx, grantID, send.email, ""); a.sendErr != nil {
		next := *cur
		marks, retryAt := mailboxFailureMarks(cur, a.sendErr)

		next.Metadata = lo.Assign(types.Metadata{}, cur.Metadata, marks)
		if retryAt != nil {
			next.NextAttemptAt = retryAt
		}

		if err := s.EmailLogRepo.Update(ctx, &next); err != nil {
			return err
		}
		// The retry time is saved, so the dispatcher waits it out like any backoff instead of counting the mailbox's
		// rate limit as the provider being down.
		a.backingOff = nylas.IsRateLimited(a.sendErr)

		return nil
	}

	a.sent = true

	return s.recordMailboxSend(ctx, cur, send, a.res)
}

func (m *mailboxSend) attachmentNames() []string {
	return lo.Map(m.composed.attachments, func(a email.Attachment, _ int) string { return a.Filename })
}

// pinMailboxPDFLink saves a presigned PDF link before the key is used: a retry under the same key must send the same
// payload, and a new presign would change it (see attachInvoiceFile).
func (s *emailNotificationService) pinMailboxPDFLink(ctx context.Context, e *emaillog.EmailLog, composed *composedEmail) error {
	link := composed.metadata[EmailMetaPDFLink]
	if link == "" || e.Metadata[EmailMetaPDFLink] == link {
		return nil
	}

	return s.transition(ctx, e.ID, func(cur *emaillog.EmailLog) *emaillog.EmailLog {
		if cur.DeliveryStatus != types.EmailDeliveryStatusQueued {
			return nil
		}

		return emaillog.NewEmailLogBuilder(cur).WithMetadata(EmailMetaPDFLink, link).Build()
	})
}

// mailboxSendKey is the log id, numbered after each 429 because Nylas caches the rejection against the old key.
func mailboxSendKey(e *emaillog.EmailLog) string {
	if n := e.Metadata[types.EmailMetaSendAttempt]; n != "" {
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

func (s *emailNotificationService) recordMailboxSend(ctx context.Context, cur *emaillog.EmailLog, send *mailboxSend, res emailtypes.SendResult) error {
	sentAt := clock.Now()

	b := emaillog.NewEmailLogBuilder(cur).
		WithProviderMessageID(res.ProviderMessageID).
		WithSentAt(sentAt).
		WithDeliveryStatus(types.EmailDeliveryStatusSent)
	for k, v := range send.composed.metadata {
		b = b.WithMetadata(k, v)
	}
	threads := NewEmailThreadService(s.ServiceParams)
	threadID := ""

	if cur.EntityType == types.SystemEntityTypeInvoice {
		var err error
		if threadID, err = s.openMailboxThread(ctx, threads, cur, send, res, sentAt); err != nil {
			return err
		}
	}
	if threadID != "" {
		// Its copy from the mailbox may have been recorded first, when the send joined a thread already recorded.
		if err := threads.SupersedeMailboxCopy(ctx, threadID, res.ProviderMessageID, types.BareAddress(cur.FromAddress)); err != nil {
			return err
		}

		bodyText := lo.CoalesceOrEmpty(cur.Metadata[emaillog.MetaReminderBody], send.composed.content.Text)

		b = b.WithThreadMessage(threadID, utils.MapString(send.conn.Metadata, "display_name"), bodyText, send.attachmentNames())
		if send.resumed && res.ProviderThreadID != "" {
			// Saved with the sent status: replies may already be in the thread, and are read from the mailbox until
			// that succeeds (ReconcileMailboxThread).
			b = b.WithPendingProviderThread(res.ProviderThreadID)
		}
	}

	if err := s.EmailLogRepo.Update(ctx, b.Build()); err != nil || threadID == "" {
		return err
	}
	// A copy superseded above may have counted as the merchant's answer; the email replacing it never does.
	return threads.RecomputeReplyState(ctx, threadID, types.BareAddress(cur.FromAddress))
}

// openMailboxThread records the thread a mailbox send to an invoice's customer opened or joined, under the invoice's
// conversation lock.
func (s *emailNotificationService) openMailboxThread(ctx context.Context, threads EmailThreadService, e *emaillog.EmailLog, send *mailboxSend, res emailtypes.SendResult, sentAt time.Time) (string, error) {
	if err := threads.LockInvoiceConversation(ctx, e.EntityID); err != nil {
		return "", err
	}

	return threads.RecordInvoiceThread(ctx, &emailthread.EmailThread{
		ID:               types.GenerateUUIDWithPrefix(types.UUIDPrefixEmailThread),
		EntityType:       types.SystemEntityTypeInvoice,
		EntityID:         e.EntityID,
		ConnectionID:     lo.ToPtr(send.conn.ID),
		Provider:         types.EmailProviderNylas,
		ProviderThreadID: res.ProviderThreadID,
		Subject:          lo.ToPtr(e.Subject),
		BaseModel:        types.BaseModel{CreatedAt: sentAt},
	})
}

// recordAfterFailedRecording retries once, then marks the email sent with its provider thread so it is never sent
// again and the first message in that thread records it (matchUnrecordedSend).
func (s *emailNotificationService) recordAfterFailedRecording(ctx context.Context, id string, send *mailboxSend, res emailtypes.SendResult, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mailboxRecordingTimeout)
	defer cancel()

	s.Logger.Error(ctx, "mailbox email sent but not recorded, retrying the recording", "error", cause, "email_log_id", id)

	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := s.EmailLogRepo.GetForUpdate(txCtx, id)
		if err != nil || cur.DeliveryStatus != types.EmailDeliveryStatusQueued {
			return err
		}

		return s.recordMailboxSend(txCtx, cur, send, res)
	})
	if err == nil {
		return nil
	}

	s.Logger.Error(ctx, "mailbox email sent but its thread could not be recorded", "error", err, "email_log_id", id)

	err = s.transition(ctx, id, func(cur *emaillog.EmailLog) *emaillog.EmailLog {
		if cur.DeliveryStatus != types.EmailDeliveryStatusQueued {
			return nil
		}

		b := emaillog.NewEmailLogBuilder(cur).WithProviderMessageID(res.ProviderMessageID).
			WithSentAt(clock.Now()).WithDeliveryStatus(types.EmailDeliveryStatusSent)
		if cur.EntityType == types.SystemEntityTypeInvoice && res.ProviderThreadID != "" {
			// The customer's reply lands in this provider thread; the webhook records the thread from it, with the
			// files saved here.
			b = b.WithPendingProviderThread(res.ProviderThreadID).WithAttachments(send.attachmentNames())
		}

		return b.Build()
	})
	if err != nil {
		s.Logger.Error(ctx, "could not mark the sent mailbox email", "error", err, "email_log_id", id)
		return errors.CombineErrors(cause, err)
	}

	return nil
}

const mailboxRecordingTimeout = 30 * time.Second

// mailboxKeyWindow: Nylas remembers a key for an hour, so past that a retry could send twice.
const mailboxKeyWindow = 50 * time.Minute

// noteMailboxKeyUse commits the key's first use before the send, and reports an attempt another worker may have sent.
func (s *emailNotificationService) noteMailboxKeyUse(ctx context.Context, id, connectionID, grantID string) (bool, error) {
	mayHaveSent := false
	err := s.transition(ctx, id, func(cur *emaillog.EmailLog) *emaillog.EmailLog {
		mayHaveSent = mailboxMayHaveSent(cur)
		// Not while waiting out a rate limit: the key's window starts with its first real send.
		sameMailbox := cur.Provider == types.EmailProviderNylas && lo.FromPtr(cur.ConnectionID) == connectionID
		if cur.DeliveryStatus != types.EmailDeliveryStatusQueued || !sameMailbox ||
			cur.Metadata[types.EmailMetaKeyFirstUsed] != "" || mailboxBackingOff(cur) {
			return nil
		}

		next := *cur
		next.Metadata = lo.Assign(types.Metadata{}, cur.Metadata, types.Metadata{
			types.EmailMetaKeyFirstUsed: clock.Now().UTC().Format(time.RFC3339),
			types.EmailMetaKeyGrant:     s.EncryptionService.Hash(grantID),
		})

		return &next
	})

	return mayHaveSent, err
}

func mailboxKeyExpired(e *emaillog.EmailLog) bool {
	at, err := time.Parse(time.RFC3339, e.Metadata[types.EmailMetaKeyFirstUsed])
	return err == nil && clock.Now().Sub(at) > mailboxKeyWindow
}

// mailboxFailureMarks gives a new key only after a 429, which sent nothing; any other failure may have reached Nylas,
// so the email is only retried under the same key.
func mailboxFailureMarks(cur *emaillog.EmailLog, sendErr error) (types.Metadata, *time.Time) {
	if !nylas.IsRateLimited(sendErr) {
		return types.Metadata{}, nil
	}

	prev, _ := strconv.Atoi(cur.Metadata[types.EmailMetaSendAttempt])
	retryAt := clock.Now().Add(mailboxRetryDelay(sendErr, prev+1))

	return types.Metadata{
		types.EmailMetaSendAttempt:  strconv.Itoa(prev + 1),
		types.EmailMetaKeyFirstUsed: "", // the next attempt uses a new key
		types.EmailMetaKeyGrant:     "",
	}, &retryAt
}

// Without a Retry-After, a rate-limited mailbox send waits 30s, doubling per attempt up to 30 minutes.
const (
	mailboxRetryBase = 30 * time.Second
	mailboxRetryMax  = 30 * time.Minute
)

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

var errMailboxBackoff = errors.New("mailbox email is waiting out a rate limit")

var errMailboxChanged = errors.New("mailbox changed before sending")

func mailboxBackingOff(e *emaillog.EmailLog) bool {
	return e.NextAttemptAt != nil && clock.Now().Before(*e.NextAttemptAt)
}

// queuedForDispatch adds backing-off mailbox emails whose mailbox is no longer usable, so they fail now rather than
// after the wait.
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
		return c.ID, c.MailboxSendable()
	})
	now := clock.Now()

	stranded, err := s.EmailLogRepo.List(ctx, &types.EmailLogFilter{
		QueryFilter: &types.QueryFilter{
			Limit: lo.ToPtr(limit),
			Sort:  lo.ToPtr("created_at"),
			Order: lo.ToPtr(types.OrderAsc),
		},
		TimeRangeFilter:      &types.TimeRangeFilter{StartTime: lo.ToPtr(now.Add(-24 * time.Hour))},
		DeliveryStatuses:     []types.EmailDeliveryStatus{types.EmailDeliveryStatusQueued},
		RetryWaitingAt:       &now,
		ExcludeConnectionIDs: usable,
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

func (s *emailNotificationService) failIfMailboxUnusable(ctx context.Context, e *emaillog.EmailLog) error {
	if _, _, _, cause := s.usableMailbox(ctx, e); cause != nil {
		return s.failIfPermanent(ctx, e, cause)
	}

	return nil
}

// mailboxMayHaveSent: the key stamp is committed before each send and cleared only after a 429, so such an email
// stays on the mailbox where the same key cannot send it twice.
func mailboxMayHaveSent(e *emaillog.EmailLog) bool {
	return e.Metadata[types.EmailMetaKeyFirstUsed] != ""
}

func (s *emailNotificationService) usableMailbox(ctx context.Context, e *emaillog.EmailLog) (*connection.Connection, string, nylas.Client, error) {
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

	mailboxes := NewMailboxService(s.ServiceParams)
	conn, grantID, err := mailboxes.Grant(ctx, connectionID)
	if err != nil {
		return nil, "", nil, err
	}

	client, err := mailboxes.Client()
	if err != nil {
		return nil, "", nil, err
	}

	return conn, grantID, client, nil
}
