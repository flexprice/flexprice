package testutil

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// InMemoryEmailThreadStore implements emailthread.Repository for tests, reading thread messages from logs. The methods
// that join connections or walk the console reply chain are not emulated: they return ErrNotImplemented and are
// covered by the real-Postgres tests in internal/repository/ent and internal/ee/service.
type InMemoryEmailThreadStore struct {
	mu      sync.Mutex
	threads map[string]*emailthread.EmailThread
	logs    *InMemoryEmailLogStore
}

func NewInMemoryEmailThreadStore(logs *InMemoryEmailLogStore) *InMemoryEmailThreadStore {
	s := &InMemoryEmailThreadStore{logs: logs}
	s.Clear()
	return s
}

// Clear removes every thread; the email log store clears its own logs.
func (s *InMemoryEmailThreadStore) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.threads = map[string]*emailthread.EmailThread{}
}

func threadInScope(ctx context.Context, tenantID, environmentID string) bool {
	return tenantID == types.GetTenantID(ctx) && environmentID == types.GetEnvironmentID(ctx)
}

func (s *InMemoryEmailThreadStore) UpsertForProviderThread(ctx context.Context, t *emailthread.EmailThread) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, cur := range s.threads {
		if threadInScope(ctx, cur.TenantID, cur.EnvironmentID) && cur.Status == types.StatusPublished &&
			cur.ConnectionID != nil && t.ConnectionID != nil && *cur.ConnectionID == *t.ConnectionID &&
			cur.ProviderThreadID == t.ProviderThreadID {
			cur.LastMessageAt = laterOf(cur.LastMessageAt, t.LastMessageAt)
			cur.UpdatedAt = clock.Now()
			return cur.ID, nil
		}
	}
	next := *t
	next.EnvironmentID = types.GetEnvironmentID(ctx)
	next.BaseModel = types.GetDefaultBaseModel(ctx)
	s.threads[next.ID] = &next
	return next.ID, nil
}

func (s *InMemoryEmailThreadStore) CloseForEntity(ctx context.Context, entityType types.SystemEntityType, entityID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.threads {
		if !threadInScope(ctx, t.TenantID, t.EnvironmentID) || t.Status != types.StatusPublished ||
			t.EntityType != entityType || t.EntityID != entityID || t.ThreadStatus == types.EmailThreadStatusClosed {
			continue
		}
		t.ThreadStatus, t.UpdatedAt = types.EmailThreadStatusClosed, clock.Now()
	}
	return nil
}

func (s *InMemoryEmailThreadStore) TouchLastMessageAt(ctx context.Context, threadID string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.threads[threadID]
	if !ok || !threadInScope(ctx, t.TenantID, t.EnvironmentID) {
		return errThreadNotFound()
	}
	t.LastMessageAt = laterOf(t.LastMessageAt, &at)
	t.UpdatedAt = clock.Now()
	return nil
}

func (s *InMemoryEmailThreadStore) GetInvoiceID(ctx context.Context, threadID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.threads[threadID]
	if !ok || !threadInScope(ctx, t.TenantID, t.EnvironmentID) || t.EntityType != types.SystemEntityTypeInvoice {
		return "", errThreadNotFound()
	}
	return t.EntityID, nil
}

// RecomputeReplyState applies the repository's rule to the thread's live messages, ordered as the repository orders
// them.
func (s *InMemoryEmailThreadStore) RecomputeReplyState(ctx context.Context, threadID, mailbox string) error {
	messages := s.logs.threadMessages(ctx, threadID)
	var customer *emaillog.EmailLog
	for _, m := range messages {
		if customerReply(m, mailbox) {
			customer = m
		}
	}
	awaiting := customer != nil
	var at *time.Time
	if customer != nil {
		at = customer.SentAt
	}
	for _, m := range messages {
		covers := s.answerCovers(ctx, threadID, m)
		if covers == nil {
			continue
		}
		at = laterOf(at, m.SentAt)
		if customer != nil && !s.logs.writtenBefore(covers, customer) {
			awaiting = false
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.threads[threadID]
	if !ok || !threadInScope(ctx, t.TenantID, t.EnvironmentID) {
		return errThreadNotFound()
	}
	if t.AwaitingReply != awaiting || !sameTime(t.LastExchangeAt, at) {
		t.AwaitingReply, t.LastExchangeAt, t.UpdatedAt = awaiting, at, clock.Now()
	}
	return nil
}

// customerReply is an inbound message, not from the mailbox nor an auto-reply, as the repository counts it.
func customerReply(m *emaillog.EmailLog, mailbox string) bool {
	return m.Direction == types.EmailDirectionInbound && !strings.EqualFold(m.FromAddress, mailbox) && !m.IsAutoReply()
}

// answerCovers returns the message up to which m answers the customer: m itself for a mailbox answer not held for a
// console reply, the message a sent console reply answered, or nil for anything else.
func (s *InMemoryEmailThreadStore) answerCovers(ctx context.Context, threadID string, m *emaillog.EmailLog) *emaillog.EmailLog {
	switch {
	case m.Direction == types.EmailDirectionOutbound && m.Trigger == types.EmailTriggerExternal:
		if m.Metadata[emaillog.MetaHeldForConsoleReply] == "true" {
			return nil
		}
		return m
	case m.TemplateKey == types.EmailTemplateDunningReply && m.DeliveryStatus == types.EmailDeliveryStatusSent:
		answered := s.logs.threadLog(ctx, threadID, lo.FromPtr(m.AnsweredEmailLogID))
		if answered == nil || answered.SentAt == nil {
			return nil
		}
		return answered
	}
	return nil
}

func (s *InMemoryEmailThreadStore) ListByInvoice(ctx context.Context, invoiceID string) ([]*emailthread.ThreadWithMessages, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*emailthread.ThreadWithMessages
	for _, t := range s.threads {
		if !threadInScope(ctx, t.TenantID, t.EnvironmentID) || t.Status != types.StatusPublished ||
			t.EntityType != types.SystemEntityTypeInvoice || t.EntityID != invoiceID {
			continue
		}
		copied := *t
		out = append(out, &emailthread.ThreadWithMessages{Thread: &copied, Messages: s.logs.threadMessages(ctx, t.ID)})
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].Thread.LastMessageAt, out[j].Thread.LastMessageAt
		if a == nil || b == nil {
			return b == nil && a != nil
		}
		return a.After(*b)
	})
	return out, nil
}

// InboundSince orders by the answered message even once it is archived, as the repository does; only live inbound
// messages count.
func (s *InMemoryEmailThreadStore) InboundSince(ctx context.Context, threadID, answeredID, mailbox string) (bool, error) {
	answered := s.logs.threadLog(ctx, threadID, answeredID)
	if answered != nil && answered.SentAt == nil {
		answered = nil
	}
	for _, m := range s.logs.threadMessages(ctx, threadID) {
		if customerReply(m, mailbox) &&
			(answered == nil || s.logs.writtenBefore(answered, m)) {
			return true, nil
		}
	}
	return false, nil
}

// GetReplyTarget needs the thread's mailbox from connections; it is covered by the real-Postgres tests.
func (s *InMemoryEmailThreadStore) GetReplyTarget(context.Context, string, string) (*emailthread.ReplyTarget, error) {
	return nil, notEmulated()
}

// FindByGrant needs the grant's connections; it is covered by the real-Postgres tests.
func (s *InMemoryEmailThreadStore) FindByGrant(context.Context, string, string) ([]*emailthread.GrantThreadMatch, error) {
	return nil, notEmulated()
}

// UnmatchedGrantThread needs the grant's connections and email logs; it is covered by the real-Postgres tests.
func (s *InMemoryEmailThreadStore) UnmatchedGrantThread(context.Context, string, string) (*emailthread.UnmatchedGrantThread, error) {
	return nil, notEmulated()
}

// LatestUnrecordedMessage needs the console reply logs; it is covered by the real-Postgres tests.
func (s *InMemoryEmailThreadStore) LatestUnrecordedMessage(context.Context, string, string, time.Time, time.Duration) (*emailthread.LatestMessage, error) {
	return nil, notEmulated()
}

func errThreadNotFound() error {
	return ierr.NewError("email thread not found").Mark(ierr.ErrNotFound)
}

func notEmulated() error {
	return ierr.NewError("not supported by the in-memory email thread store").Mark(ierr.ErrNotImplemented)
}

func laterOf(a, b *time.Time) *time.Time {
	if a == nil || (b != nil && b.After(*a)) {
		return b
	}
	return a
}

func sameTime(a, b *time.Time) bool {
	return (a == nil) == (b == nil) && (a == nil || a.Equal(*b))
}
