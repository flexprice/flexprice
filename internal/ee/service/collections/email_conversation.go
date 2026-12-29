package collections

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
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
)

// conversationService writes run in the caller's transaction after lockInvoiceConversation, except
// closeEntityThreads. Queued console replies share a thread but are not messages until sent.
type conversationService struct {
	Params
}

type threadWithMessages struct {
	thread   *emailthread.EmailThread
	messages []*emaillog.EmailLog
}

type latestMessage struct {
	id         string
	direction  types.EmailDirection
	afterChain bool
}

func threadLogFilter(threadIDs ...string) *types.EmailLogFilter {
	return &types.EmailLogFilter{
		QueryFilter: types.NewNoLimitQueryFilter(), AllDirections: true, AnyStatus: true, EmailThreadIDs: threadIDs,
	}
}

func (p *conversationService) threadLogs(ctx context.Context, threadID string) ([]*emaillog.EmailLog, error) {
	return p.EmailLogRepo.List(ctx, threadLogFilter(threadID))
}

func isMessage(e *emaillog.EmailLog) bool {
	return e.Status == types.StatusPublished && e.SentAt != nil
}

// fromMailbox is an inbound copy claiming the mailbox as sender; only the provider's Sent folder makes it the merchant's.
func fromMailbox(e *emaillog.EmailLog, mailbox string) bool {
	return e.Direction == types.EmailDirectionInbound && strings.EqualFold(e.FromAddress, mailbox)
}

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

func latestWritten(logs []*emaillog.EmailLog, keep func(*emaillog.EmailLog) bool) *emaillog.EmailLog {
	var latest *emaillog.EmailLog
	for _, e := range logs {
		if keep(e) && (latest == nil || writtenAfter(e, latest)) {
			latest = e
		}
	}

	return latest
}

func coverAtLeast(sentAt, createdAt time.Time, m *emaillog.EmailLog) bool {
	ms := lo.FromPtr(m.SentAt)
	if !sentAt.Equal(ms) {
		return sentAt.After(ms)
	}

	return !createdAt.Before(m.CreatedAt)
}

func (p *conversationService) threadInvoiceID(ctx context.Context, threadID string) (string, error) {
	t, err := p.EmailThreadRepo.Get(ctx, threadID)
	if err != nil {
		return "", err
	}

	if t.EntityType != types.SystemEntityTypeInvoice {
		return "", ierr.NewError("email thread not found").WithHint("Email thread was not found").Mark(ierr.ErrNotFound)
	}

	return t.EntityID, nil
}

// upsertProviderThread only moves an existing thread's last_message_at forward, so a reminder never clears
// awaiting_reply and a closed thread stays closed.
func (p *conversationService) upsertProviderThread(ctx context.Context, t *emailthread.EmailThread) (string, error) {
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
			return existing[0].ID, p.touchThread(ctx, existing[0].ID, at)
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

func (p *conversationService) touchThread(ctx context.Context, threadID string, at time.Time) error {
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

// closeEntityThreads skips the conversation lock so payment paths never wait on a send; no conversation write reads
// thread_status, and each row is locked before it is written.
func (p *conversationService) closeEntityThreads(ctx context.Context, entityType types.SystemEntityType, entityID string) error {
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

type replyState struct {
	awaiting  bool
	at        *time.Time
	replies   int
	lastReply *time.Time
}

// computeReplyState: a mailbox answer (unless held for a console reply) covers the customer's messages up to it; a
// sent console reply covers up to the message it answered. A merchant follow-up before any customer message answers nothing.
func computeReplyState(logs []*emaillog.EmailLog, mailbox string) replyState {
	sent := make(map[string]*emaillog.EmailLog, len(logs))
	for _, e := range logs {
		if e.SentAt != nil {
			sent[e.ID] = e
		}
	}

	fromCustomer := func(e *emaillog.EmailLog) bool {
		return isMessage(e) && e.Direction == types.EmailDirectionInbound && !strings.EqualFold(e.FromAddress, mailbox)
	}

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

func (p *conversationService) recomputeReplyState(ctx context.Context, threadID, mailbox string) error {
	t, err := p.EmailThreadRepo.GetForUpdate(ctx, threadID)
	if err != nil {
		return err
	}

	logs, err := p.threadLogs(ctx, threadID)
	if err != nil {
		return err
	}

	state := computeReplyState(logs, mailbox)
	if t.AwaitingReply == state.awaiting && utils.SameTime(state.at, t.LastExchangeAt) &&
		t.ReplyCount == state.replies && utils.SameTime(state.lastReply, t.LastReplyAt) {
		return nil
	}

	t.AwaitingReply, t.LastExchangeAt = state.awaiting, state.at
	t.ReplyCount, t.LastReplyAt = state.replies, state.lastReply

	return p.EmailThreadRepo.Update(ctx, t)
}

func (p *conversationService) listInvoiceThreads(ctx context.Context, invoiceID string) ([]*threadWithMessages, error) {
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

// replyTarget skips an inbound message claiming the thread's mailbox as sender: whoever forged it chose its recipients.
func (p *conversationService) replyTarget(ctx context.Context, invoiceID, threadID string) (*emailthread.EmailThread, *emaillog.EmailLog, error) {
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
			mailbox = utils.MapString(conn.Metadata, "email_address")
		}
	}

	logs, err := p.threadLogs(ctx, threadID)
	if err != nil {
		return nil, nil, err
	}

	latest := latestWritten(logs, func(e *emaillog.EmailLog) bool { return isMessage(e) && !fromMailbox(e, mailbox) })
	if latest == nil {
		return nil, nil, notFound
	}

	return t, latest, nil
}

// inboundSince counts any customer message when answeredID is not in the thread.
func (p *conversationService) inboundSince(ctx context.Context, threadID, answeredID, mailbox string) (bool, error) {
	logs, err := p.threadLogs(ctx, threadID)
	if err != nil {
		return false, err
	}

	answered, _ := lo.Find(logs, func(e *emaillog.EmailLog) bool { return e.ID == answeredID && e.SentAt != nil })
	for _, n := range logs {
		if n.Status != types.StatusPublished || n.Direction != types.EmailDirectionInbound || strings.EqualFold(n.FromAddress, mailbox) {
			continue
		}

		if answered == nil || n.SentAt == nil || !coverAtLeast(lo.FromPtr(answered.SentAt), answered.CreatedAt, n) {
			return true, nil
		}
	}

	return false, nil
}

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

// consoleReplyChainStart walks back through console replies each queued within window of the next.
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

// latestUnrecordedMessage is the newest message not sent through Flexprice; an inbound copy claiming the mailbox
// as sender never counts.
func (p *conversationService) latestUnrecordedMessage(ctx context.Context, threadID, mailbox string, queuedAt time.Time, window time.Duration) (*latestMessage, error) {
	logs, err := p.threadLogs(ctx, threadID)
	if err != nil {
		return nil, err
	}

	m := latestWritten(logs, func(e *emaillog.EmailLog) bool {
		return isMessage(e) && (e.Trigger == types.EmailTriggerInbound || e.Trigger == types.EmailTriggerExternal) && !fromMailbox(e, mailbox)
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

func (p *conversationService) recentConsoleReplies(ctx context.Context, threadID string, window time.Duration, status types.EmailDeliveryStatus) ([]*emaillog.EmailLog, error) {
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
	filter.DeliveryStatuses = []types.EmailDeliveryStatus{status}
	filter.TimeRangeFilter = &types.TimeRangeFilter{StartTime: lo.ToPtr(clock.Now().Add(-window))}

	return p.EmailLogRepo.List(ctx, filter)
}

// recordThreadMessage returns the stored row's id and false for a repeat, or "" when the provider message is stored
// outside the thread.
func (p *conversationService) recordThreadMessage(ctx context.Context, e *emaillog.EmailLog) (string, bool, error) {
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

	row.Metadata = types.Metadata{}
	if len(e.Attachments) == 0 {
		row.Attachments = nil
	}

	if err := p.EmailLogRepo.Create(ctx, &row); err != nil {
		return "", false, err
	}

	return row.ID, true, nil
}

// markMessageSent archives the inbound copy and records a new outbound row, since a log's template and trigger
// never change.
func (p *conversationService) markMessageSent(ctx context.Context, threadID, providerMessageID, mailbox string) (string, error) {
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
	id, _, err := p.recordThreadMessage(ctx, &next)

	return id, err
}

// supersedeMailboxCopy archives a copy recorded from the mailbox before the log that sent it reached the thread,
// freeing its provider id for that log.
func (p *conversationService) supersedeMailboxCopy(ctx context.Context, threadID, providerMessageID, mailbox string) error {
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

func (p *conversationService) setAnswerHeld(ctx context.Context, threadID, id string, held bool) error {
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
