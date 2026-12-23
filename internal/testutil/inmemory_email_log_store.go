package testutil

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// InMemoryEmailLogStore implements emaillog.Repository for tests.
type InMemoryEmailLogStore struct {
	*InMemoryStore[*emaillog.EmailLog]
	mu sync.Mutex
	// order records the sequence in which emails were stored, standing in for created_at ties.
	order map[string]int
}

func NewInMemoryEmailLogStore() *InMemoryEmailLogStore {
	return &InMemoryEmailLogStore{
		InMemoryStore: NewInMemoryStore[*emaillog.EmailLog](),
		order:         map[string]int{},
	}
}

// Clear removes every email log.
func (s *InMemoryEmailLogStore) Clear() {
	s.InMemoryStore.Clear()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.order = map[string]int{}
}

// isOutbound treats a log stored without a direction as outbound, as the column default does.
func isOutbound(e *emaillog.EmailLog) bool {
	return e.Direction == "" || e.Direction == types.EmailDirectionOutbound
}

// storedBefore reports whether a was stored before b.
func (s *InMemoryEmailLogStore) storedBefore(a, b *emaillog.EmailLog) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.order[a.ID] < s.order[b.ID]
}

func (s *InMemoryEmailLogStore) store(ctx context.Context, e *emaillog.EmailLog) error {
	if err := s.InMemoryStore.Create(ctx, e.ID, e); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.order[e.ID] = len(s.order)
	return nil
}

func (s *InMemoryEmailLogStore) Create(ctx context.Context, e *emaillog.EmailLog) error {
	if e.Trigger == types.EmailTriggerAuto {
		all, _ := s.InMemoryStore.List(ctx, nil, nil, nil)
		if lo.ContainsBy(all, func(x *emaillog.EmailLog) bool {
			return x.Trigger == types.EmailTriggerAuto && x.TenantID == e.TenantID &&
				x.EnvironmentID == e.EnvironmentID && x.EntityID == e.EntityID && x.TemplateKey == e.TemplateKey
		}) {
			return ierr.NewError("automatic email already sent").Mark(ierr.ErrAlreadyExists)
		}
	}
	// The unique key index spans both directions, unlike the outbound-only replay lookup.
	if e.IdempotencyKey != nil {
		all, _ := s.InMemoryStore.List(ctx, nil, nil, nil)
		if lo.ContainsBy(all, func(x *emaillog.EmailLog) bool {
			return x.IdempotencyKey != nil && *x.IdempotencyKey == *e.IdempotencyKey &&
				x.TenantID == e.TenantID && x.EnvironmentID == e.EnvironmentID
		}) {
			return ierr.NewError("idempotency key already used").Mark(ierr.ErrAlreadyExists)
		}
	}
	if e.Direction == "" {
		e.Direction = types.EmailDirectionOutbound
	}
	return s.store(ctx, e)
}

func (s *InMemoryEmailLogStore) Get(ctx context.Context, id string) (*emaillog.EmailLog, error) {
	e, err := s.InMemoryStore.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if !CheckTenantFilter(ctx, e.TenantID) || !CheckEnvironmentFilter(ctx, e.EnvironmentID) {
		return nil, ierr.NewError("email log not found").Mark(ierr.ErrNotFound)
	}
	return e, nil
}

func (s *InMemoryEmailLogStore) GetByIdempotencyKey(ctx context.Context, key string) (*emaillog.EmailLog, error) {
	all, _ := s.InMemoryStore.List(ctx, nil, nil, nil)
	e, ok := lo.Find(all, func(x *emaillog.EmailLog) bool {
		return x.IdempotencyKey != nil && *x.IdempotencyKey == key && isOutbound(x) &&
			CheckTenantFilter(ctx, x.TenantID) && CheckEnvironmentFilter(ctx, x.EnvironmentID)
	})
	if !ok {
		return nil, ierr.NewError("email log not found").Mark(ierr.ErrNotFound)
	}
	return e, nil
}

func (s *InMemoryEmailLogStore) GetForUpdate(ctx context.Context, id string) (*emaillog.EmailLog, error) {
	return s.Get(ctx, id)
}

// Update saves only the delivery fields, as the Postgres repository does.
func (s *InMemoryEmailLogStore) Update(ctx context.Context, e *emaillog.EmailLog) error {
	cur, err := s.Get(ctx, e.ID)
	if err != nil {
		return err
	}
	next := *cur
	next.ProviderMessageID, next.DeliveryStatus, next.StatusReason = e.ProviderMessageID, e.DeliveryStatus, e.StatusReason
	next.SentAt, next.DeliveredAt, next.Metadata = e.SentAt, e.DeliveredAt, e.Metadata
	next.EmailThreadID = lo.CoalesceOrEmpty(e.EmailThreadID, cur.EmailThreadID)
	next.FromName = lo.CoalesceOrEmpty(e.FromName, cur.FromName)
	next.BodyText = lo.CoalesceOrEmpty(e.BodyText, cur.BodyText)
	if e.Attachments != nil {
		next.Attachments = e.Attachments
	}
	return s.InMemoryStore.Update(ctx, e.ID, &next)
}

// SwitchSender saves the sender fields and metadata, as the Postgres repository does.
func (s *InMemoryEmailLogStore) SwitchSender(ctx context.Context, e *emaillog.EmailLog) error {
	cur, err := s.Get(ctx, e.ID)
	if err != nil {
		return err
	}
	next := *cur
	next.Provider, next.FromAddress, next.ReplyTo, next.Metadata = e.Provider, e.FromAddress, e.ReplyTo, e.Metadata
	next.ConnectionID = e.ConnectionID
	return s.InMemoryStore.Update(ctx, e.ID, &next)
}

func (s *InMemoryEmailLogStore) List(ctx context.Context, filter *types.EmailLogFilter) ([]*emaillog.EmailLog, error) {
	if filter == nil {
		filter = types.NewEmailLogFilter()
	}
	return s.InMemoryStore.List(ctx, filter, emailLogFilterFn, emailLogSortFn)
}

func (s *InMemoryEmailLogStore) Count(ctx context.Context, filter *types.EmailLogFilter) (int, error) {
	if filter == nil {
		filter = types.NewEmailLogFilter()
	}
	return s.InMemoryStore.Count(ctx, filter, emailLogFilterFn)
}

func (s *InMemoryEmailLogStore) ListEnvironmentsWithQueuedEmails(ctx context.Context) ([]types.TenantEnvironment, error) {
	all, err := s.InMemoryStore.List(ctx, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	queued := lo.Filter(all, func(e *emaillog.EmailLog, _ int) bool {
		return e.DeliveryStatus == types.EmailDeliveryStatusQueued && isOutbound(e)
	})
	return lo.Uniq(lo.Map(queued, func(e *emaillog.EmailLog, _ int) types.TenantEnvironment {
		return types.TenantEnvironment{TenantID: e.TenantID, EnvironmentID: e.EnvironmentID}
	})), nil
}

func (s *InMemoryEmailLogStore) ListQueued(ctx context.Context, limit int) ([]*emaillog.EmailLog, error) {
	all, err := s.InMemoryStore.List(ctx, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	queued := lo.Filter(all, func(e *emaillog.EmailLog, _ int) bool {
		return e.TenantID == types.GetTenantID(ctx) && e.EnvironmentID == types.GetEnvironmentID(ctx) &&
			e.Status == types.StatusPublished && e.DeliveryStatus == types.EmailDeliveryStatusQueued && isOutbound(e) &&
			e.TemplateKey != types.EmailTemplateDunningReply
	})
	sort.SliceStable(queued, func(i, j int) bool {
		mi, mj := queued[i].Trigger == types.EmailTriggerManual, queued[j].Trigger == types.EmailTriggerManual
		if mi != mj {
			return mi
		}
		return queued[i].CreatedAt.Before(queued[j].CreatedAt)
	})
	if len(queued) > limit {
		queued = queued[:limit]
	}
	return queued, nil
}

func (s *InMemoryEmailLogStore) SetAnswerHeld(ctx context.Context, threadID, id string, held bool) error {
	m := s.threadLog(ctx, threadID, id)
	if m == nil {
		return ierr.NewError("email log not found").Mark(ierr.ErrNotFound)
	}
	next := *m
	next.Metadata = lo.Assign(types.Metadata{}, m.Metadata)
	if held {
		next.Metadata[emaillog.MetaHeldForConsoleReply] = "true"
	} else {
		delete(next.Metadata, emaillog.MetaHeldForConsoleReply)
	}
	return s.InMemoryStore.Update(ctx, id, &next)
}

// ConsoleReplyInFlight matches the thread's console replies by their thread_id; the store holds no threads, so the
// repository's check that the log belongs to the thread's invoice is not made here.
func (s *InMemoryEmailLogStore) ConsoleReplyInFlight(ctx context.Context, threadID string, window time.Duration) (bool, error) {
	recent := s.recentConsoleReplies(ctx, threadID, window, false)
	return len(recent) > 0, nil
}

func (s *InMemoryEmailLogStore) UncertainConsoleAnswer(ctx context.Context, threadID string, window time.Duration) (string, bool, error) {
	recent := s.recentConsoleReplies(ctx, threadID, window, true)
	if len(recent) == 0 {
		return "", false, nil
	}
	latest := lo.MaxBy(recent, func(a, b *emaillog.EmailLog) bool { return a.CreatedAt.After(b.CreatedAt) })
	return lo.FromPtr(latest.AnsweredEmailLogID), true, nil
}

// emailLogInScope reports a log of the tenant and environment in ctx.
func emailLogInScope(ctx context.Context, e *emaillog.EmailLog) bool {
	return e.TenantID == types.GetTenantID(ctx) && e.EnvironmentID == types.GetEnvironmentID(ctx)
}

// threadMessage returns the thread's log with the provider message id, or nil.
func (s *InMemoryEmailLogStore) threadMessage(ctx context.Context, threadID, providerMessageID string) *emaillog.EmailLog {
	all, _ := s.InMemoryStore.List(ctx, nil, nil, nil)
	m, _ := lo.Find(all, func(e *emaillog.EmailLog) bool {
		return emailLogInScope(ctx, e) && threadID != "" && providerMessageID != "" &&
			lo.FromPtr(e.EmailThreadID) == threadID && lo.FromPtr(e.ProviderMessageID) == providerMessageID
	})
	return m
}

// RecordThreadMessage drops a provider message the thread holds already, or one stored for the same provider
// elsewhere, as the unique (provider, provider_message_id) index on email_logs does.
func (s *InMemoryEmailLogStore) RecordThreadMessage(ctx context.Context, e *emaillog.EmailLog) (string, bool, error) {
	threadID, providerMessageID := lo.FromPtr(e.EmailThreadID), lo.FromPtr(e.ProviderMessageID)
	if m := s.threadMessage(ctx, threadID, providerMessageID); m != nil {
		return m.ID, false, nil
	}
	all, _ := s.InMemoryStore.List(ctx, nil, nil, nil)
	if providerMessageID != "" && lo.ContainsBy(all, func(x *emaillog.EmailLog) bool {
		return x.Provider == e.Provider && lo.FromPtr(x.ProviderMessageID) == providerMessageID
	}) {
		return "", false, nil
	}
	next := *e
	next.EnvironmentID = types.GetEnvironmentID(ctx)
	next.FromAddress, next.ReplyTo = strings.ToLower(e.FromAddress), strings.ToLower(e.ReplyTo)
	next.Metadata = lo.Assign(types.Metadata{}, e.Metadata)
	next.BaseModel = types.GetDefaultBaseModel(ctx)
	if err := s.store(ctx, &next); err != nil {
		return "", false, err
	}
	return next.ID, true, nil
}

func (s *InMemoryEmailLogStore) MarkMessageSent(ctx context.Context, threadID, providerMessageID, mailbox string) (bool, error) {
	m := s.threadMessage(ctx, threadID, providerMessageID)
	if m == nil || m.Direction != types.EmailDirectionInbound || !strings.EqualFold(m.FromAddress, mailbox) {
		return false, nil
	}
	next := *m
	next.Direction, next.TemplateKey, next.Trigger = types.EmailDirectionOutbound, types.EmailTemplateMailboxMessage, types.EmailTriggerExternal
	next.DeliveryStatus, next.ReplyTo, next.UpdatedAt = types.EmailDeliveryStatusSent, strings.ToLower(mailbox), clock.Now()
	return true, s.InMemoryStore.Update(ctx, m.ID, &next)
}

func (s *InMemoryEmailLogStore) SupersedeMailboxCopy(ctx context.Context, threadID, providerMessageID, mailbox string) error {
	m := s.threadMessage(ctx, threadID, providerMessageID)
	if m == nil || !strings.EqualFold(m.FromAddress, mailbox) ||
		(m.Trigger != types.EmailTriggerInbound && m.Trigger != types.EmailTriggerExternal) {
		return nil
	}
	next := *m
	next.Status, next.ProviderMessageID, next.UpdatedAt = types.StatusArchived, nil, clock.Now()
	return s.InMemoryStore.Update(ctx, m.ID, &next)
}

// ListUnrecordedThreads reads across tenants, as the repository does.
func (s *InMemoryEmailLogStore) ListUnrecordedThreads(ctx context.Context, limit int) ([]*emaillog.EmailLog, error) {
	all, _ := s.InMemoryStore.List(ctx, nil, nil, nil)
	var marked []*emaillog.EmailLog
	for _, e := range all {
		if _, ok := e.Metadata["nylas_unrecorded_thread"]; ok && e.Provider == types.EmailProviderNylas && e.Status == types.StatusPublished {
			marked = append(marked, e)
		}
	}
	sort.SliceStable(marked, func(i, j int) bool { return marked[i].UpdatedAt.Before(marked[j].UpdatedAt) })
	return lo.Slice(marked, 0, limit), nil
}

// ListStalledConsoleReplies reads across tenants, as the repository does.
func (s *InMemoryEmailLogStore) ListStalledConsoleReplies(ctx context.Context, age time.Duration, limit int) ([]*emaillog.EmailLog, error) {
	all, _ := s.InMemoryStore.List(ctx, nil, nil, nil)
	before := clock.Now().Add(-age)
	stalled := lo.Filter(all, func(e *emaillog.EmailLog, _ int) bool {
		return e.DeliveryStatus == types.EmailDeliveryStatusQueued && e.TemplateKey == types.EmailTemplateDunningReply &&
			e.Status == types.StatusPublished && e.CreatedAt.Before(before) && e.Metadata[emaillog.MetaSendUncertain] != "true"
	})
	sort.SliceStable(stalled, func(i, j int) bool { return stalled[i].CreatedAt.Before(stalled[j].CreatedAt) })
	return lo.Slice(stalled, 0, limit), nil
}

// threadMessages returns the thread's live sent or received logs, oldest first, as the repository orders them.
func (s *InMemoryEmailLogStore) threadMessages(ctx context.Context, threadID string) []*emaillog.EmailLog {
	all, _ := s.InMemoryStore.List(ctx, nil, nil, nil)
	messages := lo.Filter(all, func(e *emaillog.EmailLog, _ int) bool {
		return emailLogInScope(ctx, e) && lo.FromPtr(e.EmailThreadID) == threadID && e.SentAt != nil && e.Status == types.StatusPublished
	})
	sort.SliceStable(messages, func(i, j int) bool { return s.writtenBefore(messages[i], messages[j]) })
	return messages
}

// threadLog returns the thread's log with the id, archived or not, or nil.
func (s *InMemoryEmailLogStore) threadLog(ctx context.Context, threadID, id string) *emaillog.EmailLog {
	e, err := s.InMemoryStore.Get(ctx, id)
	if err != nil || !emailLogInScope(ctx, e) || threadID == "" || lo.FromPtr(e.EmailThreadID) != threadID {
		return nil
	}
	return e
}

// writtenBefore orders thread messages by sent_at, then recording order, as the Postgres store does.
func (s *InMemoryEmailLogStore) writtenBefore(a, b *emaillog.EmailLog) bool {
	if !a.SentAt.Equal(*b.SentAt) {
		return a.SentAt.Before(*b.SentAt)
	}
	return s.storedBefore(a, b)
}

// recentConsoleReplies returns the thread's live dunning_reply logs queued within window, marked uncertain or not.
func (s *InMemoryEmailLogStore) recentConsoleReplies(ctx context.Context, threadID string, window time.Duration, uncertain bool) []*emaillog.EmailLog {
	all, _ := s.InMemoryStore.List(ctx, nil, nil, nil)
	since := clock.Now().Add(-window)
	return lo.Filter(all, func(e *emaillog.EmailLog, _ int) bool {
		return e.TenantID == types.GetTenantID(ctx) && e.EnvironmentID == types.GetEnvironmentID(ctx) &&
			e.Status == types.StatusPublished && e.EntityType == types.SystemEntityTypeInvoice &&
			e.TemplateKey == types.EmailTemplateDunningReply && e.DeliveryStatus == types.EmailDeliveryStatusQueued &&
			lo.FromPtr(e.EmailThreadID) == threadID && e.CreatedAt.After(since) &&
			(e.Metadata[emaillog.MetaSendUncertain] == "true") == uncertain
	})
}

func emailLogFilterFn(ctx context.Context, e *emaillog.EmailLog, filter interface{}) bool {
	f, ok := filter.(*types.EmailLogFilter)
	if !ok {
		return false
	}
	if e.TenantID != types.GetTenantID(ctx) || e.EnvironmentID != types.GetEnvironmentID(ctx) {
		return false
	}
	if f.EntityType != "" && e.EntityType != f.EntityType {
		return false
	}
	if f.TimeRangeFilter != nil {
		if f.TimeRangeFilter.StartTime != nil && e.CreatedAt.Before(*f.TimeRangeFilter.StartTime) {
			return false
		}
		if f.TimeRangeFilter.EndTime != nil && e.CreatedAt.After(*f.TimeRangeFilter.EndTime) {
			return false
		}
	}
	if len(f.CustomerIDs) > 0 && !lo.Contains(f.CustomerIDs, e.CustomerID) {
		return false
	}
	if len(f.DeliveryStatuses) > 0 && !lo.Contains(f.DeliveryStatuses, e.DeliveryStatus) {
		return false
	}
	if len(f.Triggers) > 0 && !lo.Contains(f.Triggers, e.Trigger) {
		return false
	}
	if isOutbound(e) != (f.GetDirection() == types.EmailDirectionOutbound) {
		return false
	}
	return len(f.EntityIDs) == 0 || lo.Contains(f.EntityIDs, e.EntityID)
}

func emailLogSortFn(i, j *emaillog.EmailLog) bool {
	return i.CreatedAt.After(j.CreatedAt)
}
