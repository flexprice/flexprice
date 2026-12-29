package collections

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/nylas"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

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
	if err := s.applySentFolder(ctx, client, grantID, match, msg, messageLog); err != nil {
		return err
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

// applySentFolder makes messageLog the merchant's when msg is filed in Sent. Anyone can forge From and the merchant may
// send as an alias, so only the Sent folder makes a message the merchant's; a copy claiming the mailbox outside Sent is
// stored inbound and leaves the reply state alone.
func (s *reminderService) applySentFolder(ctx context.Context, client nylas.Client, grantID string, match *grantThreadMatch, msg *nylas.Message, messageLog *emaillog.EmailLog) error {
	sent, err := client.IsSent(ctx, msg)
	if err != nil {
		return err
	}

	if !sent {
		if claimsMailbox(msg, match.MailboxAddress) {
			s.Logger.Info(ctx, "message claims the mailbox as sender but is not in its Sent folder", "thread_id", match.ThreadID)
		}

		return nil
	}

	if msg.Headers == nil {
		// A notification carries no headers; they are read only while a console reply's copy may be this message.
		awaits, err := s.awaitsReplyCopy(ctx, match.ThreadID)
		if err != nil {
			return err
		}

		if awaits {
			if msg, err = client.GetMessage(ctx, grantID, msg.ID); err != nil {
				return err
			}
		}
	}

	asMailboxMessage(messageLog, match.MailboxAddress)

	if replyID := msg.Header(consoleReplyHeader); replyID != "" {
		messageLog.Metadata = types.Metadata{emaillog.MetaConsoleReplyID: replyID}
	}

	return nil
}

// storeNylasMessage skips a grant the mailbox no longer holds; its shared lock keeps it from changing until stored.
func (s *reminderService) storeNylasMessage(ctx context.Context, messageLog *emaillog.EmailLog, grantID, mailbox string) (bool, error) {
	recorded := false
	threadID := lo.FromPtr(messageLog.EmailThreadID)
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

		if id == "" {
			s.Logger.Info(txCtx, "provider message is already stored outside this thread, ignoring", "thread_id", threadID)
			return nil
		}

		if !recorded && outbound {
			// Seen before, outside Sent; now filed there, it is the merchant's answer after all.
			sentID, err := s.markMessageSent(txCtx, messageLog, mailbox)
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
		if _, err := s.recordConsoleReplyCopies(ctx, threadID, mailbox); err != nil {
			return err
		}

		// A console reply's copy cannot say which message it answered, so it is held until the console records it.
		held, err := s.consoleAnswerHeld(ctx, threadID)
		if err != nil {
			return err
		}

		if held {
			if err := s.setAnswerHeld(ctx, threadID, id, true, nil); err != nil {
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

// awaitsReplyCopy reports a console reply in the thread that is sending or may have been sent, whose Sent copy is
// still to be recorded.
func (p *conversationService) awaitsReplyCopy(ctx context.Context, threadID string) (bool, error) {
	filter := threadLogFilter(threadID)
	filter.AnyStatus = false
	filter.TemplateKeys = []types.EmailTemplateKey{types.EmailTemplateDunningReply}
	filter.DeliveryStatuses = []types.EmailDeliveryStatus{types.EmailDeliveryStatusQueued, types.EmailDeliveryStatusFailed}

	logs, err := p.EmailLogRepo.List(types.WithForceWriter(ctx), filter)

	return lo.ContainsBy(logs, func(l *emaillog.EmailLog) bool {
		return l.DeliveryStatus == types.EmailDeliveryStatusQueued || replyMayHaveSent(l)
	}), err
}

// consoleAnswerHeld reports a console reply still sending, however long ago it was queued: until the stalled reply
// sweep takes it over, a mailbox copy may be its copy and so cannot say which message it answered.
func (p *conversationService) consoleAnswerHeld(ctx context.Context, threadID string) (bool, error) {
	t, err := p.EmailThreadRepo.Get(ctx, threadID)
	if ierr.IsNotFound(err) || (err == nil && t.EntityType != types.SystemEntityTypeInvoice) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	filter := threadLogFilter(threadID)
	filter.AnyStatus = false
	filter.EntityType, filter.EntityIDs = types.SystemEntityTypeInvoice, []string{t.EntityID}
	filter.TemplateKeys = []types.EmailTemplateKey{types.EmailTemplateDunningReply}
	filter.DeliveryStatuses = []types.EmailDeliveryStatus{types.EmailDeliveryStatusQueued}

	queued, err := p.EmailLogRepo.Count(ctx, filter)

	return queued > 0, err
}

// recordConsoleReplyCopies records each console reply that may have been sent by its copy in the mailbox's Sent
// folder, however late the copy arrives, so the reply covers only the message it answered. A copy that may belong to
// more than one reply is held, answering nothing, and returned; once every reply it matched is settled and no reply is
// sending, it is released. Any other mailbox message is the merchant's own answer.
func (p *conversationService) recordConsoleReplyCopies(ctx context.Context, threadID, mailbox string) ([]string, error) {
	logs, err := p.threadLogs(ctx, threadID)
	if err != nil {
		return nil, err
	}

	sort.SliceStable(logs, func(i, j int) bool { return writtenAfter(logs[j], logs[i]) })

	// A queued reply may own a copy too; its own request records it.
	replies := lo.Filter(logs, func(r *emaillog.EmailLog, _ int) bool {
		return r.Status == types.StatusPublished && r.TemplateKey == types.EmailTemplateDunningReply &&
			(r.DeliveryStatus == types.EmailDeliveryStatusQueued || (r.DeliveryStatus == types.EmailDeliveryStatusFailed && replyMayHaveSent(r)))
	})

	copies, ambiguous := consoleReplyCopies(replies, logs, mailbox)
	for _, r := range replies {
		copied := copies[r.ID]
		if copied == nil || r.DeliveryStatus != types.EmailDeliveryStatusFailed {
			continue
		}

		providerMessageID := lo.FromPtr(copied.ProviderMessageID)

		if err := p.supersedeMailboxCopy(ctx, threadID, providerMessageID, mailbox); err != nil {
			return nil, err
		}

		sent := emaillog.NewEmailLogBuilder(r).
			WithProviderMessageID(providerMessageID).
			WithSentAt(lo.FromPtr(copied.SentAt)).
			WithDeliveryStatus(types.EmailDeliveryStatusSent).
			Build()
		sent.StatusReason = nil

		if err := p.EmailLogRepo.Update(ctx, sent); err != nil {
			return nil, err
		}
	}

	ambiguousIDs := []string{}
	for _, m := range logs {
		if matched := ambiguous[m.ID]; len(matched) > 0 {
			if err := p.setAnswerHeld(ctx, threadID, m.ID, true, matched); err != nil {
				return nil, err
			}

			ambiguousIDs = append(ambiguousIDs, m.ID)
		}
	}

	settled := lo.MapToSlice(copies, func(_ string, m *emaillog.EmailLog) string { return m.ID })
	resolved := lo.FilterMap(logs, func(m *emaillog.EmailLog, _ int) (string, bool) {
		return m.ID, isMessage(m) && m.Metadata[emaillog.MetaAmbiguousReplyCopy] != "" && ambiguous[m.ID] == nil && !lo.Contains(settled, m.ID)
	})
	if len(resolved) == 0 {
		return ambiguousIDs, nil
	}

	sending, err := p.consoleAnswerHeld(ctx, threadID)
	if err != nil || sending {
		return ambiguousIDs, err
	}

	for _, id := range resolved {
		if err := p.setAnswerHeld(ctx, threadID, id, false, nil); err != nil {
			return nil, err
		}
	}

	return ambiguousIDs, nil
}

// consoleReplyCopies pairs replies with their copies among logs. A copy carrying a reply's header is that reply's. A
// headerless copy is a reply's only when it matches no other reply, the reply matches no other copy, and it was never
// ambiguous, unless every other reply it once matched was rejected and so sent nothing. The headerless copies left
// unpaired that match some reply are returned with every reply they have matched.
func consoleReplyCopies(replies, logs []*emaillog.EmailLog, mailbox string) (map[string]*emaillog.EmailLog, map[string][]string) {
	copies := map[string]*emaillog.EmailLog{}
	claimed := map[string]bool{}
	for _, r := range replies {
		copied, ok := lo.Find(logs, func(m *emaillog.EmailLog) bool {
			return !claimed[m.ID] && m.Metadata[emaillog.MetaConsoleReplyID] != "" && copyOfReply(m, r, mailbox)
		})
		if ok {
			copies[r.ID], claimed[copied.ID] = copied, true
		}
	}

	repliesOf := map[string][]string{}
	copiesOf := map[string][]*emaillog.EmailLog{}
	for _, r := range replies {
		if copies[r.ID] != nil {
			continue
		}

		for _, m := range logs {
			if !claimed[m.ID] && m.Metadata[emaillog.MetaConsoleReplyID] == "" && copyOfReply(m, r, mailbox) {
				repliesOf[m.ID] = append(repliesOf[m.ID], r.ID)
				copiesOf[r.ID] = append(copiesOf[r.ID], m)
			}
		}
	}

	// A mark left by one reply's several copies still stands: only a rival reply ruled out lifts it.
	rejected := lo.FilterMap(logs, func(l *emaillog.EmailLog, _ int) (string, bool) {
		return l.ID, l.TemplateKey == types.EmailTemplateDunningReply && l.DeliveryStatus == types.EmailDeliveryStatusFailed && !replyMayHaveSent(l)
	})
	for _, r := range replies {
		found := copiesOf[r.ID]
		if len(found) != 1 || len(repliesOf[found[0].ID]) != 1 {
			continue
		}

		if matched := ambiguousReplies(found[0]); len(matched) == 0 || (len(matched) > 1 && lo.Every(append(rejected, r.ID), matched)) {
			copies[r.ID], claimed[found[0].ID] = found[0], true
		}
	}

	ambiguous := map[string][]string{}
	for _, m := range logs {
		if len(repliesOf[m.ID]) > 0 && !claimed[m.ID] {
			matched := lo.Uniq(append(ambiguousReplies(m), repliesOf[m.ID]...))
			sort.Strings(matched)
			ambiguous[m.ID] = matched
		}
	}

	return copies, ambiguous
}

// ambiguousReplies is every console reply a held copy matched while it matched more than one reply or the reply
// matched more than one copy.
func ambiguousReplies(m *emaillog.EmailLog) []string {
	return lo.Compact(strings.Split(m.Metadata[emaillog.MetaAmbiguousReplyCopy], ","))
}

// copyClockSkew allows for a provider's clock behind ours when dating a reply's copy.
const copyClockSkew = time.Minute

// copyOfReply matches the mailbox's Sent message to the console reply by the reply id the send put in its header.
// A message without one, from a mailbox that does not return custom headers (IMAP, EWS) or written in the mailbox,
// matches only by recipient, a send date within the window the reply could have been sent in, and exactly the text
// Flexprice sent, quoted lines left out of both as intake stores it.
func copyOfReply(m, reply *emaillog.EmailLog, mailbox string) bool {
	if !isMessage(m) || m.Direction != types.EmailDirectionOutbound || m.Trigger != types.EmailTriggerExternal ||
		lo.FromPtr(m.ProviderMessageID) == "" || !strings.EqualFold(m.FromAddress, mailbox) {
		return false
	}

	if replyID := m.Metadata[emaillog.MetaConsoleReplyID]; replyID != "" {
		return replyID == reply.ID
	}

	if m.CreatedAt.Before(reply.CreatedAt) || len(reply.ToAddresses) == 0 ||
		!lo.ContainsBy(m.ToAddresses, func(a string) bool { return strings.EqualFold(a, reply.ToAddresses[0]) }) {
		return false
	}

	if m.SentAt.Before(reply.CreatedAt.Add(-copyClockSkew)) || m.SentAt.After(reply.CreatedAt.Add(consoleReplyWindow)) {
		return false
	}

	sentText, _ := nylas.SplitQuoted(lo.FromPtr(reply.BodyText))
	want := strings.Join(strings.Fields(sentText), " ")

	return want != "" && strings.Join(strings.Fields(lo.FromPtr(m.BodyText)), " ") == want
}

func (p *conversationService) settleAnswerHeldForConsoleReply(ctx context.Context, threadID, mailbox string, queuedAt time.Time) error {
	return p.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := p.lockThreadInvoice(txCtx, threadID); err != nil {
			return err
		}

		ambiguous, err := p.recordConsoleReplyCopies(txCtx, threadID, mailbox)
		if err != nil {
			return err
		}

		held, err := p.consoleAnswerHeld(txCtx, threadID)
		if err != nil {
			return err
		}

		if !held {
			if err := p.releaseAnswerHeldForConsoleReply(txCtx, threadID, mailbox, queuedAt, ambiguous); err != nil {
				return err
			}
		}

		return p.recomputeReplyState(txCtx, threadID, mailbox)
	})
}

// releaseAnswerHeldForConsoleReply leaves held a copy that may be one of several replies', and passes over it to the
// newest message other than such copies.
func (p *conversationService) releaseAnswerHeldForConsoleReply(ctx context.Context, threadID, mailbox string, queuedAt time.Time, ambiguous []string) error {
	latest, err := p.latestUnrecordedMessage(ctx, threadID, mailbox, queuedAt, consoleReplyWindow, ambiguous)
	if err != nil {
		return err
	}

	if latest == nil || latest.direction != types.EmailDirectionOutbound || !latest.afterChain {
		return nil
	}

	return p.setAnswerHeld(ctx, threadID, latest.id, false, nil)
}
