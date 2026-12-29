package collections

import (
	"context"
	"sort"
	"strings"
	"time"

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

// computeReplyState: a message the merchant sent from the mailbox answers the customer's messages up to it. A merchant
// follow-up before any customer message answers nothing.
func computeReplyState(logs []*emaillog.EmailLog, mailbox string) replyState {
	fromCustomer := func(e *emaillog.EmailLog) bool {
		return isMessage(e) && e.Direction == types.EmailDirectionInbound && !strings.EqualFold(e.FromAddress, mailbox)
	}

	customer := latestWritten(logs, fromCustomer)
	if customer == nil {
		return replyState{}
	}

	state := replyState{awaiting: true, at: customer.SentAt, replies: lo.CountBy(logs, fromCustomer), lastReply: customer.SentAt}
	for _, m := range logs {
		if !isMessage(m) || m.Direction != types.EmailDirectionOutbound || m.Trigger != types.EmailTriggerExternal {
			continue
		}

		if state.at == nil || m.SentAt.After(*state.at) {
			state.at = m.SentAt
		}

		if coverAtLeast(lo.FromPtr(m.SentAt), m.CreatedAt, customer) {
			state.awaiting = false
		}
	}

	return state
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
