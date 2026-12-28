package service

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// The dunning conversation is composed here from the thread and email log repositories' CRUD. Writes run in the
// caller's transaction after lockInvoiceConversation, except closeEntityThreads. A thread's messages are its email
// logs that were sent or received (sent_at set); queued console replies share the thread but are not messages yet.

// threadWithMessages is a thread and its live messages, oldest first.
type threadWithMessages struct {
	thread   *emailthread.EmailThread
	messages []*emaillog.EmailLog
}

// latestMessage is a thread's newest message other than recorded console replies, for settling a held answer.
type latestMessage struct {
	id        string
	direction types.EmailDirection
	// afterChain is whether it was recorded, or last updated, once the chain of console replies began.
	afterChain bool
}

// threadLogFilter selects every email log of the threads, in any direction and status, without a limit.
func threadLogFilter(threadIDs ...string) *types.EmailLogFilter {
	return &types.EmailLogFilter{
		QueryFilter: types.NewNoLimitQueryFilter(), AllDirections: true, AnyStatus: true, EmailThreadIDs: threadIDs,
	}
}

// threadLogs returns every email log of the thread, archived ones included.
func threadLogs(ctx context.Context, p ServiceParams, threadID string) ([]*emaillog.EmailLog, error) {
	return p.EmailLogRepo.List(ctx, threadLogFilter(threadID))
}

// isMessage reports a live email log that was sent or received.
func isMessage(e *emaillog.EmailLog) bool {
	return e.Status == types.StatusPublished && e.SentAt != nil
}

// customerWrote reports a live inbound message not from mailbox nor an auto-reply: one the customer wrote.
func customerWrote(e *emaillog.EmailLog, mailbox string) bool {
	return isMessage(e) && e.Direction == types.EmailDirectionInbound && !strings.EqualFold(e.FromAddress, mailbox) && !e.IsAutoReply()
}

// fromMailbox reports an inbound message claiming the mailbox as sender, which only the provider's Sent folder confirms.
func fromMailbox(e *emaillog.EmailLog, mailbox string) bool {
	return e.Direction == types.EmailDirectionInbound && strings.EqualFold(e.FromAddress, mailbox)
}

// writtenAfter orders messages by when they were written, then by recording order.
func writtenAfter(a, b *emaillog.EmailLog) bool {
	as, bs := lo.FromPtr(a.SentAt), lo.FromPtr(b.SentAt)
	if !as.Equal(bs) {
		return as.After(bs)
	}
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.After(b.CreatedAt)
	}
	return a.ID > b.ID
}

// latestWritten returns the message written last among logs that keep accepts, or nil.
func latestWritten(logs []*emaillog.EmailLog, keep func(*emaillog.EmailLog) bool) *emaillog.EmailLog {
	var latest *emaillog.EmailLog
	for _, e := range logs {
		if keep(e) && (latest == nil || writtenAfter(e, latest)) {
			latest = e
		}
	}
	return latest
}

// coverAtLeast reports whether the point (sentAt, createdAt) is at or after the message m.
func coverAtLeast(sentAt, createdAt time.Time, m *emaillog.EmailLog) bool {
	ms := lo.FromPtr(m.SentAt)
	if !sentAt.Equal(ms) {
		return sentAt.After(ms)
	}
	return !createdAt.Before(m.CreatedAt)
}

// threadInvoiceID returns the invoice an invoice thread belongs to, archived or not; ErrNotFound otherwise.
func threadInvoiceID(ctx context.Context, p ServiceParams, threadID string) (string, error) {
	t, err := p.EmailThreadRepo.Get(ctx, threadID)
	if err != nil {
		return "", err
	}
	if t.EntityType != types.SystemEntityTypeInvoice {
		return "", ierr.NewError("email thread not found").WithHint("Email thread was not found").Mark(ierr.ErrNotFound)
	}
	return t.EntityID, nil
}

// upsertProviderThread returns the id of the live thread for t's connection and provider thread, creating it from t
// when new. An existing thread only moves its last_message_at forward; its reply and thread status are left alone,
// so a reminder never clears awaiting_reply and a closed thread stays closed.
func upsertProviderThread(ctx context.Context, p ServiceParams, t *emailthread.EmailThread) (string, error) {
	at := lo.FromPtr(t.LastMessageAt)
	if t.ConnectionID != nil {
		existing, err := p.EmailThreadRepo.List(ctx, &types.EmailThreadFilter{
			QueryFilter:   types.NewNoLimitQueryFilter(),
			ConnectionIDs: []string{*t.ConnectionID}, ProviderThreadIDs: []string{t.ProviderThreadID},
		})
		if err != nil {
			return "", err
		}
		if len(existing) > 0 {
			return existing[0].ID, touchThread(ctx, p, existing[0].ID, at)
		}
	}
	t.BaseModel = types.GetDefaultBaseModel(ctx)
	t.CreatedAt, t.UpdatedAt = at, at
	t.LastMessageAt = &at
	if err := p.EmailThreadRepo.Create(ctx, t); err != nil {
		return "", err
	}
	return t.ID, nil
}

// touchThread moves the thread's activity time forward to at, for a message newly placed in it; ErrNotFound when
// there is no such thread.
func touchThread(ctx context.Context, p ServiceParams, threadID string, at time.Time) error {
	t, err := p.EmailThreadRepo.GetForUpdate(ctx, threadID)
	if err != nil {
		return err
	}
	if t.LastMessageAt != nil && !at.After(*t.LastMessageAt) {
		return nil
	}
	t.LastMessageAt = &at
	return p.EmailThreadRepo.Update(ctx, t)
}

// closeEntityThreads closes the entity's live threads; closing a closed thread does nothing. It runs without the
// conversation lock: thread_status is read by no conversation write, and the payment paths calling it must not wait
// on a send. Each thread row is locked before it is written, so a concurrent conversation write is not lost.
func closeEntityThreads(ctx context.Context, p ServiceParams, entityType types.SystemEntityType, entityID string) error {
	threads, err := p.EmailThreadRepo.List(ctx, &types.EmailThreadFilter{
		QueryFilter: types.NewNoLimitQueryFilter(), EntityType: entityType, EntityIDs: []string{entityID},
	})
	if err != nil {
		return err
	}
	for _, listed := range threads {
		if listed.ThreadStatus == types.EmailThreadStatusClosed {
			continue
		}
		t, err := p.EmailThreadRepo.GetForUpdate(ctx, listed.ID)
		if err != nil {
			return err
		}
		if t.Status != types.StatusPublished || t.ThreadStatus == types.EmailThreadStatusClosed {
			continue
		}
		t.ThreadStatus = types.EmailThreadStatusClosed
		if err := p.EmailThreadRepo.Update(ctx, t); err != nil {
			return err
		}
	}
	return nil
}

// replyState is what a thread's messages say about the customer waiting for an answer.
type replyState struct {
	awaiting bool
	at       *time.Time
	// replies counts the customer's messages, and lastReply is when the latest was written.
	replies   int
	lastReply *time.Time
}

// computeReplyState reads the reply state from a thread's email logs. A mailbox answer covers the customer's messages
// written up to it, one held for a console reply aside; a sent console reply covers those written up to the message
// it answered. The customer awaits an answer while their latest message (customerWrote) is covered by neither, so
// an auto-reply never moves the state or the silence clock. Until the customer writes there is no exchange: a
// merchant follow-up alone answers nothing.
func computeReplyState(logs []*emaillog.EmailLog, mailbox string) replyState {
	sent := make(map[string]*emaillog.EmailLog, len(logs))
	for _, e := range logs {
		if e.SentAt != nil {
			sent[e.ID] = e
		}
	}
	fromCustomer := func(e *emaillog.EmailLog) bool { return customerWrote(e, mailbox) }
	customer := latestWritten(logs, fromCustomer)
	if customer == nil {
		return replyState{}
	}
	state := replyState{awaiting: true, at: customer.SentAt, replies: lo.CountBy(logs, fromCustomer), lastReply: customer.SentAt}
	for _, m := range logs {
		covers := answerCovers(m, sent)
		if covers == nil {
			continue
		}
		if state.at == nil || m.SentAt.After(*state.at) {
			state.at = m.SentAt
		}
		if coverAtLeast(lo.FromPtr(covers.SentAt), covers.CreatedAt, customer) {
			state.awaiting = false
		}
	}
	return state
}

// answerCovers returns the message up to which m answers the customer, or nil when m answers nothing: a mailbox
// answer covers itself, and a sent console reply the message it answered.
func answerCovers(m *emaillog.EmailLog, sent map[string]*emaillog.EmailLog) *emaillog.EmailLog {
	if !isMessage(m) {
		return nil
	}
	if m.Direction == types.EmailDirectionOutbound && m.Trigger == types.EmailTriggerExternal &&
		m.Metadata[emaillog.MetaHeldForConsoleReply] != "true" {
		return m
	}
	if m.TemplateKey == types.EmailTemplateDunningReply && m.DeliveryStatus == types.EmailDeliveryStatusSent {
		return sent[lo.FromPtr(m.AnsweredEmailLogID)]
	}
	return nil
}

// recomputeReplyState saves the thread's reply state from its messages, under the thread's row lock; an unchanged
// state is not written. ErrNotFound when there is no such thread.
func recomputeReplyState(ctx context.Context, p ServiceParams, threadID, mailbox string) error {
	t, err := p.EmailThreadRepo.GetForUpdate(ctx, threadID)
	if err != nil {
		return err
	}
	logs, err := threadLogs(ctx, p, threadID)
	if err != nil {
		return err
	}
	state := computeReplyState(logs, mailbox)
	if t.AwaitingReply == state.awaiting && sameTime(state.at, t.LastExchangeAt) &&
		t.ReplyCount == state.replies && sameTime(state.lastReply, t.LastReplyAt) {
		return nil
	}
	t.AwaitingReply, t.LastExchangeAt = state.awaiting, state.at
	t.ReplyCount, t.LastReplyAt = state.replies, state.lastReply
	return p.EmailThreadRepo.Update(ctx, t)
}

// sameTime reports two optional times as equal, both unset included.
func sameTime(a, b *time.Time) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && a.Equal(*b))
}

// listInvoiceThreads returns the invoice's live threads, most recently active first, each with its live messages.
func listInvoiceThreads(ctx context.Context, p ServiceParams, invoiceID string) ([]*threadWithMessages, error) {
	threads, err := p.EmailThreadRepo.List(ctx, &types.EmailThreadFilter{
		QueryFilter: types.NewNoLimitQueryFilter(), EntityType: types.SystemEntityTypeInvoice, EntityIDs: []string{invoiceID},
	})
	if err != nil || len(threads) == 0 {
		return []*threadWithMessages{}, err
	}
	sort.SliceStable(threads, func(i, j int) bool {
		a, b := threads[i].LastMessageAt, threads[j].LastMessageAt
		return a != nil && (b == nil || a.After(*b))
	})
	out := make([]*threadWithMessages, 0, len(threads))
	byID := make(map[string]*threadWithMessages, len(threads))
	for _, t := range threads {
		entry := &threadWithMessages{thread: t, messages: []*emaillog.EmailLog{}}
		byID[t.ID] = entry
		out = append(out, entry)
	}
	filter := threadLogFilter(lo.Keys(byID)...)
	filter.AnyStatus, filter.SentOnly = false, true
	logs, err := p.EmailLogRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(logs, func(i, j int) bool { return writtenAfter(logs[j], logs[i]) })
	for _, m := range logs {
		if entry := byID[lo.FromPtr(m.EmailThreadID)]; entry != nil {
			entry.messages = append(entry.messages, m)
		}
	}
	return out, nil
}

// replyTarget returns the invoice's live thread and its latest live message, skipping an inbound one claiming the
// thread's mailbox as sender (its recipients were chosen by whoever forged it) and auto-replies, which no one reads.
// ErrNotFound when there is neither.
func replyTarget(ctx context.Context, p ServiceParams, invoiceID, threadID string) (*emailthread.EmailThread, *emaillog.EmailLog, error) {
	notFound := ierr.NewError("email thread not found").WithHint("This invoice has no matching email thread").Mark(ierr.ErrNotFound)
	t, err := p.EmailThreadRepo.Get(ctx, threadID)
	if ierr.IsNotFound(err) {
		return nil, nil, notFound
	}
	if err != nil {
		return nil, nil, err
	}
	if t.EntityType != types.SystemEntityTypeInvoice || t.EntityID != invoiceID || t.Status != types.StatusPublished {
		return nil, nil, notFound
	}
	mailbox := ""
	if id := lo.FromPtr(t.ConnectionID); id != "" {
		conn, err := p.ConnectionRepo.Get(ctx, id)
		if err != nil && !ierr.IsNotFound(err) {
			return nil, nil, err
		}
		if conn != nil {
			mailbox = metadataString(conn.Metadata, "email_address")
		}
	}
	logs, err := threadLogs(ctx, p, threadID)
	if err != nil {
		return nil, nil, err
	}
	latest := latestWritten(logs, func(e *emaillog.EmailLog) bool { return isMessage(e) && !fromMailbox(e, mailbox) && !e.IsAutoReply() })
	if latest == nil {
		return nil, nil, notFound
	}
	return t, latest, nil
}

// inboundSince reports whether the thread has a live inbound message not from mailbox nor an auto-reply written after
// the message answeredID (by sent_at, then recording order), or any such message when answeredID is not in the thread.
func inboundSince(ctx context.Context, p ServiceParams, threadID, answeredID, mailbox string) (bool, error) {
	logs, err := threadLogs(ctx, p, threadID)
	if err != nil {
		return false, err
	}
	answered, _ := lo.Find(logs, func(e *emaillog.EmailLog) bool { return e.ID == answeredID && e.SentAt != nil })
	for _, n := range logs {
		if n.Status != types.StatusPublished || n.Direction != types.EmailDirectionInbound || strings.EqualFold(n.FromAddress, mailbox) ||
			n.IsAutoReply() {
			continue
		}
		if answered == nil || n.SentAt == nil || !coverAtLeast(lo.FromPtr(answered.SentAt), answered.CreatedAt, n) {
			return true, nil
		}
	}
	return false, nil
}

// chainReply reports a console reply that holds a chain: queued, or ended either way.
func chainReply(l *emaillog.EmailLog) bool {
	if l.Status != types.StatusPublished || l.TemplateKey != types.EmailTemplateDunningReply {
		return false
	}
	switch l.DeliveryStatus {
	case types.EmailDeliveryStatusQueued, types.EmailDeliveryStatusSent, types.EmailDeliveryStatusFailed:
		return true
	}
	return false
}

// consoleReplyChainStart walks back from queuedAt through the thread's console replies, each queued within window of
// the next, and returns when the first of them was queued.
func consoleReplyChainStart(logs []*emaillog.EmailLog, queuedAt time.Time, window time.Duration) time.Time {
	replies := lo.Filter(logs, func(l *emaillog.EmailLog, _ int) bool { return chainReply(l) })
	start := queuedAt
	for {
		earliest := start
		for _, l := range replies {
			if l.CreatedAt.Before(earliest) && !l.CreatedAt.Before(start.Add(-window)) {
				earliest = l.CreatedAt
			}
		}
		if earliest.Equal(start) {
			return start
		}
		start = earliest
	}
}

// latestUnrecordedMessage returns the thread's newest live message from outside Flexprice (the customer's, or one sent
// from the mailbox itself; never a console reply or reminder), with whether it was recorded after the chain of console
// replies ending at queuedAt began, or nil when there is none. An inbound copy claiming mailbox as sender, or an
// auto-reply, never counts.
func latestUnrecordedMessage(ctx context.Context, p ServiceParams, threadID, mailbox string, queuedAt time.Time, window time.Duration) (*latestMessage, error) {
	logs, err := threadLogs(ctx, p, threadID)
	if err != nil {
		return nil, err
	}
	m := latestWritten(logs, func(e *emaillog.EmailLog) bool {
		return isMessage(e) && (e.Trigger == types.EmailTriggerInbound || e.Trigger == types.EmailTriggerExternal) &&
			!fromMailbox(e, mailbox) && !e.IsAutoReply()
	})
	if m == nil {
		return nil, nil
	}
	start := consoleReplyChainStart(logs, queuedAt, window)
	recorded := m.CreatedAt
	if m.UpdatedAt.After(recorded) {
		recorded = m.UpdatedAt
	}
	return &latestMessage{id: m.ID, direction: m.Direction, afterChain: !recorded.Before(start)}, nil
}

// queuedConsoleReplies returns the invoice thread's console replies queued within window, latest first, marked
// uncertain or not as uncertain says.
func queuedConsoleReplies(ctx context.Context, p ServiceParams, threadID string, window time.Duration, uncertain bool) ([]*emaillog.EmailLog, error) {
	t, err := p.EmailThreadRepo.Get(ctx, threadID)
	if ierr.IsNotFound(err) || (err == nil && t.EntityType != types.SystemEntityTypeInvoice) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	filter := threadLogFilter(threadID)
	filter.AnyStatus = false
	filter.EntityType, filter.EntityIDs = types.SystemEntityTypeInvoice, []string{t.EntityID}
	filter.TemplateKeys = []types.EmailTemplateKey{types.EmailTemplateDunningReply}
	filter.DeliveryStatuses = []types.EmailDeliveryStatus{types.EmailDeliveryStatusQueued}
	filter.SendUncertain = lo.ToPtr(uncertain)
	filter.TimeRangeFilter = &types.TimeRangeFilter{StartTime: lo.ToPtr(clock.Now().Add(-window))}
	return p.EmailLogRepo.List(ctx, filter)
}

// recordThreadMessage stores e, an email received in its thread or sent from the mailbox outside Flexprice, unless
// the thread holds its provider message already: then it returns that row's id and false, or an empty id when the
// provider message is stored outside the thread. Under the conversation lock no other write races it in the thread.
func recordThreadMessage(ctx context.Context, p ServiceParams, e *emaillog.EmailLog) (string, bool, error) {
	providerMessageID := lo.FromPtr(e.ProviderMessageID)
	if providerMessageID != "" {
		filter := threadLogFilter(lo.FromPtr(e.EmailThreadID))
		filter.ProviderMessageIDs = []string{providerMessageID}
		existing, err := p.EmailLogRepo.List(ctx, filter)
		if err != nil {
			return "", false, err
		}
		if len(existing) > 0 {
			return existing[0].ID, false, nil
		}
		// Provider message ids are unique across tenants; a count reads no other tenant's row.
		elsewhere, err := p.EmailLogRepo.Count(ctx, &types.EmailLogFilter{
			QueryFilter: types.NewNoLimitQueryFilter(), AllDirections: true, AnyStatus: true, AcrossTenants: true,
			Provider: e.Provider, ProviderMessageIDs: []string{providerMessageID},
		})
		if err != nil || elsewhere > 0 {
			return "", false, err
		}
	}
	row := *e
	row.BaseModel = types.GetDefaultBaseModel(ctx)
	row.EnvironmentID = types.GetEnvironmentID(ctx)
	row.FromAddress, row.ReplyTo = strings.ToLower(e.FromAddress), strings.ToLower(e.ReplyTo)
	row.ProviderMessageID = lo.EmptyableToPtr(providerMessageID)
	row.ConnectionID = lo.EmptyableToPtr(lo.FromPtr(e.ConnectionID))
	row.FromName, row.BodyText = lo.EmptyableToPtr(lo.FromPtr(e.FromName)), lo.EmptyableToPtr(lo.FromPtr(e.BodyText))
	// Only the auto-reply verdict is kept from the caller's metadata.
	row.Metadata = types.Metadata{}
	if e.IsAutoReply() {
		row.Metadata[emaillog.MetaAutoReply] = "true"
	}
	if len(e.Attachments) == 0 {
		row.Attachments = nil
	}
	if err := p.EmailLogRepo.Create(ctx, &row); err != nil {
		return "", false, err
	}
	return row.ID, true, nil
}

// markMessageSent replaces the thread's stored inbound copy of a provider message, taken for the customer's, with the merchant's own mailbox message: the copy is archived with its provider id freed and a new
// row recorded, since a log's template and trigger never change. It returns the new row's id, or "" when none.
func markMessageSent(ctx context.Context, p ServiceParams, threadID, providerMessageID, mailbox string) (string, error) {
	filter := threadLogFilter(threadID)
	filter.ProviderMessageIDs = []string{providerMessageID}
	logs, err := p.EmailLogRepo.List(ctx, filter)
	if err != nil {
		return "", err
	}
	// Any inbound copy counts: the provider filed it in Sent, so it is the merchant's even when sent as an alias.
	copyLog, ok := lo.Find(logs, func(l *emaillog.EmailLog) bool {
		return l.Direction == types.EmailDirectionInbound && l.Status == types.StatusPublished
	})
	if !ok {
		return "", nil
	}
	archived := *copyLog
	archived.Status, archived.ProviderMessageID = types.StatusArchived, nil
	if err := p.EmailLogRepo.Update(ctx, &archived); err != nil {
		return "", err
	}
	next := *copyLog
	next.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG)
	asMailboxMessage(&next, mailbox)
	id, _, err := recordThreadMessage(ctx, p, &next)
	return id, err
}

// supersedeMailboxCopy archives the thread's copy of a provider message from mailbox, recorded from the mailbox before
// the email log that sent it was placed in the thread, and frees its provider id for that log.
func supersedeMailboxCopy(ctx context.Context, p ServiceParams, threadID, providerMessageID, mailbox string) error {
	if providerMessageID == "" {
		return nil
	}
	filter := threadLogFilter(threadID)
	filter.ProviderMessageIDs = []string{providerMessageID}
	logs, err := p.EmailLogRepo.List(ctx, filter)
	if err != nil {
		return err
	}
	for _, l := range logs {
		if (l.Trigger != types.EmailTriggerInbound && l.Trigger != types.EmailTriggerExternal) || !strings.EqualFold(l.FromAddress, mailbox) {
			continue
		}
		next := *l
		next.Status, next.ProviderMessageID = types.StatusArchived, nil
		if err := p.EmailLogRepo.Update(ctx, &next); err != nil {
			return err
		}
	}
	return nil
}

// setAnswerHeld marks the thread's message id as a mailbox answer held for a console reply, or releases it;
// ErrNotFound when the thread has no email id.
func setAnswerHeld(ctx context.Context, p ServiceParams, threadID, id string, held bool) error {
	e, err := p.EmailLogRepo.Get(ctx, id)
	if err == nil && lo.FromPtr(e.EmailThreadID) != threadID {
		err = ierr.NewError("email not in thread").WithHint("Email was not found in the thread").Mark(ierr.ErrNotFound)
	}
	if err != nil {
		return err
	}
	if (e.Metadata[emaillog.MetaHeldForConsoleReply] == "true") == held {
		return nil
	}
	next := *e
	next.Metadata = lo.Assign(types.Metadata{}, e.Metadata)
	if held {
		next.Metadata[emaillog.MetaHeldForConsoleReply] = "true"
	} else {
		delete(next.Metadata, emaillog.MetaHeldForConsoleReply)
	}
	return p.EmailLogRepo.Update(ctx, &next)
}
