package collections

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/nylas"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

func (s *reminderService) HandleNylasWebhook(ctx context.Context, body []byte, header http.Header) error {
	event, err := nylas.ReadWebhook(body, header, s.Config.Email.Nylas.WebhookSecret)
	if err != nil {
		return err
	}

	switch {
	case event.Type.IsMessage():
		msg, err := nylas.DecodeWebhook[nylas.MessageWebhook](body)
		if err != nil {
			return err
		}

		return s.recordNylasMessage(ctx, &msg.Data.Object, event.Type.Truncated(), event.Type.Updated())
	case event.Type.IsGrant():
		grant, err := nylas.DecodeWebhook[nylas.GrantWebhook](body)
		if err != nil {
			return err
		}

		return s.Mailboxes.MarkGrantDisconnected(ctx, grant.Data.Object.GrantID)
	}

	return nil
}

// recordNylasMessage ignores updates other than a message reaching the Sent folder (read state, labels).
func (s *reminderService) recordNylasMessage(ctx context.Context, msg *nylas.Message, truncated, updated bool) error {
	if msg.ID == "" || msg.GrantID == "" || msg.ThreadID == "" {
		return nil
	}

	match, err := s.findGrantThread(ctx, msg.GrantID, msg.ThreadID)
	if errors.Is(err, errThreadNotHeld) {
		// Nylas would redeliver an error for days, and the grant's mailbox will not come to hold the thread.
		s.Logger.Info(ctx, "nylas message thread is not held by its grant after a retry, ignoring", "provider_thread_id", msg.ThreadID)
		return nil
	}

	if err == nil && match == nil {
		match, err = s.matchUnrecordedSend(ctx, msg.GrantID, msg.ThreadID)
	}

	if err != nil || match == nil {
		return err
	}

	ctx = types.SetEnvironmentID(types.SetTenantID(ctx, match.TenantID), match.EnvironmentID)

	client, err := s.Mailboxes.Client()
	if err != nil {
		return err
	}

	if updated && !claimsMailbox(msg, match.MailboxAddress) {
		// A send-as alias's message is the merchant's only once filed in Sent.
		if sent, err := client.IsSent(ctx, msg); err != nil || !sent {
			return err
		}
	}

	grantID := msg.GrantID
	if truncated || msg.Body == "" {
		if msg, err = client.GetMessage(ctx, grantID, msg.ID); err != nil {
			return err
		}
	}

	inv, err := s.InvoiceRepo.Get(ctx, match.EntityID)
	if ierr.IsNotFound(err) {
		s.Logger.Info(ctx, "dunning thread's invoice is gone, ignoring its message", "thread_id", match.ThreadID)
		return nil
	}

	if err != nil {
		return err
	}

	messageLog := newMessageLog(match, inv.CustomerID, msg)
	// Anyone can forge From and the merchant may send as an alias, so only the Sent folder makes a message the
	// merchant's; a copy claiming the mailbox outside Sent is stored inbound and leaves the reply state alone.
	sent, err := client.IsSent(ctx, msg)
	if err != nil {
		return err
	}

	if sent {
		asMailboxMessage(messageLog, match.MailboxAddress)
	}

	if !sent && claimsMailbox(msg, match.MailboxAddress) {
		s.Logger.Info(ctx, "message claims the mailbox as sender but is not in its Sent folder", "thread_id", match.ThreadID)
	}

	recorded, err := s.storeNylasMessage(ctx, messageLog, grantID, match.MailboxAddress)
	if err != nil {
		return err
	}

	if recorded {
		s.Logger.Info(ctx, "dunning email recorded", "thread_id", match.ThreadID, "direction", messageLog.Direction)
	}

	return nil
}

// storeNylasMessage skips a grant the mailbox no longer holds; its shared lock keeps it from changing until stored.
func (s *reminderService) storeNylasMessage(ctx context.Context, messageLog *emaillog.EmailLog, grantID, mailbox string) (bool, error) {
	recorded := false
	threadID, providerMessageID, sentAt := lo.FromPtr(messageLog.EmailThreadID), lo.FromPtr(messageLog.ProviderMessageID), lo.FromPtr(messageLog.SentAt)
	outbound := messageLog.Direction == types.EmailDirectionOutbound
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		live, err := s.Mailboxes.HoldsGrant(txCtx, lo.FromPtr(messageLog.ConnectionID), s.EncryptionService.Hash(grantID), false)
		if err != nil {
			return err
		}

		if !live {
			s.Logger.Info(txCtx, "mailbox no longer holds the message's grant, ignoring it", "thread_id", threadID)
			return nil
		}

		if err := s.lockThreadInvoice(txCtx, threadID); err != nil {
			return err
		}

		id, isNew, err := s.recordThreadMessage(txCtx, messageLog)
		if err != nil {
			return err
		}

		recorded = isNew
		if isNew {
			if err := s.touchThread(txCtx, threadID, sentAt); err != nil {
				return err
			}
		}

		if id == "" {
			s.Logger.Info(txCtx, "provider message is already stored outside this thread, ignoring", "thread_id", threadID)
			return nil
		}

		if !recorded && outbound {
			// Seen before, outside Sent; now filed there, it is the merchant's answer after all.
			sentID, err := s.markMessageSent(txCtx, threadID, providerMessageID, mailbox)
			if err != nil {
				return err
			}

			if sentID != "" {
				id, recorded = sentID, true
			}
		}

		if !recorded {
			return nil
		}

		return s.applyMessageReplyState(txCtx, messageLog, id, mailbox)
	})

	return recorded, err
}

func (s *reminderService) applyMessageReplyState(ctx context.Context, messageLog *emaillog.EmailLog, id, mailbox string) error {
	threadID := lo.FromPtr(messageLog.EmailThreadID)
	if messageLog.Direction == types.EmailDirectionOutbound {
		// A console reply's echo cannot say which message it answered, so it is held until the console records it.
		held, err := s.consoleAnswerHeld(ctx, threadID, mailbox)
		if err != nil {
			return err
		}

		if held {
			if err := s.setAnswerHeld(ctx, threadID, id, true); err != nil {
				return err
			}
		}
	}

	return s.recomputeReplyState(ctx, threadID, mailbox)
}

func newMessageLog(match *grantThreadMatch, customerID string, msg *nylas.Message) *emaillog.EmailLog {
	from, fromName := "", ""
	if len(msg.From) > 0 {
		from, fromName = strings.ToLower(msg.From[0].Email), msg.From[0].Name
	}
	replyTo := from
	if len(msg.ReplyTo) > 0 && strings.TrimSpace(msg.ReplyTo[0].Email) != "" {
		replyTo = strings.ToLower(strings.TrimSpace(msg.ReplyTo[0].Email))
	}

	to := make([]string, 0, len(msg.To))
	for _, a := range msg.To {
		to = append(to, strings.ToLower(a.Email))
	}
	// The Date header is the sender's; a future one would outrank every later message and pin the reply state.
	sentAt := clock.Now()
	if sent := time.Unix(msg.Date, 0).UTC(); msg.Date > 0 && sent.Before(sentAt) {
		sentAt = sent
	}
	reply, _ := nylas.SplitQuoted(nylas.HTMLToText(msg.Body))

	return &emaillog.EmailLog{
		ID:                types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG),
		EntityType:        match.EntityType,
		EntityID:          match.EntityID,
		CustomerID:        customerID,
		TemplateKey:       types.EmailTemplateCustomerReply,
		Trigger:           types.EmailTriggerInbound,
		FromAddress:       from,
		ReplyTo:           replyTo,
		ToAddresses:       to,
		Subject:           msg.Subject,
		Provider:          types.EmailProviderNylas,
		ProviderMessageID: lo.ToPtr(msg.ID),
		DeliveryStatus:    types.EmailDeliveryStatusReceived,
		SentAt:            &sentAt,
		Direction:         types.EmailDirectionInbound,
		EmailThreadID:     lo.ToPtr(match.ThreadID),
		ConnectionID:      lo.ToPtr(match.ConnectionID),
		FromName:          lo.EmptyableToPtr(fromName),
		BodyText:          lo.EmptyableToPtr(reply),
	}
}

func claimsMailbox(msg *nylas.Message, mailbox string) bool {
	return len(msg.From) > 0 && msg.From[0].Email != "" && strings.EqualFold(msg.From[0].Email, mailbox)
}

func asMailboxMessage(messageLog *emaillog.EmailLog, mailbox string) {
	messageLog.Direction = types.EmailDirectionOutbound
	messageLog.TemplateKey = types.EmailTemplateMailboxMessage
	messageLog.Trigger = types.EmailTriggerExternal
	messageLog.DeliveryStatus = types.EmailDeliveryStatusSent
	messageLog.ReplyTo = strings.ToLower(mailbox)
}

var errThreadNotHeld = errors.New("nylas message thread is not held by its grant")

// grantThreadRetryWait covers a reconnect that was installing the grant as the message arrived.
var grantThreadRetryWait = 2 * time.Second

func (s *reminderService) findGrantThread(ctx context.Context, grantID, providerThreadID string) (*grantThreadMatch, error) {
	match, err := s.findNylasThread(ctx, grantID, providerThreadID)
	if !errors.Is(err, errThreadNotHeld) {
		return match, err
	}

	timer := time.NewTimer(grantThreadRetryWait)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return nil, ierr.WithError(ctx.Err()).WithHint("The message was not recorded").Mark(ierr.ErrServiceUnavailable)
	case <-timer.C:
	}

	return s.findNylasThread(ctx, grantID, providerThreadID)
}

// findNylasThread checks every thread recorded for the provider thread id, which is unique only within one mailbox.
func (s *reminderService) findNylasThread(ctx context.Context, grantID, providerThreadID string) (*grantThreadMatch, error) {
	threads, err := s.EmailThreadRepo.List(types.WithForceWriter(ctx), &types.EmailThreadFilter{
		QueryFilter: types.NewNoLimitQueryFilter(), AcrossTenants: true,
		Provider: types.EmailProviderNylas, ProviderThreadIDs: []string{providerThreadID},
	})
	if err != nil || len(threads) == 0 {
		return nil, err
	}

	mailboxes, err := s.grantThreadMailboxes(ctx, threads, s.EncryptionService.Hash(grantID))
	if err != nil {
		return nil, err
	}

	matches := matchGrantThreads(threads, mailboxes)
	if len(matches) == 0 {
		return nil, ierr.WithError(errThreadNotHeld).
			WithHint("No dunning thread for this provider thread belongs to the mailbox that received the message").
			WithReportableDetails(map[string]any{"provider_thread_id": providerThreadID}).
			Mark(ierr.ErrValidation)
	}
	// A mailbox connected in several environments shares its grant; two matches cannot be placed safely.
	if len(matches) > 1 {
		s.Logger.Info(ctx, "nylas message matches threads in several environments, ignoring", "provider_thread_id", providerThreadID)
		return nil, nil
	}

	return matches[0], nil
}

const consoleReplyWindow = 10 * time.Minute

func (p *conversationService) consoleAnswerHeld(ctx context.Context, threadID, mailbox string) (bool, error) {
	inFlight, err := p.recentConsoleReplies(ctx, threadID, consoleReplyWindow, types.EmailDeliveryStatusQueued)
	if err != nil || len(inFlight) > 0 {
		return len(inFlight) > 0, err
	}

	// A failed one that may have been sent is not in flight: its echo is the only confirmation it will get.
	failed, err := p.recentConsoleReplies(ctx, threadID, consoleReplyWindow, types.EmailDeliveryStatusFailed)
	if err != nil {
		return false, err
	}

	unconfirmed, ok := lo.Find(failed, replyMayHaveSent)
	if !ok {
		return false, nil
	}

	return p.inboundSince(ctx, threadID, lo.FromPtr(unconfirmed.AnsweredEmailLogID), mailbox)
}

func (p *conversationService) settleAnswerHeldForConsoleReply(ctx context.Context, threadID, mailbox string, queuedAt time.Time) error {
	return p.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := p.lockThreadInvoice(txCtx, threadID); err != nil {
			return err
		}

		held, err := p.consoleAnswerHeld(txCtx, threadID, mailbox)
		if err != nil {
			return err
		}

		if !held {
			if err := p.releaseAnswerHeldForConsoleReply(txCtx, threadID, mailbox, queuedAt); err != nil {
				return err
			}
		}

		return p.recomputeReplyState(txCtx, threadID, mailbox)
	})
}

func (p *conversationService) releaseAnswerHeldForConsoleReply(ctx context.Context, threadID, mailbox string, queuedAt time.Time) error {
	latest, err := p.latestUnrecordedMessage(ctx, threadID, mailbox, queuedAt, consoleReplyWindow)
	if err != nil {
		return err
	}

	if latest == nil || latest.direction != types.EmailDirectionOutbound || !latest.afterChain {
		return nil
	}

	return p.setAnswerHeld(ctx, threadID, latest.id, false)
}
