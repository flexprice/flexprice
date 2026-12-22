package testutil

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// InMemoryEmailThreadStore implements emailthread.Repository for tests. The methods that join connections or email
// logs, or walk the console reply chain, are not emulated: they return ErrNotImplemented and are covered by the
// real-Postgres tests in internal/repository/ent and internal/ee/service.
type InMemoryEmailThreadStore struct {
	mu       sync.Mutex
	threads  map[string]*emailthread.EmailThread
	messages map[string]*emailthread.EmailMessage
	// order records the sequence in which messages were recorded, standing in for created_at ties.
	order map[string]int
}

func NewInMemoryEmailThreadStore() *InMemoryEmailThreadStore {
	s := &InMemoryEmailThreadStore{}
	s.Clear()
	return s
}

// Clear removes every thread and message.
func (s *InMemoryEmailThreadStore) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.threads = map[string]*emailthread.EmailThread{}
	s.messages = map[string]*emailthread.EmailMessage{}
	s.order = map[string]int{}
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
	next.Provider = "nylas"
	next.BaseModel = types.GetDefaultBaseModel(ctx)
	s.threads[next.ID] = &next
	return next.ID, nil
}

func (s *InMemoryEmailThreadStore) RecordMessage(ctx context.Context, m *emailthread.EmailMessage) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.ProviderMessageID != "" {
		for _, cur := range s.messages {
			if threadInScope(ctx, cur.TenantID, cur.EnvironmentID) && cur.ThreadID == m.ThreadID && cur.ProviderMessageID == m.ProviderMessageID {
				return cur.ID, false, nil
			}
		}
	}
	next := *m
	next.EnvironmentID = types.GetEnvironmentID(ctx)
	next.Provider = "nylas"
	next.FromAddress = strings.ToLower(m.FromAddress)
	next.BaseModel = types.GetDefaultBaseModel(ctx)
	s.messages[next.ID] = &next
	s.order[next.ID] = len(s.order)
	if t, ok := s.threads[m.ThreadID]; ok && threadInScope(ctx, t.TenantID, t.EnvironmentID) {
		t.LastMessageAt = laterOf(t.LastMessageAt, m.SentAt)
		t.UpdatedAt = clock.Now()
	}
	return next.ID, true, nil
}

func (s *InMemoryEmailThreadStore) GetInvoiceID(ctx context.Context, threadID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.threads[threadID]
	if !ok || !threadInScope(ctx, t.TenantID, t.EnvironmentID) {
		return "", ierr.NewError("email thread not found").Mark(ierr.ErrNotFound)
	}
	if t.EntityType != types.SystemEntityTypeInvoice {
		return "", ierr.NewError("email thread not found").Mark(ierr.ErrNotFound)
	}
	return t.EntityID, nil
}

func (s *InMemoryEmailThreadStore) SetReplyState(ctx context.Context, threadID string, awaitingReply bool, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.threads[threadID]
	if !ok || !threadInScope(ctx, t.TenantID, t.EnvironmentID) {
		return nil
	}
	if t.LastExchangeAt != nil && t.LastExchangeAt.After(at) {
		return nil
	}
	t.AwaitingReply, t.LastExchangeAt, t.UpdatedAt = awaitingReply, &at, clock.Now()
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
		out = append(out, &emailthread.ThreadWithMessages{Thread: &copied, Messages: s.liveMessages(t.ID)})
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

// liveMessages returns the thread's live messages oldest first, as the repository orders them.
func (s *InMemoryEmailThreadStore) liveMessages(threadID string) []*emailthread.EmailMessage {
	messages := []*emailthread.EmailMessage{}
	for _, m := range s.messages {
		if m.ThreadID == threadID && m.Status == types.StatusPublished {
			copied := *m
			messages = append(messages, &copied)
		}
	}
	sort.SliceStable(messages, func(i, j int) bool {
		a, b := messages[i].SentAt, messages[j].SentAt
		if a != nil && b != nil && !a.Equal(*b) {
			return a.Before(*b)
		}
		if (a == nil) != (b == nil) {
			return a != nil
		}
		return s.order[messages[i].ID] < s.order[messages[j].ID]
	})
	return messages
}

func (s *InMemoryEmailThreadStore) GetMessage(ctx context.Context, id string) (*emailthread.EmailMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.messages[id]
	if !ok || !threadInScope(ctx, m.TenantID, m.EnvironmentID) {
		return nil, ierr.NewError("email message not found").Mark(ierr.ErrNotFound)
	}
	copied := *m
	return &copied, nil
}

func (s *InMemoryEmailThreadStore) InboundSince(ctx context.Context, threadID, answered, mailbox string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var after *emailthread.EmailMessage
	for _, m := range s.messages {
		if threadInScope(ctx, m.TenantID, m.EnvironmentID) && m.ThreadID == threadID && m.ProviderMessageID == answered {
			after = m
			break
		}
	}
	for _, m := range s.messages {
		if threadInScope(ctx, m.TenantID, m.EnvironmentID) && m.ThreadID == threadID && m.Status == types.StatusPublished &&
			m.Direction == emailthread.DirectionInbound && !strings.EqualFold(m.FromAddress, mailbox) &&
			(after == nil || s.writtenAfter(m, after)) {
			return true, nil
		}
	}
	return false, nil
}

// writtenAfter orders messages by sent_at (unset first), then recording order, as the Postgres store does.
func (s *InMemoryEmailThreadStore) writtenAfter(m, other *emailthread.EmailMessage) bool {
	at, otherAt := lo.FromPtr(m.SentAt), lo.FromPtr(other.SentAt)
	if !at.Equal(otherAt) {
		return at.After(otherAt)
	}
	return s.order[m.ID] > s.order[other.ID]
}

func (s *InMemoryEmailThreadStore) MarkMessageSent(ctx context.Context, threadID, providerMessageID, mailbox string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for _, m := range s.messages {
		if threadInScope(ctx, m.TenantID, m.EnvironmentID) && m.ThreadID == threadID && m.ProviderMessageID == providerMessageID &&
			m.Direction == emailthread.DirectionInbound && strings.EqualFold(m.FromAddress, mailbox) {
			m.Direction, m.UpdatedAt, changed = emailthread.DirectionOutbound, clock.Now(), true
		}
	}
	return changed, nil
}

// GetReplyTarget needs the thread's mailbox from connections; it is covered by the real-Postgres tests.
func (s *InMemoryEmailThreadStore) GetReplyTarget(context.Context, string, string) (*emailthread.ReplyTarget, error) {
	return nil, notEmulated()
}

// ReopenAfterConsoleAnswer needs the console reply logs; it is covered by the real-Postgres tests.
func (s *InMemoryEmailThreadStore) ReopenAfterConsoleAnswer(context.Context, string, string) error {
	return notEmulated()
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
func (s *InMemoryEmailThreadStore) LatestUnrecordedMessage(context.Context, string, time.Time, time.Duration) (*emailthread.LatestMessage, error) {
	return nil, notEmulated()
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
